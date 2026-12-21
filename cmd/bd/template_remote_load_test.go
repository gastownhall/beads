package main

import (
	"context"
	"slices"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// shallowListingStore answers the molecule loader the way a remote backend
// (`bd connect`) does: the dependents listing carries each child in the served
// SHALLOW projection (workapi shallowDep: id, status, type, priority, title,
// close reason), the id-prefix scan is unsupported, and GetIssue returns the
// full row. remote=false makes it a store that is not a remote backend.
type shallowListingStore struct {
	storage.DoltStorage
	remote bool
	rows   map[string]*types.Issue
	// children maps a parent id to its parent-child dependents, in order.
	children map[string][]string
	reads    []string
}

func (s *shallowListingStore) IsRemoteBackendStore() bool { return s.remote }

func (s *shallowListingStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	s.reads = append(s.reads, id)
	row, ok := s.rows[id]
	if !ok {
		return nil, storage.ErrNotFound
	}
	clone := *row
	clone.Labels = slices.Clone(row.Labels)
	return &clone, nil
}

func (s *shallowListingStore) GetDependentsWithMetadata(_ context.Context, id string) ([]*types.IssueWithDependencyMetadata, error) {
	var out []*types.IssueWithDependencyMetadata
	for _, childID := range s.children[id] {
		full := s.rows[childID]
		out = append(out, &types.IssueWithDependencyMetadata{
			Issue: types.Issue{
				ID:          full.ID,
				Status:      full.Status,
				IssueType:   full.IssueType,
				Priority:    full.Priority,
				Title:       full.Title,
				CloseReason: full.CloseReason,
			},
			DependencyType: types.DepParentChild,
		})
	}
	return out, nil
}

func (*shallowListingStore) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return nil, &storage.ErrUnsupported{Op: "SearchIssues", Backend: "http"}
}

func (s *shallowListingStore) GetDependencyRecords(_ context.Context, id string) ([]*types.Dependency, error) {
	for parent, kids := range s.children {
		if slices.Contains(kids, id) {
			return []*types.Dependency{{IssueID: id, DependsOnID: parent, Type: types.DepParentChild}}, nil
		}
	}
	return nil, nil
}

func newWispMoleculeStore(remote bool) *shallowListingStore {
	return &shallowListingStore{
		remote: remote,
		rows: map[string]*types.Issue{
			"bd-wm": {ID: "bd-wm", Title: "Wisp molecule", IssueType: types.TypeEpic, Ephemeral: true, Description: "root text"},
			"bd-wm.1": {ID: "bd-wm.1", Title: "step one", IssueType: types.TypeTask, Ephemeral: true,
				Description: "do the {{thing}}", Labels: []string{"lane:sq"}, Assignee: "worker"},
			"bd-wm.1.1": {ID: "bd-wm.1.1", Title: "nested", IssueType: types.TypeTask, Ephemeral: true,
				Description: "nested text", Status: types.StatusClosed, CloseReason: "done"},
		},
		children: map[string][]string{"bd-wm": {"bd-wm.1"}, "bd-wm.1": {"bd-wm.1.1"}},
	}
}

// TestLoadTemplateSubgraphRemoteLoadsFullRows pins the 1.4.1 molecule-load
// fix: over a remote backend the dependents listing is shallow, so every
// member of a loaded molecule lost Ephemeral, Description, Labels and every
// other field outside the projection. `bd mol squash` then found no wisp
// children (squashed 0, exit 0), `bd mol distill` wrote steps without their
// text or labels, and a stored proto's step-only variables went unseen. The
// loader must hand callers the full row of every member, as a local store does.
func TestLoadTemplateSubgraphRemoteLoadsFullRows(t *testing.T) {
	s := newWispMoleculeStore(true)
	subgraph, err := loadTemplateSubgraph(context.Background(), s, "bd-wm")
	if err != nil {
		t.Fatalf("loadTemplateSubgraph: %v", err)
	}
	if got := len(subgraph.Issues); got != 3 {
		t.Fatalf("subgraph has %d members, want 3", got)
	}
	for _, id := range []string{"bd-wm.1", "bd-wm.1.1"} {
		got := subgraph.IssueMap[id]
		want := s.rows[id]
		if got == nil {
			t.Fatalf("%s missing from the subgraph", id)
		}
		if !got.Ephemeral || got.Description != want.Description || got.Assignee != want.Assignee ||
			!slices.Equal(got.Labels, want.Labels) || got.CloseReason != want.CloseReason {
			t.Errorf("%s = %+v, want the full row %+v", id, got, want)
		}
	}
	// Issues and IssueMap must name the same rows, or a caller that edits one
	// (burn, bond) would not see it through the other.
	for _, issue := range subgraph.Issues {
		if subgraph.IssueMap[issue.ID] != issue {
			t.Errorf("IssueMap[%s] is not the member in Issues", issue.ID)
		}
	}
	if len(wispChildrenOf(subgraph)) != 2 {
		t.Errorf("squash would see %d wisp children, want 2", len(wispChildrenOf(subgraph)))
	}
	// The root was read whole already; each child is read once more.
	if want := []string{"bd-wm", "bd-wm.1", "bd-wm.1.1"}; !slices.Equal(s.reads, want) {
		t.Errorf("GetIssue reads = %v, want %v", s.reads, want)
	}
}

// TestLoadTemplateSubgraphLocalKeepsListingRows: a local store's dependents
// listing already carries the full row, so the loader reads nothing more.
func TestLoadTemplateSubgraphLocalKeepsListingRows(t *testing.T) {
	s := newWispMoleculeStore(false)
	if _, err := loadTemplateSubgraph(context.Background(), s, "bd-wm"); err != nil {
		t.Fatalf("loadTemplateSubgraph: %v", err)
	}
	if want := []string{"bd-wm"}; !slices.Equal(s.reads, want) {
		t.Errorf("GetIssue reads = %v, want only the root %v", s.reads, want)
	}
}
