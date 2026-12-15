package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
)

var (
	retrievalConfigChanged   = uploadProblem{409, "INTERVIEW_CONFIG_CHANGED", "资料确认时的配置已改变，请新建准备"}
	retrievalVersionConflict = uploadProblem{409, "INTERVIEW_VERSION_CONFLICT", "资料版本已失效"}
	retrievalIndexPending    = uploadProblem{409, "INTERVIEW_INDEX_NOT_READY", "索引尚未完整发布或完整性校验失败"}
)

type frozenMaterial struct {
	projectSelection
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
}

type retrievalSnapshot struct {
	Schema    string           `json:"schema_version"`
	Mode      string           `json:"mode"`
	Owner     string           `json:"user_id"`
	Session   string           `json:"session_id"`
	Provider  *string          `json:"provider_endpoint"`
	Embedding *string          `json:"embedding_provider_endpoint"`
	Config    map[string]any   `json:"config"`
	Materials []frozenMaterial `json:"materials"`
	Resume    struct {
		Content string `json:"content"`
		SHA256  string `json:"sha256"`
	} `json:"resume"`
	JD json.RawMessage `json:"jd_context"`
}

type retrievalScope struct {
	SnapshotID string
	Snapshot   retrievalSnapshot
	Profile    indexProfile
	Selected   []frozenMaterial
}

type retrievalIndex struct {
	Material frozenMaterial
	IndexID  string
	Blocks   []indexedChunk
}

// Compare decoded values: MySQL JSON may reorder keys and change whitespace.
// Missing endpoint fields on legacy snapshots must not silently inherit defaults.
func (s retrievalSnapshot) checkProfile() (indexProfile, error) {
	project, _ := strconv.ParseBool(os.Getenv("INTERVIEW_PROJECT_ENABLED"))
	indexes, _ := strconv.ParseBool(os.Getenv("INTERVIEW_INDEX_ENABLED"))
	if !project || !indexes || s.Provider == nil || s.Embedding == nil {
		return indexProfile{}, retrievalConfigChanged
	}
	base, embedding, err := projectEndpoints()
	if err != nil || base != *s.Provider || embedding != *s.Embedding {
		return indexProfile{}, retrievalConfigChanged
	}
	raw, err := retrievalProfile()
	var current map[string]any
	if err != nil || json.Unmarshal(raw, &current) != nil || !reflect.DeepEqual(current, s.Config) {
		return indexProfile{}, retrievalConfigChanged
	}
	client, err := loadEmbeddingClient()
	if err != nil {
		return indexProfile{}, retrievalConfigChanged
	}
	return client.profile, nil
}

type linkedMaterial struct {
	version int64
	digest  string
	partial bool
}

// A usable source must still match both the relational link and the attachment.
func linkedMaterials(ctx context.Context, tx *sql.Tx, uid, id string) (map[string]linkedMaterial, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.filename,a.upload_status,a.parse_status,a.result_version,a.sha256
 FROM interview_materials m JOIN attachments a ON a.id=m.attachment_id AND a.result_version=m.result_version
 WHERE m.snapshot_id=? AND a.user_id=? AND a.deleted_at IS NULL`, id, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := map[string]linkedMaterial{}
	for rows.Next() {
		var f fileInfo
		var digest string
		if err = rows.Scan(&f.ID, &f.Name, &f.Upload, &f.Parse, &f.Version, &digest); err != nil {
			return nil, err
		}
		if f.projectEligible() {
			links[f.ID] = linkedMaterial{f.Version, digest, f.Parse == "partial"}
		}
	}
	return links, rows.Err()
}

func (m frozenMaterial) matches(link linkedMaterial) bool {
	return m.Version > 0 && link.version == m.Version && link.digest == m.SHA256
}

// Validate the entire frozen selection, even when this turn requests a subset.
// An empty selection is for a non-retrieval turn, never an implicit "all".
func validateRetrievalScope(ctx context.Context, tx *sql.Tx, uid, sid string, ids []string) (*retrievalScope, error) {
	if !validID.MatchString(uid) || !validID.MatchString(sid) {
		return nil, missingProject
	}
	var scope retrievalScope
	var raw []byte
	var status string
	err := tx.QueryRowContext(ctx, `SELECT p.id,p.payload,s.status FROM interview_snapshots p
 JOIN chat_sessions s ON s.id=p.session_id AND s.user_id=p.user_id
 WHERE p.user_id=? AND p.session_id=? AND s.agent_type='interview'`, uid, sid).Scan(&scope.SnapshotID, &raw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingProject
	}
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, uploadProblem{409, "INTERVIEW_SESSION_COMPLETED", "面试会话已结束"}
	}
	s := &scope.Snapshot
	if json.Unmarshal(raw, s) != nil || s.Owner != uid || s.Session != sid || s.Mode != "project" || s.Schema != "interview-v1" {
		return nil, missingProject
	}
	if scope.Profile, err = s.checkProfile(); err != nil {
		return nil, err
	}
	if s.Resume.Content == "" || projectDigest(s.Resume.Content) != s.Resume.SHA256 || len(s.Materials) < 1 || len(s.Materials) > 5 {
		return nil, retrievalVersionConflict
	}
	links, err := linkedMaterials(ctx, tx, uid, scope.SnapshotID)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]frozenMaterial, len(s.Materials))
	for _, m := range s.Materials {
		link := links[m.ID]
		if _, duplicate := allowed[m.ID]; duplicate || !m.matches(link) {
			return nil, retrievalVersionConflict
		}
		if link.partial && (m.Accepted == nil || *m.Accepted != m.Version) {
			return nil, uploadProblem{409, "INTERVIEW_PARTIAL_NOT_ACCEPTED", "部分解析版本未确认"}
		}
		allowed[m.ID] = m
	}
	if len(ids) > 5 {
		return nil, uploadProblem{422, "INTERVIEW_SELECTION_INVALID", "最多选择五份资料"}
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return nil, uploadProblem{422, "INTERVIEW_SELECTION_INVALID", "项目资料不可重复"}
		}
		m, ok := allowed[id]
		if !ok {
			return nil, missingProject
		}
		seen[id] = true
		scope.Selected = append(scope.Selected, m)
	}
	return &scope, nil
}

// Resolve the whitelist and the published blocks in one consistent read.
// No transaction survives this call, including on a partial failure.
func loadRetrievalScope(ctx context.Context, db *sql.DB, uid, sid string, ids []string) (*retrievalScope, []retrievalIndex, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	scope, err := validateRetrievalScope(ctx, tx, uid, sid, ids)
	if err != nil {
		return nil, nil, err
	}
	if len(scope.Selected) > 0 {
		ok, err := indexTables(ctx, tx)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, retrievalIndexPending
		}
	}
	var indexes []retrievalIndex
	for _, m := range scope.Selected {
		key := indexKey{uid, m.ID, m.Version, scope.Profile}
		id, blocks, err := key.readReadyTx(ctx, tx)
		if errors.Is(err, errIndexNotReady) || errors.Is(err, errIndexIntegrity) {
			return nil, nil, retrievalIndexPending
		}
		if err != nil {
			return nil, nil, err
		}
		indexes = append(indexes, retrievalIndex{m, id, blocks})
	}
	return scope, indexes, nil
}
