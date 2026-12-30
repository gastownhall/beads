package versioncontrolops

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// CommitPendingOnConn Dolt-commits everything pending in the working set on
// db (DOLT_COMMIT('-Am')), and reports whether it made a commit. It is the
// connection-level body of the proxied-server route's explicit commit points:
// `bd dolt commit` (runDoltCommitProxiedServer, GH#4995), and the pre-pull
// (GH#2474) and pre-push (GH#5433) commits, which a pull needs because Dolt
// refuses to merge over uncommitted changes to the tables it merges, and a
// push needs because it publishes only commits.
//
// "-A" is deliberate and is server mode's behavior: on a shared server the
// working set can hold other clients' rows that are SQL-committed but not yet
// Dolt-committed (dolt.auto-commit=batch or off), and they are committed here
// under this author. That is the documented parity with server mode's
// runSyncLoop, not a new hazard.
//
// Nothing pending returns (false, nil) without issuing the CALL: an empty
// DOLT_COMMIT is rejected server-side with "nothing to commit" and floods the
// server log. Dolt can still report "nothing to commit" when dolt_status
// showed changes (only dolt-ignored or unstageable ones), and that is (false,
// nil) too. author may be empty, which omits --author and leaves attribution
// to the session (see StageAndCommit).
//
// The CALL goes through schema.DrainCall: db is a pinned session the caller
// keeps using, so a failed CALL must not leave its result sets unread on it
// (GH#5556).
func CommitPendingOnConn(ctx context.Context, db DBConn, message, author string) (committed bool, err error) {
	pending, err := issueops.HasPendingChanges(ctx, db)
	if err != nil {
		return false, err
	}
	if !pending {
		return false, nil
	}
	if author == "" {
		err = schema.DrainCall(ctx, db, "CALL DOLT_COMMIT('-Am', ?)", message)
	} else {
		err = schema.DrainCall(ctx, db, "CALL DOLT_COMMIT('-Am', ?, '--author', ?)", message, author)
	}
	if err != nil {
		if issueops.IsNothingToCommitError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
