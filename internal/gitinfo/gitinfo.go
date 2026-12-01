package gitinfo

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/wooring12/code-impact/internal/graph"
)

// Git runs a read-only git subcommand inside root and returns stdout.
func Git(root string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", root}, args...)
	cmd := exec.Command("git", fullArgs...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// CochangeReport summarizes historical co-change computation.
type CochangeReport struct {
	Commits             int `json:"commits"`
	Pairs               int `json:"pairs"`
	SkippedLargeCommits int `json:"skipped_large_commits"`
}

// BuildCochange populates file_stats and cochange tables from non-merge git history.
func BuildCochange(g *graph.Graph, repo, root, since string, scopeFiles map[string]struct{}, maxFiles, minPairs int) (CochangeReport, error) {
	if maxFiles <= 0 {
		maxFiles = 40
	}
	if minPairs <= 0 {
		minPairs = 2
	}
	out, err := Git(root, "log", "--since="+since, "--no-merges", "--name-only", "--format=@@%H")
	if err != nil {
		return CochangeReport{}, err
	}

	var commits [][]string
	blocks := strings.Split(out, "@@")
	for _, block := range blocks[1:] {
		lines := strings.Split(block, "\n")
		if len(lines) <= 1 {
			continue
		}
		var files []string
		for _, f := range lines[1:] {
			f = strings.TrimSpace(f)
			if _, ok := scopeFiles[f]; ok {
				files = append(files, f)
			}
		}
		if len(files) > 0 {
			commits = append(commits, files)
		}
	}

	fileCount := make(map[string]int)
	type pair struct{ a, b string }
	pairCount := make(map[pair]int)
	skipped := 0

	for _, files := range commits {
		uniqMap := make(map[string]struct{}, len(files))
		for _, f := range files {
			uniqMap[f] = struct{}{}
		}
		uniq := make([]string, 0, len(uniqMap))
		for f := range uniqMap {
			fileCount[f]++
			uniq = append(uniq, f)
		}
		if len(files) > maxFiles {
			skipped++
			continue
		}
		sort.Strings(uniq)
		for i := 0; i < len(uniq); i++ {
			for j := i + 1; j < len(uniq); j++ {
				pairCount[pair{uniq[i], uniq[j]}]++
			}
		}
	}

	if err := g.Begin(); err != nil {
		return CochangeReport{}, err
	}
	for f, n := range fileCount {
		if err := g.ExecRaw("INSERT OR REPLACE INTO file_stats(repo,path,commits) VALUES(?,?,?)", repo, f, n); err != nil {
			return CochangeReport{}, err
		}
	}
	pairs := 0
	for p, n := range pairCount {
		if n < minPairs {
			continue
		}
		pairs++
		if err := g.ExecRaw("INSERT OR REPLACE INTO cochange(repo,a,b,n) VALUES(?,?,?,?)", repo, p.a, p.b, n); err != nil {
			return CochangeReport{}, err
		}
		if err := g.ExecRaw("INSERT OR REPLACE INTO cochange(repo,a,b,n) VALUES(?,?,?,?)", repo, p.b, p.a, n); err != nil {
			return CochangeReport{}, err
		}
	}
	return CochangeReport{
		Commits:             len(commits),
		Pairs:               pairs,
		SkippedLargeCommits: skipped,
	}, nil
}

// CommitDiff returns the zero-context unified diff for a commit SHA.
func CommitDiff(root, sha string) (string, error) {
	return Git(root, "show", "--format=", "--unified=0", "--no-color", sha)
}

// LogEntry holds a single formatted git log row.
type LogEntry struct {
	SHA     string `json:"sha"`
	Date    string `json:"date"`
	Author  string `json:"author"`
	Subject string `json:"subject"`
}

// Log returns recent commits touching a file path.
func Log(root, path string, n int) ([]LogEntry, error) {
	if n <= 0 {
		n = 10
	}
	out, err := Git(root, "log", fmt.Sprintf("-n%d", n), "--format=%h%x09%cs%x09%an%x09%s", "--", path)
	if err != nil {
		return nil, err
	}
	var entries []LogEntry
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 4 {
			continue
		}
		entries = append(entries, LogEntry{
			SHA:     parts[0],
			Date:    parts[1],
			Author:  parts[2],
			Subject: parts[3],
		})
	}
	if entries == nil {
		entries = []LogEntry{}
	}
	return entries, nil
}
