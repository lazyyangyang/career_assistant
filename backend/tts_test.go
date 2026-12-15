package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSynthesisConfig(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", newID())
	t.Setenv("OPENAI_BASE_URL", "https://example.invalid/v1/")
	for _, name := range []string{"TTS_MODEL", "TTS_VOICE", "TTS_SPEECH_URL", "TTS_SPEECH_PATH", "TTS_TIMEOUT_SECONDS", "TTS_RESPONSE_FORMAT"} {
		t.Setenv(name, "")
	}
	cfg, ok := loadSynthesis()
	if !ok || cfg.endpoint != "https://example.invalid/v1/audio/speech" || cfg.model != "tts-1" || cfg.voice != "alloy" || cfg.format != "mp3" || cfg.timeout != 120*time.Second {
		t.Fatal("defaults")
	}
	t.Setenv("TTS_SPEECH_PATH", "/custom")
	cfg, ok = loadSynthesis()
	if !ok || cfg.endpoint != "https://example.invalid/v1/custom" {
		t.Fatal("custom path")
	}
	t.Setenv("TTS_SPEECH_URL", "http://127.0.0.1:9999/speak")
	t.Setenv("TTS_TIMEOUT_SECONDS", "1.25")
	t.Setenv("TTS_RESPONSE_FORMAT", "wav")
	cfg, ok = loadSynthesis()
	if !ok || cfg.endpoint != "http://127.0.0.1:9999/speak" || cfg.timeout != 1250*time.Millisecond || cfg.format != "wav" {
		t.Fatal("overrides")
	}
	t.Setenv("TTS_SPEECH_URL", "http://example.invalid/speak")
	if _, ok = loadSynthesis(); ok {
		t.Fatal("plaintext external endpoint")
	}
	w := httptest.NewRecorder()
	apiRoutes(nil, testConfig()).ServeHTTP(w, httptest.NewRequest("POST", "/api/tts/synthesize", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestSynthesisInput(t *testing.T) {
	text := strings.Repeat("📝", 4000)
	in, err := readSynthesis(strings.NewReader(`{"text":"` + text + `","voice":" demo ","model":" test "}`))
	if err != nil || in.Text != text || in.Voice != "demo" || in.Model != "test" {
		t.Fatal("input normalization")
	}
	for _, s := range []string{"{}", `{"text":1}`, `{"text":" "}`, `{"text":"x"}{}`, `{"text":"` + text + `字"}`, strings.Repeat(" ", 65537)} {
		if _, err = readSynthesis(strings.NewReader(s)); err == nil {
			t.Fatal("invalid request")
		}
	}
}

func TestSynthesisProvider(t *testing.T) {
	cfg := synthesisConfig{endpoint: "https://example.invalid/v1/audio/speech", model: "default", voice: "alloy", format: "wav", key: newID(), timeout: time.Second}
	wav := wavHeader(make([]byte, 3200))
	for _, tc := range []struct {
		status int
		media  string
		data   []byte
		valid  bool
	}{
		{200, "audio/wav", wav, true}, {200, "", wav, true}, {200, "application/octet-stream", wav, true},
		{200, "text/html", []byte("error"), false}, {200, "audio/wav", nil, false}, {200, "audio/wav", []byte(`{"error":"private"}`), false}, {400, "audio/wav", wav, false}, {307, "audio/wav", wav, false},
	} {
		client := &http.Client{Transport: speechTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			var req map[string]string
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+cfg.key || json.NewDecoder(r.Body).Decode(&req) != nil || len(req) != 4 || req["input"] != "朗读" || req["model"] != "default" || req["voice"] != "custom" || req["response_format"] != "wav" {
				t.Fatal("provider request")
			}
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.media}}, Body: io.NopCloser(bytes.NewReader(tc.data))}, nil
		})}
		audio, typ, e := cfg.synthesize(context.Background(), client, synthesisInput{Text: "朗读", Voice: "custom"})
		if tc.valid {
			if e != nil || typ != "audio/wav" || !bytes.Equal(audio, wav) {
				t.Fatal("audio changed")
			}
		} else if !errors.Is(e, synthesisFailed) || len(audio) > 0 {
			t.Fatal("provider failure")
		}
	}
}

func TestSynthesisCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := synthesisConfig{endpoint: "https://example.invalid", timeout: time.Second}
	client := &http.Client{Transport: speechTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	if _, _, err := cfg.synthesize(ctx, client, synthesisInput{Text: "取消"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
