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
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT m.id,m.role,m.content,m.created_at,m.updated_at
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
	if len(out) > 0 {
		installed, e := hasFileLinks(ctx, tx)
		if e != nil {
			return nil, e
		}
		if installed {
			links, e := tx.QueryContext(ctx, `SELECT m.id,c.snapshot,JSON_EXTRACT(r.input_json,'$.attachment_usage'),r.status
 FROM chat_messages m JOIN chat_message_attachments c ON c.message_id=m.id
 LEFT JOIN chat_runs r ON r.user_message_id=m.id AND r.session_id=m.session_id AND r.user_id=?
 WHERE m.session_id=? ORDER BY m.ordinal,c.ordinal`, uid, sid)
			if e != nil {
				return nil, e
			}
			defer links.Close()
			byID := map[string]*chatMessage{}
			for i := range out {
				byID[out[i].ID] = &out[i]
			}
			for links.Next() {
				var id string
				var snapshot, usage []byte
				var status *string
				if e = links.Scan(&id, &snapshot, &usage, &status); e != nil {
					return nil, e
				}
				msg := byID[id]
				msg.Attachments = append(msg.Attachments, json.RawMessage(snapshot))
				msg.ContextUsage = usage
				msg.GenerationStatus = status
			}
			if e = links.Err(); e != nil {
				return nil, e
			}
		}
	}
	return out, tx.Commit()
}

// M04 and M05 databases can serve history before migration 006.
func hasFileLinks(ctx context.Context, tx *sql.Tx) (bool, error) {
	var installed bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='chat_message_attachments')").Scan(&installed)
	return installed, err
}

func sessionFileLinks(ctx context.Context, tx *sql.Tx) (string, error) {
	installed, err := snapshotsInstalled(ctx, tx)
	if err != nil {
		return "", err
	}
	q := "SELECT m.session_id,c.attachment_id FROM chat_message_attachments c JOIN chat_messages m ON m.id=c.message_id"
	if installed {
		q += " UNION ALL SELECT s.session_id,i.attachment_id FROM interview_materials i JOIN interview_snapshots s ON s.id=i.snapshot_id"
	}
	return q, nil
}

func deleteChat(ctx context.Context, db *sql.DB, uid, sid string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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
	installed, err := hasFileLinks(ctx, tx)
	if err != nil {
		return err
	}
	var linked []string
	var links string
	if installed {
		links, err = sessionFileLinks(ctx, tx)
		if err != nil {
			return err
		}
		rows, e := tx.QueryContext(ctx, "SELECT a.id FROM attachments a JOIN ("+links+") l ON l.attachment_id=a.id WHERE l.session_id=? AND a.user_id=? ORDER BY a.id FOR UPDATE", sid, uid)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			if len(linked) == 0 || linked[len(linked)-1] != id {
				linked = append(linked, id)
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM chat_sessions WHERE user_id=? AND id=?", uid, sid); err != nil {
		return err
	}
	// The cascade removed only this session's links. Start retention on last release.
	for _, id := range linked {
		_, err = tx.ExecContext(ctx, `UPDATE attachments SET updated_at=CURRENT_TIMESTAMP(6)
 WHERE id=? AND user_id=? AND NOT EXISTS(SELECT 1 FROM (`+links+`) l WHERE attachment_id=?)`, id, uid, id)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
