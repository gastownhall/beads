//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

const (
	provTestAt  = "2026-01-01T00:00:00Z"
	provTestSHA = "0123456789abcdef0123456789abcdef01234567"
)

func provCount(t *testing.T, db *sql.DB, issueID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM provenance_events WHERE issue_id = ?", issueID).Scan(&n); err != nil {
		t.Fatalf("count provenance_events for %s: %v", issueID, err)
	}
	return n
}

func provCountAll(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM provenance_events").Scan(&n); err != nil {
		t.Fatalf("count provenance_events: %v", err)
	}
	return n
}

// provRun returns stdout and fails the test unless the command succeeded
// without hitting the nil-store seam.
func provRun(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, args...)
	if err != nil {
		t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, "storage is nil") {
		t.Fatalf("bd %s hit the direct-store seam:\n%s%s", strings.Join(args, " "), stdout, stderr)
	}
	return stdout
}

// provRunFail returns combined output and fails the test unless the command
// failed.
func provRunFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, args...)
	if err == nil {
		t.Fatalf("bd %s should have failed; got:\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), stdout, stderr)
	}
	return stdout + stderr
}

func provRecordJSON(t *testing.T, bd, dir string, args ...string) map[string]any {
	t.Helper()
	out := provRun(t, bd, dir, append([]string{"provenance", "record", "--json"}, args...)...)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("parse provenance record JSON: %v\n%s", err, out)
	}
	return m
}

func provEventsJSON(t *testing.T, bd, dir string, args ...string) []types.ProvenanceEvent {
	t.Helper()
	out := provRun(t, bd, dir, append(args, "--json")...)
	var events []types.ProvenanceEvent
	if err := json.Unmarshal([]byte(out), &events); err != nil {
		t.Fatalf("parse %s JSON: %v\n%s", strings.Join(args, " "), err, out)
	}
	return events
}

// provClaimID is the deterministic id of a ref-less claim at provTestAt.
func provClaimID(t *testing.T, issueID, source string) string {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, provTestAt)
	if err != nil {
		t.Fatal(err)
	}
	return issueops.ProvenanceEventID(types.ProvenanceEvent{
		IssueID: issueID, Kind: types.ProvKind("claim"), Source: source, OccurredAt: &ts,
	})
}

