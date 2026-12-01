package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Settings holds runtime configuration loaded from CI_* environment variables.
type Settings struct {
	DataDir     string
	DBPath      string
	SrcRoot     string
	ScopeFile   string
	ESURL       string
	OSURL       string
	IndexName   string
	EmbedURL    string
	EmbedModel  string
	EmbedDim    int
	RerankURL   string
	RerankModel string
	OntologyURL string
}

func envOr(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

// Load reads environment variables into Settings.
func Load() Settings {
	dataDir := envOr("CI_DATA_DIR", "/data")
	dim := 1024
	if raw := strings.TrimSpace(os.Getenv("CI_EMBED_DIM")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			dim = parsed
		}
	}
	return Settings{
		DataDir:     dataDir,
		DBPath:      filepath.Join(dataDir, "graph.db"),
		SrcRoot:     envOr("CI_SRC_ROOT", "/src"),
		ScopeFile:   envOr("CI_SCOPE", "/etc/codeimpact/scope.yaml"),
		ESURL:       strings.TrimRight(envOr("CI_ES_URL", "http://elasticsearch:9200"), "/"),
		OSURL:       strings.TrimRight(envOr("CI_OS_URL", "http://opensearch:9200"), "/"),
		IndexName:   envOr("CI_INDEX", "code_symbols"),
		EmbedURL:    strings.TrimRight(envOr("CI_EMBED_URL", "http://ao-embed:8000/v1"), "/"),
		EmbedModel:  envOr("CI_EMBED_MODEL", "Qwen3-Embedding-0.6B"),
		EmbedDim:    dim,
		RerankURL:   strings.TrimRight(envOr("CI_RERANK_URL", "http://ao-rerank:8000"), "/"),
		RerankModel: envOr("CI_RERANK_MODEL", "bge-reranker-v2-m3"),
		OntologyURL: strings.TrimRight(envOr("CI_ONTOLOGY_URL", "http://ao-backend:3001"), "/"),
	}
}

// RepoScope configures source inclusion/exclusion/test patterns for one repository.
type RepoScope struct {
	Name    string
	Lang    string   `yaml:"lang"`
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	Tests   []string `yaml:"tests"`
	Since   string   `yaml:"since"`
	SrcRoot string   `yaml:"-"`
}

// Root returns the filesystem path of the repository under SrcRoot.
func (r RepoScope) Root() string {
	return filepath.Join(r.SrcRoot, r.Name)
}

// Ext returns the source file extension handled by this repository's language.
func (r RepoScope) Ext() string {
	if r.Lang == "java" {
		return ".java"
	}
	return ".ts"
}

// TrackedFiles lists git-tracked files matching this repo's source extension.
func (r RepoScope) TrackedFiles() ([]string, error) {
	cmd := exec.Command("git", "-C", r.Root(), "ls-files")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files (%s): %w", r.Root(), err)
	}
	ext := r.Ext()
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && strings.HasSuffix(line, ext) {
			files = append(files, line)
		}
	}
	return files, nil
}

// IsTest reports whether rel matches configured test patterns or standard test paths.
func (r RepoScope) IsTest(rel string) bool {
	return matchAny(rel, r.Tests) || strings.HasSuffix(rel, ".spec.ts") || strings.Contains(rel, "/src/test/")
}

// SourceFiles returns tracked non-test source files matching include and not exclude.
func (r RepoScope) SourceFiles() ([]string, error) {
	tracked, err := r.TrackedFiles()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range tracked {
		if matchAny(f, r.Include) && !matchAny(f, r.Exclude) && !r.IsTest(f) {
			out = append(out, f)
		}
	}
	return out, nil
}

// TestFiles returns tracked files matching configured test patterns.
func (r RepoScope) TestFiles() ([]string, error) {
	tracked, err := r.TrackedFiles()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range tracked {
		if matchAny(f, r.Tests) {
			out = append(out, f)
		}
	}
	return out, nil
}

// Scope holds repository scopes and ontology database metadata parsed from scope.yaml.
type Scope struct {
	Repos      []RepoScope
	OntologyDB string
}

