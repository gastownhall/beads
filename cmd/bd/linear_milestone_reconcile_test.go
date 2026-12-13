//go:build cgo && integration

package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/linear"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

// linearMilestoneReconcileFixture wires the mock Linear server, a disposable
// Dolt store and the --milestones pull hooks used by the milestone-parent
// reconcile tests (bd-rfjghy).
type linearMilestoneReconcileFixture struct {
	ctx      context.Context
	t        *testing.T
	store    *dolt.DoltStore
	mock     *mockLinearServer
	lt       *linear.Tracker
	warnings []string
}

func newLinearMilestoneReconcileFixture(t *testing.T) *linearMilestoneReconcileFixture {
	t.Helper()
	ctx := context.Background()
	teamID := "test-team-uuid"
	// linear.api_key is a secret, read from config.yaml or LINEAR_API_KEY and
	// never from the database (config.IsYamlOnlyKey).
	t.Setenv("LINEAR_API_KEY", "test-api-key")
	// The endpoint trust gate needs a workspace to key the pin on.
	setupEndpointTrustWorkspaceForTest(t)
	store, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)

	mock := newMockLinearServer(teamID, "MOCK")
	server := httptest.NewServer(mock)
	t.Cleanup(server.Close)
	// The store-config linear.api_endpoint is shared configuration; a private
	// source must confirm the endpoint before the key goes out.
	t.Setenv("LINEAR_API_ENDPOINT", server.URL)
	for k, v := range map[string]string{
		"linear.team_id":      teamID,
		"linear.api_endpoint": server.URL,
		"issue_prefix":        "bd",
	} {
		if err := store.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("SetConfig(%s): %v", k, err)
		}
	}

	lt := &linear.Tracker{}
	lt.SetTeamIDs([]string{teamID})
	if err := lt.Init(ctx, store); err != nil {
		t.Fatalf("Tracker.Init: %v", err)
	}
	return &linearMilestoneReconcileFixture{ctx: ctx, t: t, store: store, mock: mock, lt: lt}
}

// setIssue (re)writes one mock Linear issue. at is the row's UpdatedAt: an
// incremental pull only processes a changed row whose UpdatedAt moved past the
// previous pull's linear.last_sync (older rows fall to the engine's overlap
// guard before any hook runs), so changed rows pass time.Now().
func (f *linearMilestoneReconcileFixture) setIssue(uuid, identifier, title string, ms *linear.ProjectMilestone, at time.Time) {
	f.t.Helper()
	f.mock.mu.Lock()
	defer f.mock.mu.Unlock()
	f.mock.issues[uuid] = &linear.Issue{
		ID:               uuid,
		Identifier:       identifier,
		Title:            title,
		URL:              "https://linear.app/mock/issue/" + identifier,
		Priority:         2,
		State:            &linear.State{ID: "state-started", Name: "In Progress", Type: "started"},
		Description:      "reconcile fixture",
		ProjectMilestone: ms,
		CreatedAt:        at.Add(-time.Hour).Format(time.RFC3339),
		UpdatedAt:        at.Format(time.RFC3339),
	}
}

// pull runs one full pull with the --milestones hooks and a warning
// collector. The hooks get tracker.NewStore(store) — the same adapted seam
// trackerStoreForCommand hands them in direct mode, where the ParentSwapper
// capability lives.
func (f *linearMilestoneReconcileFixture) pull(opts tracker.SyncOptions) *tracker.SyncResult {
	f.t.Helper()
	return f.pullWithHooks(opts, linearPullHookOptions{Milestones: true, Actor: "test-actor"})
}

// pullWithHooks runs one pull with explicit hook options (a warning
// collector is attached when the caller passes none).
func (f *linearMilestoneReconcileFixture) pullWithHooks(opts tracker.SyncOptions, hookOpts linearPullHookOptions) *tracker.SyncResult {
	f.t.Helper()
	if hookOpts.Warn == nil {
		hookOpts.Warn = func(msg string) { f.warnings = append(f.warnings, msg) }
	}
	eng := tracker.NewEngine(f.lt, f.store, "test-actor")
	eng.PullHooks = buildLinearPullHooksForStore(f.ctx, tracker.NewStore(f.store), hookOpts)
	result, err := eng.Sync(f.ctx, opts)
	if err != nil {
		f.t.Fatalf("pull: %v", err)
	}
	return result
}

