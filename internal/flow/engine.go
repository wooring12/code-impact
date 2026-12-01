package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// StepNames enumerates the 7 workflow stages in AI-Coder flow.
var StepNames = []string{"SR 요건", "영향도 분석", "AI 에이전트 개발", "실행 확인", "추가 수정", "재확인", "작업 완료"}

const (
	analyzePromptTpl = `%s · 영향도 분석]
SR 요건:
%s

지시: 이번 턴은 영향도 분석만 한다. 파일을 수정하지 않는다.
1) impact, code-search, callgraph 도구로 화면 → API → 서비스 → DB 영향 범위를 찾는다.
2) 수정 계획을 5줄 이내로 적는다.
3) 답변 맨 끝에 수정·신규 대상 파일을 아래 형식 그대로 빠짐없이 적는다(경로는 저장소 기준 상대 경로).
수정 대상 파일:
- web-app:src/app/예시.component.ts (수정)
- fineract:fineract-provider/src/main/예시.java (신규)`

	analyzeRetryPromptTpl = `%s · 영향도 분석 보완]
직전 턴이 '수정 대상 파일' 목록 없이 끝났다. 이번 턴도 분석만 한다. 파일을 수정하지 않는다.
필요한 확인을 impact, code-search, callgraph 도구로 마저 하고, 수정 계획을 5줄 이내로 적는다.
답변 맨 끝에 수정·신규 대상 파일을 아래 형식 그대로 빠짐없이 적는다(경로는 저장소 기준 상대 경로).
수정 대상 파일:
- web-app:src/app/예시.component.ts (수정)
- fineract:fineract-provider/src/main/예시.java (신규)`

	developPromptTpl = `%s · 개발]
위 분석과 계획대로 /workspace 작업본을 수정한다.%s
- 화면, API, 서비스, DB 변경 스크립트(Liquibase)까지 요건에 필요한 범위를 모두 반영한다.
- 요건과 무관한 파일은 건드리지 않는다. git commit은 하지 않는다.
- 끝나면 변경 파일과 변경 내용을 한국어로 요약한다.`

	extraPromptTpl = `%s · 추가 수정]
%s`

	retryPromptTpl = `%s · 자동 재시도]
실행 확인에서 아래 문제가 나왔다. 원인을 고쳐라. 요건과 무관한 파일은 건드리지 않는다.
%s`
)

// FlowError carries an HTTP status code for flow business errors.
type FlowError struct {
	Status  int
	Message string
}

func (e *FlowError) Error() string { return e.Message }

// ModelSpec defines a selectable LLM configuration from config/models.yaml.
type ModelSpec struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Note  string `json:"note"`
	Args  string `json:"-"`
}

// LoadModels reads selectable models from models.yaml or returns a single default entry.
func LoadModels(cfg Settings) ([]ModelSpec, string) {
	rawBytes, err := os.ReadFile(cfg.Models)
	var raw struct {
		Default string    `yaml:"default"`
		Models  yaml.Node `yaml:"models"`
	}
	if err == nil {
		_ = yaml.Unmarshal(rawBytes, &raw)
	}
	var models []ModelSpec
	if raw.Models.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(raw.Models.Content); i += 2 {
			id := raw.Models.Content[i].Value
			var m struct {
				Label string `yaml:"label"`
				Note  string `yaml:"note"`
				Args  string `yaml:"args"`
			}
			_ = raw.Models.Content[i+1].Decode(&m)
			lbl := m.Label
			if lbl == "" {
				lbl = id
			}
			models = append(models, ModelSpec{ID: id, Label: lbl, Note: m.Note, Args: m.Args})
		}
	}
	if len(models) == 0 {
		models = []ModelSpec{{ID: "default", Label: cfg.DefaultModelName}}
	}
	def := raw.Default
	if def == "" {
		def = models[0].ID
	}
	found := false
	for _, m := range models {
		if m.ID == def {
			found = true
			break
		}
	}
	if !found {
		def = models[0].ID
	}
	return models, def
}

// Live holds in-memory streaming events and token/tool usage for a run.
type Live struct {
	Events         []map[string]any
	ReadQNames     []string
	ReadPaths      []string
	Tokens         map[string]any
	CurTurnID      string
	CurTurnStarted string
	TurnStats      []map[string]any
}

