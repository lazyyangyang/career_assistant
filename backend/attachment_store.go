package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var validDigest = regexp.MustCompile("^[0-9a-f]{64}$")
var errIntegrity = errors.New("attachment manifest mismatch")
var errCapacity = errors.New("attachment storage capacity exhausted")

type attachmentStore struct {
	root    *os.Root
	minimum uint64
	free    func(string) (uint64, error)
}

func openStore(path string, minimum uint64) (*attachmentStore, error) {
	if path == "" {
		return nil, os.ErrInvalid
	}
	dir, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &attachmentStore{root, minimum, diskFree}, nil
}

func (s *attachmentStore) check(size, reserved uint64, copies uint64) error {
	if copies == 0 {
		return os.ErrInvalid
	}
	free, err := s.free(s.root.Name())
	if err != nil {
		return err
	}
	if free < s.minimum {
		return errCapacity
	}
	budget := (free - s.minimum) / copies
	if reserved > budget || size > budget-reserved {
		return errCapacity
	}
	return nil
}

func objectKey(id string, index *int) (string, error) {
	if !validID.MatchString(id) {
		return "", os.ErrInvalid
	}
	if index == nil {
		return id + "/original", nil
	}
	if *index < 0 {
		return "", os.ErrInvalid
	}
	return fmt.Sprintf("%s/chunk-%d", id, *index), nil
}

func (s *attachmentStore) openObject(id string, index *int) (*os.File, error) {
	key, err := objectKey(id, index)
	if err != nil {
		return nil, err
	}
	dir, err := s.root.Lstat(id)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir() {
		return nil, os.ErrInvalid
	}
	fi, err := s.root.Lstat(key)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return s.root.Open(key)
}

func copyVerified(dst io.Writer, src io.Reader, size int64, digest string) error {
	if size <= 0 || size >= 1<<62 || !validDigest.MatchString(digest) {
		return os.ErrInvalid
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, size+1))
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return errIntegrity
	}
	return nil
}

func (s *attachmentStore) verify(id string, index *int, size int64, digest string) error {
	f, err := s.openObject(id, index)
	if err != nil {
		return err
	}
	defer f.Close()
	return copyVerified(io.Discard, f, size, digest)
}

// Publish with a same-directory hard link: concurrent writers never replace a winner.
func (s *attachmentStore) write(id string, index *int, src io.Reader, size int64, digest string) (string, error) {
	key, err := objectKey(id, index)
	if err != nil || size <= 0 || !validDigest.MatchString(digest) {
		return "", os.ErrInvalid
	}
	if err = s.check(uint64(size), 0, 1); err != nil {
		return "", err
	}
	if err = s.root.Mkdir(id, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	dir, err := s.root.Lstat(id)
	if err != nil || !dir.IsDir() {
		return "", os.ErrInvalid
	}
	tmp := id + "/" + newID() + ".staging"
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer s.root.Remove(tmp)
	err = copyVerified(f, src, size, digest)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", err
	}
	if err = s.root.Link(tmp, key); errors.Is(err, os.ErrExist) {
		err = s.verify(id, index, size, digest)
	}
	if err != nil {
		return "", err
	}
	return key, nil
}
