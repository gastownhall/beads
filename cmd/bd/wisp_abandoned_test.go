package main

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// TestWispIsAbandoned pins the #7236 fix: --age 0s (ageThreshold <= 0) must
// treat every wisp as abandoned regardless of its updatedAt, including a
// wisp whose stored updatedAt reads back AFTER now — the shape Dolt's
// DATETIME(0) half-up rounding on write produces for a wisp created in the
// second half of a wall-clock second (#7236). Before this fix, that case
// failed the strict now.Sub(updatedAt) > ageThreshold comparison because
// the difference is negative.
func TestWispIsAbandoned(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		updatedAt time.Time
		age       time.Duration
		want      bool
	}{
		{
			name:      "age 0s: a wisp updated exactly now is abandoned",
			updatedAt: now,
			age:       0,
			want:      true,
		},
		{
			name:      "age 0s: a wisp whose stored updatedAt rounded into the future is still abandoned",
			updatedAt: now.Add(500 * time.Millisecond),
			age:       0,
			want:      true,
		},
		{
			name:      "a negative age behaves like zero",
			updatedAt: now.Add(500 * time.Millisecond),
			age:       -time.Second,
			want:      true,
		},
		{
			name:      "positive age: a fresh wisp is not abandoned",
			updatedAt: now,
			age:       time.Hour,
			want:      false,
		},
		{
			name:      "positive age: a wisp past the threshold is abandoned",
			updatedAt: now.Add(-2 * time.Hour),
			age:       time.Hour,
			want:      true,
		},
		{
			name:      "positive age: exactly at the threshold is not abandoned (strict >, unchanged)",
			updatedAt: now.Add(-time.Hour),
			age:       time.Hour,
			want:      false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := wispIsAbandoned(now, tc.updatedAt, tc.age); got != tc.want {
				t.Errorf("wispIsAbandoned(%v, %v, %v) = %v, want %v", now, tc.updatedAt, tc.age, got, tc.want)
			}
		})
	}
}

// fixedWispsMolReader serves findAbandonedWisps a fixed set of wisps with
// nothing blocked, no custom statuses and no dependents. It embeds the
// molReader INTERFACE, so a read the age scan does not make today panics
// rather than quietly answering zero.
type fixedWispsMolReader struct {
	molReader
	wisps []*types.Issue
}

func (r fixedWispsMolReader) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return r.wisps, nil
}
func (fixedWispsMolReader) GetBlockedIssues(context.Context, types.WorkFilter) ([]*types.BlockedIssue, error) {
	return nil, nil
}
func (fixedWispsMolReader) GetCustomStatusesDetailed(context.Context) ([]types.CustomStatus, error) {
	return nil, nil
}
func (fixedWispsMolReader) IsInfraTypeCtx(context.Context, types.IssueType) bool { return false }
func (fixedWispsMolReader) FindWispDependentsRecursive(context.Context, []string) (map[string]bool, error) {
	return nil, nil
}

// TestFindAbandonedWispsAgesAtStoragePrecision pins the call site that
// TestWispIsAbandoned cannot see: findAbandonedWisps must decide age through
// wispIsAbandoned. A wisp written at 12:00:00.7 is stored as 12:00:01, and a
// gc at 12:00:00.9 with --age 0s must still reclaim it; the raw
// now.Sub(updated_at) > threshold that #7236 replaced reads -100ms and misses
// it. A one-hour threshold must leave the same wisp alone at that instant and
// reclaim it two hours later, so dropping the age check fails too. --age 1s
// at 12:00:01.5 must leave it alone: only half a second has passed since the
// stored second, so a positive threshold never credits idle time that has
// not elapsed.
func TestFindAbandonedWispsAgesAtStoragePrecision(t *testing.T) {
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	wisp := &types.Issue{
		ID:        "gc-idle",
		Status:    types.StatusOpen,
		IssueType: types.TypeTask,
		Ephemeral: true,
		UpdatedAt: base.Add(700 * time.Millisecond).Round(time.Second), // 12:00:01
	}
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })

	for _, tc := range []struct {
		now       time.Time
		threshold time.Duration
		want      int
	}{
		{base.Add(900 * time.Millisecond), 0, 1},
		{base.Add(900 * time.Millisecond), time.Hour, 0},
		{base.Add(2 * time.Hour), time.Hour, 1},
		{base.Add(1500 * time.Millisecond), time.Second, 0},
	} {
		wispGCNow = func() time.Time { return tc.now }
		got, err := findAbandonedWisps(context.Background(), fixedWispsMolReader{wisps: []*types.Issue{wisp}}, false, tc.threshold, nil)
		if err != nil {
			t.Fatalf("findAbandonedWisps(--age %s): %v", tc.threshold, err)
		}
		if len(got) != tc.want {
			t.Errorf("findAbandonedWisps(--age %s) at %s, updated_at 12:00:01: got %d wisps, want %d",
				tc.threshold, tc.now.Format("15:04:05.000"), len(got), tc.want)
		}
	}
}

