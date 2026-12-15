package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectEligibility(t *testing.T) {
	for _, c := range []struct {
		name, upload, parse string
		want                bool
	}{
		{"简历.PDF", "uploaded", "partial", true}, {"a.md", "uploaded", "ready", true},
		{"old.doc", "uploaded", "ready", false}, {".txt", "uploaded", "ready", false},
		{"a.docx", "verifying", "ready", false}, {"a.txt", "uploaded", "failed", false},
	} {
		if (fileInfo{Name: c.name, Upload: c.upload, Parse: c.parse}).projectEligible() != c.want {
			t.Error(c)
		}
	}
}

func checkProjectMaterials(t *testing.T, db *sql.DB, c authConfig, files *attachments, uid, token, other string) {
	t.Helper()
	t.Setenv("ATTACHMENT_CONTEXT_TOKENS", "")
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "false")
	h := appRoutes(db, c, runConfig{}, files)
	get := func(route, key string, status int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/interviews/"+route, nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		h.ServeHTTP(w, r)
		var result map[string]any
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal(route, w.Code, w.Body)
		}
		return result
	}
	for _, route := range []string{"materials", "capabilities", "upload-capabilities"} {
		get(route, "", 401)
	}
	if get("capabilities", token, 200)["code"] != "INTERVIEW_PROJECT_DISABLED" || get("upload-capabilities", token, 200)["enabled"] != false {
		t.Fatal("default gates")
	}
	for _, q := range []string{"-1", "bad", ""} {
		get("materials?offset="+q, token, 422)
	}
	for i := 0; i < 53; i++ {
		owner := uid
		if i == 0 {
			owner = other
		}
		_, err := db.Exec(`INSERT INTO attachments(id,user_id,filename,size_bytes,sha256,upload_status,parse_status,result_version,warnings,coverage,deleted_at,created_at)
 VALUES(?,?,'项目.MD',1,?,'uploaded','partial',3,JSON_ARRAY('partial'),JSON_OBJECT('pages',2),IF(?=1,1,NULL),'2026-01-01')`, fmt.Sprintf("%032x", i), owner, testDigest("x"), i)
		if err != nil {
			t.Fatal(err)
		}
	}
	if v := get("materials/"+fmt.Sprintf("%032x", 2)+"/index", token, 200); v["status"] != "not_built" || v["reason"] == nil {
		t.Fatal(v)
	}
	first := get("materials", token, 200)
	items := first["items"].([]any)
	if len(items) != 50 || first["next_offset"] != float64(50) {
		t.Fatal("page boundary")
	}
	for i, item := range items {
		v := item.(map[string]any)
		if v["id"] != fmt.Sprintf("%032x", i+2) || v["can_prepare"] != true || v["index_status"] != "not_built" || v["can_start"] != false || v["can_build_index"] != false || v["result_version"] != float64(3) || v["warnings"].([]any)[0] != "partial" || v["coverage"].(map[string]any)["pages"] != float64(2) {
			t.Fatal(v)
		}
	}
	last := get("materials?offset=50", token, 200)
	if len(last["items"].([]any)) != 1 || last["next_offset"] != nil {
		t.Fatal(last)
	}
	t.Setenv("INTERVIEW_PROJECT_ENABLED", "true")
	h = appRoutes(db, c, runConfig{}, nil)
	if get("upload-capabilities", token, 200)["enabled"] != false {
		t.Fatal("missing upload service")
	}
	h = appRoutes(db, c, runConfig{}, files)
	caps := get("capabilities", token, 200)
	if caps["preparation_enabled"] != false || caps["enabled"] != false || caps["code"] != "INTERVIEW_DEPENDENCY_UNAVAILABLE" {
		t.Fatal(caps)
	}
	up := get("upload-capabilities", token, 200)
	if up["enabled"] != true || len(up["formats"].([]any)) != 4 || len(up["context_modes"].([]any)) != 0 || up["parse_modes"].([]any)[0] != "text" {
		t.Fatal(up)
	}
}
