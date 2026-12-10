package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

func TestTruncateTitle(t *testing.T) {
	tests := []struct {
		name   string
		title  string
		maxLen int
		want   string
	}{
		{
			name:   "no truncation needed",
			title:  "Short title",
			maxLen: 20,
			want:   "Short title",
		},
		{
			name:   "exact length",
			title:  "Exact",
			maxLen: 5,
			want:   "Exact",
		},
		{
			name:   "needs truncation",
			title:  "This is a very long title that needs to be truncated",
			maxLen: 20,
			want:   "This is a very long…",
		},
		{
			name:   "unicode safe",
			title:  "日本語タイトル",
			maxLen: 5,
			want:   "日本語タ…",
		},
		{
			name:   "empty string",
			title:  "",
			maxLen: 10,
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateTitle(tt.title, tt.maxLen)
			if got != tt.want {
				t.Errorf("truncateTitle(%q, %d) = %q, want %q", tt.title, tt.maxLen, got, tt.want)
			}
		})
	}
}

func TestPadRight(t *testing.T) {
	tests := []struct {
		name  string
		s     string
		width int
		want  string
	}{
		{
			name:  "needs padding",
			s:     "abc",
			width: 6,
			want:  "abc   ",
		},
		{
			name:  "exact width",
			s:     "exact",
			width: 5,
			want:  "exact",
		},
		{
			name:  "truncates when too long",
			s:     "toolong",
			width: 4,
			want:  "tool",
		},
		{
			name:  "empty string",
			s:     "",
			width: 3,
			want:  "   ",
		},
		{
			name:  "unicode safe",
			s:     "日本",
			width: 5,
			want:  "日本   ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := padRight(tt.s, tt.width)
			if got != tt.want {
				t.Errorf("padRight(%q, %d) = %q, want %q", tt.s, tt.width, got, tt.want)
			}
		})
	}
}

func TestRenderNodeBox(t *testing.T) {
	tests := []struct {
		name     string
		node     *GraphNode
		width    int
		notEmpty bool
	}{
		{
			name: "open status",
			node: &GraphNode{
				Issue: &types.Issue{
					ID:     "test-1",
					Title:  "Test Issue",
					Status: types.StatusOpen,
				},
			},
			width:    20,
			notEmpty: true,
		},
		{
			name: "in progress status",
			node: &GraphNode{
				Issue: &types.Issue{
					ID:     "test-2",
					Title:  "In Progress Issue",
					Status: types.StatusInProgress,
				},
			},
			width:    25,
			notEmpty: true,
		},
		{
			name: "blocked status",
			node: &GraphNode{
				Issue: &types.Issue{
					ID:     "test-3",
					Title:  "Blocked Issue",
					Status: types.StatusBlocked,
				},
			},
			width:    20,
			notEmpty: true,
		},
		{
			name: "closed status",
			node: &GraphNode{
				Issue: &types.Issue{
					ID:     "test-4",
					Title:  "Closed Issue",
					Status: types.StatusClosed,
				},
			},
			width:    20,
			notEmpty: true,
		},
		{
			name: "unknown status",
			node: &GraphNode{
				Issue: &types.Issue{
					ID:     "test-5",
					Title:  "Unknown Status",
					Status: "unknown",
				},
			},
			width:    20,
			notEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderNodeBox(tt.node, tt.width)
			if tt.notEmpty && len(got) == 0 {
				t.Error("renderNodeBox() returned empty string")
			}
			// Verify the output contains expected elements
			if !contains(got, tt.node.Issue.ID) {
				t.Errorf("renderNodeBox() output missing issue ID %s", tt.node.Issue.ID)
			}
		})
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 ||
		(len(s) > 0 && len(substr) > 0 && stringContains(s, substr)))
}

