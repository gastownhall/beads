package issueops

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	publicops "github.com/steveyegge/beads/issueops"
)

// deleteBatchSize controls the maximum number of IDs per IN-clause query
// for delete operations. Kept small to avoid large IN-clause queries.
const deleteBatchSize = 50

// maxRecursiveResults is the safety limit for the total number of issues
// discovered during recursive dependent traversal.
const maxRecursiveResults = 10000

// DeleteIssueResult holds the result of a DeleteIssueInTxWithResult call.
type DeleteIssueResult struct {
	// IssueRowsChanged reports whether this delete changed a durable issues
	// row: the deleted row itself, or a dependent whose is_blocked the delete
	// recomputed. A wisp delete changes one only through the recompute.
	IssueRowsChanged bool
	// ChangedTables names the counter tables the delete wrote to keep the
	// removed row's child suffix reserved under its surviving parent
	// (GH#4750). A wisp child of a durable parent writes child_counters, which
	// a wisp delete's own staging set does not name.
	ChangedTables map[string]bool
}

// DeleteIssueInTx removes one row and everything that hangs off it, journaling
// the delete, its edge removals and the derived is_blocked updates of the
// dependents it unblocks to actor. Callers with a request behind them pass its
// actor; the actorless storage surfaces (storage.DeleteIssue, Tx.DeleteIssue)
// pass NoRequestActor — see the 0066 contract in journal.go — and are listed
// in derivedActorSystemCallers (journal_completeness_test.go).
func DeleteIssueInTx(ctx context.Context, tx *sql.Tx, id string, actor string) error {
	_, err := DeleteIssueInTxWithResult(ctx, tx, id, actor)
	return err
}

// DeleteIssueInTxWithResult is DeleteIssueInTx reporting whether the delete
// changed a durable issues row, so a caller that stages tables for a Dolt
// commit can stage `issues` when deleting a wisp unblocked a durable dependent
// (GH#6647).
//
//nolint:gosec // G201: table names come from WispTableRouting (hardcoded constants)
func DeleteIssueInTxWithResult(ctx context.Context, tx *sql.Tx, id string, actor string) (DeleteIssueResult, error) {
	isWisp := IsActiveWispInTx(ctx, tx, id)

	var deletedIssues, deletedWisps []string
	if isWisp {
		deletedWisps = []string{id}
	} else {
		deletedIssues = []string{id}
	}
	affectedIssues, affectedWisps, aerr := AffectedByDeletionInTx(ctx, tx, deletedIssues, deletedWisps)
	if aerr != nil {
		return DeleteIssueResult{}, fmt.Errorf("affected by delete for %s: %w", id, aerr)
	}

	// Edges are journaled before the rows go, while their source snapshots can
	// still be read.
	if err := RecordDependencyRemovalsForIssuesInTx(ctx, tx, []string{id}, actor); err != nil {
		return DeleteIssueResult{}, fmt.Errorf("journal dependency removals for %s: %w", id, err)
	}
	if err := ClearLifecycleGuardsInTx(ctx, tx, []string{id}); err != nil {
		return DeleteIssueResult{}, err
	}
	// GH#4750: the removed row's suffix stays used under its parent, so the
	// next generated child never re-mints it.
	changedTables, err := ReserveChildSuffixesInTx(ctx, tx, []string{id}, map[string]bool{id: true})
	if err != nil {
		return DeleteIssueResult{}, fmt.Errorf("delete %s: reserve child suffix: %w", id, err)
	}
	if err := deleteIssueRowInTx(ctx, tx, id, isWisp, actor); err != nil {
		return DeleteIssueResult{}, err
	}

	recompute, err := RecomputeIsBlockedInTxWithResult(ctx, tx, affectedIssues, affectedWisps, actor)
	if err != nil {
		return DeleteIssueResult{}, fmt.Errorf("recompute is_blocked after delete for %s: %w", id, err)
	}
	NoteDeleteBlockedRecheck(tx, []string{id}, "", actor, affectedIssues, affectedWisps)

	return DeleteIssueResult{IssueRowsChanged: !isWisp || recompute.IssueRowsChanged, ChangedTables: changedTables}, nil
}

