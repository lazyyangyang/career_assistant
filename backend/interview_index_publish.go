package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
)

// source reads only the selected owner's current parse version.
func (k indexKey) source(ctx context.Context, tx *sql.Tx, coverage *int) ([]interviewChunk, string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.id,s.ordinal,s.page,s.section,s.text FROM attachment_segments s
 JOIN attachments a ON a.id=s.attachment_id AND a.result_version=s.result_version
 WHERE a.user_id=? AND a.id=? AND s.result_version=? AND a.deleted_at IS NULL ORDER BY s.ordinal`, k.Owner, k.Attachment, k.Version)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var segments []sourceSegment
	for rows.Next() {
		var s sourceSegment
		if err = rows.Scan(&s.ID, &s.Ordinal, &s.Page, &s.Section, &s.Text); err != nil {
			return nil, "", err
		}
		segments = append(segments, s)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	p := k.Profile
	limits, _ := json.Marshal(chunkLimits{p.Characters, p.MaxChunks, p.InputBytes})
	chunks, err := splitInterviewSegments(segments, coverage, limits)
	if err != nil {
		return nil, "", err
	}
	raw, err := json.Marshal(segments)
	if err != nil {
		return nil, "", err
	}
	return chunks, projectDigest(string(raw)), nil
}

// Verify the original source and every staged row before exposing the manifest.
// The final update rechecks the lease in case validation outlasted it.
func (c indexClaim) publish(ctx context.Context, db *sql.DB, contentHash, manifestHash string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	coverage, err := c.lock(ctx, tx)
	if err != nil {
		return err
	}
	expected, current, err := c.source(ctx, tx, coverage)
	if err != nil {
		return err
	}
	if current != contentHash {
		return errIndexIntegrity
	}
	saved, err := loadIndexRows(ctx, tx, c.ID, c.Profile, len(expected), manifestHash)
	if err != nil {
		return err
	}
	for i := range expected {
		if !reflect.DeepEqual(expected[i], saved[i].interviewChunk) {
			return errIndexIntegrity
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE interview_indexes SET status='ready',content_hash=?,manifest_hash=?,chunk_count=?,
 lease_token=NULL,lease_until=NULL,error_code=NULL WHERE id=? AND generation=? AND lease_token=? AND status='building' AND lease_until>UNIX_TIMESTAMP()`,
		current, manifestHash, len(expected), c.ID, c.Generation, c.Token)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errIndexNotReady
	}
	return tx.Commit()
}

// The caller decides whether indexing is enabled. Metadata and rows are read
// from the same snapshot, including when another transaction retires a file.
func (k indexKey) readReady(ctx context.Context, db *sql.DB) (string, []indexedChunk, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	return k.readReadyTx(ctx, tx)
}

func (k indexKey) readReadyTx(ctx context.Context, tx *sql.Tx) (string, []indexedChunk, error) {
	if _, err := k.checkFile(ctx, tx, false); err != nil {
		return "", nil, err
	}
	_, hash := k.config()
	var id, manifest string
	var raw []byte
	var count int
	err := tx.QueryRowContext(ctx, `SELECT id,config,chunk_count,manifest_hash FROM interview_indexes
 WHERE user_id=? AND attachment_id=? AND result_version=? AND config_hash=? AND status='ready'`,
		k.Owner, k.Attachment, k.Version, hash).Scan(&id, &raw, &count, &manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, errIndexNotReady
	}
	if err != nil {
		return "", nil, err
	}
	var stored indexProfile
	if json.Unmarshal(raw, &stored) != nil || stored != k.Profile {
		return "", nil, errIndexIntegrity
	}
	rows, err := loadIndexRows(ctx, tx, id, k.Profile, count, manifest)
	if err != nil {
		return "", nil, err
	}
	return id, rows, nil
}
