package issueops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

const (
	// dependencyGraphLockPrefix namespaces the lock: GET_LOCK names are
	// server-wide, and one server can hold several beads databases.
	dependencyGraphLockPrefix = "bd_dep_graph:"
	// dependencyGraphLockWait bounds the whole wait. It is several times the
	// 15s a holder may spend retrying its own write.
	dependencyGraphLockWait = 60 * time.Second
	// dependencyGraphLockPollSeconds is the wait of one GET_LOCK call. It stays
	// well under the 10s read deadline of the server-mode pool, which would
	// otherwise cut a longer wait off as an i/o timeout.
	dependencyGraphLockPollSeconds = 1
	// dependencyGraphLockReleaseTimeout bounds RELEASE_LOCK, which runs on its
	// own context so that a canceled caller still releases.
	dependencyGraphLockReleaseTimeout = 5 * time.Second
)

// ErrDependencyGraphLockUnavailable reports that the write never started,
// because the dependency graph lock could not be taken in time.
var ErrDependencyGraphLockUnavailable = errors.New("dependency graph lock unavailable")

// AddsSchedulingEdge reports whether any edge can close a scheduling cycle.
func AddsSchedulingEdge(edges []publicops.DependencyEdge) bool {
	for _, edge := range edges {
		if types.IsSchedulingEdge(edge.Type) {
			return true
		}
	}
	return false
}

// SetsParent reports whether patch moves an issue under a parent, which writes
// a parent-child edge.
func SetsParent(patch publicops.IssuePatch) bool {
	return patch.ParentID.Set && patch.ParentID.Value != ""
}

// BatchAddsSchedulingEdge reports whether any item can close a scheduling cycle.
func BatchAddsSchedulingEdge(items []publicops.ApplyItem) bool {
	for _, item := range items {
		if item.DepAdd != nil && types.IsSchedulingEdge(item.DepAdd.Type) ||
			item.Update != nil && SetsParent(item.Update.Patch) {
			return true
		}
	}
	return false
}

// WithDependencyGraphLock runs fn while conn's session holds the lock of its
// database's scheduling graph.
//
// The cycle check reads the whole graph and the write inserts one row, so two
// transactions that each add a different edge of the same cycle both pass the
// check on their own snapshot, and Dolt merges both commits without a
// conflict. fn must therefore begin its transaction and commit it: the next
// holder's snapshot then contains this one's edges.
//
// The lock covers the graph, not the two issues, because a cycle of three or
// more can be closed by writers that have no issue in common.
func WithDependencyGraphLock(ctx context.Context, conn *sql.Conn, fn func() error) error {
	var database sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		return fmt.Errorf("dependency graph lock: select database(): %w", err)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(database.String)))
	name := fmt.Sprintf("%s%016x", dependencyGraphLockPrefix, h.Sum64())

	for deadline := time.Now().Add(dependencyGraphLockWait); ; {
		var locked sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, dependencyGraphLockPollSeconds).Scan(&locked); err != nil {
			return fmt.Errorf("%w: %w", ErrDependencyGraphLockUnavailable, err)
		}
		if locked.Valid && locked.Int64 == 1 {
			break
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: timed out after %s", ErrDependencyGraphLockUnavailable, dependencyGraphLockWait)
		}
	}
	defer releaseDependencyGraphLock(conn, name)

	return fn()
}

// releaseDependencyGraphLock discards the connection when the release is not
// confirmed: a pooled session that still held the lock would block every other
// writer.
func releaseDependencyGraphLock(conn *sql.Conn, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), dependencyGraphLockReleaseTimeout)
	defer cancel()

	var released sql.NullInt64
	err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", name).Scan(&released)
	if err != nil || !released.Valid || released.Int64 != 1 {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}
