package versioncontrolops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/doltremote"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TxConn is a single session that can both open an explicit SQL transaction
// and run statements outside one: the proxied-server provider's pinned
// maintenance connection (uow.MaintenanceProvider.RunNonTx hands out a
// *sql.Conn). It is BlockedRecomputeConn under the name the pull primitives
// use; both *sql.Conn and *sql.DB satisfy it, but every caller of PullInTx
// must pass ONE session (a *sql.Conn), because the session flags PullInTx sets
// have to be visible to the transaction it opens.
type TxConn = BlockedRecomputeConn

// doltMergeSucceededMessage is the message DOLT_MERGE puts in its `message`
// column when it actually merged something; every other outcome (both
// spellings of the no-op) carries another message or none. It is the one
// stable positive upstream returns from all of its merged paths, so it is
// matched instead of enumerating the negatives. Kept identical to
// internal/storage/dolt's constant of the same name (pull_report.go), whose
// comment records the measurement behind it.
const doltMergeSucceededMessage = "merge successful"

// PullParams names what PullInTx fetches and merges.
type PullParams struct {
	// Remote is the Dolt remote to fetch from (e.g. "origin").
	Remote string
	// Branch is both the remote branch fetched and the local branch the
	// session is on. The merge target is the session's current branch; the
	// caller reads it (active_branch()) and passes it here so the tracking
	// ref and the error texts name the branch the merge lands on.
	Branch string
	// User, when non-empty, authenticates the fetch with --user (Hosted Dolt,
	// a remotesapi server enforcing CLONE_ADMIN). The password is read by the
	// Dolt server from its own environment; it never travels in the CALL.
	User string
	// BeforeMerge, when non-nil, runs inside the pull's transaction after the
	// fetch and before the merge, with the fetched tracking ref
	// ("remotes/<remote>/<branch>"). A non-nil error rolls the transaction
	// back and is returned unwrapped: it is the caller's refusal (the proxied
	// pre-merge schema guard), and the caller classifies it.
	//
	// Read the fetched commit by HASH, not by the ref's name. Inside this
	// transaction a read AS OF the tracking ref's name, and dolt_remote_branches,
	// still see the ref as it was before the fetch (measured on dolt 2.6), while
	// DOLT_HASHOF('<remote>/<branch>') and the merge see the fetched commit. So
	// resolve DOLT_HASHOF first and read AS OF that hash; a guard that read by
	// name would let the first pull after another clone's migration through.
	BeforeMerge func(ctx context.Context, tx *sql.Tx, trackingRef string) error
}

// MergeReport is what DOLT_MERGE itself said the pull did: the in-band answer
// to "did anything arrive", which an error alone cannot give (a pull that
// merged 400 commits and one that found the remote unchanged both succeed).
// It mirrors internal/storage/dolt's pullReport.
//
// It is the transport's own report and nothing more: a merge that succeeded
// on the wrong branch reports "merge successful" truthfully, so it does not
// replace VerifyPullLanded. When Reported is false every other field is
// meaningless, not merely zero.
type MergeReport struct {
	// Reported is true when DOLT_MERGE handed back a row at all.
	Reported bool
	// Merged is true when the engine says commits were merged.
	Merged bool
	// FastForward is DOLT_MERGE's fast_forward column: it distinguishes the
	// KIND of merge (a fast-forward from a three-way merge) and is 0 for both
	// no-ops, so it does not answer "did anything merge"; Merged does.
	FastForward bool
	// Conflicted is DOLT_MERGE's conflicts column, a 0/1 flag covering
	// conflicts and constraint violations alike. GetConflicts has the set.
	Conflicted bool
	// Message is the engine's own words, for error text and logs.
	Message string
}

// parseMergeReport reads the row CALL DOLT_MERGE returned. A nil row (the
// CALL returned no rows) reports nothing.
func parseMergeReport(row schema.CallRow) MergeReport {
	if row == nil {
		return MergeReport{}
	}
	message, _ := row.Str("message")
	conflicts, _ := row.Int("conflicts")
	fastForward, _ := row.Int("fast_forward")
	return MergeReport{
		Reported:    true,
		Merged:      message == doltMergeSucceededMessage,
		FastForward: fastForward != 0,
		Conflicted:  conflicts != 0,
		Message:     message,
	}
}

// RemoteTransferError marks the failure of the remote transfer itself (the
// CALL DOLT_FETCH of a pull), as distinct from a failure before it or of the
// local merge after it. A caller uses it to decide whether the failure is
// worth the server-environment note: on a proxied-server workspace the
// transfer runs in the Dolt server's process, with that process's
// credentials, so a transfer failure is the one class whose remedy is "look at
// the environment the server was started from".
//
// Err is already redacted (doltremote.RedactError): DOLT_FETCH's errors quote
// the remote's stored URL, credentials included.
type RemoteTransferError struct {
	// Procedure is the Dolt procedure that failed, e.g. "DOLT_FETCH".
	Procedure string
	// Remote is the remote's name, never its URL.
	Remote string
	// Err is the redacted failure, wrapped with the route's message.
	Err error
}

