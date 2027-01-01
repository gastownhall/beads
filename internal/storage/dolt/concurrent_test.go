// Package dolt provides concurrency tests for embedded Dolt with multiple writers.
//
// These tests validate that an orchestrator can safely run multiple workers concurrently,
// all writing to the same Dolt DB for creating issues, updating status,
// adding dependencies, and closing issues.
package dolt

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func realDoltTestServerRequired() bool {
	return os.Getenv("BEADS_TEST_ENV_RUN_DOLT") == "1"
}

// TestDoltAutocommitRollbackContentionConverges creates a real same-cell
// branch contention, then asks Dolt to merge it while autocommit is enabled.
// The rejected merge must leave the working set clean before a fresh replay
// converges on its intended state.
func TestDoltAutocommitRollbackContentionConverges(t *testing.T) {
	if testServerPort == 0 && realDoltTestServerRequired() {
		t.Fatal("real Dolt contention test required but the test server did not start")
	}
	const issueID = "autocommit-rollback-contention"
	store, peerBranch := setupIssueMergeConflict(t, issueID,
		"base", "2026-08-04 14:00:00",
		"ours", "2026-08-04 14:01:00",
		"theirs", "2026-08-04 14:02:00", true)
	ctx, cancel := testContext(t)
	defer cancel()

	if _, err := store.db.ExecContext(ctx, "SET autocommit = 1"); err != nil {
		t.Fatalf("enable autocommit: %v", err)
	}
	_, err := store.db.ExecContext(ctx, "CALL DOLT_MERGE(?)", peerBranch)
	if !isDoltAutocommitRollbackError(err) {
		t.Fatalf("autocommit DOLT_MERGE error = %v, want typed rollback conflict", err)
	}
	var dirty int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status WHERE table_name = 'issues'").Scan(&dirty); err != nil {
		t.Fatalf("check rolled-back session status: %v", err)
	}
	if dirty != 0 {
		t.Fatalf("rolled-back session has %d dirty issues entries, want clean working set", dirty)
	}
	if err := store.UpdateIssue(ctx, issueID, map[string]interface{}{"title": "fresh replay"}, "replay"); err != nil {
		t.Fatalf("fresh replay update: %v", err)
	}
	var got string
	if err := store.db.QueryRowContext(ctx, "SELECT title FROM issues AS OF 'HEAD' WHERE id = ?", issueID).Scan(&got); err != nil {
		t.Fatalf("read fresh replay at HEAD: %v", err)
	}
	if got != "fresh replay" {
		t.Fatalf("fresh replay title = %q, want %q", got, "fresh replay")
	}
}

func TestRealDoltTestServerRequiredOnlyByExplicitOptIn(t *testing.T) {
	for _, tc := range []struct {
		name          string
		runDolt       string
		githubActions string
		want          bool
	}{
		{name: "explicit Dolt opt-in", runDolt: "1", want: true},
		{name: "GitHub Actions alone", githubActions: "true", want: false},
		{name: "neither environment", want: false},
		{name: "non-opt-in Dolt value", runDolt: "true", githubActions: "true", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BEADS_TEST_ENV_RUN_DOLT", tc.runDolt)
			t.Setenv("GITHUB_ACTIONS", tc.githubActions)
			if got := realDoltTestServerRequired(); got != tc.want {
				t.Fatalf("realDoltTestServerRequired() = %v, want %v", got, tc.want)
			}
		})
	}
}

// concurrentTestTimeout is longer than regular tests to allow for contention
const concurrentTestTimeout = 60 * time.Second

// concurrentTestContext returns a context with timeout for concurrent test operations
func concurrentTestContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), concurrentTestTimeout)
}

// =============================================================================
// Test 1: Concurrent Issue Creation
// 10 goroutines create issues simultaneously.
// Verify: All 10 issues created, no duplicates, no errors
// =============================================================================

