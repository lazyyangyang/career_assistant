package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

var projectFormats = []string{"txt", "md", "pdf", "docx"}

func (a authAPI) registerProjectReads(mux *http.ServeMux, files *attachments) {
	project, _ := strconv.ParseBool(os.Getenv("INTERVIEW_PROJECT_ENABLED"))
	get := func(route string, handler func(http.ResponseWriter, *http.Request, string)) {
		mux.Handle("GET /api/interviews/"+route, authHandler(func(w http.ResponseWriter, r *http.Request) {
			if u, ok := a.currentUser(w, r); ok {
				handler(w, r, u.ID)
			}
		}, false))
	}
	get("preparations/by-request/{request}", a.projectSnapshot)
	get("{sid}/snapshot", a.projectSnapshot)
	mux.Handle("POST /api/interviews/preparations", authHandler(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.currentUser(w, r)
		if !ok {
			return
		}
		if !project {
			projectError(w, uploadProblem{503, "INTERVIEW_PROJECT_DISABLED", "项目资料面试尚未启用"})
			return
		}
		a.projectSnapshot(w, r, u.ID)
	}, false))
	get("capabilities", func(w http.ResponseWriter, r *http.Request, _ string) {
		ready := false
		code, reason := "INTERVIEW_PROJECT_DISABLED", "项目资料面试尚未启用"
		if project {
			code, reason = "INTERVIEW_DEPENDENCY_UNAVAILABLE", "面试快照数据库尚未准备"
			ready, _ = snapshotsInstalled(r.Context(), a.db)
			if ready {
				_, _, endpointErr := projectEndpoints()
				_, cfgErr := retrievalProfile()
				ready = endpointErr == nil && cfgErr == nil
				if ready {
					reason = "可确认资料快照，资料面试任务尚未开放"
				} else {
					reason = "请检查资料面试端点与检索配置"
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"schema_version": "interview-v1", "enabled": false, "preparation_enabled": ready, "formats": projectFormats, "code": code, "reason": reason})
	})
	get("upload-capabilities", func(w http.ResponseWriter, _ *http.Request, _ string) {
		limits, err := fileLimits()
		if err != nil {
			uploadFailure(w, err)
			return
		}
		enabled := project && files != nil
		modes := []string{}
		var reason any = "项目资料上传尚未启用"
		if enabled {
			modes = append(modes, "text")
			reason = nil
		}
		formats := make([]map[string]any, 0, len(projectFormats))
		for _, ext := range projectFormats {
			formats = append(formats, map[string]any{"extension": ext, "enabled": enabled, "reason": reason})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": enabled, "formats": formats, "parse_modes": modes, "context_modes": []string{}, "limits": publicFileLimits(limits)})
	})
	get("materials", a.projectMaterials)
}

func (v fileInfo) projectEligible() bool {
	name := path.Base(strings.ReplaceAll(v.Name, "\\", "/"))
	ext := path.Ext(name)
	return v.Upload == "uploaded" && v.previewable() && name != ext && slices.Contains(projectFormats, strings.ToLower(strings.TrimPrefix(ext, ".")))
}

func (a authAPI) projectMaterials(w http.ResponseWriter, r *http.Request, uid string) {
	var offset int64
	if q := r.URL.Query(); q.Has("offset") {
		n, err := strconv.ParseInt(q.Get("offset"), 10, 64)
		if err != nil || n < 0 {
			failure(w, 422, "offset 必须是非负整数")
			return
		}
		offset = n
	}
	rows, err := a.db.QueryContext(r.Context(), `SELECT id,filename,result_version,upload_status,parse_status,warnings,coverage
 FROM attachments WHERE user_id=? AND deleted_at IS NULL ORDER BY created_at DESC,id LIMIT 51 OFFSET ?`, uid, offset)
	if err != nil {
		failure(w, 503, "资料列表暂不可用")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, 50)
	var next *int64
	for rows.Next() {
		if len(items) == 50 {
			n := offset + 50
			next = &n
			break
		}
		var v fileInfo
		var warnings, coverage json.RawMessage
		if err := rows.Scan(&v.ID, &v.Name, &v.Version, &v.Upload, &v.Parse, &warnings, &coverage); err != nil {
			failure(w, 503, "资料列表暂不可用")
			return
		}
		items = append(items, map[string]any{"id": v.ID, "filename": v.Name, "result_version": v.Version, "parse_status": v.Parse, "warnings": warnings, "coverage": coverage, "can_prepare": v.projectEligible(), "index_status": "not_built", "index_error": nil, "can_build_index": false, "can_start": false})
	}
	if rows.Err() != nil {
		failure(w, 503, "资料列表暂不可用")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_offset": next})
}
