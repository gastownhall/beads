//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestEmbeddedProvenanceRecordRefusesWisp replays the reporter's script from
// GH #8815 on the embedded engine: `bd provenance record` on a wisp used to
// exit 0 printing "already recorded" while writing nothing (INSERT IGNORE
// swallowed the FK violation on issue_id). It must exit non-zero naming the
// wisp, hint the remedy, never claim "already recorded", and leave by-ref
// empty for the wisp's ref.
func TestEmbeddedProvenanceRecordRefusesWisp(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "pv")
	sha := "0123456789abcdef0123456789abcdef01234567"
	recordArgs := func(id string) []string {
		return []string{"provenance", "record", "--issue", id,
			"--kind", "commit", "--source", "probe", "--ref", sha, "--ref-kind", "git-sha"}
	}

	t.Run("wisp_refusal", func(t *testing.T) {
		wisp := bdCreate(t, bd, dir, "a wisp", "--ephemeral")

		stdout, stderr, exit := bdRunStreams(t, bd, dir, recordArgs(wisp.ID)...)
		if exit == 0 {
			t.Fatalf("record on wisp %s exited 0, want non-zero\nstdout:\n%s\nstderr:\n%s", wisp.ID, stdout, stderr)
		}
		if !strings.Contains(stderr, wisp.ID) || !strings.Contains(stderr, "is a wisp") {
			t.Fatalf("stderr must name %s as a wisp, got:\n%s", wisp.ID, stderr)
		}
		if !strings.Contains(stderr, "bd promote") {
			t.Fatalf("stderr must hint bd promote, got:\n%s", stderr)
		}
		if strings.Contains(stdout, "already recorded") || strings.Contains(stderr, "already recorded") {
			t.Fatalf("refusal must never read as \"already recorded\"\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}

		// The refused event must not exist for the wisp's ref either.
		byRefOut, _, byRefExit := bdRunStreams(t, bd, dir, "provenance", "by-ref", sha, "--json")
		if byRefExit != 0 {
			t.Fatalf("by-ref exited %d:\n%s", byRefExit, byRefOut)
		}
		var events []map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(byRefOut)), &events); err != nil {
			t.Fatalf("by-ref --json output is not a JSON array: %v\n%s", err, byRefOut)
		}
		for _, ev := range events {
			if ev["issue_id"] == wisp.ID {
				t.Fatalf("by-ref lists an event for refused wisp %s: %v", wisp.ID, ev)
			}
		}
	})

	t.Run("wisp_refusal_json", func(t *testing.T) {
		wisp := bdCreate(t, bd, dir, "a wisp for json", "--ephemeral")

		stdout, stderr, exit := bdRunStreams(t, bd, dir, append(recordArgs(wisp.ID), "--json")...)
		if exit == 0 {
			t.Fatalf("record --json on wisp %s exited 0, want non-zero\nstdout:\n%s", wisp.ID, stdout)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &doc); err != nil {
			t.Fatalf("record --json refusal is not a JSON object: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if msg, _ := doc["error"].(string); !strings.Contains(msg, "is a wisp") {
			t.Fatalf("JSON error must name the wisp, got: %v", doc)
		}
		if hint, _ := doc["hint"].(string); !strings.Contains(hint, "bd promote") {
			t.Fatalf("JSON hint must name bd promote, got: %v", doc)
		}
		if _, has := doc["inserted"]; has {
			t.Fatalf("refusal JSON must not carry an inserted key, got: %v", doc)
		}
	})

	t.Run("no_history_refusal", func(t *testing.T) {
		bead := bdCreate(t, bd, dir, "a no-history bead", "--no-history")

		_, stderr, exit := bdRunStreams(t, bd, dir, recordArgs(bead.ID)...)
		if exit == 0 {
			t.Fatalf("record on no-history bead %s exited 0, want non-zero", bead.ID)
		}
		if !strings.Contains(stderr, "is a wisp") || !strings.Contains(stderr, "bd promote") {
			t.Fatalf("stderr must name the wisp and hint bd promote, got:\n%s", stderr)
		}
	})

	t.Run("idempotent_re_record_on_ordinary_issue", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "ordinary")

		stdout, _, exit := bdRunStreams(t, bd, dir, recordArgs(issue.ID)...)
		if exit != 0 || !strings.Contains(stdout, "Recorded") {
			t.Fatalf("first record must print Recorded with exit 0, got exit %d:\n%s", exit, stdout)
		}
		stdout, _, exit = bdRunStreams(t, bd, dir, recordArgs(issue.ID)...)
		if exit != 0 || !strings.Contains(stdout, "already recorded") {
			t.Fatalf("re-record must print already recorded with exit 0, got exit %d:\n%s", exit, stdout)
		}

		byRefOut, _, byRefExit := bdRunStreams(t, bd, dir, "provenance", "by-ref", sha, "--json")
		if byRefExit != 0 {
			t.Fatalf("by-ref exited %d:\n%s", byRefExit, byRefOut)
		}
		var events []map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(byRefOut)), &events); err != nil {
			t.Fatalf("by-ref --json output is not a JSON array: %v\n%s", err, byRefOut)
		}
		if len(events) != 1 || events[0]["issue_id"] != issue.ID {
			t.Fatalf("re-record must leave exactly one event for %s, got: %v", issue.ID, events)
		}
	})

	t.Run("overlong_source_refused", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "overlong source subject")
		longSha := "fedcba9876543210fedcba9876543210fedcba98"

		stdout, stderr, exit := bdRunStreams(t, bd, dir,
			"provenance", "record", "--issue", issue.ID,
			"--kind", "commit", "--source", strings.Repeat("s", 65),
			"--ref", longSha, "--ref-kind", "git-sha")
		if exit == 0 {
			t.Fatalf("record with a 65-char source exited 0, want non-zero\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}

		logOut, _, logExit := bdRunStreams(t, bd, dir, "provenance", "log", issue.ID, "--json")
		if logExit != 0 {
			t.Fatalf("log exited %d:\n%s", logExit, logOut)
		}
		var events []map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(logOut)), &events); err != nil {
			t.Fatalf("log --json output is not a JSON array: %v\n%s", err, logOut)
		}
		if len(events) != 0 {
			t.Fatalf("refused over-long source stored %d events, want 0 (truncated or otherwise): %v", len(events), events)
		}
	})

	t.Run("promote_then_record_succeeds", func(t *testing.T) {
		wisp := bdCreate(t, bd, dir, "a wisp to promote", "--ephemeral")

		out := bdPromote(t, bd, dir, wisp.ID)
		if !strings.Contains(out, "Promoted") {
			t.Fatalf("promote output must confirm, got:\n%s", out)
		}

		stdout, _, exit := bdRunStreams(t, bd, dir, recordArgs(wisp.ID)...)
		if exit != 0 {
			t.Fatalf("record after promote exited %d, want 0", exit)
		}
		if !strings.Contains(stdout, "Recorded") {
			t.Fatalf("record after promote must print Recorded, got:\n%s", stdout)
		}
	})
}
