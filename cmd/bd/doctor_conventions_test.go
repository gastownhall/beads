package main

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func TestConventionsLint_NoStore(t *testing.T) {
	// Save and restore global store
	origStore := store
	store = nil
	defer func() { store = origStore }()

	checks, err := runConventionsLint()
	if err != nil {
		t.Fatalf("runConventionsLint: unexpected error: %v", err)
	}
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Status != statusWarning {
		t.Errorf("expected warning status, got %s", checks[0].Status)
	}
	if checks[0].Name != "conventions.lint" {
		t.Errorf("expected name conventions.lint, got %s", checks[0].Name)
	}
}

func TestConventionsStale_NoStore(t *testing.T) {
	origStore := store
	store = nil
	defer func() { store = origStore }()

	checks := runConventionsStale()
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Status != statusWarning {
		t.Errorf("expected warning status, got %s", checks[0].Status)
	}
	if checks[0].Name != "conventions.stale" {
		t.Errorf("expected name conventions.stale, got %s", checks[0].Name)
	}
}

func TestConventionsOrphans_NoGit(t *testing.T) {
	// In a temp dir with no git history, orphan check should succeed gracefully
	checks := runConventionsOrphans(t.TempDir())
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	// Should be OK (skipped) since there's no git repo
	if checks[0].Name != "conventions.orphans" {
		t.Errorf("expected name conventions.orphans, got %s", checks[0].Name)
	}
}

func TestConventionsShadowBlocked_NoStore(t *testing.T) {
	origStore := store
	store = nil
	defer func() { store = origStore }()

	checks := runConventionsShadowBlocked()
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Status != statusWarning {
		t.Errorf("expected warning status, got %s", checks[0].Status)
	}
	if checks[0].Name != "conventions.shadow_blocked" {
		t.Errorf("expected name conventions.shadow_blocked, got %s", checks[0].Name)
	}
}

type fakeShadowBlockedStore struct {
	storage.DoltStorage
	blocked        []*types.BlockedIssue
	edges          map[string][]*types.Dependency
	customStatuses []types.CustomStatus
}

func (f *fakeShadowBlockedStore) GetCustomStatusesDetailed(context.Context) ([]types.CustomStatus, error) {
	return f.customStatuses, nil
}

func (f *fakeShadowBlockedStore) BlockedLister() (issueops.BlockedLister, error) {
	return conventionsShadowBlockedLister{items: f.blocked}, nil
}

func (f *fakeShadowBlockedStore) EdgeReader() (issueops.EdgeReader, error) {
	return conventionsShadowEdgeReader{edges: f.edges}, nil
}

type conventionsShadowBlockedLister struct {
	items []*types.BlockedIssue
}

func (l conventionsShadowBlockedLister) ListBlocked(_ context.Context, _ issueops.BlockedRequest) (issueops.BlockedResult, error) {
	items := l.items
	if items == nil {
		items = []*types.BlockedIssue{}
	}
	return issueops.BlockedResult{Items: items}, nil
}

type conventionsShadowEdgeReader struct {
	edges map[string][]*types.Dependency
}

func (r conventionsShadowEdgeReader) ReadEdges(_ context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
	anchors := make([]issueops.AnchorEdges, 0, len(req.IDs))
	seen := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		deps := r.edges[id]
		if deps == nil {
			deps = []*types.Dependency{}
		}
		anchors = append(anchors, issueops.AnchorEdges{
			ID:    id,
			Edges: deps,
		})
	}
	return issueops.EdgeReadResult{Anchors: anchors}, nil
}

func blockedRow(id string, st types.Status, blockedBy ...string) *types.BlockedIssue {
	return blockedIssueRow(types.Issue{
		ID:        id,
		Title:     id,
		Status:    st,
		IssueType: types.TypeTask,
	}, blockedBy...)
}

func blockedIssueRow(issue types.Issue, blockedBy ...string) *types.BlockedIssue {
	if issue.Title == "" {
		issue.Title = issue.ID
	}
	if issue.IssueType == "" {
		issue.IssueType = types.TypeTask
	}
	return &types.BlockedIssue{
		Issue:          issue,
		BlockedByCount: len(blockedBy),
		BlockedBy:      blockedBy,
	}
}

