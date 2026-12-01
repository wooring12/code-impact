package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/mcp"
)

func setupTestDB(t *testing.T) config.Settings {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "graph.db")
	g, err := graph.Open(dbPath, false)
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	m1, _ := g.AddNode("method", "alpha", "com.demo.A#alpha()", graph.NodeInput{Repo: "fineract", Path: "A.java", StartLine: 10, EndLine: 20, Signature: "void alpha()"})
	m2, _ := g.AddNode("method", "beta", "com.demo.B#beta()", graph.NodeInput{Repo: "fineract", Path: "B.java", StartLine: 5, EndLine: 15, Signature: "void beta()"})
	_ = g.AddEdge(m1, m2, "calls", "12")
	_ = g.ExecRaw("INSERT INTO tests(repo, path, symbol) VALUES('fineract', 'ATest.java', 'A')")
	_ = g.ExecRaw("INSERT INTO cochange(repo, a, b, n) VALUES('fineract', 'A.java', 'B.java', 4)")
	_ = g.ExecRaw("INSERT INTO file_stats(repo, path, commits) VALUES('fineract', 'A.java', 7)")
	_ = g.Commit()
	_ = g.Close()
	cfg := config.Load()
	cfg.DBPath = dbPath
	return cfg
}

func TestMCPStdioServersAndToolCalls(t *testing.T) {
	cfg := setupTestDB(t)
	cfgFn := func() config.Settings { return cfg }

	searchSrv := mcp.NewSearchServer(cfgFn)
	cgSrv := mcp.NewCallgraphServer(cfgFn)
	impSrv := mcp.NewImpactServer(cfgFn)

	// Stdio JSON-RPC round trip on callgraph server
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"path_between","arguments":{"source":"A#alpha","target":"B#beta"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := cgSrv.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("serve stdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d: %s", len(lines), out.String())
	}
	if !strings.Contains(lines[2], `"found":true`) || !strings.Contains(lines[2], `--calls-->`) {
		t.Fatalf("unexpected path_between output: %s", lines[2])
	}

	// Direct tool checks across all 3 servers
	symRes, err := searchSrv.CallTool(context.Background(), "get_symbol", json.RawMessage(`{"symbol":"A#alpha"}`))
	if err != nil {
		t.Fatalf("get_symbol: %v", err)
	}
	if symRes.(map[string]any)["symbol"] != "A#alpha" {
		t.Fatalf("unexpected get_symbol result: %+v", symRes)
	}

	impRes, err := impSrv.CallTool(context.Background(), "impact_of", json.RawMessage(`{"symbols":["com.demo.B#beta()"],"use_rerank":false}`))
	if err != nil {
		t.Fatalf("impact_of: %v", err)
	}
	impacted := impRes.(map[string]any)["impacted"].([]map[string]any)
	if len(impacted) != 1 || impacted[0]["symbol"] != "A#alpha" {
		t.Fatalf("unexpected impacted result: %+v", impRes)
	}

	testsRes, err := impSrv.CallTool(context.Background(), "related_tests", json.RawMessage(`{"symbol":"A#alpha"}`))
	if err != nil || len(testsRes.(map[string]any)["tests"].([]map[string]any)) != 1 {
		t.Fatalf("unexpected related_tests result: %+v err=%v", testsRes, err)
	}
}
