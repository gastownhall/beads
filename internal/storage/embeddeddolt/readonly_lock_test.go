//go:build cgo && unix

package embeddeddolt_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

const (
	readOnlyLockKey   = "readonly_lock_probe"
	readOnlyLockValue = "written-before-lock"
)

// TestEmbeddedOpenReadOnly_DoesNotWaitForHeldLock pins that a strict
// read-only open is served while another process holds the database's
// exclusive .dolt/noms/LOCK, instead of waiting for the holder to finish
// (GH#8814). A writable open of the same database, under the same held lock,
// is the control: it must still wait, so the read is shown to pass a lock that
// is really held. With the platform set to Windows, the strict read-only opens
// must wait too.
func TestEmbeddedOpenReadOnly_DoesNotWaitForHeldLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}

	ctx := t.Context()
	beadsDir := filepath.Join(t.TempDir(), ".beads")

	store, err := embeddeddolt.Open(ctx, beadsDir, "lockdb", "main")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.SetLocalMetadata(ctx, readOnlyLockKey, readOnlyLockValue); err != nil {
		t.Fatalf("SetLocalMetadata: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	releaseLocks := holdNomsLocks(t, filepath.Join(beadsDir, "embeddeddolt"))

	// Control: writable opens really wait on the held lock and never fall
	// back to a read-only open, so the reads below pass a lock that is held.
	t.Run("writable opens wait for the held lock", func(t *testing.T) {
		writable := []struct {
			name string
			open func(context.Context, string, string, string) (*embeddeddolt.EmbeddedDoltStore, error)
		}{
			{"Open", embeddeddolt.Open},
			{"OpenForReadOnlyCommand", embeddeddolt.OpenForReadOnlyCommand},
		}
		for _, tc := range writable {
			writeCtx, cancelWrite := context.WithTimeout(ctx, 2*time.Second)
			w, err := tc.open(writeCtx, beadsDir, "lockdb", "main")
			cancelWrite()
			if err == nil {
				if w != nil {
					_ = w.Close()
				}
				t.Fatalf("%s under a held LOCK = nil error, want it to wait until its deadline", tc.name)
			}
			if w != nil {
				_ = w.Close()
				t.Fatalf("%s under a held LOCK returned a store with error %v, want no store", tc.name, err)
			}
		}
	})

	t.Run("OpenReadOnly reads the pre-lock value", func(t *testing.T) {
		readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
		defer cancelRead()
		start := time.Now()
		ro, err := embeddeddolt.OpenReadOnly(readCtx, beadsDir, "lockdb", "main")
		if err != nil {
			t.Fatalf("OpenReadOnly under a held LOCK: %v (after %s)", err, time.Since(start))
		}
		defer func() { _ = ro.Close() }()
		requireLockProbeValue(t, readCtx, ro, "OpenReadOnly")
		t.Logf("read-only open and read under a held LOCK took %s", time.Since(start))

		// Outlast the store's idle expiry (200 ms), so the next read opens
		// a new engine through the slot's opener: a reopen after the idle
		// disposal must not wait for the lock either.
		time.Sleep(500 * time.Millisecond)
		requireLockProbeValue(t, readCtx, ro, "OpenReadOnly after idle reopen")
	})

	t.Run("OpenForPreviewCommand reads the pre-lock value", func(t *testing.T) {
		readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
		defer cancelRead()
		start := time.Now()
		preview, err := embeddeddolt.OpenForPreviewCommand(readCtx, beadsDir, "lockdb", "main")
		if err != nil {
			t.Fatalf("OpenForPreviewCommand under a held LOCK: %v (after %s)", err, time.Since(start))
		}
		defer func() { _ = preview.Close() }()
		requireLockProbeValue(t, readCtx, preview, "OpenForPreviewCommand")
		t.Logf("preview open and read under a held LOCK took %s", time.Since(start))
	})

	// On Windows the strict read-only opens keep waiting (lockFreeReadOnlyOpen):
	// there a lock-free reader would make a concurrent writer's gc crash. No
	// CI lane runs this package on Windows, so this runs that path here, with
	// OpenSQLReadOnly told it is on Windows.
	t.Run("on Windows the strict read-only opens wait for the held lock", func(t *testing.T) {
		embeddeddolt.SetReadOnlyOpenGOOSForTest(t, "windows")
		strict := []struct {
			name string
			open func(context.Context, string, string, string) (*embeddeddolt.EmbeddedDoltStore, error)
		}{
			{"OpenReadOnly", embeddeddolt.OpenReadOnly},
			{"OpenForPreviewCommand", embeddeddolt.OpenForPreviewCommand},
		}
		const deadline = 2 * time.Second
		for _, tc := range strict {
			waitCtx, cancelWait := context.WithTimeout(ctx, deadline)
			start := time.Now()
			s, err := tc.open(waitCtx, beadsDir, "lockdb", "main")
			took := time.Since(start)
			cancelWait()
			if err == nil {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("%s on Windows under a held LOCK = nil error after %s, want it to wait until its deadline", tc.name, took)
			}
			if s != nil {
				_ = s.Close()
				t.Fatalf("%s on Windows under a held LOCK returned a store with error %v, want no store", tc.name, err)
			}
			// An error well before the deadline is some other failure, not
			// the wait this subtest pins.
			if took < deadline/2 {
				t.Fatalf("%s on Windows under a held LOCK failed after %s with %v, want it to wait for about %s", tc.name, took, err, deadline)
			}
		}
	})

	// Runs last: it releases the held locks.
	t.Run("writes through the read-only store are refused", func(t *testing.T) {
		readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
		defer cancelRead()
		ro, err := embeddeddolt.OpenReadOnly(readCtx, beadsDir, "lockdb", "main")
		if err != nil {
			t.Fatalf("OpenReadOnly under a held LOCK: %v", err)
		}
		err = ro.SetLocalMetadata(readCtx, readOnlyLockKey, "written-under-lock")
		if !errors.Is(err, embeddeddolt.ErrReadOnly) {
			_ = ro.Close()
			t.Fatalf("SetLocalMetadata on read-only store = %v, want an error matching embeddeddolt.ErrReadOnly", err)
		}
		if err := ro.Close(); err != nil {
			t.Fatalf("Close read-only store: %v", err)
		}

		releaseLocks()
		w, err := embeddeddolt.Open(readCtx, beadsDir, "lockdb", "main")
		if err != nil {
			t.Fatalf("writable Open after releasing the locks: %v", err)
		}
		defer func() { _ = w.Close() }()
		requireLockProbeValue(t, readCtx, w, "writable Open after release")
	})
}

// requireLockProbeValue reads the probe key through store and fails unless it
// returns the value written before the locks were taken.
func requireLockProbeValue(t *testing.T, ctx context.Context, store *embeddeddolt.EmbeddedDoltStore, what string) {
	t.Helper()
	got, err := store.GetLocalMetadata(ctx, readOnlyLockKey)
	if err != nil {
		t.Fatalf("%s: GetLocalMetadata: %v", what, err)
	}
	if got != readOnlyLockValue {
		t.Fatalf("%s: GetLocalMetadata = %q, want %q", what, got, readOnlyLockValue)
	}
}

// holdNomsLocks takes the exclusive flock Dolt takes on every .dolt/noms/LOCK
// under dataDir, through a separate open file description so it contends with
// this process's own opens. The returned func releases them; they are also
// released when the test ends.
func holdNomsLocks(t *testing.T, dataDir string) (release func()) {
	t.Helper()
	var files []*os.File
	err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "LOCK" || filepath.Base(filepath.Dir(path)) != "noms" {
			return nil
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // test's own temp dir
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			return err
		}
		files = append(files, f)
		return nil
	})
	var once sync.Once
	release = func() {
		once.Do(func() {
			for _, f := range files {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}
		})
	}
	t.Cleanup(release)
	if err != nil {
		t.Fatalf("holding noms LOCK files under %s: %v", dataDir, err)
	}
	if len(files) == 0 {
		t.Fatalf("no .dolt/noms/LOCK file found under %s", dataDir)
	}
	return release
}
