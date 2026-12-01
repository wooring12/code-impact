package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/extract"
	"github.com/wooring12/code-impact/internal/gitinfo"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/search"
)

var testWordRE = regexp.MustCompile(`\b[A-Z][A-Za-z0-9]+\b`)

// Build runs full source extraction, graph creation, co-change analysis, test linking, and optional search indexing.
func Build(ctx context.Context, cfg config.Settings, skipSearch bool, log func(string)) (map[string]any, error) {
	scope, err := config.LoadScope(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	tmp := cfg.DBPath + ".tmp"
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(tmp + suffix)
	}
	g, err := graph.Open(tmp, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if g != nil {
			_ = g.Close()
		}
	}()

	report := map[string]any{
		"started_at": time.Now().Format("2006-01-02T15:04:05"),
		"repos":      map[string]any{},
	}
	reposReport := report["repos"].(map[string]any)
	var endpoints []extract.Endpoint
	var httpCalls []extract.HTTPCall

	for _, rs := range scope.Repos {
		files, err := rs.SourceFiles()
		if err != nil {
			return nil, err
		}
		if log != nil {
			log(fmt.Sprintf("[index] %s: 대상 파일 %d개 (%s)", rs.Name, len(files), rs.Lang))
		}
		var ex extract.Extractor
		if rs.Lang == "java" {
			ex = extract.NewJavaExtractor(rs.Name, rs.Root(), files)
		} else {
			ex = extract.NewTsExtractor(rs.Name, rs.Root(), files)
		}
		res, err := ex.Run(g)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, res.Endpoints...)
		httpCalls = append(httpCalls, res.HTTPCalls...)
		if err := g.Commit(); err != nil {
			return nil, err
		}

		scopeSet := make(map[string]struct{}, len(files))
		for _, f := range files {
			scopeSet[f] = struct{}{}
		}
		cc, err := gitinfo.BuildCochange(g, rs.Name, rs.Root(), rs.Since, scopeSet, 40, 2)
		if err != nil {
			return nil, err
		}
		testsCount, err := LinkTests(g, rs, res.ClassNames)
		if err != nil {
			return nil, err
		}
		if err := g.Commit(); err != nil {
			return nil, err
		}
		head, _ := gitinfo.Git(rs.Root(), "rev-parse", "--short", "HEAD")
		repoInfo := map[string]any{
			"head":       strings.TrimSpace(head),
			"cochange":   cc,
			"test_links": testsCount,
		}
		for k, v := range res.Stats {
			repoInfo[k] = v
		}
		reposReport[rs.Name] = repoInfo
		if log != nil {
			log(fmt.Sprintf("[index] %s: %v cochange=%+v tests=%d", rs.Name, res.Stats, cc, testsCount))
		}
	}

	httpStats, err := extract.LinkHTTP(g, httpCalls, endpoints)
	if err != nil {
		return nil, err
	}
	if err := g.Commit(); err != nil {
		return nil, err
	}
	report["http"] = httpStats
	if log != nil {
		log(fmt.Sprintf("[index] UI HTTP 호출 -> API 연결: %v", httpStats))
	}

	var nodeCount int
	_ = g.QueryRow("SELECT count(*) FROM nodes").Scan(&nodeCount)
	report["nodes"] = nodeCount

	edgeCounts := make(map[string]int)
	edgeRows, err := g.Query("SELECT kind, count(*) FROM edges GROUP BY kind")
	if err == nil {
		for edgeRows.Next() {
			var k string
			var cnt int
			if edgeRows.Scan(&k, &cnt) == nil {
				edgeCounts[k] = cnt
			}
		}
		_ = edgeRows.Close()
	}
	report["edges"] = edgeCounts
	report["ontology_db"] = scope.OntologyDB

	if err := g.SetMeta("build", report); err != nil {
		return nil, err
	}
	if err := g.Commit(); err != nil {
		return nil, err
	}
	if !skipSearch {
		sres, err := search.BuildIndex(ctx, cfg, g, log)
		if err != nil {
			return nil, err
		}
		report["search"] = sres
		if err := g.SetMeta("build", report); err != nil {
			return nil, err
		}
		if err := g.Commit(); err != nil {
			return nil, err
		}
	}
	if err := g.Commit(); err != nil {
		return nil, err
	}
	_, _ = g.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	_ = g.Close()
	g = nil
	if err := os.Rename(tmp, cfg.DBPath); err != nil {
		return nil, err
	}
	report["finished_at"] = time.Now().Format("2006-01-02T15:04:05")
	return report, nil
}

// LinkTests scans test files for referenced class names and stores test coverage edges.
func LinkTests(g *graph.Graph, rs config.RepoScope, names map[string]struct{}) (int, error) {
	testFiles, err := rs.TestFiles()
	if err != nil {
		return 0, err
	}
	type row struct{ repo, path, sym string }
	seen := make(map[row]struct{})
	for _, rel := range testFiles {
		data, err := os.ReadFile(filepath.Join(rs.Root(), rel))
		if err != nil {
			continue
		}
		for _, w := range testWordRE.FindAllString(string(data), -1) {
			if _, ok := names[w]; ok {
				seen[row{rs.Name, rel, w}] = struct{}{}
			}
		}
	}
	rows := make([]row, 0, len(seen))
	for r := range seen {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].path != rows[j].path {
			return rows[i].path < rows[j].path
		}
		return rows[i].sym < rows[j].sym
	})
	if err := g.Begin(); err != nil {
		return 0, err
	}
	for _, r := range rows {
		if err := g.ExecRaw("INSERT OR IGNORE INTO tests(repo,path,symbol) VALUES(?,?,?)", r.repo, r.path, r.sym); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}
