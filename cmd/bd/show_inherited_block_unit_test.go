package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// fakeBlocked is one id's answer from IsBlocked.
type fakeBlocked struct {
	blocked  bool
	blockers []string
	err      error
}

// fakeBlockedProbe is the notice's reads over tables: IsBlocked from answers,
// and each id's edges from parents (its parent-child edges) and extra (any
// others). A read of the edges fails when it asks for an id in edgesErr. It
// records the ids each read was asked for, so a case can assert which reads
// the notice made.
type fakeBlockedProbe struct {
	answers  map[string]fakeBlocked
	parents  map[string][]string
	extra    map[string][]*types.Dependency
	edgesErr map[string]error
	asked    []string // IsBlocked, in order
	climbed  []string // GetDependencyRecordsForIssues, in order
}

func (f *fakeBlockedProbe) IsBlocked(_ context.Context, id string) (bool, []string, error) {
	f.asked = append(f.asked, id)
	a := f.answers[id]
	return a.blocked, a.blockers, a.err
}

func (f *fakeBlockedProbe) GetDependencyRecordsForIssues(_ context.Context, ids []string) (map[string][]*types.Dependency, error) {
	f.climbed = append(f.climbed, ids...)
	for _, id := range ids {
		if err := f.edgesErr[id]; err != nil {
			return nil, err
		}
	}
	out := make(map[string][]*types.Dependency, len(ids))
	for _, id := range ids {
		out[id] = append(out[id], f.extra[id]...)
		for _, parent := range f.parents[id] {
			out[id] = append(out[id], &types.Dependency{IssueID: id, DependsOnID: parent, Type: types.DepParentChild})
		}
	}
	return out, nil
}

func parentEdge(id string) *types.IssueWithDependencyMetadata {
	return &types.IssueWithDependencyMetadata{Issue: types.Issue{ID: id}, DependencyType: types.DepParentChild}
}

func blocksEdge(id string) *types.IssueWithDependencyMetadata {
	return &types.IssueWithDependencyMetadata{Issue: types.Issue{ID: id}, DependencyType: types.DepBlocks}
}

func waitsForEdge(id string) *types.IssueWithDependencyMetadata {
	return &types.IssueWithDependencyMetadata{Issue: types.Issue{ID: id}, DependencyType: types.DepWaitsFor}
}

// gateRecord is the stored waits-for edge from waiter onto spawner.
func gateRecord(waiter, spawner string) *types.Dependency {
	return &types.Dependency{IssueID: waiter, DependsOnID: spawner, Type: types.DepWaitsFor}
}

