// Contributed by gascity from bd-enterprise (internal/storage/dolt/importer_contract_test.go@b5794e35)
// to OSS beads under the MIT license.
package dolt

import (
	"context"
	"slices"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage/uow"
	publicops "github.com/steveyegge/beads/issueops"
)

var _ uow.ImporterSource = (*DoltStore)(nil)

// TestImporterContract runs the Importer contract against the server-backed
// store: the shared issueops.ImportBatchInTx under withRetryTx's
// whole-transaction replay and the post-transaction history commit.
//
// Subtests of one parent share one store and branch; setupTestStore marks the
// PARENT parallel and no subtest calls t.Parallel.
func TestImporterContract(t *testing.T) {
	fixture, ctx, cleanup := newDoltImporterFixture(t, "imp")
	defer cleanup()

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

func newDoltImporterFixture(t *testing.T, prefix string) (conformance.ImporterFixture, context.Context, func()) {
	t.Helper()
	store, storeCleanup := setupTestStore(t)
	ctx, cancel := testContext(t)
	stop := func() {
		cancel()
		storeCleanup()
	}
	importer, err := store.Importer()
	if err != nil {
		stop()
		t.Fatalf("Importer(): %v", err)
	}
	kit := newDoltRoleFixtureKit(store, prefix)
	return conformance.ImporterFixture{
		IssuePrefix:  kit.IssuePrefix,
		Importer:     importer,
		QueryScalar:  kit.QueryScalar,
		CountHistory: kit.CountHistory,
	}, ctx, stop
}

// TestImporterRefreshesTheConfigCachesItsMemoriesWrite pins the invariant
// invalidateConfigCaches states for every config-writing path, which the
// import accessor joins by writing its memory records as config: a long-lived
// handle (server, daemon) must not keep serving the pre-import custom types
// until restart. A memory naming types.custom reaches the next
// GetCustomTypes the moment the batch lands, exactly as SetConfig's does.
func TestImporterRefreshesTheConfigCachesItsMemoriesWrite(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()

	if _, err := store.GetCustomTypes(ctx); err != nil {
		t.Fatalf("warm GetCustomTypes: %v", err)
	}
	importer, err := store.Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	if _, err := importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:    "importer",
		Memories: []publicops.ImportMemory{{Key: "types.custom", Value: "impcfgtype"}},
		Source:   "cfg",
	}); err != nil {
		t.Fatalf("ImportBatch: %v", err)
	}
	got, err := store.GetCustomTypes(ctx)
	if err != nil {
		t.Fatalf("GetCustomTypes: %v", err)
	}
	if !slices.Contains(got, "impcfgtype") {
		t.Fatalf("GetCustomTypes = %v after an import wrote types.custom, want impcfgtype: the import left this store's config cache stale", got)
	}
}
