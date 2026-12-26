//go:build cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestEmbeddedStaleCloneRefusesToResurrectSquashedHistory reproduces GH#8733
// (bd-f72aet): after `bd flatten` + `bd dolt remote reset-data`, a clone that
// still holds the pre-squash chain must not silently merge the old history
// into the new root and push it back. Either the pull or the push has to
// refuse (exit non-zero).
func TestEmbeddedStaleCloneRefusesToResurrectSquashedHistory(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "sq")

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

	// Clone B: a byte copy of A taken before the squash (same history, same remote).
	dirB := filepath.Join(t.TempDir(), "clone-b")
	if out, err := exec.Command("cp", "-a", dirA, dirB).CombinedOutput(); err != nil {
		t.Fatalf("copy clone: %v\n%s", err, out)
	}

	// A squashes and resets the remote's data plane.
	bdFlatten(t, bd, dirA, "--force")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "reset-data", "origin", "--yes"); err != nil {
		t.Fatalf("reset-data failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	dataAfterReset := lsRemoteRef(t, remoteDir, "refs/dolt/data")

	// Stale clone B syncs. Correct behaviour: refuse.
	pullOut, pullErr, pullFail := bdDoltSeparate(t, bd, dirB, "pull")
	if pullFail != nil {
		return // refused at pull: correct
	}
	pushOut, pushErr, pushFail := bdDoltSeparate(t, bd, dirB, "push")
	if pushFail != nil {
		return // refused at push: correct
	}
	t.Fatalf("stale clone pull+push both exited 0 after flatten+reset-data; old history re-published "+
		"(refs/dolt/data %s -> %s)\npull stdout:\n%s\npull stderr:\n%s\npush stdout:\n%s\npush stderr:\n%s",
		dataAfterReset, lsRemoteRef(t, remoteDir, "refs/dolt/data"), pullOut, pullErr, pushOut, pushErr)
}
