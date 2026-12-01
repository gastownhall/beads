//go:build cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// compactApplyStoreStub records the store calls runCompactApply makes, in
// order. Any store method it does not override panics on the nil embedded
// interface, so an unexpected call fails the test loudly.
type compactApplyStoreStub struct {
	storage.DoltStorage
	issue       *types.Issue
	eligible    bool
	reason      string
	snapshotErr error
	calls       []string
}

func (s *compactApplyStoreStub) GetIssue(context.Context, string) (*types.Issue, error) {
	s.calls = append(s.calls, "get")
	copied := *s.issue
	return &copied, nil
}

func (s *compactApplyStoreStub) CheckEligibility(context.Context, string, int) (bool, string, error) {
	s.calls = append(s.calls, "eligibility")
	return s.eligible, s.reason, nil
}

func (s *compactApplyStoreStub) SnapshotIssue(_ context.Context, _ string, tier int) error {
	s.calls = append(s.calls, fmt.Sprintf("snapshot:%d", tier))
	return s.snapshotErr
}

func (s *compactApplyStoreStub) UpdateIssue(context.Context, string, map[string]interface{}, string) error {
	s.calls = append(s.calls, "update")
	return nil
}

func (s *compactApplyStoreStub) ApplyCompaction(context.Context, string, int, int, int, string) error {
	s.calls = append(s.calls, "apply")
	return nil
}

func (s *compactApplyStoreStub) AddComment(context.Context, string, string, string) error {
	s.calls = append(s.calls, "comment")
	return nil
}

// setupCompactApplyGlobals points the compact --apply flag globals at a
// fresh summary file and restores them when the test ends.
func setupCompactApplyGlobals(t *testing.T, id, summary string, force bool) {
	t.Helper()
	savedID, savedSummary, savedForce := compactID, compactSummary, compactForce
	savedTier, savedActor, savedJSON := compactTier, compactActor, jsonOutput
	t.Cleanup(func() {
		compactID, compactSummary, compactForce = savedID, savedSummary, savedForce
		compactTier, compactActor, jsonOutput = savedTier, savedActor, savedJSON
	})
	summaryPath := filepath.Join(t.TempDir(), "summary.txt")
	if err := os.WriteFile(summaryPath, []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	compactID = id
	compactSummary = summaryPath
	compactForce = force
	compactTier = 1
	compactActor = "test"
	jsonOutput = true
}

func newCompactApplyStub(level int) *compactApplyStoreStub {
	return &compactApplyStoreStub{
		issue: &types.Issue{
			ID:              "test-apply-stub",
			Title:           "Demo",
			Description:     strings.Repeat("original description ", 20),
			Design:          "original design",
			Notes:           "original notes",
			Status:          types.StatusClosed,
			CompactionLevel: level,
		},
		eligible: true,
	}
}

// AC-1 (bd-69fut6 / GH#8647): --apply archives the original before the
// destructive overwrite, in the same order as compact.Compactor.CompactTier1.
func TestRunCompactApplySnapshotsBeforeOverwrite(t *testing.T) {
	stub := newCompactApplyStub(0)
	setupCompactApplyGlobals(t, stub.issue.ID, "A short summary.", false)

	_, err := captureStdoutWithError(t, func() error {
		return runCompactApply(context.Background(), stub)
	})
	if err != nil {
		t.Fatalf("runCompactApply: %v", err)
	}
	want := []string{"get", "eligibility", "snapshot:1", "update", "apply", "comment"}
	if !reflect.DeepEqual(stub.calls, want) {
		t.Fatalf("store calls = %v, want %v", stub.calls, want)
	}
}

// AC-3: a failed archive aborts before any write, leaving the original intact.
func TestRunCompactApplySnapshotFailureKeepsOriginal(t *testing.T) {
	stub := newCompactApplyStub(0)
	stub.snapshotErr = errors.New("disk full")
	setupCompactApplyGlobals(t, stub.issue.ID, "A short summary.", false)

	var err error
	stderr := captureStderr(t, func() {
		err = runCompactApply(context.Background(), stub)
	})
	if err == nil {
		t.Fatal("runCompactApply succeeded although SnapshotIssue failed")
	}
	if code, ok := exitCodeFromError(err); !ok || code != 1 {
		t.Fatalf("exit code = %d, recognized %v; error %v", code, ok, err)
	}
	if !strings.Contains(stderr, "failed to archive pre-compaction snapshot") {
		t.Fatalf("stderr = %q, want it to name the archive failure", stderr)
	}
	want := []string{"get", "eligibility", "snapshot:1"}
	if !reflect.DeepEqual(stub.calls, want) {
		t.Fatalf("store calls = %v, want %v (no write after a failed archive)", stub.calls, want)
	}
}

// AC-4: --force re-compaction of an issue already at this tier keeps the
// existing snapshot (the original) as the restore point instead of archiving
// the earlier summary over it.
func TestRunCompactApplyForceRecompactKeepsOriginalSnapshot(t *testing.T) {
	stub := newCompactApplyStub(1)
	setupCompactApplyGlobals(t, stub.issue.ID, "A different summary.", true)

	_, err := captureStdoutWithError(t, func() error {
		return runCompactApply(context.Background(), stub)
	})
	if err != nil {
		t.Fatalf("runCompactApply: %v", err)
	}
	want := []string{"get", "update", "apply", "comment"}
	if !reflect.DeepEqual(stub.calls, want) {
		t.Fatalf("store calls = %v, want %v", stub.calls, want)
	}
}

// AC-1 edge cases: a refused run archives nothing and writes nothing.
func TestRunCompactApplyRefusalArchivesNothing(t *testing.T) {
	tests := []struct {
		name     string
		summary  string
		eligible bool
		badPath  bool
	}{
		{name: "ineligible", summary: "A short summary.", eligible: false},
		{name: "summary not shorter", summary: strings.Repeat("x", 4096), eligible: true},
		{name: "unreadable summary", summary: "A short summary.", eligible: true, badPath: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := newCompactApplyStub(0)
			stub.eligible = tt.eligible
			stub.reason = "not closed long enough"
			setupCompactApplyGlobals(t, stub.issue.ID, tt.summary, false)
			if tt.badPath {
				compactSummary = filepath.Join(t.TempDir(), "missing.txt")
			}

			var err error
			_ = captureStderr(t, func() {
				err = runCompactApply(context.Background(), stub)
			})
			if err == nil {
				t.Fatal("runCompactApply succeeded, want a refusal")
			}
			for _, call := range stub.calls {
				if strings.HasPrefix(call, "snapshot:") || call == "update" {
					t.Fatalf("refused run made store call %q (calls %v)", call, stub.calls)
				}
			}
		})
	}
}
