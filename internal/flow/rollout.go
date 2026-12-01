package flow

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	rolloutPathRE = regexp.MustCompile(`(?:/workspace/|/src/)?((?:web-app|fineract)/[\w./@$+-]+\.(?:java|ts|html|scss|css|xml|json|sql|properties|yml|yaml|md))`)
	filesHeadRE   = regexp.MustCompile(`수정\s*대상\s*파일`)
	fileLineRE    = regexp.MustCompile(`(?i)[-*•\d.)\s]*` + "`?" + `[\[(]*\s*(web-app|fineract)\s*[:/]\s*([\w./@$+-]+\.[A-Za-z0-9]+)[` + "`" + `\])]*\s*(?:[-–—:(\[]\s*)?(신규|수정|삭제|new|modify|create)?`)
)

// Marker returns the prompt tag binding a Codex rollout file to a run ID.
func Marker(runID int64) string {
	return fmt.Sprintf("[AI-Coder 실행 #%d", runID)
}

// FindSession locates the most recent rollout-*.jsonl file containing the run marker.
func FindSession(sessionsDir string, runID int64, sinceEpoch float64) string {
	mark := Marker(runID)
	type candidate struct {
		path  string
		mtime int64
	}
	var cands []candidate
	_ = filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") {
			info, err := d.Info()
			if err != nil {
				return nil
			}
			mt := info.ModTime().Unix()
			if float64(mt) >= sinceEpoch-5 {
				cands = append(cands, candidate{path: p, mtime: mt})
			}
		}
		return nil
	})
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime > cands[j].mtime })
	for _, c := range cands {
		raw, err := os.ReadFile(c.path)
		if err != nil {
			continue
		}
		if strings.Contains(string(raw), mark) && strings.Contains(string(raw), `"UserMessage"`) {
			return c.path
		}
	}
	return ""
}

// SessionMeta reads first-line metadata from a Codex rollout file.
func SessionMeta(path string) map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return map[string]any{}
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return map[string]any{}
	}
	var d map[string]any
	if json.Unmarshal(line, &d) != nil {
		return map[string]any{}
	}
	p, _ := d["payload"].(map[string]any)
	if p == nil {
		return map[string]any{}
	}
	return map[string]any{
		"session_id":     p["id"],
		"cli_version":    p["cli_version"],
		"originator":     p["originator"],
		"model_provider": p["model_provider"],
		"cwd":            p["cwd"],
	}
}

// ReadNew reads complete JSONL lines from byte offset pos and returns the new offset.
func ReadNew(path string, pos int64) ([]map[string]any, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, pos, err
	}
	defer func() { _ = f.Close() }()
	if pos > 0 {
		if _, err := f.Seek(pos, io.SeekStart); err != nil {
			return nil, pos, err
		}
	}
	reader := bufio.NewReader(f)
	var out []map[string]any
	curPos := pos
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 || line[len(line)-1] != '\n' {
			break
		}
		curPos += int64(len(line))
		var obj map[string]any
		if json.Unmarshal(bytes.TrimSpace(line), &obj) == nil && obj != nil {
			out = append(out, obj)
		}
		if err != nil {
			break
		}
	}
	return out, curPos, nil
}

func extractContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return ""
}

func collectQNames(obj any, out *[]string, limit int) {
	if len(*out) >= limit {
		return
	}
	switch v := obj.(type) {
	case map[string]any:
		if q, ok := v["qname"].(string); ok {
			*out = append(*out, q)
		}
		for _, val := range v {
			collectQNames(val, out, limit)
		}
	case []any:
		for _, val := range v {
			collectQNames(val, out, limit)
		}
	}
}

