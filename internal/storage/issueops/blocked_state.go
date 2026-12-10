package issueops

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// DBTX is the minimal statement-execution surface the blocked-state
// recompute needs. *sql.Tx satisfies it (the classic embedded path) and so
// does the domain/db Runner (the server/proxied path): is_blocked is derived
// state shared by both stacks, so they must derive it with the same code
// (bd-6dnrw.44 item 3).
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// waitsForGateBlockedSQL decides whether a waits-for row d (spawner =
// d.depends_on_issue_id or d.depends_on_wisp_id) still gates its waiter.
//
// Each "the spawner has an open / a closed parent-child child" test is split
// per dependency table AND per spawner column, and pins the child lookup by
// primary key (JOIN_ORDER/LOOKUP_JOIN; on MySQL, JOIN_ORDER is honored and
// the unknown LOOKUP_JOIN hint is ignored with a warning). The earlier form
// matched both spawner columns with one OR inside each EXISTS, which no
// single index serves, so the engine scanned the whole edge table per
// correlated evaluation: closing one child of a 1000-child spawner with 20
// waiters on a 50k-issue / 100k-edge database spent ~39 s in the recompute.
// Split, each EXISTS is an index lookup on its target column (the
// idx_*_issue_target / idx_*_wisp_target indexes). EXISTS(a OR b) is
// EXISTS(a) OR EXISTS(b), so the result is unchanged; the IS NOT NULL guards
// stay, as before (cd.col = NULL never matches anyway).
const waitsForGateBlockedSQL = `
		(
		  (
		    EXISTS (
		      SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM dependencies cd JOIN issues child ON child.id = cd.issue_id
		      WHERE cd.type = 'parent-child'
		        AND d.depends_on_issue_id IS NOT NULL AND cd.depends_on_issue_id = d.depends_on_issue_id
		        AND child.status <> 'closed' AND child.status <> 'pinned'
		    )
		    OR EXISTS (
		      SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM dependencies cd JOIN issues child ON child.id = cd.issue_id
		      WHERE cd.type = 'parent-child'
		        AND d.depends_on_wisp_id IS NOT NULL AND cd.depends_on_wisp_id = d.depends_on_wisp_id
		        AND child.status <> 'closed' AND child.status <> 'pinned'
		    )
		    OR EXISTS (
		      SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM wisp_dependencies cd JOIN wisps child ON child.id = cd.issue_id
		      WHERE cd.type = 'parent-child'
		        AND d.depends_on_issue_id IS NOT NULL AND cd.depends_on_issue_id = d.depends_on_issue_id
		        AND child.status <> 'closed' AND child.status <> 'pinned'
		    )
		    OR EXISTS (
		      SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM wisp_dependencies cd JOIN wisps child ON child.id = cd.issue_id
		      WHERE cd.type = 'parent-child'
		        AND d.depends_on_wisp_id IS NOT NULL AND cd.depends_on_wisp_id = d.depends_on_wisp_id
		        AND child.status <> 'closed' AND child.status <> 'pinned'
		    )
		  )
		  AND NOT (
		    -- COALESCE: metadata without a gate key (legacy '{}' rows) means the
		    -- all-children default; a NULL here would poison the AND/NOT chain
		    -- and unblock the gate as soon as any child closes.
		    COALESCE(JSON_UNQUOTE(JSON_EXTRACT(d.metadata, '$.gate')), 'all-children') = 'any-children'
		    AND (
		      EXISTS (
		        SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM dependencies cd JOIN issues child ON child.id = cd.issue_id
		        WHERE cd.type = 'parent-child'
		          AND d.depends_on_issue_id IS NOT NULL AND cd.depends_on_issue_id = d.depends_on_issue_id
		          AND child.status = 'closed'
		      )
		      OR EXISTS (
		        SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM dependencies cd JOIN issues child ON child.id = cd.issue_id
		        WHERE cd.type = 'parent-child'
		          AND d.depends_on_wisp_id IS NOT NULL AND cd.depends_on_wisp_id = d.depends_on_wisp_id
		          AND child.status = 'closed'
		      )
		      OR EXISTS (
		        SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM wisp_dependencies cd JOIN wisps child ON child.id = cd.issue_id
		        WHERE cd.type = 'parent-child'
		          AND d.depends_on_issue_id IS NOT NULL AND cd.depends_on_issue_id = d.depends_on_issue_id
		          AND child.status = 'closed'
		      )
		      OR EXISTS (
		        SELECT /*+ JOIN_ORDER(cd, child) LOOKUP_JOIN(cd, child) */ 1 FROM wisp_dependencies cd JOIN wisps child ON child.id = cd.issue_id
		        WHERE cd.type = 'parent-child'
		          AND d.depends_on_wisp_id IS NOT NULL AND cd.depends_on_wisp_id = d.depends_on_wisp_id
		          AND child.status = 'closed'
		      )
		    )
		  )
		)
		OR (
		  -- also_blocks (GH#3783/GH#3875): a waits-for edge collapsed from a
		  -- redundant needs/depends_on blocks edge onto this same spawner
		  -- (cmd/bd/cook.go collectDependencies) additionally carries classic
		  -- blocking semantics — it must block while the spawner itself is
		  -- open, not only while the spawner has an open parent-child child.
		  -- This closes the pre-fanout window where the waiter could become
		  -- ready before the spawner (and its fanout) ever completed. Legacy
		  -- rows and plain (non-collapsed) waits-for edges lack the
		  -- also_blocks key, so COALESCE defaults to 'false' and this branch
		  -- is a no-op for them (zero behavior change).
		  --
		  -- This is a top-level OR, deliberately outside (and overriding) the
		  -- any-children early-open carve-out above: a collapsed edge means
		  -- the caller's needs/depends_on required the spawner itself to
		  -- close, so an early-open child close must NOT unblock the waiter
		  -- while the spawner remains open.
		  COALESCE(JSON_UNQUOTE(JSON_EXTRACT(d.metadata, '$.also_blocks')), 'false') = 'true'
		  AND (
		    EXISTS (
		      SELECT 1 FROM issues sp
		      WHERE sp.id = d.depends_on_issue_id
		        AND sp.status <> 'closed' AND sp.status <> 'pinned'
		    )
		    OR EXISTS (
		      SELECT 1 FROM wisps sp
		      WHERE sp.id = d.depends_on_wisp_id
		        AND sp.status <> 'closed' AND sp.status <> 'pinned'
		    )
		  )
		)
`

// waitsForGateRowAliasRE matches the dependency-row alias references in
// waitsForGateBlockedSQL — `d.` at a word boundary, which never matches the
// gate's own inner `cd.` rows (no boundary between c and d).
var waitsForGateRowAliasRE = regexp.MustCompile(`\bd\.`)

// waitsForGateBlockedSQLFor returns waitsForGateBlockedSQL with its
// dependency-row alias rewritten from d to alias, for callers that evaluate
// the gate somewhere the row cannot be called d — blockingReasonSQL applies it
// to a parent's own dependency rows inside a union leg whose outer row is
// already d (gastownhall/beads#6506). Rewriting beats shadowing: an inner d
// would resolve correctly by scope rules but reads as a bug at every later
// glance.
func waitsForGateBlockedSQLFor(alias string) string {
	if alias == "d" {
		return waitsForGateBlockedSQL
	}
	return waitsForGateRowAliasRE.ReplaceAllString(waitsForGateBlockedSQL, alias+".")
}

// RecomputeIsBlockedResult reports which issue tables had rows changed while
// the blocked-state fixpoint converged.
type RecomputeIsBlockedResult struct {
	IssueRowsChanged bool
	WispRowsChanged  bool
}

// NoRequestActor is the actor a blocked-state recompute or mark passes when no
// request's actor reaches it: the derived is_blocked records it journals then
// name no one, which a journal consumer reads as system/unknown
// (eventsjournal.Record.Actor). The system paths pass it — a pull's or merge's
// recompute, `bd recompute-blocked`, `bd doctor --fix`, federation and
// `bd repo remove` — and so do the storage delete surfaces, which take no
// actor (storage.DeleteIssue, DeleteIssues and Transaction.DeleteIssue). Their
// callers are mostly system cleanup (the Decay-phase deletes of `bd gc`
// outside proxied-server mode), but not only: a local `bd mol burn` or
// `bd mol squash` and `bd cook`'s proto delete reach them holding an actor the
// surfaces cannot carry, so those records name no one until the surfaces take
// one. Every other path a user request drives passes that request's actor, the
// same value its own record carries: a derived record a user's change caused
// is that user's change.
const NoRequestActor = ""

// RecomputeIsBlockedInTx recomputes blocked state and discards the per-table
// change result retained by RecomputeIsBlockedInTxWithResult.
//
// actor is the acting identity of the request that caused the recompute, and
// every derived is_blocked record the recompute journals carries it; pass
// NoRequestActor only from a path with no request behind it. It is an explicit
// parameter, like RecordEventInTx's, so a new call site cannot compile without
// deciding attribution.
func RecomputeIsBlockedInTx(ctx context.Context, tx DBTX, issueIDs, wispIDs []string, actor string) error {
	_, err := RecomputeIsBlockedInTxWithResult(ctx, tx, issueIDs, wispIDs, actor)
	return err
}

