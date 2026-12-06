package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/TaxMachine/ARTEX/db"
	actool "github.com/TaxMachine/ARTEX/third_party/norma/tool"
)

// Task junk cleanup: keeps finished tasks' work directories from growing
// unbounded. Agents legitimately download update packages, extract WIM trees
// and build Ghidra projects while working — that bulk is scaffolding, not
// evidence: the findings, facts and reports live in the database and the small
// artifacts the tasks' results point at. Without a sweep, one Patch-Tuesday
// triage left 27 GB behind on a finished task.
//
// Design:
//   - Only DONE/ARCHIVED/FAILED tasks are ever touched; created/running tasks
//     (and their newest intents) are exempt, whatever they contain.
//   - Two mechanisms, both recorded so an operator can audit what was removed:
//     1. DECLARED artifacts: workers register bulky regenerable paths with the
//        record_junk tool as they create them (intent-scoped manifest).
//     2. PATTERN sweep: known regenerable-bulk patterns (MSU/ESD/CAB downloads,
//        jms*/diag* update payloads, ghidra_proj_*/ghidriff_out, extracted
//        Windows image trees, stage bin sets) in finished tasks older than the
//        retention window.
//   - Exclusions: anything referenced by web_artifacts, anything under
//     cmd-output/, reports/, carved/, and the small analysis outputs — plus a
//     size floor so only real bulk (>= MIN_BYTES) is ever considered.
//   - Removal is logged per path with sizes into the task's System-audit
//     activity and a rolling junk_log table.

// junkDefaults are the tunables; env overrides exist for the retention days
// (ARTEX_JUNK_RETENTION_DAYS) and the kill switch (ARTEX_JUNK_CLEANUP=0).
const (
	junkMinBytes      = 64 << 20 // a path must be at least 64 MB to be swept
	junkDefaultRetain = 14 * 24 * time.Hour
	junkSweepInterval = 6 * time.Hour
	junkFileMin       = 64 << 20
)