func newLive() *Live {
	return &Live{Tokens: map[string]any{}}
}

func (l *Live) absorb(ev map[string]any) {
	kind, _ := ev["kind"].(string)
	switch kind {
	case "turn_start":
		l.TurnStats = append(l.TurnStats, map[string]any{
			"mcp": 0, "shell": 0, "tools": map[string]int{},
		})
		l.CurTurnID = asString(ev["turn_id"])
		l.CurTurnStarted = asString(ev["ts"])
	case "mcp":
		if len(l.TurnStats) > 0 {
			st := l.TurnStats[len(l.TurnStats)-1]
			st["mcp"] = st["mcp"].(int) + 1
			name := fmt.Sprintf("%v.%v", ev["server"], ev["tool"])
			tools := st["tools"].(map[string]int)
			tools[name]++
		}
		if qnames, ok := ev["qnames"].([]string); ok {
			for _, q := range qnames {
				appendUnique(&l.ReadQNames, q)
			}
		}
	case "shell":
		if len(l.TurnStats) > 0 {
			st := l.TurnStats[len(l.TurnStats)-1]
			st["shell"] = st["shell"].(int) + 1
		}
		if paths, ok := ev["paths"].([]string); ok {
			for _, p := range paths {
				appendUnique(&l.ReadPaths, p)
			}
		}
	case "tokens":
		l.Tokens = map[string]any{
			"input": ev["input"], "output": ev["output"], "cached": ev["cached"],
		}
	}
	switch kind {
	case "user", "agent", "reasoning", "mcp", "shell", "turn_start", "turn_end":
		l.Events = append(l.Events, ev)
		if len(l.Events) > 3000 {
			l.Events = l.Events[len(l.Events)-3000:]
		}
	}
}

func appendUnique(dst *[]string, v string) {
	for _, x := range *dst {
		if x == v {
			return
		}
	}
	*dst = append(*dst, v)
}

type archCacheEntry struct {
	key  string
	data map[string]any
}

type diffCacheEntry struct {
	ver  int
	data map[string]string
}

// Engine manages the 7-stage run lifecycle, rollout polling, diffs, architecture map, and scoring.
type Engine struct {
	store    *Store
	cfg      Settings
	gitws    *GitWS
	tmux     *TmuxCtl
	Verifier *Verifier

	mu        sync.RWMutex
	Version   int
	Busy      string
	LastError string
	live      map[int64]*Live
	diffCache map[int64]diffCacheEntry
	archCache map[int64]archCacheEntry
	filesVer  map[int64]int
	mtimeSig  map[int64]float64
	tickN     int
}

func NewEngine(store *Store, cfg Settings) *Engine {
	return &Engine{
		store:     store,
		cfg:       cfg,
		gitws:     NewGitWS(cfg),
		tmux:      NewTmuxCtl(cfg),
		live:      make(map[int64]*Live),
		diffCache: make(map[int64]diffCacheEntry),
		archCache: make(map[int64]archCacheEntry),
		filesVer:  make(map[int64]int),
		mtimeSig:  make(map[int64]float64),
	}
}

func (e *Engine) Bump() {
	e.mu.Lock()
	e.Version++
	e.mu.Unlock()
}

func (e *Engine) StatusSnapshot() (int, string, string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.Version, e.Busy, e.LastError
}

func (e *Engine) LiveTokens(runID int64) map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if l, ok := e.live[runID]; ok {
		return l.Tokens
	}
	return nil
}

func (e *Engine) Manifest(model *ModelSpec) map[string]any {
	repos := make(map[string]string, len(e.cfg.Repos))
	for _, repo := range e.cfg.Repos {
		h, err := e.gitws.Head(repo)
		if err != nil {
			repos[repo] = truncateText("확인 실패: "+err.Error(), 80)
		} else {
			repos[repo] = h
		}
	}
	var codexVer any
	if out, err := exec.Command("codex", "--version").Output(); err == nil {
		codexVer = strings.TrimSpace(string(out))
	}
	var agentsSHA any
	if raw, err := os.ReadFile(e.cfg.AgentsMD); err == nil {
		sum := sha256.Sum256(raw)
		agentsSHA = hex.EncodeToString(sum[:])[:16]
	}
	modelLabel := e.cfg.DefaultModelName
	var modelID any
	if model != nil {
		modelLabel = model.Label
		modelID = model.ID
	}
	var graphBuiltAt any
	if g := openGraphRO(); g != nil {
		if meta, err := g.Meta(); err == nil {
			if b, ok := meta["build"].(map[string]any); ok {
				if fin := b["finished_at"]; fin != nil {
					graphBuiltAt = fin
				} else {
					graphBuiltAt = b["started_at"]
				}
			}
		}
		_ = g.Close()
	}
	return map[string]any{
		"repos":            repos,
		"codex":            codexVer,
		"agents_md_sha256": agentsSHA,
		"model":            modelLabel,
		"model_id":         modelID,
		"graph_built_at":   graphBuiltAt,
	}
}

