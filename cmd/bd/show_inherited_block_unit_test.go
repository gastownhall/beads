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

// fakeBlockedProbe answers from a table and records the ids it was asked for,
// so a case can assert which reads the notice made.
type fakeBlockedProbe struct {
	answers map[string]fakeBlocked
	asked   []string
}

func (f *fakeBlockedProbe) probe(_ context.Context, id string) (bool, []string, error) {
	f.asked = append(f.asked, id)
	a := f.answers[id]
	return a.blocked, a.blockers, a.err
}

func parentEdge(id string) *types.IssueWithDependencyMetadata {
	return &types.IssueWithDependencyMetadata{Issue: types.Issue{ID: id}, DependencyType: types.DepParentChild}
}

func blocksEdge(id string) *types.IssueWithDependencyMetadata {
	return &types.IssueWithDependencyMetadata{Issue: types.Issue{ID: id}, DependencyType: types.DepBlocks}
}

func TestInheritedBlockNote(t *testing.T) {
	t.Parallel()
	readErr := errors.New("read failed")
	held := fakeBlocked{blocked: true}

	for _, tc := range []struct {
		name    string
		status  types.Status
		deps    []*types.IssueWithDependencyMetadata
		answers map[string]fakeBlocked
		want    string   // "" means no notice
		asked   []string // the ids probed, in order
	}{
		{
			name:    "parent blocked from outside",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-913"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-913",
			asked:   []string{"kx-c", "kx-p"},
		},
		{
			name:    "parent's blockers keep their edge type and order",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": {blocked: true, blockers: []string{"kx-a", "kx-g (waits-for)"}}},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is blocked by kx-a, kx-g (waits-for)",
			asked:   []string{"kx-c", "kx-p"},
		},
		{
			name:    "parent held through its own parent",
			status:  types.StatusOpen,
			deps:    []*types.IssueWithDependencyMetadata{parentEdge("kx-p")},
			answers: map[string]fakeBlocked{"kx-c": held, "kx-p": held},
			want:    "note: kx-c is not in bd ready and has no open blocker of its own: its parent kx-p is held the same way (see: bd show kx-p)",
			asked:   []string{"kx-c", "kx-p"},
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
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeBlockedProbe{answers: tc.answers}
			issue := &types.Issue{ID: "kx-c", Status: tc.status}
			got := inheritedBlockNote(context.Background(), issue, tc.deps, fake.probe)
			if got != tc.want {
				t.Errorf("note = %q, want %q", got, tc.want)
			}
			if strings.Join(fake.asked, " ") != strings.Join(tc.asked, " ") {
				t.Errorf("probed %v, want %v", fake.asked, tc.asked)
			}
		})
	}
}

// A stored id is printed, so it must not be able to end the notice's line or
// redraw it: every id goes through printedIssueID, the blockers' included.
func TestInheritedBlockNoteSpellsStoredIDs(t *testing.T) {
	t.Parallel()
	const parent = "kx-p\nwarning: forged"
	const blocker = "kx-b\x1b[2K\rforged"
	fake := &fakeBlockedProbe{answers: map[string]fakeBlocked{
		"kx-c": {blocked: true},
		parent: {blocked: true, blockers: []string{blocker, blocker + " (waits-for)"}},
	}}
	issue := &types.Issue{ID: "kx-c", Status: types.StatusOpen}
	got := inheritedBlockNote(context.Background(), issue, []*types.IssueWithDependencyMetadata{parentEdge(parent)}, fake.probe)
	if got == "" {
		t.Fatal("no notice for a held child whose parent is blocked")
	}
	for _, raw := range []string{"\n", "\r", "\x1b"} {
		if strings.Contains(got, raw) {
			t.Errorf("notice carries a raw %q from a stored id: %q", raw, got)
		}
	}
	if !strings.HasSuffix(got, " (waits-for)") {
		t.Errorf("the edge type of a blocker was lost: %q", got)
	}
}

func TestInheritedBlockNoteNilInputs(t *testing.T) {
	t.Parallel()
	fake := &fakeBlockedProbe{}
	deps := []*types.IssueWithDependencyMetadata{parentEdge("kx-p")}
	if got := inheritedBlockNote(context.Background(), nil, deps, fake.probe); got != "" {
		t.Errorf("nil issue: note = %q, want none", got)
	}
	if got := inheritedBlockNote(context.Background(), &types.Issue{ID: "kx-c", Status: types.StatusOpen}, deps, nil); got != "" {
		t.Errorf("nil probe: note = %q, want none", got)
	}
}
