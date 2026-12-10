package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// cascadeAgeReader is a minimal molReader covering only the calls
// findAbandonedWisps makes. The embedded nil interface makes any other call
// panic loudly rather than return a silent zero value.
type cascadeAgeReader struct {
	molReader
	issues   []*types.Issue
	children map[string]bool
	fetchErr error
}

func (r *cascadeAgeReader) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return r.issues, nil
}

func (r *cascadeAgeReader) GetBlockedIssues(context.Context, types.WorkFilter) ([]*types.BlockedIssue, error) {
	return nil, nil
}

func (r *cascadeAgeReader) GetCustomStatusesDetailed(context.Context) ([]types.CustomStatus, error) {
	return nil, nil
}

func (r *cascadeAgeReader) IsInfraTypeCtx(context.Context, types.IssueType) bool { return false }

func (r *cascadeAgeReader) FindWispDependentsRecursive(context.Context, []string) (map[string]bool, error) {
	return r.children, nil
}

func (r *cascadeAgeReader) GetIssuesByIDs(_ context.Context, ids []string) ([]*types.Issue, error) {
	if r.fetchErr != nil {
		return nil, r.fetchErr
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	var out []*types.Issue
	for _, issue := range r.issues {
		if want[issue.ID] {
			out = append(out, issue)
		}
	}
	return out, nil
}

// TestWispGCCascadeRespectsAge is the regression test for hq-k27y.
//
// `bd mol wisp gc --age` selected abandoned parents by age and then pulled in
// their transitive wisp dependents with no age test at all. A step created
// seconds ago was therefore destroyed because something it depended on was old.
//
// The consequence was not a stray bead: a patrol molecule slung moments earlier
// went down with all nine of its steps — 43 beads in one run — and the agent's
// hook emptied instantly. Two rigs of three were hit; the third survived only
// because a stop order reached it first.
//
// It also made the flag misleading in a way that punishes the obvious reaction:
// raising --age does not make the command safer, because the child's own age is
// never consulted. That is asserted separately below.
//
// GH#4430 already protects a step that has been picked up (in_progress/blocked/
// hooked map to CategoryWIP). A freshly created step is still `open`, and open
// maps to CategoryActive, which that guard deliberately does not protect — so
// the fresh-child path stayed open until this check.
func TestWispGCCascadeRespectsAge(t *testing.T) {
	now := time.Now()
	const threshold = time.Hour

	staleParent := &types.Issue{
		ID:        "gc-stale-parent",
		Status:    types.StatusOpen,
		UpdatedAt: now.Add(-24 * time.Hour),
	}
	// The molecule the patrol is working right now: created seconds ago,
	// not yet picked up, so still open.
	freshChild := &types.Issue{
		ID:        "gc-fresh-child",
		Status:    types.StatusOpen,
		UpdatedAt: now.Add(-2 * time.Second),
	}
	// A child that really is abandoned must still be collected — the cascade
	// exists for a reason and the fix must not disable it. It is closed so
	// that only the cascade can reach it: without --all the parent scan passes
	// over closed wisps, so an open stale child would be collected even with
	// the cascade switched off.
	staleChild := &types.Issue{
		ID:        "gc-stale-child",
		Status:    types.StatusClosed,
		UpdatedAt: now.Add(-48 * time.Hour),
	}

	r := &cascadeAgeReader{
		issues:   []*types.Issue{staleParent, freshChild, staleChild},
		children: map[string]bool{"gc-fresh-child": true, "gc-stale-child": true},
	}

	got, _, err := findAbandonedWisps(context.Background(), r, false, threshold, nil, workapi.ProtectedLabels{})
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}

	collected := make(map[string]bool, len(got))
	for _, issue := range got {
		collected[issue.ID] = true
	}

	if collected["gc-fresh-child"] {
		t.Errorf("fresh child %q was collected: a wisp updated %v ago must survive --age %v regardless of its parent's age (hq-k27y); collected=%v",
			freshChild.ID, now.Sub(freshChild.UpdatedAt), threshold, collected)
	}
	if !collected["gc-stale-parent"] {
		t.Errorf("stale parent %q must still be collected; collected=%v", staleParent.ID, collected)
	}
	if !collected["gc-stale-child"] {
		t.Errorf("stale child %q must still be collected — the cascade must keep working for genuinely abandoned children; collected=%v", staleChild.ID, collected)
	}
}

