//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// TestProxiedServerProvenance covers the port of `bd provenance record`,
// `log` and `by-ref` to proxied-server mode (GH#8694): before it, `record`
// and `log` died during issue-ID resolution with the opaque
// "cannot resolve issue ID ...: storage is nil" (id_parser.go) because
// provenance.go had no usesProxiedServer() branch — the same direct-store
// seam #5361 closed for relate/human — and `by-ref` called its read on the
// same nil store. Record mints the same `bd: provenance <kind> <issue-id>`
// Dolt commit the direct route's store mints, and a duplicate insert
// commits nothing.
func TestProxiedServerProvenance(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	// countProvEventRows counts the provenance_events rows for one event id.
	countProvEventRows := func(t *testing.T, db *sql.DB, id string) int {
		t.Helper()
		var n int
		err := db.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM provenance_events WHERE id = ?", id).Scan(&n)
		if err != nil {
			t.Fatalf("count provenance_events rows for %s: %v", id, err)
		}
		return n
	}

	// bdProxiedProvenance runs a provenance verb in a proxied-server project
	// and fails the test unless it exited 0; it returns stdout.
	bdProxiedProvenance := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, args...)
		if err != nil {
			t.Fatalf("bd %s failed in proxied mode: %v\nstdout:\n%s\nstderr:\n%s",
				strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}

	// bdProxiedProvenanceFail is bdProxiedProvenance for a verb that must
	// exit non-zero; it returns stdout and stderr combined, the surface the
	// wording assertions read.
	bdProxiedProvenanceFail := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, args...)
		if err == nil {
			t.Fatalf("bd %s should have failed in proxied mode; got:\nstdout:\n%s\nstderr:\n%s",
				strings.Join(args, " "), stdout, stderr)
		}
		return stdout + stderr
	}

	t.Run("record_then_log_roundtrip", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv1")
		issue := bdProxiedCreate(t, bd, p.dir, "provenance subject", "--type", "task")
		// The report's baseline: `bd show` resolved this id fine while the
		// provenance verbs died on the nil store.
		bdProxiedShow(t, bd, p.dir, issue.ID)

		// AC-1: a ref-less claim keyed by --at records, and the JSON names
		// the deterministic id the store minted.
		out := bdProxiedProvenance(t, p.dir,
			"provenance", "record", "--issue", issue.ID, "--kind", "claim",
			"--source", "repro", "--at", "2026-01-01T00:00:00Z", "--json")
		var rec map[string]any
		if err := json.Unmarshal([]byte(out), &rec); err != nil {
			t.Fatalf("parse record JSON: %v\n%s", err, out)
		}
		if rec["inserted"] != true {
			t.Errorf("record: expected inserted=true, got %v\n%s", rec["inserted"], out)
		}
		if rec["issue_id"] != issue.ID {
			t.Errorf("record: expected issue_id=%s, got %v", issue.ID, rec["issue_id"])
		}
		if rec["kind"] != "claim" {
			t.Errorf("record: expected kind=claim, got %v", rec["kind"])
		}
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		wantID := issueops.ProvenanceEventID(types.ProvenanceEvent{
			IssueID: issue.ID, Kind: types.ProvClaim, Source: "repro", OccurredAt: &at})
		if rec["id"] != wantID {
			t.Errorf("record: expected deterministic id %s, got %v", wantID, rec["id"])
		}

		// Exactly one matching row exists.
		db := openProxiedDB(t, p)
		if n := countProvEventRows(t, db, wantID); n != 1 {
			t.Errorf("expected exactly 1 provenance_events row for %s, got %d", wantID, n)
		}

		// AC-2: a commit event bound to a git-sha ref records too, then log
		// lists both events, and --kind narrows to the one kind.
		sha40 := strings.Repeat("4f2a", 10)
		out2 := bdProxiedProvenance(t, p.dir,
			"provenance", "record", "--issue", issue.ID, "--kind", "commit",
			"--source", "repro", "--ref", sha40, "--ref-kind", "git-sha", "--json")
		var rec2 map[string]any
		if err := json.Unmarshal([]byte(out2), &rec2); err != nil {
			t.Fatalf("parse record JSON: %v\n%s", err, out2)
		}
		if rec2["inserted"] != true {
			t.Errorf("record commit: expected inserted=true, got %v\n%s", rec2["inserted"], out2)
		}

		logOut := bdProxiedProvenance(t, p.dir, "provenance", "log", issue.ID, "--json")
		var events []map[string]any
		if err := json.Unmarshal([]byte(logOut), &events); err != nil {
			t.Fatalf("parse log JSON: %v\n%s", err, logOut)
		}
		if len(events) != 2 {
			t.Fatalf("expected 2 provenance events for %s, got %d:\n%s", issue.ID, len(events), logOut)
		}
		kinds := map[string]bool{}
		for _, ev := range events {
			kinds[ev["kind"].(string)] = true
			if ev["issue_id"] != issue.ID {
				t.Errorf("event issue_id=%v, want %s", ev["issue_id"], issue.ID)
			}
		}
		if !kinds["claim"] || !kinds["commit"] {
			t.Errorf("expected a claim and a commit event, got kinds %v\n%s", kinds, logOut)
		}

		commitOut := bdProxiedProvenance(t, p.dir, "provenance", "log", issue.ID, "--kind", "commit", "--json")
		var filtered []map[string]any
		if err := json.Unmarshal([]byte(commitOut), &filtered); err != nil {
			t.Fatalf("parse filtered log JSON: %v\n%s", err, commitOut)
		}
		if len(filtered) != 1 || filtered[0]["kind"] != "commit" {
			t.Errorf("expected only the commit event with --kind commit, got:\n%s", commitOut)
		}
		if filtered[0]["ref"] != sha40 {
			t.Errorf("expected ref %s on the commit event, got %v", sha40, filtered[0]["ref"])
		}
		if filtered[0]["ref_kind"] != "git-sha" {
			t.Errorf("expected ref_kind git-sha, got %v", filtered[0]["ref_kind"])
		}
	})

	t.Run("log_without_events_prints_empty_array", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv2")
		y := bdProxiedCreate(t, bd, p.dir, "no provenance events", "--type", "task")

		out := bdProxiedProvenance(t, p.dir, "provenance", "log", y.ID, "--json")
		if strings.TrimSpace(out) != "[]" {
			t.Errorf("expected [] for an issue with no events, got %q", out)
		}
	})

	t.Run("by_ref_lists_bound_event", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv3")
		issue := bdProxiedCreate(t, bd, p.dir, "by-ref subject", "--type", "task")

		sha40 := strings.Repeat("97c1", 10)
		bdProxiedProvenance(t, p.dir,
			"provenance", "record", "--issue", issue.ID, "--kind", "commit",
			"--source", "repro", "--ref", sha40, "--ref-kind", "git-sha", "--json")

		out := bdProxiedProvenance(t, p.dir, "provenance", "by-ref", sha40, "--json")
		var events []map[string]any
		if err := json.Unmarshal([]byte(out), &events); err != nil {
			t.Fatalf("parse by-ref JSON: %v\n%s", err, out)
		}
		if len(events) != 1 {
			t.Fatalf("expected exactly 1 event bound to %s, got %d:\n%s", sha40, len(events), out)
		}
		if events[0]["issue_id"] != issue.ID || events[0]["kind"] != "commit" {
			t.Errorf("by-ref returned the wrong event:\n%s", out)
		}

		// An unknown ref prints the same empty array log prints.
		unknown := bdProxiedProvenance(t, p.dir, "provenance", "by-ref", strings.Repeat("00c0", 10), "--json")
		if strings.TrimSpace(unknown) != "[]" {
			t.Errorf("expected [] for an unknown ref, got %q", unknown)
		}
	})

	t.Run("insert_mints_one_commit", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv4")
		issue := bdProxiedCreate(t, bd, p.dir, "commit-count subject", "--type", "task")

		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		out := bdProxiedProvenance(t, p.dir,
			"provenance", "record", "--issue", issue.ID, "--kind", "claim",
			"--source", "repro", "--at", "2026-02-02T00:00:00Z", "--json")
		var rec map[string]any
		if err := json.Unmarshal([]byte(out), &rec); err != nil {
			t.Fatalf("parse record JSON: %v\n%s", err, out)
		}
		if rec["inserted"] != true {
			t.Errorf("record: expected inserted=true, got %v\n%s", rec["inserted"], out)
		}

		// Exactly one new Dolt commit, named as the direct route's store
		// names it (internal/storage/dolt/provenance.go).
		if n := readDoltLogCountSince(t, db, head); n != 1 {
			t.Errorf("expected exactly 1 new Dolt commit for the insert, got %d", n)
		}
		wantMsg := fmt.Sprintf("bd: provenance claim %s", issue.ID)
		if msg := readDoltLogTopMessage(t, db); msg != wantMsg {
			t.Errorf("expected commit message %q, got %q", wantMsg, msg)
		}
	})

	t.Run("duplicate_record_is_noop_without_commit", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv5")
		issue := bdProxiedCreate(t, bd, p.dir, "idempotent subject", "--type", "task")
		db := openProxiedDB(t, p)

		args := []string{"provenance", "record", "--issue", issue.ID, "--kind", "claim",
			"--source", "repro", "--at", "2026-03-03T00:00:00Z", "--json"}
		first := bdProxiedProvenance(t, p.dir, args...)
		var rec1 map[string]any
		if err := json.Unmarshal([]byte(first), &rec1); err != nil {
			t.Fatalf("parse record JSON: %v\n%s", err, first)
		}
		if rec1["inserted"] != true {
			t.Fatalf("first record: expected inserted=true, got %v\n%s", rec1["inserted"], first)
		}
		wantID := rec1["id"].(string)

		head := readDoltHead(t, db)

		second := bdProxiedProvenance(t, p.dir, args...)
		var rec2 map[string]any
		if err := json.Unmarshal([]byte(second), &rec2); err != nil {
			t.Fatalf("parse record JSON: %v\n%s", err, second)
		}
		if rec2["inserted"] != false {
			t.Errorf("duplicate record: expected inserted=false, got %v\n%s", rec2["inserted"], second)
		}
		if rec2["id"] != wantID {
			t.Errorf("duplicate record: expected the same id %s, got %v", wantID, rec2["id"])
		}

		// No new Dolt commit, and the row count is unchanged.
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no new Dolt commit for a duplicate record, got %d", n)
		}
		if n := countProvEventRows(t, db, wantID); n != 1 {
			t.Errorf("expected the duplicate to leave exactly 1 row, got %d", n)
		}
	})

	t.Run("missing_issue_clean_error_not_storage_nil", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv6")
		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		missing := "pv-nonexistent"
		// Both verbs, with and without --json: the classic wording, and the
		// opaque nil-store death is gone.
		for _, args := range [][]string{
			{"provenance", "record", "--issue", missing, "--kind", "claim", "--source", "repro", "--at", "2026-01-01T00:00:00Z"},
			{"provenance", "record", "--issue", missing, "--kind", "claim", "--source", "repro", "--at", "2026-01-01T00:00:00Z", "--json"},
			{"provenance", "log", missing},
			{"provenance", "log", missing, "--json"},
		} {
			out := bdProxiedProvenanceFail(t, p.dir, args...)
			if !strings.Contains(out, "no issue found matching") || !strings.Contains(out, missing) {
				t.Errorf("bd %s: expected 'no issue found matching %q', got:\n%s",
					strings.Join(args, " "), missing, out)
			}
			if strings.Contains(out, "storage is nil") {
				t.Errorf("bd %s: opaque 'storage is nil' error leaked through:\n%s", strings.Join(args, " "), out)
			}
		}

		// Nothing was written: no row, no commit.
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit for a missing issue, got %d", n)
		}
		var rows int
		err := db.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM provenance_events").Scan(&rows)
		if err != nil {
			t.Fatalf("count provenance_events: %v", err)
		}
		if rows != 0 {
			t.Errorf("expected 0 provenance_events rows, got %d", rows)
		}
	})

	t.Run("text_output", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv7")
		issue := bdProxiedCreate(t, bd, p.dir, "text output subject", "--type", "task")

		args := []string{"provenance", "record", "--issue", issue.ID, "--kind", "claim",
			"--source", "repro", "--at", "2026-04-04T00:00:00Z"}
		out := bdProxiedProvenance(t, p.dir, args...)
		if !strings.Contains(out, "Recorded claim provenance") {
			t.Errorf("expected the 'Recorded claim provenance' line, got:\n%s", out)
		}
		// A re-run is the idempotent no-op: the • line, not a second ✓ line.
		out = bdProxiedProvenance(t, p.dir, args...)
		if !strings.Contains(out, "Provenance claim already recorded") {
			t.Errorf("expected the 'Provenance claim already recorded' line, got:\n%s", out)
		}
	})

	t.Run("invalid_kind_fails_before_any_transaction", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv8")
		issue := bdProxiedCreate(t, bd, p.dir, "invalid kind subject", "--type", "task")
		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		out := bdProxiedProvenanceFail(t, p.dir,
			"provenance", "record", "--issue", issue.ID, "--kind", "bogus",
			"--source", "repro", "--at", "2026-01-01T00:00:00Z")
		if !strings.Contains(out, "unknown kind") {
			t.Errorf("expected the unknown-kind refusal, got:\n%s", out)
		}
		if strings.Contains(out, "storage is nil") {
			t.Errorf("opaque 'storage is nil' error leaked through:\n%s", out)
		}
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit for a refused record, got %d", n)
		}
	})

	t.Run("readonly_record_still_refuses", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv9")
		issue := bdProxiedCreate(t, bd, p.dir, "readonly subject", "--type", "task")

		// --readonly refuses before any provenance write. On a proxied-server
		// workspace the store itself refuses to open under strict readonly,
		// so the refusal fires even earlier than the command's own
		// CheckReadonly.
		out := bdProxiedProvenanceFail(t, p.dir,
			"--readonly", "provenance", "record", "--issue", issue.ID,
			"--kind", "claim", "--source", "repro", "--at", "2026-01-01T00:00:00Z")
		if !strings.Contains(strings.ToLower(out), "readonly") {
			t.Errorf("expected the read-only refusal, got:\n%s", out)
		}
	})

	t.Run("record_on_wisp_id_resolves_like_direct", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pv10")
		// The direct route's resolver resolves wisps too (id_parser:
		// "issues and wisps alike"), so the proxied lookup must resolve
		// this id rather than refuse it. But the provenance_events FK
		// references issues(id), and INSERT IGNORE swallows the
		// violation, so recording on a wisp is the silent no-op both
		// routes produce: the • already-recorded line, no row, no
		// commit.
		wisp := bdProxiedCreate(t, bd, p.dir, "provenance wisp", "--ephemeral")
		db := openProxiedDB(t, p)
		head := readDoltHead(t, db)

		out := bdProxiedProvenance(t, p.dir,
			"provenance", "record", "--issue", wisp.ID, "--kind", "claim",
			"--source", "repro", "--at", "2026-01-01T00:00:00Z")
		if strings.Contains(out, "storage is nil") {
			t.Errorf("opaque 'storage is nil' error leaked through:\n%s", out)
		}
		if strings.Contains(out, "no issue found matching") {
			t.Errorf("the wisp id resolved on the direct route must resolve here too (GetIssueOrWisp), got:\n%s", out)
		}
		if !strings.Contains(out, "already recorded") {
			t.Errorf("expected the silent already-recorded no-op on a wisp id, got:\n%s", out)
		}
		if n := readDoltLogCountSince(t, db, head); n != 0 {
			t.Errorf("expected no Dolt commit for a record on a wisp id, got %d", n)
		}
		var rows int
		err := db.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM provenance_events").Scan(&rows)
		if err != nil {
			t.Fatalf("count provenance_events: %v", err)
		}
		if rows != 0 {
			t.Errorf("expected 0 provenance_events rows, got %d", rows)
		}
	})
}