func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestComputeDependencyCounts(t *testing.T) {
	t.Run("nil subgraph", func(t *testing.T) {
		blocks, blockedBy := computeDependencyCounts(nil)
		if len(blocks) != 0 {
			t.Errorf("expected empty blocks map for nil subgraph, got %d entries", len(blocks))
		}
		if len(blockedBy) != 0 {
			t.Errorf("expected empty blockedBy map for nil subgraph, got %d entries", len(blockedBy))
		}
	})

	t.Run("empty subgraph", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root:         &types.Issue{ID: "root-1"},
			Issues:       []*types.Issue{},
			Dependencies: []*types.Dependency{},
			IssueMap:     make(map[string]*types.Issue),
		}
		blocks, blockedBy := computeDependencyCounts(subgraph)
		if len(blocks) != 0 {
			t.Errorf("expected empty blocks map, got %d entries", len(blocks))
		}
		if len(blockedBy) != 0 {
			t.Errorf("expected empty blockedBy map, got %d entries", len(blockedBy))
		}
	})

	t.Run("single blocking dependency", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root: &types.Issue{ID: "root-1"},
			Dependencies: []*types.Dependency{
				{IssueID: "issue-2", DependsOnID: "issue-1", Type: types.DepBlocks},
			},
		}
		blocks, blockedBy := computeDependencyCounts(subgraph)
		if blocks["issue-1"] != 1 {
			t.Errorf("expected issue-1 to block 1, got %d", blocks["issue-1"])
		}
		if blockedBy["issue-2"] != 1 {
			t.Errorf("expected issue-2 to be blocked by 1, got %d", blockedBy["issue-2"])
		}
	})

	t.Run("multiple dependencies", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root: &types.Issue{ID: "root-1"},
			Dependencies: []*types.Dependency{
				{IssueID: "issue-2", DependsOnID: "issue-1", Type: types.DepBlocks},
				{IssueID: "issue-3", DependsOnID: "issue-1", Type: types.DepBlocks},
				{IssueID: "issue-3", DependsOnID: "issue-2", Type: types.DepBlocks},
			},
		}
		blocks, blockedBy := computeDependencyCounts(subgraph)
		// issue-1 blocks 2 issues (issue-2 and issue-3)
		if blocks["issue-1"] != 2 {
			t.Errorf("expected issue-1 to block 2, got %d", blocks["issue-1"])
		}
		// issue-2 blocks 1 issue (issue-3)
		if blocks["issue-2"] != 1 {
			t.Errorf("expected issue-2 to block 1, got %d", blocks["issue-2"])
		}
		// issue-3 is blocked by 2 issues
		if blockedBy["issue-3"] != 2 {
			t.Errorf("expected issue-3 to be blocked by 2, got %d", blockedBy["issue-3"])
		}
	})

	t.Run("ignores non-blocks dependencies", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root: &types.Issue{ID: "root-1"},
			Dependencies: []*types.Dependency{
				{IssueID: "issue-2", DependsOnID: "issue-1", Type: types.DepParentChild},
				{IssueID: "issue-3", DependsOnID: "issue-1", Type: types.DepRelatesTo},
			},
		}
		blocks, blockedBy := computeDependencyCounts(subgraph)
		if len(blocks) != 0 {
			t.Errorf("expected empty blocks map for non-blocks deps, got %d entries", len(blocks))
		}
		if len(blockedBy) != 0 {
			t.Errorf("expected empty blockedBy map for non-blocks deps, got %d entries", len(blockedBy))
		}
	})
}

func TestRenderNodeBoxWithDeps(t *testing.T) {
	tests := []struct {
		name           string
		node           *GraphNode
		width          int
		blocksCount    int
		blockedByCount int
		wantContains   []string
	}{
		{
			name: "no dependencies",
			node: &GraphNode{
				Issue: &types.Issue{ID: "test-1", Title: "Test", Status: types.StatusOpen},
			},
			width:          20,
			blocksCount:    0,
			blockedByCount: 0,
			wantContains:   []string{"test-1", "Test"},
		},
		{
			name: "with blocks count",
			node: &GraphNode{
				Issue: &types.Issue{ID: "test-2", Title: "Blocker", Status: types.StatusOpen},
			},
			width:          20,
			blocksCount:    3,
			blockedByCount: 0,
			wantContains:   []string{"test-2", "Blocker", "blocks:3"},
		},
		{
			name: "with needs count",
			node: &GraphNode{
				Issue: &types.Issue{ID: "test-3", Title: "Blocked", Status: types.StatusBlocked},
			},
			width:          20,
			blocksCount:    0,
			blockedByCount: 2,
			wantContains:   []string{"test-3", "Blocked", "needs:2"},
		},
		{
			name: "with both counts",
			node: &GraphNode{
				Issue: &types.Issue{ID: "test-4", Title: "Middle", Status: types.StatusInProgress},
			},
			width:          25,
			blocksCount:    1,
			blockedByCount: 2,
			wantContains:   []string{"test-4", "Middle", "blocks:1", "needs:2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderNodeBoxWithDeps(tt.node, tt.width, tt.blocksCount, tt.blockedByCount)
			for _, want := range tt.wantContains {
				if !stringContains(got, want) {
					t.Errorf("renderNodeBoxWithDeps() missing %q in output:\n%s", want, got)
				}
			}
		})
	}
}