// createPlainEpic inserts a local epic with no Linear milestone identity.
func (f *linearMilestoneReconcileFixture) createPlainEpic(id, title string) *types.Issue {
	f.t.Helper()
	epic := &types.Issue{ID: id, Title: title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeEpic}
	if err := f.store.CreateIssue(f.ctx, epic, "test-actor"); err != nil {
		f.t.Fatalf("CreateIssue(%s): %v", id, err)
	}
	return epic
}

func (f *linearMilestoneReconcileFixture) issueByRef(ref string) *types.Issue {
	f.t.Helper()
	issue, err := f.store.GetIssueByExternalRef(f.ctx, ref)
	if err != nil {
		f.t.Fatalf("GetIssueByExternalRef(%s): %v", ref, err)
	}
	return issue
}

// dependencyRows renders the issue's outgoing dependency rows — including
// each row's surrogate id, type, creator and creation stamp — for no-write
// comparisons. A delete-and-re-add of the same edge would change the stamp
// and show up here.
func (f *linearMilestoneReconcileFixture) dependencyRows(issueID string) []string {
	f.t.Helper()
	deps, err := f.store.GetDependencyRecords(f.ctx, issueID)
	if err != nil {
		f.t.Fatalf("GetDependencyRecords(%s): %v", issueID, err)
	}
	rows := make([]string, 0, len(deps))
	for _, d := range deps {
		rows = append(rows, fmt.Sprintf("%s|%s|%s|%s", d.DependsOnID, d.Type, d.CreatedBy, d.CreatedAt.Format(time.RFC3339Nano)))
	}
	sort.Strings(rows)
	return rows
}

// parentIDs returns the sorted bead IDs of the issue's parent-child edge
// targets, whatever kind of issue the parent is.
func (f *linearMilestoneReconcileFixture) parentIDs(issueID string) []string {
	f.t.Helper()
	deps, err := f.store.GetDependenciesWithMetadata(f.ctx, issueID)
	if err != nil {
		f.t.Fatalf("GetDependenciesWithMetadata(%s): %v", issueID, err)
	}
	var out []string
	for _, d := range deps {
		if d.DependencyType == types.DepParentChild {
			out = append(out, d.ID)
		}
	}
	sort.Strings(out)
	return out
}

// milestoneParentIDs returns the sorted bead IDs of the issue's parent-child
// edges whose target is a Linear milestone epic.
func (f *linearMilestoneReconcileFixture) milestoneParentIDs(issueID string) []string {
	f.t.Helper()
	deps, err := f.store.GetDependenciesWithMetadata(f.ctx, issueID)
	if err != nil {
		f.t.Fatalf("GetDependenciesWithMetadata(%s): %v", issueID, err)
	}
	var out []string
	for _, d := range deps {
		if d.DependencyType != types.DepParentChild {
			continue
		}
		issue := d.Issue
		if isLinearMilestoneIssue(&issue) {
			out = append(out, d.ID)
		}
	}
	sort.Strings(out)
	return out
}

func (f *linearMilestoneReconcileFixture) addDependency(from, to string, depType types.DependencyType) {
	f.t.Helper()
	if err := f.store.AddDependency(f.ctx, &types.Dependency{IssueID: from, DependsOnID: to, Type: depType}, "test-actor"); err != nil {
		f.t.Fatalf("AddDependency(%s -> %s, %s): %v", from, to, depType, err)
	}
}

func (f *linearMilestoneReconcileFixture) removeDependency(from, to string) {
	f.t.Helper()
	if err := f.store.RemoveDependency(f.ctx, from, to, "test-actor"); err != nil {
		f.t.Fatalf("RemoveDependency(%s -> %s): %v", from, to, err)
	}
}

func assertStringSlicesEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", label, got, want)
		}
	}
}

// TestLinearPullMilestoneMoveReplacesOldEpic (AC-1): a --milestones pull that
// finds an issue moved to another Linear milestone leaves exactly the new
// milestone epic as its imported milestone parent.
func TestLinearPullMilestoneMoveReplacesOldEpic(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	m2 := &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	f.setIssue("uuid-1", "MOCK-1", "v1", m1, time.Now().UTC().Add(-time.Hour))
	f.pull(tracker.SyncOptions{Pull: true})
	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})

	// A hand-added parent-child edge to a plain local epic must survive the
	// reconcile.
	plain := f.createPlainEpic("bd-plain-epic", "Plain epic")
	f.addDependency(child.ID, plain.ID, types.DepParentChild)

	// Move MOCK-1 to milestone M2. The bumped UpdatedAt is past the previous
	// pull's linear.last_sync so the pull processes the row.
	f.setIssue("uuid-1", "MOCK-1", "v2", m2, time.Now().UTC().Add(10*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})

	e2 := f.issueByRef(linearMilestoneExternalRef("milestone-2"))
	assertStringSlicesEqual(t, "milestone parents after move", f.milestoneParentIDs(child.ID), []string{e2.ID})
	assertStringSlicesEqual(t, "all parents after move", f.parentIDs(child.ID), []string{e2.ID, plain.ID})
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v2" {
		t.Fatalf("title after move = %+v (%v), want %q", issue, err, "v2")
	}
}

