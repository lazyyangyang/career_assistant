package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAttachmentRequest(t *testing.T) {
	parse := func(extra string) (runRequest, error) {
		return parseRun(strings.NewReader(`{"client_request_id":"id","content":"q"` + extra + "}"))
	}
	plain, _ := parse("")
	explicit, err := parse(`,"context_mode":"full_text","attachment_ids":[],"attachment_versions":{}`)
	a, _ := json.Marshal(plain)
	b, _ := json.Marshal(explicit)
	if err != nil || string(a) != string(b) || strings.Contains(string(a), "attachment") {
		t.Fatal("ordinary request hash changed")
	}
	id := newID()
	for _, extra := range []string{
		`,"context_mode":"rag"`,
		`,"attachment_ids":["` + id + `"]`,
		`,"history_attachment_message_id":"` + id + `"`,
		`,"accepted_partial_versions":{"` + id + `":1}`,
		`,"agent_type":"interview","end_interview":true,"attachment_ids":["` + id + `"],"attachment_versions":{"` + id + `":1}`,
	} {
		if _, err = parse(extra); err == nil {
			t.Fatal(extra)
		}
	}
}

func checkAttachmentChat(t *testing.T, db *sql.DB, s *attachments, uid, other string) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"CHAT_ATTACHMENTS_ENABLED": "true", "OPENAI_MODEL": "demo", "ATTACHMENT_VERIFIED_MODEL": "demo", "OPENAI_BASE_URL": "http://localhost/v1", "ATTACHMENT_VERIFIED_BASE_URL": "http://localhost/v1/", "ATTACHMENT_CONTEXT_TOKENS": "16000", "ATTACHMENT_OUTPUT_TOKENS": "2048", "ATTACHMENT_LIMITS": ""} {
		t.Setenv(k, v)
	}
	v, err := s.reserve(ctx, db, uid, uploadInit{"source", "a.txt", 6, testDigest("项目"), "text/plain"})
	must(err)
	id := v.Attachment
	exec := func(q string, args ...any) { t.Helper(); _, e := db.Exec(q, args...); must(e) }
	exec("UPDATE attachment_uploads SET state='uploaded',reserved_bytes=0 WHERE attachment_id=?", id)
	exec("UPDATE attachments SET upload_status='uploaded',parse_status='partial',result_version=1,coverage=JSON_OBJECT('characters',2) WHERE id=?", id)
	exec("INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,text,token_estimate,warnings) VALUES(?,?,1,0,'项目',6,JSON_ARRAY())", newID(), id)
	c := runConfig{enabled: true, capacity: 10, perUser: 5}
	req := runRequest{Client: newID(), Mode: "new", Agent: "jd", Content: "问题", fileSelection: fileSelection{IDs: []string{id}, Versions: map[string]int64{id: 1}}}
	reject := func(user string, status int) {
		t.Helper()
		_, e := submitRun(ctx, db, c, user, req)
		var p uploadProblem
		if !errors.As(e, &p) || p.status != status {
			t.Fatal(status, e)
		}
	}
	reject(other, 404)
	reject(uid, 409)
	req.Accepted = map[string]int64{id: 1}
	t.Setenv("ATTACHMENT_CONTEXT_TOKENS", "2050")
	reject(uid, 422)
	t.Setenv("ATTACHMENT_CONTEXT_TOKENS", "16000")
	sessions, err := listChatSessions(ctx, db, uid)
	must(err)
	if len(sessions) != 0 {
		t.Fatal("orphan session")
	}
	send := func(r runRequest) runView {
		view, e := submitRun(ctx, db, c, uid, r)
		must(e)
		repeat, e := submitRun(ctx, db, c, uid, r)
		must(e)
		if repeat.ID != view.ID {
			t.Fatal("duplicate run")
		}
		j, e := claimRun(ctx, db, "worker", 60, 300)
		must(e)
		if !canExecuteFiles(j.input) || !strings.Contains(j.input, "项目") {
			t.Fatal("snapshot")
		}
		t.Setenv("OPENAI_MODEL", "changed")
		if canExecuteFiles(j.input) {
			t.Fatal("model drift")
		}
		t.Setenv("OPENAI_MODEL", "demo")
		must(completeRun(ctx, db, j, runOutput{Text: "ok"}, ""))
		return view
	}
	first := send(req)
	msgs, err := listChatMessages(ctx, db, uid, first.Session)
	must(err)
	if len(msgs) != 2 || len(msgs[0].Attachments) != 1 || msgs[0].GenerationStatus == nil || *msgs[0].GenerationStatus != "succeeded" || strings.Contains(string(msgs[0].ContextUsage), "项目") {
		t.Fatal("history")
	}
	send(runRequest{Client: newID(), Session: first.Session, Mode: "followup", Agent: "jd", Content: "继续", fileSelection: fileSelection{Previous: msgs[0].ID}})
	req.Client = newID()
	second := send(req)
	exec("UPDATE attachments SET updated_at=NOW()-INTERVAL 8 DAY WHERE id=?", id)
	for i, sid := range []string{first.Session, second.Session} {
		must(deleteChat(ctx, db, uid, sid))
		var recent bool
		must(db.QueryRow("SELECT updated_at>NOW()-INTERVAL 1 MINUTE FROM attachments WHERE id=?", id).Scan(&recent))
		if recent != (i == 1) {
			t.Fatal("last release", i)
		}
	}
}
