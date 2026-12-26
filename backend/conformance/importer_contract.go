// Contributed by gascity from bd-enterprise (backend/conformance/importer_contract.go@b5794e35)
// to OSS beads under the MIT license.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// This file holds the contract every implementation of publicops.Importer must
// satisfy: the sanctioned bulk-upsert door, the write half of `bd import`.
//
// WHY IT IS A SEPARATE FILE RATHER THAN MORE BatchCreator CASES. The batch
// creator does not merely lack these promises, it REFUSES them, twice and on
// the record, and both refusals point here:
//
//   - "AN EXPLICIT ID IS CREATE-ONLY … an id that already names a row is
//     ErrAlreadyExists and never a silent full-row upsert. THE DOCUMENTED
//     UPSERT SURFACE IS `bd import`" (issueops/batchcreator.go, on
//     BatchCreateItem.Issue). The role text names this role as the home of the
//     promise it declines.
//   - "EVERY REQUESTED EDGE IS WRITTEN OR THE BATCH REFUSES. There is no
//     per-edge report and no partial graph … a create that reported success
//     having SILENTLY dropped an edge is data loss, because the caller has no
//     way to learn the relationship is missing."
//
// The second refusal is the one worth reading closely, because it is what
// decides the shape of every skip case below. Its ground is not that dropping
// an edge is intolerable; it is that dropping one SILENTLY is, because the
// caller cannot learn about it. An import cannot refuse — a snapshot naming
// work that was filtered out upstream would be unimportable, and the row is
// wanted whether or not its edge resolves — so it takes the other branch of
// the same reasoning and REPORTS, in ImportBatchResult.SkippedDependencies.
//
// So this contract does not restate a rejected promise. It states the
// obligation the rejection creates: the report is the whole justification for
// the drop, and an importer whose report is empty has committed exactly the
// data loss BatchCreator refuses. Every case here therefore asserts the report
// as hard as it asserts the store, and none of them accepts "a skip was
// mentioned somewhere" for an answer.
//
// EVERY STORE LEG RUNS IT. A capability in this repo is a role plus an
// accessor (engdocs/ADDING_AN_ISSUEOPS_ROLE.md). Importer is the
// storage.DoltStorage accessor of the embedded and server Dolt stores and the
// unit-of-work provider's uow.ImporterSource. All of them run ONE transaction
// body, internal/storage/issueops.ImportBatchInTx, so the mapping this role
// puts on top of the engine — the stale-rejection list, its deduplication,
// the Created arithmetic, the skip list, ConflictSkip, DryRun, row
// attribution and what the caller's rows carry back — gets a vote from every
// engine and transaction discipline the role runs on: Dolt server and
// embedded, and the unit of work's replayed attempts. The http client's
// Importer is the served leg's, and lands with `bd import` over HTTP.

// ImporterFixture supplies adapter-specific storage access for the import
// assertions. Every field is named and typed exactly like the per-backend
// roleFixtureKit hook it is filled from, so a wiring is kit plus accessor plus
// prefix with no adapter in between.
type ImporterFixture struct {
	// IssuePrefix namespaces the ids each assertion seeds, so several of them
	// can share one database.
	IssuePrefix string
	// Importer is the surface under test.
	Importer publicops.Importer
	// QueryScalar runs a single-row query and scans it, RETURNING the error
	// rather than failing the test.
	QueryScalar func(context.Context, string, []any, ...any) error
	// CountHistory reports how many history entries the fixture's branch has.
	// It is nil on a backend with no commit graph (Postgres), and the DryRun
	// case's "no history entry" clause is then carried by the row counts alone.
	CountHistory func(context.Context) (int, error)
}

// RunImporterRejectsAStaleRowAndNamesIt pins the in-transaction half of the
// stale guard (ImportBatchRequest.AllowStale, ImportBatchResult.
// StaleRejectedIDs): with AllowStale off, a row whose updated_at is older than
// the stored one keeps every stored column AND IS NAMED IN THE RESULT, and the
// Created count is what LANDED rather than what was asked for.
//
// WHAT THE AUDIT FIXTURE MAKES UNOBSERVABLE, and what this case exists for.
// The audit twin (testAuditCreateRejectStaleUpserts) runs the same three arms
// and reads back one thing: GetIssue(...).Title. Through that single column,
// arm (a) and arm (c) are INDISTINGUISHABLE — the title fails to change in
// both — while underneath they are different clauses of different code:
//
//   - (a) OLDER is a REJECTION. The engine's explicit staleness read fires,
//     nothing is written at all, aux data is deliberately not merged, and the
//     row is reported.
//   - (c) EQUAL is an ACCEPTANCE whose columns happen not to move. The row is
//     NOT rejected — updated_at has second granularity, so a tie may be two
//     distinct same-second edits and the local row wins on the conditional
//     upsert — nothing is reported, and it counts as created.
//
// Reading the title alone, an implementation that rejected every tie would
// pass the audit case forever, and a caller would be told it imported N rows
// that it did not. So the arms below assert the REPORT and the COUNT, which is
// the only place the two clauses differ.
//
// EACH REJECTING BATCH CARRIES A SIBLING THAT LANDS. Created is promised as
// "the rows the batch wrote … excluding stale-rejected rows", and a
// single-row batch cannot tell an implementation that computed it from the
// request from one that computed it from what landed: both answer 0 for a
// rejected row. Two rows, one rejected, separates them — 1 against 2.
//
// WHAT IT DEPENDS ON FROM OUTSIDE ITSELF: nothing. The anchor is seeded by
// this case's own first import, under this case's own id, and the seed's
// stored updated_at is read back RAW before any arm leans on being older or
// newer than it — a seeding path that re-stamped the row with the clock would
// leave every subsequent arm comparing against the wrong instant. The stamps
// are fixed calendar dates rather than offsets from now, so no arm's meaning
// depends on when the suite runs.
func RunImporterRejectsAStaleRowAndNamesIt(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	anchor := fixture.IssuePrefix + "-impstale"
	sibling := fixture.IssuePrefix + "-impstale-sibling"
	var (
		y2020 = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		y2021 = time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
		y2022 = time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	)

	// The seed is an import too: this role IS the upsert door, so the state an
	// upsert is tested against is the state an import leaves.
	seed := runImporterBatch(t, ctx, fixture, "seed", importerIssueAt(anchor, "original", y2021))
	if seed.Created != 1 {
		t.Fatalf("the seeding import reported Created = %d, want 1", seed.Created)
	}
	if len(seed.StaleRejectedIDs) != 0 {
		t.Fatalf("the seeding import rejected %v as stale; there was nothing to be stale against", seed.StaleRejectedIDs)
	}
	assertImporterScalar(t, ctx, fixture, "seeded title", anchor, "original")
	if stored := readImporterUpdatedAt(t, ctx, fixture, anchor); !stored.Equal(y2021) {
		t.Fatalf("the seeded row is stored at updated_at %s, want %s verbatim: an anchor the import re-stamped with the clock makes every arm below compare against the wrong instant",
			stored, y2021)
	}

	t.Run("OlderIsRejectedAndNamed", func(t *testing.T) {
		result := runImporterBatch(t, ctx, fixture, "older",
			importerIssueAt(anchor, "stale", y2020),
			importerIssueAt(sibling, "lands beside the rejection", y2022))

		assertImporterScalar(t, ctx, fixture, "title after an older row", anchor, "original")
		assertImporterRowCount(t, ctx, fixture, "issues", sibling, 1)
		if got := result.StaleRejectedIDs; len(got) != 1 || got[0] != anchor {
			t.Errorf("StaleRejectedIDs = %v, want exactly [%s]: a row the guard kept out of the store is one the caller is owed the id of, or the import reports having written work it discarded",
				got, anchor)
		}
		if result.Created != 1 {
			t.Errorf("Created = %d for a 2-row batch with 1 rejection, want 1: Created counts what landed, not what was asked for", result.Created)
		}
	})

	t.Run("NewerOverwrites", func(t *testing.T) {
		result := runImporterBatch(t, ctx, fixture, "newer", importerIssueAt(anchor, "fresh", y2022))

		assertImporterScalar(t, ctx, fixture, "title after a newer row", anchor, "fresh")
		if len(result.StaleRejectedIDs) != 0 {
			t.Errorf("StaleRejectedIDs = %v for a strictly newer row, want none", result.StaleRejectedIDs)
		}
		if result.Created != 1 {
			t.Errorf("Created = %d for one accepted row, want 1", result.Created)
		}
	})

	t.Run("EqualIsAcceptedNotRejected", func(t *testing.T) {
		result := runImporterBatch(t, ctx, fixture, "equal", importerIssueAt(anchor, "tie", y2022))

		// Same observable as the older arm through the title alone, which is
		// the whole point: only the two assertions below tell them apart.
		assertImporterScalar(t, ctx, fixture, "title after an equal-stamp row", anchor, "fresh")
		if len(result.StaleRejectedIDs) != 0 {
			t.Errorf("StaleRejectedIDs = %v for an equal-timestamp row, want none: a tie is the local row winning a conditional upsert, not the stale guard firing, and reporting it would tell a caller its row was discarded when it was accepted",
				result.StaleRejectedIDs)
		}
		if result.Created != 1 {
			t.Errorf("Created = %d for an equal-timestamp row, want 1: the row was written, and only its columns declined to move", result.Created)
		}
	})
}

