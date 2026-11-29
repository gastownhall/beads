package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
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

// A leaf reachable through two parents is a diamond, not a cycle: it must
// render under both and carry no marker. Only a node with children is
// expanded once and listed as shown above on later paths (GH#8570); a leaf
// has nothing to elide.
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

// treeBody is the tree part of a displayPrettyList* capture: everything above
// the blank line and rule that open the summary.
func treeBody(out string) string {
	if i := strings.Index(out, "\n\n"+strings.Repeat("-", 80)); i >= 0 {
		return out[:i]
	}
	return out
}

// countLines counts the tree lines that render id. Fixture ids never prefix
// one another and titles never contain an id, so "id " matches one line each.
func countLines(body, id string) int {
	return strings.Count(body, id+" ")
}

func parentChild(child, parent string) *types.Dependency {
	return &types.Dependency{IssueID: child, DependsOnID: parent, Type: types.DepParentChild}
}

// depsOf groups dependency rows by their issue, the shape allDeps has.
func depsOf(rows ...*types.Dependency) map[string][]*types.Dependency {
	allDeps := make(map[string][]*types.Dependency)
	for _, row := range rows {
		allDeps[row.IssueID] = append(allDeps[row.IssueID], row)
	}
	return allDeps
}

func renderTreeBody(t *testing.T, issues []*types.Issue, allDeps map[string][]*types.Dependency) string {
	t.Helper()
	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, allDeps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	return treeBody(out)
}

// A parent-child cycle with no outside parent has no root. Before GH#8570
// every member, and everything below them, dropped out of the tree while the
// summary still counted them.
func TestDisplayPrettyList_RootlessMutualCycleRenders(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ma", "alpha", "epic"),
		cycleTestIssue("bd-mb", "beta", "epic"),
		cycleTestIssue("bd-ml", "leaf", "task"),
		cycleTestIssue("bd-mz", "unrelated", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-ma", "bd-mb"),
		parentChild("bd-mb", "bd-ma"),
		parentChild("bd-ml", "bd-ma"),
	)

	body := renderTreeBody(t, issues, allDeps)
	if n := strings.Count(body, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, body)
	}
	a, b := countLines(body, "bd-ma"), countLines(body, "bd-mb")
	if !(a == 2 && b == 1) && !(a == 1 && b == 2) {
		t.Fatalf("the cycle entry renders twice (its line and the marked closing edge) and the other member once; got bd-ma=%d bd-mb=%d:\n%s", a, b, body)
	}
	for _, id := range []string{"bd-ml", "bd-mz"} {
		if n := countLines(body, id); n != 1 {
			t.Fatalf("%s must render exactly once, got %d:\n%s", id, n, body)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		topLevel := !strings.HasPrefix(line, "├") && !strings.HasPrefix(line, "└") && !strings.HasPrefix(line, "│") && !strings.HasPrefix(line, " ")
		if topLevel && strings.Contains(line, treeCycleMarker) {
			t.Fatalf("the entry's top-level line must not carry the marker:\n%s", body)
		}
	}
}

func TestDisplayPrettyList_RootlessSixNodeLoopRenders(t *testing.T) {
	ids := []string{"bd-le1", "bd-lt1", "bd-lt2", "bd-le2", "bd-lt3", "bd-lt4"}
	var issues []*types.Issue
	var rows []*types.Dependency
	for i, id := range ids {
		issues = append(issues, cycleTestIssue(id, "loop node", "task"))
		rows = append(rows, parentChild(ids[(i+1)%len(ids)], id))
	}

	body := renderTreeBody(t, issues, depsOf(rows...))
	if n := strings.Count(body, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, body)
	}
	for _, id := range ids {
		if countLines(body, id) == 0 {
			t.Fatalf("%s dropped out of the tree:\n%s", id, body)
		}
	}
	if n := len(strings.Split(body, "\n")); n != len(ids)+1 {
		t.Fatalf("expected %d lines (entry, five members, marked closing edge), got %d:\n%s", len(ids)+1, n, body)
	}
}

