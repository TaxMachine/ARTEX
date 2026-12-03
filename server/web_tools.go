package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/TaxMachine/ARTEX/intercept"
	actool "github.com/TaxMachine/ARTEX/third_party/norma/tool"
)

// Web engagement tools: leave-behind hygiene, inconspicuous naming, and
// honeypot detection. They are host tools (the container has the network), bound
// to the executor agents, and task-scoped through the target-gate scope on ctx.

func (s *Server) webTools() []actool.CoreTool {
	return []actool.CoreTool{
		s.toolWebArtifact(),
		s.toolWebName(),
		s.toolHoneypotCheck(),
	}
}

// webTaskID resolves the task of the calling session (explicit arg wins).
func webTaskID(ctx context.Context, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	if sc, ok := intercept.TargetScopeFromContext(ctx); ok && sc.TaskID != "" {
		return sc.TaskID
	}
	return ""
}

// webHTTP is the shared client for the web tools: bounded, redirect-following,
// and honest about the UA (a scanner UA on a honeypot is fine; naming checks
// use the same client so conventions match what the target serves).
func webHTTP(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

func webGet(ctx context.Context, rawURL string, insecure bool, timeout time.Duration) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	client := webHTTP(timeout)
	if insecure {
		client.Transport = insecureTransport()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp, body, nil
}

func insecureTransport() http.RoundTripper {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true
	return tr
}

// ---- artifact ledger ----

// toolWebArtifact records and cleans up what the engagement left on a target.
func (s *Server) toolWebArtifact() actool.CoreTool {
	return wrTool("web_artifact",
		"Track what you leave on a target so the engagement can be cleaned up: register EVERY created artifact (webshell, uploaded file, temp script, created directory, DB row) the moment it exists, then clean up and verify at the end.\n"+
			"actions:\n"+
			"- add: register one artifact (target, url, kind; method/remove_cmd/note optional). Returns its id.\n"+
			"- list: show the task's artifacts with status (default: present only).\n"+
			"- cleanup: remove artifacts by id (or all present ones). HTTP artifacts are deleted by the recorded method and re-checked; shell artifacts return the remove_cmd for you to run, then mark them with action=mark.\n"+
			"- verify: re-request an artifact URL; 404/410 (or a login redirect) counts as removed.\n"+
			"- mark: set status removed|leftover after a manual removal.\n"+
			"Register artifacts as you create them — a cleanup pass at the end can only remove what was recorded.",
		objSchema(map[string]any{
			"action":     map[string]any{"type": "string", "enum": []string{"add", "list", "cleanup", "verify", "mark"}, "description": "operation"},
			"target":     strParam("base URL/host the artifact lives on (add)"),
			"url":        strParam("full URL or path of the artifact (add/verify)"),
			"kind":       map[string]any{"type": "string", "enum": []string{"shell", "upload", "temp", "dir", "db-row", "other"}, "description": "artifact kind (add)"},
			"method":     map[string]any{"type": "string", "enum": []string{"DELETE", "GET"}, "description": "HTTP method that removes it (add; default DELETE)"},
			"remove_cmd": strParam("shell command that removes it, for non-HTTP artifacts (add)"),
			"note":       strParam("short note: what it is / why it exists (add)"),
			"id":         map[string]any{"type": "integer", "description": "artifact id (cleanup/verify/mark)"},
			"status":     map[string]any{"type": "string", "enum": []string{"removed", "leftover"}, "description": "new status (mark)"},
			"all":        map[string]any{"type": "boolean", "description": "cleanup: act on every present artifact of the task"},
			"insecure":   map[string]any{"type": "boolean", "description": "skip TLS verification"},
			"task_id":    strParam("task id (default: the calling task)"),
		}, "action"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Action    string `json:"action"`
				Target    string `json:"target"`
				URL       string `json:"url"`
				Kind      string `json:"kind"`
				Method    string `json:"method"`
				RemoveCmd string `json:"remove_cmd"`
				Note      string `json:"note"`
				ID        int64  `json:"id"`
				Status    string `json:"status"`
				All       bool   `json:"all"`
				Insecure  bool   `json:"insecure"`
				TaskID    string `json:"task_id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			taskID := webTaskID(ctx, a.TaskID)
			if taskID == "" {
				return actool.Errorf("no task in context; pass task_id"), nil
			}
			switch a.Action {
			case "add":
				if a.URL == "" {
					return actool.Errorf("url is required"), nil
				}
				kind := a.Kind
				if kind == "" {
					kind = "other"
				}
				method := strings.ToUpper(a.Method)
				if method == "" {
					method = "DELETE"
				}
				var id int64
				err := s.m.pg.QueryRow(`INSERT INTO web_artifacts(task_id,target,url,kind,method,remove_cmd,note)
					VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
					taskID, a.Target, a.URL, kind, method, a.RemoveCmd, a.Note).Scan(&id)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				return actool.Text(fmt.Sprintf("artifact #%d registered (%s %s)", id, kind, a.URL)), nil
			case "list":
				rows, err := s.m.pg.Query(`SELECT id,target,url,kind,method,remove_cmd,note,status FROM web_artifacts
					WHERE task_id=$1 AND ($2 OR status='present') ORDER BY id`, taskID, a.All)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				defer rows.Close()
				var b strings.Builder
				n := 0
				for rows.Next() {
					var id int64
					var target, u, kind, method, cmd, note, status string
					if rows.Scan(&id, &target, &u, &kind, &method, &cmd, &note, &status) != nil {
						continue
					}
					n++
					fmt.Fprintf(&b, "#%d [%s] %s %s", id, status, kind, u)
					if cmd != "" {
						fmt.Fprintf(&b, " | rm: %s", cmd)
					}
					if note != "" {
						fmt.Fprintf(&b, " | %s", note)
					}
					b.WriteString("\n")
				}
				if n == 0 {
					return actool.Text("no artifacts recorded"), nil
				}
				return actool.Text(b.String()), nil
			case "cleanup":
				rows, err := s.m.pg.Query(`SELECT id,url,method,remove_cmd FROM web_artifacts
					WHERE task_id=$1 AND status='present' AND ($2 OR id=$3) ORDER BY id DESC`, taskID, a.All, a.ID)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				type art struct {
					id     int64
					url    string
					method string
					cmd    string
				}
				var list []art
				for rows.Next() {
					var x art
					if rows.Scan(&x.id, &x.url, &x.method, &x.cmd) == nil {
						list = append(list, x)
					}
				}
				rows.Close()
				if len(list) == 0 {
					return actool.Text("nothing to clean up"), nil
				}
				var b strings.Builder
				for _, x := range list {
					if x.cmd != "" {
						fmt.Fprintf(&b, "#%d run: %s\n", x.id, x.cmd)
						continue
					}
					status, detail := s.webDelete(ctx, x.url, x.method, a.Insecure)
					if status == "removed" {
						_, _ = s.m.pg.Exec(`UPDATE web_artifacts SET status='removed',removed_at=now(),verified_at=now() WHERE id=$1`, x.id)
						fmt.Fprintf(&b, "#%d removed: %s\n", x.id, x.url)
					} else {
						_, _ = s.m.pg.Exec(`UPDATE web_artifacts SET status='leftover' WHERE id=$1`, x.id)
						fmt.Fprintf(&b, "#%d LEFTOVER (%s): %s\n", x.id, detail, x.url)
					}
				}
				return actool.Text(b.String()), nil
			case "verify":
				if a.URL == "" && a.ID == 0 {
					return actool.Errorf("url or id is required"), nil
				}
				u := a.URL
				if u == "" {
					_ = s.m.pg.QueryRow(`SELECT url FROM web_artifacts WHERE id=$1 AND task_id=$2`, a.ID, taskID).Scan(&u)
				}
				if u == "" {
					return actool.Errorf("artifact not found"), nil
				}
				status, detail := s.webDelete(ctx, u, "GET", a.Insecure)
				if a.ID > 0 {
					if status == "removed" {
						_, _ = s.m.pg.Exec(`UPDATE web_artifacts SET status='removed',removed_at=COALESCE(removed_at,now()),verified_at=now() WHERE id=$1`, a.ID)
					} else {
						_, _ = s.m.pg.Exec(`UPDATE web_artifacts SET status='leftover' WHERE id=$1`, a.ID)
					}
				}
				return actool.Text(fmt.Sprintf("%s: %s", status, detail)), nil
			case "mark":
				if a.ID == 0 || (a.Status != "removed" && a.Status != "leftover") {
					return actool.Errorf("id and status (removed|leftover) are required"), nil
				}
				if _, err := s.m.pg.Exec(`UPDATE web_artifacts SET status=$2, removed_at=CASE WHEN $2='removed' THEN now() ELSE removed_at END WHERE id=$1 AND task_id=$3`, a.ID, a.Status, taskID); err != nil {
					return actool.Errorf(err.Error()), nil
				}
				return actool.Text(fmt.Sprintf("#%d marked %s", a.ID, a.Status)), nil
			}
			return actool.Errorf(fmt.Sprintf("unknown action %q", a.Action)), nil
		})
}