// RunImporterReportsTheAbsentTargetItDroppedOnce is the case this contract
// exists for, stated against the exact request BatchCreator refuses:
// RunBatchCreatorRefusesAnAbsentEdgeTarget sends an item whose edge names a
// missing id of its OWN prefix and requires ErrValidation wrapping ErrNotFound
// with nothing created. The importer takes the other branch — the row lands,
// the edge does not — and the report is the entire reason that is allowed
// rather than the data loss the batch creator calls it.
//
// THE REPORT IS THEREFORE ASSERTED AS AN EXACT LIST, not searched. The audit
// twin (testAuditCreateAllWispsInlineDependencies) scans its skip slice for a
// matching pair and stops at the first hit, so it cannot see a report that
// names the same edge fifty times, and it never reads the reason at all. This
// case names the whole list and its length.
//
// THE ITEM ASKS FOR THE SAME MISSING EDGE TWICE, which is what makes the
// deduplication clause observable ("SkippedDependencies lists the edges
// dropped by the batch, DEDUPLICATED"). The engine reports per requested edge,
// so both copies are reported to the role and collapsing them is the role's
// OWN work — one of the few pieces of this leg's mapping that no engine test
// can cover. Without the repeat, a mapping that appended blindly is
// indistinguishable from one that deduplicates.
//
// WHAT IT DEPENDS ON FROM OUTSIDE ITSELF: nothing. The absent target is an id
// under this case's own prefixed name that no case creates, and its absence is
// asserted rather than assumed — a target another case had created would make
// the edge resolvable and turn every assertion below into a statement about a
// batch that skipped nothing.
func RunImporterReportsTheAbsentTargetItDroppedOnce(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	source := fixture.IssuePrefix + "-impmiss-source"
	absent := fixture.IssuePrefix + "-impmiss-absent"
	assertImporterRowCount(t, ctx, fixture, "issues", absent, 0)
	assertImporterRowCount(t, ctx, fixture, "wisps", absent, 0)

	issue := importerIssue(source, "names something absent, twice")
	issue.Dependencies = []*types.Dependency{
		{IssueID: source, DependsOnID: absent, Type: types.DepBlocks},
		{IssueID: source, DependsOnID: absent, Type: types.DepBlocks},
	}
	result := runImporterBatch(t, ctx, fixture, "miss", issue)

	// The row is the point: an import that refused here would make a snapshot
	// naming filtered-out work unimportable.
	assertImporterRowCount(t, ctx, fixture, "issues", source, 1)
	if result.Created != 1 {
		t.Errorf("Created = %d, want 1: the row landed", result.Created)
	}
	assertImporterEdgeCount(t, ctx, fixture, source, absent, 0)
	assertImporterSkipped(t, result, []publicops.SkippedDependency{{IssueID: source, DependsOnID: absent}})
}

// RunImporterWiresTheCrossPlaneEdgeBetweenItsRows pins the plane rule's OTHER
// branch. The request is the one RunBatchCreatorRefusesACrossPlaneInBatchEdge
// sends and refuses whole — a durable item and an ephemeral item created
// together with an edge between them. BatchCreator refuses because its
// unit-of-work body creates item by item and cannot promise the edge; the
// importer writes every row of BOTH planes in one transaction before it
// persists any edge, so the edge is writable. Until wy-a648lq the engine's
// per-batch plane filter dropped it anyway — skip-reported, but a re-import
// upserts both rows unchanged and never backfills it, so an exported snapshot
// lost every regular<->wisp edge for good (wy-4276q8). A report justifies a
// drop only when the drop is forced; this one was not.
//
// BOTH DIRECTIONS ARE ASSERTED, because they land in different places: a wisp
// depending on a durable row writes wisp_dependencies.depends_on_issue_id, a
// durable row depending on a wisp writes dependencies.depends_on_wisp_id, and
// an implementation could wire one and drop the other. Every row is asserted
// on its own table, and the skip report must be EMPTY — an entry naming an
// edge the batch actually wrote is the report lying in the other direction.
func RunImporterWiresTheCrossPlaneEdgeBetweenItsRows(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	durable := fixture.IssuePrefix + "-impplane-durable"
	wisp := fixture.IssuePrefix + "-impplane-wisp"
	depender := fixture.IssuePrefix + "-impplane-depender"

	ephemeral := importerIssue(wisp, "the ephemeral end")
	ephemeral.Ephemeral = true
	ephemeral.Dependencies = []*types.Dependency{
		{IssueID: wisp, DependsOnID: durable, Type: types.DepBlocks},
	}
	durableDepender := importerIssue(depender, "the durable row blocked by the wisp")
	durableDepender.Dependencies = []*types.Dependency{
		{IssueID: depender, DependsOnID: wisp, Type: types.DepBlocks},
	}
	result := runImporterBatch(t, ctx, fixture, "cross-plane",
		importerIssue(durable, "the durable end"), ephemeral, durableDepender)

	assertImporterRowCount(t, ctx, fixture, "issues", durable, 1)
	assertImporterRowCount(t, ctx, fixture, "wisps", wisp, 1)
	assertImporterRowCount(t, ctx, fixture, "issues", depender, 1)
	if result.Created != 3 {
		t.Errorf("Created = %d, want 3", result.Created)
	}
	// BOTH BELTS PER DIRECTION: the pinned cell fails a misrouted edge (the
	// expected cell reads 0), and the summed total fails a DUPLICATE landing in
	// any of the six table x column cells, which no per-cell count can see. The
	// two together also make "the other plane holds none" exact: total 1 with
	// the expected cell at 1 leaves every remaining cell empty.
	assertImporterPlaneEdgeCount(t, ctx, fixture, "wisp_dependencies", "depends_on_issue_id", wisp, durable, 1)
	assertImporterPlaneEdgeCount(t, ctx, fixture, "dependencies", "depends_on_issue_id", wisp, durable, 0)
	assertImporterEdgeCount(t, ctx, fixture, wisp, durable, 1)
	assertImporterPlaneEdgeCount(t, ctx, fixture, "dependencies", "depends_on_wisp_id", depender, wisp, 1)
	assertImporterPlaneEdgeCount(t, ctx, fixture, "wisp_dependencies", "depends_on_wisp_id", depender, wisp, 0)
	assertImporterEdgeCount(t, ctx, fixture, depender, wisp, 1)
	assertImporterSkipped(t, result, nil)
}

