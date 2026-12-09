//go:build cgo

package embeddeddolt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/store/nbs"

	"github.com/steveyegge/beads/internal/testutil"
)

// These tests set BEADS_LOCK_TIMEOUT with t.Setenv, so none of them may call
// t.Parallel.

func requireEmbeddedDoltForLockWait(t *testing.T) {
	t.Helper()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
}

// newLockWaitDataDir creates an embedded data directory holding one database,
// "beads", and returns the data directory.
func newLockWaitDataDir(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	db, cleanup, err := OpenSQL(ctx, dir, "", "")
	if err != nil {
		t.Fatalf("open data dir: %v", err)
	}
	if _, err := db.ExecContext(ctx, "CREATE DATABASE beads"); err != nil {
		_ = cleanup()
		t.Fatalf("create database: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("close data dir: %v", err)
	}
	return dir
}

// holdOpenSQL opens a handle on dir/database and keeps it, and with it the
// database LOCK, until the test ends.
func holdOpenSQL(t *testing.T, dir, database string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, cleanup, err := OpenSQL(ctx, dir, database, "")
	if err != nil {
		t.Fatalf("open holder handle: %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
}

// openWhileLocked calls OpenSQL on dir/beads under a 20 s context, as a
// stand-in for a bd command whose context has no deadline: the 20 s is only
// a backstop so a regression fails instead of hanging the test binary.
func openWhileLocked(t *testing.T, dir string) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, cleanup, err := OpenSQL(ctx, dir, "beads", "")
	elapsed := time.Since(start)
	if err == nil {
		_ = cleanup()
		t.Fatalf("OpenSQL succeeded while another handle held the database lock")
	}
	return elapsed, err
}

// TestEmbeddedOpenSQLLockWaitIsBounded pins GH#8682: an open that cannot take
// the database lock gives up after BEADS_LOCK_TIMEOUT instead of retrying until
// its context is cancelled (bd command contexts have no deadline, so that was
// "forever").
func TestEmbeddedOpenSQLLockWaitIsBounded(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "beads")

	t.Setenv(lockWaitEnv, "2s")
	elapsed, err := openWhileLocked(t, dir)
	if elapsed >= 10*time.Second {
		t.Fatalf("OpenSQL waited %s for a held lock with %s=2s; want < 10s (err: %v)", elapsed, lockWaitEnv, err)
	}
}

// requireLockTimeoutError asserts err is a *LockTimeoutError that still
// unwraps to the driver's nbs.ErrDatabaseLocked, and returns it.
func requireLockTimeoutError(t *testing.T, err error) *LockTimeoutError {
	t.Helper()
	var lte *LockTimeoutError
	if !errors.As(err, &lte) {
		t.Fatalf("OpenSQL error is %T, want *LockTimeoutError in its chain: %v", err, err)
	}
	if !errors.Is(err, nbs.ErrDatabaseLocked) {
		t.Fatalf("errors.Is(err, nbs.ErrDatabaseLocked) = false for %v", err)
	}
	return lte
}

// TestEmbeddedOpenSQLLockTimeoutErrorIsTyped pins the error a bounded wait
// ends in: typed, still the driver's lock error underneath, and naming the
// absolute LOCK path, the time waited and the knob with its effective value.
func TestEmbeddedOpenSQLLockTimeoutErrorIsTyped(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "beads")

	t.Setenv(lockWaitEnv, "2s")
	_, err := openWhileLocked(t, dir)
	lte := requireLockTimeoutError(t, err)

	absDir, absErr := filepath.Abs(dir)
	if absErr != nil {
		t.Fatalf("abs: %v", absErr)
	}
	wantLock := filepath.Join(absDir, "beads", ".dolt", "noms", "LOCK")
	if lte.LockPath != wantLock {
		t.Errorf("LockPath = %q, want %q", lte.LockPath, wantLock)
	}
	if !filepath.IsAbs(lte.LockPath) {
		t.Errorf("LockPath %q is not absolute", lte.LockPath)
	}
	if lte.DataDir != absDir {
		t.Errorf("DataDir = %q, want %q", lte.DataDir, absDir)
	}
	if lte.Limit != 2*time.Second {
		t.Errorf("Limit = %s, want 2s", lte.Limit)
	}
	if lte.Waited <= 0 || lte.Waited >= 10*time.Second {
		t.Errorf("Waited = %s, want within (0, 10s)", lte.Waited)
	}
	msg := lte.Error()
	for _, want := range []string{
		wantLock,
		"BEADS_LOCK_TIMEOUT=2s",
		"locked by another dolt process",
		lte.Waited.Round(time.Millisecond).String(),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
}

// TestEmbeddedOpenSQLLockSelfHandleIsNamed pins the self-wait diagnosis: when
// the holder is another OpenSQL handle in this same process, the error counts
// it and names this pid and the oldest handle's age, instead of blaming
// another process.
func TestEmbeddedOpenSQLLockSelfHandleIsNamed(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "beads")

	t.Setenv(lockWaitEnv, "2s")
	_, err := openWhileLocked(t, dir)
	lte := requireLockTimeoutError(t, err)
	if lte.SelfHandles != 1 {
		t.Fatalf("SelfHandles = %d, want 1 (the holder is this process's own handle): %v", lte.SelfHandles, err)
	}
	if lte.Pid != os.Getpid() {
		t.Errorf("Pid = %d, want %d", lte.Pid, os.Getpid())
	}
	if lte.SelfOldest <= 0 {
		t.Errorf("SelfOldest = %s, want > 0", lte.SelfOldest)
	}
	msg := lte.Error()
	for _, want := range []string{
		fmt.Sprintf("pid %d", os.Getpid()),
		"1 other open handle(s)",
		lte.SelfOldest.Round(time.Millisecond).String(),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Another process holds the lock") {
		t.Errorf("self-wait message blames another process:\n%s", msg)
	}
}

// TestEmbeddedOpenSQLLockEmptyDatabaseHandleCounts pins the registry key: a
// handle opened with database="" loads, and locks, every database under the
// data directory, so it must count as a self handle for an open of "beads".
// If a future driver stops locking databases a handle did not select, the
// open below succeeds and this test fails: re-key the registry per database.
func TestEmbeddedOpenSQLLockEmptyDatabaseHandleCounts(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "")

	t.Setenv(lockWaitEnv, "2s")
	_, err := openWhileLocked(t, dir)
	lte := requireLockTimeoutError(t, err)
	if lte.SelfHandles != 1 {
		t.Fatalf("SelfHandles = %d, want 1 (a database=\"\" handle holds every LOCK in the data dir): %v", lte.SelfHandles, err)
	}
}

// TestEmbeddedOpenSQLLockOtherHolderNamesHostTools pins the other branch:
// when no handle of this process holds the data directory, the lock belongs
// to someone else (here a bare flock, as a process in another container
// would hold it), and the message points at the host tools that find it.
func TestEmbeddedOpenSQLLockOtherHolderNamesHostTools(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	testutil.HoldDoltDatabaseLock(t, filepath.Join(dir, "beads"))

	t.Setenv(lockWaitEnv, "2s")
	_, err := openWhileLocked(t, dir)
	lte := requireLockTimeoutError(t, err)
	if lte.SelfHandles != 0 {
		t.Fatalf("SelfHandles = %d, want 0 (no handle of this process is open): %v", lte.SelfHandles, err)
	}
	msg := lte.Error()
	for _, want := range []string{"Another process holds the lock", "lslocks", "fuser -v " + lte.LockPath, "BEADS_LOCK_TIMEOUT"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
}
