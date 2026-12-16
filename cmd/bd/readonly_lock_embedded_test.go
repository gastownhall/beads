//go:build cgo && !windows

package main

import (
	"bytes"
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

// TestEmbeddedReadonlyShowDoesNotWaitForHeldLock pins the user-visible half
// of gastownhall/beads#8814: a strict `bd --readonly show` in embedded mode
// reads while another process holds the database's .dolt/noms/LOCK, instead
// of queueing until the holder lets go. It also pins that --readonly still
// routes to the strict read-only store, which keeps Dolt's read-only
// fallback. Unix-only for the same reasons as the storage test: on Windows
// the strict read-only opens still wait for the lock, and whether
// testutil.HoldDoltDatabaseLock's Windows lock conflicts with Dolt's is
// unverified.
func TestEmbeddedReadonlyShowDoesNotWaitForHeldLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "rs")
	issue := bdCreate(t, bd, dir, "Read under a held lock", "--type", "task")

	// Hold every database lock through this process's own open file
	// descriptions, as another bd or dolt process with the database open
	// would, until the test ends.
	var dbDirs []string
	dataDir := filepath.Join(beadsDir, "embeddeddolt")
	if err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".dolt" {
			if st, statErr := os.Stat(filepath.Join(p, "noms")); statErr == nil && st.IsDir() {
				dbDirs = append(dbDirs, filepath.Dir(p))
			}
			return fs.SkipDir
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", dataDir, err)
	}
	if len(dbDirs) == 0 {
		t.Fatalf("no Dolt database under %s", dataDir)
	}
	for _, d := range dbDirs {
		testutil.HoldDoltDatabaseLock(t, d)
	}

	// One plain run, no flock retry: a retry would hide exactly the wait
	// this test exists to catch.
	const deadline = 20 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, bd, "--readonly", "show", issue.ID, "--json")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	took := time.Since(start)
	if err != nil {
		t.Fatalf("bd --readonly show %s with every noms/LOCK held = %v after %s (ctx: %v)\nstdout:\n%s\nstderr:\n%s",
			issue.ID, err, took, ctx.Err(), stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"`+issue.ID+`"`) || !strings.Contains(stdout.String(), "Read under a held lock") {
		t.Fatalf("bd --readonly show %s printed no such issue:\n%s", issue.ID, stdout.String())
	}
	// "Well before the deadline": Dolt's fallback waits 100 ms per database;
	// a command that waited for the lock would run out the deadline.
	if took >= deadline/2 {
		t.Fatalf("bd --readonly show took %s with the lock held, want well under %s", took, deadline)
	}
	t.Logf("bd --readonly show with the lock held took %s", took)
}
