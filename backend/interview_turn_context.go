package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

var invalidPair = uploadProblem{409, "INTERVIEW_PAIRING_INVALID", "回答必须对应最近的有效问题"}

type turnInput struct {
	Project     *string  `json:"project"`
	Attachments []string `json:"project_attachment_ids"`
	Focus       string   `json:"focus"`
	Purpose     string   `json:"purpose"`
	Previous    *string  `json:"previous_question_id"`
	Answer      *string  `json:"answer_id"`
}

type turnContext struct {
	Scope   *retrievalScope
	Query   json.RawMessage
	History []map[string]any
	Focus   string
}

func turnJSON(value any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Only completed logical turns enter the prompt. The answer stored in each
// historical turn belongs to the preceding question, not the generated one.
func loadTurnContext(ctx context.Context, tx *sql.Tx, uid, sid, runID string, in turnInput) (*turnContext, error) {
	if in.Focus == "" || utf8.RuneCountInString(in.Focus) > 1000 || in.Project != nil && utf8.RuneCountInString(*in.Project) > 200 ||
		(in.Purpose != "" && in.Purpose != "question" && in.Purpose != "introduction" && in.Purpose != "clarification") {
		return nil, uploadProblem{422, "INTERVIEW_INPUT_INVALID", "面试轮次参数无效"}
	}
	if (in.Previous == nil) != (in.Answer == nil) {
		return nil, invalidPair
	}
	scope, err := validateRetrievalScope(ctx, tx, uid, sid, in.Attachments)
	if err != nil {
		return nil, err
	}
	var userMessage string
	err = tx.QueryRowContext(ctx, "SELECT user_message_id FROM chat_runs WHERE id=? AND session_id=? AND user_id=?", runID, sid, uid).Scan(&userMessage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingProject
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.completed_number,r.assistant_message_id,
 JSON_OBJECT('question_id',t.payload->'$.question_id','question',t.payload->'$.result.question',
 'previous_question_id',t.payload->'$.input.previous_question_id','answer_id',t.payload->'$.input.answer_id',
 'answer',t.payload->'$.query.answer','focus',t.payload->'$.input.focus')
 FROM interview_turns t JOIN chat_runs r ON r.id=t.run_id
 WHERE t.snapshot_id=? AND t.status='completed' AND r.user_id=? AND r.session_id=?
 ORDER BY t.completed_number`, scope.SnapshotID, uid, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := []map[string]any{}
	topics := []map[string]any{}
	latest := ""
	for rows.Next() {
		var n int
		var id string
		var raw []byte
		if err = rows.Scan(&n, &id, &raw); err != nil {
			return nil, err
		}
		var h map[string]any
		if json.Unmarshal(raw, &h) != nil || n != len(history)+1 || h["question_id"] != id {
			return nil, invalidPair
		}
		question, _ := h["question"].(string)
		focus, _ := h["focus"].(string)
		if question == "" || focus == "" {
			return nil, invalidPair
		}
		history = append(history, h)
		topics = append(topics, map[string]any{"focus": focus, "question_id": id})
		latest = id
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var question, answer *string
	if in.Previous != nil {
		if latest == "" || *in.Previous != latest || *in.Answer != userMessage {
			return nil, invalidPair
		}
		err = tx.QueryRowContext(ctx, `SELECT q.content,a.content FROM chat_messages q JOIN chat_messages a ON a.session_id=q.session_id
 WHERE q.id=? AND q.session_id=? AND q.role='assistant' AND a.id=? AND a.role='user'
 AND a.ordinal>q.ordinal AND a.created_at>=q.created_at`, latest, sid, userMessage).Scan(&question, &answer)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalidPair
		}
		if err != nil {
			return nil, err
		}
		switch strings.TrimSpace(*answer) {
		case "", "结束", "结束面试", "面试结束":
			return nil, invalidPair
		}
	} else if latest != "" {
		return nil, invalidPair
	}
	query, err := turnJSON(map[string]any{"project": in.Project, "focus": in.Focus, "jd": scope.Snapshot.JD,
		"previous_question": question, "answer": answer, "asked_topics": topics})
	if err != nil {
		return nil, err
	}
	return &turnContext{scope, query, history, in.Focus}, nil
}
