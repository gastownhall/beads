package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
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

// A LEAF reachable through two parents is a diamond, not a cycle: it has
// nothing to expand, so it renders in full under both and carries no marker.
// This pins the cycle marker to the ancestor path; only a node with children
// is stubbed by the walk-wide expanded set (GH#8570).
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

// wantSharedMarker is the stub text a revisited non-leaf node ends in. It is
// spelled out here, not read from the production constant, so a change to the
// rendered words reddens these tests. treeCycleMarker contains the same words,
// so tests match it as a line suffix and the cycle marker as its full string.
const wantSharedMarker = "(shown above)"

// renderTreeLines renders issues through displayPrettyListWithDepsMode and
// returns the tree lines: everything above the footer's blank line.
func renderTreeLines(t *testing.T, issues []*types.Issue, allDeps map[string][]*types.Dependency, depsMode string, reverse bool) []string {
	t.Helper()
	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDepsMode(issues, false, allDeps, depsMode, false, false, "", "", reverse, nil)
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	var tree []string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			break
		}
		tree = append(tree, line)
	}
	return tree
}

// parentChildDeps builds parent-child rows from {child, parent} pairs.
func parentChildDeps(edges ...[2]string) map[string][]*types.Dependency {
	deps := make(map[string][]*types.Dependency)
	for _, e := range edges {
		deps[e[0]] = append(deps[e[0]], &types.Dependency{IssueID: e[0], DependsOnID: e[1], Type: types.DepParentChild})
	}
	return deps
}

// treeChildLine is the expected line for issue under prefix+connector, with
// an optional marker rendered the way the walk renders it.
func treeChildLine(prefix, connector string, issue *types.Issue, marker string) string {
	line := prefix + connector + formatPrettyIssueGated(issue, nil)
	if marker != "" {
		line += " " + ui.RenderMuted(marker)
	}
	return line
}

