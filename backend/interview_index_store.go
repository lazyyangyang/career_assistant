package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

var errIndexNotReady = errors.New("INTERVIEW_INDEX_NOT_READY")
var errIndexIntegrity = errors.New("INDEX_INTEGRITY_FAILED")
var errIndexVector = errors.New("EMBEDDING_VECTOR_INVALID")

// Only the embedding and slicing settings determine whether an index is reusable.
type indexProfile struct {
	Strategy   string `json:"strategy"`
	Version    string `json:"version"`
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions"`
	Endpoint   string `json:"endpoint"`
	Characters int    `json:"chunk_characters"`
	MaxChunks  int    `json:"max_chunks"`
	InputBytes int    `json:"input_bytes"`
}

func currentIndexProfile() (indexProfile, error) {
	raw, err := retrievalProfile()
	if err != nil {
		return indexProfile{}, err
	}
	return indexProfileFrom(raw)
}

func indexProfileFrom(raw json.RawMessage) (indexProfile, error) {
	var cfg struct {
		chunkLimits
		Version    string `json:"version"`
		Model      string `json:"embedding_model"`
		Dimensions int    `json:"embedding_dimensions"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return indexProfile{}, err
	}
	_, endpoint, err := projectEndpoints()
	if err != nil || endpoint == "" || strings.TrimSpace(cfg.Model) == "" || cfg.Dimensions < 1 {
		return indexProfile{}, errIndexNotReady
	}
	return indexProfile{"source-slices-v1", cfg.Version, cfg.Model, cfg.Dimensions, endpoint, cfg.Characters, cfg.MaxChunks, cfg.InputBytes}, nil
}

type indexKey struct {
	Owner, Attachment string
	Version           int64
	Profile           indexProfile
}

func (k indexKey) config() (string, string) {
	b, _ := json.Marshal(k.Profile)
	return string(b), projectDigest(string(b))
}

func (k indexKey) insert(ctx context.Context, tx *sql.Tx) (string, error) {
	config, hash := k.config()
	id := newID()
	result, err := tx.ExecContext(ctx, `INSERT INTO interview_indexes(id,user_id,attachment_id,result_version,config,config_hash)
 SELECT ?,user_id,id,result_version,?,? FROM attachments WHERE id=? AND user_id=? AND result_version=? AND deleted_at IS NULL
 AND upload_status='uploaded' AND parse_status IN ('ready','partial')`, id, config, hash, k.Attachment, k.Owner, k.Version)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", errIndexNotReady
	}
	return id, nil
}

type indexClaim struct {
	indexKey
	ID, Token  string
	Generation int64
}

type indexedChunk struct {
	interviewChunk
	Vector []float64
}

func validateIndexVector(v []float64, dim int) error {
	if dim < 1 || dim > 4096 || len(v) != dim {
		return errIndexVector
	}
	nonzero := false
	for _, x := range v {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return errIndexVector
		}
		nonzero = nonzero || x != 0
	}
	if !nonzero {
		return errIndexVector
	}
	return nil
}

// BLOB encoding is little-endian IEEE 754 binary64, including signed zero.
func encodeIndexVector(v []float64, dim int) ([]byte, error) {
	if err := validateIndexVector(v, dim); err != nil {
		return nil, err
	}
	data := make([]byte, dim*8)
	for i, x := range v {
		binary.LittleEndian.PutUint64(data[i*8:], math.Float64bits(x))
	}
	return data, nil
}
func decodeIndexVector(data []byte, dim int) ([]float64, error) {
	if dim < 1 || dim > 4096 || len(data) != dim*8 {
		return nil, errIndexVector
	}
	v := make([]float64, dim)
	for i := range v {
		v[i] = math.Float64frombits(binary.LittleEndian.Uint64(data[i*8:]))
	}
	if err := validateIndexVector(v, dim); err != nil {
		return nil, err
	}
	return v, nil
}

func indexTables(ctx context.Context, tx *sql.Tx) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name IN ('interview_indexes','interview_index_chunks')").Scan(&n)
	if err == nil && n == 1 {
		return false, errors.New("incomplete interview index migration")
	}
	return n == 2, err
}

// Lock the attachment before the build, in the same order used by removal.
func (k indexKey) checkFile(ctx context.Context, tx *sql.Tx, lock bool) (*int, error) {
	q := "SELECT filename,upload_status,parse_status,coverage FROM attachments WHERE id=? AND user_id=? AND result_version=? AND deleted_at IS NULL"
	if lock {
		q += " FOR SHARE"
	}
	var f fileInfo
	var raw []byte
	err := tx.QueryRowContext(ctx, q, k.Attachment, k.Owner, k.Version).Scan(&f.Name, &f.Upload, &f.Parse, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errIndexNotReady
	}
	if err != nil {
		return nil, err
	}
	if !f.projectEligible() {
		return nil, errIndexNotReady
	}
	var coverage struct {
		Characters *int `json:"characters"`
	}
	if err = json.Unmarshal(raw, &coverage); err != nil {
		return nil, err
	}
	return coverage.Characters, nil
}

func (c indexClaim) lock(ctx context.Context, tx *sql.Tx) (*int, error) {
	coverage, err := c.checkFile(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	_, hash := c.config()
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT config FROM interview_indexes WHERE id=? AND user_id=? AND attachment_id=? AND result_version=?
 AND config_hash=? AND status='building' AND generation=? AND lease_token=? AND lease_until>UNIX_TIMESTAMP() FOR UPDATE`,
		c.ID, c.Owner, c.Attachment, c.Version, hash, c.Generation, c.Token).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errIndexNotReady
	}
	if err != nil {
		return nil, err
	}
	var stored indexProfile
	if json.Unmarshal(raw, &stored) != nil || stored != c.Profile {
		return nil, errIndexIntegrity
	}
	return coverage, nil
}

