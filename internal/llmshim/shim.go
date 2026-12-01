package llmshim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const sep = "__"

var preambleTypes = map[string]bool{
	"response.created":     true,
	"response.in_progress": true,
}

// Config configures the Responses API namespace flattening proxy and retry timeouts.
type Config struct {
	Upstream      string
	Upstreams     map[string]string
	FirstTimeouts map[string]time.Duration
	FirstTries    int
	LongTimeout   time.Duration
	ListenAddr    string
}

// LoadConfigFromEnv parses CI_LLM_* settings from process environment variables.
func LoadConfigFromEnv() Config {
	upstream := strings.TrimRight(envOr("CI_LLM_UPSTREAM", "http://qwen-llm:30000"), "/")
	upstreams := make(map[string]string)
	for _, part := range strings.Split(os.Getenv("CI_LLM_UPSTREAMS"), ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			k = strings.TrimSpace(k)
			v = strings.TrimRight(strings.TrimSpace(v), "/")
			if k != "" && v != "" {
				upstreams[k] = v
			}
		}
	}
	firstTimeouts := make(map[string]time.Duration)
	for _, part := range strings.Split(os.Getenv("CI_LLM_FIRST_TIMEOUTS"), ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			if sec, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && sec > 0 {
				firstTimeouts[strings.TrimSpace(k)] = time.Duration(sec * float64(time.Second))
			}
		}
	}
	tries := 4
	if raw := strings.TrimSpace(os.Getenv("CI_LLM_FIRST_TRIES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
			tries = n
		}
	}
	port := "18000"
	if raw := strings.TrimSpace(os.Getenv("CI_LLM_SHIM_PORT")); raw != "" {
		port = raw
	}
	return Config{
		Upstream:      upstream,
		Upstreams:     upstreams,
		FirstTimeouts: firstTimeouts,
		FirstTries:    tries,
		LongTimeout:   900 * time.Second,
		ListenAddr:    "127.0.0.1:" + port,
	}
}

func envOr(k, fallback string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return fallback
}

// Flatten expands Responses API namespace tools into flat function tools and returns the reverse mapping.
func Flatten(req map[string]any) map[string][2]string {
	mapping := make(map[string][2]string)
	if rawTools, ok := req["tools"].([]any); ok {
		tools := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			tMap, ok := item.(map[string]any)
			if ok && tMap["type"] == "namespace" {
				if subTools, ok := tMap["tools"].([]any); ok {
					ns, _ := tMap["name"].(string)
					nsDesc, _ := tMap["description"].(string)
					for _, subItem := range subTools {
						sub, ok := subItem.(map[string]any)
						if !ok {
							continue
						}
						subName, _ := sub["name"].(string)
						flat := ns + sep + subName
						mapping[flat] = [2]string{ns, subName}
						ft := make(map[string]any, len(sub)+1)
						for k, v := range sub {
							if k != "namespace" {
								ft[k] = v
							}
						}
						ft["type"] = "function"
						ft["name"] = flat
						if nsDesc != "" {
							if desc, ok := ft["description"].(string); ok && desc != "" {
								ft["description"] = fmt.Sprintf("[%s] %s", ns, desc)
							}
						}
						tools = append(tools, ft)
					}
					continue
				}
			}
			tools = append(tools, item)
		}
		if len(mapping) > 0 {
			req["tools"] = tools
		}
	}
	if inputs, ok := req["input"].([]any); ok {
		for _, item := range inputs {
			m, ok := item.(map[string]any)
			if !ok || m["type"] != "function_call" {
				continue
			}
			ns, _ := m["namespace"].(string)
			name, _ := m["name"].(string)
			if ns != "" {
				flat := ns + sep + name
				if _, exists := mapping[flat]; !exists {
					mapping[flat] = [2]string{ns, name}
				}
				m["name"] = flat
				delete(m, "namespace")
			}
		}
	}
	return mapping
}