// TestFindAbandonedWispsSkipsMRLabelledWisps pins the ga-g2o vector: an
// old open MR-labelled wisp must never become an abandoned deletion
// candidate — it is the durable queue record for an open merge request,
// and deleting it is unrecoverable (wisps are dolt_ignore).
func TestFindAbandonedWispsSkipsMRLabelledWisps(t *testing.T) {
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	old := base.Add(-2 * time.Hour)
	oldNow := wispGCNow
	wispGCNow = func() time.Time { return base }
	t.Cleanup(func() { wispGCNow = oldNow })

	mr := &types.Issue{ID: "mr-wisp", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true, UpdatedAt: old, Labels: []string{workapi.MRWispLabel}}
	plain := &types.Issue{ID: "plain-wisp", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true, UpdatedAt: old}

	got, err := findAbandonedWisps(context.Background(), fixedWispsMolReader{wisps: []*types.Issue{mr, plain}}, false, time.Hour, nil)
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	ids := make([]string, len(got))
	for i, issue := range got {
		ids[i] = issue.ID
	}
	if len(ids) != 1 || ids[0] != "plain-wisp" {
		t.Errorf("findAbandonedWisps: got %v, want only plain-wisp — the MR-labelled wisp is protected", ids)
	}
}

// mrCascadeMolReader extends fixedWispsMolReader with the two reads the
// cascade expansion makes: the dependent id set and the child issues it
// hydrates them into.
type mrCascadeMolReader struct {
	fixedWispsMolReader
	dependents map[string]bool
	children   []*types.Issue
}

func (r mrCascadeMolReader) FindWispDependentsRecursive(context.Context, []string) (map[string]bool, error) {
	return r.dependents, nil
}

func (r mrCascadeMolReader) GetIssuesByIDs(context.Context, []string) ([]*types.Issue, error) {
	return r.children, nil
}

// TestFindAbandonedWispsCascadeSkipsMRLabelledChildren pins the cascade
// leg of the same protection: cascade expansion must never pull an
// MR-labelled child into the deletion set, even when its parent is
// abandoned and the child is old enough on its own.
func TestFindAbandonedWispsCascadeSkipsMRLabelledChildren(t *testing.T) {
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	old := base.Add(-2 * time.Hour)
	oldNow := wispGCNow
	wispGCNow = func() time.Time { return base }
	t.Cleanup(func() { wispGCNow = oldNow })

	parent := &types.Issue{ID: "parent-wisp", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true, UpdatedAt: old}
	mrChild := &types.Issue{ID: "mr-child", Status: types.StatusClosed, IssueType: types.TypeTask, Ephemeral: true, UpdatedAt: old, Labels: []string{workapi.MRWispLabel}}
	plainChild := &types.Issue{ID: "plain-child", Status: types.StatusClosed, IssueType: types.TypeTask, Ephemeral: true, UpdatedAt: old}

	reader := mrCascadeMolReader{
		fixedWispsMolReader: fixedWispsMolReader{wisps: []*types.Issue{parent}},
		dependents:          map[string]bool{"mr-child": true, "plain-child": true},
		children:            []*types.Issue{mrChild, plainChild},
	}

	got, err := findAbandonedWisps(context.Background(), reader, false, time.Hour, nil)
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	ids := make(map[string]bool, len(got))
	for _, issue := range got {
		ids[issue.ID] = true
	}
	if len(ids) != 2 || !ids["parent-wisp"] || !ids["plain-child"] || ids["mr-child"] {
		t.Errorf("findAbandonedWisps cascade: got %v, want parent-wisp + plain-child — the MR-labelled child is protected", ids)
	}
}
