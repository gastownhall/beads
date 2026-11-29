//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// liveDependentFixture is a workspace of durable beads in which five closed
// beads are each needed by a live one, and one closed bead is needed by
// nothing. Every bead of it is durable, and `bd gc --older-than 0` and `bd
// admin cleanup` select every closed bead of it.
type liveDependentFixture struct {
	// parent is a closed epic whose child is open.
	parent, child string
	// blocker is closed and blocks blocked, which is open.
	blocker, blocked string
	// tracked is closed and tracker, which is open, tracks it.
	tracked, tracker string
	// grandparent is a closed epic whose closed child middle has an open
	// child, grandchild: middle is kept for grandchild, and grandparent for
	// middle.
	grandparent, middle, grandchild string
	// lone is closed, and nothing depends on it.
	lone string
}

// seedLiveDependentFixture builds the fixture through the CLI. create runs
// `bd create --json` with the title and args and returns the new id; run
// runs any other bd command and fails the test unless it succeeds. A parent
// with an open child closes only with --force.
func seedLiveDependentFixture(t *testing.T, create func(title string, args ...string) string, run func(args ...string) string) liveDependentFixture {
	t.Helper()
	var f liveDependentFixture
	f.parent = create("closed epic", "--type", "epic")
	f.child = create("open child", "--parent", f.parent)
	run("close", f.parent, "--force")

	f.blocker = create("closed blocker")
	f.blocked = create("open bead it blocks")
	run("dep", "add", f.blocked, f.blocker)
	run("close", f.blocker)

	f.tracked = create("closed tracked bead")
	f.tracker = create("open tracker")
	run("dep", "add", f.tracker, f.tracked, "--type", "tracks")
	run("close", f.tracked)

	f.grandparent = create("closed grandparent", "--type", "epic")
	f.middle = create("closed middle", "--type", "epic", "--parent", f.grandparent)
	f.grandchild = create("open grandchild", "--parent", f.middle)
	run("close", f.middle, "--force")
	run("close", f.grandparent, "--force")

	f.lone = create("closed bead nothing depends on")
	run("close", f.lone)
	return f
}

// kept is every bead of the fixture a door must leave: the five protected
// closed beads and their four live dependents.
func (f liveDependentFixture) kept() []string {
	return []string{f.parent, f.child, f.blocker, f.blocked, f.tracked, f.tracker, f.grandparent, f.middle, f.grandchild}
}

// requireLiveEdges fails the test unless each live bead of the fixture still
// holds its edge to the closed bead it depends on. depList returns the
// output of `bd dep list <id> --json`.
func (f liveDependentFixture) requireLiveEdges(t *testing.T, depList func(id string) string) {
	t.Helper()
	for _, edge := range []struct {
		from, to string
		typ      types.DependencyType
	}{
		{f.child, f.parent, types.DepParentChild},
		{f.blocked, f.blocker, types.DepBlocks},
		{f.tracker, f.tracked, types.DepTracks},
		{f.grandchild, f.middle, types.DepParentChild},
		{f.middle, f.grandparent, types.DepParentChild},
	} {
		requireDependencyEdge(t, depList(edge.from), edge.from, edge.to, edge.typ)
	}
}

// requireDependencyEdge fails the test unless out, the output of `bd dep list
// <from> --json`, holds from's edge of type typ to to.
func requireDependencyEdge(t *testing.T, out, from, to string, typ types.DependencyType) {
	t.Helper()
	start := strings.Index(out, "[")
	if start < 0 {
		t.Errorf("bd dep list %s --json printed no array:\n%s", from, out)
		return
	}
	var deps []types.IssueWithDependencyMetadata
	if err := json.Unmarshal([]byte(out[start:]), &deps); err != nil {
		t.Errorf("bd dep list %s --json: %v\n%s", from, err, out)
		return
	}
	for _, dep := range deps {
		if dep.ID == to && dep.DependencyType == typ {
			return
		}
	}
	t.Errorf("%s lost its %s edge to %s; its dependencies are %s", from, typ, to, out[start:])
}

// embeddedLiveDependentsWorkspace is a fresh embedded workspace for the
// live-dependent tests: run runs bd in it and fails the test unless bd
// succeeds, returning stdout; create runs `bd create --json` and returns the
// new id; gcJSON runs `bd gc --older-than 0 --skip-dolt --json` with args and
// returns its report.
type embeddedLiveDependentsWorkspace struct {
	bd, dir string
	run     func(args ...string) string
	create  func(title string, args ...string) string
	gcJSON  func(args ...string) map[string]any
}

