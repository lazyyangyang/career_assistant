package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type resume struct {
	ID      string    `json:"id"`
	Version int       `json:"version"`
	Title   string    `json:"title"`
	Content string    `json:"content"`
	Active  bool      `json:"is_active"`
	Created time.Time `json:"created_at"`
	Updated time.Time `json:"updated_at"`
}
type resumeInput struct {
	Title   *string `json:"title"`
	Content string  `json:"content"`
	Active  *bool   `json:"is_active"`
}

func (a authAPI) resumeRoutes(m *http.ServeMux) {
	for _, route := range []string{"POST /api/resumes", "POST /api/resumes/upload", "GET /api/resumes", "GET /api/resumes/{id}", "PATCH /api/resumes/{id}", "DELETE /api/resumes/{id}"} {
		m.Handle(route, authHandler(a.resumes, false))
	}
}

func (a authAPI) resumes(w http.ResponseWriter, r *http.Request) {
	u, ok := a.currentUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	var data any
	var err error
	code := 200
	switch r.Method {
	case "GET", "HEAD":
		if id == "" {
			data, err = listResumes(ctx, a.db, u.ID)
		} else {
			data, err = getResume(ctx, a.db, u.ID, id)
		}
	default:
		var in resumeInput
		if r.Pattern == "POST /api/resumes/upload" {
			in, ok = resumeUpload(w, r)
			if !ok {
				return
			}
		} else if r.Method != "DELETE" {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxResumeBytes))
			var fields map[string]json.RawMessage
			if dec.Decode(&fields) != nil || fields == nil || dec.Decode(new(any)) != io.EOF || !in.read(fields, r.Method == "POST") {
				failure(w, 422, "请检查简历标题、正文和启用状态")
				return
			}
		}
		data, err = writeResume(ctx, a.db, u.ID, id, r.Method, in)
		if r.Method == "POST" {
			code = 201
		}
		if r.Method == "DELETE" {
			code = 204
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, 404, "简历不存在")
		return
	}
	if err != nil {
		failure(w, 503, "简历服务忙，请稍后重试")
		return
	}
	w.WriteHeader(code)
	if code != 204 {
		_ = json.NewEncoder(w).Encode(data)
	}
}

func (in *resumeInput) read(fields map[string]json.RawMessage, create bool) bool {
	if v, ok := fields["title"]; ok {
		if json.Unmarshal(v, &in.Title) != nil {
			return false
		}
		if in.Title != nil && (*in.Title == "" || utf8.RuneCountInString(*in.Title) > 128) {
			return false
		}
	}
	if v, ok := fields["is_active"]; ok {
		if json.Unmarshal(v, &in.Active) != nil || (create && in.Active == nil) {
			return false
		}
	}
	if !create {
		return true
	}
	if in.Title == nil || json.Unmarshal(fields["content"], &in.Content) != nil {
		return false
	}
	*in.Title = strings.TrimSpace(*in.Title)
	in.Content = strings.TrimSpace(in.Content)
	return *in.Title != "" && in.Content != ""
}

const resumeSelect = "SELECT id,version,title,content,is_active,created_at,updated_at FROM resumes WHERE user_id=?"

type rowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanResume(row interface{ Scan(...any) error }) (resume, error) {
	var v resume
	err := row.Scan(&v.ID, &v.Version, &v.Title, &v.Content, &v.Active, &v.Created, &v.Updated)
	return v, err
}
func getResume(ctx context.Context, q rowQuery, uid, id string) (resume, error) {
	if !validID.MatchString(id) {
		return resume{}, sql.ErrNoRows
	}
	return scanResume(q.QueryRowContext(ctx, resumeSelect+" AND id=?", uid, id))
}
func listResumes(ctx context.Context, db *sql.DB, uid string) ([]resume, error) {
	rows, err := db.QueryContext(ctx, resumeSelect+" ORDER BY version DESC", uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []resume{}
	for rows.Next() {
		v, err := scanResume(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Lock one owner before computing the next version or changing the active row.
func writeResume(ctx context.Context, db *sql.DB, uid, id, method string, in resumeInput) (resume, error) {
	var v resume
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	var owner string
	if err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=? FOR UPDATE", uid).Scan(&owner); err != nil {
		return v, err
	}
	if method == "POST" {
		v = resume{ID: newID(), Title: *in.Title, Content: in.Content, Active: true}
		err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0)+1 FROM resumes WHERE user_id=?", uid).Scan(&v.Version)
	} else {
		v, err = getResume(ctx, tx, uid, id)
	}
	if err != nil {
		return v, err
	}
	if method == "DELETE" {
		_, err = tx.ExecContext(ctx, "DELETE FROM resumes WHERE user_id=? AND id=?", uid, id)
		if err == nil && v.Active {
			_, err = tx.ExecContext(ctx, "UPDATE resumes SET is_active=1 WHERE user_id=? ORDER BY version DESC LIMIT 1", uid)
		}
		if err != nil {
			return v, err
		}
		return v, tx.Commit()
	}
	if in.Active != nil {
		v.Active = *in.Active
	}
	if v.Active {
		_, err = tx.ExecContext(ctx, "UPDATE resumes SET is_active=0 WHERE user_id=? AND is_active=1 AND id<>?", uid, v.ID)
		if err != nil {
			return v, err
		}
	}
	if method == "POST" {
		_, err = tx.ExecContext(ctx, "INSERT INTO resumes(id,user_id,version,title,content,is_active) VALUES(?,?,?,?,?,?)", v.ID, uid, v.Version, v.Title, v.Content, v.Active)
	} else {
		if in.Title != nil && strings.TrimSpace(*in.Title) != "" {
			v.Title = strings.TrimSpace(*in.Title)
		}
		_, err = tx.ExecContext(ctx, "UPDATE resumes SET title=?,is_active=? WHERE user_id=? AND id=?", v.Title, v.Active, uid, id)
	}
	if err != nil {
		return v, err
	}
	v, err = getResume(ctx, tx, uid, v.ID)
	if err != nil {
		return v, err
	}
	return v, tx.Commit()
}
