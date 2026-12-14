package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestResumeValidation(t *testing.T) {
	for _, body := range []string{`{}`, `{"title":" ","content":"cv"}`, `{"title":"t","content":" "}`, `{"title":"t","content":"cv","is_active":null}`} {
		var fields map[string]json.RawMessage
		var in resumeInput
		if json.Unmarshal([]byte(body), &fields) != nil || in.read(fields, true) {
			t.Fatal(body)
		}
	}
	h := apiRoutes(nil, testConfig())
	for _, method := range []string{"GET", "POST", "DELETE", "PATCH"} {
		path := "/api/resumes"
		if method == "DELETE" || method == "PATCH" {
			path += "/abc"
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != 401 {
			t.Fatal(method, w.Code)
		}
	}
}

func TestResumeFiles(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	f, err := z.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(`<document><body><p><r><t>项目</t><tab/><t>一</t></r></p><p><r><t>经历</t></r></p></body></document>`))
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"cv.docx", b.String(), "项目\t一\n经历"}, {"test.TXT", " 简历 ", "简历"}, {"bad.docx", "invalid", ""}, {"bad.pdf", "invalid", ""}, {"cv.txt", "", ""}, {"cv.xls", "abc", ""},
	} {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		p, err := mw.CreateFormFile("file", tc.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = p.Write([]byte(tc.body))
		mw.Close()
		r := httptest.NewRequest("POST", "/api/resumes/upload", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		in, ok := resumeUpload(w, r)
		if tc.want == "" {
			if ok || w.Code != 400 {
				t.Error(tc.name, w.Code)
			}
		} else if !ok || *in.Title != tc.name || in.Content != tc.want {
			t.Error(tc.name, in)
		}
	}
}

func TestResumesMySQL(t *testing.T) {
	dsn := os.Getenv("M04_EMPTY_TEST_DSN")
	if dsn == "" {
		t.Skip("needs isolated empty schema with parseTime=true")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"001_users", "002_auth_sessions", "003_resumes"} {
		ddl, err := os.ReadFile("migrations/" + name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	h := apiRoutes(db, testConfig())
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-CSRF-Protection", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	account := func(body string) string {
		if w := call("POST", "auth/register", "", body); w.Code != 201 {
			t.Fatal(w.Code)
		}
		w := call("POST", "auth/login", "", body)
		var tok tokenResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &tok) != nil {
			t.Fatal(w.Code)
		}
		return tok.Access
	}
	a := account(valid)
	b := account(strings.NewReplacer("小王", "小李", "Wang", "Lee").Replace(valid))
	list := func(token string) []resume {
		w := call("GET", "resumes", token, "")
		var items []resume
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &items) != nil || items == nil {
			t.Fatal(w.Code, w.Body)
		}
		return items
	}
	const body = `{"title":" 简历 ","content":" Go 开发 "}`
	results := make(chan int, 8)
	for range 8 {
		go func() { results <- call("POST", "resumes", a, body).Code }()
	}
	for range 8 {
		if code := <-results; code != 201 {
			t.Fatal(code)
		}
	}
	items := list(a)
	if len(items) != 8 || len(list(b)) != 0 {
		t.Fatal("count or ownership")
	}
	for i, v := range items {
		if v.Version != 8-i || v.Active != (i == 0) || v.Title != "简历" || v.Content != "Go 开发" || v.Created.IsZero() {
			t.Fatal(v)
		}
	}
	path := "resumes/" + items[4].ID
	for _, method := range []string{"GET", "DELETE", "PATCH"} {
		if w := call(method, path, b, "{}"); w.Code != 404 {
			t.Fatal(method, w.Code)
		}
	}
	w := call("PATCH", path, a, `{"title":"改名","content":"ignored","is_active":true}`)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	var v resume
	if json.Unmarshal(call("GET", path, a, "").Body.Bytes(), &v) != nil || v.Title != "改名" || !v.Active || v.Content != "Go 开发" || list(a)[0].Active {
		t.Fatal(v)
	}
	if w := call("DELETE", path, a, ""); w.Code != 204 || w.Body.Len() != 0 || !list(a)[0].Active {
		t.Fatal("fallback")
	}
	if w := call("POST", "resumes", a, `{"title":"草稿","content":"未启用","is_active":false}`); w.Code != 201 {
		t.Fatal(w.Code)
	}
	items = list(a)
	if items[0].Active || !items[1].Active {
		t.Fatal("inactive draft")
	}
	if call("DELETE", "resumes/"+items[0].ID, a, "").Code != 204 || !list(a)[0].Active {
		t.Fatal("delete draft")
	}
}