func assertTreeLines(t *testing.T, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	t.Fatalf("tree mismatch\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
}

func endsWithSharedMarker(line string) bool {
	return strings.HasSuffix(line, " "+ui.RenderMuted(wantSharedMarker))
}

func countLines(lines []string, pred func(string) bool) int {
	n := 0
	for _, line := range lines {
		if pred(line) {
			n++
		}
	}
	return n
}

// AC-3: a subtree reached through a second parent is expanded once. The
// later parent lists it as one full line ending in "(shown above)", the stub
// bd dep tree prints, with nothing beneath it (GH#8570).
func TestDisplayPrettyList_SharedSubtreeExpandsOnce(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	s := cycleTestIssue("bd-s", "shared", "epic")
	tt := cycleTestIssue("bd-t", "leaf", "task")
	deps := parentChildDeps(
		[2]string{"bd-b", "bd-a"},
		[2]string{"bd-s", "bd-a"},
		[2]string{"bd-s", "bd-b"},
		[2]string{"bd-t", "bd-s"},
	)

	got := renderTreeLines(t, []*types.Issue{a, b, s, tt}, deps, "", false)
	assertTreeLines(t, got, []string{
		formatPrettyIssueGated(a, nil),
		treeChildLine("", "├── ", b, ""),
		treeChildLine("│   ", "└── ", s, ""),
		treeChildLine("│       ", "└── ", tt, ""),
		treeChildLine("", "└── ", s, wantSharedMarker),
	})
	if n := countLines(got, func(l string) bool { return strings.Contains(l, "bd-t") }); n != 1 {
		t.Fatalf("bd-t must appear exactly once, got %d:\n%s", n, strings.Join(got, "\n"))
	}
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

// AC-1: the rootless cycle prints from its compare-first member as a
// top-level entry, and the edge that closes the cycle is the marked line.
func TestDisplayPrettyList_RootlessCycleRendersFromItsFirstMember(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	c := cycleTestIssue("bd-c", "gamma", "task")
	issues := []*types.Issue{a, b, c}
	deps := parentChildDeps(
		[2]string{"bd-a", "bd-b"},
		[2]string{"bd-b", "bd-a"},
		[2]string{"bd-c", "bd-b"},
	)

	out, terminated := captureBoundedStdout(t, func() {
		displayPrettyListWithDeps(issues, false, deps, false, false, "")
	})
	if !terminated {
		t.Fatalf("bd list tree rendering did not return within %v; first output:\n%s", captureDeadline, head(out, 20))
	}
	want := strings.Join([]string{
		formatPrettyIssueGated(a, nil),
		treeChildLine("", "└── ", b, ""),
		treeChildLine("    ", "├── ", a, treeCycleMarker),
		treeChildLine("    ", "└── ", c, ""),
		"",
		strings.Repeat("-", 80),
		listFooterLine(3, 3, 0, false, false, ""),
	}, "\n") + "\n"
	if !strings.HasPrefix(out, want) {
		t.Fatalf("tree mismatch\n got:\n%s\nwant prefix:\n%s", out, want)
	}
}

// Rootless shapes other than a mutual pair: a self edge, and a cycle closed
// by a dotted-ID child (bd-x.1 nests under bd-x by its ID, bd-x under bd-x.1
// by an edge). Each prints one top-level entry and one cycle marker.
func TestDisplayPrettyList_RootlessCycleEdgeShapes(t *testing.T) {
	x := cycleTestIssue("bd-x", "outer", "epic")
	x1 := cycleTestIssue("bd-x.1", "inner", "task")
	for _, tc := range []struct {
		name   string
		issues []*types.Issue
		deps   map[string][]*types.Dependency
		want   []string
	}{
		{
			name:   "self edge",
			issues: []*types.Issue{x},
			deps:   parentChildDeps([2]string{"bd-x", "bd-x"}),
			want: []string{
				formatPrettyIssueGated(x, nil),
				treeChildLine("", "└── ", x, treeCycleMarker),
			},
		},
		{
			name:   "cycle closed by a dotted id",
			issues: []*types.Issue{x1, x},
			deps:   parentChildDeps([2]string{"bd-x", "bd-x.1"}),
			want: []string{
				formatPrettyIssueGated(x, nil),
				treeChildLine("", "└── ", x1, ""),
				treeChildLine("    ", "└── ", x, treeCycleMarker),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTreeLines(t, renderTreeLines(t, tc.issues, tc.deps, "", false), tc.want)
		})
	}
}

// AC-2: a cycle that a rootless cycle reaches is not a top-level entry of its
// own. It prints once beneath the member that reaches it, with one marker per
// cycle, even though its members sort first.
func TestDisplayPrettyList_CycleBelowARootlessCycleIsNotAnEntry(t *testing.T) {
	a1 := cycleTestIssue("bd-a1", "upper one", "epic")
	a2 := cycleTestIssue("bd-a2", "upper two", "epic")
	b1 := cycleTestIssue("bd-b1", "lower one", "epic")
	b2 := cycleTestIssue("bd-b2", "lower two", "epic")
	a1.Priority, a2.Priority = 2, 2
	b1.Priority, b2.Priority = 0, 0
	deps := parentChildDeps(
		[2]string{"bd-a1", "bd-a2"},
		[2]string{"bd-a2", "bd-a1"},
		[2]string{"bd-b1", "bd-b2"},
		[2]string{"bd-b2", "bd-b1"},
		[2]string{"bd-b1", "bd-a2"},
	)

	got := renderTreeLines(t, []*types.Issue{a1, a2, b1, b2}, deps, "", false)
	assertTreeLines(t, got, []string{
		formatPrettyIssueGated(a1, nil),
		treeChildLine("", "└── ", a2, ""),
		treeChildLine("    ", "├── ", b1, ""),
		treeChildLine("    │   ", "└── ", b2, ""),
		treeChildLine("    │       ", "└── ", b1, treeCycleMarker),
		treeChildLine("    ", "└── ", a1, treeCycleMarker),
	})
}

// Property: over random small parent-child graphs (self edges, cycles,
// several parents), the top-level lines are the parentless issues, then the
// compare-first member of every source component no root reaches, each group
// in list order. Every issue appears, the tree has exactly one line per
// top-level entry plus one per edge, and each issue with children is expanded
// (printed without a marker) exactly once. The oracle is Tarjan's SCC
// algorithm over the generated edges, independent of the walk.
func TestDisplayPrettyList_TopLevelIsOnePerSourceComponent(t *testing.T) {
	idPattern := regexp.MustCompile(`bd-\d+`)
	cycleSuffix := " " + ui.RenderMuted(treeCycleMarker)
	rng := rand.New(rand.NewPCG(8570, 8666))
	for iter := 0; iter < 500; iter++ {
		n := 1 + rng.IntN(7)
		issues := make([]*types.Issue, n)
		for i := range issues {
			issues[i] = &types.Issue{ID: fmt.Sprintf("bd-%d", i+1), Title: "t", IssueType: "task", Status: types.StatusOpen, Priority: rng.IntN(3)}
		}
		children := make([][]int, n)
		hasParent := make([]bool, n)
		edgeSet := make(map[[2]int]bool)
		var pairs [][2]string
		for k := rng.IntN(2*n + 1); k > 0; k-- {
			p, c := rng.IntN(n), rng.IntN(n)
			if edgeSet[[2]int{p, c}] {
				continue
			}
			edgeSet[[2]int{p, c}] = true
			children[p] = append(children[p], c)
			hasParent[c] = true
			pairs = append(pairs, [2]string{issues[c].ID, issues[p].ID})
		}
		reverse := rng.IntN(2) == 1
		compare := compareIssuesForTree("", reverse)

		// Oracle: roots, what they reach, and the source SCCs of the rest.
		var roots []*types.Issue
		reached := make([]bool, n)
		var reach func(int)
		reach = func(v int) {
			if reached[v] {
				return
			}
			reached[v] = true
			for _, c := range children[v] {
				reach(c)
			}
		}
		for v := 0; v < n; v++ {
			if !hasParent[v] {
				roots = append(roots, issues[v])
				reach(v)
			}
		}
		comp := make([]int, n)
		for v := range comp {
			comp[v] = -1
		}
		index, low := make([]int, n), make([]int, n)
		onStack := make([]bool, n)
		var stack []int
		counter, comps := 0, 0
		var strong func(int)
		strong = func(v int) {
			counter++
			index[v], low[v] = counter, counter
			stack = append(stack, v)
			onStack[v] = true
			for _, c := range children[v] {
				if reached[c] {
					continue
				}
				if index[c] == 0 {
					strong(c)
					low[v] = min(low[v], low[c])
				} else if onStack[c] {
					low[v] = min(low[v], index[c])
				}
			}
			if low[v] == index[v] {
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp[w] = comps
					if w == v {
						break
					}
				}
				comps++
			}
		}
		for v := 0; v < n; v++ {
			if !reached[v] && index[v] == 0 {
				strong(v)
			}
		}
		fedFromOutside := make([]bool, comps)
		for v := 0; v < n; v++ {
			for _, c := range children[v] {
				if !reached[v] && !reached[c] && comp[v] != comp[c] {
					fedFromOutside[comp[c]] = true
				}
			}
		}
		first := make([]*types.Issue, comps)
		for v := 0; v < n; v++ {
			if reached[v] || fedFromOutside[comp[v]] {
				continue
			}
			if f := first[comp[v]]; f == nil || compare(issues[v], f) < 0 {
				first[comp[v]] = issues[v]
			}
		}
		var picks []*types.Issue
		for _, f := range first {
			if f != nil {
				picks = append(picks, f)
			}
		}
		slices.SortFunc(roots, compare)
		slices.SortFunc(picks, compare)
		var wantTop []string
		for _, issue := range append(roots, picks...) {
			wantTop = append(wantTop, issue.ID)
		}

		got := renderTreeLines(t, issues, parentChildDeps(pairs...), "", reverse)
		var gotTop []string
		unmarked := make(map[string]int)
		for _, line := range got {
			id := idPattern.FindString(line)
			if !strings.HasPrefix(line, "├") && !strings.HasPrefix(line, "└") && !strings.HasPrefix(line, "│") && !strings.HasPrefix(line, " ") {
				gotTop = append(gotTop, id)
			}
			if !strings.HasSuffix(line, cycleSuffix) && !endsWithSharedMarker(line) {
				unmarked[id]++
			}
		}
		if !slices.Equal(gotTop, wantTop) {
			t.Fatalf("graph %d (edges %v, reverse %v): top-level entries %v, want %v:\n%s", iter, pairs, reverse, gotTop, wantTop, strings.Join(got, "\n"))
		}
		if len(got) != len(wantTop)+len(pairs) {
			t.Fatalf("graph %d (edges %v): %d tree lines, want %d entries + %d edges:\n%s", iter, pairs, len(got), len(wantTop), len(pairs), strings.Join(got, "\n"))
		}
		for v, issue := range issues {
			if !slices.ContainsFunc(got, func(l string) bool { return idPattern.FindString(l) == issue.ID }) {
				t.Fatalf("graph %d (edges %v): %s missing:\n%s", iter, pairs, issue.ID, strings.Join(got, "\n"))
			}
			if len(children[v]) > 0 && unmarked[issue.ID] != 1 {
				t.Fatalf("graph %d (edges %v): %s has children and %d unmarked lines, want 1:\n%s", iter, pairs, issue.ID, unmarked[issue.ID], strings.Join(got, "\n"))
			}
		}
	}
}

// AC-4: stacked diamonds no longer multiply the output. Each rung used to
// double what printed beneath it (a 16-rung cyclic ladder printed past 17 MB);
// one walk-wide expanded set bounds a rendering by V + E tree lines, cyclic
// or not.
func TestDisplayPrettyList_LadderOutputStaysLinear(t *testing.T) {
	const rungs = 24
	ladder := func(edges [][2]string, ids []string) ([]*types.Issue, map[string][]*types.Dependency) {
		issues := make([]*types.Issue, 0, len(ids))
		for _, id := range ids {
			issues = append(issues, cycleTestIssue(id, "rung", "epic"))
		}
		return issues, parentChildDeps(edges...)
	}
	for _, tc := range []struct {
		name  string
		build func() ([]*types.Issue, map[string][]*types.Dependency, int)
	}{
		{
			name: "cyclic ladder",
			build: func() ([]*types.Issue, map[string][]*types.Dependency, int) {
				ids := []string{"bd-r"}
				edges := [][2]string{{"bd-x1", "bd-r"}}
				for i := 1; i <= rungs; i++ {
					x, y := fmt.Sprintf("bd-x%d", i), fmt.Sprintf("bd-y%d", i)
					ids = append(ids, x, y)
					edges = append(edges, [2]string{y, x}, [2]string{x, y})
					if i < rungs {
						next := fmt.Sprintf("bd-x%d", i+1)
						edges = append(edges, [2]string{next, x}, [2]string{next, y})
					}
				}
				issues, deps := ladder(edges, ids)
				return issues, deps, len(edges)
			},
		},
		{
			name: "acyclic diamond ladder",
			build: func() ([]*types.Issue, map[string][]*types.Dependency, int) {
				ids := []string{"bd-a1"}
				var edges [][2]string
				for i := 1; i <= rungs; i++ {
					a, b, c, next := fmt.Sprintf("bd-a%d", i), fmt.Sprintf("bd-b%d", i), fmt.Sprintf("bd-c%d", i), fmt.Sprintf("bd-a%d", i+1)
					ids = append(ids, b, c, next)
					edges = append(edges, [2]string{b, a}, [2]string{c, a}, [2]string{next, b}, [2]string{next, c})
				}
				issues, deps := ladder(edges, ids)
				return issues, deps, len(edges)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues, deps, edges := tc.build()
			got := renderTreeLines(t, issues, deps, "", false)
			if bound := len(issues) + edges; len(got) > bound {
				t.Fatalf("%d tree lines, more than V + E = %d; first lines:\n%s", len(got), bound, strings.Join(got[:min(20, len(got))], "\n"))
			}
			for _, issue := range issues {
				id := issue.ID
				if !slices.ContainsFunc(got, func(l string) bool { return strings.Contains(l, " "+id+" ") }) {
					t.Fatalf("%s is missing from the tree:\n%s", id, strings.Join(got, "\n"))
				}
			}
		})
	}
}

// AC-5: an acyclic store whose only shared node is a leaf renders exactly as
// before the walk-wide expanded set: nested roots, a dotted-ID child, a leaf
// under two parents (in full under both) and a lone root, with neither marker.
func TestDisplayPrettyList_AcyclicOutputUnchanged(t *testing.T) {
	p := cycleTestIssue("bd-p", "parent", "epic")
	q := cycleTestIssue("bd-q", "middle", "epic")
	l := cycleTestIssue("bd-l", "shared leaf", "task")
	p1 := cycleTestIssue("bd-p.1", "dotted", "task")
	z := cycleTestIssue("bd-z", "lone", "bug")
	z.Priority = 0
	deps := parentChildDeps(
		[2]string{"bd-q", "bd-p"},
		[2]string{"bd-l", "bd-p"},
		[2]string{"bd-l", "bd-q"},
	)

	got := renderTreeLines(t, []*types.Issue{l, p1, q, z, p}, deps, "", false)
	assertTreeLines(t, got, []string{
		formatPrettyIssueGated(z, nil),
		formatPrettyIssueGated(p, nil),
		treeChildLine("", "├── ", l, ""),
		treeChildLine("", "├── ", p1, ""),
		treeChildLine("", "└── ", q, ""),
		treeChildLine("    ", "└── ", l, ""),
	})
	for _, line := range got {
		if strings.Contains(line, wantSharedMarker) {
			t.Fatalf("acyclic tree carries a marker:\n%s", strings.Join(got, "\n"))
		}
	}
}

// AC-6: under --deps, a shared subtree's annotation rows print once, beneath
// its expanded line; the "(shown above)" stub carries none, like the cycle
// marker. bd-s carries a blocks edge on purpose: parent-child edges never
// annotate, so without one the assertion would hold vacuously.
func TestDisplayPrettyListWithDepsMode_SharedSubtreeAnnotatesOnce(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	s := cycleTestIssue("bd-s", "shared", "epic")
	tt := cycleTestIssue("bd-t", "leaf", "task")
	x := cycleTestIssue("bd-x", "blocker", "task")
	deps := parentChildDeps(
		[2]string{"bd-b", "bd-a"},
		[2]string{"bd-s", "bd-a"},
		[2]string{"bd-s", "bd-b"},
		[2]string{"bd-t", "bd-s"},
	)
	deps["bd-s"] = append(deps["bd-s"], &types.Dependency{IssueID: "bd-s", DependsOnID: "bd-x", Type: types.DepBlocks})

	got := renderTreeLines(t, []*types.Issue{a, b, s, tt, x}, deps, "all", false)
	isRow := func(l string) bool { return strings.Contains(l, depGlyph) && strings.Contains(l, "bd-x") }
	if n := countLines(got, isRow); n != 1 {
		t.Fatalf("bd-s's depends-on row must print exactly once, got %d:\n%s", n, strings.Join(got, "\n"))
	}
	expanded := slices.Index(got, treeChildLine("│   ", "└── ", s, ""))
	if expanded < 0 || expanded+1 >= len(got) || !isRow(got[expanded+1]) {
		t.Fatalf("the depends-on row must sit directly beneath bd-s's expanded line:\n%s", strings.Join(got, "\n"))
	}
	stub := slices.IndexFunc(got, endsWithSharedMarker)
	if stub < 0 || !strings.Contains(got[stub], "bd-s") {
		t.Fatalf("expected bd-s's (shown above) stub under bd-a:\n%s", strings.Join(got, "\n"))
	}
	if stub+1 < len(got) && strings.Contains(got[stub+1], depGlyph) {
		t.Fatalf("the (shown above) stub must not be followed by annotation rows:\n%s", strings.Join(got, "\n"))
	}
}

// AC-7: the promoted member of a rootless cycle is its first in the requested
// order, so reversing the order promotes the other member.
func TestDisplayPrettyList_RootlessCycleEntryFollowsRequestedOrder(t *testing.T) {
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	a.Priority, b.Priority = 2, 1
	deps := parentChildDeps([2]string{"bd-a", "bd-b"}, [2]string{"bd-b", "bd-a"})
	issues := []*types.Issue{a, b}

	assertTreeLines(t, renderTreeLines(t, issues, deps, "", false), []string{
		formatPrettyIssueGated(b, nil),
		treeChildLine("", "└── ", a, ""),
		treeChildLine("    ", "└── ", b, treeCycleMarker),
	})
	assertTreeLines(t, renderTreeLines(t, issues, deps, "", true), []string{
		formatPrettyIssueGated(a, nil),
		treeChildLine("", "└── ", b, ""),
		treeChildLine("    ", "└── ", a, treeCycleMarker),
	})
}

// AC-8: real roots print before promoted cycle members, even when a cycle
// member sorts first, so a subtree both reach is expanded under the root and
// the cycle lists it as "(shown above)".
func TestDisplayPrettyList_RootsPrintBeforeRootlessCycles(t *testing.T) {
	r := cycleTestIssue("bd-r", "root", "epic")
	s := cycleTestIssue("bd-s", "shared", "epic")
	tt := cycleTestIssue("bd-t", "leaf", "task")
	a := cycleTestIssue("bd-a", "alpha", "epic")
	b := cycleTestIssue("bd-b", "beta", "epic")
	deps := parentChildDeps(
		[2]string{"bd-s", "bd-r"},
		[2]string{"bd-t", "bd-s"},
		[2]string{"bd-a", "bd-b"},
		[2]string{"bd-b", "bd-a"},
		[2]string{"bd-s", "bd-b"},
	)

	got := renderTreeLines(t, []*types.Issue{a, b, r, s, tt}, deps, "", false)
	assertTreeLines(t, got, []string{
		formatPrettyIssueGated(r, nil),
		treeChildLine("", "└── ", s, ""),
		treeChildLine("    ", "└── ", tt, ""),
		formatPrettyIssueGated(a, nil),
		treeChildLine("", "└── ", b, ""),
		treeChildLine("    ", "├── ", a, treeCycleMarker),
		treeChildLine("    ", "└── ", s, wantSharedMarker),
	})
}

// linesNaming counts the tree lines that render id. Fixture IDs never prefix
// one another and titles never contain an ID, so "id " matches one line each.
func linesNaming(lines []string, id string) int {
	return countLines(lines, func(line string) bool { return strings.Contains(line, id+" ") })
}

func cycleMarkerLines(lines []string) int {
	return countLines(lines, func(line string) bool { return strings.Contains(line, treeCycleMarker) })
}

// AC-1: a six-member rootless loop prints one entry, the other five members
// beneath it and the marked closing edge: seven lines, one cycle marker.
func TestDisplayPrettyList_RootlessSixNodeLoopRenders(t *testing.T) {
	ids := []string{"bd-le1", "bd-lt1", "bd-lt2", "bd-le2", "bd-lt3", "bd-lt4"}
	var issues []*types.Issue
	var edges [][2]string
	for i, id := range ids {
		issues = append(issues, cycleTestIssue(id, "loop node", "task"))
		edges = append(edges, [2]string{ids[(i+1)%len(ids)], id})
	}

	got := renderTreeLines(t, issues, parentChildDeps(edges...), "", false)
	if n := cycleMarkerLines(got); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, strings.Join(got, "\n"))
	}
	for _, id := range ids {
		if linesNaming(got, id) == 0 {
			t.Fatalf("%s dropped out of the tree:\n%s", id, strings.Join(got, "\n"))
		}
	}
	if len(got) != len(ids)+1 {
		t.Fatalf("expected %d lines (entry, five members, marked closing edge), got %d:\n%s", len(ids)+1, len(got), strings.Join(got, "\n"))
	}
}

