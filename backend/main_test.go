package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type probe struct {
	calls int
	err   error
}

func (p *probe) PingContext(ctx context.Context) error {
	p.calls++
	if _, ok := ctx.Deadline(); !ok {
		panic("missing deadline")
	}
	return p.err
}

func TestRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		failure      bool
		code, calls  int
		body         string
	}{
		{"GET", "/api/health", true, 200, 0, "{\"status\":\"ok\"}\n"},
		{"GET", "/api/ready", false, 200, 1, "{\"status\":\"ready\"}\n"},
		{"GET", "/api/ready", true, 503, 1, "{\"status\":\"unavailable\"}\n"},
		{"POST", "/api/health", false, 405, 0, ""},
		{"GET", "/api/auth/me", false, 404, 0, ""},
	} {
		p := &probe{}
		if tc.failure {
			p.err = errors.New("private database details")
		}
		w := httptest.NewRecorder()
		routes(p, http.NotFoundHandler()).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code || p.calls != tc.calls || (tc.body != "" && (w.Body.String() != tc.body || w.Header().Get("Content-Type") != "application/json")) {
			t.Errorf("%s %s: status=%d calls=%d body=%q", tc.method, tc.path, w.Code, p.calls, w.Body.String())
		}
	}
}
