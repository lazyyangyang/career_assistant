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
	"unicode/utf8"
)

const sampleInterview = `{"overallScore":8,"overallSummary":"表达清楚","aspects":[{"name":"技术","score":7,"reason":"说明了索引"}],"improvements":[{"title":"量化","detail":"补充延迟数据","priority":"high"}]}`

func TestInterviewReport(t *testing.T) {
	out, err := parseInterviewReport(sampleInterview)
	if err != nil || out.Structured == nil || !strings.Contains(out.Text, "8/10") || !strings.Contains(out.Text, "技术：7/10") || !strings.Contains(out.Text, "[high] 量化：补充延迟数据") {
		t.Fatal(out, err)
	}
	for _, raw := range []string{"{}", "not JSON", strings.Replace(sampleInterview, "8", "11", 1), strings.Replace(sampleInterview, "7", "null", 1), strings.Replace(sampleInterview, "8", "7.3", 1), strings.Replace(sampleInterview, "high", "urgent", 1), strings.Replace(sampleInterview, "表达清楚", " ", 1)} {
		if _, err = parseInterviewReport(raw); err == nil {
			t.Fatal("accepted malformed feedback", raw)
		}
	}
	if _, err = parseInterviewReport(strings.Replace(sampleInterview, "8", "0", 1)); err != nil {
		t.Fatal("valid zero score rejected")
	}
}

func TestInterviewTranscript(t *testing.T) {
	rows := []historyItem{{"assistant", strings.Repeat("问", 2000) + "尾"}, {"user", "答"}}
	text := interviewTranscript(rows, "结束")
	if !strings.HasSuffix(text, "问\n[候选人] 答\n[候选人] 结束") || strings.Contains(text, "尾") {
		t.Fatal("role or character limit")
	}
	for range 7 {
		rows = append(rows, rows[0])
	}
	text = interviewTranscript(rows, "结束")
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) != 12000 {
		t.Fatal("transcript limit")
	}
	for _, question := range []string{"结束面试", "面试结束", "结束"} {
		if !(runRequest{Agent: "interview", Content: question}).ending() {
			t.Fatal(question)
		}
	}
}

func testInterviewWorker(t *testing.T, db *sql.DB, uid string, c runConfig) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var evaluations atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Messages []historyItem `json:"messages"`
			Stream   bool          `json:"stream"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Messages) < 4 {
			t.Error("incomplete messages")
			w.WriteHeader(400)
			return
		}
		m := in.Messages
		if in.Stream {
			if m[0].Content != agentPrompts["interview"] {
				t.Error("prompt")
			}
			fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"请介绍项目"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		if m[0].Content != interviewEvaluator || !strings.Contains(m[1].Content, "Go") || !strings.Contains(m[2].Content, "简历内容") || !strings.Contains(m[3].Content, "[面试官] 请介绍项目\n[候选人] 使用索引") {
			t.Error("evaluation context")
		}
		answer := sampleInterview
		if evaluations.Add(1) == 1 {
			answer = "{}"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": historyItem{"assistant", answer}}}})
	}))
	defer srv.Close()
	c.providers = chatProviders{"interview": {endpoint: srv.URL, client: srv.Client()}}
	title := "简历"
	cv, e := writeResume(ctx, db, uid, "", "POST", resumeInput{Title: &title, Content: "简历内容"})
	must(e)
	req := runRequest{Agent: "interview", Mode: "new", Resume: cv.ID, Content: "开始", JD: map[string]any{"summary": "Go"}}
	run := func() runView {
		req.Client = newID()
		v, e := submitRun(ctx, db, c, uid, req)
		must(e)
		j, e := claimEligibleRun(ctx, db, newID(), 60, 300, c.providers)
		must(e)
		must(executeRun(db, c, j, nil))
		result, e := readRun(ctx, db, uid, "id=?", v.ID)
		must(e)
		return result
	}
	start := run()
	if start.Status != "succeeded" || start.Result != "请介绍项目" || start.Structured != nil {
		t.Fatal(start)
	}
	req = runRequest{Agent: "interview", Session: start.Session, Mode: "followup", Content: "使用索引"}
	if v := run(); v.Status != "succeeded" {
		t.Fatal(v)
	}
	req.Content = "结束面试"
	bad := run()
	if bad.Status != "failed" || bad.Phase != "feedback" || bad.Error == nil || *bad.Error != "feedback_failed" || bad.Structured != nil {
		t.Fatal(bad)
	}
	sessions, e := listChatSessions(ctx, db, uid)
	must(e)
	if len(sessions) != 1 || sessions[0].Status != "active" || sessions[0].Feedback != nil {
		t.Fatal("premature completion")
	}
	req.Content = "提交评价"
	req.End = true
	good := run()
	if good.Status != "succeeded" || good.Structured == nil || evaluations.Load() != 2 {
		t.Fatal(good)
	}
	sessions, e = listChatSessions(ctx, db, uid)
	must(e)
	if sessions[0].Status != "completed" || sessions[0].Feedback == nil || *sessions[0].Feedback != *good.Structured {
		t.Fatal("missing report")
	}
	msgs, e := listChatMessages(ctx, db, uid, start.Session)
	must(e)
	if len(msgs) != 8 || msgs[7].Content != good.Result {
		t.Fatal("summary mismatch")
	}
	again, e := submitRun(ctx, db, c, uid, req)
	must(e)
	if again.ID != good.ID {
		t.Fatal("duplicate evaluation")
	}
	req.Client = newID()
	if _, err := submitRun(ctx, db, c, uid, req); !errors.Is(err, errChatConflict) {
		t.Fatal("completed session accepted new turn", err)
	}
	must(deleteChat(ctx, db, uid, start.Session))
}
