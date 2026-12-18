//go:build cgo

package embeddeddolt_test

import (
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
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
	}
}
