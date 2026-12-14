package main

import (
	"context"
	"database/sql"
	"errors"
	"github.com/go-sql-driver/mysql"
	"testing"
)

func TestWriteRetry(t *testing.T) {
	calls := 0
	err := retryWrite(context.Background(), func() error {
		calls++
		if calls == 1 {
			return &mysql.MySQLError{Number: 1213}
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	calls = 0
	err = retryWrite(context.Background(), func() error { calls++; return lostRun })
	if !errors.Is(err, lostRun) || calls != 1 {
		t.Fatal("retried lost lease")
	}
}

func testRecovery(t *testing.T, db *sql.DB, uid string, c runConfig) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	submit := func(key, sid string) runView {
		r := runRequest{Client: key, Content: "测试", Agent: "jd", Mode: "new", Session: sid}
		if sid != "" {
			r.Mode = "followup"
		}
		v, err := submitRun(ctx, db, c, uid, r)
		must(err)
		return v
	}
	claim := func() claimedRun {
		j, err := claimRun(ctx, db, newID(), c.lease, c.queueTimeout)
		must(err)
		return j
	}
	get := func(id string) runView {
		v, err := readRun(ctx, db, uid, "id=?", id)
		must(err)
		return v
	}
	expire := func(id string) {
		_, err := db.Exec("UPDATE chat_runs SET lease_until=0 WHERE id=?", id)
		must(err)
	}
	q := submit("expired", "")
	_, err := db.Exec("UPDATE chat_runs SET created_at=NOW()-INTERVAL 1 HOUR WHERE id=?", q.ID)
	must(err)
	if _, err = claimRun(ctx, db, newID(), c.lease, c.queueTimeout); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("claimed expired task", err)
	}
	must(reconcileRuns(ctx, db, c))
	v := get(q.ID)
	if v.Status != "failed" || v.Error == nil || *v.Error != "queue_timeout" || v.Attempt != 0 {
		t.Fatal(v)
	}
	submit("lost", q.Session)
	j := claim()
	cancelled, err := checkpoint(ctx, db, j, c.lease, "部分回复")
	must(err)
	if cancelled {
		t.Fatal("unexpected cancel")
	}
	_, err = stopRun(ctx, db, c, uid, j.id, false)
	must(err)
	if get(j.id).Status != "running" {
		t.Fatal("sweeper overwrote valid lease")
	}
	expire(j.id)
	must(reconcileRuns(ctx, db, c))
	v = submit("lost", q.Session)
	if v.ID != j.id || v.Status != "interrupted" || v.Error == nil || *v.Error != "worker_lost" || v.Result != "部分回复" {
		t.Fatal(v)
	}
	if err = completeRun(ctx, db, j, runOutput{Text: "late"}, ""); !errors.Is(err, lostRun) {
		t.Fatal("accepted stale completion", err)
	}
	messages, err := listChatMessages(ctx, db, uid, q.Session)
	must(err)
	if len(messages) != 4 || messages[3].Content != "部分回复" {
		t.Fatal(messages)
	}
	submit("manual", q.Session)
	k := claim()
	v, err = stopRun(ctx, db, c, uid, k.id, true)
	must(err)
	if v.Status != "running" || !v.Cancel {
		t.Fatal(v)
	}
	structured := "{}"
	must(completeRun(ctx, db, k, runOutput{Text: "partial", Structured: &structured}, ""))
	if v = get(k.id); v.Status != "cancelled" || v.Structured != nil || v.Error != nil {
		t.Fatal(v)
	}
	submit("cancel_lost", q.Session)
	l := claim()
	_, err = stopRun(ctx, db, c, uid, l.id, true)
	must(err)
	expire(l.id)
	must(reconcileRuns(ctx, db, c))
	if v = get(l.id); v.Status != "cancelled" {
		t.Fatal(v)
	}
	submit("success", q.Session)
	m := claim()
	must(completeRun(ctx, db, m, runOutput{Text: "ok"}, ""))
	v, err = stopRun(ctx, db, c, uid, m.id, true)
	must(err)
	if v.Status != "succeeded" || v.Cancel {
		t.Fatal(v)
	}
	must(deleteChat(ctx, db, uid, q.Session))
}
