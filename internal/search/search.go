package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/models"
)

// SearchKinds lists all graph node kinds indexed for code search.
var SearchKinds = []string{
	"class", "interface", "enum", "record", "method", "constructor", "endpoint", "db_table",
	"ts_component", "ts_service", "ts_resolver", "ts_class", "ts_method", "ui_route",
}

// Hit represents a single RRF-fused search hit.
type Hit struct {
	ID      int64    `json:"id"`
	RRF     float64  `json:"rrf"`
	Sources []string `json:"sources"`
}

// HybridResult holds ranked search hits alongside active engines and degraded errors.
type HybridResult struct {
	Hits    []Hit             `json:"hits"`
	Engines []string          `json:"engines"`
	Errors  map[string]string `json:"errors"`
}

// DocText builds the embedding/reranking document representation for a graph node.
func DocText(n graph.Node) string {
	var parts []string
	parts = append(parts, n.Kind+" "+n.QName)
	if n.Signature != "" {
		parts = append(parts, n.Signature)
	}
	if n.Doc != "" {
		parts = append(parts, n.Doc)
	}
	if n.Body != "" {
		parts = append(parts, truncateRunes(n.Body, 2500))
	}
	return strings.Join(parts, "\n")
}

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

func indexBody(cfg config.Settings, engine string) map[string]any {
	analysis := map[string]any{
		"analysis": map[string]any{
			"filter": map[string]any{
				"code_split": map[string]any{
					"type": "word_delimiter", "split_on_case_change": true,
					"split_on_numerics": true, "preserve_original": true,
				},
			},
			"analyzer": map[string]any{
				"code": map[string]any{
					"type": "custom", "tokenizer": "code_tok", "filter": []string{"code_split", "lowercase"},
				},
			},
			"tokenizer": map[string]any{
				"code_tok": map[string]any{"type": "pattern", "pattern": `[^A-Za-z0-9_]+`},
			},
		},
	}
	textFields := map[string]any{
		"qname":     map[string]any{"type": "text", "analyzer": "code", "fields": map[string]any{"raw": map[string]any{"type": "keyword"}}},
		"name":      map[string]any{"type": "text", "analyzer": "code", "fields": map[string]any{"raw": map[string]any{"type": "keyword"}}},
		"kind":      map[string]any{"type": "keyword"},
		"repo":      map[string]any{"type": "keyword"},
		"path":      map[string]any{"type": "text", "analyzer": "code", "fields": map[string]any{"raw": map[string]any{"type": "keyword"}}},
		"line":      map[string]any{"type": "integer"},
		"signature": map[string]any{"type": "text", "analyzer": "code"},
		"doc":       map[string]any{"type": "text"},
		"body":      map[string]any{"type": "text", "analyzer": "code"},
	}

	var vec map[string]any
	var settings map[string]any
	if engine == "es" {
		vec = map[string]any{"type": "dense_vector", "dims": cfg.EmbedDim, "index": true, "similarity": "cosine"}
		settings = map[string]any{"number_of_shards": 1, "number_of_replicas": 0, "analysis": analysis["analysis"]}
	} else {
		vec = map[string]any{
			"type":      "knn_vector",
			"dimension": cfg.EmbedDim,
			"method":    map[string]any{"name": "hnsw", "engine": "lucene", "space_type": "cosinesimil"},
		}
		settings = map[string]any{
			"index": map[string]any{"number_of_shards": 1, "number_of_replicas": 0, "knn": true, "analysis": analysis["analysis"]},
		}
	}
	props := make(map[string]any, len(textFields)+1)
	for k, v := range textFields {
		props[k] = v
	}
	props["embedding"] = vec
	return map[string]any{
		"settings": settings,
		"mappings": map[string]any{"properties": props},
	}
}