// RunImporterReportsTheCycleEdgeItDropped pins the last of the drops: an
// in-batch dependency cycle. Both rows land, the graph stays acyclic, and the
// ONE edge given up to keep it acyclic is named.
//
// THE ASSERTION IS "EXACTLY ONE OF THE PAIR SURVIVED, AND THE REPORT NAMES THE
// OTHER ONE", which is stated without pinning WHICH. The order the engine
// walks a batch's pending edges in is not a promise of this role, so a case
// that demanded the first edge survive would fail an implementation that is
// equally correct. What IS a promise is that the report and the store agree:
// the edge the caller was told about is the edge that is missing, and a report
// naming the surviving edge is worse than no report — it sends a caller
// re-adding a relationship that is already there while the one that is gone
// stays gone.
//
// The audit twin's arm (b) asserts that both ISSUES exist and stops. It reads
// no edge and no report, so it cannot distinguish "one edge dropped" from
// "both dropped" from "the cycle was written" — the whole subject of the arm
// is unobservable to it.
func RunImporterReportsTheCycleEdgeItDropped(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	first := fixture.IssuePrefix + "-impcycle-first"
	second := fixture.IssuePrefix + "-impcycle-second"

	head := importerIssue(first, "blocks the second")
	head.Dependencies = []*types.Dependency{
		{IssueID: first, DependsOnID: second, Type: types.DepBlocks},
	}
	tail := importerIssue(second, "blocks the first, closing the cycle")
	tail.Dependencies = []*types.Dependency{
		{IssueID: second, DependsOnID: first, Type: types.DepBlocks},
	}
	result := runImporterBatch(t, ctx, fixture, "cycle", head, tail)

	assertImporterRowCount(t, ctx, fixture, "issues", first, 1)
	assertImporterRowCount(t, ctx, fixture, "issues", second, 1)
	if result.Created != 2 {
		t.Errorf("Created = %d, want 2: a cyclic edge costs the batch neither row", result.Created)
	}

	forward := importerEdgeCount(t, ctx, fixture, first, second)
	backward := importerEdgeCount(t, ctx, fixture, second, first)
	if forward+backward != 1 {
		t.Fatalf("edges %s->%s = %d and %s->%s = %d, want exactly one of the two: both is the cycle the batch is supposed to refuse to write, neither throws away an edge nothing was wrong with",
			first, second, forward, second, first, backward)
	}
	dropped := publicops.SkippedDependency{IssueID: first, DependsOnID: second}
	if forward == 1 {
		dropped = publicops.SkippedDependency{IssueID: second, DependsOnID: first}
	}
	assertImporterSkipped(t, result, []publicops.SkippedDependency{dropped})
}

// RunImporterConflictSkipKeepsTheStoredRowAndMergesItsAux pins
// ImportBatchRequest.ConflictSkip, the insert-if-new mode a chunked import's
// final pass rides to wire the edges it deferred until their targets existed.
//
// THE STORED ROW IS NEVER REWRITTEN, AND THE AUX DATA STILL MERGES. Both halves
// are the promise: a mode that skipped the row and its aux together would make
// the deferred-edge pass a silent no-op (every deferred edge lost), and one
// that rewrote the row would let the edges-only copies — rows stripped down to
// their deferred edges — clobber the columns the first pass landed. So the
// re-sent row carries a DIFFERENT title (which must not land) beside a label,
// a comment and an edge (which must).
//
// THE RE-SENT ROW IS ALSO OLDER THAN THE STORED ONE, which is what makes the
// "never stale-rejected" clause observable: with the stale guard on (the
// default the request leaves in place), an upsert of that row would be
// rejected, named, and its aux kept out. Under ConflictSkip there is no
// rewrite to reject, so nothing is named and the aux merges.
//
// A NEW ROW IN THE SAME BATCH INSERTS: insert-if-new, not skip-everything.
func RunImporterConflictSkipKeepsTheStoredRowAndMergesItsAux(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	stored := fixture.IssuePrefix + "-impskip-stored"
	target := fixture.IssuePrefix + "-impskip-target"
	fresh := fixture.IssuePrefix + "-impskip-fresh"
	var (
		y2021 = time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
		y2022 = time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	)
	runImporterBatch(t, ctx, fixture, "skip-seed",
		importerIssueAt(stored, "original", y2022),
		importerIssueAt(target, "the deferred edge's target", y2022))
	assertImporterEdgeCount(t, ctx, fixture, stored, target, 0)

	resent := importerIssueAt(stored, "rewritten", y2021)
	resent.Labels = []string{"impskip-merged"}
	resent.Comments = []*types.Comment{{Author: "importer", Text: "impskip merged comment", CreatedAt: y2021}}
	resent.Dependencies = []*types.Dependency{{IssueID: stored, DependsOnID: target, Type: types.DepBlocks}}
	result := runImporterBatchWith(t, ctx, fixture, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{resent, importerIssueAt(fresh, "inserted beside the skip", y2021)},
		SkipPrefixValidation: true,
		ConflictSkip:         true,
		Source:               "skip",
	})

	assertImporterScalar(t, ctx, fixture, "title after a ConflictSkip re-send", stored, "original")
	if got := readImporterUpdatedAt(t, ctx, fixture, stored); !got.Equal(y2022) {
		t.Errorf("stored updated_at = %s after a ConflictSkip re-send, want %s untouched", got, y2022)
	}
	assertImporterRowCount(t, ctx, fixture, "issues", fresh, 1)
	assertImporterEdgeCount(t, ctx, fixture, stored, target, 1)
	assertImporterCount(t, ctx, fixture, "labels on the skipped row",
		"SELECT COUNT(*) FROM labels WHERE issue_id = ? AND label = ?", []any{stored, "impskip-merged"}, 1)
	assertImporterCount(t, ctx, fixture, "comments on the skipped row",
		"SELECT COUNT(*) FROM comments WHERE issue_id = ? AND text = ?", []any{stored, "impskip merged comment"}, 1)
	if len(result.StaleRejectedIDs) != 0 {
		t.Errorf("StaleRejectedIDs = %v under ConflictSkip, want none: a row that is never rewritten cannot be rejected as a stale rewrite, and naming it tells the caller its edges were dropped when they landed",
			result.StaleRejectedIDs)
	}
	if result.Created != 2 {
		t.Errorf("Created = %d, want 2: the inserted row and the kept row whose aux merged", result.Created)
	}
	assertImporterSkipped(t, result, nil)
}