// TestProxiedServerProvenance covers the GH#8694 (bd-oof3yk) port of
// `bd provenance record|log|by-ref` to proxied-server mode: before it, record
// and log died with "cannot resolve issue ID ...: storage is nil" (and by-ref
// called the nil store) because provenance.go had no usesProxiedServer()
// branch — the same direct-store seam #5361 closed for relate/human.
func TestProxiedServerProvenance(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	// AC-1
	t.Run("record_json", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv1")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")

		m := provRecordJSON(t, bd, p.dir, "--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt)
		if inserted, _ := m["inserted"].(bool); !inserted {
			t.Errorf("expected inserted=true: %v", m)
		}
		if m["issue_id"] != x.ID || m["kind"] != "claim" {
			t.Errorf("expected issue_id=%s kind=claim: %v", x.ID, m)
		}
		want := provClaimID(t, x.ID, "s")
		if m["id"] != want {
			t.Errorf("expected deterministic id %s, got %v", want, m["id"])
		}

		db := openProxiedDB(t, p)
		var n int
		if err := db.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM provenance_events WHERE id = ? AND issue_id = ? AND kind = 'claim' AND source = 's'",
			want, x.ID).Scan(&n); err != nil {
			t.Fatalf("count matching row: %v", err)
		}
		if n != 1 {
			t.Errorf("expected exactly 1 matching provenance row, got %d", n)
		}
	})

	// AC-2
	t.Run("record_then_log_roundtrip", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv2")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")

		provRecordJSON(t, bd, p.dir, "--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt)
		provRecordJSON(t, bd, p.dir, "--issue", x.ID, "--kind", "commit", "--source", "git-hook",
			"--ref", provTestSHA, "--ref-kind", "git-sha")

		all := provEventsJSON(t, bd, p.dir, "provenance", "log", x.ID)
		if len(all) != 2 {
			t.Fatalf("expected 2 provenance events for %s, got %d: %+v", x.ID, len(all), all)
		}
		kinds := map[types.ProvKind]bool{}
		for _, ev := range all {
			if ev.IssueID != x.ID {
				t.Errorf("event %s bound to %s, want %s", ev.ID, ev.IssueID, x.ID)
			}
			kinds[ev.Kind] = true
		}
		if !kinds["claim"] || !kinds["commit"] {
			t.Errorf("expected claim and commit events, got %+v", all)
		}

		commits := provEventsJSON(t, bd, p.dir, "provenance", "log", x.ID, "--kind", "commit")
		if len(commits) != 1 || commits[0].Kind != "commit" {
			t.Fatalf("expected only the commit event with --kind commit, got %+v", commits)
		}
		if commits[0].Ref == nil || *commits[0].Ref != provTestSHA {
			t.Errorf("expected commit event ref %s, got %+v", provTestSHA, commits[0])
		}
	})

	// AC-3
	t.Run("log_without_events_prints_empty_array", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv3")
		y := bdProxiedCreate(t, bd, p.dir, "no provenance", "--type", "task")

		out := provRun(t, bd, p.dir, "provenance", "log", y.ID, "--json")
		if strings.TrimSpace(out) != "[]" {
			t.Errorf("expected [] for an issue with no events, got %q", out)
		}
		text := provRun(t, bd, p.dir, "provenance", "log", y.ID)
		if !strings.Contains(text, "No provenance events") {
			t.Errorf("expected 'No provenance events' text output, got %q", text)
		}
	})

	// AC-4
	t.Run("by_ref_lists_bound_event", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv4")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")

		m := provRecordJSON(t, bd, p.dir, "--issue", x.ID, "--kind", "commit", "--source", "git-hook",
			"--ref", provTestSHA, "--ref-kind", "git-sha")

		events := provEventsJSON(t, bd, p.dir, "provenance", "by-ref", provTestSHA)
		if len(events) != 1 {
			t.Fatalf("expected 1 event bound to %s, got %d: %+v", provTestSHA, len(events), events)
		}
		ev := events[0]
		if ev.ID != m["id"] || ev.IssueID != x.ID || ev.Kind != "commit" {
			t.Errorf("by-ref returned the wrong event: %+v (recorded %v)", ev, m)
		}
		if ev.RefKind == nil || *ev.RefKind != "git-sha" {
			t.Errorf("expected ref_kind git-sha, got %+v", ev)
		}

		// An unknown ref is not an error: it lists nothing.
		out := provRun(t, bd, p.dir, "provenance", "by-ref", "no-such-ref", "--json")
		if strings.TrimSpace(out) != "[]" {
			t.Errorf("expected [] for an unknown ref, got %q", out)
		}
	})

	// AC-5
	t.Run("insert_mints_one_commit", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv5")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")

		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		provRecordJSON(t, bd, p.dir, "--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt)

		if n := readDoltLogCountSince(t, db, head); n != 1 {
			t.Errorf("expected exactly 1 Dolt commit for a new provenance event, got %d", n)
		}
		want := "bd: provenance claim " + x.ID
		if msg := readDoltLogTopMessage(t, db); msg != want {
			t.Errorf("expected commit message %q, got %q", want, msg)
		}
	})

	// AC-6
	t.Run("duplicate_record_is_noop_without_commit", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv6")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")
		args := []string{"--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt}

		first := provRecordJSON(t, bd, p.dir, args...)

		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)
		rows := provCount(t, db, x.ID)

		second := provRecordJSON(t, bd, p.dir, args...)
		if inserted, ok := second["inserted"].(bool); !ok || inserted {
			t.Errorf("expected inserted=false on the duplicate record: %v", second)
		}
		if second["id"] != first["id"] {
			t.Errorf("duplicate record returned id %v, want %v", second["id"], first["id"])
		}
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit for a duplicate record, got %d", n)
		}
		if got := provCount(t, db, x.ID); got != rows {
			t.Errorf("duplicate record changed the row count: %d -> %d", rows, got)
		}
	})

	// AC-7
	t.Run("missing_issue_clean_error_not_storage_nil", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv7")
		bdProxiedCreate(t, bd, p.dir, "bystander", "--type", "task")
		const missing = "pv7-nonexistent"

		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		cases := map[string][]string{
			"record":      {"provenance", "record", "--issue", missing, "--kind", "claim", "--source", "s", "--at", provTestAt},
			"record_json": {"provenance", "record", "--issue", missing, "--kind", "claim", "--source", "s", "--at", provTestAt, "--json"},
			"log":         {"provenance", "log", missing},
			"log_json":    {"provenance", "log", missing, "--json"},
		}
		for name, args := range cases {
			// --json reports the error as a JSON string, quotes escaped.
			out := strings.ReplaceAll(provRunFail(t, bd, p.dir, args...), `\"`, `"`)
			if !strings.Contains(out, `no issue found matching "`+missing+`"`) {
				t.Errorf("%s: expected the not-found wording, got:\n%s", name, out)
			}
			if strings.Contains(out, "storage is nil") {
				t.Errorf("%s: opaque 'storage is nil' error leaked through:\n%s", name, out)
			}
		}
		if n := provCountAll(t, db); n != 0 {
			t.Errorf("expected no provenance rows after the refusals, got %d", n)
		}
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit after the refusals, got %d", n)
		}
	})

	t.Run("text_output", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv8")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")
		id := provClaimID(t, x.ID, "s")
		args := []string{"provenance", "record", "--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt}

		out := provRun(t, bd, p.dir, args...)
		if want := "Recorded claim provenance " + id + " on " + x.ID; !strings.Contains(out, want) {
			t.Errorf("expected %q in first record output, got %q", want, out)
		}
		out = provRun(t, bd, p.dir, args...)
		if want := "Provenance claim already recorded (id " + id + ")"; !strings.Contains(out, want) {
			t.Errorf("expected %q in duplicate record output, got %q", want, out)
		}
		out = provRun(t, bd, p.dir, "provenance", "log", x.ID)
		if !strings.Contains(out, "claim") || !strings.Contains(out, x.ID) || !strings.Contains(out, "(s)") {
			t.Errorf("expected the claim event in text log output, got %q", out)
		}
	})

	t.Run("refusals_write_nothing", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv9")
		x := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")
		wisp := bdProxiedCreate(t, bd, p.dir, "provenance wisp", "--ephemeral")

		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		// Flag validation fails before any transaction.
		out := provRunFail(t, bd, p.dir, "provenance", "record", "--issue", x.ID, "--kind", "bogus", "--source", "s", "--at", provTestAt)
		if !strings.Contains(out, "unknown kind") {
			t.Errorf("expected the unknown-kind refusal, got:\n%s", out)
		}
		if strings.Contains(out, "storage is nil") || strings.Contains(out, "no issue found") {
			t.Errorf("invalid --kind should fail flag validation, got:\n%s", out)
		}
		// --readonly still refuses the write (proxied mode refuses strict
		// readonly when the store opens, before the verb runs).
		out = provRunFail(t, bd, p.dir, "--readonly", "provenance", "record", "--issue", x.ID, "--kind", "claim", "--source", "s", "--at", provTestAt)
		if !strings.Contains(out, "readonly") && !strings.Contains(out, "read-only") {
			t.Errorf("expected the read-only refusal, got:\n%s", out)
		}
		// A wisp resolves (as `bd show` resolves it) but cannot carry a
		// provenance row: the issue FK keeps it out. The shared issueops
		// INSERT IGNORE turns that FK failure into a non-insert, exactly as on
		// the direct route, so it writes no row and mints no commit.
		stdout, stderr, _ := bdProxiedRunBuffers(t, bd, p.dir,
			"provenance", "record", "--issue", wisp.ID, "--kind", "claim", "--source", "s", "--at", provTestAt)
		if out := stdout + stderr; strings.Contains(out, "storage is nil") || strings.Contains(out, "no issue found") {
			t.Errorf("wisp record should resolve the wisp id, got:\n%s", out)
		}
		// Reading a wisp's log resolves and lists nothing.
		if got := strings.TrimSpace(provRun(t, bd, p.dir, "provenance", "log", wisp.ID, "--json")); got != "[]" {
			t.Errorf("expected [] for a wisp's log, got %q", got)
		}

		if n := provCountAll(t, db); n != 0 {
			t.Errorf("expected no provenance rows after the refusals, got %d", n)
		}
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit after the refusals, got %d", n)
		}
	})
}