func (e *RemoteTransferError) Error() string { return e.Err.Error() }
func (e *RemoteTransferError) Unwrap() error { return e.Err }

// fetchCall builds the CALL DOLT_FETCH a pull runs: the statements server
// mode's sqlFetchCall and embedded mode's PullWithStrategy run, with --user
// only when the route authenticates as a Hosted Dolt user.
func fetchCall(user, remote, branch string) (string, []any) {
	if user != "" {
		return "CALL DOLT_FETCH('--user', ?, ?, ?)", []any{user, remote, branch}
	}
	return "CALL DOLT_FETCH(?, ?)", []any{remote, branch}
}

// PullInTx fetches p.Remote/p.Branch and merges the tracking ref into the
// session's current branch, settling the merge, all inside ONE explicit SQL
// transaction on conn. It is server mode's SQL pull route
// (DoltStore.pullWithAutoResolveUnchecked, fetchAndMergeTrackingRefInTx and
// settleMergeInTx in internal/storage/dolt) moved onto a caller's connection,
// for the proxied-server route, whose only handle on the server is the
// provider's pinned maintenance connection.
//
// WHY ONE TRANSACTION, and never the embedded MergeAndSettle. One dolt
// sql-server serves the CLI and every library client of the workspace (gc's
// controller, bd serve, SDK handles), and they all share main's working set.
// Under autocommit a merge that lands with conflicts is visible to every
// other session at once: their transaction commits fail until it is settled,
// and if bd dies mid-settle every client is wedged (GH#7839 is that bug on the
// server-mode CLI route). Inside one transaction the merge, the auto-resolve,
// the FK repair and the merge commit become visible together at tx.Commit, or
// not at all: a conflict the resolver declines rolls back and the working set
// is exactly as it was. Other sessions' transactions merge against the new
// working set at their own commit (Dolt's three-way transaction merge), as
// with any two concurrent bd writers.
//
// The pull is a fetch plus a merge of <remote>/<branch>, never CALL
// DOLT_PULL: Dolt's pull writes the stored remote URL, credentials included,
// into its merge commit message (bd-e2q8zs), and needs upstream tracking a
// remote added with DOLT_REMOTE('add') lacks (GH#3144). DOLT_MERGE gets no -m:
// its default message names only the ref.
//
// The session flags are the server route's:
//   - dolt_allow_commit_conflicts lets a conflicted merge stay inspectable in
//     the transaction instead of failing the statement;
//   - dolt_force_transaction_commit lets an FK-violating merge (one clone
//     deleted an issue, another added a child row) survive long enough for
//     TryRepairFKCascadeViolations (bd-6dnrw.4). That is why the violation
//     gate below is mandatory: with the flag on, committing without it would
//     persist a violated working set.
//
// Unlike the server route, whose connection is a throwaway it closes, conn is
// the caller's and goes back to the provider's pool when the caller is done,
// so both flags are reset to 0 once the transaction has ended. A pooled
// session left with dolt_force_transaction_commit=1 would let a later unit of
// work commit a violated working set. If the reset cannot run, a *sql.Conn is
// discarded rather than returned dirty (as the CLI pull's
// autoResolveConflictsAfterCLIPull does).
//
// Errors:
//   - a failed fetch is a *RemoteTransferError ("fetch from <remote>/<branch>:
//     ..."), redacted, with nothing merged;
//   - p.BeforeMerge's error, unwrapped;
//   - *MergeConflictsError when the resolver declined a conflict, carrying the
//     conflicts read before the rollback (bd-578h9.15: after it they are
//     gone);
//   - the unrepairable-violation error, or the merge statement's own error.
//
// Every failure rolls back. The report is returned only on success.
func PullInTx(ctx context.Context, conn TxConn, p PullParams) (MergeReport, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return MergeReport{}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer resetPullSessionFlags(ctx, conn)

	// Allow commits with conflicts so we can inspect and resolve them.
	if _, err := tx.ExecContext(ctx, "SET @@dolt_allow_commit_conflicts = 1"); err != nil {
		_ = tx.Rollback()
		return MergeReport{}, fmt.Errorf("failed to set dolt_allow_commit_conflicts: %w", err)
	}
	// bd-6dnrw.4: let an FK-violating merge land in the working set so the
	// cascade repair can apply; settlePullInTx refuses to commit anything the
	// repair did not fully clear.
	if _, err := tx.ExecContext(ctx, "SET @@dolt_force_transaction_commit = 1"); err != nil {
		_ = tx.Rollback()
		return MergeReport{}, fmt.Errorf("failed to set dolt_force_transaction_commit: %w", err)
	}

	// No withRemoteEnvGuards here, as on the server route: the fetch runs in
	// the Dolt server's process, not this one, so scrubbing this process's
	// git environment would protect nothing.
	query, args := fetchCall(p.User, p.Remote, p.Branch)
	if err := schema.DrainCall(ctx, tx, query, args...); err != nil {
		_ = tx.Rollback()
		return MergeReport{}, &RemoteTransferError{
			Procedure: "DOLT_FETCH",
			Remote:    p.Remote,
			Err:       fmt.Errorf("fetch from %s/%s: %w", p.Remote, p.Branch, doltremote.RedactError(err)),
		}
	}

	if p.BeforeMerge != nil {
		if err := p.BeforeMerge(ctx, tx, "remotes/"+p.Remote+"/"+p.Branch); err != nil {
			_ = tx.Rollback()
			return MergeReport{}, err
		}
	}

	// DOLT_MERGE's row is the engine's only in-band account of what the pull
	// did: it succeeds whether it merged or was already up to date (ga-bq9zd).
	mergeRow, mergeErr := schema.CallReturningRow(ctx, tx, "CALL DOLT_MERGE(?)", p.Remote+"/"+p.Branch)
	report := parseMergeReport(mergeRow)
	// DOLT_MERGE reports the ordinary no-op as a message with a nil error;
	// Dolt's squash path still returns "Already up to date." as a real error,
	// and that is what this clears.
	if mergeErr != nil && strings.Contains(mergeErr.Error(), "up to date") {
		mergeErr = nil
	}
	if err := settlePullInTx(ctx, tx, mergeErr); err != nil {
		return MergeReport{}, err
	}
	return report, nil
}

