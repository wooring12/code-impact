package impact_test

import (
	"context"
	"testing"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/impact"
)

const sampleDiff = `diff --git a/src/A.java b/src/A.java
--- a/src/A.java
+++ b/src/A.java
@@ -12,2 +12,5 @@ class A {
-    old1
-    old2
+    n1
+    n2
+    n3
+    n4
+    n5
@@ -40,0 +44,3 @@ class A {
+    added only
+    x
+    y
diff --git a/src/New.java b/src/New.java
new file mode 100644
--- /dev/null
+++ b/src/New.java
@@ -0,0 +1,3 @@
+class New {
+}
+
`

func TestOldSideRanges(t *testing.T) {
	files := impact.ParseDiffOld(sampleDiff)
	gotA := files["src/A.java"]
	wantA := []impact.LineRange{{12, 13}, {40, 41}}
	if len(gotA) != len(wantA) || gotA[0] != wantA[0] || gotA[1] != wantA[1] {
		t.Fatalf("got %+v, want %+v", gotA, wantA)
	}
	gotNew, exists := files["src/New.java"]
	if !exists || len(gotNew) != 0 {
		t.Fatalf("expected empty slice for new file, exists=%v got=%+v", exists, gotNew)
	}
}

func TestChangedSymbolsUseOldLines(t *testing.T) {
	g, err := graph.Open(":memory:", false)
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	defer func() { _ = g.Close() }()

	cid, _ := g.AddNode("class", "A", "p.A", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 1, EndLine: 60})
	_, _ = g.AddNode("method", "first", "p.A#first()", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 10, EndLine: 14, ParentID: cid})
	_, _ = g.AddNode("method", "second", "p.A#second()", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 38, EndLine: 42, ParentID: cid})
	_, _ = g.AddNode("method", "third", "p.A#third()", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 44, EndLine: 50, ParentID: cid})
	_ = g.Commit()

	ranges := impact.ParseDiffOld(sampleDiff)["src/A.java"]
	syms, err := impact.ChangedSymbols(g, "r", "src/A.java", ranges)
	if err != nil {
		t.Fatalf("changed symbols: %v", err)
	}
	if len(syms) != 2 || syms[0].Name != "first" || syms[1].Name != "second" {
		t.Fatalf("unexpected changed symbols: %+v", syms)
	}
}

func TestGapFallsBackToClass(t *testing.T) {
	g, err := graph.Open(":memory:", false)
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	defer func() { _ = g.Close() }()

	cid, _ := g.AddNode("class", "A", "p.A", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 1, EndLine: 60})
	_, _ = g.AddNode("method", "m", "p.A#m()", graph.NodeInput{Repo: "r", Path: "src/A.java", StartLine: 50, EndLine: 55, ParentID: cid})
	_ = g.Commit()

	syms, err := impact.ChangedSymbols(g, "r", "src/A.java", []impact.LineRange{{20, 21}})
	if err != nil {
		t.Fatalf("changed symbols: %v", err)
	}
	if len(syms) != 1 || syms[0].Name != "A" {
		t.Fatalf("expected fallback to class A, got %+v", syms)
	}
}

func TestImpactPropagationAndOverrideSiblingGuard(t *testing.T) {
	g, err := graph.Open(":memory:", false)
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	defer func() { _ = g.Close() }()

	svcImpl, _ := g.AddNode("method", "approve", "com.ex.SvcImpl#approve()", graph.NodeInput{Repo: "fineract", Path: "SvcImpl.java", StartLine: 10, EndLine: 20})
	iface, _ := g.AddNode("method", "approve", "com.ex.Svc#approve()", graph.NodeInput{Repo: "fineract", Path: "Svc.java", StartLine: 5, EndLine: 5})
	sibling, _ := g.AddNode("method", "approve", "com.ex.OtherSvc#approve()", graph.NodeInput{Repo: "fineract", Path: "OtherSvc.java", StartLine: 10, EndLine: 20})
	ctrl, _ := g.AddNode("method", "postApprove", "com.ex.Api#postApprove()", graph.NodeInput{Repo: "fineract", Path: "Api.java", StartLine: 15, EndLine: 25})
	ep, _ := g.AddNode("endpoint", "POST /v1/savings/{}", "endpoint:POST /v1/savings/{}", graph.NodeInput{Repo: "fineract", Path: "Api.java", StartLine: 15})

	_ = g.AddEdge(svcImpl, iface, "overrides", "")
	_ = g.AddEdge(sibling, iface, "overrides", "")
	_ = g.AddEdge(ctrl, iface, "calls", "18")
	_ = g.AddEdge(ctrl, ep, "exposes", "")
	_ = g.Commit()

	opts := impact.DefaultOptions()
	opts.UseRerank = false
	opts.WithOntology = false
	res, err := impact.ImpactOf(context.Background(), config.Load(), g, impact.ImpactInput{
		Symbols: []string{"com.ex.SvcImpl#approve()"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("impact_of error: %v", err)
	}
	impacted := res["impacted"].([]map[string]any)
	seen := map[string]bool{}
	for _, it := range impacted {
		seen[it["qname"].(string)] = true
	}
	if !seen["com.ex.Svc#approve()"] || !seen["com.ex.Api#postApprove()"] || !seen["endpoint:POST /v1/savings/{}"] {
		t.Fatalf("expected interface, controller, and endpoint in impacted: %+v", impacted)
	}
	if seen["com.ex.OtherSvc#approve()"] {
		t.Fatalf("sibling implementation should be pruned when ascending via overrides: %+v", impacted)
	}
}
