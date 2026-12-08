//go:build cgo

package embeddeddolt_test

import (
	"testing"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestStatusDefaultAppliesToSingleCreateOnly pins that the embedded route
// matches the unit-of-work route: a single Lifecycle.Create with no status
// takes status.default, and an apply-batch create item with no status stays
// open, because the unit-of-work batch applier never reads status.default.
func TestStatusDefaultAppliesToSingleCreateOnly(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "sdef")
	ctx := t.Context()

	if err := te.store.SetConfig(ctx, "status.default", string(types.StatusBlocked)); err != nil {
		t.Fatalf("SetConfig(status.default): %v", err)
	}

	lifecycle, err := te.store.IssueLifecycle()
	if err != nil {
		t.Fatalf("IssueLifecycle(): %v", err)
	}
	single, err := lifecycle.Create(ctx, publicops.CreateRequest{
		Actor: "tester",
		Issue: &types.Issue{Title: "single", Priority: 2, IssueType: types.TypeTask},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if single.Issue.Status != types.StatusBlocked {
		t.Errorf("single create status = %q, want %q", single.Issue.Status, types.StatusBlocked)
	}

	applier, err := te.store.BatchApplier()
	if err != nil {
		t.Fatalf("BatchApplier(): %v", err)
	}
	result, err := applier.ApplyBatch(ctx, publicops.ApplyBatchRequest{
		Actor: "tester",
		Items: []publicops.ApplyItem{{
			Kind:   publicops.ItemCreate,
			Create: &publicops.CreateItem{Key: "b", Issue: &types.Issue{Title: "batch", Priority: 2, IssueType: types.TypeTask}},
		}},
	})
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	got, err := te.store.GetIssue(ctx, result.Keys["b"])
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", result.Keys["b"], err)
	}
	if got.Status != types.StatusOpen {
		t.Errorf("apply-batch create status = %q, want %q", got.Status, types.StatusOpen)
	}
}
