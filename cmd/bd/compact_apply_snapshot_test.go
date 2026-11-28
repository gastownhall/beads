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