func (e *Engine) StartRun(title, requirement string, scenarioID *string, actor string, modelID string) (int64, error) {
	requirement = strings.TrimSpace(requirement)
	if requirement == "" {
		return 0, &FlowError{Status: 400, Message: "요건 내용 없음"}
	}
	models, defID := LoadModels(e.cfg)
	targetID := modelID
	if targetID == "" {
		targetID = defID
	}
	var chosen *ModelSpec
	for i := range models {
		if models[i].ID == targetID {
			chosen = &models[i]
			break
		}
	}
	if chosen == nil {
		return 0, &FlowError{Status: 400, Message: "모델 없음: " + modelID}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.store.ActiveRun() != nil {
		return 0, &FlowError{Status: 409, Message: "진행 중인 실행 있음"}
	}
	if !e.tmux.Alive() {
		return 0, &FlowError{Status: 503, Message: "Codex 세션 연결 불가(ci-agent 확인 필요)"}
	}
	if !e.gitws.Clean() {
		return 0, &FlowError{Status: 409, Message: "작업본에 변경분 있음 — 작업본 초기화 필요"}
	}
	e.Busy = "Codex 세션 준비"
	e.Version++
	defer func() {
		e.Busy = ""
		e.Version++
	}()

	if err := e.tmux.RestartCodex(chosen.Args); err != nil {
		return 0, err
	}
	runTitle := strings.TrimSpace(title)
	if runTitle == "" {
		firstLine, _, _ := strings.Cut(requirement, "\n")
		runTitle = truncateText(firstLine, 60)
	}
	runID, err := e.store.CreateRun(runTitle, requirement, scenarioID, actor, e.Manifest(chosen))
	if err != nil {
		return 0, err
	}
	e.live[runID] = newLive()
	now := NowISO()
	e.store.OpenStep(runID, 1, "모델", now)
	e.store.CloseStep(runID, 1, now)
	prompt := fmt.Sprintf(analyzePromptTpl, Marker(runID), requirement)
	e.store.AddTurn(runID, "분석", prompt, "화면", actor)
	if err := e.tmux.SendPrompt(prompt); err != nil {
		return 0, err
	}
	e.store.OpenStep(runID, 2, "모델", "")
	e.store.SetRun(runID, map[string]any{"phase": "분석 중"})
	e.store.Audit(actor, "실행 시작", &runID, fmt.Sprintf("%s · 모델 %s", runTitle, chosen.Label))
	return runID, nil
}

func (e *Engine) activeRun(runID int64) (map[string]any, error) {
	run := e.store.Run(runID)
	if run == nil {
		return nil, &FlowError{Status: 404, Message: "실행 없음"}
	}
	if asString(run["status"]) != "진행" {
		return nil, &FlowError{Status: 409, Message: "종료된 실행"}
	}
	return run, nil
}

func (e *Engine) turnRunning(runID int64) bool {
	for _, t := range e.store.Turns(runID) {
		if t["ended_at"] == nil {
			return true
		}
	}
	return false
}

func (e *Engine) Develop(runID int64, extra, actor string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	run, err := e.activeRun(runID)
	if err != nil {
		return err
	}
	if asString(run["phase"]) != "개발 대기" {
		return &FlowError{Status: 409, Message: "개발 시작 불가 상태: " + asString(run["phase"])}
	}
	extra = strings.TrimSpace(extra)
	extraLine := ""
	if extra != "" {
		extraLine = "\n추가 지시: " + extra
	}
	prompt := fmt.Sprintf(developPromptTpl, Marker(runID), extraLine)
	e.store.AddTurn(runID, "개발", prompt, "화면", actor)
	if err := e.tmux.SendPrompt(prompt); err != nil {
		return err
	}
	e.store.OpenStep(runID, 3, "모델", "")
	e.store.SetRun(runID, map[string]any{"phase": "개발 중"})
	e.store.Audit(actor, "개발 시작", &runID, extra)
	e.Version++
	return nil
}

func (e *Engine) ExtraPrompt(runID int64, text, actor string, auto bool) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return &FlowError{Status: 400, Message: "프롬프트 내용 없음"}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	run, err := e.activeRun(runID)
	if err != nil {
		return err
	}
	if e.turnRunning(runID) {
		return &FlowError{Status: 409, Message: "에이전트 응답 진행 중"}
	}
	phase := asString(run["phase"])
	if (phase == "분석 중" || phase == "개발 대기") && !auto {
		return &FlowError{Status: 409, Message: "추가 수정 불가 상태: " + phase}
	}
	tpl := extraPromptTpl
	turnKind, source, step, nextPhase, auditAct := "추가", "화면", 5, "추가 수정 중", "추가 프롬프트 전송"
	if auto {
		tpl = retryPromptTpl
		turnKind, source, step, nextPhase, auditAct = "자동 재시도", "자동", 3, "개발 중", "자동 재시도 전송"
	}
	prompt := fmt.Sprintf(tpl, Marker(runID), text)
	e.store.AddTurn(runID, turnKind, prompt, source, actor)
	if err := e.tmux.SendPrompt(prompt); err != nil {
		return err
	}
	e.store.CloseOpenSteps(runID)
	e.store.OpenStep(runID, step, "모델", "")
	e.store.SetRun(runID, map[string]any{"phase": nextPhase})
	e.store.Audit(actor, auditAct, &runID, truncateText(text, 200))
	e.Version++
	return nil
}

