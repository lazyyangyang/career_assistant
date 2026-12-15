package main

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// Keep only public interview settings. Never copy arbitrary provider options into a snapshot.
func retrievalProfile() (json.RawMessage, error) {
	bounds := map[string][3]int{
		"context_tokens": {0, 0, 1<<31 - 1}, "output_tokens": {2048, 1, 1<<31 - 1}, "embedding_dimensions": {0, 0, 4096},
		"embedding_batch_size": {10, 1, 64}, "index_max_chunks": {512, 1, 2048}, "index_timeout_seconds": {600, 10, 3600},
		"embedding_input_bytes": {16000, 128, 64000}, "chunk_characters": {1200, 128, 16000}, "top_k": {5, 1, 20},
		"timeout_seconds": {30, 1, 300}, "max_attempts": {3, 1, 5},
	}
	out := map[string]any{"version": "interview-v1", "model": "", "embedding_model": "", "min_score": json.Number("0.0")}
	for k, b := range bounds {
		out[k] = b[0]
	}
	if s := strings.TrimSpace(os.Getenv("INTERVIEW_RETRIEVAL")); s != "" {
		var overrides map[string]json.RawMessage
		if json.Unmarshal([]byte(s), &overrides) != nil || overrides == nil {
			return nil, projectUnavailable
		}
		for k, raw := range overrides {
			if string(raw) == "null" {
				return nil, projectUnavailable
			}
			switch k {
			case "model", "embedding_model", "version":
				var v string
				if json.Unmarshal(raw, &v) != nil || k == "version" && v == "" {
					return nil, projectUnavailable
				}
				out[k] = v
			case "min_score":
				var v float64
				if json.Unmarshal(raw, &v) != nil || v < -1 || v > 1 {
					return nil, projectUnavailable
				}
				if v == float64(int(v)) {
					out[k] = json.Number(strconv.FormatFloat(v, 'f', 1, 64))
				} else {
					out[k] = v
				}
			default:
				b, ok := bounds[k]
				var n int
				if !ok || json.Unmarshal(raw, &n) != nil || n < b[1] || n > b[2] {
					return nil, projectUnavailable
				}
				out[k] = n
			}
		}
	}
	return json.Marshal(out)
}
