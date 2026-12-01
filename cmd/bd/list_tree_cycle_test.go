package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

// parkedCaptures keeps the pipe ends of every timed-out capture reachable for
// the life of the test binary. The runaway writer is parked on the full pipe;
// if the read end were garbage-collected its finalizer would close it, the
// parked write would fail with EPIPE, and the writer's next Printf would
// resolve os.Stdout afresh and resume against the real stdout or the next
// test's capture. It only grows when a test fails, by two descriptors.
var parkedCaptures []*os.File

const (
	// captureLimit bounds what a capture keeps; past it the writer blocks on
	// the full pipe instead of growing a buffer.
	captureLimit = 1 << 20
	// captureDeadline is how long a walk may run before it is declared hung.
	captureDeadline = 10 * time.Second
)

// captureBoundedStdout runs fn with os.Stdout redirected and returns what it
// wrote and whether it returned before the deadline.
//
// It exists for tests whose failure mode is "never returns": the reader stops
// after captureLimit bytes, so a runaway writer blocks on the full pipe instead
// of growing a buffer until the host swaps, and os.Stdout is restored before
// the function returns, so a failing test does not leave the package's stdout
// redirected for every later test. On deadline the writer goroutine is left
// parked on the pipe.
//
// Two consequences of that design, both confined to the regression case:
// fn must write less than captureLimit bytes, since larger legitimate output
// would block on the pipe and read as a hang (the fixtures here print a
// handful of lines); and if fn is still running at the deadline, restoring
// os.Stdout races with its next read of that variable, so go test -race
// reports a data race next to the failure it already produces.
func captureBoundedStdout(t *testing.T, fn func()) (out string, terminated bool) {
	t.Helper()

	stdioMutex.Lock()
	defer stdioMutex.Unlock()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = w

	read := make(chan string, 1)
	go func() {
		buf := make([]byte, captureLimit)
		n := 0
		for n < captureLimit {
			m, err := r.Read(buf[n:])
			n += m
			if err != nil {
				break
			}
		}
		read <- string(buf[:n])
	}()

	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()

	select {
	case <-done:
		terminated = true
		os.Stdout = oldStdout
		_ = w.Close()
		out = <-read
		_ = r.Close()
	case <-time.After(captureDeadline):
		os.Stdout = oldStdout
		// Leave both pipe ends open, and referenced, on purpose: parked on
		// the full pipe the runaway writer costs nothing and cannot escape.
		parkedCaptures = append(parkedCaptures, r, w)
		select {
		case out = <-read:
		case <-time.After(time.Second):
		}
	}
	return out, terminated
}

func cycleTestIssue(id, title, issueType string) *types.Issue {
	return &types.Issue{ID: id, Title: title, IssueType: types.IssueType(issueType), Status: types.StatusOpen, Priority: 1}
}

// The renderer must terminate on a cyclic childrenMap and show the repeated
// ancestor exactly once, marked. Titles are distinct from IDs so an ID count
// counts rendered lines, not title echoes.
func TestPrintPrettyTree_CycleRendersAncestorOnce(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	c := cycleTestIssue("bd-c", "gamma", "task")
	childrenMap := map[string][]*types.Issue{
		"bd-a": {b},
		"bd-b": {a, c}, // b -> a closes the cycle; c is an ordinary leaf
	}

	out, terminated := captureBoundedStdout(t, func() {
		printPrettyTree(childrenMap, "bd-a", "", nil, compareIssuesByPriority, nil)
	})
	if !terminated {
		t.Fatalf("printPrettyTree did not return within %v on a cyclic tree; first output:\n%s", captureDeadline, head(out, 20))
	}

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected exactly 3 lines (b, a marked as cycle, c), got %d:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "bd-b") || strings.Contains(lines[0], treeCycleMarker) {
		t.Fatalf("line 1 should be b without a marker:\n%s", out)
	}
	if !strings.Contains(lines[1], "bd-a") || !strings.Contains(lines[1], treeCycleMarker) {
		t.Fatalf("line 2 should be the ancestor a carrying the cycle marker:\n%s", out)
	}
	if !strings.Contains(lines[2], "bd-c") || strings.Contains(lines[2], treeCycleMarker) {
		t.Fatalf("line 3 should be the sibling leaf c without a marker:\n%s", out)
	}
	if n := strings.Count(out, "bd-a"); n != 1 {
		t.Fatalf("ancestor bd-a must render exactly once, got %d:\n%s", n, out)
	}
}

// A shared leaf reachable through two parents is a diamond, not a cycle: it
// renders in full under both and carries no marker. Only a true ancestor on
// the path carries the cycle marker; a shared non-leaf is stubbed with
// treeSharedMarker instead (TestDisplayPrettyList_SharedSubtreeExpandsOnce).
func TestPrintPrettyTree_DiamondRendersUnderBothParents(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	c := cycleTestIssue("bd-c", "shared leaf", "task")
	childrenMap := map[string][]*types.Issue{
		"bd-a": {b, c},
		"bd-b": {c},
	}

	out, terminated := captureBoundedStdout(t, func() {
		printPrettyTree(childrenMap, "bd-a", "", nil, compareIssuesByPriority, nil)
	})
	if !terminated {
		t.Fatalf("printPrettyTree did not return on an acyclic diamond:\n%s", head(out, 20))
	}
	if n := strings.Count(out, "bd-c"); n != 2 {
		t.Fatalf("shared child must render under both parents (2), got %d:\n%s", n, out)
	}
	if strings.Contains(out, treeCycleMarker) {
		t.Fatalf("diamond wrongly reported as a cycle:\n%s", out)
	}
	if strings.Contains(out, treeSharedMarker) {
		t.Fatalf("a shared leaf is not a stub — it must render in full under both parents:\n%s", out)
	}
	_ = a
}