// RecomputeIsBlockedInTxWithResult recomputes blocked state to a fixpoint and
// reports whether an UPDATE changed rows in each issue table. actor is
// RecomputeIsBlockedInTx's.
func RecomputeIsBlockedInTxWithResult(
	ctx context.Context, tx DBTX, issueIDs, wispIDs []string, actor string,
) (RecomputeIsBlockedResult, error) {
	return recomputeIsBlockedInTxWithResult(ctx, tx, issueIDs, wispIDs, actor, recomputeOptions{})
}

// recomputeOptions is what a caller of recomputeIsBlockedInTxWithResult
// knows about its ids that lets planRecomputeInTx keep them off the union
// statements.
type recomputeOptions struct {
	// splitEdgeless asks for the no-edge probe on every chunk: a create
	// passes it, because its ids are mostly fresh rows without edges; every
	// other caller leaves it to the chunk size.
	splitEdgeless bool
	// settledIssueIDs and settledWispIDs are rows of the issues and wisps
	// tables the caller has just set closed or pinned in this transaction.
	// Neither template can mark such a row and the unmark template clears it
	// unconditionally, so it is settled without the union statements or a
	// probe (see planRecomputeInTx). Its dependents are not settled by this:
	// they stay in the recompute's ids and are recomputed in full.
	settledIssueIDs, settledWispIDs []string
}

// settledRowRecompute is the recomputeOptions of a status change that just
// closed or pinned row id of the issues table, or of the wisps table when
// isWisp.
func settledRowRecompute(id string, isWisp bool) recomputeOptions {
	if isWisp {
		return recomputeOptions{settledWispIDs: []string{id}}
	}
	return recomputeOptions{settledIssueIDs: []string{id}}
}

// recomputeIsBlockedInTxWithResult is RecomputeIsBlockedInTxWithResult with
// the caller's say on the shortcuts planRecomputeInTx takes (opts). actor is
// RecomputeIsBlockedInTx's, and positional for the same reason: an options
// literal that left it out would compile and journal derived records that
// name no one, where a missing argument does not compile.
func recomputeIsBlockedInTxWithResult(
	ctx context.Context, tx DBTX, issueIDs, wispIDs []string, actor string, opts recomputeOptions,
) (RecomputeIsBlockedResult, error) {
	var result RecomputeIsBlockedResult
	if len(issueIDs) == 0 && len(wispIDs) == 0 {
		return result, nil
	}
	before, err := captureBlockedJournalSnapshot(ctx, tx, issueIDs, wispIDs)
	if err != nil {
		return result, err
	}
	issuePlan, err := planRecomputeInTx(ctx, tx, issuesBlockedSpec, issueIDs, opts.splitEdgeless, opts.settledIssueIDs)
	if err != nil {
		return result, err
	}
	wispPlan, err := planRecomputeInTx(ctx, tx, wispsBlockedSpec, wispIDs, opts.splitEdgeless, opts.settledWispIDs)
	if err != nil {
		return result, err
	}
	for pass := 0; ; pass++ {
		var changed int64

		n, issueHeld, err := runRecomputePassInTx(ctx, tx, issuePlan, pass == 0)
		if err != nil {
			return result, err
		}
		changed += n
		result.IssueRowsChanged = result.IssueRowsChanged || n > 0

		n, wispHeld, err := runRecomputePassInTx(ctx, tx, wispPlan, pass == 0)
		if err != nil {
			return result, err
		}
		changed += n
		result.WispRowsChanged = result.WispRowsChanged || n > 0

		if changed == 0 {
			// Every decided row has converged, so the reads of this pass
			// describe the graph as it now stands: settle the undecided rows
			// the pass held out (undecidedRows) on them. The first chunk that
			// marks one ends the pass, so no later chunk marks on a stale read.
			n, err := markHeldRowsInTx(ctx, tx, issuesBlockedSpec, issueHeld)
			if err != nil {
				return result, err
			}
			if n == 0 {
				if n, err = markHeldRowsInTx(ctx, tx, wispsBlockedSpec, wispHeld); err != nil {
					return result, err
				}
				result.WispRowsChanged = result.WispRowsChanged || n > 0
			} else {
				result.IssueRowsChanged = true
			}
			changed = n
		}
		if changed == 0 {
			return result, recordBlockedJournalChanges(ctx, tx, before, issueIDs, wispIDs, actor)
		}
	}
}

// MarkIsBlockedInTx is the monotonic mark pass a blocking edge add runs. actor
// is RecomputeIsBlockedInTx's.
func MarkIsBlockedInTx(ctx context.Context, tx DBTX, issueIDs, wispIDs []string, actor string) error {
	_, err := MarkIsBlockedInTxWithResult(ctx, tx, issueIDs, wispIDs, actor)
	return err
}

// MarkIsBlockedInTxWithResult is MarkIsBlockedInTx reporting which tables had
// rows flipped, the way RecomputeIsBlockedInTxWithResult does, so a caller
// that stages tables for a Dolt commit can stage `issues` exactly when the
// mark changed a durable row (GH#6647).
func MarkIsBlockedInTxWithResult(ctx context.Context, tx DBTX, issueIDs, wispIDs []string, actor string) (RecomputeIsBlockedResult, error) {
	var result RecomputeIsBlockedResult
	if len(issueIDs) == 0 && len(wispIDs) == 0 {
		return result, nil
	}
	before, err := captureBlockedJournalSnapshot(ctx, tx, issueIDs, wispIDs)
	if err != nil {
		return result, err
	}
	for {
		var changed int64

		n, err := markIsBlockedPassForIssuesInTx(ctx, tx, issueIDs)
		if err != nil {
			return result, err
		}
		changed += n
		result.IssueRowsChanged = result.IssueRowsChanged || n > 0

		n, err = markIsBlockedPassForWispsInTx(ctx, tx, wispIDs)
		if err != nil {
			return result, err
		}
		changed += n
		result.WispRowsChanged = result.WispRowsChanged || n > 0

		if changed == 0 {
			return result, recordBlockedJournalChanges(ctx, tx, before, issueIDs, wispIDs, actor)
		}
	}
}

// RecomputeIsBlockedForIDsInTx is RecomputeIsBlockedInTx over issue ids only.
func RecomputeIsBlockedForIDsInTx(ctx context.Context, tx DBTX, ids []string, actor string) error {
	return RecomputeIsBlockedInTx(ctx, tx, ids, nil, actor)
}

// RecomputeIsBlockedForWispIDsInTx is RecomputeIsBlockedInTx over wisp ids only.
func RecomputeIsBlockedForWispIDsInTx(ctx context.Context, tx DBTX, ids []string, actor string) error {
	return RecomputeIsBlockedInTx(ctx, tx, nil, ids, actor)
}

func markIsBlockedPassForIssuesInTx(ctx context.Context, tx DBTX, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	return runMarkBatchedInTx(ctx, tx, issuesBlockedSpec, ids)
}

// The mark/unmark templates explicitly assign updated_at to itself:
// issues.updated_at (and wisps.updated_at) carry ON UPDATE CURRENT_TIMESTAMP,
// and is_blocked is DERIVED state - letting a recompute bump updated_at
// plants per-clone wall clock in a synced table (merge conflicts between
// clones that recomputed the same flip at different times, bd-578h9.19) and
// makes stale-guard/conflict-guard consumers treat the row as user-edited.
// An explicit assignment suppresses the ON UPDATE clause.
//
// Both templates decide membership through
// shouldBeBlockedIDsUnionScopedPrecomputedSQL, the same uncorrelated union the
// full repair and the doctor count use (blocked_consistency.go), scoped to the
// batch: one derived blocked set per batch, computed once and probed by hash.
// The previous shape — five correlated EXISTS per outer row — was re-executed
// per row by the engine: ~4 s per 200-id batch on committed, indexed data, and
// unbounded (>69 min observed on dolt 2.1.8) over a large uncommitted working
// set, where every probe re-read the uncommitted overlay
// (gastownhall/beads#6288).
//
// The parent-child legs' exogeneity set (gastownhall/beads#6506) is READ once
// per batch and BOUND into both statements as ids, never spliced as the query
// that derives it: spliced, a 200-id recompute paid for the derivation four
// times and measured 6.9x origin/main (scopedExplainedParentsInTx has the
// numbers). Which is why the templates are built per batch rather than once:
// the number of bound ids is a property of the batch.
//
// The batch IN-list therefore appears more than once per statement — the
// outer row filter and one per union leg (six occurrences today) — and the
// exogeneity ids appear as already-rendered ? placeholders inside two of those
// legs. A chunk with undecided rows (undecidedRows) adds a third group: the
// ids it holds out of both statements, as one more already-rendered IN-list
// after the union. expandBatchTemplate binds every group in TEXT order.

// batchScopeSQL is the per-leg predicate that confines the should-be-blocked
// union to the batch (see shouldBeBlockedIDsUnionScopedPrecomputedSQL); its %s
// is filled with the batch placeholders by expandBatchTemplate, and by fmt
// here ONLY for the batch-scoped exogeneity read, which binds its own ids.
const batchScopeSQL = "AND d.issue_id IN (%s)"

