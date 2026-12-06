//go:build cgo

package main

import (
	"os"
	"strings"
	"testing"
)

// TestEmbeddedShowInheritedBlock drives the production path: `bd dep add`
// blocks a parent on an issue outside its children, and `bd show` of the
// child, which bd ready stops offering in that same write, says which parent
// holds it. The unit test beside this one pins the wording and the reads; this
// one pins that a real store produces the state the notice reads, and that the
// notice leaves when the state does.
func TestEmbeddedShowInheritedBlock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "ib")

	parent := bdCreate(t, bd, dir, "Parent epic", "--type", "epic")
	child := bdCreate(t, bd, dir, "Child task", "--type", "task", "--parent", parent.ID)
	outside := bdCreate(t, bd, dir, "Outside blocker", "--type", "task")

	const marker = "is not in bd ready"

	before, stderr := runShowSplit(t, bd, dir, child.ID)
	if strings.Contains(stderr, marker) {
		t.Fatalf("a ready child must not be annotated; stderr:\n%s", stderr)
	}

	bdDep(t, bd, dir, "add", parent.ID, outside.ID, "--type", "blocks")

	stdout, stderr := runShowSplit(t, bd, dir, child.ID)
	want := "note: " + child.ID + " is not in bd ready and has no open blocker of its own: its parent " +
		parent.ID + " is blocked by " + outside.ID + "\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the notice %q:\n%s", want, stderr)
	}
	// The notice is stderr's alone: stdout is what it was before the edge.
	if stdout != before {
		t.Errorf("stdout changed with the parent's edge\nbefore:\n%s\nafter:\n%s", before, stdout)
	}

	// The parent shows its blocker under DEPENDS ON and needs no notice.
	if _, stderr := runShowSplit(t, bd, dir, parent.ID); strings.Contains(stderr, marker) {
		t.Errorf("the parent names its own blocker and must not be annotated; stderr:\n%s", stderr)
	}

	// A grandchild is held through a parent that has no blocker of its own.
	grandchild := bdCreate(t, bd, dir, "Grandchild task", "--type", "task", "--parent", child.ID)
	_, stderr = runShowSplit(t, bd, dir, grandchild.ID)
	want = "note: " + grandchild.ID + " is not in bd ready and has no open blocker of its own: its parent " +
		child.ID + " is held the same way (see: bd show " + child.ID + ")\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the notice %q:\n%s", want, stderr)
	}

	// Closing the blocker releases the whole chain, and the notice with it.
	bdClose(t, bd, dir, outside.ID)
	for _, id := range []string{child.ID, grandchild.ID} {
		if _, stderr := runShowSplit(t, bd, dir, id); strings.Contains(stderr, marker) {
			t.Errorf("%s is annotated after its ancestor's blocker closed; stderr:\n%s", id, stderr)
		}
	}
}
