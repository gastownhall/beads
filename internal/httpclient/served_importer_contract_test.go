//go:build cgo

// Contributed by gascity from bd-enterprise (internal/httpclient/ent_served_importer_contract_test.go@b5794e35)
// to OSS beads under the MIT license.
package httpclient

import (
	"errors"
	"testing"
	"time"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The Importer contract on the HTTP served leg (E9-S6a, bts-xpw.3.9.7): every
// case drives (*Store).Importer — the client role over POST
// /v0/beads/issues:import — against the in-process `bd serve` over a real
// reference store, and reads the result back off that store with SQL. Six run
// whole; two park on a ledger row, each with a running pin beside it.

// The client store is reached the way every store leg is: by assertion on
// uow.ImporterSource, never through storage.DoltStorage.
var _ uow.ImporterSource = (*Store)(nil)

// importerParkBead owns this family's parks.
const importerParkBead = "bts-xpw.3.9.7"

func newServedImporterFixture(t *testing.T, prefix string) conformance.ImporterFixture {
	t.Helper()
	env := newServedEnv(t, prefix)
	importer, err := env.subject.Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	return conformance.ImporterFixture{
		IssuePrefix:  env.prefix,
		Importer:     importer,
		QueryScalar:  env.queryScalar,
		CountHistory: env.countHistory,
	}
}

func TestServedImporterRejectsAStaleRowAndNamesIt(t *testing.T) {
	conformance.RunImporterRejectsAStaleRowAndNamesIt(t, t.Context(), newServedImporterFixture(t, "himp0"))
}

func TestServedImporterReportsTheAbsentTargetItDroppedOnce(t *testing.T) {
	conformance.RunImporterReportsTheAbsentTargetItDroppedOnce(t, t.Context(), newServedImporterFixture(t, "himp1"))
}

func TestServedImporterWiresTheCrossPlaneEdgeBetweenItsRows(t *testing.T) {
	conformance.RunImporterWiresTheCrossPlaneEdgeBetweenItsRows(t, t.Context(), newServedImporterFixture(t, "himp2"))
}

func TestServedImporterReportsTheCycleEdgeItDropped(t *testing.T) {
	conformance.RunImporterReportsTheCycleEdgeItDropped(t, t.Context(), newServedImporterFixture(t, "himp3"))
}

func TestServedImporterConflictSkipKeepsTheStoredRowAndMergesItsAux(t *testing.T) {
	conformance.RunImporterConflictSkipKeepsTheStoredRowAndMergesItsAux(t, t.Context(), newServedImporterFixture(t, "himp4"))
}

func TestServedImporterDryRunWritesNothingAndReportsWhatWouldLand(t *testing.T) {
	conformance.RunImporterDryRunWritesNothingAndReportsWhatWouldLand(t, t.Context(), newServedImporterFixture(t, "himp5"))
}

// TestServedImporterAllowStaleRewritesAnOlderRow runs whole: allow_stale
// travels on the wire, and the server's guard rejects or rewrites the older
// row accordingly.
func TestServedImporterAllowStaleRewritesAnOlderRow(t *testing.T) {
	conformance.RunImporterAllowStaleRewritesAnOlderRow(t, t.Context(), newServedImporterFixture(t, "himp11"))
}

// TestServedImporterDryRunRollsBackEveryTable parks on the memory member: the
// case's one request carries memory records and a prefix sync beside its rows,
// and issues:import carries issue rows only, so this client refuses the batch
// before the dial (W-ImportBatchRequest.Memories, .SyncIssuePrefix). That a
// dry run of rows writes nothing over the wire is pinned by
// TestServedImporterDryRunWritesNothingAndReportsWhatWouldLand and
// TestServedImportIssuesDryRunsLandsAndConverges.
func TestServedImporterDryRunRollsBackEveryTable(t *testing.T) {
	skipKnownDivergence(t, "W-ImportBatchRequest.Memories", importerParkBead,
		"the case's request carries memory records and a prefix sync beside its rows; issues:import carries issue rows only, "+
			"so this client refuses the batch before the dial. Row dry runs are pinned over the wire by "+
			"TestServedImporterDryRunWritesNothingAndReportsWhatWouldLand.")
	conformance.RunImporterDryRunRollsBackEveryTable(t, t.Context(), newServedImporterFixture(t, "himp12"))
}

// TestServedImporterAttributesARefusedRowByIndex parks on the prefix arm: the
// case's last request leaves SkipPrefixValidation false and carries an id-less
// row, and the operation has neither the prefix rule nor id minting. Every
// OTHER arm of the case — a row the server's role refuses on its content, a nil
// row, a nil dependency, a nil comment, each attributed by index with nothing
// written — is asserted by TestServedImportAttributesEveryRowRefusalByIndex.
func TestServedImporterAttributesARefusedRowByIndex(t *testing.T) {
	skipKnownDivergence(t, "W-ImportBatchRequest.SkipPrefixValidation", importerParkBead,
		"the case's prefix arm asks for the prefix rule (SkipPrefixValidation false) on a batch fronted by an id-less row; "+
			"the operation always admits foreign prefixes and never mints an id, so this client refuses both before the dial. "+
			"The content, nil-row and nil-record arms run over the wire in TestServedImportAttributesEveryRowRefusalByIndex.")
	conformance.RunImporterAttributesARefusedRowByIndex(t, t.Context(), newServedImporterFixture(t, "himp6"))
}

// TestServedImporterAttributesACrossPlaneCollisionByIndex runs the whole case
// over the wire: the server's role refuses the cross-plane id clash before
// any write, its 400 names the row in item_*, and this client hands back the
// *ImportRowError.
func TestServedImporterAttributesACrossPlaneCollisionByIndex(t *testing.T) {
	conformance.RunImporterAttributesACrossPlaneCollisionByIndex(t, t.Context(), newServedImporterFixture(t, "himp9"))
}

// TestServedImporterAttributesACommentIDClashByIndex runs the whole case over
// the wire: the engine's duplicate-key refusal on a comment id is typed and
// attributed by the server's role, its 400 names the row in item_*, and this
// client hands back the *ImportRowError.
func TestServedImporterAttributesACommentIDClashByIndex(t *testing.T) {
	conformance.RunImporterAttributesACommentIDClashByIndex(t, t.Context(), newServedImporterFixture(t, "himp10"))
}

// TestServedImporterHandsBackOnlyTheRowsThatLanded parks on the explicit-id
// rule: the case's subject is an ID-LESS row — the id a landed batch mints and
// hands back, and the untouched row a refused one leaves — and over HTTPS every
// row carries its own id (D3). The refusal is pinned by
// TestImportRefusesAnIDLessRowBeforeTheDial; that a refused or dry-run batch
// leaves the caller's rows as sent holds trivially here, since this client
// never writes to them.
func TestServedImporterHandsBackOnlyTheRowsThatLanded(t *testing.T) {
	skipKnownDivergence(t, "L-import-explicit-id", importerParkBead,
		"the case drives an id-less row through a refusal, a dry run and a landing to watch the minted id come back; "+
			"over HTTPS every import row carries its explicit id and an id-less one is refused before the dial "+
			"(TestImportRefusesAnIDLessRowBeforeTheDial).")
	conformance.RunImporterHandsBackOnlyTheRowsThatLanded(t, t.Context(), newServedImporterFixture(t, "himp7"))
}

// TestServedImportAttributesEveryRowRefusalByIndex is the running pin beside
// the attribution park: every arm of RunImporterAttributesARefusedRowByIndex
// the wire can express, end to end. The content refusal is the SERVER's role
// refusing the row inside its transaction and the 400's item_* members carrying
// it back; the future-dated row is the server refusing it at its edge, before
// the role runs; the nil arms are this client's refusal before the dial. Every
// way, the caller holds an *issueops.ImportRowError naming the row, matching
// ErrValidation, and nothing was written.
func TestServedImportAttributesEveryRowRefusalByIndex(t *testing.T) {
	fixture := newServedImporterFixture(t, "himp8")
	ctx := t.Context()
	valid := fixture.IssuePrefix + "-imprefuse-valid"
	alsoValid := fixture.IssuePrefix + "-imprefuse-valid2"
	refused := fixture.IssuePrefix + "-imprefuse-bad"
	row := func(id, title string) *types.Issue {
		return &types.Issue{ID: id, Title: title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	}
	count := func(id string) int {
		t.Helper()
		var n int
		if err := fixture.QueryScalar(ctx, "SELECT COUNT(*) FROM issues WHERE id = ?", []any{id}, &n); err != nil {
			t.Fatalf("count %s: %v", id, err)
		}
		return n
	}
	assertRefusal := func(err error, index int, id string) {
		t.Helper()
		var rowErr *issueops.ImportRowError
		if !errors.As(err, &rowErr) {
			t.Fatalf("ImportBatch error %v (%T) is not an *ImportRowError", err, err)
		}
		if rowErr.Index != index || rowErr.IssueID != id {
			t.Errorf("ImportRowError names row %d (%q), want row %d (%q)", rowErr.Index, rowErr.IssueID, index, id)
		}
		if !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("ImportBatch error %v does not match ErrValidation", err)
		}
		if rowErr.Err == nil || rowErr.Error() != rowErr.Err.Error() {
			t.Errorf("ImportRowError.Error() = %q, want the wrapped refusal verbatim", rowErr.Error())
		}
		for _, id := range []string{valid, alsoValid, refused} {
			if n := count(id); n != 0 {
				t.Errorf("%s has %d rows after a refused batch, want none", id, n)
			}
		}
	}
	importRows := func(rows ...*types.Issue) error {
		_, err := fixture.Importer.ImportBatch(ctx, issueops.ImportBatchRequest{
			Actor: "importer", Issues: rows, SkipPrefixValidation: true, Source: "refuse",
		})
		return err
	}

	bad := row(refused, "carries a status no workspace has")
	bad.Status = types.Status("imprefuse-not-a-status")
	assertRefusal(importRows(row(valid, "valid, in front of the refusal"), bad), 1, refused)

	// The same attribution for a row the server refuses at its EDGE, before
	// its role runs: a timestamp from the future would make the row newest
	// forever, so the operation refuses it by row.
	future := row(refused, "updated a day from now")
	future.CreatedAt = time.Now().UTC().Add(-time.Hour)
	future.UpdatedAt = time.Now().UTC().Add(24 * time.Hour)
	assertRefusal(importRows(row(valid, "valid, in front of the refusal"), future), 1, refused)

	assertRefusal(importRows(row(valid, "valid"), nil), 1, "")

	nilDependency := row(refused, "carries a nil dependency")
	nilDependency.Dependencies = []*types.Dependency{nil}
	nilComment := row(refused, "carries a nil comment")
	nilComment.Comments = []*types.Comment{nil}
	for _, r := range []*types.Issue{nilDependency, nilComment} {
		assertRefusal(importRows(row(valid, "valid"), row(alsoValid, "valid"), r), 2, refused)
	}
}
