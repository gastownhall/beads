//go:build cgo

package httpclient

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// The LabelEditor contract, run through the http client's accessor against a
// real bd serve: POST /v0/beads/labels:rename and POST
// /v0/beads/labels:propagate. Each call is ONE request and one server
// transaction, so the contract's row, event and history assertions read the
// server's own tables: one label_renamed per carrier, label_added only for a
// child that gained the label, one history entry per call.
//
// Seeding goes through the REFERENCE store, never the wire, per the harness's
// binding rule; the post-state is read raw.
func newServedLabelEditorFixture(t *testing.T, prefix string) conformance.LabelEditorFixture {
	t.Helper()
	env := newServedEnv(t, prefix)
	editor, err := env.subject.LabelEditor()
	if err != nil {
		t.Fatalf("LabelEditor(): %v", err)
	}
	return conformance.LabelEditorFixture{
		IssuePrefix:   env.prefix,
		LabelEditor:   editor,
		CreateIssue:   env.createIssue,
		CreateWisp:    env.createWisp,
		AddDependency: env.addDependency,
		QueryScalar:   env.queryScalar,
		CountHistory:  env.countHistory,
		CommitPending: env.commitPending,
		// The fault-injection cases install a trigger on the SERVER's
		// database through this hook, so a failure inside the served
		// transaction rolls back the whole request.
		Exec: func(ctx context.Context, stmt string) error { return env.execRaw(ctx, stmt) },
		// Journaling is the server's (the reference store's) switch.
		SetJournalEnabled: func(enabled bool) { env.reference.SetEventsJournalEnabled(enabled) },
	}
}

func TestServedLabelEditorRenameMovesTheLabelEverywhereAndCountsMerges(t *testing.T) {
	conformance.RunLabelEditorRenameMovesTheLabelEverywhereAndCountsMerges(t, t.Context(), newServedLabelEditorFixture(t, "hle00"))
}

func TestServedLabelEditorRenameWritesOneLabelRenamedEventPerCarrier(t *testing.T) {
	conformance.RunLabelEditorRenameWritesOneLabelRenamedEventPerCarrier(t, t.Context(), newServedLabelEditorFixture(t, "hle01"))
}

func TestServedLabelEditorRenameWithNoCarriersIsANoOp(t *testing.T) {
	conformance.RunLabelEditorRenameWithNoCarriersIsANoOp(t, t.Context(), newServedLabelEditorFixture(t, "hle02"))
}

func TestServedLabelEditorRenameRecordsOneHistoryEntry(t *testing.T) {
	conformance.RunLabelEditorRenameRecordsOneHistoryEntry(t, t.Context(), newServedLabelEditorFixture(t, "hle03"))
}

func TestServedLabelEditorRenameRefusesAnUnusableRequest(t *testing.T) {
	conformance.RunLabelEditorRenameRefusesAnUnusableRequest(t, t.Context(), newServedLabelEditorFixture(t, "hle04"))
}

func TestServedLabelEditorPropagateLabelsEveryChildAndNothingElse(t *testing.T) {
	conformance.RunLabelEditorPropagateLabelsEveryChildAndNothingElse(t, t.Context(), newServedLabelEditorFixture(t, "hle05"))
}

func TestServedLabelEditorPropagateWritesNothingForALabeledChild(t *testing.T) {
	conformance.RunLabelEditorPropagateWritesNothingForALabeledChild(t, t.Context(), newServedLabelEditorFixture(t, "hle06"))
}

func TestServedLabelEditorPropagateRecordsOneHistoryEntry(t *testing.T) {
	conformance.RunLabelEditorPropagateRecordsOneHistoryEntry(t, t.Context(), newServedLabelEditorFixture(t, "hle07"))
}

func TestServedLabelEditorPropagateRefusesAMissingParent(t *testing.T) {
	conformance.RunLabelEditorPropagateRefusesAMissingParent(t, t.Context(), newServedLabelEditorFixture(t, "hle08"))
}

func TestServedLabelEditorPropagateRefusesAnUnusableRequest(t *testing.T) {
	conformance.RunLabelEditorPropagateRefusesAnUnusableRequest(t, t.Context(), newServedLabelEditorFixture(t, "hle09"))
}

func TestServedLabelEditorPropagateJournalsOnlyTheLabeledChild(t *testing.T) {
	conformance.RunLabelEditorPropagateJournalsOnlyTheLabeledChild(t, t.Context(), newServedLabelEditorFixture(t, "hle10"))
}

func TestServedLabelEditorPropagateFromAWispParent(t *testing.T) {
	conformance.RunLabelEditorPropagateFromAWispParent(t, t.Context(), newServedLabelEditorFixture(t, "hle11"))
}

func TestServedLabelEditorLabelIdentityIsCaseSensitive(t *testing.T) {
	conformance.RunLabelEditorLabelIdentityIsCaseSensitive(t, t.Context(), newServedLabelEditorFixture(t, "hle12"))
}

func TestServedLabelEditorRenameFaultLeavesNothing(t *testing.T) {
	conformance.RunLabelEditorRenameFaultLeavesNothing(t, t.Context(), newServedLabelEditorFixture(t, "hle13"))
}

func TestServedLabelEditorPropagateFaultLeavesNothing(t *testing.T) {
	conformance.RunLabelEditorPropagateFaultLeavesNothing(t, t.Context(), newServedLabelEditorFixture(t, "hle14"))
}
