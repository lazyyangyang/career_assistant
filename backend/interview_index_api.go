package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
)

var indexUnavailable = uploadProblem{503, "INTERVIEW_INDEX_UNAVAILABLE", "索引开关、向量服务、模型、维数或迁移尚未准备"}

type indexAPI struct {
	db      *sql.DB
	profile indexProfile
	enabled bool
}

func newIndexAPI(db *sql.DB, project bool) indexAPI {
	// Historical status remains readable when admission is disabled.
	profile, _ := currentIndexProfile()
	enabled, _ := strconv.ParseBool(os.Getenv("INTERVIEW_INDEX_ENABLED"))
	api := indexAPI{db: db, profile: profile}
	if project && enabled {
		client, err := loadEmbeddingClient()
		api.enabled = err == nil && client.profile == profile
	}
	return api
}

type indexRequest struct {
	Version  int64  `json:"result_version"`
	Accepted *int64 `json:"accepted_partial_version"`
}

type materialRow struct {
	fileInfo
	warnings, coverage json.RawMessage
	indexID            *string
	state              string
	code               *string
	attempt, count     int
}

// Both the paginated list and the single-item view use the same versioned join.
// No vector or document text is needed to report publication status.
func (api indexAPI) materialQuery(installed bool, uid string) (string, []any) {
	const fields = `SELECT a.id,a.filename,a.result_version,a.upload_status,a.parse_status,a.warnings,a.coverage,`
	const owned = ` WHERE a.user_id=? AND a.deleted_at IS NULL`
	if !installed {
		return fields + `NULL,'not_built',NULL,0,0 FROM attachments a` + owned, []any{uid}
	}
	_, hash := (indexKey{Profile: api.profile}).config()
	return fields + `i.id,COALESCE(i.status,IF(EXISTS(SELECT 1 FROM interview_indexes prev
 WHERE prev.user_id=a.user_id AND prev.attachment_id=a.id),'stale','not_built')),
 i.error_code,COALESCE(i.attempt,0),COALESCE(i.chunk_count,0)
 FROM attachments a LEFT JOIN interview_indexes i ON i.user_id=a.user_id AND i.attachment_id=a.id
 AND i.result_version=a.result_version AND i.config_hash=?` + owned, []any{hash, uid}
}

func (m *materialRow) scan(row interface{ Scan(...any) error }) error {
	err := row.Scan(&m.ID, &m.Name, &m.Version, &m.Upload, &m.Parse, &m.warnings, &m.coverage,
		&m.indexID, &m.state, &m.code, &m.attempt, &m.count)
	if err != nil {
		return err
	}
	if m.indexID != nil && !m.projectEligible() {
		m.state = "stale"
	}
	if m.state != "ready" {
		m.count = 0
	}
	return nil
}

func (m materialRow) status(installed bool) map[string]any {
	result := map[string]any{"id": m.indexID, "status": m.state}
	if !installed {
		result["reason"] = "索引数据库尚未准备"
		return result
	}
	result["error_code"] = m.code
	if m.indexID != nil {
		result["attempt"] = m.attempt
		result["result_version"] = m.Version
		result["chunk_count"] = m.count
	}
	return result
}

func (api indexAPI) handle(w http.ResponseWriter, r *http.Request, uid string) {
	var input *indexRequest
	if r.Method == http.MethodPost {
		input = &indexRequest{}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(input) != nil || dec.Decode(new(any)) != io.EOF || input.Version < 1 || input.Accepted != nil && *input.Accepted < 1 {
			failure(w, 422, "索引请求参数无效")
			return
		}
	}
	result, err := api.lookup(r.Context(), uid, r.PathValue("attachment"), input)
	if err != nil {
		var p uploadProblem
		if !errors.As(err, &p) {
			p = uploadProblem{503, "INTERVIEW_INDEX_UNAVAILABLE", "索引数据库暂不可用，请稍后重试"}
		}
		projectError(w, p)
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

func (api indexAPI) lookup(ctx context.Context, uid, aid string, input *indexRequest) (map[string]any, error) {
	if !validID.MatchString(aid) {
		return nil, missingProject
	}
	tx, err := api.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: input == nil, Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	installed, err := indexTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	q, args := api.materialQuery(installed, uid)
	q += " AND a.id=?"
	// Lock the owner-scoped attachment even when no index exists yet. Concurrent
	// submissions then observe the first insert or reset instead of duplicating it.
	if input != nil {
		q += " FOR UPDATE"
	}
	var m materialRow
	err = m.scan(tx.QueryRowContext(ctx, q, append(args, aid)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingProject
	}
	if err != nil {
		return nil, err
	}
	if input != nil {
		if !installed || !api.enabled {
			return nil, indexUnavailable
		}
		if err = api.enqueue(ctx, tx, uid, &m, *input); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return m.status(installed), nil
}

func (api indexAPI) enqueue(ctx context.Context, tx *sql.Tx, uid string, m *materialRow, input indexRequest) error {
	if m.Version != input.Version {
		return uploadProblem{409, "INTERVIEW_VERSION_CONFLICT", "解析版本已变化"}
	}
	if !m.projectEligible() {
		return uploadProblem{409, "INTERVIEW_NOT_READY", "资料解析尚未就绪"}
	}
	if m.Parse == "partial" && (input.Accepted == nil || *input.Accepted != m.Version) {
		return uploadProblem{409, "INTERVIEW_PARTIAL_NOT_ACCEPTED", "请先确认当前版本的部分解析结果"}
	}
	key := indexKey{uid, m.ID, m.Version, api.profile}
	switch {
	case m.indexID == nil:
		id, err := key.insert(ctx, tx)
		if err != nil {
			return err
		}
		m.indexID = &id
	case m.state == "failed" || m.state == "stale":
		if _, err := tx.ExecContext(ctx, "DELETE FROM interview_index_chunks WHERE index_id=?", *m.indexID); err != nil {
			return err
		}
		config, _ := key.config()
		_, err := tx.ExecContext(ctx, `UPDATE interview_indexes SET status='queued',attempt=0,generation=generation+1,
 config=?,error_code=NULL,lease_token=NULL,lease_until=NULL,content_hash=NULL,manifest_hash=NULL,chunk_count=0
 WHERE id=? AND user_id=?`, config, *m.indexID, uid)
		if err != nil {
			return err
		}
	default:
		return nil
	}
	m.state, m.attempt, m.count, m.code = "queued", 0, 0, nil
	return nil
}
