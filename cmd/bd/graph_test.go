package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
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

// countingGraphStore is an in-memory dependency graph for loadGraphSubgraph.
// It embeds the storage interface, so any method the loader must not reach
// panics. edges maps an issue to the IDs it depends on; an "external:" ID is
// a record only (GetDependencies never returns it), resolved through
// SearchIssues/GetIssue like a routed lookup that the local store answers.
type countingGraphStore struct {
	storage.DoltStorage
	issues map[string]*types.Issue
	edges  map[string][]string

	getDependents        int
	getDependencies      int
	getDependencyRecords int
}

func newCountingGraphStore() *countingGraphStore {
	return &countingGraphStore{issues: map[string]*types.Issue{}, edges: map[string][]string{}}
}

func (s *countingGraphStore) add(ids ...string) {
	for _, id := range ids {
		s.issues[id] = &types.Issue{ID: id, Title: "node " + id, Status: types.StatusOpen, IssueType: types.TypeTask}
	}
}

func (s *countingGraphStore) dep(from, to string) { s.edges[from] = append(s.edges[from], to) }

// chain adds n issues prefix0..prefix(n-1), each depending on the next.
func (s *countingGraphStore) chain(prefix string, n int) {
	for i := 0; i < n; i++ {
		s.add(fmt.Sprintf("%s%d", prefix, i))
		if i > 0 {
			s.dep(fmt.Sprintf("%s%d", prefix, i-1), fmt.Sprintf("%s%d", prefix, i))
		}
	}
}

func (s *countingGraphStore) copyIssue(id string) *types.Issue {
	issue, ok := s.issues[id]
	if !ok {
		return nil
	}
	c := *issue
	return &c
}

func (s *countingGraphStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	return s.copyIssue(id), nil
}

func (s *countingGraphStore) SearchIssues(_ context.Context, _ string, f types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range f.IDs {
		if issue := s.copyIssue(id); issue != nil {
			out = append(out, issue)
		}
	}
	return out, nil
}

func (s *countingGraphStore) GetDependents(_ context.Context, id string) ([]*types.Issue, error) {
	s.getDependents++
	var out []*types.Issue
	// Deterministic order: walk dependents by sorted ID.
	for _, from := range sortedEdgeSources(s.edges) {
		for _, to := range s.edges[from] {
			if to == id {
				out = append(out, s.copyIssue(from))
			}
		}
	}
	return out, nil
}

func (s *countingGraphStore) GetDependencies(_ context.Context, id string) ([]*types.Issue, error) {
	s.getDependencies++
	var out []*types.Issue
	for _, to := range s.edges[id] {
		if issue := s.copyIssue(to); issue != nil && !isExternalRef(to) {
			out = append(out, issue)
		}
	}
	return out, nil
}

// GetDependencyRecords returns fresh records on every call: the loader
// rewrites DependsOnID in place.
func (s *countingGraphStore) GetDependencyRecords(_ context.Context, id string) ([]*types.Dependency, error) {
	s.getDependencyRecords++
	var out []*types.Dependency
	for _, to := range s.edges[id] {
		out = append(out, &types.Dependency{IssueID: id, DependsOnID: to, Type: types.DepBlocks})
	}
	return out, nil
}

func isExternalRef(id string) bool { return strings.HasPrefix(id, "external:") }