//nolint:gosec // G201: table names come from WispTableRouting (hardcoded constants)
func deleteIssueRowInTx(ctx context.Context, tx *sql.Tx, id string, isWisp bool, actor string) error {
	issueTable, _, _, _ := WispTableRouting(isWisp)
	result, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE id = ?", issueTable), id)
	if err != nil {
		return fmt.Errorf("delete issue from %s: %w", issueTable, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}
	if rows == 0 {
		// Wrap the sentinel so callers can errors.Is(..., storage.ErrNotFound),
		// matching GetIssue/UpdateIssue. The storage conformance suite asserts
		// this parity across not-found paths.
		return fmt.Errorf("%w: issue %s", storage.ErrNotFound, id)
	}
	// Journal the delete in the same transaction. This worker backs single
	// deletes (DeleteIssueInTx) and the per-wisp branch of the bulk delete
	// (DeleteResolvedSetInTx); the bulk regular-issue branch journals its own
	// ids directly. The rows==0 return above is what keeps this
	// actually-deleted-only.
	if err := RecordDeleteInTx(ctx, tx, id, actor); err != nil {
		return err
	}
	if isWisp {
		// The callers that stage tables stage dependencies for any wisp
		// delete (DeleteCascadeTables, the deleter's swept tables), so
		// whether a durable edge went is not needed here.
		if _, err := DeleteWispFromDependenciesInTx(ctx, tx, id); err != nil {
			return err
		}
		if err := DeleteWispAuxRowsInTx(ctx, tx, []string{id}); err != nil {
			return err
		}
	} else if err := DeleteLeaseInTx(ctx, tx, id); err != nil {
		// A deleted issue holds no lease.
		return err
	}
	return nil
}

// wispAuxCascadeTables lists the wisp auxiliary tables a wisp delete must also
// clean up, mirroring internal/storage/schema/cli_migrations.go:300-315.
// wisp_child_counters is keyed on parent_id (a wisp can be a parent whose
// children hold the counter row); the other three are keyed on issue_id.
// Some deployed stores enforce this via FK ON DELETE CASCADE and some do not
// (be-zdqyl: the migration adding those FKs was never promoted out of
// migrations/ignored/), so the delete paths must not rely on the database to
// do it for them. wisp_dependencies is cleaned by DeleteWisp(s)FromDependenciesInTx.
var wispAuxCascadeTables = []struct{ table, column string }{
	{"wisp_labels", "issue_id"},
	{"wisp_events", "issue_id"},
	{"wisp_comments", "issue_id"},
	{"wisp_child_counters", "parent_id"},
}

// DeleteWispAuxRowsInTx removes every row the given wisp ids own across
// wispAuxCascadeTables. Shared by every wisp delete path (the DoltStore wisp
// GC paths and deleteIssueRowInTx) so the table set cannot drift between them.
func DeleteWispAuxRowsInTx(ctx context.Context, tx *sql.Tx, wispIDs []string) error {
	if len(wispIDs) == 0 {
		return nil
	}
	inClause, args := buildSQLInClause(wispIDs)
	for _, aux := range wispAuxCascadeTables {
		//nolint:gosec // G201: aux.table/aux.column come from the fixed wispAuxCascadeTables literal; inClause contains only ? placeholders
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)", aux.table, aux.column, inClause),
			args...); err != nil {
			return fmt.Errorf("delete wisp aux rows from %s: %w", aux.table, err)
		}
	}
	return nil
}

// DeletionSet is the EXACT set of rows one delete removes, split by the plane
// each row lives in.
//
// IT EXISTS BECAUSE THE SET USED TO BE COMPUTED TWICE, from different roots, so
// `bd delete <wisp> --cascade` left a durable row reachable only through that
// wisp alive and then rewrote its neighbors' text to say `[deleted:<id>]` about
// it. The neighborhood read, the deletion and the reference rewrite all take
// THIS value.
type DeletionSet struct {
	// WispIDs and RegularIDs partition All by plane. The two tiers are deleted
	// through different tables and their associated rows counted from
	// different ones, so the split is carried rather than recomputed.
	WispIDs    []string
	RegularIDs []string
	// All is the whole set in one slice — what a caller scopes a neighborhood
	// read or a citation rewrite to, and what nothing else may recompute.
	All []string
}

