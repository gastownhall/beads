package uow

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// TestLabelEditorContract runs the LabelEditor contract against the
// unit-of-work provider, which reaches the same
// internal/storage/issueops/label_editor.go functions through the domain label
// repository. The third wrapper over ONE body, not a third vote: what it can
// catch is a dropped request field, a commit message composed for a call that
// wrote nothing, or a refusal that stops matching errors.Is.
//
// One provider for the whole suite and NO t.Parallel: dolt_log is
// database-global here.
func TestLabelEditorContract(t *testing.T) {
	ctx := context.Background()
	fixture := newUOWLabelEditorFixture(t, ctx, "lbled")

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

func newUOWLabelEditorFixture(t *testing.T, ctx context.Context, prefix string) conformance.LabelEditorFixture {
	t.Helper()
	provider := newUOWRoleFixtureProvider(t, ctx, prefix)
	// Through the capability accessor, not NewLabelEditor: a provider that
	// stopped offering the role is the regression a constructor call would hide.
	source, ok := provider.(LabelEditorSource)
	if !ok {
		t.Fatalf("provider %T does not offer the LabelEditor accessor", provider)
	}
	editor, err := source.LabelEditor()
	if err != nil {
		t.Fatalf("LabelEditor(): %v", err)
	}
	kit := newUOWRoleFixtureKit(provider, prefix)
	return conformance.LabelEditorFixture{
		IssuePrefix:   kit.IssuePrefix,
		LabelEditor:   editor,
		CreateIssue:   kit.CreateIssue,
		CreateWisp:    kit.CreateWisp,
		AddDependency: kit.AddDependency,
		QueryScalar:   kit.QueryScalar,
		CountHistory:  kit.CountHistory,
		CommitPending: uowCommitPending(provider),
	}
}