// blockedTableSpec names the one table a batched mark/unmark pass runs over.
// The batched statements are now built per batch (the exogeneity ids are), so
// the runner takes the table rather than a finished template.
type blockedTableSpec struct {
	table, alias, depTable string
}

var (
	issuesBlockedSpec = blockedTableSpec{table: "issues", alias: "i", depTable: "dependencies"}
	wispsBlockedSpec  = blockedTableSpec{table: "wisps", alias: "w", depTable: "wisp_dependencies"}
)

func markBlockedTemplateForIssues(explained subtreeExplainedParents) string {
	return markBlockedTemplate(issuesBlockedSpec, explained, 0)
}

func unmarkBlockedTemplateForIssues(explained subtreeExplainedParents) string {
	return unmarkBlockedTemplate(issuesBlockedSpec, explained, 0)
}

func markBlockedTemplateForWisps(explained subtreeExplainedParents) string {
	return markBlockedTemplate(wispsBlockedSpec, explained, 0)
}

func unmarkBlockedTemplateForWisps(explained subtreeExplainedParents) string {
	return unmarkBlockedTemplate(wispsBlockedSpec, explained, 0)
}

// heldOutSQL is the conjunct that keeps a batched statement off the held
// undecided rows of its chunk: held already-rendered placeholders, bound after
// the union's ids, or "" for none, which leaves the statement as it was.
func heldOutSQL(alias string, held int) string {
	if held == 0 {
		return ""
	}
	return fmt.Sprintf("\n\t\t  AND %s.id NOT IN (%s)", alias, strings.TrimSuffix(strings.Repeat("?,", held), ","))
}

// markBlockedTemplate is the batched mark statement for one table: the
// batch-scoped analog of markAllBlockedSQL. The union is confined to the
// batch's own dependency rows, so `<alias>.id IN (union)` is exactly the
// old correlated disjunction for every id in the batch. It marks none of the
// held ids (heldOutSQL).
//
//nolint:gosec // G201: the spec's fields are constants from the four callers above.
func markBlockedTemplate(spec blockedTableSpec, explained subtreeExplainedParents, held int) string {
	return fmt.Sprintf(`
		UPDATE %[1]s %[2]s SET %[2]s.is_blocked = 1, %[2]s.updated_at = %[2]s.updated_at
		WHERE %[2]s.id IN (%%s)
		  AND %[2]s.is_blocked = 0
		  AND %[2]s.status <> 'closed' AND %[2]s.status <> 'pinned'
		  AND %[2]s.id IN (%[3]s)%[4]s
	`, spec.table, spec.alias,
		shouldBeBlockedIDsUnionScopedPrecomputedSQL(spec.depTable, batchScopeSQL, explained),
		heldOutSQL(spec.alias, held))
}

// unmarkBlockedTemplate is the batched unmark statement for one table: the
// batch-scoped analog of unmarkAllBlockedSQL. NOT IN is null-hostile; the
// union's d.issue_id IS NOT NULL guards keep it total.
//
// Like the unbatched form it clears a held undecided row only when the row is
// closed or pinned (heldOutSQL). This is the statement the post-pull recompute
// runs, so it is where a clone without the wisps would otherwise clear the
// flags it has just merged.
//
//nolint:gosec // G201: the spec's fields are constants from the four callers above.
func unmarkBlockedTemplate(spec blockedTableSpec, explained subtreeExplainedParents, held int) string {
	return fmt.Sprintf(`
		UPDATE %[1]s %[2]s SET %[2]s.is_blocked = 0, %[2]s.updated_at = %[2]s.updated_at
		WHERE %[2]s.id IN (%%s)
		  AND %[2]s.is_blocked = 1
		  AND ( %[2]s.status = 'closed' OR %[2]s.status = 'pinned'
		        OR ( %[2]s.id NOT IN (%[3]s)%[4]s ) )
	`, spec.table, spec.alias,
		shouldBeBlockedIDsUnionScopedPrecomputedSQL(spec.depTable, batchScopeSQL, explained),
		heldOutSQL(spec.alias, held))
}

// expandBatchTemplate finishes a batched template: every %s takes the batch's
// IN-list placeholders, and the args come out in the order the finished
// statement reads them — the batch ids once per %s, and the already-rendered
// ? placeholders the template carries (the two parent-child legs' exogeneity
// ids, see notInPlaceholders) interleaved where they actually appear.
//
// TEXT ORDER is the whole contract, and it is why this walks the template
// instead of counting: the batch scope and the exogeneity ids alternate inside
// the union (leg 3's scope, leg 3's NOT IN, leg 4's scope, leg 4's NOT IN), so
// no amount of counting says where a bound group goes. A template with one %s
// and no ? degrades to the plain Sprintf it always was.
//
// The count is textual, so a template must contain no percent sign that is not
// one of the %s verbs (no LIKE 'x%' pattern, no %%) and no ? of its own beyond
// the bound group — both pinned by blocked_state_template_test.go. A mismatch
// between the ? count and the bound ids is a programmer error and is returned
// as one rather than sent to the engine, where it would surface as an opaque
// argument-count error.
//
//nolint:gosec // G201: tmpl is a constant template; only IN-clause placeholders are formatted in.
func expandBatchTemplate(
	tmpl, placeholders string, args, bound []interface{},
) (string, []interface{}, error) {
	var fills []interface{}
	out := make([]interface{}, 0, len(args)+len(bound))
	next := 0
	for i := 0; i < len(tmpl); i++ {
		switch {
		case tmpl[i] == '%' && i+1 < len(tmpl) && tmpl[i+1] == 's':
			fills = append(fills, placeholders)
			out = append(out, args...)
			i++
		case tmpl[i] == '?':
			if next < len(bound) {
				out = append(out, bound[next])
			}
			next++
		}
	}
	if next != len(bound) {
		return "", nil, fmt.Errorf(
			"batched template carries %d ? placeholders, want %d bound ids", next, len(bound))
	}
	return fmt.Sprintf(tmpl, fills...), out, nil
}

func markIsBlockedPassForWispsInTx(ctx context.Context, tx DBTX, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	return runMarkBatchedInTx(ctx, tx, wispsBlockedSpec, ids)
}

// batchExogeneity reads the batch-scoped exogeneity set for one chunk of ids:
// ONE read for the chunk, shared by the chunk's mark and its unmark. holders
// reports whether a row of the chunk holds a dangling wisp edge
// (scopedExplainedParentsInTx).
//
// It is read before the mark, so the unmark sees the set as it was at the top
// of the chunk. That is the same staleness the unbatched full repair accepts
// (one read per PASS, see recomputeIsBlockedCounting), and it is safe for the
// same reason: both callers are fixpoint loops that stop only on a pass that
// changes NO rows, and on that pass the set was read against the state the
// pass ends in. So the state the loop converges to satisfies both predicates
// under the set derived from that very state; a stale read can only cost an
// extra pass, never a wrong fixpoint.
func batchExogeneity(
	ctx context.Context, tx DBTX, spec blockedTableSpec, placeholders string, args []interface{},
) (subtreeExplainedParents, bool, error) {
	return scopedExplainedParentsInTx(ctx, tx, spec.depTable,
		fmt.Sprintf(batchScopeSQL, placeholders), args)
}

// heldChunk is one chunk's undecided rows (undecidedRows) that a pass held out
// of its mark and unmark, with the exogeneity read the pass derived them
// from. A pass that changed nothing read every chunk against the state it
// ended in, so markHeldRowsInTx can settle the rows on that same read.
type heldChunk struct {
	ids  []string
	read subtreeExplainedParents
}

// runMarkUnmarkBatchedInTx runs one mark and one unmark over ids, a chunk of
// queryBatchSize at a time, and returns the rows changed and the undecided
// rows each chunk held out of both statements (undecidedRows), which the
// caller settles once the fixpoint has converged (markHeldRowsInTx).
func runMarkUnmarkBatchedInTx(ctx context.Context, tx DBTX, spec blockedTableSpec, ids []string) (int64, []heldChunk, error) {
	var changed int64
	var held []heldChunk
	for start := 0; start < len(ids); start += queryBatchSize {
		end := start + queryBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		placeholders, args := buildSQLInClause(ids[start:end])
		explained, holders, err := batchExogeneity(ctx, tx, spec, placeholders, args)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (exogeneity): %w", err)
		}
		var heldIDs []string
		if left := explained.undecidedRowsFor(holders); !left.empty() {
			heldIDs, err = undecidedRowsAmongInTx(ctx, tx, spec, placeholders, args, left)
			if err != nil {
				return changed, held, fmt.Errorf("recompute is_blocked (undecided rows): %w", err)
			}
			if len(heldIDs) > 0 {
				held = append(held, heldChunk{ids: heldIDs, read: explained})
			}
		}
		bound := explained.args()
		for _, id := range heldIDs {
			bound = append(bound, id)
		}

		stmt, stmtArgs, err := expandBatchTemplate(
			markBlockedTemplate(spec, explained, len(heldIDs)), placeholders, args, bound)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (mark): %w", err)
		}
		res, err := tx.ExecContext(ctx, stmt, stmtArgs...)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (mark): %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (mark rows affected): %w", err)
		}
		changed += n

		stmt, stmtArgs, err = expandBatchTemplate(
			unmarkBlockedTemplate(spec, explained, len(heldIDs)), placeholders, args, bound)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (unmark): %w", err)
		}
		res, err = tx.ExecContext(ctx, stmt, stmtArgs...)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (unmark): %w", err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (unmark rows affected): %w", err)
		}
		changed += n
	}
	return changed, held, nil
}

