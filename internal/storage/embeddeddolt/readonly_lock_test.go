//go:build cgo && unix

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

// TestEmbeddedOpenReadOnly_DoesNotWaitForHeldLock pins that a read-only open
// is served while another process holds the database's exclusive
// .dolt/noms/LOCK, instead of waiting for the holder to finish. A writable
// open of the same database, under the same held lock, is the control: it
// must still wait, so the read is shown to pass a lock that is really held.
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
	if err := store.SetLocalMetadata(ctx, "readonly_lock_probe", "written-before-lock"); err != nil {
		t.Fatalf("SetLocalMetadata: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	holdNomsLocks(t, filepath.Join(beadsDir, "embeddeddolt"))

	writeCtx, cancelWrite := context.WithTimeout(ctx, 2*time.Second)
	defer cancelWrite()
	if w, err := embeddeddolt.Open(writeCtx, beadsDir, "lockdb", "main"); err == nil {
		_ = w.Close()
		t.Fatal("writable Open under a held LOCK = nil error, want it to wait until its deadline")
	}

	readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRead()
	start := time.Now()
	ro, err := embeddeddolt.OpenReadOnly(readCtx, beadsDir, "lockdb", "main")
	if err != nil {
		t.Fatalf("OpenReadOnly under a held LOCK: %v", err)
	}
	defer func() { _ = ro.Close() }()
	got, err := ro.GetLocalMetadata(readCtx, "readonly_lock_probe")
	if err != nil {
		t.Fatalf("GetLocalMetadata under a held LOCK: %v", err)
	}
	if got != "written-before-lock" {
		t.Fatalf("GetLocalMetadata = %q, want %q", got, "written-before-lock")
	}
	t.Logf("read-only open and read under a held LOCK took %s", time.Since(start))

	err = ro.SetLocalMetadata(readCtx, "readonly_lock_probe", "written-under-lock")
	if !errors.Is(err, embeddeddolt.ErrReadOnly) {
		t.Fatalf("SetLocalMetadata on read-only store = %v, want an error matching embeddeddolt.ErrReadOnly", err)
	}
}

// holdNomsLocks takes the exclusive flock Dolt takes on every .dolt/noms/LOCK
// under dataDir, through a separate open file description so it contends with
// this process's own opens, and releases them when the test ends.
func holdNomsLocks(t *testing.T, dataDir string) {
	t.Helper()
	var held int
	err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "LOCK" || filepath.Base(filepath.Dir(path)) != "noms" {
			return nil
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			return err
		}
		t.Cleanup(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
		held++
		return nil
	})
	if err != nil {
		t.Fatalf("holding noms LOCK files under %s: %v", dataDir, err)
	}
	if held == 0 {
		t.Fatalf("no .dolt/noms/LOCK file found under %s", dataDir)
	}
}
