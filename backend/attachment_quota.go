package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

type attachmentLimits struct {
	Files     int   `json:"files_per_message"`
	Message   int64 `json:"message_bytes"`
	Document  int64 `json:"document_bytes"`
	User      int64 `json:"user_bytes"`
	Active    int64 `json:"active_uploads_per_user"`
	Chunk     int64 `json:"chunk_bytes"`
	Retention int64 `json:"unlinked_ttl_seconds"`
	Lifetime  int64 `json:"upload_ttl_seconds"`
}
type attachments struct {
	store  *attachmentStore
	limits attachmentLimits
}

func loadAttachments() (*attachments, error) {
	enabled := os.Getenv("CHAT_ATTACHMENTS_ENABLED")
	if enabled == "" {
		return nil, nil
	}
	on, err := strconv.ParseBool(enabled)
	if err != nil {
		return nil, errors.New("invalid CHAT_ATTACHMENTS_ENABLED")
	}
	if !on {
		return nil, nil
	}
	limits, err := fileLimits()
	if err != nil {
		return nil, err
	}
	minFree := uint64(256 << 20)
	if v, ok := os.LookupEnv("ATTACHMENT_MIN_FREE_BYTES"); ok {
		minFree, err = strconv.ParseUint(v, 10, 64)
		if err != nil {
			return nil, errors.New("invalid ATTACHMENT_MIN_FREE_BYTES")
		}
	}
	root := os.Getenv("ATTACHMENT_STORAGE_ROOT")
	if root == "" {
		root = ".attachment-data"
	}
	store, err := openStore(root, minFree)
	if err != nil {
		return nil, err
	}
	return &attachments{store, limits}, nil
}

type uploadInit struct {
	Client string `json:"client_upload_id"`
	Name   string `json:"filename"`
	Size   int64  `json:"size_bytes"`
	Digest string `json:"sha256"`
	Media  string `json:"declared_media_type"`
}
type uploadInfo struct {
	ID         string  `json:"upload_id"`
	Attachment string  `json:"attachment_id"`
	Failure    *string `json:"failure_code"`
	Name       string  `json:"filename"`
	Size       int64   `json:"size_bytes"`
	Digest     string  `json:"sha256"`
	Chunk      int64   `json:"chunk_size"`
	Count      int64   `json:"chunk_count"`
	Expires    int64   `json:"expires_at"`
	State      string  `json:"state"`
	Indices    []int   `json:"confirmed_indices"`
	Confirmed  int64   `json:"confirmed_bytes"`
}

type uploadProblem struct {
	status        int
	code, message string
}

func (p uploadProblem) Error() string { return p.code }

var invalidUpload = uploadProblem{422, "INVALID_FILE", "附件请求参数无效"}

func uploadFailure(w http.ResponseWriter, err error) {
	uploadFailureDetails(w, err, struct{}{})
}
func uploadFailureDetails(w http.ResponseWriter, err error, details any) {
	var p uploadProblem
	if !errors.As(err, &p) {
		p = uploadProblem{503, "RESOURCE_UNAVAILABLE", "附件服务暂不可用"}
	}
	w.WriteHeader(p.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": p.code, "message": p.message, "request_id": newID(), "details": details, "retryable": p.status == 429 || p.status == 503})
}

func (a authAPI) uploadInit(service *attachments) http.Handler {
	return authHandler(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.currentUser(w, r)
		if !ok {
			return
		}
		if service == nil {
			uploadFailure(w, uploadProblem{503, "RESOURCE_UNAVAILABLE", "聊天附件功能已关闭"})
			return
		}
		req := uploadInit{Media: "application/octet-stream"}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
			uploadFailure(w, invalidUpload)
			return
		}
		v, err := service.reserve(r.Context(), a.db, u.ID, req)
		if err != nil {
			uploadFailure(w, err)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(v)
	}, false)
}

var attachmentMedia = map[string]string{".txt": "text/plain", ".md": "text/markdown", ".pdf": "application/pdf", ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}

func supportedUpload(name, media string) bool {
	ext := strings.ToLower(filepath.Ext(name))

	expected, ok := attachmentMedia[ext]
	if !ok {
		return false
	}
	media, _, _ = strings.Cut(media, ";")
	media = strings.ToLower(strings.TrimSpace(media))
	return media == "" || media == "application/octet-stream" || media == expected || ext == ".md" && (media == "text/plain" || media == "text/x-markdown")
}

