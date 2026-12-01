package jobd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	webDistRel      = "dist/web-app/browser"
	gradleLockTries = 4
	gradleLockWait  = 90 * time.Second
)

var (
	ansiRE       = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	webErrRE     = regexp.MustCompile(`\[ERROR\]|✘|error TS|NG\d{3,}|Error:`)
	backendErrRE = regexp.MustCompile(`error:|FAILED|What went wrong|warning: \[`)
	bootErrRE    = regexp.MustCompile(`ERROR|Exception|Caused by|APPLICATION FAILED`)
	npmErrRE     = regexp.MustCompile(`npm error`)
	baseHrefRE   = regexp.MustCompile(`<base\s+href="[^"]*"\s*/?>`)
)

// Config holds filesystem and socket configuration for jobd.
type Config struct {
	Sock        string
	PreviewSock string
	Workspace   string
	Baseline    string
	Artifacts   string
	PGHost      string
	PGPassword  string
	MaxWorkers  string
	LoginUser   string
	LoginPass   string
	ShotsScript string
	AfterWeb    int
	AfterAPI    int
	BeforeWeb   int
	BeforeAPI   int
}

// LoadConfig reads jobd configuration from CI_* and PG* environment variables.
func LoadConfig() Config {
	return Config{
		Sock:        envOr("CI_JOBD_SOCK", "/run/app/jobd.sock"),
		PreviewSock: envOr("CI_PREVIEW_SOCK", "/run/app/preview.sock"),
		Workspace:   envOr("CI_WORKSPACE", "/workspace"),
		Baseline:    envOr("CI_BASELINE", "/baseline"),
		Artifacts:   envOr("CI_ARTIFACTS", "/artifacts"),
		PGHost:      envOr("PGHOST", "ci-app-db"),
		PGPassword:  os.Getenv("PGPASSWORD"),
		MaxWorkers:  envOr("CI_GRADLE_WORKERS", "8"),
		LoginUser:   envOr("CI_APP_USER", "mifos"),
		LoginPass:   envOr("CI_APP_PASS", "password"),
		ShotsScript: envOr("CI_SHOTS_SCRIPT", "/opt/app/shots.cjs"),
		AfterWeb:    4300,
		AfterAPI:    8080,
		BeforeWeb:   4301,
		BeforeAPI:   8081,
	}
}

func envOr(k, fallback string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return fallback
}

type stackSpec struct {
	webPort int
	apiPort int
	db      string
	tenants string
	webDir  string
	jarDir  string
}

type jobRecord struct {
	ID        string         `json:"id"`
	Job       string         `json:"job"`
	State     string         `json:"state"`
	StartedAt string         `json:"started_at"`
	EndedAt   string         `json:"ended_at,omitempty"`
	Result    map[string]any `json:"result"`
}

// Daemon executes allowlisted build/db/backend/shots/accept jobs and serves stack previews.
type Daemon struct {
	cfg      Config
	stacks   map[string]stackSpec
	jobMu    sync.Mutex
	busy     bool
	stateMu  sync.Mutex
	jobs     map[string]*jobRecord
	backends map[string]*exec.Cmd
	seq      int
}

// NewDaemon initializes a jobd instance from Config.
func NewDaemon(cfg Config) *Daemon {
	return &Daemon{
		cfg: cfg,
		stacks: map[string]stackSpec{
			"후": {
				webPort: cfg.AfterWeb,
				apiPort: cfg.AfterAPI,
				db:      "fineract_default",
				tenants: "fineract_tenants",
				webDir:  filepath.Join(cfg.Workspace, "web-app", webDistRel),
				jarDir:  filepath.Join(cfg.Workspace, "fineract", "fineract-provider", "build", "libs"),
			},
			"전": {
				webPort: cfg.BeforeWeb,
				apiPort: cfg.BeforeAPI,
				db:      "fineract_default_before",
				tenants: "fineract_tenants_before",
				webDir:  filepath.Join(cfg.Baseline, "web-dist"),
				jarDir:  cfg.Baseline,
			},
		},
		jobs:     make(map[string]*jobRecord),
		backends: make(map[string]*exec.Cmd),
	}
}

func nowISO() string {
	return time.Now().Format("2006-01-02T15:04:05")
}

func (d *Daemon) logPath(args map[string]any, name string) string {
	run := "_stack"
	if v, ok := args["run"]; ok && v != nil {
		run = fmt.Sprintf("%v", v)
	}
	round := "0"
	if v, ok := args["round"]; ok && v != nil {
		round = fmt.Sprintf("%v", v)
	}
	dir := filepath.Join(d.cfg.Artifacts, run, "logs")
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, fmt.Sprintf("r%s-%s.log", round, name))
}

func (d *Daemon) relLog(p string, args map[string]any) string {
	run := "_stack"
	if v, ok := args["run"]; ok && v != nil {
		run = fmt.Sprintf("%v", v)
	}
	base := filepath.Join(d.cfg.Artifacts, run)
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return p
	}
	return rel
}

