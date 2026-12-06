//go:build cgo

package main

import (
	"strings"
	"testing"
)

// TestProxiedServerShowInheritedBlock is TestEmbeddedShowInheritedBlock on the
// proxied route, whose text view is a renderer of its own
// (proxiedRenderIssue) reading from a unit of work: a notice added to the
// direct route alone would pass every embedded test and never print for a
// server-backed workspace.
func TestProxiedServerShowInheritedBlock(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newSharedProxiedProject(t, bd, "pib")

	parent := bdProxiedCreate(t, bd, p.dir, "Parent epic", "--type", "epic")
	child := bdProxiedCreate(t, bd, p.dir, "Child task", "--type", "task", "--parent", parent.ID)
	outside := bdProxiedCreate(t, bd, p.dir, "Outside blocker", "--type", "task")

	const marker = "is not in bd ready"
	show := func(id string) (stdout, stderr string) {
		t.Helper()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "show", id)
		if err != nil {
			t.Fatalf("bd show %s failed: %v\nstdout:\n%s\nstderr:\n%s", id, err, stdout, stderr)
		}
		return stdout, stderr
	}

	before, stderr := show(child.ID)
	if strings.Contains(stderr, marker) {
		t.Fatalf("a ready child must not be annotated; stderr:\n%s", stderr)
	}

	bdProxiedDep(t, bd, p.dir, "add", parent.ID, outside.ID, "--type", "blocks")

	stdout, stderr := show(child.ID)
	want := "note: " + child.ID + " is not in bd ready and has no open blocker of its own: its parent " +
		parent.ID + " is blocked by " + outside.ID + "\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the notice %q:\n%s", want, stderr)
	}
	if stdout != before {
		t.Errorf("stdout changed with the parent's edge\nbefore:\n%s\nafter:\n%s", before, stdout)
	}
	if _, stderr := show(parent.ID); strings.Contains(stderr, marker) {
		t.Errorf("the parent names its own blocker and must not be annotated; stderr:\n%s", stderr)
	}

	grandchild := bdProxiedCreate(t, bd, p.dir, "Grandchild task", "--type", "task", "--parent", child.ID)
	_, stderr = show(grandchild.ID)
	want = "note: " + grandchild.ID + " is not in bd ready and has no open blocker of its own: its parent " +
		child.ID + " is held the same way (see: bd show " + child.ID + ")\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the notice %q:\n%s", want, stderr)
	}

	bdProxiedClose(t, bd, p.dir, outside.ID)
	for _, id := range []string{child.ID, grandchild.ID} {
		if _, stderr := show(id); strings.Contains(stderr, marker) {
			t.Errorf("%s is annotated after its ancestor's blocker closed; stderr:\n%s", id, stderr)
		}
	}
}