func TestConventionsShadowBlocked_GraphCases(t *testing.T) {
	future := time.Now().Add(24 * time.Hour)
	past := time.Now().Add(-24 * time.Hour)
	customStatuses := []types.CustomStatus{
		{Name: "triage", Category: types.CategoryActive},
		{Name: "review", Category: types.CategoryWIP},
		{Name: "shipped", Category: types.CategoryDone},
		{Name: "parked", Category: types.CategoryFrozen},
		{Name: "legacy", Category: types.CategoryUnspecified},
	}

	tests := []struct {
		name       string
		blocked    []*types.BlockedIssue
		edges      map[string][]*types.Dependency
		wantStatus string
		wantMsg    string
		wantFix    string
	}{
		{
			name:       "zero_blocked_issues_is_ok",
			blocked:    nil,
			edges:      nil,
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "direct_blockers_only_is_ok",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-1", types.StatusOpen, "bd-b1"),
				blockedRow("bd-2", types.StatusOpen, "bd-b2"),
				blockedRow("bd-3", types.StatusOpen, "bd-b3"),
			},
			edges: map[string][]*types.Dependency{
				"bd-1": {{IssueID: "bd-1", DependsOnID: "bd-b1", Type: types.DepBlocks}},
				"bd-2": {{IssueID: "bd-2", DependsOnID: "bd-b2", Type: types.DepConditionalBlocks}},
				"bd-3": {{IssueID: "bd-3", DependsOnID: "bd-b3", Type: types.DepWaitsFor}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "non_open_built_in_statuses_in_progress_and_deferred_are_not_counted_per_gh5832",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-epic.1", types.StatusInProgress, "bd-epic"),
				blockedRow("bd-epic.2", types.StatusDeferred, "bd-epic"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.2": {{IssueID: "bd-epic.2", DependsOnID: "bd-epic", Type: types.DepParentChild}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "ready_ineligible_ephemeral_excluded_types_pinned_and_future_defer_are_not_counted",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedIssueRow(types.Issue{ID: "bd-wisp", Status: types.StatusOpen, Ephemeral: true}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-gate", Status: types.StatusOpen, IssueType: types.TypeGate}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-mol", Status: types.StatusOpen, IssueType: types.TypeMolecule}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-mr", Status: types.StatusOpen, IssueType: types.IssueType("merge-request")}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-rig", Status: types.StatusOpen, IssueType: types.IssueType("rig")}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-pinned", Status: types.StatusOpen, Pinned: true}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-future", Status: types.StatusOpen, DeferUntil: &future}, "bd-epic"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-wisp":   {{IssueID: "bd-wisp", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-gate":   {{IssueID: "bd-gate", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-mol":    {{IssueID: "bd-mol", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-mr":     {{IssueID: "bd-mr", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-rig":    {{IssueID: "bd-rig", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-pinned": {{IssueID: "bd-pinned", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-future": {{IssueID: "bd-future", DependsOnID: "bd-epic", Type: types.DepParentChild}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "past_defer_and_eligible_grandchild_under_ineligible_intermediate_are_counted",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedIssueRow(types.Issue{ID: "bd-mol", Status: types.StatusOpen, IssueType: types.TypeMolecule}, "bd-epic"),
				blockedIssueRow(types.Issue{ID: "bd-mol.1", Status: types.StatusOpen, DeferUntil: &past}, "bd-mol"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":  {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-mol":   {{IssueID: "bd-mol", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-mol.1": {{IssueID: "bd-mol.1", DependsOnID: "bd-mol", Type: types.DepParentChild}},
			},
			wantStatus: statusWarning,
			wantMsg:    "1 blocked parent(s) hide 1 descendant(s) from bd ready (bd-epic: 1)",
			wantFix:    "bd blocked --parent bd-epic",
		},
		{
			name: "active_category_custom_status_is_counted",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-epic.1", types.Status("triage"), "bd-epic"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
			},
			wantStatus: statusWarning,
			wantMsg:    "1 blocked parent(s) hide 1 descendant(s) from bd ready (bd-epic: 1)",
			wantFix:    "bd blocked --parent bd-epic",
		},
		{
			name: "non_active_category_custom_statuses_are_not_counted",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-epic.1", types.Status("review"), "bd-epic"),
				blockedRow("bd-epic.2", types.Status("shipped"), "bd-epic"),
				blockedRow("bd-epic.3", types.Status("parked"), "bd-epic"),
				blockedRow("bd-epic.4", types.Status("legacy"), "bd-epic"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.2": {{IssueID: "bd-epic.2", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.3": {{IssueID: "bd-epic.3", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.4": {{IssueID: "bd-epic.4", DependsOnID: "bd-epic", Type: types.DepParentChild}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "parent_that_is_not_blocked_is_not_named",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic.1", types.StatusOpen, "bd-epic"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "intermediate_parent_is_not_a_root_when_child_also_has_its_ancestor_as_parent",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-mid", types.StatusOpen, "bd-epic"),
				blockedRow("bd-leaf", types.StatusOpen, "bd-epic", "bd-mid"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic": {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-mid":  {{IssueID: "bd-mid", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-leaf": {
					{IssueID: "bd-leaf", DependsOnID: "bd-epic", Type: types.DepParentChild},
					{IssueID: "bd-leaf", DependsOnID: "bd-mid", Type: types.DepParentChild},
				},
			},
			wantStatus: statusWarning,
			wantMsg:    "1 blocked parent(s) hide 2 descendant(s) from bd ready (bd-epic: 2)",
			wantFix:    "bd blocked --parent bd-epic",
		},
		{
			name: "parent_cycle_without_a_root_is_ok",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-a", types.StatusOpen, "bd-b"),
				blockedRow("bd-b", types.StatusOpen, "bd-a"),
			},
			edges: map[string][]*types.Dependency{
				"bd-a": {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepParentChild}},
				"bd-b": {{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepParentChild}},
			},
			wantStatus: statusOK,
			wantMsg:    "no descendants hidden from bd ready by blocked parents",
		},
		{
			name: "blocked_epic_with_three_children_and_grandchild_and_closed_prior_blocker",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-epic.1", types.StatusOpen, "bd-epic"),
				blockedRow("bd-epic.2", types.StatusOpen, "bd-epic"),
				blockedRow("bd-epic.3", types.StatusOpen, "bd-epic"),
				blockedRow("bd-epic.1.1", types.StatusOpen, "bd-epic.1"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.2": {
					{IssueID: "bd-epic.2", DependsOnID: "bd-epic", Type: types.DepParentChild},
					{IssueID: "bd-epic.2", DependsOnID: "bd-already-closed", Type: types.DepBlocks},
				},
				"bd-epic.3":   {{IssueID: "bd-epic.3", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.1.1": {{IssueID: "bd-epic.1.1", DependsOnID: "bd-epic.1", Type: types.DepParentChild}},
			},
			wantStatus: statusWarning,
			wantMsg:    "1 blocked parent(s) hide 4 descendant(s) from bd ready (bd-epic: 4)",
			wantFix:    "bd blocked --parent bd-epic",
		},
		{
			name: "child_with_own_direct_open_blocker_is_excluded_from_shadow_count",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-epic", types.StatusOpen, "bd-blocker"),
				blockedRow("bd-epic.1", types.StatusOpen, "bd-epic"),
				blockedRow("bd-epic.2", types.StatusOpen, "bd-epic"),
				blockedRow("bd-epic.3", types.StatusOpen, "bd-direct-open"),
			},
			edges: map[string][]*types.Dependency{
				"bd-epic":   {{IssueID: "bd-epic", DependsOnID: "bd-blocker", Type: types.DepBlocks}},
				"bd-epic.1": {{IssueID: "bd-epic.1", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.2": {{IssueID: "bd-epic.2", DependsOnID: "bd-epic", Type: types.DepParentChild}},
				"bd-epic.3": {
					{IssueID: "bd-epic.3", DependsOnID: "bd-epic", Type: types.DepParentChild},
					{IssueID: "bd-epic.3", DependsOnID: "bd-direct-open", Type: types.DepBlocks},
				},
			},
			wantStatus: statusWarning,
			wantMsg:    "1 blocked parent(s) hide 2 descendant(s) from bd ready (bd-epic: 2)",
			wantFix:    "bd blocked --parent bd-epic",
		},
		{
			name: "deterministic_sort_by_count_desc_then_id_asc",
			blocked: []*types.BlockedIssue{
				blockedRow("bd-z", types.StatusOpen, "bd-b"),
				blockedRow("bd-z.1", types.StatusOpen, "bd-z"),
				blockedRow("bd-z.2", types.StatusOpen, "bd-z"),
				blockedRow("bd-a", types.StatusOpen, "bd-b"),
				blockedRow("bd-a.1", types.StatusOpen, "bd-a"),
				blockedRow("bd-a.2", types.StatusOpen, "bd-a"),
				blockedRow("bd-m", types.StatusOpen, "bd-b"),
				blockedRow("bd-m.1", types.StatusOpen, "bd-m"),
				blockedRow("bd-m.2", types.StatusOpen, "bd-m"),
				blockedRow("bd-m.3", types.StatusOpen, "bd-m"),
			},
			edges: map[string][]*types.Dependency{
				"bd-z":   {{IssueID: "bd-z", DependsOnID: "bd-b", Type: types.DepBlocks}},
				"bd-z.1": {{IssueID: "bd-z.1", DependsOnID: "bd-z", Type: types.DepParentChild}},
				"bd-z.2": {{IssueID: "bd-z.2", DependsOnID: "bd-z", Type: types.DepParentChild}},
				"bd-a":   {{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepBlocks}},
				"bd-a.1": {{IssueID: "bd-a.1", DependsOnID: "bd-a", Type: types.DepParentChild}},
				"bd-a.2": {{IssueID: "bd-a.2", DependsOnID: "bd-a", Type: types.DepParentChild}},
				"bd-m":   {{IssueID: "bd-m", DependsOnID: "bd-b", Type: types.DepBlocks}},
				"bd-m.1": {{IssueID: "bd-m.1", DependsOnID: "bd-m", Type: types.DepParentChild}},
				"bd-m.2": {{IssueID: "bd-m.2", DependsOnID: "bd-m", Type: types.DepParentChild}},
				"bd-m.3": {{IssueID: "bd-m.3", DependsOnID: "bd-m", Type: types.DepParentChild}},
			},
			wantStatus: statusWarning,
			wantMsg:    "3 blocked parent(s) hide 7 descendant(s) from bd ready (bd-m: 3, bd-a: 2, bd-z: 2)",
			wantFix:    "bd blocked --parent bd-m",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origStore := store
			origCtx := rootCtx
			store = &fakeShadowBlockedStore{
				blocked:        tc.blocked,
				edges:          tc.edges,
				customStatuses: customStatuses,
			}
			rootCtx = context.Background()
			t.Cleanup(func() {
				store = origStore
				rootCtx = origCtx
			})

			checks := runConventionsShadowBlocked()
			if len(checks) != 1 {
				t.Fatalf("expected 1 check, got %d", len(checks))
			}
			got := checks[0]
			if got.Name != "conventions.shadow_blocked" {
				t.Errorf("Name = %q, want conventions.shadow_blocked", got.Name)
			}
			if got.Category != "Conventions" {
				t.Errorf("Category = %q, want Conventions", got.Category)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q (Message: %q)", got.Status, tc.wantStatus, got.Message)
			}
			if got.Message != tc.wantMsg {
				t.Errorf("Message = %q, want %q", got.Message, tc.wantMsg)
			}
			if got.Fix != tc.wantFix {
				t.Errorf("Fix = %q, want %q", got.Fix, tc.wantFix)
			}
			if tc.wantStatus == statusWarning && got.Detail == "" {
				t.Error("expected non-empty Detail on warning")
			}
			if tc.wantStatus == statusOK && got.Detail != "" {
				t.Errorf("expected empty Detail on statusOK, got %q", got.Detail)
			}
		})
	}
}
