package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestRetrievalRanking(t *testing.T) {
	scope := &retrievalScope{Profile: indexProfile{Dimensions: 2}, Snapshot: retrievalSnapshot{Config: map[string]any{"top_k": 2.0, "min_score": 0.0}}}
	block := func(n int, text string, x, y float64) indexedChunk {
		return indexedChunk{interviewChunk{Ordinal: n, Text: text, TextHash: projectDigest(text)}, []float64{x, y}}
	}
	indexes := []retrievalIndex{
		{Material: frozenMaterial{projectSelection: projectSelection{ID: "b"}}, Blocks: []indexedChunk{block(0, "same", 1, 0), block(1, "extra", 0, 1), block(2, "same", -1, 0)}},
		{Material: frozenMaterial{projectSelection: projectSelection{ID: "a"}}, Blocks: []indexedChunk{block(1, "same", 1, 0), block(0, "same", 1, 0), block(2, "edge", 0, -1)}},
	}
	got, err := rankInterviewBlocks(t.Context(), scope, indexes, []float64{1, 0})
	if err != nil || got.State != "evidence_ready" || len(got.Selected) != 2 || len(got.Audit) != 6 {
		t.Fatal(err, got)
	}
	if got.Selected[0].Attachment != "a" || got.Selected[0].Ordinal != 0 || got.Selected[1].Text != "edge" {
		t.Fatal(got.Selected)
	}
	for i, want := range []string{"", "duplicate", "duplicate", "", "top_k", "threshold"} {
		r := got.Audit[i].Reason
		if r == nil && want != "" || r != nil && *r != want {
			t.Fatal(i, want)
		}
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(strings.ToLower(string(raw)), "vector") {
		t.Fatal("vector exposed")
	}
	got, err = rankInterviewBlocks(t.Context(), scope, indexes[:1], []float64{0, -1})
	if err != nil || len(got.Selected) != 1 {
		t.Fatal(err)
	}
	scope.Snapshot.Config["min_score"] = 0.1
	got, err = rankInterviewBlocks(t.Context(), scope, indexes[:1], []float64{0, -1})
	if err != nil || got.State != "no_evidence" || len(got.Selected) != 0 {
		t.Fatal(err, got)
	}
	for _, v := range [][]float64{{0, 0}, {1}, {math.NaN(), 1}, {1, math.Inf(1)}} {
		if result, e := rankInterviewBlocks(t.Context(), scope, indexes, v); result != nil || !errors.Is(e, errIndexVector) {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, e := rankInterviewBlocks(ctx, scope, indexes, []float64{1, 1}); e != context.Canceled {
		t.Fatal(e)
	}
}

func TestScaledCosine(t *testing.T) {
	for _, scale := range []float64{math.MaxFloat64, math.SmallestNonzeroFloat64, 1} {
		a := []float64{scale, -scale}
		for _, tc := range []struct {
			v    []float64
			want float64
		}{
			{a, 1}, {[]float64{-1, 1}, -1}, {[]float64{scale, scale}, 0}, {[]float64{1, 0}, 1 / math.Sqrt2},
		} {
			if got := scaledCosine(a, tc.v); math.IsNaN(got) || math.Abs(got-tc.want) > 1e-14 {
				t.Fatal(got, tc.want)
			}
		}
	}
}
