package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

type chatSession struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent_type"`
	Title    string    `json:"title"`
	Status   string    `json:"status"`
	ResumeID *string   `json:"resume_id"`
	JD       *string   `json:"jd_content"`
	Feedback *string   `json:"feedback"`
	Created  time.Time `json:"created_at"`
	Updated  time.Time `json:"updated_at"`
}

type chatMessage struct {
	ID               string            `json:"id"`
	Session          string            `json:"session_id"`
	Role             string            `json:"role"`
	Content          string            `json:"content"`
	Created          time.Time         `json:"created_at"`
	Updated          time.Time         `json:"updated_at"`
	Attachments      []json.RawMessage `json:"attachments"`
	ContextUsage     json.RawMessage   `json:"context_usage"`
	GenerationStatus *string           `json:"generation_status"`
}

func (a authAPI) chatRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/chat/sessions", authHandler(a.history, false))
	mux.Handle("GET /api/chat/sessions/{sid}/messages", authHandler(a.history, false))
	mux.Handle("DELETE /api/chat/sessions/{sid}", authHandler(a.history, false))
}

func (a authAPI) history(w http.ResponseWriter, r *http.Request) {
	u, ok := a.currentUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	sid := r.PathValue("sid")
	var data any
	var err error
	switch {
	case sid == "":
		data, err = listChatSessions(ctx, a.db, u.ID)
	case !validID.MatchString(sid):
		err = sql.ErrNoRows
	case r.Method == "DELETE":
		err = deleteChat(ctx, a.db, u.ID, sid)
	default:
		data, err = listChatMessages(ctx, a.db, u.ID, sid)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		failure(w, 404, "会话不存在")
	case errors.Is(err, errChatBusy):
		failure(w, 409, "会话正在生成，请稍后删除")
	case err != nil:
		failure(w, 503, "聊天数据库忙，请重试")
	case r.Method == "DELETE":
		w.WriteHeader(http.StatusNoContent)
	default:
		_ = json.NewEncoder(w).Encode(data)
	}
}

func listChatSessions(ctx context.Context, db *sql.DB, uid string) ([]chatSession, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,agent_type,title,status,resume_id,jd_content,feedback,created_at,updated_at
 FROM chat_sessions WHERE user_id=? ORDER BY updated_at DESC,id DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []chatSession{}
	for rows.Next() {
		var s chatSession
		if err := rows.Scan(&s.ID, &s.Agent, &s.Title, &s.Status, &s.ResumeID, &s.JD, &s.Feedback, &s.Created, &s.Updated); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// A single snapshot distinguishes a missing session from an empty one.
func listChatMessages(ctx context.Context, db *sql.DB, uid, sid string) ([]chatMessage, error) {
	rows, err := db.QueryContext(ctx, `SELECT m.id,m.role,m.content,m.created_at,m.updated_at
 FROM chat_sessions s LEFT JOIN chat_messages m ON m.session_id=s.id
 WHERE s.user_id=? AND s.id=? ORDER BY m.ordinal`, uid, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []chatMessage{}
	found := false
	for rows.Next() {
		found = true
		var id, role, content sql.NullString
		var created, updated sql.NullTime
		if err := rows.Scan(&id, &role, &content, &created, &updated); err != nil {
			return nil, err
		}
		if id.Valid {
			out = append(out, chatMessage{ID: id.String, Session: sid, Role: role.String, Content: content.String, Created: created.Time, Updated: updated.Time, Attachments: []json.RawMessage{}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, sql.ErrNoRows
	}
	return out, nil
}

func deleteChat(ctx context.Context, db *sql.DB, uid, sid string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s, err := lockChat(ctx, tx, uid, sid)
	if err != nil {
		return err
	}
	if s.pending.Valid {
		return errChatBusy
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM chat_sessions WHERE user_id=? AND id=?", uid, sid); err != nil {
		return err
	}
	return tx.Commit()
}
