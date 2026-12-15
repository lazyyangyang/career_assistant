package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSnapshotSettings(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "https://example.org/v1?key=hidden")
	if _, _, err := projectEndpoints(); err == nil {
		t.Fatal("query leaked")
	}
	for _, raw := range []string{`{"api_key":"hidden"}`, `{"embedding_dimensions":4097}`, `{"top_k":0}`} {
		t.Setenv("INTERVIEW_RETRIEVAL", raw)
		if _, err := retrievalProfile(); err == nil {
			t.Fatal("invalid profile")
		}
	}
}

func checkSnapshots(t *testing.T, db *sql.DB, c authConfig, files *attachments, uid, token, other string) {
	t.Helper()
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "true")
	t.Setenv("INTERVIEW_RETRIEVAL", `{"model":"m","embedding_dimensions":1024}`)
	t.Setenv("OPENAI_BASE_URL", "https://example.org/v1/")
	t.Setenv("EMBEDDING_BASE_URL", "https://embed.example.org/v1/")
	t.Setenv("EMBEDDING_API_KEY", "never-copy-this")
	h := appRoutes(db, c, runConfig{}, files)
	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int, want string) string {
		t.Helper()
		s := w.Body.String()
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(s, want) || strings.Contains(s, "never-copy-this") {
			t.Fatal(status, want, w.Code, s)
		}
		return s
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	aid, rid := newID(), newID()
	const submit = "interviews/preparations"
	const lookup = submit + "/by-request/first"
	body := `{"client_request_id":"first","resume_id":"` + rid + `","resume_version":1,"jd_context":{"岗位":"Go"},"materials":[{"attachment_id":"` + aid + `","result_version":2,"accepted_partial_version":2}]}`
	check(call("POST", submit, token, body), 503, "INTERVIEW_DEPENDENCY_UNAVAILABLE")
	migration, err := os.ReadFile("migrations/007_interview_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range strings.Split(string(migration), ";") {
		if strings.TrimSpace(q) != "" {
			exec(q)
		}
	}
	check(call("GET", "interviews/capabilities", token, ""), 200, `"preparation_enabled":true`)
	t.Setenv("INTERVIEW_RETRIEVAL", `{"top_k":0}`)
	check(call("GET", "interviews/capabilities", token, ""), 200, `"preparation_enabled":false`)
	t.Setenv("INTERVIEW_RETRIEVAL", `{"model":"m","embedding_dimensions":1024}`)
	exec("INSERT INTO resumes(id,user_id,version,title,content) VALUES(?,?,1,'简历','原始内容')", rid, uid)
	exec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage,updated_at)
 VALUES(?,?,'项目.md',1,?,'uploaded','partial',2,JSON_ARRAY(),JSON_OBJECT(),'2020-01-01')`, aid, uid, testDigest("x"))
	exec(`INSERT INTO attachment_uploads(id,attachment_id,user_id,client_upload_id,chunk_size,chunk_count,expires_at,reserved_bytes,state)
 VALUES(?,?,?,'doc',1,1,1,0,'uploaded')`, newID(), aid, uid)
	check(call("POST", submit, other, body), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call("POST", submit, token, strings.Replace(body, `,"accepted_partial_version":2`, "", 1)), 409, "INTERVIEW_PARTIAL_NOT_ACCEPTED")
	check(call("POST", submit, token, strings.Replace(body, `"resume_version":1`, `"resume_version":2`, 1)), 409, "INTERVIEW_VERSION_CONFLICT")
	check(call("POST", submit, token, strings.Replace(body, `"accepted_partial_version":2`, `"accepted_partial_version":1`, 1)), 422, "")
	check(call("POST", submit, token, strings.Replace(body, aid, newID(), 1)), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call("GET", lookup, token, ""), 200, "null")
	results := make(chan *httptest.ResponseRecorder, 4)
	for range 4 {
		go func() { results <- call("POST", submit, token, body) }()
	}
	session := func(s string) string {
		t.Helper()
		var data struct {
			SID string `json:"session_id"`
		}
		if json.Unmarshal([]byte(s), &data) != nil || data.SID == "" {
			t.Fatal(s)
		}
		return data.SID
	}
	sid := ""
	for range 4 {
		got := session(check(<-results, 200, "awaiting_index"))
		if sid != "" && got != sid {
			t.Fatal("duplicate sessions")
		}
		sid = got
	}
	path := "interviews/" + sid + "/snapshot"
	check(call("GET", path, other, ""), 404, "INTERVIEW_RESOURCE_UNAVAILABLE")
	check(call("GET", lookup, other, ""), 200, "null")
	check(call("POST", submit, token, strings.Replace(body, "Go", "Java", 1)), 409, "INTERVIEW_REQUEST_CONFLICT")
	exec("UPDATE resumes SET content='修改内容' WHERE id=?", rid)
	check(call("GET", lookup, token, ""), 200, "原始内容")
	sid2 := session(check(call("POST", submit, token, strings.Replace(body, "first", "next", 1)), 200, "修改内容"))
	file := "attachments/" + aid
	sessions := check(call("GET", file+"/sessions", token, ""), 200, sid)
	if !strings.Contains(sessions, sid2) {
		t.Fatal(sessions)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = beginChatTurn(t.Context(), tx, uid, chatInput{Agent: "interview", SessionID: sid, Content: "普通"})
	tx.Rollback()
	if !errors.Is(err, projectModeConflict) {
		t.Fatal(err)
	}
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "false")
	h = appRoutes(db, c, runConfig{}, files)
	check(call("POST", submit, token, body), 503, "INTERVIEW_PROJECT_DISABLED")
	check(call("GET", path, token, ""), 200, "原始内容")
	check(call("DELETE", "chat/sessions/"+sid2, token, ""), 204, "")
	check(call("DELETE", file, token, ""), 409, "")
	report := cleanupReport{Execute: true}
	if err = report.cleanOne(t.Context(), db, files.store.root, aid, time.Now().Unix(), files.limits); err != nil || report.Expired != 0 {
		t.Fatal(err, report)
	}
	exec("UPDATE attachments SET result_version=3,updated_at='2020-01-01' WHERE id=?", aid)
	check(call("GET", path, token, ""), 200, "invalidated")
	check(call("DELETE", "chat/sessions/"+sid, token, ""), 204, "")
	check(call("GET", lookup, token, ""), 200, "null")
	var renewed bool
	if err = db.QueryRow("SELECT updated_at>'2020-01-01' FROM attachments WHERE id=?", aid).Scan(&renewed); err != nil || !renewed {
		t.Fatal("retention", err)
	}
	check(call("GET", file, token, ""), 200, `"delete"`)
}