func TestDisplayPrettyList_SelfCycleRenders(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ss", "self parent", "epic"),
		cycleTestIssue("bd-sr", "root", "epic"),
		cycleTestIssue("bd-sq", "rooted self parent", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-ss", "bd-ss"),
		parentChild("bd-sq", "bd-sr"),
		parentChild("bd-sq", "bd-sq"),
	)

	body := renderTreeBody(t, issues, allDeps)
	if n := strings.Count(body, treeCycleMarker); n != 2 {
		t.Fatalf("expected two cycle markers (one per self edge), got %d:\n%s", n, body)
	}
	if n := countLines(body, "bd-ss"); n != 2 {
		t.Fatalf("bd-ss renders as the entry and as its own marked child (2), got %d:\n%s", n, body)
	}
	if n := countLines(body, "bd-sq"); n != 2 {
		t.Fatalf("bd-sq renders under bd-sr and as its own marked child (2), got %d:\n%s", n, body)
	}
}

// The shape GH#8570 reported: a top-level epic recorded as a child of two of
// its own children, which also carry blocks edges on a sibling. The blocks
// edges never nest.
func TestDisplayPrettyList_EpicChildOfOwnChildRootless(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ee", "epic", "epic"),
		cycleTestIssue("bd-et1", "first task", "task"),
		cycleTestIssue("bd-et2", "second task", "task"),
		cycleTestIssue("bd-et3", "third task", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-et1", "bd-ee"),
		parentChild("bd-et2", "bd-ee"),
		parentChild("bd-et3", "bd-ee"),
		parentChild("bd-ee", "bd-et1"),
		parentChild("bd-ee", "bd-et2"),
		&types.Dependency{IssueID: "bd-et1", DependsOnID: "bd-et3", Type: types.DepBlocks},
		&types.Dependency{IssueID: "bd-et2", DependsOnID: "bd-et3", Type: types.DepBlocks},
	)

	body := renderTreeBody(t, issues, allDeps)
	for _, id := range []string{"bd-ee", "bd-et1", "bd-et2", "bd-et3"} {
		if countLines(body, id) == 0 {
			t.Fatalf("%s dropped out of the tree:\n%s", id, body)
		}
	}
	if n := countLines(body, "bd-et3"); n != 1 {
		t.Fatalf("bd-et3 must render exactly once, got %d:\n%s", n, body)
	}
	if n := strings.Count(body, treeCycleMarker); n != 2 {
		t.Fatalf("expected two cycle markers, got %d:\n%s", n, body)
	}
	if strings.Contains(body, treeShownAboveMarker) {
		t.Fatalf("no subtree is reached twice here:\n%s", body)
	}
}

// Stacked diamonds closed into a cycle: a path-scoped walk renders 2^k paths
// and never finishes. Expanding each node once keeps the listing linear.
func TestDisplayPrettyList_CyclicLadderIsLinear(t *testing.T) {
	const k = 24
	rung := func(kind string, i int) string { return fmt.Sprintf("bd-%s%02d", kind, i) }
	issues := []*types.Issue{cycleTestIssue("bd-root", "root", "epic")}
	rows := []*types.Dependency{parentChild(rung("e", 0), "bd-root")}
	for i := 0; i <= k; i++ {
		issues = append(issues, cycleTestIssue(rung("e", i), "rung epic", "epic"))
	}
	for i := 0; i < k; i++ {
		issues = append(issues, cycleTestIssue(rung("a", i), "left", "task"), cycleTestIssue(rung("b", i), "right", "task"))
		rows = append(rows,
			parentChild(rung("a", i), rung("e", i)),
			parentChild(rung("b", i), rung("e", i)),
			parentChild(rung("e", i+1), rung("a", i)),
			parentChild(rung("e", i+1), rung("b", i)),
		)
	}
	rows = append(rows, parentChild(rung("e", 0), rung("e", k)))

	body := renderTreeBody(t, issues, depsOf(rows...))
	for _, issue := range issues {
		if countLines(body, issue.ID) == 0 {
			t.Fatalf("%s dropped out of the tree:\n%s", issue.ID, head(body, 40))
		}
	}
	for i := 1; i <= k; i++ {
		if n := countLines(body, rung("e", i)); n > 2 {
			t.Fatalf("%s rendered %d times; a node is expanded once and listed once more at most:\n%s", rung("e", i), n, head(body, 40))
		}
	}
	if n, limit := len(strings.Split(body, "\n")), len(issues)+len(rows); n > limit {
		t.Fatalf("tree has %d lines, more than issues+edges (%d)", n, limit)
	}
	if n := strings.Count(body, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, head(body, 40))
	}
	if !strings.Contains(body, treeShownAboveMarker) {
		t.Fatalf("each rung's second parent must list the shared epic as shown above:\n%s", head(body, 40))
	}
}

