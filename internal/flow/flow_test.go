package flow_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/wooring12/code-impact/internal/flow"
)

func TestParseTargetFilesAndNormalizeRollout(t *testing.T) {
	ans := `계획 설명
수정 대상 파일:
- web-app:src/app/savings/close.component.ts (수정)
- fineract:fineract-provider/src/main/resources/db/changelog/tenant/parts/0001.xml (신규)`
	targets := flow.ParseTargetFiles(ans)
	if len(targets) != 2 {
		t.Fatalf("expected 2 targets, got %+v", targets)
	}
	if targets[0].Repo != "web-app" || targets[0].Kind != "수정" || targets[1].Repo != "fineract" || targets[1].Kind != "신규" {
		t.Fatalf("unexpected targets: %+v", targets)
	}

	ev := flow.Normalize(map[string]any{
		"timestamp": "2026-12-01T00:00:00Z",
		"ordinal":   1,
		"type":      "event_msg",
		"payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{
				"type":      "CommandExecution",
				"command":   []any{"bash", "-lc", "cat /workspace/fineract/Foo.java"},
				"exit_code": 0,
				"status":    "completed",
			},
		},
	})
	if ev == nil || ev["kind"] != "shell" {
		t.Fatalf("expected normalized shell event, got %+v", ev)
	}
}

func TestFlowHTTPHealthOverviewAndFailClosedAdmin(t *testing.T) {
	tmp := t.TempDir()
	cfg := flow.LoadSettings()
	cfg.DataDir = tmp
	cfg.DBPath = filepath.Join(tmp, "flow.db")
	cfg.Artifacts = filepath.Join(tmp, "artifacts")
	cfg.Workspace = tmp
	cfg.AdminUsers = map[string]bool{} // fail-closed empty admin list

	store, err := flow.NewStore(cfg.DBPath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer func() { _ = store.Close() }()

	srv := flow.NewServer(cfg, store)
	handler := srv.Handler()

	// /healthz
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d", rec.Code)
	}

	// /api/overview
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ov map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &ov)
	if ov["admin"] != false {
		t.Fatalf("expected admin=false when ADMIN_USERS unset, got %+v", ov["admin"])
	}

	// Mutating endpoint must reject 403 when ADMIN_USERS is empty
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/reset", nil)
	req.Header.Set("X-Forwarded-Preferred-Username", "someone")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 fail-closed admin check, got %d", rec.Code)
	}
}