// undecidedRowsAmongInTx lists the rows of one chunk that are in left
// (undecidedRows): one read, left's select confined to the chunk, so it costs a
// probe per wisp edge and per parent-child row of the chunk. It runs only for
// a chunk the exogeneity read found holders or undecided parents for, so a
// database that holds every wisp its edges name never pays it.
func undecidedRowsAmongInTx(
	ctx context.Context, tx DBTX, spec blockedTableSpec, placeholders string, args []interface{}, left undecidedRows,
) ([]string, error) {
	ids, err := queryIDs(ctx, tx, left.selectSQL(spec.depTable, fmt.Sprintf(batchScopeSQL, placeholders)),
		left.selectArgs(args)...)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// markHeldRowsInTx is the closing mark of the batched fixpoint: for each chunk
// the last pass held undecided rows out of, it marks those the converged graph
// gives a blocker this database can see, with the mark template scoped to
// them and the read the pass took. It stops at the first chunk that marks a
// row and returns the count, because a later chunk's read no longer
// describes the graph; the caller runs another pass.
func markHeldRowsInTx(ctx context.Context, tx DBTX, spec blockedTableSpec, held []heldChunk) (int64, error) {
	for _, chunk := range held {
		placeholders, args := buildSQLInClause(chunk.ids)
		stmt, stmtArgs, err := expandBatchTemplate(
			markBlockedTemplate(spec, chunk.read, 0), placeholders, args, chunk.read.args())
		if err != nil {
			return 0, fmt.Errorf("recompute is_blocked (mark undecided): %w", err)
		}
		res, err := tx.ExecContext(ctx, stmt, stmtArgs...)
		if err != nil {
			return 0, fmt.Errorf("recompute is_blocked (mark undecided): %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("recompute is_blocked (mark undecided rows affected): %w", err)
		}
		if n > 0 {
			return n, nil
		}
	}
	return 0, nil
}

// recomputeSplitMinChunk is the chunk size from which planRecomputeInTx
// probes for edgeless ids without being asked to.
const recomputeSplitMinChunk = 32

// recomputeChunk is one queryBatchSize chunk of a recompute's ids, split by
// whether each id can be in the should-be-blocked union at all (see
// planRecomputeInTx). settled holds the ids that cannot: edgeless rows and
// rows the caller has just closed or pinned.
type recomputeChunk struct {
	withEdges, settled []string
}

// recomputePlan is a recompute's chunks for one table, split once per
// RecomputeIsBlockedInTxWithResult call: the fixpoint loop writes only
// is_blocked, never dependency rows, so the split holds for every pass.
type recomputePlan struct {
	spec   blockedTableSpec
	chunks []recomputeChunk
}

// planRecomputeInTx chunks ids exactly as runMarkUnmarkBatchedInTx would and
// splits each chunk by whether spec.depTable holds a row with that id as its
// issue_id.
//
// Every leg of the should-be-blocked union the mark/unmark templates probe is
// scoped to `d.issue_id IN (batch)` on spec.depTable
// (shouldBeBlockedIDsUnionScopedPrecomputedSQL), so an id with no row of its
// own there is never in that union: mark cannot select it, and unmark reduces
// to "is_blocked = 1 -> 0". Those ids — every freshly created issue without
// edges, which is most of what a large create or apply-batch recomputes —
// need not ride the two union statements, whose cost grows with the table.
//
// The split costs one probe per chunk, which only pays when the chunk holds
// edgeless ids worth skipping. So it runs when the caller asks (splitEdgeless:
// the create paths) or when the chunk is large; the single-issue recomputes of
// close, reopen, update and dependency edits do not probe.
//
// A row the caller has just closed or pinned (settled) is in the same position
// whatever its edges: the mark template requires status <> 'closed' AND
// status <> 'pinned' of the row it marks, and the unmark template clears any
// closed or pinned row, so for it too mark selects nothing and unmark is
// "is_blocked = 1 -> 0". The caller knows its status from the write it just
// ran, so a settled id needs no probe. That is what keeps a close or a
// status change to closed/pinned off the union statements for the row itself;
// the rows it unblocks are not settled and keep the full recompute.
func planRecomputeInTx(ctx context.Context, tx DBTX, spec blockedTableSpec, ids []string, splitEdgeless bool, settled []string) (recomputePlan, error) {
	plan := recomputePlan{spec: spec}
	fastPaths := !createFastPathsDisabled.Load()
	var settledSet map[string]bool
	if fastPaths && len(settled) > 0 {
		settledSet = make(map[string]bool, len(settled))
		for _, id := range settled {
			settledSet[id] = true
		}
	}
	for start := 0; start < len(ids); start += queryBatchSize {
		end := min(start+queryBatchSize, len(ids))
		chunkIDs := ids[start:end]
		candidates := chunkIDs
		if settledSet != nil {
			candidates = make([]string, 0, len(chunkIDs))
			for _, id := range chunkIDs {
				if !settledSet[id] {
					candidates = append(candidates, id)
				}
			}
		}
		withEdges := candidates
		if fastPaths && len(candidates) > 0 && (splitEdgeless || end-start >= recomputeSplitMinChunk) {
			var err error
			withEdges, _, err = splitByOwnDependencyRowsInTx(ctx, tx, spec.depTable, candidates)
			if err != nil {
				return plan, err
			}
		}
		chunk := recomputeChunk{withEdges: withEdges}
		if len(withEdges) < len(chunkIDs) {
			chunk.settled = settledInChunkOrder(chunkIDs, withEdges)
		}
		plan.chunks = append(plan.chunks, chunk)
	}
	return plan, nil
}

// settledInChunkOrder returns the ids of chunk that are not in withEdges, in
// chunk order, so the plain unmark binds them in the order the recompute was
// asked for whichever shortcut settled them.
func settledInChunkOrder(chunk, withEdges []string) []string {
	hasEdges := make(map[string]bool, len(withEdges))
	for _, id := range withEdges {
		hasEdges[id] = true
	}
	settled := make([]string, 0, len(chunk)-len(withEdges))
	for _, id := range chunk {
		if !hasEdges[id] {
			settled = append(settled, id)
		}
	}
	return settled
}

// runRecomputePassInTx is one fixpoint pass over the plan,
// statement-for-statement equivalent to runMarkUnmarkBatchedInTx over the
// plan's full ids. Per chunk: the mark and unmark templates run over the ids
// with edges — the union, scoped to them, holds exactly what it held scoped to
// the whole chunk, and so does the batch's exogeneity read (an edgeless id
// names no parent, and exogeneity is a property of the parent, so a settled
// closed row's parents are still read for any sibling that names them) — and
// then, on the first pass only, a plain unmark clears the settled ids. It runs
// after both templates so their unions see the settled rows' pre-pass
// is_blocked, as they did when those rows were cleared by the chunk's own
// unmark statement; on later passes it would match no row (nothing marks a
// settled id), so it is skipped. Since the parent-child legs stopped reading
// a closed or pinned parent's flag (gastownhall/beads#7626), the order shows
// only through an edgeless settled row that is neither closed nor pinned,
// carries a stale 1 and has a child in the same chunk. createbatchequiv's
// settled scenario drives no such row, so none of its steps pins the order
// any more. A settled row is never held out as undecided: an edgeless row
// holds no edge and is no one's child, and a closed or pinned one is cleared
// whatever it holds. The pass returns the undecided rows the chunks did hold
// out (runMarkUnmarkBatchedInTx), for the caller's closing mark.
//
// It is a function rather than a method on recomputePlan because the
// structural write guards follow bare-identifier calls only: as a method, the
// mark/unmark DML it reaches would be invisible from the exported recompute
// entry points, and their versionExemptions entries would read as stale
// (TestEveryBeadMutatorMintsOrIsExempt).
func runRecomputePassInTx(ctx context.Context, tx DBTX, p recomputePlan, firstPass bool) (int64, []heldChunk, error) {
	var changed int64
	var held []heldChunk
	for _, chunk := range p.chunks {
		if len(chunk.withEdges) > 0 {
			n, h, err := runMarkUnmarkBatchedInTx(ctx, tx, p.spec, chunk.withEdges)
			changed += n
			held = append(held, h...)
			if err != nil {
				return changed, held, err
			}
		}
		if !firstPass || len(chunk.settled) == 0 {
			continue
		}
		placeholders, args := buildSQLInClause(chunk.settled)
		//nolint:gosec // G201: table is one of two constants; only placeholders are formatted in.
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE %[1]s t SET t.is_blocked = 0, t.updated_at = t.updated_at
			WHERE t.id IN (%[2]s) AND t.is_blocked = 1
		`, p.spec.table, placeholders), args...)
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (unmark): %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return changed, held, fmt.Errorf("recompute is_blocked (unmark rows affected): %w", err)
		}
		changed += n
	}
	return changed, held, nil
}

// splitByOwnDependencyRowsInTx partitions ids by whether depTable holds at
// least one row with that id as its issue_id, preserving input order.
//
//nolint:gosec // G201: depTable is one of two constants; only placeholders are formatted in.
func splitByOwnDependencyRowsInTx(ctx context.Context, tx DBTX, depTable string, ids []string) (withEdges, withoutEdges []string, err error) {
	placeholders, args := buildSQLInClause(ids)
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(
		"SELECT DISTINCT issue_id FROM %s WHERE issue_id IN (%s)", depTable, placeholders), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("recompute is_blocked: probe %s: %w", depTable, err)
	}
	has := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("recompute is_blocked: probe %s: %w", depTable, err)
		}
		has[id] = true
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("recompute is_blocked: probe %s: %w", depTable, err)
	}
	for _, id := range ids {
		if has[id] {
			withEdges = append(withEdges, id)
		} else {
			withoutEdges = append(withoutEdges, id)
		}
	}
	return withEdges, withoutEdges, nil
}

func runMarkBatchedInTx(ctx context.Context, tx DBTX, spec blockedTableSpec, ids []string) (int64, error) {
	var changed int64
	for start := 0; start < len(ids); start += queryBatchSize {
		end := start + queryBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		placeholders, args := buildSQLInClause(ids[start:end])
		// The monotonic mark holds nothing out: it never unmarks, so a mark it
		// makes is one only a later recompute can take back (undecidedRows).
		explained, _, err := batchExogeneity(ctx, tx, spec, placeholders, args)
		if err != nil {
			return changed, fmt.Errorf("mark is_blocked (exogeneity): %w", err)
		}

		stmt, stmtArgs, err := expandBatchTemplate(
			markBlockedTemplate(spec, explained, 0), placeholders, args, explained.args())
		if err != nil {
			return changed, fmt.Errorf("mark is_blocked: %w", err)
		}
		res, err := tx.ExecContext(ctx, stmt, stmtArgs...)
		if err != nil {
			return changed, fmt.Errorf("mark is_blocked: %w", err)
		}
		n, _ := res.RowsAffected()
		changed += n
	}
	return changed, nil
}

// AffectedByStatusChangeInTx returns the rows (issues, wisps) whose blocked
// state a status change of issues-plane row id can flip, id itself first:
// its blocking dependers, the waiters on its parent-child parents and on id
// as spawner, and the parent-child descendants of all of those.
func AffectedByStatusChangeInTx(ctx context.Context, tx DBTX, id string) ([]string, []string, error) {
	issues, wisps, _, err := affectedByStatusChangeInTx(ctx, tx, id, false, false)
	return issues, wisps, err
}

// AffectedByStatusChangeForWispInTx is AffectedByStatusChangeInTx for a
// wisps-plane row.
func AffectedByStatusChangeForWispInTx(ctx context.Context, tx DBTX, id string) ([]string, []string, error) {
	issues, wisps, _, err := affectedByStatusChangeInTx(ctx, tx, id, true, false)
	return issues, wisps, err
}

// AffectedByStatusChangeAndFlagInTx is AffectedByStatusChange(ForWisp)InTx
// that also reports id's stored is_blocked flag, read in the same statement
// as the neighborhood. A status change to closed or pinned uses it to decide
// whether the row needs the recompute's settled unmark at all (blocked: the
// unmark clears it; not blocked: the unmark would match nothing, so the row
// leaves the recompute and a row without dependents costs it no statement).
func AffectedByStatusChangeAndFlagInTx(ctx context.Context, tx DBTX, id string, isWisp bool) (issues, wisps []string, blocked bool, err error) {
	return affectedByStatusChangeInTx(ctx, tx, id, isWisp, true)
}

// affectedByStatusChangeInTx is the body of the three entry points above.
//
// The affected set is defined by affectedByStatusChangeWalkInTx: one read
// per leg of the graph around id, nine round trips for a row with no edges
// at all (gascity measured its op-journal close, a wisp with no edges, at 46
// statements, 9 of them this walk). This body reads the whole neighborhood
// of id in ONE statement — every dependency row that names id as its target
// in either plane's table, id's own parent-child rows, and (withFlag) id's
// stored flag — and rebuilds the walk's seeds from it in the walk's order.
// Only the waiters on id's parents (a second statement, when id has
// parents) and the descendants of the seeds beyond id's own children (the
// walk's own expansion, which skips id since its children are already in
// hand) still read on their own. The walk stays as the reference body:
// createFastPathsDisabled routes here through it, so the fast-vs-per-row
// equivalence tests compare the two.
func affectedByStatusChangeInTx(ctx context.Context, tx DBTX, id string, isWisp, withFlag bool) ([]string, []string, bool, error) {
	if createFastPathsDisabled.Load() {
		issues, wisps, err := affectedByStatusChangeWalkInTx(ctx, tx, id, isWisp)
		if err != nil || !withFlag {
			return issues, wisps, false, err
		}
		blocked, err := storedIsBlockedInTx(ctx, tx, id, isWisp)
		return issues, wisps, blocked, err
	}
	n, err := loadStatusChangeNeighborhoodInTx(ctx, tx, id, isWisp, withFlag)
	if err != nil {
		return nil, nil, false, err
	}
	var issueSeed, wispSeed []string
	issueSeen, wispSeen := map[string]bool{}, map[string]bool{}
	if isWisp {
		wispSeed, wispSeen[id] = []string{id}, true
	} else {
		issueSeed, issueSeen[id] = []string{id}, true
	}
	appendUnseen := func(ids []string, seed *[]string, seen map[string]bool) {
		for _, candidate := range ids {
			if !seen[candidate] {
				seen[candidate] = true
				*seed = append(*seed, candidate)
			}
		}
	}
	// 1. Blocking dependers (loadBlockingDependersInTx's order: the issues
	//    table's rows, then the wisps table's).
	appendUnseen(n.dependerIssues, &issueSeed, issueSeen)
	appendUnseen(n.dependerWisps, &wispSeed, wispSeen)
	// 2. Waiters on id's parent-child parents
	//    (loadWaitersWhoseSpawnerIsParentOfInTx).
	if len(n.parentIssues) > 0 || len(n.parentWisps) > 0 {
		waiterIssues, waiterWisps, err := loadWaitersOnParentsInTx(ctx, tx, n.parentIssues, n.parentWisps)
		if err != nil {
			return nil, nil, false, err
		}
		appendUnseen(waiterIssues, &issueSeed, issueSeen)
		appendUnseen(waiterWisps, &wispSeed, wispSeen)
	}
	// 3. Waiters on id as spawner, through either target column
	//    (loadWaitersOnSpawnerIDsInTx's order: the issue column, then the
	//    wisp column, each the issues table's rows then the wisps table's).
	//    id's own status just changed, and an also_blocks waits-for edge
	//    blocks while the spawner itself is open (pre-fanout window,
	//    GH#3783/GH#3875): a waiter with only a DepWaitsFor edge on id would
	//    otherwise never be recomputed when its spawner closes.
	appendUnseen(n.waiterIssuesByIssueCol, &issueSeed, issueSeen)
	appendUnseen(n.waiterWispsByIssueCol, &wispSeed, wispSeen)
	appendUnseen(n.waiterIssuesByWispCol, &issueSeed, issueSeen)
	appendUnseen(n.waiterWispsByWispCol, &wispSeed, wispSeen)
	// 4. Parent-child descendants of every seed. id's own children are in
	//    hand; the expansion reads the rest and does not re-read id's. The
	//    other plane may hold a row with the same id (a seed, if it depends
	//    or waits on id or hangs under it), and that row's children are not
	//    in hand: the skip names id's plane.
	appendUnseen(n.childIssues, &issueSeed, issueSeen)
	appendUnseen(n.childWisps, &wispSeed, wispSeen)
	issues, wisps, err := expandByParentChildDescendantsSkippingInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen, id, isWisp)
	return issues, wisps, n.blocked, err
}

// affectedByStatusChangeWalkInTx is the reference body of
// affectedByStatusChangeInTx: the affected set read one leg at a time.
func affectedByStatusChangeWalkInTx(ctx context.Context, tx DBTX, id string, isWisp bool) ([]string, []string, error) {
	var issueSeed, wispSeed []string
	issueSeen, wispSeen := map[string]bool{}, map[string]bool{}
	targetCol := "depends_on_issue_id"
	if isWisp {
		wispSeed, wispSeen[id] = []string{id}, true
		targetCol = "depends_on_wisp_id"
	} else {
		issueSeed, issueSeen[id] = []string{id}, true
	}
	if err := loadBlockingDependersInTx(ctx, tx, targetCol, id, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	if err := loadWaitersWhoseSpawnerIsParentOfInTx(ctx, tx, id, isWisp, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	// id's own status just changed, and an also_blocks waits-for edge blocks
	// while the spawner itself is open (pre-fanout window, GH#3783/GH#3875).
	// A waiter with only a DepWaitsFor edge on id (no DepBlocks edge — the
	// blocking semantics were collapsed into also_blocks) would otherwise
	// never get recomputed when its spawner closes.
	if err := loadWaitersOnSpawnerIDsInTx(ctx, tx, []string{id}, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	return expandByParentChildDescendantsInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen)
}

// statusChangeNeighborhood is what loadStatusChangeNeighborhoodInTx reads
// around one row: the ids of the rows adjacent to it, bucketed the way
// affectedByStatusChangeWalkInTx's legs would have returned them.
type statusChangeNeighborhood struct {
	// dependerIssues and dependerWisps are the sources, per plane, of the
	// blocks and conditional-blocks rows that name id (in its own plane's
	// target column) as their target.
	dependerIssues, dependerWisps []string
	// waiter*ByIssueCol and waiter*ByWispCol are the sources, per plane, of
	// the waits-for rows that name id in depends_on_issue_id, respectively
	// depends_on_wisp_id.
	waiterIssuesByIssueCol, waiterWispsByIssueCol []string
	waiterIssuesByWispCol, waiterWispsByWispCol   []string
	// childIssues and childWisps are the sources, per plane, of the
	// parent-child rows that name id (own plane column) as the parent.
	childIssues, childWisps []string
	// parentIssues and parentWisps are the targets, per plane, of id's own
	// parent-child rows.
	parentIssues, parentWisps []string
	// blocked is id's stored is_blocked flag, when it was asked for.
	blocked bool
}

// loadStatusChangeNeighborhoodInTx reads statusChangeNeighborhood for id in
// one statement: a UNION ALL of one leg per (table, column) pair the walk's
// loaders read, each an index lookup on that column, tagged so the rows can
// be bucketed in Go. The legs on id's own-plane target column fetch the four
// types the walk cares about at once (blocks and conditional-blocks for the
// dependers, waits-for for the waiters, parent-child for the children); the
// legs on the other plane's column fetch waits-for only, as
// loadWaitersOnSpawnerIDsInTx did for that column. Row order across legs is
// not relied on.
//
//nolint:gosec // G201: the columns and tables are constants chosen by isWisp.
func loadStatusChangeNeighborhoodInTx(ctx context.Context, tx DBTX, id string, isWisp, withFlag bool) (statusChangeNeighborhood, error) {
	var n statusChangeNeighborhood
	ownCol, otherCol, ownDepTable, rowTable := "depends_on_issue_id", "depends_on_wisp_id", "dependencies", "issues"
	if isWisp {
		ownCol, otherCol, ownDepTable, rowTable = "depends_on_wisp_id", "depends_on_issue_id", "wisp_dependencies", "wisps"
	}
	query := fmt.Sprintf(`
		SELECT 'issues' AS src, 'own' AS leg, issue_id AS id, type AS kind FROM dependencies
		WHERE %[1]s = ? AND type IN ('blocks', 'conditional-blocks', 'waits-for', 'parent-child')
		UNION ALL
		SELECT 'wisps', 'own', issue_id, type FROM wisp_dependencies
		WHERE %[1]s = ? AND type IN ('blocks', 'conditional-blocks', 'waits-for', 'parent-child')
		UNION ALL
		SELECT 'issues', 'other', issue_id, type FROM dependencies
		WHERE %[2]s = ? AND type = 'waits-for'
		UNION ALL
		SELECT 'wisps', 'other', issue_id, type FROM wisp_dependencies
		WHERE %[2]s = ? AND type = 'waits-for'
		UNION ALL
		SELECT 'issues', 'parent', depends_on_issue_id, type FROM %[3]s
		WHERE issue_id = ? AND type = 'parent-child' AND depends_on_issue_id IS NOT NULL
		UNION ALL
		SELECT 'wisps', 'parent', depends_on_wisp_id, type FROM %[3]s
		WHERE issue_id = ? AND type = 'parent-child' AND depends_on_wisp_id IS NOT NULL
	`, ownCol, otherCol, ownDepTable)
	args := []any{id, id, id, id, id, id}
	if withFlag {
		query += fmt.Sprintf(`
		UNION ALL
		SELECT 'self', 'flag', id, CAST(is_blocked AS CHAR) FROM %s WHERE id = ?
		`, rowTable)
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return n, fmt.Errorf("affected by status change of %s: neighborhood: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var src, leg, rowID, kind string
		if err := rows.Scan(&src, &leg, &rowID, &kind); err != nil {
			return n, fmt.Errorf("affected by status change of %s: scan: %w", id, err)
		}
		fromIssues := src == "issues"
		pick := func(issues, wisps *[]string) {
			if fromIssues {
				*issues = append(*issues, rowID)
			} else {
				*wisps = append(*wisps, rowID)
			}
		}
		switch leg {
		case "own":
			switch types.DependencyType(kind) {
			case types.DepBlocks, types.DepConditionalBlocks:
				pick(&n.dependerIssues, &n.dependerWisps)
			case types.DepWaitsFor:
				if isWisp {
					pick(&n.waiterIssuesByWispCol, &n.waiterWispsByWispCol)
				} else {
					pick(&n.waiterIssuesByIssueCol, &n.waiterWispsByIssueCol)
				}
			case types.DepParentChild:
				pick(&n.childIssues, &n.childWisps)
			}
		case "other":
			if isWisp {
				pick(&n.waiterIssuesByIssueCol, &n.waiterWispsByIssueCol)
			} else {
				pick(&n.waiterIssuesByWispCol, &n.waiterWispsByWispCol)
			}
		case "parent":
			pick(&n.parentIssues, &n.parentWisps)
		case "flag":
			n.blocked = kind != "0" && kind != ""
		}
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("affected by status change of %s: rows: %w", id, err)
	}
	return n, nil
}

// loadWaitersOnParentsInTx returns the sources, per plane, of the waits-for
// rows on any of the given parents, in loadWaitersWhoseSpawnerIsParentOfInTx's
// order (the issue parents' waiters, then the wisp parents'; within each,
// the issues table's rows then the wisps table's), read in one statement
// per queryBatchSize chunk of parents.
//
//nolint:gosec // G201: only IN-list placeholders are formatted in.
func loadWaitersOnParentsInTx(ctx context.Context, tx DBTX, parentIssues, parentWisps []string) (issues, wisps []string, err error) {
	type leg struct {
		col     string
		parents []string
	}
	for _, l := range []leg{{"depends_on_issue_id", parentIssues}, {"depends_on_wisp_id", parentWisps}} {
		for start := 0; start < len(l.parents); start += queryBatchSize {
			end := min(start+queryBatchSize, len(l.parents))
			placeholders, args := buildSQLInClause(l.parents[start:end])
			query := fmt.Sprintf(`
				SELECT 'issues' AS src, issue_id FROM dependencies WHERE type = 'waits-for' AND %[1]s IN (%[2]s)
				UNION ALL
				SELECT 'wisps', issue_id FROM wisp_dependencies WHERE type = 'waits-for' AND %[1]s IN (%[2]s)
			`, l.col, placeholders)
			rows, err := tx.QueryContext(ctx, query, append(append([]any{}, args...), args...)...)
			if err != nil {
				return nil, nil, fmt.Errorf("load waiters on parents: query: %w", err)
			}
			var fromIssues, fromWisps []string
			for rows.Next() {
				var src, waiterID string
				if err := rows.Scan(&src, &waiterID); err != nil {
					_ = rows.Close()
					return nil, nil, fmt.Errorf("load waiters on parents: scan: %w", err)
				}
				if src == "issues" {
					fromIssues = append(fromIssues, waiterID)
				} else {
					fromWisps = append(fromWisps, waiterID)
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return nil, nil, fmt.Errorf("load waiters on parents: rows: %w", err)
			}
			issues = append(issues, fromIssues...)
			wisps = append(wisps, fromWisps...)
		}
	}
	return issues, wisps, nil
}

// storedIsBlockedInTx reads id's stored is_blocked flag from its plane's
// table; a missing row reads as not blocked.
//
//nolint:gosec // G201: the table is one of two constants.
func storedIsBlockedInTx(ctx context.Context, tx DBTX, id string, isWisp bool) (bool, error) {
	table := "issues"
	if isWisp {
		table = "wisps"
	}
	var blocked int
	err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT is_blocked FROM %s WHERE id = ?", table), id).Scan(&blocked)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read is_blocked of %s: %w", id, err)
	}
	return blocked != 0, nil
}

// DropSettledUnblockedRow removes id from the affected set a status change to
// closed or pinned recomputes, for a row whose stored is_blocked flag is 0
// (AffectedByStatusChangeAndFlagInTx): the recompute's settled unmark,
// is_blocked = 1 -> 0, would match nothing for it, and nothing between the
// read and the recompute writes the column. Its dependents stay.
func DropSettledUnblockedRow(issues, wisps []string, id string, isWisp bool) ([]string, []string) {
	if isWisp {
		return issues, dropID(wisps, id)
	}
	return dropID(issues, id), wisps
}

func dropID(ids []string, id string) []string {
	out := ids[:0:0]
	for _, candidate := range ids {
		if candidate != id {
			out = append(out, candidate)
		}
	}
	return out
}

func AffectedByDepChangeInTx(ctx context.Context, tx DBTX, source, target string, depType types.DependencyType) ([]string, []string, error) {
	switch depType {
	case types.DepBlocks, types.DepConditionalBlocks, types.DepWaitsFor, types.DepParentChild:
		issueSeed := []string{source}
		issueSeen := map[string]bool{source: true}
		var wispSeed []string
		wispSeen := map[string]bool{}
		if depType == types.DepParentChild && target != "" {
			if err := loadWaitersOnSpawnerIDsInTx(ctx, tx, []string{target}, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
				return nil, nil, err
			}
			if err := appendSiblingsUnderAncestorsInTx(ctx, tx, target, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
				return nil, nil, err
			}
		}
		return expandByParentChildDescendantsInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen)
	default:
		return nil, nil, nil
	}
}

func AffectedByDepChangeForWispInTx(ctx context.Context, tx DBTX, source, target string, depType types.DependencyType) ([]string, []string, error) {
	switch depType {
	case types.DepBlocks, types.DepConditionalBlocks, types.DepWaitsFor, types.DepParentChild:
		var issueSeed []string
		issueSeen := map[string]bool{}
		wispSeed := []string{source}
		wispSeen := map[string]bool{source: true}
		if depType == types.DepParentChild && target != "" {
			if err := loadWaitersOnSpawnerIDsInTx(ctx, tx, []string{target}, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
				return nil, nil, err
			}
			if err := appendSiblingsUnderAncestorsInTx(ctx, tx, target, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
				return nil, nil, err
			}
		}
		return expandByParentChildDescendantsInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen)
	default:
		return nil, nil, nil
	}
}

// appendSiblingsUnderAncestorsInTx seeds every existing parent-child child of
// parent AND of each of parent's own ancestors (of either kind) for recompute.
//
// A parent-child edge onto a parent that BLOCKS on the new child reclassifies
// that blocking reason from exogenous to subtree-derived, and the cascade legs
// propagate only exogenous blockedness (gastownhall/beads#6506,
// parentsExplainedBySubtreeSQL). So writing or removing one edge can flip the
// answer for the parent's OTHER children, which no other seed in this walk
// reaches: the close-gate epic is built one child at a time, and the second
// edge is what un-darkens the first child.
//
// The walk goes all the way UP because the exogeneity test is over the whole
// SUBTREE, not over direct children. Hanging G under C changes nothing about C
// but everything about any ANCESTOR of C that blocks on G: that reason just
// moved inside its subtree, so the ancestor stops darkening its own children.
// The reviewer's depth-2 lock is exactly this shape (P blocks G; pc C -> P,
// C2 -> P, G -> C), and only P's sibling set — not C's — carries the flip.
// Seeding each ancestor's whole sibling set, which
// expandByParentChildDescendantsInTx then expands to their subtrees, is what
// keeps the incremental write path agreeing with the full repair.
func appendSiblingsUnderAncestorsInTx(
	ctx context.Context, tx DBTX,
	parent string,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	parents, err := ancestorChainInTx(ctx, tx, parent)
	if err != nil {
		return err
	}
	if len(parents) == 0 {
		return nil
	}
	// The parents' own kinds are not known here, so probe both target columns;
	// the one that does not match a parent simply returns no rows.
	for _, w := range []struct {
		depTable, parentCol string
		seed                *[]string
		seen                map[string]bool
	}{
		{"dependencies", "depends_on_issue_id", issueSeed, issueSeen},
		{"wisp_dependencies", "depends_on_issue_id", wispSeed, wispSeen},
		{"dependencies", "depends_on_wisp_id", issueSeed, issueSeen},
		{"wisp_dependencies", "depends_on_wisp_id", wispSeed, wispSeen},
	} {
		if err := appendChildrenInTx(ctx, tx, w.depTable, w.parentCol, parents, w.seen, w.seed); err != nil {
			return err
		}
	}
	return nil
}

// ancestorChainInTx returns id, plus every parent-child ancestor of id THAT
// CARRIES A BLOCKING REASON OF ITS OWN — a dependency row that is not
// parent-child. Order is not meaningful.
//
// The filter is what keeps the walk from being quadratic. Only an ancestor
// that holds a blocking reason can have that reason reclassified by an edge
// below it, so only such an ancestor's children can flip; an ancestor with
// nothing but hierarchy edges contributes seeds that can never change. Without
// the filter a 70-deep chain reseeds every ancestor's subtree on every edge
// written into it, which is O(depth x size) per write and times out.
//
// It walks with isAncestorInTx's own recursive members (reachabilityMembers in
// dependencies.go): one per dependency table, each an index probe on issue_id
// pinned by join hints, merged by UNION distinct, so a malformed diamond or
// cycle in the hierarchy terminates by unique reachable node rather than
// running away. The members project NULL for a row that is not parent-child,
// which the outer filter drops. Joining the frontier to a derived UNION of the
// two tables instead, this walk's first shape, is the scan #7224 removed from
// isAncestorInTx (minutes per walk at 100k edges), and it runs here on every
// parent-child write and merge replay. TestGraphWalkPlansHonorJoinHints
// (embedded) pins the lookup plan.
//
//nolint:gosec // G201: the members are built from constant table names and type filters.
func ancestorChainInTx(ctx context.Context, tx DBTX, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	query := fmt.Sprintf(`
		WITH RECURSIVE ancestors(node) AS (
			SELECT ?
			UNION
			%s
		)
		SELECT node FROM ancestors
		WHERE node IS NOT NULL
		  AND ( node = ?
		     OR EXISTS (SELECT 1 FROM dependencies x
		                WHERE x.issue_id = ancestors.node AND x.type <> 'parent-child')
		     OR EXISTS (SELECT 1 FROM wisp_dependencies x
		                WHERE x.issue_id = ancestors.node AND x.type <> 'parent-child') )
	`, reachabilityMembers("ancestors", cycleDetectionTables(), "d.type = 'parent-child'"))

	rows, err := tx.QueryContext(ctx, query, id, id)
	if err != nil {
		return nil, fmt.Errorf("load ancestor chain of %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var node string
		if err := rows.Scan(&node); err != nil {
			return nil, fmt.Errorf("scan ancestor chain of %s: %w", id, err)
		}
		out = append(out, node)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ancestor chain rows for %s: %w", id, err)
	}
	return out, nil
}

func loadBlockingDependersInTx(
	ctx context.Context, tx DBTX,
	targetCol, id string,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	return loadBlockingDependersForIDsInTx(ctx, tx, targetCol, []string{id}, issueSeed, issueSeen, wispSeed, wispSeen)
}

//nolint:gosec // G201: targetCol is one of two constant column names.
func loadBlockingDependersForIDsInTx(
	ctx context.Context, tx DBTX,
	targetCol string, ids []string,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	if len(ids) == 0 {
		return nil
	}
	tables := []struct {
		table  string
		seed   *[]string
		seen   map[string]bool
		errCtx string
	}{
		{"dependencies", issueSeed, issueSeen, "load issue dependers"},
		{"wisp_dependencies", wispSeed, wispSeen, "load wisp dependers"},
	}
	for _, id := range ids {
		for _, t := range tables {
			query := fmt.Sprintf(`
				SELECT issue_id FROM %s
				WHERE %s = ?
				  AND (type = 'blocks' OR type = 'conditional-blocks')
			`, t.table, targetCol)
			rows, err := tx.QueryContext(ctx, query, id)
			if err != nil {
				return fmt.Errorf("%s: query: %w", t.errCtx, err)
			}
			for rows.Next() {
				var dependerID string
				if err := rows.Scan(&dependerID); err != nil {
					_ = rows.Close()
					return fmt.Errorf("%s: scan: %w", t.errCtx, err)
				}
				if !t.seen[dependerID] {
					t.seen[dependerID] = true
					*t.seed = append(*t.seed, dependerID)
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("%s: rows: %w", t.errCtx, err)
			}
		}
	}
	return nil
}

func AffectedByDeletionInTx(
	ctx context.Context, tx DBTX,
	deletedIssues, deletedWisps []string,
) ([]string, []string, error) {
	if len(deletedIssues) == 0 && len(deletedWisps) == 0 {
		return nil, nil, nil
	}

	issueSeen := make(map[string]bool, len(deletedIssues))
	wispSeen := make(map[string]bool, len(deletedWisps))
	for _, id := range deletedIssues {
		issueSeen[id] = true
	}
	for _, id := range deletedWisps {
		wispSeen[id] = true
	}
	var issueSeed, wispSeed []string

	if err := loadBlockingDependersForIDsInTx(ctx, tx, "depends_on_issue_id", deletedIssues, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	if err := loadBlockingDependersForIDsInTx(ctx, tx, "depends_on_wisp_id", deletedWisps, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}

	if err := loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_issue_id", deletedIssues, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	if err := loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_wisp_id", deletedWisps, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
		return nil, nil, err
	}
	for _, id := range deletedIssues {
		if err := loadWaitersWhoseSpawnerIsParentOfInTx(ctx, tx, id, false, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
			return nil, nil, err
		}
	}
	for _, id := range deletedWisps {
		if err := loadWaitersWhoseSpawnerIsParentOfInTx(ctx, tx, id, true, &issueSeed, issueSeen, &wispSeed, wispSeen); err != nil {
			return nil, nil, err
		}
	}

	for _, w := range []struct {
		depTable, parentCol string
		parentIDs           []string
		seed                *[]string
		seen                map[string]bool
	}{
		{"dependencies", "depends_on_issue_id", deletedIssues, &issueSeed, issueSeen},
		{"wisp_dependencies", "depends_on_issue_id", deletedIssues, &wispSeed, wispSeen},
		{"dependencies", "depends_on_wisp_id", deletedWisps, &issueSeed, issueSeen},
		{"wisp_dependencies", "depends_on_wisp_id", deletedWisps, &wispSeed, wispSeen},
	} {
		if err := appendChildrenInTx(ctx, tx, w.depTable, w.parentCol, w.parentIDs, w.seen, w.seed); err != nil {
			return nil, nil, err
		}
	}

	return expandByParentChildDescendantsInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen)
}

func expandByParentChildDescendantsInTx(
	ctx context.Context, tx DBTX,
	issueSeed, wispSeed []string,
	issueSeen, wispSeen map[string]bool,
) ([]string, []string, error) {
	return expandByParentChildDescendantsSkippingInTx(ctx, tx, issueSeed, wispSeed, issueSeen, wispSeen, "", false)
}

// expandByParentChildDescendantsSkippingInTx is expandByParentChildDescendantsInTx
// for a caller that already holds the children of seed row skip (and has put
// them in the seeds): skip's children are not read again, while skip itself
// stays in the result like any seed. skipWisp names skip's plane. One id can
// be held by a row in each plane, and the caller holds the children of the
// row in skip's plane only, so skip is dropped from that plane's queue alone;
// a row in the other plane with the same id has its children read like any
// seed's. An empty skip skips nothing.
func expandByParentChildDescendantsSkippingInTx(
	ctx context.Context, tx DBTX,
	issueSeed, wispSeed []string,
	issueSeen, wispSeen map[string]bool,
	skip string, skipWisp bool,
) ([]string, []string, error) {
	issueQueue := issueSeed
	wispQueue := wispSeed
	issueHead, wispHead := 0, 0
	// parents is the batch whose children are still to be read; wispBatch
	// says which plane's queue the batch came from.
	parents := func(batch []string, wispBatch bool) []string {
		if skip == "" || wispBatch != skipWisp {
			return batch
		}
		return dropID(batch, skip)
	}

	for issueHead < len(issueQueue) || wispHead < len(wispQueue) {
		if issueHead < len(issueQueue) {
			end := issueHead + queryBatchSize
			if end > len(issueQueue) {
				end = len(issueQueue)
			}
			batch := issueQueue[issueHead:end]
			issueHead = end

			if err := appendChildrenInTx(ctx, tx, "dependencies", "depends_on_issue_id", parents(batch, false), issueSeen, &issueQueue); err != nil {
				return nil, nil, err
			}
			if err := appendChildrenInTx(ctx, tx, "wisp_dependencies", "depends_on_issue_id", parents(batch, false), wispSeen, &wispQueue); err != nil {
				return nil, nil, err
			}
		}
		if wispHead < len(wispQueue) {
			end := wispHead + queryBatchSize
			if end > len(wispQueue) {
				end = len(wispQueue)
			}
			batch := wispQueue[wispHead:end]
			wispHead = end

			if err := appendChildrenInTx(ctx, tx, "dependencies", "depends_on_wisp_id", parents(batch, true), issueSeen, &issueQueue); err != nil {
				return nil, nil, err
			}
			if err := appendChildrenInTx(ctx, tx, "wisp_dependencies", "depends_on_wisp_id", parents(batch, true), wispSeen, &wispQueue); err != nil {
				return nil, nil, err
			}
		}
	}
	return issueQueue, wispQueue, nil
}

//nolint:gosec // G201: depTable and parentCol come from constant call sites.
func appendChildrenInTx(
	ctx context.Context, tx DBTX,
	depTable, parentCol string,
	parentIDs []string,
	seen map[string]bool, queue *[]string,
) error {
	if len(parentIDs) == 0 {
		return nil
	}
	// One IN-list read per chunk of parents rather than one read per parent.
	// The set of children found does not depend on how the parents are
	// grouped; only the order they join the queue can, and every caller
	// treats the queue as a set to recompute.
	for start := 0; start < len(parentIDs); start += queryBatchSize {
		end := min(start+queryBatchSize, len(parentIDs))
		placeholders, args := buildSQLInClause(parentIDs[start:end])
		query := fmt.Sprintf(`
			SELECT issue_id FROM %s
			WHERE type = 'parent-child'
			  AND %s IN (%s)
		`, depTable, parentCol, placeholders)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("expand children from %s on %s: %w", depTable, parentCol, err)
		}
		for rows.Next() {
			var childID string
			if err := rows.Scan(&childID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("expand children: scan: %w", err)
			}
			if !seen[childID] {
				seen[childID] = true
				*queue = append(*queue, childID)
			}
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("expand children: rows: %w", err)
		}
	}
	return nil
}

func loadWaitersWhoseSpawnerIsParentOfInTx(
	ctx context.Context, tx DBTX,
	childID string, childIsWisp bool,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	depTable := "dependencies"
	if childIsWisp {
		depTable = "wisp_dependencies"
	}
	//nolint:gosec // G201: depTable is one of two constant values.
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT depends_on_issue_id, depends_on_wisp_id
		FROM %s
		WHERE issue_id = ? AND type = 'parent-child'
	`, depTable), childID)
	if err != nil {
		return fmt.Errorf("waiters on parent of %s: load parents: %w", childID, err)
	}
	var issueParentIDs, wispParentIDs []string
	for rows.Next() {
		var ip, wp sql.NullString
		if err := rows.Scan(&ip, &wp); err != nil {
			_ = rows.Close()
			return fmt.Errorf("waiters on parent of %s: scan: %w", childID, err)
		}
		if ip.Valid {
			issueParentIDs = append(issueParentIDs, ip.String)
		}
		if wp.Valid {
			wispParentIDs = append(wispParentIDs, wp.String)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("waiters on parent of %s: rows: %w", childID, err)
	}

	if len(issueParentIDs) > 0 {
		if err := loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_issue_id", issueParentIDs, issueSeed, issueSeen, wispSeed, wispSeen); err != nil {
			return err
		}
	}
	if len(wispParentIDs) > 0 {
		if err := loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_wisp_id", wispParentIDs, issueSeed, issueSeen, wispSeed, wispSeen); err != nil {
			return err
		}
	}
	return nil
}

