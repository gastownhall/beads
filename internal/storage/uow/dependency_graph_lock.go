package uow

import (
	"context"
	"errors"
	"fmt"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
)

// errDependencyGraphLockUnreachable is errDeleteFenceUnreachable for the
// dependency graph lock: a wiring defect, refused before anything is written.
var errDependencyGraphLockUnreachable = errors.New("dependency graph lock: no provider on the chain holds the lock")

// withDependencyGraphLock runs fn, a whole RunTxResult, under the dependency
// graph lock. The lock has a connection of its own, as in withDeleteFence, and
// shares that fence's limit: a caller canceled in the middle of its commit
// releases the lock before the server has finished that commit.
func withDependencyGraphLock[T any](ctx context.Context, p UnitOfWorkProvider, fn func() (T, error)) (T, error) {
	var result T
	target, ok := fenceTarget(p)
	if !ok {
		return result, fmt.Errorf("%w (%T)", errDependencyGraphLockUnreachable, p)
	}
	db, err := target.pool()
	if err != nil {
		return result, fmt.Errorf("dependency graph lock: %w", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return result, fmt.Errorf("dependency graph lock: acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	err = storageissueops.WithDependencyGraphLock(ctx, conn, func() error {
		var err error
		result, err = fn()
		return err
	})
	return result, err
}

// runGraphTxResult is RunTxResult for a write that can add scheduling edges.
func runGraphTxResult[T any](ctx context.Context, p UnitOfWorkProvider, work TxFuncResult[T]) (T, error) {
	return withDependencyGraphLock(ctx, p, func() (T, error) { return RunTxResult(ctx, p, work) })
}