// RunImporterDryRunWritesNothingAndReportsWhatWouldLand pins
// ImportBatchRequest.DryRun: the batch is applied inside its transaction and
// rolled back, so the store is untouched, and the result is the one a real run
// of the SAME request reports — the count, the stale rejection and the skipped
// edge alike. The dry run is only worth having if its report is the real
// one: `bd import --dry-run` over HTTPS validates against the hosted
// workspace's own vocabulary and state through exactly this door.
//
// The request carries one of each outcome (a new row, a stale row, an edge to
// an absent target), so a dry run that short-circuited any of them — counting
// from the request, skipping the stale read, never resolving the edge —
// disagrees with the real run that follows it. The real run is then the
// witness that the dry run's rows really did not land: it inserts them.
func RunImporterDryRunWritesNothingAndReportsWhatWouldLand(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	anchor := fixture.IssuePrefix + "-impdry-anchor"
	landed := fixture.IssuePrefix + "-impdry-new"
	absent := fixture.IssuePrefix + "-impdry-absent"
	var (
		y2020 = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		y2022 = time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	)
	runImporterBatch(t, ctx, fixture, "dry-seed", importerIssueAt(anchor, "original", y2022))
	assertImporterRowCount(t, ctx, fixture, "issues", absent, 0)

	// Fresh rows per call: an import normalizes its rows in place.
	request := func(dryRun bool) publicops.ImportBatchRequest {
		newRow := importerIssueAt(landed, "would land", y2022)
		newRow.Labels = []string{"impdry-label"}
		newRow.Dependencies = []*types.Dependency{{IssueID: landed, DependsOnID: absent, Type: types.DepBlocks}}
		return publicops.ImportBatchRequest{
			Actor:                "importer",
			Issues:               []*types.Issue{newRow, importerIssueAt(anchor, "stale", y2020)},
			SkipPrefixValidation: true,
			DryRun:               dryRun,
			Source:               "dry",
		}
	}

	historyBefore := importerHistory(t, ctx, fixture)
	dry := runImporterBatchWith(t, ctx, fixture, request(true))
	if after := importerHistory(t, ctx, fixture); after != historyBefore {
		t.Errorf("history entries went %d -> %d across a dry run, want no entry: a dry run is promised to record nothing", historyBefore, after)
	}
	assertImporterRowCount(t, ctx, fixture, "issues", landed, 0)
	assertImporterCount(t, ctx, fixture, "labels of a dry-run row",
		"SELECT COUNT(*) FROM labels WHERE issue_id = ?", []any{landed}, 0)
	assertImporterScalar(t, ctx, fixture, "anchor title after a dry run", anchor, "original")

	applied := runImporterBatchWith(t, ctx, fixture, request(false))
	assertImporterRowCount(t, ctx, fixture, "issues", landed, 1)
	if dry.Created != applied.Created || dry.Created != 1 {
		t.Errorf("dry-run Created = %d, real Created = %d, want both 1", dry.Created, applied.Created)
	}
	if len(dry.StaleRejectedIDs) != 1 || dry.StaleRejectedIDs[0] != anchor ||
		len(applied.StaleRejectedIDs) != 1 || applied.StaleRejectedIDs[0] != anchor {
		t.Errorf("StaleRejectedIDs: dry run %v, real run %v, want both [%s]", dry.StaleRejectedIDs, applied.StaleRejectedIDs, anchor)
	}
	want := []publicops.SkippedDependency{{IssueID: landed, DependsOnID: absent}}
	assertImporterSkipped(t, dry, want)
	assertImporterSkipped(t, applied, want)
}

// RunImporterAttributesARefusedRowByIndex pins the row-attribution clause: a
// row the role refuses on its content is reported as an *ImportRowError naming
// its POSITION in the request and its id, the error text is the refusal's own
// verbatim, it still matches ErrValidation, and the whole batch is refused —
// the valid row in front of it is not written. The index is what lets the wire
// op name `issues[i]` in its 400 instead of leaving a caller to bisect a
// thousand-row chunk.
//
// The refused row is SECOND, so an implementation that reported index 0, or
// counted from 1, is caught; and the valid first row is what makes "nothing is
// written" a statement about a batch that had something to write. A nil row is
// attributed the same way, and so is a row carrying a nil dependency or comment
// (a decoded `"dependencies": [null]`): the engine would dereference that entry
// mid-transaction, so the role must refuse the row before any write rather
// than fail, or crash, inside the engine.
func RunImporterAttributesARefusedRowByIndex(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	valid := fixture.IssuePrefix + "-imprefuse-valid"
	refused := fixture.IssuePrefix + "-imprefuse-bad"

	bad := importerIssue(refused, "carries a status no workspace has")
	bad.Status = types.Status("imprefuse-not-a-status")
	_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{importerIssue(valid, "valid, in front of the refusal"), bad},
		SkipPrefixValidation: true,
		Source:               "refuse",
	})
	assertImporterRowRefusal(t, err, 1, refused)
	assertImporterRowCount(t, ctx, fixture, "issues", valid, 0)
	assertImporterRowCount(t, ctx, fixture, "issues", refused, 0)

	_, err = fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{importerIssue(valid, "valid"), nil},
		SkipPrefixValidation: true,
		Source:               "refuse-nil",
	})
	assertImporterRowRefusal(t, err, 1, "")
	assertImporterRowCount(t, ctx, fixture, "issues", valid, 0)

	// The nil-entry rows are THIRD, behind two valid rows, so the index is
	// read from the row rather than assumed to be the second one.
	alsoValid := fixture.IssuePrefix + "-imprefuse-valid2"
	nilDependency := importerIssue(refused, "carries a nil dependency")
	nilDependency.Dependencies = []*types.Dependency{nil}
	nilComment := importerIssue(refused, "carries a nil comment")
	nilComment.Comments = []*types.Comment{nil}
	for _, row := range []*types.Issue{nilDependency, nilComment} {
		_, err = fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
			Actor:                "importer",
			Issues:               []*types.Issue{importerIssue(valid, "valid"), importerIssue(alsoValid, "valid"), row},
			SkipPrefixValidation: true,
			Source:               "refuse-nil-aux",
		})
		assertImporterRowRefusal(t, err, 2, refused)
		assertImporterRowCount(t, ctx, fixture, "issues", valid, 0)
		assertImporterRowCount(t, ctx, fixture, "issues", alsoValid, 0)
		assertImporterRowCount(t, ctx, fixture, "issues", refused, 0)
	}

	// The prefix rule is the other refusal decided before any row is written,
	// reachable only when the batch validates prefixes. It is attributed the
	// same way and still matches the prefix sentinel it carries. The row in
	// front of it is id-less — the prefix rule binds only an explicit id — so
	// it is valid whatever prefix this leg's workspace is configured with,
	// and it is found by its title.
	frontTitle := fixture.IssuePrefix + " imprefuse id-less row in front of a foreign prefix"
	foreign := "zzforeign-" + fixture.IssuePrefix + "-imprefuse-prefix"
	_, err = fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor: "importer",
		Issues: []*types.Issue{
			{Title: frontTitle, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			importerIssue(foreign, "carries a prefix no workspace here is configured with"),
		},
		Source: "refuse-prefix",
	})
	assertImporterRowRefusal(t, err, 1, foreign)
	if !errors.Is(err, storage.ErrPrefixMismatch) {
		t.Errorf("prefix refusal %v does not match storage.ErrPrefixMismatch: attributing the row must not hide the sentinel it carries", err)
	}
	assertImporterRowCount(t, ctx, fixture, "issues", foreign, 0)
	assertImporterCount(t, ctx, fixture, "issues titled like the id-less row in front of the refusal",
		"SELECT COUNT(*) FROM issues WHERE title = ?", []any{frontTitle}, 0)
}