func TestInheritedBlockNote(t *testing.T) {
	t.Parallel()
	readErr := errors.New("read failed")
	held := fakeBlocked{blocked: true}

	for _, tc := range []struct {
		name     string
		status   types.Status
		deps     []*types.IssueWithDependencyMetadata
		unshown  bool // the listing misses an outbound edge (allShown false)
		answers  map[string]fakeBlocked
		parents  map[string][]string
		extra    map[string][]*types.Dependency
		edgesErr map[string]error
		want     string   // "" means no notice
		asked    []string // the ids probed, in order
		climbed  []string // the ids whose edges were read, in order
	}{
		{
			name:    "parent blocked from outside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-913"},
		},
		{
			name:    "parent's blockers keep their edge type and order",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-a", "kx-g (conditional-blocks)"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-a, kx-g (conditional-blocks)",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-a", "kx-g"},
		},
		{
			name:    "parent held through its own parent",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": held},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is held the same way (see: bd show kx-p)",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p"},
		},
		{
			// IsBlocked lists a waits-for gate's spawner while the spawner is
			// open, whether or not the gate holds: an open spawner with no
			// child holds nothing, and kx-913 may be all that holds the
			// parent. The notice names neither rather than a gate that may
			// hold nothing.
			name:    "a parent with a waits-for edge names no cause",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-g (waits-for)", "kx-913"}}},
			extra:   map[string][]*types.Dependency{"kx-p": {gateRecord("kx-p", "kx-g")}},
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p"},
		},
		{
			// A gate whose spawner closed holds while the spawner has an open
			// child, and IsBlocked no longer lists it: the parent is held by
			// its own gate, not through its parent, so the notice does not
			// point at it.
			name:    "a parent held by its own gate on a closed spawner is not pointed at",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": held},
			extra:   map[string][]*types.Dependency{"kx-p": {gateRecord("kx-p", "kx-g")}},
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p"},
		},
		{
			name:   "a parent with a waits-for edge does not hide the one that holds the issue",
			status: types.StatusOpen,
			deps:   []*types.IssueWithDependencyMetadata{parentEdge("kx-p1"), parentEdge("kx-p2")},
			answers: map[string]fakeBlocked{
				"kx-c":  held,
				"kx-p1": {blocked: true, blockers: []string{"kx-g (waits-for)"}},
				"kx-p2": {blocked: true, blockers: []string{"kx-913"}},
			},
			extra:   map[string][]*types.Dependency{"kx-p1": {gateRecord("kx-p1", "kx-g")}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p2 is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p1", "kx-p2"},
			climbed: []string{"kx-p1", "kx-p2", "kx-913"},
		},
		{
			name:    "an open blocker of its own is already shown",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{blocksEdge("kx-b"), parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": {blocked: true, blockers: []string{"kx-b"}}, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			asked:   []string{"kx-c"},
		},
		{
			name:    "not blocked",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			asked:   []string{"kx-c"},
		},
		{
			name:    "flag set but the parent is not blocked",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held},
			asked:   []string{"kx-c", "kx-p"},
		},
		{
			name:    "no parent edge reads nothing",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{blocksEdge("kx-b")},
			answers: map[string]fakeBlocked{"kx-c": held},
		},
		{
			name:    "closed issue reads nothing",
			status:  types.StatusClosed,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
		},
		{
			name:    "in_progress issue reads nothing",
			status:  types.StatusInProgress,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
		},
		{
			name:    "failed read of the issue prints nothing",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": {blocked: true, err: readErr}, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			asked:   []string{"kx-c"},
		},
		{
			name:    "failed read of the parent prints nothing",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}, err: readErr}},
			asked:   []string{"kx-c", "kx-p"},
		},
		{
			name:    "second parent edge is the blocked one",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p1"), nil, parentEdge("kx-p2")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p2": {blocked: true, blockers: []string{"kx-913"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p2 is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p1", "kx-p2"},
			climbed: []string{"kx-p2", "kx-913"},
		},
		{
			// TestParentChildCascade_OwnGateUnderExogenousParent's shape: the
			// parent's only blocker is this issue, its own child, so the
			// parent does not hold it for that reason. What holds it is above
			// the parent, and the notice names no cause rather than this issue.
			name:    "parent gated on this issue alone",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-c"}}},
			parents: map[string][]string{"kx-c": {"kx-p"}},
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-c"},
		},
		{
			// bd-eoxqs0: the engine reads a blocker as inside the parent's
			// subtree only when every parent-child path up from it reaches the
			// parent. This issue has a second parent outside kx-p's subtree, so
			// kx-p's gate on it is exogenous, kx-p holds its children, and this
			// issue is the whole cause.
			name:    "parent gated on this issue, which has a second parent outside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p"), parentEdge("kx-q")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-c"}}},
			parents: map[string][]string{"kx-c": {"kx-p", "kx-q"}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-c",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-c", "kx-q"},
		},
		{
			name:    "a sibling the parent gates, with a second parent outside, holds the issue",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-s"}}},
			parents: map[string][]string{"kx-s": {"kx-p", "kx-q"}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-s",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-s", "kx-q"},
		},
		{
			name:    "a blocker whose second parent is inside the subtree too is inside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-s"}}},
			parents: map[string][]string{"kx-s": {"kx-p", "kx-m"}, "kx-m": {"kx-p"}},
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-s", "kx-m"},
		},
		{
			// One path reaches the parent at the horizon and the other is cut
			// one edge short of it.
			name:    "a second path cut at the horizon reads as outside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-s"}}},
			parents: map[string][]string{
				"kx-s": {"kx-p", "kx-d4"}, "kx-d4": {"kx-d3"}, "kx-d3": {"kx-d2"}, "kx-d2": {"kx-d1"}, "kx-d1": {"kx-p"},
			},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-s",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-s", "kx-d4", "kx-d3", "kx-d2"},
		},
		{
			name:    "a sibling the parent gates is left out",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-s", "kx-913"}}},
			parents: map[string][]string{"kx-s": {"kx-p"}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-s", "kx-913"},
		},
		{
			name:    "a descendant at the engine's walk horizon is inside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-d4"}}},
			parents: map[string][]string{"kx-d4": {"kx-d3"}, "kx-d3": {"kx-d2"}, "kx-d2": {"kx-d1"}, "kx-d1": {"kx-p"}},
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-d4", "kx-d3", "kx-d2", "kx-d1"},
		},
		{
			name:    "a descendant past the horizon reads as outside, as to the engine",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-d5"}}},
			parents: map[string][]string{"kx-d5": {"kx-d4"}, "kx-d4": {"kx-d3"}, "kx-d3": {"kx-d2"}, "kx-d2": {"kx-d1"}, "kx-d1": {"kx-p"}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-d5",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-d5", "kx-d4", "kx-d3", "kx-d2"},
		},
		{
			name:   "a parent gated only from inside does not hide the one that holds the issue",
			status: types.StatusOpen,
			deps:   []*types.IssueWithDependencyMetadata{parentEdge("kx-p1"), parentEdge("kx-p2")},
			answers: map[string]fakeBlocked{
				"kx-c":  held,
				"kx-p1": {blocked: true, blockers: []string{"kx-s"}},
				"kx-p2": {blocked: true, blockers: []string{"kx-913"}},
			},
			parents: map[string][]string{"kx-s": {"kx-p1"}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p2 is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p1", "kx-p2"},
			climbed: []string{"kx-p1", "kx-s", "kx-p2", "kx-913"},
		},
		{
			name:    "only parent-child edges place a blocker inside the subtree",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-r"}}},
			extra:   map[string][]*types.Dependency{"kx-r": {{IssueID: "kx-r", DependsOnID: "kx-p", Type: types.DepRelated}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-r",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-r"},
		},
		{
			// The stored flag never counts an `external:` reference, and the
			// external-dependency policy holds back only the issue that names
			// one: it holds no child, so it is left out without a read.
			name:    "an external blocker of the parent is no reason the issue is held",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"external:pay:ship", "kx-913"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p"},
			climbed: []string{"kx-p", "kx-913"},
		},
		{
			name:     "failed read of the parent's edges prints nothing",
			status:   types.StatusOpen,
			deps:     []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers:  map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			edgesErr: map[string]error{"kx-p": readErr},
			asked:    []string{"kx-c", "kx-p"},
			climbed:  []string{"kx-p"},
		},
		{
			name:     "failed read of a blocker's parents prints nothing",
			status:   types.StatusOpen,
			deps:     []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers:  map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			edgesErr: map[string]error{"kx-913": readErr},
			asked:    []string{"kx-c", "kx-p"},
			climbed:  []string{"kx-p", "kx-913"},
		},
		{
			// A waits-for gate holds while its spawner has an open child,
			// whatever the spawner's status, and IsBlocked lists it only while
			// the spawner is open: an empty list proves nothing here.
			name:    "a waits-for edge of its own reads nothing",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{waitsForEdge("kx-s"), parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
		},
		{
			// An `external:` or cross-repo edge is in no listing and, on the
			// proxied route, in no IsBlocked list either.
			name:    "an outbound edge the listing does not show reads nothing",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			unshown: true,
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeBlockedProbe{answers: tc.answers, parents: tc.parents, extra: tc.extra, edgesErr: tc.edgesErr}
			issue := &types.Issue{ID: "kx-c", Status: tc.status}
			got := inheritedBlockNote(context.Background(), issue, tc.deps, !tc.unshown, fake)
			if got != tc.want {
				t.Errorf("note = %q, want %q", got, tc.want)
			}
			if strings.Join(fake.asked, " ") != strings.Join(tc.asked, " ") {
				t.Errorf("probed %v, want %v", fake.asked, tc.asked)
			}
			if strings.Join(fake.climbed, " ") != strings.Join(tc.climbed, " ") {
				t.Errorf("read the edges of %v, want %v", fake.climbed, tc.climbed)
			}
		})
	}
}

