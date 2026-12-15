package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInterviewSourceSlices(t *testing.T) {
	t.Setenv("INTERVIEW_RETRIEVAL", `{"chunk_characters":128,"index_max_chunks":3,"embedding_input_bytes":512}`)
	cfg, err := retrievalProfile()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("INTERVIEW_RETRIEVAL", "")
	page, section := 7, "表格第 1 行"
	first := strings.Repeat("🚀", 128)
	gap := strings.Repeat("　", 128)
	last := " e\u0301中文\n"
	segments := []sourceSegment{
		{ID: "s1", Page: &page, Text: first + gap + last},
		{ID: "s2", Ordinal: 1, Section: &section, Text: "正文"},
	}
	n := utf8.RuneCountInString(segments[0].Text) + 2
	chunks, err := splitInterviewSegments(segments, &n, cfg)
	if err != nil || len(chunks) != 3 {
		t.Fatal(err, len(chunks))
	}
	for i, want := range []string{first, last, "正文"} {
		c := chunks[i]
		if c.Ordinal != i || c.Text != want || c.TextHash != testDigest(want) || len(c.Sources) != 1 {
			t.Fatal(c)
		}
		src := c.Sources[0]
		start := []int{0, 256, 0}[i]
		ordinal := []int{0, 0, 1}[i]
		s := segments[ordinal]
		if src.SegmentID != s.ID || src.Ordinal != ordinal || src.Start != start || src.End != start+utf8.RuneCountInString(want) || src.Page != s.Page || src.Section != s.Section {
			t.Fatal(src)
		}
	}
}

func TestInterviewChunkFailures(t *testing.T) {
	cfg := json.RawMessage(`{"chunk_characters":128,"index_max_chunks":1,"embedding_input_bytes":128}`)
	n := 3
	for _, tc := range []struct {
		name     string
		segments []sourceSegment
		coverage *int
		profile  json.RawMessage
		code     string
	}{
		{"missing", nil, nil, cfg, "EMPTY_SOURCE"},
		{"blank", []sourceSegment{{Text: "\t\n\x1c\x1f　"}}, nil, cfg, "EMPTY_SOURCE"},
		{"coverage", []sourceSegment{{Text: "中"}}, &n, cfg, "SOURCE_COVERAGE_INVALID"},
		{"utf8", []sourceSegment{{Text: "\xff"}}, nil, cfg, "SOURCE_COVERAGE_INVALID"},
		{"gap", []sourceSegment{{Text: "ok"}, {Ordinal: 2, Text: "bad"}}, nil, cfg, "SOURCE_ORDER_INVALID"},
		{"bytes", []sourceSegment{{Text: strings.Repeat("中", 43)}}, nil, cfg, "EMBEDDING_INPUT_TOO_LARGE"},
		{"count", []sourceSegment{{Text: strings.Repeat("a", 129)}}, nil, cfg, "INDEX_CHUNK_LIMIT"},
		{"incomplete", []sourceSegment{{Text: "ok"}}, nil, json.RawMessage("{}"), "INDEX_CONFIG_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks, err := splitInterviewSegments(tc.segments, tc.coverage, tc.profile)
			if chunks != nil || err == nil || err.Error() != tc.code {
				t.Fatal(chunks, err)
			}
		})
	}
}