// Each batch owns a short transaction. No provider call is made under a lock.
func (c indexClaim) stage(ctx context.Context, db *sql.DB, batch []indexedChunk) error {
	if len(batch) == 0 || len(batch) > 64 {
		return errIndexIntegrity
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = c.lock(ctx, tx); err != nil {
		return err
	}
	for _, row := range batch {
		if row.Ordinal < 0 || row.Ordinal >= c.Profile.MaxChunks || len(row.Sources) != 1 || row.TextHash != projectDigest(row.Text) || len(row.Text) > c.Profile.InputBytes {
			return errIndexIntegrity
		}
		v, err := encodeIndexVector(row.Vector, c.Profile.Dimensions)
		if err != nil {
			return err
		}
		sources, err := json.Marshal(row.Sources)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO interview_index_chunks(index_id,ordinal,text,text_hash,sources,vector_data) VALUES(?,?,?,?,?,?)`, c.ID, row.Ordinal, row.Text, row.TextHash, sources, v)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Hash one typed row at a time to avoid hashing MySQL's JSON formatting.
func indexManifest(chunks []indexedChunk) (string, error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for i := range chunks {
		if err := enc.Encode(chunks[i]); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func loadIndexRows(ctx context.Context, tx *sql.Tx, id string, p indexProfile, count int, hash string) ([]indexedChunk, error) {
	if count < 1 || count > p.MaxChunks || count > 2048 {
		return nil, errIndexIntegrity
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,text,text_hash,sources,vector_data FROM interview_index_chunks WHERE index_id=? ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	chunks := make([]indexedChunk, 0, count)
	for rows.Next() {
		var row indexedChunk
		var sources, data []byte
		if err = rows.Scan(&row.Ordinal, &row.Text, &row.TextHash, &sources, &data); err != nil {
			return nil, err
		}
		if len(chunks) >= count || row.Ordinal != len(chunks) || projectDigest(row.Text) != row.TextHash || json.Unmarshal(sources, &row.Sources) != nil || len(row.Sources) != 1 {
			return nil, errIndexIntegrity
		}
		row.Vector, err = decodeIndexVector(data, p.Dimensions)
		if err != nil {
			return nil, errIndexIntegrity
		}
		chunks = append(chunks, row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	got, err := indexManifest(chunks)
	if err != nil || len(chunks) != count || got != hash {
		return nil, errIndexIntegrity
	}
	return chunks, nil
}
