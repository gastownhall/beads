package tracker

import (
	"context"
	"errors"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

func TestParentSwapOps(t *testing.T) {
	t.Parallel()
	dep := func(target string, depType types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: "child", DependsOnID: target, Type: depType}
	}
	tests := []struct {
		name     string
		recs     []*types.Dependency
		remove   []string
		add      string
		wantDrop []string
		wantAdd  bool
	}{
		{
			name:     "clean replace drops old and adds new",
			recs:     []*types.Dependency{dep("e1", types.DepParentChild)},
			remove:   []string{"e1"},
			add:      "e2",
			wantDrop: []string{"e1"},
			wantAdd:  true,
		},
		{
			name:     "already-present add edge is kept",
			recs:     []*types.Dependency{dep("e2", types.DepParentChild)},
			remove:   nil,
			add:      "e2",
			wantDrop: nil,
			wantAdd:  false,
		},
		{
			name:     "removal-only plan drops without adding",
			recs:     []*types.Dependency{dep("e1", types.DepParentChild)},
			remove:   []string{"e1"},
			add:      "",
			wantDrop: []string{"e1"},
			wantAdd:  false,
		},
		{
			name:     "remove id whose edge is gone is left alone",
			recs:     []*types.Dependency{dep("e2", types.DepParentChild)},
			remove:   []string{"e1"},
			add:      "",
			wantDrop: nil,
			wantAdd:  false,
		},
		{
			name:     "remove id whose edge is not parent-child is left alone",
			recs:     []*types.Dependency{dep("e1", types.DepBlocks)},
			remove:   []string{"e1"},
			add:      "",
			wantDrop: nil,
			wantAdd:  false,
		},
		{
			name:     "non-parent-child edge to add does not suppress the add",
			recs:     []*types.Dependency{dep("e2", types.DepBlocks)},
			remove:   []string{"e1"},
			add:      "e2",
			wantDrop: nil,
			wantAdd:  true,
		},
		{
			name:     "empty records with add writes the add",
			recs:     nil,
			remove:   nil,
			add:      "e2",
			wantDrop: nil,
			wantAdd:  true,
		},
		{
			name:     "keep plan writes nothing",
			recs:     []*types.Dependency{dep("e2", types.DepParentChild)},
			remove:   nil,
			add:      "e2",
			wantDrop: nil,
			wantAdd:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			drop, addEdge := parentSwapOps(tc.recs, tc.remove, tc.add)
			if len(drop) != len(tc.wantDrop) {
				t.Fatalf("drop = %v, want %v", drop, tc.wantDrop)
			}
			for i := range drop {
				if drop[i] != tc.wantDrop[i] {
					t.Fatalf("drop = %v, want %v", drop, tc.wantDrop)
				}
			}
			if addEdge != tc.wantAdd {
				t.Fatalf("addEdge = %v, want %v", addEdge, tc.wantAdd)
			}
		})
	}
}

// swapTxFake records the writes a SwapParents transaction issues.
type swapTxFake struct {
	storage.Transaction
	recs    []*types.Dependency
	removed []string
	added   []*types.Dependency
	addErr  error
}

func (tx *swapTxFake) GetDependencyRecords(context.Context, string) ([]*types.Dependency, error) {
	return tx.recs, nil
}

func (tx *swapTxFake) RemoveDependency(_ context.Context, _, target, _ string) error {
	tx.removed = append(tx.removed, target)
	return nil
}

func (tx *swapTxFake) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	if tx.addErr != nil {
		return tx.addErr
	}
	tx.added = append(tx.added, dep)
	return nil
}

// swapStorageFake adapts the transaction fake to storage.Storage.
type swapStorageFake struct {
	storage.Storage
	tx *swapTxFake
}

func (s *swapStorageFake) RunInTransaction(_ context.Context, _ string, fn func(storage.Transaction) error) error {
	return fn(s.tx)
}

// TestDirectStoreSwapParents pins the direct leg's transaction shape: the
// writes are planned from records re-read inside the transaction, and a
// failing add surfaces as an error after the removals were issued inside the
// same (caller-rolled-back) transaction.
func TestDirectStoreSwapParents(t *testing.T) {
	ctx := context.Background()
	dep := func(target string, depType types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: "child", DependsOnID: target, Type: depType}
	}

	t.Run("clean replace", func(t *testing.T) {
		tx := &swapTxFake{recs: []*types.Dependency{dep("e1", types.DepParentChild)}}
		store := NewStore(&swapStorageFake{tx: tx}).(*directStore)
		if err := store.SwapParents(ctx, "child", []string{"e1"}, "e2", "actor"); err != nil {
			t.Fatalf("SwapParents: %v", err)
		}
		if len(tx.removed) != 1 || tx.removed[0] != "e1" {
			t.Fatalf("removed = %v, want [e1]", tx.removed)
		}
		if len(tx.added) != 1 || tx.added[0].DependsOnID != "e2" || tx.added[0].Type != types.DepParentChild || tx.added[0].IssueID != "child" {
			t.Fatalf("added = %+v, want one parent-child child->e2", tx.added)
		}
	})
	t.Run("already-present add edge writes nothing", func(t *testing.T) {
		tx := &swapTxFake{recs: []*types.Dependency{dep("e2", types.DepParentChild)}}
		store := NewStore(&swapStorageFake{tx: tx}).(*directStore)
		if err := store.SwapParents(ctx, "child", nil, "e2", "actor"); err != nil {
			t.Fatalf("SwapParents: %v", err)
		}
		if len(tx.removed) != 0 || len(tx.added) != 0 {
			t.Fatalf("writes issued: removed=%v added=%+v, want none", tx.removed, tx.added)
		}
	})
	t.Run("failing add returns the error", func(t *testing.T) {
		want := errors.New("type conflict")
		tx := &swapTxFake{recs: []*types.Dependency{dep("e1", types.DepParentChild)}, addErr: want}
		store := NewStore(&swapStorageFake{tx: tx}).(*directStore)
		if err := store.SwapParents(ctx, "child", []string{"e1"}, "e2", "actor"); !errors.Is(err, want) {
			t.Fatalf("SwapParents error = %v, want %v", err, want)
		}
	})
	t.Run("empty child id is refused", func(t *testing.T) {
		tx := &swapTxFake{}
		store := NewStore(&swapStorageFake{tx: tx}).(*directStore)
		if err := store.SwapParents(ctx, "  ", nil, "e2", "actor"); err == nil {
			t.Fatal("SwapParents accepted an empty child id")
		}
	})
}
