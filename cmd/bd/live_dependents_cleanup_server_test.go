//go:build cgo

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestAdminCleanupServerModeKeepsLiveDependents drives `bd admin cleanup`, a
// server-mode-only command, end to end against a Dolt sql-server over the
// live-dependent fixture: `--force --json` deletes the closed bead nothing
// depends on and keeps the five closed beads a live bead depends on,
// reporting them as live_dependent_skipped; every live bead keeps
// its edge; and a second run, with nothing left to delete, prints the kept
// line in text and the count in the empty --json shape. Before the hold-back
// cleanup deleted all six.
func TestAdminCleanupServerModeKeepsLiveDependents(t *testing.T) {
	skipIfNoDolt(t)
	t.Parallel()

	l := &migratePersonalServerLeg{t: t, bd: buildBDUnderTest(t), env: externalServerTestEnv(t)}
	dir, _ := l.initServerRepo("cld")
	run := func(args ...string) string {
		t.Helper()
		return l.run(dir, nil, args...)
	}
	create := func(title string, args ...string) string {
		t.Helper()
		return l.create(dir, title, args...)
	}
	f := seedLiveDependentFixture(t, create, run)

	cleanupJSON := func() map[string]any {
		t.Helper()
		out := run("admin", "cleanup", "--force", "--json")
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("bd admin cleanup --force --json printed no JSON object:\n%s", out)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(out[start:]), &report); err != nil {
			t.Fatalf("bd admin cleanup --force --json: %v\n%s", err, out)
		}
		return report
	}

	report := cleanupJSON()
	if report["deleted_count"] != float64(1) || report["live_dependent_skipped"] != float64(5) {
		t.Errorf("bd admin cleanup --force --json = %v, want deleted_count 1 and live_dependent_skipped 5", report)
	}
	if l.title(dir, f.lone) != "" {
		t.Errorf("bd admin cleanup --force kept %s, which nothing depends on", f.lone)
	}
	for _, id := range f.kept() {
		if l.title(dir, id) == "" {
			t.Errorf("bd admin cleanup --force deleted %s, which a live bead depends on", id)
		}
	}
	f.requireLiveEdges(t, func(id string) string { return run("dep", "list", id, "--json") })

	text := run("admin", "cleanup", "--force")
	if !strings.Contains(text, "Kept 5 closed issue(s) a live issue depends on") || !strings.Contains(text, "No closed issues to delete") {
		t.Errorf("bd admin cleanup --force with only protected issues left printed:\n%s\nwant the kept line and nothing to delete", text)
	}
	if empty := cleanupJSON(); empty["deleted_count"] != float64(0) || empty["live_dependent_skipped"] != float64(5) {
		t.Errorf("bd admin cleanup --force --json with nothing left to delete = %v, want deleted_count 0 and live_dependent_skipped 5", empty)
	}
}

// TestAdminCleanupServerModeHoldsBackPinnedAndRetainedFirst pins the order of
// `bd admin cleanup`'s hold-backs over the live-dependent fixture with two
// more closed beads a live bead depends on: a pinned one and one of a type
// types.retained names. The pinned and retained beads are held back first and
// the live dependents are read over what is left, so each of the two counts
// once, as pinned and as retention_required, and never as
// live_dependent_skipped. A dry run reports the counts and deletes nothing;
// the delete then takes the one closed bead nothing depends on.
func TestAdminCleanupServerModeHoldsBackPinnedAndRetainedFirst(t *testing.T) {
	skipIfNoDolt(t)
	t.Parallel()

	l := &migratePersonalServerLeg{t: t, bd: buildBDUnderTest(t), env: externalServerTestEnv(t)}
	dir, _ := l.initServerRepo("clo")
	run := func(args ...string) string {
		t.Helper()
		return l.run(dir, nil, args...)
	}
	create := func(title string, args ...string) string {
		t.Helper()
		return l.create(dir, title, args...)
	}
	f := seedLiveDependentFixture(t, create, run)

	pinned := create("closed pinned epic", "--type", "epic")
	create("open child of the pinned epic", "--parent", pinned)
	run("close", pinned, "--force")
	run("sql", "UPDATE issues SET pinned = 1 WHERE id = '"+pinned+"'")

	run("config", "set", "types.retained", "chore")
	retained := create("closed retained chore", "--type", "chore")
	blocked := create("open bead the retained chore blocks")
	run("dep", "add", blocked, retained)
	run("close", retained)

	out := run("admin", "cleanup", "--dry-run", "--json")
	start := strings.Index(out, "{")
	if start < 0 {
		t.Fatalf("bd admin cleanup --dry-run --json printed no JSON object:\n%s", out)
	}
	var preview map[string]any
	if err := json.Unmarshal([]byte(out[start:]), &preview); err != nil {
		t.Fatalf("bd admin cleanup --dry-run --json: %v\n%s", err, out)
	}
	if preview["retention_required"] != float64(1) || preview["live_dependent_skipped"] != float64(5) || preview["would_delete"] != float64(1) {
		t.Errorf("bd admin cleanup --dry-run --json = %v, want retention_required 1, live_dependent_skipped 5 and would_delete 1", preview)
	}
	for _, id := range append(f.kept(), f.lone, pinned, retained) {
		if l.title(dir, id) == "" {
			t.Errorf("bd admin cleanup --dry-run deleted %s", id)
		}
	}

	text := run("admin", "cleanup", "--force")
	for _, want := range []string{
		"Skipping 1 pinned issue(s)",
		"Kept 1 closed issue(s) of a retained type",
		"Kept 5 closed issue(s) a live issue depends on",
		"Deleted 1 issue(s)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("bd admin cleanup --force printed:\n%s\nwant %q", text, want)
		}
	}
	if l.title(dir, f.lone) != "" {
		t.Errorf("bd admin cleanup --force kept %s, which nothing depends on", f.lone)
	}
	for _, id := range append(f.kept(), pinned, retained) {
		if l.title(dir, id) == "" {
			t.Errorf("bd admin cleanup --force deleted %s", id)
		}
	}
}
