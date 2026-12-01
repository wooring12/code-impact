package flow

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(_ *http.Request) bool { return true },
}

// ServeTerminal bridges a WebSocket client to a PTY attached to the shared tmux session.
func ServeTerminal(w http.ResponseWriter, r *http.Request, cfg Settings, writable bool) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	args := []string{"-S", cfg.TmuxSock, "attach", "-t", cfg.TmuxTarget}
	if !writable {
		args = append(args, "-r")
	}
	cmd := exec.Command("tmux", args...)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 30, Cols: 120})
	if err != nil {
		return
	}
	defer func() {
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				if wErr := conn.WriteMessage(websocket.BinaryMessage, buf[:n]); wErr != nil {
					return
				}
			}
			if err != nil {
				_ = conn.Close()
				return
			}
		}
	}()

	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type string `json:"type"`
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
			Data string `json:"data"`
		}
		if json.Unmarshal(payload, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "resize":
			cols, rows := msg.Cols, msg.Rows
			if cols < 20 {
				cols = 20
			}
			if rows < 5 {
				rows = 5
			}
			_ = pty.Setsize(ptmx, &pty.Winsize{Rows: rows, Cols: cols})
		case "input":
			if writable && msg.Data != "" {
				_, _ = ptmx.Write([]byte(msg.Data))
			}
		}
	}
}
