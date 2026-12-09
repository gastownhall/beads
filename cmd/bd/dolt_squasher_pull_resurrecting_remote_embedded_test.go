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

// TestEmbeddedSquasherPullRefusedWhenRemoteCarriesResurrectingMerge pins
// AC-6 of GH#8733 (bd-f72aet): when the remote branch already contains a
// merge of two unrelated histories (a stale clone cross-merged and
// force-published it) and the local clone — the squasher — does not, bd dolt
// pull must refuse, leave the local history unchanged, and name the merge
// commit. This is the fast-forward-shaped case: the local tip is a parent of
// the remote tip, so only the incoming merge scan can catch it.
func TestEmbeddedSquasherPullRefusedWhenRemoteCarriesResurrectingMerge(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, beadsA, _ := bdInit(t, bd, "--prefix", "srq")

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

	// B cross-merges the squashed tip with raw SQL (the pre-fix/older-bd
	// path) and force-publishes the merge: the remote now carries the
	// resurrecting merge M.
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
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirB, "push", "--force"); err != nil {
		t.Fatalf("force push of the resurrecting merge failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// The squasher, still on the clean squashed chain, pulls: the remote tip
	// is a merge whose other parent is the old chain — the pull must refuse
	// and name M, leaving the local history alone.
	headBefore, countBefore := squasherHeadAndCount(t, beadsA)
	stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "pull")
	if err == nil {
		t.Fatalf("squasher pull exited 0 while the remote carries a resurrecting merge; "+
			"the old chain came back\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, mergeHash) {
		t.Errorf("pull refusal does not name the merge commit %s\nstderr:\n%s", mergeHash, stderr)
	}
	headAfter, countAfter := squasherHeadAndCount(t, beadsA)
	if headAfter != headBefore || countAfter != countBefore {
		t.Fatalf("refused pull changed the local history (head %s -> %s, commits %d -> %d)\nstderr:\n%s",
			headBefore, headAfter, countBefore, countAfter, stderr)
	}
}
