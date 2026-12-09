//go:build cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// bdSyncSeparate runs "bd sync" and returns (stdout, stderr, err).
func bdSyncSeparate(t *testing.T, bd, dir string, args ...string) (string, string, error) {
	t.Helper()
	fullArgs := append([]string{"sync"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// TestEmbeddedStaleCloneSyncRefusesWithoutRetryingOrPushing pins AC-2 of
// GH#8733 (bd-f72aet): a stale clone — one that still holds the pre-squash
// chain after another clone ran `bd flatten --force` + `bd dolt remote
// reset-data` — must fail `bd sync` at the pull step (exit 1), without
// retrying the pull and without ever reaching the push step, so the squashed
// remote is left exactly as the squash left it. This holds with or without a
// local bead created after the clone's last sync.
func TestEmbeddedStaleCloneSyncRefusesWithoutRetryingOrPushing(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "ssc")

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

	// Two byte copies of A taken before the squash: one stays untouched, one
	// gets a bead after its last sync.
	dirB1 := filepath.Join(t.TempDir(), "clone-untouched")
	dirB2 := filepath.Join(t.TempDir(), "clone-with-bead")
	for _, dir := range []string{dirB1, dirB2} {
		if out, err := exec.Command("cp", "-a", dirA, dir).CombinedOutput(); err != nil {
			t.Fatalf("copy clone: %v\n%s", err, out)
		}
	}

	// A squashes and resets the remote's data plane.
	bdFlatten(t, bd, dirA, "--force")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "reset-data", "origin", "--yes"); err != nil {
		t.Fatalf("reset-data failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	dataAfterReset := lsRemoteRef(t, remoteDir, "refs/dolt/data")

	t.Run("untouched clone", func(t *testing.T) {
		assertSyncRefused(t, bd, dirB1, remoteDir, dataAfterReset)
	})
	t.Run("clone with a bead created after its last sync", func(t *testing.T) {
		bdCreate(t, bd, dirB2, "local-only work", "--type", "task")
		assertSyncRefused(t, bd, dirB2, remoteDir, dataAfterReset)
	})
}

func assertSyncRefused(t *testing.T, bd, dir, remoteDir, dataAfterReset string) {
	t.Helper()
	stdout, stderr, syncErr := bdSyncSeparate(t, bd, dir)
	if syncErr == nil {
		t.Fatalf("bd sync exited 0 on a stale clone; old history re-published "+
			"(refs/dolt/data %s -> %s)\nstdout:\n%s\nstderr:\n%s",
			dataAfterReset, lsRemoteRef(t, remoteDir, "refs/dolt/data"), stdout, stderr)
	}
	out := stdout + stderr
	if after := lsRemoteRef(t, remoteDir, "refs/dolt/data"); after != dataAfterReset {
		t.Fatalf("stale clone sync changed the remote despite refusing (refs/dolt/data %s -> %s)\n"+
			"stdout:\n%s\nstderr:\n%s", dataAfterReset, after, stdout, stderr)
	}
	if strings.Contains(out, "sync: push") {
		t.Errorf("stale clone sync reached the push step:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(out, "attempt 2/") {
		t.Errorf("stale clone sync retried the pull instead of refusing:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(out, "sync failed") {
		t.Errorf("sync failure output missing the sync failed line:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}
