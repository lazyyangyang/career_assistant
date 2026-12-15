package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestSpeechConfig(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", newID())
	t.Setenv("OPENAI_BASE_URL", "https://example.invalid/v1/")
	for _, name := range []string{"STT_MODEL", "STT_TRANSCRIBE_URL", "STT_TIMEOUT_SECONDS", "STT_TRANSCRIBE_PATH"} {
		t.Setenv(name, "")
	}
	cfg, ok := loadSpeech()
	if !ok || cfg.endpoint != "https://example.invalid/v1/audio/transcriptions" || cfg.timeout != 120*time.Second || cfg.model != "whisper-1" {
		t.Fatal("defaults")
	}
	t.Setenv("STT_TRANSCRIBE_URL", "http://127.0.0.1:9876/custom")
	t.Setenv("STT_TIMEOUT_SECONDS", "1.5")
	cfg, ok = loadSpeech()
	if !ok || cfg.timeout != 1500*time.Millisecond || cfg.endpoint != "http://127.0.0.1:9876/custom" {
		t.Fatal("overrides")
	}
	t.Setenv("STT_TRANSCRIBE_URL", "http://example.invalid/stt")
	if _, ok = loadSpeech(); ok {
		t.Fatal("insecure endpoint")
	}
	w := httptest.NewRecorder()
	apiRoutes(nil, testConfig()).ServeHTTP(w, httptest.NewRequest("POST", "/api/stt/transcribe", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestSpeechRecording(t *testing.T) {
	for _, test := range []struct {
		size      int
		lang      string
		want      string
		duplicate bool
	}{
		{1024, "", "zh", false}, {2048, " en ", "en", false}, {1023, "", "", false}, {1024, "zh", "", true}, {1024, strings.Repeat("a", 65), "", false},
	} {
		var body bytes.Buffer
		f := multipart.NewWriter(&body)
		part, err := f.CreateFormFile("file", "input.webm")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(make([]byte, test.size))
		if test.lang != "" {
			_ = f.WriteField("language", test.lang)
		}
		if test.duplicate {
			_, _ = f.CreateFormFile("file", "other")
		}
		_ = f.Close()
		r := httptest.NewRequest("POST", "/", &body)
		r.Header.Set("Content-Type", f.FormDataContentType())
		data, lang, err := readRecording(httptest.NewRecorder(), r)
		if test.want == "" {
			if err == nil {
				t.Fatal("invalid form accepted")
			}
			continue
		}
		if err != nil || len(data) != test.size || lang != test.want {
			t.Fatal(lang, err)
		}
	}
}

type speechTransport func(*http.Request) (*http.Response, error)

func (f speechTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSpeechProvider(t *testing.T) {
	cfg := speechConfig{endpoint: "https://example.invalid/stt", key: newID(), model: "test", timeout: time.Second}
	wav := wavHeader(make([]byte, 32000))
	got, err := normalizeRecording(context.Background(), "missing", wav)
	if err != nil || !bytes.Equal(got, wav) {
		t.Fatal("WAV passthrough")
	}
	client := &http.Client{Transport: speechTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Header.Get("Authorization") != "Bearer "+cfg.key || r.Method != "POST" {
			t.Fatal("provider auth")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("language") != "zh" || r.FormValue("model") != cfg.model || r.FormValue("stream") != "false" || !strings.Contains(r.FormValue("prompt"), "逐字转写") {
			t.Fatal("provider fields")
		}
		f, h, e := r.FormFile("file")
		if e != nil {
			t.Fatal(e)
		}
		defer f.Close()
		audio, e := io.ReadAll(f)
		if e != nil || !bytes.Equal(audio, wav) || h.Header.Get("Content-Type") != "audio/wav" || h.Filename != "audio.wav" {
			t.Fatal("provider audio")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"transcript":"中文"}`))}, nil
	})}
	text, err := cfg.transcribe(context.Background(), client, wav, "zh")
	if err != nil || text != "中文" {
		t.Fatal(text, err)
	}
	for _, k := range []string{"text", "transcript", "transcription", "transcript_text", "result"} {
		if text, e := speechText([]byte(`{"` + k + `":"hello"}`)); e != nil || text != "hello" {
			t.Fatal(k)
		}
	}
	for _, s := range []string{`{"text":" "}`, `{"result":42}`, "bad", strings.Repeat(" ", 1<<20+1)} {
		if _, e := speechText([]byte(s)); !errors.Is(e, speechUnavailable) {
			t.Fatal("invalid transcript")
		}
	}
}

func TestSpeechFFmpeg(t *testing.T) {
	bin := os.Getenv("STT_TEST_FFMPEG")
	if bin == "" {
		t.Skip("set STT_TEST_FFMPEG to the test executable")
	}
	for _, fmt := range []string{"ogg", "webm"} {
		data, err := exec.Command(bin, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "libopus", "-f", fmt, "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		wav, err := normalizeRecording(context.Background(), bin, data)
		if err != nil {
			t.Fatal(err)
		}
		le := binary.LittleEndian
		if len(wav) < 30000 || len(wav) > 34000 || le.Uint32(wav[24:]) != 16000 || le.Uint16(wav[22:]) != 1 || le.Uint16(wav[34:]) != 16 || int(le.Uint32(wav[40:])) != len(wav)-44 {
			t.Fatal(fmt)
		}
	}
}
