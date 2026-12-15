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

type chatProvider struct {
	endpoint, model, key string
	client               *http.Client
}

var errProviderResponse = errors.New("invalid chat provider response")

func loadChatProvider(variable string) (*chatProvider, error) {
	switch os.Getenv(variable) {
	case "", "local":
		return nil, nil
	case "openai":
	default:
		return nil, errors.New("invalid " + variable)
	}
	base := strings.TrimRight(os.Getenv("OPENAI_BASE_URL"), "/")
	u, err := url.Parse(base)
	model := strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
	key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery ||
		!(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")) || model == "" || key == "" {
		return nil, errors.New("chat executor requires OPENAI_MODEL, OPENAI_API_KEY and HTTPS OPENAI_BASE_URL (HTTP only for loopback)")
	}
	return &chatProvider{base + "/chat/completions", model, key, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

type chatSnapshot struct {
	EndInterview bool          `json:"end_interview"`
	Agent        string        `json:"agent_type"`
	Request      runRequest    `json:"request"`
	Raw          string        `json:"raw_jd"`
	Prior        *string       `json:"jd_context"`
	Resume       *string       `json:"resume_context"`
	History      []historyItem `json:"history"`
	Messages     []historyItem `json:"attachment_messages"`
	Usage        *struct {
		Output int `json:"reserved_output_tokens"`
	} `json:"attachment_usage"`
	Extraction *modelBudget `json:"attachment_extraction"`
}

func (s chatSnapshot) analysisMessages() ([]historyItem, int) {
	if s.Usage != nil {
		return s.Messages, s.Usage.Output
	}
	messages := agentContext(s.Agent, s.Resume, s.Prior)
	messages = append(messages, s.History...)
	return append(messages, historyItem{"user", s.Request.Content}), 0
}

func (p *chatProvider) request(ctx context.Context, msgs []historyItem, stream bool, limit int) (io.ReadCloser, error) {
	if len(msgs) == 0 {
		return nil, errProviderResponse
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
		return nil, errProviderResponse
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, errProviderResponse
	}
	return res.Body, nil
}

type chatFrame struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta   historyItem `json:"delta"`
		Message historyItem `json:"message"`
		Finish  string      `json:"finish_reason"`
	} `json:"choices"`
}

func (p *chatProvider) analyze(ctx context.Context, s chatSnapshot, emit emitText) (runOutput, error) {
	msgs, limit := s.analysisMessages()
	body, err := p.request(ctx, msgs, true, limit)
	if err != nil {
		return runOutput{}, err
	}
	defer body.Close()
	return readChatStream(body, emit)
}
func readChatStream(body io.Reader, emit emitText) (runOutput, error) {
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
		var frame chatFrame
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
	return runOutput{}, errProviderResponse
}

type chatProviders map[string]*chatProvider

func (p *chatProvider) completeText(ctx context.Context, msgs []historyItem, limit int) (string, error) {
	body, err := p.request(ctx, msgs, false, limit)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, (2<<20)+1))
	var frame chatFrame
	if err != nil || len(data) > 2<<20 || !utf8.Valid(data) || json.Unmarshal(data, &frame) != nil || len(frame.Error) > 0 || len(frame.Choices) != 1 {
		return "", errProviderResponse
	}
	ch := frame.Choices[0]
	if ch.Finish != "" && ch.Finish != "stop" {
		return "", errProviderResponse
	}
	return ch.Message.Content, nil
}
