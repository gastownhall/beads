//go:build cgo

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/types"
)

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

	setupCompactApplyGlobals(t, issue.ID, "A short summary.", true)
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

// TestCompactApplyRestoreRoundTrip drives `bd restore --apply` after
// `bd admin compact --apply --summary` against a real Dolt store.
func TestCompactApplyRestoreRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	s := newTestStore(t, filepath.Join(tmpDir, ".beads", "beads.db"))
	ctx := context.Background()

	savedStore, savedRootCtx, savedRestoreApply := store, rootCtx, restoreApply
	t.Cleanup(func() {
		store, rootCtx, restoreApply = savedStore, savedRootCtx, savedRestoreApply
	})

	seed := func(t *testing.T, id string, edits ...func(*types.Issue)) *types.Issue {
		t.Helper()
		issue := &types.Issue{
			ID:                 id,
			Title:              "Round trip",
			Description:        "Original description. " + strings.Repeat("description detail ", 20),
			Design:             "Original design. " + strings.Repeat("design detail ", 10),
			Notes:              "Original notes. " + strings.Repeat("notes detail ", 10),
			AcceptanceCriteria: "Original acceptance criteria. " + strings.Repeat("ac detail ", 10),
			Status:             types.StatusClosed,
			Priority:           2,
			IssueType:          types.TypeTask,
			CreatedAt:          time.Now().Add(-60 * 24 * time.Hour),
			ClosedAt:           ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
		}
		for _, edit := range edits {
			edit(issue)
		}
		if err := s.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatal(err)
		}
		return issue
	}

	countSnapshots := func(t *testing.T, id string) int {
		t.Helper()
		var n int
		if err := s.UnderlyingDB().QueryRowContext(ctx,
			"SELECT COUNT(*) FROM compaction_snapshots WHERE issue_id = ?", id).Scan(&n); err != nil {
			t.Fatalf("count snapshots: %v", err)
		}
		return n
	}

	apply := func(t *testing.T, id, summary string, force bool) {
		t.Helper()
		setupCompactApplyGlobals(t, id, summary, force)
		if _, err := captureStdoutWithError(t, func() error { return runCompactApply(ctx, s) }); err != nil {
			t.Fatalf("runCompactApply(%q): %v", summary, err)
		}
	}

	restoreAndCheck := func(t *testing.T, s *dolt.DoltStore, original *types.Issue) {
		t.Helper()
		store, rootCtx, restoreApply = s, ctx, true
		// stderr is left uncaptured (it lands in the test log): captureStderr
		// and captureStdoutWithError share stdioMutex and cannot nest.
		if _, err := captureStdoutWithError(t, func() error {
			return restoreCmd.RunE(restoreCmd, []string{original.ID})
		}); err != nil {
			t.Fatalf("bd restore --apply: %v", err)
		}
		got, err := s.GetIssue(ctx, original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Description != original.Description || got.Design != original.Design ||
			got.Notes != original.Notes || got.AcceptanceCriteria != original.AcceptanceCriteria {
			t.Fatalf("restore did not bring back the original fields:\n desc=%q\n design=%q\n notes=%q\n ac=%q",
				got.Description, got.Design, got.Notes, got.AcceptanceCriteria)
		}
		if got.CompactionLevel != 0 {
			t.Fatalf("compaction level after restore = %d, want 0", got.CompactionLevel)
		}
	}

	t.Run("apply then restore", func(t *testing.T) {
		original := seed(t, "test-apply-rt-1")
		apply(t, original.ID, "A short summary.", false)
		restoreAndCheck(t, s, original)
	})

	t.Run("forced re-compaction keeps the original", func(t *testing.T) {
		original := seed(t, "test-apply-rt-2")
		apply(t, original.ID, "First summary.", false)
		apply(t, original.ID, "Second, different summary.", true)

		if n := countSnapshots(t, original.ID); n != 1 {
			t.Fatalf("compaction_snapshots rows for %s = %d, want 1 (the original only)", original.ID, n)
		}
		restoreAndCheck(t, s, original)
	})

	// The archive is the JSON of the title and the four text fields.
	// compaction_snapshots.snapshot_json is a BLOB (65,535 bytes) while the
	// issue text columns are LONGTEXT, so until #8054 widens the column the
	// archive of an issue this large does not fit: compact --apply must then
	// refuse and leave the issue as it was. Once the column holds it, the
	// issue must round-trip like any other. Either way restore can undo every
	// compaction: an archive made best-effort would compact this issue with
	// no snapshot and fail here.
	t.Run("oversized issue is refused unchanged or round-trips", func(t *testing.T) {
		original := seed(t, "test-apply-rt-3", func(issue *types.Issue) {
			issue.Description = strings.Repeat("0123456789abcdef\n", 4200) // 71,400 bytes; 75,600 as JSON
		})
		setupCompactApplyGlobals(t, original.ID, "A short summary.", false)

		var err error
		stderr := captureStderr(t, func() { err = runCompactApply(ctx, s) })
		if err == nil {
			if n := countSnapshots(t, original.ID); n != 1 {
				t.Fatalf("compact --apply compacted %s with %d snapshot rows, want 1", original.ID, n)
			}
			restoreAndCheck(t, s, original)
			t.Logf("%s (%d-byte description) was archived, compacted and restored", original.ID, len(original.Description))
			return
		}

		if code, ok := exitCodeFromError(err); !ok || code != 1 {
			t.Fatalf("exit code = %d, recognized %v; error %v", code, ok, err)
		}
		if !strings.Contains(stderr, "failed to archive pre-compaction snapshot") {
			t.Fatalf("stderr = %.200q, want it to name the archive failure", stderr)
		}
		got, err := s.GetIssue(ctx, original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.CompactionLevel != 0 || got.Description != original.Description || got.Design != original.Design ||
			got.Notes != original.Notes || got.AcceptanceCriteria != original.AcceptanceCriteria {
			t.Fatalf("a refused compact --apply changed %s: level %d, description %d bytes (want 0, %d bytes)",
				original.ID, got.CompactionLevel, len(got.Description), len(original.Description))
		}
		if n := countSnapshots(t, original.ID); n != 0 {
			t.Fatalf("compaction_snapshots rows for %s = %d after a refused archive, want 0", original.ID, n)
		}
		t.Logf("%s (%d-byte description) was refused unchanged: its archive does not fit snapshot_json", original.ID, len(original.Description))
	})
}
