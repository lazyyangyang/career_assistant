package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const cookieName = "ai_career_tab_refresh"

func (a authAPI) cookie(w http.ResponseWriter, sid, raw string) {
	age := a.days * 86400
	if raw == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: raw, Path: "/api/auth/sessions/" + sid + "/", MaxAge: age, HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode})
}

func (a authAPI) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string
		Password *string
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Password == nil || normalizeEmail(body.Email) == "" {
		failure(w, 422, "请输入有效的邮箱和密码")
		return
	}
	ctx := r.Context()
	var uid, hash string
	err := a.db.QueryRowContext(ctx, "SELECT id,hashed_password FROM users WHERE email=?", normalizeEmail(body.Email)).Scan(&uid, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		unavailable(w)
		return
	}
	select {
	case a.slots <- struct{}{}:
	default:
		unavailable(w)
		return
	}
	valid := err == nil && len(*body.Password) <= 72 && bcrypt.CompareHashAndPassword([]byte(hash), []byte(*body.Password)) == nil
	<-a.slots
	if !valid {
		failure(w, 401, "邮箱或密码错误")
		return
	}

	// Serialize quota checks per user, without holding the row lock during bcrypt.
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(ctx, "SELECT hashed_password FROM users WHERE id=? FOR UPDATE", uid).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current != hash) {
		failure(w, 401, "账号凭证已改变，请重新登录")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	var count int
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_sessions WHERE user_id=? AND expires_at>UNIX_TIMESTAMP()", uid).Scan(&count)
	if err != nil {
		unavailable(w)
		return
	}
	if count >= a.limit {
		failure(w, 409, "登录会话已达上限，请退出仍打开的会话或等待会话到期")
		return
	}
	sid := newID()
	token, err := a.issue(uid, sid)
	if err != nil {
		unavailable(w)
		return
	}
	var buf [48]byte
	rand.Read(buf[:])
	raw := base64.RawURLEncoding.EncodeToString(buf[:])
	digest := sha256.Sum256([]byte(raw))
	_, err = tx.ExecContext(ctx, "INSERT INTO auth_sessions(id,user_id,refresh_hash,expires_at) VALUES(?,?,?,UNIX_TIMESTAMP()+?)", sid, uid, digest[:], a.days*86400)
	if err != nil || tx.Commit() != nil {
		unavailable(w)
		return
	}
	a.cookie(w, sid, raw)
	_ = json.NewEncoder(w).Encode(token)
}

func (a authAPI) session(w http.ResponseWriter, r *http.Request) {
	// Consume optional JSON bodies before replying on short-lived HTTP connections.
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 16384)); err != nil {
		failure(w, 413, "请求体过大")
		return
	}
	sid := r.PathValue("sid")
	if !validID.MatchString(sid) {
		failure(w, 422, "无效的认证会话 ID")
		return
	}
	logout := strings.HasSuffix(r.Pattern, "/logout")
	ctx := r.Context()
	var uid string
	var stored []byte
	var active bool
	err := a.db.QueryRowContext(ctx, "SELECT user_id,refresh_hash,expires_at>UNIX_TIMESTAMP() FROM auth_sessions WHERE id=?", sid).Scan(&uid, &stored, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		unavailable(w)
		return
	}
	cookies := r.CookiesNamed(cookieName)
	matched := false
	if len(cookies) == 1 {
		digest := sha256.Sum256([]byte(cookies[0].Value))
		matched = subtle.ConstantTimeCompare(digest[:], stored) == 1
	}
	if logout {
		if active && !matched {
			failure(w, 401, "退出请求被拒绝，请重试或验证当前会话")
			return
		}
		if err == nil {
			if _, err = a.db.ExecContext(ctx, "DELETE FROM auth_sessions WHERE id=? AND refresh_hash=?", sid, stored); err != nil {
				unavailable(w)
				return
			}
		}
		a.cookie(w, sid, "")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !active || !matched {
		failure(w, 401, "登录已过期，请重新登录")
		return
	}
	token, err := a.issue(uid, sid)
	if err != nil {
		unavailable(w)
		return
	}
	_ = json.NewEncoder(w).Encode(token)
}
