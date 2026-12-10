//go:build cgo

package embeddeddolt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/store/nbs"

	"github.com/steveyegge/beads/internal/remedy"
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
	return openDatabaseWhileLocked(t, dir, "beads")
}

// openDatabaseWhileLocked is openWhileLocked for an open that selects
// database, "" for none.
func openDatabaseWhileLocked(t *testing.T, dir, database string) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, cleanup, err := OpenSQL(ctx, dir, database, "")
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
// An open that selects no database, as every ordinary command's first open
// does (newStore → initSchema → OpenSQL(ctx, dir, "", "")), names the same
// LOCK: the engine loads every database in the data directory, and only its
// `failed to load database "beads"` error says which one was locked
// (lockPathFor), so a Dolt bump that rewords that error fails here instead of
// printing `fuser -v <data dir>`, which finds nothing.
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

	_, err = openDatabaseWhileLocked(t, dir, "")
	if noDatabase := requireLockTimeoutError(t, err); noDatabase.LockPath != wantLock {
		t.Errorf("open of no database: LockPath = %q, want %q, the LOCK of the database the engine could not load: %v", noDatabase.LockPath, wantLock, err)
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
	// The command pastes the LOCK path as one shell word (bare for a plain
	// temp path, quoted otherwise) at the end of its line;
	// TestLockTimeoutErrorQuotesLockPath pins the quoting itself.
	lockArg, note := remedy.CommandArg(runtime.GOOS, lte.LockPath, "<LOCK>")
	for _, want := range []string{"Another process holds the lock", "lslocks", "fuser -v " + lockArg, "BEADS_LOCK_TIMEOUT"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
	if !endsALine(msg, "run: fuser -v "+lockArg+note) {
		t.Errorf("error message does not end a line with the paste-ready fuser command:\n%s", msg)
	}
}

// TestEmbeddedOpenSQLLockReleasedWithinBound pins that the bound only limits
// waiters: an open that is waiting when the holder releases the LOCK inside
// the bound succeeds, and once every handle is cleaned up (cleanup called
// twice, too) this process counts no handle on the data directory.
func TestEmbeddedOpenSQLLockReleasedWithinBound(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	dataDir := absDataDir(dir)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, cleanupA, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	if n, _ := openHandles.snapshot(dataDir); n != 1 {
		t.Fatalf("handle count with the holder open = %d, want 1", n)
	}

	t.Setenv(lockWaitEnv, "30s")
	released := make(chan error, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		released <- cleanupA()
	}()

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer waitCancel()
	dbB, cleanupB, err := OpenSQL(waitCtx, dir, "beads", "")
	if relErr := <-released; relErr != nil {
		t.Fatalf("holder cleanup: %v", relErr)
	}
	if err != nil {
		t.Fatalf("OpenSQL after the holder released within the bound: %v", err)
	}
	if err := dbB.PingContext(waitCtx); err != nil {
		t.Fatalf("ping the second handle: %v", err)
	}
	if n, _ := openHandles.snapshot(dataDir); n != 1 {
		t.Fatalf("handle count with only the second handle open = %d, want 1", n)
	}

	if err := cleanupB(); err != nil {
		t.Fatalf("second handle cleanup: %v", err)
	}
	_ = cleanupB()
	_ = cleanupA()
	if n, _ := openHandles.snapshot(dataDir); n != 0 {
		t.Fatalf("handle count after every cleanup (some twice) = %d, want 0", n)
	}
}

// TestEmbeddedOpenSQLHandleRegistryNoLeak pins the registry's failure paths:
// an open that fails after the engine opened (USE of a missing database)
// leaves no handle counted, and repeated cleanups never drive the count
// below zero or remove another live handle.
func TestEmbeddedOpenSQLHandleRegistryNoLeak(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	dataDir := absDataDir(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if _, cleanup, err := OpenSQL(ctx, dir, "missing_db", ""); err == nil {
		_ = cleanup()
		t.Fatalf("OpenSQL of a missing database succeeded")
	}
	if n, _ := openHandles.snapshot(dataDir); n != 0 {
		t.Fatalf("handle count after a failed open = %d, want 0", n)
	}

	_, cleanup1, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = cleanup1()
	_ = cleanup1()
	_, cleanup2, err := OpenSQL(ctx, dir, "beads", "")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = cleanup1() // a stale cleanup must not release the live handle
	if n, _ := openHandles.snapshot(dataDir); n != 1 {
		t.Fatalf("handle count with one live handle after stale cleanups = %d, want 1", n)
	}
	_ = cleanup2()
	if n, _ := openHandles.snapshot(dataDir); n != 0 {
		t.Fatalf("handle count after every cleanup = %d, want 0", n)
	}
}

// TestEmbeddedOpenSQLLockZeroMeansNoWait pins BEADS_LOCK_TIMEOUT=0 on the
// engine: one attempt, a prompt typed failure, and never the driver's silent
// read-only fallback (which a nil BackOff would select). The holder is an
// older handle of this process, as another goroutine's running transaction
// would be, so the wait is a self-wait, and the error reads it as that other
// work (and offers the bound) or, if nothing else was running, likely a
// nested or leaked open, not certainly a bd bug.
func TestEmbeddedOpenSQLLockZeroMeansNoWait(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "beads")

	t.Setenv(lockWaitEnv, "0")
	elapsed, err := openWhileLocked(t, dir)
	lte := requireLockTimeoutError(t, err)
	if lte.Limit != 0 {
		t.Errorf("Limit = %s, want 0", lte.Limit)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("OpenSQL with %s=0 took %s; want a single attempt (< 5s)", lockWaitEnv, elapsed)
	}
	if !lte.waitedOnSelf() {
		t.Fatalf("SelfHandles = %d, SelfOldest = %s, Waited = %s: want a self-wait (the holder handle predates the wait)", lte.SelfHandles, lte.SelfOldest, lte.Waited)
	}
	msg := lte.Error()
	for _, want := range []string{"other work in this process", "set " + lockWaitEnv + " to wait longer", "likely nested or leaked"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
}

// TestEmbeddedOpenSQLLockContextDeadlineWins pins that a caller deadline
// shorter than BEADS_LOCK_TIMEOUT still ends the wait first, and that the
// error says so: Canceled is set and errors.Is matches the deadline, while
// the error stays a typed lock error.
func TestEmbeddedOpenSQLLockContextDeadlineWins(t *testing.T) {
	requireEmbeddedDoltForLockWait(t)
	dir := newLockWaitDataDir(t)
	holdOpenSQL(t, dir, "beads")

	t.Setenv(lockWaitEnv, "60s")
	const deadline = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	_, cleanup, err := OpenSQL(ctx, dir, "beads", "")
	elapsed := time.Since(start)
	if err == nil {
		_ = cleanup()
		t.Fatalf("OpenSQL succeeded while another handle held the database lock")
	}
	// The deadline plus one open attempt; far below the 60 s bound.
	if elapsed >= deadline+5*time.Second {
		t.Fatalf("OpenSQL returned after %s with a %s deadline; want by the deadline plus one attempt", elapsed, deadline)
	}
	lte := requireLockTimeoutError(t, err)
	if !lte.Canceled {
		t.Errorf("Canceled = false, want true when the caller's deadline ended the wait")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false for %v", err)
	}
	if lte.Limit != 60*time.Second {
		t.Errorf("Limit = %s, want 60s", lte.Limit)
	}
	if msg := lte.Error(); !strings.Contains(msg, "context deadline exceeded") || !strings.Contains(msg, "BEADS_LOCK_TIMEOUT=1m0s") {
		t.Errorf("error message does not say the deadline ended the wait before the bound:\n%s", msg)
	}
}
