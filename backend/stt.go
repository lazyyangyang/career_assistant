package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxSpeechBytes = 25 << 20

type speechConfig struct {
	endpoint, model, key, ffmpeg string
	timeout                      time.Duration
}

func loadSpeech() (speechConfig, bool) {
	c := speechConfig{model: strings.TrimSpace(os.Getenv("STT_MODEL")), key: strings.TrimSpace(os.Getenv("OPENAI_API_KEY")), ffmpeg: strings.Trim(strings.TrimSpace(os.Getenv("FFMPEG_BIN")), "'\"")}
	if c.model == "" {
		c.model = "whisper-1"
	}
	var ok bool
	c.endpoint, c.timeout, ok = speechEndpoint("STT_TRANSCRIBE_URL", "STT_TRANSCRIBE_PATH", "audio/transcriptions", "STT_TIMEOUT_SECONDS")
	return c, ok && c.key != ""
}
func speechEndpoint(urlName, pathName, defaultPath, timeoutName string) (string, time.Duration, bool) {
	endpoint := strings.TrimSpace(os.Getenv(urlName))
	timeout := 120 * time.Second
	if endpoint == "" {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")), "/")
		path := strings.TrimLeft(strings.TrimSpace(os.Getenv(pathName)), "/")
		if path == "" {
			path = defaultPath
		}
		endpoint = base + "/" + path
	}
	if raw := os.Getenv(timeoutName); raw != "" {
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(n >= 0.001 && n <= 3600) {
			return "", 0, false
		}
		timeout = time.Duration(n * float64(time.Second))
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Fragment != "" {
		return "", 0, false
	}
	loop := u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost"
	return endpoint, timeout, u.Scheme == "https" || u.Scheme == "http" && loop
}

type speechError struct {
	status  int
	message string
}

func (e speechError) Error() string { return e.message }

var (
	invalidRecording  = speechError{400, "录音为空、过短或格式无效，请重新录制"}
	speechTooLarge    = speechError{413, "录音或转码结果超过大小限制"}
	invalidSpeechForm = speechError{422, "请上传录音文件并检查语言参数"}
	speechUnavailable = speechError{502, "语音转写失败，请稍后重试"}
	speechTimeout     = speechError{504, "语音转写超时"}
)

func readRecording(w http.ResponseWriter, r *http.Request) ([]byte, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSpeechBytes+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, "", invalidSpeechForm
	}
	var data []byte
	language := "zh"
	fileSeen, langSeen := false, false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		switch part.FormName() {
		case "file":
			if fileSeen || part.FileName() == "" {
				return nil, "", invalidSpeechForm
			}
			fileSeen = true
			data, err = io.ReadAll(io.LimitReader(part, maxSpeechBytes+1))
			if err != nil {
				return nil, "", err
			}
			if len(data) > maxSpeechBytes {
				return nil, "", speechTooLarge
			}
		case "language":
			if langSeen || part.FileName() != "" {
				return nil, "", invalidSpeechForm
			}
			langSeen = true
			raw, err := io.ReadAll(io.LimitReader(part, 65))
			if err != nil {
				return nil, "", err
			}
			if len(raw) > 64 || !utf8.Valid(raw) || bytes.ContainsAny(raw, "\x00\r\n") {
				return nil, "", invalidSpeechForm
			}
			if v := strings.TrimSpace(string(raw)); v != "" {
				language = v
			}
		default:
			return nil, "", invalidSpeechForm
		}
	}
	if !fileSeen {
		return nil, "", invalidSpeechForm
	}
	if len(data) < 1024 {
		return nil, "", invalidRecording
	}
	return data, language, nil
}

func wavHeader(pcm []byte) []byte {
	b := make([]byte, 44+len(pcm))
	copy(b, "RIFF")
	copy(b[8:], "WAVEfmt ")
	copy(b[36:], "data")
	put := binary.LittleEndian.PutUint32
	put(b[4:], uint32(len(b)-8))
	put(b[16:], 16)
	b[20] = 1
	b[22] = 1
	put(b[24:], 16000)
	put(b[28:], 32000)
	b[32] = 2
	b[34] = 16
	put(b[40:], uint32(len(pcm)))
	copy(b[44:], pcm)
	return b
}

