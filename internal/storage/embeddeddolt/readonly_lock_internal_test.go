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

// readOnlyHeldLockBudget is how long a strict read-only open plus one read
// may take while another holder has every noms/LOCK. Dolt's read-only
// fallback waits lockFileTimeout (100 ms) per database; the budget leaves
// room for a loaded CI host while staying far below the 10 s context a
// waiting open would run out.
const readOnlyHeldLockBudget = 5 * time.Second

// TestEmbeddedOpenReadOnlyDoesNotWaitForHeldLock pins that the strict
// read-only stores (OpenReadOnly, OpenForPreviewCommand) read while another
// open file description holds every .dolt/noms/LOCK, through Dolt's
// read-only fallback, instead of queueing behind the lock as a writer does
// (gastownhall/beads#8814, #8813). It is unix-only: on Windows the strict
// read-only opens still wait for the lock (lockFreeReadOnlyOpen), and whether
// testutil.HoldDoltDatabaseLock's Windows LockFileEx conflicts with Dolt's
// own lock there is unverified.
func TestEmbeddedOpenReadOnlyDoesNotWaitForHeldLock(t *testing.T) {
	ctx := context.Background()
	const database = "rolock"
	beadsDir := filepath.Join(t.TempDir(), ".beads")

	w, err := Open(ctx, beadsDir, database, "main")
	if err != nil {
		t.Fatalf("writable Open: %v", err)
	}
	if err := w.SetConfig(ctx, "issue_prefix", "rl"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if err := w.RunInTransaction(ctx, "bd: create rl-1", func(tx storage.Transaction) error {
		return tx.CreateIssue(ctx, engineTestIssue("rl-1"), "tester")
	}); err != nil {
		t.Fatalf("create rl-1: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireEngineReleased(t, w)

	t.Run("locks held", func(t *testing.T) {
		holdEveryDoltDatabaseLock(t, filepath.Join(beadsDir, "embeddeddolt"))

		// AC-3: the control. A writer must have the lock, so its open fails
		// with Dolt's lock error, which proves the lock really is held.
		t.Run("writable OpenSQL fails on the lock", func(t *testing.T) {
			wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			db, cleanup, err := OpenSQL(wctx, w.dataDir, database, "main")
			if err == nil {
				_ = db
				_ = cleanup()
				t.Fatal("writable OpenSQL succeeded while every noms/LOCK was held; the test's lock is not Dolt's")
			}
			if !strings.Contains(err.Error(), "locked by another dolt process") {
				t.Fatalf("writable OpenSQL = %v; want Dolt's database-locked error, not only the deadline", err)
			}
		})

		for name, open := range map[string]func(context.Context, string, string, string) (*EmbeddedDoltStore, error){
			"OpenReadOnly":          OpenReadOnly,
			"OpenForPreviewCommand": OpenForPreviewCommand,
		} {
			t.Run(name, func(t *testing.T) {
				octx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				// AC-1: open plus first read does not wait for the lock.
				start := time.Now()
				ro, err := open(octx, beadsDir, database, "main")
				if err != nil {
					t.Fatalf("%s with every noms/LOCK held = %v after %s; want Dolt's lock-free read-only open", name, err, time.Since(start))
				}
				t.Cleanup(func() { _ = ro.Close() })
				counter := &engineCounter{}
				ro.engine.open = counter.wrap(ro.engine.open)
				ro.engine.idle = 5 * time.Millisecond
				requireReadsIssue(t, octx, ro, "rl-1", start, "first read")

				// AC-2: once idle expiry has disposed the engine, the reopen
				// takes the same lock-free path.
				waitForEngineDisposals(t, counter, 1)
				start = time.Now()
				requireReadsIssue(t, octx, ro, "rl-1", start, "read after idle reopen")
				if o := counter.opens.Load(); o != 2 {
					t.Fatalf("engine opens = %d, want 2 (the second read reopened the engine)", o)
				}

				// AC-3: writes through the read-only store are still refused.
				if err := ro.SetConfig(octx, "issue_prefix", "zz"); !errors.Is(err, ErrReadOnly) {
					t.Fatalf("SetConfig through %s = %v, want ErrReadOnly", name, err)
				}
				if err := ro.RunInTransaction(octx, "bd: create rl-2", func(tx storage.Transaction) error {
					return tx.CreateIssue(octx, engineTestIssue("rl-2"), "tester")
				}); !errors.Is(err, ErrReadOnly) {
					t.Fatalf("RunInTransaction through %s = %v, want ErrReadOnly", name, err)
				}
				if err := ro.Close(); err != nil {
					t.Fatalf("Close %s: %v", name, err)
				}
			})
		}
	})

	// AC-3: with the locks released, a writer finds nothing changed.
	t.Run("unchanged after release", func(t *testing.T) {
		after, err := Open(ctx, beadsDir, database, "main")
		if err != nil {
			t.Fatalf("writable Open after release: %v", err)
		}
		t.Cleanup(func() { _ = after.Close() })
		issues, err := after.SearchIssues(ctx, "", types.IssueFilter{})
		if err != nil {
			t.Fatalf("SearchIssues: %v", err)
		}
		if len(issues) != 1 || issues[0].ID != "rl-1" {
			ids := make([]string, 0, len(issues))
			for _, issue := range issues {
				ids = append(ids, issue.ID)
			}
			t.Fatalf("issues after release = %v, want [rl-1]", ids)
		}
		if got, err := after.GetConfig(ctx, "issue_prefix"); err != nil || got != "rl" {
			t.Fatalf("issue_prefix after release = %q, %v; want %q", got, err, "rl")
		}
	})
}

// holdEveryDoltDatabaseLock takes, through its own open file description,
// the noms/LOCK of every Dolt database under dataDir until t ends, as another
// process with those databases open would.
func holdEveryDoltDatabaseLock(t *testing.T, dataDir string) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".dolt" {
			if st, statErr := os.Stat(filepath.Join(p, "noms")); statErr == nil && st.IsDir() {
				dirs = append(dirs, filepath.Dir(p))
			}
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dataDir, err)
	}
	if len(dirs) == 0 {
		t.Fatalf("no Dolt database under %s", dataDir)
	}
	for _, dir := range dirs {
		testutil.HoldDoltDatabaseLock(t, dir)
	}
}

func requireReadsIssue(t *testing.T, ctx context.Context, store *EmbeddedDoltStore, id string, start time.Time, what string) {
	t.Helper()
	issue, err := store.GetIssue(ctx, id)
	if err != nil {
		t.Fatalf("%s: GetIssue(%s) = %v after %s", what, id, err, time.Since(start))
	}
	if issue == nil || issue.ID != id {
		t.Fatalf("%s: GetIssue(%s) = %+v, want the issue", what, id, issue)
	}
	if took := time.Since(start); took >= readOnlyHeldLockBudget {
		t.Fatalf("%s took %s with the lock held, want under %s", what, took, readOnlyHeldLockBudget)
	}
}

func waitForEngineDisposals(t *testing.T, counter *engineCounter, n int64) {
	t.Helper()
	deadline := time.Now().Add(readOnlyHeldLockBudget)
	for counter.closes.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("engine disposals = %d after %s, want %d (idle expiry did not dispose the engine)", counter.closes.Load(), readOnlyHeldLockBudget, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
