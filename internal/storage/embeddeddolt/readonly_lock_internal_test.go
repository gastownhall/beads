//go:build cgo && !windows

package embeddeddolt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/types"
)

// TestEmbeddedOpenReadOnlyDoesNotWaitForHeldLock pins gastownhall/beads#8814
// (PR #8813): a strict read-only open (bd --readonly, previews) must read
// while another process holds the database's noms/LOCK, through Dolt's own
// busy-lock fallback (wait ~100ms, then open read-only without the lock),
// instead of queueing behind the holder until its context ends.
func TestEmbeddedOpenReadOnlyDoesNotWaitForHeldLock(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	ctx := context.Background()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	dataDir := filepath.Join(beadsDir, "embeddeddolt")
	const database = "readonlylock"

	// A database with one committed issue, and nothing in this process
	// holding it: the locks taken below are the only holders.
	writable, err := Open(ctx, beadsDir, database, "main")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := writable.SetConfig(ctx, "issue_prefix", "rl"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if err := writable.RunInTransaction(ctx, "bd: create rl-1", func(tx storage.Transaction) error {
		return tx.CreateIssue(ctx, engineTestIssue("rl-1"), "tester")
	}); err != nil {
		t.Fatalf("create rl-1: %v", err)
	}
	if err := writable.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireEngineReleased(t, writable)

	// Hold every noms/LOCK in the data directory through a separate open
	// file description, as another process with the database open does.
	// The locks release when this subtest ends.
	t.Run("locks held", func(t *testing.T) {
		var dbDirs []string
		err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() && d.Name() == "noms" {
				dbDirs = append(dbDirs, filepath.Dir(filepath.Dir(p)))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dataDir, err)
		}
		if len(dbDirs) == 0 {
			t.Fatalf("no .dolt/noms under %s", dataDir)
		}
		for _, dir := range dbDirs {
			testutil.HoldDoltDatabaseLock(t, dir)
		}

		// Control (AC-3): a writable open still fails with the lock error,
		// which proves the locks above are really held — the read-only
		// subtests that follow cannot pass by accident.
		t.Run("writable open still fails", func(t *testing.T) {
			wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, cleanup, err := OpenSQL(wctx, dataDir, database, "main")
			if err == nil {
				_ = cleanup()
				t.Fatal("writable OpenSQL under a held lock succeeded; the lock is not really held")
			}
			if !strings.Contains(err.Error(), "locked by another dolt process") {
				t.Fatalf("writable OpenSQL under a held lock = %v; want the lock error, not only a deadline", err)
			}
		})

		// AC-1: both strict read-only entry points open and read the
		// committed issue well inside their deadline.
		for _, entry := range []struct {
			name string
			open func(context.Context, string, string, string) (*EmbeddedDoltStore, error)
		}{
			{"OpenReadOnly", OpenReadOnly},
			{"OpenForPreviewCommand", OpenForPreviewCommand},
		} {
			t.Run(entry.name, func(t *testing.T) {
				openCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				start := time.Now()
				store, err := entry.open(openCtx, beadsDir, database, "main")
				if err != nil {
					t.Fatalf("open with noms/LOCK held after %s = %v; want a lock-free read-only open", time.Since(start), err)
				}
				defer func() { _ = store.Close() }()
				got, err := store.GetIssue(openCtx, "rl-1")
				if err != nil {
					t.Fatalf("GetIssue with noms/LOCK held after %s = %v", time.Since(start), err)
				}
				if got == nil || got.ID != "rl-1" || got.Title != "rl-1" {
					t.Fatalf("GetIssue = %+v, want issue rl-1", got)
				}
				if d := time.Since(start); d > 5*time.Second {
					t.Fatalf("open+read took %s with the lock held; want under 5s through Dolt's busy-lock fallback", d)
				}
			})
		}

		// AC-2: after the idle expiry disposes the engine, the next read
		// reopens it, and the reopen must be as lock-free as the first
		// open. This catches a fix that changes only the drift-check open:
		// there the first read itself hangs on the engine slot's opener.
		for _, entry := range []struct {
			name string
			open func(context.Context, string, string, string) (*EmbeddedDoltStore, error)
		}{
			{"OpenReadOnly", OpenReadOnly},
			{"OpenForPreviewCommand", OpenForPreviewCommand},
		} {
			t.Run("reopen after idle expiry "+entry.name, func(t *testing.T) {
				openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				store, err := entry.open(openCtx, beadsDir, database, "main")
				if err != nil {
					t.Fatalf("open with noms/LOCK held: %v", err)
				}
				defer func() { _ = store.Close() }()
				counter := &engineCounter{}
				store.engine.open = counter.wrap(store.engine.open)
				store.engine.idle = 5 * time.Millisecond
				if _, err := store.GetIssue(openCtx, "rl-1"); err != nil {
					t.Fatalf("first read with noms/LOCK held: %v", err)
				}
				waitForEngineRelease(t, counter)

				start := time.Now()
				got, err := store.GetIssue(openCtx, "rl-1")
				if err != nil {
					t.Fatalf("read after idle expiry with noms/LOCK held after %s = %v", time.Since(start), err)
				}
				if got == nil || got.ID != "rl-1" {
					t.Fatalf("GetIssue after idle expiry = %+v, want issue rl-1", got)
				}
				if d := time.Since(start); d > 5*time.Second {
					t.Fatalf("read after idle expiry took %s with the lock held; want under 5s", d)
				}
				if n := counter.opens.Load(); n != 2 {
					t.Fatalf("opened %d engines, want 2 (before and after the idle expiry)", n)
				}
			})
		}

		// AC-3: writes through either read-only store are refused with
		// ErrReadOnly, without waiting on the lock.
		for _, entry := range []struct {
			name string
			open func(context.Context, string, string, string) (*EmbeddedDoltStore, error)
		}{
			{"OpenReadOnly", OpenReadOnly},
			{"OpenForPreviewCommand", OpenForPreviewCommand},
		} {
			t.Run("writes refused "+entry.name, func(t *testing.T) {
				openCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				store, err := entry.open(openCtx, beadsDir, database, "main")
				if err != nil {
					t.Fatalf("open with noms/LOCK held: %v", err)
				}
				defer func() { _ = store.Close() }()
				if err := store.SetConfig(openCtx, "issue_prefix", "xx"); !errors.Is(err, ErrReadOnly) {
					t.Fatalf("SetConfig on %s store = %v; want ErrReadOnly", entry.name, err)
				}
				err = store.RunInTransaction(openCtx, "bd: create rl-2", func(tx storage.Transaction) error {
					return tx.CreateIssue(openCtx, engineTestIssue("rl-2"), "tester")
				})
				if !errors.Is(err, ErrReadOnly) {
					t.Fatalf("RunInTransaction on %s store = %v; want ErrReadOnly", entry.name, err)
				}
			})
		}
	})

	// AC-3, after the locks are released: a writable open finds the one
	// issue and the original config, proving the read-only reads left no
	// trace and the refused writes wrote nothing.
	t.Run("writable open after release", func(t *testing.T) {
		store, err := Open(ctx, beadsDir, database, "main")
		if err != nil {
			t.Fatalf("Open after release: %v", err)
		}
		defer func() { _ = store.Close() }()
		found, err := store.SearchIssues(ctx, "", types.IssueFilter{})
		if err != nil {
			t.Fatalf("SearchIssues after release: %v", err)
		}
		if len(found) != 1 || found[0].ID != "rl-1" {
			t.Fatalf("issues after release = %v, want exactly [rl-1]", issueIDs(found))
		}
		prefix, err := store.GetConfig(ctx, "issue_prefix")
		if err != nil || prefix != "rl" {
			t.Fatalf("issue_prefix after release = %q, %v; want rl, nil", prefix, err)
		}
	})
}
