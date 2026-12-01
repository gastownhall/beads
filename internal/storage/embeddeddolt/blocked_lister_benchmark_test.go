//go:build cgo

package embeddeddolt_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// BenchmarkBlockedListerIDScope compares the unscoped listing with the same
// embedded-Dolt query limited to the 40 requested ids. It runs against stock
// Beads, with no orchestration layer. Set BEADS_TEST_EMBEDDED_DOLT=1 to run;
// BEADS_BENCH_ISSUES sets the workspace size (default 5000).
func BenchmarkBlockedListerIDScope(b *testing.B) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		b.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt benchmarks")
	}

	issueCount := 5000
	if raw := os.Getenv("BEADS_BENCH_ISSUES"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			b.Fatalf("BEADS_BENCH_ISSUES=%q: want a positive integer", raw)
		}
		issueCount = parsed
	}
	blockedCount := min(200, issueCount)
	scopeCount := min(40, blockedCount)

	ctx := b.Context()
	beadsDir := filepath.Join(b.TempDir(), ".beads")
	store, err := embeddeddolt.Open(ctx, beadsDir, "bench", "main")
	if err != nil {
		b.Fatalf("open embedded Dolt store: %v", err)
	}
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Errorf("close embedded Dolt store: %v", err)
		}
	})
	if err := store.SetConfig(ctx, "issue_prefix", "bench"); err != nil {
		b.Fatalf("set issue_prefix: %v", err)
	}

	blockerID := "bench-blocker"
	issues := make([]*types.Issue, 0, issueCount+1)
	issues = append(issues, &types.Issue{
		ID: blockerID, Title: "shared blocker", Status: types.StatusOpen,
		Priority: 2, IssueType: types.TypeTask,
	})
	ids := make([]string, scopeCount)
	for i := range issueCount {
		id := fmt.Sprintf("bench-%04d", i)
		issue := &types.Issue{
			ID: id, Title: "benchmark issue", Status: types.StatusOpen,
			Priority: 2, IssueType: types.TypeTask,
		}
		if i < blockedCount {
			issue.Dependencies = []*types.Dependency{{IssueID: id, DependsOnID: blockerID, Type: types.DepBlocks}}
		}
		if i < scopeCount {
			ids[i] = id
		}
		issues = append(issues, issue)
	}
	if err := store.CreateIssues(ctx, issues, "bench"); err != nil {
		b.Fatalf("create benchmark issues: %v", err)
	}
	if err := store.Commit(ctx, "seed blocked-list benchmark"); err != nil {
		b.Fatalf("commit benchmark issues: %v", err)
	}

	lister, err := store.BlockedLister()
	if err != nil {
		b.Fatalf("BlockedLister: %v", err)
	}
	all, err := lister.ListBlocked(ctx, issueops.BlockedRequest{})
	if err != nil {
		b.Fatalf("unscoped ListBlocked: %v", err)
	}
	if len(all.Items) != blockedCount {
		b.Fatalf("unscoped blocked rows = %d, want %d", len(all.Items), blockedCount)
	}
	narrowed, err := lister.ListBlocked(ctx, issueops.BlockedRequest{IDs: ids})
	if err != nil {
		b.Fatalf("scoped ListBlocked: %v", err)
	}
	if len(narrowed.Items) != scopeCount {
		b.Fatalf("scoped blocked rows = %d, want %d", len(narrowed.Items), scopeCount)
	}

	b.ReportAllocs()
	b.Run("unscoped", func(b *testing.B) {
		for b.Loop() {
			if _, err := lister.ListBlocked(ctx, issueops.BlockedRequest{}); err != nil {
				b.Fatalf("ListBlocked: %v", err)
			}
		}
	})
	b.Run("id_scoped", func(b *testing.B) {
		for b.Loop() {
			if _, err := lister.ListBlocked(ctx, issueops.BlockedRequest{IDs: ids}); err != nil {
				b.Fatalf("ListBlocked: %v", err)
			}
		}
	})
}
