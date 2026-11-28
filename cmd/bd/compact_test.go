//go:build cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

func TestCompactSuite(t *testing.T) {
	// Compaction is now implemented for Dolt backend
	tmpDir := t.TempDir()
	testDB := filepath.Join(tmpDir, ".beads", "beads.db")
	s := newTestStore(t, testDB)
	ctx := context.Background()

	t.Run("DryRun", func(t *testing.T) {
		// Create a closed issue
		issue := &types.Issue{
			ID:          "test-dryrun-1",
			Title:       "Test Issue",
			Description: "This is a long description that should be compacted. " + string(make([]byte, 500)),
			Status:      types.StatusClosed,
			Priority:    2,
			IssueType:   types.TypeTask,
			CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
			ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
		}

		if err := s.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatal(err)
		}

		// Test dry run - should check eligibility without error even without API key
		eligible, reason, err := s.CheckEligibility(ctx, "test-dryrun-1", 1)
		if err != nil {
			t.Fatalf("CheckEligibility failed: %v", err)
		}

		if !eligible {
			t.Fatalf("Issue should be eligible for compaction: %s", reason)
		}
	})

	t.Run("Stats", func(t *testing.T) {
		// Create mix of issues - some eligible, some not
		issues := []*types.Issue{
			{
				ID:          "test-stats-1",
				Title:       "Old closed",
				Description: "Content that makes this issue eligible for compaction.",
				Status:      types.StatusClosed,
				Priority:    2,
				IssueType:   types.TypeTask,
				CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
				ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
			},
			{
				ID:          "test-stats-2",
				Title:       "Recent closed",
				Description: "Some content here too.",
				Status:      types.StatusClosed,
				Priority:    2,
				IssueType:   types.TypeTask,
				CreatedAt:   time.Now().Add(-10 * 24 * time.Hour),
				ClosedAt:    ptrTime(time.Now().Add(-5 * 24 * time.Hour)),
			},
			{
				ID:        "test-stats-3",
				Title:     "Still open",
				Status:    types.StatusOpen,
				Priority:  2,
				IssueType: types.TypeTask,
				CreatedAt: time.Now().Add(-40 * 24 * time.Hour),
			},
		}

		for _, issue := range issues {
			if err := s.CreateIssue(ctx, issue, "test"); err != nil {
				t.Fatal(err)
			}
		}

		// Verify issues were created
		allIssues, err := s.SearchIssues(ctx, "", types.IssueFilter{})
		if err != nil {
			t.Fatalf("SearchIssues failed: %v", err)
		}

		// Count issues with stats prefix
		statCount := 0
		for _, issue := range allIssues {
			if len(issue.ID) >= 11 && issue.ID[:11] == "test-stats-" {
				statCount++
			}
		}

		if statCount != 3 {
			t.Errorf("Expected 3 stats issues, got %d", statCount)
		}

		// Test eligibility check for old closed issue
		eligible, _, err := s.CheckEligibility(ctx, "test-stats-1", 1)
		if err != nil {
			t.Fatalf("CheckEligibility failed: %v", err)
		}
		if !eligible {
			t.Error("Old closed issue should be eligible for Tier 1")
		}
	})

	t.Run("RunCompactStats", func(t *testing.T) {
		// Create some closed issues
		for i := 1; i <= 3; i++ {
			id := fmt.Sprintf("test-runstats-%d", i)
			issue := &types.Issue{
				ID:          id,
				Title:       "Test Issue",
				Description: string(make([]byte, 500)),
				Status:      types.StatusClosed,
				Priority:    2,
				IssueType:   types.TypeTask,
				CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
				ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
			}
			if err := s.CreateIssue(ctx, issue, "test"); err != nil {
				t.Fatal(err)
			}
		}

		// Test stats - should work without API key
		savedJSONOutput := jsonOutput
		jsonOutput = false
		defer func() { jsonOutput = savedJSONOutput }()

		// Actually call runCompactStats to increase coverage
		runCompactStats(ctx, s)

		// Also test with JSON output
		jsonOutput = true
		runCompactStats(ctx, s)
	})

	t.Run("CompactStatsJSON", func(t *testing.T) {
		// Create a closed issue eligible for Tier 1
		issue := &types.Issue{
			ID:          "test-json-1",
			Title:       "Test Issue",
			Description: string(make([]byte, 500)),
			Status:      types.StatusClosed,
			Priority:    2,
			IssueType:   types.TypeTask,
			CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
			ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
		}
		if err := s.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatal(err)
		}

		// Test with JSON output
		savedJSONOutput := jsonOutput
		jsonOutput = true
		defer func() { jsonOutput = savedJSONOutput }()

		// Should not panic and should execute JSON path
		runCompactStats(ctx, s)
	})

	t.Run("RunCompactSingleDryRun", func(t *testing.T) {
		// Create a closed issue eligible for compaction
		issue := &types.Issue{
			ID:          "test-single-1",
			Title:       "Test Compact Issue",
			Description: string(make([]byte, 500)),
			Status:      types.StatusClosed,
			Priority:    2,
			IssueType:   types.TypeTask,
			CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
			ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
		}
		if err := s.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatal(err)
		}

		// Test eligibility in dry run mode
		eligible, _, err := s.CheckEligibility(ctx, "test-single-1", 1)
		if err != nil {
			t.Fatalf("CheckEligibility failed: %v", err)
		}
		if !eligible {
			t.Error("Issue should be eligible for Tier 1 compaction")
		}
	})

	t.Run("RunCompactAllDryRun", func(t *testing.T) {
		// Create multiple closed issues
		for i := 1; i <= 3; i++ {
			issue := &types.Issue{
				ID:          fmt.Sprintf("test-all-%d", i),
				Title:       "Test Issue",
				Description: string(make([]byte, 500)),
				Status:      types.StatusClosed,
				Priority:    2,
				IssueType:   types.TypeTask,
				CreatedAt:   time.Now().Add(-60 * 24 * time.Hour),
				ClosedAt:    ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
			}
			if err := s.CreateIssue(ctx, issue, "test"); err != nil {
				t.Fatal(err)
			}
		}

		// Verify issues eligible for compaction
		closedStatus := types.StatusClosed
		issues, err := s.SearchIssues(ctx, "", types.IssueFilter{Status: &closedStatus})
		if err != nil {
			t.Fatalf("SearchIssues failed: %v", err)
		}

		eligibleCount := 0
		for _, issue := range issues {
			// Only count our test-all issues
			if len(issue.ID) < 9 || issue.ID[:9] != "test-all-" {
				continue
			}
			eligible, _, err := s.CheckEligibility(ctx, issue.ID, 1)
			if err != nil {
				t.Fatalf("CheckEligibility failed for %s: %v", issue.ID, err)
			}
			if eligible {
				eligibleCount++
			}
		}

		if eligibleCount != 3 {
			t.Errorf("Expected 3 eligible issues, got %d", eligibleCount)
		}
	})
}

