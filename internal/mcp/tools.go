package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/gitinfo"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/impact"
	"github.com/wooring12/code-impact/internal/ontology"
	"github.com/wooring12/code-impact/internal/search"
)

func openGraph(cfg config.Settings) (*graph.Graph, error) {
	return graph.Open(cfg.DBPath, true)
}

func truncateStr(s string, maxLen int) string {
	count := 0
	for i := range s {
		if count == maxLen {
			return s[:i]
		}
		count++
	}
	return s
}

func brief(r graph.Node, withBody bool) map[string]any {
	var loc any
	if r.Path != "" {
		loc = fmt.Sprintf("%s:%s:%d-%d", r.Repo, r.Path, r.StartLine, r.EndLine)
	}
	d := map[string]any{
		"symbol":    impact.Short(r),
		"kind":      r.Kind,
		"qname":     r.QName,
		"location":  loc,
		"signature": nilIfEmpty(r.Signature),
	}
	if r.Doc != "" {
		d["doc"] = truncateStr(r.Doc, 300)
	}
	if withBody && r.Body != "" {
		d["body"] = truncateStr(r.Body, 4000)
	}
	return d
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func resolveSymbol(g *graph.Graph, symbol string) (*graph.Node, []string, error) {
	rows, err := g.Lookup(symbol, nil, 10)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, []string{}, nil
	}
	others := make([]string, 0, len(rows)-1)
	for _, r := range rows[1:] {
		others = append(others, r.QName)
	}
	return &rows[0], others, nil
}

