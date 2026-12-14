package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var uploadConflict = uploadProblem{409, "STATE_CONFLICT", "当前状态不允许此操作"}
var uploadMissing = uploadProblem{404, "NOT_FOUND", "上传不存在"}

func (a authAPI) transferRoutes(mux *http.ServeMux, s *attachments) {
	const base = "/api/attachments/uploads"
	handle := func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		u, ok := a.currentUser(w, r.WithContext(ctx))
		cancel()
		if !ok {
			return
		}
		id := r.PathValue("upload")
		if id == "" {
			list, err := listUploads(r.Context(), a.db, u.ID)
			if err != nil {
				uploadFailure(w, err)
				return
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		if !validID.MatchString(id) {
			uploadFailure(w, uploadMissing)
			return
		}
		if s == nil && (r.Method == "PUT" || r.Method == "POST") {
			uploadFailure(w, errors.New("uploads disabled"))
			return
		}
		var part *stagedChunk
		if r.Method == "PUT" {
			var err error
			part, err = s.receive(a.db, u.ID, id, r)
			// A Windows connection closed with unread bytes may reset before
			// the client receives the error. Bound both drain time and bytes.
			if err != nil && r.ContentLength > 0 && r.ContentLength <= s.limits.Chunk {
				_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
				_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, r.ContentLength))
			}
			if err != nil {
				uploadFailure(w, err)
				return
			}
			defer s.store.root.Remove(part.path)
		}
		v, err := s.transfer(r.Context(), a.db, u.ID, id, r.Method, part)
		var missing missingChunks
		if errors.As(err, &missing) {
			uploadFailureDetails(w, uploadConflict, map[string]any{"missing_indices": missing})
			return
		}
		if err != nil {
			uploadFailure(w, err)
			return
		}
		switch r.Method {
		case "DELETE":
			w.WriteHeader(204)
			return
		case "POST":
			w.WriteHeader(202)
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	for _, pattern := range []string{"GET " + base, "GET " + base + "/{upload}", "DELETE " + base + "/{upload}", "POST " + base + "/{upload}/complete"} {
		mux.Handle(pattern, authHandler(handle, false))
	}
	// Only binary uploads may exceed the ordinary JSON request deadline.
	mux.HandleFunc("PUT "+base+"/{upload}/chunks/{index}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		deadline := time.Now().Add(2 * time.Minute)
		ctl := http.NewResponseController(w)
		_ = ctl.SetReadDeadline(deadline)
		_ = ctl.SetWriteDeadline(deadline.Add(5 * time.Second))
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		handle(w, r.WithContext(ctx))
	})
}

type scanner interface{ Scan(...any) error }

const uploadSelect = `SELECT u.id,u.attachment_id,a.filename,a.size_bytes,a.sha256,u.chunk_size,u.chunk_count,u.expires_at,u.state,
IF(u.state='failed',JSON_UNQUOTE(JSON_EXTRACT(a.warnings,'$[0]')),NULL)
FROM attachment_uploads u JOIN attachments a ON a.id=u.attachment_id AND a.user_id=u.user_id WHERE u.user_id=?`

func scanUpload(row scanner) (uploadInfo, error) {
	v := uploadInfo{Indices: []int{}}
	err := row.Scan(&v.ID, &v.Attachment, &v.Name, &v.Size, &v.Digest, &v.Chunk, &v.Count, &v.Expires, &v.State, &v.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return v, uploadMissing
	}
	return v, err
}

func listUploads(ctx context.Context, db *sql.DB, uid string) ([]uploadInfo, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, uploadSelect+" AND u.state='uploading' AND u.expires_at>UNIX_TIMESTAMP() ORDER BY u.created_at,u.id", uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []uploadInfo{}
	for rows.Next() {
		v, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i], err = progressInfo(ctx, tx, out[i])
		if err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

type missingChunks []int

func (m missingChunks) Error() string { return "仍有分片未上传" }

func (s *attachments) transfer(ctx context.Context, db *sql.DB, uid, id, method string, part *stagedChunk) (uploadInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return uploadInfo{}, err
	}
	defer tx.Rollback()
	lock := " FOR UPDATE"
	if method == "GET" || method == "HEAD" {
		lock = " FOR SHARE"
	}
	v, err := scanUpload(tx.QueryRowContext(ctx, uploadSelect+" AND u.id=?"+lock, uid, id))
	if err != nil {
		return v, err
	}
	if method == "DELETE" {
		if v.State == "uploaded" {
			return v, uploadConflict
		}
		if v.State != "canceled" {
			for _, q := range []string{
				"UPDATE attachment_uploads SET state='canceled',version=version+1,reserved_bytes=0 WHERE attachment_id=?",
				"UPDATE attachments SET upload_status='canceled',deleted_at=UNIX_TIMESTAMP() WHERE id=?",
				"UPDATE attachment_jobs SET status='canceled',lease_token=NULL WHERE attachment_id=?",
			} {
				if _, err = tx.ExecContext(ctx, q, v.Attachment); err != nil {
					return v, err
				}
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM attachment_chunks WHERE upload_id=?", id); err != nil {
				return v, err
			}
		}
		if err = tx.Commit(); err != nil {
			return v, err
		}
		return v, s.discardChunks(v.Attachment)
	}
	// Check the database clock after acquiring the lock, including after slow reads.
	var now int64
	if err = tx.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&now); err != nil {
		return v, err
	}
	if v.State == "expired" || v.State == "uploading" && v.Expires <= now {
		return v, uploadProblem{410, "UPLOAD_EXPIRED", "上传已过期"}
	}
	if method == "PUT" {
		if v.State != "uploading" {
			return v, uploadConflict
		}
		if err = s.publish(ctx, tx, v, part); err != nil {
			return v, err
		}
	}
	v, err = progressInfo(ctx, tx, v)
	if err != nil {
		return v, err
	}
	if method == "POST" {
		switch v.State {
		case "uploaded", "verifying":
		case "uploading":
			var missing missingChunks
			for i, j := 0, 0; int64(i) < v.Count; i++ {
				if j < len(v.Indices) && v.Indices[j] == i {
					j++
				} else {
					missing = append(missing, i)
				}
			}
			if len(missing) > 0 {
				return v, missing
			}
			if _, err = tx.ExecContext(ctx, "UPDATE attachment_uploads SET state='verifying' WHERE id=?", id); err != nil {
				return v, err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE attachments SET upload_status='verifying' WHERE id=?", v.Attachment); err != nil {
				return v, err
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO attachment_jobs(id,attachment_id,kind,generation,status) SELECT ?,attachment_id,'finalize',version,'queued' FROM attachment_uploads WHERE id=?", newID(), id); err != nil {
				return v, err
			}
			v.State = "verifying"
		default:
			return v, uploadConflict
		}
	}
	return v, tx.Commit()
}

