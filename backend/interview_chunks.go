package main

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Decode the settings frozen at preparation, independent of later environment changes.
type chunkLimits struct {
	Characters int `json:"chunk_characters"`
	MaxChunks  int `json:"index_max_chunks"`
	InputBytes int `json:"embedding_input_bytes"`
}

type sourceSegment struct {
	ID      string  `json:"id"`
	Ordinal int     `json:"ordinal"`
	Page    *int    `json:"page"`
	Section *string `json:"section"`
	Text    string  `json:"text"`
}

type chunkSource struct {
	SegmentID string  `json:"segment_id"`
	Ordinal   int     `json:"ordinal"`
	Page      *int    `json:"page"`
	Section   *string `json:"section"`
	Start     int     `json:"start"`
	End       int     `json:"end"`
}

type interviewChunk struct {
	Ordinal  int           `json:"ordinal"`
	Text     string        `json:"text"`
	TextHash string        `json:"text_hash"`
	Sources  []chunkSource `json:"sources"`
}

// Python str.strip also recognizes the four ASCII information separators.
func sourceWhitespace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// source-slices-v1 uses half-open code point offsets local to each segment.
// A failed build must never expose a partially split document.
func splitInterviewSegments(segments []sourceSegment, coverage *int, profile json.RawMessage) ([]interviewChunk, error) {
	var limits chunkLimits
	if json.Unmarshal(profile, &limits) != nil || limits.Characters < 128 || limits.Characters > 16000 ||
		limits.MaxChunks < 1 || limits.MaxChunks > 2048 || limits.InputBytes < 128 || limits.InputBytes > 64000 {
		return nil, errors.New("INDEX_CONFIG_INVALID")
	}
	total := 0
	for _, s := range segments {
		if !utf8.ValidString(s.Text) {
			return nil, errors.New("SOURCE_COVERAGE_INVALID")
		}
		total += utf8.RuneCountInString(s.Text)
	}
	if coverage != nil && *coverage != total {
		return nil, errors.New("SOURCE_COVERAGE_INVALID")
	}

	var chunks []interviewChunk
	for i, s := range segments {
		if s.Ordinal != i {
			return nil, errors.New("SOURCE_ORDER_INVALID")
		}
		text := []rune(s.Text)
		for start := 0; start < len(text); start += limits.Characters {
			end := min(start+limits.Characters, len(text))
			part := string(text[start:end])
			if strings.TrimFunc(part, sourceWhitespace) == "" {
				continue
			}
			if len(part) > limits.InputBytes {
				return nil, errors.New("EMBEDDING_INPUT_TOO_LARGE")
			}
			if len(chunks) >= limits.MaxChunks {
				return nil, errors.New("INDEX_CHUNK_LIMIT")
			}
			chunks = append(chunks, interviewChunk{
				Ordinal: len(chunks), Text: part, TextHash: projectDigest(part),
				Sources: []chunkSource{{SegmentID: s.ID, Ordinal: i, Page: s.Page, Section: s.Section, Start: start, End: end}},
			})
		}
	}
	if len(chunks) == 0 {
		return nil, errors.New("EMPTY_SOURCE")
	}
	return chunks, nil
}
