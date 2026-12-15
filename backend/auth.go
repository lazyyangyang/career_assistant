package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type authConfig struct {
	key                  []byte
	minutes, days, limit int
	secure               bool
}

func loadAuth() (authConfig, error) {
	c := authConfig{key: []byte(os.Getenv("JWT_SECRET")), minutes: 15, days: 7, limit: 20}
	if len(c.key) < 32 || string(c.key) == "change-me-in-production-use-a-long-random-string" {
		return c, errors.New("set JWT_SECRET to a random secret of at least 32 bytes")
	}
	if alg := os.Getenv("JWT_ALGORITHM"); alg != "" && alg != "HS256" {
		return c, errors.New("only HS256 is supported")
	}
	for _, x := range []struct {
		name     string
		dst      *int
		min, max int
	}{
		{"JWT_EXPIRE_MINUTES", &c.minutes, 2, 525600},
		{"REFRESH_EXPIRE_DAYS", &c.days, 1, 30},
		{"AUTH_MAX_ACTIVE_SESSIONS_PER_USER", &c.limit, 1, 1000000},
	} {
		if v, ok := os.LookupEnv(x.name); ok {
			n, err := strconv.Atoi(v)
			if err != nil || n < x.min || n > x.max {
				return c, fmt.Errorf("invalid %s", x.name)
			}
			*x.dst = n
		}
	}
	if v, ok := os.LookupEnv("REFRESH_COOKIE_SECURE"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, errors.New("invalid REFRESH_COOKIE_SECURE")
		}
		c.secure = b
	}
	return c, nil
}

type authAPI struct {
	db *sql.DB
	authConfig
	slots chan struct{}
}

func apiRoutes(db *sql.DB, c authConfig) http.Handler { return configuredRoutes(db, c, runConfig{}) }
func configuredRoutes(db *sql.DB, c authConfig, runs runConfig) http.Handler {
	return appRoutes(db, c, runs, nil)
}
func appRoutes(db *sql.DB, c authConfig, runs runConfig, files *attachments) http.Handler {
	a := authAPI{db, c, make(chan struct{}, 4)}
	mux := routes(db, registrationHandler(db))
	a.registerProjectReads(mux, files)
	mux.Handle("POST /api/attachments/uploads", a.uploadInit(files))
	a.transferRoutes(mux, files)
	management := http.NewServeMux()
	a.fileRoutes(management, files)
	management.Handle("GET /api/attachments/capabilities", a.capabilities(files))
	mux.Handle("/api/attachments/", management)
	mux.Handle("POST /api/stt/transcribe", a.speechHandler())
	mux.Handle("POST /api/tts/synthesize", a.synthesisHandler())
	a.resumeRoutes(mux)
	a.chatRoutes(mux)
	a.runRoutes(mux, runs)
	mux.HandleFunc("GET /api/chat/runs/{id}/events", a.observe(runs.events))
	mux.Handle("POST /api/auth/login", protected(a.login))
	mux.Handle("POST /api/auth/sessions/{sid}/refresh", protected(a.session))
	mux.Handle("POST /api/auth/sessions/{sid}/logout", protected(a.session))
	mux.Handle("GET /api/auth/me", authHandler(a.me, false))
	retired := authHandler(func(w http.ResponseWriter, r *http.Request) {
		failure(w, 410, "认证协议已更新，请刷新页面重新登录")
	}, false)
	mux.Handle("POST /api/auth/refresh", retired)
	mux.Handle("POST /api/auth/logout", retired)
	return mux
}

func failure(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"detail": msg})
}
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	failure(w, 503, "认证服务暂不可用，请稍后重试")
}

func protected(next http.HandlerFunc) http.Handler { return authHandler(next, true) }

func authHandler(next http.HandlerFunc, check bool) http.Handler {
	origins := []string{"http://localhost:5173", "http://127.0.0.1:5173"}
	if v, ok := os.LookupEnv("AUTH_ALLOWED_ORIGINS"); ok {
		origins = strings.Split(v, ",")
		for i := range origins {
			origins[i] = strings.TrimSpace(origins[i])
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Content-Type", "application/json")
		if check {
			if len(r.Header.Values("X-CSRF-Protection")) != 1 || r.Header.Get("X-CSRF-Protection") != "1" {
				failure(w, 403, "缺少认证请求保护头")
				return
			}
			scheme := "http://"
			if r.TLS != nil {
				scheme = "https://"
			}
			origin := r.Header.Get("Origin")
			if len(r.Header.Values("Origin")) > 1 || (origin != "" && origin != scheme+r.Host && !slices.Contains(origins, origin)) {
				failure(w, 403, "不允许的请求来源")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		next(w, r.WithContext(ctx))
	})
}

var validID = regexp.MustCompile("^[0-9a-f]{32}$")

func newID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = (id[6] & 15) | 64
	id[8] = (id[8] & 63) | 128
	return hex.EncodeToString(id[:])
}

type accessClaims struct {
	jwt.RegisteredClaims
	SID  string `json:"sid"`
	Kind string `json:"type"`
}
type tokenResponse struct {
	Access  string `json:"access_token"`
	Session string `json:"session_id"`
	Type    string `json:"token_type"`
	Seconds int    `json:"expires_in"`
}

func (c authConfig) issue(uid, sid string) (tokenResponse, error) {
	claims := accessClaims{jwt.RegisteredClaims{Subject: uid, ID: newID(), ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Duration(c.minutes) * time.Minute))}, sid, "access"}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(c.key)
	return tokenResponse{token, sid, "bearer", c.minutes * 60}, err
}

func (c authConfig) parse(raw string) (accessClaims, bool) {
	var claims accessClaims
	t, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return c.key, nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	ok := err == nil && t.Valid && claims.Kind == "access" && validID.MatchString(claims.Subject) && validID.MatchString(claims.SID)
	return claims, ok
}

// Recheck the live session on every authenticated request, including after logout.
func (a authAPI) lookupUser(r *http.Request) (user, error) {
	var u user
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(r.Header.Values("Authorization")) != 1 || len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return user{}, sql.ErrNoRows
	}
	claims, ok := a.parse(parts[1])
	if !ok {
		return user{}, sql.ErrNoRows
	}
	err := a.db.QueryRowContext(r.Context(), `SELECT u.id,u.username,u.email FROM users u JOIN auth_sessions s ON s.user_id=u.id
 WHERE s.id=? AND u.id=? AND s.expires_at>UNIX_TIMESTAMP()`, claims.SID, claims.Subject).Scan(&u.ID, &u.Username, &u.Email)
	return u, err
}
func (a authAPI) currentUser(w http.ResponseWriter, r *http.Request) (user, bool) {
	u, err := a.lookupUser(r)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, 401, "无效或已过期的 Token")
		return user{}, false
	}
	if err != nil {
		unavailable(w)
		return user{}, false
	}
	return u, true
}
func (a authAPI) me(w http.ResponseWriter, r *http.Request) {
	if u, ok := a.currentUser(w, r); ok {
		_ = json.NewEncoder(w).Encode(u)
	}
}
