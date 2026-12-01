package flow

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed static/*
var staticAssets embed.FS

// Server bundles HTTP/SSE/WS endpoints and background rollout polling for AI-Coder flow.
type Server struct {
	cfg           Settings
	store         *Store
	engine        *Engine
	previewClient *http.Client
}

// NewServer creates a configured flow Server backed by SQLite Store and Engine.
func NewServer(cfg Settings, store *Store) *Server {
	engine := NewEngine(store, cfg)
	engine.Verifier = NewVerifier(engine, store, cfg)
	pvClient := &http.Client{
		Timeout: 130 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", cfg.PreviewSock)
			},
		},
	}
	return &Server{
		cfg:           cfg,
		store:         store,
		engine:        engine,
		previewClient: pvClient,
	}
}

func actorOf(h http.Header) string {
	if v := h.Get("X-Forwarded-Preferred-Username"); v != "" {
		return v
	}
	return h.Get("X-Forwarded-User")
}

func isAdmin(h http.Header, cfg Settings) bool {
	if cfg.AdminUsers["*"] {
		return true
	}
	for _, key := range []string{"X-Forwarded-Preferred-Username", "X-Forwarded-User", "X-Forwarded-Email"} {
		if v := h.Get(key); v != "" && cfg.AdminUsers[v] {
			return true
		}
	}
	return false
}

func requireAdmin(w http.ResponseWriter, r *http.Request, cfg Settings) (string, bool) {
	if !isAdmin(r.Header, cfg) {
		writeErr(w, http.StatusForbidden, "변경 권한 없음")
		return "", false
	}
	actor := actorOf(r.Header)
	if actor == "" {
		actor = "local"
	}
	return actor, true
}

func loadScenarios(path string) []map[string]any {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return []map[string]any{}
	}
	var doc struct {
		Scenarios yaml.Node `yaml:"scenarios"`
	}
	if yaml.Unmarshal(rawBytes, &doc) != nil || doc.Scenarios.Kind != yaml.MappingNode {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0)
	for i := 0; i+1 < len(doc.Scenarios.Content); i += 2 {
		sid := doc.Scenarios.Content[i].Value
		var sc struct {
			Title       string `yaml:"title"`
			Requirement string `yaml:"requirement"`
			Scope       string `yaml:"scope"`
			Screens     []struct {
				Name string `yaml:"name"`
				Path string `yaml:"path"`
			} `yaml:"screens"`
		}
		_ = doc.Scenarios.Content[i+1].Decode(&sc)
		title := sc.Title
		if title == "" {
			title = sid
		}
		screens := make([]map[string]string, 0, len(sc.Screens))
		for _, x := range sc.Screens {
			p := x.Path
			if p == "" {
				p = "/"
			}
			screens = append(screens, map[string]string{"name": x.Name, "path": p})
		}
		out = append(out, map[string]any{
			"id":          sid,
			"title":       title,
			"requirement": strings.TrimSpace(sc.Requirement),
			"scope":       sc.Scope,
			"screens":     screens,
		})
	}
	return out
}

// Handler returns the HTTP router for all flow APIs, static assets, artifacts, preview proxy, and terminal WS.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	staticSub, _ := fs.Sub(staticAssets, "static")
	staticFS := http.FileServer(http.FS(staticSub))

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		raw, err := fs.ReadFile(staticSub, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
	})

	mux.Handle("GET /static/", http.StripPrefix("/static/", staticFS))
	if info, err := os.Stat(s.cfg.VendorDir); err == nil && info.IsDir() {
		mux.Handle("GET /vendor/", http.StripPrefix("/vendor/", http.FileServer(http.Dir(s.cfg.VendorDir))))
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		var u any
		if a := actorOf(r.Header); a != "" {
			u = a
		}
		writeJSON(w, http.StatusOK, map[string]any{"user": u, "admin": isAdmin(r.Header, s.cfg)})
	})

	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/runs", s.handleRuns)
	mux.HandleFunc("POST /api/runs", s.handleCreateRun)
	mux.HandleFunc("GET /api/runs/{run_id}", s.handleRunState)
	mux.HandleFunc("GET /api/runs/{run_id}/diff", s.handleRunDiff)
	mux.HandleFunc("GET /api/runs/{run_id}/events", s.handleRunEvents)
	mux.HandleFunc("POST /api/runs/{run_id}/develop", s.handleRunDevelop)
	mux.HandleFunc("POST /api/runs/{run_id}/prompt", s.handleRunPrompt)
	mux.HandleFunc("POST /api/runs/{run_id}/interrupt", s.handleRunInterrupt)
	mux.HandleFunc("POST /api/runs/{run_id}/verify", s.handleRunVerify)
	mux.HandleFunc("POST /api/runs/{run_id}/close", s.handleRunClose)
	mux.HandleFunc("POST /api/reset", s.handleReset)
	mux.HandleFunc("POST /api/stack/prepare", s.handleStackPrepare)
	mux.HandleFunc("GET /api/audit", s.handleAudit)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("GET /artifacts/{run_id}/{name...}", s.handleArtifact)
	mux.HandleFunc("GET /preview/{variant}", s.handlePreviewRoot)
	for _, method := range []string{"GET", "POST", "PUT", "DELETE", "PATCH"} {
		mux.HandleFunc(method+" /preview/{variant}/{path...}", s.handlePreview)
	}
	mux.HandleFunc("GET /api/term", func(w http.ResponseWriter, r *http.Request) {
		ServeTerminal(w, r, s.cfg, isAdmin(r.Header, s.cfg))
	})

	return mux
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	active := s.store.ActiveRun()
	last, _ := s.store.One("SELECT id FROM run ORDER BY id DESC LIMIT 1")
	models, defModel := LoadModels(s.cfg)
	dirty := []map[string]any{}
	if active == nil {
		st, err := s.engine.gitws.AllStatus()
		if err != nil {
			dirty = append(dirty, map[string]any{"repo": "-", "path": truncateText("작업본 확인 실패: "+err.Error(), 120), "kind": ""})
		} else {
			for i, f := range st {
				if i >= 50 {
					break
				}
				dirty = append(dirty, map[string]any{"repo": f.Repo, "path": f.Path, "kind": f.Kind})
			}
		}
	}
	ver, busy, lastErr := s.engine.StatusSnapshot()
	var activeID, lastID any
	if active != nil {
		activeID = active["id"]
	}
	if last != nil {
		lastID = last["id"]
	}
	var userAny, busyAny, errAny any
	if u := actorOf(r.Header); u != "" {
		userAny = u
	}
	if busy != "" {
		busyAny = busy
	}
	if lastErr != "" {
		errAny = lastErr
	}
	var stackStat any = map[string]any{"configured": false}
	if s.engine.Verifier != nil {
		stackStat = s.engine.Verifier.Status()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":            userAny,
		"admin":           isAdmin(r.Header, s.cfg),
		"active_run":      activeID,
		"last_run":        lastID,
		"codex_session":   s.engine.tmux.Alive(),
		"workspace_dirty": dirty,
		"busy":            busyAny,
		"error":           errAny,
		"stack":           stackStat,
		"steps":           StepNames,
		"scenarios":       loadScenarios(s.cfg.Scenarios),
		"version":         ver,
		"models":          models,
		"default_model":   defModel,
	})
}

func (s *Server) handleRuns(w http.ResponseWriter, _ *http.Request) {
	rows, _ := s.store.Q("SELECT * FROM run ORDER BY id DESC LIMIT 200")
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		rid := asInt64(r["id"])
		sc := s.engine.Score(r, s.store.Turns(rid), s.store.Files(rid), s.store.Steps(rid))
		manifest := map[string]any{}
		_ = json.Unmarshal([]byte(asString(r["manifest_json"])), &manifest)
		checks := s.store.Checks(rid)
		top := int64(0)
		for _, c := range checks {
			if rnd := asInt64(c["round"]); rnd > top {
				top = rnd
			}
		}
		judged, judgedPassed, checksFailed := 0, 0, 0
		for _, c := range checks {
			st := asString(c["status"])
			if st == "실패" {
				checksFailed++
			}
			nm := asString(c["name"])
			if asInt64(c["round"]) == top && (strings.HasPrefix(nm, "화면 확인") || strings.HasPrefix(nm, "인수 확인")) {
				judged++
				if st == "통과" {
					judgedPassed++
				}
			}
		}
		tokens := map[string]any{}
		if asString(r["status"]) == "진행" {
			if lt := s.engine.LiveTokens(rid); len(lt) > 0 {
				tokens = lt
			}
		}
		if len(tokens) == 0 {
			_ = json.Unmarshal([]byte(asString(r["tokens_json"])), &tokens)
		}
		scoreShort := make(map[string]any, len(sc))
		for k, v := range sc {
			if k != "steps" {
				scoreShort[k] = v
			}
		}
		out = append(out, map[string]any{
			"id":            r["id"],
			"title":         r["title"],
			"scenario_id":   r["scenario_id"],
			"status":        r["status"],
			"phase":         r["phase"],
			"started_at":    r["started_at"],
			"ended_at":      r["ended_at"],
			"started_by":    r["started_by"],
			"closed_by":     r["closed_by"],
			"note":          r["note"],
			"model":         manifest["model"],
			"model_id":      manifest["model_id"],
			"tokens":        tokens,
			"score":         scoreShort,
			"judged":        judged,
			"judged_passed": judgedPassed,
			"checks_failed": checksFailed,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	var body struct {
		Title       string  `json:"title"`
		Requirement string  `json:"requirement"`
		ScenarioID  *string `json:"scenario_id"`
		Model       string  `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "잘못된 요청")
		return
	}
	runID, err := s.engine.StartRun(body.Title, body.Requirement, body.ScenarioID, actor, body.Model)
	if err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": runID})
}

func (s *Server) handleRunState(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	st, err := s.engine.State(runID)
	if err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleRunDiff(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	d, err := s.engine.Diffs(runID)
	if err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	after := int64(-1)
	if raw := r.URL.Query().Get("after"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
			after = parsed
		}
	}
	evs, err := s.engine.Events(runID, after)
	if err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs})
}

func (s *Server) handleRunDevelop(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	var body struct {
		Extra string `json:"extra"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	if err := s.engine.Develop(runID, body.Extra, actor); err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunPrompt(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	if err := s.engine.ExtraPrompt(runID, body.Text, actor, false); err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunInterrupt(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	if err := s.engine.Interrupt(runID, actor); err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunVerify(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	if s.engine.Verifier == nil {
		writeErr(w, http.StatusServiceUnavailable, "실행 스택 미구성")
		return
	}
	s.engine.Verifier.Request(runID, "수동", actor)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunClose(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	var body struct {
		Decision  string      `json:"decision"`
		Confirmed []FileEntry `json:"confirmed"`
		Note      string      `json:"note"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = json.Unmarshal(raw, &body)
	var rawMap map[string]any
	_ = json.Unmarshal(raw, &rawMap)
	hasConf := rawMap["confirmed"] != nil
	if err := s.engine.Close(runID, body.Decision, body.Confirmed, hasConf, body.Note, actor); err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	res, err := s.engine.ResetWorkspace(actor)
	if err != nil {
		writeFlowErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStackPrepare(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdmin(w, r, s.cfg)
	if !ok {
		return
	}
	if s.engine.Verifier == nil {
		writeErr(w, http.StatusServiceUnavailable, "실행 스택 미구성")
		return
	}
	if s.store.ActiveRun() != nil {
		writeErr(w, http.StatusConflict, "진행 중인 실행 있음")
		return
	}
	writeJSON(w, http.StatusOK, s.engine.Verifier.Prepare(actor))
}

func (s *Server) handleAudit(w http.ResponseWriter, _ *http.Request) {
	rows, _ := s.store.Q("SELECT * FROM audit ORDER BY id DESC LIMIT 200")
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)

	seen := -1
	idle := 0
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			ver, busy, _ := s.engine.StatusSnapshot()
			if ver != seen {
				seen = ver
				var busyAny any
				if busy != "" {
					busyAny = busy
				}
				payload, _ := json.Marshal(map[string]any{"version": seen, "busy": busyAny})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				if flusher != nil {
					flusher.Flush()
				}
				idle = 0
			} else {
				idle++
				if idle%30 == 0 {
					_, _ = fmt.Fprint(w, ": keep-alive\n\n")
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		}
	}
}

func (s *Server) handleArtifact(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseRunID(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	base, err := filepath.Abs(filepath.Join(s.cfg.Artifacts, fmt.Sprintf("%d", runID)))
	if err != nil {
		writeErr(w, http.StatusNotFound, "파일 없음")
		return
	}
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		base = realBase
	}
	full, err := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(name)))
	if err != nil {
		writeErr(w, http.StatusNotFound, "파일 없음")
		return
	}
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		writeErr(w, http.StatusNotFound, "파일 없음")
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "파일 없음")
		return
	}
	if strings.HasSuffix(full, ".log") || strings.HasSuffix(full, ".patch") || strings.HasSuffix(full, ".txt") {
		raw, err := os.ReadFile(full)
		if err != nil {
			writeErr(w, http.StatusNotFound, "파일 없음")
			return
		}
		if len(raw) > 400_000 {
			raw = raw[len(raw)-400_000:]
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(raw)
		return
	}
	http.ServeFile(w, r, full)
}

func (s *Server) handlePreviewRoot(w http.ResponseWriter, r *http.Request) {
	variant := r.PathValue("variant")
	if variant != "before" && variant != "after" {
		writeErr(w, http.StatusNotFound, "경로 없음")
		return
	}
	http.Redirect(w, r, variant+"/", http.StatusTemporaryRedirect)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	variant := r.PathValue("variant")
	if variant != "before" && variant != "after" {
		writeErr(w, http.StatusNotFound, "경로 없음")
		return
	}
	rest := r.PathValue("path")
	write := r.Method != http.MethodGet && r.Method != http.MethodHead
	var reqBody []byte
	if write {
		if !strings.HasPrefix(rest, "fineract-provider/") {
			writeErr(w, http.StatusMethodNotAllowed, "허용되지 않은 요청")
			return
		}
		if !strings.HasSuffix(strings.TrimRight(rest, "/"), "/authentication") {
			if variant == "before" {
				writePreviewRefuse(w, http.StatusForbidden, "수정 전 화면은 조회 전용")
				return
			}
			if !isAdmin(r.Header, s.cfg) {
				writePreviewRefuse(w, http.StatusForbidden, "변경 권한 없음(조회 전용 사용자)")
				return
			}
			if s.engine.Verifier == nil || s.engine.Verifier.Busy() {
				writePreviewRefuse(w, http.StatusConflict, "실행 확인 진행 중 — 완료 후 재시도")
				return
			}
			s.engine.Verifier.MarkDBDirty()
			actor := actorOf(r.Header)
			if actor == "" {
				actor = "local"
			}
			s.store.Audit(actor, "미리보기 데이터 변경", nil, truncateText(fmt.Sprintf("%s /%s", r.Method, rest), 200))
		}
		reqBody, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}

	target := fmt.Sprintf("http://preview/%s/%s", variant, rest)
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var bodyReader io.Reader
	if len(reqBody) > 0 {
		bodyReader = bytes.NewReader(reqBody)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		writePreviewRefuse(w, http.StatusBadGateway, "요청 생성 실패")
		return
	}
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "connection" || lk == "keep-alive" || lk == "te" ||
			lk == "trailers" || lk == "transfer-encoding" || lk == "upgrade" ||
			lk == "content-length" || lk == "cookie" || strings.HasPrefix(lk, "x-forwarded") {
			continue
		}
		for _, v := range vals {
			upReq.Header.Add(k, v)
		}
	}
	resp, err := s.previewClient.Do(upReq)
	if err != nil {
		writePreviewRefuse(w, http.StatusBadGateway, "실행 스택 연결 불가")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vals := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "connection" || lk == "keep-alive" || lk == "transfer-encoding" {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// Serve runs the background rollout polling loop and HTTP server on ListenTCP or Unix socket ListenSock.
func (s *Server) Serve(ctx context.Context) error {
	if err := os.MkdirAll(s.cfg.Artifacts, 0o755); err != nil {
		return err
	}
	go func() {
		interval := time.Duration(s.cfg.PollSeconds * float64(time.Second))
		if interval <= 0 {
			interval = 1500 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.engine.Tick()
			}
		}
	}()

	var ln net.Listener
	var err error
	if s.cfg.ListenTCP != "" {
		ln, err = net.Listen("tcp", s.cfg.ListenTCP)
	} else {
		if err := os.MkdirAll(filepath.Dir(s.cfg.ListenSock), 0o755); err != nil {
			return err
		}
		_ = os.Remove(s.cfg.ListenSock)
		syscall.Umask(0o077)
		ln, err = net.Listen("unix", s.cfg.ListenSock)
	}
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.Handler()}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func parseRunID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("run_id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "잘못된 실행 ID")
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	data, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func writeErr(w http.ResponseWriter, code int, detail string) {
	writeJSON(w, code, map[string]any{"detail": detail})
}

func writeFlowErr(w http.ResponseWriter, err error) {
	var fe *FlowError
	if errors.As(err, &fe) {
		writeErr(w, fe.Status, fe.Message)
		return
	}
	writeErr(w, http.StatusBadGateway, truncateText(err.Error(), 300))
}

func writePreviewRefuse(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"defaultUserMessage": msg,
		"developerMessage":   msg,
		"errors":             []map[string]string{{"defaultUserMessage": msg, "developerMessage": msg}},
	})
}
