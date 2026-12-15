package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

type runRequest struct {
	fileSelection
	Client        string         `json:"client_request_id"`
	Session       string         `json:"session_id"`
	Agent         string         `json:"agent_type"`
	Mode          string         `json:"mode"`
	Content       string         `json:"content"`
	Resume        string         `json:"resume_id"`
	JD            map[string]any `json:"jd_context"`
	End           bool           `json:"end_interview"`
	InterviewMode string         `json:"interview_mode,omitempty"`
	Fallback      string         `json:"retrieval_fallback,omitempty"`
}
type runView struct {
	ID         string  `json:"id"`
	Session    string  `json:"session_id"`
	Status     string  `json:"status"`
	Phase      string  `json:"phase"`
	Cancel     bool    `json:"cancel_requested"`
	Result     string  `json:"result_text"`
	Structured *string `json:"structured_json"`
	Error      *string `json:"error_code"`
	Attempt    int     `json:"attempt"`
	Assistant  string  `json:"assistant_message_id"`
}

const runSelect = `SELECT id,session_id,status,phase,cancel_requested,result_text,structured_json,error_code,attempt,assistant_message_id
 FROM chat_runs WHERE user_id=? AND `

func readRun(ctx context.Context, q rowQuery, uid, filter, id string) (runView, error) {
	var v runView
	err := q.QueryRowContext(ctx, runSelect+filter, uid, id).Scan(&v.ID, &v.Session, &v.Status, &v.Phase, &v.Cancel, &v.Result, &v.Structured, &v.Error, &v.Attempt, &v.Assistant)
	return v, err
}

type runError struct {
	code int
	msg  string
}

func (e runError) Error() string { return e.msg }

func parseRun(r io.Reader) (runRequest, error) {
	req := runRequest{Agent: "jd", Mode: "new"}
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	d.UseNumber()
	bad := runError{422, "任务参数无效或包含尚未支持的资料面试字段"}
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
		return req, bad
	}
	if req.InterviewMode == "ordinary" {
		req.InterviewMode = ""
	}
	if req.Fallback == "none" {
		req.Fallback = ""
	}
	if req.InterviewMode != "" || req.Fallback != "" || strings.TrimSpace(req.Client) == "" || utf8.RuneCountInString(req.Client) > 128 || (!req.selected() && strings.TrimSpace(req.Content) == "") || utf8.RuneCountInString(req.Content) > 50000 {
		return req, bad
	}
	if req.Agent != "jd" && req.Agent != "resume" && req.Agent != "interview" {
		return req, bad
	}
	if req.Mode != "new" && req.Mode != "followup" && req.Mode != "update" {
		return req, bad
	}
	if req.Mode != "new" && req.Session == "" || req.Mode == "update" && req.Agent != "jd" || req.End && req.Agent != "interview" {
		return req, bad
	}
	if !req.valid(req.Session) || req.selected() && req.ending() {
		return req, bad
	}
	req.ContextMode = ""
	if len(req.JD) == 0 {
		req.JD = nil
	}
	return req, nil
}

func (a authAPI) runRoutes(m *http.ServeMux, c runConfig) {
	handler := authHandler(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.currentUser(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		var v runView
		var err error
		switch {
		case r.Method == "POST" && r.PathValue("id") != "":
			id := r.PathValue("id")
			if !validID.MatchString(id) {
				failure(w, 404, "任务不存在")
				return
			}
			if _, e := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 16384)); e != nil {
				failure(w, 413, "请求体过大")
				return
			}
			v, err = stopRun(ctx, a.db, c, u.ID, id, true)
		case r.Method == "POST":
			if !c.enabled {
				failure(w, 503, "任务执行服务尚未启用")
				return
			}
			var req runRequest
			req, err = parseRun(http.MaxBytesReader(w, r.Body, 2<<20))
			if err == nil {
				v, err = submitRun(ctx, a.db, c, u.ID, req)
			}
		case r.PathValue("id") != "":
			id := r.PathValue("id")
			if !validID.MatchString(id) {
				failure(w, 404, "任务不存在")
				return
			}
			v, err = readRun(ctx, a.db, u.ID, "id=?", id)
		default:
			sid := r.URL.Query().Get("session_id")
			if sid == "" {
				failure(w, 422, "请指定会话")
				return
			}
			items := []runView{}
			if validID.MatchString(sid) {
				v, err = readRun(ctx, a.db, u.ID, "session_id=? ORDER BY created_at DESC,id DESC LIMIT 1", sid)
				if err == nil {
					items = append(items, v)
				}
			}
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				_ = json.NewEncoder(w).Encode(items)
				return
			}
		}
		if errors.Is(err, projectModeConflict) {
			projectError(w, err)
			return
		}
		var fileErr uploadProblem
		var problem runError
		switch {
		case err == nil:
			_ = json.NewEncoder(w).Encode(v)
		case errors.As(err, &fileErr):
			uploadFailure(w, fileErr)
		case errors.As(err, &problem):
			failure(w, problem.code, problem.msg)
		case errors.Is(err, sql.ErrNoRows):
			failure(w, 404, "任务、会话或简历不存在")
		case errors.Is(err, errChatBusy):
			failure(w, 409, "当前会话已有活动任务")
		case errors.Is(err, errChatConflict):
			failure(w, 409, "会话已结束或简历不一致")
		default:
			w.Header().Set("Retry-After", "1")
			failure(w, 503, "任务数据库忙，请稍后重试")
		}
	}, false)
	m.Handle("POST /api/chat/runs", handler)
	m.Handle("POST /api/chat/runs/{id}/cancel", handler)
	m.Handle("GET /api/chat/runs", handler)
	m.Handle("GET /api/chat/runs/{id}", handler)
}