// End to end through the public path: a rooted parent-child cycle in real
// dependency rows (R <- A <- B <- A) reaches the renderer via
// buildIssueTreeWithDeps, so this covers rows that bypassed dep-add
// validation (JSONL import, older builds). Without the guard this hangs.
func TestDisplayPrettyList_RootedParentChildCycleTerminates(t *testing.T) {
	r := cycleTestIssue("bd-r", "root", "epic")
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	issues := []*types.Issue{r, a, b}
	allDeps := map[string][]*types.Dependency{
		"bd-a": {
			{IssueID: "bd-a", DependsOnID: "bd-r", Type: types.DepParentChild},
			{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild},
		},
		"bd-b": {
			{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild},
		},
	}

	roots, childrenMap := buildIssueTreeWithDeps(issues, allDeps)
	if len(roots) != 1 || roots[0].ID != "bd-r" {
		t.Fatalf("fixture must have the single root bd-r, got %v", roots)
	}
	if len(childrenMap["bd-a"]) != 1 || len(childrenMap["bd-b"]) != 1 {
		t.Fatalf("fixture must carry the a <-> b hierarchy cycle, got %v", childrenMap)
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v on a parent-child cycle; first output:\n%s", captureDeadline, head(out, 20))
	}
	if n := strings.Count(out, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, out)
	}
	if n := strings.Count(out, "bd-a"); n != 2 {
		t.Fatalf("bd-a must render once as a node and once as the marked ancestor (2), got %d:\n%s", n, out)
	}
	for _, id := range []string{"bd-r", "bd-b"} {
		if n := strings.Count(out, id); n != 1 {
			t.Fatalf("%s must render exactly once, got %d:\n%s", id, n, out)
		}
	}
}

// The --deps arm of the guard: dependency annotations belong to an ancestor's
// first appearance, never to the marked cycle line. Every other case here runs
// with dr == nil, so nothing would redden if a later edit moved the onPath
// check below dr.annotationsFor or outside the set/delete pair around the
// recursion. bd-a carries a non-hierarchy edge on purpose: parent-child edges
// never annotate (depEdgeDisplay), so without one there would be no annotation
// to misplace and the assertion would hold vacuously.
func TestDisplayPrettyListWithDepsMode_CycleMarkerCarriesNoAnnotations(t *testing.T) {
	r := cycleTestIssue("bd-r", "root", "epic")
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	x := cycleTestIssue("bd-x", "blocker", "task")
	issues := []*types.Issue{r, a, b, x}
	allDeps := map[string][]*types.Dependency{
		"bd-a": {
			{IssueID: "bd-a", DependsOnID: "bd-r", Type: types.DepParentChild},
			{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild},
			{IssueID: "bd-a", DependsOnID: "bd-x", Type: types.DepBlocks},
		},
		"bd-b": {
			{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild},
		},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDepsMode(issues, false, allDeps, "all", false, false, "", "", false, nil)
	})
	if !terminated {
		t.Fatalf("bd list --tree --deps did not return within %v on a parent-child cycle; first output:\n%s", captureDeadline, head(out, 20))
	}

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	marked := -1
	for i, line := range lines {
		if !strings.Contains(line, treeCycleMarker) {
			continue
		}
		if marked >= 0 {
			t.Fatalf("expected exactly one cycle marker, found a second on line %d:\n%s", i+1, out)
		}
		marked = i
	}
	if marked < 0 {
		t.Fatalf("expected the cycle marker on bd-a's repeat under bd-b:\n%s", out)
	}
	if !strings.Contains(lines[marked], "bd-a") {
		t.Fatalf("the marker belongs to the ancestor bd-a:\n%s", out)
	}
	if marked+1 < len(lines) && strings.Contains(lines[marked+1], depGlyph) {
		t.Fatalf("the marked line must not be followed by its dependency annotations:\n%s", out)
	}
	// The trailing legend carries depGlyph too, so count annotation rows by
	// their target rather than by the glyph alone.
	annotations := 0
	for _, line := range lines {
		if strings.Contains(line, depGlyph) && strings.Contains(line, "bd-x") {
			annotations++
		}
	}
	if annotations != 1 {
		t.Fatalf("bd-a's depends-on row must render exactly once, under its first appearance, got %d:\n%s", annotations, out)
	}
}