// BuildIndex embeds all searchable nodes and indexes them in Elasticsearch and OpenSearch.
func BuildIndex(ctx context.Context, cfg config.Settings, g *graph.Graph, log func(string)) (map[string]any, error) {
	phs := make([]string, len(SearchKinds))
	args := make([]any, len(SearchKinds))
	for i, k := range SearchKinds {
		phs[i] = "?"
		args[i] = k
	}
	rows, err := g.QueryNodes(
		"SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE kind IN ("+strings.Join(phs, ",")+")",
		args...,
	)
	if err != nil {
		return nil, err
	}
	if log != nil {
		log(fmt.Sprintf("[search] %d개 심볼 임베딩 시작", len(rows)))
	}
	docs := make([]string, len(rows))
	for i, r := range rows {
		docs[i] = DocText(r)
	}
	vecs, err := models.Embed(ctx, cfg, docs, false, 32)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 120 * time.Second}
	result := map[string]any{"docs": len(rows)}
	engines := []struct {
		name string
		url  string
	}{
		{"es", cfg.ESURL},
		{"os", cfg.OSURL},
	}
	for _, eng := range engines {
		_, _ = doEngineReq(ctx, client, http.MethodDelete, eng.url+"/"+cfg.IndexName, nil, "application/json")
		if _, err := doEngineReqJSON(ctx, client, http.MethodPut, eng.url+"/"+cfg.IndexName, indexBody(cfg, eng.name)); err != nil {
			return nil, err
		}
		errCount := 0
		for i := 0; i < len(rows); i += 500 {
			end := min(i+500, len(rows))
			var bulk bytes.Buffer
			for j := i; j < end; j++ {
				row := rows[j]
				metaLine, _ := json.Marshal(map[string]any{"index": map[string]any{"_index": cfg.IndexName, "_id": strconv.FormatInt(row.ID, 10)}})
				docLine, _ := json.Marshal(map[string]any{
					"qname":     row.QName,
					"name":      row.Name,
					"kind":      row.Kind,
					"repo":      row.Repo,
					"path":      row.Path,
					"line":      row.StartLine,
					"signature": row.Signature,
					"doc":       row.Doc,
					"body":      truncateRunes(row.Body, 8000),
					"embedding": vecs[j],
				})
				bulk.Write(metaLine)
				bulk.WriteByte('\n')
				bulk.Write(docLine)
				bulk.WriteByte('\n')
			}
			respBytes, err := doEngineReq(ctx, client, http.MethodPost, eng.url+"/_bulk", bulk.Bytes(), "application/x-ndjson")
			if err != nil {
				return nil, err
			}
			var bulkResp struct {
				Items []map[string]struct {
					Error any `json:"error"`
				} `json:"items"`
			}
			if err := json.Unmarshal(respBytes, &bulkResp); err == nil {
				for _, item := range bulkResp.Items {
					if idx := item["index"]; idx.Error != nil {
						errCount++
					}
				}
			}
		}
		_, _ = doEngineReq(ctx, client, http.MethodPost, eng.url+"/"+cfg.IndexName+"/_refresh", nil, "application/json")
		cntBytes, err := doEngineReq(ctx, client, http.MethodGet, eng.url+"/"+cfg.IndexName+"/_count", nil, "application/json")
		if err != nil {
			return nil, err
		}
		var cntResp struct {
			Count int `json:"count"`
		}
		_ = json.Unmarshal(cntBytes, &cntResp)
		result[eng.name] = map[string]any{"count": cntResp.Count, "errors": errCount}
		if log != nil {
			log(fmt.Sprintf("[search] %s: 문서 %d건, 오류 %d건", eng.name, cntResp.Count, errCount))
		}
	}
	return result, nil
}

