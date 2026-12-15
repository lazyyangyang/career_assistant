package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

type projectQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func snapshotsInstalled(ctx context.Context, q projectQuery) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name IN ('interview_snapshots','interview_materials')`).Scan(&n)
	if err == nil && n == 1 {
		return false, errors.New("incomplete snapshot schema")
	}
	return n == 2, err
}

type projectSelection struct {
	ID       string `json:"attachment_id"`
	Version  int64  `json:"result_version"`
	Accepted *int64 `json:"accepted_partial_version"`
}
type preparation struct {
	Request   string             `json:"client_request_id"`
	Mode      string             `json:"mode"`
	Resume    string             `json:"resume_id"`
	Version   int64              `json:"resume_version"`
	JD        map[string]any     `json:"jd_context"`
	Materials []projectSelection `json:"materials"`
}

func (p preparation) valid() bool {
	if p.Request == "" || utf8.RuneCountInString(p.Request) > 128 || p.Mode != "project" || !validID.MatchString(p.Resume) || p.Version < 1 || len(p.Materials) < 1 || len(p.Materials) > 5 {
		return false
	}
	seen := map[string]bool{}
	for _, m := range p.Materials {
		if !validID.MatchString(m.ID) || seen[m.ID] || m.Version < 1 || m.Accepted != nil && *m.Accepted != m.Version {
			return false
		}
		seen[m.ID] = true
	}
	return true
}

var missingProject = uploadProblem{404, "INTERVIEW_RESOURCE_UNAVAILABLE", "资料不存在"}
var projectUnavailable = uploadProblem{503, "INTERVIEW_DEPENDENCY_UNAVAILABLE", "面试准备服务不可用，请使用同一请求重试"}
var projectModeConflict = uploadProblem{409, "INTERVIEW_MODE_CONFLICT", "资料面试不能通过普通模式继续，请返回准备页面"}

func projectError(w http.ResponseWriter, err error) {
	var p uploadProblem
	if !errors.As(err, &p) {
		p = projectUnavailable
	}
	w.WriteHeader(p.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"detail": map[string]string{"code": p.code, "message": p.message}})
}

func (a authAPI) projectSnapshot(w http.ResponseWriter, r *http.Request, uid string) {
	var input *preparation
	if r.Method == "POST" {
		input = &preparation{Mode: "project"}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		d.UseNumber()
		d.DisallowUnknownFields()
		if d.Decode(input) != nil || d.Decode(new(any)) != io.EOF || !input.valid() {
			failure(w, 422, "面试准备参数无效")
			return
		}
	}
	ctx := r.Context()
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	if input == nil {
		opts.ReadOnly = true
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := a.db.BeginTx(ctx, opts)
	if err != nil {
		projectError(w, err)
		return
	}
	defer tx.Rollback()
	installed, err := snapshotsInstalled(ctx, tx)
	if err != nil || !installed {
		if err == nil && r.PathValue("sid") != "" {
			projectError(w, missingProject)
		} else {
			projectError(w, projectUnavailable)
		}
		return
	}
	request, sid := r.PathValue("request"), r.PathValue("sid")
	if input != nil {
		request = input.Request
		err = input.save(ctx, tx, uid)
		if err != nil {
			projectError(w, err)
			return
		}
	}
	data, err := readSnapshot(ctx, tx, uid, request, sid)
	if err != nil {
		projectError(w, err)
		return
	}
	if err = tx.Commit(); err != nil {
		projectError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(data)
}

func readSnapshot(ctx context.Context, tx *sql.Tx, uid, request, sid string) (map[string]any, error) {
	var id string
	var payload json.RawMessage
	query := "SELECT id,session_id,payload FROM interview_snapshots WHERE user_id=? AND "
	key := request
	if sid != "" {
		if !validID.MatchString(sid) {
			return nil, missingProject
		}
		query += "session_id=?"
		key = sid
	} else {
		query += "client_request_id=?"
	}
	err := tx.QueryRowContext(ctx, query, uid, key).Scan(&id, &sid, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		if request != "" {
			return nil, nil
		}
		return nil, missingProject
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.filename,a.upload_status,a.parse_status,a.deleted_at IS NULL AND a.result_version=m.result_version
 FROM interview_materials m JOIN attachments a ON a.id=m.attachment_id AND a.user_id=? WHERE m.snapshot_id=?`, uid, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	eligible := map[string]bool{}
	for rows.Next() {
		var f fileInfo
		var current bool
		if err = rows.Scan(&f.ID, &f.Name, &f.Upload, &f.Parse, &current); err != nil {
			return nil, err
		}
		eligible[f.ID] = current && f.projectEligible()
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var stored struct {
		Materials []projectSelection `json:"materials"`
	}
	if err = json.Unmarshal(payload, &stored); err != nil {
		return nil, err
	}
	invalid := []string{}
	state := "awaiting_index"
	for _, m := range stored.Materials {
		if !eligible[m.ID] {
			invalid = append(invalid, m.ID)
			state = "invalidated"
		}
	}
	return map[string]any{"id": id, "session_id": sid, "payload": payload, "invalid_material_ids": invalid, "can_start": false, "state": state}, nil
}

