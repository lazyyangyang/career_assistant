package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func checkIndexAPI(t *testing.T, db *sql.DB, c authConfig, uid, token, other string) {
	ctx := t.Context()
	var calls atomic.Int32
	testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Write([]byte(`{"data":[{"index":0,"embedding":[0,0,0]}]}`))
			return
		}
		w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2,3]}]}`))
	})
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "true")
	t.Setenv("INTERVIEW_INDEX_ENABLED", "true")
	h := appRoutes(db, c, runConfig{}, nil)
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, e := db.Exec(q, args...); must(e) }
	aid := newID()
	exec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage)
 VALUES(?,?,'项目.md',6,?,'uploaded','partial',3,JSON_ARRAY(),JSON_OBJECT('characters',2))`, aid, uid, testDigest("正文"))
	exec(`INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,text,token_estimate,warnings)
 VALUES(?,?,3,0,'正文',2,JSON_ARRAY())`, newID(), aid)
	base := "/api/interviews/materials"
	path := base + "/" + aid + "/index"
	retry := path + "/retry"
	const body = `{"result_version":3,"accepted_partial_version":3}`
	call := func(url, key, content string) *httptest.ResponseRecorder {
		method := "GET"
		if content != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, url, strings.NewReader(content))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int, want string) map[string]any {
		t.Helper()
		var out map[string]any
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), want) || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("want %d %s, got %d %s", status, want, w.Code, w.Body)
		}
		return out
	}
	item := func() map[string]any {
		return check(call(base, token, ""), 200, aid)["items"].([]any)[0].(map[string]any)
	}
	check(call(path, "", ""), 401, "")
	check(call(retry, "", body), 401, "")
	check(call(path, other, ""), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call(retry, other, body), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call(path, token, ""), 200, "not_built")
	for _, bad := range []string{`{}`, `{"result_version":0}`, `{"result_version":3,"accepted_partial_version":0}`, `{"result_version":3,"extra":1}`, body + "{}"} {
		check(call(retry, token, bad), 422, "")
	}
	check(call(retry, token, `{"result_version":2}`), 409, "INTERVIEW_VERSION_CONFLICT")
	for _, s := range []string{`{"result_version":3,"accepted_partial_version":null}`, `{"result_version":3,"accepted_partial_version":2}`} {
		check(call(retry, token, s), 409, "INTERVIEW_PARTIAL_NOT_ACCEPTED")
	}
	exec("UPDATE attachments SET parse_status='processing' WHERE id=?", aid)
	check(call(retry, token, body), 409, "INTERVIEW_NOT_READY")
	exec("UPDATE attachments SET parse_status='partial' WHERE id=?", aid)
	submit := func() string {
		results := make(chan *httptest.ResponseRecorder, 8)
		for range 8 {
			go func() { results <- call(retry, token, body) }()
		}
		id := ""
		for range 8 {
			row := check(<-results, 200, "queued")
			got := row["id"].(string)
			if (id != "" && got != id) || row["attempt"] != float64(0) || row["error_code"] != nil || row["chunk_count"] != float64(0) {
				t.Fatal(row)
			}
			id = got
		}
		return id
	}
	id := submit()
	if calls.Load() != 0 || item()["index_status"] != "queued" {
		t.Fatal("admission must not call provider")
	}
	worker, e := loadIndexWorker(ctx, db)
	must(e)
	run := func() {
		claim, e := worker.claim(ctx)
		must(e)
		if claim == nil || claim.ID != id {
			t.Fatal("missing job")
		}
		row := check(call(retry, token, body), 200, "building")
		if row["id"] != id || row["attempt"] != float64(1) {
			t.Fatal(row)
		}
		must(worker.process(ctx, *claim))
	}
	run()
	if v := item(); v["index_status"] != "failed" || v["index_error"] != "EMBEDDING_VECTOR_INVALID" || v["can_build_index"] != true {
		t.Fatal(v)
	}
	if submit() != id {
		t.Fatal("retry changed index id")
	}
	var generation int
	must(db.QueryRow("SELECT generation FROM interview_indexes WHERE id=?", id).Scan(&generation))
	if generation != 2 {
		t.Fatal("repeated reset", generation)
	}
	run()
	for _, row := range []map[string]any{check(call(path, token, ""), 200, "ready"), check(call(retry, token, body), 200, "ready")} {
		if row["id"] != id || row["chunk_count"] != float64(1) || row["result_version"] != float64(3) {
			t.Fatal(row)
		}
	}
	if v := item(); v["index_status"] != "ready" || v["can_start"] != false || v["index_error"] != nil || calls.Load() != 2 {
		t.Fatal(v)
	}
	t.Setenv("INTERVIEW_INDEX_ENABLED", "false")
	h = appRoutes(db, c, runConfig{}, nil)
	check(call(path, token, ""), 200, "ready")
	check(call(retry, token, body), 503, "INTERVIEW_INDEX_UNAVAILABLE")
	if v := item(); v["index_status"] != "ready" || v["can_build_index"] != false {
		t.Fatal(v)
	}
	t.Setenv("INTERVIEW_INDEX_ENABLED", "true")
	t.Setenv("EMBEDDING_API_KEY", "")
	h = appRoutes(db, c, runConfig{}, nil)
	check(call(retry, token, body), 503, "INTERVIEW_INDEX_UNAVAILABLE")
	t.Setenv("EMBEDDING_API_KEY", "vector-test")
	t.Setenv("INTERVIEW_RETRIEVAL", `{"embedding_model":"different","embedding_dimensions":3}`)
	h = appRoutes(db, c, runConfig{}, nil)
	if v := check(call(path, token, ""), 200, "stale"); v["id"] != nil {
		t.Fatal(v)
	}
	if item()["index_status"] != "stale" || submit() == id {
		t.Fatal("wrong profile reused")
	}
	exec("UPDATE attachments SET result_version=4 WHERE id=?", aid)
	check(call(path, token, ""), 200, "stale")
	check(call(retry, token, body), 409, "INTERVIEW_VERSION_CONFLICT")
	exec("UPDATE attachments SET deleted_at=UNIX_TIMESTAMP() WHERE id=?", aid)
	check(call(path, token, ""), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call(retry, token, body), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
}