// RunImporterAttributesACrossPlaneCollisionByIndex pins the refusal the
// shared engine would otherwise raise only mid-batch, anonymously: issues and
// wisps share ONE id space, so outside ConflictSkip a row whose explicit id
// the OTHER plane holds is refused — and that refusal is attributed like any
// content refusal: an *ImportRowError naming the row's position and id,
// matching ErrValidation, with the whole batch refused. Without the attribution the wire op answers a caller's
// own id clash with a 500 instead of a 400 naming `issues[i]`.
//
// Three shapes, each with the refused row THIRD behind two valid rows (so an
// implementation that reported index 0 or 1, or wrote the rows in front, is
// caught): a durable row on an id the wisp plane holds, a wisp row on an id
// the durable plane holds, and two rows of the same batch routing one id to
// different planes (the later one is refused — the engine would have written
// the earlier first). A dry run is refused exactly as the real run is, and
// under ConflictSkip the same durable row is skipped, not refused.
func RunImporterAttributesACrossPlaneCollisionByIndex(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	valid := fixture.IssuePrefix + "-impclash-valid"
	alsoValid := fixture.IssuePrefix + "-impclash-valid2"
	wispHeld := fixture.IssuePrefix + "-impclash-wisp"
	durableHeld := fixture.IssuePrefix + "-impclash-durable"
	split := fixture.IssuePrefix + "-impclash-split"

	seedWisp := importerIssue(wispHeld, "held by the wisp plane")
	seedWisp.Ephemeral = true
	runImporterBatch(t, ctx, fixture, "plane-seed", seedWisp, importerIssue(durableHeld, "held by the durable plane"))

	front := func() []*types.Issue {
		return []*types.Issue{
			importerIssue(valid, "valid, in front of the collision"),
			importerIssue(alsoValid, "also valid, in front of the collision"),
		}
	}
	assertNothingLanded := func(t *testing.T) {
		t.Helper()
		assertImporterRowCount(t, ctx, fixture, "issues", valid, 0)
		assertImporterRowCount(t, ctx, fixture, "issues", alsoValid, 0)
	}
	refuse := func(t *testing.T, dryRun bool, row *types.Issue) error {
		t.Helper()
		_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
			Actor:                "importer",
			Issues:               append(front(), row),
			SkipPrefixValidation: true,
			DryRun:               dryRun,
			Source:               "plane-refuse",
		})
		return err
	}

	t.Run("DurableRowOnAWispID", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			err := refuse(t, dryRun, importerIssue(wispHeld, "a durable row on the wisp's id"))
			assertImporterRowRefusal(t, err, 2, wispHeld)
			assertNothingLanded(t)
			assertImporterRowCount(t, ctx, fixture, "issues", wispHeld, 0)
		}
	})
	t.Run("WispRowOnADurableID", func(t *testing.T) {
		row := importerIssue(durableHeld, "a wisp row on the durable row's id")
		row.Ephemeral = true
		assertImporterRowRefusal(t, refuse(t, false, row), 2, durableHeld)
		assertNothingLanded(t)
		assertImporterRowCount(t, ctx, fixture, "wisps", durableHeld, 0)
		assertImporterScalar(t, ctx, fixture, "title of the durable row a wisp row collided with", durableHeld, "held by the durable plane")
	})
	t.Run("OneIDOnBothPlanesOfTheBatch", func(t *testing.T) {
		wispRow := importerIssue(split, "the same id routed to the wisp plane")
		wispRow.Ephemeral = true
		_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
			Actor:                "importer",
			Issues:               []*types.Issue{importerIssue(valid, "valid"), importerIssue(split, "durable first"), wispRow},
			SkipPrefixValidation: true,
			Source:               "plane-split",
		})
		assertImporterRowRefusal(t, err, 2, split)
		assertImporterRowCount(t, ctx, fixture, "issues", valid, 0)
		assertImporterRowCount(t, ctx, fixture, "issues", split, 0)
		assertImporterRowCount(t, ctx, fixture, "wisps", split, 0)
	})
	t.Run("ConflictSkipStillSkips", func(t *testing.T) {
		result := runImporterBatchWith(t, ctx, fixture, publicops.ImportBatchRequest{
			Actor:                "importer",
			Issues:               []*types.Issue{importerIssue(valid, "valid"), importerIssue(wispHeld, "a durable row on the wisp's id")},
			SkipPrefixValidation: true,
			ConflictSkip:         true,
			Source:               "plane-skip",
		})
		assertImporterRowCount(t, ctx, fixture, "issues", valid, 1)
		assertImporterRowCount(t, ctx, fixture, "issues", wispHeld, 0)
		assertImporterRowCount(t, ctx, fixture, "wisps", wispHeld, 1)
		if len(result.StaleRejectedIDs) != 0 {
			t.Errorf("StaleRejectedIDs = %v, want none", result.StaleRejectedIDs)
		}
	})
}

// RunImporterAttributesACommentIDClashByIndex pins the other caller-caused
// refusal only the engine can decide: a row carrying a comment whose explicit
// id a DIFFERENT comment already holds. The comment tables key on id alone and
// an import preserves the interchange id, so one id naming two comments
// collides — and that refusal is attributed like any row refusal (an
// *ImportRowError naming the row's position and id, matching ErrValidation,
// the whole batch refused) where it used to surface as the driver's anonymous
// duplicate-key error: a 500 on the wire.
//
// It is decided where it is raised, not predicted, because only the engine
// knows whether the INSERT runs at all: re-importing the SAME comment under
// its id is an idempotent merge (the content probe absorbs it), and a
// stale-rejected row writes no comment, so neither is refused — both are
// asserted, so an implementation that refused every stored comment id is
// caught. The refused shapes each put the refused row behind valid ones: an
// id a stored comment on another issue holds (real run and dry run), one id
// on comments of two rows of the batch on either plane (the later row is
// refused: the earlier one wrote the id), and one id twice in one row.
//
// Comment ids stay within 36 characters: the Dolt comment columns are
// CHAR(36), and a wider id is a different refusal (ImportStorageBounds).
func RunImporterAttributesACommentIDClashByIndex(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	p := fixture.IssuePrefix
	valid := p + "-impcid-valid"
	alsoValid := p + "-impcid-valid2"
	holder := p + "-impcid-holder"
	heldID := p + "-impcid-c1"
	stamp := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	comment := func(id, text string) *types.Comment {
		return &types.Comment{ID: id, Author: "importer", Text: text, CreatedAt: stamp}
	}
	commented := func(id, title string, comments ...*types.Comment) *types.Issue {
		issue := importerIssue(id, title)
		issue.Comments = comments
		return issue
	}
	assertNothingLanded := func(t *testing.T, ids ...string) {
		t.Helper()
		for _, id := range append([]string{valid, alsoValid}, ids...) {
			assertImporterRowCount(t, ctx, fixture, "issues", id, 0)
		}
	}
	assertHeldCommentIntact := func(t *testing.T) {
		t.Helper()
		assertImporterCount(t, ctx, fixture, "comments under the held id",
			"SELECT COUNT(*) FROM comments WHERE id = ?", []any{heldID}, 1)
		assertImporterCount(t, ctx, fixture, "the held comment on its own issue with its own text",
			"SELECT COUNT(*) FROM comments WHERE id = ? AND issue_id = ? AND text = ?", []any{heldID, holder, "the stored comment"}, 1)
	}

	runImporterBatch(t, ctx, fixture, "cid-seed", commented(holder, "holds a comment", comment(heldID, "the stored comment")))
	assertHeldCommentIntact(t)

	t.Run("TheSameCommentReimportedMerges", func(t *testing.T) {
		runImporterBatch(t, ctx, fixture, "cid-reimport", commented(holder, "holds a comment", comment(heldID, "the stored comment")))
		assertHeldCommentIntact(t)
	})
	t.Run("AStaleRowWritesNoCommentSoIsNotRefused", func(t *testing.T) {
		stale := importerIssueAt(holder, "an older snapshot of the holder", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
		stale.Comments = []*types.Comment{comment(heldID, "an older text under the held id")}
		result := runImporterBatch(t, ctx, fixture, "cid-stale", stale)
		if len(result.StaleRejectedIDs) != 1 || result.StaleRejectedIDs[0] != holder {
			t.Errorf("StaleRejectedIDs = %v, want [%s]", result.StaleRejectedIDs, holder)
		}
		assertHeldCommentIntact(t)
	})
	t.Run("AnIDAStoredCommentOnAnotherIssueHolds", func(t *testing.T) {
		other := p + "-impcid-other"
		for _, dryRun := range []bool{false, true} {
			_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
				Actor: "importer",
				Issues: []*types.Issue{
					importerIssue(valid, "valid, in front of the clash"),
					importerIssue(alsoValid, "also valid, in front of the clash"),
					commented(other, "carries a different comment under the held id", comment(heldID, "a different comment")),
				},
				SkipPrefixValidation: true,
				DryRun:               dryRun,
				Source:               "cid-stored",
			})
			assertImporterRowRefusal(t, err, 2, other)
			assertNothingLanded(t, other)
			assertHeldCommentIntact(t)
		}
	})
	t.Run("OneIDOnTwoRowsOfTheBatch", func(t *testing.T) {
		for _, plane := range []struct {
			name  string
			table string
			wisp  bool
		}{{"durable", "comments", false}, {"wisp", "wisp_comments", true}} {
			first, second := p+"-impcid-"+plane.name+"1", p+"-impcid-"+plane.name+"2"
			shared := p + "-impcid-" + plane.name
			firstRow := commented(first, "writes the id first", comment(shared, "the first comment"))
			secondRow := commented(second, "carries another comment under it", comment(shared, "the second comment"))
			firstRow.Ephemeral, secondRow.Ephemeral = plane.wisp, plane.wisp
			_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
				Actor:                "importer",
				Issues:               []*types.Issue{importerIssue(valid, "valid, in front of the clash"), firstRow, secondRow},
				SkipPrefixValidation: true,
				Source:               "cid-batch-" + plane.name,
			})
			assertImporterRowRefusal(t, err, 2, second)
			assertNothingLanded(t)
			for _, id := range []string{first, second} {
				assertImporterRowCount(t, ctx, fixture, "issues", id, 0)
				assertImporterRowCount(t, ctx, fixture, "wisps", id, 0)
			}
			query := "SELECT COUNT(*) FROM " + plane.table + " WHERE id = ?" //nolint:gosec // G202: table is one of the two hardcoded comment tables above.
			assertImporterCount(t, ctx, fixture, plane.table+" under the shared id", query, []any{shared}, 0)
		}
	})
	t.Run("OneIDTwiceInOneRow", func(t *testing.T) {
		twice := p + "-impcid-twice"
		twiceID := p + "-impcid-c3"
		_, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
			Actor: "importer",
			Issues: []*types.Issue{
				importerIssue(valid, "valid, in front of the clash"),
				importerIssue(alsoValid, "also valid, in front of the clash"),
				commented(twice, "names two comments by one id", comment(twiceID, "one"), comment(twiceID, "two")),
			},
			SkipPrefixValidation: true,
			Source:               "cid-twice",
		})
		assertImporterRowRefusal(t, err, 2, twice)
		assertNothingLanded(t, twice)
		assertImporterCount(t, ctx, fixture, "comments under the id named twice",
			"SELECT COUNT(*) FROM comments WHERE id = ?", []any{twiceID}, 0)
	})
}

