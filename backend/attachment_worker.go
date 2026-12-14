package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func runFileWorker(ctx context.Context, db *sql.DB, s *attachments) {
	owner := newID()
	for ctx.Err() == nil {
		c, stop := context.WithTimeout(ctx, 5*time.Second)
		j, err := claimFileJob(c, db, owner)
		stop()
		if err == nil && j != nil {
			err = j.execute(ctx, db, s)
			if err == nil {
				continue
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Print("attachment worker could not claim or commit, retrying")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (j *fileJob) tempKey() string { return j.Attachment + "/" + j.Token + ".staging" }

func (j *fileJob) execute(parent context.Context, db *sql.DB, s *attachments) error {
	if !validID.MatchString(j.Attachment) || !validID.MatchString(j.Token) {
		return os.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(parent, 120*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				c, stop := context.WithTimeout(ctx, 4*time.Second)
				ok := j.heartbeat(c, db)
				stop()
				if !ok {
					cancel()
					return
				}
			}
		}
	}()
	var result *parseResult
	var err error
	if j.Kind == "finalize" {
		defer s.store.root.Remove(j.tempKey())
		err = j.merge(ctx, s.store)
	} else {
		result, err = j.parseChild(ctx, s.store)
	}
	cancel()
	<-done
	code := ""
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		code = "TASK_TIMEOUT"
	case errors.Is(err, errIntegrity) || errors.Is(err, os.ErrNotExist):
		code = "INVALID_FILE"
	case err != nil:
		code = "WORKER_FAILURE"
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	c, stop := context.WithTimeout(parent, 25*time.Second)
	defer stop()
	if err = j.finish(c, db, s.store, result, code); err != nil {
		return err
	}
	if code == "" && j.Kind == "finalize" {
		return s.discardChunks(j.Attachment)
	}
	return nil
}

// Read exactly one expected chunk at a time. No database lock spans file IO.
func (j *fileJob) merge(ctx context.Context, s *attachmentStore) error {
	if j.Size < 1 || j.Chunk < 1 || j.Count != (j.Size-1)/j.Chunk+1 {
		return errIntegrity
	}
	if err := s.verify(j.Attachment, nil, j.Size, j.Digest); err == nil {
		j.existing = true
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.check(uint64(j.Size), 0, 1); err != nil {
		return err
	}
	f, err := s.root.OpenFile(j.tempKey(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	hash := sha256.New()
	dst := io.MultiWriter(f, hash)
	for i := 0; int64(i) < j.Count; i++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		part, err := s.openObject(j.Attachment, &i)
		if err != nil {
			return err
		}
		size := min(j.Chunk, j.Size-int64(i)*j.Chunk)
		n, err := io.Copy(dst, io.LimitReader(part, size+1))
		part.Close()
		if err != nil {
			return err
		}
		if n != size {
			return errIntegrity
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != j.Digest {
		return errIntegrity
	}
	if err = f.Sync(); err != nil {
		return err
	}
	closed = true
	return f.Close()
}

func (j *fileJob) parseChild(ctx context.Context, s *attachmentStore) (*parseResult, error) {
	f, err := s.openObject(j.Attachment, nil)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err = copyVerified(io.Discard, f, j.Size, j.Digest); err != nil {
		return nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, "--attachment-parse", strings.ToLower(filepath.Ext(j.Name)))
	cmd.Env = []string{}
	cmd.Stdin = f
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	var r parseResult
	err = json.NewDecoder(io.LimitReader(pipe, 32<<20)).Decode(&r)
	if err != nil {
		_ = cmd.Process.Kill()
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, waitErr
	}
	return &r, err
}
