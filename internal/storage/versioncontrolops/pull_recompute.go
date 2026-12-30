package versioncontrolops

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage/issueops"
)

// PullRecomputeCommitMsg is the Dolt commit message the post-pull is_blocked
// recompute lands under, in every mode.
const PullRecomputeCommitMsg = "bd: recompute is_blocked after pull"

// RecomputeBlockedAfterPullOnConn recomputes the denormalized is_blocked
// column for the rows a pull's merge changed (bd-6dnrw.3), on a caller's
// connection, and commits the result. It is the proxied-server route's dual of
// the server and embedded stores' recomputeBlockedAfterPull.
//
// WHY A PULL NEEDS IT. is_blocked is maintained only by the local write paths,
// so a merge that combines one clone's "blocker X closed" with another's "Y
// depends on X" leaves Y.is_blocked=1 (written by the clone that still saw X
// open) against a closed X, and `bd ready` trusts the column. preHead is the
// branch head before the pull (BranchHash); empty degrades to a full
// recompute, and an unchanged head with a clean working set is a no-op.
//
// The recompute runs in its own transaction. When it fails, the merge it
// covers is already committed, so the next pull's scoped recompute would read
// the lost window as "nothing merged" forever; a marker is left, best effort
// and in a transaction of its own, so the next recompute widens its window
// (bd-578h9.11). The recompute's error is what is returned.
//
// The commit stages `issues` alone, the embedded path's shape, not the server
// store's commit of the whole working set: on a shared server the working set
// can hold other clients' SQL-committed, not yet Dolt-committed rows, and a
// commit whose whole content is a derived flag must not sweep them in. The
// derived values converge (every clone computes the same flag from the same
// merged graph), so committing them is merge-safe. author may be empty,
// which omits --author (see StageAndCommit).
func RecomputeBlockedAfterPullOnConn(ctx context.Context, conn TxConn, preHead, author string) error {
	if err := recomputeBlockedAfterMergeOnConn(ctx, conn, preHead); err != nil {
		markBlockedRecomputePendingOnConn(ctx, conn, preHead)
		return err
	}
	if err := StageAndCommit(ctx, conn, map[string]bool{"issues": true}, PullRecomputeCommitMsg, author); err != nil {
		return fmt.Errorf("commit is_blocked recompute: %w", err)
	}
	return nil
}

func recomputeBlockedAfterMergeOnConn(ctx context.Context, conn TxConn, preHead string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin is_blocked recompute: %w", err)
	}
	if err := issueops.RecomputeIsBlockedAfterMergeInTx(ctx, tx, preHead); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit is_blocked recompute: %w", err)
	}
	return nil
}

// markBlockedRecomputePendingOnConn best-effort records a failed post-merge
// recompute (issueops.MarkIsBlockedRecomputePendingInTx). Its failure is
// dropped: the recompute error the caller returns is what matters.
func markBlockedRecomputePendingOnConn(ctx context.Context, conn TxConn, preHead string) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	if err := issueops.MarkIsBlockedRecomputePendingInTx(ctx, tx, preHead); err != nil {
		_ = tx.Rollback()
		return
	}
	_ = tx.Commit()
}