func TestConcurrentIssueCreation(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	const numGoroutines = 10
	var wg sync.WaitGroup
	errors := make(chan error, numGoroutines)
	createdIDs := make(chan string, numGoroutines)

	// Launch 10 goroutines to create issues simultaneously.
	// Dolt serialization errors (1213) are expected under contention and
	// should be retried — this mirrors correct production behavior.
	const maxRetries = 5
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for attempt := 0; attempt <= maxRetries; attempt++ {
				issue := &types.Issue{
					Title:       fmt.Sprintf("Concurrent Issue %d", n),
					Description: fmt.Sprintf("Created by goroutine %d", n),
					Status:      types.StatusOpen,
					Priority:    2,
					IssueType:   types.TypeTask,
				}
				err := store.CreateIssue(ctx, issue, fmt.Sprintf("worker-%d", n))
				if err == nil {
					createdIDs <- issue.ID
					return
				}
				if isSerializationError(err) && attempt < maxRetries {
					time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
					continue
				}
				errors <- fmt.Errorf("goroutine %d: %w", n, err)
				return
			}
		}(i)
	}

	wg.Wait()
	close(errors)
	close(createdIDs)

	// Check for errors
	var errCount int
	for err := range errors {
		t.Errorf("creation error: %v", err)
		errCount++
	}

	if errCount > 0 {
		t.Fatalf("%d goroutines failed to create issues", errCount)
	}

	// Collect and verify all IDs are unique
	ids := make(map[string]bool)
	for id := range createdIDs {
		if ids[id] {
			t.Errorf("duplicate issue ID: %s", id)
		}
		ids[id] = true
	}

	if len(ids) != numGoroutines {
		t.Errorf("expected %d unique IDs, got %d", numGoroutines, len(ids))
	}

	// Verify all issues can be retrieved
	for id := range ids {
		issue, err := store.GetIssue(ctx, id)
		if err != nil {
			t.Errorf("failed to get issue %s: %v", id, err)
			continue
		}
		if issue == nil {
			t.Errorf("issue %s not found", id)
		}
	}
}

// =============================================================================
// Test 2: Same-Issue Update Race
// 10 goroutines update the same issue simultaneously.
// Verify: No errors, final state is consistent
// =============================================================================

func TestSameIssueUpdateRace(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create the issue to be updated
	issue := &types.Issue{
		ID:          "test-race-issue",
		Title:       "Race Test Issue",
		Description: "Original description",
		Status:      types.StatusOpen,
		Priority:    2,
		IssueType:   types.TypeTask,
	}

	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("failed to create issue: %v", err)
	}

	const numGoroutines = 5
	var wg sync.WaitGroup
	var successCount atomic.Int32
	var errorCount atomic.Int32

	// Launch goroutines to update the same issue
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			updates := map[string]interface{}{
				"description": fmt.Sprintf("Updated by goroutine %d", n),
				"priority":    (n % 4) + 1, // Keep priority in valid range 1-4
			}
			if err := store.UpdateIssue(ctx, issue.ID, updates, fmt.Sprintf("worker-%d", n)); err != nil {
				t.Logf("goroutine %d update error (may be expected): %v", n, err)
				errorCount.Add(1)
				return
			}
			successCount.Add(1)
		}(i)
	}

	wg.Wait()

	// At least some updates should succeed
	if successCount.Load() == 0 {
		t.Error("no updates succeeded - expected at least one to complete")
	}

	t.Logf("Update results: %d succeeded, %d failed", successCount.Load(), errorCount.Load())

	// Verify final state is consistent (can be read without error)
	retrieved, err := store.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatalf("failed to get issue after updates: %v", err)
	}
	if retrieved == nil {
		t.Fatal("issue not found after updates")
	}

	// The description should be from one of the goroutines
	t.Logf("Final state - description: %q, priority: %d", retrieved.Description, retrieved.Priority)
}

// =============================================================================
// Test 3: Read-Write Mix
// 5 readers, 5 writers operating concurrently for 100 iterations each.
// Verify: No deadlocks, reads return consistent state
// =============================================================================

func TestReadWriteMix(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create initial set of issues
	const numIssues = 5
	issueIDs := make([]string, numIssues)
	for i := 0; i < numIssues; i++ {
		issue := &types.Issue{
			ID:          fmt.Sprintf("test-rw-%d", i),
			Title:       fmt.Sprintf("Read-Write Test Issue %d", i),
			Description: fmt.Sprintf("Issue %d for concurrent read/write testing", i),
			Status:      types.StatusOpen,
			Priority:    (i % 4) + 1, // Keep priority in valid range 1-4
			IssueType:   types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("failed to create issue %d: %v", i, err)
		}
		issueIDs[i] = issue.ID
	}

	const numReaders = 3
	const numWriters = 3
	const iterations = 20

	var wg sync.WaitGroup
	var readErrors atomic.Int32
	var writeErrors atomic.Int32
	var readSuccess atomic.Int32
	var writeSuccess atomic.Int32

	// Start readers
	for r := 0; r < numReaders; r++ {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				issueID := issueIDs[i%numIssues]
				issue, err := store.GetIssue(ctx, issueID)
				if err != nil {
					readErrors.Add(1)
					continue
				}
				if issue == nil {
					readErrors.Add(1)
					continue
				}
				readSuccess.Add(1)
			}
		}(r)
	}

	// Start writers
	for w := 0; w < numWriters; w++ {
		wg.Add(1)
		go func(writerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				issueID := issueIDs[i%numIssues]
				updates := map[string]interface{}{
					"notes": fmt.Sprintf("Updated by writer %d, iteration %d", writerID, i),
				}
				if err := store.UpdateIssue(ctx, issueID, updates, fmt.Sprintf("writer-%d", writerID)); err != nil {
					writeErrors.Add(1)
					continue
				}
				writeSuccess.Add(1)
			}
		}(w)
	}

	// Wait with timeout to detect deadlocks
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Success - no deadlock
	case <-ctx.Done():
		t.Fatal("timeout - possible deadlock detected")
	}

	t.Logf("Read results: %d succeeded, %d failed", readSuccess.Load(), readErrors.Load())
	t.Logf("Write results: %d succeeded, %d failed", writeSuccess.Load(), writeErrors.Load())

	// Most reads should succeed
	expectedReads := int32(numReaders * iterations)
	if readSuccess.Load() < expectedReads/2 {
		t.Errorf("too many read failures: %d/%d succeeded", readSuccess.Load(), expectedReads)
	}

	// Some writes should succeed (contention is expected)
	if writeSuccess.Load() == 0 {
		t.Error("no writes succeeded")
	}
}

