package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

type fileJob struct {
	ID, Attachment, Kind, Name, Digest, Token string
	Size, Chunk, Count, Generation            int64
	Attempt                                   int
	existing                                  bool
}

const eligibleFileJob = ` FROM attachment_jobs j
 JOIN attachment_uploads u ON u.attachment_id=j.attachment_id AND u.version=j.generation
 JOIN attachments a ON a.id=u.attachment_id
 WHERE a.deleted_at IS NULL AND (
 (j.kind='finalize' AND u.state='verifying') OR
 (j.kind='parse' AND u.state='uploaded' AND a.parse_status IN ('processing','queued'))) `

const currentFileJob = eligibleFileJob + ` AND j.id=? AND j.lease_token=? AND j.status='running' AND j.lease_until>UNIX_TIMESTAMP()`

func claimFileJob(ctx context.Context, db *sql.DB, owner string) (*fileJob, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	j := &fileJob{Token: newID()}
	err = tx.QueryRowContext(ctx, `SELECT j.id,j.attachment_id,j.kind,a.filename,a.sha256,a.size_bytes,u.chunk_size,u.chunk_count,j.generation,j.attempt`+eligibleFileJob+
		` AND (j.status='queued' OR (j.status='running' AND j.lease_until<=UNIX_TIMESTAMP()))
 ORDER BY j.created_at,j.id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&j.ID, &j.Attachment, &j.Kind, &j.Name, &j.Digest, &j.Size, &j.Chunk, &j.Count, &j.Generation, &j.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if j.Attempt >= 4 {
		if err = j.fail(ctx, tx, "LEASE_RETRIES_EXHAUSTED"); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	j.Attempt++
	_, err = tx.ExecContext(ctx, `UPDATE attachment_jobs SET status='running',attempt=?,lease_owner=?,lease_token=?,heartbeat=UNIX_TIMESTAMP(),lease_until=UNIX_TIMESTAMP()+30 WHERE id=?`, j.Attempt, owner, j.Token, j.ID)
	if err != nil {
		return nil, err
	}
	if j.Kind == "parse" {
		if _, err = tx.ExecContext(ctx, "UPDATE attachments SET parse_status='processing' WHERE id=?", j.Attachment); err != nil {
			return nil, err
		}
	}
	return j, tx.Commit()
}

func (j *fileJob) heartbeat(ctx context.Context, db *sql.DB) bool {
	res, err := db.ExecContext(ctx, `UPDATE attachment_jobs SET heartbeat=UNIX_TIMESTAMP(),lease_until=UNIX_TIMESTAMP()+30
 WHERE id=? AND status='running' AND lease_token=? AND lease_until>UNIX_TIMESTAMP()`, j.ID, j.Token)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

func (j *fileJob) closeJob(ctx context.Context, tx *sql.Tx, state string, reason any) error {
	_, err := tx.ExecContext(ctx, `UPDATE attachment_jobs SET status=?,error=?,lease_token=NULL,lease_owner=NULL,lease_until=NULL WHERE id=?`, state, reason, j.ID)
	return err
}

func (j *fileJob) fail(ctx context.Context, tx *sql.Tx, code string) error {
	state := "queued"
	if code == "INVALID_FILE" || j.Attempt >= 4 {
		state = "failed"
	}
	if err := j.closeJob(ctx, tx, state, code); err != nil {
		return err
	}
	if state == "queued" {
		if j.Kind == "parse" {
			_, err := tx.ExecContext(ctx, "UPDATE attachments SET parse_status='queued' WHERE id=?", j.Attachment)
			return err
		}
		return nil
	}
	field := "parse_status"
	if j.Kind == "finalize" {
		field = "upload_status"
		if _, err := tx.ExecContext(ctx, "UPDATE attachment_uploads SET state='failed',reserved_bytes=0 WHERE attachment_id=?", j.Attachment); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE attachments SET "+field+"='failed',warnings=JSON_ARRAY(?) WHERE id=?", code, j.Attachment)
	return err
}

func (j *fileJob) finish(ctx context.Context, db *sql.DB, s *attachmentStore, result *parseResult, code string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the same generation and owner before publishing a file or any text.
	var until int64
	if err = tx.QueryRowContext(ctx, "SELECT j.lease_until"+currentFileJob+" FOR UPDATE", j.ID, j.Token).Scan(&until); err != nil {
		return err
	}
	var now int64
	if err = tx.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&now); err != nil {
		return err
	}
	if now >= until {
		return sql.ErrNoRows
	}
	switch {
	case code != "":
		err = j.fail(ctx, tx, code)
	case j.Kind == "parse":
		err = j.saveText(ctx, tx, result)
	default:
		err = j.publishOriginal(ctx, tx, s)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (j *fileJob) publishOriginal(ctx context.Context, tx *sql.Tx, s *attachmentStore) error {
	key, err := objectKey(j.Attachment, nil)
	if err != nil {
		return err
	}
	if !j.existing {
		if err = s.root.Link(j.tempKey(), key); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE attachment_uploads SET state='uploaded',reserved_bytes=0 WHERE attachment_id=?", j.Attachment); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE attachments SET upload_status='uploaded',storage_key=?,parse_status='queued' WHERE id=?", key, j.Attachment); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO attachment_jobs(id,attachment_id,kind,generation,status) VALUES(?,?,'parse',?,'queued')", newID(), j.Attachment, j.Generation); err != nil {
		return err
	}
	return j.closeJob(ctx, tx, "succeeded", nil)
}

func (j *fileJob) saveText(ctx context.Context, tx *sql.Tx, r *parseResult) error {
	warnings, err := json.Marshal(r.Warnings)
	if err != nil {
		return err
	}
	coverage, err := json.Marshal(r.Coverage)
	if err != nil {
		return err
	}
	media := attachmentMedia[strings.ToLower(filepath.Ext(j.Name))]
	var detected any = media
	if r.Status == "failed" {
		detected = nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE attachments SET detected_media_type=?,result_version=?,parse_status=?,warnings=?,coverage=? WHERE id=?`, detected, j.Generation, r.Status, string(warnings), string(coverage), j.Attachment)
	if err != nil {
		return err
	}
	if r.Status == "failed" {
		return j.closeJob(ctx, tx, "failed", "INVALID_FILE")
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,page,section,text,token_estimate,warnings) VALUES(?,?,?,?,?,?,?, ?,JSON_ARRAY())`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, p := range r.Segments {
		if _, err = stmt.ExecContext(ctx, newID(), j.Attachment, j.Generation, i, p.Page, p.Section, p.Text, len(p.Text)); err != nil {
			return err
		}
	}
	return j.closeJob(ctx, tx, "succeeded", nil)
}
