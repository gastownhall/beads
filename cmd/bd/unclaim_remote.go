package main

import (
	"context"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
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
		fmt.Fprintf(os.Stderr, "Error unclaiming %s: %s\n", fullID, remedy.PrintedMessage(err))
		return nil, false
	}

	if reason != "" {
		if _, err := issueStore.AddIssueComment(ctx, fullID, currentActor(), reason); err != nil {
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
