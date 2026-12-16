package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func testStore(t *testing.T) *attachmentStore {
	t.Helper()
	s, err := openStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.root.Close() })
	return s
}
func testDigest(body string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(body))) }

func TestAttachmentStore(t *testing.T) {
	s := testStore(t)
	id := newID()
	zero, negative := 0, -1
	write := func(body string) error {
		_, err := s.write(id, &zero, strings.NewReader(body), int64(len(body)), testDigest(body))
		return err
	}
	if _, err := objectKey("../outside", nil); err == nil {
		t.Fatal("invalid id")
	}
	if _, err := objectKey(id, &negative); err == nil {
		t.Fatal("invalid ordinal")
	}
	for _, body := range []string{"", "xx", "long"} {
		if _, err := s.write(id, &zero, strings.NewReader(body), 2, testDigest("ok")); !errors.Is(err, errIntegrity) {
			t.Fatal(body, err)
		}
	}
	ch := make(chan error, 4)
	for range 4 {
		go func() { ch <- write("ok") }()
	}
	for range 4 {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	if err := write("bad"); !errors.Is(err, errIntegrity) {
		t.Fatal(err)
	}
	if err := s.verify(id, &zero, 2, testDigest("ok")); err != nil {
		t.Fatal(err)
	}
	key, err := s.write(id, nil, strings.NewReader("中文"), 6, testDigest("中文"))
	if err != nil || key != id+"/original" {
		t.Fatal(key, err)
	}
	files, err := os.ReadDir(s.root.Name() + "/" + id)
	if err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
	s.minimum = 100
	s.free = func(string) (uint64, error) { return 120, nil }
	if s.check(5, 5, 2) != nil || s.check(5, 6, 2) == nil || s.check(^uint64(0), 1, 2) == nil {
		t.Fatal("disk watermark")
	}
}

func TestAttachmentConfig(t *testing.T) {
	t.Setenv("CHAT_ATTACHMENTS_ENABLED", "false")
	if s, err := loadAttachments(); err != nil || s != nil {
		t.Fatal("disabled")
	}
	t.Setenv("CHAT_ATTACHMENTS_ENABLED", "true")
	t.Setenv("ATTACHMENT_STORAGE_ROOT", t.TempDir())
	t.Setenv("ATTACHMENT_MIN_FREE_BYTES", "0")
	t.Setenv("ATTACHMENT_LIMITS", `{"chunk_bytes":0}`)
	if _, err := loadAttachments(); err == nil {
		t.Fatal("invalid limits")
	}
	t.Setenv("ATTACHMENT_LIMITS", "")
	s, err := loadAttachments()
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.root.Close()
	if s.limits != (attachmentLimits{5, 200 << 20, 100 << 20, 1 << 30, 4, 4 << 20, 604800, 86400}) {
		t.Fatal(s.limits)
	}
	if !supportedUpload("a.MD", "text/plain; charset=utf-8") || supportedUpload("b.txt", "application/pdf") || supportedUpload("c.doc", "") {
		t.Fatal("format")
	}
}

func TestAttachmentMySQL(t *testing.T) {
	dsn := os.Getenv("M061_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires separate empty test schema")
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
	for _, name := range []string{"001_users", "002_auth_sessions", "003_resumes", "004_chat_history", "005_chat_runs", "006_attachments"} {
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
	a, token := account("alice")
	b, _ := account("bob")
	service := &attachments{testStore(t), attachmentLimits{5, 200 << 20, 10, 12, 2, 4, 604800, 3600}}
	free := uint64(24)
	service.store.free = func(string) (uint64, error) { return free, nil }
	h := appRoutes(db, cfg, runConfig{}, service)
	in := uploadInit{"req", "文件.txt", 6, testDigest("abcdef"), "text/plain"}
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/attachments/uploads", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(w, r)
		return w
	}
	body, e := json.Marshal(in)
	must(e)
	results := make(chan *httptest.ResponseRecorder, 6)
	for range 6 {
		go func() { results <- post(string(body)) }()
	}
	var v uploadInfo
	for range 6 {
		w := <-results
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body)
		}
		var got uploadInfo
		must(json.Unmarshal(w.Body.Bytes(), &got))
		if got.ID == "" || v.ID != "" && got.ID != v.ID || got.Count != 2 || got.Indices == nil {
			t.Fatal(got)
		}
		v = got
	}
	if w := post(strings.Replace(string(body), "文件", "不同", 1)); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := post(strings.Replace(string(body), "文件", "../文件", 1)); w.Code != 422 {
		t.Fatal(w.Code)
	}
	other := in
	other.Client = "second"
	type result struct {
		v   uploadInfo
		err error
	}
	ch := make(chan result, 2)
	for _, uid := range []string{a, b} {
		go func() { v, e := service.reserve(ctx, db, uid, other); ch <- result{v, e} }()
	}
	x, y := <-ch, <-ch
	if x.err != nil {
		x, y = y, x
	}
	must(x.err)
	if !errors.Is(y.err, errCapacity) {
		t.Fatal("overbooked disk", y.err)
	}
	free = 1000
	second, e := service.reserve(ctx, db, a, other)
	must(e)
	same, e := service.reserve(ctx, db, b, in)
	must(e)
	if same.ID == v.ID {
		t.Fatal("shared reservation")
	}
	in.Client = "third"
	_, e = service.reserve(ctx, db, a, in)
	var p uploadProblem
	if !errors.As(e, &p) || p.status != 429 {
		t.Fatal(e)
	}
	_, e = db.Exec("UPDATE attachment_uploads SET expires_at=0 WHERE id=?", v.ID)
	must(e)
	if w := post(string(body)); w.Code != 410 {
		t.Fatal(w.Code)
	}
	_, e = db.Exec("UPDATE attachment_uploads SET state='verifying',expires_at=0 WHERE id=?", second.ID)
	must(e)
	in.Size = 7
	_, e = service.reserve(ctx, db, a, in)
	if !errors.As(e, &p) || p.status != 413 {
		t.Fatal("verifying must count", e)
	}
	_, e = db.Exec("UPDATE attachment_uploads SET state='uploaded',reserved_bytes=0 WHERE id=?", second.ID)
	must(e)
	_, e = db.Exec("UPDATE attachments SET upload_status='uploaded' WHERE id=?", second.Attachment)
	must(e)
	_, e = service.reserve(ctx, db, a, in)
	if !errors.As(e, &p) || p.status != 413 {
		t.Fatal("stored file must count", e)
	}
	_, e = db.Exec("UPDATE attachments SET deleted_at=UNIX_TIMESTAMP() WHERE id=?", second.Attachment)
	must(e)
	_, e = service.reserve(ctx, db, a, in)
	must(e)
	var n int
	must(db.QueryRow("SELECT COUNT(*) FROM attachments a LEFT JOIN attachment_uploads u ON a.id=u.attachment_id WHERE u.id IS NULL").Scan(&n))
	if n != 0 {
		t.Fatal("orphan records")
	}
	t.Run("transfer", func(t *testing.T) {
		uid, bearer := account("transfer")
		v, e := service.reserve(ctx, db, uid, uploadInit{"transfer", "test.txt", 6, testDigest("abcdef"), "text/plain"})
		must(e)
		base := "/api/attachments/uploads/" + v.ID
		request := func(method, path, data string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, base+path, strings.NewReader(data))
			r.Header.Set("Authorization", "Bearer "+bearer)
			r.Header.Set("Content-Type", "application/octet-stream")
			r.Header.Set("X-Chunk-SHA256", testDigest(data))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		check := func(method, path, data string, status int) string {
			t.Helper()
			w := request(method, path, data)
			if w.Code != status {
				t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
			}
			return w.Body.String()
		}
		check("PUT", "/chunks/2", "ab", 422)
		check("PUT", "/chunks/1", "a", 422)
		check("PUT", "/chunks/1", "abc", 413)
		check("PUT", "/chunks/1", "ef", 200)
		check("PUT", "/chunks/1", "xy", 409)
		if !strings.Contains(check("POST", "/complete", "", 409), `"missing_indices":[0]`) {
			t.Fatal("missing indices")
		}
		if !strings.Contains(check("GET", "", "", 200), `"confirmed_indices":[1]`) {
			t.Fatal("resume")
		}
		for _, step := range []struct {
			method, path, data string
			status             int
		}{{"PUT", "/chunks/0", "abcd", 200}, {"POST", "/complete", "", 202}} {
			ch := make(chan int, 4)
			for range 4 {
				go func() { ch <- request(step.method, step.path, step.data).Code }()
			}
			for range 4 {
				if n := <-ch; n != step.status {
					t.Errorf("%s: %d", step.method, n)
				}
			}
		}
		check("PUT", "/chunks/1", "ef", 409)
		for i, data := range []string{"abcd", "ef"} {
			must(service.store.verify(v.Attachment, &i, int64(len(data)), testDigest(data)))
		}
		check("DELETE", "", "", 204)
		check("DELETE", "", "", 204)
		check("POST", "/complete", "", 409)
		must(db.QueryRow("SELECT COUNT(*) FROM attachment_jobs WHERE attachment_id=? AND status='canceled'", v.Attachment).Scan(&n))
		if n != 1 {
			t.Fatal("job count", n)
		}
		must(db.QueryRow("SELECT reserved_bytes FROM attachment_uploads WHERE id=?", v.ID).Scan(&n))
		if n != 0 {
			t.Fatal("reservation", n)
		}
		if _, err := service.store.root.Stat(v.Attachment + "/chunk-0"); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("leftover", err)
		}
	})
	t.Run("leases", func(t *testing.T) { uid, _ := account("leases"); checkFileLeases(t, db, service, uid) })
	t.Run("management", func(t *testing.T) {
		uid, tok := account("manage")
		checkFileManagement(t, db, service, h, uid, tok, token)
	})
	t.Run("chat", func(t *testing.T) { uid, _ := account("filechat"); checkAttachmentChat(t, db, service, uid, a) })
	t.Run("project materials", func(t *testing.T) {
		uid, tok := account("materials")
		checkProjectMaterials(t, db, cfg, service, uid, tok, a)
	})
	t.Run("snapshots", func(t *testing.T) {
		uid, tok := account("project")
		checkSnapshots(t, db, cfg, service, uid, tok, token)
	})
	t.Run("index storage", func(t *testing.T) { uid, _ := account("indexstorage"); checkIndexStorage(t, db, uid, a) })
	t.Run("index worker", func(t *testing.T) { uid, _ := account("indexworker"); checkIndexWorker(t, db, uid) })
	t.Run("retrieval scope", func(t *testing.T) { uid, _ := account("scope"); checkRetrievalScope(t, db, uid, a) })
	t.Run("index api", func(t *testing.T) { uid, tok := account("indexapi"); checkIndexAPI(t, db, cfg, uid, tok, token) })
	t.Run("turn context", func(t *testing.T) { uid, _ := account("turncontext"); checkTurnContext(t, db, uid, a) })
}