// ResolveDeletionSetInTx decides WHICH rows a delete removes: the named ids,
// plus — under cascade — their parent-child descendants, transitively, in
// BOTH planes (see FindCascadeClosureInTx).
//
// THE CASCADE IS ROOTED AT EVERY NAMED ID, WISPS INCLUDED. Rooting it at the
// durable half is what made `bd wisp gc` (which hardcodes cascade) silently
// under-delete. It does not read the caller's slice destructively either: the
// non-cascade set is a copy, because DeleteRequest promises IDs is never
// sorted in place.
func ResolveDeletionSetInTx(ctx context.Context, tx DBTX, ids []string, cascade bool) (DeletionSet, error) {
	all := append([]string(nil), ids...)
	if cascade {
		closure, err := FindCascadeClosureInTx(ctx, tx, ids)
		if err != nil {
			return DeletionSet{}, fmt.Errorf("expand cascade: %w", err)
		}
		all = workapi.SortedDeleteIDs(closure)
	}
	if len(all) == 0 {
		return DeletionSet{}, nil
	}
	wispIDs, regularIDs, err := PartitionWispIDsInTx(ctx, tx, all)
	if err != nil {
		return DeletionSet{}, fmt.Errorf("partition delete ids: %w", err)
	}
	return DeletionSet{WispIDs: wispIDs, RegularIDs: regularIDs, All: all}, nil
}

func DeleteIssuesInTx(ctx context.Context, tx *sql.Tx, ids []string, cascade bool, force bool, dryRun bool, actor string) (*types.DeleteIssuesResult, error) {
	return DeleteIssuesBesideWispsInTx(ctx, tx, ids, nil, cascade, force, dryRun, actor)
}

// DeleteIssuesBesideWispsInTx is DeleteIssuesInTx for the server-backed store,
// which peels a request's wisps off and deletes them itself, in batches of
// their own, before it calls this with the rest (dolt/issues.go deleteIssues).
// peeledWisps are those wisps. They are still part of the request, so the
// dependents guard does not count one of them as a dependent left behind, as
// on the embedded store, which passes every id in ids. A real delete has
// already removed them and their dependency rows, so there they change
// nothing. A dry run has removed nothing: without them, its guard would refuse
// a request whose own wisps depend on one of its issues, which the real
// delete takes.
func DeleteIssuesBesideWispsInTx(ctx context.Context, tx *sql.Tx, ids, peeledWisps []string, cascade bool, force bool, dryRun bool, actor string) (*types.DeleteIssuesResult, error) {
	if len(ids) == 0 {
		return &types.DeleteIssuesResult{}, nil
	}

	set, err := ResolveDeletionSetInTx(ctx, tx, ids, cascade)
	if err != nil {
		return nil, err
	}

	var orphaned []string
	if !cascade {
		// The guard here is the STORAGE SEAM's, and it stays durable-only: the
		// server-backed store peels wisps off before it ever reaches this
		// function (dolt/issues.go DeleteIssues), so widening it would make the
		// embedded store refuse where the server-backed one cannot. The ROLE's
		// guard, which does cover both planes, is in DeleteInTx.
		idSet := make(map[string]bool, len(ids)+len(peeledWisps))
		for _, id := range ids {
			idSet[id] = true
		}
		for _, id := range peeledWisps {
			idSet[id] = true
		}
		// One scan of the dependency planes answers both modes: the guard needs
		// to know WHICH id is blocked, and the forced path needs the union of
		// what it orphans.
		external, err := ExternalDependentsBySourceInTx(ctx, tx, set.RegularIDs, idSet)
		if err != nil {
			return nil, fmt.Errorf("get dependents: %w", err)
		}
		if !force {
			for _, id := range set.RegularIDs {
				if deps := external[id]; len(deps) > 0 {
					return &types.DeleteIssuesResult{OrphanedIssues: deps},
						&publicops.DependentsOutsideRequestError{IssueID: id, Dependents: deps}
				}
			}
		} else {
			orphaned = orphanedIDs(external)
		}
	} else {
		// A containment-only cascade (GH#6301) leaves the rows joined to the
		// tree by any other edge behind, and reports them as DeleteInTx does:
		// against the whole deletion set, so a dependent of a cascade-deleted
		// descendant is named too.
		idSet := make(map[string]bool, len(set.All)+len(peeledWisps))
		for _, id := range set.All {
			idSet[id] = true
		}
		for _, id := range peeledWisps {
			idSet[id] = true
		}
		external, err := ExternalDependentsBySourceInTx(ctx, tx, set.All, idSet)
		if err != nil {
			return nil, fmt.Errorf("get dependents: %w", err)
		}
		orphaned = orphanedIDs(external)
	}

	result, err := DeleteResolvedSetInTx(ctx, tx, set, dryRun, actor)
	if err != nil {
		return nil, err
	}
	result.OrphanedIssues = orphaned
	return result, nil
}

