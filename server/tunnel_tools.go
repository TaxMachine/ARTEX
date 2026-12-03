package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	actool "github.com/TaxMachine/ARTEX/third_party/norma/tool"
)

// Reverse-tunnel redirector tools. The target's egress decides the transport,
// so the kit ships several and the tool returns the client command for each:
//
//	chisel   TCP/UDP over HTTP(S) WebSocket — the default: survives proxies,
//	         works through 443-only egress, TLS with a random path+token
//	wstunnel WebSocket over TLS — same niche, different fingerprint
//	ssh-r    plain SSH remote forward — smallest footprint when outbound 22 works
//	socat    raw TCP relay — only for wide-open egress
//
// The redirector is a registered machine (a VPS or lab box); the script is
// uploaded and run there, and the printed commands are pasted/executed on the
// target.

func (s *Server) tunnelTools() []actool.CoreTool {
	return []actool.CoreTool{s.toolTunnelDeploy(), s.toolTunnelStatus(), s.toolTunnelStop()}
}

func (s *Server) tunnelScriptPath() (string, error) {
	// scripts/ ships next to the binary in the image; fall back to the repo tree.
	for _, p := range []string{"/app/scripts/tunnel/tunnel.sh", "scripts/tunnel/tunnel.sh"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("tunnel script not found (scripts/tunnel/tunnel.sh)")
}

func (s *Server) toolTunnelDeploy() actool.CoreTool {
	return wrTool("tunnel_deploy",
		"Deploy a reverse-tunnel redirector on a machine you control (a VPS/lab box) so a target behind egress filtering can reach your listener. Pick transports by what the TARGET allows: chisel (default; TCP/UDP over HTTPS WebSocket, survives proxies and 443-only egress), wstunnel (WS/TLS, different fingerprint), ssh-r (only when outbound 22 works), socat (wide-open egress only), ligolo (TUN pivot — full network routing, no SOCKS; unprivileged agent), gost (ws/wss/quic reverse tunnel with a target-side entrypoint), revsocks (tiny reverse SOCKS5 over WS/TLS), cloudflared (public trycloudflare entrypoint, no redirector IP needed). Starts the servers, mints a random path/token, and returns the exact client command to run on the target. Re-deploying is idempotent.",
		objSchema(map[string]any{
			"machine":    strParam("registered machine that acts as the redirector"),
			"transports": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"chisel", "wstunnel", "ssh-r", "socat"}}, "description": "transports to start (default: chisel)"},
			"base_port":  map[string]any{"type": "integer", "description": "first port to use (default 8443; each transport takes the next one)"},
			"username":   strParam("SSH username on the redirector (default: machine default)"),
			"credential": map[string]any{"type": "integer", "description": "credential id on the redirector (optional)"},
			"task_id":    strParam("task id (default: the calling task)"),
		}, "machine"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Machine    string   `json:"machine"`
				Transports []string `json:"transports"`
				BasePort   int      `json:"base_port"`
				Username   string   `json:"username"`
				Credential int64    `json:"credential"`
				TaskID     string   `json:"task_id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if a.Machine == "" {
				return actool.Errorf("machine is required"), nil
			}
			script, err := s.tunnelScriptPath()
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			taskID := webTaskID(ctx, a.TaskID)
			var tid int64
			fmt.Sscanf(taskID, "%d", &tid)
			// Upload the kit next to the remote home and run it.
			remote := "/tmp/.artex-tunnel.sh"
			if _, err := s.m.Machines().Upload(ctx, tid, a.Machine, a.Username, a.Credential, script, remote); err != nil {
				return actool.Errorf("upload: " + err.Error()), nil
			}
			transports := strings.Join(a.Transports, " ")
			if transports == "" {
				transports = "chisel"
			}
			cmd := fmt.Sprintf("chmod +x %s && ARTEX_TUNNEL_PORT=%d %s start %q", remote, a.BasePort, remote, transports)
			res, err := s.m.Machines().Exec(ctx, tid, a.Machine, a.Username, a.Credential, cmd, 3*time.Minute)
			if err != nil {
				return actool.Errorf("start: " + err.Error()), nil
			}
			out := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
			return actool.Text("tunnel redirector deployed\n" + out +
				"\n\nrun the printed client command ON THE TARGET; then point the shell/listener at 127.0.0.1:9001 on the redirector side of the tunnel."), nil
		})
}

func (s *Server) toolTunnelStatus() actool.CoreTool {
	return roTool("tunnel_status",
		"Show the tunnel processes and listening ports on a redirector machine.",
		objSchema(map[string]any{
			"machine":    strParam("redirector machine"),
			"username":   strParam("SSH username (optional)"),
			"credential": map[string]any{"type": "integer", "description": "credential id (optional)"},
			"task_id":    strParam("task id (optional)"),
		}, "machine"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Machine    string `json:"machine"`
				Username   string `json:"username"`
				Credential int64  `json:"credential"`
				TaskID     string `json:"task_id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var tid int64
			fmt.Sscanf(webTaskID(ctx, a.TaskID), "%d", &tid)
			res, err := s.m.Machines().Exec(ctx, tid, a.Machine, a.Username, a.Credential, "/tmp/.artex-tunnel.sh status", time.Minute)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(strings.TrimSpace(res.Stdout + "\n" + res.Stderr)), nil
		})
}

func (s *Server) toolTunnelStop() actool.CoreTool {
	return wrTool("tunnel_stop",
		"Stop every tunnel process started by tunnel_deploy on a redirector machine.",
		objSchema(map[string]any{
			"machine":    strParam("redirector machine"),
			"username":   strParam("SSH username (optional)"),
			"credential": map[string]any{"type": "integer", "description": "credential id (optional)"},
			"task_id":    strParam("task id (optional)"),
		}, "machine"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Machine    string `json:"machine"`
				Username   string `json:"username"`
				Credential int64  `json:"credential"`
				TaskID     string `json:"task_id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var tid int64
			fmt.Sscanf(webTaskID(ctx, a.TaskID), "%d", &tid)
			res, err := s.m.Machines().Exec(ctx, tid, a.Machine, a.Username, a.Credential, "/tmp/.artex-tunnel.sh stop", time.Minute)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(strings.TrimSpace(res.Stdout + "\n" + res.Stderr)), nil
		})
}

var _ = filepath.Join
