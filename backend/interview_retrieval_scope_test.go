package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func checkRetrievalScope(t *testing.T, db *sql.DB, uid, other string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, err := db.Exec(q, args...); must(err) }
	var calls atomic.Int32
	var change atomic.Bool
	var target string
	client := testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if change.Load() {
			if _, e := db.Exec("UPDATE attachments SET result_version=2 WHERE id=?", target); e != nil {
				t.Error(e)
			}
		}
		w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2,3]}]}`))
	})
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "true")
	t.Setenv("INTERVIEW_INDEX_ENABLED", "true")
	rid, first, second, outside := newID(), newID(), newID(), newID()
	exec("INSERT INTO resumes(id,user_id,version,title,content) VALUES(?,?,1,'标题','原始简历')", rid, uid)
	for _, id := range []string{first, second, outside} {
		exec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage)
 VALUES(?,?,'项目.md',32,?,'uploaded','ready',1,JSON_ARRAY(),JSON_OBJECT('characters',32))`, id, uid, testDigest(id))
		exec(`INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,text,token_estimate,warnings)
 VALUES(?,?,1,0,?,32,JSON_ARRAY())`, newID(), id, id)
	}
	exec("UPDATE attachments SET parse_status='partial' WHERE id=?", second)
	version := int64(1)
	p := preparation{Request: "scope", Mode: "project", Resume: rid, Version: 1, JD: map[string]any{"role": "Go"},
		Materials: []projectSelection{{ID: first, Version: 1}, {ID: second, Version: 1, Accepted: &version}}}
	tx, err := db.Begin()
	must(err)
	defer tx.Rollback()
	must(p.save(ctx, tx, uid))
	must(tx.Commit())
	var sid, snapshot string
	var original []byte
	must(db.QueryRow("SELECT id,session_id,payload FROM interview_snapshots WHERE user_id=?", uid).Scan(&snapshot, &sid, &original))
	exec("UPDATE resumes SET content='新简历' WHERE id=?", rid)
	deny := func(owner, session string, ids []string, status int, code string) {
		t.Helper()
		scope, rows, e := loadRetrievalScope(ctx, db, owner, session, ids)
		var problem uploadProblem
		if scope != nil || rows != nil || !errors.As(e, &problem) || problem.status != status || problem.code != code {
			t.Fatal("unexpected scope result", e, code)
		}
	}
	scope, rows, err := loadRetrievalScope(ctx, db, uid, sid, nil)
	must(err)
	if len(rows) != 0 || len(scope.Selected) != 0 || scope.SnapshotID != snapshot || scope.Snapshot.Resume.Content != "原始简历" {
		t.Fatal("unexpected empty selection or live resume")
	}
	var jd map[string]string
	must(json.Unmarshal(scope.Snapshot.JD, &jd))
	if jd["role"] != "Go" {
		t.Fatal("missing frozen job")
	}
	deny(other, sid, nil, 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	deny(uid, newID(), nil, 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	deny(uid, sid, []string{first, outside}, 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	deny(uid, sid, []string{first, first}, 422, "INTERVIEW_SELECTION_INVALID")
	deny(uid, sid, []string{first}, 409, "INTERVIEW_INDEX_NOT_READY")
	if calls.Load() != 0 {
		t.Fatal("provider invoked before validation")
	}

	worker, err := loadIndexWorker(ctx, db)
	must(err)
	build := func(id string) string {
		t.Helper()
		tx, e := db.Begin()
		must(e)
		defer tx.Rollback()
		key := indexKey{uid, id, 1, client.profile}
		index, e := key.insert(ctx, tx)
		must(e)
		must(tx.Commit())
		job, e := worker.claim(ctx)
		must(e)
		if job == nil || job.ID != index {
			t.Fatal("claim")
		}
		must(worker.process(ctx, *job))
		return index
	}
	a := build(first)
	deny(uid, sid, []string{first, second}, 409, "INTERVIEW_INDEX_NOT_READY")
	_, rows, err = loadRetrievalScope(ctx, db, uid, sid, []string{first})
	must(err)
	if len(rows) != 1 || rows[0].IndexID != a || rows[0].Blocks[0].Text != first {
		t.Fatal("wrong subset")
	}
	b := build(second)
	_, rows, err = loadRetrievalScope(ctx, db, uid, sid, []string{second, first})
	must(err)
	if len(rows) != 2 || rows[0].IndexID != b || rows[1].IndexID != a || rows[0].Material.Filename != "项目.md" {
		t.Fatal("wrong source order")
	}

	skip, e := retrieveInterviewBlocks(ctx, db, uid, sid, nil, "")
	must(e)
	if skip.State != "retrieval_skipped_clarification" {
		t.Fatal(skip.State)
	}
	for _, tc := range []struct{ id, query, code string }{
		{outside, "query", "INTERVIEW_RESOURCE_UNAVAILABLE"},
		{first, strings.Repeat("中", 5334), "INTERVIEW_QUERY_TOO_LARGE"},
	} {
		result, e := retrieveInterviewBlocks(ctx, db, uid, sid, []string{tc.id}, tc.query)
		var problem uploadProblem
		if result != nil || !errors.As(e, &problem) || problem.code != tc.code || calls.Load() != 2 {
			t.Fatal(e)
		}
	}
	ranked, e := retrieveInterviewBlocks(ctx, db, uid, sid, []string{second, first}, "项目职责")
	must(e)
	if len(ranked.Selected) != 2 || ranked.Selected[0].Attachment != min(first, second) || ranked.Selected[1].Score != 1 {
		t.Fatal("unexpected ranking")
	}
	target = second
	change.Store(true)
	stale, e := retrieveInterviewBlocks(ctx, db, uid, sid, []string{first}, "项目职责")
	change.Store(false)
	if stale != nil || !errors.Is(e, retrievalVersionConflict) {
		t.Fatal("stale retrieval", e)
	}
	exec("UPDATE attachments SET result_version=1 WHERE id=?", second)
	check := func(code string) { t.Helper(); deny(uid, sid, []string{first}, 409, code) }
	for name, value := range map[string]string{
		"INTERVIEW_PROJECT_ENABLED": "false", "INTERVIEW_INDEX_ENABLED": "false",
		"EMBEDDING_API_KEY": "", "OPENAI_BASE_URL": "https://other.example.org/v1",
		"EMBEDDING_BASE_URL":  "https://changed.example.org/v1",
		"INTERVIEW_RETRIEVAL": `{"embedding_model":"test","embedding_dimensions":3,"embedding_batch_size":2,"chunk_characters":128,"timeout_seconds":4,"top_k":6}`,
	} {
		old := os.Getenv(name)
		t.Setenv(name, value)
		check("INTERVIEW_CONFIG_CHANGED")
		t.Setenv(name, old)
	}
	for _, path := range []string{"$.provider_endpoint", "$.embedding_provider_endpoint", "$.materials[1].accepted_partial_version"} {
		exec("UPDATE interview_snapshots SET payload=JSON_REMOVE(payload,?) WHERE id=?", path, snapshot)
		if path == "$.materials[1].accepted_partial_version" {
			check("INTERVIEW_PARTIAL_NOT_ACCEPTED")
		} else {
			check("INTERVIEW_CONFIG_CHANGED")
		}
		exec("UPDATE interview_snapshots SET payload=? WHERE id=?", string(original), snapshot)
	}
	exec("UPDATE attachments SET sha256=? WHERE id=?", testDigest("other"), second)
	check("INTERVIEW_VERSION_CONFLICT")
	exec("UPDATE attachments SET sha256=?,result_version=2 WHERE id=?", testDigest(second), second)
	check("INTERVIEW_VERSION_CONFLICT")
	exec("UPDATE attachments SET result_version=1,deleted_at=UNIX_TIMESTAMP() WHERE id=?", second)
	check("INTERVIEW_VERSION_CONFLICT")
	exec("UPDATE attachments SET deleted_at=NULL WHERE id=?", second)
	exec("UPDATE interview_materials SET result_version=2 WHERE snapshot_id=? AND attachment_id=?", snapshot, second)
	check("INTERVIEW_VERSION_CONFLICT")
	exec("UPDATE interview_materials SET result_version=1 WHERE snapshot_id=? AND attachment_id=?", snapshot, second)
	exec("UPDATE interview_index_chunks SET text='tampered' WHERE index_id=?", a)
	check("INTERVIEW_INDEX_NOT_READY")
	exec("UPDATE chat_sessions SET status='completed' WHERE id=?", sid)
	check("INTERVIEW_SESSION_COMPLETED")
	history, e := db.Begin()
	must(e)
	defer history.Rollback()
	view, e := readSnapshot(ctx, history, uid, "", sid)
	must(e)
	if view["id"] != snapshot || calls.Load() != 4 {
		t.Fatal("history unavailable or unexpected provider request")
	}
}