// TestLinearPullMilestoneUnassignRemovesEpic (AC-2): a --milestones pull that
// finds an issue with no Linear milestone removes its imported milestone
// parent, keeps unrelated parents, and leaves the milestone epic row itself
// in place (only the edge goes).
func TestLinearPullMilestoneUnassignRemovesEpic(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	f.setIssue("uuid-1", "MOCK-1", "v1", m1, time.Now().UTC().Add(-time.Hour))
	f.pull(tracker.SyncOptions{Pull: true})
	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})

	plain := f.createPlainEpic("bd-plain-epic", "Plain epic")
	f.addDependency(child.ID, plain.ID, types.DepParentChild)

	// Unassign MOCK-1. The bumped UpdatedAt is past the previous pull's
	// linear.last_sync so the pull processes the row.
	f.setIssue("uuid-1", "MOCK-1", "v2", nil, time.Now().UTC().Add(10*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})

	assertStringSlicesEqual(t, "milestone parents after unassign", f.milestoneParentIDs(child.ID), nil)
	assertStringSlicesEqual(t, "all parents after unassign", f.parentIDs(child.ID), []string{plain.ID})
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v2" {
		t.Fatalf("title after unassign = %+v (%v), want %q", issue, err, "v2")
	}
	// The epic row survives; only the stale edge was removed.
	epic, err := f.store.GetIssue(f.ctx, e1.ID)
	if err != nil {
		t.Fatalf("milestone epic %s was deleted: %v", e1.ID, err)
	}
	if epic.IssueType != types.TypeEpic {
		t.Fatalf("milestone epic type = %q, want %q", epic.IssueType, types.TypeEpic)
	}
}

// TestLinearPullMilestoneParentAlreadyMatchingWritesNothing (AC-3): when
// Linear still reports the same milestone, the pull leaves the imported
// parent edge exactly as it is — no delete-and-re-add, so the row keeps its
// surrogate id, creator and creation stamp. This test is a pin: the base
// append-only hook also leaves the row alone (the duplicate append is
// filtered), and it guards the reconcile against rewriting matching edges.
func TestLinearPullMilestoneParentAlreadyMatchingWritesNothing(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	f.setIssue("uuid-1", "MOCK-1", "v1", m1, time.Now().UTC().Add(-time.Hour))
	f.pull(tracker.SyncOptions{Pull: true})
	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})
	before := f.dependencyRows(child.ID)

	// Same milestone, changed title: the row is processed but its imported
	// parent already matches.
	f.setIssue("uuid-1", "MOCK-1", "v2", m1, time.Now().UTC().Add(10*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})

	assertStringSlicesEqual(t, "dependency rows after matching pull", f.dependencyRows(child.ID), before)
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v2" {
		t.Fatalf("title after matching pull = %+v (%v), want %q", issue, err, "v2")
	}
}

