//go:build cgo

package main

// A name-only assignee is a label, not a claim (bd-pi6c7d).
//
// `bd create -a agent-x` and `bd assign` on an open bead set a name and claim
// nothing: the bead stays open. The close guard's assignee fence (be-035) used
// to refuse every assigned bead to every other actor, whatever its status, so
// such a bead needed --force from anyone but agent-x. Behind a gateway that
// stamps the caller's verified subject as the actor, no subject ever equals a
// plain name, so nobody could close it at all (OPS-1413). The fence now guards
// a live claim only (in_progress or hooked), on the local, proxied and served
// routes alike.
//
// These cases run the real bd binary against a local embedded workspace.

import (
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestCloseNameOnlyAssigneeIsALabelEmbedded(t *testing.T) {
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "nl")

	named := func(title string) string {
		t.Helper()
		issue := bdCreate(t, bd, dir, title, "--type", "task", "-a", "agent-x", "--actor", "alice")
		if issue.Status != types.StatusOpen || issue.Assignee != "agent-x" {
			t.Fatalf("created %s = %s/%q, want open/agent-x", issue.ID, issue.Status, issue.Assignee)
		}
		return issue.ID
	}
	claimed := func(title string) string {
		t.Helper()
		issue := bdCreate(t, bd, dir, title, "--type", "task", "--actor", "alice")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusInProgress || got.Assignee != "alice" {
			t.Fatalf("claimed %s = %s/%q, want in_progress/alice", issue.ID, got.Status, got.Assignee)
		}
		return issue.ID
	}

	t.Run("name-only bead closes for another actor", func(t *testing.T) {
		id := named("labelled for agent-x")
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "close", id, "--actor", "bob")
		if exit != 0 {
			t.Fatalf("bob's close of %s (assignee agent-x, never claimed) exited %d\nstdout:\n%s\nstderr:\n%s", id, exit, stdout, stderr)
		}
		if got := bdShow(t, bd, dir, id); got.Status != types.StatusClosed || got.Assignee != "agent-x" {
			t.Errorf("after bob's close %s = %s/%q, want closed and still labelled agent-x", id, got.Status, got.Assignee)
		}
	})

	t.Run("claimed bead refuses another actor until forced", func(t *testing.T) {
		id := claimed("claimed by alice")
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "close", id, "--actor", "bob")
		if exit != 1 {
			t.Fatalf("bob's close of alice's claim %s exited %d, want 1\nstdout:\n%s\nstderr:\n%s", id, exit, stdout, stderr)
		}
		if want := `cannot close ` + id + `: assignee is "alice", actor is "bob"; reclaim or use --force to override`; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks the not-assignee sentence %q:\n%s", want, stderr)
		}
		if got := bdShow(t, bd, dir, id); got.Status != types.StatusInProgress || got.Assignee != "alice" {
			t.Errorf("after the refused close %s = %s/%q, want in_progress/alice", id, got.Status, got.Assignee)
		}

		stdout, stderr, exit = bdRunStreams(t, bd, dir, "close", id, "--actor", "bob", "--force")
		if exit != 0 {
			t.Fatalf("bob's forced close of %s exited %d\nstdout:\n%s\nstderr:\n%s", id, exit, stdout, stderr)
		}
		if got := bdShow(t, bd, dir, id); got.Status != types.StatusClosed {
			t.Errorf("after the forced close %s is %s, want closed", id, got.Status)
		}
	})

	t.Run("batch closes the label and refuses the claim", func(t *testing.T) {
		label, held := named("batch label"), claimed("batch claim")
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "close", label, held, "--actor", "bob")
		if exit != 1 {
			t.Fatalf("bob's batch close exited %d, want 1 (the claim refuses)\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if !strings.Contains(stderr, `cannot close `+held+`: assignee is "alice"`) {
			t.Errorf("stderr does not refuse the claim %s:\n%s", held, stderr)
		}
		if strings.Contains(stderr, `cannot close `+label) {
			t.Errorf("stderr refuses the name-only bead %s:\n%s", label, stderr)
		}
		if got := bdShow(t, bd, dir, label); got.Status != types.StatusClosed {
			t.Errorf("name-only %s after the batch is %s, want closed", label, got.Status)
		}
		if got := bdShow(t, bd, dir, held); got.Status != types.StatusInProgress || got.Assignee != "alice" {
			t.Errorf("claim %s after the batch = %s/%q, want in_progress/alice", held, got.Status, got.Assignee)
		}
	})
}
