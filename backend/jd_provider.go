package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"
)

type jdProvider struct {
	endpoint, model, key string
	client               *http.Client
}

var errJDResponse = errors.New("invalid JD provider response")

func loadJDProvider() (*jdProvider, error) {
	switch os.Getenv("JD_EXECUTOR") {
	case "", "local":
		return nil, nil
	case "openai":
	default:
		return nil, errors.New("invalid JD_EXECUTOR")
	}
	base := strings.TrimRight(os.Getenv("OPENAI_BASE_URL"), "/")
	u, err := url.Parse(base)
	model := strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
	key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery ||
		!(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")) || model == "" || key == "" {
		return nil, errors.New("JD executor requires OPENAI_MODEL, OPENAI_API_KEY and HTTPS OPENAI_BASE_URL (HTTP only for loopback)")
	}
	return &jdProvider{base + "/chat/completions", model, key, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

type jdSnapshot struct {
	Agent    string        `json:"agent_type"`
	Request  runRequest    `json:"request"`
	Raw      string        `json:"raw_jd"`
	Prior    *string       `json:"jd_context"`
	Resume   *string       `json:"resume_context"`
	History  []historyItem `json:"history"`
	Messages []historyItem `json:"attachment_messages"`
	Usage    *struct {
		Output int `json:"reserved_output_tokens"`
	} `json:"attachment_usage"`
	Extraction *modelBudget `json:"attachment_extraction"`
}

func (s jdSnapshot) analysisMessages() ([]historyItem, int) {
	if s.Usage != nil {
		return s.Messages, s.Usage.Output
	}
	messages := agentContext("jd", s.Resume, s.Prior)
	messages = append(messages, s.History...)
	return append(messages, historyItem{"user", s.Request.Content}), 0
}

func (p *jdProvider) request(ctx context.Context, msgs []historyItem, stream bool, limit int) (io.ReadCloser, error) {
	if len(msgs) == 0 {
		return nil, errJDResponse
	}
	body := map[string]any{"model": p.model, "messages": msgs, "stream": stream}
	if limit > 0 {
		body["max_tokens"] = limit
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.key)
	res, err := p.client.Do(req)
	if err != nil {
		return nil, errJDResponse
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, errJDResponse
	}
	return res.Body, nil
}

type jdFrame struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta   historyItem `json:"delta"`
		Message historyItem `json:"message"`
		Finish  string      `json:"finish_reason"`
	} `json:"choices"`
}

func (p *jdProvider) analyze(ctx context.Context, s jdSnapshot, emit emitText) (runOutput, error) {
	msgs, limit := s.analysisMessages()
	body, err := p.request(ctx, msgs, true, limit)
	if err != nil {
		return runOutput{}, err
	}
	defer body.Close()
	return readJDStream(body, emit)
}
func readJDStream(body io.Reader, emit emitText) (runOutput, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, 32<<20))
	scanner.Buffer(nil, 2<<20)
	var text strings.Builder
	count := 0
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[5:])
		if payload == "[DONE]" {
			if strings.TrimSpace(text.String()) == "" {
				break
			}
			return runOutput{Text: text.String()}, nil
		}
		var frame jdFrame
		if !utf8.ValidString(payload) || json.Unmarshal([]byte(payload), &frame) != nil || len(frame.Error) > 0 {
			break
		}
		if len(frame.Choices) == 0 {
			continue
		}
		ch := frame.Choices[0]
		if ch.Finish != "" && ch.Finish != "stop" {
			break
		}
		token := ch.Delta.Content
		if token == "" {
			continue
		}
		count += utf8.RuneCountInString(token)
		if count > 100000 {
			break
		}
		text.WriteString(token)
		emit(token)
	}
	return runOutput{}, errJDResponse
}

func (p *jdProvider) extract(ctx context.Context, s jdSnapshot) (string, error) {
	limit := 0
	if s.Extraction != nil {
		limit = s.Extraction.Output
	}
	if strings.TrimSpace(s.Raw) == "" {
		return "", errJDResponse
	}
	body, err := p.request(ctx, []historyItem{{"system", jdInstruction}, {"user", s.Raw}}, false, limit)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, (2<<20)+1))
	var frame jdFrame
	if err != nil || len(data) > 2<<20 || !utf8.Valid(data) || json.Unmarshal(data, &frame) != nil || len(frame.Error) > 0 || len(frame.Choices) != 1 {
		return "", errJDResponse
	}
	ch := frame.Choices[0]
	if ch.Finish != "" && ch.Finish != "stop" {
		return "", errJDResponse
	}
	return validateJD(ch.Message.Content)
}

// Decode into pointers so JSON null cannot silently become an empty string.
func validateJD(raw string) (string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return "", errJDResponse
	}
	var summary *string
	if json.Unmarshal(fields["summary"], &summary) != nil || summary == nil {
		return "", errJDResponse
	}
	result := map[string]any{"summary": *summary}
	nonempty := strings.TrimSpace(*summary) != ""
	for _, key := range []string{"skills", "responsibilities", "hard_requirements"} {
		var items []*string
		if json.Unmarshal(fields[key], &items) != nil || items == nil {
			return "", errJDResponse
		}
		for _, v := range items {
			if v == nil {
				return "", errJDResponse
			}
			if strings.TrimSpace(*v) != "" {
				nonempty = true
			}
		}
		result[key] = items
	}
	if !nonempty {
		return "", errJDResponse
	}
	out, err := json.Marshal(result)
	return string(out), err
}