// Normalize converts a raw rollout JSONL record into a flow UI event.
func Normalize(d map[string]any) map[string]any {
	p, _ := d["payload"].(map[string]any)
	if p == nil {
		p = map[string]any{}
	}
	ts := d["timestamp"]
	typ, _ := d["type"].(string)
	ptype, _ := p["type"].(string)
	ordinal := d["ordinal"]

	if typ == "event_msg" && ptype == "task_started" {
		return map[string]any{"ts": ts, "ordinal": ordinal, "kind": "turn_start", "turn_id": p["turn_id"]}
	}
	if typ == "event_msg" && ptype == "task_complete" {
		ans, _ := p["last_agent_message"].(string)
		return map[string]any{
			"ts": ts, "ordinal": ordinal, "kind": "turn_end",
			"turn_id": p["turn_id"], "answer": ans, "duration_ms": p["duration_ms"],
		}
	}
	if typ == "event_msg" && ptype == "token_count" {
		info, _ := p["info"].(map[string]any)
		tot, _ := info["total_token_usage"].(map[string]any)
		return map[string]any{
			"ts": ts, "ordinal": ordinal, "kind": "tokens",
			"input":  asInt64(tot["input_tokens"]),
			"output": asInt64(tot["output_tokens"]),
			"cached": asInt64(tot["cached_input_tokens"]),
		}
	}
	if typ == "event_msg" && ptype == "item_completed" {
		item, _ := p["item"].(map[string]any)
		if item == nil {
			return nil
		}
		it, _ := item["type"].(string)
		switch it {
		case "UserMessage":
			return map[string]any{"ts": ts, "ordinal": ordinal, "kind": "user", "text": extractContentText(item["content"])}
		case "AgentMessage":
			txt := strings.TrimSpace(extractContentText(item["content"]))
			if txt == "" {
				return nil
			}
			return map[string]any{"ts": ts, "ordinal": ordinal, "kind": "agent", "text": txt}
		case "Reasoning":
			var parts []string
			if arr, ok := item["summary_text"].([]any); ok {
				for _, x := range arr {
					parts = append(parts, fmt.Sprint(x))
				}
			}
			txt := strings.TrimSpace(strings.Join(parts, " "))
			if txt == "" {
				return nil
			}
			return map[string]any{"ts": ts, "ordinal": ordinal, "kind": "reasoning", "text": truncateText(txt, 600)}
		case "McpToolCall":
			var qnames []string
			res, _ := item["result"].(map[string]any)
			if arr, ok := res["content"].([]any); ok {
				for _, c := range arr {
					if cm, ok := c.(map[string]any); ok {
						if txt, ok := cm["text"].(string); ok {
							var parsed any
							if json.Unmarshal([]byte(txt), &parsed) == nil {
								collectQNames(parsed, &qnames, 80)
							}
						}
					}
				}
			}
			return map[string]any{
				"ts": ts, "ordinal": ordinal, "kind": "mcp",
				"server": item["server"], "tool": item["tool"], "args": item["arguments"],
				"status": item["status"], "qnames": qnames,
			}
		case "CommandExecution":
			var text string
			switch cmd := item["command"].(type) {
			case []any:
				if len(cmd) > 0 {
					text = fmt.Sprint(cmd[len(cmd)-1])
				}
			default:
				if cmd != nil {
					text = fmt.Sprint(cmd)
				}
			}
			pathSet := make(map[string]bool)
			for _, m := range rolloutPathRE.FindAllStringSubmatch(text, -1) {
				pathSet[m[1]] = true
			}
			var paths []string
			for k := range pathSet {
				paths = append(paths, k)
			}
			sort.Strings(paths)
			if len(paths) > 20 {
				paths = paths[:20]
			}
			return map[string]any{
				"ts": ts, "ordinal": ordinal, "kind": "shell",
				"cmd": truncateText(text, 500), "paths": paths,
				"exit": item["exit_code"], "status": item["status"],
			}
		}
	}
	return nil
}

// ParseTargetFiles extracts predicted (repo, path, kind) entries after the '수정 대상 파일' heading.
func ParseTargetFiles(answer string) []FileEntry {
	locs := filesHeadRE.FindAllStringIndex(answer, -1)
	if len(locs) == 0 {
		return nil
	}
	last := locs[len(locs)-1]
	tail := answer[last[1]:]

	type key struct{ repo, path string }
	seen := make(map[key]bool)
	var out []FileEntry
	for _, line := range strings.Split(tail, "\n") {
		m := fileLineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		repo := strings.ToLower(m[1])
		p := strings.TrimLeft(m[2], "/")
		p = strings.TrimPrefix(p, repo+"/")
		rawKind := strings.ToLower(m[3])
		kind := "수정"
		switch rawKind {
		case "신규", "new", "create":
			kind = "신규"
		case "삭제":
			kind = "삭제"
		}
		k := key{repo, p}
		if !seen[k] {
			seen[k] = true
			out = append(out, FileEntry{Repo: repo, Path: p, Kind: kind})
		}
	}
	return out
}

func truncateText(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}