func newEmbeddedLiveDependentsWorkspace(t *testing.T, prefix string) embeddedLiveDependentsWorkspace {
	t.Helper()
	w := embeddedLiveDependentsWorkspace{bd: buildEmbeddedBD(t)}
	w.dir, _, _ = bdInit(t, w.bd, "--prefix", prefix)
	w.run = func(args ...string) string {
		t.Helper()
		cmd := exec.Command(w.bd, args...)
		cmd.Dir = w.dir
		cmd.Env = bdEnv(w.dir)
		stdout, stderr, err := runCommandBuffers(t, cmd)
		if err != nil {
			t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	w.create = func(title string, args ...string) string {
		t.Helper()
		return bdCreate(t, w.bd, w.dir, append([]string{title}, args...)...).ID
	}
	w.gcJSON = func(args ...string) map[string]any {
		t.Helper()
		out := w.run(append([]string{"gc", "--older-than", "0", "--skip-dolt", "--json"}, args...)...)
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("bd gc --json printed no JSON object:\n%s", out)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(out[start:]), &report); err != nil {
			t.Fatalf("bd gc --json: %v\n%s", err, out)
		}
		return report
	}
	return w
}

// gcDecayDetail is the detail of the decay phase in a `bd gc --json` report.
func gcDecayDetail(report map[string]any) string {
	phases, _ := report["phases"].([]any)
	if len(phases) == 0 {
		return ""
	}
	phase, _ := phases[0].(map[string]any)
	detail, _ := phase["detail"].(string)
	return detail
}

// waitPastCloseStamps waits until every bead closed so far reads as closed
// before a `--older-than 0` cutoff. That cutoff selects closed_at before now
// cut to the second, and a close stamp is stored rounded half-up to the
// second, so a bead closed in the last 1.5 s can still read as not closed
// before it.
func waitPastCloseStamps() {
	time.Sleep(2 * time.Second)
}

// TestEmbeddedGCDecayKeepsLiveDependents drives `bd gc`'s decay over the
// live-dependent fixture, beside a closed chore of a type types.retained names
// that blocks an open bead. A dry run reports the five closed beads a live
// bead depends on as live_dependent_skipped and deletes nothing. The decay
// then deletes the closed bead nothing depends on and keeps the five, says so
// on one line, and reports the count as live_dependent_skipped under --json.
// The chore is held back by its type before the live dependents are read, so
// it counts once, as retention_required, and not among the five. Every live
// bead keeps its edge. A run with only kept beads left says none is left to
// delete. Before the hold-back the decay deleted the closed parent,
// blocker, tracked bead and grandparent.
func TestEmbeddedGCDecayKeepsLiveDependents(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	w := newEmbeddedLiveDependentsWorkspace(t, "gld")
	bd, dir, run := w.bd, w.dir, w.run
	f := seedLiveDependentFixture(t, w.create, run)
	run("config", "set", "types.retained", "chore")
	chore := w.create("closed retained chore", "--type", "chore")
	choreBlocked := w.create("open bead the retained chore blocks")
	run("dep", "add", choreBlocked, chore)
	run("close", chore)
	waitPastCloseStamps()

	preview := w.gcJSON("--dry-run")
	if preview["live_dependent_skipped"] != float64(5) || gcDecayDetail(preview) != "1 issues (dry-run)" {
		t.Errorf("bd gc --dry-run --json = %v, want live_dependent_skipped 5 and the decay phase to read 1 issues (dry-run)", preview)
	}
	for _, id := range append(f.kept(), f.lone) {
		if got := bdShow(t, bd, dir, id); got.ID != id {
			t.Errorf("bd gc --dry-run deleted %s", id)
		}
	}

	report := w.gcJSON("--force")
	if report["live_dependent_skipped"] != float64(5) || report["retention_required"] != float64(1) {
		t.Errorf("bd gc --json = %v, want live_dependent_skipped 5 and retention_required 1", report)
	}
	if decay := gcDecayDetail(report); decay != "1 issues deleted" {
		t.Errorf("bd gc --json = %v, want the decay phase to read 1 issues deleted", report)
	}
	bdShowFail(t, bd, dir, f.lone)
	for _, id := range f.kept() {
		if got := bdShow(t, bd, dir, id); got.ID != id {
			t.Errorf("bd gc deleted %s, which a live bead depends on", id)
		}
	}
	f.requireLiveEdges(t, func(id string) string { return run("dep", "list", id, "--json") })
	if got := bdShow(t, bd, dir, chore); got.ID != chore {
		t.Errorf("bd gc deleted %s, a closed bead of a retained type", chore)
	}
	requireDependencyEdge(t, run("dep", "list", choreBlocked, "--json"), choreBlocked, chore, types.DepBlocks)

	text := run("gc", "--older-than", "0", "--skip-dolt", "--force")
	if !strings.Contains(text, "Kept 5 closed issue(s) a live issue depends on") {
		t.Errorf("bd gc printed:\n%s\nwant the line that keeps 5 closed issues for a live dependent", text)
	}
	if !strings.Contains(text, "No closed issues older than 0 days left to delete") {
		t.Errorf("bd gc printed:\n%s\nwant the line that says no closed issue is left to delete", text)
	}
	if again := w.gcJSON("--force"); again["live_dependent_skipped"] != float64(5) {
		t.Errorf("bd gc --json with nothing left to delete = %v, want live_dependent_skipped 5", again)
	}
}

// TestEmbeddedGCDecayKeepsAWispChain drives `bd gc`'s decay over a chain that
// crosses the two planes: a closed durable epic, a closed wisp that is its
// child, and an open bead the wisp blocks. The decay selects closed wisps as
// well as durable beads, so the wisp is a candidate and the protection passes
// through it: the decay keeps the wisp for the open bead and the epic for the
// wisp, reports live_dependent_skipped 2, and the open bead keeps its edge.
func TestEmbeddedGCDecayKeepsAWispChain(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	w := newEmbeddedLiveDependentsWorkspace(t, "glw")
	epic := w.create("closed durable epic", "--type", "epic")
	wisp := w.create("closed wisp child", "--ephemeral", "--parent", epic)
	blocked := w.create("open bead the wisp blocks")
	w.run("dep", "add", blocked, wisp)
	w.run("close", wisp)
	w.run("close", epic, "--force")
	waitPastCloseStamps()

	report := w.gcJSON("--force")
	if report["live_dependent_skipped"] != float64(2) || gcDecayDetail(report) != "0 issues deleted" {
		t.Errorf("bd gc --json = %v, want live_dependent_skipped 2 and the decay phase to read 0 issues deleted", report)
	}
	for _, id := range []string{epic, wisp, blocked} {
		if got := bdShow(t, w.bd, w.dir, id); got.ID != id {
			t.Errorf("bd gc deleted %s of the wisp chain", id)
		}
	}
	requireDependencyEdge(t, w.run("dep", "list", blocked, "--json"), blocked, wisp, types.DepBlocks)
}