// Hybrid queries BM25 + kNN on Elasticsearch and/or OpenSearch and fuses rankings via RRF.
func Hybrid(ctx context.Context, cfg config.Settings, query string, k int, kinds []string, repo, engine string, rrfK int) (HybridResult, error) {
	if k <= 0 {
		k = 10
	}
	if rrfK <= 0 {
		rrfK = 60
	}
	if engine == "" {
		engine = "both"
	}
	vecs, err := models.Embed(ctx, cfg, []string{query}, true, 32)
	if err != nil || len(vecs) == 0 {
		return HybridResult{}, err
	}
	vec := vecs[0]

	var flt []map[string]any
	if len(kinds) > 0 {
		flt = append(flt, map[string]any{"terms": map[string]any{"kind": kinds}})
	}
	if repo != "" {
		flt = append(flt, map[string]any{"term": map[string]any{"repo": repo}})
	}

	pool := max(k*3, 30)
	client := &http.Client{Timeout: 30 * time.Second}
	lists := make(map[string][]string)
	errorsMap := make(map[string]string)

	targets := []struct {
		name string
		url  string
	}{
		{"es", cfg.ESURL},
		{"os", cfg.OSURL},
	}
	for _, t := range targets {
		if engine != "both" && engine != t.name {
			continue
		}
		bm, err1 := runBM25(ctx, client, t.url, cfg.IndexName, query, pool, flt)
		if err1 != nil {
			errorsMap[t.name] = truncateRunes(err1.Error(), 200)
			continue
		}
		kn, err2 := runKNN(ctx, client, t.url, cfg.IndexName, t.name, vec, pool, flt)
		if err2 != nil {
			errorsMap[t.name] = truncateRunes(err2.Error(), 200)
			continue
		}
		lists[t.name+":bm25"] = bm
		lists[t.name+":knn"] = kn
	}

	scores := make(map[string]float64)
	prov := make(map[string][]string)
	activeEngines := make(map[string]struct{})
	for name, ids := range lists {
		engName, _, _ := strings.Cut(name, ":")
		activeEngines[engName] = struct{}{}
		for rank, did := range ids {
			scores[did] += 1.0 / float64(rrfK+rank+1)
			prov[did] = append(prov[did], fmt.Sprintf("%s#%d", name, rank+1))
		}
	}

	rankedIDs := make([]string, 0, len(scores))
	for did := range scores {
		rankedIDs = append(rankedIDs, did)
	}
	sort.Slice(rankedIDs, func(i, j int) bool {
		if scores[rankedIDs[i]] != scores[rankedIDs[j]] {
			return scores[rankedIDs[i]] > scores[rankedIDs[j]]
		}
		return rankedIDs[i] < rankedIDs[j]
	})
	if k < len(rankedIDs) {
		rankedIDs = rankedIDs[:k]
	}

	hits := make([]Hit, 0, len(rankedIDs))
	for _, did := range rankedIDs {
		idNum, convErr := strconv.ParseInt(did, 10, 64)
		if convErr != nil {
			continue
		}
		hits = append(hits, Hit{
			ID:      idNum,
			RRF:     math.Round(scores[did]*1e5) / 1e5,
			Sources: prov[did],
		})
	}
	engList := make([]string, 0, len(activeEngines))
	for e := range activeEngines {
		engList = append(engList, e)
	}
	sort.Strings(engList)
	return HybridResult{Hits: hits, Engines: engList, Errors: errorsMap}, nil
}

func runBM25(ctx context.Context, client *http.Client, baseURL, indexName, query string, k int, flt []map[string]any) ([]string, error) {
	body := map[string]any{
		"size":    k,
		"_source": false,
		"query": map[string]any{
			"bool": map[string]any{
				"must": map[string]any{
					"multi_match": map[string]any{
						"query":  query,
						"fields": []string{"name^4", "qname^2", "signature^2", "path", "doc", "body"},
					},
				},
				"filter": flt,
			},
		},
	}
	return searchIDs(ctx, client, baseURL+"/"+indexName+"/_search", body)
}

func runKNN(ctx context.Context, client *http.Client, baseURL, indexName, eng string, vec []float64, k int, flt []map[string]any) ([]string, error) {
	var body map[string]any
	if eng == "es" {
		knn := map[string]any{
			"field":          "embedding",
			"query_vector":   vec,
			"k":              k,
			"num_candidates": max(100, k*5),
		}
		if len(flt) > 0 {
			knn["filter"] = flt
		}
		body = map[string]any{"size": k, "_source": false, "knn": knn}
	} else {
		inner := map[string]any{"vector": vec, "k": k}
		if len(flt) > 0 {
			inner["filter"] = map[string]any{"bool": map[string]any{"filter": flt}}
		}
		body = map[string]any{
			"size":    k,
			"_source": false,
			"query":   map[string]any{"knn": map[string]any{"embedding": inner}},
		}
	}
	return searchIDs(ctx, client, baseURL+"/"+indexName+"/_search", body)
}

func searchIDs(ctx context.Context, client *http.Client, endpoint string, body map[string]any) ([]string, error) {
	raw, err := doEngineReqJSON(ctx, client, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Hits struct {
			Hits []struct {
				ID string `json:"_id"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	ids := make([]string, len(parsed.Hits.Hits))
	for i, h := range parsed.Hits.Hits {
		ids[i] = h.ID
	}
	return ids, nil
}

func doEngineReqJSON(ctx context.Context, client *http.Client, method, url string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return doEngineReq(ctx, client, method, url, raw, "application/json")
}

func doEngineReq(ctx context.Context, client *http.Client, method, url string, body []byte, ctype string) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateRunes(string(data), 160))
	}
	return data, nil
}
