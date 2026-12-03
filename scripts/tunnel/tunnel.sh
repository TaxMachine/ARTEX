#!/usr/bin/env bash
# ARTEX tunnel kit — deploy a reverse-tunnel redirector on a machine you control.
#
# Transports (pick by what the TARGET's egress allows, not by preference):
#   chisel   TCP/UDP over HTTP(S) WebSocket — survives proxies and 443-only egress
#   wstunnel WebSocket over TLS — same niche, different fingerprint
#   ssh-r    plain SSH remote forward — smallest footprint when outbound 22 works
#   socat    raw TCP relay — no protocol disguise; only for open egress
#
# The kit starts the chosen servers, mints a random path/token per deploy, and
# prints the client commands to run on the target. Everything is idempotent and
# lives under $HOME/.artex-tunnel.
set -euo pipefail

DIR="${ARTEX_TUNNEL_DIR:-$HOME/.artex-tunnel}"
mkdir -p "$DIR"
TOKEN_FILE="$DIR/token"
[ -f "$TOKEN_FILE" ] || head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' > "$TOKEN_FILE"
TOKEN="$(cat "$TOKEN_FILE")"
PATH_SEG="$(head -c 12 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')"
BASE_PORT="${ARTEX_TUNNEL_PORT:-8443}"

log() { printf '[tunnel] %s\n' "$*"; }

ensure_cert() {
  [ -f "$DIR/cert.pem" ] && return 0
  have openssl || return 0
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=cdn-cache" \
    -keyout "$DIR/key.pem" -out "$DIR/cert.pem" >/dev/null 2>&1
}
have() { command -v "$1" >/dev/null 2>&1; }

fetch() { # url dest
  if have curl; then curl -fsSL --max-time 60 "$1" -o "$2"
  elif have wget; then wget -qO "$2" "$1"
  else return 1; fi
}

ensure_chisel() {
  [ -x "$DIR/chisel" ] && return 0
  local arch; arch="$(uname -m)"
  case "$arch" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) log "unsupported arch $arch"; return 1;; esac
  log "downloading chisel"
  fetch "https://github.com/jpillora/chisel/releases/latest/download/chisel_linux_${arch}.gz" "$DIR/chisel.gz" || return 1
  gunzip -f "$DIR/chisel.gz" && chmod +x "$DIR/chisel"
}

ensure_wstunnel() {
  [ -x "$DIR/wstunnel" ] && return 0
  local arch; arch="$(uname -m)"
  case "$arch" in x86_64) arch=x86_64-unknown-linux-musl;; aarch64|arm64) arch=aarch64-unknown-linux-musl;; *) return 1;; esac
  log "downloading wstunnel"
  fetch "https://github.com/erebe/wstunnel/releases/latest/download/wstunnel_${arch}.tar.gz" "$DIR/wstunnel.tgz" || return 1
  tar -xzf "$DIR/wstunnel.tgz" -C "$DIR" wstunnel && chmod +x "$DIR/wstunnel"
}

start() {
  local transports="${1:-chisel}"
  local ip; ip="$(hostname -I 2>/dev/null | awk '{print $1}')"
  local port="$BASE_PORT"
  ensure_cert
  for t in $transports; do
    case "$t" in
      chisel)
        ensure_chisel || { log "chisel unavailable"; continue; }
        pkill -f "chisel server.*--port $port" 2>/dev/null || true
        nohup "$DIR/chisel" server --port "$port" --reverse --auth "$TOKEN" \
          --tls-cert "$DIR/cert.pem" --tls-key "$DIR/key.pem" >"$DIR/chisel.log" 2>&1 &
        sleep 1
        log "chisel up on :$port"
        printf '  target:  %s client %s:%s --auth %s R:9001:127.0.0.1:9001\n' \
          "$DIR/chisel" "$ip" "$port" "$TOKEN"
        port=$((port+1))
        ;;
      wstunnel)
        ensure_wstunnel || { log "wstunnel unavailable"; continue; }
        pkill -f "wstunnel server.*--port $port" 2>/dev/null || true
        nohup "$DIR/wstunnel" server --port "$port" >"$DIR/wstunnel.log" 2>&1 &
        sleep 1
        log "wstunnel up on :$port"
        printf '  target:  %s client wss://%s:%s --local 9001:127.0.0.1:9001\n' "$DIR/wstunnel" "$ip" "$port"
        port=$((port+1))
        ;;
      ssh-r)
        log "ssh remote forward (no server needed here):"
        printf '  target:  ssh -N -R 9001:127.0.0.1:9001 <user>@%s\n' "$ip"
        ;;
      socat)
        have socat || { log "socat unavailable"; continue; }
        pkill -f "socat.*LISTEN:$port" 2>/dev/null || true
        nohup socat "TCP-LISTEN:$port,reuseaddr,fork" "TCP:127.0.0.1:9001" >"$DIR/socat.log" 2>&1 &
        log "socat relay up on :$port"
        printf '  target:  connect out to %s:%s\n' "$ip" "$port"
        port=$((port+1))
        ;;
      *) log "unknown transport $t" ;;
    esac
  done
  log "state in $DIR; status: $0 status"
}

status() {
  pgrep -af "$DIR/(chisel|wstunnel)|socat.*LISTEN" 2>/dev/null || echo "no tunnel processes"
  ss -ltnp 2>/dev/null | grep -E ":(844[0-9]|845[0-9])" || true
}

stop() {
  pkill -f "$DIR/chisel" 2>/dev/null || true
  pkill -f "$DIR/wstunnel" 2>/dev/null || true
  pkill -f "socat.*LISTEN:84" 2>/dev/null || true
  log "stopped"
}

case "${1:-start}" in
  start) shift || true; start "${1:-chisel}" ;;
  status) status ;;
  stop) stop ;;
  *) echo "usage: $0 {start [transports]|status|stop}"; exit 1 ;;
esac
