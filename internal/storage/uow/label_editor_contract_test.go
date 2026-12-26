package uow

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage"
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
		Exec: func(ctx context.Context, stmt string) error {
			return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
				_, err := uw.RawSQLUseCase().Exec(ctx, stmt)
				return "label editor contract: out-of-band ddl", err
			})
		},
		SetJournalEnabled: journalSwitch(t, provider),
	}
}

// journalSwitch is the provider's journal configurer, which every in-tree
// provider implements (journal_contract_test.go takes the same one).
func journalSwitch(t *testing.T, provider UnitOfWorkProvider) func(bool) {
	t.Helper()
	configurer, ok := provider.(storage.EventsJournalConfigurer)
	if !ok {
		t.Fatalf("provider %T does not implement storage.EventsJournalConfigurer", provider)
	}
	return configurer.SetEventsJournalEnabled
}