func (e *Engine) Interrupt(runID int64, actor string) error {
	if _, err := e.activeRun(runID); err != nil {
		return err
	}
	if err := e.tmux.Interrupt(); err != nil {
		return err
	}
	e.store.Audit(actor, "응답 중단 요청", &runID, "")
	return nil
}

func (e *Engine) Close(runID int64, decision string, confirmed []FileEntry, hasConfirmed bool, note, actor string) error {
	if decision != "승인" && decision != "반려" && decision != "중단" {
		return &FlowError{Status: 400, Message: "판정 값 오류"}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	run, err := e.activeRun(runID)
	if err != nil {
		return err
	}
	if decision == "승인" && e.turnRunning(runID) {
		return &FlowError{Status: 409, Message: "에이전트 응답 진행 중"}
	}
	e.tickRun(run)
	if hasConfirmed {
		type rp struct{ r, p string }
		keep := make(map[rp]bool, len(confirmed))
		for _, c := range confirmed {
			keep[rp{c.Repo, c.Path}] = true
		}
		existing := make(map[rp]bool)
		for _, f := range e.store.Files(runID) {
			k := rp{asString(f["repo"]), asString(f["path"])}
			existing[k] = true
			val := 0
			if keep[k] {
				val = 1
			}
			_, _ = e.store.X("UPDATE run_file SET confirmed=? WHERE run_id=? AND repo=? AND path=?", val, runID, k.r, k.p)
		}
		for k := range keep {
			if !existing[k] {
				_, _ = e.store.X("INSERT INTO run_file(run_id, repo, path, confirmed) VALUES(?,?,?,1)", runID, k.r, k.p)
			}
		}
	} else {
		_, _ = e.store.X("UPDATE run_file SET confirmed=modified WHERE run_id=?", runID)
	}
	dest := filepath.Join(e.cfg.Artifacts, fmt.Sprintf("%d", runID), "patch")
	info, _ := e.gitws.Archive(dest)
	arch := e.archLocked(runID)
	t := NowISO()
	e.store.CloseOpenSteps(runID)
	e.store.OpenStep(runID, 7, "대기", t)
	e.store.CloseStep(runID, 7, t)

	var patchPath any
	if len(info) > 0 {
		patchPath = dest
	}
	tokens := map[string]any{}
	if live, ok := e.live[runID]; ok {
		tokens = live.Tokens
	}
	archJSON, _ := json.Marshal(arch)
	tokJSON, _ := json.Marshal(tokens)
	e.store.SetRun(runID, map[string]any{
		"status":      decision,
		"phase":       "종료",
		"ended_at":    t,
		"closed_by":   nullIfEmptyStr(actor),
		"note":        nullIfEmptyStr(note),
		"patch_path":  patchPath,
		"arch_json":   string(archJSON),
		"tokens_json": string(tokJSON),
	})
	e.store.Audit(actor, fmt.Sprintf("실행 종료(%s)", decision), &runID, note)
	e.Version++
	return nil
}

func (e *Engine) ResetWorkspace(actor string) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.store.ActiveRun() != nil {
		return nil, &FlowError{Status: 409, Message: "진행 중인 실행 있음 — 종료 후 초기화"}
	}
	e.Busy = "작업본 초기화"
	e.Version++
	defer func() {
		e.Busy = ""
		e.Version++
	}()

	archived := map[string]map[string]int{}
	if !e.gitws.Clean() {
		dest := filepath.Join(e.cfg.Artifacts, "reset", time.Now().Format("20060102-150405"))
		archived, _ = e.gitws.Archive(dest)
		if err := e.gitws.Reset(); err != nil {
			return nil, err
		}
	}
	rawArch, _ := json.Marshal(archived)
	e.store.Audit(actor, "작업본 초기화", nil, string(rawArch))
	return map[string]any{"clean": e.gitws.Clean(), "archived": archived}, nil
}