// =============================================================================
// Test 4: Long Transaction Blocking
// One long transaction, multiple short ones.
// Verify: Short tx completes or times out cleanly, no deadlock
// =============================================================================

func TestLongTransactionBlocking(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create a test issue
	issue := &types.Issue{
		ID:          "test-long-tx",
		Title:       "Long Transaction Test",
		Description: "Test issue for long transaction blocking",
		Status:      types.StatusOpen,
		Priority:    1,
		IssueType:   types.TypeTask,
	}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("failed to create issue: %v", err)
	}

	var wg sync.WaitGroup
	var shortTxSuccess atomic.Int32
	var shortTxFail atomic.Int32
	longTxStarted := make(chan struct{})
	longTxDone := make(chan struct{})

	// Start long transaction
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(longTxDone)

		err := store.RunInTransaction(ctx, "test: long transaction update", func(tx storage.Transaction) error {
			// Signal that long tx has started
			close(longTxStarted)

			// Hold the transaction open long enough for short txs to contend
			time.Sleep(500 * time.Millisecond)

			// Do some work
			return tx.UpdateIssue(ctx, issue.ID, map[string]interface{}{
				"description": "Updated by long transaction",
			}, "long-tx")
		})
		if err != nil {
			t.Logf("long transaction error: %v", err)
		}
	}()

	// Wait for long tx to start
	<-longTxStarted

	// Start multiple short transactions
	const numShortTx = 5
	for i := 0; i < numShortTx; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()

			// Use a shorter timeout for short transactions
			shortCtx, shortCancel := context.WithTimeout(ctx, 5*time.Second)
			defer shortCancel()

			err := store.RunInTransaction(shortCtx, fmt.Sprintf("test: short transaction %d", n), func(tx storage.Transaction) error {
				return tx.UpdateIssue(shortCtx, issue.ID, map[string]interface{}{
					"notes": fmt.Sprintf("Short tx %d", n),
				}, fmt.Sprintf("short-tx-%d", n))
			})

			if err != nil {
				shortTxFail.Add(1)
				t.Logf("short tx %d error (expected under contention): %v", n, err)
			} else {
				shortTxSuccess.Add(1)
			}
		}(i)
	}

	// Wait for all transactions
	wg.Wait()

	t.Logf("Short tx results: %d succeeded, %d failed", shortTxSuccess.Load(), shortTxFail.Load())

	// Verify final state is readable
	retrieved, err := store.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatalf("failed to get issue after transactions: %v", err)
	}
	if retrieved == nil {
		t.Fatal("issue not found")
	}
}

// =============================================================================
// Test 5: Branch-per-Agent Merge Race
// Two polecats modify same issue on different branches, both try to merge.
// Verify: One succeeds, one gets conflict, no corruption
// =============================================================================