// AC-1: a self edge closes a cycle whether or not the issue has another
// parent. The rootless one is its own entry; the rooted one renders under its
// root. Each prints its marked self line once.
func TestDisplayPrettyList_SelfCycleRenders(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ss", "self parent", "epic"),
		cycleTestIssue("bd-sr", "root", "epic"),
		cycleTestIssue("bd-sq", "rooted self parent", "task"),
	}
	deps := parentChildDeps(
		[2]string{"bd-ss", "bd-ss"},
		[2]string{"bd-sq", "bd-sr"},
		[2]string{"bd-sq", "bd-sq"},
	)

	got := renderTreeLines(t, issues, deps, "", false)
	body := strings.Join(got, "\n")
	if n := cycleMarkerLines(got); n != 2 {
		t.Fatalf("expected two cycle markers (one per self edge), got %d:\n%s", n, body)
	}
	if n := linesNaming(got, "bd-ss"); n != 2 {
		t.Fatalf("bd-ss renders as the entry and as its own marked child (2), got %d:\n%s", n, body)
	}
	if n := linesNaming(got, "bd-sq"); n != 2 {
		t.Fatalf("bd-sq renders under bd-sr and as its own marked child (2), got %d:\n%s", n, body)
	}
}

// AC-1: the shape GH#8570 reported. A top-level epic recorded as a child of
// two of its own children, which also carry blocks edges on a sibling. Every
// issue prints, the blocks edges never nest, and no subtree is shared.
func TestDisplayPrettyList_EpicChildOfOwnChildRootless(t *testing.T) {
	issues := []*types.Issue{
		cycleTestIssue("bd-ee", "epic", "epic"),
		cycleTestIssue("bd-et1", "first task", "task"),
		cycleTestIssue("bd-et2", "second task", "task"),
		cycleTestIssue("bd-et3", "third task", "task"),
	}
	deps := parentChildDeps(
		[2]string{"bd-et1", "bd-ee"},
		[2]string{"bd-et2", "bd-ee"},
		[2]string{"bd-et3", "bd-ee"},
		[2]string{"bd-ee", "bd-et1"},
		[2]string{"bd-ee", "bd-et2"},
	)
	for _, id := range []string{"bd-et1", "bd-et2"} {
		deps[id] = append(deps[id], &types.Dependency{IssueID: id, DependsOnID: "bd-et3", Type: types.DepBlocks})
	}

	got := renderTreeLines(t, issues, deps, "", false)
	body := strings.Join(got, "\n")
	for _, issue := range issues {
		if linesNaming(got, issue.ID) == 0 {
			t.Fatalf("%s dropped out of the tree:\n%s", issue.ID, body)
		}
	}
	if n := linesNaming(got, "bd-et3"); n != 1 {
		t.Fatalf("bd-et3 must render exactly once, got %d:\n%s", n, body)
	}
	if n := cycleMarkerLines(got); n != 2 {
		t.Fatalf("expected two cycle markers, got %d:\n%s", n, body)
	}
	if n := countLines(got, endsWithSharedMarker); n != 0 {
		t.Fatalf("no subtree is reached twice here, got %d shared markers:\n%s", n, body)
	}
}

