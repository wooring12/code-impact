package jobd_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wooring12/code-impact/internal/jobd"
)

func TestJobdAcceptAndPreviewHandlers(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	webDir := filepath.Join(ws, "web-app", "dist", "web-app", "browser")
	_ = os.MkdirAll(filepath.Join(webDir, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(webDir, "index.html"), []byte(`<html><head><base href="/"></head><body>App</body></html>`), 0o644)

	// Fake fineract backend
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fineract-provider/actuator/health":
			_, _ = w.Write([]byte(`{"status":"UP"}`))
		case "/fineract-provider/api/v1/savingsproducts/1":
			w.Header().Set("WWW-Authenticate", "Basic realm=\"Fineract\"")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"activeAccountCount":4}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer backend.Close()

	// Extract backend port
	var port int
	addrParts := strings.Split(backend.URL, ":")
	_ = json.Unmarshal([]byte(addrParts[len(addrParts)-1]), &port)

	cfg := jobd.LoadConfig()
	cfg.Workspace = ws
	cfg.Baseline = filepath.Join(tmp, "baseline")
	cfg.Artifacts = filepath.Join(tmp, "artifacts")
	cfg.AfterAPI = port
	cfg.BeforeAPI = port

	d := jobd.NewDaemon(cfg)
	apiH := d.APIHandler()
	pvH := d.PreviewHandler()

	// Test /status
	rec := httptest.NewRecorder()
	apiH.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"configured":true`) {
		t.Fatalf("unexpected /status: %d %s", rec.Code, rec.Body.String())
	}

	// Test disallowed job -> 409
	rec = httptest.NewRecorder()
	apiH.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(`{"job":"rm-rf"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for disallowed job, got %d", rec.Code)
	}

	// Test accept job
	jobPayload, _ := json.Marshal(map[string]any{
		"job": "accept",
		"args": map[string]any{
			"run":   1,
			"round": 1,
			"checks": []map[string]any{
				{"type": "api", "name": "product count", "path": "/savingsproducts/1", "json_has": "activeAccountCount", "json_equals": map[string]any{"activeAccountCount": 4}},
			},
		},
	})
	rec = httptest.NewRecorder()
	apiH.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs", bytes.NewReader(jobPayload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("start accept status=%d %s", rec.Code, rec.Body.String())
	}
	var startResp map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)

	// Poll job completion
	var finalJob map[string]any
	for i := 0; i < 30; i++ {
		jr := httptest.NewRecorder()
		apiH.ServeHTTP(jr, httptest.NewRequest(http.MethodGet, "/jobs/"+startResp["id"], nil))
		_ = json.Unmarshal(jr.Body.Bytes(), &finalJob)
		if finalJob["state"] == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	resMap := finalJob["result"].(map[string]any)
	if resMap["ok"] != true {
		t.Fatalf("expected accept job ok=true, got %+v", finalJob)
	}

	// Test preview index.html injection + traversal guard + backend proxy stripping WWW-Authenticate
	pvRec := httptest.NewRecorder()
	pvH.ServeHTTP(pvRec, httptest.NewRequest(http.MethodGet, "/after/index.html", nil))
	if pvRec.Code != http.StatusOK || !strings.Contains(pvRec.Body.String(), "mifosXCredentials") || !strings.Contains(pvRec.Body.String(), `<base href="./"/>`) {
		t.Fatalf("unexpected preview index.html: %d %s", pvRec.Code, pvRec.Body.String())
	}

	travRec := httptest.NewRecorder()
	pvH.ServeHTTP(travRec, httptest.NewRequest(http.MethodGet, "/after/../../etc/passwd", nil))
	if travRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on traversal, got %d", travRec.Code)
	}

	proxyRec := httptest.NewRecorder()
	pvH.ServeHTTP(proxyRec, httptest.NewRequest(http.MethodGet, "/after/fineract-provider/api/v1/savingsproducts/1", nil))
	if proxyRec.Code != http.StatusOK || proxyRec.Header().Get("WWW-Authenticate") != "" || !strings.Contains(proxyRec.Body.String(), `"activeAccountCount":4`) {
		t.Fatalf("unexpected proxy response: %d hdr=%v body=%s", proxyRec.Code, proxyRec.Header(), proxyRec.Body.String())
	}
}
