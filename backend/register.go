package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/net/idna"
)

type user struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func normalizeEmail(raw string) string {
	a, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	local, domain, ok := strings.Cut(a.Address, "@")
	if !ok || strings.ContainsAny(local, " @\t\r\n") || strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return ""
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil || !strings.Contains(ascii, ".") || strings.HasSuffix(ascii, ".") || len(local)+1+len(ascii) > 254 {
		return ""
	}
	labels := strings.Split(ascii, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return ""
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return ""
	}
	normalized, err := idna.Lookup.ToUnicode(ascii)
	if err != nil {
		return ""
	}
	return local + "@" + normalized
}

func registrationConflict(err error) bool {
	var e *mysql.MySQLError
	if !errors.As(err, &e) || e.Number != 1062 {
		return false
	}
	// Match the trailing index name only. The duplicate value is user input.
	for _, idx := range []string{"ix_users_username", "ix_users_email"} {
		if strings.HasSuffix(e.Message, "'users."+idx+"'") || strings.HasSuffix(e.Message, "'"+idx+"'") {
			return true
		}
	}
	return false
}

func registrationHandler(db executor) http.Handler {
	origins := []string{"http://localhost:5173", "http://127.0.0.1:5173"}
	if v, ok := os.LookupEnv("AUTH_ALLOWED_ORIGINS"); ok {
		origins = strings.Split(v, ",")
		for i := range origins {
			origins[i] = strings.TrimSpace(origins[i])
		}
	}
	slots := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Content-Type", "application/json")
		reply := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
		fail := func(code int, msg string) { reply(code, map[string]string{"detail": msg}) }
		invalid := func(field, msg string) {
			reply(422, map[string]any{"detail": []any{map[string]any{"loc": []string{"body", field}, "msg": msg, "type": "value_error"}}})
		}
		if r.Header.Get("X-CSRF-Protection") != "1" {
			fail(403, "缺少认证请求保护头")
			return
		}
		scheme := "http://"
		if r.TLS != nil {
			scheme = "https://"
		}
		origin := r.Header.Get("Origin")
		if len(r.Header.Values("Origin")) > 1 || (origin != "" && origin != scheme+r.Host && !slices.Contains(origins, origin)) {
			fail(403, "不允许的请求来源")
			return
		}
		var body map[string]json.RawMessage
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
			invalid("", "请求格式错误")
			return
		}
		var u user
		var password string
		if json.Unmarshal(body["username"], &u.Username) != nil || utf8.RuneCountInString(u.Username) < 2 || utf8.RuneCountInString(u.Username) > 64 {
			invalid("username", "用户名需要 2 到 64 个字符")
			return
		}
		if json.Unmarshal(body["email"], &u.Email) != nil {
			invalid("email", "邮箱格式错误")
			return
		}
		u.Email = normalizeEmail(u.Email)
		if u.Email == "" {
			invalid("email", "邮箱格式错误")
			return
		}
		if json.Unmarshal(body["password"], &password) != nil || utf8.RuneCountInString(password) < 6 || len(password) > 72 {
			invalid("password", "密码至少 6 个字符，UTF-8 编码后最多 72 字节")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		select {
		case slots <- struct{}{}:
		default:
			fail(503, "认证服务繁忙，请稍后重试")
			return
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
		<-slots
		if err != nil {
			fail(500, "认证服务暂不可用，请稍后重试")
			return
		}
		var id [16]byte
		rand.Read(id[:])
		id[6] = (id[6] & 0x0f) | 0x40
		id[8] = (id[8] & 0x3f) | 0x80
		u.ID = hex.EncodeToString(id[:])
		_, err = db.ExecContext(ctx, "INSERT INTO users (id,username,email,hashed_password) VALUES (?,?,?,?)", u.ID, u.Username, u.Email, string(hash))
		switch {
		case registrationConflict(err):
			fail(409, "该邮箱或用户名已被注册")
		case err != nil:
			fail(500, "认证服务暂不可用，请稍后重试")
		default:
			reply(201, u)
		}
	})
}