// A shared node with its own subtree is expanded once; its second parent lists
// it as shown above, and its children render once.
func TestDisplayPrettyList_DiamondWithSubtreeShownAbove(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-dr", "root", "epic"),
		cycleTestIssue("bd-dp", "left", "epic"),
		cycleTestIssue("bd-dq", "right", "epic"),
		cycleTestIssue("bd-ds", "shared", "epic"),
		cycleTestIssue("bd-dl", "leaf", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-dp", "bd-dr"),
		parentChild("bd-dq", "bd-dr"),
		parentChild("bd-ds", "bd-dp"),
		parentChild("bd-ds", "bd-dq"),
		parentChild("bd-dl", "bd-ds"),
	)

	body := renderTreeBody(t, issues, allDeps)
	if n := countLines(body, "bd-ds"); n != 2 {
		t.Fatalf("bd-ds renders under both parents (2), got %d:\n%s", n, body)
	}
	if n := strings.Count(body, treeShownAboveMarker); n != 1 {
		t.Fatalf("expected exactly one shown-above marker, got %d:\n%s", n, body)
	}
	if n := countLines(body, "bd-dl"); n != 1 {
		t.Fatalf("bd-dl must render once, under bd-ds's first appearance, got %d:\n%s", n, body)
	}
	if strings.Contains(body, treeCycleMarker) {
		t.Fatalf("a diamond is not a cycle:\n%s", body)
	}
}

// Acyclic input, a leaf reached by two parents included, renders exactly as
// before: no marker, the shared leaf under both parents.
func TestDisplayPrettyList_AcyclicOutputUnchanged(t *testing.T) {
	r := cycleTestIssue("bd-ur", "root", "epic")
	x := cycleTestIssue("bd-ux", "left", "epic")
	y := cycleTestIssue("bd-uy", "right", "epic")
	c := cycleTestIssue("bd-uc", "shared leaf", "task")
	w := cycleTestIssue("bd-uw", "only child", "task")
	issues := []*types.Issue{r, x, y, c, w}
	allDeps := depsOf(
		parentChild("bd-ux", "bd-ur"),
		parentChild("bd-uy", "bd-ur"),
		parentChild("bd-uc", "bd-ux"),
		parentChild("bd-uc", "bd-uy"),
		parentChild("bd-uw", "bd-uy"),
	)

	body := renderTreeBody(t, issues, allDeps)
	want := strings.Join([]string{
		formatPrettyIssue(r),
		"├── " + formatPrettyIssue(x),
		"│   └── " + formatPrettyIssue(c),
		"└── " + formatPrettyIssue(y),
		"    ├── " + formatPrettyIssue(c),
		"    └── " + formatPrettyIssue(w),
	}, "\n")
	if body != want {
		t.Fatalf("acyclic tree changed:\n got:\n%s\nwant:\n%s", body, want)
	}
}

