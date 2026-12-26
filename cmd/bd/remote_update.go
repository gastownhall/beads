package main

import (
	"context"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// updateOnRemoteBackend writes one issue's patch through s's Lifecycle role,
// for a store storeIsRemoteBackend reports. There that role is the server's
// updateIssue, the operation bd update already sends; the store's own
// UpdateIssue is not served on such a store (#8919). bd defer, bd undefer and
// bd note call this on a remote backend only: their local routes keep their
// UpdateIssue write.
func updateOnRemoteBackend(ctx context.Context, s storage.DoltStorage, id string, patch issueops.IssuePatch) error {
	ops, err := writeOps(s)
	if err != nil {
		return err
	}
	_, err = ops.Update(ctx, issueops.UpdateRequest{Actor: currentActor(), IssueID: id, Patch: patch})
	return err
}
