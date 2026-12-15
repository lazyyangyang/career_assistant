package main

import (
	"context"
	"encoding/json"

	"strings"
)

func (p *chatProvider) extract(ctx context.Context, s chatSnapshot) (string, error) {
	limit := 0
	if s.Extraction != nil {
		limit = s.Extraction.Output
	}
	if strings.TrimSpace(s.Raw) == "" {
		return "", errProviderResponse
	}
	raw, err := p.completeText(ctx, []historyItem{{"system", jdInstruction}, {"user", s.Raw}}, limit)
	if err != nil {
		return "", err
	}
	return validateJD(raw)
}

// Decode into pointers so JSON null cannot silently become an empty string.
func validateJD(raw string) (string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return "", errProviderResponse
	}
	var summary *string
	if json.Unmarshal(fields["summary"], &summary) != nil || summary == nil {
		return "", errProviderResponse
	}
	result := map[string]any{"summary": *summary}
	nonempty := strings.TrimSpace(*summary) != ""
	for _, key := range []string{"skills", "responsibilities", "hard_requirements"} {
		var items []*string
		if json.Unmarshal(fields[key], &items) != nil || items == nil {
			return "", errProviderResponse
		}
		for _, v := range items {
			if v == nil {
				return "", errProviderResponse
			}
			if strings.TrimSpace(*v) != "" {
				nonempty = true
			}
		}
		result[key] = items
	}
	if !nonempty {
		return "", errProviderResponse
	}
	out, err := json.Marshal(result)
	return string(out), err
}
