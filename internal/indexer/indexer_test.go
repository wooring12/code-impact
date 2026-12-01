package indexer_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/impact"
	"github.com/wooring12/code-impact/internal/indexer"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, string(out))
	}
}

func TestIndexerEndToEndBuildAndImpact(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "src")
	dataDir := filepath.Join(tmp, "data")
	javaDir := filepath.Join(srcRoot, "fineract")
	tsDir := filepath.Join(srcRoot, "web-app")

	_ = os.MkdirAll(filepath.Join(javaDir, "src/main/java/com/demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(javaDir, "src/test/java/com/demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(tsDir, "src/app/savings"), 0o755)

	_ = os.WriteFile(filepath.Join(javaDir, "src/main/java/com/demo/AccountService.java"), []byte(`package com.demo;
public class AccountService {
    public void approve() {}
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(javaDir, "src/main/java/com/demo/AccountApi.java"), []byte(`package com.demo;
@Path("/v1/accounts")
public class AccountApi {
    private AccountService svc;
    @POST
    @Path("{id}")
    public void postApprove() {
        svc.approve();
    }
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(javaDir, "src/test/java/com/demo/AccountServiceTest.java"), []byte(`package com.demo;
public class AccountServiceTest {
    AccountService svc;
}
`), 0o644)

	_ = os.WriteFile(filepath.Join(tsDir, "src/app/savings/account.service.ts"), []byte(`
@Injectable()
export class AccountClient {
    constructor(private http: HttpClient) {}
    approve(id: number) {
        return this.http.post(`+"`/accounts/${id}`"+`, {});
    }
}
`), 0o644)

	for _, r := range []string{javaDir, tsDir} {
		runGit(t, r, "init", "-q")
		runGit(t, r, "config", "user.email", "test@example.com")
		runGit(t, r, "config", "user.name", "Tester")
		runGit(t, r, "add", ".")
		runGit(t, r, "commit", "-q", "-m", "initial commit")
	}

	scopePath := filepath.Join(tmp, "scope.yaml")
	_ = os.WriteFile(scopePath, []byte(`repos:
  fineract:
    lang: java
    since: "2020-01-01"
    include: ["src/main/java/*"]
    tests: ["src/test/java/*"]
  web-app:
    lang: ts
    since: "2020-01-01"
    include: ["src/app/*"]
    tests: ["*.spec.ts"]
ontology:
  database: demo_kr
`), 0o644)

	cfg := config.Load()
	cfg.SrcRoot = srcRoot
	cfg.DataDir = dataDir
	cfg.DBPath = filepath.Join(dataDir, "graph.db")
	cfg.ScopeFile = scopePath

	report, err := indexer.Build(context.Background(), cfg, true, func(string) {})
	if err != nil {
		t.Fatalf("indexer.Build: %v", err)
	}
	httpStats := report["http"].(map[string]int)
	if httpStats["http_linked"] != 1 {
		t.Fatalf("expected 1 linked HTTP call, got %+v", httpStats)
	}

	g, err := graph.Open(cfg.DBPath, true)
	if err != nil {
		t.Fatalf("open built graph: %v", err)
	}
	defer func() { _ = g.Close() }()

	opts := impact.DefaultOptions()
	opts.UseRerank = false
	opts.WithOntology = false
	imp, err := impact.ImpactOf(context.Background(), cfg, g, impact.ImpactInput{
		Symbols: []string{"AccountService#approve"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("impact_of: %v", err)
	}
	summary := imp["summary"].(map[string][]string)
	if len(summary["api_endpoints"]) != 1 {
		t.Fatalf("expected api_endpoints in summary, got %+v", summary)
	}
	if len(imp["tests"].([]map[string]any)) != 1 {
		t.Fatalf("expected 1 related test, got %+v", imp["tests"])
	}
}
