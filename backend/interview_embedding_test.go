package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testEmbeddingClient(t *testing.T, handler http.HandlerFunc) *embeddingClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", "https://chat.example.org/v1")
	t.Setenv("OPENAI_API_KEY", "chat-test")
	t.Setenv("EMBEDDING_BASE_URL", server.URL+"/v1/")
	t.Setenv("EMBEDDING_API_KEY", "vector-test")
	t.Setenv("INTERVIEW_RETRIEVAL", `{"embedding_model":"test","embedding_dimensions":3,"embedding_batch_size":2,"chunk_characters":128,"timeout_seconds":4}`)
	c, err := loadEmbeddingClient()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEmbeddingConfiguration(t *testing.T) {
	c := testEmbeddingClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected network call") })
	if c.key != "vector-test" || c.timeout != 4*time.Second || c.batchSize != 2 {
		t.Fatal("independent settings")
	}
	for _, pair := range [][2]string{{"", "vector-test"}, {"https://example.org", ""}, {"http://example.org", "test"}, {"https://example.org?key=test", "test"}, {"/", "test"}} {
		t.Setenv("EMBEDDING_BASE_URL", pair[0])
		t.Setenv("EMBEDDING_API_KEY", pair[1])
		if _, err := loadEmbeddingClient(); err != errEmbeddingConfig {
			t.Fatal("unsafe or incomplete configuration accepted")
		}
	}
	t.Setenv("EMBEDDING_BASE_URL", "")
	t.Setenv("EMBEDDING_API_KEY", "")
	t.Setenv("INTERVIEW_RETRIEVAL", `{"embedding_model":"test","embedding_dimensions":3}`)
	shared, err := loadEmbeddingClient()
	if err != nil || shared.key != "chat-test" || shared.profile.Endpoint != "https://chat.example.org/v1" || shared.timeout != 30*time.Second || shared.batchSize != 10 {
		t.Fatal("shared settings", err)
	}
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := loadEmbeddingClient(); err != errEmbeddingConfig {
		t.Fatal("missing credentials")
	}
}

func TestEmbeddingBatches(t *testing.T) {
	var calls atomic.Int32
	c := testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Model      string
			Dimensions int
			Input      []string
			Format     string `json:"encoding_format"`
		}
		if r.Method != "POST" || r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer vector-test" || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "test" || body.Dimensions != 3 || body.Format != "float" || len(body.Input) > 2 {
			t.Error("invalid request")
			w.WriteHeader(400)
			return
		}
		data := []map[string]any{}
		for i := len(body.Input) - 1; i >= 0; i-- {
			data = append(data, map[string]any{"index": i, "embedding": []int{len(body.Input[i]), 1, 0}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	chunks := []interviewChunk{{Text: "项目"}, {Text: "🚀"}, {Text: "x"}}
	var got []indexedChunk
	renew := 0
	before := func() error { renew++; return nil }
	stage := func(rows []indexedChunk) error { got = append(got, rows...); return nil }
	if err := c.embedChunks(t.Context(), c.profile, chunks, before, stage); err != nil {
		t.Fatal(err)
	}
	if renew != 2 || calls.Load() != 2 || len(got) != 3 {
		t.Fatal("batch count")
	}
	for i, r := range got {
		if r.Text != chunks[i].Text || !reflect.DeepEqual(r.Vector, []float64{float64(len(r.Text)), 1, 0}) {
			t.Fatal("order", i)
		}
	}
	stale := c.profile
	stale.Model = "changed"
	if err := c.embedChunks(t.Context(), stale, chunks, before, stage); err != errIndexNotReady {
		t.Fatal(err)
	}
	if err := c.embedChunks(t.Context(), c.profile, chunks, func() error { return errIndexNotReady }, stage); err != errIndexNotReady {
		t.Fatal(err)
	}
	if _, err := c.embed(t.Context(), []string{strings.Repeat("中", 5334)}); err != errEmbeddingInput {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("request after failed guard")
	}
	if err := c.embedChunks(t.Context(), c.profile, chunks, before, func([]indexedChunk) error { return errIndexIntegrity }); err != errIndexIntegrity || calls.Load() != 3 {
		t.Fatal("continued after failed write", err)
	}
}

func TestEmbeddingResponse(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error
	}{
		{`{"data":[]}`, errEmbeddingCount},
		{`{"data":[{"embedding":[1,2]}]}`, errEmbeddingCount},
		{`{"data":[{"index":1,"embedding":[1,2]}]}`, errEmbeddingCount},
		{`{"data":[{"index":0,"embedding":[1,2]}]}extra`, errEmbeddingProvider},
	} {
		if rows, err := parseEmbeddings([]byte(tc.body), 1, 2); err != tc.want || rows != nil {
			t.Fatal(err)
		}
	}
	if _, err := parseEmbeddings([]byte(`{"data":[{"index":0,"embedding":[1,2]},{"index":0,"embedding":[2,3]}]}`), 2, 2); err != errEmbeddingCount {
		t.Fatal("duplicate", err)
	}
	for _, v := range []string{`[0,0]`, `[1]`, `[null,1]`, `[true,1]`, `["1",2]`, `[1e999,2]`, `null`} {
		raw := fmt.Sprintf(`{"data":[{"index":0,"embedding":%s}]}`, v)
		if rows, err := parseEmbeddings([]byte(raw), 1, 2); err != errIndexVector || rows != nil {
			t.Fatal(v, err)
		}
	}
}

func TestEmbeddingTransport(t *testing.T) {
	for _, mode := range []string{"redirect", "oversize", "failure", "timeout", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			c := testEmbeddingClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch mode {
				case "redirect":
					http.Redirect(w, r, "/unexpected", 307)
				case "oversize":
					fmt.Fprint(w, strings.Repeat(" ", 70000)+`{"data":[{"index":0,"embedding":[1,2,3]}]}`)
				case "timeout":
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
				default:
					http.Error(w, "sensitive provider response", 429)
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := errEmbeddingProvider
			if mode == "timeout" {
				c.timeout = 100 * time.Millisecond
				want = context.DeadlineExceeded
			}
			if mode == "canceled" {
				cancel()
				want = context.Canceled
			}
			rows, err := c.embed(ctx, []string{"材料"})
			expected := int32(1)
			if mode == "canceled" {
				expected = 0
			}
			if !errors.Is(err, want) || rows != nil || calls.Load() != expected {
				t.Fatal(mode, err, calls.Load())
			}
		})
	}
}