func normalizeRecording(ctx context.Context, bin string, data []byte) ([]byte, error) {
	// Check the container, not the filename supplied by the browser.
	if len(data) >= 44 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return data, nil
	}
	if bin == "" {
		bin = "ffmpeg"
	} else if st, err := os.Stat(bin); err == nil && st.IsDir() {
		name := "ffmpeg"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		bin = filepath.Join(bin, name)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Pipe raw PCM so we can bound the output and write exact RIFF lengths.
	cmd := exec.CommandContext(ctx, bin, "-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "pipe", "-i", "pipe:0", "-map", "0:a:0", "-af", "volume=1.5", "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(data)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, speechError{500, "无法启动 FFmpeg，请检查 FFMPEG_BIN"}
	}
	pcm, err := io.ReadAll(io.LimitReader(stdout, maxSpeechBytes-44+1))
	if err != nil || len(pcm) > maxSpeechBytes-44 {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(pcm) > maxSpeechBytes-44 {
		return nil, speechTooLarge
	}
	if err != nil || waitErr != nil || len(pcm)+44 < 5000 || len(pcm)%2 != 0 {
		return nil, invalidRecording
	}
	return wavHeader(pcm), nil
}

func (c speechConfig) transcribe(parent context.Context, client *http.Client, wav []byte, language string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range map[string]string{"model": c.model, "language": language, "stream": "false", "prompt": "请仅输出语音内容的逐字转写文本，不要描述环境音、音乐或场景。"} {
		if err := form.WriteField(k, v); err != nil {
			return "", err
		}
	}
	file, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="audio.wav"`}, "Content-Type": {"audio/wav"}})
	if err != nil {
		return "", err
	}
	if _, err = file.Write(wav); err != nil {
		return "", err
	}
	if err = form.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, &body)
	if err != nil {
		return "", speechUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", speechUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil {
		return "", err
	}
	return speechText(raw)
}

func speechText(raw []byte) (string, error) {
	var fields map[string]json.RawMessage
	if len(raw) > 1<<20 || !utf8.Valid(raw) || json.Unmarshal(raw, &fields) != nil {
		return "", speechUnavailable
	}
	for _, key := range []string{"text", "transcript", "transcription", "transcript_text", "result"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && strings.TrimSpace(value) != "" {
			return value, nil
		}
	}
	return "", speechUnavailable
}

func (a authAPI) speechHandler() http.Handler {
	cfg, configured := loadSpeech()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	slots := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		auth, stop := context.WithTimeout(r.Context(), 4*time.Second)
		_, ok := a.currentUser(w, r.WithContext(auth))
		stop()
		if !ok {
			return
		}
		if !configured {
			failure(w, 503, "语音识别服务未配置")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			failure(w, 429, "语音识别服务繁忙")
			return
		}
		ctl := http.NewResponseController(w)
		_ = ctl.SetReadDeadline(time.Now().Add(60 * time.Second))
		_ = ctl.SetWriteDeadline(time.Now().Add(95*time.Second + cfg.timeout))
		data, language, err := readRecording(w, r)
		var text string
		if err == nil {
			data, err = normalizeRecording(r.Context(), cfg.ffmpeg, data)
		}
		if err == nil {
			text, err = cfg.transcribe(r.Context(), client, data, language)
		}
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			var problem speechError
			var limit *http.MaxBytesError
			switch {
			case errors.As(err, &problem):
			case errors.As(err, &limit):
				problem = speechTooLarge
			case errors.Is(err, context.DeadlineExceeded):
				problem = speechTimeout
			case language == "":
				problem = invalidSpeechForm
			default:
				problem = speechUnavailable
			}
			failure(w, problem.status, problem.message)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
	})
}
