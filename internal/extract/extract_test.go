package extract_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wooring12/code-impact/internal/extract"
	"github.com/wooring12/code-impact/internal/graph"
)

func TestJavaAndTypeScriptExtractorsAndHTTPLink(t *testing.T) {
	tmp := t.TempDir()
	javaRoot := filepath.Join(tmp, "fineract")
	tsRoot := filepath.Join(tmp, "web-app")
	_ = os.MkdirAll(filepath.Join(javaRoot, "src/main/java/com/demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(tsRoot, "src/app/savings"), 0o755)

	_ = os.WriteFile(filepath.Join(javaRoot, "src/main/java/com/demo/SavingsEntity.java"), []byte(`package com.demo;
@Entity
@Table(name = "m_savings_account")
public class SavingsEntity {}
`), 0o644)

	_ = os.WriteFile(filepath.Join(javaRoot, "src/main/java/com/demo/SavingsRepo.java"), []byte(`package com.demo;
public interface SavingsRepo extends JpaRepository<SavingsEntity, Long> {}
`), 0o644)

	_ = os.WriteFile(filepath.Join(javaRoot, "src/main/java/com/demo/CommandWrapperBuilder.java"), []byte(`package com.demo;
public class CommandWrapperBuilder {
    public CommandWrapperBuilder closeSavings(Long id) {
        this.entityName = "SAVINGSACCOUNT";
        this.actionName = "CLOSE";
        return this;
    }
}
`), 0o644)

	_ = os.WriteFile(filepath.Join(javaRoot, "src/main/java/com/demo/CloseHandler.java"), []byte(`package com.demo;
@CommandType(entity = "SAVINGSACCOUNT", action = "CLOSE")
public class CloseHandler {
    private SavingsRepo repo;
    public void processCommand() {
        repo.save(new SavingsEntity());
    }
}
`), 0o644)

	_ = os.WriteFile(filepath.Join(javaRoot, "src/main/java/com/demo/SavingsApiResource.java"), []byte(`package com.demo;
@Path("/v1/savingsaccounts")
public class SavingsApiResource {
    /** Close a savings account. */
    @POST
    @Path("{accountId}")
    public void handleClose(Long accountId) {
        new CommandWrapperBuilder().closeSavings(accountId);
    }
}
`), 0o644)

	_ = os.WriteFile(filepath.Join(tsRoot, "src/app/savings/savings.service.ts"), []byte(`
@Injectable()
export class SavingsService {
    constructor(private http: HttpClient) {}
    closeAccount(id: number) {
        return this.http.post(`+"`/savingsaccounts/${id}`"+`, {});
    }
}
`), 0o644)

	_ = os.WriteFile(filepath.Join(tsRoot, "src/app/savings/close.component.html"), []byte(`<div><app-child-box></app-child-box></div>`), 0o644)
	_ = os.WriteFile(filepath.Join(tsRoot, "src/app/savings/child.component.ts"), []byte(`
@Component({ selector: 'app-child-box', templateUrl: './child.component.html' })
export class ChildComponent {}
`), 0o644)
	_ = os.WriteFile(filepath.Join(tsRoot, "src/app/savings/close.component.ts"), []byte(`
@Component({ selector: 'app-close', templateUrl: './close.component.html' })
export class CloseComponent {
    private svc = inject(SavingsService);
    submit(id: number) {
        this.svc.closeAccount(id);
    }
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(tsRoot, "src/app/savings/savings-routing.module.ts"), []byte(`
const routes = [
  { path: 'savings', children: [{ path: 'close', component: CloseComponent }] }
];
`), 0o644)

	g, err := graph.Open(":memory:", false)
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	defer func() { _ = g.Close() }()

	jex := extract.NewJavaExtractor("fineract", javaRoot, []string{
		"src/main/java/com/demo/SavingsEntity.java",
		"src/main/java/com/demo/SavingsRepo.java",
		"src/main/java/com/demo/CommandWrapperBuilder.java",
		"src/main/java/com/demo/CloseHandler.java",
		"src/main/java/com/demo/SavingsApiResource.java",
	})
	jres, err := jex.Run(g)
	if err != nil {
		t.Fatalf("java extractor: %v", err)
	}
	tex := extract.NewTsExtractor("web-app", tsRoot, []string{
		"src/app/savings/savings.service.ts",
		"src/app/savings/child.component.ts",
		"src/app/savings/close.component.ts",
		"src/app/savings/savings-routing.module.ts",
	})
	tres, err := tex.Run(g)
	if err != nil {
		t.Fatalf("ts extractor: %v", err)
	}
	httpStats, err := extract.LinkHTTP(g, tres.HTTPCalls, jres.Endpoints)
	if err != nil {
		t.Fatalf("link_http: %v", err)
	}
	_ = g.Commit()

	if httpStats["http_linked"] != 1 {
		t.Fatalf("expected 1 linked HTTP call, got %+v", httpStats)
	}
	if jres.Stats["dispatches"] < 1 || jres.Stats["endpoints"] != 1 || jres.Stats["tables"] != 1 {
		t.Fatalf("unexpected java stats: %+v", jres.Stats)
	}
	if tres.Stats["routes"] != 1 || tres.Stats["renders"] != 1 {
		t.Fatalf("unexpected ts stats: %+v", tres.Stats)
	}

	var edges []string
	rows, _ := g.Query("SELECT DISTINCT kind FROM edges ORDER BY kind")
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		edges = append(edges, k)
	}
	_ = rows.Close()
	wantEdges := map[string]bool{"dispatches": false, "exposes": false, "http_calls": false, "maps_table": false, "renders": false, "routes_to": false, "writes_table": false}
	for _, k := range edges {
		if _, ok := wantEdges[k]; ok {
			wantEdges[k] = true
		}
	}
	for k, seen := range wantEdges {
		if !seen {
			t.Fatalf("expected edge kind %q in %v", k, edges)
		}
	}
}
