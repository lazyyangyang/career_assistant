package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

type interviewReport struct {
	Score   *int   `json:"overallScore"`
	Summary string `json:"overallSummary"`
	Aspects []struct {
		Name   string `json:"name"`
		Score  *int   `json:"score"`
		Reason string `json:"reason"`
	} `json:"aspects"`
	Improvements []struct {
		Title    string `json:"title"`
		Detail   string `json:"detail"`
		Priority string `json:"priority"`
	} `json:"improvements"`
}

func validScore(score *int) bool { return score != nil && *score >= 0 && *score <= 10 }

func parseInterviewReport(raw string) (runOutput, error) {
	var report interviewReport
	if json.Unmarshal([]byte(raw), &report) != nil || !validScore(report.Score) || strings.TrimSpace(report.Summary) == "" || len(report.Aspects) == 0 || len(report.Improvements) == 0 {
		return runOutput{}, errProviderResponse
	}
	for _, item := range report.Aspects {
		if !validScore(item.Score) || strings.TrimSpace(item.Name) == "" || strings.TrimSpace(item.Reason) == "" {
			return runOutput{}, errProviderResponse
		}
	}
	for _, item := range report.Improvements {
		if strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Detail) == "" ||
			(item.Priority != "high" && item.Priority != "medium" && item.Priority != "low") {
			return runOutput{}, errProviderResponse
		}
	}
	data, err := json.Marshal(report)
	if err != nil {
		return runOutput{}, err
	}
	structured := string(data)
	text := report.summaryText()
	if utf8.RuneCountInString(text) > 100000 {
		return runOutput{}, errProviderResponse
	}
	return runOutput{Text: text, Structured: &structured}, nil
}

func (r interviewReport) summaryText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "面试结束。总体评分：%d/10\n%s\n改进建议（优先级）：", *r.Score, strings.TrimSpace(r.Summary))
	for _, item := range r.Improvements[:min(6, len(r.Improvements))] {
		fmt.Fprintf(&b, "\n- [%s] %s：%s", item.Priority, strings.TrimSpace(item.Title), strings.TrimSpace(item.Detail))
	}
	b.WriteString("\n分项评分概览：")
	for _, item := range r.Aspects[:min(5, len(r.Aspects))] {
		fmt.Fprintf(&b, "\n- %s：%d/10", strings.TrimSpace(item.Name), *item.Score)
	}
	return b.String()
}

// Preserve the Python limits in Unicode code points, including role labels.
func interviewTranscript(history []historyItem, question string) string {
	text := make([]rune, 0, 12000)
	add := func(role, content string) {
		if len(text) > 0 {
			text = append(text, '\n')
		}
		label := "[候选人] "
		if role == "assistant" {
			label = "[面试官] "
		}
		text = append(text, []rune(label)...)
		for i, c := range []rune(content) {
			if i >= 2000 || len(text) >= 12000 {
				break
			}
			text = append(text, c)
		}
	}
	for _, m := range history {
		if len(text) >= 12000 {
			break
		}
		add(m.Role, m.Content)
	}
	if len(text) < 12000 {
		add("user", question)
	}
	return string(text[:min(len(text), 12000)])
}

func (s chatSnapshot) feedbackMessages() []historyItem {
	msgs := []historyItem{{"system", interviewEvaluator}}
	if s.Prior != nil && *s.Prior != "" {
		msgs = append(msgs, historyItem{"system", "目标 JD 结构化结果（可用于打分与改进建议）：\n" + *s.Prior})
	}
	if s.Resume != nil && *s.Resume != "" {
		text := []rune(*s.Resume)
		msgs = append(msgs, historyItem{"system", "候选人简历摘要（可用于打分与改进建议）：\n" + string(text[:min(8000, len(text))])})
	}
	return append(msgs, historyItem{"user", interviewTranscript(s.History, s.Request.Content)})
}

func (p *chatProvider) feedback(ctx context.Context, s chatSnapshot) (runOutput, error) {
	raw, err := p.completeText(ctx, s.feedbackMessages(), 0)
	if err != nil {
		return runOutput{}, err
	}
	return parseInterviewReport(raw)
}

const interviewEvaluator = `你是一位面试复盘评审器。你会收到一次模拟面试的完整对话记录（包含“面试官提问/追问”和“候选人回答”）。

你的任务：
1. 给出 0-10 的总体评分（整数）与一句话总体总结
2. 按维度给出分项评分（0-10 整数）和每个维度的改进建议
3. 汇总 3-6 条面试改进建议（按优先级）

输出要求：
- 仅输出严格 JSON，不要输出 Markdown 或额外文字
- JSON 结构固定为：
{
  "overallScore": number,
  "overallSummary": string,
  "aspects": [
    { "name": string, "score": number, "reason": string }
  ],
  "improvements": [
    { "title": string, "detail": string, "priority": "high"|"medium"|"low" }
  ]
}
其中：
- score 必须是整数（0-10）
- overallScore 是整数
- improvements 的 priority 只能取 high/medium/low
`
