package main

import (
	"context"
	"errors"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/validation"
	publicops "github.com/steveyegge/beads/issueops"
)

// validateIssueUpdatable checks if an issue can be updated.
//
// It is the CLI-only template guard that bd comment, bd note, bd priority and
// bd tag (and the proxied comment and mutate routes) still run as a pre-read:
// their writes do not go through issueops.Lifecycle.Update, whose role rule
// (storage issueops.AuthorizeTemplateUpdate) guards bd update and bd assign on
// every route. Until those commands move onto the role, this is their only
// guard.
// Uses the centralized validation package for consistency.
func validateIssueUpdatable(id string, issue *types.Issue) error {
	// Note: We use NotTemplate() directly instead of ForUpdate() to maintain
	// backward compatibility - the original didn't check for nil issues.
	return validation.NotTemplate()(id, issue)
}

// validateIssueReassignable checks whether an assignee update may proceed:
// plain `bd update -a` / `bd assign` must not silently overwrite another
// actor's live in_progress claim (bd-98s5c) — it was the last unfenced
// cross-actor takeover path after --claim, unclaim, and close were fenced.
//
// Call it only when the update actually carries an assignee change;
// newAssignee may be "" (unassign), which is fenced the same way. Do NOT call
// it when the caller passed an explicit --if-assignee guard: that CAS names
// the holder, so nothing about it is silent, and it is how sanctioned X→Y
// transfers (park) work without needing the fence bypass (under
// --if-assignee, --force never arms the assignee half).
func validateIssueReassignable(id string, issue *types.Issue, actor, newAssignee string, poolAliases func() []string, force bool) error {
	return validation.AssigneeNotStolen(actor, newAssignee, poolAliases, force)(id, issue)
}

// reassignFenceIsServers reports whether the reassign fence on st is the
// server's alone, so validateIssueReassignable must not run as a pre-read.
//
// It is for a store that is a network client of a remote bd serve (`bd
// connect`). The fence asks whether the ACTOR holds the claim, and there the
// actor is the one the server resolves for the request: a hosted gateway
// stamps it with the caller's verified subject, the same subject a claim
// stamped as the assignee, which this process cannot know. Comparing the
// holder with the local actor (BEADS_ACTOR, git, $USER, "unknown") refused the
// holder's own hand-off. The server applies the same rule inside the write
// (issueops AuthorizeAssigneeTransfer), with the same --force bypass, and
// serverReassignRefusal prints its refusal as the sentence the local fence
// prints.
func reassignFenceIsServers(st storage.DoltStorage) bool {
	return storeIsRemoteBackend(st)
}

// serverReassignRefusal turns the server's assignee-fence refusal of an
// unguarded assignee update (no --claim, no --if-assignee) into the sentence
// the local fence prints, naming the holder. The holder is the one the server
// reported; a server that does not report it is answered with the holder this
// command read before the write — but only when that row was a live claim
// (in_progress with a holder), the one row the local fence would itself have
// refused and named. Any other row, and any other error, returns nil: the
// server's refusal prints as it always did.
func serverReassignRefusal(id string, before *types.Issue, err error) error {
	if !errors.Is(err, storage.ErrAlreadyClaimed) {
		return nil
	}
	holder := ""
	var conflict *publicops.ClaimConflictError
	if errors.As(err, &conflict) {
		holder = conflict.Assignee
	}
	if holder == "" && before != nil && before.Status == types.StatusInProgress && before.Assignee != "" {
		holder = before.Assignee
	}
	if holder == "" {
		return nil
	}
	return validation.ReassignRefusal(id, holder)
}

// reassignServerRefusal is serverReassignRefusal for a write that carried an
// unguarded assignee change (reassigns) to a store whose fence is the
// server's; nil otherwise.
func reassignServerRefusal(reassigns bool, st storage.DoltStorage, id string, before *types.Issue, err error) error {
	if !reassigns || !reassignFenceIsServers(st) {
		return nil
	}
	return serverReassignRefusal(id, before, err)
}

// ifRevisionAlreadyStale reports whether issue's own already-read RowVersion
// no longer matches ifRevision — that is, whether this pre-write read already
// knows the write is a foregone --if-revision precondition failure. Every
// validateIssueReassignable call site that also honors --if-revision
// (mc-zndi7.74) checks this FIRST and skips the fence when it is true.
//
// Why: --if-revision's correctness comes from the atomic compare-and-set
// inside the guarded write itself, which already orders its own version check
// ahead of the assignee-transfer fence (ExecuteUpdate checks ExpectedVersion
// before calling AuthorizeAssigneeTransfer; the uow leg's
// updatePreconditionsHold stands the fence down the same way before
// ApplyUpdate's own version check runs). validateIssueReassignable's callers
// above, though, read the issue in their OWN earlier, separately-timed
// request — not inside that write's transaction — so a racing winner's commit
// can land in the gap and leave this read already showing the winner's new
// assignee. Without this check the loser's pre-read trips the live-claim
// fence and reports the plain "already claimed" policy refusal (exit 1)
// before ever reaching the guarded write that would have reported
// precondition_failed (exit 13) — the wrong outcome for a caller whose whole
// point in passing --if-revision was to get a crisp, retryable signal that it
// lost a race rather than an ordinary policy refusal.
//
// ifRevision == nil (no active guard) always returns false, leaving every
// unguarded caller's behavior exactly as before.
func ifRevisionAlreadyStale(issue *types.Issue, ifRevision *int64) bool {
	return ifRevision != nil && issue.RowVersion != *ifRevision
}

// storeClaimPoolAliases returns a lazy claim.pools reader against a direct
// store, for the reassign fence's pool-alias carve-out. Config read errors
// yield no aliases — the fence fails closed (refuses) rather than allowing a
// takeover it can't verify.
func storeClaimPoolAliases(ctx context.Context, st storage.DoltStorage) func() []string {
	return func() []string {
		raw, err := st.GetConfig(ctx, "claim.pools")
		if err != nil {
			return nil
		}
		return issueops.ParseClaimPools(raw)
	}
}

// uowClaimPoolAliases is storeClaimPoolAliases' proxied-server sibling: the
// same lazy claim.pools read through the unit of work's transaction.
func uowClaimPoolAliases(ctx context.Context, uw uow.UnitOfWork) func() []string {
	return func() []string {
		raw, err := uw.ConfigUseCase().GetConfig(ctx, "claim.pools")
		if err != nil {
			return nil
		}
		return issueops.ParseClaimPools(raw)
	}
}
