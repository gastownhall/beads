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

// runBDWithLockHeld runs bd args in dir with BEADS_LOCK_TIMEOUT=2s and a 60 s
// backstop, and returns its stdout, stderr, run error and elapsed time.
func runBDWithLockHeld(t *testing.T, bd, dir string, args ...string) (stdout, stderr string, runErr error, elapsed time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bd, args...)
	cmd.Dir = dir
	cmd.Env = append(bdEnv(dir), "BEADS_LOCK_TIMEOUT=2s")
	cmd.WaitDelay = 5 * time.Second
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	start := time.Now()
	runErr = cmd.Run()
	elapsed = time.Since(start)
	if ctx.Err() != nil {
		t.Fatalf("bd %s still waiting on the held database lock after %s (no bounded lock wait)\nstdout:\n%s\nstderr:\n%s",
			strings.Join(args, " "), elapsed.Round(time.Second), out.String(), errOut.String())
	}
	return out.String(), errOut.String(), runErr, elapsed
}

// TestEmbeddedReadonlyShowLockTimeoutNamesLock is the CLI end of GH#8682:
// while another process holds the embedded database lock, `bd --readonly
// show` fails within the BEADS_LOCK_TIMEOUT bound (not after hours) and says
// which LOCK it waited on and which knob bounds the wait; with --json, stderr
// is one JSON error object carrying the LOCK path.
func TestEmbeddedReadonlyShowLockTimeoutNamesLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "rolock")
	issue := bdCreate(t, bd, dir, "lock wait")

	dbDirs, err := filepath.Glob(filepath.Join(beadsDir, "embeddeddolt", "*", ".dolt"))
	if err != nil || len(dbDirs) != 1 {
		t.Fatalf("expected one embedded database, got %v (err %v)", dbDirs, err)
	}
	dbDir := filepath.Dir(dbDirs[0])
	// Another process (here: this test, through its own flock) holds the
	// database lock, as a stuck bd in another container did in the report.
	testutil.HoldDoltDatabaseLock(t, dbDir)
	absDBDir, err := filepath.Abs(dbDir)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(absDBDir); err == nil {
		absDBDir = resolved
	}
	lockPath := filepath.Join(absDBDir, ".dolt", "noms", "LOCK")

	t.Run("text", func(t *testing.T) {
		_, stderr, runErr, elapsed := runBDWithLockHeld(t, bd, dir, "--readonly", "show", issue.ID)
		if runErr == nil {
			t.Fatalf("bd --readonly show succeeded while the database lock was held; stderr:\n%s", stderr)
		}
		if elapsed >= 20*time.Second {
			t.Fatalf("bd --readonly show took %s with BEADS_LOCK_TIMEOUT=2s; want < 20s", elapsed.Round(time.Second))
		}
		for _, want := range []string{lockPath, "BEADS_LOCK_TIMEOUT"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr missing %q:\n%s", want, stderr)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		_, stderr, runErr, elapsed := runBDWithLockHeld(t, bd, dir, "--readonly", "show", issue.ID, "--json")
		if runErr == nil {
			t.Fatalf("bd --readonly show --json succeeded while the database lock was held; stderr:\n%s", stderr)
		}
		if elapsed >= 20*time.Second {
			t.Fatalf("bd --readonly show --json took %s with BEADS_LOCK_TIMEOUT=2s; want < 20s", elapsed.Round(time.Second))
		}
		dec := json.NewDecoder(strings.NewReader(stderr))
		var obj map[string]interface{}
		if err := dec.Decode(&obj); err != nil {
			t.Fatalf("stderr is not a JSON object: %v\n%s", err, stderr)
		}
		var rest interface{}
		if err := dec.Decode(&rest); err == nil {
			t.Fatalf("stderr holds more than one JSON value:\n%s", stderr)
		}
		locked, ok := obj["database_locked"].(map[string]interface{})
		if !ok {
			t.Fatalf("JSON error has no database_locked object:\n%s", stderr)
		}
		if got, _ := locked["lock_path"].(string); got != lockPath {
			t.Errorf("database_locked.lock_path = %q, want %q", got, lockPath)
		}
		if got, _ := locked["limit_seconds"].(float64); got != 2 {
			t.Errorf("database_locked.limit_seconds = %v, want 2", locked["limit_seconds"])
		}
		// The pid bd reports is its own, the waiter's: the holder is another
		// process here, which bd cannot see, so no field may read as its pid.
		if got, _ := locked["waiter_pid"].(float64); got <= 0 {
			t.Errorf("database_locked.waiter_pid = %v, want the waiting bd's pid", locked["waiter_pid"])
		}
		if _, ok := locked["pid"]; ok {
			t.Errorf("database_locked has a bare pid field, which reads as the holder's:\n%s", stderr)
		}
	})
}