func submitRun(ctx context.Context, db *sql.DB, c runConfig, uid string, r runRequest) (runView, error) {
	var v runView
	body, err := json.Marshal(r)
	if err != nil {
		return v, err
	}
	digest := sha256.Sum256(body)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	// Serialize admission across API processes. No external calls under this lock.
	var gate int
	if err = tx.QueryRowContext(ctx, "SELECT id FROM chat_admission WHERE id=1 FOR UPDATE").Scan(&gate); err != nil {
		return v, errors.New("admission unavailable")
	}
	var hash [32]byte
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT request_hash FROM chat_runs WHERE user_id=? AND client_request_id=? FOR SHARE", uid, r.Client).Scan(&raw)
	if err == nil {
		copy(hash[:], raw)
		if hash != digest {
			return v, runError{409, "请求 ID 已用于不同内容"}
		}
		return readRun(ctx, tx, uid, "client_request_id=?", r.Client)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	var total, mine int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(user_id=?),0) FROM chat_runs WHERE status IN ('queued','running')", uid).Scan(&total, &mine); err != nil {
		return v, err
	}
	if mine >= c.perUser {
		return v, runError{429, "活动任务数量已达上限"}
	}
	if total >= c.capacity {
		return v, runError{429, "任务队列已满"}
	}
	in := chatInput{WithFiles: r.selected(), SessionID: r.Session, Agent: r.Agent, Content: r.Content, ResumeID: r.Resume}
	if r.Session != "" {
		s, e := lockChat(ctx, tx, uid, r.Session)
		if e != nil {
			return v, e
		}
		if s.agent != r.Agent {
			return v, sql.ErrNoRows
		}
	}
	if r.Agent != "jd" && r.JD != nil {
		b, _ := json.Marshal(r.JD)
		jd := string(b)
		in.JD = &jd
	}
	turn, err := beginChatTurn(ctx, tx, uid, in)
	if err != nil {
		return v, err
	}
	snapshot, err := snapshotRun(ctx, tx, uid, r, turn)
	if err != nil {
		return v, err
	}
	id := newID()
	_, err = tx.ExecContext(ctx, `INSERT INTO chat_runs(id,user_id,session_id,user_message_id,assistant_message_id,client_request_id,request_hash,input_json,result_text)
 VALUES(?,?,?,?,?,?,?,?,'')`, id, uid, turn.SessionID, turn.UserMessageID, turn.AssistantMessageID, r.Client, digest[:], snapshot)
	if err != nil {
		return v, err
	}
	v, err = readRun(ctx, tx, uid, "id=?", id)
	if err != nil {
		return v, err
	}
	return v, tx.Commit()
}

type historyItem struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func snapshotRun(ctx context.Context, tx *sql.Tx, uid string, r runRequest, t chatTurn) (string, error) {
	var jd, resume *string
	err := tx.QueryRowContext(ctx, `SELECT s.jd_content,r.content FROM chat_sessions s LEFT JOIN resumes r ON r.id=s.resume_id AND r.user_id=s.user_id WHERE s.id=? AND s.user_id=?`, t.SessionID, uid).Scan(&jd, &resume)
	if err != nil {
		return "", err
	}
	var raw string
	var version int
	var previous []byte
	err = tx.QueryRowContext(ctx, `SELECT input_json->>'$.raw_jd',input_json->>'$.jd_version',JSON_EXTRACT(input_json,'$.attachment_extraction') FROM chat_runs WHERE session_id=? AND user_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, t.SessionID, uid).Scan(&raw, &version, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	switch r.Mode {
	case "new":
		raw = r.Content
		version++
	case "update":
		raw += "\n补充或修正信息：\n" + r.Content
		version++
	}
	if utf8.RuneCountInString(raw) > 50000 {
		return "", runError{422, "JD 累计内容超过上限，请新建分析"}
	}
	rows, err := tx.QueryContext(ctx, "SELECT role,content FROM chat_messages WHERE session_id=? AND id NOT IN (?,?) ORDER BY ordinal", t.SessionID, t.UserMessageID, t.AssistantMessageID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	history := []historyItem{}
	for rows.Next() {
		var m historyItem
		if err = rows.Scan(&m.Role, &m.Content); err != nil {
			return "", err
		}
		history = append(history, m)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	data := map[string]any{"request": r, "jd_version": version, "history": history, "agent_type": r.Agent, "resume_context": resume, "jd_context": jd, "end_interview": r.ending()}
	if r.selected() {
		if err = bindFiles(ctx, tx, uid, r, t, history, resume, jd, &raw, data); err != nil {
			return "", err
		}
	}
	if r.Agent == "jd" && (r.selected() && r.Mode != "followup" || len(previous) > 0 && r.Mode != "new") {
		b, total, ok := verifiedBudget()
		if !ok {
			return "", unverifiedModel
		}
		if len(previous) > 0 && r.Mode != "new" {
			var prior modelBudget
			if json.Unmarshal(previous, &prior) != nil || prior.Model != b.Model || prior.Endpoint != b.Endpoint {
				return "", unverifiedModel
			}
		}
		b.Input = len(raw) + len(jdInstruction) + 48
		if b.Input > total-b.Output {
			return "", budgetExceeded
		}
		data["attachment_extraction"] = b
	}
	data["raw_jd"] = raw
	body, err := json.Marshal(data)
	return string(body), err
}
func (r runRequest) ending() bool {
	return r.Agent == "interview" && (r.End || strings.Contains(r.Content, "结束面试") || strings.Contains(r.Content, "面试结束") || strings.TrimSpace(r.Content) == "结束")
}
