//go:build cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedStaleCloneRefusalGuidance pins AC-3 of GH#8733 (bd-f72aet):
// when bd refuses a stale clone's pull, stderr names the remote ref, shows
// where each side's history starts, says the remote was squashed or
// re-created after this clone was made, gives the export → bootstrap →
// import steps, and lists the bead created after the clone's last sync under
// "Only in this clone" with its ID and title.
func TestEmbeddedStaleCloneRefusalGuidance(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "sgd")

	remoteDir := setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "add", "origin", "git+file://"+remoteDir); err != nil {
		t.Fatalf("bd dolt remote add failed: %v\nstderr:\n%s", err, stderr)
	}
	for _, title := range []string{"one", "two", "three"} {
		bdCreate(t, bd, dirA, title, "--type", "task")
	}
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "push"); err != nil {
		t.Fatalf("bd dolt push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Clone B, then a bead on B that the remote never saw.
	dirB := filepath.Join(t.TempDir(), "clone-b")
	if out, err := exec.Command("cp", "-a", dirA, dirB).CombinedOutput(); err != nil {
		t.Fatalf("copy clone: %v\n%s", err, out)
	}
	local := bdCreate(t, bd, dirB, "carry me over", "--type", "task")

	// A squashes and resets the remote's data plane.
	bdFlatten(t, bd, dirA, "--force")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "reset-data", "origin", "--yes"); err != nil {
		t.Fatalf("reset-data failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	pullOut, pullErr, pullFail := bdDoltSeparate(t, bd, dirB, "pull")
	if pullFail == nil {
		t.Fatalf("stale clone pull exited 0; old history re-published\nstdout:\n%s\nstderr:\n%s", pullOut, pullErr)
	}
	for _, want := range []string{
		"origin/main",                    // names the remote ref
		"squashed or re-created",         // says why
		"this clone's history starts at", // where each side starts
		"origin/main starts at",
		"Only in this clone", // the listing
		local.ID,             // the local-only bead's ID
		"carry me over",      // ...and its title
		"bd export",          // the carry-over recipe
		"bd bootstrap",
		"bd import",
	} {
		if !strings.Contains(pullErr, want) {
			t.Errorf("refusal stderr missing %q\nstderr:\n%s", want, pullErr)
		}
	}
}