// The --deps arm of the shown-above rule: the shared node's dependency rows
// belong to its first appearance only.
func TestDisplayPrettyListWithDepsMode_ShownAboveCarriesNoAnnotations(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-dr", "root", "epic"),
		cycleTestIssue("bd-dp", "left", "epic"),
		cycleTestIssue("bd-dq", "right", "epic"),
		cycleTestIssue("bd-ds", "shared", "epic"),
		cycleTestIssue("bd-dl", "leaf", "task"),
		cycleTestIssue("bd-dx", "blocker", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-dp", "bd-dr"),
		parentChild("bd-dq", "bd-dr"),
		parentChild("bd-ds", "bd-dp"),
		parentChild("bd-ds", "bd-dq"),
		parentChild("bd-dl", "bd-ds"),
		&types.Dependency{IssueID: "bd-ds", DependsOnID: "bd-dx", Type: types.DepBlocks},
	)

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDepsMode(issues, false, allDeps, "all", false, false, "", "", false, nil)
	})
	if !terminated {
		t.Fatalf("bd list --tree --deps did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	body := treeBody(out)
	if n := strings.Count(body, treeShownAboveMarker); n != 1 {
		t.Fatalf("expected exactly one shown-above marker, got %d:\n%s", n, body)
	}
	annotations := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, depGlyph) && strings.Contains(line, "bd-dx") {
			annotations++
		}
	}
	if annotations != 1 {
		t.Fatalf("bd-ds's depends-on row must render exactly once, under its first appearance, got %d:\n%s", annotations, body)
	}
}

func TestDisplayPrettyList_ReverseSortStillTerminates(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ma", "alpha", "epic"),
		cycleTestIssue("bd-mb", "beta", "epic"),
		cycleTestIssue("bd-ml", "leaf", "task"),
		cycleTestIssue("bd-mz", "unrelated", "task"),
	}
	allDeps := depsOf(
		parentChild("bd-ma", "bd-mb"),
		parentChild("bd-mb", "bd-ma"),
		parentChild("bd-ml", "bd-ma"),
	)

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDepsMode(issues, false, allDeps, "", false, false, "", "", true, nil)
	})
	if !terminated {
		t.Fatalf("reverse-sorted tree did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	body := treeBody(out)
	for _, issue := range issues {
		if countLines(body, issue.ID) == 0 {
			t.Fatalf("%s dropped out of the reverse-sorted tree:\n%s", issue.ID, body)
		}
	}
	if n := strings.Count(body, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, body)
	}
}

// The entry of a rootless cycle is a cycle member, found by climbing parents,
// even when an issue below the cycle sorts first: the descendant renders once,
// nested under the cycle, never as a top-level line of its own.
func TestDisplayPrettyList_RootlessCycleEntryIsCycleMember(t *testing.T) {
	leaf := cycleTestIssue("bd-cl", "deep leaf", "task")
	leaf.Priority = 0 // sorts ahead of every cycle member
	mid := cycleTestIssue("bd-cm", "middle", "task")
	mid.Priority = 0
	issues := []*types.Issue{
		leaf,
		mid,
		cycleTestIssue("bd-cy1", "first member", "epic"),
		cycleTestIssue("bd-cy2", "second member", "epic"),
	}
	allDeps := depsOf(
		parentChild("bd-cy1", "bd-cy2"),
		parentChild("bd-cy2", "bd-cy1"),
		parentChild("bd-cm", "bd-cy2"),
		parentChild("bd-cl", "bd-cm"),
	)

	body := renderTreeBody(t, issues, allDeps)
	lines := strings.Split(body, "\n")
	if !strings.Contains(lines[0], "bd-cy1 ") && !strings.Contains(lines[0], "bd-cy2 ") {
		t.Fatalf("the first top-level line must be a cycle member, got %q:\n%s", lines[0], body)
	}
	for _, id := range []string{"bd-cl", "bd-cm"} {
		if n := countLines(body, id); n != 1 {
			t.Fatalf("%s must render exactly once, got %d:\n%s", id, n, body)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, formatPrettyIssue(leaf)) || strings.HasPrefix(line, formatPrettyIssue(mid)) {
			t.Fatalf("a descendant of the cycle must not be a top-level line:\n%s", body)
		}
	}
	if n := strings.Count(body, treeCycleMarker); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, body)
	}
}
