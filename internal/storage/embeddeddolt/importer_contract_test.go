//go:build cgo

// Contributed by gascity from bd-enterprise (internal/storage/embeddeddolt/importer_contract_test.go@b5794e35)
// to OSS beads under the MIT license.
package embeddeddolt_test

import (
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/uow"
)

var _ uow.ImporterSource = (*embeddeddolt.EmbeddedDoltStore)(nil)

// TestImporterContract runs the Importer contract against the embedded store —
// the engine the served test tier's in-process `bd serve` runs on. The body is
// the shared issueops.ImportBatchInTx; this leg votes on the embedded
// transaction, its staged history commit, and the DryRun rollback sentinel.
//
// One environment for the whole suite; ids are prefix-namespaced and the
// subtests run sequentially.
func TestImporterContract(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "imp")
	ctx := t.Context()
	importer, err := te.store.Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	kit := newEmbeddedRoleFixtureKit(te, "imp")
	fixture := conformance.ImporterFixture{
		IssuePrefix:  kit.IssuePrefix,
		Importer:     importer,
		QueryScalar:  kit.QueryScalar,
		CountHistory: kit.CountHistory,
	}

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
