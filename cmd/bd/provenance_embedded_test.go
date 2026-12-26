//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestEmbeddedProvenanceRecordRefusesWisp replays the GH #8815 (bd-4kuqnx)
// script on the reporter's engine. Recording provenance on a wisp printed
// "• Provenance commit already recorded" and exited 0 while storing nothing:
// INSERT IGNORE swallowed the provenance_events -> issues FK violation. It now
// fails, names the wisp, and points at bd promote; an ordinary issue keeps the
// idempotent record, and a value too long for its column fails instead of
// being stored truncated.
func TestEmbeddedProvenanceRecordRefusesWisp(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "pv")

	const sha = "0123456789abcdef0123456789abcdef01234567"
	record := func(issueID string, extra ...string) []string {
		args := []string{"provenance", "record", "--issue", issueID, "--kind", "commit",
			"--source", "probe", "--ref", sha, "--ref-kind", "git-sha"}
		return append(args, extra...)
	}
	byRefIssues := func(t *testing.T) map[string]int {
		t.Helper()
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "provenance", "by-ref", sha, "--json")
		if exit != 0 {
			t.Fatalf("by-ref exited %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		var events []types.ProvenanceEvent
		if err := json.Unmarshal([]byte(stdout), &events); err != nil {
			t.Fatalf("parse by-ref JSON: %v\n%s", err, stdout)
		}
		got := map[string]int{}
		for _, ev := range events {
			got[ev.IssueID]++
		}
		return got
	}
	assertRefused := func(t *testing.T, issueID string) {
		t.Helper()
		stdout, stderr, exit := bdRunStreams(t, bd, dir, record(issueID)...)
		if exit != 1 {
			t.Fatalf("record on wisp %s exited %d, want 1\nstdout:\n%s\nstderr:\n%s", issueID, exit, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, "already recorded") {
			t.Fatalf("record on wisp %s still reports \"already recorded\"\nstdout:\n%s\nstderr:\n%s", issueID, stdout, stderr)
		}
		for _, want := range []string{issueID + " is a wisp", "bd promote " + issueID} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr does not contain %q:\n%s", want, stderr)
			}
		}
		if n := byRefIssues(t)[issueID]; n != 0 {
			t.Fatalf("by-ref lists %d events on wisp %s, want 0", n, issueID)
		}
	}

	wisp := bdCreate(t, bd, dir, "a wisp", "--ephemeral")
	ordinary := bdCreate(t, bd, dir, "ordinary")

	t.Run("wisp_refused", func(t *testing.T) {
		assertRefused(t, wisp.ID)
	})

	t.Run("wisp_refused_json", func(t *testing.T) {
		stdout, stderr, exit := bdRunStreams(t, bd, dir, record(wisp.ID, "--json")...)
		if exit != 1 {
			t.Fatalf("record --json on wisp exited %d, want 1\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(stdout), &obj); err != nil {
			t.Fatalf("parse JSON error object: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, ok := obj["inserted"]; ok {
			t.Fatalf("JSON reports an inserted key on a refusal: %s", stdout)
		}
		msg, _ := obj["error"].(string)
		hint, _ := obj["hint"].(string)
		if !strings.Contains(msg, wisp.ID+" is a wisp") || !strings.Contains(hint, "bd promote "+wisp.ID) {
			t.Fatalf("JSON error/hint do not name the wisp and bd promote: %s", stdout)
		}
	})

	t.Run("no_history_refused", func(t *testing.T) {
		noHistory := bdCreate(t, bd, dir, "no history", "--no-history")
		assertRefused(t, noHistory.ID)
	})

	t.Run("ordinary_idempotent", func(t *testing.T) {
		stdout, stderr, exit := bdRunStreams(t, bd, dir, record(ordinary.ID)...)
		if exit != 0 || !strings.Contains(stdout, "Recorded commit provenance") {
			t.Fatalf("first record on %s exited %d\nstdout:\n%s\nstderr:\n%s", ordinary.ID, exit, stdout, stderr)
		}
		stdout, stderr, exit = bdRunStreams(t, bd, dir, record(ordinary.ID)...)
		if exit != 0 || !strings.Contains(stdout, "already recorded") {
			t.Fatalf("second record on %s exited %d, want the idempotent no-op\nstdout:\n%s\nstderr:\n%s", ordinary.ID, exit, stdout, stderr)
		}
		got := byRefIssues(t)
		if got[ordinary.ID] != 1 || got[wisp.ID] != 0 || len(got) != 1 {
			t.Fatalf("by-ref issues = %v, want exactly one event on %s", got, ordinary.ID)
		}
	})

	t.Run("record_after_promote", func(t *testing.T) {
		bdPromote(t, bd, dir, wisp.ID)
		stdout, stderr, exit := bdRunStreams(t, bd, dir, record(wisp.ID)...)
		if exit != 0 || !strings.Contains(stdout, "Recorded commit provenance") {
			t.Fatalf("record after promote exited %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if n := byRefIssues(t)[wisp.ID]; n != 1 {
			t.Fatalf("by-ref lists %d events on promoted %s, want 1", n, wisp.ID)
		}
	})

	t.Run("overlong_source_refused", func(t *testing.T) {
		const otherSHA = "fedcbafedcbafedcbafedcbafedcbafedcbafedc"
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "provenance", "record", "--issue", ordinary.ID,
			"--kind", "commit", "--source", strings.Repeat("s", 65), "--ref", otherSHA, "--ref-kind", "git-sha")
		if exit != 1 {
			t.Fatalf("record with a 65-character source exited %d, want 1\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		stdout, stderr, exit = bdRunStreams(t, bd, dir, "provenance", "by-ref", otherSHA, "--json")
		if exit != 0 {
			t.Fatalf("by-ref exited %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		var events []types.ProvenanceEvent
		if err := json.Unmarshal([]byte(stdout), &events); err != nil {
			t.Fatalf("parse by-ref JSON: %v\n%s", err, stdout)
		}
		if len(events) != 0 {
			t.Fatalf("a refused over-long source stored %d events (source %q)", len(events), events[0].Source)
		}
	})
}