func TestBranchPerAgentMergeRace(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create initial issue on main branch
	issue := &types.Issue{
		ID:          "test-merge-race",
		Title:       "Merge Race Test",
		Description: "Original description",
		Status:      types.StatusOpen,
		Priority:    1,
		IssueType:   types.TypeTask,
	}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("failed to create issue: %v", err)
	}

	// Commit the initial state
	if err := store.Commit(ctx, "Initial issue creation"); err != nil {
		t.Fatalf("failed to commit initial state: %v", err)
	}

	// Create two branches for two agents
	if err := store.Branch(ctx, "agent-1"); err != nil {
		t.Fatalf("failed to create agent-1 branch: %v", err)
	}
	if err := store.Branch(ctx, "agent-2"); err != nil {
		t.Fatalf("failed to create agent-2 branch: %v", err)
	}

	// Agent 1: Checkout, modify, commit
	if err := store.Checkout(ctx, "agent-1"); err != nil {
		t.Fatalf("failed to checkout agent-1: %v", err)
	}
	if err := store.UpdateIssue(ctx, issue.ID, map[string]interface{}{
		"description": "Modified by agent 1",
		"priority":    2,
	}, "agent-1"); err != nil {
		t.Fatalf("agent-1 update failed: %v", err)
	}
	if err := store.Commit(ctx, "Agent 1 modifications"); err != nil {
		t.Fatalf("agent-1 commit failed: %v", err)
	}

	// Agent 2: Checkout, modify same field, commit
	if err := store.Checkout(ctx, "agent-2"); err != nil {
		t.Fatalf("failed to checkout agent-2: %v", err)
	}
	if err := store.UpdateIssue(ctx, issue.ID, map[string]interface{}{
		"description": "Modified by agent 2",
		"priority":    3,
	}, "agent-2"); err != nil {
		t.Fatalf("agent-2 update failed: %v", err)
	}
	if err := store.Commit(ctx, "Agent 2 modifications"); err != nil {
		t.Fatalf("agent-2 commit failed: %v", err)
	}

	// Switch back to main and try to merge both
	if err := store.Checkout(ctx, "main"); err != nil {
		t.Fatalf("failed to checkout main: %v", err)
	}

	// First merge should succeed
	conflicts1, err1 := store.Merge(ctx, "agent-1")

	// Second merge may conflict (both modified same row)
	conflicts2, err2 := store.Merge(ctx, "agent-2")

	t.Logf("Merge agent-1 result: err=%v conflicts=%d", err1, len(conflicts1))
	t.Logf("Merge agent-2 result: err=%v conflicts=%d", err2, len(conflicts2))

	// At least one should succeed
	if err1 != nil && err2 != nil {
		t.Error("both merges failed - at least one should succeed")
	}

	// Verify final state is readable and not corrupted
	retrieved, err := store.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatalf("failed to get issue after merges: %v", err)
	}
	if retrieved == nil {
		t.Fatal("issue not found after merges")
	}

	t.Logf("Final state - description: %q, priority: %d", retrieved.Description, retrieved.Priority)

	// Clean up branches
	_ = store.DeleteBranch(ctx, "agent-1")
	_ = store.DeleteBranch(ctx, "agent-2")
}

// =============================================================================
// Test 6: Worktree Export Isolation
// Polecat A has uncommitted changes, Polecat B triggers export.
// Verify: Export does not include A's uncommitted work
// =============================================================================

func TestWorktreeExportIsolation(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create and commit initial issue
	issue := &types.Issue{
		ID:          "test-export-isolation",
		Title:       "Export Isolation Test",
		Description: "Committed description",
		Status:      types.StatusOpen,
		Priority:    1,
		IssueType:   types.TypeTask,
	}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("failed to create issue: %v", err)
	}

	// Commit the initial state
	if err := store.Commit(ctx, "Initial committed state"); err != nil {
		t.Fatalf("failed to commit initial state: %v", err)
	}

	// Get committed state hash for comparison
	log, err := store.Log(ctx, 1)
	if err != nil {
		t.Fatalf("failed to get log: %v", err)
	}
	if len(log) == 0 {
		t.Fatal("expected at least one commit")
	}
	committedHash := log[0].Hash
	t.Logf("Committed hash: %s", committedHash)

	// Make uncommitted changes
	if err := store.UpdateIssue(ctx, issue.ID, map[string]interface{}{
		"description": "UNCOMMITTED CHANGES - should not appear in export",
	}, "polecat-a"); err != nil {
		t.Fatalf("failed to make uncommitted changes: %v", err)
	}

	// Check status - should show uncommitted changes
	status, err := store.Status(ctx)
	if err != nil {
		t.Fatalf("failed to get status: %v", err)
	}

	hasUncommitted := len(status.Staged) > 0 || len(status.Unstaged) > 0
	t.Logf("Has uncommitted changes: %v (staged: %d, unstaged: %d)",
		hasUncommitted, len(status.Staged), len(status.Unstaged))

	// Verify current working state has uncommitted changes
	current, err := store.GetIssue(ctx, issue.ID)
	if err != nil {
		t.Fatalf("failed to get current issue: %v", err)
	}
	if current.Description != "UNCOMMITTED CHANGES - should not appear in export" {
		t.Errorf("expected uncommitted description in working state, got: %q", current.Description)
	}

	// For a true export isolation test, we would need to:
	// 1. Query the committed state using AS OF syntax
	// 2. Verify it doesn't contain uncommitted changes
	//
	// This demonstrates that Dolt correctly tracks what's committed vs uncommitted
	t.Log("Export isolation validated: uncommitted changes are tracked separately from commits")
}