func projectDigest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func projectEndpoints() (string, string, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")), "/")
	emb := strings.TrimRight(strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL")), "/")
	if emb == "" && strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY")) == "" {
		emb = base
	}
	for _, s := range []string{base, emb} {
		if s == "" {
			continue
		}
		u, err := url.Parse(s)
		if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || !(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")) {
			return "", "", projectUnavailable
		}
	}
	return base, emb, nil
}

func (p preparation) save(ctx context.Context, tx *sql.Tx, uid string) error {
	// Serialize retries for this owner before looking up the request.
	var owner string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=? FOR UPDATE", uid).Scan(&owner); err != nil {
		return err
	}
	req := p.Request
	// The request ID is the lookup key, not part of the selected content.
	raw, err := json.Marshal(map[string]any{"mode": p.Mode, "resume_id": p.Resume, "resume_version": p.Version, "jd_context": p.JD, "materials": p.Materials})
	if err != nil {
		return err
	}
	hash := projectDigest(string(raw))
	var previous string
	err = tx.QueryRowContext(ctx, "SELECT request_hash FROM interview_snapshots WHERE user_id=? AND client_request_id=? FOR UPDATE", uid, req).Scan(&previous)
	if err == nil {
		if previous != hash {
			return uploadProblem{409, "INTERVIEW_REQUEST_CONFLICT", "请求 ID 已用于另一份确认清单"}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var title, content string
	var version int64
	err = tx.QueryRowContext(ctx, "SELECT version,title,content FROM resumes WHERE id=? AND user_id=? FOR SHARE", p.Resume, uid).Scan(&version, &title, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return missingProject
	}
	if err != nil {
		return err
	}
	if version != p.Version {
		return uploadProblem{409, "INTERVIEW_VERSION_CONFLICT", "简历版本已改变，请重新确认"}
	}
	if strings.TrimSpace(content) == "" {
		return uploadProblem{409, "INTERVIEW_NOT_READY", "简历正文为空"}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	materials := make([]map[string]any, 0, len(p.Materials))
	for _, m := range p.Materials {
		f, err := m.freeze(ctx, tx, uid, now)
		if err != nil {
			return err
		}
		materials = append(materials, f)
	}
	var jd, jdHash any
	if p.JD != nil {
		b, err := json.Marshal(p.JD)
		if err != nil {
			return err
		}
		jd = string(b)
		jdHash = projectDigest(string(b))
	}
	base, embedding, err := projectEndpoints()
	if err != nil {
		return err
	}
	cfg, err := retrievalProfile()
	if err != nil {
		return err
	}
	sid, id := newID(), newID()
	payload, err := json.Marshal(map[string]any{
		"schema_version": "interview-v1", "mode": "project", "user_id": uid, "session_id": sid, "created_at": now,
		"provider_endpoint": base, "embedding_provider_endpoint": embedding, "config": cfg, "config_sha256": projectDigest(string(cfg)),
		"resume":    map[string]any{"id": p.Resume, "title": title, "content": content, "version": version, "sha256": projectDigest(content)},
		"materials": materials, "jd_context": p.JD, "jd_sha256": jdHash,
	})
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO chat_sessions(id,user_id,agent_type,title,resume_id,jd_content) VALUES(?,?,'interview','项目资料面试准备',?,?)`, sid, uid, p.Resume, jd); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO interview_snapshots(id,user_id,session_id,client_request_id,request_hash,payload) VALUES(?,?,?,?,?,?)`, id, uid, sid, req, hash, payload); err != nil {
		return err
	}
	for _, m := range p.Materials {
		if _, err = tx.ExecContext(ctx, "INSERT INTO interview_materials(snapshot_id,attachment_id,result_version) VALUES(?,?,?)", id, m.ID, m.Version); err != nil {
			return err
		}
	}
	return nil
}

func (m projectSelection) freeze(ctx context.Context, tx *sql.Tx, uid, now string) (map[string]any, error) {
	var f fileInfo
	var hash string
	var warnings, coverage json.RawMessage
	err := tx.QueryRowContext(ctx, `SELECT filename,upload_status,parse_status,result_version,sha256,warnings,coverage FROM attachments
 WHERE id=? AND user_id=? AND deleted_at IS NULL FOR UPDATE`, m.ID, uid).Scan(&f.Name, &f.Upload, &f.Parse, &f.Version, &hash, &warnings, &coverage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingProject
	}
	if err != nil {
		return nil, err
	}
	if m.Version != f.Version {
		return nil, uploadProblem{409, "INTERVIEW_VERSION_CONFLICT", "资料解析版本已改变，请重新预览"}
	}
	if !f.projectEligible() {
		return nil, uploadProblem{409, "INTERVIEW_NOT_READY", "请选择已解析的项目资料"}
	}
	if f.Parse == "partial" && m.Accepted == nil {
		return nil, uploadProblem{409, "INTERVIEW_PARTIAL_NOT_ACCEPTED", "请确认当前版本的部分解析结果"}
	}
	var at any
	if m.Accepted != nil {
		at = now
	}
	return map[string]any{"attachment_id": m.ID, "filename": f.Name, "result_version": m.Version, "sha256": hash, "warnings": warnings, "coverage": coverage, "accepted_partial_version": m.Accepted, "accepted_partial_at": at}, nil
}
