package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRunContract(t *testing.T) {
	for _, s := range []string{
		`{"client_request_id":"x","content":" "}`,
		`{"client_request_id":"x","content":"q","mode":"followup"}`,
		`{"client_request_id":"x","content":"q","attachment_ids":["x"]}`,
		`{"client_request_id":"x","content":"q","interview_mode":"project"}`,
		`{"client_request_id":"x","content":"q","agent_type":"resume","mode":"update","session_id":"x"}`,
	} {
		if _, err := parseRun(strings.NewReader(s)); err == nil {
			t.Fatal(s)
		}
	}
	if _, err := localExecutor("http://example.com:123"); err == nil {
		t.Fatal("remote executor")
	}
	h := apiRoutes(nil, testConfig())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/chat/runs", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestRunMySQL(t *testing.T) {
	dsn := os.Getenv("M052_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires separate empty schema")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	for _, name := range []string{"001_users", "002_auth_sessions", "003_resumes", "004_chat_history", "005_chat_runs"} {
		b, e := os.ReadFile("migrations/" + name + ".sql")
		must(e)
		for _, q := range strings.Split(string(b), ";") {
			if strings.TrimSpace(q) != "" {
				_, e = db.Exec(q)
				must(e)
			}
		}
	}
	ctx := context.Background()
	cfg := testConfig()
	user := func(name string) (string, string) {
		uid, sid := newID(), newID()
		_, e := db.Exec("INSERT INTO users(id,username,email,hashed_password) VALUES(?,?,?,'')", uid, name, name+"@example.com")
		must(e)
		_, e = db.Exec("INSERT INTO auth_sessions(id,user_id,refresh_hash,expires_at) VALUES(?,?,RANDOM_BYTES(32),UNIX_TIMESTAMP()+600)", sid, uid)
		must(e)
		tok, e := cfg.issue(uid, sid)
		must(e)
		return uid, tok.Access
	}
	uid, a := user("alice")
	_, b := user("bob")
	c := runConfig{enabled: true, queueTimeout: 300, capacity: 2, perUser: 1, lease: 60, timeout: 10}
	h := configuredRoutes(db, cfg, c)
	call := func(handler http.Handler, token, path, body string) *httptest.ResponseRecorder {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "/api/chat/runs"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const body = `{"client_request_id":"one","content":"Go"}`
	expect := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	expect(call(apiRoutes(db, cfg), a, "", body), 503)
	ch := make(chan *httptest.ResponseRecorder, 6)
	for range 6 {
		go func() { ch <- call(h, a, "", body) }()
	}
	var first runView
	for range 6 {
		w := <-ch
		expect(w, 200)
		var v runView
		must(json.Unmarshal(w.Body.Bytes(), &v))
		if v.ID == "" || v.Status != "queued" || first.ID != "" && first.ID != v.ID {
			t.Fatal("replay")
		}
		first = v
	}
	expect(call(h, a, "", strings.Replace(body, "Go", "other", 1)), 409)
	expect(call(h, a, "", strings.Replace(body, "one", "two", 1)), 429)
	expect(call(h, b, "/"+first.ID, ""), 404)
	if call(h, b, "?session_id="+first.Session, "").Body.String() != "[]\n" {
		t.Fatal("foreign list")
	}
	expect(call(h, b, "", body), 200)
	_, d := user("carol")
	expect(call(h, d, "", body), 429)
	j, e := claimRun(ctx, db, newID(), 60, 300)
	must(e)
	k, e := claimRun(ctx, db, newID(), 60, 300)
	must(e)
	if k.id == first.ID {
		j, k = k, j
	}
	if j.id != first.ID || k.id == j.id || j.attempt != 1 {
		t.Fatal("claim")
	}
	if _, e = claimRun(ctx, db, newID(), 60, 300); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal(e)
	}
	stale := j
	stale.worker = newID()
	if !errors.Is(completeRun(ctx, db, stale, runOutput{Text: "wrong"}, ""), lostRun) {
		t.Fatal("stale worker")
	}
	if !errors.Is(deleteChat(ctx, db, uid, first.Session), errChatBusy) {
		t.Fatal("lost pending marker")
	}
	must(executeRun(db, c, k, func(context.Context, string, emitText) (runOutput, error) { return runOutput{}, errors.New("private") }))
	w := call(h, b, "/"+k.id, "")
	var failed runView
	must(json.Unmarshal(w.Body.Bytes(), &failed))
	if failed.Status != "failed" || failed.Error == nil || *failed.Error != "executor_error" {
		t.Fatal("failure handling")
	}
	structured := "{}"
	must(completeRun(ctx, db, j, runOutput{Text: "ok", Structured: &structured}, ""))
	expect(call(h, a, "", body), 200)
	update := `{"client_request_id":"two","mode":"update","session_id":"` + first.Session + `","content":"MySQL"}`
	expect(call(h, a, "", update), 200)
	next, e := claimRun(ctx, db, newID(), 60, 300)
	must(e)
	var snap struct {
		Raw     string        `json:"raw_jd"`
		Version int           `json:"jd_version"`
		History []historyItem `json:"history"`
	}
	must(json.Unmarshal([]byte(next.input), &snap))
	if snap.Version != 2 || snap.Raw != "Go\n补充或修正信息：\nMySQL" || len(snap.History) != 2 || snap.History[1].Content != "ok" {
		t.Fatal("snapshot")
	}
	_, e = db.Exec("UPDATE chat_runs SET lease_until=0 WHERE id=?", next.id)
	must(e)
	if !errors.Is(completeRun(ctx, db, next, runOutput{Text: "late"}, ""), lostRun) {
		t.Fatal("expired write")
	}
	_, e = db.Exec("UPDATE chat_runs SET lease_until=UNIX_TIMESTAMP()+60 WHERE id=?", next.id)
	must(e)
	must(completeRun(ctx, db, next, runOutput{Text: "done"}, ""))
	must(deleteChat(ctx, db, uid, first.Session))
	expect(call(h, a, "/"+first.ID, ""), 404)
	w = call(h, a, "", body)
	expect(w, 200)
	var queued runView
	must(json.Unmarshal(w.Body.Bytes(), &queued))
	path := "/" + queued.ID + "/cancel"
	expect(call(h, b, path, "{}"), 404)
	for range 2 {
		w = call(h, a, path, "{}")
		expect(w, 200)
		var stopped runView
		must(json.Unmarshal(w.Body.Bytes(), &stopped))
		if stopped.Status != "cancelled" || !stopped.Cancel || stopped.Attempt != 0 {
			t.Fatal(stopped)
		}
	}
	must(deleteChat(ctx, db, uid, queued.Session))
	t.Run("JD", func(t *testing.T) { testJDWorker(t, db, uid, c) })
	t.Run("resume", func(t *testing.T) { owner, _ := user("resume-worker"); testResumeWorker(t, db, owner, c) })
	t.Run("interview", func(t *testing.T) { owner, _ := user("interview-worker"); testInterviewWorker(t, db, owner, c) })
	t.Run("recovery", func(t *testing.T) { testRecovery(t, db, uid, c) })
}