// RunImporterHandsBackOnlyTheRowsThatLanded pins what an import does to the
// rows it is HANDED. A batch that lands hands its normalization back on them
// — an id-less row carries the id it was minted, which is how the proxied
// `bd import` report names it. A batch that does not land leaves every row
// exactly as sent: no minted id, no defaulted timestamp, no content hash.
//
// THE SECOND HALF IS WHAT MAKES THE WHOLE-ATTEMPT REPLAY SAFE. Every accessor
// replays a transaction that lost a serialization race or a deadlock, and a
// replay is just another attempt after a rolled-back one. An attempt that
// normalized the caller's rows in place would hand the replay the id the
// rolled-back attempt minted — no longer reserved, since the counter or the
// collision check that picked it rolled back too — and the replay would
// upsert over whatever row took that id in between. A rolled-back attempt
// that leaves no trace on the rows is that same promise, observable without
// staging a race: the dry run below runs the whole engine, mints the id and
// rolls back; the two refusals roll back before and after the engine minted.
func RunImporterHandsBackOnlyTheRowsThatLanded(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	wisp := fixture.IssuePrefix + "-improws-wisp"
	title := fixture.IssuePrefix + " improws id-less row"
	seed := importerIssue(wisp, "holds its id on the wisp plane")
	seed.Ephemeral = true
	runImporterBatch(t, ctx, fixture, "rows-seed", seed)

	idless := &types.Issue{Title: title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	assertAsSent := func(when string) {
		t.Helper()
		if idless.ID != "" || !idless.CreatedAt.IsZero() || !idless.UpdatedAt.IsZero() || idless.ContentHash != "" {
			t.Errorf("after %s the id-less row reads id=%q created_at=%s content_hash=%q, want it exactly as sent: a batch that did not land must leave no minted id or normalization on the caller's rows, or a replay of the same rows upserts under an id a rolled-back attempt minted",
				when, idless.ID, idless.CreatedAt, idless.ContentHash)
		}
		assertImporterCount(t, ctx, fixture, "issues titled like the id-less row after "+when,
			"SELECT COUNT(*) FROM issues WHERE title = ?", []any{title}, 0)
	}

	// Refused before the engine runs: the second row carries no status any
	// workspace has.
	bad := importerIssue(fixture.IssuePrefix+"-improws-bad", "refused on its content")
	bad.Status = types.Status("improws-not-a-status")
	if _, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{idless, bad},
		SkipPrefixValidation: true,
		Source:               "rows-refused",
	}); err == nil {
		t.Fatal("ImportBatch accepted a batch carrying a row with an unknown status")
	}
	assertAsSent("a refusal decided before any write")

	// Refused on a stored row the batch READS before the engine runs: a
	// durable row on an id the wisp plane holds is refused unless the batch
	// is ConflictSkip (RunImporterAttributesACrossPlaneCollisionByIndex). The
	// dry run below is the attempt that minted and wrote, then rolled back.
	clash := importerIssue(wisp, "a durable row on the wisp's id")
	if _, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{idless, clash},
		SkipPrefixValidation: true,
		Source:               "rows-clash",
	}); err == nil {
		t.Fatalf("ImportBatch accepted a durable row on %s, an id the wisp plane holds; outside ConflictSkip that collision refuses the batch", wisp)
	}
	assertAsSent("a cross-plane refusal")

	if _, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{idless},
		SkipPrefixValidation: true,
		DryRun:               true,
		Source:               "rows-dry",
	}); err != nil {
		t.Fatalf("dry-run ImportBatch: %v", err)
	}
	assertAsSent("a dry run")

	runImporterBatchWith(t, ctx, fixture, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               []*types.Issue{idless},
		SkipPrefixValidation: true,
		Source:               "rows-landed",
	})
	if idless.ID == "" || idless.CreatedAt.IsZero() {
		t.Fatalf("after a batch that landed the id-less row reads id=%q created_at=%s, want the id it was minted and its normalized timestamps handed back",
			idless.ID, idless.CreatedAt)
	}
	assertImporterRowCount(t, ctx, fixture, "issues", idless.ID, 1)
	assertImporterScalar(t, ctx, fixture, "title of the landed id-less row", idless.ID, title)
}

func assertImporterRowRefusal(t *testing.T, err error, index int, id string) {
	t.Helper()
	if err == nil {
		t.Fatalf("ImportBatch accepted a batch whose row %d it must refuse", index)
	}
	var rowErr *publicops.ImportRowError
	if !errors.As(err, &rowErr) {
		t.Fatalf("ImportBatch error %v (%T) is not an *ImportRowError: a caller cannot tell which row was refused", err, err)
	}
	if rowErr.Index != index || rowErr.IssueID != id {
		t.Errorf("ImportRowError names row %d (%q), want row %d (%q)", rowErr.Index, rowErr.IssueID, index, id)
	}
	if !errors.Is(err, publicops.ErrValidation) {
		t.Errorf("ImportBatch error %v does not match ErrValidation", err)
	}
	if rowErr.Err == nil || rowErr.Error() != rowErr.Err.Error() {
		t.Errorf("ImportRowError.Error() = %q, want the wrapped refusal's text verbatim", rowErr.Error())
	}
}

