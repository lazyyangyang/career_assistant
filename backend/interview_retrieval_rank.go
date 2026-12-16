package main

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"slices"
)

type retrievalHit struct {
	interviewChunk
	Attachment string  `json:"attachment_id"`
	Filename   string  `json:"filename"`
	Version    int64   `json:"result_version"`
	IndexID    string  `json:"index_id"`
	ConfigHash string  `json:"index_config_hash"`
	Score      float64 `json:"score"`
}

type retrievalDecision struct {
	Attachment string  `json:"attachment_id"`
	Ordinal    int     `json:"ordinal"`
	Score      float64 `json:"score"`
	Reason     *string `json:"reason"`
}

type retrievalResult struct {
	State    string
	Selected []retrievalHit
	Audit    []retrievalDecision
}

// Scale independently before multiplying so that even extreme finite
// coordinates have a representable norm. The caller validates both vectors.
func scaledCosine(a, b []float64) float64 {
	var sa, sb float64
	for i, x := range a {
		sa = max(sa, math.Abs(x))
		sb = max(sb, math.Abs(b[i]))
	}
	var dot, aa, bb float64
	for i, x := range a {
		x /= sa
		y := b[i] / sb
		dot += x * y
		aa += x * x
		bb += y * y
	}
	return dot / math.Sqrt(aa*bb)
}

func rankInterviewBlocks(ctx context.Context, scope *retrievalScope, indexes []retrievalIndex, query []float64) (*retrievalResult, error) {
	k, ok := scope.Snapshot.Config["top_k"].(float64)
	threshold, valid := scope.Snapshot.Config["min_score"].(float64)
	if !ok || !valid || k < 1 || k > 20 || math.Trunc(k) != k || math.IsNaN(threshold) || threshold < -1 || threshold > 1 {
		return nil, retrievalConfigChanged
	}
	if err := validateIndexVector(query, scope.Profile.Dimensions); err != nil {
		return nil, err
	}
	_, hash := (indexKey{Profile: scope.Profile}).config()
	var hits []retrievalHit
	for _, index := range indexes {
		m := index.Material
		for _, block := range index.Blocks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := validateIndexVector(block.Vector, len(query)); err != nil {
				return nil, err
			}
			hits = append(hits, retrievalHit{interviewChunk: block.interviewChunk, Attachment: m.ID, Filename: m.Filename, Version: m.Version,
				IndexID: index.IndexID, ConfigHash: hash, Score: scaledCosine(query, block.Vector)})
		}
	}
	slices.SortFunc(hits, func(a, b retrievalHit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Attachment, b.Attachment), cmp.Compare(a.Ordinal, b.Ordinal))
	})
	result := &retrievalResult{State: "no_evidence", Selected: []retrievalHit{}, Audit: make([]retrievalDecision, 0, len(hits))}
	seen := map[string]bool{}
	for _, hit := range hits {
		decision := retrievalDecision{Attachment: hit.Attachment, Ordinal: hit.Ordinal, Score: hit.Score}
		var reason string
		switch {
		case hit.Score < threshold:
			reason = "threshold"
		case seen[hit.TextHash]:
			reason = "duplicate"
		case len(result.Selected) >= int(k):
			reason = "top_k"
		default:
			result.Selected = append(result.Selected, hit)
			result.State = "evidence_ready"
			seen[hit.TextHash] = true
		}
		if reason != "" {
			decision.Reason = &reason
		}
		result.Audit = append(result.Audit, decision)
	}
	return result, nil
}

// query is the complete serialized turn query. No database transaction spans
// the provider call. Evidence publication must still validate the live run.
func retrieveInterviewBlocks(ctx context.Context, db *sql.DB, uid, sid string, ids []string, query string) (*retrievalResult, error) {
	scope, indexes, err := loadRetrievalScope(ctx, db, uid, sid, ids)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return &retrievalResult{State: "retrieval_skipped_clarification", Selected: []retrievalHit{}, Audit: []retrievalDecision{}}, nil
	}
	if len(query) > scope.Profile.InputBytes {
		return nil, uploadProblem{422, "INTERVIEW_QUERY_TOO_LARGE", "完整检索输入超出 Embedding 限额"}
	}
	client, err := loadEmbeddingClient()
	if err != nil || client.profile != scope.Profile {
		return nil, retrievalConfigChanged
	}
	vectors, err := client.embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	ranked, err := rankInterviewBlocks(ctx, scope, indexes, vectors[0])
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := validateRetrievalScope(ctx, tx, uid, sid, ids)
	if err != nil {
		return nil, err
	}
	if current.SnapshotID != scope.SnapshotID {
		return nil, retrievalVersionConflict
	}
	return ranked, nil
}