func TestComputeLayout(t *testing.T) {
	t.Run("empty subgraph", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root:         &types.Issue{ID: "root-1", Title: "Root"},
			Issues:       []*types.Issue{},
			Dependencies: []*types.Dependency{},
			IssueMap:     make(map[string]*types.Issue),
		}
		layout := computeLayout(subgraph)
		if layout == nil {
			t.Fatal("computeLayout returned nil")
		}
		if layout.RootID != "root-1" {
			t.Errorf("RootID = %q, want %q", layout.RootID, "root-1")
		}
	})

	t.Run("single issue", func(t *testing.T) {
		issue := &types.Issue{ID: "test-1", Title: "Test Issue"}
		subgraph := &TemplateSubgraph{
			Root:         issue,
			Issues:       []*types.Issue{issue},
			Dependencies: []*types.Dependency{},
			IssueMap:     map[string]*types.Issue{"test-1": issue},
		}
		layout := computeLayout(subgraph)
		if len(layout.Nodes) != 1 {
			t.Errorf("len(Nodes) = %d, want 1", len(layout.Nodes))
		}
		if layout.Nodes["test-1"].Layer != 0 {
			t.Errorf("Node layer = %d, want 0", layout.Nodes["test-1"].Layer)
		}
	})

	t.Run("with dependencies", func(t *testing.T) {
		issue1 := &types.Issue{ID: "test-1", Title: "First"}
		issue2 := &types.Issue{ID: "test-2", Title: "Second"}
		dep := &types.Dependency{
			IssueID:     "test-2",
			DependsOnID: "test-1",
			Type:        types.DepBlocks,
		}
		subgraph := &TemplateSubgraph{
			Root:         issue1,
			Issues:       []*types.Issue{issue1, issue2},
			Dependencies: []*types.Dependency{dep},
			IssueMap:     map[string]*types.Issue{"test-1": issue1, "test-2": issue2},
		}
		layout := computeLayout(subgraph)
		if len(layout.Nodes) != 2 {
			t.Errorf("len(Nodes) = %d, want 2", len(layout.Nodes))
		}
		// test-1 has no dependencies, should be layer 0
		if layout.Nodes["test-1"].Layer != 0 {
			t.Errorf("test-1 layer = %d, want 0", layout.Nodes["test-1"].Layer)
		}
		// test-2 depends on test-1, should be layer 1
		if layout.Nodes["test-2"].Layer != 1 {
			t.Errorf("test-2 layer = %d, want 1", layout.Nodes["test-2"].Layer)
		}
	})

	t.Run("children lifted to parent layer (GH#1748)", func(t *testing.T) {
		// Scenario: epic is blocked by a blocker (layer 1),
		// children have no blocking deps but should be in the same layer as parent.
		blocker := &types.Issue{ID: "blocker-1", Title: "Blocker issue"}
		epic := &types.Issue{ID: "epic-1", Title: "My Epic", IssueType: "epic"}
		child1 := &types.Issue{ID: "child-1", Title: "Task A"}
		child2 := &types.Issue{ID: "child-2", Title: "Task B"}
		subgraph := &TemplateSubgraph{
			Root:   blocker,
			Issues: []*types.Issue{blocker, epic, child1, child2},
			Dependencies: []*types.Dependency{
				{IssueID: "epic-1", DependsOnID: "blocker-1", Type: types.DepBlocks},
				{IssueID: "child-1", DependsOnID: "epic-1", Type: types.DepParentChild},
				{IssueID: "child-2", DependsOnID: "epic-1", Type: types.DepParentChild},
			},
			IssueMap: map[string]*types.Issue{
				"blocker-1": blocker, "epic-1": epic,
				"child-1": child1, "child-2": child2,
			},
		}
		layout := computeLayout(subgraph)
		// blocker has no deps → layer 0
		if layout.Nodes["blocker-1"].Layer != 0 {
			t.Errorf("blocker layer = %d, want 0", layout.Nodes["blocker-1"].Layer)
		}
		// epic is blocked → layer 1
		if layout.Nodes["epic-1"].Layer != 1 {
			t.Errorf("epic layer = %d, want 1", layout.Nodes["epic-1"].Layer)
		}
		// children should be lifted to parent's layer (1), not layer 0
		if layout.Nodes["child-1"].Layer != 1 {
			t.Errorf("child-1 layer = %d, want 1 (should match parent)", layout.Nodes["child-1"].Layer)
		}
		if layout.Nodes["child-2"].Layer != 1 {
			t.Errorf("child-2 layer = %d, want 1 (should match parent)", layout.Nodes["child-2"].Layer)
		}
	})

	t.Run("child with own blocker stays in higher layer", func(t *testing.T) {
		// If a child has its own blocking dep putting it higher than the parent,
		// keep the child's higher layer.
		blocker := &types.Issue{ID: "blocker-1", Title: "Blocker"}
		epic := &types.Issue{ID: "epic-1", Title: "Epic", IssueType: "epic"}
		child := &types.Issue{ID: "child-1", Title: "Child"}
		subgraph := &TemplateSubgraph{
			Root:   blocker,
			Issues: []*types.Issue{blocker, epic, child},
			Dependencies: []*types.Dependency{
				{IssueID: "epic-1", DependsOnID: "blocker-1", Type: types.DepBlocks},
				{IssueID: "child-1", DependsOnID: "epic-1", Type: types.DepParentChild},
				{IssueID: "child-1", DependsOnID: "blocker-1", Type: types.DepBlocks},
			},
			IssueMap: map[string]*types.Issue{
				"blocker-1": blocker, "epic-1": epic, "child-1": child,
			},
		}
		layout := computeLayout(subgraph)
		// child blocked by blocker → layer 1 (same as epic, which is also correct)
		if layout.Nodes["child-1"].Layer < layout.Nodes["epic-1"].Layer {
			t.Errorf("child layer = %d, should be >= parent layer %d",
				layout.Nodes["child-1"].Layer, layout.Nodes["epic-1"].Layer)
		}
	})

	t.Run("nil root does not panic", func(t *testing.T) {
		subgraph := &TemplateSubgraph{
			Root:         nil,
			Issues:       []*types.Issue{{ID: "orphan-1", Title: "Orphan"}},
			Dependencies: []*types.Dependency{},
			IssueMap:     map[string]*types.Issue{"orphan-1": {ID: "orphan-1", Title: "Orphan"}},
		}
		layout := computeLayout(subgraph)
		if layout == nil {
			t.Fatal("computeLayout returned nil")
		}
		if layout.RootID != "" {
			t.Errorf("RootID = %q, want empty string for nil root", layout.RootID)
		}
		if len(layout.Nodes) != 1 {
			t.Errorf("len(Nodes) = %d, want 1", len(layout.Nodes))
		}
	})
}