func runCmd(cmdArgs []string, cwd, logFile string, timeout time.Duration, extraEnv map[string]string) int {
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 1
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, "$ %s\n", strings.Join(cmdArgs, " "))

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Dir = cwd
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	env := os.Environ()
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(f, "\n[실행 오류: %v]\n", err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if ok := errorAsExit(err, &exitErr); ok {
			return exitErr.ExitCode()
		}
		return 1
	case <-time.After(timeout):
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_, _ = fmt.Fprintf(f, "\n[시간 초과 %d초]\n", int(timeout.Seconds()))
		<-done
		return 124
	}
}

func errorAsExit(err error, dst **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*dst = ee
		return true
	}
	return false
}

func errorLines(logFile string, rx *regexp.Regexp, limit, contextLines int) string {
	data, err := os.ReadFile(logFile)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	var out []string
	last := -10
	for i, line := range lines {
		if rx.MatchString(line) {
			start := max(i, last+1)
			end := min(len(lines), i+1+contextLines)
			for _, x := range lines[start:end] {
				out = append(out, ansiRE.ReplaceAllString(x, ""))
			}
			last = i + contextLines
			if len(out) >= limit {
				break
			}
		}
	}
	if len(out) > 0 {
		if len(out) > limit {
			out = out[:limit]
		}
		return strings.Join(out, "\n")
	}
	if len(lines) > 15 {
		lines = lines[len(lines)-15:]
	}
	return strings.Join(lines, "\n")
}

func (d *Daemon) psql(sqlStr, db string) (int, string) {
	if db == "" {
		db = "postgres"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "psql", "-h", d.cfg.PGHost, "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-Atc", sqlStr)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+d.cfg.PGPassword)
	out, err := cmd.CombinedOutput()
	if err != nil {
		code := 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return code, strings.TrimSpace(string(out))
	}
	return 0, strings.TrimSpace(string(out))
}

func (d *Daemon) httpReq(method, rawURL string, auth bool, timeout time.Duration, body any) (int, string) {
	var bodyReader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		bodyReader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Fineract-Platform-TenantId", "default")
	req.Header.Set("Content-Type", "application/json")
	if auth {
		creds := base64.StdEncoding.EncodeToString([]byte(d.cfg.LoginUser + ":" + d.cfg.LoginPass))
		req.Header.Set("Authorization", "Basic "+creds)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func (d *Daemon) findJar(variant string) string {
	st, ok := d.stacks[variant]
	if !ok {
		return ""
	}
	entries, err := os.ReadDir(st.jarDir)
	if err != nil {
		return ""
	}
	var best string
	var bestMod time.Time
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "fineract-provider") && strings.HasSuffix(name, ".jar") && !strings.Contains(name, "plain") {
			info, err := e.Info()
			if err != nil {
				continue
			}
			if best == "" || info.ModTime().After(bestMod) {
				best = filepath.Join(st.jarDir, name)
				bestMod = info.ModTime()
			}
		}
	}
	return best
}

func (d *Daemon) backendUp(variant string) bool {
	st, ok := d.stacks[variant]
	if !ok {
		return false
	}
	code, _ := d.httpReq(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/fineract-provider/actuator/health", st.apiPort), false, 4*time.Second, nil)
	return code == 200
}

// ---- jobs

func (d *Daemon) jobWebBuild(args map[string]any) map[string]any {
	logFile := d.logPath(args, "web-build")
	code := runCmd([]string{"npx", "ng", "build", "--configuration", "development"}, filepath.Join(d.cfg.Workspace, "web-app"), logFile, 900*time.Second, nil)
	ok := code == 0
	summary := "빌드 성공"
	if !ok {
		summary = errorLines(logFile, webErrRE, 30, 3)
	}
	return map[string]any{"ok": ok, "log": d.relLog(logFile, args), "summary": summary}
}

func (d *Daemon) jobBackendBuild(args map[string]any) map[string]any {
	logFile := d.logPath(args, "backend-build")
	waited := 0
	code := 1
	for attempt := 1; attempt <= gradleLockTries; attempt++ {
		var startOff int64
		if info, err := os.Stat(logFile); err == nil {
			startOff = info.Size()
		}
		code = runCmd([]string{"./gradlew", "--no-daemon", ":fineract-provider:bootJar", "-x", "test", "--max-workers", d.cfg.MaxWorkers},
			filepath.Join(d.cfg.Workspace, "fineract"), logFile, 2400*time.Second, nil)
		if code == 0 || attempt == gradleLockTries {
			break
		}
		f, err := os.Open(logFile)
		if err != nil {
			break
		}
		_, _ = f.Seek(startOff, io.SeekStart)
		tailBytes, _ := io.ReadAll(f)
		_ = f.Close()
		tail := string(tailBytes)
		if !strings.Contains(tail, "Timeout waiting to lock") && !strings.Contains(tail, "Could not create service of type") {
			break
		}
		if lf, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = fmt.Fprintf(lf, "\n[Gradle 잠금 충돌 — 90초 뒤 다시 빌드 %d/%d]\n", attempt, gradleLockTries-1)
			_ = lf.Close()
		}
		waited++
		time.Sleep(gradleLockWait)
	}
	ok := code == 0 && d.findJar("후") != ""
	note := ""
	if waited > 0 {
		note = fmt.Sprintf(" (Gradle 잠금 충돌로 %d회 다시 빌드)", waited)
	}
	summary := "빌드 성공" + note
	if !ok {
		summary = errorLines(logFile, backendErrRE, 30, 3) + note
	}
	return map[string]any{"ok": ok, "log": d.relLog(logFile, args), "summary": summary}
}

