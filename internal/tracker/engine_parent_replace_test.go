package tracker

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// plainDepStore is a minimal in-memory Store without ParentReplacer, so a test
// can see exactly which write the engine chose.
type plainDepStore struct {
	Store
	issues []*types.Issue
	added  []types.Dependency
}

func (s *plainDepStore) SearchIssues(_ context.Context, _ string, _ types.IssueFilter) ([]*types.Issue, error) {
	return s.issues, nil
}

func (s *plainDepStore) GetDependenciesWithMetadata(_ context.Context, _ string) ([]*types.IssueWithDependencyMetadata, error) {
	return nil, nil
}

func (s *plainDepStore) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	s.added = append(s.added, *dep)
	return nil
}

type replacingDepStore struct {
	plainDepStore
	replaced [][2]string
}

func (s *replacingDepStore) ReplaceParent(_ context.Context, childID, parentID, _ string) error {
	s.replaced = append(s.replaced, [2]string{childID, parentID})
	return nil
}

func depStoreIssues() []*types.Issue {
	ref := func(s string) *string { return &s }
	return []*types.Issue{
		{ID: "bd-child", ExternalRef: ref("https://test.test/EXT-1")},
		{ID: "bd-parent", ExternalRef: ref("https://test.test/EXT-2")},
	}
}

func parentDep(replace bool, depType types.DependencyType) DependencyInfo {
	return DependencyInfo{
		FromExternalID:  "EXT-1",
		ToExternalID:    "EXT-2",
		Type:            string(depType),
		Source:          DependencySourceParent,
		ReplaceExisting: replace,
	}
}

func TestCreateDependenciesReplaceExistingUsesParentReplacer(t *testing.T) {
	store := &replacingDepStore{plainDepStore: plainDepStore{issues: depStoreIssues()}}
	engine := NewEngine(newMockTracker("test"), store, "test-actor")

	if n := engine.createDependencies(context.Background(), []DependencyInfo{parentDep(true, types.DepParentChild)}); n != 0 {
		t.Fatalf("createDependencies errCount = %d, warnings = %v", n, engine.warnings)
	}
	if want := [][2]string{{"bd-child", "bd-parent"}}; !reflect.DeepEqual(store.replaced, want) {
		t.Fatalf("ReplaceParent calls = %v, want %v", store.replaced, want)
	}
	if len(store.added) != 0 {
		t.Fatalf("AddDependency must not run beside ReplaceParent, got %v", store.added)
	}
}

func TestCreateDependenciesWithoutReplaceExistingKeepsAddBehavior(t *testing.T) {
	// A tracker that does not opt in keeps today's additive behavior even when
	// the store could replace.
	store := &replacingDepStore{plainDepStore: plainDepStore{issues: depStoreIssues()}}
	engine := NewEngine(newMockTracker("test"), store, "test-actor")

	engine.createDependencies(context.Background(), []DependencyInfo{parentDep(false, types.DepParentChild)})
	if len(store.replaced) != 0 || len(store.added) != 1 {
		t.Fatalf("replaced=%v added=%v, want one plain AddDependency", store.replaced, store.added)
	}
}

func TestCreateDependenciesReplaceExistingIgnoredForOtherTypesAndPlainStores(t *testing.T) {
	// ReplaceExisting only means something for parent-child edges.
	related := &replacingDepStore{plainDepStore: plainDepStore{issues: depStoreIssues()}}
	NewEngine(newMockTracker("test"), related, "test-actor").
		createDependencies(context.Background(), []DependencyInfo{parentDep(true, types.DepRelated)})
	if len(related.replaced) != 0 || len(related.added) != 1 {
		t.Fatalf("related edge: replaced=%v added=%v, want one AddDependency", related.replaced, related.added)
	}

	// A store without ParentReplacer falls back to adding the edge.
	plain := &plainDepStore{issues: depStoreIssues()}
	NewEngine(newMockTracker("test"), plain, "test-actor").
		createDependencies(context.Background(), []DependencyInfo{parentDep(true, types.DepParentChild)})
	if len(plain.added) != 1 {
		t.Fatalf("plain store: added=%v, want one AddDependency fallback", plain.added)
	}
}