// TestLinearPullMilestoneReconcileKeepsNonMilestoneParents (AC-4): the
// reconcile only owns parent-child edges whose target is a Linear milestone
// epic. A hand-added parent edge to a plain local epic survives a milestone
// move and a milestone clear; a hand-added edge to a DIFFERENT milestone epic
// counts as an imported parent and is replaced with the milestone Linear
// reports.
func TestLinearPullMilestoneReconcileKeepsNonMilestoneParents(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	m2 := &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
	m3 := &linear.ProjectMilestone{ID: "milestone-3", Name: "M3"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	first := time.Now().UTC().Add(-time.Hour)
	f.setIssue("uuid-1", "MOCK-1", "v1", m1, first)
	// A second issue in M3 ensures milestone epic E3 exists locally.
	f.setIssue("uuid-3", "MOCK-3", "m3 issue", m3, first)
	f.pull(tracker.SyncOptions{Pull: true})

	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	e3 := f.issueByRef(linearMilestoneExternalRef("milestone-3"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})

	// Hand-added parents: a plain local epic and a link to another milestone
	// epic. The plain epic is not the pull's to manage; the E3 link is, by
	// milestone-epic identity.
	plain := f.createPlainEpic("bd-plain-epic", "Plain epic")
	f.addDependency(child.ID, plain.ID, types.DepParentChild)
	f.addDependency(child.ID, e3.ID, types.DepParentChild)

	// Move to M2.
	f.setIssue("uuid-1", "MOCK-1", "v2", m2, time.Now().UTC().Add(10*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})
	e2 := f.issueByRef(linearMilestoneExternalRef("milestone-2"))
	assertStringSlicesEqual(t, "milestone parents after move", f.milestoneParentIDs(child.ID), []string{e2.ID})
	assertStringSlicesEqual(t, "all parents after move", f.parentIDs(child.ID), []string{e2.ID, plain.ID})

	// Clear the milestone: only the plain epic remains.
	f.setIssue("uuid-1", "MOCK-1", "v3", nil, time.Now().UTC().Add(20*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})
	assertStringSlicesEqual(t, "milestone parents after clear", f.milestoneParentIDs(child.ID), nil)
	assertStringSlicesEqual(t, "all parents after clear", f.parentIDs(child.ID), []string{plain.ID})
}

// TestLinearPullMilestoneSwapConflictWarnsAndKeeps (AC-5): when the parent
// swap cannot complete — here the child already blocks the target milestone
// epic, so the pair cannot also carry a parent-child edge — the pull keeps
// the imported parents as they are (the swap is one transaction), warns once
// with the repair command, and still pulls the row's other fields.
func TestLinearPullMilestoneSwapConflictWarnsAndKeeps(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	m2 := &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	first := time.Now().UTC().Add(-time.Hour)
	f.setIssue("uuid-1", "MOCK-1", "v1", m1, first)
	// A second issue in M2 ensures milestone epic E2 exists locally before
	// the move, so a conflicting edge to it can be seeded.
	f.setIssue("uuid-3", "MOCK-3", "m2 issue", m2, first)
	f.pull(tracker.SyncOptions{Pull: true})

	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	e2 := f.issueByRef(linearMilestoneExternalRef("milestone-2"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})

	// The child blocks E2: the pair cannot carry both edge types, so the
	// swap's add fails and the whole swap rolls back.
	f.addDependency(child.ID, e2.ID, types.DepBlocks)

	f.setIssue("uuid-1", "MOCK-1", "v2", m2, time.Now().UTC().Add(10*time.Second))
	result := f.pull(tracker.SyncOptions{Pull: true})

	if !result.Success {
		t.Fatalf("pull result: %+v", result)
	}
	// MOCK-1 itself must not be among the skipped rows (MOCK-3, unchanged
	// since the first pull, legitimately overlap-skips); the title check
	// below is the proof it was processed.
	if len(f.warnings) != 1 {
		t.Fatalf("warnings = %d (%v), want exactly 1", len(f.warnings), f.warnings)
	}
	warning := f.warnings[0]
	for _, want := range []string{child.ID, "MOCK-1", e1.ID, "bd linear sync --pull --milestones --issues " + child.ID} {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning %q does not mention %q", warning, want)
		}
	}
	assertStringSlicesEqual(t, "milestone parents after failed swap", f.milestoneParentIDs(child.ID), []string{e1.ID})
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v2" {
		t.Fatalf("title after failed swap = %+v (%v), want %q (other fields still pull)", issue, err, "v2")
	}
	// The conflicting blocks edge is untouched.
	deps, err := f.store.GetDependenciesWithMetadata(f.ctx, child.ID)
	if err != nil {
		t.Fatalf("GetDependenciesWithMetadata(%s): %v", child.ID, err)
	}
	blocksKept := false
	for _, dep := range deps {
		if dep.ID == e2.ID && dep.DependencyType == types.DepBlocks {
			blocksKept = true
		}
	}
	if !blocksKept {
		t.Fatalf("blocks edge to %s was removed by the failed swap", e2.ID)
	}
}

