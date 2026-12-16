package main

type preparedEvidence struct {
	retrievalHit
	EvidenceID string `json:"evidence_id"`
	State      string `json:"state"`
}

type interviewBudget struct {
	Messages []historyItem
	Evidence []preparedEvidence
	Excluded []map[string]any
	Usage    map[string]any
}

func (t *turnContext) messages(reason string, evidence []preparedEvidence) ([]historyItem, error) {
	instructions := projectQuestionPrompt
	if rule, ok := questionFocusRules[t.Focus]; ok && reason != "retrieval_skipped_introduction" && reason != "retrieval_skipped_clarification" {
		instructions += "\n本轮唯一考察维度是“" + t.Focus + "”。" + rule + "\n即使历史回答不足或资料主题重复，也应在这个维度内继续澄清，不能自行换维度。"
	}
	snapshot := t.Scope.Snapshot
	body, err := turnJSON(map[string]any{"resume": snapshot.Resume.Content, "jd": snapshot.JD, "history": t.History, "query": t.Query, "retrieval_state": reason, "evidence": evidence})
	if err != nil {
		return nil, err
	}
	return []historyItem{{"system", instructions}, {"user", string(body)}}, nil
}

func interviewMessageCost(messages []historyItem) int {
	cost := 32
	for _, m := range messages {
		cost += 32 + len(m.Content)
	}
	return cost
}

func (t *turnContext) budget(result *retrievalResult) (*interviewBudget, error) {
	cfg := t.Scope.Snapshot.Config
	model, _ := cfg["model"].(string)
	capacity, _ := cfg["context_tokens"].(float64)
	reserve, _ := cfg["output_tokens"].(float64)
	if model == "" || reserve < 1 || capacity <= reserve {
		return nil, uploadProblem{503, "INTERVIEW_CAPACITY_UNVERIFIED", "生成模型及容量尚未配置"}
	}
	b := &interviewBudget{Evidence: []preparedEvidence{}, Excluded: []map[string]any{}}
	messages, err := t.messages(result.State, b.Evidence)
	if err != nil {
		return nil, err
	}
	available := int(capacity - reserve)
	estimate := interviewMessageCost(messages)
	if estimate > available {
		return nil, uploadProblem{422, "INTERVIEW_BUDGET_EXCEEDED", "完整简历、JD 和对话超过预算"}
	}
	// The empty evidence array already accounts for both brackets. Only the
	// serialized object and (after the first) its comma increase the byte cost.
	for _, hit := range result.Selected {
		item := preparedEvidence{hit, newID(), "prepared"}
		raw, err := turnJSON(item)
		if err != nil {
			return nil, err
		}
		extra := len(raw)
		if len(b.Evidence) > 0 {
			extra++
		}
		if estimate+extra > available {
			b.Excluded = append(b.Excluded, map[string]any{"attachment_id": hit.Attachment, "ordinal": hit.Ordinal, "reason": "budget"})
			continue
		}
		estimate += extra
		b.Evidence = append(b.Evidence, item)
	}
	if len(result.Selected) > 0 && len(b.Evidence) == 0 {
		return nil, uploadProblem{422, "INTERVIEW_BUDGET_EXCEEDED", "没有完整证据块可放入预算"}
	}
	b.Messages, err = t.messages(result.State, b.Evidence)
	if err != nil {
		return nil, err
	}
	b.Usage = map[string]any{"method": "utf8-bytes-plus-message-overhead-v1", "input_estimate": estimate, "output_reserved": int(reserve), "context_tokens": int(capacity), "model": model, "config_version": cfg["version"]}
	return b, nil
}