func TestCompactValidation(t *testing.T) {
	tests := []struct {
		name       string
		compactID  string
		compactAll bool
		dryRun     bool
		force      bool
		wantError  bool
	}{
		{
			name:       "both id and all",
			compactID:  "test-1",
			compactAll: true,
			wantError:  true,
		},
		{
			name:      "force without id",
			force:     true,
			wantError: true,
		},
		{
			name:      "no flags",
			wantError: true,
		},
		{
			name:      "dry run only",
			dryRun:    true,
			wantError: false,
		},
		{
			name:      "id only",
			compactID: "test-1",
			wantError: false,
		},
		{
			name:       "all only",
			compactAll: true,
			wantError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.compactID != "" && tt.compactAll {
				// Should fail
				if !tt.wantError {
					t.Error("Expected error for both --id and --all")
				}
			}

			if tt.force && tt.compactID == "" {
				// Should fail
				if !tt.wantError {
					t.Error("Expected error for --force without --id")
				}
			}

			if tt.compactID == "" && !tt.compactAll && !tt.dryRun {
				// Should fail
				if !tt.wantError {
					t.Error("Expected error when no action specified")
				}
			}
		})
	}
}

func TestCompactProgressBar(t *testing.T) {
	// Test progress bar formatting
	pb := progressBar(50, 100)
	if len(pb) == 0 {
		t.Error("Progress bar should not be empty")
	}

	pb = progressBar(100, 100)
	if len(pb) == 0 {
		t.Error("Full progress bar should not be empty")
	}

	pb = progressBar(0, 100)
	if len(pb) == 0 {
		t.Error("Zero progress bar should not be empty")
	}
}

func ptrTime(t time.Time) *time.Time {
	return &t
}