// DeleteResolvedSetInTx deletes EXACTLY set — no expansion, no re-partition,
// no guard — and reports the associated rows that went with it.
//
// It is split out of DeleteIssuesInTx so the role body can read the
// neighborhood BEFORE the delete and rewrite it AFTER against the SAME
// DeletionSet the delete was handed.
//
// EVERY ROW IT JOURNALS — the deletes and the cascade edge removals alike —
// carries actor, the identity whose request resolved this set. That includes
// the rows the cascade pulled in and not just the named ids: the reference
// rewrite already attributes its `update` rows the same way, and a consumer
// reading `”` on a cascade row would take it for a system write.
//
//nolint:gosec // G201: inClause contains only ? placeholders
func DeleteResolvedSetInTx(ctx context.Context, tx *sql.Tx, set DeletionSet, dryRun bool, actor string) (*types.DeleteIssuesResult, error) {
	result := &types.DeleteIssuesResult{}
	if len(set.All) == 0 {
		return result, nil
	}

	deletedSet := make(map[string]bool, len(set.All))
	for _, id := range set.All {
		deletedSet[id] = true
	}

	var depsCount, labelsCount, eventsCount int
	var err error
	if depsCount, err = CountRowsForIssueIDsInTx(ctx, tx, "dependencies", set.RegularIDs); err != nil {
		return nil, fmt.Errorf("count dependencies: %w", err)
	}
	wispDepsCount, err := CountRowsForIssueIDsInTx(ctx, tx, "wisp_dependencies", set.WispIDs)
	if err != nil {
		return nil, fmt.Errorf("count wisp dependencies: %w", err)
	}
	depsCount += wispDepsCount

	if labelsCount, err = CountRowsForIssueIDsInTx(ctx, tx, "labels", set.RegularIDs); err != nil {
		return nil, fmt.Errorf("count labels: %w", err)
	}
	wispLabelsCount, err := CountRowsForIssueIDsInTx(ctx, tx, "wisp_labels", set.WispIDs)
	if err != nil {
		return nil, fmt.Errorf("count wisp labels: %w", err)
	}
	labelsCount += wispLabelsCount

	if eventsCount, err = CountRowsForIssueIDsInTx(ctx, tx, "events", set.RegularIDs); err != nil {
		return nil, fmt.Errorf("count events: %w", err)
	}
	wispEventsCount, err := CountRowsForIssueIDsInTx(ctx, tx, "wisp_events", set.WispIDs)
	if err != nil {
		return nil, fmt.Errorf("count wisp events: %w", err)
	}
	eventsCount += wispEventsCount

	for i := 0; i < len(set.All); i += deleteBatchSize {
		end := i + deleteBatchSize
		if end > len(set.All) {
			end = len(set.All)
		}
		batch := set.All[i:end]
		batchInClause, batchArgs := buildSQLInClause(batch)

		for _, depTable := range []string{"dependencies", "wisp_dependencies"} {
			rows, err := tx.QueryContext(ctx,
				fmt.Sprintf(`SELECT issue_id FROM %s WHERE %s`, depTable, depTargetIn("", batchInClause)),
				batchArgs...)
			if err != nil {
				if optionalBlockedTable(depTable) && isTableNotExistError(err) {
					continue
				}
				return nil, fmt.Errorf("count inbound dependencies from %s: %w", depTable, err)
			}
			for rows.Next() {
				var issID string
				if err := rows.Scan(&issID); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan inbound dependency: %w", err)
				}
				if !deletedSet[issID] {
					depsCount++
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("iterate inbound dependencies from %s: %w", depTable, err)
			}
		}
	}

	result.DependenciesCount = depsCount
	result.LabelsCount = labelsCount
	result.EventsCount = eventsCount
	result.DeletedCount = len(set.RegularIDs) + len(set.WispIDs)

	if dryRun {
		return result, nil
	}

	affectedIssues, affectedWisps, aerr := AffectedByDeletionInTx(ctx, tx, set.RegularIDs, set.WispIDs)
	if aerr != nil {
		return nil, fmt.Errorf("affected by batch delete: %w", aerr)
	}

	// Resolve WHICH regular ids this delete actually removes before the batched
	// DELETE runs: afterwards the rows are gone, and RowsAffected reports a
	// count, not a set. A journal record for an id that was already absent would
	// tell a consumer to drop a bead this transaction never touched.
	journaledDeletes, err := journalableDeletesInTx(ctx, tx, "issues", set.RegularIDs)
	if err != nil {
		return nil, err
	}
	if err := ClearLifecycleGuardsInTx(ctx, tx, set.All); err != nil {
		return nil, err
	}
	// GH#4750: every removed row's suffix stays used under its surviving
	// parent; a parent removed in the same set keeps no counter to raise.
	// Callers stage child_counters with the delete (the server bulk delete's
	// table list, the sweepers' swept tables).
	if _, err := ReserveChildSuffixesInTx(ctx, tx, set.All, deletedSet); err != nil {
		return nil, fmt.Errorf("batch delete: reserve child suffixes: %w", err)
	}
	// Edges are journaled before the rows go, while their source snapshots can
	// still be read.
	if err := RecordDependencyRemovalsForIssuesInTx(ctx, tx, set.All, actor); err != nil {
		return nil, fmt.Errorf("journal dependency removals for batch delete: %w", err)
	}

	for _, id := range set.WispIDs {
		if err := deleteIssueRowInTx(ctx, tx, id, true, actor); err != nil {
			return nil, fmt.Errorf("delete wisp %s: %w", id, err)
		}
	}

	totalRegularsDeleted := 0
	for i := 0; i < len(set.RegularIDs); i += deleteBatchSize {
		end := i + deleteBatchSize
		if end > len(set.RegularIDs) {
			end = len(set.RegularIDs)
		}
		batch := set.RegularIDs[i:end]
		batchInClause, batchArgs := buildSQLInClause(batch)

		deleteResult, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM issues WHERE id IN (%s)`, batchInClause),
			batchArgs...)
		if err != nil {
			return nil, fmt.Errorf("delete issues: %w", err)
		}
		rowsAffected, _ := deleteResult.RowsAffected()
		totalRegularsDeleted += int(rowsAffected)

		// Deleted issues hold no leases.
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM leases WHERE issue_id IN (%s)`, batchInClause),
			batchArgs...); err != nil {
			return nil, fmt.Errorf("delete leases: %w", err)
		}
	}
	result.DeletedCount = totalRegularsDeleted + len(set.WispIDs)

	// Journal every regular issue this bulk/cascade delete removed. Wisps went
	// through deleteIssueRowInTx above, which journals each itself; set.All is
	// cascade-expanded, so this records cascade deletes too.
	for _, id := range journaledDeletes {
		if err := RecordDeleteInTx(ctx, tx, id, actor); err != nil {
			return nil, err
		}
	}

	if err := RecomputeIsBlockedInTx(ctx, tx, affectedIssues, affectedWisps, actor); err != nil {
		return nil, fmt.Errorf("recompute is_blocked after batch delete: %w", err)
	}
	NoteDeleteBlockedRecheck(tx, set.All, "", actor, affectedIssues, affectedWisps)

	return result, nil
}

