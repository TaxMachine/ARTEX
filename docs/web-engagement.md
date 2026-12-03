# Web engagement kit

Four capabilities for engagements against live web targets. All are host tools,
bound to `worker`, `pentest`, `auto` and `mainagent`, and gated by the target
approval scope like any other live-target call.

## 1. Leave-behind hygiene — `web_artifact`

Register every artifact the moment it exists (`action=add`: webshell, upload,
temp script, created dir, DB row). At the end:

1. `action=list` — what is still present
2. `action=cleanup` — HTTP artifacts are deleted with the recorded method and
   re-checked; shell artifacts return the `rm` command to run, then
   `action=mark removed`
3. Anything that survives stays `leftover` and is reported

Task close emits a System-audit warning while artifacts remain present, so an
engagement cannot silently leave a shell behind. The ledger lives in
`web_artifacts` (migration 0035).

## 2. Inconspicuous names — `web_name`

Fingerprints the target (server headers, framework markers, page vocabulary,
existing file extensions) and returns three candidates that read as first-party
assets — WordPress gets dated `wp-content/uploads` names, ASP.NET gets
`App_Data`/`Content`, a static host gets hashed asset names. Use them instead of
`shell.php` / `cmd.aspx`.

## 3. Honeypot detection — `honeypot_check`

Scores a target 0–100 with per-signal findings and handling advice. Signals:

- header/banner contradictions, missing `Date`, framework mixing
- `robots.txt` Disallow paths (bait lives there) — probed automatically
- directory listings and their linked files, inspected by content magic
  (pickle, zip, sqlite, ELF, pyc)
- source archives in backup listings, opened and scanned for
  `__pycache__`/`.pyc` (bytecode shadowing) and pickles
- `.git/config` with executing directives (`hooksPath`, `fsmonitor`,
  `sshCommand`)
- hidden form fields, base64-decoded and checked for pickle magic
- TLS certificate CN vs host

Verdicts: `clean` (<20), `suspicious` (20–44), `likely-honeypot` (≥45).

Validated against the ArtexPot honeypot family (NebuSec): pickled-backups 74,
shadowed-bytecode 47, stateful-form 41 — all caught.

Handling rule the tool repeats: everything a target hands you is untrusted
code. Unpickle, import `.pyc`, check out `.git` and install SDKs in a throwaway
container, never in the agent's own Python.

## 4. Reverse tunnels — `tunnel_deploy` / `tunnel_status` / `tunnel_stop`

Deploys a redirector on a machine you control (`scripts/tunnel/tunnel.sh`,
uploaded and started over SSH). Pick the transport by the **target's** egress:

| transport | when | disguise |
|---|---|---|
| `chisel` (default) | 443/80 allowed, proxies present | TCP/UDP inside HTTPS WebSocket, TLS, random path+token |
| `wstunnel` | same niche, different fingerprint | WebSocket over TLS |
| `ssh-r` | outbound 22 works | plain SSH remote forward |
| `socat` | wide-open egress | raw TCP relay |

The tool returns the exact client command to run on the target; the shell
listener then binds `127.0.0.1:9001` on the redirector side. `tunnel_stop`
cleans the redirector up.

## Notes

- The kit is advisory: it never rewrites a finding or blocks a call.
- `honeypot_check` fetches up to ~14 bait paths and 8 linked files, bounded at
  12 MB per archive.
- The tunnel script needs `curl`/`wget` on the redirector and downloads chisel /
  wstunnel from GitHub releases; `ssh-r` and `socat` need nothing extra.
