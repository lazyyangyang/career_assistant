package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

var (
	errChatBusy     = errors.New("chat generation pending")
	errChatConflict = errors.New("chat agent, resume or status conflict")
	errStaleReply   = errors.New("reply no longer pending")
)

type lockedChat struct {
	agent, status   string
	resume, pending sql.NullString
}

func lockChat(ctx context.Context, tx *sql.Tx, uid, sid string) (lockedChat, error) {
	var s lockedChat
	if !validID.MatchString(sid) {
		return s, sql.ErrNoRows
	}
	err := tx.QueryRowContext(ctx, `SELECT agent_type,status,resume_id,pending_message_id
 FROM chat_sessions WHERE user_id=? AND id=? FOR UPDATE`, uid, sid).Scan(&s.agent, &s.status, &s.resume, &s.pending)
	return s, err
}

type chatInput struct {
	WithFiles                           bool
	SessionID, Agent, ResumeID, Content string
	JD                                  *string
}
type chatTurn struct {
	SessionID, UserMessageID, AssistantMessageID string
}

// The task caller owns the transaction. Commit the message pair with task
// admission, or roll back all writes together on any error.
func beginChatTurn(ctx context.Context, tx *sql.Tx, uid string, in chatInput) (chatTurn, error) {
	var turn chatTurn
	if !in.WithFiles && strings.TrimSpace(in.Content) == "" || (in.Agent != "jd" && in.Agent != "resume" && in.Agent != "interview") {
		return turn, errChatConflict
	}
	sid := in.SessionID
	if sid == "" {
		var resume *string
		if in.ResumeID != "" {
			if !validID.MatchString(in.ResumeID) {
				return turn, sql.ErrNoRows
			}
			var id string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM resumes WHERE user_id=? AND id=? FOR SHARE", uid, in.ResumeID).Scan(&id); err != nil {
				return turn, err
			}
			resume = &id
		}
		title := []rune(in.Content)
		if strings.TrimSpace(in.Content) == "" {
			title = []rune("附件分析")
		}
		if len(title) > 40 {
			title = title[:40]
		}
		sid = newID()
		_, err := tx.ExecContext(ctx, `INSERT INTO chat_sessions(id,user_id,agent_type,title,resume_id,jd_content)
 VALUES(?,?,?,?,?,?)`, sid, uid, in.Agent, string(title), resume, in.JD)
		if err != nil {
			return turn, err
		}
	} else {
		s, err := lockChat(ctx, tx, uid, sid)
		if err != nil {
			return turn, err
		}
		if s.agent == "interview" {
			installed, e := snapshotsInstalled(ctx, tx)
			if e != nil {
				return turn, e
			}
			if installed {
				var id string
				e = tx.QueryRowContext(ctx, "SELECT id FROM interview_snapshots WHERE session_id=? FOR SHARE", sid).Scan(&id)
				if e == nil {
					return turn, projectModeConflict
				}
				if !errors.Is(e, sql.ErrNoRows) {
					return turn, e
				}
			}
		}
		if s.pending.Valid {
			return turn, errChatBusy
		}
		if s.status != "active" || s.agent != in.Agent || (in.ResumeID != "" && in.ResumeID != s.resume.String) {
			return turn, errChatConflict
		}
	}

	var next int64
	err := tx.QueryRowContext(ctx, "SELECT ordinal FROM chat_messages WHERE session_id=? ORDER BY ordinal DESC LIMIT 1 FOR UPDATE", sid).Scan(&next)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return turn, err
	}
	turn = chatTurn{sid, newID(), newID()}
	_, err = tx.ExecContext(ctx, `INSERT INTO chat_messages(id,session_id,ordinal,role,content)
 VALUES(?,?,?,'user',?),(?,?,?,'assistant','')`, turn.UserMessageID, sid, next+1, in.Content, turn.AssistantMessageID, sid, next+2)
	if err != nil {
		return chatTurn{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE chat_sessions SET pending_message_id=?,jd_content=COALESCE(jd_content,?)
 WHERE id=? AND user_id=?`, turn.AssistantMessageID, in.JD, sid, uid)
	return turn, err
}

// A delayed completion must never overwrite the next turn's reply.
func finishChatTurn(ctx context.Context, tx *sql.Tx, uid, sid, replyID, content string) error {
	s, err := lockChat(ctx, tx, uid, sid)
	if err != nil {
		return err
	}
	if !s.pending.Valid || s.pending.String != replyID {
		return errStaleReply
	}
	// Empty content is valid for an interrupted turn. Verify existence even
	// when MySQL reports no changed rows for an unchanged placeholder.
	var id string
	if err = tx.QueryRowContext(ctx, "SELECT id FROM chat_messages WHERE id=? AND session_id=? AND role='assistant' FOR UPDATE", replyID, sid).Scan(&id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE chat_messages SET content=? WHERE session_id=? AND id=?", content, sid, replyID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE chat_sessions SET pending_message_id=NULL WHERE id=? AND user_id=?", sid, uid)
	return err
}
