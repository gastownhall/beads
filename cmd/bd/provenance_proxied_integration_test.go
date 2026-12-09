//go:build cgo

package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

const provTestSHA = "0123456789abcdef0123456789abcdef01234567"

// provRecordArgs is the issue's flow (GH#8694): bind a git commit to an issue.
func provRecordArgs(issueArg string, extra ...string) []string {
	return append([]string{"provenance", "record", "--issue", issueArg, "--kind", "commit",
		"--source", "git-hook", "--ref", provTestSHA, "--ref-kind", "git-sha"}, extra...)
}

// provCommitID is the deterministic id the record above gets for issueID.
func provCommitID(issueID string) string {
	ref, refKind := provTestSHA, "git-sha"
	return issueops.ProvenanceEventID(types.ProvenanceEvent{
		IssueID: issueID, Kind: types.ProvCommit, Source: "git-hook", Ref: &ref, RefKind: &refKind,
	})
}

// bareHash is an issue id without its prefix, the partial form a user types.
func bareHash(id string) string {
	return id[strings.Index(id, "-")+1:]
}

// provDoltCommitTables lists the tables a Dolt commit changed.
func provDoltCommitTables(t *testing.T, db *sql.DB, commit string) []string {
	t.Helper()
	rows, err := db.Query("SELECT table_name FROM dolt_diff WHERE commit_hash = ?", commit)
	if err != nil {
		t.Fatalf("read dolt_diff: %v", err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan dolt_diff: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iter dolt_diff: %v", err)
	}
	slices.Sort(tables)
	return tables
}

// TestProxiedServerProvenance is `bd provenance` on a proxied-server workspace,
// which opens no direct store (GH#8694): before its proxied route, record and
// log died on "storage is nil" and by-ref panicked on the nil store.
func TestProxiedServerProvenance(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	// AC-1: one Dolt commit "bd: provenance commit <id>" that changes only
	// provenance_events. A bystander's uncommitted change to issues stays
	// uncommitted: the commit stages the one table, as the direct store does,
	// rather than DOLT_COMMIT('-Am').
	t.Run("record_commits_only_provenance_events", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pvr")
		issue := bdProxiedCreate(t, bd, p.dir, "Provenance target", "--type", "task")
		db := openProxiedDB(t, p)
		if _, err := db.Exec("UPDATE issues SET notes = 'uncommitted bystander' WHERE id = ?", issue.ID); err != nil {
			t.Fatalf("seed uncommitted change: %v", err)
		}
		head := proxiedDoltHead(t, db)

		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, provRecordArgs(bareHash(issue.ID))...)
		if err != nil {
			t.Fatalf("bd provenance record: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		id := provCommitID(issue.ID)
		if want := "Recorded commit provenance " + id + " on " + issue.ID; !strings.Contains(stdout, want) || !strings.Contains(stdout, "✓") {
			t.Errorf("record output = %q, want ✓ %s", stdout, want)
		}

		if got := readDoltLogMessagesSince(t, db, head); !slices.Equal(got, []string{"bd: provenance commit " + issue.ID}) {
			t.Fatalf("commits since record = %q, want one \"bd: provenance commit %s\"", got, issue.ID)
		}
		if got := provDoltCommitTables(t, db, proxiedDoltHead(t, db)); !slices.Equal(got, []string{"provenance_events"}) {
			t.Errorf("tables the provenance commit changed = %q, want [provenance_events]", got)
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM dolt_status WHERE table_name = 'issues'"); n == 0 {
			t.Error("the bystander's uncommitted issues change was swept into the provenance commit")
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM provenance_events WHERE id = ? AND issue_id = ? AND ref = ?", id, issue.ID, provTestSHA); n != 1 {
			t.Errorf("provenance rows = %d, want 1", n)
		}

		// --json on a second issue: the same fields the direct route emits.
		other := bdProxiedCreate(t, bd, p.dir, "Provenance JSON target", "--type", "task")
		out, err := bdProxiedRun(t, bd, p.dir, provRecordArgs(other.ID, "--json")...)
		if err != nil {
			t.Fatalf("bd provenance record --json: %v\n%s", err, out)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("record --json is not JSON: %v\n%s", err, out)
		}
		want := map[string]any{"id": provCommitID(other.ID), "inserted": true, "issue_id": other.ID, "kind": "commit"}
		// outputJSON stamps schema_version on every route's object.
		delete(got, "schema_version")
		if len(got) != len(want) {
			t.Errorf("record --json = %v, want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("record --json %s = %v, want %v", k, got[k], v)
			}
		}
	})
	// AC-2: the identical record again is a no-op with the same id: no row,
	// no Dolt commit.
	t.Run("re_record_is_idempotent", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pvi")
		issue := bdProxiedCreate(t, bd, p.dir, "Provenance idempotence", "--type", "task")
		db := openProxiedDB(t, p)
		if out, err := bdProxiedRun(t, bd, p.dir, provRecordArgs(issue.ID)...); err != nil {
			t.Fatalf("first record: %v\n%s", err, out)
		}
		head := proxiedDoltHead(t, db)
		id := provCommitID(issue.ID)

		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, provRecordArgs(issue.ID)...)
		if err != nil {
			t.Fatalf("repeat record: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if want := "Provenance commit already recorded (id " + id + ")"; !strings.Contains(stdout, want) || !strings.Contains(stdout, "•") {
			t.Errorf("repeat record output = %q, want • %s", stdout, want)
		}
		out, err := bdProxiedRun(t, bd, p.dir, provRecordArgs(issue.ID, "--json")...)
		if err != nil {
			t.Fatalf("repeat record --json: %v\n%s", err, out)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("record --json is not JSON: %v\n%s", err, out)
		}
		if got["id"] != id || got["inserted"] != false {
			t.Errorf("repeat record --json = %v, want id %s and inserted false", got, id)
		}

		if after := proxiedDoltHead(t, db); after != head {
			t.Errorf("a repeat record moved Dolt HEAD (%s -> %s): %q", head, after, readDoltLogMessagesSince(t, db, head))
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM provenance_events WHERE issue_id = ?", issue.ID); n != 1 {
			t.Errorf("provenance rows after a repeat = %d, want 1", n)
		}
	})
	// AC-3: log lists an issue's events by occurred_at (a ref-bound event
	// with none sorts last), in the direct route's text and JSON shapes, and
	// --kind keeps only that kind.
	t.Run("log_lists_in_order_and_filters_by_kind", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pvl")
		issue := bdProxiedCreate(t, bd, p.dir, "Provenance log", "--type", "task")
		for _, args := range [][]string{
			provRecordArgs(issue.ID),
			{"provenance", "record", "--issue", issue.ID, "--kind", "claim", "--source", "orchestrator",
				"--actor", "agent-7", "--at", "2026-06-19T12:00:00Z"},
			{"provenance", "record", "--issue", issue.ID, "--kind", "cut", "--source", "orchestrator",
				"--at", "2026-06-19T10:00:00Z"},
		} {
			if out, err := bdProxiedRun(t, bd, p.dir, args...); err != nil {
				t.Fatalf("bd %s: %v\n%s", strings.Join(args, " "), err, out)
			}
		}

		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "provenance", "log", bareHash(issue.ID))
		if err != nil {
			t.Fatalf("bd provenance log: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		want := []string{
			"2026-06-19T10:00:00Z  cut       " + issue.ID + "  (orchestrator)",
			"2026-06-19T12:00:00Z  claim     " + issue.ID + "  by agent-7  (orchestrator)",
			"—  commit    " + issue.ID + "  git-sha:" + provTestSHA + "  (git-hook)",
		}
		if got := strings.Split(strings.TrimRight(stdout, "\n"), "\n"); !slices.Equal(got, want) {
			t.Errorf("log =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}

		out, err := bdProxiedRun(t, bd, p.dir, "provenance", "log", issue.ID, "--json")
		if err != nil {
			t.Fatalf("bd provenance log --json: %v\n%s", err, out)
		}
		var events []types.ProvenanceEvent
		if err := json.Unmarshal(out, &events); err != nil {
			t.Fatalf("log --json is not an event list: %v\n%s", err, out)
		}
		var kinds []types.ProvKind
		for _, ev := range events {
			kinds = append(kinds, ev.Kind)
		}
		if want := []types.ProvKind{types.ProvCut, types.ProvClaim, types.ProvCommit}; !slices.Equal(kinds, want) {
			t.Errorf("log --json kinds = %v, want %v", kinds, want)
		}
		if len(events) == 3 && (events[2].ID != provCommitID(issue.ID) || events[2].OccurredAt != nil ||
			events[1].Actor == nil || *events[1].Actor != "agent-7") {
			t.Errorf("log --json events = %+v", events)
		}

		out, err = bdProxiedRun(t, bd, p.dir, "provenance", "log", issue.ID, "--kind", "claim", "--json")
		if err != nil {
			t.Fatalf("bd provenance log --kind claim: %v\n%s", err, out)
		}
		events = nil
		if err := json.Unmarshal(out, &events); err != nil {
			t.Fatalf("log --kind --json is not an event list: %v\n%s", err, out)
		}
		if len(events) != 1 || events[0].Kind != types.ProvClaim {
			t.Errorf("log --kind claim = %+v, want the one claim", events)
		}
	})
	// AC-4: by-ref lists the events bound to a ref across issues, and an
	// unknown ref is the empty list, never a panic.
	t.Run("by_ref_lists_bound_events", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pvb")
		first := bdProxiedCreate(t, bd, p.dir, "Provenance by-ref one", "--type", "task")
		second := bdProxiedCreate(t, bd, p.dir, "Provenance by-ref two", "--type", "task")
		for _, id := range []string{first.ID, second.ID} {
			if out, err := bdProxiedRun(t, bd, p.dir, provRecordArgs(id)...); err != nil {
				t.Fatalf("record on %s: %v\n%s", id, err, out)
			}
		}

		out, err := bdProxiedRun(t, bd, p.dir, "provenance", "by-ref", provTestSHA, "--json")
		if err != nil {
			t.Fatalf("bd provenance by-ref --json: %v\n%s", err, out)
		}
		var events []types.ProvenanceEvent
		if err := json.Unmarshal(out, &events); err != nil {
			t.Fatalf("by-ref --json is not an event list: %v\n%s", err, out)
		}
		var ids []string
		for _, ev := range events {
			ids = append(ids, ev.IssueID)
		}
		slices.Sort(ids)
		wantIDs := []string{first.ID, second.ID}
		slices.Sort(wantIDs)
		if !slices.Equal(ids, wantIDs) {
			t.Errorf("by-ref issues = %v, want %v", ids, wantIDs)
		}

		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "provenance", "by-ref", provTestSHA)
		if err != nil {
			t.Fatalf("bd provenance by-ref: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if n := strings.Count(stdout, "git-sha:"+provTestSHA); n != 2 {
			t.Errorf("by-ref text lists %d events, want 2:\n%s", n, stdout)
		}

		const unknown = "https://example.invalid/pr/404"
		out, err = bdProxiedRun(t, bd, p.dir, "provenance", "by-ref", unknown, "--json")
		if err != nil {
			t.Fatalf("by-ref of an unknown ref --json: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "[]" {
			t.Errorf("by-ref of an unknown ref --json = %q, want []", got)
		}
		stdout, stderr, err = bdProxiedRunBuffers(t, bd, p.dir, "provenance", "by-ref", unknown)
		if err != nil {
			t.Fatalf("by-ref of an unknown ref: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if strings.TrimSpace(stdout) != "No provenance events" {
			t.Errorf("by-ref of an unknown ref = %q, want \"No provenance events\"", stdout)
		}
	})
	// AC-5: a refused record exits non-zero with the direct route's error
	// text and writes nothing: no row and no Dolt commit.
	t.Run("refused_records_write_nothing", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "pvf")
		issue := bdProxiedCreate(t, bd, p.dir, "Provenance refusals", "--type", "task")
		db := openProxiedDB(t, p)
		head := proxiedDoltHead(t, db)

		cases := []struct {
			name string
			args []string
			want string
		}{
			{"unresolved_id", provRecordArgs("pvf-nosuch"),
				`resolving pvf-nosuch: no issue found matching "pvf-nosuch"`},
			{"unknown_kind", []string{"provenance", "record", "--issue", issue.ID, "--kind", "bogus",
				"--source", "git-hook", "--ref", provTestSHA}, `provenance: unknown kind "bogus"`},
			{"reserved_source", []string{"provenance", "record", "--issue", issue.ID, "--kind", "commit",
				"--source", "Ingest-Backfill", "--ref", provTestSHA},
				`provenance: source "ingest-backfill" is reserved for ingest backfill and cannot be recorded directly`},
			{"refless_without_at", []string{"provenance", "record", "--issue", issue.ID, "--kind", "claim",
				"--source", "orchestrator"},
				"provenance: event with no ref requires occurred_at (--at) for a stable id"},
		}
		for _, tc := range cases {
			stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, tc.args...)
			if err == nil {
				t.Errorf("%s: exited 0, want a refusal\nstdout:\n%s", tc.name, stdout)
				continue
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("%s: stderr = %q, want %q", tc.name, stderr, tc.want)
			}
		}

		if n := countRows(t, db, "SELECT COUNT(*) FROM provenance_events"); n != 0 {
			t.Errorf("refused records left %d provenance rows", n)
		}
		if after := proxiedDoltHead(t, db); after != head {
			t.Errorf("refused records moved Dolt HEAD: %q", readDoltLogMessagesSince(t, db, head))
		}
	})
	// AC-6: recording fires no hook, as on the direct route. Hooks fire
	// fire-and-forget after a command exits, so an update after the record is
	// the control: once its on_update line lands, the record had its chance.
	t.Run("record_fires_no_hooks", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("hook script form is POSIX shell")
		}
		marker := filepath.Join(t.TempDir(), "hook_marker")
		hook := func(name string) string {
			return "#!/bin/sh\nprintf '" + name + " %s\\n' \"$1\" >> " + shellQuote(marker) + "\n"
		}
		p := newSharedProxiedProjectWithHooks(t, bd, "pvh", map[string]string{
			"on_create": hook("on_create"),
			"on_update": hook("on_update"),
			"on_close":  hook("on_close"),
		})
		issue := bdProxiedCreate(t, bd, p.dir, "Provenance hooks", "--type", "task")
		provWaitForMarkerLines(t, marker, 1)

		out, err := bdProxiedRun(t, bd, p.dir, provRecordArgs(issue.ID, "--json")...)
		if err != nil {
			t.Fatalf("bd provenance record: %v\n%s", err, out)
		}
		var recorded map[string]any
		if err := json.Unmarshal(out, &recorded); err != nil || recorded["inserted"] != true {
			t.Fatalf("record inserted nothing (%v): %s", err, out)
		}
		if out, err := bdProxiedRun(t, bd, p.dir, "update", issue.ID, "--notes", "hook control"); err != nil {
			t.Fatalf("bd update: %v\n%s", err, out)
		}
		lines := provWaitForMarkerLines(t, marker, 2)
		for _, line := range lines {
			if !strings.HasPrefix(line, "on_create ") && !strings.HasPrefix(line, "on_update ") {
				t.Errorf("unexpected hook line %q", line)
			}
		}
		if len(lines) != 2 {
			t.Errorf("hooks fired = %q, want only the create's and the control update's", lines)
		}
	})
}

// provWaitForMarkerLines polls a hook marker until it holds at least n lines
// (hooks fire after the command exits), then returns every line in it.
func provWaitForMarkerLines(t *testing.T, marker string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(marker)
		var lines []string
		for _, line := range strings.Split(string(data), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
		if len(lines) >= n {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("hook marker %s has %d lines after 10s, want %d: %q", marker, len(lines), n, data)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