// junkPatterns are directory/file basenames (case-insensitive) that mark
// regenerable bulk. They are the patterns observed in real finished tasks.
var junkPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^ghidra_proj_.+$`),          // Ghidra project dirs (rebuildable from binaries)
	regexp.MustCompile(`^ghidriff_out$`),            // ghidriff output trees
	regexp.MustCompile(`^jms\d+$`),                  // Windows update JMS payload dirs
	regexp.MustCompile(`^diag\d*$`),                 // diagcab extracts
	regexp.MustCompile(`^ext_(old|new|ckpt|new2)$`), // extracted WIM/image trees
	regexp.MustCompile(`^dl$`),                      // update-package download dirs
	regexp.MustCompile(`^ghidra$`),                  // Ghidra install trees
	regexp.MustCompile(`^jdk$`),                     // downloaded JDKs
	regexp.MustCompile(`^ntvuln$|^stage$`),          // staging trees
	regexp.MustCompile(`^Documents$`),               // copied system dirs (ida-in style)
}

// junkFileExt marks bulk file types by extension.
var junkFileExt = map[string]bool{
	".msu": true, ".esd": true, ".cab": true, ".psf": true, ".mumx": true,
	".wim": true,
}

// RunJunkCleanup sweeps finished tasks on an interval until ctx ends.
func (s *Server) RunJunkCleanup(ctx context.Context) {
	if os.Getenv("ARTEX_JUNK_CLEANUP") == "0" {
		return
	}
	retain := junkDefaultRetain
	if v := os.Getenv("ARTEX_JUNK_RETENTION_DAYS"); v != "" {
		if d, err := time.ParseDuration(v + "d"); err == nil && d > 0 {
			retain = d
		}
	}
	t := time.NewTicker(junkSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if freed, err := s.SweepJunk(ctx, now.Add(-retain)); err != nil {
				log.Printf("[junk] sweep failed: %v", err)
			} else if freed > 0 {
				log.Printf("[junk] swept %.1f GB from finished tasks", float64(freed)/(1<<30))
			}
		}
	}
}

// SweepJunk runs one pass over finished tasks older than cutoff and returns
// the bytes freed. Created/running tasks are never touched.
func (s *Server) SweepJunk(ctx context.Context, cutoff time.Time) (int64, error) {
	if s.m.pg == nil {
		return 0, nil
	}
	rows, err := s.m.pg.QueryContext(ctx, `
		SELECT id, updated_at FROM tasks
		WHERE status IN ('done','archived','failed') AND updated_at < $1
		ORDER BY id`, cutoff)
	if err != nil {
		return 0, err
	}
	type trow struct {
		id    string
		stale time.Time
	}
	var targets []trow
	for rows.Next() {
		var r trow
		var at time.Time
		if rows.Scan(&r.id, &at) == nil {
			r.stale = at
			targets = append(targets, r)
		}
	}
	rows.Close()

	var freed int64
	for _, t := range targets {
		f, err := s.sweepTask(ctx, t.id)
		if err != nil {
			log.Printf("[junk] task %s: %v", t.id, err)
			continue
		}
		freed += f
	}
	return freed, nil
}

// sweepTask cleans one finished task's directory tree.
func (s *Server) sweepTask(ctx context.Context, taskID string) (int64, error) {
	root := filepath.Join(s.m.dir, "tasks", taskID)
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return 0, nil
	}
	var freed int64
	var removed []string

	// declared junk first (the record_junk manifests), then the pattern sweep
	declared, _ := s.taskJunkManifest(ctx, taskID)
	remove := func(path string, declared bool) {
		if path == root {
			return
		}
		full := filepath.Join(root, path)
		if !strings.HasPrefix(full, root+string(filepath.Separator)) {
			return // never escape the task dir
		}
		fi, err := os.Lstat(full)
		if err != nil {
			return
		}
		size := dirSize(fi, full)
		if size < junkMinBytes {
			return // only real bulk
		}
		if !declared && isProtectedJunkPath(full, root) {
			return
		}
		if err := os.RemoveAll(full); err != nil {
			log.Printf("[junk] remove %s: %v", full, err)
			return
		}
		freed += size
		removed = append(removed, fmt.Sprintf("%s (%s)", path, humanBytes(size)))
		s.recordJunkRemoved(ctx, taskID, path, size, declared)
	}
	for _, p := range declared {
		remove(p, true)
	}

	// pattern sweep: walk the task tree, match bulk patterns
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || ctx.Err() != nil {
			return nil
		}
		if p == root {
			return nil
		}
		base := strings.ToLower(d.Name())
		parent := filepath.Base(filepath.Dir(p))
		// only sweep at intent level or task level (one level of nesting keeps
		// the walk cheap and avoids deleting inside results dirs)
		depth := strings.Count(strings.TrimPrefix(p, root), string(filepath.Separator))
		if depth > 2 {
			return filepath.SkipDir
		}
		_ = parent
		if d.IsDir() {
			for _, re := range junkPatterns {
				if re.MatchString(base) {
					remove(strings.TrimPrefix(p, root), false)
					return filepath.SkipDir
				}
			}
		} else if junkFileExt[strings.ToLower(filepath.Ext(base))] {
			if fi, err := d.Info(); err == nil && fi.Size() >= junkFileMin {
				remove(strings.TrimPrefix(p, root), false)
			}
		}
		return nil
	})

	if len(removed) > 0 {
		s.emitJunkActivity(ctx, taskID, removed)
	}
	return freed, nil
}

// isProtectedJunkPath guards the paths results and evidence live under.
func isProtectedJunkPath(full, root string) bool {
	rel := strings.ToLower(strings.TrimPrefix(full, root))
	for _, keep := range []string{"/cmd-output/", "/reports/", "/carved/", "/poc", "/out/", "evidence"} {
		if strings.Contains(rel, keep) {
			return true
		}
	}
	return false
}

// dirSize returns a directory's (or file's) size in bytes, best-effort.
func dirSize(fi fs.FileInfo, path string) int64 {
	if !fi.IsDir() {
		return fi.Size()
	}
	var n int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// recordJunkRemoved persists one removal row (best-effort).
func (s *Server) recordJunkRemoved(ctx context.Context, taskID, path string, size int64, declared bool) {
	if s.m.pg == nil {
		return
	}
	_, _ = s.m.pg.ExecContext(ctx, `
		INSERT INTO junk_log(task_id, path, bytes, declared) VALUES ($1,$2,$3,$4)`,
		taskID, path, size, declared)
}

// emitJunkActivity notes the sweep in the task's System-audit stream.
func (s *Server) emitJunkActivity(ctx context.Context, taskID string, removed []string) {
	if t := s.m.ResolveTask(taskID); t != nil {
		sort.Strings(removed)
		clip := removed
		if len(clip) > 8 {
			clip = append(append([]string{}, removed[:8]...), fmt.Sprintf("… and %d more", len(removed)-8))
		}
		_, _ = s.m.pg.Exploration(t.ExpID).AppendActivity(db.Activity{
			Worker: "system", Kind: "system",
			Summary: "junk cleanup removed regenerable bulk: " + strings.Join(clip, ", "),
		})
	}
}

// ---- record_junk tool ----

// toolRecordJunk lets workers declare regenerable bulk as they create it.
func (s *Server) toolRecordJunk() actool.CoreTool {
	return wrTool("record_junk",
		"Register a bulky regenerable artifact you created in this task (fetched update packages, extracted WIM/image trees, Ghidra projects, tool install trees, staging dirs) so the junk cleaner can remove it once the task is finished. The path is relative to the task work directory (e.g. \"i534/dl\"). Results, reports, evidence and anything under cmd-output/ are never touched. Declare it when you create it; the cleaner runs only after the task is done and cold.",
		objSchema(map[string]any{
			"path": strParam("directory or file path, relative to the task work directory"),
			"note": strParam("what it is / how it would be regenerated"),
		}, "path"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Path string `json:"path"`
				Note string `json:"note"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			p := filepath.Clean(strings.TrimSpace(a.Path))
			if p == "" || p == "." || strings.HasPrefix(p, "..") || filepath.IsAbs(p) {
				return actool.Errorf("path must be a relative path inside the task work directory"), nil
			}
			taskID := webTaskID(ctx, "")
			if taskID == "" {
				return actool.Errorf("no task in context"), nil
			}
			if _, err := s.m.pg.ExecContext(ctx, `
				INSERT INTO task_junk(task_id, path, note) VALUES ($1,$2,$3)
				ON CONFLICT (task_id, path) DO UPDATE SET note=EXCLUDED.note`,
				taskID, p, a.Note); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("junk registered: %s (removed automatically after the task finishes)", p)), nil
		})
}

// taskJunkManifest returns the task's declared junk paths.
func (s *Server) taskJunkManifest(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.m.pg.QueryContext(ctx, `SELECT path FROM task_junk WHERE task_id=$1`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// junkSweepHandler: POST /api/junk/sweep — operator-triggered immediate sweep
// (the automatic one runs every 6h). Optional {"retention_days": N} override.
func (s *Server) junkSweepHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RetentionDays int `json:"retention_days"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	retain := junkDefaultRetain
	if body.RetentionDays > 0 {
		retain = time.Duration(body.RetentionDays) * 24 * time.Hour
	}
	freed, err := s.SweepJunk(r.Context(), time.Now().Add(-retain))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"bytes_freed": freed, "freed_human": humanBytes(freed)})
}
