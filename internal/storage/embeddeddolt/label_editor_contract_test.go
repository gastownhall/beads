//go:build cgo

package embeddeddolt_test

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// TestLabelEditorContract runs the LabelEditor contract against the embedded
// store, which hands back the SAME body the server-backed store does
// (internal/storage/issueops/label_editor.go) and differs only in how it
// reaches a transaction and in that its version commit lands after it.
func TestLabelEditorContract(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "lbled")
	ctx := t.Context()
	fixture := newEmbeddedLabelEditorFixture(t, te, "lbled")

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

func newEmbeddedLabelEditorFixture(t *testing.T, te *testEnv, prefix string) conformance.LabelEditorFixture {
	t.Helper()
	editor, err := te.store.LabelEditor()
	if err != nil {
		t.Fatalf("LabelEditor(): %v", err)
	}
	kit := newEmbeddedRoleFixtureKit(te, prefix)
	return conformance.LabelEditorFixture{
		IssuePrefix:   kit.IssuePrefix,
		LabelEditor:   editor,
		CreateIssue:   kit.CreateIssue,
		CreateWisp:    kit.CreateWisp,
		AddDependency: kit.AddDependency,
		QueryScalar:   kit.QueryScalar,
		CountHistory:  kit.CountHistory,
		CommitPending: embeddedCommitPending(te),
		// A second connection on the same database, out of band: the store
		// publishes no raw-statement seam, and a trigger is schema, so it is
		// visible to the store's next transaction.
		Exec: func(ctx context.Context, stmt string) error {
			db, cleanup, err := embeddeddolt.OpenSQL(ctx, te.dataDir, te.database, "main")
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()
			_, err = db.ExecContext(ctx, stmt)
			return err
		},
		SetJournalEnabled: te.store.SetEventsJournalEnabled,
	}
}