// settlePullInTx is DoltStore.settleMergeInTx on a caller's transaction: it
// auto-resolves the safe conflict classes, repairs FK cascade violations, and
// concludes and commits the merge, or rolls back when anything needs the
// operator. mergeErr is the merge statement's own error; it is surfaced
// whenever nothing was resolved or repaired. The decision logic, and its
// error texts, are the server route's verbatim, so the two routes cannot
// disagree about what a pull may leave behind. tx ends (commit or rollback)
// on every path.
func settlePullInTx(ctx context.Context, tx *sql.Tx, mergeErr error) error {
	// Check for merge conflicts regardless of whether the merge errored:
	// some Dolt versions error on conflicts, others leave them in the
	// working set.
	resolved, resolveErr := TryAutoResolveMergeConflicts(ctx, tx)
	if resolveErr != nil {
		_ = tx.Rollback()
		if mergeErr != nil {
			return mergeErr
		}
		return resolveErr
	}

	// bd-578h9.15: conflicts the resolver declined are the operator's.
	// Capture them BEFORE the rollback wipes the merge state; the resolver
	// pre-screens every table before resolving any, so a declined resolve
	// leaves dolt_conflicts fully intact here.
	if !resolved {
		if conflicts, cErr := GetConflicts(ctx, tx); cErr == nil && len(conflicts) > 0 {
			_ = tx.Rollback()
			return &MergeConflictsError{Conflicts: conflicts, MergeErr: mergeErr}
		}
	}

	// bd-6dnrw.4: repair FK cascade violations the merge produced. Unrepaired
	// violations MUST NOT be committed.
	repairedViol, hadViol, violErr := TryRepairFKCascadeViolations(ctx, tx)
	if violErr != nil {
		_ = tx.Rollback()
		if mergeErr != nil {
			return mergeErr
		}
		return violErr
	}
	if hadViol && !repairedViol {
		_ = tx.Rollback()
		if mergeErr != nil {
			return mergeErr
		}
		return fmt.Errorf("pull merge left constraint violations bd cannot auto-repair; inspect dolt_constraint_violations and resolve before retrying")
	}

	if mergeErr != nil && !resolved && !repairedViol {
		// The merge failed for a non-conflict reason.
		_ = tx.Rollback()
		return mergeErr
	}

	// Conclude the merge only now, after the FK repair: DOLT_COMMIT refuses a
	// violated working set (bd-578h9.14), and a merge the repair alone settled
	// is concluded with its full result too (GH#7811).
	if err := CommitSettledMerge(ctx, tx, resolved, repairedViol); err != nil {
		_ = tx.Rollback()
		if mergeErr != nil {
			return mergeErr
		}
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pull merge settlement: %w", err)
	}
	return nil
}

// rawConn is the part of *sql.Conn resetPullSessionFlags uses to discard a
// session it could not reset.
type rawConn interface {
	Raw(f func(driverConn any) error) error
}

// resetPullSessionFlags returns the two session flags PullInTx set to their
// defaults, after its transaction has ended. See PullInTx for why the reset is
// not optional on a pooled connection. A session the reset fails on is marked
// bad (driver.ErrBadConn) so database/sql closes it instead of pooling it.
func resetPullSessionFlags(ctx context.Context, conn TxConn) {
	_, err1 := conn.ExecContext(ctx, "SET @@dolt_allow_commit_conflicts = 0")
	_, err2 := conn.ExecContext(ctx, "SET @@dolt_force_transaction_commit = 0")
	if err := errors.Join(err1, err2); err != nil {
		if rc, ok := conn.(rawConn); ok {
			_ = rc.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
}
