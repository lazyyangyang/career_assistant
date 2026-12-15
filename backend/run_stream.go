package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var cursorRE = regexp.MustCompile("^[0-9]{1,20}-[0-9]{1,20}$")

func validCursor(s string) bool {
	if !cursorRE.MatchString(s) {
		return false
	}
	for _, part := range strings.Split(s, "-") {
		if _, err := strconv.ParseUint(part, 10, 64); err != nil {
			return false
		}
	}
	return true
}

type eventWriter struct {
	w   http.ResponseWriter
	ctl *http.ResponseController
}

func (s eventWriter) send(id, name string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	// Replace the API's fixed write deadline with a bounded per-write deadline.
	if err = s.ctl.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	prefix := ""
	if id != "" {
		prefix = "id: " + id + "\n"
	}
	if _, err = fmt.Fprintf(s.w, "%sevent: %s\ndata: %s\n\n", prefix, name, b); err != nil {
		return err
	}
	return s.ctl.Flush()
}

func (a authAPI) observe(events *runEvents) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		id := r.PathValue("id")
		initial, stop := context.WithTimeout(r.Context(), 4*time.Second)
		u, ok := a.currentUser(w, r.WithContext(initial))
		if !ok {
			stop()
			return
		}
		after := r.URL.Query().Get("after")
		if !r.URL.Query().Has("after") {
			after = "0-0"
		}
		if !validCursor(after) {
			stop()
			failure(w, 422, "无效事件游标")
			return
		}
		if !validID.MatchString(id) {
			stop()
			failure(w, 404, "任务不存在")
			return
		}
		v, err := readRun(initial, a.db, u.ID, "id=?", id)
		var usage []byte
		if err == nil {
			err = a.db.QueryRowContext(initial, "SELECT JSON_EXTRACT(input_json,'$.attachment_usage') FROM chat_runs WHERE id=? AND user_id=?", id, u.ID).Scan(&usage)
		}
		stop()
		if errors.Is(err, sql.ErrNoRows) {
			failure(w, 404, "任务不存在")
			return
		}
		if err != nil {
			unavailable(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("X-Accel-Buffering", "no")
		s := eventWriter{w, http.NewResponseController(w)}
		defer s.ctl.SetWriteDeadline(time.Time{})
		if len(usage) > 0 && s.send("", "attachment_context", json.RawMessage(usage)) != nil {
			return
		}
		empty := struct{}{}
		fail := func() { _ = s.send("", "unavailable", empty) }
		finish := func() {
			if s.send("", "snapshot", v) == nil {
				_ = s.send("", terminalName(v.Status), v)
			}
		}
		active := func() bool { return v.Status == "queued" || v.Status == "running" }
		if !active() {
			finish()
			return
		}
		if events == nil {
			fail()
			return
		}
		// The full replacement is authoritative even when after is stale or trimmed.
		cursor := after
		var brokenAt string
		reset := true
		for r.Context().Err() == nil {
			if reset {
				current, next, e := events.snapshot(r.Context(), v)
				if e != nil {
					fail()
					return
				}
				// A surviving stream without its snapshot can have a permanent gap.
				if brokenAt != "" && brokenAt == next {
					fail()
					return
				}
				brokenAt = ""
				if s.send(next, "snapshot", current) != nil {
					return
				}
				cursor = next
				reset = false
			}
			batch, e := events.read(r.Context(), id, cursor)
			if r.Context().Err() != nil {
				return
			}
			// Recheck after every blocking read, before releasing another batch.
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			who, authErr := a.lookupUser(r.WithContext(ctx))
			if errors.Is(authErr, sql.ErrNoRows) {
				cancel()
				_ = s.send("", "auth_expired", empty)
				return
			}
			if authErr != nil || who.ID != u.ID {
				cancel()
				fail()
				return
			}
			v, err = readRun(ctx, a.db, u.ID, "id=?", id)
			cancel()
			if err != nil {
				fail()
				return
			}
			if !active() {
				finish()
				return
			}
			if e != nil {
				fail()
				return
			}
			if len(batch) == 0 {
				// Also heal a lost stream when its snapshot survives.
				reset = true
				continue
			}
			for _, msg := range batch {
				name, _ := msg.Values["event"].(string)
				data, _ := msg.Values["data"].(string)
				if msg.Values["prev"] != cursor || msg.Values["attempt"] != strconv.Itoa(v.Attempt) || name != "token" && name != "status" {
					brokenAt = cursor
					reset = true
					break
				}
				if !json.Valid([]byte(data)) {
					fail()
					return
				}
				if s.send(msg.ID, name, json.RawMessage(data)) != nil {
					return
				}
				cursor = msg.ID
			}
		}
	}
}