// Restore recursively restores flattened function_call names back into (namespace, name).
func Restore(obj any, mapping map[string][2]string) any {
	if len(mapping) == 0 {
		return obj
	}
	switch v := obj.(type) {
	case map[string]any:
		if v["type"] == "function_call" {
			if name, ok := v["name"].(string); ok {
				if pair, exists := mapping[name]; exists {
					v["namespace"] = pair[0]
					v["name"] = pair[1]
				}
			}
		}
		for _, val := range v {
			Restore(val, mapping)
		}
	case []any:
		for _, val := range v {
			Restore(val, mapping)
		}
	}
	return obj
}

// Route resolves an incoming path to (upstreamBaseURL, forwardedPath, firstByteTimeout).
func (c Config) Route(path string) (string, string, time.Duration) {
	trimmed := strings.TrimLeft(path, "/")
	head, rest, _ := strings.Cut(trimmed, "/")
	if target, ok := c.Upstreams[head]; ok {
		return strings.TrimRight(target, "/"), "/" + rest, c.FirstTimeouts[head]
	}
	return c.Upstream, path, c.FirstTimeouts["default"]
}

func isContentLine(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	var payload struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line[5:]), &payload); err != nil {
		return true
	}
	return !preambleTypes[payload.Type]
}

// Handler returns an http.Handler implementing the Responses API flattening and first-byte retry proxy.
func NewHandler(cfg Config, logFn func(string)) http.Handler {
	if logFn == nil {
		logFn = func(msg string) {
			fmt.Fprintf(os.Stderr, "%s llm-shim %s\n", time.Now().Format("01-02 15:04:05"), msg)
		}
	}
	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 0,
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Body != nil {
			var err error
			body, err = io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
		}

		var mapping map[string][2]string
		reqPath := r.URL.RequestURI()
		if len(body) > 0 && strings.HasSuffix(r.URL.Path, "/responses") {
			var reqObj map[string]any
			if err := json.Unmarshal(body, &reqObj); err == nil && reqObj != nil {
				mapping = Flatten(reqObj)
				if encoded, err := json.Marshal(reqObj); err == nil {
					body = encoded
				}
			}
		}

		upstream, fwdPath, first := cfg.Route(reqPath)
		pathOnly, _, _ := strings.Cut(fwdPath, "?")
		if len(body) == 0 || !strings.HasSuffix(pathOnly, "/responses") {
			first = 0
		}

		tries := 1
		if first > 0 {
			tries = max(1, cfg.FirstTries)
		}

		var resp *http.Response
		var headLines [][]byte
		var reader *bufio.Reader
		var lastErr error

		for attempt := 1; attempt <= tries; attempt++ {
			var err error
			resp, headLines, reader, err = openStream(r.Context(), client, r.Method, upstream+fwdPath, r.Header, body, first, cfg.LongTimeout)
			if err == nil {
				lastErr = nil
				break
			}
			lastErr = err
			var fbErr firstByteTimeoutError
			if errors.As(err, &fbErr) {
				logFn(fmt.Sprintf("%s%s 첫 응답 %.0f초 초과(%s) · 시도 %d/%d", upstream, fwdPath, first.Seconds(), fbErr.msg, attempt, tries))
				continue
			}
			break
		}

		if lastErr != nil || resp == nil {
			msg := fmt.Sprintf("upstream %s: %v", upstream, lastErr)
			if len(msg) > 300 {
				msg = msg[:300]
			}
			errBody, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg}})
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write(errBody)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		for k, vals := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "transfer-encoding" || lk == "connection" || lk == "content-length" {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Connection", "close")
		ctype := resp.Header.Get("Content-Type")

		if strings.Contains(ctype, "text/event-stream") {
			w.WriteHeader(resp.StatusCode)
			flusher, _ := w.(http.Flusher)
			writeLine := func(line []byte) error {
				if len(mapping) > 0 && bytes.HasPrefix(line, []byte("data: ")) && bytes.Contains(line, []byte("function_call")) {
					var obj any
					if err := json.Unmarshal(bytes.TrimSpace(line[6:]), &obj); err == nil {
						Restore(obj, mapping)
						if encoded, err := json.Marshal(obj); err == nil {
							line = append(append([]byte("data: "), encoded...), '\n')
						}
					}
				}
				if _, err := w.Write(line); err != nil {
					return err
				}
				if flusher != nil {
					flusher.Flush()
				}
				return nil
			}
			for _, line := range headLines {
				if err := writeLine(line); err != nil {
					return
				}
			}
			for {
				line, err := reader.ReadBytes('\n')
				if len(line) > 0 {
					if wErr := writeLine(line); wErr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}

		data, _ := io.ReadAll(reader)
		if len(mapping) > 0 && bytes.Contains(data, []byte("function_call")) {
			var obj any
			if err := json.Unmarshal(data, &obj); err == nil {
				Restore(obj, mapping)
				if encoded, err := json.Marshal(obj); err == nil {
					data = encoded
				}
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(data)
	})
}

type firstByteTimeoutError struct {
	msg string
}

func (e firstByteTimeoutError) Error() string { return e.msg }

func openStream(
	parentCtx context.Context,
	client *http.Client,
	method, targetURL string,
	srcHeaders http.Header,
	body []byte,
	firstTimeout, longTimeout time.Duration,
) (*http.Response, [][]byte, *bufio.Reader, error) {
	ctx, cancel := context.WithCancel(parentCtx)

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	for _, h := range []string{"Content-Type", "Authorization", "Accept"} {
		if v := srcHeaders.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}

	type respResult struct {
		resp *http.Response
		err  error
	}
	timeout := longTimeout
	if firstTimeout > 0 {
		timeout = firstTimeout
	}

	start := time.Now()
	ch := make(chan respResult, 1)
	go func() {
		r, e := client.Do(req)
		ch <- respResult{resp: r, err: e}
	}()

	var resp *http.Response
	select {
	case res := <-ch:
		if res.err != nil {
			cancel()
			if errors.Is(res.err, context.DeadlineExceeded) {
				return nil, nil, nil, firstByteTimeoutError{msg: "응답 머리말 없음"}
			}
			return nil, nil, nil, res.err
		}
		resp = res.resp
	case <-time.After(timeout):
		cancel()
		if firstTimeout > 0 {
			return nil, nil, nil, firstByteTimeoutError{msg: "응답 머리말 없음"}
		}
		return nil, nil, nil, context.DeadlineExceeded
	case <-parentCtx.Done():
		cancel()
		return nil, nil, nil, parentCtx.Err()
	}

	// Keep request alive until caller finishes reading response body (and guard SSE preamble if firstTimeout > 0).
	reader := bufio.NewReader(resp.Body)
	if firstTimeout <= 0 || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		go func() {
			<-parentCtx.Done()
			cancel()
		}()
		return resp, nil, reader, nil
	}

	var head [][]byte
	for {
		remaining := firstTimeout - time.Since(start)
		if remaining <= 0 {
			cancel()
			_ = resp.Body.Close()
			return nil, nil, nil, firstByteTimeoutError{msg: "시작 알림 뒤 내용 없음"}
		}
		type lineRes struct {
			line []byte
			err  error
		}
		lch := make(chan lineRes, 1)
		go func() {
			l, e := reader.ReadBytes('\n')
			lch <- lineRes{line: l, err: e}
		}()

		select {
		case lr := <-lch:
			if len(lr.line) > 0 {
				head = append(head, lr.line)
				if isContentLine(lr.line) {
					go func() {
						<-parentCtx.Done()
						cancel()
					}()
					return resp, head, reader, nil
				}
			}
			if lr.err != nil {
				if errors.Is(lr.err, io.EOF) {
					go func() {
						<-parentCtx.Done()
						cancel()
					}()
					return resp, head, reader, nil
				}
				cancel()
				_ = resp.Body.Close()
				return nil, nil, nil, firstByteTimeoutError{msg: "내용 있는 첫 줄 없음"}
			}
		case <-time.After(remaining):
			cancel()
			_ = resp.Body.Close()
			return nil, nil, nil, firstByteTimeoutError{msg: "내용 있는 첫 줄 없음"}
		case <-parentCtx.Done():
			cancel()
			_ = resp.Body.Close()
			return nil, nil, nil, parentCtx.Err()
		}
	}
}
