package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// holderGuardRemoteStore is a network client of a remote bd serve, as far as
// storeIsRemoteBackend can tell.
type holderGuardRemoteStore struct{ storage.DoltStorage }

func (holderGuardRemoteStore) IsRemoteBackendStore() bool { return true }

// A guarded serve advertises issues.close.autoCloseMolecule (#7513, after #7425).
func (holderGuardRemoteStore) ServesMoleculeAutoClose(context.Context) (bool, error) {
	return true, nil
}

// holderGuardOldRemoteStore is a remote serve that predates the in-close guard
// (bd serve <= 1.3.x, bd-enterprise 5464806e): it advertises no such token.
type holderGuardOldRemoteStore struct{ storage.DoltStorage }

func (holderGuardOldRemoteStore) IsRemoteBackendStore() bool { return true }
func (holderGuardOldRemoteStore) ServesMoleculeAutoClose(context.Context) (bool, error) {
	return false, nil
}

func TestCloseDirectGuardLeavesTheAssigneeToTheServer(t *testing.T) {
	actorMu.Lock()
	prevActor, prevPending := actor, actorGitFallbackPending
	actor, actorGitFallbackPending = "local-actor", false
	actorMu.Unlock()
	t.Cleanup(func() {
		actorMu.Lock()
		actor, actorGitFallbackPending = prevActor, prevPending
		actorMu.Unlock()
	})
	held := &types.Issue{Status: types.StatusInProgress, Assignee: "sp_holder"}

	var notAssignee *issueops.CloseNotAssigneeError
	if err := closeDirectGuard("bd-1", held, nil, false); !errors.As(err, &notAssignee) {
		t.Errorf("local store: closeDirectGuard = %v, want *CloseNotAssigneeError", err)
	}
	if err := closeDirectGuard("bd-1", held, holderGuardRemoteStore{}, false); err != nil {
		t.Errorf("remote store: closeDirectGuard = %v, want nil (the server decides)", err)
	}

	if err := closeDirectGuard("bd-1", held, holderGuardOldRemoteStore{}, false); !errors.As(err, &notAssignee) {
		t.Errorf("unguarded remote serve: closeDirectGuard = %v, want *CloseNotAssigneeError (kept local)", err)
	}

	// Template and pin are not identity questions: still refused locally.
	template := &types.Issue{Status: types.StatusOpen, IsTemplate: true, Assignee: "sp_holder"}
	if err := closeDirectGuard("bd-2", template, holderGuardRemoteStore{}, false); !errors.Is(err, issueops.ErrTemplateReadOnly) {
		t.Errorf("remote store, template: closeDirectGuard = %v, want ErrTemplateReadOnly", err)
	}
	pinned := &types.Issue{Status: types.StatusOpen, Pinned: true, Assignee: "sp_holder"}
	if err := closeDirectGuard("bd-3", pinned, holderGuardRemoteStore{}, false); !errors.Is(err, issueops.ErrPinned) {
		t.Errorf("remote store, pinned: closeDirectGuard = %v, want ErrPinned", err)
	}
}

func TestReassignServerRefusalNamesTheHolder(t *testing.T) {
	before := &types.Issue{Status: types.StatusInProgress, Assignee: "sp_read-before"}
	fence := fmt.Errorf("%w: issue bd-1 is assigned to %q", storage.ErrAlreadyClaimed, "sp_read-before")
	remote := holderGuardRemoteStore{}

	// The server's fence carries no holder: the pre-read names it.
	if err := reassignServerRefusal(true, remote, "bd-1", before, fence); err == nil || !strings.Contains(err.Error(), `held by "sp_read-before"`) {
		t.Errorf("unnamed fence refusal = %v, want the pre-read holder named", err)
	}
	// A holder the server reported wins over the pre-read.
	conflict := &issueops.ClaimConflictError{IssueID: "bd-1", Assignee: "sp_server", Err: issueops.ErrAlreadyClaimed}
	if err := reassignServerRefusal(true, remote, "bd-1", before, conflict); err == nil || !strings.Contains(err.Error(), `held by "sp_server"`) {
		t.Errorf("named fence refusal = %v, want the server's holder named", err)
	}
	// Anything else, a write that carried no unguarded reassignment, a local
	// store (whose fence ran before the write), or a pre-read row that is not
	// a live claim (only an in_progress row with a holder is the row the local
	// fence would itself have refused and named) is not translated.
	for name, got := range map[string]error{
		"other error":     reassignServerRefusal(true, remote, "bd-1", before, errors.New("boom")),
		"not a reassign":  reassignServerRefusal(false, remote, "bd-1", before, fence),
		"local store":     reassignServerRefusal(true, nil, "bd-1", before, fence),
		"no holder known": reassignServerRefusal(true, remote, "bd-1", &types.Issue{}, fence),
		"open pre-read row": reassignServerRefusal(true, remote, "bd-1",
			&types.Issue{Status: types.StatusOpen, Assignee: "sp_read-before"}, fence),
	} {
		if got != nil {
			t.Errorf("%s: reassignServerRefusal = %v, want nil", name, got)
		}
	}
}