func (e *Engine) Tick() {
	e.mu.Lock()
	defer e.mu.Unlock()
	run := e.store.ActiveRun()
	if run == nil {
		return
	}
	e.tickRun(run)
	e.LastError = ""
}

func (e *Engine) tickRun(run map[string]any) {
	runID := asInt64(run["id"])
	live, ok := e.live[runID]
	rPath := asString(run["rollout_path"])
	pos := asInt64(run["rollout_pos"])

	if !ok {
		live = newLive()
		e.live[runID] = live
		if rPath != "" {
			if _, err := os.Stat(rPath); err == nil {
				oldLines, _, _ := ReadNew(rPath, 0)
				if f, err := os.Open(rPath); err == nil {
					buf := make([]byte, pos)
					n, _ := f.Read(buf)
					_ = f.Close()
					consumed := strings.Count(string(buf[:n]), "\n")
					limit := min(consumed, len(oldLines))
					for _, d := range oldLines[:limit] {
						if ev := Normalize(d); ev != nil {
							live.absorb(ev)
						}
					}
				}
			}
		}
	}
	if rPath == "" {
		startedAt := asString(run["started_at"])
		var epoch float64
		if ts, err := time.Parse(time.RFC3339Nano, startedAt); err == nil {
			epoch = float64(ts.Unix())
		}
		if found := FindSession(e.cfg.SessionsDir, runID, epoch); found != "" {
			rPath = found
			meta := SessionMeta(rPath)
			e.store.SetRun(runID, map[string]any{
				"rollout_path": rPath,
				"session_id":   meta["session_id"],
			})
			pos = 0
			e.Version++
		}
	}
	if rPath != "" {
		if _, err := os.Stat(rPath); err == nil {
			lines, newPos, _ := ReadNew(rPath, pos)
			for _, d := range lines {
				if ev := Normalize(d); ev != nil {
					live.absorb(ev)
					e.onEvent(runID, live, ev)
				}
			}
			if newPos != pos {
				e.store.SetRun(runID, map[string]any{"rollout_pos": newPos})
				e.Version++
			}
		}
	}
	e.tickN++
	if e.tickN%2 == 0 || asString(run["phase"]) == "확인 대기" {
		if st, err := e.gitws.AllStatus(); err == nil {
			if e.store.SetModified(runID, st) {
				e.filesVer[runID]++
				e.Version++
			} else {
				e.checkContentChange(runID)
			}
		}
	}
}

func (e *Engine) checkContentChange(runID int64) {
	var sig float64
	for _, f := range e.store.Files(runID) {
		if asBoolInt(f["modified"]) {
			p := filepath.Join(e.cfg.Workspace, asString(f["repo"]), asString(f["path"]))
			if info, err := os.Stat(p); err == nil {
				sig += float64(info.ModTime().UnixNano())
			}
		}
	}
	if prev, ok := e.mtimeSig[runID]; !ok || prev != sig {
		e.mtimeSig[runID] = sig
		e.filesVer[runID]++
		e.Version++
	}
}

