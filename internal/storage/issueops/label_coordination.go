package issueops

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"

	publicops "github.com/steveyegge/beads/issueops"
)

const (
	labelCoordinationKeyPrefix     = "label-coordination/"
	labelCoordinationKeyVersion    = "v1"
	labelCoordinationDurableTier   = "labels"
	labelCoordinationEphemeralTier = "wisp_labels"
	labelCoordinationShardCount    = 1 << 12
)

// TouchLabelCoordinationInTx rewrites the clone-local coordination cell that
// guards one issue's label set (GH#5657).
//
// Label rows alone do not make two overlapping label edits conflict: Dolt
// merges two transactions that each delete the same row and insert different
// rows, so two writers that both replaced {a} committed {x, y}. The edits that
// lose an update this way are the ones that decide which labels to delete from
// the set they read: a whole-set replacement (LabelPatch.Replace on the direct
// route, the label use case's SetLabels on the uow route) and a prefix removal
// (LabelPatch.RemovePrefixes, which `bd set-state` sends). Such an edit
// rewrites this cell once, with a fresh value, in the SAME transaction, when
// it changes the set. A second such edit overlapping it on the same issue then
// fails its commit with a serialization error, and its update path replays it
// against the committed set: withRetryTx on the direct route (Lifecycle.Update
// and ApplyBatch), RunTx on the uow route.
//
// An add or remove of named labels (LabelPatch.Add and Remove, AddLabelInTx and
// RemoveLabelInTx, the uow label repository's Insert and Delete) reads nothing
// it acts on, so it leaves the cell alone and never conflicts through it. That
// keeps the transactions that write labels this way without a replay (`bd
// label propagate`, `bd cook --persist`, the tracker's direct-route label
// sync) exactly as conflict-free as before. Such an edit overlapping a
// replacement still merges row by row: a single named label lands as if it ran
// before or after the replacement, while an edit of several named labels can
// interleave with it, as any two label edits could before the cell.
//
// The bulk label writers do not take part either: a rename across issues
// (renameLabelInPlane), the create/import label upsert and a promote or demote
// between planes write label rows without touching the cell, so one of them
// overlapping a replacement can still commit the union.
//
// table is the label table the edit writes (labels or wisp_labels), and tx
// must be the transaction that writes the label rows: a cell written on
// another session would not conflict with anything. local_metadata is ignored
// for Dolt publication, so the cell never reaches a commit or a remote;
// ignored tables still take part in SQL transaction conflicts.
func TouchLabelCoordinationInTx(ctx context.Context, tx DBTX, issueID, table string) error {
	if issueID == "" {
		return fmt.Errorf("touch label coordination: issue ID must not be empty")
	}
	if table != labelCoordinationDurableTier && table != labelCoordinationEphemeralTier {
		return fmt.Errorf("touch label coordination: unsupported table %q", table)
	}
	key := labelCoordinationKey(issueID, table)
	if _, err := tx.ExecContext(ctx,
		"REPLACE INTO local_metadata (`key`, value) VALUES (?, ?)", key, strconv.FormatInt(FreshRowLock(), 10)); err != nil {
		return fmt.Errorf("touch label coordination for %s: %w", table, err)
	}
	return nil
}

// TouchLifecycleGuardInTx orders row changes and generated creates against
// a guarded label edit. A generated ID may have belonged to a row the edit
// read before a delete or rename. Use one cell per ID across both planes:
// unrelated IDs must never collide here, since RunInTransaction cannot
// replay a batch or molecule callback after a serialization failure.
func TouchLifecycleGuardInTx(ctx context.Context, tx DBTX, id string) error {
	return SetLocalMetadataInTx(ctx, tx, lifecycleGuardKey(id), strconv.FormatInt(FreshRowLock(), 10))
}

// ClearLifecycleGuardsInTx removes the clone-local cells with their rows.
// A replacement gets a fresh stamp on create, so cleanup cannot hide reuse
// from an edit that is still holding the old snapshot.
func ClearLifecycleGuardsInTx(ctx context.Context, tx DBTX, ids []string) error {
	for start := 0; start < len(ids); start += queryBatchSize {
		batch := ids[start:min(start+queryBatchSize, len(ids))]
		keys := make([]string, len(batch))
		for i, id := range batch {
			keys[i] = lifecycleGuardKey(id)
		}
		in, args := buildSQLInClause(keys)
		if _, err := tx.ExecContext(ctx, "DELETE FROM local_metadata WHERE `key` IN ("+in+")", args...); err != nil {
			return fmt.Errorf("clear lifecycle guards: %w", err)
		}
	}
	return nil
}

// CoordinateGuardedLabelsInTx joins the row's lifecycle cell and the
// existing create shard used by strict creates, explicit upserts and moves.
// Neither write advances the issue revision.
func CoordinateGuardedLabelsInTx(ctx context.Context, tx DBTX, issueID string) error {
	stamp := strconv.FormatInt(FreshRowLock(), 10)
	_, err := tx.ExecContext(ctx, "REPLACE INTO local_metadata (`key`, value) VALUES (?, ?), (?, ?)",
		issueCreateCoordinationKey(issueID), stamp, lifecycleGuardKey(issueID), stamp)
	if err != nil {
		return fmt.Errorf("coordinate guarded labels: %w", err)
	}
	return nil
}

func lifecycleGuardKey(issueID string) string {
	// Keep even long IDs within local_metadata's key length limit.
	return fmt.Sprintf("lifecycle-guard/v2/%x", sha256.Sum256([]byte(issueID)))
}

// RecordLifecycleEventInTx replaces RecordEventInTx for changes to an
// existing issue's row_lock. Coordinate even when journaling is disabled:
// otherwise a label writer that read the old row can commit after this
// transaction without replaying its guards.
func RecordLifecycleEventInTx(ctx context.Context, tx DBTX, op EventOp, id, actor string) error {
	// A strict create already took the ID cell in this transaction. A
	// later update of that row still emits its journal event.
	created, _ := ctx.Value(batchCreatedRowsKey{}).(map[string]bool)
	if _, ok := created[id]; !ok {
		if err := TouchLifecycleGuardInTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return RecordEventInTx(ctx, tx, op, id, actor)
}

// labelCoordinationKey names the cell for issueID's labels in table. A tier
// has 4096 shard rows, bounding the clone-local state at 8192 rows; the same
// issue always resolves to the same shard. A hash collision between two issues
// only makes two set-reading edits on them conflict, which their update paths
// replay; it never touches a named add or remove.
func labelCoordinationKey(issueID, table string) string {
	return fmt.Sprintf("%s%s/%s/%03x", labelCoordinationKeyPrefix, labelCoordinationKeyVersion, table, labelCoordinationShard(issueID))
}

func labelCoordinationShard(issueID string) uint16 {
	sum := sha256.Sum256([]byte(issueID))
	return uint16(sum[0])<<4 | uint16(sum[1])>>4
}

// labelPatchReadsTheSet reports whether patch decides which labels to delete
// from the set it read: a whole-set replacement or a non-empty prefix removal
// (an empty prefix matches nothing). Only such a patch rewrites the
// coordination cell; see TouchLabelCoordinationInTx.
func labelPatchReadsTheSet(patch publicops.LabelPatch) bool {
	if patch.Replace.Set {
		return true
	}
	for _, prefix := range patch.RemovePrefixes {
		if prefix != "" {
			return true
		}
	}
	return false
}
