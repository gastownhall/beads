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

// squasherHeadAndCount reads the branch head hash and commit count of an
// embedded store, for asserting a refusal left the flattened history alone.
func squasherHeadAndCount(t *testing.T, beadsDir string) (string, int) {
	t.Helper()
	var head string
	var count int
	withEmbeddedConn(t, beadsDir, func(conn *sql.Conn) {
		if err := conn.QueryRowContext(t.Context(), "SELECT HASHOF('main')").Scan(&head); err != nil {
			t.Fatalf("HASHOF(main): %v", err)
		}
		if err := conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM dolt_log").Scan(&count); err != nil {
			t.Fatalf("count dolt_log: %v", err)
		}
	})
	return head, count
}

// TestEmbeddedSquasherPullBeforeForcePushRefused pins AC-4 of GH#8733
// (bd-f72aet): a clone that has flattened but not yet force-pushed must have
// its pull (and bd sync) refused — the remote still holds the old chain —
// keeping the flattened history intact, with guidance that names
// `bd dolt push --force` as the publish step for an intentional squash and
// re-bootstrap as the alternative.
func TestEmbeddedSquasherPullBeforeForcePushRefused(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, beadsA, _ := bdInit(t, bd, "--prefix", "sqz")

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

	// A flattens but does NOT reset the remote: the remote still holds the
	// old chain, so A is the squasher pulling before publishing.
	bdFlatten(t, bd, dirA, "--force")
	headBefore, countBefore := squasherHeadAndCount(t, beadsA)

	// A second copy of the flattened squasher for the sync leg.
	dirSync := filepath.Join(t.TempDir(), "squasher-sync")
	if out, err := exec.Command("cp", "-a", dirA, dirSync).CombinedOutput(); err != nil {
		t.Fatalf("copy squasher: %v\n%s", err, out)
	}

	t.Run("bd dolt pull", func(t *testing.T) {
		stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "pull")
		if err == nil {
			t.Fatalf("squasher pull exited 0 before force-publishing; the merge resurrected the old chain\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertSquasherGuidance(t, stderr)
		headAfter, countAfter := squasherHeadAndCount(t, beadsA)
		if headAfter != headBefore || countAfter != countBefore {
			t.Fatalf("refused pull changed the flattened history (head %s -> %s, commits %d -> %d)\nstderr:\n%s",
				headBefore, headAfter, countBefore, countAfter, stderr)
		}
	})

	t.Run("bd sync", func(t *testing.T) {
		beadsSync := filepath.Join(dirSync, ".beads")
		syncHeadBefore, syncCountBefore := squasherHeadAndCount(t, beadsSync)
		stdout, stderr, err := bdSyncSeparate(t, bd, dirSync)
		if err == nil {
			t.Fatalf("squasher sync exited 0 before force-publishing; the merge resurrected the old chain\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		assertSquasherGuidance(t, stdout+stderr)
		syncHeadAfter, syncCountAfter := squasherHeadAndCount(t, beadsSync)
		if syncHeadAfter != syncHeadBefore || syncCountAfter != syncCountBefore {
			t.Fatalf("refused sync changed the flattened history (head %s -> %s, commits %d -> %d)\nstderr:\n%s",
				syncHeadBefore, syncHeadAfter, syncCountBefore, syncCountAfter, stderr)
		}
	})
}

func assertSquasherGuidance(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{
		"bd dolt push --force", // the intentional-squash publish step
		"bd bootstrap",         // ...and the re-bootstrap alternative
	} {
		if !strings.Contains(out, want) {
			t.Errorf("squasher refusal missing %q\noutput:\n%s", want, out)
		}
	}
}
