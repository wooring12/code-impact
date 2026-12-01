package models

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/wooring12/code-impact/internal/config"
)

const QueryInstruct = "Instruct: Given a description of a code change or a question about a codebase, retrieve the relevant source code\nQuery: "

var httpClient = &http.Client{Timeout: 120 * time.Second}

func truncateRunes(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// Embed calls the OpenAI-compatible embeddings endpoint in batches.
func Embed(ctx context.Context, cfg config.Settings, texts []string, isQuery bool, batchSize int) ([][]float64, error) {
	if batchSize <= 0 {
		batchSize = 32
	}
	out := make([][]float64, 0, len(texts))
	for i := 0; i < len(texts); i += batchSize {
		end := min(i+batchSize, len(texts))
		chunk := make([]string, end-i)
		for j, text := range texts[i:end] {
			val := text
			if isQuery {
				val = QueryInstruct + val
			}
			val = truncateRunes(val, 6000)
			if val == "" {
				val = " "
			}
			chunk[j] = val
		}
		payload, err := json.Marshal(map[string]any{
			"model": cfg.EmbedModel,
			"input": chunk,
		})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.EmbedURL+"/embeddings", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("embed HTTP %d", resp.StatusCode)
		}
		var parsed struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float64 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		sort.Slice(parsed.Data, func(a, b int) bool {
			return parsed.Data[a].Index < parsed.Data[b].Index
		})
		for _, item := range parsed.Data {
			out = append(out, item.Embedding)
		}
	}
	return out, nil
}

// Rerank scores documents against a query using the reranker endpoint.
func Rerank(ctx context.Context, cfg config.Settings, query string, docs []string) ([]float64, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	trimmed := make([]string, len(docs))
	for i, d := range docs {
		trimmed[i] = truncateRunes(d, 3000)
	}
	payload, err := json.Marshal(map[string]any{
		"model":     cfg.RerankModel,
		"query":     query,
		"documents": trimmed,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RerankURL+"/v1/rerank", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("rerank HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Results []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	scores := make([]float64, len(docs))
	for _, item := range parsed.Results {
		if item.Index >= 0 && item.Index < len(scores) {
			scores[item.Index] = item.RelevanceScore
		}
	}
	return scores, nil
}
