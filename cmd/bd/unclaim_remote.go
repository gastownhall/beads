package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// unclaimRemote releases id on a remote backend (a `bd connect` workspace)
// through the served Releaser (issues.release). The http store does not serve
// the raw UnclaimIssue/UnclaimIssueIfAssignee methods the local route calls.
//
// The holder rules are the SERVER's: a hosted gateway stamps the request's
// actor with the caller's verified subject, the same subject a claim stamped
// as the assignee, which this process cannot know. So nothing is checked here
// before the dial; the server's compare-and-set decides, and a refusal is
// turned into the sentence the local route prints (remoteUnclaimRefusal).
//
// expected is the --if-assignee value, or nil for an unconditional release.
// A server that does not advertise issues.release is refused by the client's
// capability preflight before any request is sent.
func unclaimRemote(ctx context.Context, st storage.DoltStorage, id string, force bool, expected *string) error {
	releaser, err := st.Releaser()
	if err != nil {
		return err
	}
	req := publicops.ReleaseRequest{
		Actor:   currentActor(),
		IssueID: id,
		Force:   force,
	}
	if expected != nil {
		exp := *expected
		req.ExpectedAssignee = &exp
	}
	if _, err := releaser.Release(ctx, req); err != nil {
		return remoteUnclaimRefusal(ctx, st, id, expected, err)
	}
	return nil
}

// remoteUnclaimRefusal turns the served release's refusal into the local
// route's sentence. The wire deliberately carries no holder on a release
// refusal (ledger rows L-release-notowner and L-release-notclaimed), so the
// holder or status is filled in from ONE read made only after the refusal.
// When that read fails, or does not explain the refusal, the server's refusal
// is returned as it came: a refusal never prints `held by ""`.
//
// Capability-absent, not-found and transport errors are returned unchanged.
func remoteUnclaimRefusal(ctx context.Context, st storage.DoltStorage, id string, expected *string, err error) error {
	notOwner := errors.Is(err, storage.ErrNotOwner) || errors.Is(err, storage.ErrAlreadyClaimed)
	mismatch := errors.Is(err, storage.ErrAssigneeMismatch)
	notReleasable := errors.Is(err, publicops.ErrNotReleasable) || errors.Is(err, publicops.ErrNotClaimed)
	if !notOwner && !mismatch && !notReleasable {
		return err
	}

	holder := ""
	var conflict *publicops.ClaimConflictError
	if errors.As(err, &conflict) {
		holder = conflict.Assignee
	}
	var row *types.Issue
	if holder == "" || notReleasable {
		if got, gerr := st.GetIssue(ctx, id); gerr == nil && got != nil {
			row = got
			if holder == "" {
				holder = got.Assignee
			}
		}
	}

	switch {
	case mismatch && expected != nil:
		if holder != "" {
			return issueops.AssigneeMismatchRefusal(id, holder, *expected)
		}
	case notOwner:
		if holder != "" {
			return issueops.NotOwnerRefusal(id, holder)
		}
	case notReleasable && row != nil:
		if row.Status == types.StatusClosed {
			return fmt.Errorf("cannot unclaim closed issue %s", id)
		}
		if row.Assignee == "" {
			return fmt.Errorf("issue %s is not assigned", id)
		}
	}
	return err
}
