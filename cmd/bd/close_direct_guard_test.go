package main

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// holderCheckStore stands in for the store that owns a close target, with the
// properties the holder pre-reads ask about: whether it is a network client of
// a remote bd serve (`bd connect`), and, when it is, whether that serve runs
// the close guards inside the close (it advertises issues.close.autoCloseMolecule;
// closeAssigneeGuardIsServers). A remote holderCheckStore models a guarded
// serve; holderGuardOldRemoteStore covers the unguarded one.
type holderCheckStore struct {
	storage.DoltStorage
	remote bool
}

func (s holderCheckStore) IsRemoteBackendStore() bool { return s.remote }

func (s holderCheckStore) ServesMoleculeAutoClose(context.Context) (bool, error) {
	return s.remote, nil
}

// TestCloseDirectCheckOneRemoteKeepsTemplateAndPin pins the guard split on
// `bd close`'s pre-read: on a remote backend whose serve guards the close, the
// assignee half is the server's (the server resolves the actor a stamping
// gateway stamped), while template
// and pin are not identity questions and stay local, with today's sentences.
// The held row is the canary that keeps the remote wiring honest: without it,
// a template row would also pass with the local guard never having been left.
func TestCloseDirectCheckOneRemoteKeepsTemplateAndPin(t *testing.T) {
	actorMu.Lock()
	origActor, origPending := actor, actorGitFallbackPending
	actor, actorGitFallbackPending = "local-actor", false
	actorMu.Unlock()
	t.Cleanup(func() {
		actorMu.Lock()
		actor, actorGitFallbackPending = origActor, origPending
		actorMu.Unlock()
	})

	remote := holderCheckStore{remote: true}
	held := &types.Issue{Status: types.StatusInProgress, Assignee: "sp_holder"}
	cases := []struct {
		name  string
		issue *types.Issue
		force bool
		want  string
	}{
		// The identity half is the server's alone on this route.
		{"held by the token subject", held, false, ""},
		{"held by the token subject, forced", held, true, ""},
		// Template read-only has no bypass, local or remote.
		{"template", &types.Issue{Status: types.StatusOpen, IsTemplate: true}, false,
			(&issueops.TemplateReadOnlyError{IssueID: "tst-1"}).Error()},
		{"template, forced", &types.Issue{Status: types.StatusOpen, IsTemplate: true}, true,
			(&issueops.TemplateReadOnlyError{IssueID: "tst-1"}).Error()},
		// Both pin spellings (ga-z3vht), still local.
		{"pinned column", &types.Issue{Status: types.StatusOpen, Pinned: true}, false,
			(&issueops.PinnedError{IssueID: "tst-1"}).Error()},
		{"pinned status", &types.Issue{Status: types.StatusPinned}, false,
			(&issueops.PinnedError{IssueID: "tst-1"}).Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := closeDirectCheckOne("tst-1", tc.issue, remote, tc.force); got != tc.want {
				t.Fatalf("closeDirectCheckOne remote = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCloseDirectCheckOneLocalKeepsHolderCheckToday pins the other half of the
// split: a store that is not a remote backend keeps the whole pre-read, so an
// embedded, SQL-server or proxied-server workspace refuses a non-holder's
// close exactly as it always has, sentence included.
func TestCloseDirectCheckOneLocalKeepsHolderCheckToday(t *testing.T) {
	actorMu.Lock()
	origActor, origPending := actor, actorGitFallbackPending
	actor, actorGitFallbackPending = "local-actor", false
	actorMu.Unlock()
	t.Cleanup(func() {
		actorMu.Lock()
		actor, actorGitFallbackPending = origActor, origPending
		actorMu.Unlock()
	})

	local := holderCheckStore{}
	held := &types.Issue{Status: types.StatusInProgress, Assignee: "someone-else"}
	want := (&issueops.CloseNotAssigneeError{IssueID: "tst-1", Assignee: "someone-else", Actor: "local-actor"}).Error()
	if got := closeDirectCheckOne("tst-1", held, local, false); got != want {
		t.Fatalf("closeDirectCheckOne local = %q, want today's sentence %q", got, want)
	}
}

// TestReassignFenceIsServersOnlyForRemoteBackends pins the gate the reassign
// fence's pre-read asks: only a remote backend's fence is the server's, so
// every other workspace (embedded, SQL-server, proxied-server, unrouted nil)
// keeps validateIssueReassignable where it always ran.
func TestReassignFenceIsServersOnlyForRemoteBackends(t *testing.T) {
	if reassignFenceIsServers(nil) {
		t.Fatal("reassignFenceIsServers(nil) = true, want false")
	}
	if reassignFenceIsServers(holderCheckStore{}) {
		t.Fatal("reassignFenceIsServers(local) = true, want false")
	}
	if !reassignFenceIsServers(holderCheckStore{remote: true}) {
		t.Fatal("reassignFenceIsServers(remote) = false, want true")
	}
}
