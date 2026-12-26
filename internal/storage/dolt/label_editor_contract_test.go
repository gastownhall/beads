package dolt

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// TestLabelEditorContract runs the LabelEditor contract against the
// server-backed store, which reaches internal/storage/issueops/label_editor.go
// through runIssueOperationTxWithMessage. All three legs run that one body, so
// this checks THIS leg's wrapper, not an independent vote on the body. See the
// contract file's header.
//
// One store for the whole suite; no subtest calls t.Parallel, because the
// history cases take before/after deltas.
func TestLabelEditorContract(t *testing.T) {
	fixture, ctx, cleanup := newDoltLabelEditorFixture(t, "lbled")
	defer cleanup()

	t.Run("RenameMovesTheLabelEverywhereAndCountsMerges", func(t *testing.T) {
		conformance.RunLabelEditorRenameMovesTheLabelEverywhereAndCountsMerges(t, ctx, fixture)
	})
	t.Run("RenameWritesOneLabelRenamedEventPerCarrier", func(t *testing.T) {
		conformance.RunLabelEditorRenameWritesOneLabelRenamedEventPerCarrier(t, ctx, fixture)
	})
	t.Run("RenameWithNoCarriersIsANoOp", func(t *testing.T) {
		conformance.RunLabelEditorRenameWithNoCarriersIsANoOp(t, ctx, fixture)
	})
	t.Run("RenameRecordsOneHistoryEntry", func(t *testing.T) {
		conformance.RunLabelEditorRenameRecordsOneHistoryEntry(t, ctx, fixture)
	})
	t.Run("RenameRefusesAnUnusableRequest", func(t *testing.T) {
		conformance.RunLabelEditorRenameRefusesAnUnusableRequest(t, ctx, fixture)
	})
	t.Run("PropagateLabelsEveryChildAndNothingElse", func(t *testing.T) {
		conformance.RunLabelEditorPropagateLabelsEveryChildAndNothingElse(t, ctx, fixture)
	})
	t.Run("PropagateWritesNothingForALabeledChild", func(t *testing.T) {
		conformance.RunLabelEditorPropagateWritesNothingForALabeledChild(t, ctx, fixture)
	})
	t.Run("PropagateRecordsOneHistoryEntry", func(t *testing.T) {
		conformance.RunLabelEditorPropagateRecordsOneHistoryEntry(t, ctx, fixture)
	})
	t.Run("PropagateRefusesAMissingParent", func(t *testing.T) {
		conformance.RunLabelEditorPropagateRefusesAMissingParent(t, ctx, fixture)
	})
	t.Run("PropagateRefusesAnUnusableRequest", func(t *testing.T) {
		conformance.RunLabelEditorPropagateRefusesAnUnusableRequest(t, ctx, fixture)
	})
	t.Run("PropagateJournalsOnlyTheLabeledChild", func(t *testing.T) {
		conformance.RunLabelEditorPropagateJournalsOnlyTheLabeledChild(t, ctx, fixture)
	})
	t.Run("PropagateFromAWispParent", func(t *testing.T) {
		conformance.RunLabelEditorPropagateFromAWispParent(t, ctx, fixture)
	})
	t.Run("LabelIdentityIsCaseSensitive", func(t *testing.T) {
		conformance.RunLabelEditorLabelIdentityIsCaseSensitive(t, ctx, fixture)
	})
	t.Run("RenameFaultLeavesNothing", func(t *testing.T) {
		conformance.RunLabelEditorRenameFaultLeavesNothing(t, ctx, fixture)
	})
	t.Run("PropagateFaultLeavesNothing", func(t *testing.T) {
		conformance.RunLabelEditorPropagateFaultLeavesNothing(t, ctx, fixture)
	})
}

// newDoltLabelEditorFixture composes the frozen role kit with this backend's
// accessor.
func newDoltLabelEditorFixture(t *testing.T, prefix string) (conformance.LabelEditorFixture, context.Context, func()) {
	t.Helper()
	store, storeCleanup := setupTestStore(t)
	ctx, cancel := testContext(t)
	stop := func() {
		cancel()
		storeCleanup()
	}
	editor, err := store.LabelEditor()
	if err != nil {
		stop()
		t.Fatalf("LabelEditor(): %v", err)
	}
	kit := newDoltRoleFixtureKit(store, prefix)
	return conformance.LabelEditorFixture{
		IssuePrefix:   kit.IssuePrefix,
		LabelEditor:   editor,
		CreateIssue:   kit.CreateIssue,
		CreateWisp:    kit.CreateWisp,
		AddDependency: kit.AddDependency,
		QueryScalar:   kit.QueryScalar,
		CountHistory:  kit.CountHistory,
		CommitPending: doltCommitPending(store),
		Exec: func(ctx context.Context, stmt string) error {
			_, err := store.db.ExecContext(ctx, stmt)
			return err
		},
		SetJournalEnabled: store.SetEventsJournalEnabled,
	}, ctx, stop
}
