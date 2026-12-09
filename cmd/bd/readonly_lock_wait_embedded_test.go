//go:build cgo

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil"
)

// TestEmbeddedReadonlyShowBoundsLockWait reproduces GH#8682: while another
// process holds the embedded Dolt database lock (.dolt/noms/LOCK), a
// `bd --readonly show` must not wait for it forever. The expected behavior
// is a bounded wait that ends in an error naming the lock.
func TestEmbeddedReadonlyShowBoundsLockWait(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "rolock")
	issue := bdCreate(t, bd, dir, "lock wait repro")

	dbDirs, err := filepath.Glob(filepath.Join(beadsDir, "embeddeddolt", "*", ".dolt"))
	if err != nil || len(dbDirs) != 1 {
		t.Fatalf("expected one embedded database, got %v (err %v)", dbDirs, err)
	}
	// Another process (here: this test) holds the database lock, as a
	// stuck bd in another container did in the report.
	testutil.HoldDoltDatabaseLock(t, filepath.Dir(dbDirs[0]))

	const bound = 90 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	cmd := exec.CommandContext(ctx, bd, "--readonly", "show", issue.ID, "--json")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start)

	if ctx.Err() != nil {
		t.Fatalf("bd --readonly show still waiting on the held database lock after %s (no bounded lock wait); output:\n%s", elapsed.Round(time.Second), out.String())
	}
	if runErr == nil {
		// Reading without the exclusive lock is also acceptable behavior.
		return
	}
	if !strings.Contains(strings.ToLower(out.String()), "lock") {
		t.Fatalf("bd --readonly show failed after %s without naming the lock: %v\n%s", elapsed.Round(time.Second), runErr, out.String())
	}
}

// TestEmbeddedReadonlyShowLockTimeoutError pins AC-7 of GH#8682: with the
// lock held and BEADS_LOCK_TIMEOUT=2s, `bd --readonly show` exits non-zero
// within 20s and its stderr names the LOCK path and the knob; with --json,
// stderr is one JSON error object whose database_locked.lock_path is that
// path.
func TestEmbeddedReadonlyShowLockTimeoutError(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "rolkto")
	issue := bdCreate(t, bd, dir, "ac7 lock timeout")

	dbDirs, err := filepath.Glob(filepath.Join(beadsDir, "embeddeddolt", "*", ".dolt"))
	if err != nil || len(dbDirs) != 1 {
		t.Fatalf("expected one embedded database, got %v (err %v)", dbDirs, err)
	}
	dbDir := filepath.Dir(dbDirs[0])
	lockPath := filepath.Join(dbDir, ".dolt", "noms", "LOCK")
	testutil.HoldDoltDatabaseLock(t, dbDir)

	// bdEnv strips every BEADS_* var, so the bound rides behind it.
	env := append(bdEnv(dir), "BEADS_LOCK_TIMEOUT=2s")

	// Plain mode: non-zero exit within 20s, stderr names lock and knob.
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bd, "--readonly", "show", issue.ID)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start)
	if runErr == nil {
		t.Fatalf("bd --readonly show succeeded with the lock held:\n%s", stdout.String())
	}
	if elapsed > 20*time.Second {
		t.Fatalf("bd --readonly show took %s with BEADS_LOCK_TIMEOUT=2s; want under 20s", elapsed.Round(time.Second))
	}
	if out := stderr.String() + stdout.String(); !strings.Contains(out, lockPath) || !strings.Contains(out, "BEADS_LOCK_TIMEOUT") {
		t.Fatalf("bd --readonly show failure does not name the lock path and knob:\n%s", out)
	}

	// --json: one JSON error object on stderr with database_locked.lock_path.
	var stderr2 bytes.Buffer
	cmd2 := exec.Command(bd, "--readonly", "show", issue.ID, "--json")
	cmd2.Dir = dir
	cmd2.Env = env
	cmd2.Stdout, cmd2.Stderr = &stdout, &stderr2
	if runErr2 := cmd2.Run(); runErr2 == nil {
		t.Fatalf("bd --readonly show --json succeeded with the lock held:\n%s", stdout.String())
	}
	var obj map[string]any
	if err := json.Unmarshal(stderr2.Bytes(), &obj); err != nil {
		t.Fatalf("--json stderr is not one JSON object: %v\nstderr:\n%s", err, stderr2.String())
	}
	locked, ok := obj["database_locked"].(map[string]any)
	if !ok {
		t.Fatalf("--json stderr has no database_locked member:\n%s", stderr2.String())
	}
	if got := locked["lock_path"]; got != lockPath {
		t.Fatalf("database_locked.lock_path = %v; want %s", got, lockPath)
	}
}
