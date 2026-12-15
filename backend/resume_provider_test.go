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

func TestResumeAnalysisMessages(t *testing.T) {
	text := strings.Repeat("历", 7999) + "📝尾"
	jd := `{"skills":["Go"]}`
	s := chatSnapshot{Agent: "resume", Resume: &text, Prior: &jd, History: []historyItem{{"user", "第一轮"}, {"assistant", "建议"}}, Request: runRequest{Content: "继续优化"}}
	msgs, limit := s.analysisMessages()
	if len(msgs) != 6 || limit != 0 || msgs[0].Content != agentPrompts["resume"] || !strings.HasSuffix(msgs[1].Content, "📝") || !strings.HasSuffix(msgs[2].Content, jd) || msgs[3] != s.History[0] || msgs[4] != s.History[1] || msgs[5].Content != "继续优化" {
		t.Fatal("resume prompt order or rune limit")
	}
	s = chatSnapshot{Agent: "resume", Request: runRequest{Content: "手动输入"}}
	msgs, _ = s.analysisMessages()
	if len(msgs) != 2 || msgs[1].Content != "手动输入" {
		t.Fatal("unexpected extra context")
	}
	t.Setenv("RESUME_EXECUTOR", "local")
	if p, e := loadChatProvider("RESUME_EXECUTOR"); p != nil || e != nil {
		t.Fatal("local fallback")
	}
	t.Setenv("RESUME_EXECUTOR", "invalid")
	if _, e := loadChatProvider("RESUME_EXECUTOR"); e == nil {
		t.Fatal("unknown mode")
	}
}

func testResumeWorker(t *testing.T, db *sql.DB, uid string, c runConfig) {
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
		if json.NewDecoder(r.Body).Decode(&req) != nil || !req.Stream || len(req.Messages) < 4 {
			t.Error("resume requires streaming context")
			w.WriteHeader(400)
			return
		}
		n := calls.Add(1)
		msgs := req.Messages
		if msgs[0].Content != agentPrompts["resume"] || !strings.Contains(msgs[1].Content, "原始简历") || !strings.Contains(msgs[2].Content, "Go") {
			t.Error("wrong resume or JD")
		}
		if n == 2 && (len(msgs) != 6 || msgs[4].Content != "优化建议") {
			t.Error("missing history")
		}
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"优化建议"}}]}`+"\n\n")
		if n != 3 {
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()
	c.providers = chatProviders{"resume": {endpoint: srv.URL, client: srv.Client()}}
	title := "简历"
	cv, e := writeResume(ctx, db, uid, "", "POST", resumeInput{Title: &title, Content: "原始简历"})
	must(e)
	req := runRequest{Agent: "resume", Mode: "new", Resume: cv.ID, Content: "诊断", JD: map[string]any{"skills": []string{"Go"}}}
	run := func() runView {
		req.Client = newID()
		v, e := submitRun(ctx, db, c, uid, req)
		must(e)
		j, e := claimEligibleRun(ctx, db, newID(), 60, 300, c.providers)
		must(e)
		must(executeRun(db, c, j, nil))
		got, e := readRun(ctx, db, uid, "id=?", v.ID)
		must(e)
		if got.Structured != nil || got.Result != "优化建议" {
			t.Fatal(got)
		}
		return got
	}
	first := run()
	if first.Status != "succeeded" || calls.Load() != 1 {
		t.Fatal(first)
	}
	original, e := getResume(ctx, db, uid, cv.ID)
	must(e)
	if !original.Active || original.Content != "原始简历" {
		t.Fatal("implicit resume change")
	}
	saved, e := writeResume(ctx, db, uid, "", "POST", resumeInput{Title: &title, Content: first.Result})
	must(e)
	if !saved.Active || saved.Version != original.Version+1 {
		t.Fatal("save version")
	}
	req = runRequest{Agent: "resume", Mode: "followup", Session: first.Session, Resume: saved.ID, Content: "修改", Client: newID()}
	if _, e = submitRun(ctx, db, c, uid, req); !errors.Is(e, errChatConflict) {
		t.Fatal("changed bound resume", e)
	}
	req.Resume = ""
	if v := run(); v.Status != "succeeded" {
		t.Fatal(v)
	}
	if v := run(); v.Status != "failed" || v.Error == nil || *v.Error != "analysis_failed" {
		t.Fatal(v)
	}
	must(deleteChat(ctx, db, uid, first.Session))
	other, e := submitRun(ctx, db, c, uid, runRequest{Agent: "jd", Mode: "new", Content: "JD", Client: newID()})
	must(e)
	if _, e = claimEligibleRun(ctx, db, newID(), 60, 300, c.providers); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("resume worker claimed JD", e)
	}
	_, e = stopRun(ctx, db, c, uid, other.ID, true)
	must(e)
	must(deleteChat(ctx, db, uid, other.Session))
}
