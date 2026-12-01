package main

import (
	"os"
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

// A node reachable through two parents is a diamond, not a cycle: it must
// render under both and carry no marker. This pins the guard to the ancestor
// path so it cannot drift into a whole-walk visited set.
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