func priorUpload(ctx context.Context, tx *sql.Tx, uid string, in uploadInit, now int64) (uploadInfo, error) {
	v := uploadInfo{Indices: []int{}}
	var media string
	err := tx.QueryRowContext(ctx, `SELECT u.id,u.attachment_id,a.filename,a.size_bytes,a.sha256,COALESCE(u.declared_media_type,''),u.chunk_size,u.chunk_count,u.expires_at,u.state
 FROM attachment_uploads u JOIN attachments a ON a.id=u.attachment_id AND a.user_id=u.user_id
 WHERE u.user_id=? AND u.client_upload_id=? FOR SHARE`, uid, in.Client).Scan(&v.ID, &v.Attachment, &v.Name, &v.Size, &v.Digest, &media, &v.Chunk, &v.Count, &v.Expires, &v.State)
	if err != nil {
		return v, err
	}
	if v.Name != in.Name || v.Size != in.Size || v.Digest != in.Digest || media != in.Media {
		return v, uploadProblem{409, "STATE_CONFLICT", "上传请求编号已用于其他文件"}
	}
	if v.State == "expired" || v.State == "uploading" && v.Expires <= now {
		return v, uploadProblem{410, "UPLOAD_EXPIRED", "上传已过期"}
	}
	if v.State != "uploading" && v.State != "verifying" && v.State != "uploaded" {
		return v, uploadProblem{409, "STATE_CONFLICT", "当前状态不允许此操作"}
	}
	return progressInfo(ctx, tx, v)
}
func progressInfo(ctx context.Context, tx *sql.Tx, v uploadInfo) (uploadInfo, error) {
	rows, err := tx.QueryContext(ctx, "SELECT ordinal,size_bytes FROM attachment_chunks WHERE upload_id=? ORDER BY ordinal", v.ID)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var n int64
		if err = rows.Scan(&i, &n); err != nil {
			return v, err
		}
		v.Indices = append(v.Indices, i)
		v.Confirmed += n
	}
	return v, rows.Err()
}

func (s *attachments) reserve(ctx context.Context, db *sql.DB, uid string, in uploadInit) (uploadInfo, error) {
	var v uploadInfo
	if !validID.MatchString(uid) || strings.TrimSpace(in.Client) == "" || utf8.RuneCountInString(in.Client) > 128 || strings.TrimSpace(in.Name) == "" || utf8.RuneCountInString(in.Name) > 255 || strings.ContainsAny(in.Name, "/\\\x00\r\n") || utf8.RuneCountInString(in.Media) > 128 || in.Size < 1 || !validDigest.MatchString(in.Digest) {
		return v, invalidUpload
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	// Serialize the shared disk reservation across API processes. Read time after waiting.
	var gate int
	if err = tx.QueryRowContext(ctx, "SELECT id FROM attachment_admission WHERE id=1 FOR UPDATE").Scan(&gate); err != nil {
		return v, err
	}
	var now int64
	if err = tx.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&now); err != nil {
		return v, err
	}
	v, err = priorUpload(ctx, tx, uid, in, now)
	if !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	if !supportedUpload(in.Name, in.Media) {
		return v, uploadProblem{415, "UNSUPPORTED_FORMAT", "文件格式或声明类型不支持"}
	}
	l := s.limits
	if in.Size > l.Document {
		return v, uploadProblem{413, "SIZE_EXCEEDED", "文件超过大小限制"}
	}
	var count, reserved, used, global int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(user_id=?),0),COALESCE(SUM(IF(user_id=?,reserved_bytes,0)),0),COALESCE(SUM(reserved_bytes),0)
 FROM attachment_uploads WHERE state='verifying' OR (state='uploading' AND expires_at>?)`, uid, uid, now).Scan(&count, &reserved, &global)
	if err != nil {
		return v, err
	}
	if count >= l.Active {
		return v, uploadProblem{429, "RATE_LIMITED", "活跃上传数已达上限"}
	}
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes),0) FROM attachments WHERE user_id=? AND upload_status='uploaded' AND deleted_at IS NULL", uid).Scan(&used)
	if err != nil {
		return v, err
	}
	if used > l.User || reserved > l.User-used || in.Size > l.User-used-reserved {
		return v, uploadProblem{413, "SIZE_EXCEEDED", "用户存储配额不足"}
	}
	if err = s.store.check(uint64(in.Size), uint64(global), 2); err != nil {
		return v, err
	}
	v = uploadInfo{ID: newID(), Attachment: newID(), Name: in.Name, Size: in.Size, Digest: in.Digest, Chunk: l.Chunk, Count: 1 + (in.Size-1)/l.Chunk, Expires: now + l.Lifetime, State: "uploading", Indices: []int{}}
	_, err = tx.ExecContext(ctx, `INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,warnings,coverage) VALUES(?,?,?,?,?,JSON_ARRAY(),JSON_OBJECT())`, v.Attachment, uid, in.Name, in.Size, in.Digest)
	if err != nil {
		return uploadInfo{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO attachment_uploads(id,attachment_id,user_id,client_upload_id,declared_media_type,chunk_size,chunk_count,expires_at,reserved_bytes) VALUES(?,?,?,?,?,?,?,?,?)`, v.ID, v.Attachment, uid, in.Client, in.Media, v.Chunk, v.Count, v.Expires, in.Size)
	if err != nil {
		return uploadInfo{}, err
	}
	return v, tx.Commit()
}

func fileLimits() (attachmentLimits, error) {
	limits := attachmentLimits{5, 200 << 20, 100 << 20, 1 << 30, 4, 4 << 20, 604800, 86400}
	if raw := os.Getenv("ATTACHMENT_LIMITS"); raw != "" {
		d := json.NewDecoder(strings.NewReader(raw))
		d.DisallowUnknownFields()
		if d.Decode(&limits) != nil || d.Decode(new(any)) != io.EOF || limits.Files <= 0 || limits.Message <= 0 || limits.Retention <= 0 || limits.Document <= 0 || limits.User <= 0 || limits.Active <= 0 || limits.Chunk <= 0 || limits.Lifetime <= 0 || limits.Lifetime > 31536000 || (limits.Document-1)/limits.Chunk >= 1<<32-1 {
			return limits, errors.New("invalid ATTACHMENT_LIMITS")
		}
	}
	return limits, nil
}
