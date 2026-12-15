package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	errEmbeddingConfig   = errors.New("EMBEDDING_PROVIDER_UNCONFIGURED")
	errEmbeddingCount    = errors.New("EMBEDDING_COUNT_INVALID")
	errEmbeddingInput    = errors.New("EMBEDDING_INPUT_TOO_LARGE")
	errEmbeddingProvider = errors.New("EMBEDDING_PROVIDER_FAILED")
)

type embeddingClient struct {
	profile   indexProfile
	batchSize int
	timeout   time.Duration
	key       string
	client    *http.Client
}

// Read credentials only from local configuration, never from a stored index.
func loadEmbeddingClient() (*embeddingClient, error) {
	addr := strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL"))
	key := strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY"))
	if addr == "" && key == "" {
		key = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	} else if strings.TrimRight(addr, "/") == "" {
		return nil, errEmbeddingConfig
	}
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return nil, errEmbeddingConfig
	}
	raw, err := retrievalProfile()
	if err != nil {
		return nil, errEmbeddingConfig
	}
	profile, err := indexProfileFrom(raw)
	var cfg struct {
		Batch   int `json:"embedding_batch_size"`
		Timeout int `json:"timeout_seconds"`
	}
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		return nil, errEmbeddingConfig
	}
	return &embeddingClient{profile: profile, batchSize: cfg.Batch, timeout: time.Duration(cfg.Timeout) * time.Second, key: key,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Keep the worker's lease renewal and staging transactions outside the HTTP call.
func (c *embeddingClient) embedChunks(ctx context.Context, profile indexProfile, chunks []interviewChunk, before func() error, stage func([]indexedChunk) error) error {
	if profile != c.profile {
		return errIndexNotReady
	}
	if len(chunks) == 0 || len(chunks) > profile.MaxChunks {
		return errIndexIntegrity
	}
	for batch := range slices.Chunk(chunks, c.batchSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := before(); err != nil {
			return err
		}
		texts := make([]string, len(batch))
		for i := range batch {
			texts[i] = batch[i].Text
		}
		vectors, err := c.embed(ctx, texts)
		if err != nil {
			return err
		}
		rows := make([]indexedChunk, len(batch))
		for i := range batch {
			rows[i] = indexedChunk{batch[i], vectors[i]}
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = stage(rows); err != nil {
			return err
		}
	}
	return nil
}

func (c *embeddingClient) embed(ctx context.Context, texts []string) ([][]float64, error) {
	if len(texts) == 0 || len(texts) > c.batchSize {
		return nil, errEmbeddingCount
	}
	for _, s := range texts {
		if len(s) > c.profile.InputBytes {
			return nil, errEmbeddingInput
		}
		if !utf8.ValidString(s) || strings.TrimFunc(s, sourceWhitespace) == "" {
			return nil, errors.New("EMPTY_SOURCE")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{"model": c.profile.Model, "dimensions": c.profile.Dimensions, "input": texts, "encoding_format": "float"})
	if err != nil {
		return nil, errEmbeddingProvider
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.profile.Endpoint+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, errEmbeddingConfig
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errEmbeddingProvider
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errEmbeddingProvider
	}
	// Bound the decompressed JSON, including optional provider metadata.
	limit := int64(65536 + len(texts)*c.profile.Dimensions*48)
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || int64(len(data)) > limit {
		return nil, errEmbeddingProvider
	}
	vectors, err := parseEmbeddings(data, len(texts), c.profile.Dimensions)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return vectors, err
}

func parseEmbeddings(data []byte, count, dimensions int) ([][]float64, error) {
	var payload struct {
		Data []struct {
			Index     *int            `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return nil, errEmbeddingProvider
	}
	if len(payload.Data) != count {
		return nil, errEmbeddingCount
	}
	vectors := make([][]float64, count)
	for _, row := range payload.Data {
		if row.Index == nil || *row.Index < 0 || *row.Index >= count || vectors[*row.Index] != nil {
			return nil, errEmbeddingCount
		}
		// encoding/json silently maps null to zero in []float64.
		var v []float64
		if bytes.Contains(row.Embedding, []byte("null")) || json.Unmarshal(row.Embedding, &v) != nil {
			return nil, errIndexVector
		}
		if err := validateIndexVector(v, dimensions); err != nil {
			return nil, err
		}
		vectors[*row.Index] = v
	}
	return vectors, nil
}
