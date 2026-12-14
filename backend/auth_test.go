package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"github.com/golang-jwt/jwt/v5"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func testConfig() authConfig {
	c := authConfig{key: make([]byte, 32), minutes: 15, days: 7, limit: 2, secure: true}
	rand.Read(c.key)
	return c
}

func TestAccess(t *testing.T) {
	c := testConfig()
	tok, err := c.issue(newID(), newID())
	if err != nil {
		t.Fatal(err)
	}
	cl, ok := c.parse(tok.Access)
	if !ok || cl.SID != tok.Session || tok.Seconds != 900 {
		t.Fatal("invalid issued token")
	}
	if _, ok = testConfig().parse(tok.Access); ok {
		t.Fatal("accepted wrong key")
	}
	reject := func(method jwt.SigningMethod) {
		s, e := jwt.NewWithClaims(method, cl).SignedString(c.key)
		if e != nil {
			t.Fatal(e)
		}
		if _, ok := c.parse(s); ok {
			t.Fatal("accepted invalid claims")
		}
	}
	reject(jwt.SigningMethodHS512)
	cl.Kind = "refresh"
	reject(jwt.SigningMethodHS256)
	cl.Kind = "access"
	cl.ExpiresAt = nil
	reject(jwt.SigningMethodHS256)
	cl.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
	reject(jwt.SigningMethodHS256)
}

func TestAuthProtection(t *testing.T) {
	t.Setenv("JWT_SECRET", "")
	if _, err := loadAuth(); err == nil {
		t.Fatal("missing key")
	}
	t.Setenv("AUTH_ALLOWED_ORIGINS", "http://localhost:5173")
	h := apiRoutes(nil, testConfig())
	for _, tc := range []struct {
		url, csrf, origin string
		code              int
	}{
		{"login", "", "", 403}, {"login", "1", "https://blocked.example", 403},
		{"sessions/bad/refresh", "1", "", 422}, {"sessions/bad/logout", "", "", 403},
		{"refresh", "", "", 410}, {"logout", "", "", 410}, {"login", "1", "", 422},
	} {
		r := httptest.NewRequest("POST", "/api/auth/"+tc.url, nil)
		r.Header.Set("X-CSRF-Protection", tc.csrf)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Pragma") != "no-cache" {
			t.Error(tc.url, w.Code)
		}
	}
}

func TestSessionsMySQL(t *testing.T) {
	dsn := os.Getenv("M03_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a separate empty database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"001_users", "002_auth_sessions"} {
		ddl, err := os.ReadFile("migrations/" + name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	c := testConfig()
	h := apiRoutes(db, c)
	request := func(path, body, access string, cookie *http.Cookie) *httptest.ResponseRecorder {
		method := "POST"
		if path == "me" {
			method = "GET"
		}
		r := httptest.NewRequest(method, "/api/auth/"+path, strings.NewReader(body))
		r.Header.Set("X-CSRF-Protection", "1")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if access != "" {
			r.Header.Set("Authorization", "Bearer "+access)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	expect := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("got %d want %d", w.Code, code)
		}
	}
	expect(request("register", valid, "", nil), 201)
	expect(request("login", strings.Replace(valid, "示例密码123", "wrong", 1), "", nil), 401)
	type session struct {
		tokenResponse
		cookie *http.Cookie
		path   string
	}
	login := func(w *httptest.ResponseRecorder) session {
		expect(w, 200)
		var s session
		if json.Unmarshal(w.Body.Bytes(), &s.tokenResponse) != nil || s.Access == "" || s.Type != "bearer" || s.Seconds != 900 {
			t.Fatal("login response")
		}
		s.path = "sessions/" + s.Session + "/"
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatal("missing cookie")
		}
		k := cookies[0]
		if k.Path != "/api/auth/"+s.path || !k.Secure || !k.HttpOnly || k.SameSite != http.SameSiteStrictMode || k.MaxAge != 604800 {
			t.Fatal("incorrect cookie scope")
		}
		s.cookie = k
		return s
	}
	a := login(request("login", valid, "", nil))
	ch := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { ch <- request("login", valid, "", nil) }()
	}
	x, y := <-ch, <-ch
	if x.Code == 409 {
		x, y = y, x
	}
	b := login(x)
	expect(y, 409)
	if a.Session == b.Session {
		t.Fatal("session reuse")
	}
	expect(request("me", "", "", nil), 401)
	expect(request("me", "", a.Access, nil), 200)
	expect(request(a.path+"refresh", "", "", b.cookie), 401)
	expect(request(a.path+"logout", "", "", b.cookie), 401)
	expect(request(a.path+"refresh", "", "", nil), 401)
	w := request(a.path+"refresh", "", "", a.cookie)
	expect(w, 200)
	var refreshed tokenResponse
	if json.Unmarshal(w.Body.Bytes(), &refreshed) != nil || refreshed.Session != a.Session || refreshed.Access == a.Access || len(w.Result().Cookies()) != 0 {
		t.Fatal("refresh protocol")
	}
	expect(request("me", "", refreshed.Access, nil), 200)
	w = request(a.path+"logout", "", "", a.cookie)
	expect(w, 204)
	k := w.Result().Cookies()
	if len(k) != 1 || k[0].MaxAge >= 0 || k[0].Path != a.cookie.Path || w.Body.Len() != 0 {
		t.Fatal("logout cookie")
	}
	expect(request(a.path+"logout", "", "", nil), 204)
	expect(request("me", "", a.Access, nil), 401)
	expect(request("me", "", refreshed.Access, nil), 401)
	expect(request(a.path+"refresh", "", "", a.cookie), 401)
	expect(request("me", "", b.Access, nil), 200)
	if _, err = db.Exec("UPDATE auth_sessions SET expires_at=0 WHERE id=?", b.Session); err != nil {
		t.Fatal(err)
	}
	expect(request("me", "", b.Access, nil), 401)
	expect(request(b.path+"refresh", "", "", b.cookie), 401)
	expect(request(b.path+"logout", "", "", nil), 204)
}
