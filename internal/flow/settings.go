package flow

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Settings configures the AI-Coder flow UI/API server and worker paths.
type Settings struct {
	DataDir          string
	DBPath           string
	Artifacts        string
	ListenSock       string
	ListenTCP        string
	TmuxSock         string
	TmuxTarget       string
	Workspace        string
	SessionsDir      string
	AgentsMD         string
	Scenarios        string
	JobdSock         string
	Models           string
	PreviewSock      string
	VendorDir        string
	AdminUsers       map[string]bool
	Repos            []string
	PollSeconds      float64
	MaxAutoRetry     int
	MaxAnalysisRetry int
	MCPServers       []string
	DefaultModelName string
}

// LoadSettings reads flow configuration from CI_* and ADMIN_USERS environment variables.
func LoadSettings() Settings {
	dataDir := envOr("CI_FLOW_DATA", "/flowdata")
	admins := make(map[string]bool)
	for _, u := range strings.Split(os.Getenv("ADMIN_USERS"), ",") {
		u = strings.TrimSpace(u)
		if u != "" {
			admins[u] = true
		}
	}
	poll := 1.5
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("CI_FLOW_POLL")), 64); err == nil && v > 0 {
		poll = v
	}
	maxAuto := 2
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CI_FLOW_AUTO_RETRY"))); err == nil && v >= 0 {
		maxAuto = v
	}
	maxAnalysis := 1
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CI_FLOW_ANALYSIS_RETRY"))); err == nil && v >= 0 {
		maxAnalysis = v
	}
	mcpRaw := envOr("CI_MCP_SERVERS", "code-search,callgraph,impact")
	var mcps []string
	for _, s := range strings.Split(mcpRaw, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			mcps = append(mcps, s)
		}
	}
	return Settings{
		DataDir:          dataDir,
		DBPath:           filepath.Join(dataDir, "flow.db"),
		Artifacts:        filepath.Join(dataDir, "artifacts"),
		ListenSock:       envOr("CI_FLOW_SOCK", "/run/flow/flow.sock"),
		ListenTCP:        strings.TrimSpace(os.Getenv("CI_FLOW_LISTEN")),
		TmuxSock:         envOr("CI_TMUX_SOCK", "/run/tmux/codex.sock"),
		TmuxTarget:       envOr("CI_TMUX_TARGET", "codex"),
		Workspace:        envOr("CI_WORKSPACE", "/workspace"),
		SessionsDir:      envOr("CI_SESSIONS", "/sessions"),
		AgentsMD:         envOr("CI_AGENTS_MD", "/opt/ci/AGENTS.md"),
		Scenarios:        envOr("CI_SCENARIOS", "/etc/codeimpact/scenarios.yaml"),
		JobdSock:         envOr("CI_JOBD_SOCK", "/run/app/jobd.sock"),
		Models:           envOr("CI_MODELS", "/etc/codeimpact/models.yaml"),
		PreviewSock:      envOr("CI_PREVIEW_SOCK", "/run/app/preview.sock"),
		VendorDir:        envOr("CI_VENDOR_DIR", "/opt/ci/vendor"),
		AdminUsers:       admins,
		Repos:            []string{"web-app", "fineract"},
		PollSeconds:      poll,
		MaxAutoRetry:     maxAuto,
		MaxAnalysisRetry: maxAnalysis,
		MCPServers:       mcps,
		DefaultModelName: envOr("CI_MODEL_NAME", "Qwen3.8-27B"),
	}
}

func envOr(k, fallback string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return fallback
}