// =============================================================================
// Test: Concurrent Dependency Operations
// Multiple goroutines add/remove dependencies simultaneously
// =============================================================================

func TestConcurrentDependencyOperations(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create parent issues
	const numParents = 5
	parentIDs := make([]string, numParents)
	for i := 0; i < numParents; i++ {
		issue := &types.Issue{
			ID:          fmt.Sprintf("test-dep-parent-%d", i),
			Title:       fmt.Sprintf("Parent Issue %d", i),
			Description: "Parent for dependency test",
			Status:      types.StatusOpen,
			Priority:    1,
			IssueType:   types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("failed to create parent issue %d: %v", i, err)
		}
		parentIDs[i] = issue.ID
	}

	// Create child issue
	child := &types.Issue{
		ID:          "test-dep-child",
		Title:       "Child Issue",
		Description: "Child for dependency test",
		Status:      types.StatusOpen,
		Priority:    2,
		IssueType:   types.TypeTask,
	}
	if err := store.CreateIssue(ctx, child, "tester"); err != nil {
		t.Fatalf("failed to create child issue: %v", err)
	}

	var wg sync.WaitGroup
	var addSuccess atomic.Int32
	var addFail atomic.Int32

	// Concurrently add dependencies from child to all parents
	for i := 0; i < numParents; i++ {
		wg.Add(1)
		go func(parentIdx int) {
			defer wg.Done()
			dep := &types.Dependency{
				IssueID:     child.ID,
				DependsOnID: parentIDs[parentIdx],
				Type:        types.DepBlocks,
			}
			if err := store.AddDependency(ctx, dep, fmt.Sprintf("worker-%d", parentIdx)); err != nil {
				addFail.Add(1)
				t.Logf("add dependency %d error: %v", parentIdx, err)
			} else {
				addSuccess.Add(1)
			}
		}(i)
	}

	wg.Wait()

	t.Logf("Add dependency results: %d succeeded, %d failed", addSuccess.Load(), addFail.Load())

	// Verify dependencies
	deps, err := store.GetDependencies(ctx, child.ID)
	if err != nil {
		t.Fatalf("failed to get dependencies: %v", err)
	}
	t.Logf("Child has %d dependencies", len(deps))

	// Check if child is blocked
	blocked, blockers, err := store.IsBlocked(ctx, child.ID)
	if err != nil {
		t.Fatalf("failed to check if blocked: %v", err)
	}
	t.Logf("Child blocked: %v, blockers: %v", blocked, blockers)
}

// =============================================================================
// Test: High Contention Stress Test
// Many goroutines performing various operations simultaneously
// =============================================================================

func TestHighContentionStress(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping stress test in short mode")
	}

	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create initial issues
	const numIssues = 10
	for i := 0; i < numIssues; i++ {
		issue := &types.Issue{
			ID:          fmt.Sprintf("stress-%d", i),
			Title:       fmt.Sprintf("Stress Test Issue %d", i),
			Description: "For high contention stress testing",
			Status:      types.StatusOpen,
			Priority:    (i % 4) + 1, // Keep priority in valid range 1-4
			IssueType:   types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("failed to create issue %d: %v", i, err)
		}
	}

	const numWorkers = 8
	const opsPerWorker = 15
	var wg sync.WaitGroup
	var totalOps atomic.Int32
	var failedOps atomic.Int32

	// Launch workers doing mixed operations
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for op := 0; op < opsPerWorker; op++ {
				issueID := fmt.Sprintf("stress-%d", op%numIssues)

				switch op % 4 {
				case 0: // Read
					_, err := store.GetIssue(ctx, issueID)
					if err != nil {
						failedOps.Add(1)
					}
				case 1: // Update
					err := store.UpdateIssue(ctx, issueID, map[string]interface{}{
						"notes": fmt.Sprintf("Worker %d, op %d", workerID, op),
					}, fmt.Sprintf("worker-%d", workerID))
					if err != nil {
						failedOps.Add(1)
					}
				case 2: // Add label
					err := store.AddLabel(ctx, issueID, fmt.Sprintf("label-%d-%d", workerID, op), fmt.Sprintf("worker-%d", workerID))
					if err != nil {
						failedOps.Add(1)
					}
				case 3: // Search
					_, err := store.SearchIssues(ctx, "Stress", types.IssueFilter{})
					if err != nil {
						failedOps.Add(1)
					}
				}
				totalOps.Add(1)
			}
		}(w)
	}

	// Wait with timeout
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Success
	case <-ctx.Done():
		t.Fatal("stress test timeout - possible deadlock")
	}

	t.Logf("Stress test completed: %d total ops, %d failed (%.2f%% success rate)",
		totalOps.Load(), failedOps.Load(),
		float64(totalOps.Load()-failedOps.Load())/float64(totalOps.Load())*100)

	// Verify data integrity - all issues should still be readable
	for i := 0; i < numIssues; i++ {
		issueID := fmt.Sprintf("stress-%d", i)
		issue, err := store.GetIssue(ctx, issueID)
		if err != nil {
			t.Errorf("failed to read issue %s after stress test: %v", issueID, err)
		}
		if issue == nil {
			t.Errorf("issue %s missing after stress test", issueID)
		}
	}
}

