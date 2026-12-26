package main

import (
	"context"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// updateOnRemoteBackend writes one issue update through s's Lifecycle role,
// for a store storeIsRemoteBackend reports. There that role is the server's
// updateIssue, the operation bd update already sends; the store's own
// UpdateIssue is not served on such a store (#8919). req's Actor defaults to
// the command's. bd defer, undefer, note, priority and edit call this on a
// remote backend only: their local routes keep their UpdateIssue write.
func updateOnRemoteBackend(ctx context.Context, s storage.DoltStorage, req issueops.UpdateRequest) error {
	ops, err := writeOps(s)
	if err != nil {
		return err
	}
	if req.Actor == "" {
		req.Actor = currentActor()
	}
	_, err = ops.Update(ctx, req)
	return err
}

// printRemoteUpdateFailure prints a per-id failure of updateOnRemoteBackend
// the way bd update prints its own: a template refusal as the CLI's sentence,
// anything else after "<verb> <id>: " through remedy.PrintedMessage, which
// escapes what a server's problem detail may carry.
func printRemoteUpdateFailure(verb, id string, err error) {
	if refusal, ok := templateReadOnlyRefusal(id, err); ok {
		fmt.Fprintf(os.Stderr, "%s\n", refusal)
		return
	}
	fmt.Fprintf(os.Stderr, "Error %s %s: %s\n", verb, id, remedy.PrintedMessage(err))
}