func (e *Engine) onEvent(runID int64, live *Live, ev map[string]any) {
	kind := asString(ev["kind"])
	if kind == "user" {
		text := asString(ev["text"])
		var pending []map[string]any
		for _, t := range e.store.Turns(runID) {
			if t["turn_id"] == nil {
				pending = append(pending, t)
			}
		}
		startedAt := live.CurTurnStarted
		if startedAt == "" {
			startedAt = asString(ev["ts"])
		}
		if strings.Contains(text, Marker(runID)) && len(pending) > 0 {
			e.store.SetTurn(asInt64(pending[0]["id"]), map[string]any{
				"turn_id":    live.CurTurnID,
				"started_at": startedAt,
			})
		} else {
			pk := e.store.AddTurn(runID, "추가", text, "터미널", "")
			e.store.SetTurn(pk, map[string]any{
				"turn_id":    live.CurTurnID,
				"started_at": startedAt,
			})
			e.store.CloseOpenSteps(runID)
			e.store.OpenStep(runID, 5, "모델", asString(ev["ts"]))
			e.store.SetRun(runID, map[string]any{"phase": "추가 수정 중"})
		}
		return
	}
	if kind == "turn_end" {
		tid := asString(ev["turn_id"])
		var turn map[string]any
		for _, t := range e.store.Turns(runID) {
			if asString(t["turn_id"]) == tid {
				turn = t
				break
			}
		}
		if turn == nil || asString(turn["ended_at"]) != "" {
			return
		}
		e.store.SetTurn(asInt64(turn["id"]), map[string]any{
			"ended_at":    ev["ts"],
			"duration_ms": ev["duration_ms"],
			"answer":      ev["answer"],
		})
		tokJSON, _ := json.Marshal(live.Tokens)
		e.store.SetRun(runID, map[string]any{"tokens_json": string(tokJSON)})

		if asString(turn["kind"]) == "분석" {
			targets := ParseTargetFiles(asString(ev["answer"]))
			retried := 0
			for _, t := range e.store.Turns(runID) {
				if asString(t["kind"]) == "분석" && asString(t["source"]) == "자동" {
					retried++
				}
			}
			if len(targets) == 0 && retried < e.cfg.MaxAnalysisRetry {
				prompt := fmt.Sprintf(analyzeRetryPromptTpl, Marker(runID))
				time.Sleep(1500 * time.Millisecond)
				if err := e.tmux.SendPrompt(prompt); err == nil {
					e.store.AddTurn(runID, "분석", prompt, "자동", "")
					e.store.Audit("", "분석 보완 요청 자동 전송", &runID, "분석 답변에 수정 대상 파일 목록 없음")
					return
				} else {
					e.store.Audit("", "분석 보완 요청 실패", &runID, truncateText(err.Error(), 200))
				}
			}
			e.store.SetPredicted(runID, targets)
			e.store.CloseStep(runID, 2, asString(ev["ts"]))
			e.store.SetRun(runID, map[string]any{"phase": "개발 대기"})
		} else {
			step := 3
			if asString(turn["kind"]) == "추가" {
				step = 5
			}
			e.store.CloseStep(runID, step, asString(ev["ts"]))
			e.store.SetRun(runID, map[string]any{"phase": "확인 대기"})
			if e.Verifier != nil {
				e.Verifier.Request(runID, asString(turn["kind"]), "")
			}
		}
	}
}

func (e *Engine) Diffs(runID int64) (map[string]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.diffsLocked(runID)
}

func (e *Engine) diffsLocked(runID int64) (map[string]string, error) {
	run := e.store.Run(runID)
	if run == nil {
		return nil, &FlowError{Status: 404, Message: "실행 없음"}
	}
	if asString(run["status"]) != "진행" {
		out := make(map[string]string, len(e.cfg.Repos))
		pp := asString(run["patch_path"])
		for _, repo := range e.cfg.Repos {
			if pp != "" {
				if raw, err := os.ReadFile(filepath.Join(pp, repo+".patch")); err == nil {
					out[repo] = string(raw)
					continue
				}
			}
			out[repo] = ""
		}
		return out, nil
	}
	ver := e.filesVer[runID]
	if cached, ok := e.diffCache[runID]; ok && cached.ver == ver {
		return cached.data, nil
	}
	d, err := e.gitws.AllDiff()
	if err != nil {
		return map[string]string{}, nil
	}
	e.diffCache[runID] = diffCacheEntry{ver: ver, data: d}
	return d, nil
}

