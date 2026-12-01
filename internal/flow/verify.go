package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

var emptyHash = func() string {
	sum := sha256.Sum256(nil)
	return hex.EncodeToString(sum[:])[:16]
}()

type stackState struct {
	Web        string `json:"web"`
	Backend    string `json:"backend"`
	DBDirty    bool   `json:"db_dirty"`
	WebRun     int64  `json:"web_run,omitempty"`
	BackendRun int64  `json:"backend_run,omitempty"`
}

func scenarioSpec(scenariosPath, scenarioID string) map[string]any {
	if scenarioID == "" {
		return nil
	}
	raw, err := os.ReadFile(scenariosPath)
	if err != nil {
		return nil
	}
	var parsed map[string]any
	if yaml.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	scenarios, _ := parsed["scenarios"].(map[string]any)
	if scenarios == nil {
		return nil
	}
	sc, _ := scenarios[scenarioID].(map[string]any)
	return sc
}

// Verifier runs automated build, DB reset, screenshot capture, and acceptance checks via jobd.
type Verifier struct {
	engine    *Engine
	store     *Store
	jobs      *JobClient
	gitws     *GitWS
	cfg       Settings
	stateFile string

	mu         sync.Mutex
	running    map[int64]bool
	cachedAt   time.Time
	cachedStat map[string]any
}

func NewVerifier(engine *Engine, store *Store, cfg Settings) *Verifier {
	return &Verifier{
		engine:     engine,
		store:      store,
		jobs:       NewJobClient(cfg.JobdSock),
		gitws:      NewGitWS(cfg),
		cfg:        cfg,
		stateFile:  filepath.Join(cfg.DataDir, "stack-state.json"),
		running:    make(map[int64]bool),
		cachedStat: map[string]any{"configured": false},
	}
}

func (v *Verifier) Status() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	if time.Since(v.cachedAt) > 4*time.Second {
		st := v.jobs.Status()
		st["state"] = v.loadState()
		v.cachedStat = st
		v.cachedAt = time.Now()
	}
	return v.cachedStat
}

func (v *Verifier) loadState() stackState {
	raw, err := os.ReadFile(v.stateFile)
	if err != nil {
		return stackState{Web: emptyHash, Backend: emptyHash}
	}
	var st stackState
	if json.Unmarshal(raw, &st) != nil {
		return stackState{Web: emptyHash, Backend: emptyHash}
	}
	return st
}

func (v *Verifier) saveState(st stackState) {
	raw, _ := json.Marshal(st)
	_ = os.WriteFile(v.stateFile, raw, 0o644)
}

func (v *Verifier) Busy() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.running) > 0
}

func (v *Verifier) MarkDBDirty() {
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.loadState()
	if !st.DBDirty {
		st.DBDirty = true
		v.saveState(st)
		v.cachedAt = time.Time{}
	}
}

func (v *Verifier) Prepare(actor string) map[string]any {
	res := v.jobs.Run("prepare-baseline", map[string]any{}, 3600*time.Second, nil)
	if ok, _ := res["ok"].(bool); ok {
		v.saveState(stackState{Web: emptyHash, Backend: emptyHash, DBDirty: false})
	}
	v.store.Audit(actor, "기준 스택 준비", nil, fmt.Sprint(res["summary"]))
	v.mu.Lock()
	v.cachedAt = time.Time{}
	v.mu.Unlock()
	return res
}

func (v *Verifier) Request(runID int64, afterKind, actor string) {
	v.mu.Lock()
	if v.running[runID] {
		v.mu.Unlock()
		return
	}
	v.running[runID] = true
	v.mu.Unlock()

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				cid := v.store.AddCheck(runID, v.round(runID), "실행 확인 오류", "실패")
				v.store.SetCheck(cid, map[string]any{"detail": truncateText(fmt.Sprintf("panic: %v", rec), 400)})
				v.store.CloseOpenSteps(runID)
				v.store.SetRun(runID, map[string]any{"phase": "확인 완료"})
			}
			v.mu.Lock()
			delete(v.running, runID)
			v.mu.Unlock()
			v.engine.Bump()
		}()
		v.pipeline(runID, afterKind, actor)
	}()
}

