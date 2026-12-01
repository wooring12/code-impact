package config_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wooring12/code-impact/internal/config"
)

func TestFnMatchAndLoadScope(t *testing.T) {
	if !config.FnMatch("fineract-savings/src/main/java/A.java", "fineract-savings/src/main/java/*") {
		t.Fatalf("expected fnmatch '*' to match across '/'")
	}
	if config.FnMatch("fineract-savings/src/test/java/ATest.java", "fineract-savings/src/main/java/*") {
		t.Fatalf("unexpected match for test path")
	}

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "fineract")
	_ = os.MkdirAll(filepath.Join(repoDir, "fineract-savings/src/main/java"), 0o755)
	_ = os.MkdirAll(filepath.Join(repoDir, "fineract-savings/src/test/java"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "fineract-savings/src/main/java/A.java"), []byte("class A {}"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "fineract-savings/src/test/java/ATest.java"), []byte("class ATest {}"), 0o644)

	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Tester"},
		{"add", "."},
		{"commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}

	scopePath := filepath.Join(tmp, "scope.yaml")
	_ = os.WriteFile(scopePath, []byte(`repos:
  fineract:
    lang: java
    since: "2020-01-01"
    include:
      - "fineract-savings/src/main/java/*"
    tests:
      - "fineract-savings/src/test/java/*"
ontology:
  database: custom_db
`), 0o644)

	cfg := config.Load()
	cfg.SrcRoot = tmp
	cfg.ScopeFile = scopePath
	scope, err := config.LoadScope(cfg)
	if err != nil {
		t.Fatalf("load scope: %v", err)
	}
	if scope.OntologyDB != "custom_db" {
		t.Fatalf("ontology_db=%q, want custom_db", scope.OntologyDB)
	}
	rs := scope.Repo("fineract")
	if rs == nil {
		t.Fatalf("fineract repo missing")
	}
	srcFiles, err := rs.SourceFiles()
	if err != nil || len(srcFiles) != 1 || srcFiles[0] != "fineract-savings/src/main/java/A.java" {
		t.Fatalf("unexpected source files: %v err=%v", srcFiles, err)
	}
	testFiles, err := rs.TestFiles()
	if err != nil || len(testFiles) != 1 || testFiles[0] != "fineract-savings/src/test/java/ATest.java" {
		t.Fatalf("unexpected test files: %v err=%v", testFiles, err)
	}
}
