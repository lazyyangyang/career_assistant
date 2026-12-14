package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

type emitText func(string)

// NDJSON ends with an explicit done record. An early EOF is never success.
func readExecutorStream(body io.Reader, emit emitText) (runOutput, error) {
	bad := errors.New("invalid executor stream")
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, 2<<20)
	var text strings.Builder
	count := 0
	for scanner.Scan() {
		var frame struct {
			Token      string  `json:"token"`
			Done       bool    `json:"done"`
			Structured *string `json:"structured_json"`
		}
		if !utf8.Valid(scanner.Bytes()) || json.Unmarshal(scanner.Bytes(), &frame) != nil {
			return runOutput{}, bad
		}
		if frame.Done {
			if frame.Token != "" || strings.TrimSpace(text.String()) == "" || frame.Structured != nil && !json.Valid([]byte(*frame.Structured)) {
				return runOutput{}, bad
			}
			return runOutput{text.String(), frame.Structured}, nil
		}
		count += utf8.RuneCountInString(frame.Token)
		if count > 100000 || frame.Token == "" || frame.Structured != nil {
			return runOutput{}, bad
		}
		text.WriteString(frame.Token)
		emit(frame.Token)
	}
	return runOutput{}, bad
}

func streamProgress(ctx context.Context, e *runEvents, j claimedRun) emitText {
	v := runView{ID: j.id, Session: j.sid, Assistant: j.reply, Status: "running", Phase: "analysis", Attempt: j.attempt}
	// Redis failures disable live updates for this attempt, never repeat execution.
	live := e != nil && e.publish(ctx, v, "status", map[string]string{"phase": v.Phase}) == nil
	return func(token string) {
		if !live || ctx.Err() != nil {
			return
		}
		v.Result += token
		live = e.publish(ctx, v, "token", map[string]string{"content": token}) == nil
	}
}