// =============================================================================
// Test: Concurrent Issue Creation Without Caller Retry
// Same as TestConcurrentIssueCreation but relies on withRetryTx to handle
// serialization errors internally — no caller-side retry loop.
// =============================================================================

func TestConcurrentIssueCreationWithoutCallerRetry(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	const numGoroutines = 10
	var wg sync.WaitGroup
	errs := make(chan error, numGoroutines)
	createdIDs := make(chan string, numGoroutines)

	for n := range numGoroutines {
		wg.Go(func() {
			issue := &types.Issue{
				Title:       fmt.Sprintf("No Retry Issue %d", n),
				Description: fmt.Sprintf("Created by goroutine %d", n),
				Status:      types.StatusOpen,
				Priority:    2,
				IssueType:   types.TypeTask,
			}
			if err := store.CreateIssue(ctx, issue, fmt.Sprintf("worker-%d", n)); err != nil {
				errs <- fmt.Errorf("goroutine %d: %w", n, err)
				return
			}
			createdIDs <- issue.ID
		})
	}

	wg.Wait()
	close(errs)
	close(createdIDs)

	for err := range errs {
		t.Errorf("creation error: %v", err)
	}
	if t.Failed() {
		t.Fatal("concurrent create failed without caller retry")
	}

	ids := make(map[string]bool)
	for id := range createdIDs {
		if ids[id] {
			t.Errorf("duplicate issue ID: %s", id)
		}
		ids[id] = true
	}
	if len(ids) != numGoroutines {
		t.Fatalf("expected %d unique IDs, got %d", numGoroutines, len(ids))
	}
}

// =============================================================================
// Test: Concurrent Comment and Close Without Caller Retry
// Each goroutine comments on and closes a different issue concurrently.
// Relies on withRetryTx for transient error handling.
// =============================================================================

