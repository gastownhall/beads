//go:build cgo

package main

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedPushRefusedFromResurrectingMerge pins AC-5 of GH#8733
// (bd-f72aet): a clone whose local history already contains a merge of two
// unrelated histories the remote lacks — made before this fix or by an older
// bd, here replayed with raw SQL the way that merge was made then — must not
// publish it. bd dolt push and the push leg of bd sync refuse and name the
// merge commit; bd dolt push --force still pushes.
func TestEmbeddedPushRefusedFromResurrectingMerge(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "spm")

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

	// Clone B: byte copy of A before the squash.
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

	// Replay what a pre-fix (or older-bd) stale clone did: fetch the squashed
	// tip and merge it with raw SQL, bypassing bd's pull routes — the guard
	// lives there, not in DOLT_MERGE. The merge commit M resurrects the old
	// chain: its parents share only the schema-less base.
	beadsB := filepath.Join(dirB, ".beads")
	withEmbeddedConn(t, beadsB, func(conn *sql.Conn) {
		if _, err := conn.ExecContext(t.Context(), "CALL DOLT_FETCH('origin')"); err != nil {
			t.Fatalf("DOLT_FETCH on clone: %v", err)
		}
		if _, err := conn.ExecContext(t.Context(), "CALL DOLT_MERGE('origin/main')"); err != nil {
			t.Fatalf("DOLT_MERGE origin/main on clone: %v", err)
		}
	})
	var mergeHash string
	withEmbeddedConn(t, beadsB, func(conn *sql.Conn) {
		if err := conn.QueryRowContext(t.Context(), "SELECT HASHOF('main')").Scan(&mergeHash); err != nil {
			t.Fatalf("HASHOF(main): %v", err)
		}
	})

	// A second copy of the merged clone, for the sync push leg, taken while
	// the remote is still squashed.
	dirSync := filepath.Join(t.TempDir(), "clone-sync")
	if out, err := exec.Command("cp", "-a", dirB, dirSync).CombinedOutput(); err != nil {
		t.Fatalf("copy merged clone: %v\n%s", err, out)
	}

	t.Run("bd sync push leg", func(t *testing.T) {
		stdout, stderr, err := bdSyncSeparate(t, bd, dirSync)
		if err == nil {
			t.Fatalf("sync exited 0 with a resurrecting merge in history; old history re-published "+
				"(refs/dolt/data %s -> %s)\nstdout:\n%s\nstderr:\n%s",
				dataAfterReset, lsRemoteRef(t, remoteDir, "refs/dolt/data"), stdout, stderr)
		}
		out := stdout + stderr
		if !strings.Contains(out, mergeHash) {
			t.Errorf("sync refusal does not name the merge commit %s\nstdout:\n%s\nstderr:\n%s", mergeHash, stdout, stderr)
		}
		if after := lsRemoteRef(t, remoteDir, "refs/dolt/data"); after != dataAfterReset {
			t.Fatalf("sync pushed despite refusing (refs/dolt/data %s -> %s)", dataAfterReset, after)
		}
	})

	t.Run("bd dolt push", func(t *testing.T) {
		stdout, stderr, err := bdDoltSeparate(t, bd, dirB, "push")
		if err == nil {
			t.Fatalf("push exited 0 with a resurrecting merge in history; old history re-published "+
				"(refs/dolt/data %s -> %s)\nstdout:\n%s\nstderr:\n%s",
				dataAfterReset, lsRemoteRef(t, remoteDir, "refs/dolt/data"), stdout, stderr)
		}
		if !strings.Contains(stderr, mergeHash) {
			t.Errorf("push refusal does not name the merge commit %s\nstderr:\n%s", mergeHash, stderr)
		}
		if after := lsRemoteRef(t, remoteDir, "refs/dolt/data"); after != dataAfterReset {
			t.Fatalf("push published despite refusing (refs/dolt/data %s -> %s)", dataAfterReset, after)
		}
	})

	t.Run("bd dolt push --force still pushes", func(t *testing.T) {
		stdout, stderr, err := bdDoltSeparate(t, bd, dirB, "push", "--force")
		if err != nil {
			t.Fatalf("force push refused: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if after := lsRemoteRef(t, remoteDir, "refs/dolt/data"); after == dataAfterReset {
			t.Fatalf("force push did not move the remote (refs/dolt/data %s)", dataAfterReset)
		}
	})
}
