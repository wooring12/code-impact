package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/impact"
	"github.com/wooring12/code-impact/internal/indexer"
	"github.com/wooring12/code-impact/internal/search"
)

type stringList []string

func (s *stringList) String() string { return fmt.Sprint([]string(*s)) }
func (s *stringList) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: codeimpact <index|stats|search|impact|eval> [flags]")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cfg := config.Load()
	ctx := context.Background()
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "index":
		fs := flag.NewFlagSet("index", flag.ExitOnError)
		skipSearch := fs.Bool("skip-search", false, "skip Elasticsearch/OpenSearch indexing")
		_ = fs.Parse(args)
		res, err := indexer.Build(ctx, cfg, *skipSearch, func(msg string) {
			fmt.Fprintln(os.Stderr, msg)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		printJSON(res)

	case "stats":
		g, err := graph.Open(cfg.DBPath, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = g.Close() }()
		meta, _ := g.Meta()
		rows, err := g.Query("SELECT kind, count(*) FROM nodes GROUP BY kind")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		byKind := make(map[string]int)
		for rows.Next() {
			var k string
			var cnt int
			if rows.Scan(&k, &cnt) == nil {
				byKind[k] = cnt
			}
		}
		_ = rows.Close()
		printJSON(map[string]any{"build": meta["build"], "nodes_by_kind": byKind})

	case "search":
		fs := flag.NewFlagSet("search", flag.ExitOnError)
		k := fs.Int("k", 10, "top k results")
		engine := fs.String("engine", "both", "both | es | os")
		_ = fs.Parse(args)
		if fs.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "usage: codeimpact search [-k 10] [--engine both] <query>")
			os.Exit(2)
		}
		query := fs.Arg(0)
		g, err := graph.Open(cfg.DBPath, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = g.Close() }()

		res, err := search.Hybrid(ctx, cfg, query, *k, nil, "", *engine, 60)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		ids := make([]int64, len(res.Hits))
		for i, h := range res.Hits {
			ids[i] = h.ID
		}
		rows, err := g.Nodes(ids)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		hits := make([]map[string]any, 0, len(res.Hits))
		for _, h := range res.Hits {
			r, ok := rows[h.ID]
			if !ok {
				continue
			}
			hits = append(hits, map[string]any{
				"symbol":  impact.Short(r),
				"kind":    r.Kind,
				"path":    r.Path,
				"rrf":     h.RRF,
				"sources": h.Sources,
			})
		}
		printJSON(map[string]any{"engines": res.Engines, "errors": res.Errors, "hits": hits})

	case "impact":
		fs := flag.NewFlagSet("impact", flag.ExitOnError)
		query := fs.String("query", "", "natural language query")
		var symbols stringList
		fs.Var(&symbols, "symbol", "symbol name (repeatable)")
		diffFile := fs.String("diff-file", "", "unified diff file path")
		commit := fs.String("commit", "", "commit SHA")
		repo := fs.String("repo", "", "repository name")
		topK := fs.Int("top-k", 30, "max returned items")
		maxDepth := fs.Int("max-depth", 10, "max graph traversal depth")
		noRerank := fs.Bool("no-rerank", false, "disable reranking")
		_ = fs.Parse(args)

		diffText := ""
		if *diffFile != "" {
			b, err := os.ReadFile(*diffFile)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			diffText = string(b)
		}
		g, err := graph.Open(cfg.DBPath, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = g.Close() }()

		opts := impact.DefaultOptions()
		opts.TopK = *topK
		opts.MaxDepth = *maxDepth
		opts.UseRerank = !*noRerank

		res, err := impact.ImpactOf(ctx, cfg, g, impact.ImpactInput{
			Query:   *query,
			Symbols: symbols,
			Diff:    diffText,
			Commit:  *commit,
			Repo:    *repo,
			Options: opts,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		printJSON(res)

	case "eval":
		fs := flag.NewFlagSet("eval", flag.ExitOnError)
		repo := fs.String("repo", "fineract", "repository name")
		n := fs.Int("n", 30, "commit count")
		since := fs.String("since", "2025-06-01", "git log --since date")
		_ = fs.Parse(args)

		g, err := graph.Open(cfg.DBPath, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer func() { _ = g.Close() }()
		res, err := impact.Evaluate(ctx, cfg, g, *repo, *n, *since, []int{10, 20}, func(msg string) {
			fmt.Fprintln(os.Stderr, msg)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		printJSON(res)

	default:
		usage()
	}
}
