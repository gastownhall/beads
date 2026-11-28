//go:build cgo

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// roundTripIssue builds a closed, eligible issue whose four compacted fields
// are distinct and non-empty, so a restore that mixes them up cannot pass.
func roundTripIssue(id string) *types.Issue {
	return &types.Issue{
		ID:                 id,
		Title:              "Demo",
		Description:        "Original description long enough that a summary is shorter. " + strings.Repeat("detail ", 30),
		Design:             "Original design notes. " + strings.Repeat("step ", 30),
		Notes:              "Original working notes. " + strings.Repeat("note ", 30),
		AcceptanceCriteria: "Original acceptance criteria. " + strings.Repeat("ac ", 30),
		Status:             types.StatusClosed,
		Priority:           2,
		IssueType:          types.TypeTask,
		CreatedAt:          time.Now().Add(-60 * 24 * time.Hour),
		ClosedAt:           ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
	}
}

// TestCompactApplyArchivesSnapshot pins bd-69fut6 / GH#8647: the agent-driven
// `bd admin compact --apply --id <id> --summary <file>` path must archive a
// pre-compaction snapshot (as the --auto path does), so `bd restore --apply`
// can undo it.
func TestCompactApplyArchivesSnapshot(t *testing.T) {
	tmpDir := t.TempDir()
	s := newTestStore(t, filepath.Join(tmpDir, ".beads", "beads.db"))
	ctx := context.Background()

	original := "A description long enough that a summary is shorter than it. " + strings.Repeat("detail ", 40)
	issue := &types.Issue{
		ID:          "test-apply-snap-1",
		Title:       "Demo",
		Description: original,
		Status:      types.StatusClosed,
		Priority:    2,
		IssueType:   types.TypeTask,
		CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
		ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
	}
	if err := s.CreateIssue(ctx, issue, "test"); err != nil {
		t.Fatal(err)
	}

	summaryPath := filepath.Join(tmpDir, "summary.txt")
	if err := os.WriteFile(summaryPath, []byte("A short summary."), 0o600); err != nil {
		t.Fatal(err)
	}

	saved := []any{compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput}
	t.Cleanup(func() {
		compactID = saved[0].(string)
		compactSummary = saved[1].(string)
		compactForce = saved[2].(bool)
		compactTier = saved[3].(int)
		compactActor = saved[4].(string)
		jsonOutput = saved[5].(bool)
	})
	compactID = issue.ID
	compactSummary = summaryPath
	compactForce = true
	compactTier = 1
	compactActor = "test"
	jsonOutput = true

	if err := runCompactApply(ctx, s); err != nil {
		t.Fatalf("runCompactApply: %v", err)
	}

	got, err := s.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Description != "A short summary." {
		t.Fatalf("description not compacted: %q", got.Description)
	}

	snap, err := s.GetCompactionSnapshot(ctx, issue.ID)
	if err != nil {
		t.Fatalf("GetCompactionSnapshot: %v", err)
	}
	if snap == nil {
		t.Fatalf("compact --apply archived no snapshot for %s; bd restore --apply cannot undo it", issue.ID)
	}

	restored, err := s.RestoreFromSnapshot(ctx, issue.ID)
	if err != nil || restored == nil {
		t.Fatalf("RestoreFromSnapshot: snap=%v err=%v", restored, err)
	}
	got, err = s.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Description != original {
		t.Fatalf("restore did not bring back original description: %q", got.Description)
	}
}

// TestCompactApplyRestoreRoundTrip covers what the archived snapshot buys the
// user: `bd restore <id> --apply` undoes an --apply compaction (AC-2), and a
// --force re-compaction at the same tier keeps the original snapshot as the
// restore point instead of archiving the earlier summary (AC-4).
func TestCompactApplyRestoreRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	s := newTestStore(t, filepath.Join(tmpDir, ".beads", "beads.db"))
	ctx := context.Background()

	apply := func(t *testing.T, id, summary string, force bool) {
		t.Helper()
		summaryPath := filepath.Join(t.TempDir(), "summary.txt")
		if err := os.WriteFile(summaryPath, []byte(summary), 0o600); err != nil {
			t.Fatal(err)
		}
		saved := []any{compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput}
		t.Cleanup(func() {
			compactID = saved[0].(string)
			compactSummary = saved[1].(string)
			compactForce = saved[2].(bool)
			compactTier = saved[3].(int)
			compactActor = saved[4].(string)
			jsonOutput = saved[5].(bool)
		})
		compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput = id, summaryPath, force, 1, "test", false
		if err := runCompactApply(ctx, s); err != nil {
			t.Fatalf("runCompactApply: %v", err)
		}
	}

	// restoreApplyCmd runs `bd restore <id> --apply` against the same store.
	// rootCtx is set too: restoreCmd.RunE reads the global context, which the
	// CLI's PersistentPreRun initializes and a bare test run leaves nil.
	restoreApplyCmd := func(t *testing.T, id string) error {
		t.Helper()
		savedStore, savedRootCtx, savedApply, savedJSON := store, rootCtx, restoreApply, jsonOutput
		t.Cleanup(func() { store, rootCtx, restoreApply, jsonOutput = savedStore, savedRootCtx, savedApply, savedJSON })
		store, rootCtx, restoreApply, jsonOutput = s, ctx, true, false
		return restoreCmd.RunE(restoreCmd, []string{id})
	}

	assertRestoredOriginals := func(t *testing.T, orig *types.Issue) {
		t.Helper()
		got, err := s.GetIssue(ctx, orig.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Description != orig.Description || got.Design != orig.Design ||
			got.Notes != orig.Notes || got.AcceptanceCriteria != orig.AcceptanceCriteria {
			t.Fatalf("restore did not bring back the originals:\n description=%q\n design=%q\n notes=%q\n acceptance=%q",
				got.Description, got.Design, got.Notes, got.AcceptanceCriteria)
		}
		if got.CompactionLevel != 0 {
			t.Fatalf("compaction level = %d after restore, want 0", got.CompactionLevel)
		}
	}

	t.Run("apply then restore", func(t *testing.T) {
		orig := roundTripIssue("test-apply-restore-1")
		if err := s.CreateIssue(ctx, orig, "test"); err != nil {
			t.Fatal(err)
		}
		apply(t, orig.ID, "A short summary.", false)

		if err := restoreApplyCmd(t, orig.ID); err != nil {
			t.Fatalf("bd restore --apply: %v", err)
		}
		assertRestoredOriginals(t, orig)
	})

	t.Run("forced re-compaction keeps the original", func(t *testing.T) {
		orig := roundTripIssue("test-apply-recompact-1")
		if err := s.CreateIssue(ctx, orig, "test"); err != nil {
			t.Fatal(err)
		}
		apply(t, orig.ID, "First summary, still shorter than the original.", false)
		apply(t, orig.ID, "Second summary, different text.", true)

		// Count rather than "latest": created_at is DATETIME(0) and
		// GetLatestSnapshotInTx has no tiebreaker, so two rows could resolve
		// either way.
		var count int
		if err := s.UnderlyingDB().QueryRowContext(ctx,
			"SELECT COUNT(*) FROM compaction_snapshots WHERE issue_id = ?", orig.ID,
		).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("compaction_snapshots rows = %d, want 1: a forced re-compact must keep the original snapshot, not archive the earlier summary", count)
		}

		if err := restoreApplyCmd(t, orig.ID); err != nil {
			t.Fatalf("bd restore --apply: %v", err)
		}
		assertRestoredOriginals(t, orig)
	})
}