// importerHistory reads the history entry count, or -1 on a backend with no
// commit graph (so before/after comparisons trivially agree).
func importerHistory(t *testing.T, ctx context.Context, fixture ImporterFixture) int {
	t.Helper()
	if fixture.CountHistory == nil {
		return -1
	}
	n, err := fixture.CountHistory(ctx)
	if err != nil {
		t.Fatalf("count history: %v", err)
	}
	return n
}

// assertImporterCount runs a COUNT(*) query and asserts its answer.
func assertImporterCount(t *testing.T, ctx context.Context, fixture ImporterFixture, what, query string, args []any, want int) {
	t.Helper()
	var got int
	if err := fixture.QueryScalar(ctx, query, args, &got); err != nil {
		t.Fatalf("count %s: %v", what, err)
	}
	if got != want {
		t.Errorf("%s = %d, want %d", what, got, want)
	}
}

// runImporterBatchWith runs one explicit request, failing the test on an error.
func runImporterBatchWith(t *testing.T, ctx context.Context, fixture ImporterFixture, request publicops.ImportBatchRequest) publicops.ImportBatchResult {
	t.Helper()
	result, err := fixture.Importer.ImportBatch(ctx, request)
	if err != nil {
		t.Fatalf("ImportBatch(%s, %d issues): %v", request.Source, len(request.Issues), err)
	}
	return result
}

// runImporterBatch imports issues under the option set `bd import` actually
// sends (cmd/bd/import_proxied_server.go): stale rows rejected in the
// transaction, and an explicit import admitting ids outside the workspace's
// configured prefix. It fails the test on an error, because every case here is
// about a batch that LANDS — the refusals belong to BatchCreator.
func runImporterBatch(t *testing.T, ctx context.Context, fixture ImporterFixture, source string, issues ...*types.Issue) publicops.ImportBatchResult {
	t.Helper()
	result, err := fixture.Importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                "importer",
		Issues:               issues,
		SkipPrefixValidation: true,
		Source:               source,
	})
	if err != nil {
		t.Fatalf("ImportBatch(%s, %d issues): %v", source, len(issues), err)
	}
	return result
}

