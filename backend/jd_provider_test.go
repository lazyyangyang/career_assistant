package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const sampleJD = `{"skills":["Go"],"responsibilities":[],"hard_requirements":[],"summary":"后端","extra":true}`

func TestJDValidation(t *testing.T) {
	good, err := validateJD(sampleJD)
	if err != nil || strings.Contains(good, "extra") {
		t.Fatal("valid result")
	}
	for _, bad := range []string{"{}", sampleJD + "{}", strings.Replace(sampleJD, `["Go"]`, "[null]", 1), strings.Replace(sampleJD, `"后端"`, "null", 1), strings.Replace(sampleJD, "[]", "null", 1), `{"skills":[],"responsibilities":[],"hard_requirements":[],"summary":" "}`} {
		if _, err = validateJD(bad); err == nil {
			t.Fatal("invalid result accepted", bad)
		}
	}
	t.Setenv("JD_EXECUTOR", "openai")
	t.Setenv("OPENAI_BASE_URL", "http://example.invalid/v1")
	t.Setenv("OPENAI_MODEL", "test")
	t.Setenv("OPENAI_API_KEY", newID())
	if _, err = loadChatProvider("JD_EXECUTOR"); err == nil {
		t.Fatal("plaintext remote endpoint")
	}
}

func TestJDStreamInterrupted(t *testing.T) {
	var text string
	_, err := readChatStream(strings.NewReader(`data: {"choices":[{"delta":{"content":"片段"}}]}`), func(s string) { text += s })
	if err == nil || text != "片段" {
		t.Fatal(text, err)
	}
}

func testJDWorker(t *testing.T, db *sql.DB, uid string, c runConfig) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []historyItem `json:"messages"`
			Stream   bool          `json:"stream"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 {
			t.Error("request")
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		if req.Stream {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"岗位分析"}}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
			return
		}
		raw := req.Messages[1].Content
		answer := sampleJD
		if raw != "Go" {
			if raw != "Go\n补充或修正信息：\nSQL" {
				t.Error("unexpected extraction input", raw)
			}
			answer = "{}"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": historyItem{"assistant", answer}}}})
	}))
	defer srv.Close()
	c.providers = chatProviders{"jd": {endpoint: srv.URL, client: srv.Client()}}
	var sid string
	send := func(mode, content string) runView {
		t.Helper()
		v, e := submitRun(ctx, db, c, uid, runRequest{Agent: "jd", Mode: mode, Session: sid, Content: content, Client: newID()})
		must(e)
		sid = v.Session
		j, e := claimEligibleRun(ctx, db, newID(), 60, 300, c.providers)
		must(e)
		must(executeRun(db, c, j, nil))
		v, e = readRun(ctx, db, uid, "id=?", v.ID)
		must(e)
		return v
	}
	first := send("new", "Go")
	if first.Status != "succeeded" || first.Structured == nil || calls.Load() != 2 {
		t.Fatal(first)
	}
	follow := send("followup", "工资")
	if follow.Status != "succeeded" || follow.Structured != nil || calls.Load() != 3 {
		t.Fatal(follow)
	}
	update := send("update", "SQL")
	if update.Status != "failed" || update.Phase != "structured" || update.Result != "岗位分析" || update.Structured != nil || calls.Load() != 5 {
		t.Fatal(update)
	}
	var saved string
	must(db.QueryRow("SELECT jd_content FROM chat_sessions WHERE id=?", sid).Scan(&saved))
	if saved != *first.Structured {
		t.Fatal("previous JD lost")
	}
	must(deleteChat(ctx, db, uid, sid))
	other, e := submitRun(ctx, db, c, uid, runRequest{Agent: "resume", Mode: "new", Content: "cv", Client: newID()})
	must(e)
	if _, e = claimEligibleRun(ctx, db, newID(), 60, 300, c.providers); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("claimed non-JD", e)
	}
	_, e = stopRun(ctx, db, c, uid, other.ID, true)
	must(e)
	must(deleteChat(ctx, db, uid, other.Session))
}