func sortedEdgeSources(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func requireTooManyRows(t *testing.T, sub *TemplateSubgraph, err error, found, cap int, source string) {
	t.Helper()
	var capErr *issueops.ErrTooManyRows
	if !errors.As(err, &capErr) {
		t.Fatalf("err = %v, want *issueops.ErrTooManyRows", err)
	}
	if capErr.Found != found || capErr.Cap != cap || capErr.Source != source {
		t.Fatalf("ErrTooManyRows = {Found:%d Cap:%d Source:%q}, want {Found:%d Cap:%d Source:%q}",
			capErr.Found, capErr.Cap, capErr.Source, found, cap, source)
	}
	if sub != nil {
		t.Fatalf("subgraph = %+v, want nil on a rejected walk", sub)
	}
}

// TestLoadGraphSubgraphStopsAtMaxRows pins GH#8718: `bd graph <id>
// --max-rows N` stops the connected-component walk at the first node over
// the cap, instead of walking (and reading the dependency records of) the
// whole component before rejecting it.
func TestLoadGraphSubgraphStopsAtMaxRows(t *testing.T) {
	ctx := context.Background()

	t.Run("ChainOverCap", func(t *testing.T) {
		s := newCountingGraphStore()
		s.chain("c", 200)
		sub, err := loadGraphSubgraph(ctx, s, "c0", 20, "--max-rows")
		requireTooManyRows(t, sub, err, 21, 20, "--max-rows")
		if n := s.getDependents + s.getDependencies; n > 40 {
			t.Errorf("neighbor lookups = %d, want <= 40 (2 per node within the cap)", n)
		}
		if s.getDependencyRecords != 0 {
			t.Errorf("GetDependencyRecords calls = %d, want 0 on a rejected walk", s.getDependencyRecords)
		}
	})

	t.Run("StarOverCapStopsMidNeighborList", func(t *testing.T) {
		s := newCountingGraphStore()
		s.add("root")
		for i := 0; i < 200; i++ {
			id := fmt.Sprintf("leaf%03d", i)
			s.add(id)
			s.dep(id, "root")
		}
		sub, err := loadGraphSubgraph(ctx, s, "root", 20, "--max-rows")
		requireTooManyRows(t, sub, err, 21, 20, "--max-rows")
		if s.getDependents != 1 || s.getDependencies != 0 || s.getDependencyRecords != 0 {
			t.Errorf("calls = dependents %d, dependencies %d, records %d; want 1, 0, 0",
				s.getDependents, s.getDependencies, s.getDependencyRecords)
		}
	})

	t.Run("BothDirections", func(t *testing.T) {
		for _, tc := range []struct {
			name                 string
			upstream, downstream int
		}{
			{"DependentsOverflow", 30, 3},
			{"DependenciesOverflow", 3, 30},
			// Neither direction alone reaches the cap (root+7 = 8 nodes
			// each way); the two together (15 nodes) do.
			{"CombinedOverflow", 7, 7},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newCountingGraphStore()
				s.add("root")
				for i := 0; i < tc.upstream; i++ {
					id := fmt.Sprintf("up%02d", i)
					s.add(id)
					s.dep(id, "root")
				}
				for i := 0; i < tc.downstream; i++ {
					id := fmt.Sprintf("down%02d", i)
					s.add(id)
					s.dep("root", id)
				}
				sub, err := loadGraphSubgraph(ctx, s, "root", 10, "--max-rows")
				requireTooManyRows(t, sub, err, 11, 10, "--max-rows")
				if s.getDependencyRecords != 0 {
					t.Errorf("GetDependencyRecords calls = %d, want 0", s.getDependencyRecords)
				}
			})
		}
	})

	t.Run("SourceAttributionPassesThrough", func(t *testing.T) {
		s := newCountingGraphStore()
		s.chain("c", 10)
		sub, err := loadGraphSubgraph(ctx, s, "c0", 3, "BEADS_MAX_ROWS")
		requireTooManyRows(t, sub, err, 4, 3, "BEADS_MAX_ROWS")
	})
}

func graphSubgraphShape(sub *TemplateSubgraph) (issues, deps []string) {
	for _, issue := range sub.Issues {
		issues = append(issues, issue.ID)
	}
	for _, dep := range sub.Dependencies {
		deps = append(deps, dep.IssueID+"->"+dep.DependsOnID)
	}
	return issues, deps
}

