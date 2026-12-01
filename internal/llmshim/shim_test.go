package llmshim_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wooring12/code-impact/internal/llmshim"
)

func TestFlattenRestoreAndRoute(t *testing.T) {
	req := map[string]any{
		"tools": []any{
			map[string]any{
				"type":        "namespace",
				"name":        "impact",
				"description": "Impact tools",
				"tools": []any{
					map[string]any{"name": "impact_of", "description": "Find impacted symbols"},
				},
			},
			map[string]any{"type": "function", "name": "plain"},
		},
		"input": []any{
			map[string]any{"type": "function_call", "namespace": "impact", "name": "impact_of"},
		},
	}
	mapping := llmshim.Flatten(req)
	tools := req["tools"].([]any)
	if len(tools) != 2 || tools[0].(map[string]any)["name"] != "impact__impact_of" {
		t.Fatalf("unexpected flattened tools: %+v", tools)
	}
	if req["input"].([]any)[0].(map[string]any)["name"] != "impact__impact_of" {
		t.Fatalf("unexpected flattened input item: %+v", req["input"])
	}

	resp := map[string]any{
		"output": []any{
			map[string]any{"type": "function_call", "name": "impact__impact_of"},
		},
	}
	llmshim.Restore(resp, mapping)
	fc := resp["output"].([]any)[0].(map[string]any)
	if fc["namespace"] != "impact" || fc["name"] != "impact_of" {
		t.Fatalf("expected restored namespace+name, got %+v", fc)
	}

	cfg := llmshim.Config{
		Upstream:      "http://default:30000",
		Upstreams:     map[string]string{"gw": "https://gateway.example"},
		FirstTimeouts: map[string]time.Duration{"gw": 30 * time.Second},
	}
	up, path, first := cfg.Route("/gw/v1/responses")
	if up != "https://gateway.example" || path != "/v1/responses" || first != 30*time.Second {
		t.Fatalf("unexpected route: %s %s %v", up, path, first)
	}
	up2, path2, first2 := cfg.Route("/v1/responses")
	if up2 != "http://default:30000" || path2 != "/v1/responses" || first2 != 0 {
		t.Fatalf("unexpected default route: %s %s %v", up2, path2, first2)
	}
}

func TestSSERetryOnPreambleStallAndNamespaceRestore(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
		flusher.Flush()
		if n == 1 {
			// Stall past first-byte content timeout.
			time.Sleep(250 * time.Millisecond)
			return
		}
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"impact__impact_of\"}}\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	cfg := llmshim.Config{
		Upstream:      upstream.URL,
		Upstreams:     map[string]string{"gw": upstream.URL},
		FirstTimeouts: map[string]time.Duration{"gw": 80 * time.Millisecond},
		FirstTries:    3,
		LongTimeout:   5 * time.Second,
	}
	shim := httptest.NewServer(llmshim.NewHandler(cfg, func(string) {}))
	defer shim.Close()

	body, _ := json.Marshal(map[string]any{
		"tools": []any{
			map[string]any{
				"type":  "namespace",
				"name":  "impact",
				"tools": []any{map[string]any{"name": "impact_of", "description": "desc"}},
			},
		},
	})
	resp, err := http.Post(shim.URL+"/gw/v1/responses", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post shim: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after retry, got %d: %s", resp.StatusCode, string(raw))
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream attempts, got %d", calls.Load())
	}
	if !strings.Contains(string(raw), `"namespace":"impact"`) || !strings.Contains(string(raw), `"name":"impact_of"`) {
		t.Fatalf("expected restored namespace+name in SSE output: %s", string(raw))
	}
}