// TestLinearPullMilestoneSelectivePullRepairs (AC-6): the repair path the
// failed-swap warning names works. After a failed swap keeps the stale
// parents, removing the conflicting edge and re-pulling just the one issue
// (bd linear sync --pull --milestones --issues <bead-id>) reconciles its
// parents: a selective pull goes through the same milestone hook, and its
// rows are not bulk-fetch rows, so the overlap guard cannot skip them.
func TestLinearPullMilestoneSelectivePullRepairs(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	m2 := &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	first := time.Now().UTC().Add(-time.Hour)
	f.setIssue("uuid-1", "MOCK-1", "v1", m1, first)
	f.setIssue("uuid-3", "MOCK-3", "m2 issue", m2, first)
	f.pull(tracker.SyncOptions{Pull: true})

	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	e2 := f.issueByRef(linearMilestoneExternalRef("milestone-2"))
	f.addDependency(child.ID, e2.ID, types.DepBlocks)

	f.setIssue("uuid-1", "MOCK-1", "v2", m2, time.Now().UTC().Add(10*time.Second))
	f.pull(tracker.SyncOptions{Pull: true})
	// Precondition: the swap failed and kept the stale parent.
	assertStringSlicesEqual(t, "milestone parents after failed swap", f.milestoneParentIDs(child.ID), []string{e1.ID})

	// Remove the conflicting edge and repair with a selective pull.
	f.removeDependency(child.ID, e2.ID)
	warningsBefore := len(f.warnings)
	result := f.pull(tracker.SyncOptions{Pull: true, IssueIDs: []string{child.ID}})
	if !result.Success {
		t.Fatalf("selective pull result: %+v", result)
	}
	assertStringSlicesEqual(t, "milestone parents after repair", f.milestoneParentIDs(child.ID), []string{e2.ID})
	assertStringSlicesEqual(t, "all parents after repair", f.parentIDs(child.ID), []string{e2.ID})
	if len(f.warnings) != warningsBefore {
		t.Fatalf("repair pull warnings = %v, want none", f.warnings[warningsBefore:])
	}
}

// assertNoIssueByRef fails when a local row exists for ref: a dry run must
// write nothing.
func (f *linearMilestoneReconcileFixture) assertNoIssueByRef(ref string) {
	f.t.Helper()
	if issue, err := f.store.GetIssueByExternalRef(f.ctx, ref); err == nil {
		f.t.Fatalf("issue for %s exists as %s; the dry run must write nothing", ref, issue.ID)
	}
}

// TestLinearPullMilestoneDryRunWritesNothing (AC-7): a dry-run pull writes
// nothing through the milestone hook — no milestone epic is ensured, no
// parent is swapped — for both dry-run surfaces (SyncOptions.DryRun and the
// hook options' own DryRun). Pin: the base hook had the same gate; the hook
// writes directly to the store (epic ensure, parent swap), so this guards
// those writes against leaking into previews.
func TestLinearPullMilestoneDryRunWritesNothing(t *testing.T) {
	f := newLinearMilestoneReconcileFixture(t)
	m1 := &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	m2 := &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
	ref := "https://linear.app/mock/issue/MOCK-1"

	f.setIssue("uuid-1", "MOCK-1", "v1", m1, time.Now().UTC().Add(-time.Hour))
	f.pull(tracker.SyncOptions{Pull: true})
	child := f.issueByRef(ref)
	e1 := f.issueByRef(linearMilestoneExternalRef("milestone-1"))
	assertStringSlicesEqual(t, "milestone parents after first pull", f.milestoneParentIDs(child.ID), []string{e1.ID})

	// Engine-level dry run: nothing at all is written — no v2 title, no E2
	// epic, no parent change.
	f.setIssue("uuid-1", "MOCK-1", "v2", m2, time.Now().UTC().Add(10*time.Second))
	if result := f.pull(tracker.SyncOptions{Pull: true, DryRun: true}); !result.Success {
		t.Fatalf("dry-run pull result: %+v", result)
	}
	f.assertNoIssueByRef(linearMilestoneExternalRef("milestone-2"))
	assertStringSlicesEqual(t, "milestone parents after dry run", f.milestoneParentIDs(child.ID), []string{e1.ID})
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v1" {
		t.Fatalf("title after dry run = %+v (%v), want %q", issue, err, "v1")
	}

	// Hook-level dry run on a live engine pull: the engine writes the row's
	// fields (title), the milestone reconcile still writes nothing.
	if result := f.pullWithHooks(tracker.SyncOptions{Pull: true}, linearPullHookOptions{Milestones: true, Actor: "test-actor", DryRun: true}); !result.Success {
		t.Fatalf("hook-dry pull result: %+v", result)
	}
	f.assertNoIssueByRef(linearMilestoneExternalRef("milestone-2"))
	assertStringSlicesEqual(t, "milestone parents after hook-dry pull", f.milestoneParentIDs(child.ID), []string{e1.ID})
	if issue, err := f.store.GetIssue(f.ctx, child.ID); err != nil || issue.Title != "v2" {
		t.Fatalf("title after hook-dry pull = %+v (%v), want %q", issue, err, "v2")
	}
}