func loadWaitersOnSpawnerIDsInTx(
	ctx context.Context, tx DBTX,
	spawnerIDs []string,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	if err := loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_issue_id", spawnerIDs, issueSeed, issueSeen, wispSeed, wispSeen); err != nil {
		return err
	}
	return loadWaitersOnSpawnerIDsByColInTx(ctx, tx, "depends_on_wisp_id", spawnerIDs, issueSeed, issueSeen, wispSeed, wispSeen)
}

//nolint:gosec // G201: targetCol is one of two constant column names.
func loadWaitersOnSpawnerIDsByColInTx(
	ctx context.Context, tx DBTX,
	targetCol string, spawnerIDs []string,
	issueSeed *[]string, issueSeen map[string]bool,
	wispSeed *[]string, wispSeen map[string]bool,
) error {
	if len(spawnerIDs) == 0 {
		return nil
	}
	tables := []struct {
		table  string
		seed   *[]string
		seen   map[string]bool
		errCtx string
	}{
		{"dependencies", issueSeed, issueSeen, "load issue waiters"},
		{"wisp_dependencies", wispSeed, wispSeen, "load wisp waiters"},
	}
	for _, spawnerID := range spawnerIDs {
		for _, t := range tables {
			query := fmt.Sprintf(`
				SELECT issue_id FROM %s
				WHERE type = 'waits-for' AND %s = ?
			`, t.table, targetCol)
			rows, err := tx.QueryContext(ctx, query, spawnerID)
			if err != nil {
				if optionalBlockedTable(t.table) && isTableNotExistError(err) {
					continue
				}
				return fmt.Errorf("%s: query: %w", t.errCtx, err)
			}
			for rows.Next() {
				var waiterID string
				if err := rows.Scan(&waiterID); err != nil {
					_ = rows.Close()
					return fmt.Errorf("%s: scan: %w", t.errCtx, err)
				}
				if !t.seen[waiterID] {
					t.seen[waiterID] = true
					*t.seed = append(*t.seed, waiterID)
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("%s: rows: %w", t.errCtx, err)
			}
		}
	}
	return nil
}