type stagedChunk struct {
	path, digest string
	index        int
	size         int64
}

func (s *attachments) receive(db *sql.DB, uid, id string, r *http.Request) (*stagedChunk, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var size, chunk, count int64
	var state string
	var expired bool
	err := db.QueryRowContext(ctx, `SELECT a.size_bytes,u.chunk_size,u.chunk_count,u.state,u.expires_at<=UNIX_TIMESTAMP()
FROM attachment_uploads u JOIN attachments a ON a.id=u.attachment_id AND a.user_id=u.user_id WHERE u.user_id=? AND u.id=?`, uid, id).Scan(&size, &chunk, &count, &state, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, uploadMissing
	}
	if err != nil {
		return nil, err
	}
	if state == "expired" || state == "uploading" && expired {
		return nil, uploadProblem{410, "UPLOAD_EXPIRED", "上传已过期"}
	}
	if state != "uploading" {
		return nil, uploadConflict
	}
	i, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || i < 0 || int64(i) >= count {
		return nil, invalidUpload
	}
	size = min(chunk, size-int64(i)*chunk)
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(media, "application/octet-stream") {
		return nil, uploadProblem{415, "UNSUPPORTED_FORMAT", "分片必须为二进制"}
	}
	digest := r.Header.Get("X-Chunk-SHA256")
	if !validDigest.MatchString(digest) {
		return nil, invalidUpload
	}
	if err = s.store.check(uint64(size), 0, 1); err != nil {
		return nil, err
	}
	p := &stagedChunk{newID() + ".staging", digest, i, size}
	f, err := s.store.root.OpenFile(p.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	src := &io.LimitedReader{R: r.Body, N: size + 1}
	err = copyVerified(f, src, size, digest)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = s.store.root.Remove(p.path)
		if src.N == 0 {
			return nil, uploadProblem{413, "SIZE_EXCEEDED", "分片超长"}
		}
		if errors.Is(err, errIntegrity) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, uploadProblem{422, "HASH_MISMATCH", "分片长度或哈希不符"}
		}
		return nil, err
	}
	return p, nil
}

// Caller holds the upload row lock. A file without a row may survive a rollback.
func (s *attachments) publish(ctx context.Context, tx *sql.Tx, v uploadInfo, p *stagedChunk) error {
	var prior string
	err := tx.QueryRowContext(ctx, "SELECT sha256 FROM attachment_chunks WHERE upload_id=? AND ordinal=?", v.ID, p.index).Scan(&prior)
	if err == nil {
		if prior != p.digest {
			return uploadConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	key, err := objectKey(v.Attachment, &p.index)
	if err != nil {
		return err
	}
	root := s.store.root
	if err = root.Mkdir(v.Attachment, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := root.Lstat(v.Attachment)
	if err != nil || !dir.IsDir() {
		return os.ErrInvalid
	}
	if err = root.Rename(p.path, key); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO attachment_chunks(id,upload_id,ordinal,size_bytes,sha256,storage_key) VALUES(?,?,?,?,?,?)", newID(), v.ID, p.index, p.size, p.digest, key)
	return err
}

func (s *attachments) discardChunks(id string) error {
	if !validID.MatchString(id) {
		return os.ErrInvalid
	}
	var root *os.Root
	if s != nil {
		root = s.store.root
	} else {
		path := os.Getenv("ATTACHMENT_STORAGE_ROOT")
		if path == "" {
			path = ".attachment-data"
		}
		var err error
		root, err = os.OpenRoot(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer root.Close()
	}
	dir, err := root.Lstat(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !dir.IsDir() {
		return os.ErrInvalid
	}
	f, err := root.Open(id)
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		i, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "chunk-"))
		if err != nil || i < 0 || e.Name() != "chunk-"+strconv.Itoa(i) || e.IsDir() {
			continue
		}
		if err = root.Remove(id + "/" + e.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