// TestWispGCRaisingAgeDoesNotSaveFreshChild pins the property that made the
// defect worse than it looked: before the fix, no value of --age protected a
// fresh child, so the natural mitigation ("use a bigger threshold") did
// nothing. After the fix a larger threshold is strictly more protective.
func TestWispGCRaisingAgeDoesNotSaveFreshChild(t *testing.T) {
	now := time.Now()

	for _, threshold := range []time.Duration{time.Hour, 24 * time.Hour, 720 * time.Hour} {
		parent := &types.Issue{
			ID:        "gc-ancient-parent",
			Status:    types.StatusOpen,
			UpdatedAt: now.Add(-2 * threshold),
		}
		child := &types.Issue{
			ID:        "gc-newborn",
			Status:    types.StatusOpen,
			UpdatedAt: now.Add(-time.Second),
		}
		r := &cascadeAgeReader{
			issues:   []*types.Issue{parent, child},
			children: map[string]bool{"gc-newborn": true},
		}

		got, _, err := findAbandonedWisps(context.Background(), r, false, threshold, nil, workapi.ProtectedLabels{})
		if err != nil {
			t.Fatalf("findAbandonedWisps(--age %v): %v", threshold, err)
		}
		for _, issue := range got {
			if issue.ID == "gc-newborn" {
				t.Errorf("--age %v still collected a wisp created 1s ago; the threshold must apply to cascade children", threshold)
			}
		}
	}
}

// TestWispGCCascadeChildAgesAtStoragePrecision holds cascade children to the
// parents' age predicate, wispIsAbandoned, at Dolt's DATETIME(0) precision
// (#7236). A step closed at 12:00:00.7 is stored as 12:00:01, so a gc at
// 12:00:00.9 reads it 100ms in the future. --age 0s must still collect it with
// its stale parent; the raw now.Sub(updated_at) <= threshold skip that #7236
// replaced for parents reads -100ms and misses it, orphaning the step once its
// parent is deleted. --age 1h must spare it at that instant and collect it two
// hours later.
//
// The step is closed because under --age 0s the parent scan already collects
// every wisp it sees that is not closed, protected or an infra type, so only a
// wisp the scan passes over, such as a closed step without --all, reaches the
// cascade's own age check.
func TestWispGCCascadeChildAgesAtStoragePrecision(t *testing.T) {
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	parent := &types.Issue{
		ID:        "gc-stale-parent",
		Status:    types.StatusOpen,
		UpdatedAt: base.Add(-24 * time.Hour),
	}
	step := &types.Issue{
		ID:        "gc-closed-step",
		Status:    types.StatusClosed,
		UpdatedAt: base.Add(700 * time.Millisecond).Round(time.Second), // 12:00:01
	}
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })

	for _, tc := range []struct {
		now       time.Time
		threshold time.Duration
		wantStep  bool
	}{
		{base.Add(900 * time.Millisecond), 0, true},
		{base.Add(900 * time.Millisecond), time.Hour, false},
		{base.Add(2 * time.Hour), time.Hour, true},
	} {
		wispGCNow = func() time.Time { return tc.now }
		r := &cascadeAgeReader{
			issues:   []*types.Issue{parent, step},
			children: map[string]bool{step.ID: true},
		}
		got, _, err := findAbandonedWisps(context.Background(), r, false, tc.threshold, nil, workapi.ProtectedLabels{})
		if err != nil {
			t.Fatalf("findAbandonedWisps(--age %s): %v", tc.threshold, err)
		}
		collected := make(map[string]bool, len(got))
		for _, issue := range got {
			collected[issue.ID] = true
		}
		if !collected[parent.ID] {
			t.Errorf("findAbandonedWisps(--age %s) at %s: stale parent %q not collected; collected=%v",
				tc.threshold, tc.now.Format("15:04:05.000"), parent.ID, collected)
		}
		if collected[step.ID] != tc.wantStep {
			t.Errorf("findAbandonedWisps(--age %s) at %s, closed step updated_at 12:00:01: collected=%v, want %v",
				tc.threshold, tc.now.Format("15:04:05.000"), collected[step.ID], tc.wantStep)
		}
	}
}

