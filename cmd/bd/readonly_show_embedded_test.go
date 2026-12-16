//go:build cgo && !windows

package main

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil"
)

// TestEmbeddedReadonlyShowDoesNotWaitForHeldLock pins gastownhall/beads#8814
// (PR #8813) end to end: a strict `bd --readonly show` on an embedded
// workspace whose database locks are held by another process reads the issue
// instead of queueing behind the holder. It runs the subprocess under a hard
// 20s deadline, without bdRunWithFlockRetry — its retries would hide a wait —
// so a bd that waits for the lock is killed at the deadline and cannot exit 0.
func TestEmbeddedReadonlyShowDoesNotWaitForHeldLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd)
	issue := bdCreate(t, bd, dir, "--title", "readonly show under a held lock")

	// Hold every noms/LOCK through a separate open file description, as
	// another process with the database open does.
	var dbDirs []string
	err := filepath.WalkDir(filepath.Join(beadsDir, "embeddeddolt"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == "noms" {
			dbDirs = append(dbDirs, filepath.Dir(filepath.Dir(p)))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(dbDirs) == 0 {
		t.Fatalf("no .dolt/noms under %s", filepath.Join(beadsDir, "embeddeddolt"))
	}
	for _, db := range dbDirs {
		testutil.HoldDoltDatabaseLock(t, db)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	cmd := exec.CommandContext(ctx, bd, "--readonly", "show", issue.ID, "--json")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	t.Logf("bd --readonly show %s under a held lock took %s", issue.ID, elapsed)
	if err != nil {
		t.Fatalf("bd --readonly show %s --json under a held lock failed after %s (deadline 20s): %v\n%s", issue.ID, elapsed, err, out)
	}
	if !strings.Contains(string(out), issue.ID) {
		t.Fatalf("bd --readonly show %s --json output does not name the issue:\n%s", issue.ID, out)
	}
}