func (e *Engine) archLocked(runID int64) map[string]any {
	run := e.store.Run(runID)
	if run == nil {
		return map[string]any{}
	}
	if asString(run["status"]) != "진행" && asString(run["arch_json"]) != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(asString(run["arch_json"])), &parsed) == nil {
			return parsed
		}
	}
	live := e.live[runID]
	if live == nil {
		live = newLive()
	}
	files := e.store.Files(runID)
	predCnt := 0
	var predicted, modified []FileEntry
	for _, f := range files {
		if asBoolInt(f["predicted"]) {
			predCnt++
			predicted = append(predicted, FileEntry{Repo: asString(f["repo"]), Path: asString(f["path"]), Kind: asString(f["pred_kind"])})
		}
		if asBoolInt(f["modified"]) {
			modified = append(modified, FileEntry{Repo: asString(f["repo"]), Path: asString(f["path"]), Kind: asString(f["mod_kind"])})
		}
	}
	key := fmt.Sprintf("%d:%d:%d:%d", e.filesVer[runID], len(live.ReadQNames), len(live.ReadPaths), predCnt)
	if cached, ok := e.archCache[runID]; ok && cached.key == key {
		return cached.data
	}
	diffs, _ := e.diffsLocked(runID)
	data := BuildArch(predicted, modified, live.ReadQNames, live.ReadPaths, diffs)
	e.archCache[runID] = archCacheEntry{key: key, data: data}
	return data
}

func (e *Engine) Events(runID int64, after int64) ([]map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.eventsLocked(runID, after)
}

