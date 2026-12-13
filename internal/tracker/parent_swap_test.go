package tracker

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

func TestParentSwapOps(t *testing.T) {
	dep := func(to string, typ types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: "c", DependsOnID: to, Type: typ}
	}
	tests := []struct {
		name     string
		recs     []*types.Dependency
		remove   []string
		add      string
		wantDrop []string
		wantAdd  bool
	}{
		{name: "keep", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: nil, add: "e1"},
		{name: "keep when add is also in remove", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, add: "e1"},
		{name: "replace", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, add: "e2", wantDrop: []string{"e1"}, wantAdd: true},
		{name: "remove", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, wantDrop: []string{"e1"}},
		{name: "add already present", recs: []*types.Dependency{dep("e2", types.DepParentChild)}, add: "e2"},
		{name: "remove edge gone", recs: []*types.Dependency{dep("p", types.DepParentChild)}, remove: []string{"e1"}, add: "e2", wantAdd: true},
		{name: "remove edge not parent-child", recs: []*types.Dependency{dep("e1", types.DepBlocks)}, remove: []string{"e1"}},
		{name: "add over a blocks edge still writes so the store refuses", recs: []*types.Dependency{dep("e1", types.DepParentChild), dep("e2", types.DepBlocks)}, remove: []string{"e1"}, add: "e2", wantDrop: []string{"e1"}, wantAdd: true},
		{name: "duplicate removes drop once", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1", " e1 "}, wantDrop: []string{"e1"}},
		{name: "nothing", recs: nil, remove: nil, add: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drop, addEdge := parentSwapOps(tt.recs, tt.remove, tt.add)
			if !reflect.DeepEqual(drop, tt.wantDrop) || addEdge != tt.wantAdd {
				t.Fatalf("parentSwapOps = (%v, %v), want (%v, %v)", drop, addEdge, tt.wantDrop, tt.wantAdd)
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