// ExistingIssueIDsInTableInTx returns the requested IDs that currently exist
// in the selected issue table. It preserves caller ordering so delete and
// journal records are deterministic across batches.
func ExistingIssueIDsInTableInTx(ctx context.Context, tx DBTX, table string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	switch table {
	case "issues", "wisps":
	default:
		return nil, fmt.Errorf("unsupported issue table %q", table)
	}
	exists := make(map[string]struct{}, len(ids))
	for i := 0; i < len(ids); i += deleteBatchSize {
		end := i + deleteBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		inClause, args := buildSQLInClause(ids[i:end])
		//nolint:gosec // table is validated above and inClause contains only placeholders.
		rows, err := tx.QueryContext(ctx, "SELECT id FROM "+table+" WHERE id IN ("+inClause+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			exists[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	actual := make([]string, 0, len(exists))
	for _, id := range ids {
		if _, ok := exists[id]; ok {
			actual = append(actual, id)
		}
	}
	return actual, nil
}

// FindCascadeClosureInTx finds what a cascade adds to the given roots: their
// parent-child descendants, recursively, in both planes. Uses batched
// IN-clause queries. Traversal is capped at maxRecursiveResults total
// discovered IDs.
//
// IT FOLLOWS CONTAINMENT ONLY. A child row's parent-child edge points at its
// parent, so the walk reads incoming parent-child edges and nothing else. A
// blocks, related or discovered-from edge says two rows are associated, not
// that one is part of the other: following it let `bd delete <epic> --cascade`
// reach an unrelated epic through one discovered-from edge and take that epic
// and its children too (GH#6301). Rows joined by such an edge survive the
// delete and lose the edge; the caller reports them as orphaned.
//
//nolint:gosec // G201: inClause contains only ? placeholders
func FindCascadeClosureInTx(ctx context.Context, tx DBTX, ids []string) (map[string]bool, error) {
	result := make(map[string]bool)
	for _, id := range ids {
		result[id] = true
	}

	toProcess := make([]string, len(ids))
	copy(toProcess, ids)

	for len(toProcess) > 0 {
		if len(result) > maxRecursiveResults {
			return nil, fmt.Errorf("cascade traversal discovered over %d issues; aborting to prevent runaway deletion", maxRecursiveResults)
		}
		batchEnd := deleteBatchSize
		if batchEnd > len(toProcess) {
			batchEnd = len(toProcess)
		}
		batch := toProcess[:batchEnd]
		toProcess = toProcess[batchEnd:]

		inClause, args := buildSQLInClause(batch)
		args = append([]interface{}{string(types.DepParentChild)}, args...)
		for _, depTable := range []string{"dependencies", "wisp_dependencies"} {
			rows, err := tx.QueryContext(ctx,
				fmt.Sprintf(`SELECT issue_id FROM %s WHERE type = ? AND %s`, depTable, depTargetIn("", inClause)),
				args...)
			if err != nil {
				if optionalBlockedTable(depTable) && isTableNotExistError(err) {
					continue
				}
				return nil, fmt.Errorf("query dependents for batch from %s: %w", depTable, err)
			}

			for rows.Next() {
				var depID string
				if err := rows.Scan(&depID); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan dependent: %w", err)
				}
				if !result[depID] {
					result[depID] = true
					toProcess = append(toProcess, depID)
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("iterate dependents for batch from %s: %w", depTable, err)
			}
		}
	}

	return result, nil
}

//nolint:gosec // G201: table is selected by callers from fixed issue/wisp auxiliary tables.
func CountRowsForIssueIDsInTx(ctx context.Context, tx DBTX, table string, ids []string) (int, error) {
	total := 0
	for i := 0; i < len(ids); i += deleteBatchSize {
		end := i + deleteBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		inClause, args := buildSQLInClause(ids[i:end])
		var count int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE issue_id IN (%s)`, table, inClause),
			args...).Scan(&count); err != nil {
			if optionalBlockedTable(table) && isTableNotExistError(err) {
				continue
			}
			return 0, err
		}
		total += count
	}
	return total, nil
}