func head(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// treeTestLines returns the rendered tree of a captured listing: every line
// above the blank line that precedes the footer's rule.
func treeTestLines(t *testing.T, out string) []string {
	t.Helper()
	rule := strings.Repeat("-", 80)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i, line := range lines {
		if line != rule {
			continue
		}
		tree := lines[:i]
		if len(tree) > 0 && tree[len(tree)-1] == "" {
			tree = tree[:len(tree)-1]
		}
		return tree
	}
	t.Fatalf("no footer rule in captured listing:\n%s", out)
	return nil
}

// A parent-child cycle with no outside parent (a <-> b) has no root. Every
// listed issue must still appear in the tree: the footer counts all of them,
// so silently dropping the cycle members and their subtree misreports the
// listing (GH#8570).
func TestDisplayPrettyList_RootlessParentChildCycleListsEveryIssue(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	c := cycleTestIssue("bd-c", "gamma", "task")
	issues := []*types.Issue{a, b, c}
	allDeps := map[string][]*types.Dependency{
		"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild}},
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
		"bd-c": {{IssueID: "bd-c", DependsOnID: "bd-b", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	for _, id := range []string{"bd-a", "bd-b", "bd-c"} {
		if !strings.Contains(out, id) {
			t.Errorf("%s is missing from the tree although the footer counts it:\n%s", id, out)
		}
	}
}

// AC-1 (GH#8570): a rootless cycle is listed from its compare-first member,
// as a regular hierarchy: that member is promoted to a top-level entry, the
// rest of the cycle renders beneath it, and the edge that closes the cycle
// carries the cycle marker. The footer is unchanged.
func TestDisplayPrettyList_RootlessCycleRendersFromItsFirstMember(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	c := cycleTestIssue("bd-c", "gamma", "task")
	issues := []*types.Issue{a, b, c}
	allDeps := map[string][]*types.Dependency{
		"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild}},
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
		"bd-c": {{IssueID: "bd-c", DependsOnID: "bd-b", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}

	tree := treeTestLines(t, out)
	want := []string{
		formatPrettyIssueGated(a, nil),
		"└── " + formatPrettyIssueGated(b, nil),
		"    ├── " + formatPrettyIssueGated(a, nil) + " " + ui.RenderMuted(treeCycleMarker),
		"    └── " + formatPrettyIssueGated(c, nil),
	}
	if len(tree) != len(want) {
		t.Fatalf("expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
	}
	for i, line := range want {
		if tree[i] != line {
			t.Errorf("tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
		}
	}
	if !strings.Contains(out, "Total: 3 issues (3 open, 0 in progress)") {
		t.Errorf("the footer must still count the whole listing:\n%s", out)
	}
}

// AC-2 (GH#8570): a cycle that hangs below another rootless cycle is not a
// source component of the listing — its component has a listed parent outside
// it — so only the outer cycle's compare-first member is promoted, and each
// cycle still gets exactly one cycle marker. The P0 pair sorts first, so this
// also pins that the pick follows the component graph, not priority alone.
func TestDisplayPrettyList_CycleBelowARootlessCycleIsNotAnEntry(t *testing.T) {
	a1 := cycleTestIssue("bd-a1", "a one", "epic")
	a1.Priority = 2
	a2 := cycleTestIssue("bd-a2", "a two", "epic")
	a2.Priority = 2
	b1 := cycleTestIssue("bd-b1", "b one", "task")
	b1.Priority = 0
	b2 := cycleTestIssue("bd-b2", "b two", "task")
	b2.Priority = 0
	issues := []*types.Issue{a1, a2, b1, b2}
	// a1 <-> a2, b1 <-> b2, and b1 is also a child of a2.
	allDeps := map[string][]*types.Dependency{
		"bd-a1": {{IssueID: "bd-a1", DependsOnID: "bd-a2", Type: types.DepParentChild}},
		"bd-a2": {{IssueID: "bd-a2", DependsOnID: "bd-a1", Type: types.DepParentChild}},
		"bd-b1": {
			{IssueID: "bd-b1", DependsOnID: "bd-b2", Type: types.DepParentChild},
			{IssueID: "bd-b1", DependsOnID: "bd-a2", Type: types.DepParentChild},
		},
		"bd-b2": {{IssueID: "bd-b2", DependsOnID: "bd-b1", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}

	tree := treeTestLines(t, out)
	// Exactly one top-level entry: bd-a1. Top-level lines carry no child
	// connectors and no indentation.
	toplevel := 0
	for _, line := range tree {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "│") ||
			strings.HasPrefix(line, "├") || strings.HasPrefix(line, "└") {
			continue
		}
		toplevel++
		if !strings.Contains(line, "bd-a1") {
			t.Errorf("unexpected top-level entry:\n%s", line)
		}
	}
	if toplevel != 1 {
		t.Fatalf("expected exactly one top-level entry (bd-a1), got %d:\n%s", toplevel, out)
	}
	// The b cycle renders once, beneath bd-a2: bd-b1 has its full line plus
	// the marked closing edge beneath bd-b2, and bd-b2 exactly one full line.
	if n := strings.Count(out, " bd-b1 "); n != 2 {
		t.Fatalf("bd-b1 must render once in full and once as the cycle marker (2), got %d:\n%s", n, out)
	}
	if n := strings.Count(out, " bd-b2 "); n != 1 {
		t.Fatalf("bd-b2 must render exactly once, got %d:\n%s", n, out)
	}
	// One cycle marker per cycle.
	if n := strings.Count(out, treeCycleMarker); n != 2 {
		t.Fatalf("expected one cycle marker per cycle (2), got %d:\n%s", n, out)
	}
}

// Smallest rootless components: a self edge is a cycle of one, and a dotted
// fallback child can close a cycle with a stored edge. Each still yields one
// entry and one cycle marker, and a --parent page whose root and descendant
// are each other's parent loses no id.
func TestDisplayPrettyList_RootlessCycleEdgeCases(t *testing.T) {
	t.Run("self edge", func(t *testing.T) {
		a := cycleTestIssue("bd-a", "alpha", "epic")
		issues := []*types.Issue{a}
		allDeps := map[string][]*types.Dependency{
			"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-a", Type: types.DepParentChild}},
		}
		out, terminated := captureBoundedStdout(t, func() {
			displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
		})
		if !terminated {
			t.Fatalf("rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
		}
		tree := treeTestLines(t, out)
		want := []string{
			formatPrettyIssueGated(a, nil),
			"└── " + formatPrettyIssueGated(a, nil) + " " + ui.RenderMuted(treeCycleMarker),
		}
		if len(tree) != len(want) {
			t.Fatalf("expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
		}
		for i, line := range want {
			if tree[i] != line {
				t.Errorf("tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
			}
		}
	})

	t.Run("dotted child closes the cycle", func(t *testing.T) {
		x := cycleTestIssue("bd-x", "ex", "epic")
		x1 := cycleTestIssue("bd-x.1", "ex dot one", "task")
		issues := []*types.Issue{x, x1}
		// The stored edge makes bd-x a child of bd-x.1; the dotted fallback
		// makes bd-x.1 a child of bd-x, closing the cycle.
		allDeps := map[string][]*types.Dependency{
			"bd-x": {{IssueID: "bd-x", DependsOnID: "bd-x.1", Type: types.DepParentChild}},
		}
		out, terminated := captureBoundedStdout(t, func() {
			displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
		})
		if !terminated {
			t.Fatalf("rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
		}
		tree := treeTestLines(t, out)
		// bd-x sorts before bd-x.1, so bd-x is the entry.
		want := []string{
			formatPrettyIssueGated(x, nil),
			"└── " + formatPrettyIssueGated(x1, nil),
			"    └── " + formatPrettyIssueGated(x, nil) + " " + ui.RenderMuted(treeCycleMarker),
		}
		if len(tree) != len(want) {
			t.Fatalf("expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
		}
		for i, line := range want {
			if tree[i] != line {
				t.Errorf("tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
			}
		}
	})

	t.Run("parent page keeps every id", func(t *testing.T) {
		// --parent bd-p lists bd-p and its descendants; here the "descendant"
		// bd-d is also bd-p's parent, so the page is itself a rootless pair.
		p := cycleTestIssue("bd-p", "parent", "epic")
		d := cycleTestIssue("bd-d", "descendant", "task")
		issues := []*types.Issue{p, d}
		allDeps := map[string][]*types.Dependency{
			"bd-d": {{IssueID: "bd-d", DependsOnID: "bd-p", Type: types.DepParentChild}},
			"bd-p": {{IssueID: "bd-p", DependsOnID: "bd-d", Type: types.DepParentChild}},
		}
		out, terminated := captureBoundedStdout(t, func() {
			displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
		})
		if !terminated {
			t.Fatalf("rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
		}
		for _, id := range []string{"bd-p", "bd-d"} {
			if !strings.Contains(out, " "+id+" ") {
				t.Errorf("%s is missing from the --parent page although the footer counts it:\n%s", id, out)
			}
		}
		if n := strings.Count(out, treeCycleMarker); n != 1 {
			t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, out)
		}
	})
}

// AC-3 (GH#8570): a shared non-leaf subtree is expanded once, under the first
// parent in the listing's order; every later parent lists it as one stub line
// ending in treeSharedMarker, with nothing beneath it. A shared leaf keeps
// its full line under every parent.
func TestDisplayPrettyList_SharedSubtreeExpandsOnce(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	s := cycleTestIssue("bd-s", "shared", "task")
	leaf := cycleTestIssue("bd-t", "leaf", "task")
	issues := []*types.Issue{a, b, s, leaf}
	// bd-a parents bd-b and bd-s; bd-b also parents bd-s; bd-s parents bd-t.
	allDeps := map[string][]*types.Dependency{
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
		"bd-s": {
			{IssueID: "bd-s", DependsOnID: "bd-a", Type: types.DepParentChild},
			{IssueID: "bd-s", DependsOnID: "bd-b", Type: types.DepParentChild},
		},
		"bd-t": {{IssueID: "bd-t", DependsOnID: "bd-s", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}

	tree := treeTestLines(t, out)
	want := []string{
		formatPrettyIssueGated(a, nil),
		"├── " + formatPrettyIssueGated(b, nil),
		"│   └── " + formatPrettyIssueGated(s, nil),
		"│       └── " + formatPrettyIssueGated(leaf, nil),
		"└── " + formatPrettyIssueGated(s, nil) + " " + ui.RenderMuted(treeSharedMarker),
	}
	if len(tree) != len(want) {
		t.Fatalf("expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
	}
	for i, line := range want {
		if tree[i] != line {
			t.Errorf("tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
		}
	}
	if n := strings.Count(out, " bd-t "); n != 1 {
		t.Fatalf("bd-t must appear exactly once, got %d:\n%s", n, out)
	}
}

// describeTreeTestEdges renders a dependency fixture's parent-child rows for
// failure messages.
func describeTreeTestEdges(deps map[string][]*types.Dependency) string {
	var rows []string
	for child, list := range deps {
		for _, dep := range list {
			rows = append(rows, child+" child-of "+dep.DependsOnID)
		}
	}
	slices.Sort(rows)
	return strings.Join(rows, "\n")
}

// Over random graphs (fixed seed): the top-level lines are exactly the
// parentless issues followed by the compare-first member of every other
// source component of the parent-child graph, each group in compare order;
// every id is listed; the tree has one line per top-level entry plus one per
// edge; and no issue with children carries more than one unmarked line.
// The oracle is independent of the renderer: it is a Tarjan SCC pass over the
// edges the fixture generated.
func TestDisplayPrettyList_TopLevelIsOnePerSourceComponent(t *testing.T) {
	rng := rand.New(rand.NewPCG(8570, 1))
	for iter := 0; iter < 500; iter++ {
		n := 1 + rng.IntN(7)
		issues := make([]*types.Issue, n)
		for i := range issues {
			issue := cycleTestIssue(fmt.Sprintf("bd-g%d", i), fmt.Sprintf("gen %d", i), "task")
			issue.Priority = rng.IntN(3)
			issues[i] = issue
		}
		allDeps := map[string][]*types.Dependency{}
		edgeCount := rng.IntN(2*n + 2)
		for k := 0; k < edgeCount; k++ {
			child := issues[rng.IntN(n)]
			parent := issues[rng.IntN(n)] // self edges are allowed on purpose
			allDeps[child.ID] = append(allDeps[child.ID], &types.Dependency{
				IssueID:     child.ID,
				DependsOnID: parent.ID,
				Type:        types.DepParentChild,
			})
		}
		reverse := rng.IntN(2) == 1
		compare := compareIssuesForTree("", reverse)

		out, terminated := captureBoundedStdout(t, func() {
			displayPrettyListWithDepsMode(issues, false, allDeps, "", false, false, "", "", reverse, nil)
		})
		if !terminated {
			t.Fatalf("iter %d: rendering did not return within %v; edges:\n%s", iter, captureDeadline, describeTreeTestEdges(allDeps))
		}
		tree := treeTestLines(t, out)

		// Deduped parent -> children adjacency over the generated edges.
		adj := map[string][]string{}
		edgeSeen := map[string]bool{}
		edges := 0
		for _, list := range allDeps {
			for _, dep := range list {
				key := dep.DependsOnID + ":" + dep.IssueID
				if edgeSeen[key] {
					continue
				}
				edgeSeen[key] = true
				adj[dep.DependsOnID] = append(adj[dep.DependsOnID], dep.IssueID)
				edges++
			}
		}

		// Tarjan SCC over the whole listed graph.
		byID := make(map[string]*types.Issue, n)
		seen := make(map[string]bool, n)
		idx := make(map[string]int, n)
		low := make(map[string]int, n)
		onStack := make(map[string]bool, n)
		comp := make(map[string]int, n)
		var stack []string
		var comps [][]string
		next := 0
		var strongconnect func(v string)
		strongconnect = func(v string) {
			seen[v] = true
			idx[v], low[v] = next, next
			next++
			stack = append(stack, v)
			onStack[v] = true
			for _, w := range adj[v] {
				if !seen[w] {
					strongconnect(w)
					low[v] = min(low[v], low[w])
				} else if onStack[w] {
					low[v] = min(low[v], idx[w])
				}
			}
			if low[v] == idx[v] {
				var c []string
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp[w] = len(comps)
					c = append(c, w)
					if w == v {
						break
					}
				}
				comps = append(comps, c)
			}
		}
		for _, issue := range issues {
			byID[issue.ID] = issue
			if !seen[issue.ID] {
				strongconnect(issue.ID)
			}
		}

		// A component is a condensation source when no member has a parent in
		// another component. Singleton components without a self edge are the
		// real roots; every other source component promotes one entry.
		externalParent := make([]bool, len(comps))
		selfEdge := map[string]bool{}
		for p, cs := range adj {
			for _, c := range cs {
				if comp[p] != comp[c] {
					externalParent[comp[c]] = true
				}
				if p == c {
					selfEdge[p] = true
				}
			}
		}
		var wantRoots, wantEntries []*types.Issue
		for ci, c := range comps {
			if externalParent[ci] {
				continue
			}
			if len(c) == 1 && !selfEdge[c[0]] {
				wantRoots = append(wantRoots, byID[c[0]])
				continue
			}
			members := make([]*types.Issue, len(c))
			for i, id := range c {
				members[i] = byID[id]
			}
			slices.SortFunc(members, compare)
			wantEntries = append(wantEntries, members[0])
		}
		slices.SortFunc(wantRoots, compare)
		slices.SortFunc(wantEntries, compare)
		wantTopLevel := 0
		// Top-level lines carry no indentation and no child connector.
		for _, line := range tree {
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "│") ||
				strings.HasPrefix(line, "├") || strings.HasPrefix(line, "└") {
				continue
			}
			wantTopLevel++
		}
		expected := len(wantRoots) + len(wantEntries)
		if wantTopLevel != expected {
			t.Fatalf("iter %d: expected %d top-level lines (%d roots + %d entries), got %d:\n%s\nedges:\n%s",
				iter, expected, len(wantRoots), len(wantEntries), wantTopLevel, out, describeTreeTestEdges(allDeps))
		}
		// The top-level lines, in order, are the roots then the entries.
		ordered := make([]*types.Issue, 0, expected)
		ordered = append(ordered, wantRoots...)
		ordered = append(ordered, wantEntries...)
		toplevel := make([]string, 0, expected)
		for _, line := range tree {
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "│") ||
				strings.HasPrefix(line, "├") || strings.HasPrefix(line, "└") {
				continue
			}
			toplevel = append(toplevel, line)
		}
		for i, issue := range ordered {
			if i >= len(toplevel) || toplevel[i] != formatPrettyIssueGated(issue, nil) {
				t.Errorf("iter %d: top-level line %d is %q, want %s:\n%s\nedges:\n%s",
					iter, i, toplevel[i], issue.ID, out, describeTreeTestEdges(allDeps))
			}
		}

		// Every listed id appears somewhere in the tree.
		for _, issue := range issues {
			if !strings.Contains(out, " "+issue.ID+" ") {
				t.Errorf("iter %d: %s is missing although the footer counts it:\n%s\nedges:\n%s", iter, issue.ID, out, describeTreeTestEdges(allDeps))
			}
		}
		// The walk is bounded: one line per top-level entry plus one per edge.
		if len(tree) != expected+edges {
			t.Errorf("iter %d: expected exactly %d tree lines (%d top-level + %d edges), got %d:\n%s\nedges:\n%s",
				iter, expected+edges, expected, edges, len(tree), out, describeTreeTestEdges(allDeps))
		}
		// Each issue with children has exactly one unmarked line (its
		// expansion); every other appearance is a stub or the cycle marker.
		for _, issue := range issues {
			if len(adj[issue.ID]) == 0 {
				continue
			}
			unmarked := 0
			for _, line := range tree {
				if strings.Contains(line, " "+issue.ID+" ") &&
					!strings.Contains(line, treeCycleMarker) && !strings.Contains(line, treeSharedMarker) {
					unmarked++
				}
			}
			if unmarked != 1 {
				t.Errorf("iter %d: %s has children and must carry exactly one unmarked line, got %d:\n%s\nedges:\n%s",
					iter, issue.ID, unmarked, out, describeTreeTestEdges(allDeps))
			}
		}
	}
}

// ladderIssues builds a ladder of the given rungs. In the cyclic ladder bd-r
// parents x1, xi and yi are each other's parent, and x(i+1) is a child of
// both xi and yi. In the acyclic ladder ai parents bi and ci, which are both
// parents of a(i+1). Both shapes once multiplied the output of every shared
// rung by the number of rungs above it (GH#8570).
func ladderIssues(cyclic bool, rungs int) (issues []*types.Issue, allDeps map[string][]*types.Dependency) {
	allDeps = map[string][]*types.Dependency{}
	addChild := func(child *types.Issue, parentID string) {
		allDeps[child.ID] = append(allDeps[child.ID], &types.Dependency{
			IssueID: child.ID, DependsOnID: parentID, Type: types.DepParentChild,
		})
	}
	if cyclic {
		r := cycleTestIssue("bd-r", "root", "epic")
		issues = append(issues, r)
		var prev [2]*types.Issue // x_i, y_i
		for i := 1; i <= rungs; i++ {
			x := cycleTestIssue(fmt.Sprintf("bd-x%d", i), fmt.Sprintf("x ladder %d", i), "task")
			y := cycleTestIssue(fmt.Sprintf("bd-y%d", i), fmt.Sprintf("y ladder %d", i), "task")
			issues = append(issues, x, y)
			if i == 1 {
				addChild(x, r.ID)
			} else {
				addChild(x, prev[0].ID)
				addChild(x, prev[1].ID)
			}
			addChild(x, y.ID)
			addChild(y, x.ID)
			prev = [2]*types.Issue{x, y}
		}
		return issues, allDeps
	}
	for i := 1; i <= rungs; i++ {
		a := cycleTestIssue(fmt.Sprintf("bd-a%d", i), fmt.Sprintf("a ladder %d", i), "epic")
		b := cycleTestIssue(fmt.Sprintf("bd-b%d", i), fmt.Sprintf("b ladder %d", i), "task")
		c := cycleTestIssue(fmt.Sprintf("bd-c%d", i), fmt.Sprintf("c ladder %d", i), "task")
		issues = append(issues, a, b, c)
		addChild(b, a.ID)
		addChild(c, a.ID)
		if i > 1 {
			addChild(a, fmt.Sprintf("bd-b%d", i-1))
			addChild(a, fmt.Sprintf("bd-c%d", i-1))
		}
	}
	return issues, allDeps
}

// AC-4 (GH#8570): stacked shared trees return within the deadline, list
// every id, and stay bounded at V + E tree lines.
func TestDisplayPrettyList_LadderOutputStaysLinear(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cyclic bool
	}{
		{name: "cyclic ladder", cyclic: true},
		{name: "acyclic diamond ladder", cyclic: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues, allDeps := ladderIssues(tc.cyclic, 24)
			_, childrenMap := buildIssueTreeWithDepsOrdered(issues, allDeps, compareIssuesByPriority)
			edges := 0
			for _, children := range childrenMap {
				edges += len(children)
			}
			bound := len(issues) + edges

			out, terminated := captureBoundedStdout(t, func() {
				displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
			})
			if !terminated {
				t.Fatalf("24-rung ladder was not rendered within %v; the output is unbounded; first output:\n%s", captureDeadline, head(out, 20))
			}

			tree := treeTestLines(t, out)
			if len(tree) > bound {
				t.Fatalf("tree must be bounded at V+E lines (%d), got %d:\n%s", bound, len(tree), head(out, 40))
			}
			for _, issue := range issues {
				if !strings.Contains(out, " "+issue.ID+" ") {
					t.Errorf("%s is missing from the ladder listing although the footer counts it:\n%s", issue.ID, head(out, 20))
				}
			}
		})
	}
}

// AC-5 (GH#8570): an acyclic store with no shared non-leaf — nested roots, a
// dotted-ID child, one leaf under two parents, a lone root — renders exactly
// as it did before the cycle work: the shared leaf in full under both
// parents, and no line carries either marker.
func TestDisplayPrettyList_AcyclicOutputUnchanged(t *testing.T) {
	r1 := cycleTestIssue("bd-r1", "root one", "epic")
	c1 := cycleTestIssue("bd-c1", "child one", "task")
	c2 := cycleTestIssue("bd-c2", "grandchild", "task")
	r2 := cycleTestIssue("bd-r2", "root two", "epic")
	dotted := cycleTestIssue("bd-r2.1", "dotted child", "task")
	p1 := cycleTestIssue("bd-p1", "parent one", "epic")
	p2 := cycleTestIssue("bd-p2", "parent two", "epic")
	leaf := cycleTestIssue("bd-l", "shared leaf", "task")
	lone := cycleTestIssue("bd-z", "lone", "task")
	issues := []*types.Issue{r1, c1, c2, r2, dotted, p1, p2, leaf, lone}
	allDeps := map[string][]*types.Dependency{
		"bd-c1": {{IssueID: "bd-c1", DependsOnID: "bd-r1", Type: types.DepParentChild}},
		"bd-c2": {{IssueID: "bd-c2", DependsOnID: "bd-c1", Type: types.DepParentChild}},
		"bd-l": {
			{IssueID: "bd-l", DependsOnID: "bd-p1", Type: types.DepParentChild},
			{IssueID: "bd-l", DependsOnID: "bd-p2", Type: types.DepParentChild},
		},
		// bd-r2.1 is a child of bd-r2 through the dotted-ID fallback alone.
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
	}

	want := strings.Join([]string{
		formatPrettyIssueGated(p1, nil),
		"└── " + formatPrettyIssueGated(leaf, nil),
		formatPrettyIssueGated(p2, nil),
		"└── " + formatPrettyIssueGated(leaf, nil),
		formatPrettyIssueGated(r1, nil),
		"└── " + formatPrettyIssueGated(c1, nil),
		"    └── " + formatPrettyIssueGated(c2, nil),
		formatPrettyIssueGated(r2, nil),
		"└── " + formatPrettyIssueGated(dotted, nil),
		formatPrettyIssueGated(lone, nil),
		"",
		strings.Repeat("-", 80),
		"Total: 9 issues (9 open, 0 in progress)",
		"",
		"Status: ○ open  ◐ in_progress  ● blocked  ✓ closed  ❄ deferred",
		"Priority: P0–P4 (label only; not a status icon)",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("acyclic output is not byte-identical to base:\n got:\n%q\nwant:\n%q", out, want)
	}
}

// AC-6 (GH#8570): with --deps all, the annotation row of a node that is
// expanded once and stubbed under its later parent prints exactly once —
// directly beneath its expanded line — and no annotation follows the
// '(shown above)' stub.
func TestDisplayPrettyListWithDepsMode_SharedSubtreeAnnotatesOnce(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	s := cycleTestIssue("bd-s", "shared", "task")
	x := cycleTestIssue("bd-x", "blockee", "task")
	leaf := cycleTestIssue("bd-t", "leaf", "task")
	issues := []*types.Issue{a, b, s, x, leaf}
	// AC-3's store plus a blocks edge from bd-s to the listed bd-x.
	allDeps := map[string][]*types.Dependency{
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
		"bd-s": {
			{IssueID: "bd-s", DependsOnID: "bd-a", Type: types.DepParentChild},
			{IssueID: "bd-s", DependsOnID: "bd-b", Type: types.DepParentChild},
			{IssueID: "bd-s", DependsOnID: "bd-x", Type: types.DepBlocks},
		},
		"bd-t": {{IssueID: "bd-t", DependsOnID: "bd-s", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDepsMode(issues, false, allDeps, "all", false, false, "", "", false, nil)
	})
	if !terminated {
		t.Fatalf("bd list tree --deps rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
	}

	tree := treeTestLines(t, out)
	// The annotation row for bd-s -> bd-x: depGlyph line naming bd-x (the
	// legend's Deps row names no issue).
	annotations := 0
	annotationAt := -1
	for i, line := range tree {
		if strings.Contains(line, depGlyph) && strings.Contains(line, "bd-x ") {
			annotations++
			annotationAt = i
		}
	}
	if annotations != 1 {
		t.Fatalf("bd-s's depends-on row must render exactly once, got %d:\n%s", annotations, out)
	}
	// It sits directly beneath the expanded bd-s line.
	if annotationAt <= 0 || !strings.Contains(tree[annotationAt-1], " bd-s ") ||
		strings.Contains(tree[annotationAt-1], treeSharedMarker) {
		t.Fatalf("the annotation row must follow the expanded bd-s line directly:\n%s", out)
	}
	// The stub carries no annotations: the next tree line after it is bd-x's
	// top-level line, not an annotation.
	stubs := 0
	for i, line := range tree {
		if !strings.Contains(line, " bd-s ") || !strings.Contains(line, treeSharedMarker) {
			continue
		}
		stubs++
		if i+1 < len(tree) && strings.Contains(tree[i+1], depGlyph) {
			t.Fatalf("no annotation row may follow the '(shown above)' stub:\n%s", out)
		}
		if !strings.HasPrefix(line, "└── ") {
			t.Fatalf("the stub is one full line ending in the marker:\n%s", out)
		}
	}
	if stubs != 1 {
		t.Fatalf("expected exactly one '(shown above)' stub for bd-s, got %d:\n%s", stubs, out)
	}
}

// AC-7 (GH#8570): the promoted rootless entry follows the listing's requested
// order, like any top-level line. Default order lists the P1 member; reversed,
// the P2 member, and the cycle marker moves with the closing edge.
func TestDisplayPrettyList_RootlessCycleEntryFollowsRequestedOrder(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	a.Priority = 2
	b := cycleTestIssue("bd-b", "beta", "epic")
	b.Priority = 1
	issues := []*types.Issue{a, b}
	allDeps := map[string][]*types.Dependency{
		"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild}},
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
	}

	render := func(reverse bool) string {
		out, terminated := captureBoundedStdout(t, func() {
			displayPrettyListWithDepsMode(issues, false, allDeps, "", false, false, "", "", reverse, nil)
		})
		if !terminated {
			t.Fatalf("bd list tree rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
		}
		return out
	}

	// Default: P1 (bd-b) is the entry.
	out := render(false)
	want := []string{
		formatPrettyIssueGated(b, nil),
		"└── " + formatPrettyIssueGated(a, nil),
		"    └── " + formatPrettyIssueGated(b, nil) + " " + ui.RenderMuted(treeCycleMarker),
	}
	tree := treeTestLines(t, out)
	if len(tree) != len(want) {
		t.Fatalf("default order: expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
	}
	for i, line := range want {
		if tree[i] != line {
			t.Errorf("default order, tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
		}
	}

	// Reversed: P2 (bd-a) is the entry instead.
	out = render(true)
	want = []string{
		formatPrettyIssueGated(a, nil),
		"└── " + formatPrettyIssueGated(b, nil),
		"    └── " + formatPrettyIssueGated(a, nil) + " " + ui.RenderMuted(treeCycleMarker),
	}
	tree = treeTestLines(t, out)
	if len(tree) != len(want) {
		t.Fatalf("reverse order: expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
	}
	for i, line := range want {
		if tree[i] != line {
			t.Errorf("reverse order, tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
		}
	}
}

// AC-8 (GH#8570): the healthy hierarchy prints first, even when a cycle
// member sorts before the regular root, and the cycle entry follows: a
// subtree both a root and the cycle reach stays expanded under the root and
// is a '(shown above)' stub under the cycle.
func TestDisplayPrettyList_RootsPrintBeforeRootlessCycles(t *testing.T) {
	r := cycleTestIssue("bd-r", "root", "epic")
	s := cycleTestIssue("bd-s", "sub", "task")
	leaf := cycleTestIssue("bd-t", "leaf", "task")
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	issues := []*types.Issue{r, s, leaf, a, b}
	// bd-r parents bd-s, which parents bd-t; bd-a and bd-b are each other's
	// parent, and bd-s is also a child of bd-b.
	allDeps := map[string][]*types.Dependency{
		"bd-s": {
			{IssueID: "bd-s", DependsOnID: "bd-r", Type: types.DepParentChild},
			{IssueID: "bd-s", DependsOnID: "bd-b", Type: types.DepParentChild},
		},
		"bd-t": {{IssueID: "bd-t", DependsOnID: "bd-s", Type: types.DepParentChild}},
		"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild}},
		"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
	}

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v:\n%s", captureDeadline, head(out, 20))
	}

	// bd-a sorts before bd-r, but the rooted tree still prints first.
	want := []string{
		formatPrettyIssueGated(r, nil),
		"└── " + formatPrettyIssueGated(s, nil),
		"    └── " + formatPrettyIssueGated(leaf, nil),
		formatPrettyIssueGated(a, nil),
		"└── " + formatPrettyIssueGated(b, nil),
		"    ├── " + formatPrettyIssueGated(a, nil) + " " + ui.RenderMuted(treeCycleMarker),
		"    └── " + formatPrettyIssueGated(s, nil) + " " + ui.RenderMuted(treeSharedMarker),
	}
	tree := treeTestLines(t, out)
	if len(tree) != len(want) {
		t.Fatalf("expected exactly %d tree lines, got %d:\n%s", len(want), len(tree), out)
	}
	for i, line := range want {
		if tree[i] != line {
			t.Errorf("tree line %d mismatch:\n got: %q\nwant: %q", i, tree[i], line)
		}
	}
}
