//go:build cgo && !windows

package embeddeddolt_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// TestEmbeddedOpenReadOnly_DoesNotWaitForHeldLock covers GH#8814: a strict
// read-only embedded open (bd --readonly, a --dry-run/--inspect preview,
// cross-repo hydration) must not queue behind another process holding the
// exclusive journal lock (.dolt/noms/LOCK); Dolt serves that open read-only
// from the last committed state once the driver's lock-retry BackOff stops
// turning the 100 ms journal-lock timeout into ErrDatabaseLocked. Writable
// opens keep waiting for the holder; the control subtest proves the lock
// really is held, so the read-only results are not vacuous.
func TestEmbeddedOpenReadOnly_DoesNotWaitForHeldLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	ctx := t.Context()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	dataDir := filepath.Join(beadsDir, "embeddeddolt")

	// A value committed before the lock is taken, to read back while held.
	store, err := embeddeddolt.Open(ctx, beadsDir, "testdb", "main")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.SetConfig(ctx, "issue_prefix", "ro"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	store.Close()

	// Hold every noms/LOCK exclusively from a separate file description, as
	// another bd process would.
	release := holdNomsLocks(t, dataDir)

	// Control: a writable open really waits on the held lock (AC-4).
	t.Run("WritableOpenWaitsForHeldLock", func(t *testing.T) {
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		defer wcancel()
		if w, werr := embeddeddolt.Open(wctx, beadsDir, "testdb", "main"); werr == nil {
			w.Close()
			t.Fatal("writable Open succeeded while the lock was held; control invalid")
		}
	})

	// AC-1: the strict read-only open is served without waiting.
	t.Run("OpenReadOnlyReadsPreLockValue", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcancel()
		start := time.Now()
		ro, err := embeddeddolt.OpenReadOnly(rctx, beadsDir, "testdb", "main")
		if err != nil {
			t.Fatalf("OpenReadOnly while lock held: %v (after %s); want a lock-free read-only open", err, time.Since(start))
		}
		defer ro.Close()
		got, err := ro.GetConfig(rctx, "issue_prefix")
		if err != nil || got != "ro" {
			t.Fatalf("GetConfig = %q, %v after %s; want %q, nil", got, err, time.Since(start), "ro")
		}
		t.Logf("lock-held read-only open+read took %s", time.Since(start))
	})

	// AC-2: preview opens go through the same lock-free path.
	t.Run("PreviewOpenReadsPreLockValue", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcancel()
		start := time.Now()
		pv, err := embeddeddolt.OpenForPreviewCommand(rctx, beadsDir, "testdb", "main")
		if err != nil {
			t.Fatalf("OpenForPreviewCommand while lock held: %v (after %s); want a lock-free read-only open", err, time.Since(start))
		}
		defer pv.Close()
		got, err := pv.GetConfig(rctx, "issue_prefix")
		if err != nil || got != "ro" {
			t.Fatalf("GetConfig = %q, %v after %s; want %q, nil", got, err, time.Since(start), "ro")
		}
		t.Logf("lock-held preview open+read took %s", time.Since(start))
	})

	// Engine slot: the reopen after an idle expiry is lock-free too
	// (defaultEngineIdle is 200 ms; the gap below is twice that).
	t.Run("IdleReopenStaysLockFree", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcancel()
		ro, err := embeddeddolt.OpenReadOnly(rctx, beadsDir, "testdb", "main")
		if err != nil {
			t.Fatalf("OpenReadOnly while lock held: %v", err)
		}
		defer ro.Close()
		if got, err := ro.GetConfig(rctx, "issue_prefix"); err != nil || got != "ro" {
			t.Fatalf("first GetConfig = %q, %v; want %q, nil", got, err, "ro")
		}
		time.Sleep(400 * time.Millisecond) // > defaultEngineIdle (200 ms)
		start := time.Now()
		if got, err := ro.GetConfig(rctx, "issue_prefix"); err != nil || got != "ro" {
			t.Fatalf("GetConfig after idle reopen = %q, %v (after %s); want %q, nil", got, err, time.Since(start), "ro")
		}
		t.Logf("idle reopen read took %s while the lock was held", time.Since(start))
	})

	// AC-4: ordinary read commands open writable stores and keep waiting.
	t.Run("OpenForReadOnlyCommandWaitsForHeldLock", func(t *testing.T) {
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		defer wcancel()
		if w, werr := embeddeddolt.OpenForReadOnlyCommand(wctx, beadsDir, "testdb", "main"); werr == nil {
			w.Close()
			t.Fatal("OpenForReadOnlyCommand succeeded while the lock was held; control invalid")
		}
	})

	// AC-3: writes through the read-only store are refused, and the refused
	// write leaves the committed value intact once the lock is free again.
	// Runs last: it releases the held locks.
	t.Run("ReadOnlyStoreRefusesWrites", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcancel()
		ro, err := embeddeddolt.OpenReadOnly(rctx, beadsDir, "testdb", "main")
		if err != nil {
			t.Fatalf("OpenReadOnly while lock held: %v", err)
		}
		if err := ro.SetConfig(rctx, "issue_prefix", "mutated"); !errors.Is(err, embeddeddolt.ErrReadOnly) {
			ro.Close()
			t.Fatalf("SetConfig on read-only store = %v; want ErrReadOnly", err)
		}
		if err := ro.Close(); err != nil {
			t.Fatalf("close read-only store: %v", err)
		}
		release()
		w, err := embeddeddolt.Open(ctx, beadsDir, "testdb", "main")
		if err != nil {
			t.Fatalf("writable Open after lock release: %v", err)
		}
		defer w.Close()
		got, err := w.GetConfig(ctx, "issue_prefix")
		if err != nil || got != "ro" {
			t.Fatalf("GetConfig after release = %q, %v; want %q, nil (the refused write must not have landed)", got, err, "ro")
		}
	})
}

// holdNomsLocks takes an exclusive flock on every .dolt/noms/LOCK under
// dataDir from its own file description, the way another bd process holding
// the store would, and returns a function that releases them all. Cleanup
// releases any locks still held when the test ends.
func holdNomsLocks(t *testing.T, dataDir string) (release func()) {
	t.Helper()
	var held []*os.File
	_ = filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "LOCK" || filepath.Base(filepath.Dir(p)) != "noms" {
			return nil
		}
		f, oerr := os.OpenFile(p, os.O_RDWR, 0) //nolint:gosec // test's own temp dir
		if oerr != nil {
			t.Fatalf("open %s: %v", p, oerr)
		}
		if ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); ferr != nil {
			f.Close()
			t.Fatalf("flock %s: %v", p, ferr)
		}
		held = append(held, f)
		return nil
	})
	if len(held) == 0 {
		t.Fatal("no noms/LOCK files found to hold")
	}
	release = func() {
		for _, f := range held {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}
		held = nil
	}
	t.Cleanup(release)
	return release
}
