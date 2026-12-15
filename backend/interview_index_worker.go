package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strconv"
	"time"
)

type indexWorker struct {
	db          *sql.DB
	client      *embeddingClient
	maxAttempts int
	timeout     time.Duration
}

func loadIndexWorker(ctx context.Context, db *sql.DB) (*indexWorker, error) {
	for _, flag := range []string{"INTERVIEW_PROJECT_ENABLED", "INTERVIEW_INDEX_ENABLED"} {
		enabled, _ := strconv.ParseBool(os.Getenv(flag))
		if !enabled {
			return nil, errors.New("interview indexing requires INTERVIEW_PROJECT_ENABLED and INTERVIEW_INDEX_ENABLED")
		}
	}
	client, err := loadEmbeddingClient()
	if err != nil {
		return nil, err
	}
	raw, err := retrievalProfile()
	var cfg struct {
		Attempts int `json:"max_attempts"`
		Timeout  int `json:"index_timeout_seconds"`
	}
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		return nil, errEmbeddingConfig
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(check, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, errors.New("interview index database unavailable")
	}
	defer tx.Rollback()
	if ok, err := indexTables(check, tx); err != nil || !ok {
		return nil, errors.New("interview indexing requires migration 008")
	}
	return &indexWorker{db, client, cfg.Attempts, time.Duration(cfg.Timeout) * time.Second}, nil
}

func (w *indexWorker) run(ctx context.Context) {
	for ctx.Err() == nil {
		claim, err := w.claim(ctx)
		if err == nil && claim != nil {
			err = w.process(ctx, *claim)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Print("interview index database operation failed; polling again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (w *indexWorker) leaseSeconds() int64 { return int64(w.client.timeout/time.Second) + 15 }

// Only the index row is locked during selection. File eligibility is rechecked
// under the attachment lock before every provider call and publication.
func (w *indexWorker) claim(ctx context.Context) (*indexClaim, error) {
	tx, err := w.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var c indexClaim
	var raw []byte
	var hash string
	var attempt int
	err = tx.QueryRowContext(ctx, `SELECT id,user_id,attachment_id,result_version,config,config_hash,attempt,generation
 FROM interview_indexes WHERE status='queued' OR (status='building' AND lease_until<=UNIX_TIMESTAMP())
 ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&c.ID, &c.Owner, &c.Attachment, &c.Version, &raw, &hash, &attempt, &c.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, fileErr := c.checkFile(ctx, tx, false)
	if fileErr != nil && !errors.Is(fileErr, errIndexNotReady) {
		return nil, fileErr
	}
	c.Profile = w.client.profile
	_, want := c.config()
	var stored indexProfile
	if _, err = tx.ExecContext(ctx, "DELETE FROM interview_index_chunks WHERE index_id=?", c.ID); err != nil {
		return nil, err
	}
	status := "building"
	var code any
	switch {
	case fileErr != nil || hash != want || json.Unmarshal(raw, &stored) != nil || stored != c.Profile:
		status = "stale"
	case attempt >= w.maxAttempts:
		status = "failed"
		code = "INDEX_ATTEMPTS_EXHAUSTED"
	}
	if status != "building" {
		_, err = tx.ExecContext(ctx, `UPDATE interview_indexes SET status=?,error_code=?,lease_token=NULL,lease_until=NULL,
 manifest_hash=NULL,content_hash=NULL,chunk_count=0 WHERE id=?`, status, code, c.ID)
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	c.Generation++
	c.Token = newID()
	_, err = tx.ExecContext(ctx, `UPDATE interview_indexes SET status='building',attempt=attempt+1,generation=?,lease_token=?,
 lease_until=UNIX_TIMESTAMP()+?,error_code=NULL,manifest_hash=NULL,content_hash=NULL,chunk_count=0 WHERE id=?`, c.Generation, c.Token, w.leaseSeconds(), c.ID)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (w *indexWorker) renew(ctx context.Context, c indexClaim, hash string) error {
	tx, err := w.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = c.lock(ctx, tx); err != nil {
		return err
	}
	// Same-second renewals may legitimately report zero changed rows.
	_, err = tx.ExecContext(ctx, `UPDATE interview_indexes SET content_hash=?,lease_until=UNIX_TIMESTAMP()+? WHERE id=?`, hash, w.leaseSeconds(), c.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (w *indexWorker) build(ctx context.Context, c indexClaim) error {
	tx, err := w.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	coverage, err := c.checkFile(ctx, tx, false)
	if err != nil {
		return err
	}
	chunks, hash, err := c.source(ctx, tx, coverage)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	manifest := make([]indexedChunk, 0, len(chunks))
	err = w.client.embedChunks(ctx, c.Profile, chunks, func() error {
		return w.renew(ctx, c, hash)
	}, func(batch []indexedChunk) error {
		if err := c.stage(ctx, w.db, batch); err != nil {
			return err
		}
		manifest = append(manifest, batch...)
		return nil
	})
	if err != nil {
		return err
	}
	digest, err := indexManifest(manifest)
	if err != nil {
		return err
	}
	return c.publish(ctx, w.db, hash, digest)
}

func (w *indexWorker) process(parent context.Context, c indexClaim) error {
	ctx, cancel := context.WithTimeout(parent, w.timeout)
	err := w.build(ctx, c)
	cancel()
	// Process shutdown leaves an unpublished build for takeover. A build timeout
	// gets a fresh bounded cleanup context and consumes one attempt.
	if err == nil || parent.Err() != nil {
		return parent.Err()
	}
	cleanup, stop := context.WithTimeout(parent, 5*time.Second)
	defer stop()
	return w.fail(cleanup, c, err)
}

func (w *indexWorker) fail(ctx context.Context, c indexClaim, cause error) error {
	tx, err := w.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = c.checkFile(ctx, tx, true)
	stale := errors.Is(err, errIndexNotReady)
	if err != nil && !stale {
		return err
	}
	code := cause.Error()
	switch code {
	case "SOURCE_ORDER_INVALID", "SOURCE_COVERAGE_INVALID", "EMBEDDING_INPUT_TOO_LARGE", "INDEX_CHUNK_LIMIT", "EMPTY_SOURCE",
		"EMBEDDING_COUNT_INVALID", "EMBEDDING_VECTOR_INVALID", "INDEX_INTEGRITY_FAILED":
	default:
		code = "INDEX_BUILD_FAILED"
	}
	// Update first: an expired or superseded worker must never delete a new batch.
	res, err := tx.ExecContext(ctx, `UPDATE interview_indexes SET status=CASE WHEN ? THEN 'stale'
 WHEN ? AND attempt<? THEN 'queued' ELSE 'failed' END,error_code=IF(?,NULL,?),lease_token=NULL,lease_until=NULL,
 content_hash=NULL,manifest_hash=NULL,chunk_count=0 WHERE id=? AND status='building'
 AND generation=? AND lease_token=? AND lease_until>UNIX_TIMESTAMP()`, stale, code == "INDEX_BUILD_FAILED", w.maxAttempts, stale, code, c.ID, c.Generation, c.Token)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM interview_index_chunks WHERE index_id=?", c.ID); err != nil {
		return err
	}
	return tx.Commit()
}