func (v *Verifier) round(runID int64) int {
	row, _ := v.store.One("SELECT coalesce(max(round),0) AS n FROM run_check WHERE run_id=?", runID)
	if row == nil {
		return 0
	}
	return int(asInt64(row["n"]))
}

func (v *Verifier) runJob(runID int64, round int, name, job string, args map[string]any, timeout time.Duration) map[string]any {
	cid := v.store.AddCheck(runID, round, name, "대기")
	v.engine.Bump()

	fullArgs := map[string]any{"run": runID, "round": round}
	for k, val := range args {
		fullArgs[k] = val
	}
	res := v.jobs.Run(job, fullArgs, timeout, func() {
		v.store.SetCheck(cid, map[string]any{"status": "진행", "started_at": NowISO()})
		v.engine.Bump()
	})
	status := "실패"
	if ok, _ := res["ok"].(bool); ok {
		status = "통과"
	}
	cols := map[string]any{
		"status":   status,
		"ended_at": NowISO(),
		"detail":   truncateText(fmt.Sprint(res["summary"]), 1500),
	}
	if lp, ok := res["log"].(string); ok && lp != "" {
		cols["log_path"] = lp
	}
	v.store.SetCheck(cid, cols)
	v.engine.Bump()
	return res
}

func (v *Verifier) skip(runID int64, round int, name, why string) {
	cid := v.store.AddCheck(runID, round, name, "건너뜀")
	v.store.SetCheck(cid, map[string]any{"detail": why})
}