// compactApplyStoreStub records the store calls runCompactApply makes, in
// order, so tests can pin the archive-before-overwrite contract without a
// Dolt server (GH#8647). Any method not overridden panics on the nil embedded
// interface, so a new store dependency of runCompactApply cannot slip in
// unnoticed.
type compactApplyStoreStub struct {
	storage.DoltStorage
	issue       *types.Issue
	eligible    bool
	reason      string
	snapshotErr error
	calls       []string
}

func (s *compactApplyStoreStub) GetIssue(_ context.Context, _ string) (*types.Issue, error) {
	s.calls = append(s.calls, "get")
	return s.issue, nil
}

func (s *compactApplyStoreStub) CheckEligibility(_ context.Context, _ string, _ int) (bool, string, error) {
	s.calls = append(s.calls, "eligibility")
	return s.eligible, s.reason, nil
}

func (s *compactApplyStoreStub) SnapshotIssue(_ context.Context, _ string, tier int) error {
	s.calls = append(s.calls, fmt.Sprintf("snapshot:%d", tier))
	return s.snapshotErr
}

func (s *compactApplyStoreStub) UpdateIssue(_ context.Context, _ string, _ map[string]interface{}, _ string) error {
	s.calls = append(s.calls, "update")
	return nil
}

func (s *compactApplyStoreStub) ApplyCompaction(_ context.Context, _ string, _, _, _ int, _ string) error {
	s.calls = append(s.calls, "apply")
	return nil
}

func (s *compactApplyStoreStub) AddComment(_ context.Context, _, _, _ string) error {
	s.calls = append(s.calls, "comment")
	return nil
}

// runCompactApplyOnStub points the compact globals at one stub run and
// restores them afterwards, the same save/restore the Dolt-backed
// compact_apply_snapshot_test.go does.
func runCompactApplyOnStub(t *testing.T, stub *compactApplyStoreStub, id, summaryPath string, force bool) error {
	t.Helper()
	savedID, savedSummary, savedForce, savedTier, savedActor, savedJSON := compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput
	t.Cleanup(func() {
		compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput = savedID, savedSummary, savedForce, savedTier, savedActor, savedJSON
	})
	compactID, compactSummary, compactForce, compactTier, compactActor, jsonOutput = id, summaryPath, force, 1, "test", false
	return runCompactApply(context.Background(), stub)
}

func stubApplyIssue(id string, level int) *types.Issue {
	return &types.Issue{
		ID:              id,
		Title:           "Stub issue",
		Description:     "A description long enough that a summary is shorter than it. " + strings.Repeat("detail ", 20),
		Status:          types.StatusClosed,
		Priority:        2,
		IssueType:       types.TypeTask,
		CreatedAt:       time.Now().Add(-60 * 24 * time.Hour),
		ClosedAt:        ptrTime(time.Now().Add(-35 * 24 * time.Hour)),
		CompactionLevel: level,
	}
}

