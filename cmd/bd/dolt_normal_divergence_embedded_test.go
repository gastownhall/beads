//go:build cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedNormalDivergenceStillMerges pins AC-7 of GH#8733 (bd-f72aet):
// the unrelated-history guard must not change any legitimate merge. Plain
// divergence after a common data commit, divergence between two clones of a
// flattened (squashed) remote — whose only common base is the populated
// squash commit — a fast-forward pull over a legitimate merge, and bd sync
// all behave exactly as before the guard: they merge and exit 0.
func TestEmbeddedNormalDivergenceStillMerges(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "ndv")

	remoteDir := setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "add", "origin", "git+file://"+remoteDir); err != nil {
		t.Fatalf("bd dolt remote add failed: %v\nstderr:\n%s", err, stderr)
	}
	shared := bdCreate(t, bd, dirA, "shared", "--type", "task")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "push"); err != nil {
		t.Fatalf("bd dolt push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	dirB := filepath.Join(t.TempDir(), "clone-b")
	if out, err := exec.Command("cp", "-a", dirA, dirB).CombinedOutput(); err != nil {
		t.Fatalf("copy clone: %v\n%s", err, out)
	}

	t.Run("plain divergence pulls as before", func(t *testing.T) {
		alpha := bdCreate(t, bd, dirA, "alpha", "--type", "task")
		beta := bdCreate(t, bd, dirB, "beta", "--type", "task")
		if stdout, stderr, err := bdDoltSeparate(t, bd, dirB, "push"); err != nil {
			t.Fatalf("clone push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "pull")
		if err != nil {
			t.Fatalf("diverged pull refused:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertListedTogether(t, bd, dirA, alpha.ID, beta.ID, shared.ID)
	})

	t.Run("clones of a squashed remote merge across the squash commit", func(t *testing.T) {
		// Two fresh clones of the flattened remote: byte copies of the
		// squashed store, the history shape bd bootstrap produces. Their
		// only common base is the populated flatten commit, which must
		// count as related.
		bdFlatten(t, bd, dirA, "--force")
		if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "reset-data", "origin", "--yes"); err != nil {
			t.Fatalf("reset-data failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		c1 := filepath.Join(t.TempDir(), "c1")
		c2 := filepath.Join(t.TempDir(), "c2")
		for _, dir := range []string{c1, c2} {
			if out, err := exec.Command("cp", "-a", dirA, dir).CombinedOutput(); err != nil {
				t.Fatalf("copy squashed clone: %v\n%s", err, out)
			}
		}

		one := bdCreate(t, bd, c1, "post-squash one", "--type", "task")
		if stdout, stderr, err := bdDoltSeparate(t, bd, c1, "push"); err != nil {
			t.Fatalf("c1 push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		two := bdCreate(t, bd, c2, "post-squash two", "--type", "task")
		stdout, stderr, err := bdDoltSeparate(t, bd, c2, "pull")
		if err != nil {
			t.Fatalf("diverged pull after squash refused:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertListedTogether(t, bd, c2, one.ID, two.ID, shared.ID)

		// The merge of two related post-squash branches is itself a merge
		// commit; a peer fast-forwarding over it must not be refused either.
		if stdout, stderr, err := bdDoltSeparate(t, bd, c2, "push"); err != nil {
			t.Fatalf("c2 push of the merge failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		stdout, stderr, err = bdDoltSeparate(t, bd, c1, "pull")
		if err != nil {
			t.Fatalf("fast-forward pull over a legitimate merge refused:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertListedTogether(t, bd, c1, one.ID, two.ID, shared.ID)
	})

	t.Run("bd sync completes as before", func(t *testing.T) {
		// A fresh pre-squash pair: diverge, then sync the divergence shut.
		dirS1, _, _ := bdInit(t, bd, "--prefix", "nds")
		remoteDir2 := setupBareGitRemote(t)
		if _, stderr, err := bdDoltSeparate(t, bd, dirS1, "remote", "add", "origin", "git+file://"+remoteDir2); err != nil {
			t.Fatalf("bd dolt remote add failed: %v\nstderr:\n%s", err, stderr)
		}
		base := bdCreate(t, bd, dirS1, "base", "--type", "task")
		if stdout, stderr, err := bdDoltSeparate(t, bd, dirS1, "push"); err != nil {
			t.Fatalf("push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		dirS2 := filepath.Join(t.TempDir(), "s2")
		if out, err := exec.Command("cp", "-a", dirS1, dirS2).CombinedOutput(); err != nil {
			t.Fatalf("copy clone: %v\n%s", err, out)
		}
		s1Bead := bdCreate(t, bd, dirS1, "s1 work", "--type", "task")
		s2Bead := bdCreate(t, bd, dirS2, "s2 work", "--type", "task")
		if stdout, stderr, err := bdDoltSeparate(t, bd, dirS2, "push"); err != nil {
			t.Fatalf("s2 push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		stdout, stderr, err := bdSyncSeparate(t, bd, dirS1)
		if err != nil {
			t.Fatalf("diverged sync refused:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if out := stdout + stderr; !strings.Contains(out, "Sync complete") {
			t.Errorf("sync did not complete:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertListedTogether(t, bd, dirS1, s1Bead.ID, s2Bead.ID, base.ID)
	})
}

// assertListedTogether asserts every id shows up in bd q output for dir.
func assertListedTogether(t *testing.T, bd, dir string, ids ...string) {
	t.Helper()
	out := bdList(t, bd, dir)
	for _, id := range ids {
		if !strings.Contains(out, id) {
			t.Errorf("issue %s missing after merge; bd q output:\n%s", id, out)
		}
	}
}