// TestWispGCCascadeSparesProtectedLabelledChildren is the cascade half of the
// labels.protected hold-back: a dependent carrying a protected label is spared
// when its abandoned parent is collected, while an unprotected dependent of
// the same age still goes with it. Both children are CLOSED, so only the
// cascade can reach them — the parent scan passes closed wisps over without
// --all. The label protects the child, never the parent: the parent is
// unlabeled and still collected, and the edge goes when it does.
func TestWispGCCascadeSparesProtectedLabelledChildren(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	wispGCNow = func() time.Time { return now }

	parent := &types.Issue{
		ID:        "gc-parent",
		Status:    types.StatusOpen,
		UpdatedAt: now.Add(-24 * time.Hour),
	}
	labeledChild := &types.Issue{
		ID:        "gc-labeled-child",
		Status:    types.StatusClosed,
		Labels:    []string{"gt:merge-request"},
		UpdatedAt: now.Add(-24 * time.Hour),
	}
	plainChild := &types.Issue{
		ID:        "gc-plain-child",
		Status:    types.StatusClosed,
		UpdatedAt: now.Add(-24 * time.Hour),
	}

	r := &cascadeAgeReader{
		issues:   []*types.Issue{parent, labeledChild, plainChild},
		children: map[string]bool{labeledChild.ID: true, plainChild.ID: true},
	}
	got, skipped, err := findAbandonedWisps(context.Background(), r, false, time.Hour, nil,
		workapi.ProtectedLabelsFromSetting(`["gt:merge-request"]`))
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	collected := make(map[string]bool, len(got))
	for _, issue := range got {
		collected[issue.ID] = true
	}
	if collected[labeledChild.ID] {
		t.Errorf("labeled child %q went down with its parent: a dependent carrying a labels.protected label is spared by the cascade; collected=%v",
			labeledChild.ID, collected)
	}
	if !collected[plainChild.ID] {
		t.Errorf("unlabeled child %q of the same age must still go with its parent; collected=%v", plainChild.ID, collected)
	}
	if !collected[parent.ID] {
		t.Errorf("unlabeled parent %q must still be collected; collected=%v", parent.ID, collected)
	}
	if skipped != 1 {
		t.Errorf("findAbandonedWisps reported %d protected-label skip(s), want 1 (the labeled child)", skipped)
	}
}

// TestWispGCCascadeWithoutTheSettingTakesTheLabeledChildToo is the unset
// inverse (AC-7): with labels.protected unset, the cascade deletes exactly
// what it deletes on main — the labeled dependent goes down with its parent —
// and reports no protected-label skip.
func TestWispGCCascadeWithoutTheSettingTakesTheLabeledChildToo(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	wispGCNow = func() time.Time { return now }

	parent := &types.Issue{
		ID:        "gc-parent",
		Status:    types.StatusOpen,
		UpdatedAt: now.Add(-24 * time.Hour),
	}
	labeledChild := &types.Issue{
		ID:        "gc-labeled-child",
		Status:    types.StatusClosed,
		Labels:    []string{"gt:merge-request"},
		UpdatedAt: now.Add(-24 * time.Hour),
	}

	r := &cascadeAgeReader{
		issues:   []*types.Issue{parent, labeledChild},
		children: map[string]bool{labeledChild.ID: true},
	}
	got, skipped, err := findAbandonedWisps(context.Background(), r, false, time.Hour, nil,
		workapi.ProtectedLabelsFromSetting(""))
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	collected := make(map[string]bool, len(got))
	for _, issue := range got {
		collected[issue.ID] = true
	}
	if !collected[labeledChild.ID] || !collected[parent.ID] {
		t.Errorf("collected = %v, want both the parent and its labeled dependent: an unset setting changes nothing", collected)
	}
	if skipped != 0 {
		t.Errorf("findAbandonedWisps reported %d protected-label skip(s), want 0 with the setting unset", skipped)
	}
}

// TestWispGCCascadeFetchErrorIsSurfaced pins the read-error contract of the
// cascade fetch: GetIssuesByIDs returns label read errors rather than
// dropping them (mol_port), and the scan reports the failure through its
// cascade error instead of silently expanding nothing — the children stay out
// of the batch, and the caller warns and proceeds with the parents it could
// read (PR #8747).
func TestWispGCCascadeFetchErrorIsSurfaced(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	wispGCNow = func() time.Time { return now }

	parent := &types.Issue{
		ID:        "gc-parent",
		Status:    types.StatusOpen,
		UpdatedAt: now.Add(-24 * time.Hour),
	}
	child := &types.Issue{
		ID:        "gc-child",
		Status:    types.StatusClosed,
		UpdatedAt: now.Add(-24 * time.Hour),
	}

	r := &cascadeAgeReader{
		issues:   []*types.Issue{parent, child},
		children: map[string]bool{child.ID: true},
		fetchErr: errors.New("label read failed"),
	}
	got, _, err := findAbandonedWisps(context.Background(), r, false, time.Hour, nil,
		workapi.ProtectedLabelsFromSetting(`["gt:merge-request"]`))
	if err == nil {
		t.Fatal("findAbandonedWisps swallowed the cascade fetch error; want it returned so the run warns that the cascade is incomplete")
	}
	if !strings.Contains(err.Error(), "label read failed") {
		t.Errorf("cascade error = %v, want it to carry the fetch error", err)
	}
	for _, issue := range got {
		if issue.ID == child.ID {
			t.Errorf("child %q joined the batch despite the fetch error: a row whose labels could not be read must not be deleted", child.ID)
		}
	}
}