func (e *Engine) eventsLocked(runID int64, after int64) ([]map[string]any, error) {
	run := e.store.Run(runID)
	if run == nil {
		return nil, &FlowError{Status: 404, Message: "실행 없음"}
	}
	live, ok := e.live[runID]
	if !ok {
		live = newLive()
		rp := asString(run["rollout_path"])
		if rp != "" {
			if lines, _, err := ReadNew(rp, 0); err == nil {
				for _, d := range lines {
					if ev := Normalize(d); ev != nil {
						live.absorb(ev)
					}
				}
			}
		}
		if asString(run["status"]) != "진행" {
			e.live[runID] = live
		}
	}
	out := make([]map[string]any, 0)
	for _, ev := range live.Events {
		if asInt64(ev["ordinal"]) > after {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (e *Engine) Score(run map[string]any, turns, files, steps []map[string]any) map[string]any {
	extra, retry := 0, 0
	var modelMS int64
	for _, t := range turns {
		switch asString(t["kind"]) {
		case "추가":
			extra++
		case "자동 재시도":
			retry++
		}
		modelMS += asInt64(t["duration_ms"])
	}
	decided := false
	for _, f := range files {
		if f["confirmed"] != nil {
			decided = true
			break
		}
	}
	type rp struct{ r, p string }
	finalSet := make(map[rp]bool)
	predSet := make(map[rp]bool)
	for _, f := range files {
		k := rp{asString(f["repo"]), asString(f["path"])}
		if asBoolInt(f["predicted"]) {
			predSet[k] = true
		}
		if decided {
			if asBoolInt(f["confirmed"]) {
				finalSet[k] = true
			}
		} else if asBoolInt(f["modified"]) {
			finalSet[k] = true
		}
	}
	matched, missed, fp := 0, 0, 0
	for k := range predSet {
		if finalSet[k] {
			matched++
		} else {
			fp++
		}
	}
	for k := range finalSet {
		if !predSet[k] {
			missed++
		}
	}
	end := asString(run["ended_at"])
	if end == "" {
		end = NowISO()
	}

	perStep := make([]map[string]any, 0, len(StepNames))
	var workSec, verifySec float64
	for idx, name := range StepNames {
		stepNo := idx + 1
		var rows []map[string]any
		var secs float64
		hasOpen := false
		for _, s := range steps {
			if int(asInt64(s["step"])) == stepNo {
				rows = append(rows, s)
				se := asString(s["ended_at"])
				if se == "" {
					se = end
					hasOpen = true
				}
				secs += SecondsBetween(asString(s["started_at"]), se)
			}
		}
		st := "대기"
		if len(rows) > 0 {
			if hasOpen {
				st = "진행"
			} else {
				st = "완료"
			}
		}
		if stepNo >= 2 && stepNo <= 6 {
			workSec += secs
		}
		if stepNo == 4 || stepNo == 6 {
			verifySec += secs
		}
		perStep = append(perStep, map[string]any{
			"step":    stepNo,
			"name":    name,
			"state":   st,
			"seconds": math.Round(secs*10) / 10,
			"rounds":  len(rows),
		})
	}
	finalBasis := "수정"
	if decided {
		finalBasis = "확정"
	}
	return map[string]any{
		"extra_prompts":  extra,
		"auto_retries":   retry,
		"complete":       asString(run["status"]) == "승인" && extra == 0,
		"predicted":      len(predSet),
		"final":          len(finalSet),
		"final_basis":    finalBasis,
		"matched":        matched,
		"missed":         missed,
		"false_positive": fp,
		"model_seconds":  math.Round(float64(modelMS)/100.0) / 10,
		"work_seconds":   math.Round(workSec*10) / 10,
		"verify_seconds": math.Round(verifySec*10) / 10,
		"total_seconds":  math.Round(SecondsBetween(asString(run["started_at"]), end)*10) / 10,
		"steps":          perStep,
	}
}

func (e *Engine) State(runID int64) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	run := e.store.Run(runID)
	if run == nil {
		return nil, &FlowError{Status: 404, Message: "실행 없음"}
	}
	turns := e.store.Turns(runID)
	files := e.store.Files(runID)
	steps := e.store.Steps(runID)
	live := e.live[runID]

	outRun := make(map[string]any, len(run))
	for k, v := range run {
		if k != "arch_json" && k != "manifest_json" && k != "tokens_json" {
			outRun[k] = v
		}
	}
	manifest := map[string]any{}
	_ = json.Unmarshal([]byte(asString(run["manifest_json"])), &manifest)
	outRun["manifest"] = manifest

	var tokens map[string]any
	if live != nil && asString(run["status"]) == "진행" && len(live.Tokens) > 0 {
		tokens = live.Tokens
	} else {
		tokens = map[string]any{}
		_ = json.Unmarshal([]byte(asString(run["tokens_json"])), &tokens)
	}
	outRun["tokens"] = tokens

	_, _ = e.eventsLocked(runID, -1)
	live = e.live[runID]
	var stats []map[string]any
	if live != nil {
		stats = live.TurnStats
	}
	usageBySeq := make(map[int64]map[string]any)
	startedIdx := 0
	for _, t := range turns {
		if asString(t["started_at"]) != "" && startedIdx < len(stats) {
			usageBySeq[asInt64(t["seq"])] = stats[startedIdx]
			startedIdx++
		}
	}

	outTurns := make([]map[string]any, len(turns))
	turnRunning := false
	for i, t := range turns {
		if t["ended_at"] == nil {
			turnRunning = true
		}
		seq := asInt64(t["seq"])
		outTurns[i] = map[string]any{
			"seq":         t["seq"],
			"kind":        t["kind"],
			"source":      t["source"],
			"prompt":      t["prompt"],
			"sent_at":     t["sent_at"],
			"sent_by":     t["sent_by"],
			"started_at":  t["started_at"],
			"ended_at":    t["ended_at"],
			"duration_ms": t["duration_ms"],
			"answer":      t["answer"],
			"usage":       usageBySeq[seq],
		}
	}
	var lastAct any
	if live != nil && len(live.Events) > 0 {
		lastAct = live.Events[len(live.Events)-1]["ts"]
	}
	return map[string]any{
		"run":           outRun,
		"turns":         outTurns,
		"files":         files,
		"checks":        e.store.Checks(runID),
		"shots":         e.store.Shots(runID),
		"score":         e.Score(run, turns, files, steps),
		"arch":          e.archLocked(runID),
		"turn_running":  turnRunning && asString(run["status"]) == "진행",
		"last_activity": lastAct,
		"server_now":    NowISO(),
	}, nil
}
