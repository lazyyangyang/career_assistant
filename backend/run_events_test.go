package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestExecutorStream(t *testing.T) {
	var chunks []string
	emit := func(s string) { chunks = append(chunks, s) }
	input := "{\"token\":\"中文\"}\n{\"token\":\"\\n回复\"}\n"
	out, err := readExecutorStream(strings.NewReader(input+"{\"done\":true,\"structured_json\":\"{}\"}\n"), emit)
	if err != nil || len(chunks) != 2 || out.Text != "中文\n回复" || out.Structured == nil {
		t.Fatal(out, err)
	}
	for _, s := range []string{input, input + "bad", input + "{\"done\":true,\"structured_json\":\"bad\"}", strings.Repeat("x", 100)} {
		if _, err := readExecutorStream(strings.NewReader(s), emit); err == nil {
			t.Fatal("accepted malformed stream")
		}
	}
}

func TestEventWire(t *testing.T) {
	for _, id := range []string{"", "1", "-1-1", "1-2\n", "18446744073709551616-1", "0-0-0"} {
		if validCursor(id) {
			t.Fatal(id)
		}
	}
	if !validCursor("0-0") || !validCursor("18446744073709551615-12") {
		t.Fatal("valid cursor")
	}
	w := httptest.NewRecorder()
	h := apiRoutes(nil, testConfig())
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/chat/runs/"+newID()+"/events", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestRedisRunEvents(t *testing.T) {
	endpoint := os.Getenv("M053_TEST_REDIS_URL")
	if endpoint == "" {
		t.Skip("needs an isolated Redis instance")
	}
	t.Setenv("REDIS_URL", endpoint)
	t.Setenv("RUN_ENVIRONMENT", "test-"+newID())
	e, err := openEvents(runConfig{eventTTL: 60, eventLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer e.db.Close()
	ctx := context.Background()
	v := runView{ID: newID(), Session: newID(), Attempt: 2, Status: "running"}
	keys := e.keys(v.ID)
	defer e.db.Del(ctx, keys...)
	for _, token := range []string{"一", "二", "三"} {
		v.Result += token
		if err = e.publish(ctx, v, "token", map[string]string{"content": token}); err != nil {
			t.Fatal(err)
		}
	}
	old := v
	old.Attempt--
	if !errors.Is(e.publish(ctx, old, "status", nil), lostRun) {
		t.Fatal("stale writer")
	}
	snap, cursor, err := e.snapshot(ctx, v)
	if err != nil || snap.Result != "一二三" {
		t.Fatal(snap, err)
	}
	batch, err := e.read(ctx, v.ID, "0-0")
	if err != nil || len(batch) != 2 || batch[0].Values["prev"] == "0-0" || batch[1].ID != cursor {
		t.Fatal(batch, err)
	}
	v.Status = "succeeded"
	if err = e.publish(ctx, v, "completed", v); err != nil {
		t.Fatal(err)
	}
	batch, err = e.read(ctx, v.ID, cursor)
	if err != nil || len(batch) != 1 || batch[0].Values["event"] != "completed" {
		t.Fatal(batch, err)
	}
	for _, key := range keys {
		if ttl := e.db.TTL(ctx, key).Val().Seconds(); ttl <= 0 || ttl > 60 {
			t.Fatal(ttl)
		}
	}
}
