package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func checkFileManagement(t *testing.T, db *sql.DB, s *attachments, h http.Handler, uid, token, other string) {
	ctx := context.Background()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, err := db.Exec(q, args...); must(err) }
	v, err := s.reserve(ctx, db, uid, uploadInit{"manage", "中文.txt", 3, testDigest("abc"), "text/plain"})
	must(err)
	id := v.Attachment
	key, err := s.store.write(id, nil, strings.NewReader("abc"), 3, v.Digest)
	must(err)
	exec("UPDATE attachment_uploads SET state='uploaded',reserved_bytes=0 WHERE attachment_id=?", id)
	exec("UPDATE attachments SET upload_status='uploaded',parse_status='ready',result_version=2,storage_key=? WHERE id=?", key, id)
	for i := 0; i < 11; i++ {
		exec("INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,text,token_estimate,warnings) VALUES(?,?,2,?,'text',4,JSON_ARRAY())", newID(), id, i)
	}
	req := func(method, path, bearer string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/attachments/"+id+path, nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, path := range []string{"", "/preview", "/download", "/sessions"} {
		req("GET", path, other, 404)
	}
	req("DELETE", "", other, 404)
	req("POST", "/retry", other, 404)
	req("GET", "/preview?cursor=-1", token, 422)
	if req("GET", "/download", token, 200) != "abc" {
		t.Fatal("original")
	}
	var page struct {
		Next     *int  `json:"next_cursor"`
		Segments []any `json:"segments"`
	}
	must(json.Unmarshal([]byte(req("GET", "/preview", token, 200)), &page))
	if page.Next == nil || *page.Next != 10 || len(page.Segments) != 10 {
		t.Fatal(page)
	}
	must(json.Unmarshal([]byte(req("GET", "/preview?cursor=10", token, 200)), &page))
	if page.Next != nil || len(page.Segments) != 1 {
		t.Fatal(page)
	}
	sid, mid := newID(), newID()
	exec("INSERT INTO chat_sessions(id,user_id,agent_type,title) VALUES(?,?,'jd','title')", sid, uid)
	exec("INSERT INTO chat_messages(id,session_id,ordinal,role,content) VALUES(?,?,1,'user','msg')", mid, sid)
	exec("INSERT INTO chat_message_attachments(id,message_id,attachment_id,result_version,ordinal,snapshot) VALUES(?,?,?,2,0,JSON_OBJECT())", newID(), mid, id)
	req("DELETE", "", token, 409)
	if !strings.Contains(req("GET", "/sessions", token, 200), sid) {
		t.Fatal("missing link")
	}
	exec("UPDATE attachments SET updated_at=NOW()-INTERVAL 8 DAY WHERE id=?", id)
	clean := func(execute bool) cleanupReport {
		report := cleanupReport{Execute: execute}
		must(report.cleanOne(ctx, db, s.store.root, id, time.Now().Unix(), s.limits))
		return report
	}
	if clean(true).Expired != 0 {
		t.Fatal("linked")
	}
	exec("DELETE FROM chat_sessions WHERE id=?", sid)
	if clean(false).Files != 1 {
		t.Fatal("preview")
	}
	req("GET", "", token, 200)
	if clean(true).Expired != 1 || clean(true).Files != 0 {
		t.Fatal("repeat cleanup")
	}
	req("GET", "", token, 404)
	if _, err = s.store.root.Stat(key); !os.IsNotExist(err) {
		t.Fatal("original remains", err)
	}
	var n int
	must(db.QueryRow("SELECT COUNT(*) FROM attachment_segments WHERE attachment_id=?", id).Scan(&n))
	if n != 0 {
		t.Fatal("text remains")
	}
}
