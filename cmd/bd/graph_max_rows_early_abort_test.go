package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// chainGraphStore is an in-memory chain gr-0 -> gr-1 -> ... -> gr-(n-1)
// (each node depends on the next) that counts per-node traversal calls.
type chainGraphStore struct {
	storage.DoltStorage
	n     int
	calls int
}

func (s *chainGraphStore) ExactIDLookupOnly() bool { return true }

func (s *chainGraphStore) issue(i int) *types.Issue {
	return &types.Issue{ID: fmt.Sprintf("gr-%d", i), Title: fmt.Sprintf("node %d", i), Status: types.StatusOpen, IssueType: types.TypeTask}
}

func (s *chainGraphStore) index(id string) int {
	var i int
	if _, err := fmt.Sscanf(id, "gr-%d", &i); err != nil || i < 0 || i >= s.n {
		return -1
	}
	return i
}

func (s *chainGraphStore) SearchIssues(_ context.Context, _ string, f types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range f.IDs {
		if i := s.index(id); i >= 0 {
			out = append(out, s.issue(i))
		}
	}
	return out, nil
}

func (s *chainGraphStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	if i := s.index(id); i >= 0 {
		return s.issue(i), nil
	}
	return nil, nil
}

func (s *chainGraphStore) GetDependents(_ context.Context, id string) ([]*types.Issue, error) {
	s.calls++
	if i := s.index(id); i > 0 {
		return []*types.Issue{s.issue(i - 1)}, nil
	}
	return nil, nil
}

func (s *chainGraphStore) GetDependencies(_ context.Context, id string) ([]*types.Issue, error) {
	s.calls++
	if i := s.index(id); i >= 0 && i+1 < s.n {
		return []*types.Issue{s.issue(i + 1)}, nil
	}
	return nil, nil
}

func (s *chainGraphStore) GetDependencyRecords(_ context.Context, id string) ([]*types.Dependency, error) {
	s.calls++
	if i := s.index(id); i >= 0 && i+1 < s.n {
		return []*types.Dependency{{IssueID: id, DependsOnID: fmt.Sprintf("gr-%d", i+1), Type: types.DepBlocks}}, nil
	}
	return nil, nil
}

// TestGraphMaxRowsAbortsTraversalEarly pins GH#8718: `bd graph <id>
// --max-rows N` must stop walking the connected component once it has seen
// more than N nodes, so a row cap bounds the store work of the failure path
// to O(N) instead of O(component size).
func TestGraphMaxRowsAbortsTraversalEarly(t *testing.T) {
	const componentSize = 100
	const maxRows = 5

	fake := &chainGraphStore{n: componentSize}
	origStore, origRootCtx, origAll := store, rootCtx, graphAll
	t.Cleanup(func() { store, rootCtx, graphAll = origStore, origRootCtx, origAll })
	store = fake
	rootCtx = context.Background()
	graphAll = false
	t.Setenv("BEADS_MAX_ROWS", "")

	cmd := &cobra.Command{Use: "graph", RunE: graphCmd.RunE}
	addMaxRowsFlag(cmd)
	if err := cmd.Flags().Set("max-rows", fmt.Sprint(maxRows)); err != nil {
		t.Fatal(err)
	}

	var runErr error
	_ = captureStdout(t, func() error {
		runErr = cmd.RunE(cmd, []string{"gr-0"})
		return nil
	})
	if code, ok := exitCodeFromError(runErr); !ok || code != 2 {
		t.Fatalf("graph --max-rows %d over a %d-node component: err=%v code=%v, want exit 2", maxRows, componentSize, runErr, code)
	}

	// Walking maxRows+1 nodes costs at most two BFS calls per node; allow
	// generous slack, but far below the full component's 3*componentSize.
	if limit := 4 * (maxRows + 1); fake.calls > limit {
		t.Fatalf("graph --max-rows %d made %d traversal store calls over a %d-node component; want <= %d (traversal must abort once the cap is exceeded)", maxRows, fake.calls, componentSize, limit)
	}
}
