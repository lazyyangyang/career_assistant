package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"os"
	"strconv"
	"time"
)

type fileInfo struct {
	ID        string         `json:"id"`
	Name      string         `json:"filename"`
	Size      int64          `json:"size_bytes"`
	Upload    string         `json:"upload_status"`
	Parse     string         `json:"parse_status"`
	Version   int64          `json:"result_version"`
	Pages     *int           `json:"pages"`
	Coverage  map[string]int `json:"coverage"`
	Warnings  []string       `json:"warnings"`
	Failure   *string        `json:"failure_reason"`
	Actions   []string       `json:"allowed_actions"`
	key       sql.NullString
	protected bool
}

const fileProtected = `EXISTS(SELECT 1 FROM chat_message_attachments m WHERE m.attachment_id=a.id)
 OR EXISTS(SELECT 1 FROM attachment_jobs j WHERE j.attachment_id=a.id AND j.status IN ('queued','running'))`

func fileProtection(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	installed, err := snapshotsInstalled(ctx, tx)
	if err != nil {
		return false, err
	}
	q := "SELECT " + fileProtected
	if installed {
		q += " OR EXISTS(SELECT 1 FROM interview_materials i WHERE i.attachment_id=a.id)"
	}
	var protected bool
	err = tx.QueryRowContext(ctx, q+" FROM attachments a WHERE a.id=?", id).Scan(&protected)
	return protected, err
}

func ownedFile(ctx context.Context, tx *sql.Tx, id, uid string, write bool) (fileInfo, error) {
	v := fileInfo{ID: id, Actions: []string{}}
	missing := uploadProblem{404, "NOT_FOUND", "附件不存在"}
	if !validID.MatchString(id) {
		return v, missing
	}
	var coverage, warnings []byte
	q := `SELECT filename,size_bytes,upload_status,parse_status,result_version,coverage,warnings,storage_key
 FROM attachments WHERE id=? AND user_id=? AND deleted_at IS NULL`
	if write {
		q += " FOR UPDATE"
	}
	err := tx.QueryRowContext(ctx, q, id, uid).Scan(&v.Name, &v.Size, &v.Upload, &v.Parse, &v.Version, &coverage, &warnings, &v.key)
	if errors.Is(err, sql.ErrNoRows) {
		return v, missing
	}
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal(coverage, &v.Coverage); err != nil {
		return v, err
	}
	if err = json.Unmarshal(warnings, &v.Warnings); err != nil {
		return v, err
	}
	if pages, ok := v.Coverage["pages"]; ok {
		v.Pages = &pages
	}
	if (v.Upload == "failed" || v.Parse == "failed") && len(v.Warnings) > 0 {
		v.Failure = &v.Warnings[0]
	}
	if v.Upload == "uploaded" {
		if v.protected, err = fileProtection(ctx, tx, id); err != nil {
			return v, err
		}
		v.Actions = append(v.Actions, "download")
		if v.Parse == "failed" && !v.protected {
			v.Actions = append(v.Actions, "retry")
		}
		if v.deletable() {
			v.Actions = append(v.Actions, "delete")
		}
	}
	if v.previewable() {
		v.Actions = append(v.Actions, "preview")
	}
	return v, nil
}

func (v fileInfo) deletable() bool {
	return v.Upload == "uploaded" && !v.protected && v.Parse != "queued" && v.Parse != "processing"
}
func (v fileInfo) previewable() bool { return v.Parse == "ready" || v.Parse == "partial" }