func TestFilterSubgraphOpen(t *testing.T) {
	t.Run("nil subgraph", func(t *testing.T) {
		if filterSubgraphOpen(nil) != nil {
			t.Error("expected nil for nil input")
		}
	})

	t.Run("all closed returns nil", func(t *testing.T) {
		sg := &TemplateSubgraph{
			Root:   &types.Issue{ID: "a", Status: types.StatusClosed},
			Issues: []*types.Issue{{ID: "a", Status: types.StatusClosed}},
			IssueMap: map[string]*types.Issue{
				"a": {ID: "a", Status: types.StatusClosed},
			},
		}
		if filterSubgraphOpen(sg) != nil {
			t.Error("expected nil when all issues are closed")
		}
	})

	t.Run("removes closed issues", func(t *testing.T) {
		open := &types.Issue{ID: "open-1", Title: "Open", Status: types.StatusOpen, Priority: 1}
		closed := &types.Issue{ID: "closed-1", Title: "Closed", Status: types.StatusClosed, Priority: 0}
		sg := &TemplateSubgraph{
			Root:   open,
			Issues: []*types.Issue{open, closed},
			IssueMap: map[string]*types.Issue{
				"open-1": open, "closed-1": closed,
			},
		}
		f := filterSubgraphOpen(sg)
		if f == nil {
			t.Fatal("expected non-nil filtered subgraph")
		}
		if len(f.Issues) != 1 {
			t.Errorf("len(Issues) = %d, want 1", len(f.Issues))
		}
		if f.Issues[0].ID != "open-1" {
			t.Errorf("remaining issue = %q, want open-1", f.Issues[0].ID)
		}
	})

	t.Run("removes deferred issues", func(t *testing.T) {
		open := &types.Issue{ID: "open-1", Title: "Open", Status: types.StatusOpen, Priority: 1}
		deferred := &types.Issue{ID: "def-1", Title: "Deferred", Status: types.StatusDeferred, Priority: 2}
		sg := &TemplateSubgraph{
			Root:   open,
			Issues: []*types.Issue{open, deferred},
			IssueMap: map[string]*types.Issue{
				"open-1": open, "def-1": deferred,
			},
		}
		f := filterSubgraphOpen(sg)
		if len(f.Issues) != 1 || f.Issues[0].ID != "open-1" {
			t.Errorf("expected only open-1, got %d issues", len(f.Issues))
		}
	})

	t.Run("transitive closure through closed node", func(t *testing.T) {
		// A(open) blocks B(closed) blocks C(open) → synthetic A blocks C
		a := &types.Issue{ID: "a", Title: "A", Status: types.StatusOpen, Priority: 1}
		b := &types.Issue{ID: "b", Title: "B", Status: types.StatusClosed, Priority: 2}
		c := &types.Issue{ID: "c", Title: "C", Status: types.StatusOpen, Priority: 2}
		sg := &TemplateSubgraph{
			Root:   a,
			Issues: []*types.Issue{a, b, c},
			Dependencies: []*types.Dependency{
				{IssueID: "b", DependsOnID: "a", Type: types.DepBlocks},
				{IssueID: "c", DependsOnID: "b", Type: types.DepBlocks},
			},
			IssueMap: map[string]*types.Issue{"a": a, "b": b, "c": c},
		}
		f := filterSubgraphOpen(sg)
		if f == nil {
			t.Fatal("expected non-nil")
		}
		if len(f.Issues) != 2 {
			t.Fatalf("expected 2 issues, got %d", len(f.Issues))
		}

		// Should have a synthetic blocks edge from a→c
		foundEdge := false
		for _, dep := range f.Dependencies {
			if dep.Type == types.DepBlocks && dep.DependsOnID == "a" && dep.IssueID == "c" {
				foundEdge = true
			}
		}
		if !foundEdge {
			t.Error("expected transitive blocking edge a→c, not found")
		}
	})

	t.Run("preserves direct edges between open nodes", func(t *testing.T) {
		a := &types.Issue{ID: "a", Title: "A", Status: types.StatusOpen, Priority: 1}
		b := &types.Issue{ID: "b", Title: "B", Status: types.StatusInProgress, Priority: 2}
		sg := &TemplateSubgraph{
			Root:   a,
			Issues: []*types.Issue{a, b},
			Dependencies: []*types.Dependency{
				{IssueID: "b", DependsOnID: "a", Type: types.DepBlocks},
			},
			IssueMap: map[string]*types.Issue{"a": a, "b": b},
		}
		f := filterSubgraphOpen(sg)
		if len(f.Dependencies) != 1 {
			t.Errorf("expected 1 dep, got %d", len(f.Dependencies))
		}
	})

	t.Run("root fallback when root is closed", func(t *testing.T) {
		root := &types.Issue{ID: "root", Title: "Root", Status: types.StatusClosed, Priority: 0}
		hi := &types.Issue{ID: "hi", Title: "High", Status: types.StatusOpen, Priority: 1}
		lo := &types.Issue{ID: "lo", Title: "Low", Status: types.StatusOpen, Priority: 3}
		sg := &TemplateSubgraph{
			Root:   root,
			Issues: []*types.Issue{root, hi, lo},
			IssueMap: map[string]*types.Issue{
				"root": root, "hi": hi, "lo": lo,
			},
		}
		f := filterSubgraphOpen(sg)
		if f.Root == nil || f.Root.ID != "hi" {
			rootID := "<nil>"
			if f.Root != nil {
				rootID = f.Root.ID
			}
			t.Errorf("expected root=hi (highest priority), got %s", rootID)
		}
	})

	t.Run("no duplicate edges", func(t *testing.T) {
		// Direct edge a→c exists AND transitive path a→(closed b)→c exists.
		// Should produce exactly one blocking edge a→c, not two.
		a := &types.Issue{ID: "a", Title: "A", Status: types.StatusOpen, Priority: 1}
		b := &types.Issue{ID: "b", Title: "B", Status: types.StatusClosed, Priority: 2}
		c := &types.Issue{ID: "c", Title: "C", Status: types.StatusOpen, Priority: 2}
		sg := &TemplateSubgraph{
			Root:   a,
			Issues: []*types.Issue{a, b, c},
			Dependencies: []*types.Dependency{
				{IssueID: "b", DependsOnID: "a", Type: types.DepBlocks},
				{IssueID: "c", DependsOnID: "b", Type: types.DepBlocks},
				{IssueID: "c", DependsOnID: "a", Type: types.DepBlocks},
			},
			IssueMap: map[string]*types.Issue{"a": a, "b": b, "c": c},
		}
		f := filterSubgraphOpen(sg)
		blockCount := 0
		for _, dep := range f.Dependencies {
			if dep.Type == types.DepBlocks && dep.DependsOnID == "a" && dep.IssueID == "c" {
				blockCount++
			}
		}
		if blockCount != 1 {
			t.Errorf("expected exactly 1 blocking edge a→c, got %d", blockCount)
		}
	})

	t.Run("preserves non-blocks deps between open nodes", func(t *testing.T) {
		a := &types.Issue{ID: "a", Title: "A", Status: types.StatusOpen, Priority: 1}
		b := &types.Issue{ID: "b", Title: "B", Status: types.StatusOpen, Priority: 2}
		sg := &TemplateSubgraph{
			Root:   a,
			Issues: []*types.Issue{a, b},
			Dependencies: []*types.Dependency{
				{IssueID: "b", DependsOnID: "a", Type: types.DepParentChild},
			},
			IssueMap: map[string]*types.Issue{"a": a, "b": b},
		}
		f := filterSubgraphOpen(sg)
		if len(f.Dependencies) != 1 || f.Dependencies[0].Type != types.DepParentChild {
			t.Error("expected parent-child dep to be preserved")
		}
	})
}

