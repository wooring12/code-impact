package flow

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var (
	safeCodexArgsRE = regexp.MustCompile(`^[\w .=:/@+-]*$`)
)

// TmuxCtl drives the shared Codex tmux session inside ci-agent.
type TmuxCtl struct {
	cfg Settings
}

func NewTmuxCtl(cfg Settings) *TmuxCtl {
	return &TmuxCtl{cfg: cfg}
}

func (t *TmuxCtl) tmux(input string, check bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	full := append([]string{"-S", t.cfg.TmuxSock}, args...)
	cmd := exec.CommandContext(ctx, "tmux", full...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	out, err := cmd.CombinedOutput()
	if check && err != nil {
		prefix := strings.Join(args[:min(2, len(args))], " ")
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("tmux %s: %s", prefix, msg)
	}
	return string(out), nil
}

func (t *TmuxCtl) Alive() bool {
	out, err := t.tmux("", true, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		return false
	}
	for _, s := range strings.Fields(out) {
		if s == t.cfg.TmuxTarget {
			return true
		}
	}
	return false
}

func (t *TmuxCtl) Screen(lines int) (string, error) {
	if lines <= 0 {
		lines = 60
	}
	return t.tmux("", true, "capture-pane", "-p", "-S", fmt.Sprintf("-%d", lines), "-t", t.cfg.TmuxTarget)
}

func (t *TmuxCtl) Ready(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s, err := t.Screen(40); err == nil {
			if strings.Contains(s, "Ask Codex") || strings.Contains(s, "for shortcuts") {
				return true
			}
		}
		time.Sleep(1 * time.Second)
	}
	return false
}

func (t *TmuxCtl) WaitMCP(timeout time.Duration) map[string]bool {
	want := t.cfg.MCPServers
	state := make(map[string]bool, len(want))
	for _, name := range want {
		state[name] = false
	}
	deadline := time.Now().Add(timeout)
	var asked time.Time
	for time.Now().Before(deadline) {
		if time.Since(asked) > 6*time.Second {
			_, _ = t.tmux("", false, "send-keys", "-t", t.cfg.TmuxTarget, "/mcp")
			time.Sleep(400 * time.Millisecond)
			_, _ = t.tmux("", false, "send-keys", "-t", t.cfg.TmuxTarget, "Enter")
			asked = time.Now()
		}
		time.Sleep(1 * time.Second)
		s, err := t.Screen(200)
		if err != nil {
			continue
		}
		allOK := true
		for _, name := range want {
			pat := regexp.MustCompile(regexp.QuoteMeta(name) + `: connected \(\d+ tools?\)`)
			if pat.MatchString(s) {
				state[name] = true
			}
			if !state[name] {
				allOK = false
			}
		}
		if allOK {
			break
		}
	}
	return state
}

func (t *TmuxCtl) RestartCodex(args string) error {
	if !safeCodexArgsRE.MatchString(args) {
		return fmt.Errorf("모델 실행 인자에 허용되지 않는 글자")
	}
	cmdLine := fmt.Sprintf("codex %s; exec bash", strings.TrimSpace(args))
	if _, err := t.tmux("", true, "respawn-window", "-k", "-t", t.cfg.TmuxTarget, "-c", "/workspace", cmdLine); err != nil {
		return err
	}
	if !t.Ready(60 * time.Second) {
		return fmt.Errorf("Codex 입력 대기 화면 미확인")
	}
	if len(t.cfg.MCPServers) > 0 {
		state := t.WaitMCP(90 * time.Second)
		var missing []string
		for _, name := range t.cfg.MCPServers {
			if !state[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("분석 도구(MCP) 연결 미확인: %s", strings.Join(missing, ", "))
		}
		time.Sleep(1500 * time.Millisecond)
	}
	return nil
}

func (t *TmuxCtl) SendPrompt(text string) error {
	if _, err := t.tmux(text, true, "load-buffer", "-b", "ci-prompt", "-"); err != nil {
		return err
	}
	if _, err := t.tmux("", true, "paste-buffer", "-p", "-d", "-b", "ci-prompt", "-t", t.cfg.TmuxTarget); err != nil {
		return err
	}
	time.Sleep(600 * time.Millisecond)
	_, err := t.tmux("", true, "send-keys", "-t", t.cfg.TmuxTarget, "Enter")
	return err
}

func (t *TmuxCtl) Interrupt() error {
	_, err := t.tmux("", true, "send-keys", "-t", t.cfg.TmuxTarget, "Escape")
	return err
}
