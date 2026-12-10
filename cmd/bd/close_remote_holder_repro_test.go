package main

import (
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// holderRemoteStore is a network client of a remote bd serve (`bd connect`).
type holderRemoteStore struct {
	storage.DoltStorage
}

func (holderRemoteStore) IsRemoteBackendStore() bool { return true }

// TestCloseRemoteBackendLeavesHolderCheckToServer: on a bd connect workspace
// the gateway stamps the write's actor with the token subject, so the assignee
// is that subject and bd's local actor differs. The client pre-read must not
// refuse the holder's own close; the server enforces the holder rule.
func TestCloseRemoteBackendLeavesHolderCheckToServer(t *testing.T) {
	actorMu.Lock()
	origActor, origPending := actor, actorGitFallbackPending
	actor, actorGitFallbackPending = "unknown", false
	actorMu.Unlock()
	t.Cleanup(func() {
		actorMu.Lock()
		actor, actorGitFallbackPending = origActor, origPending
		actorMu.Unlock()
	})

	issue := &types.Issue{
		ID:        "tst-2cl",
		Title:     "held by the token subject",
		Status:    types.StatusInProgress,
		Assignee:  "sp_01a25ea1-subject",
		IssueType: types.TypeTask,
	}
	if got := closeDirectCheckOne(issue.ID, issue, holderRemoteStore{}, false); got != "" {
		t.Fatalf("remote-backend close pre-read refused the holder's close: %s", got)
	}
}