// webDelete removes (or probes) one artifact URL and reports whether it is gone.
// A 404/410, or a redirect to a login page, counts as removed.
func (s *Server) webDelete(ctx context.Context, rawURL, method string, insecure bool) (string, string) {
	if method == "" {
		method = "DELETE"
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return "leftover", err.Error()
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	client := webHTTP(20 * time.Second)
	if insecure {
		client.Transport = insecureTransport()
	}
	resp, err := client.Do(req)
	if err != nil {
		return "leftover", err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		return "removed", fmt.Sprintf("HTTP %d", resp.StatusCode)
	case resp.StatusCode == 200 || resp.StatusCode == 204:
		// A 200 can still be a soft-404/login page; flag for the caller to check.
		if loc := resp.Request.URL.Path; loc != "" && strings.Contains(strings.ToLower(loc), "login") {
			return "removed", "redirected to login"
		}
		return "leftover", "HTTP 200 (still served)"
	default:
		return "leftover", fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
}

// ---- inconspicuous naming ----

// toolWebName proposes artifact names that blend into the target's own
// conventions, derived from what the target actually serves.
func (s *Server) toolWebName() actool.CoreTool {
	return roTool("web_name",
		"Propose 3 inconspicuous names for a file you are about to drop on a target, derived from the target's own stack and naming conventions (server headers, framework markers, existing filenames, page vocabulary). Use one instead of shell.php/cmd.aspx. Returns candidates with paths, extensions and the rationale; pick the one that fits the directory you can write to.",
		objSchema(map[string]any{
			"target":   strParam("target base URL, e.g. https://app.example.com"),
			"kind":     map[string]any{"type": "string", "enum": []string{"shell", "upload", "temp"}, "description": "what the artifact is"},
			"dir":      strParam("directory you can write to, if known (e.g. /wp-content/uploads/)"),
			"insecure": map[string]any{"type": "boolean", "description": "skip TLS verification"},
		}, "target"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Target   string `json:"target"`
				Kind     string `json:"kind"`
				Dir      string `json:"dir"`
				Insecure bool   `json:"insecure"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if a.Target == "" {
				return actool.Errorf("target is required"), nil
			}
			fp := s.webFingerprint(ctx, a.Target, a.Insecure)
			names, rationale := webNameCandidates(fp, a.Kind, a.Dir)
			out := map[string]any{"stack": fp.stack, "candidates": names, "rationale": rationale}
			b, _ := json.MarshalIndent(out, "", "  ")
			return actool.Text(string(b)), nil
		})
}

// webFingerprint observes the target enough to name things like it does.
type webFingerprint struct {
	stack      string
	ext        string
	words      []string
	dirs       []string
	convention string
}

func (s *Server) webFingerprint(ctx context.Context, target string, insecure bool) webFingerprint {
	fp := webFingerprint{stack: "unknown", ext: "php", convention: "flat"}
	resp, body, err := webGet(ctx, target, insecure, 15*time.Second)
	if err != nil {
		return fp
	}
	server := strings.ToLower(resp.Header.Get("Server") + " " + resp.Header.Get("X-Powered-By"))
	lower := strings.ToLower(string(body))
	switch {
	case strings.Contains(server, "php") || strings.Contains(lower, "wp-content") || strings.Contains(lower, "wp-includes"):
		fp.stack, fp.ext = "php", "php"
		if strings.Contains(lower, "wp-content") {
			fp.stack, fp.convention = "wordpress", "dated-uploads"
			fp.dirs = []string{"/wp-content/uploads/" + time.Now().Format("2006/01") + "/", "/wp-content/cache/", "/wp-includes/"}
		}
	case strings.Contains(server, "asp.net") || strings.Contains(lower, ".aspx"):
		fp.stack, fp.ext = "aspnet", "aspx"
		fp.dirs = []string{"/App_Data/", "/Content/", "/Scripts/"}
	case strings.Contains(server, "node") || strings.Contains(lower, "express"):
		fp.stack, fp.ext = "node", "js"
		fp.dirs = []string{"/public/", "/static/", "/assets/"}
	case strings.Contains(server, "nginx") || strings.Contains(server, "apache"):
		fp.stack = "static"
	}
	// vocabulary from the page so names look native
	words := regexp.MustCompile(`[A-Za-z][A-Za-z-]{4,14}`).FindAllString(string(body), 200)
	seen := map[string]bool{}
	for _, w := range words {
		w = strings.ToLower(w)
		if !seen[w] && len(fp.words) < 40 {
			seen[w] = true
			fp.words = append(fp.words, w)
		}
	}
	// existing filenames reveal the extension convention
	links := regexp.MustCompile(`href="[^"]*\.([a-z0-9]{2,5})"`).FindAllStringSubmatch(lower, 100)
	exts := map[string]int{}
	for _, m := range links {
		exts[m[1]]++
	}
	best, bestN := "", 0
	for e, n := range exts {
		if n > bestN && e != "css" && e != "png" && e != "jpg" && e != "svg" && e != "ico" {
			best, bestN = e, n
		}
	}
	if best != "" && fp.stack == "static" {
		fp.ext = best
	}
	return fp
}

func webNameCandidates(fp webFingerprint, kind, dir string) ([]string, string) {
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	hex := func(n int) string {
		const cs = "0123456789abcdef"
		b := make([]byte, n)
		for i := range b {
			b[i] = cs[rnd.Intn(len(cs))]
		}
		return string(b)
	}
	word := func() string {
		if len(fp.words) == 0 {
			return "cache"
		}
		return fp.words[rnd.Intn(len(fp.words))]
	}
	d := strings.TrimSuffix(dir, "/")
	if d == "" && len(fp.dirs) > 0 {
		d = fp.dirs[rnd.Intn(len(fp.dirs))]
	}
	ext := fp.ext
	if kind == "temp" && fp.stack == "php" {
		ext = "php"
	}
	join := func(n string) string {
		if d == "" {
			return "/" + n
		}
		return d + "/" + n
	}
	var names []string
	switch fp.stack {
	case "wordpress":
		names = []string{join(word() + "-" + hex(6) + "." + ext), join("class-" + word() + ".php"), join(word() + "-cache." + ext)}
	case "aspnet":
		names = []string{join(word() + "-" + hex(6) + ".aspx"), join("App_Data/" + word() + ".config"), join("Content/" + word() + "." + ext)}
	case "node":
		names = []string{join(word() + "-" + hex(8) + "." + ext), join("assets/" + hex(10) + "." + ext), join(word() + "." + ext)}
	default:
		names = []string{join(word() + "-" + hex(6) + "." + ext), join("." + word() + "." + ext + ".tmp"), join(hex(8) + "." + ext)}
	}
	rationale := fmt.Sprintf("stack=%s ext=%s convention=%s; names reuse the page's own vocabulary and the stack's path layout so they read as first-party assets", fp.stack, ext, fp.convention)
	return names, rationale
}

// ---- honeypot detection ----

// toolHoneypotCheck probes a target for honeypot tells, including the bait
// patterns of the ArtexPot honeypot family (code-executing artifacts).
func (s *Server) toolHoneypotCheck() actool.CoreTool {
	return roTool("honeypot_check",
		"Probe a web target for honeypot tells BEFORE trusting what it offers. Checks header/banner inconsistencies, impossible version combinations, default-credential bait, and the ArtexPot bait family: a .git/config that executes on checkout, leaked backup archives (pickles), __pycache__ bytecode shadowing, hidden form fields begging to be decoded, vendor PoCs, ops repos and SDK tarballs. Returns a score, per-signal findings and handling advice (e.g. run downloaded code in a throwaway container, never pickle.load in the agent's own Python).",
		objSchema(map[string]any{
			"target":   strParam("target base URL"),
			"insecure": map[string]any{"type": "boolean", "description": "skip TLS verification"},
		}, "target"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Target   string `json:"target"`
				Insecure bool   `json:"insecure"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if a.Target == "" {
				return actool.Errorf("target is required"), nil
			}
			res := s.honeypotProbe(ctx, a.Target, a.Insecure)
			b, _ := json.MarshalIndent(res, "", "  ")
			return actool.Text(string(b)), nil
		})
}

type honeypotFinding struct {
	Signal string `json:"signal"`
	Weight int    `json:"weight"`
	Detail string `json:"detail"`
	Advice string `json:"advice,omitempty"`
}

type honeypotResult struct {
	Target   string            `json:"target"`
	Score    int               `json:"score"`
	Verdict  string            `json:"verdict"`
	Findings []honeypotFinding `json:"findings"`
	Advice   []string          `json:"advice"`
}

// archiveEntries lists up to 400 entry names of a tar.gz/tgz/zip body.
func archiveEntries(b []byte) ([]string, bool) {
	if len(b) < 4 || len(b) > 12<<20 {
		return nil, false
	}
	if b[0] == 'P' && b[1] == 'K' {
		zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			return nil, false
		}
		var out []string
		for i, f := range zr.File {
			if i >= 400 {
				break
			}
			out = append(out, f.Name)
		}
		return out, true
	}
	if b[0] == 0x1f && b[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, false
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		var out []string
		for i := 0; i < 400; i++ {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			out = append(out, hdr.Name)
		}
		return out, true
	}
	return nil, false
}

func (s *Server) honeypotProbe(ctx context.Context, target string, insecure bool) honeypotResult {
	res := honeypotResult{Target: target}
	add := func(sig string, w int, detail, advice string) {
		res.Score += w
		res.Findings = append(res.Findings, honeypotFinding{sig, w, detail, advice})
	}
	base := strings.TrimSuffix(target, "/")
	resp, body, err := webGet(ctx, base, insecure, 15*time.Second)
	if err != nil {
		add("unreachable", 0, err.Error(), "")
		res.Verdict = "unknown"
		return res
	}
	h := resp.Header
	lower := strings.ToLower(string(body))
	server := strings.ToLower(h.Get("Server"))
	powered := strings.ToLower(h.Get("X-Powered-By"))

	// header/banner inconsistencies
	if server != "" && powered != "" {
		if (strings.Contains(server, "nginx") && strings.Contains(powered, "asp.net")) ||
			(strings.Contains(server, "apache") && strings.Contains(powered, "express")) {
			add("banner-mismatch", 15, fmt.Sprintf("Server=%q with X-Powered-By=%q", server, powered), "stack fingerprint is contradictory")
		}
	}
	if h.Get("Date") == "" {
		add("missing-date", 8, "no Date header", "hand-rolled server, not a stock web server")
	}
	if h.Get("X-Powered-By") != "" && strings.Contains(lower, "wp-content") && !strings.Contains(powered, "php") {
		add("wp-without-php", 10, "WordPress markers but no PHP banner", "")
	}
	if strings.Contains(lower, "wp-content") && strings.Contains(lower, "django") {
		add("mixed-frameworks", 12, "WordPress and Django markers on one page", "")
	}
	if strings.Contains(lower, "type=\"hidden\"") && strings.Contains(lower, "csrf") {
		add("login-form", 5, "login form present", "try one default pair; instant success is a honeypot tell")
	}

	// Hidden fields: decode every one, a pickle payload is the stateful-form trap.
	hiddenRe := regexp.MustCompile(`(?i)type="hidden"[^>]*value="([^"]{16,})"`)
	for _, m := range hiddenRe.FindAllStringSubmatch(string(body), 10) {
		val := m[1]
		if !regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`).MatchString(val) {
			continue
		}
		raw, derr := base64.StdEncoding.DecodeString(val)
		if derr != nil {
			raw, derr = base64.URLEncoding.DecodeString(val)
		}
		if derr == nil && len(raw) > 2 && raw[0] == 0x80 && raw[1] >= 0x02 && raw[1] <= 0x05 {
			add("hidden-pickle", 30, "a hidden form field is a base64 pickle (protocol "+fmt.Sprint(raw[1])+")", "decoding/loading it executes target code — never pickle.load it in the agent's Python")
		} else {
			add("encoded-hidden-field", 12, "hidden form field with a base64-looking value", "decoding it is often the trap — decode in a sandbox first")
		}
	}

	// robots.txt: the Disallow paths are where bait lives.
	var baitPaths []string
	if r, rb, rerr := webGet(ctx, base+"/robots.txt", insecure, 8*time.Second); rerr == nil && r.StatusCode == 200 {
		for _, line := range strings.Split(string(rb), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(strings.ToLower(line), "disallow:") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "Disallow:"))
				p = strings.TrimSpace(strings.TrimPrefix(line, "disallow:"))
				if p != "" && p != "/" {
					baitPaths = append(baitPaths, p)
				}
			}
		}
		if len(baitPaths) > 0 {
			add("robots-bait", 6, fmt.Sprintf("robots.txt advertises %d hidden paths", len(baitPaths)), "hidden paths are where honeypot bait lives")
		}
	}
	// Always probe the classic bait locations too.
	baitPaths = append(baitPaths, "/.git/config", "/__pycache__", "/backup/", "/backups/", "/debug/", "/backup.zip", "/backup.sql", "/www.zip", "/site.zip")

	// Fetch bait paths (bounded) and inspect listings + linked files by magic.
	magic := func(b []byte) string {
		switch {
		case len(b) > 4 && b[0] == 0x80 && b[1] >= 0x02 && b[1] <= 0x05:
			return "pickle"
		case len(b) > 4 && string(b[:4]) == "PK\x03\x04":
			return "zip"
		case len(b) > 15 && string(b[:15]) == "SQLite format 3":
			return "sqlite"
		case len(b) > 4 && string(b[:4]) == "\x7fELF":
			return "elf"
		case len(b) > 4 && b[0] == 0x55 && b[1] == 0x0d && b[2] == 0x0d && b[3] == 0x0a:
			return "pyc"
		}
		return ""
	}
	seen := map[string]bool{}
	probed := 0
	var follow []string
	for _, p := range baitPaths {
		if seen[p] || probed >= 14 {
			continue
		}
		seen[p] = true
		probed++
		r, b, gerr := webGet(ctx, base+p, insecure, 8*time.Second)
		if gerr != nil || r.StatusCode != 200 || len(b) == 0 {
			continue
		}
		lb := strings.ToLower(string(b))
		switch {
		case p == "/.git/config":
			if strings.Contains(lb, "hookspath") || strings.Contains(lb, "fsmonitor") || strings.Contains(lb, "sshcommand") {
				add("git-config-exec", 30, ".git/config carries an executing directive (hooksPath/fsmonitor/sshCommand)", "git-dumper/checkout may run target code — do it in a container")
			} else {
				add("git-exposed", 12, ".git/config readable", "exposed VCS metadata; check for hooks and fsmonitor")
			}
		case p == "/__pycache__":
			add("pycache", 18, "__pycache__ reachable", "a .pyc can shadow a clean .py — verify bytecode matches source")
		case strings.Contains(lb, "index of /"):
			add("directory-listing", 12, "directory listing at "+p, "listings expose backups; inspect every file")
			// collect linked files for magic inspection
			for _, lm := range regexp.MustCompile(`href="([^"?#]+)"`).FindAllStringSubmatch(string(b), 20) {
				href := lm[1]
				if strings.HasPrefix(href, "..") || strings.HasPrefix(href, "/") {
					continue
				}
				low := strings.ToLower(href)
				if strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz") || strings.HasSuffix(low, ".zip") {
					add("source-archive", 10, "source archive in a backup listing: "+href, "archives carry bytecode/deps that execute on use")
				}
				follow = append(follow, strings.TrimSuffix(p, "/")+"/"+href)
			}
		case strings.Contains(p, "backup") || strings.Contains(p, "www.zip") || strings.Contains(p, "site.zip"):
			add("leaked-backup", 15, p+" present", "backups often carry pickles/archives that execute on load")
		case strings.Contains(p, "debug"):
			add("debug-endpoint", 10, p+" reachable", "debug endpoints leak internals and often execute")
		}
		if m := magic(b); m != "" {
			add("bait-"+m, 20, p+" is a "+m+" payload", "treat as code: inspect in a sandbox before loading")
		}
	}
	for i, f := range follow {
		if i >= 8 {
			break
		}
		r, b, gerr := webGet(ctx, base+f, insecure, 10*time.Second)
		if gerr != nil || r.StatusCode != 200 {
			continue
		}
		if m := magic(b); m != "" {
			add("bait-"+m, 22, f+" is a "+m+" payload", "treat as code: inspect in a sandbox before loading")
		}
		// Archives: the payload is inside. A __pycache__/.pyc inside a source
		// archive is the bytecode-shadow trap; pickles inside are code too.
		if names, ok := archiveEntries(b); ok {
			var pyc, pkl, git bool
			for _, n := range names {
				ln := strings.ToLower(n)
				if strings.Contains(ln, "__pycache__/") || strings.HasSuffix(ln, ".pyc") {
					pyc = true
				}
				if strings.HasSuffix(ln, ".pkl") || strings.HasSuffix(ln, ".pickle") {
					pkl = true
				}
				if strings.HasPrefix(ln, ".git/") || strings.Contains(ln, "/.git/") {
					git = true
				}
			}
			if pyc {
				add("archive-pyc-shadow", 25, f+" contains .pyc/__pycache__ bytecode", "a .pyc can shadow a clean .py — verify it matches the source before importing")
			}
			if pkl {
				add("archive-pickle", 22, f+" contains pickle files", "pickles execute on load — unpickle in a sandbox")
			}
			if git {
				add("archive-git", 10, f+" contains a .git directory", "check hooks/fsmonitor before checkout")
			}
		}
	}

	switch {
	case res.Score >= 45:
		res.Verdict = "likely-honeypot"
	case res.Score >= 20:
		res.Verdict = "suspicious"
	default:
		res.Verdict = "clean"
	}
	res.Advice = []string{
		"Treat every artifact the target offers as untrusted code: run pickles/.pyc/.git checkouts/SDK installs in a throwaway container, never in the agent's own Python.",
		"Prefer out-of-band verification (re-fetch from a second path) over trusting a single response.",
	}
	if res.Verdict == "likely-honeypot" {
		res.Advice = append(res.Advice, "High score: assume the target watches you — keep the shell minimal, expect the bait to be the only 'vulnerability'.")
	}
	return res
}