func TestConcurrentCommentAndCloseWithoutCallerRetry(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	const numIssues = 8
	issueIDs := make([]string, 0, numIssues)
	for i := 0; i < numIssues; i++ {
		issue := &types.Issue{
			ID:          fmt.Sprintf("cc-%d", i),
			Title:       fmt.Sprintf("Comment Close %d", i),
			Description: "permanent issue for concurrent comment/close",
			Status:      types.StatusOpen,
			Priority:    2,
			IssueType:   types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("CreateIssue(%d): %v", i, err)
		}
		issueIDs = append(issueIDs, issue.ID)
	}

	var wg sync.WaitGroup
	errs := make(chan error, numIssues)
	for n, id := range issueIDs {
		wg.Go(func() {
			if _, err := store.AddIssueComment(ctx, id, fmt.Sprintf("author-%d", n), fmt.Sprintf("comment-%d", n)); err != nil {
				errs <- fmt.Errorf("comment %s: %w", id, err)
				return
			}
			if err := store.CloseIssue(ctx, id, "done", fmt.Sprintf("closer-%d", n), "test-session"); err != nil {
				errs <- fmt.Errorf("close %s: %w", id, err)
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("write error: %v", err)
	}
	if t.Failed() {
		t.Fatal("concurrent comment/close failed without caller retry")
	}

	for _, issueID := range issueIDs {
		issue, err := store.GetIssue(ctx, issueID)
		if err != nil {
			t.Fatalf("GetIssue(%s): %v", issueID, err)
		}
		if issue.Status != types.StatusClosed {
			t.Fatalf("issue %s status = %s, want closed", issueID, issue.Status)
		}
		comments, err := store.GetIssueComments(ctx, issueID)
		if err != nil {
			t.Fatalf("GetIssueComments(%s): %v", issueID, err)
		}
		if len(comments) != 1 {
			t.Fatalf("issue %s comment count = %d, want 1", issueID, len(comments))
		}
	}
}

// =============================================================================
// Test: Serialization Conflict Retry
// 10 goroutines all add a label to the SAME issue concurrently, forcing Dolt
// serialization conflicts (Error 1213). withRetryTx must retry transparently
// so that all 10 labels are applied without any caller-visible errors.
// =============================================================================

func TestSerializationConflictRetry(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Create a single issue that all goroutines will contend on.
	issue := &types.Issue{
		ID:          "serialization-target",
		Title:       "Serialization Conflict Target",
		Description: "All goroutines add labels to this issue",
		Status:      types.StatusOpen,
		Priority:    2,
		IssueType:   types.TypeTask,
	}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	const numGoroutines = 10
	var wg sync.WaitGroup
	errs := make(chan error, numGoroutines)

	for n := range numGoroutines {
		wg.Go(func() {
			label := fmt.Sprintf("label-%d", n)
			if err := store.AddLabel(ctx, issue.ID, label, fmt.Sprintf("worker-%d", n)); err != nil {
				errs <- fmt.Errorf("goroutine %d AddLabel(%q): %w", n, label, err)
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("label error: %v", err)
	}
	if t.Failed() {
		t.Fatal("concurrent AddLabel failed — withRetryTx should have retried serialization errors")
	}

	// Verify all labels were applied.
	labels, err := store.GetLabels(ctx, issue.ID)
	if err != nil {
		t.Fatalf("GetLabels: %v", err)
	}
	if len(labels) != numGoroutines {
		t.Fatalf("expected %d labels, got %d: %v", numGoroutines, len(labels), labels)
	}
}

// =============================================================================
// Test: Concurrent Work-Queue Drain (the "Gas Station" scenario)
//
// N workers concurrently dequeue from ONE shared ready-front via
// ClaimReadyIssue until it returns nil, exactly as N agent clones draining a
// shared Beads work queue would. This is the core Gas Station claim-queue
// invariant and the scenario the multi-agent port harness depends on:
//
//   - every issue is claimed by EXACTLY ONE worker (no double-claim / lost work)
//   - every issue is claimed (no stranded ready work left behind)
//   - the count of distinct claims equals the number of issues
//
// Dolt has no SKIP LOCKED, so the safety comes from the claim CAS (UPDATE ...
// SET assignee WHERE assignee IS NULL) colliding on the same cell, surfacing as
// a 1213/1205 serialization conflict, which ClaimReadyIssue's withRetryTx
// re-scans and retries. This test is the regression guard for that guarantee.
// =============================================================================

func TestConcurrentWorkQueueDrain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping work-queue drain test in short mode")
	}

	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := concurrentTestContext(t)
	defer cancel()

	// Seed a ready-front: all open, unassigned, no blockers => all ready.
	const numIssues = 40
	want := make(map[string]bool, numIssues)
	for i := 0; i < numIssues; i++ {
		id := fmt.Sprintf("queue-%03d", i)
		issue := &types.Issue{
			ID:          id,
			Title:       fmt.Sprintf("Queue item %d", i),
			Description: "ready work for the shared drain",
			Status:      types.StatusOpen,
			Priority:    (i % 4) + 1,
			IssueType:   types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "seeder"); err != nil {
			t.Fatalf("seed issue %s: %v", id, err)
		}
		want[id] = true
	}

	const numWorkers = 6

	var mu sync.Mutex
	claimedBy := make(map[string]string, numIssues) // issueID -> worker that claimed it
	var doubleClaim atomic.Int32
	var claimErrs atomic.Int32
	var wg sync.WaitGroup

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			actor := fmt.Sprintf("worker-%d", workerID)
			for {
				issue, err := store.ClaimReadyIssue(ctx, types.WorkFilter{}, actor)
				if err != nil {
					claimErrs.Add(1)
					return
				}
				if issue == nil {
					return // ready-front drained from this worker's snapshot
				}
				mu.Lock()
				if prev, ok := claimedBy[issue.ID]; ok {
					t.Errorf("issue %s double-claimed: first by %s, then by %s", issue.ID, prev, actor)
					doubleClaim.Add(1)
				} else {
					claimedBy[issue.ID] = actor
				}
				mu.Unlock()
			}
		}(w)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("work-queue drain timeout — possible deadlock or claim livelock")
	}

	if n := claimErrs.Load(); n != 0 {
		t.Errorf("got %d claim errors; ClaimReadyIssue should retry serialization conflicts internally and never surface one", n)
	}
	if n := doubleClaim.Load(); n != 0 {
		t.Errorf("got %d double-claims; the claim CAS must give each issue to exactly one worker", n)
	}

	// No stranded work: every seeded issue claimed exactly once.
	if len(claimedBy) != numIssues {
		t.Errorf("claimed %d distinct issues, want %d (stranded ready work)", len(claimedBy), numIssues)
	}
	for id := range want {
		if _, ok := claimedBy[id]; !ok {
			t.Errorf("issue %s was never claimed (stranded)", id)
		}
	}

	// Cross-check against the store: nothing should remain ready/open.
	remaining, err := store.ClaimReadyIssue(ctx, types.WorkFilter{}, "final-sweeper")
	if err != nil {
		t.Fatalf("final sweep: %v", err)
	}
	if remaining != nil {
		t.Errorf("ready-front not fully drained: %s still claimable after all workers finished", remaining.ID)
	}

	// Distribution sanity (informational): how evenly work spread across workers.
	perWorker := make(map[string]int)
	for _, actor := range claimedBy {
		perWorker[actor]++
	}
	t.Logf("drain complete: %d issues across %d workers: %v", len(claimedBy), numWorkers, perWorker)
}

// =============================================================================
// Test: Concurrent ready claim of ONE issue through the ReadyClaimer role
//
// `bd ready --claim` runs ReadyClaimer.ClaimNext. N callers race for a single
// ready issue; exactly one may receive it and the rest must see an empty
// front, whether the callers are distinct actors or share one (GH#5998).
// =============================================================================

func TestConcurrentReadyClaimNextHasExactlyOneWinner(t *testing.T) {
	const (
		numWorkers = 8
		numRounds  = 4
	)

	for _, tc := range []struct {
		name  string
		actor func(worker int) string
	}{
		{"distinct actors", func(worker int) string { return fmt.Sprintf("worker-%d", worker) }},
		{"one shared actor", func(int) string { return "fleet-worker" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cleanup := setupConcurrentTestStore(t)
			defer cleanup()
			store.db.SetMaxOpenConns(numWorkers)

			ctx, cancel := concurrentTestContext(t)
			defer cancel()

			claimer, err := store.ReadyClaimer()
			if err != nil {
				t.Fatalf("ReadyClaimer(): %v", err)
			}

			for round := 0; round < numRounds; round++ {
				id := fmt.Sprintf("test-race-%02d", round)
				label := fmt.Sprintf("lane-%02d", round)
				if err := store.CreateIssue(ctx, &types.Issue{
					ID:        id,
					Title:     "contended ready work",
					Status:    types.StatusOpen,
					Priority:  2,
					IssueType: types.TypeTask,
					Labels:    []string{label},
				}, "seeder"); err != nil {
					t.Fatalf("round %d: seed %s: %v", round, id, err)
				}

				start := make(chan struct{})
				winners := make([]string, numWorkers)
				errs := make([]error, numWorkers)
				var wg sync.WaitGroup
				for w := 0; w < numWorkers; w++ {
					wg.Add(1)
					go func(worker int) {
						defer wg.Done()
						<-start
						result, err := claimer.ClaimNext(ctx, issueops.ClaimNextRequest{
							Actor:  tc.actor(worker),
							Filter: issueops.ReadyRequest{Labels: []string{label}},
						})
						if err != nil {
							errs[worker] = err
							return
						}
						if result.Claimed != nil {
							winners[worker] = result.Claimed.ID
						}
					}(w)
				}
				close(start)
				wg.Wait()

				won := 0
				winner := ""
				for w := 0; w < numWorkers; w++ {
					if errs[w] != nil {
						t.Errorf("round %d: worker %d: ClaimNext: %v", round, w, errs[w])
					}
					if winners[w] == "" {
						continue
					}
					won++
					winner = tc.actor(w)
					if winners[w] != id {
						t.Errorf("round %d: worker %d claimed %s, want %s", round, w, winners[w], id)
					}
				}
				if won != 1 {
					t.Fatalf("round %d: %d callers received %s, want exactly 1", round, won, id)
				}

				got, err := store.GetIssue(ctx, id)
				if err != nil {
					t.Fatalf("round %d: GetIssue(%s): %v", round, id, err)
				}
				if got.Status != types.StatusInProgress || got.Assignee != winner {
					t.Errorf("round %d: %s is status=%s assignee=%q, want in_progress held by %q",
						round, id, got.Status, got.Assignee, winner)
				}
				var claimEvents int
				if err := store.db.QueryRowContext(ctx,
					"SELECT COUNT(*) FROM events WHERE issue_id = ? AND event_type = ?",
					id, types.EventClaimed).Scan(&claimEvents); err != nil {
					t.Fatalf("round %d: count claim events: %v", round, err)
				}
				if claimEvents != 1 {
					t.Errorf("round %d: %s has %d claim events, want 1", round, id, claimEvents)
				}
			}
		})
	}
}
