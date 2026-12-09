//go:build cgo

package embeddeddolt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/store/nbs"
)

// embeddedEngineGate skips unless the embedded lane opted in, the way the
// package's other engine tests do (concurrency_test.go).
func embeddedEngineGate(t *testing.T) {
	t.Helper()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt lock-wait tests")
	}
}

// createTestDatabase opens the data dir with no database selected and creates
// database beads in it, the way initSchema does, then closes the handle.
func createTestDatabase(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	db, cleanup, err := OpenSQL(ctx, dir, "", "")
	if err != nil {
		t.Fatalf("init OpenSQL: %v", err)
	}
	defer func() { _ = cleanup() }()
	if _, err := db.ExecContext(ctx, "CREATE DATABASE beads"); err != nil {
		t.Fatalf("CREATE DATABASE beads: %v", err)
	}
}

// TestEmbeddedOpenSQLLockWaitIsBounded reproduces GH#8682: a second OpenSQL
// on a data dir whose .dolt/noms/LOCK is held must give up within the
// BEADS_LOCK_TIMEOUT bound instead of retrying until context cancellation.
// No bd command context has a deadline, so before the bound the waiter
// retried every <=5s until the process was killed — the 5h42m hang.
func TestEmbeddedOpenSQLLockWaitIsBounded(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	// Handle A holds the exclusive LOCK every OpenSQL handle takes.
	dbA, cleanupA, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("holder OpenSQL: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	t.Cleanup(func() { _ = cleanupA() })

	t.Setenv("BEADS_LOCK_TIMEOUT", "2s")

	// A context with no deadline is what every real bd command passes; the
	// 20s deadline here only keeps a regression from stalling the test run.
	ctxWait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = OpenSQL(ctxWait, dir, "beads", "")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("OpenSQL succeeded while another handle held the lock")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("OpenSQL waited %s for the lock; want bounded under 10s (BEADS_LOCK_TIMEOUT=2s)", elapsed.Round(time.Second))
	}
	if !errors.Is(err, nbs.ErrDatabaseLocked) {
		t.Fatalf("OpenSQL error = %v; want one matching nbs.ErrDatabaseLocked", err)
	}

	// AC-2: the failure is a *LockTimeoutError whose message names the lock
	// path, the time waited and the knob with its effective limit, and keeps
	// the driver's text for the existing string classifiers.
	var lte *LockTimeoutError
	if !errors.As(err, &lte) {
		t.Fatalf("OpenSQL error = %v; want a *LockTimeoutError", err)
	}
	if lte.Canceled {
		t.Error("Canceled = true; want false: the 2s bound ended the wait, not the 20s test deadline")
	}
	if lte.Limit != 2*time.Second {
		t.Errorf("Limit = %s; want 2s", lte.Limit)
	}
	if want := filepath.Join(dir, "beads", lockPathSuffix()); lte.LockPath != want {
		t.Errorf("LockPath = %q; want %q", lte.LockPath, want)
	}
	if !filepath.IsAbs(lte.LockPath) {
		t.Errorf("LockPath = %q; want absolute", lte.LockPath)
	}
	msg := lte.Error()
	for _, want := range []string{lte.LockPath, lockTimeoutEnv, "2s", "locked by another dolt process"} {
		if !strings.Contains(msg, want) {
			t.Errorf("LockTimeoutError message missing %q:\n%s", want, msg)
		}
	}
}

// lockPathSuffix is the tail of every Dolt database lock path under a data
// directory, joined below the database directory.
func lockPathSuffix() string {
	return filepath.Join(".dolt", "noms", "LOCK")
}