// Repo looks up a RepoScope by repository name.
func (s Scope) Repo(name string) *RepoScope {
	for i := range s.Repos {
		if s.Repos[i].Name == name {
			return &s.Repos[i]
		}
	}
	return nil
}

type rawRepoScope struct {
	Lang    string   `yaml:"lang"`
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	Tests   []string `yaml:"tests"`
	Since   string   `yaml:"since"`
}

type rawScopeFile struct {
	Repos    yaml.Node `yaml:"repos"`
	Ontology struct {
		Database string `yaml:"database"`
	} `yaml:"ontology"`
}

// LoadScope reads and parses scope.yaml using Settings.
func LoadScope(s Settings) (Scope, error) {
	path := s.ScopeFile
	data, err := os.ReadFile(path)
	if err != nil {
		return Scope{}, err
	}
	var raw rawScopeFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Scope{}, err
	}
	ontoDB := raw.Ontology.Database
	if ontoDB == "" {
		ontoDB = "fineract_kr"
	}
	var repos []RepoScope
	if raw.Repos.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(raw.Repos.Content); i += 2 {
			name := raw.Repos.Content[i].Value
			var cfg rawRepoScope
			if err := raw.Repos.Content[i+1].Decode(&cfg); err != nil {
				return Scope{}, err
			}
			since := cfg.Since
			if since == "" {
				since = "2025-01-01"
			}
			repos = append(repos, RepoScope{
				Name:    name,
				Lang:    cfg.Lang,
				Include: cfg.Include,
				Exclude: cfg.Exclude,
				Tests:   cfg.Tests,
				Since:   since,
				SrcRoot: s.SrcRoot,
			})
		}
	}
	return Scope{Repos: repos, OntologyDB: ontoDB}, nil
}

func matchAny(rel string, patterns []string) bool {
	for _, pat := range patterns {
		if FnMatch(rel, pat) {
			return true
		}
	}
	return false
}

// FnMatch replicates Python fnmatch.fnmatch semantics where '*' matches '/' as well.
func FnMatch(name, pattern string) bool {
	return fnmatchRunes([]rune(name), []rune(pattern))
}

func fnmatchRunes(s, p []rune) bool {
	for len(p) > 0 {
		switch p[0] {
		case '*':
			for len(p) > 0 && p[0] == '*' {
				p = p[1:]
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if fnmatchRunes(s[i:], p) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			s, p = s[1:], p[1:]
		case '[':
			if len(s) == 0 {
				return false
			}
			matched, nextPat, ok := matchCharClass(s[0], p[1:])
			if !ok {
				if s[0] != '[' {
					return false
				}
				s, p = s[1:], p[1:]
				continue
			}
			if !matched {
				return false
			}
			s, p = s[1:], nextPat
		default:
			if len(s) == 0 || s[0] != p[0] {
				return false
			}
			s, p = s[1:], p[1:]
		}
	}
	return len(s) == 0
}

func matchCharClass(ch rune, pat []rune) (bool, []rune, bool) {
	if len(pat) == 0 {
		return false, nil, false
	}
	negate := false
	idx := 0
	if pat[0] == '!' || pat[0] == '^' {
		negate = true
		idx++
	}
	if idx < len(pat) && pat[idx] == ']' {
		idx++
	}
	end := -1
	for i := idx; i < len(pat); i++ {
		if pat[i] == ']' {
			end = i
			break
		}
	}
	if end < 0 {
		return false, nil, false
	}
	body := pat[:end]
	if negate {
		body = body[1:]
	}
	matched := false
	for i := 0; i < len(body); i++ {
		if i+2 < len(body) && body[i+1] == '-' {
			lo, hi := body[i], body[i+2]
			if lo <= ch && ch <= hi {
				matched = true
			}
			i += 2
		} else if body[i] == ch {
			matched = true
		}
	}
	if negate {
		matched = !matched
	}
	return matched, pat[end+1:], true
}

var _ = utf8.RuneCountInString
