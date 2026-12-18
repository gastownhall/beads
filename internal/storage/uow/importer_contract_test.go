// Contributed by gascity from bd-enterprise (internal/storage/uow/importer_contract_test.go@b5794e35)
// to OSS beads under the MIT license.
package uow

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// TestImporterContract runs the Importer contract against the unit-of-work
// provider. The body is shared with every store leg
// (storageissueops.ImportBatchInTx); what this leg adds is its own
// transaction discipline — RunTxResult's whole-attempt replay, and DryRun
// spelled as the empty commit message that closes the unit of work without
// committing.
//
// One provider for the whole suite (each newUOWRoleFixtureProvider boots a
// real Dolt sql-server) and NO t.Parallel, for the reason the sibling role
// suites give: this backend has no per-test copy-on-write branch.
func TestImporterContract(t *testing.T) {
	ctx := context.Background()
	fixture := newUOWImporterFixture(t, ctx, "imp")

	t.Run("RejectsAStaleRowAndNamesIt", func(t *testing.T) {
		conformance.RunImporterRejectsAStaleRowAndNamesIt(t, ctx, fixture)
	})
	t.Run("ReportsTheAbsentTargetItDroppedOnce", func(t *testing.T) {
		conformance.RunImporterReportsTheAbsentTargetItDroppedOnce(t, ctx, fixture)
	})
	t.Run("WiresTheCrossPlaneEdgeBetweenItsRows", func(t *testing.T) {
		conformance.RunImporterWiresTheCrossPlaneEdgeBetweenItsRows(t, ctx, fixture)
	})
	t.Run("ReportsTheCycleEdgeItDropped", func(t *testing.T) {
		conformance.RunImporterReportsTheCycleEdgeItDropped(t, ctx, fixture)
	})
	t.Run("ConflictSkipKeepsTheStoredRowAndMergesItsAux", func(t *testing.T) {
		conformance.RunImporterConflictSkipKeepsTheStoredRowAndMergesItsAux(t, ctx, fixture)
	})
	t.Run("DryRunWritesNothingAndReportsWhatWouldLand", func(t *testing.T) {
		conformance.RunImporterDryRunWritesNothingAndReportsWhatWouldLand(t, ctx, fixture)
	})
	t.Run("AttributesARefusedRowByIndex", func(t *testing.T) {
		conformance.RunImporterAttributesARefusedRowByIndex(t, ctx, fixture)
	})
	t.Run("AttributesACrossPlaneCollisionByIndex", func(t *testing.T) {
		conformance.RunImporterAttributesACrossPlaneCollisionByIndex(t, ctx, fixture)
	})
	t.Run("AttributesACommentIDClashByIndex", func(t *testing.T) {
		conformance.RunImporterAttributesACommentIDClashByIndex(t, ctx, fixture)
	})
	t.Run("HandsBackOnlyTheRowsThatLanded", func(t *testing.T) {
		conformance.RunImporterHandsBackOnlyTheRowsThatLanded(t, ctx, fixture)
	})
	t.Run("AllowStaleRewritesAnOlderRow", func(t *testing.T) {
		conformance.RunImporterAllowStaleRewritesAnOlderRow(t, ctx, fixture)
	})
	t.Run("DryRunRollsBackEveryTable", func(t *testing.T) {
		conformance.RunImporterDryRunRollsBackEveryTable(t, ctx, fixture)
	})
}

func newUOWImporterFixture(t *testing.T, ctx context.Context, prefix string) conformance.ImporterFixture {
	t.Helper()
	provider := newUOWRoleFixtureProvider(t, ctx, prefix)
	// Through the capability accessor, not NewImporter: a provider that stopped
	// offering the role is the regression, and a constructor call would hide it.
	source, ok := provider.(ImporterSource)
	if !ok {
		t.Fatalf("provider %T does not offer the Importer accessor", provider)
	}
	importer, err := source.Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	kit := newUOWRoleFixtureKit(provider, prefix)
	return conformance.ImporterFixture{
		IssuePrefix:  kit.IssuePrefix,
		Importer:     importer,
		QueryScalar:  kit.QueryScalar,
		CountHistory: kit.CountHistory,
	}
}
