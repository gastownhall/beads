//go:build cgo

package embeddeddolt

import (
	"context"
	"os"
	"testing"
	"time"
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
