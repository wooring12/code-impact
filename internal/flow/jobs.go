package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// JobClient talks to jobd over its Unix domain socket.
type JobClient struct {
	sock   string
	client *http.Client
}

func NewJobClient(sock string) *JobClient {
	return &JobClient{
		sock: sock,
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sock)
				},
			},
		},
	}
}

func (j *JobClient) call(method, path string, body any) (map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://jobd"+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := j.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (j *JobClient) Status() map[string]any {
	res, err := j.call(http.MethodGet, "/status", nil)
	if err != nil {
		return map[string]any{"configured": false, "error": truncateText(err.Error(), 160)}
	}
	return res
}

func (j *JobClient) Run(job string, args map[string]any, timeout time.Duration, onStart func()) map[string]any {
	deadline := time.Now().Add(timeout)
	var jobID string
	for {
		res, err := j.call(http.MethodPost, "/jobs", map[string]any{"job": job, "args": args})
		if err != nil {
			return map[string]any{"ok": false, "summary": truncateText(err.Error(), 160)}
		}
		if id, ok := res["id"].(string); ok && id != "" {
			jobID = id
			break
		}
		errMsg := fmt.Sprint(res["error"])
		if time.Now().After(deadline) || !strings.Contains(errMsg, "실행 중") {
			if errMsg == "" || errMsg == "<nil>" {
				errMsg = "작업 시작 실패"
			}
			return map[string]any{"ok": false, "summary": errMsg}
		}
		time.Sleep(3 * time.Second)
	}
	if onStart != nil {
		onStart()
	}
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		st, err := j.call(http.MethodGet, "/jobs/"+jobID, nil)
		if err != nil {
			continue
		}
		if st["state"] == "done" {
			if r, ok := st["result"].(map[string]any); ok {
				return r
			}
			return map[string]any{"ok": false, "summary": "결과 없음"}
		}
	}
	return map[string]any{"ok": false, "summary": "작업 대기 시간 초과"}
}