// countingGraphStore is an in-memory store for loadGraphSubgraph's row-cap
// tests (GH#8718). It embeds the storage.DoltStorage interface after the
// fixedCycleStore pattern (dep_cycles_test.go), so any method the loader must
// not reach panics rather than quietly answering zero, and it counts the
// per-node calls the walk makes so the tests can pin the O(cap) store-work
// bound the early abort exists for.
type countingGraphStore struct {
	storage.DoltStorage

	issues       map[string]*types.Issue
	records      map[string][]*types.Dependency
	dependents   map[string][]string // issueID -> IDs that depend on it
	dependencies map[string][]string // issueID -> IDs it depends on

	getDependentsCalls        int
	getDependenciesCalls      int
	getDependencyRecordsCalls int
}

func newCountingGraphStore() *countingGraphStore {
	return &countingGraphStore{
		issues:       map[string]*types.Issue{},
		records:      map[string][]*types.Dependency{},
		dependents:   map[string][]string{},
		dependencies: map[string][]string{},
	}
}

func (s *countingGraphStore) addIssue(id string) {
	s.issues[id] = &types.Issue{
		ID:        id,
		Title:     "node " + id,
		Status:    types.StatusOpen,
		IssueType: types.TypeTask,
		Priority:  2,
	}
}

// addEdge records that issueID depends on target (target blocks issueID) on
// both adjacency maps and as a dependency record.
func (s *countingGraphStore) addEdge(issueID, target string) {
	s.dependencies[issueID] = append(s.dependencies[issueID], target)
	s.dependents[target] = append(s.dependents[target], issueID)
	s.records[issueID] = append(s.records[issueID], &types.Dependency{
		IssueID:     issueID,
		DependsOnID: target,
		Type:        types.DepBlocks,
	})
}