func (d *Daemon) jobBackendStop(args map[string]any) map[string]any {
	variant := "후"
	if v, ok := args["variant"].(string); ok && v != "" {
		variant = v
	}
	d.stateMu.Lock()
	cmd := d.backends[variant]
	delete(d.backends, variant)
	d.stateMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(40 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	return map[string]any{"ok": true, "summary": "중지"}
}

func (d *Daemon) jobBackendStart(args map[string]any) map[string]any {
	variant := "후"
	if v, ok := args["variant"].(string); ok && v != "" {
		variant = v
	}
	st, ok := d.stacks[variant]
	if !ok {
		return map[string]any{"ok": false, "summary": "알 수 없는 스택: " + variant}
	}
	d.jobBackendStop(map[string]any{"variant": variant})
	jar := d.findJar(variant)
	if jar == "" {
		return map[string]any{"ok": false, "summary": "실행 파일(jar) 없음 — 빌드 필요"}
	}
	tag := "after"
	if variant == "전" {
		tag = "before"
	}
	logFile := d.logPath(args, "backend-"+tag)
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return map[string]any{"ok": false, "summary": err.Error()}
	}
	_, _ = fmt.Fprintf(lf, "$ java -jar %s\n", jar)

	cmd := exec.Command("java", "-Xmx3g", "-jar", jar)
	cmd.Dir = "/tmp"
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	extra := map[string]string{
		"FINERACT_NODE_ID":                         "1",
		"FINERACT_HIKARI_DRIVER_SOURCE_CLASS_NAME": "org.postgresql.Driver",
		"FINERACT_HIKARI_JDBC_URL":                 fmt.Sprintf("jdbc:postgresql://%s:5432/%s", d.cfg.PGHost, st.tenants),
		"FINERACT_HIKARI_USERNAME":                 "postgres",
		"FINERACT_HIKARI_PASSWORD":                 d.cfg.PGPassword,
		"FINERACT_DEFAULT_TENANTDB_HOSTNAME":       d.cfg.PGHost,
		"FINERACT_DEFAULT_TENANTDB_PORT":           "5432",
		"FINERACT_DEFAULT_TENANTDB_UID":            "postgres",
		"FINERACT_DEFAULT_TENANTDB_PWD":            d.cfg.PGPassword,
		"FINERACT_DEFAULT_TENANTDB_CONN_PARAMS":    "",
		"FINERACT_DEFAULT_TENANTDB_NAME":           st.db,
		"FINERACT_DEFAULT_TENANTDB_IDENTIFIER":     "default",
		"FINERACT_DEFAULT_TENANTDB_TIMEZONE":       "Asia/Seoul",
		"FINERACT_SERVER_SSL_ENABLED":              "false",
		"FINERACT_SERVER_PORT":                     strconv.Itoa(st.apiPort),
		"TZ":                                       "UTC",
	}
	env := os.Environ()
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return map[string]any{"ok": false, "log": d.relLog(logFile, args), "summary": err.Error()}
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
		_ = lf.Close()
	}()
	d.stateMu.Lock()
	d.backends[variant] = cmd
	d.stateMu.Unlock()

	timeoutSec := 420
	if v, ok := args["timeout"].(float64); ok && v > 0 {
		timeoutSec = int(v)
	}
	t0 := time.Now()
	for time.Since(t0) < time.Duration(timeoutSec)*time.Second {
		select {
		case <-waitCh:
			return map[string]any{
				"ok":      false,
				"log":     d.relLog(logFile, args),
				"summary": "기동 중 종료\n" + errorLines(logFile, bootErrRE, 30, 2),
			}
		default:
		}
		if d.backendUp(variant) {
			return map[string]any{
				"ok":      true,
				"log":     d.relLog(logFile, args),
				"summary": fmt.Sprintf("기동 완료 %d초", int(time.Since(t0).Seconds())),
			}
		}
		time.Sleep(3 * time.Second)
	}
	return map[string]any{
		"ok":      false,
		"log":     d.relLog(logFile, args),
		"summary": "기동 시간 초과\n" + errorLines(logFile, bootErrRE, 20, 2),
	}
}

