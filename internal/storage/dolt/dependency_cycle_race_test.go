package dolt

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestOverlappingEdgeWritesKeepTheGraphAcyclic pins the dependency graph lock
// on the direct path. Every write of a case passes its checks, or is waiting
// to begin, before the first one commits.
func TestOverlappingEdgeWritesKeepTheGraphAcyclic(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()
	gate := raceGatedStore(t, store)
	ctx, cancel := testContext(t)
	defer cancel()

	editor, err := store.DependencyEditor()
	if err != nil {
		t.Fatalf("DependencyEditor: %v", err)
	}
	lifecycle, err := store.IssueLifecycle()
	if err != nil {
		t.Fatalf("IssueLifecycle: %v", err)
	}
	applier, err := store.BatchApplier()
	if err != nil {
		t.Fatalf("BatchApplier: %v", err)
	}
	seeded := 0
	createIssue := func(id string) error {
		return store.CreateIssue(ctx, &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}, "tester")
	}
	add := func(from, to string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := editor.AddDependencies(ctx, publicops.AddDependenciesRequest{
				Actor: "tester",
				Edges: []publicops.DependencyEdge{{IssueID: from, DependsOnID: to, Type: publicops.DepBlocks}},
			})
			return err
		}
	}
	reparent := func(child, parent string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := lifecycle.Update(ctx, publicops.UpdateRequest{
				Actor: "tester", IssueID: child,
				Patch: publicops.IssuePatch{ParentID: publicops.Field[string]{Set: true, Value: parent}},
			})
			return err
		}
	}
	apply := func(from, to string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := applier.ApplyBatch(ctx, publicops.ApplyBatchRequest{
				Actor: "tester",
				Items: []publicops.ApplyItem{{Kind: publicops.ItemDepAdd, DepAdd: &publicops.DepAddItem{
					Source: publicops.Ref{ID: from}, Target: publicops.Ref{ID: to}, Type: publicops.DepBlocks,
				}}},
			})
			return err
		}
	}

	for _, tc := range []struct {
		name    string
		write   func(from, to string) func(context.Context) error
		stored  []string // edges already there, "ab" for a depends on b
		writes  []string // edges written by overlapping calls
		refused int
	}{
		{"opposite pair", add, nil, []string{"ab", "ba"}, 1},
		{"loop of three, no issue shared by two calls", add, []string{"bc", "de", "fa"}, []string{"ab", "cd", "ef"}, 1},
		{"unrelated issues", add, nil, []string{"ab", "cd"}, 0},
		{"opposite parents", reparent, nil, []string{"ab", "ba"}, 1},
		{"opposite pair in batches", apply, nil, []string{"ab", "ba"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := map[byte]string{}
			for _, letter := range []byte("abcdef") {
				seeded++
				ids[letter] = fmt.Sprintf("race-%d", seeded)
				if err := createIssue(ids[letter]); err != nil {
					t.Fatalf("create %s: %v", ids[letter], err)
				}
			}
			for _, edge := range tc.stored {
				if err := add(ids[edge[0]], ids[edge[1]])(ctx); err != nil {
					t.Fatalf("store edge %s: %v", edge, err)
				}
			}
			var ops []func(context.Context) error
			for _, edge := range tc.writes {
				ops = append(ops, tc.write(ids[edge[0]], ids[edge[1]]))
			}

			results, err := gate.Overlap(ctx, ops...)
			if err != nil {
				t.Fatal(err)
			}

			refused := 0
			for i, err := range results {
				if err == nil {
					continue
				}
				refused++
				if !errors.Is(err, publicops.ErrDependencyCycle) {
					t.Errorf("write %s: %v, want ErrDependencyCycle", tc.writes[i], err)
				}
			}
			if refused != tc.refused {
				t.Errorf("%d of %d overlapping writes refused, want %d", refused, len(ops), tc.refused)
			}
			var stored int
			if err := store.db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM dependencies WHERE issue_id IN (?, ?, ?, ?, ?, ?)",
				ids['a'], ids['b'], ids['c'], ids['d'], ids['e'], ids['f']).Scan(&stored); err != nil {
				t.Fatalf("count edges: %v", err)
			}
			if want := len(tc.stored) + len(tc.writes) - tc.refused; stored != want {
				t.Errorf("%d edges stored, want %d", stored, want)
			}
		})
	}
}