func (v fileInfo) preview(ctx context.Context, tx *sql.Tx, r *http.Request) (any, error) {
	if !v.previewable() {
		return nil, uploadConflict
	}
	var cursor int64
	if q := r.URL.Query(); q.Has("cursor") {
		n, err := strconv.ParseInt(q.Get("cursor"), 10, 64)
		if err != nil || n < 0 {
			return nil, invalidUpload
		}
		cursor = n
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,page,section,text FROM attachment_segments
 WHERE attachment_id=? AND result_version=? AND ordinal>=? ORDER BY ordinal LIMIT 11`, v.ID, v.Version, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []map[string]any{}
	var next *int64
	for rows.Next() {
		var i int64
		var page *int
		var section *string
		var text string
		if err = rows.Scan(&i, &page, &section, &text); err != nil {
			return nil, err
		}
		if len(list) == 10 {
			next = &i
			break
		}
		list = append(list, map[string]any{"ordinal": i, "page": page, "section": section, "text": text})
	}
	return map[string]any{"segments": list, "result_version": v.Version, "next_cursor": next}, rows.Err()
}

func (v fileInfo) sessions(ctx context.Context, tx *sql.Tx, uid string) (any, error) {
	links, err := sessionFileLinks(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT s.id,s.title,s.agent_type FROM chat_sessions s WHERE s.user_id=? AND s.id IN (SELECT session_id FROM ("+links+") links WHERE attachment_id=?) ORDER BY s.created_at DESC,s.id", uid, v.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []map[string]string{}
	for rows.Next() {
		var id, title, agent string
		if err = rows.Scan(&id, &title, &agent); err != nil {
			return nil, err
		}
		list = append(list, map[string]string{"id": id, "title": title, "agent_type": agent})
	}
	return list, rows.Err()
}

func (v fileInfo) retry(ctx context.Context, tx *sql.Tx) (any, error) {
	if v.Upload != "uploaded" || v.Parse != "failed" || v.protected {
		return nil, uploadConflict
	}
	var generation int64
	err := tx.QueryRowContext(ctx, "SELECT version+1 FROM attachment_uploads WHERE attachment_id=? AND state='uploaded' FOR UPDATE", v.ID).Scan(&generation)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE attachment_uploads SET version=? WHERE attachment_id=?", generation, v.ID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE attachments SET parse_status='queued',warnings=JSON_ARRAY() WHERE id=?", v.ID); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO attachment_jobs(id,attachment_id,kind,generation,status) VALUES(?,?,'parse',?,'queued')", newID(), v.ID, generation)
	return map[string]int64{"generation": generation}, err
}

func retireFile(ctx context.Context, tx *sql.Tx, id string) error {
	installed, err := indexTables(ctx, tx)
	if err != nil {
		return err
	}
	if installed {
		if _, err = tx.ExecContext(ctx, "DELETE FROM interview_indexes WHERE attachment_id=?", id); err != nil {
			return err
		}
	}
	for _, q := range []string{
		"UPDATE attachment_uploads SET state=IF(state='canceled','canceled','expired'),reserved_bytes=0 WHERE attachment_id=?",
		"UPDATE attachments SET upload_status=IF(upload_status='canceled','canceled','expired'),deleted_at=COALESCE(deleted_at,UNIX_TIMESTAMP()),storage_key=NULL WHERE id=?",
		"DELETE FROM attachment_segments WHERE attachment_id=?",
		"DELETE FROM attachment_chunks WHERE upload_id=(SELECT id FROM attachment_uploads WHERE attachment_id=?)",
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

func storagePath() string {
	if p := os.Getenv("ATTACHMENT_STORAGE_ROOT"); p != "" {
		return p
	}
	return ".attachment-data"
}

func (a authAPI) fileRoutes(mux *http.ServeMux, s *attachments) {
	for _, route := range []struct{ method, action string }{{"GET", ""}, {"GET", "/preview"}, {"GET", "/sessions"}, {"GET", "/download"}, {"POST", "/retry"}, {"DELETE", ""}} {
		mux.Handle(route.method+" /api/attachments/{file}"+route.action, authHandler(func(w http.ResponseWriter, r *http.Request) {
			u, ok := a.currentUser(w, r)
			if !ok {
				return
			}
			if route.method == "POST" && s == nil {
				uploadFailure(w, errors.New("uploads disabled"))
				return
			}
			ctx := r.Context()
			write := route.method != "GET"
			opts := &sql.TxOptions{ReadOnly: !write, Isolation: sql.LevelRepeatableRead}
			if write {
				opts.Isolation = sql.LevelReadCommitted
			}
			tx, err := a.db.BeginTx(ctx, opts)
			if err != nil {
				uploadFailure(w, err)
				return
			}
			defer tx.Rollback()
			v, err := ownedFile(ctx, tx, r.PathValue("file"), u.ID, write)
			if err != nil {
				uploadFailure(w, err)
				return
			}
			var data any = v
			status := 200
			var store *attachmentStore
			if route.action == "/download" || route.method == "DELETE" {
				if s != nil {
					store = s.store
				} else {
					root, e := os.OpenRoot(storagePath())
					if e != nil {
						uploadFailure(w, e)
						return
					}
					defer root.Close()
					store = &attachmentStore{root: root}
				}
			}
			switch route.action {
			case "/preview":
				data, err = v.preview(ctx, tx, r)
			case "/sessions":
				data, err = v.sessions(ctx, tx, u.ID)
			case "/retry":
				status = 202
				data, err = v.retry(ctx, tx)
			case "/download":
				if v.Upload != "uploaded" || !v.key.Valid {
					uploadFailure(w, uploadConflict)
					return
				}
				f, e := store.openObject(v.ID, nil)
				if e != nil {
					uploadFailure(w, e)
					return
				}
				defer f.Close()
				stat, e := f.Stat()
				if e != nil || stat.Size() != v.Size {
					uploadFailure(w, errIntegrity)
					return
				}
				if e = tx.Commit(); e != nil {
					uploadFailure(w, e)
					return
				}
				_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute))
				w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": v.Name}))
				w.Header().Set("Cache-Control", "private, no-store")
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				http.ServeContent(w, r, v.Name, stat.ModTime(), f)
				return
			default:
				if route.method == "DELETE" {
					if !v.deletable() {
						uploadFailure(w, uploadConflict)
						return
					}
					status = 204
					err = retireFile(ctx, tx, v.ID)
				}
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				uploadFailure(w, err)
				return
			}
			if status == 204 {
				if err = removeOriginal(store.root, v.ID); err != nil {
					uploadFailure(w, err)
					return
				}
				w.WriteHeader(status)
				return
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(data)
		}, false))
	}
}

func removeOriginal(root *os.Root, id string) error {
	key, err := objectKey(id, nil)
	if err != nil {
		return err
	}
	dir, err := root.Lstat(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !dir.IsDir() {
		return os.ErrInvalid
	}
	err = root.Remove(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