func (d *Daemon) jobDBReset(args map[string]any) map[string]any {
	variant := "후"
	if v, ok := args["variant"].(string); ok && v != "" {
		variant = v
	}
	st, ok := d.stacks[variant]
	if !ok {
		return map[string]any{"ok": false, "summary": "알 수 없는 스택: " + variant}
	}
	d.jobBackendStop(map[string]any{"variant": variant})
	stmts := []string{
		fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, st.db),
		fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE fineract_seed`, st.db),
		fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, st.tenants),
		fmt.Sprintf(`CREATE DATABASE "%s"`, st.tenants),
	}
	for _, sqlStr := range stmts {
		code, text := d.psql(sqlStr, "postgres")
		if code != 0 {
			if len(text) > 300 {
				text = text[:300]
			}
			return map[string]any{"ok": false, "summary": "DB 초기화 실패: " + text}
		}
	}
	return map[string]any{"ok": true, "summary": st.db + " 복원(시드 복사)"}
}

func (d *Daemon) jobPrepareBaseline(args map[string]any) map[string]any {
	heads := make(map[string]string)
	for _, repo := range []string{"web-app", "fineract"} {
		repoDir := filepath.Join(d.cfg.Workspace, repo)
		stOut, _ := exec.Command("git", "-C", repoDir, "status", "--porcelain").Output()
		if strings.TrimSpace(string(stOut)) != "" {
			return map[string]any{"ok": false, "summary": repo + " 작업본에 변경분 있음 — 초기화 후 실행"}
		}
		hOut, _ := exec.Command("git", "-C", repoDir, "rev-parse", "--short", "HEAD").Output()
		heads[repo] = strings.TrimSpace(string(hOut))
	}

	var steps []string
	if _, err := os.Stat(filepath.Join(d.cfg.Workspace, "web-app", "node_modules")); err != nil {
		logFile := d.logPath(args, "npm-ci")
		if runCmd([]string{"npm", "ci", "--no-audit", "--no-fund"}, filepath.Join(d.cfg.Workspace, "web-app"), logFile, 1800*time.Second, nil) != 0 {
			return map[string]any{"ok": false, "log": d.relLog(logFile, args), "summary": "npm ci 실패\n" + errorLines(logFile, npmErrRE, 20, 1)}
		}
	}
	r := d.jobWebBuild(args)
	steps = append(steps, "웹앱 빌드: "+truncate(fmt.Sprint(r["summary"]), 80))
	if ok, _ := r["ok"].(bool); !ok {
		return map[string]any{"ok": false, "summary": strings.Join(steps, "\n"), "log": r["log"]}
	}
	webDest := filepath.Join(d.cfg.Baseline, "web-dist")
	_ = os.RemoveAll(webDest)
	if err := copyDir(d.stacks["후"].webDir, webDest); err != nil {
		return map[string]any{"ok": false, "summary": "web-dist 복사 실패: " + err.Error()}
	}

	r = d.jobBackendBuild(args)
	steps = append(steps, "백엔드 빌드: "+truncate(fmt.Sprint(r["summary"]), 80))
	if ok, _ := r["ok"].(bool); !ok {
		return map[string]any{"ok": false, "summary": strings.Join(steps, "\n"), "log": r["log"]}
	}
	if entries, err := os.ReadDir(d.cfg.Baseline); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".jar") {
				_ = os.Remove(filepath.Join(d.cfg.Baseline, e.Name()))
			}
		}
	}
	jar := d.findJar("후")
	if err := copyFile(jar, filepath.Join(d.cfg.Baseline, filepath.Base(jar))); err != nil {
		return map[string]any{"ok": false, "summary": "jar 복사 실패: " + err.Error()}
	}

	for _, variant := range []string{"전", "후"} {
		r = d.jobDBReset(map[string]any{"variant": variant})
		if ok, _ := r["ok"].(bool); ok {
			startArgs := map[string]any{"variant": variant}
			for k, v := range args {
				startArgs[k] = v
			}
			r = d.jobBackendStart(startArgs)
		}
		steps = append(steps, variant+" 스택: "+truncate(fmt.Sprint(r["summary"]), 120))
		if ok, _ := r["ok"].(bool); !ok {
			return map[string]any{"ok": false, "summary": strings.Join(steps, "\n"), "log": r["log"]}
		}
	}
	metaRaw, _ := json.Marshal(map[string]any{"heads": heads, "prepared_at": nowISO()})
	_ = os.WriteFile(filepath.Join(d.cfg.Baseline, "baseline.json"), metaRaw, 0o644)
	return map[string]any{"ok": true, "summary": strings.Join(steps, "\n"), "heads": heads}
}

func (d *Daemon) jobShots(args map[string]any) map[string]any {
	runStr := fmt.Sprintf("%v", args["run"])
	roundStr := "0"
	if v, ok := args["round"]; ok && v != nil {
		roundStr = fmt.Sprintf("%v", v)
	}
	outDir := filepath.Join(d.cfg.Artifacts, runStr, "shots-r"+roundStr)
	_ = os.MkdirAll(outDir, 0o755)

	variantNames := []string{"전", "후"}
	if rawVars, ok := args["variants"].([]any); ok && len(rawVars) > 0 {
		variantNames = nil
		for _, v := range rawVars {
			variantNames = append(variantNames, fmt.Sprint(v))
		}
	}
	variants := make(map[string]any)
	for _, v := range variantNames {
		if st, ok := d.stacks[v]; ok {
			variants[v] = map[string]string{
				"web": fmt.Sprintf("http://127.0.0.1:%d", st.webPort),
				"api": fmt.Sprintf("http://127.0.0.1:%d", st.apiPort),
			}
		}
	}
	lang := "ko-KO"
	if v, ok := args["lang"].(string); ok && v != "" {
		lang = v
	}
	spec := map[string]any{
		"outDir":   outDir,
		"lang":     lang,
		"login":    map[string]string{"user": d.cfg.LoginUser, "pass": d.cfg.LoginPass},
		"variants": variants,
		"screens":  args["screens"],
	}
	specPath := filepath.Join(outDir, "spec.json")
	specRaw, _ := json.Marshal(spec)
	_ = os.WriteFile(specPath, specRaw, 0o644)

	logFile := d.logPath(args, "shots")
	code := runCmd([]string{"node", d.cfg.ShotsScript, specPath}, "/tmp", logFile, 600*time.Second, nil)
	result := map[string]any{"shots": []any{}, "asserts": []any{}, "errors": []any{"캡처 결과 파일 없음"}}
	if raw, err := os.ReadFile(filepath.Join(outDir, "shots.json")); err == nil {
		_ = json.Unmarshal(raw, &result)
	}
	if shots, ok := result["shots"].([]any); ok {
		for _, item := range shots {
			if m, ok := item.(map[string]any); ok {
				m["path"] = filepath.Join("shots-r"+roundStr, fmt.Sprint(m["file"]))
			}
		}
	}
	errs, _ := result["errors"].([]any)
	ok := code == 0 && len(errs) == 0
	summary := "캡처 완료"
	if !ok {
		var errMsgs []string
		for _, e := range errs {
			errMsgs = append(errMsgs, fmt.Sprint(e))
		}
		summary = truncate(strings.Join(errMsgs, "; "), 400)
		if summary == "" {
			summary = "캡처 실패"
		}
	}
	out := map[string]any{"ok": ok, "log": d.relLog(logFile, args), "summary": summary}
	for k, v := range result {
		out[k] = v
	}
	return out
}

func digJSON(obj any, path string) any {
	cur := obj
	for _, part := range strings.Split(path, ".") {
		switch v := cur.(type) {
		case []any:
			idx, err := strconv.Atoi(part)
			if err != nil || idx < 0 || idx >= len(v) {
				return nil
			}
			cur = v[idx]
		case map[string]any:
			cur = v[part]
		default:
			return nil
		}
	}
	return cur
}

func (d *Daemon) jobAccept(args map[string]any) map[string]any {
	apiBase := fmt.Sprintf("http://127.0.0.1:%d/fineract-provider/api/v1", d.stacks["후"].apiPort)
	var checks []map[string]any
	if rawChecks, ok := args["checks"].([]any); ok {
		for _, item := range rawChecks {
			if m, ok := item.(map[string]any); ok {
				checks = append(checks, m)
			}
		}
	}

	results := make([]map[string]any, 0, len(checks))
	passedCount := 0
	for _, c := range checks {
		name := fmt.Sprint(c["name"])
		if name == "<nil>" || name == "" {
			name = fmt.Sprint(c["type"])
		}
		ok := false
		detail := ""
		ctype := fmt.Sprint(c["type"])
		if ctype == "db_column" {
			tbl, col := fmt.Sprint(c["table"]), fmt.Sprint(c["column"])
			code, text := d.psql(
				fmt.Sprintf("SELECT count(*) FROM information_schema.columns WHERE table_name='%s' AND column_name='%s'", tbl, col),
				d.stacks["후"].db,
			)
			ok = code == 0 && strings.TrimSpace(text) == "1"
			stateWord := "없음"
			if strings.TrimSpace(text) == "1" {
				stateWord = "있음"
			}
			detail = fmt.Sprintf("%s.%s %s", tbl, col, stateWord)
		} else if ctype == "api" {
			method := "GET"
			if m, has := c["method"].(string); has && m != "" {
				method = m
			}
			path := fmt.Sprint(c["path"])
			code, text := d.httpReq(method, apiBase+path, true, 30*time.Second, c["body"])
			detail = fmt.Sprintf("%s %s → %d", method, path, code)
			if wantStatus, hasStatus := c["status"].(float64); hasStatus {
				ok = code == int(wantStatus)
			} else {
				ok = code >= 200 && code < 300
			}
			if ok {
				if jhas, has := c["json_has"].(string); has && jhas != "" {
					var parsed any
					if err := json.Unmarshal([]byte(text), &parsed); err != nil {
						ok = false
						detail += ", 응답이 JSON 아님"
					} else {
						found := digJSON(parsed, jhas) != nil
						if !found {
							if m, isMap := parsed.(map[string]any); isMap {
								_, found = m[jhas]
							}
						}
						ok = found
						word := "없음"
						if found {
							word = "있음"
						}
						detail += fmt.Sprintf(", 항목 %s %s", jhas, word)
					}
				}
			}
			if ok {
				if jeq, has := c["json_equals"].(map[string]any); has && len(jeq) > 0 {
					var parsed any
					if err := json.Unmarshal([]byte(text), &parsed); err != nil {
						ok = false
						detail += ", 응답이 JSON 아님"
					} else {
						for key, want := range jeq {
							got := digJSON(parsed, key)
							same := fmt.Sprintf("%v", got) == fmt.Sprintf("%v", want)
							if gf, gok := got.(float64); gok {
								if wf, wok := want.(float64); wok {
									same = gf == wf
								}
							}
							ok = ok && same
							if same {
								detail += fmt.Sprintf(", %s=%v", key, got)
							} else {
								detail += fmt.Sprintf(", %s=%v (기대 %v)", key, got, want)
							}
						}
					}
				}
			}
			if bhas, has := c["body_has"].(string); has && bhas != "" {
				hasSub := strings.Contains(text, bhas)
				ok = ok && hasSub
				word := "없음"
				if hasSub {
					word = "있음"
				}
				detail += fmt.Sprintf(", 응답 문구 %s %s", bhas, word)
			}
			if !ok {
				detail += " · 응답: " + truncate(text, 160)
			}
		}
		if ok {
			passedCount++
		}
		results = append(results, map[string]any{"name": name, "ok": ok, "detail": detail})
	}
	return map[string]any{
		"ok":      passedCount == len(results),
		"summary": fmt.Sprintf("%d/%d 통과", passedCount, len(results)),
		"results": results,
	}
}

func (d *Daemon) Status() map[string]any {
	var baseline any
	if raw, err := os.ReadFile(filepath.Join(d.cfg.Baseline, "baseline.json")); err == nil {
		_ = json.Unmarshal(raw, &baseline)
	}
	d.stateMu.Lock()
	var running map[string]any
	for _, j := range d.jobs {
		if j.State == "running" {
			running = map[string]any{"id": j.ID, "job": j.Job, "started_at": j.StartedAt}
			break
		}
	}
	d.stateMu.Unlock()

	_, pvErr := os.Stat(d.cfg.PreviewSock)
	webReady := make(map[string]bool)
	backendReady := make(map[string]bool)
	for v, st := range d.stacks {
		_, err := os.Stat(filepath.Join(st.webDir, "index.html"))
		webReady[v] = err == nil
		backendReady[v] = d.backendUp(v)
	}
	return map[string]any{
		"configured": true,
		"baseline":   baseline,
		"backend":    backendReady,
		"web":        webReady,
		"running":    running,
		"preview":    map[string]any{"ready": pvErr == nil, "login": map[string]string{"user": d.cfg.LoginUser, "pass": d.cfg.LoginPass}},
	}
}

// StartJob dispatches an allowlisted job under a single-flight lock.
func (d *Daemon) StartJob(name string, args map[string]any) (map[string]any, int) {
	handlers := map[string]func(map[string]any) map[string]any{
		"web-build":        d.jobWebBuild,
		"backend-build":    d.jobBackendBuild,
		"backend-start":    d.jobBackendStart,
		"backend-stop":     d.jobBackendStop,
		"db-reset":         d.jobDBReset,
		"prepare-baseline": d.jobPrepareBaseline,
		"shots":            d.jobShots,
		"accept":           d.jobAccept,
	}
	fn, ok := handlers[name]
	if !ok {
		return map[string]any{"error": "허용되지 않은 작업: " + name}, http.StatusConflict
	}
	if !d.jobMu.TryLock() {
		return map[string]any{"error": "다른 작업 실행 중"}, http.StatusConflict
	}

	d.stateMu.Lock()
	d.seq++
	id := fmt.Sprintf("j%d", d.seq)
	rec := &jobRecord{ID: id, Job: name, State: "running", StartedAt: nowISO()}
	d.jobs[id] = rec
	if len(d.jobs) > 50 {
		var keys []string
		for k := range d.jobs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[:len(keys)-50] {
			delete(d.jobs, k)
		}
	}
	d.stateMu.Unlock()

	go func() {
		defer d.jobMu.Unlock()
		res := fn(args)
		d.stateMu.Lock()
		rec.Result = res
		rec.State = "done"
		rec.EndedAt = nowISO()
		d.stateMu.Unlock()
	}()
	return map[string]any{"id": id}, http.StatusOK
}

// APIHandler serves the jobd control REST API (/status, /jobs, /jobs/{id}).
func (d *Daemon) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, d.Status())
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		d.stateMu.Lock()
		j, ok := d.jobs[id]
		var copyRec jobRecord
		if ok {
			copyRec = *j
		}
		d.stateMu.Unlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "작업 없음"})
			return
		}
		writeJSON(w, http.StatusOK, copyRec)
	})
	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = r.Body.Close()
		var req struct {
			Job  string         `json:"job"`
			Args map[string]any `json:"args"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Args == nil {
			req.Args = map[string]any{}
		}
		res, code := d.StartJob(req.Job, req.Args)
		writeJSON(w, code, res)
	})
	return mux
}