// NewSearchServer builds the code-search MCP server (search_code, get_symbol).
func NewSearchServer(cfgFn func() config.Settings) *Server {
	srv := NewServer("code-search", "0.1.0",
		"Hybrid code search over Fineract (Java backend) and Mifos web-app (Angular UI) savings scope. "+
			"Runs keyword(BM25)+vector search on BOTH Elasticsearch and OpenSearch and fuses with RRF. "+
			"Use it to find starting points; then use callgraph/impact tools.")

	srv.AddTool(Tool{
		Name:        "search_code",
		Description: "Find code symbols by natural language or identifiers. kinds: optional filter. repo: repository name. engine: both | es | os.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":  map[string]any{"type": "string"},
				"k":      map[string]any{"type": "integer", "default": 10},
				"kinds":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"repo":   map[string]any{"type": "string"},
				"engine": map[string]any{"type": "string", "default": "both"},
			},
			"required": []string{"query"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Query  string   `json:"query"`
				K      int      `json:"k"`
				Kinds  []string `json:"kinds"`
				Repo   string   `json:"repo"`
				Engine string   `json:"engine"`
			}
			p.K = 10
			p.Engine = "both"
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			cfg := cfgFn()
			g, err := openGraph(cfg)
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			k := min(max(p.K, 1), 50)
			res, err := search.Hybrid(ctx, cfg, p.Query, k, p.Kinds, p.Repo, p.Engine, 60)
			if err != nil {
				return nil, err
			}
			ids := make([]int64, len(res.Hits))
			for i, h := range res.Hits {
				ids[i] = h.ID
			}
			rows, err := g.Nodes(ids)
			if err != nil {
				return nil, err
			}
			hits := make([]map[string]any, 0, len(res.Hits))
			for _, h := range res.Hits {
				r, ok := rows[h.ID]
				if !ok {
					continue
				}
				entry := brief(r, false)
				entry["rrf"] = h.RRF
				entry["sources"] = h.Sources
				hits = append(hits, entry)
			}
			return map[string]any{
				"hits":          hits,
				"engines":       res.Engines,
				"engine_errors": res.Errors,
			}, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "get_symbol",
		Description: "Get one symbol's location, signature, doc and source body. symbol: qname, 'Class#method', 'Class.method', or a plain name.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol":    map[string]any{"type": "string"},
				"with_body": map[string]any{"type": "boolean", "default": true},
			},
			"required": []string{"symbol"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Symbol   string `json:"symbol"`
				WithBody *bool  `json:"with_body"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			withBody := true
			if p.WithBody != nil {
				withBody = *p.WithBody
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			row, others, err := resolveSymbol(g, p.Symbol)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return map[string]any{"error": "symbol not found: " + p.Symbol}, nil
			}
			out := brief(*row, withBody)
			out["other_matches"] = others
			return out, nil
		},
	})

	return srv
}

// NewCallgraphServer builds the callgraph MCP server (callers, callees, neighbors, path_between).
func NewCallgraphServer(cfgFn func() config.Settings) *Server {
	srv := NewServer("callgraph", "0.1.0",
		"Static call/dependency graph. Edge kinds: calls, dispatches (command -> handler), instantiates, "+
			"overrides, inherits, injects, exposes (method -> REST endpoint), http_calls (UI -> endpoint), "+
			"reads_table/writes_table/maps_table (-> DB table), routes_to/resolves/renders (UI route/screen), contains.")

	walk := func(g *graph.Graph, start int64, dir string, kinds []string, depth, limit int) ([]map[string]any, error) {
		seen := map[int64]bool{start: true}
		frontier := []int64{start}
		type item struct {
			depth    int
			edge     string
			evidence string
			from     int64
			id       int64
		}
		var collected []item
		for d := 1; d <= depth; d++ {
			var nxt []int64
			for _, nid := range frontier {
				var edges []graph.Edge
				var err error
				if dir == "in" {
					edges, err = g.InEdges(nid, kinds...)
				} else {
					edges, err = g.OutEdges(nid, kinds...)
				}
				if err != nil {
					return nil, err
				}
				for _, e := range edges {
					if seen[e.Other] {
						continue
					}
					seen[e.Other] = true
					nxt = append(nxt, e.Other)
					collected = append(collected, item{depth: d, edge: e.Kind, evidence: e.Evidence, from: nid, id: e.Other})
					if len(collected) >= limit {
						break
					}
				}
				if len(collected) >= limit {
					break
				}
			}
			frontier = nxt
			if len(collected) >= limit || len(frontier) == 0 {
				break
			}
		}
		needIDs := make([]int64, 0, len(collected)*2)
		for _, o := range collected {
			needIDs = append(needIDs, o.id, o.from)
		}
		rows, err := g.Nodes(needIDs)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(collected))
		for _, o := range collected {
			entry := brief(rows[o.id], false)
			entry["depth"] = o.depth
			entry["edge"] = o.edge
			entry["evidence"] = nilIfEmpty(o.evidence)
			entry["via"] = impact.Short(rows[o.from])
			out = append(out, entry)
		}
		return out, nil
	}

	walkAll := func(g *graph.Graph, nid int64, dir string, limit int) ([]map[string]any, error) {
		var edges []graph.Edge
		var err error
		if dir == "in" {
			edges, err = g.InEdges(nid)
		} else {
			edges, err = g.OutEdges(nid)
		}
		if err != nil {
			return nil, err
		}
		if limit < len(edges) {
			edges = edges[:limit]
		}
		ids := make([]int64, len(edges))
		for i, e := range edges {
			ids[i] = e.Other
		}
		rows, err := g.Nodes(ids)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(edges))
		for _, e := range edges {
			r, ok := rows[e.Other]
			if !ok {
				continue
			}
			entry := brief(r, false)
			entry["edge"] = e.Kind
			entry["evidence"] = nilIfEmpty(e.Evidence)
			out = append(out, entry)
		}
		return out, nil
	}

	srv.AddTool(Tool{
		Name:        "callers",
		Description: "Who calls / dispatches to / instantiates / calls over HTTP this symbol (reverse edges).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol": map[string]any{"type": "string"},
				"depth":  map[string]any{"type": "integer", "default": 1},
				"limit":  map[string]any{"type": "integer", "default": 50},
			},
			"required": []string{"symbol"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Symbol string `json:"symbol"`
				Depth  int    `json:"depth"`
				Limit  int    `json:"limit"`
			}
			p.Depth, p.Limit = 1, 50
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			row, others, err := resolveSymbol(g, p.Symbol)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return map[string]any{"error": "symbol not found: " + p.Symbol}, nil
			}
			list, err := walk(g, row.ID, "in", []string{"calls", "dispatches", "instantiates", "http_calls", "overrides"},
				min(max(p.Depth, 1), 5), min(max(p.Limit, 1), 200))
			if err != nil {
				return nil, err
			}
			return map[string]any{"symbol": brief(*row, false), "other_matches": others, "callers": list}, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "callees",
		Description: "What this symbol calls, dispatches to, exposes, and which DB tables it reads/writes (forward edges).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol": map[string]any{"type": "string"},
				"depth":  map[string]any{"type": "integer", "default": 1},
				"limit":  map[string]any{"type": "integer", "default": 50},
			},
			"required": []string{"symbol"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Symbol string `json:"symbol"`
				Depth  int    `json:"depth"`
				Limit  int    `json:"limit"`
			}
			p.Depth, p.Limit = 1, 50
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			row, others, err := resolveSymbol(g, p.Symbol)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return map[string]any{"error": "symbol not found: " + p.Symbol}, nil
			}
			kinds := []string{"calls", "dispatches", "instantiates", "exposes", "http_calls", "reads_table", "writes_table"}
			list, err := walk(g, row.ID, "out", kinds, min(max(p.Depth, 1), 5), min(max(p.Limit, 1), 200))
			if err != nil {
				return nil, err
			}
			return map[string]any{"symbol": brief(*row, false), "other_matches": others, "callees": list}, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "neighbors",
		Description: "All direct relations of a symbol, optionally filtered by edge kinds. direction: in | out | both.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol":     map[string]any{"type": "string"},
				"edge_kinds": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"direction":  map[string]any{"type": "string", "default": "both"},
				"limit":      map[string]any{"type": "integer", "default": 80},
			},
			"required": []string{"symbol"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Symbol    string   `json:"symbol"`
				EdgeKinds []string `json:"edge_kinds"`
				Direction string   `json:"direction"`
				Limit     int      `json:"limit"`
			}
			p.Direction, p.Limit = "both", 80
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			row, others, err := resolveSymbol(g, p.Symbol)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return map[string]any{"error": "symbol not found: " + p.Symbol}, nil
			}
			res := map[string]any{"symbol": brief(*row, false), "other_matches": others}
			if p.Direction == "out" || p.Direction == "both" {
				if len(p.EdgeKinds) > 0 {
					res["out"], err = walk(g, row.ID, "out", p.EdgeKinds, 1, p.Limit)
				} else {
					res["out"], err = walkAll(g, row.ID, "out", p.Limit)
				}
				if err != nil {
					return nil, err
				}
			}
			if p.Direction == "in" || p.Direction == "both" {
				if len(p.EdgeKinds) > 0 {
					res["in"], err = walk(g, row.ID, "in", p.EdgeKinds, 1, p.Limit)
				} else {
					res["in"], err = walkAll(g, row.ID, "in", p.Limit)
				}
				if err != nil {
					return nil, err
				}
			}
			return res, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "path_between",
		Description: "Shortest dependency path from source to target following forward edges.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source":    map[string]any{"type": "string"},
				"target":    map[string]any{"type": "string"},
				"max_depth": map[string]any{"type": "integer", "default": 8},
			},
			"required": []string{"source", "target"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Source   string `json:"source"`
				Target   string `json:"target"`
				MaxDepth int    `json:"max_depth"`
			}
			p.MaxDepth = 8
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			a, _, err := resolveSymbol(g, p.Source)
			if err != nil {
				return nil, err
			}
			b, _, err := resolveSymbol(g, p.Target)
			if err != nil {
				return nil, err
			}
			if a == nil || b == nil {
				return map[string]any{"error": "source or target not found"}, nil
			}
			fwd := []string{"calls", "dispatches", "instantiates", "exposes", "http_calls", "reads_table",
				"writes_table", "overrides", "routes_to", "resolves", "renders", "contains", "maps_table"}
			type step struct {
				prev int64
				kind string
			}
			prev := map[int64]*step{a.ID: nil}
			frontier := []int64{a.ID}
			for d := 0; d < min(max(p.MaxDepth, 1), 12); d++ {
				var nxt []int64
				for _, nid := range frontier {
					edges, err := g.OutEdges(nid, fwd...)
					if err != nil {
						return nil, err
					}
					for _, e := range edges {
						if _, ok := prev[e.Other]; !ok {
							prev[e.Other] = &step{prev: nid, kind: e.Kind}
							nxt = append(nxt, e.Other)
						}
					}
				}
				if _, ok := prev[b.ID]; ok || len(nxt) == 0 {
					break
				}
				frontier = nxt
			}
			if _, ok := prev[b.ID]; !ok {
				return map[string]any{"found": false, "source": brief(*a, false), "target": brief(*b, false)}, nil
			}
			type pathStep struct {
				id   int64
				kind string
			}
			var rev []pathStep
			cur := b.ID
			for prev[cur] != nil {
				st := prev[cur]
				rev = append(rev, pathStep{id: cur, kind: st.kind})
				cur = st.prev
			}
			needIDs := []int64{a.ID}
			for _, ps := range rev {
				needIDs = append(needIDs, ps.id)
			}
			rows, err := g.Nodes(needIDs)
			if err != nil {
				return nil, err
			}
			steps := []string{impact.Short(rows[a.ID])}
			for i := len(rev) - 1; i >= 0; i-- {
				ps := rev[i]
				steps = append(steps, fmt.Sprintf("--%s--> %s", ps.kind, impact.Short(rows[ps.id])))
			}
			return map[string]any{"found": true, "steps": steps}, nil
		},
	})

	return srv
}

// NewImpactServer builds the impact MCP server (impact_of, cochange, related_tests, git_log, ontology_table, ontology_find_tables).
func NewImpactServer(cfgFn func() config.Settings) *Server {
	srv := NewServer("impact", "0.1.0",
		"Impact analysis = search -> graph expansion -> pruning. Call impact_of FIRST with a natural-language change "+
			"request (query), symbols, a unified diff, or a commit sha. Every result carries a 'why' chain (evidence path). "+
			"Then verify the top items with callgraph/get_symbol, and use ontology_table for DB business meaning.")

	srv.AddTool(Tool{
		Name:        "impact_of",
		Description: "Ranked list of code, REST APIs, UI routes/screens and DB tables affected by a change, with evidence.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":      map[string]any{"type": "string"},
				"symbols":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"diff":       map[string]any{"type": "string"},
				"commit":     map[string]any{"type": "string"},
				"repo":       map[string]any{"type": "string"},
				"max_depth":  map[string]any{"type": "integer", "default": 10},
				"top_k":      map[string]any{"type": "integer", "default": 40},
				"min_score":  map[string]any{"type": "number", "default": 0.25},
				"use_rerank": map[string]any{"type": "boolean", "default": true},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Query     string   `json:"query"`
				Symbols   []string `json:"symbols"`
				Diff      string   `json:"diff"`
				Commit    string   `json:"commit"`
				Repo      string   `json:"repo"`
				MaxDepth  *int     `json:"max_depth"`
				TopK      *int     `json:"top_k"`
				MinScore  *float64 `json:"min_score"`
				UseRerank *bool    `json:"use_rerank"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			opts := impact.DefaultOptions()
			if p.MaxDepth != nil {
				opts.MaxDepth = *p.MaxDepth
			}
			if p.TopK != nil {
				opts.TopK = *p.TopK
			}
			if p.MinScore != nil {
				opts.MinScore = *p.MinScore
			}
			if p.UseRerank != nil {
				opts.UseRerank = *p.UseRerank
			}
			cfg := cfgFn()
			g, err := openGraph(cfg)
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()
			return impact.ImpactOf(ctx, cfg, g, impact.ImpactInput{
				Query:   p.Query,
				Symbols: p.Symbols,
				Diff:    p.Diff,
				Commit:  p.Commit,
				Repo:    p.Repo,
				Options: opts,
			})
		},
	})

	srv.AddTool(Tool{
		Name:        "cochange",
		Description: "Files that historically changed together with this file (git history since the scope's 'since' date).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
				"repo": map[string]any{"type": "string", "default": "fineract"},
				"top":  map[string]any{"type": "integer", "default": 15},
			},
			"required": []string{"path"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Path string `json:"path"`
				Repo string `json:"repo"`
				Top  int    `json:"top"`
			}
			p.Repo, p.Top = "fineract", 15
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			rows, err := g.Query("SELECT b, n FROM cochange WHERE repo=? AND a=? ORDER BY n DESC LIMIT ?", p.Repo, p.Path, p.Top)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			cochanged := make([]map[string]any, 0)
			for rows.Next() {
				var b string
				var n int
				if rows.Scan(&b, &n) == nil {
					cochanged = append(cochanged, map[string]any{"path": b, "n": n})
				}
			}
			var total int
			_ = g.QueryRow("SELECT commits FROM file_stats WHERE repo=? AND path=?", p.Repo, p.Path).Scan(&total)
			return map[string]any{"path": p.Path, "commits": total, "cochanged": cochanged}, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "related_tests",
		Description: "Test files that reference the class of this symbol.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"symbol": map[string]any{"type": "string"}},
			"required":   []string{"symbol"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Symbol string `json:"symbol"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			g, err := openGraph(cfgFn())
			if err != nil {
				return nil, err
			}
			defer func() { _ = g.Close() }()

			row, _, err := resolveSymbol(g, p.Symbol)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return map[string]any{"error": "symbol not found: " + p.Symbol}, nil
			}
			cls := row.Name
			if !impact.ClassKinds[row.Kind] {
				sh := strings.ReplaceAll(impact.Short(*row), ".", "#")
				cls, _, _ = strings.Cut(sh, "#")
			}
			rows, err := g.Query("SELECT repo, path FROM tests WHERE symbol=? LIMIT 50", cls)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			tests := make([]map[string]any, 0)
			for rows.Next() {
				var repo, path string
				if rows.Scan(&repo, &path) == nil {
					tests = append(tests, map[string]any{"repo": repo, "path": path})
				}
			}
			return map[string]any{"class": cls, "tests": tests}, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "git_log",
		Description: "Recent commits touching a file (read-only).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
				"repo": map[string]any{"type": "string", "default": "fineract"},
				"n":    map[string]any{"type": "integer", "default": 10},
			},
			"required": []string{"path"},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Path string `json:"path"`
				Repo string `json:"repo"`
				N    int    `json:"n"`
			}
			p.Repo, p.N = "fineract", 10
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			scope, err := config.LoadScope(cfgFn())
			if err != nil {
				return map[string]any{"error": err.Error()}, nil
			}
			rs := scope.Repo(p.Repo)
			if rs == nil {
				return map[string]any{"error": "unknown repo " + p.Repo}, nil
			}
			commits, err := gitinfo.Log(rs.Root(), p.Path, min(max(p.N, 1), 50))
			if err != nil {
				return map[string]any{"error": err.Error()}, nil
			}
			return map[string]any{"path": p.Path, "commits": commits}, nil
		},
	})

	resolveOntoDB := func(cfg config.Settings, db string) string {
		if db != "" {
			return db
		}
		if g, err := openGraph(cfg); err == nil {
			defer func() { _ = g.Close() }()
			if meta, err := g.Meta(); err == nil {
				if buildMap, ok := meta["build"].(map[string]any); ok {
					if od, ok := buildMap["ontology_db"].(string); ok && od != "" {
						return od
					}
				}
			}
		}
		return "fineract_kr"
	}

	srv.AddTool(Tool{
		Name:        "ontology_table",
		Description: "Business meaning of a DB table from auto-ontology (description, business terms).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"table":    map[string]any{"type": "string"},
				"database": map[string]any{"type": "string"},
			},
			"required": []string{"table"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Table    string `json:"table"`
				Database string `json:"database"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			cfg := cfgFn()
			db := resolveOntoDB(cfg, p.Database)
			res, err := ontology.NewClient(cfg).Table(ctx, p.Table, db)
			if err != nil {
				return map[string]any{"error": truncateStr(err.Error(), 300)}, nil
			}
			return res, nil
		},
	})

	srv.AddTool(Tool{
		Name:        "ontology_find_tables",
		Description: "Find DB tables whose name or ontology description contains the text.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":     map[string]any{"type": "string"},
				"database": map[string]any{"type": "string"},
			},
			"required": []string{"text"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Text     string `json:"text"`
				Database string `json:"database"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			cfg := cfgFn()
			db := resolveOntoDB(cfg, p.Database)
			tables, err := ontology.NewClient(cfg).TablesLike(ctx, p.Text, db, 20)
			if err != nil {
				return map[string]any{"error": truncateStr(err.Error(), 300)}, nil
			}
			return map[string]any{"database": db, "tables": tables}, nil
		},
	})

	return srv
}
