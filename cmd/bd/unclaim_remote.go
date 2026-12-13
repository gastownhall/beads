package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	storeissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

// unclaimIssueRemote releases one issue over a remote-backend store (a
// `bd connect` workspace), where the served Releaser role is the only write
// path: the raw UnclaimIssue/UnclaimIssueIfAssignee seam the local loop uses
// is refused by the http backend, and the server — not this client — holds
// every holder decision, because a hosted gateway overwrites the request's
// actor with the caller's verified subject (see http_holder_guard_test.go).
// The flag guards have already run: conditional is true only when
// --if-assignee was passed with a non-empty value, and force and conditional
// are mutually exclusive.
//
// It mirrors the local loop's per-issue half — write, reason comment, output
// — so both routes print the same lines and collect the same --json rows.
// What it does NOT mirror is the commit: the server commits its own write,
// so the caller skips commitRoutedWrite and its recovery. It returns the
// re-read row for the command's --json collection (nil when --json is off or
// the row could not be re-read) and whether the release landed.
func unclaimIssueRemote(ctx context.Context, issueStore storage.DoltStorage, fullID, reason string, force, conditional bool, ifAssignee string) (*types.Issue, bool) {
	releaser, err := issueStore.Releaser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error unclaiming %s: %s\n", fullID, remedy.PrintedMessage(err))
		return nil, false
	}
	req := issueops.ReleaseRequest{
		Actor:   currentActor(),
		IssueID: fullID,
		Force:   force,
	}
	if conditional {
		// Only --if-assignee's compare-and-swap names an expected holder; a
		// plain release lets the server judge the stamped actor alone.
		expected := ifAssignee
		req.ExpectedAssignee = &expected
	}
	result, err := releaser.Release(ctx, req)
	if err != nil {
		classified := releaseRefusalInLocalWords(ctx, issueStore, fullID, ifAssignee, err)
		if classified == nil {
			classified = err
		}
		fmt.Fprintf(os.Stderr, "Error unclaiming %s: %s\n", fullID, remedy.PrintedMessage(classified))
		return nil, false
	}

	if reason != "" {
		// The comment rides through the served comment operation, as the
		// comment commands do (see addCommentDirect): the gateway stamps the
		// author with the caller's verified subject. A failed comment is a
		// warning; the release stands, as on the local route.
		if _, err := addCommentDirect(ctx, issueStore, fullID, currentActor(), reason); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to add reason comment: %v\n", err)
		}
	}

	if jsonOutput {
		updated, _ := issueStore.GetIssue(ctx, fullID)
		if updated == nil {
			// The release already answered with the row it left behind, so a
			// failed re-read still yields the released row rather than none.
			updated = result.Issue
		}
		return updated, true
	}
	reasonMsg := ""
	if reason != "" {
		reasonMsg = ": " + reason
	}
	fmt.Printf("%s Unclaimed %s%s\n", ui.RenderPass("✓"), fullID, reasonMsg)
	return nil, true
}

// releaseRefusalInLocalWords maps a served release refusal onto the local
// route's pinned refusal sentences, or returns nil to print the server's
// refusal as it came. The two sentinels that need it are the two the wire
// under-specifies for a reader of stderr:
//
//   - ErrAlreadyClaimed (already_claimed): the wire's ClaimConflictError
//     deliberately carries no holder (L-release-notowner), so the refusal is
//     re-read once and the holder named in the shared NotOwner sentence.
//   - ErrNotReleasable (not_releasable): the wire flattens "closed" and
//     "holds no claim" into one code (L-release-notclaimed), so the row says
//     which plain refusal this is.
//
// The re-read is only for the message: the server has already decided, and
// nothing is written on this path. When the read fails, or shows no holder or
// status that explains the refusal, the server's own words stand — never
// `held by ""`. Capability-absent, not-found and transport errors are not
// classified here at all.
func releaseRefusalInLocalWords(ctx context.Context, issueStore storage.DoltStorage, fullID, expected string, err error) error {
	switch {
	case errors.Is(err, storage.ErrAlreadyClaimed):
		row, rerr := issueStore.GetIssue(ctx, fullID)
		if rerr != nil || row == nil || row.Assignee == "" {
			return nil
		}
		return storeissueops.NotOwnerReleaseRefusal(fullID, row.Assignee)
	case errors.Is(err, storage.ErrAssigneeMismatch):
		// The wire's precondition_failed carries the guard's verdict but not
		// the row's holder; the re-read names both sides of the mismatch. An
		// already-released row (empty holder) keeps the server's words.
		row, rerr := issueStore.GetIssue(ctx, fullID)
		if rerr != nil || row == nil || row.Assignee == "" {
			return nil
		}
		return storeissueops.AssigneeMismatchReleaseRefusal(fullID, row.Assignee, expected)
	case errors.Is(err, issueops.ErrNotReleasable):
		row, rerr := issueStore.GetIssue(ctx, fullID)
		if rerr != nil || row == nil {
			return nil
		}
		if row.Status == types.StatusClosed {
			return fmt.Errorf("cannot unclaim closed issue %s", fullID)
		}
		if row.Assignee == "" {
			return fmt.Errorf("issue %s is not assigned", fullID)
		}
		return nil
	}
	return nil
}