// AC-1: the entry of a rootless cycle is a cycle member, even when issues
// below the cycle sort first: each descendant renders once, nested under the
// cycle, never as a top-level line of its own.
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
	deps := parentChildDeps(
		[2]string{"bd-cy1", "bd-cy2"},
		[2]string{"bd-cy2", "bd-cy1"},
		[2]string{"bd-cm", "bd-cy2"},
		[2]string{"bd-cl", "bd-cm"},
	)

	got := renderTreeLines(t, issues, deps, "", false)
	body := strings.Join(got, "\n")
	if len(got) == 0 || (!strings.Contains(got[0], "bd-cy1 ") && !strings.Contains(got[0], "bd-cy2 ")) {
		t.Fatalf("the first top-level line must be a cycle member:\n%s", body)
	}
	for _, id := range []string{"bd-cl", "bd-cm"} {
		if n := linesNaming(got, id); n != 1 {
			t.Fatalf("%s must render exactly once, got %d:\n%s", id, n, body)
		}
	}
	for _, line := range got {
		if strings.HasPrefix(line, formatPrettyIssueGated(leaf, nil)) || strings.HasPrefix(line, formatPrettyIssueGated(mid, nil)) {
			t.Fatalf("a descendant of the cycle must not be a top-level line:\n%s", body)
		}
	}
	if n := cycleMarkerLines(got); n != 1 {
		t.Fatalf("expected exactly one cycle marker, got %d:\n%s", n, body)
	}
}