// chain appends n issues <prefix>-0 … <prefix>-(n-1), each depending on the
// next, and returns their IDs in order.
func (s *countingGraphStore) chain(prefix string, n int) []string {
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		s.addIssue(id)
		ids = append(ids, id)
		if i > 0 {
			s.addEdge(ids[i-1], id)
		}
	}
	return ids
}

// clone returns a fresh copy: the loader rewrites Dependency.DependsOnID in
// place, so shared pointers would leak one walk's rewrites into the next.
func (s *countingGraphStore) cloneIssue(id string) *types.Issue {
	c := *s.issues[id]
	return &c
}

func (s *countingGraphStore) ExactIDLookupOnly() bool { return true }

func (s *countingGraphStore) SearchIssues(_ context.Context, _ string, f types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range f.IDs {
		if _, ok := s.issues[id]; ok {
			out = append(out, s.cloneIssue(id))
		}
	}
	return out, nil
}

func (s *countingGraphStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	if _, ok := s.issues[id]; ok {
		return s.cloneIssue(id), nil
	}
	return nil, nil
}

func (s *countingGraphStore) GetDependents(_ context.Context, id string) ([]*types.Issue, error) {
	s.getDependentsCalls++
	var out []*types.Issue
	for _, depID := range s.dependents[id] {
		out = append(out, s.cloneIssue(depID))
	}
	return out, nil
}

func (s *countingGraphStore) GetDependencies(_ context.Context, id string) ([]*types.Issue, error) {
	s.getDependenciesCalls++
	var out []*types.Issue
	for _, depID := range s.dependencies[id] {
		out = append(out, s.cloneIssue(depID))
	}
	return out, nil
}

func (s *countingGraphStore) GetDependencyRecords(_ context.Context, id string) ([]*types.Dependency, error) {
	s.getDependencyRecordsCalls++
	recs := s.records[id]
	if len(recs) == 0 {
		return nil, nil
	}
	out := make([]*types.Dependency, len(recs))
	for i, r := range recs {
		c := *r
		out[i] = &c
	}
	return out, nil
}

// requireGraphCapError asserts err carries *issueops.ErrTooManyRows with the
// exact Found (cap+1: where the walk stopped), Cap and Source.
func requireGraphCapError(t *testing.T, err error, wantFound, wantCap int, wantSource string) {
	t.Helper()
	var capErr *issueops.ErrTooManyRows
	if !errors.As(err, &capErr) {
		t.Fatalf("loadGraphSubgraph error = %v, want *issueops.ErrTooManyRows", err)
	}
	if capErr.Found != wantFound || capErr.Cap != wantCap || capErr.Source != wantSource {
		t.Fatalf("ErrTooManyRows = {Found: %d, Cap: %d, Source: %q}, want {Found: %d, Cap: %d, Source: %q}",
			capErr.Found, capErr.Cap, capErr.Source, wantFound, wantCap, wantSource)
	}
}

