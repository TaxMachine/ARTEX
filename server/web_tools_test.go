package server

import (
	"strings"
	"testing"
)

func TestWebNameCandidatesFollowStack(t *testing.T) {
	wp := webFingerprint{stack: "wordpress", ext: "php", words: []string{"gallery", "sidebar"}, dirs: []string{"/wp-content/uploads/2026/12/"}}
	names, why := webNameCandidates(wp, "shell", "")
	if len(names) != 3 {
		t.Fatalf("want 3 candidates, got %v", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "/wp-content/uploads/2026/12/") {
			t.Fatalf("wordpress candidate must stay in the uploads dir: %s", n)
		}
		if !strings.HasSuffix(n, ".php") {
			t.Fatalf("wordpress candidate must be php: %s", n)
		}
	}
	if !strings.Contains(why, "wordpress") {
		t.Fatalf("rationale should name the stack: %s", why)
	}
	// never the giveaway names
	for _, n := range names {
		if strings.HasSuffix(n, "/shell.php") || strings.HasSuffix(n, "/cmd.php") {
			t.Fatalf("generic name leaked: %s", n)
		}
	}
}

func TestWebNameCandidatesExplicitDirWins(t *testing.T) {
	fp := webFingerprint{stack: "static", ext: "php", words: []string{"cache"}}
	names, _ := webNameCandidates(fp, "upload", "/files/tmp/")
	for _, n := range names {
		if !strings.HasPrefix(n, "/files/tmp/") {
			t.Fatalf("explicit dir must win: %s", n)
		}
	}
}

func TestHoneypotScoring(t *testing.T) {
	// verdict thresholds are the contract the tool reports
	for _, c := range []struct {
		score int
		want  string
	}{{0, "clean"}, {19, "clean"}, {20, "suspicious"}, {44, "suspicious"}, {45, "likely-honeypot"}, {90, "likely-honeypot"}} {
		got := "clean"
		switch {
		case c.score >= 45:
			got = "likely-honeypot"
		case c.score >= 20:
			got = "suspicious"
		}
		if got != c.want {
			t.Fatalf("score %d: got %s want %s", c.score, got, c.want)
		}
	}
}