// PreviewHandler serves before/after web assets and proxies backend API calls.
func (d *Daemon) PreviewHandler() http.Handler {
	loginJSON, _ := json.Marshal(map[string]string{"username": d.cfg.LoginUser, "password": d.cfg.LoginPass})
	previewHead := strings.ReplaceAll(previewHeadTemplate, "__LOGIN__", string(loginJSON))
	slugs := map[string]string{"before": "전", "after": "후"}
	proxyClient := &http.Client{Timeout: 120 * time.Second}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		slug, rest, hasRest := strings.Cut(trimmed, "/")
		variant, ok := slugs[slug]
		if !ok || !hasRest {
			writePlain(w, http.StatusNotFound, "경로 없음")
			return
		}
		if strings.HasPrefix(rest, "fineract-provider/") {
			q := ""
			if r.URL.RawQuery != "" {
				q = "?" + r.URL.RawQuery
			}
			d.proxyAPI(w, r, proxyClient, variant, "/"+rest+q)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writePlain(w, http.StatusMethodNotAllowed, "허용되지 않은 요청")
			return
		}
		if rest == "assets/env.js" {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(previewEnvJS))
			}
			return
		}
		d.servePreviewStatic(w, r, variant, rest, previewHead)
	})
}

func (d *Daemon) servePreviewStatic(w http.ResponseWriter, r *http.Request, variant, rest, previewHead string) {
	root, err := filepath.Abs(d.stacks[variant].webDir)
	if err != nil {
		writePlain(w, http.StatusNotFound, "파일 없음")
		return
	}
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = realRoot
	}
	if rest == "" {
		rest = "index.html"
	}
	candidate := filepath.Join(root, filepath.FromSlash(rest))
	full, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		writePlain(w, http.StatusNotFound, "파일 없음")
		return
	}
	relPath, err := filepath.Rel(root, full)
	if err != nil || relPath == "." || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		writePlain(w, http.StatusNotFound, "파일 없음")
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		writePlain(w, http.StatusNotFound, "파일 없음")
		return
	}
	if filepath.Base(full) == "index.html" {
		raw, err := os.ReadFile(full)
		if err != nil {
			writePlain(w, http.StatusNotFound, "파일 없음")
			return
		}
		html := string(raw)
		if baseHrefRE.MatchString(html) {
			html = baseHrefRE.ReplaceAllString(html, `<base href="./"/>`+previewHead)
		} else {
			html = strings.Replace(html, "<head>", `<head><base href="./"/>`+previewHead, 1)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(html))
		}
		return
	}

	modified := info.ModTime().UTC().Format(http.TimeFormat)
	ctype := mime.TypeByExtension(filepath.Ext(full))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	if strings.HasSuffix(full, ".js") || strings.HasSuffix(full, ".mjs") {
		ctype = "application/javascript; charset=utf-8"
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Last-Modified", modified)
	if r.Header.Get("If-Modified-Since") == modified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, err := os.ReadFile(full)
	if err != nil {
		writePlain(w, http.StatusNotFound, "파일 없음")
		return
	}
	if len(data) > 1024 && isGzippable(ctype) && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, 3)
		_, _ = gz.Write(data)
		_ = gz.Close()
		data = buf.Bytes()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (d *Daemon) proxyAPI(w http.ResponseWriter, r *http.Request, client *http.Client, variant, reqPath string) {
	var bodyReader io.Reader
	if r.Body != nil {
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
	}
	target := fmt.Sprintf("http://127.0.0.1:%d%s", d.stacks[variant].apiPort, reqPath)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"defaultUserMessage": "요청 생성 실패"})
		return
	}
	for k, vals := range r.Header {
		if isHopHeader(k) || strings.EqualFold(k, "content-length") {
			continue
		}
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"defaultUserMessage": fmt.Sprintf("수정 %s 백엔드 연결 불가", variant),
			"developerMessage":   truncate(err.Error(), 200),
		})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	for k, vals := range resp.Header {
		if isHopHeader(k) || strings.EqualFold(k, "content-length") || strings.EqualFold(k, "www-authenticate") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// Serve starts static file servers, boot recovery, preview Unix socket, and main jobd Unix socket.
func (d *Daemon) Serve(ctx context.Context) error {
	for v, st := range d.stacks {
		_ = os.MkdirAll(st.webDir, 0o755)
		dir := st.webDir
		addr := fmt.Sprintf("127.0.0.1:%d", st.webPort)
		fs := http.FileServer(http.Dir(dir))
		srv := &http.Server{
			Addr: addr,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				fs.ServeHTTP(w, r)
			}),
		}
		go func(name string, s *http.Server) {
			_ = s.ListenAndServe()
		}(v, srv)
	}

	go d.bootBackends()

	// Preview Unix socket
	if err := os.MkdirAll(filepath.Dir(d.cfg.PreviewSock), 0o755); err != nil {
		return err
	}
	_ = os.Remove(d.cfg.PreviewSock)
	pvLn, err := net.Listen("unix", d.cfg.PreviewSock)
	if err != nil {
		return err
	}
	go func() {
		_ = (&http.Server{Handler: d.PreviewHandler()}).Serve(pvLn)
	}()

	// Main jobd Unix socket
	if err := os.MkdirAll(filepath.Dir(d.cfg.Sock), 0o755); err != nil {
		return err
	}
	_ = os.Remove(d.cfg.Sock)
	syscall.Umask(0o077)
	ln, err := net.Listen("unix", d.cfg.Sock)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: d.APIHandler()}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
		_ = pvLn.Close()
	}()
	return srv.Serve(ln)
}