// importerIssue is one import row with an EXPLICIT id: an import always names
// the rows it carries, because it is replaying a snapshot rather than minting
// work.
func importerIssue(id, title string) *types.Issue {
	return &types.Issue{ID: id, Title: title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
}

// importerIssueAt is importerIssue carrying the timestamps a snapshot was
// exported with, which is what the stale guard compares.
func importerIssueAt(id, title string, stamp time.Time) *types.Issue {
	issue := importerIssue(id, title)
	issue.CreatedAt = stamp
	issue.UpdatedAt = stamp
	return issue
}

// assertImporterSkipped asserts the WHOLE skip report, in order, by the two
// fields that identify an edge. It is an equality rather than a search: a
// report is what justifies a silent drop, so extra entries (a report that
// names an edge the batch actually wrote) and repeated ones (a report that
// never deduplicated) are both failures, and neither is visible to a scan that
// stops at its first match.
//
// The Reason is checked for PRESENCE only. It is prose the role documents as
// "missing, invalid, or would form a disallowed edge" without fixing the
// wording, so pinning a string would freeze a message rather than a promise —
// but an empty one leaves a caller with a drop it cannot act on.
func assertImporterSkipped(t *testing.T, result publicops.ImportBatchResult, want []publicops.SkippedDependency) {
	t.Helper()
	if len(result.SkippedDependencies) != len(want) {
		t.Fatalf("SkippedDependencies = %+v, want exactly %d entry/entries %+v: the report is the whole reason a dropped edge is not data loss, so a missing entry hides one and a repeated entry is the deduplication clause failing",
			result.SkippedDependencies, len(want), want)
	}
	for i, got := range result.SkippedDependencies {
		if got.IssueID != want[i].IssueID || got.DependsOnID != want[i].DependsOnID {
			t.Errorf("SkippedDependencies[%d] names %s -> %s, want %s -> %s",
				i, got.IssueID, got.DependsOnID, want[i].IssueID, want[i].DependsOnID)
		}
		if got.Reason == "" {
			t.Errorf("SkippedDependencies[%d] (%s -> %s) carries no reason; a caller told only that an edge went missing cannot act on it",
				i, got.IssueID, got.DependsOnID)
		}
	}
}

// assertImporterRowCount asserts how many rows of a plane carry an id.
func assertImporterRowCount(t *testing.T, ctx context.Context, fixture ImporterFixture, table, id string, want int) {
	t.Helper()
	var got int
	//nolint:gosec // G201: table is one of the contract's two hardcoded names.
	query := "SELECT COUNT(*) FROM " + table + " WHERE id = ?"
	if err := fixture.QueryScalar(ctx, query, []any{id}, &got); err != nil {
		t.Fatalf("count %s rows for %s: %v", table, id, err)
	}
	if got != want {
		t.Errorf("%s rows for %s = %d, want %d", table, id, got, want)
	}
}

// importerEdgeCount counts the stored edges from source to target across BOTH
// dependency tables and all three target columns. A dropped edge is dropped on
// every plane, so the cases that expect zero want zero everywhere, and a
// per-table count could report one while the row sat in the other. WHICH of the
// six cells a row landed in is a placement detail the cases that care about it
// assert through assertImporterPlaneEdgeCount instead.
func importerEdgeCount(t *testing.T, ctx context.Context, fixture ImporterFixture, source, target string) int {
	t.Helper()
	var got int
	const query = `SELECT
		(SELECT COUNT(*) FROM dependencies WHERE issue_id = ?
			AND (depends_on_issue_id = ? OR depends_on_wisp_id = ? OR depends_on_external = ?)) +
		(SELECT COUNT(*) FROM wisp_dependencies WHERE issue_id = ?
			AND (depends_on_issue_id = ? OR depends_on_wisp_id = ? OR depends_on_external = ?))`
	args := []any{source, target, target, target, source, target, target, target}
	if err := fixture.QueryScalar(ctx, query, args, &got); err != nil {
		t.Fatalf("count edges %s -> %s: %v", source, target, err)
	}
	return got
}

func assertImporterEdgeCount(t *testing.T, ctx context.Context, fixture ImporterFixture, source, target string, want int) {
	t.Helper()
	if got := importerEdgeCount(t, ctx, fixture, source, target); got != want {
		t.Errorf("edges %s -> %s = %d, want %d", source, target, got, want)
	}
}

// assertImporterPlaneEdgeCount pins WHERE an edge landed: one table and one
// target column, the way RunImporterWiresTheCrossPlaneEdgeBetweenItsRows
// documents its claim. importerEdgeCount deliberately sums both planes, which
// is right for "dropped everywhere" and wrong for "wired in the right place":
// an edge written to the other plane's table, or under the wrong target
// column, counts as one there too. ONE CALL PINS ONE CELL, so the cross-plane
// case asserts the expected cell holds exactly one row and the mirror cell of
// the other plane holds none, and keeps importerEdgeCount's summed total
// alongside them — a duplicate under one of the four cells neither call names
// is invisible to this helper and is exactly what the sum still catches.
func assertImporterPlaneEdgeCount(t *testing.T, ctx context.Context, fixture ImporterFixture, table, column, source, target string, want int) {
	t.Helper()
	//nolint:gosec // G201: table and column are hardcoded names from this contract's call sites.
	query := "SELECT COUNT(*) FROM " + table + " WHERE issue_id = ? AND " + column + " = ?"
	var got int
	if err := fixture.QueryScalar(ctx, query, []any{source, target}, &got); err != nil {
		t.Fatalf("count %s.%s edges %s -> %s: %v", table, column, source, target, err)
	}
	if got != want {
		t.Errorf("%s.%s rows %s -> %s = %d, want %d", table, column, source, target, got, want)
	}
}

// assertImporterScalar asserts one stored column of one durable row.
func assertImporterScalar(t *testing.T, ctx context.Context, fixture ImporterFixture, what, id, want string) {
	t.Helper()
	var got string
	if err := fixture.QueryScalar(ctx, "SELECT title FROM issues WHERE id = ?", []any{id}, &got); err != nil {
		t.Fatalf("read %s of %s: %v", what, id, err)
	}
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// readImporterUpdatedAt reads the column the stale guard compares, so a case
// can prove its anchor really is older or newer than the row it is about to
// send rather than assume it.
func readImporterUpdatedAt(t *testing.T, ctx context.Context, fixture ImporterFixture, id string) time.Time {
	t.Helper()
	var stamp time.Time
	if err := fixture.QueryScalar(ctx, "SELECT updated_at FROM issues WHERE id = ?", []any{id}, &stamp); err != nil {
		t.Fatalf("read updated_at of %s: %v", id, err)
	}
	return stamp.UTC()
}

// RunImporterAllowStaleRewritesAnOlderRow pins ImportBatchRequest.AllowStale,
// the half of the stale guard RunImporterRejectsAStaleRowAndNamesIt leaves
// out: with it set, a row OLDER than the stored one rewrites it, is counted in
// Created and is not named in StaleRejectedIDs; the same row without it is
// rejected and named. Both arms run on one anchor, so a leg that ignored the
// flag (always rejecting, or always rewriting) fails one of them.
func RunImporterAllowStaleRewritesAnOlderRow(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	id := fixture.IssuePrefix + "-impallowstale"
	newer := time.Date(2024, time.June, 1, 12, 0, 0, 0, time.UTC)
	older := time.Date(2023, time.June, 1, 12, 0, 0, 0, time.UTC)
	runImporterBatch(t, ctx, fixture, "allow-stale-seed", importerIssueAt(id, "stored, newer", newer))

	rejected := runImporterBatchWith(t, ctx, fixture, publicops.ImportBatchRequest{
		Actor: "importer", Issues: []*types.Issue{importerIssueAt(id, "older, guarded", older)},
		SkipPrefixValidation: true, Source: "allow-stale-off",
	})
	if len(rejected.StaleRejectedIDs) != 1 || rejected.StaleRejectedIDs[0] != id || rejected.Created != 0 {
		t.Errorf("without AllowStale: result %+v, want %s rejected and named, Created 0", rejected, id)
	}
	assertImporterScalar(t, ctx, fixture, "title after the guarded older row", id, "stored, newer")

	allowed := runImporterBatchWith(t, ctx, fixture, publicops.ImportBatchRequest{
		Actor: "importer", Issues: []*types.Issue{importerIssueAt(id, "older, allowed", older)},
		SkipPrefixValidation: true, AllowStale: true, Source: "allow-stale-on",
	})
	if len(allowed.StaleRejectedIDs) != 0 || allowed.Created != 1 {
		t.Errorf("with AllowStale: result %+v, want no stale rejection and Created 1", allowed)
	}
	assertImporterScalar(t, ctx, fixture, "title after the allowed older row", id, "older, allowed")
}

// RunImporterDryRunRollsBackEveryTable widens the DryRun promise to every
// table an import can touch. One dry run carrying a new durable row (label,
// comment, edge), a new wisp (label, comment), a newer rewrite of a stored
// row, a memory record and a prefix sync must leave every table count, the
// stored prefix, the rewritten row's title, the working set and the history
// exactly as they were, and report what would have landed; the same request
// applied for real must move them, which proves the reads can see a write. A
// reading a backend does not have (a table its schema lacks) is compared as
// its error text, which a dry run cannot change either.
func RunImporterDryRunRollsBackEveryTable(t *testing.T, ctx context.Context, fixture ImporterFixture) {
	t.Helper()
	p := fixture.IssuePrefix
	anchor := p + "-impdryall-anchor"
	y2022 := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	y2023 := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	runImporterBatch(t, ctx, fixture, "dry-all-seed", importerIssueAt(anchor, "anchor original", y2022))

	queries := []string{
		"SELECT COUNT(*) FROM issues", "SELECT COUNT(*) FROM wisps",
		"SELECT COUNT(*) FROM labels", "SELECT COUNT(*) FROM wisp_labels",
		"SELECT COUNT(*) FROM comments", "SELECT COUNT(*) FROM wisp_comments",
		"SELECT COUNT(*) FROM dependencies", "SELECT COUNT(*) FROM wisp_dependencies",
		"SELECT COUNT(*) FROM events", "SELECT COUNT(*) FROM wisp_events",
		"SELECT COUNT(*) FROM config",
		"SELECT COALESCE(MAX(value), '') FROM config WHERE `key` = 'issue_prefix'",
		"SELECT COUNT(*) FROM dolt_status",
		"SELECT title FROM issues WHERE id = '" + anchor + "'",
	}
	snapshot := func() map[string]string {
		out := map[string]string{}
		for _, q := range queries {
			var s string
			if err := fixture.QueryScalar(ctx, q, nil, &s); err != nil {
				out[q] = "ERR " + err.Error()
				continue
			}
			out[q] = s
		}
		if fixture.CountHistory != nil {
			n, err := fixture.CountHistory(ctx)
			out["history"] = fmt.Sprint(n, err)
		}
		return out
	}
	request := func(dry bool) publicops.ImportBatchRequest {
		newRow := importerIssueAt(p+"-impdryall-new", "new durable", y2023)
		newRow.Labels = []string{"dry-all-l"}
		newRow.Comments = []*types.Comment{{ID: p + "-dryall-c1", Author: "importer", Text: "durable comment", CreatedAt: y2023}}
		newRow.Dependencies = []*types.Dependency{{IssueID: newRow.ID, DependsOnID: anchor, Type: types.DepBlocks}}
		wisp := importerIssueAt(p+"-impdryall-wisp", "new wisp", y2023)
		wisp.Ephemeral = true
		wisp.Labels = []string{"dry-all-wl"}
		wisp.Comments = []*types.Comment{{ID: p + "-dryall-c2", Author: "importer", Text: "wisp comment", CreatedAt: y2023}}
		rewrite := importerIssueAt(anchor, "anchor rewritten", y2023)
		rewrite.Labels = []string{"dry-all-al"}
		return publicops.ImportBatchRequest{
			Actor: "importer", Issues: []*types.Issue{newRow, wisp, rewrite},
			Memories:        []publicops.ImportMemory{{Key: "kv.memory." + p + "-dry-all", Value: "x"}},
			SyncIssuePrefix: p + "dryall", SkipPrefixValidation: true, DryRun: dry, Source: "dry-all",
		}
	}

	before := snapshot()
	dry := request(true)
	result := runImporterBatchWith(t, ctx, fixture, dry)
	if result.Created != 3 || result.MemoriesImported != 1 || !result.PrefixSynced {
		t.Errorf("dry run result = %+v, want Created 3, MemoriesImported 1, PrefixSynced", result)
	}
	if dry.Issues[0].ContentHash != "" {
		t.Errorf("the dry run normalized the caller's row (content hash %q); a dry run leaves rows as sent", dry.Issues[0].ContentHash)
	}
	after := snapshot()
	keys := append(append([]string(nil), queries...), "history")
	for _, k := range keys {
		if after[k] != before[k] {
			t.Errorf("the dry run changed %q: %s -> %s", k, before[k], after[k])
		}
	}

	runImporterBatchWith(t, ctx, fixture, request(false))
	landed := snapshot()
	moved := 0
	for _, k := range keys {
		if landed[k] != before[k] {
			moved++
		}
	}
	if moved < 8 {
		t.Errorf("the real run moved only %d of %d readings; these reads cannot see a write, so the dry-run half proves nothing", moved, len(keys))
	}
}