// A stored id is printed, so it must not be able to end the notice's line or
// redraw it: every id goes through printedIssueID, the blockers' included, and
// so does the edge type ParseBlocker reads back out of a blocker's spelling.
func TestInheritedBlockNoteSpellsStoredIDs(t *testing.T) {
	t.Parallel()
	const parent = "kx-p\nwarning: forged"
	const blocker = "kx-b\x1b[2K\rforged"
	// A plain blocks edge onto an id that ends in a parenthesized suffix:
	// Blocker.String spells it as the bare id, and ParseBlocker reads the
	// suffix back as the edge type.
	const suffixed = "kx-f (\n\x1b[2Kwarning: forged)"
	fake := &fakeBlockedProbe{answers: map[string]fakeBlocked{
		"kx-c": {blocked: true},
		parent: {blocked: true, blockers: []string{blocker, suffixed, blocker + " (conditional-blocks)"}},
	}}
	issue := &types.Issue{ID: "kx-c", Status: types.StatusOpen}
	got := inheritedBlockNote(context.Background(), issue, []*types.IssueWithDependencyMetadata{parentEdge(parent)}, true, fake)
	if got == "" {
		t.Fatal("no notice for a held child whose parent is blocked")
	}
	for _, raw := range []string{"\n", "\r", "\x1b"} {
		if strings.Contains(got, raw) {
			t.Errorf("notice carries a raw %q from a stored id: %q", raw, got)
		}
	}
	if !strings.HasSuffix(got, " (conditional-blocks)") {
		t.Errorf("the edge type of a blocker was lost: %q", got)
	}
}

func TestInheritedBlockNoteNilInputs(t *testing.T) {
	t.Parallel()
	fake := &fakeBlockedProbe{}
	deps := []*types.IssueWithDependencyMetadata{parentEdge("kx-p")}
	if got := inheritedBlockNote(context.Background(), nil, deps, true, fake); got != "" {
		t.Errorf("nil issue: note = %q, want none", got)
	}
	if got := inheritedBlockNote(context.Background(), &types.Issue{ID: "kx-c", Status: types.StatusOpen}, deps, true, nil); got != "" {
		t.Errorf("nil reads: note = %q, want none", got)
	}
}
