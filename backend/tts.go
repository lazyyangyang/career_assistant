package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

type synthesisConfig struct {
	endpoint, key, model, voice, format string
	timeout                             time.Duration
}

type synthesisInput struct {
	Text  string `json:"text"`
	Model string `json:"model"`
	Voice string `json:"voice"`
}

var synthesisTypes = map[string]string{
	"mp3": "audio/mpeg", "wav": "audio/wav", "opus": "audio/ogg", "aac": "audio/aac",
	"flac": "audio/flac", "pcm": "audio/pcm", "ogg": "audio/ogg", "webm": "audio/webm", "m4a": "audio/mp4",
}

func loadSynthesis() (synthesisConfig, bool) {
	var c synthesisConfig
	var ok bool
	c.endpoint, c.timeout, ok = speechEndpoint("TTS_SPEECH_URL", "TTS_SPEECH_PATH", "audio/speech", "TTS_TIMEOUT_SECONDS")
	c.key = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	c.model = strings.TrimSpace(os.Getenv("TTS_MODEL"))
	if c.model == "" {
		c.model = "tts-1"
	}
	c.voice = strings.TrimSpace(os.Getenv("TTS_VOICE"))
	if c.voice == "" {
		c.voice = "alloy"
	}
	c.format = strings.ToLower(strings.TrimSpace(os.Getenv("TTS_RESPONSE_FORMAT")))
	if c.format == "" {
		c.format = "mp3"
	}
	return c, ok && c.key != "" && synthesisTypes[c.format] != ""
}

var invalidSynthesis = speechError{422, "请提供 1 至 4000 个字符的非空文本，并检查音色和模型参数"}
var synthesisFailed = speechError{502, "语音合成失败，请稍后重试"}

func readSynthesis(src io.Reader) (synthesisInput, error) {
	var in synthesisInput
	raw, err := io.ReadAll(io.LimitReader(src, (64<<10)+1))
	if len(raw) > 64<<10 {
		return in, speechError{413, "语音合成请求过大"}
	}
	if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &in) != nil || strings.TrimSpace(in.Text) == "" || utf8.RuneCountInString(in.Text) > 4000 {
		return in, invalidSynthesis
	}
	in.Voice = strings.TrimSpace(in.Voice)
	in.Model = strings.TrimSpace(in.Model)
	return in, nil
}

func (c synthesisConfig) synthesize(parent context.Context, client *http.Client, in synthesisInput) ([]byte, string, error) {
	if in.Model == "" {
		in.Model = c.model
	}
	if in.Voice == "" {
		in.Voice = c.voice
	}
	payload, err := json.Marshal(map[string]string{"input": in.Text, "voice": in.Voice, "model": in.Model, "response_format": c.format})
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > maxSpeechBytes {
		return nil, "", synthesisFailed
	}
	typ := res.Header.Get("Content-Type")
	if typ != "" {
		media, _, err := mime.ParseMediaType(typ)
		if err != nil {
			return nil, "", synthesisFailed
		}
		switch media {
		case "application/octet-stream", "binary/octet-stream":
			typ = ""
		case "application/ogg":
			typ = "audio/ogg"
		default:
			if !strings.HasPrefix(media, "audio/") {
				return nil, "", synthesisFailed
			}
		}
	}
	if typ == "" {
		typ = synthesisTypes[c.format]
	}
	audio, err := io.ReadAll(io.LimitReader(res.Body, maxSpeechBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(audio) == 0 || len(audio) > maxSpeechBytes {
		return nil, "", synthesisFailed
	}
	// Some compatible endpoints send an error envelope with HTTP 200.
	if c.format != "pcm" {
		trimmed := bytes.TrimSpace(audio)
		if len(trimmed) == 0 || trimmed[0] == '<' || (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
			return nil, "", synthesisFailed
		}
	}
	return audio, typ, nil
}

func (a authAPI) synthesisHandler() http.Handler {
	cfg, configured := loadSynthesis()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	slots := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		auth, stop := context.WithTimeout(r.Context(), 4*time.Second)
		_, ok := a.currentUser(w, r.WithContext(auth))
		stop()
		if !ok {
			return
		}
		in, err := readSynthesis(r.Body)
		if err != nil {
			var e speechError
			if !errors.As(err, &e) {
				e = invalidSynthesis
			}
			failure(w, e.status, e.message)
			return
		}
		if !configured {
			failure(w, 503, "语音合成服务未配置")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			failure(w, 429, "语音合成服务繁忙")
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(cfg.timeout + 60*time.Second))
		audio, typ, err := cfg.synthesize(r.Context(), client, in)
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			failure(w, 504, "语音合成超时")
			return
		}
		if err != nil {
			failure(w, synthesisFailed.status, synthesisFailed.message)
			return
		}
		w.Header().Set("Content-Type", typ)
		_, _ = w.Write(audio)
	})
}