func (v *Verifier) pipeline(runID int64, afterKind, actor string) {
	run := v.store.Run(runID)
	if run == nil || asString(run["status"]) != "진행" {
		return
	}
	stMap := v.jobs.Status()
	if ok, _ := stMap["configured"].(bool); !ok {
		return
	}
	turns := v.store.Turns(runID)
	step := 4
	for _, t := range turns {
		if asString(t["kind"]) == "추가" {
			step = 6
			break
		}
	}
	round := v.round(runID) + 1
	v.store.CloseOpenSteps(runID)
	v.store.OpenStep(runID, step, "검증", "")
	v.store.SetRun(runID, map[string]any{"phase": "확인 중"})
	v.store.Audit(actor, "실행 확인 시작", &runID, fmt.Sprintf("%d회차 · %s", round, afterKind))
	v.engine.Bump()

	diffs, _ := v.gitws.AllDiff()
	sig := make(map[string]string, len(diffs))
	for repo, txt := range diffs {
		sum := sha256.Sum256([]byte(txt))
		sig[repo] = hex.EncodeToString(sum[:])[:16]
	}
	state := v.loadState()
	spec := scenarioSpec(v.cfg.Scenarios, asString(run["scenario_id"]))
	failure := ""

	// 1) web-app
	if sig["web-app"] != state.Web {
		res := v.runJob(runID, round, "웹앱 빌드", "web-build", nil, 1200*time.Second)
		if ok, _ := res["ok"].(bool); ok {
			state.Web = sig["web-app"]
			state.WebRun = runID
			v.saveState(state)
		} else {
			failure = "웹앱 빌드 오류:\n" + fmt.Sprint(res["summary"])
		}
	} else {
		v.skip(runID, round, "웹앱 빌드", "이전 빌드와 같은 내용")
	}

	// 2) fineract backend
	if failure == "" {
		needBuild := sig["fineract"] != state.Backend
		if needBuild {
			res := v.runJob(runID, round, "백엔드 빌드", "backend-build", nil, 3000*time.Second)
			if ok, _ := res["ok"].(bool); !ok {
				failure = "백엔드 빌드 오류:\n" + fmt.Sprint(res["summary"])
			}
		} else {
			v.skip(runID, round, "백엔드 빌드", "이전 빌드와 같은 내용")
		}
		if failure == "" && (needBuild || state.DBDirty) {
			res := v.runJob(runID, round, "DB 초기화", "db-reset", map[string]any{"variant": "후"}, 300*time.Second)
			if ok, _ := res["ok"].(bool); ok {
				res = v.runJob(runID, round, "백엔드 기동", "backend-start", map[string]any{"variant": "후"}, 600*time.Second)
			}
			if ok, _ := res["ok"].(bool); ok {
				state.Backend = sig["fineract"]
				state.DBDirty = false
				state.BackendRun = runID
				v.saveState(state)
			} else {
				state.Backend = "unknown"
				v.saveState(state)
				failure = "백엔드 기동 오류(DB 변경 스크립트·설정 확인):\n" + fmt.Sprint(res["summary"])
			}
		} else if failure == "" {
			bk, _ := v.jobs.Status()["backend"].(map[string]any)
			if up, _ := bk["후"].(bool); !up {
				res := v.runJob(runID, round, "백엔드 기동", "backend-start", map[string]any{"variant": "후"}, 600*time.Second)
				if ok, _ := res["ok"].(bool); !ok {
					failure = "백엔드 기동 오류:\n" + fmt.Sprint(res["summary"])
				}
			}
		}
	}

	// 3) screenshots & 4) acceptance checks
	if failure == "" && spec != nil {
		screens, _ := spec["screens"].([]any)
		if len(screens) > 0 {
			bk, _ := v.jobs.Status()["backend"].(map[string]any)
			if up, _ := bk["전"].(bool); !up {
				v.runJob(runID, round, "기준(전) 백엔드 기동", "backend-start", map[string]any{"variant": "전"}, 600*time.Second)
			}
			res := v.runJob(runID, round, "화면 캡처", "shots", map[string]any{"screens": screens}, 900*time.Second)
			if shots, ok := res["shots"].([]any); ok {
				for _, item := range shots {
					if m, ok := item.(map[string]any); ok {
						v.store.AddShot(runID, round, fmt.Sprint(m["screen"]), fmt.Sprint(m["variant"]), fmt.Sprint(m["path"]))
					}
				}
			}
			if asserts, ok := res["asserts"].([]any); ok {
				for _, item := range asserts {
					if m, ok := item.(map[string]any); ok {
						st := "실패"
						if passed, _ := m["ok"].(bool); passed {
							st = "통과"
						}
						cid := v.store.AddCheck(runID, round, "화면 확인: "+fmt.Sprint(m["name"]), st)
						v.store.SetCheck(cid, map[string]any{"detail": fmt.Sprintf("%v · %v", m["screen"], m["detail"])})
					}
				}
			}
		} else {
			v.skip(runID, round, "화면 캡처", "요건에 지정된 확인 화면 없음")
		}

		checks, _ := spec["checks"].([]any)
		if len(checks) > 0 {
			for _, item := range checks {
				if m, ok := item.(map[string]any); ok {
					if meth, _ := m["method"].(string); meth != "" && meth != "GET" {
						state.DBDirty = true
						v.saveState(state)
						break
					}
				}
			}
			res := v.jobs.Run("accept", map[string]any{"run": runID, "round": round, "checks": checks}, 300*time.Second, nil)
			results, _ := res["results"].([]any)
			for _, item := range results {
				if m, ok := item.(map[string]any); ok {
					st := "실패"
					if passed, _ := m["ok"].(bool); passed {
						st = "통과"
					}
					cid := v.store.AddCheck(runID, round, "인수 확인: "+fmt.Sprint(m["name"]), st)
					v.store.SetCheck(cid, map[string]any{"detail": fmt.Sprint(m["detail"])})
				}
			}
			if len(results) == 0 {
				cid := v.store.AddCheck(runID, round, "인수 확인", "실패")
				v.store.SetCheck(cid, map[string]any{"detail": fmt.Sprint(res["summary"])})
			}
		}
	} else if failure == "" {
		v.skip(runID, round, "화면 캡처", "요건에 지정된 확인 화면 없음")
	}

	v.store.CloseOpenSteps(runID)
	retries := 0
	for _, t := range v.store.Turns(runID) {
		if asString(t["kind"]) == "자동 재시도" {
			retries++
		}
	}
	still := v.store.Run(runID)
	if still == nil || asString(still["status"]) != "진행" {
		return
	}
	if failure != "" && retries < v.cfg.MaxAutoRetry {
		_ = v.engine.ExtraPrompt(runID, truncateText(failure, 3000), "", true)
	} else {
		v.store.SetRun(runID, map[string]any{"phase": "확인 완료"})
	}
	v.engine.Bump()
}