func TestLoadGraphSubgraphStopsAtMaxRows(t *testing.T) {
	t.Run("ChainOverCapStopsAtCapPlusOne", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.chain("c", 200)

		subgraph, err := loadGraphSubgraph(context.Background(), fake, "c-0", 20, "--max-rows")
		requireGraphCapError(t, err, 21, 20, "--max-rows")
		if subgraph != nil {
			t.Fatalf("subgraph = %d issues, want nil on cap rejection", len(subgraph.Issues))
		}
		// Each dequeued node costs one dependents and one dependencies lookup
		// and appends at most one node, so stopping at node cap+1 costs at
		// most 2*cap neighbor lookups — never the 3N+1 of a full walk.
		if calls := fake.getDependentsCalls + fake.getDependenciesCalls; calls > 2*20 {
			t.Fatalf("neighbor lookups = %d over cap 20, want <= 2*cap = 40", calls)
		}
		if fake.getDependencyRecordsCalls != 0 {
			t.Fatalf("GetDependencyRecords calls = %d, want 0 on cap rejection", fake.getDependencyRecordsCalls)
		}
	})

	t.Run("StarOverCapStopsMidNeighborList", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.addIssue("root")
		for i := 0; i < 200; i++ {
			id := fmt.Sprintf("d-%d", i)
			fake.addIssue(id)
			fake.addEdge(id, "root")
		}

		subgraph, err := loadGraphSubgraph(context.Background(), fake, "root", 20, "--max-rows")
		requireGraphCapError(t, err, 21, 20, "--max-rows")
		if subgraph != nil {
			t.Fatalf("subgraph = %d issues, want nil on cap rejection", len(subgraph.Issues))
		}
		if fake.getDependentsCalls != 1 {
			t.Fatalf("GetDependents calls = %d, want 1: the walk must stop partway through one neighbor list", fake.getDependentsCalls)
		}
		if fake.getDependenciesCalls != 0 {
			t.Fatalf("GetDependencies calls = %d, want 0: the walk never reaches the second direction", fake.getDependenciesCalls)
		}
		if fake.getDependencyRecordsCalls != 0 {
			t.Fatalf("GetDependencyRecords calls = %d, want 0 on cap rejection", fake.getDependencyRecordsCalls)
		}
	})

	t.Run("DependentsDirectionAloneOverflows", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.addIssue("root")
		for i := 0; i < 30; i++ {
			id := fmt.Sprintf("d-%d", i)
			fake.addIssue(id)
			fake.addEdge(id, "root")
		}

		_, err := loadGraphSubgraph(context.Background(), fake, "root", 20, "--max-rows")
		requireGraphCapError(t, err, 21, 20, "--max-rows")
	})

	t.Run("DependenciesDirectionAloneOverflows", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.addIssue("root")
		for i := 0; i < 30; i++ {
			id := fmt.Sprintf("e-%d", i)
			fake.addIssue(id)
			fake.addEdge("root", id)
		}

		_, err := loadGraphSubgraph(context.Background(), fake, "root", 20, "--max-rows")
		requireGraphCapError(t, err, 21, 20, "--max-rows")
	})

	t.Run("BothDirectionsCombinedOverflow", func(t *testing.T) {
		// 15 dependents then 15 dependencies: neither direction alone
		// reaches the cap of 20 (root+15 = 16 nodes each way), the combined
		// walk does.
		fake := newCountingGraphStore()
		fake.addIssue("root")
		for i := 0; i < 15; i++ {
			id := fmt.Sprintf("d-%d", i)
			fake.addIssue(id)
			fake.addEdge(id, "root")
		}
		for i := 0; i < 15; i++ {
			id := fmt.Sprintf("e-%d", i)
			fake.addIssue(id)
			fake.addEdge("root", id)
		}

		_, err := loadGraphSubgraph(context.Background(), fake, "root", 20, "--max-rows")
		requireGraphCapError(t, err, 21, 20, "--max-rows")
	})

	t.Run("SourceAttributionPassesThrough", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.chain("s", 10)

		_, err := loadGraphSubgraph(context.Background(), fake, "s-0", 3, "BEADS_MAX_ROWS")
		requireGraphCapError(t, err, 4, 3, "BEADS_MAX_ROWS")
	})

	t.Run("ExactCapAccepted", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.chain("b", 20)

		subgraph, err := loadGraphSubgraph(context.Background(), fake, "b-0", 20, "--max-rows")
		if err != nil {
			t.Fatalf("component of exactly cap nodes rejected: %v", err)
		}
		if len(subgraph.Issues) != 20 {
			t.Fatalf("Issues = %d, want 20", len(subgraph.Issues))
		}
		if len(subgraph.Dependencies) != 19 {
			t.Fatalf("Dependencies = %d, want 19 (one per chain edge)", len(subgraph.Dependencies))
		}
		if fake.getDependencyRecordsCalls != 20 {
			t.Fatalf("GetDependencyRecords calls = %d, want 20 (one per accepted node)", fake.getDependencyRecordsCalls)
		}
	})

	t.Run("CapDisabledMatchesCappedResult", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.chain("u", 20)

		capped, err := loadGraphSubgraph(context.Background(), fake, "u-0", 20, "--max-rows")
		if err != nil {
			t.Fatalf("cap equal to component size: %v", err)
		}
		uncapped, err := loadGraphSubgraph(context.Background(), fake, "u-0", 0, "")
		if err != nil {
			t.Fatalf("cap disabled: %v", err)
		}
		if got, want := graphCapIssueIDs(capped), graphCapIssueIDs(uncapped); !slicesEqual(got, want) {
			t.Fatalf("capped Issues = %v, want uncapped %v", got, want)
		}
		if got, want := graphCapDepPairs(capped), graphCapDepPairs(uncapped); !slicesEqual(got, want) {
			t.Fatalf("capped Dependencies = %v, want uncapped %v", got, want)
		}
	})

	t.Run("OffByOneCapRejects", func(t *testing.T) {
		fake := newCountingGraphStore()
		fake.chain("o", 20)

		_, err := loadGraphSubgraph(context.Background(), fake, "o-0", 19, "--max-rows")
		requireGraphCapError(t, err, 20, 19, "--max-rows")
	})

	// externalFixture builds a two-node chain (x-0 depends on x-1) whose tail
	// also depends on external:proj:ext-1, resolvable through the fake.
	externalFixture := func(t *testing.T) *countingGraphStore {
		t.Helper()
		fake := newCountingGraphStore()
		fake.chain("x", 2)
		fake.addIssue("ext-1")
		fake.records["x-1"] = append(fake.records["x-1"], &types.Dependency{
			IssueID:     "x-1",
			DependsOnID: "external:proj:ext-1",
			Type:        types.DepBlocks,
		})
		// External resolution reads the package `store` global, not the
		// loader's s parameter — install the fake there for the subtest.
		orig := store
		t.Cleanup(func() { store = orig })
		store = fake
		return fake
	}

	t.Run("ExternalTargetOverCap", func(t *testing.T) {
		fake := externalFixture(t)

		// The local walk fits the cap of 2 (x-0, x-1); the resolved
		// external: target is the node that pushes past it.
		subgraph, err := loadGraphSubgraph(context.Background(), fake, "x-0", 2, "--max-rows")
		requireGraphCapError(t, err, 3, 2, "--max-rows")
		if subgraph != nil {
			t.Fatalf("subgraph = %d issues, want nil on cap rejection", len(subgraph.Issues))
		}
	})

	t.Run("ExternalTargetAtCapAccepted", func(t *testing.T) {
		fake := externalFixture(t)

		subgraph, err := loadGraphSubgraph(context.Background(), fake, "x-0", 3, "--max-rows")
		if err != nil {
			t.Fatalf("component incl. resolved external target within cap rejected: %v", err)
		}
		if _, ok := subgraph.IssueMap["ext-1"]; !ok {
			t.Fatalf("resolved external target ext-1 missing from Issues: %v", graphCapIssueIDs(subgraph))
		}
		var rewritten bool
		for _, pair := range graphCapDepPairs(subgraph) {
			if pair == "x-1->ext-1" {
				rewritten = true
			}
		}
		if !rewritten {
			t.Fatalf("external:proj:ext-1 dependency not rewritten to the resolved ID: %v", graphCapDepPairs(subgraph))
		}
	})
}

// graphCapIssueIDs renders a subgraph's issue IDs in walk order.
func graphCapIssueIDs(subgraph *TemplateSubgraph) []string {
	out := make([]string, len(subgraph.Issues))
	for i, issue := range subgraph.Issues {
		out[i] = issue.ID
	}
	return out
}

// graphCapDepPairs renders a subgraph's dependencies as issueID->dependsOnID.
func graphCapDepPairs(subgraph *TemplateSubgraph) []string {
	out := make([]string, len(subgraph.Dependencies))
	for i, dep := range subgraph.Dependencies {
		out[i] = dep.IssueID + "->" + dep.DependsOnID
	}
	return out
}