func (d *Daemon) bootBackends() {
	for _, variant := range []string{"전", "후"} {
		if variant == "전" {
			if _, err := os.Stat(filepath.Join(d.cfg.Baseline, "baseline.json")); err != nil {
				continue
			}
		}
		if d.findJar(variant) == "" {
			continue
		}
		var jobID string
		for {
			res, _ := d.StartJob("backend-start", map[string]any{"variant": variant})
			if id, ok := res["id"].(string); ok {
				jobID = id
				break
			}
			time.Sleep(3 * time.Second)
		}
		for {
			d.stateMu.Lock()
			st := ""
			if j, ok := d.jobs[jobID]; ok {
				st = j.State
			}
			d.stateMu.Unlock()
			if st != "running" {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	data, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func writePlain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(msg))
}

func isHopHeader(k string) bool {
	switch strings.ToLower(k) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade", "host":
		return true
	}
	return false
}

func isGzippable(ctype string) bool {
	return strings.HasPrefix(ctype, "text/") ||
		strings.HasPrefix(ctype, "application/javascript") ||
		strings.HasPrefix(ctype, "application/json") ||
		strings.HasPrefix(ctype, "image/svg+xml")
}

func truncate(s string, maxLen int) string {
	count := 0
	for i := range s {
		if count == maxLen {
			return s[:i]
		}
		count++
	}
	return s
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, in)
	return err
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		return copyFile(p, target)
	})
}

