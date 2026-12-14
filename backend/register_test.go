package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/bcrypt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func post(h http.Handler, body, csrf, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Protection", csrf)
	req.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

const valid = `{"username":"小王","email":"Wang@EXAMPLE.COM","password":"示例密码123"}`

func TestRegisterRejected(t *testing.T) {
	t.Setenv("AUTH_ALLOWED_ORIGINS", "http://localhost:5173")
	h := routes(&probe{}, registrationHandler(nil))
	for _, tc := range []struct {
		body, csrf, origin string
		code               int
	}{
		{valid, "", "", 403}, {valid, "1", "https://bad.example", 403},
		{valid + "{}", "1", "", 422},
		{strings.Replace(valid, "小王", "王", 1), "1", "", 422},
		{strings.Replace(valid, "Wang@EXAMPLE.COM", "nope", 1), "1", "", 422},
		{strings.Replace(valid, "示例密码123", "12345", 1), "1", "", 422},
		{strings.Replace(valid, "示例密码123", strings.Repeat("中", 25), 1), "1", "", 422},
	} {
		w := post(h, tc.body, tc.csrf, tc.origin)
		if w.Code != tc.code || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Pragma") != "no-cache" || strings.Contains(w.Body.String(), "示例密码") {
			t.Fatal(w.Code, w.Body)
		}
	}
}

type failedInsert struct{}

func (failedInsert) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'private' for key 'users.PRIMARY'"}
}
func TestOtherConflict(t *testing.T) {
	w := post(registrationHandler(failedInsert{}), valid, "1", "")
	if w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
}

// Only run against a new, disposable schema. CREATE TABLE must succeed first.
func TestRegisterMySQL(t *testing.T) {
	dsn := os.Getenv("M02_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires an empty disposable database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ddl, err := os.ReadFile("migrations/001_users.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUTH_ALLOWED_ORIGINS", "http://localhost:5173")
	h := routes(db, registrationHandler(db))
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- post(h, valid, "1", "http://localhost:5173") }()
	}
	a, b := <-results, <-results
	if b.Code == 201 {
		a, b = b, a
	}
	if a.Code != 201 || b.Code != 409 || len(a.Result().Cookies()) != 0 {
		t.Fatal(a.Code, b.Code)
	}
	var u map[string]string
	if json.Unmarshal(a.Body.Bytes(), &u) != nil || len(u) != 3 || len(u["id"]) != 32 || u["username"] != "小王" || u["email"] != "Wang@example.com" {
		t.Fatal(a.Body)
	}
	for _, body := range []string{strings.Replace(valid, "小王", "小李", 1), strings.Replace(valid, "Wang", "Li", 1)} {
		if w := post(h, body, "1", ""); w.Code != 409 {
			t.Fatal(w.Code)
		}
	}
	var hash string
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if err = db.QueryRow("SELECT hashed_password FROM users WHERE id=?", u["id"]).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("示例密码123")) != nil {
		t.Fatal("password mismatch")
	}
}
