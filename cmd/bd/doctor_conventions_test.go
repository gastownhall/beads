//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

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
	blocked []*types.BlockedIssue
	edges   map[string][]*types.Dependency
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
	return &types.BlockedIssue{
		Issue: types.Issue{
			ID:     id,
			Title:  id,
			Status: st,
		},
		BlockedByCount: len(blockedBy),
		BlockedBy:      blockedBy,
	}
}

func TestConventionsShadowBlocked_GraphCases(t *testing.T) {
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
			wantMsg:    "no open descendants hidden by blocked parents",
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
			wantMsg:    "no open descendants hidden by blocked parents",
		},
		{
			name: "non_open_descendants_not_counted_as_hidden_from_ready",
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
			wantMsg:    "no open descendants hidden by blocked parents",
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
			wantMsg:    "1 blocked parent(s) hide 4 open descendant(s) from bd ready (bd-epic: 4)",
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
			wantMsg:    "1 blocked parent(s) hide 2 open descendant(s) from bd ready (bd-epic: 2)",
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
			wantMsg:    "3 blocked parent(s) hide 7 open descendant(s) from bd ready (bd-m: 3, bd-a: 2, bd-z: 2)",
			wantFix:    "bd blocked --parent bd-m",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origStore := store
			origCtx := rootCtx
			store = &fakeShadowBlockedStore{
				blocked: tc.blocked,
				edges:   tc.edges,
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

type conventionsJSONPayload struct {
	Path      string        `json:"path"`
	Checks    []doctorCheck `json:"checks"`
	OverallOK bool          `json:"overall_ok"`
}

func findConventionsCheck(t *testing.T, payload conventionsJSONPayload, name string) doctorCheck {
	t.Helper()
	for _, c := range payload.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q missing from conventions JSON: %+v", name, payload)
	return doctorCheck{}
}

func TestEmbeddedConventionsShadowBlocked(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "csb")

	runConventionsJSON := func() conventionsJSONPayload {
		t.Helper()
		stdout, stderr, err := runBDSplit(t, bd, dir, "doctor", "--check=conventions", "--json")
		if err != nil {
			t.Fatalf("bd doctor --check=conventions --json failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var payload conventionsJSONPayload
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("invalid JSON output: %v\nstdout:\n%s", err, stdout)
		}
		return payload
	}

	// (a) 0 shadow-blocked -> statusOK (even when a standalone issue has a direct blocker).
	blocker1 := bdCreateSilent(t, bd, dir, "Upstream blocker", "--type", "task")
	standalone := bdCreateSilent(t, bd, dir, "Directly blocked task", "--type", "task")
	bdCommand(t, bd, dir, "dep", "add", standalone, blocker1)

	cleanPayload := runConventionsJSON()
	cleanCheck := findConventionsCheck(t, cleanPayload, "conventions.shadow_blocked")
	if cleanCheck.Status != statusOK {
		t.Fatalf("clean check status = %q, want %q: %+v", cleanCheck.Status, statusOK, cleanCheck)
	}

	// (b) & (c) Blocked epic with 3 unblocked open children + 1 open grandchild,
	// plus a 4th child carrying its own direct open blocker (must not count as shadow-only).
	epicA := bdCreateSilent(t, bd, dir, "Blocked epic A", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicA, blocker1)

	c1 := bdCreateSilent(t, bd, dir, "Open child 1", "--type", "task", "--parent", epicA)
	_ = bdCreateSilent(t, bd, dir, "Open child 2", "--type", "task", "--parent", epicA)
	_ = bdCreateSilent(t, bd, dir, "Open child 3", "--type", "task", "--parent", epicA)
	_ = bdCreateSilent(t, bd, dir, "Open grandchild 1.1", "--type", "task", "--parent", c1)

	blocker2 := bdCreateSilent(t, bd, dir, "Child-specific blocker", "--type", "task")
	c4Direct := bdCreateSilent(t, bd, dir, "Directly blocked child 4", "--type", "task", "--parent", epicA)
	bdCommand(t, bd, dir, "dep", "add", c4Direct, blocker2)

	warnPayload := runConventionsJSON()
	if warnPayload.OverallOK {
		t.Errorf("overall_ok = true, want false when conventions.shadow_blocked warns")
	}
	warnCheck := findConventionsCheck(t, warnPayload, "conventions.shadow_blocked")
	if warnCheck.Status != statusWarning {
		t.Fatalf("status = %q, want %q: %+v", warnCheck.Status, statusWarning, warnCheck)
	}
	wantSingleMsg := fmt.Sprintf("1 blocked parent(s) hide 4 open descendant(s) from bd ready (%s: 4)", epicA)
	if warnCheck.Message != wantSingleMsg {
		t.Errorf("message = %q, want %q", warnCheck.Message, wantSingleMsg)
	}
	wantSingleFix := fmt.Sprintf("bd blocked --parent %s", epicA)
	if warnCheck.Fix != wantSingleFix {
		t.Errorf("fix = %q, want %q", warnCheck.Fix, wantSingleFix)
	}
	if warnCheck.Detail == "" {
		t.Error("detail is empty on warning")
	}

	humanOut, err := runBDCombined(t, bd, dir, "doctor", "--check=conventions")
	if err != nil {
		t.Fatalf("bd doctor --check=conventions failed: %v\n%s", err, humanOut)
	}
	if !strings.Contains(humanOut, "conventions.shadow_blocked") || !strings.Contains(humanOut, wantSingleMsg) {
		t.Errorf("human output missing shadow_blocked summary:\n%s", humanOut)
	}

	// (d) Deterministic ordering across multiple blocked parents (count desc, tie-break by ID asc).
	epicB := bdCreateSilent(t, bd, dir, "Blocked epic B (tie count 4)", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicB, blocker1)
	for i := 0; i < 4; i++ {
		_ = bdCreateSilent(t, bd, dir, fmt.Sprintf("Epic B child %d", i+1), "--type", "task", "--parent", epicB)
	}

	epicC := bdCreateSilent(t, bd, dir, "Blocked epic C (count 5)", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicC, blocker1)
	for i := 0; i < 5; i++ {
		_ = bdCreateSilent(t, bd, dir, fmt.Sprintf("Epic C child %d", i+1), "--type", "task", "--parent", epicC)
	}

	firstTie, secondTie := epicA, epicB
	if firstTie > secondTie {
		firstTie, secondTie = secondTie, firstTie
	}
	multiPayload := runConventionsJSON()
	multiCheck := findConventionsCheck(t, multiPayload, "conventions.shadow_blocked")
	wantMultiMsg := fmt.Sprintf("3 blocked parent(s) hide 13 open descendant(s) from bd ready (%s: 5, %s: 4, %s: 4)", epicC, firstTie, secondTie)
	if multiCheck.Message != wantMultiMsg {
		t.Errorf("multi-parent message = %q, want %q", multiCheck.Message, wantMultiMsg)
	}
	if wantFix := fmt.Sprintf("bd blocked --parent %s", epicC); multiCheck.Fix != wantFix {
		t.Errorf("multi-parent fix = %q, want %q", multiCheck.Fix, wantFix)
	}

	// Unblocking the parent epics restores conventions.shadow_blocked to statusOK
	// even though c4Direct remains directly blocked by blocker2.
	bdCommand(t, bd, dir, "close", blocker1)
	resolvedPayload := runConventionsJSON()
	resolvedCheck := findConventionsCheck(t, resolvedPayload, "conventions.shadow_blocked")
	if resolvedCheck.Status != statusOK {
		t.Errorf("status after unblocking parents = %q, want %q: %+v", resolvedCheck.Status, statusOK, resolvedCheck)
	}
}