const previewHeadTemplate = `<script>(function () {
  var base = location.pathname.replace(/[^/]*$/, ''), ns = 'pv:' + base + ':';
  var P = Storage.prototype, g = P.getItem, s = P.setItem, r = P.removeItem;
  P.getItem = function (k) { return g.call(this, ns + k); };
  P.setItem = function (k, v) { return s.call(this, ns + k, v); };
  P.removeItem = function (k) { return r.call(this, ns + k); };
  P.clear = function () { for (var i = this.length - 1; i >= 0; i--) { var k = this.key(i); if (k && k.indexOf(ns) === 0) r.call(this, k); } };
  function fix(u) { return typeof u === 'string' && u.indexOf('/assets/') === 0 ? base + u.slice(1) : u; }
  var open = XMLHttpRequest.prototype.open;
  XMLHttpRequest.prototype.open = function () { arguments[1] = fix(arguments[1]); return open.apply(this, arguments); };
  var f = window.fetch;
  if (f) window.fetch = function (u, o) { return f.call(this, fix(u), o); };
  try {
    if (!sessionStorage.getItem('mifosXCredentials') && !localStorage.getItem('mifosXCredentials')) {
      var x = new XMLHttpRequest();
      open.call(x, 'POST', base + 'fineract-provider/api/v1/authentication', false);
      x.setRequestHeader('Content-Type', 'application/json');
      x.setRequestHeader('Fineract-Platform-TenantId', 'default');
      x.send(JSON.stringify(__LOGIN__));
      if (x.status === 200) { var c = JSON.parse(x.responseText); c.rememberMe = false; sessionStorage.setItem('mifosXCredentials', JSON.stringify(c)); }
    }
  } catch (e) {}
})();</script>`

const previewEnvJS = `(function (w) { w.env = w.env || {};
  var base = w.location.origin + w.location.pathname.replace(/\/[^\/]*$/, '');
  w.env.fineractApiUrls = base; w.env.fineractApiUrl = base;
  w.env.apiProvider = '/fineract-provider/api'; w.env.apiVersion = '/v1';
  w.env.fineractPlatformTenantId = 'default'; w.env.fineractPlatformTenantIds = 'default';
  w.env.defaultLanguage = 'ko-KO'; w.env.supportedLanguages = 'ko-KO,en-US';
  w.env.sessionIdleTimeout = '0';
})(window);
`
