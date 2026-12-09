//go:build cgo

package embeddeddolt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/store/nbs"
	"github.com/steveyegge/beads/internal/testutil"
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

	// AC-3: the holder is this process's own live handle, so the error says
	// so: the handle count, this pid, and the oldest handle's age.
	if lte.SelfHandles != 1 {
		t.Errorf("SelfHandles = %d; want 1 (this process's holder handle)", lte.SelfHandles)
	}
	if !strings.Contains(msg, strconv.Itoa(os.Getpid())) {
		t.Errorf("message does not name this pid %d:\n%s", os.Getpid(), msg)
	}
	if !strings.Contains(msg, "oldest open for") {
		t.Errorf("message does not name the oldest handle's age:\n%s", msg)
	}
}

// TestEmbeddedOpenSQLLockEmptyDatabaseHandleCounts pins the registry's key:
// the data directory, not the database. A database="" handle (initSchema,
// clone) holds the LOCK of every database under the dir, so a waiter on
// database "beads" must see it as its own holder. If a future driver stops
// locking unselected databases, the open below succeeds instead and this
// test fails — the signal to re-key the registry per database.
func TestEmbeddedOpenSQLLockEmptyDatabaseHandleCounts(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	// Handle A selects no database, the way initSchema and clone open.
	dbA, cleanupA, err := OpenSQL(ctx, dir, "", "")
	if err != nil {
		t.Fatalf("holder OpenSQL: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	t.Cleanup(func() { _ = cleanupA() })

	t.Setenv("BEADS_LOCK_TIMEOUT", "2s")
	ctxWait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, err = OpenSQL(ctxWait, dir, "beads", "")
	if err == nil {
		t.Fatal("OpenSQL succeeded while a database=\"\" handle held the lock; the registry's data-dir key is stale")
	}
	var lte *LockTimeoutError
	if !errors.As(err, &lte) {
		t.Fatalf("OpenSQL error = %v; want a *LockTimeoutError", err)
	}
	if lte.SelfHandles != 1 {
		t.Errorf("SelfHandles = %d; want 1: the database=\"\" handle on the same data dir is this process's holder", lte.SelfHandles)
	}
}

// TestEmbeddedOpenSQLLockOtherProcessNotCounted is the negative control for
// the registry: a lock held through a plain flock — the test's own, standing
// in for a bd process in another container — is not one of this process's
// OpenSQL handles, so the error must not blame this process and must point
// at the host tools that can find the real holder.
func TestEmbeddedOpenSQLLockOtherProcessNotCounted(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	testutil.HoldDoltDatabaseLock(t, filepath.Join(dir, "beads"))

	t.Setenv("BEADS_LOCK_TIMEOUT", "2s")
	ctxWait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, err := OpenSQL(ctxWait, dir, "beads", "")
	if err == nil {
		t.Fatal("OpenSQL succeeded while another flock held the lock")
	}
	var lte *LockTimeoutError
	if !errors.As(err, &lte) {
		t.Fatalf("OpenSQL error = %v; want a *LockTimeoutError", err)
	}
	if lte.SelfHandles != 0 {
		t.Errorf("SelfHandles = %d; want 0: a foreign flock is not this process's handle", lte.SelfHandles)
	}
	msg := lte.Error()
	for _, want := range []string{"lslocks", "fuser"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing the %q host tool:\n%s", want, msg)
		}
	}
}

// TestEmbeddedOpenSQLLockReleasedWithinBound pins AC-4: a holder that
// releases before the bound lets the waiter's open succeed, and after both
// cleanups — plus a repeated cleanup call — this process's handle count for
// the data directory is exactly 0.
func TestEmbeddedOpenSQLLockReleasedWithinBound(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	dbA, cleanupA, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("holder OpenSQL: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	// Release the lock 500ms in: well before the 10s bound, after the
	// waiter has already started retrying.
	time.AfterFunc(500*time.Millisecond, func() { _ = cleanupA() })

	t.Setenv("BEADS_LOCK_TIMEOUT", "10s")
	ctxWait, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dbB, cleanupB, err := OpenSQL(ctxWait, dir, "beads", "")
	if err != nil {
		t.Fatalf("OpenSQL did not acquire the released lock within the bound: %v", err)
	}
	_ = dbB

	if err := cleanupB(); err != nil {
		t.Fatalf("cleanup of the waiter's handle: %v", err)
	}
	// A repeated cleanup call must be safe and keep the count exact.
	if err := cleanupB(); err != nil {
		t.Fatalf("repeated cleanup: %v", err)
	}
	if err := cleanupA(); err != nil {
		t.Fatalf("repeated cleanup of the holder's handle: %v", err)
	}
	if count, _ := liveHandles(handleRegistryKey(dir)); count != 0 {
		t.Fatalf("handle count for %s after cleanups = %d; want exactly 0", dir, count)
	}
}

// TestEmbeddedOpenSQLHandleRegistryNoLeak pins the registry's lifecycle: a
// failing USE of a missing database deregisters on its error path, and a
// double cleanup never disturbs the count.
func TestEmbeddedOpenSQLHandleRegistryNoLeak(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	_, _, err := OpenSQL(ctx, dir, "missing_db", "")
	if err == nil {
		t.Fatal("OpenSQL of a missing database should fail on USE")
	}
	if count, _ := liveHandles(handleRegistryKey(dir)); count != 0 {
		t.Fatalf("handle count after a failing USE = %d; want 0", count)
	}

	db, cleanup, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	_ = db
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("repeated cleanup: %v", err)
	}
	if count, _ := liveHandles(handleRegistryKey(dir)); count != 0 {
		t.Fatalf("handle count after cleanup and repeated cleanup = %d; want 0", count)
	}
}

// TestEmbeddedOpenSQLLockZeroMeansNoWait pins BEADS_LOCK_TIMEOUT=0: a
// single attempt that fails without waiting, for scripts that want the old
// fail-fast behavior (the BEADS_GATE_WAIT_TIMEOUT=0 precedent).
func TestEmbeddedOpenSQLLockZeroMeansNoWait(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	dbA, cleanupA, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("holder OpenSQL: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	t.Cleanup(func() { _ = cleanupA() })

	t.Setenv("BEADS_LOCK_TIMEOUT", "0")
	ctxWait, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = OpenSQL(ctxWait, dir, "beads", "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("OpenSQL succeeded while another handle held the lock")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("OpenSQL waited %s with BEADS_LOCK_TIMEOUT=0; want a single attempt with no wait", elapsed.Round(time.Second))
	}
	if !errors.Is(err, nbs.ErrDatabaseLocked) {
		t.Fatalf("OpenSQL error = %v; want one matching nbs.ErrDatabaseLocked", err)
	}
}

// TestEmbeddedOpenSQLLockContextDeadlineWins pins AC-6: a caller context
// deadline shorter than the bound ends the wait — by that deadline plus one
// attempt — with Canceled set and context.DeadlineExceeded in the chain.
func TestEmbeddedOpenSQLLockContextDeadlineWins(t *testing.T) {
	embeddedEngineGate(t)
	dir := t.TempDir()
	ctx := context.Background()
	createTestDatabase(t, ctx, dir)

	dbA, cleanupA, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("holder OpenSQL: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	t.Cleanup(func() { _ = cleanupA() })

	// The 10s bound is not what ends this wait: the 1s deadline is.
	t.Setenv("BEADS_LOCK_TIMEOUT", "10s")
	ctxWait, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = OpenSQL(ctxWait, dir, "beads", "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("OpenSQL succeeded while another handle held the lock")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("OpenSQL returned after %s; want by the 1s deadline plus one attempt", elapsed.Round(time.Second))
	}
	var lte *LockTimeoutError
	if !errors.As(err, &lte) {
		t.Fatalf("OpenSQL error = %v; want a *LockTimeoutError", err)
	}
	if !lte.Canceled {
		t.Error("Canceled = false; want true: the caller's 1s deadline ended the wait, not the 10s bound")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err = %v", err)
	}
}

// lockPathSuffix is the tail of every Dolt database lock path under a data
// directory, joined below the database directory.
func lockPathSuffix() string {
	return filepath.Join(".dolt", "noms", "LOCK")
}