// TestLoadGraphSubgraphMaxRowsBoundary pins that the cap changes nothing for a
// component that fits: a component of exactly N nodes is accepted under cap N
// with the same issues and dependencies as an uncapped walk, and cap N-1
// rejects it with Found N.
func TestLoadGraphSubgraphMaxRowsBoundary(t *testing.T) {
	ctx := context.Background()
	load := func(t *testing.T, maxRows int) (*TemplateSubgraph, *countingGraphStore, error) {
		t.Helper()
		s := newCountingGraphStore()
		s.chain("c", 20)
		sub, err := loadGraphSubgraph(ctx, s, "c0", maxRows, "--max-rows")
		return sub, s, err
	}

	uncapped, us, err := load(t, 0)
	if err != nil {
		t.Fatalf("cap 0 (disabled): %v", err)
	}
	atCap, as, err := load(t, 20)
	if err != nil {
		t.Fatalf("cap 20 over a 20-node component: %v, want accepted", err)
	}
	for name, got := range map[string]struct {
		sub *TemplateSubgraph
		s   *countingGraphStore
	}{"cap 0": {uncapped, us}, "cap 20": {atCap, as}} {
		if len(got.sub.Issues) != 20 || len(got.sub.Dependencies) != 19 {
			t.Errorf("%s: %d issues, %d dependencies; want 20, 19", name, len(got.sub.Issues), len(got.sub.Dependencies))
		}
		if got.s.getDependencyRecords != 20 {
			t.Errorf("%s: GetDependencyRecords calls = %d, want 20", name, got.s.getDependencyRecords)
		}
	}
	ui, ud := graphSubgraphShape(uncapped)
	ai, ad := graphSubgraphShape(atCap)
	if fmt.Sprint(ui) != fmt.Sprint(ai) || fmt.Sprint(ud) != fmt.Sprint(ad) {
		t.Errorf("cap 20 result differs from uncapped:\n issues %v vs %v\n deps %v vs %v", ai, ui, ad, ud)
	}

	sub, _, err := load(t, 19)
	requireTooManyRows(t, sub, err, 20, 19, "--max-rows")
}

// TestLoadGraphSubgraphMaxRowsCountsExternalTargets pins that resolved
// `external:` dependency targets count toward the cap, so a component whose
// walked nodes fit but whose external targets take it over is still rejected,
// as the old after-the-walk check rejected it.
func TestLoadGraphSubgraphMaxRowsCountsExternalTargets(t *testing.T) {
	ctx := context.Background()
	newStore := func(t *testing.T) *countingGraphStore {
		t.Helper()
		s := newCountingGraphStore()
		s.chain("e", 2)
		s.add("ext-1")
		s.dep("e1", "external:proj:ext-1")
		// External resolution reads the package store global, not the
		// loader's argument (graph.go resolveAndGetIssueWithRouting call).
		orig := store
		t.Cleanup(func() { store = orig })
		store = s
		return s
	}

	t.Run("ExternalTargetOverCap", func(t *testing.T) {
		s := newStore(t)
		sub, err := loadGraphSubgraph(ctx, s, "e0", 2, "--max-rows")
		requireTooManyRows(t, sub, err, 3, 2, "--max-rows")
	})

	t.Run("ExternalTargetWithinCap", func(t *testing.T) {
		s := newStore(t)
		sub, err := loadGraphSubgraph(ctx, s, "e0", 3, "--max-rows")
		if err != nil {
			t.Fatalf("cap 3 over 2 walked nodes + 1 external target: %v, want accepted", err)
		}
		if _, ok := sub.IssueMap["ext-1"]; !ok || len(sub.Issues) != 3 {
			t.Fatalf("issues = %v, want e0, e1 and the resolved ext-1", sub.Issues)
		}
		var rewritten bool
		for _, dep := range sub.Dependencies {
			if dep.IssueID == "e1" && dep.DependsOnID == "ext-1" {
				rewritten = true
			}
		}
		if !rewritten {
			t.Fatalf("dependencies = %v, want e1 -> ext-1 rewritten from external:proj:ext-1", sub.Dependencies)
		}
	})
}