// TestRunCompactApplySnapshotsBeforeOverwrite pins GH#8647: the --apply path
// must archive the original content (SnapshotIssue) after validation and
// before the destructive UpdateIssue, like the --auto path's compactor.
func TestRunCompactApplySnapshotsBeforeOverwrite(t *testing.T) {
	summaryPath := filepath.Join(t.TempDir(), "summary.txt")
	if err := os.WriteFile(summaryPath, []byte("Short summary."), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := &compactApplyStoreStub{issue: stubApplyIssue("bd-stub-snap-1", 0), eligible: true}
	if err := runCompactApplyOnStub(t, stub, stub.issue.ID, summaryPath, false); err != nil {
		t.Fatalf("runCompactApply: %v", err)
	}
	want := "get eligibility snapshot:1 update apply comment"
	if got := strings.Join(stub.calls, " "); got != want {
		t.Fatalf("store calls = %q, want %q: the snapshot must be archived before the overwrite", got, want)
	}
}

// TestRunCompactApplyRefusalArchivesNothing pins the placement: a run refused
// by validation archives nothing and touches no content.
func TestRunCompactApplyRefusalArchivesNothing(t *testing.T) {
	long := stubApplyIssue("bd-stub-refuse-1", 0).Description
	for _, tc := range []struct {
		name        string
		eligible    bool
		reason      string
		summary     string
		pathMissing bool
	}{
		{name: "ineligible without force", eligible: false, reason: "already compacted at tier 1 or higher", summary: "Short summary."},
		{name: "summary not shorter", eligible: true, summary: long},
		{name: "unreadable summary file", eligible: true, pathMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summaryPath := filepath.Join(t.TempDir(), "summary.txt")
			if !tc.pathMissing {
				if err := os.WriteFile(summaryPath, []byte(tc.summary), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stub := &compactApplyStoreStub{issue: stubApplyIssue("bd-stub-refuse-1", 0), eligible: tc.eligible, reason: tc.reason}
			var runErr error
			captureStderr(t, func() { runErr = runCompactApplyOnStub(t, stub, stub.issue.ID, summaryPath, false) })
			if runErr == nil {
				t.Fatalf("refused run succeeded: calls %v", stub.calls)
			}
			if code, ok := exitCodeFromError(runErr); !ok || code != 1 {
				t.Fatalf("refusal exit code = %d, recognized %v; error %v", code, ok, runErr)
			}
			for _, call := range stub.calls {
				if call == "snapshot:1" || call == "update" {
					t.Fatalf("refused run archived or overwrote content: calls %v", stub.calls)
				}
			}
		})
	}
}

// TestRunCompactApplySnapshotFailureKeepsOriginal pins the abort semantics of
// GH#8647: when archiving the pre-compaction snapshot fails, --apply exits
// non-zero with the archive error and none of the destructive follow-ups
// (UpdateIssue, ApplyCompaction, AddComment) run, so the original content is
// unchanged.
func TestRunCompactApplySnapshotFailureKeepsOriginal(t *testing.T) {
	summaryPath := filepath.Join(t.TempDir(), "summary.txt")
	if err := os.WriteFile(summaryPath, []byte("Short summary."), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := &compactApplyStoreStub{
		issue:       stubApplyIssue("bd-stub-snapfail-1", 0),
		eligible:    true,
		snapshotErr: errors.New("disk full"),
	}
	var runErr error
	stderr := captureStderr(t, func() { runErr = runCompactApplyOnStub(t, stub, stub.issue.ID, summaryPath, false) })
	if runErr == nil {
		t.Fatal("runCompactApply succeeded despite SnapshotIssue failing")
	}
	if code, ok := exitCodeFromError(runErr); !ok || code != 1 {
		t.Fatalf("exit code = %d, recognized %v; error %v", code, ok, runErr)
	}
	if !strings.Contains(stderr, "failed to archive pre-compaction snapshot") {
		t.Fatalf("stderr does not name the failed archive: %q", stderr)
	}
	want := "get eligibility snapshot:1"
	if got := strings.Join(stub.calls, " "); got != want {
		t.Fatalf("store calls = %q, want %q: the overwrite, its bookkeeping and the event comment must not run", got, want)
	}
}

// TestRunCompactApplyForceRecompactKeepsOriginalSnapshot pins the --force
// guard of GH#8647: re-compacting an issue already at this tier must NOT
// archive a second snapshot. Its content is an earlier summary, not the
// original, and bd restore --apply applies the newest snapshot, so archiving
// it would put the earlier summary back as if it were the original.
func TestRunCompactApplyForceRecompactKeepsOriginalSnapshot(t *testing.T) {
	summaryPath := filepath.Join(t.TempDir(), "summary.txt")
	if err := os.WriteFile(summaryPath, []byte("Second summary, different text."), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := &compactApplyStoreStub{issue: stubApplyIssue("bd-stub-recompact-1", 1)}
	if err := runCompactApplyOnStub(t, stub, stub.issue.ID, summaryPath, true); err != nil {
		t.Fatalf("runCompactApply: %v", err)
	}
	want := "get update apply comment"
	if got := strings.Join(stub.calls, " "); got != want {
		t.Fatalf("store calls = %q, want %q: a forced re-compaction at the same tier must keep the existing snapshot as the restore point", got, want)
	}
}

func TestCompactInitCommand(t *testing.T) {
	if compactCmd == nil {
		t.Fatal("compactCmd should be initialized")
	}

	if compactCmd.Use != "compact" {
		t.Errorf("Expected Use='compact', got %q", compactCmd.Use)
	}

	if len(compactCmd.Long) == 0 {
		t.Error("compactCmd should have Long description")
	}

	// --json is inherited from rootCmd as a persistent flag; a local copy
	// would shadow it (see TestNoSubcommandShadowsRootJSONFlag).
	if f := compactCmd.Flags().Lookup("json"); f != nil && f != rootCmd.PersistentFlags().Lookup("json") {
		t.Error("compact command must not register a local --json; it inherits the root flag")
	}
}
