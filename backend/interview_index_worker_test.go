package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndexWorkerDisabled(t *testing.T) {
	for _, flags := range [][2]string{{"", ""}, {"true", "false"}, {"false", "true"}} {
		t.Setenv("INTERVIEW_PROJECT_ENABLED", flags[0])
		t.Setenv("INTERVIEW_INDEX_ENABLED", flags[1])
		if _, err := loadIndexWorker(t.Context(), nil); err == nil {
			t.Fatal("missing gate")
		}
	}
}

func checkIndexWorker(t *testing.T, db *sql.DB, uid string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sqlExec := func(q string, args ...any) { t.Helper(); _, err := db.ExecContext(ctx, q, args...); must(err) }
	var calls atomic.Int32
	var mode atomic.Value
	mode.Store("ok")
	entered := make(chan struct{}, 1)
	aid := newID()
	testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		switch mode.Load().(string) {
		case "timeout":
			select {
			case <-r.Context().Done():
			case <-time.After(4 * time.Second):
			}
			return
		case "broken":
			http.Error(w, "private upstream text", 503)
			return
		case "invalid":
			if n == 2 {
				w.Write([]byte(`{"data":[{"index":0,"embedding":[0,0,0]}]}`))
				return
			}
		case "change":
			change, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if _, err := db.ExecContext(change, "UPDATE attachments SET result_version=2 WHERE id=?", aid); err != nil {
				t.Error("locked during provider call", err)
			}
		case "block":
			if n == 2 {
				entered <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				return
			}
		}
		w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2,3]}]}`))
	})
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "true")
	t.Setenv("INTERVIEW_INDEX_ENABLED", "true")
	t.Setenv("INTERVIEW_RETRIEVAL", `{"embedding_model":"test","embedding_dimensions":3,"embedding_batch_size":1,"chunk_characters":128,"max_attempts":2,"timeout_seconds":4,"index_timeout_seconds":30}`)
	worker, err := loadIndexWorker(ctx, db)
	must(err)
	if worker.maxAttempts != 2 || worker.timeout != 30*time.Second || worker.leaseSeconds() != 19 {
		t.Fatal("configuration")
	}
	text := strings.Repeat("中", 128) + "😀"
	sqlExec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage)
 VALUES(?,?,'项目.md',?,?,'uploaded','ready',1,JSON_ARRAY(),JSON_OBJECT('characters',129))`, aid, uid, len(text), testDigest(text))
	sqlExec(`INSERT INTO attachment_segments(id,attachment_id,result_version,ordinal,page,section,text,token_estimate,warnings)
 VALUES(?,?,1,0,4,'章节',?,129,JSON_ARRAY())`, newID(), aid, text)
	k := indexKey{uid, aid, 1, worker.client.profile}
	tx, err := db.Begin()
	must(err)
	defer tx.Rollback()
	id, err := k.insert(ctx, tx)
	must(err)
	must(tx.Commit())
	reset := func(action string) {
		calls.Store(0)
		mode.Store(action)
		sqlExec("UPDATE interview_indexes SET status='queued',attempt=0,lease_token=NULL,lease_until=NULL WHERE id=?", id)
	}
	check := func(status, code string, attempt, count int) {
		t.Helper()
		var got, reason string
		var n, rows int
		must(db.QueryRow(`SELECT status,COALESCE(error_code,''),attempt,(SELECT COUNT(*) FROM interview_index_chunks WHERE index_id=i.id)
 FROM interview_indexes i WHERE i.id=?`, id).Scan(&got, &reason, &n, &rows))
		if got != status || reason != code || n != attempt || rows != count {
			t.Fatalf("got %s %s %d %d, want %s %s %d %d", got, reason, n, rows, status, code, attempt, count)
		}
	}
	take := func() indexClaim {
		t.Helper()
		c, err := worker.claim(ctx)
		must(err)
		if c == nil || c.ID != id {
			t.Fatal("missing claim")
		}
		return *c
	}
	expire := func() { sqlExec("UPDATE interview_indexes SET lease_until=UNIX_TIMESTAMP()-1 WHERE id=?", id) }
	type result struct {
		claim *indexClaim
		err   error
	}
	answers := make(chan result, 8)
	for range 8 {
		go func() { c, e := worker.claim(ctx); answers <- result{c, e} }()
	}
	var old *indexClaim
	for range 8 {
		r := <-answers
		must(r.err)
		if r.claim != nil {
			if old != nil {
				t.Fatal("duplicate claim")
			}
			old = r.claim
		}
	}
	if old == nil {
		t.Fatal("no winner")
	}
	check("building", "", 1, 0)
	expire()
	fresh := take()
	if fresh.Generation <= old.Generation || fresh.Token == old.Token {
		t.Fatal("claim not fenced")
	}
	if err = worker.renew(ctx, *old, ""); !errors.Is(err, errIndexNotReady) {
		t.Fatal("stale renewal", err)
	}
	must(worker.fail(ctx, *old, errIndexVector))
	check("building", "", 2, 0)
	expire()
	c, err := worker.claim(ctx)
	must(err)
	if c != nil {
		t.Fatal("attempt budget bypass")
	}
	check("failed", "INDEX_ATTEMPTS_EXHAUSTED", 2, 0)

	reset("timeout")
	short := *worker
	short.timeout = time.Second
	must(short.process(ctx, take()))
	check("queued", "INDEX_BUILD_FAILED", 1, 0)
	if calls.Load() != 1 {
		t.Fatal("timeout did not reach provider")
	}
	reset("block")
	shutdown, cancel := context.WithCancel(ctx)
	defer cancel()
	claim := take()
	done := make(chan error, 1)
	go func() { done <- worker.process(shutdown, claim) }()
	select {
	case <-entered:
	case <-time.After(6 * time.Second):
		t.Fatal("second batch not reached")
	}
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal("shutdown", e)
	}
	check("building", "", 1, 1)
	expire()
	replacement := take()
	check("building", "", 2, 0)
	must(worker.fail(ctx, replacement, errIndexVector))
	check("failed", "EMBEDDING_VECTOR_INVALID", 2, 0)
	reset("invalid")
	must(worker.process(ctx, take()))
	check("failed", "EMBEDDING_VECTOR_INVALID", 1, 0)
	reset("broken")
	must(worker.process(ctx, take()))
	check("queued", "INDEX_BUILD_FAILED", 1, 0)
	must(worker.process(ctx, take()))
	check("failed", "INDEX_BUILD_FAILED", 2, 0)
	reset("ok")
	sqlExec("UPDATE attachments SET coverage=JSON_OBJECT('characters',3) WHERE id=?", aid)
	must(worker.process(ctx, take()))
	check("failed", "SOURCE_COVERAGE_INVALID", 1, 0)
	if calls.Load() != 0 {
		t.Fatal("sent incomplete source")
	}
	sqlExec("UPDATE attachments SET coverage=JSON_OBJECT('characters',129) WHERE id=?", aid)
	reset("change")
	must(worker.process(ctx, take()))
	check("stale", "", 1, 0)
	sqlExec("UPDATE attachments SET result_version=1 WHERE id=?", aid)
	reset("ok")
	sqlExec("UPDATE interview_indexes SET config_hash=? WHERE id=?", testDigest("old"), id)
	c, err = worker.claim(ctx)
	must(err)
	if c != nil {
		t.Fatal("wrong profile claimed")
	}
	check("stale", "", 0, 0)
	_, hash := k.config()
	sqlExec("UPDATE interview_indexes SET config_hash=? WHERE id=?", hash, id)

	// Stop a separate worker mid-request after one batch has committed. Simulate
	// passage of the lease deadline in the isolated database, then restart it.
	reset("block")
	exe := filepath.Join(t.TempDir(), "index-worker.exe")
	if out, e := exec.CommandContext(ctx, "go", "build", "-o", exe, ".").CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	t.Setenv("MYSQL_DSN", os.Getenv("M061_EMPTY_TEST_DSN"))
	start := func() func() {
		child, cancel := context.WithTimeout(ctx, 20*time.Second)
		cmd := exec.CommandContext(child, exe, "--interview-index-worker")
		cmd.Stderr = os.Stderr
		if e := cmd.Start(); e != nil {
			cancel()
			t.Fatal(e)
		}
		return func() { cancel(); _ = cmd.Wait() }
	}
	func() {
		stop := start()
		defer stop()
		select {
		case <-entered:
		case <-time.After(12 * time.Second):
			t.Fatal("worker did not start second batch")
		}
		check("building", "", 1, 1)
		if _, rows, e := k.readReady(ctx, db); !errors.Is(e, errIndexNotReady) || rows != nil {
			t.Fatal("staged data visible")
		}
	}()
	check("building", "", 1, 1)
	expire()
	mode.Store("ok")
	stop := start()
	defer stop()
	deadline := time.Now().Add(12 * time.Second)
	for {
		got, rows, e := k.readReady(ctx, db)
		if e == nil {
			if got != id || len(rows) != 2 || rows[1].Text != "😀" {
				t.Fatal("restart manifest")
			}
			break
		}
		if !errors.Is(e, errIndexNotReady) || time.Now().After(deadline) {
			t.Fatal("restart failed", e)
		}
		time.Sleep(100 * time.Millisecond)
	}
	check("ready", "", 2, 2)
	if calls.Load() != 4 {
		t.Fatal("unexpected batch count", calls.Load())
	}
}