// fakeParentStorage records the write order directStore.ReplaceParent makes.
type fakeParentStorage struct {
	storage.Storage
	tx *fakeParentTransaction
}

func (s *fakeParentStorage) RunInTransaction(_ context.Context, _ string, fn func(storage.Transaction) error) error {
	return fn(s.tx)
}

type fakeParentTransaction struct {
	storage.Transaction
	parents []string
	addErr  error
	ops     []string
}

func (s *fakeParentTransaction) GetDependencyRecords(_ context.Context, childID string) ([]*types.Dependency, error) {
	var out []*types.Dependency
	for _, p := range s.parents {
		out = append(out, &types.Dependency{IssueID: childID, DependsOnID: p, Type: types.DepParentChild})
	}
	// A non-parent edge must be left alone.
	out = append(out, &types.Dependency{IssueID: childID, DependsOnID: "bd-blocker", Type: types.DepBlocks})
	return out, nil
}

func (s *fakeParentTransaction) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	s.ops = append(s.ops, "add "+dep.DependsOnID)
	return s.addErr
}

func (s *fakeParentTransaction) RemoveDependency(_ context.Context, _, dependsOnID, _ string) error {
	s.ops = append(s.ops, "remove "+dependsOnID)
	return nil
}

func TestDirectStoreReplaceParent(t *testing.T) {
	ctx := context.Background()

	t.Run("adds the new parent then removes the old ones", func(t *testing.T) {
		fake := &fakeParentTransaction{parents: []string{"bd-old1", "bd-old2"}}
		if err := (&directStore{Storage: &fakeParentStorage{tx: fake}}).ReplaceParent(ctx, "bd-child", "bd-new", "actor"); err != nil {
			t.Fatalf("ReplaceParent: %v", err)
		}
		if want := []string{"add bd-new", "remove bd-old1", "remove bd-old2"}; !reflect.DeepEqual(fake.ops, want) {
			t.Fatalf("ops = %v, want %v", fake.ops, want)
		}
	})

	t.Run("no-op when already the only parent", func(t *testing.T) {
		fake := &fakeParentTransaction{parents: []string{"bd-new"}}
		if err := (&directStore{Storage: &fakeParentStorage{tx: fake}}).ReplaceParent(ctx, "bd-child", "bd-new", "actor"); err != nil {
			t.Fatalf("ReplaceParent: %v", err)
		}
		if len(fake.ops) != 0 {
			t.Fatalf("ops = %v, want none", fake.ops)
		}
	})

	t.Run("collapses a child that already has two parents", func(t *testing.T) {
		fake := &fakeParentTransaction{parents: []string{"bd-new", "bd-old"}}
		if err := (&directStore{Storage: &fakeParentStorage{tx: fake}}).ReplaceParent(ctx, "bd-child", "bd-new", "actor"); err != nil {
			t.Fatalf("ReplaceParent: %v", err)
		}
		if want := []string{"remove bd-old"}; !reflect.DeepEqual(fake.ops, want) {
			t.Fatalf("ops = %v, want %v", fake.ops, want)
		}
	})

	t.Run("a failed add keeps the old parent", func(t *testing.T) {
		fake := &fakeParentTransaction{parents: []string{"bd-old"}, addErr: errors.New("cycle")}
		if err := (&directStore{Storage: &fakeParentStorage{tx: fake}}).ReplaceParent(ctx, "bd-child", "bd-new", "actor"); err == nil {
			t.Fatal("ReplaceParent must return the add error")
		}
		if want := []string{"add bd-new"}; !reflect.DeepEqual(fake.ops, want) {
			t.Fatalf("ops = %v, want only the failed add (old parent kept)", fake.ops)
		}
	})
}
