package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestHistoryNeedsAuth(t *testing.T) {
	h := apiRoutes(nil, testConfig())
	for _, req := range []string{"GET /api/chat/sessions", "GET /api/chat/sessions/id/messages", "DELETE /api/chat/sessions/id"} {
		method, path, _ := strings.Cut(req, " ")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(req, w.Code)
		}
	}
}

func TestChatMySQL(t *testing.T) {
	dsn := os.Getenv("M051_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires an independent empty test schema with parseTime=true")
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
	for _, name := range []string{"001_users", "002_auth_sessions", "003_resumes", "004_chat_history"} {
		ddl, e := os.ReadFile("migrations/" + name + ".sql")
		must(e)
		for _, stmt := range strings.Split(string(ddl), ";") {
			if strings.TrimSpace(stmt) != "" {
				_, e = db.Exec(stmt)
				must(e)
			}
		}
	}
	ctx := context.Background()
	cfg := testConfig()
	h := apiRoutes(db, cfg)
	account := func(name string) (string, string) {
		uid, sid := newID(), newID()
		_, e := db.Exec("INSERT INTO users(id,username,email,hashed_password) VALUES(?,?,?,'')", uid, name, name+"@example.com")
		must(e)
		_, e = db.Exec("INSERT INTO auth_sessions(id,user_id,refresh_hash,expires_at) VALUES(?,?,RANDOM_BYTES(32),UNIX_TIMESTAMP()+600)", sid, uid)
		must(e)
		tok, e := cfg.issue(uid, sid)
		must(e)
		return uid, tok.Access
	}
	uid, a := account("alice")
	other, b := account("bob")
	call := func(method, path, token string, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/chat/sessions"+path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d want %d", method, path, w.Code, code)
		}
		return strings.TrimSpace(w.Body.String())
	}
	if call("GET", "", a, 200) != "[]" {
		t.Fatal("nonempty initial list")
	}
	transact := func(fn func(*sql.Tx) error) error {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if e = fn(tx); e != nil {
			return e
		}
		return tx.Commit()
	}
	start := func(owner string, in chatInput) (turn chatTurn, e error) {
		e = transact(func(tx *sql.Tx) error { var err error; turn, err = beginChatTurn(ctx, tx, owner, in); return err })
		return
	}
	finish := func(turn chatTurn, answer string) error {
		return transact(func(tx *sql.Tx) error {
			return finishChatTurn(ctx, tx, uid, turn.SessionID, turn.AssistantMessageID, answer)
		})
	}
	title := "测试"
	cv, e := writeResume(ctx, db, uid, "", "POST", resumeInput{Title: &title, Content: "Go"})
	must(e)
	jd := "{}"
	in := chatInput{Agent: "resume", Content: strings.Repeat("问", 42), ResumeID: cv.ID, JD: &jd}
	if _, e = start(other, in); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("foreign resume", e)
	}
	rollback := errors.New("abort admission")
	e = transact(func(tx *sql.Tx) error {
		_, e := beginChatTurn(ctx, tx, uid, in)
		if e != nil {
			return e
		}
		return rollback
	})
	if !errors.Is(e, rollback) || call("GET", "", a, 200) != "[]" {
		t.Fatal("partial admission")
	}
	first, e := start(uid, in)
	must(e)
	path := "/" + first.SessionID
	call("GET", path+"/messages", b, 404)
	call("DELETE", path, b, 404)
	call("DELETE", path, a, 409)
	if call("GET", "", b, 200) != "[]" {
		t.Fatal("owner leak")
	}
	must(finish(first, "答复"))
	in.SessionID = first.SessionID
	in.Content = "追问"
	if _, e = start(other, in); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("foreign turn", e)
	}
	bad := in
	bad.Agent = "jd"
	if _, e = start(uid, bad); !errors.Is(e, errChatConflict) {
		t.Fatal("agent change")
	}
	bad = in
	bad.ResumeID = newID()
	if _, e = start(uid, bad); !errors.Is(e, errChatConflict) {
		t.Fatal("resume change")
	}
	type result struct {
		turn chatTurn
		err  error
	}
	ch := make(chan result, 2)
	for range 2 {
		go func() { v, e := start(uid, in); ch <- result{v, e} }()
	}
	x, y := <-ch, <-ch
	if x.err != nil {
		x, y = y, x
	}
	must(x.err)
	if !errors.Is(y.err, errChatBusy) {
		t.Fatal("parallel admission", y.err)
	}
	if !errors.Is(finish(first, "迟到回复"), errStaleReply) {
		t.Fatal("late completion")
	}
	must(finish(x.turn, "第二次回复"))
	var messages []chatMessage
	raw := call("GET", path+"/messages", a, 200)
	must(json.Unmarshal([]byte(raw), &messages))
	if len(messages) != 4 || !strings.Contains(raw, `"attachments":[]`) || !strings.Contains(raw, `"context_usage":null`) || !strings.Contains(raw, `"generation_status":null`) {
		t.Fatal(raw)
	}
	for i, text := range []string{strings.Repeat("问", 42), "答复", "追问", "第二次回复"} {
		if messages[i].Content != text || messages[i].Role != []string{"user", "assistant"}[i%2] || messages[i].Session != first.SessionID {
			t.Fatal("order", i)
		}
	}
	second, e := start(uid, chatInput{Agent: "interview", Content: "开始面试"})
	must(e)
	must(finish(second, ""))
	_, e = db.Exec("UPDATE chat_sessions SET status='completed',feedback='report',updated_at=NOW(6)+INTERVAL 1 SECOND WHERE id=?", second.SessionID)
	must(e)
	var sessions []chatSession
	must(json.Unmarshal([]byte(call("GET", "", a, 200)), &sessions))
	if len(sessions) != 2 || sessions[0].Status != "completed" || *sessions[0].Feedback != "report" || sessions[1].Title != strings.Repeat("问", 40) || *sessions[1].JD != jd || *sessions[1].ResumeID != cv.ID {
		t.Fatal("list")
	}
	_, e = writeResume(ctx, db, uid, cv.ID, "DELETE", resumeInput{})
	must(e)
	if strings.Contains(call("GET", "", a, 200), cv.ID) {
		t.Fatal("stale resume")
	}
	if call("DELETE", path, a, 204) != "" {
		t.Fatal("delete body")
	}
	call("DELETE", path, a, 404)
	call("GET", path+"/messages", a, 404)
	var count int
	must(db.QueryRow("SELECT COUNT(*) FROM chat_messages WHERE session_id=?", first.SessionID).Scan(&count))
	if count != 0 {
		t.Fatal("orphan messages")
	}
	call("GET", "/"+second.SessionID+"/messages", a, 200)
}
