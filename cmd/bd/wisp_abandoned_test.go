package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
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
		got, _, err := findAbandonedWisps(context.Background(), fixedWispsMolReader{wisps: []*types.Issue{wisp}}, false, tc.threshold, nil, workapi.ProtectedLabels{})
		if err != nil {
			t.Fatalf("findAbandonedWisps(--age %s): %v", tc.threshold, err)
		}
		if len(got) != tc.want {
			t.Errorf("findAbandonedWisps(--age %s) at %s, updated_at 12:00:01: got %d wisps, want %d",
				tc.threshold, tc.now.Format("15:04:05.000"), len(got), tc.want)
		}
	}
}

// TestFindAbandonedWispsSkipsMergeRequestLabelledWisps is the ga-g2o
// reproduction, adopted for the labels.protected design: a wisp carrying
// gt:merge-request — the label gastown's rig setup names in the workspace's
// labels.protected — is held back from the abandoned scan, however old it is,
// and counted, while an unlabeled_tmp wisp of the same age is still collected.
// No flag of wisp gc releases the hold-back; the test pins the scan itself,
// which every route (direct and proxied-server) selects through.
func TestFindAbandonedWispsSkipsMergeRequestLabelledWisps(t *testing.T) {
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	wispGCNow = func() time.Time { return now }

	labeled := &types.Issue{
		ID:        "gc-mr",
		Status:    types.StatusOpen,
		IssueType: types.TypeTask,
		Ephemeral: true,
		Labels:    []string{"gt:merge-request"},
		UpdatedAt: now.Add(-48 * time.Hour),
	}
	plain := &types.Issue{
		ID:        "gc-plain",
		Status:    types.StatusOpen,
		IssueType: types.TypeTask,
		Ephemeral: true,
		UpdatedAt: now.Add(-48 * time.Hour),
	}

	r := fixedWispsMolReader{wisps: []*types.Issue{labeled, plain}}
	got, skipped, err := findAbandonedWisps(context.Background(), r, false, time.Hour, nil,
		workapi.ProtectedLabelsFromSetting(`["gt:merge-request"]`))
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	collected := make(map[string]bool, len(got))
	for _, issue := range got {
		collected[issue.ID] = true
	}
	if collected[labeled.ID] {
		t.Errorf("labeled wisp %q was collected: a wisp carrying a labels.protected label must be held back from the abandoned scan, however old it is (ga-g2o); collected=%v",
			labeled.ID, collected)
	}
	if !collected[plain.ID] {
		t.Errorf("unlabeled_tmp wisp %q of the same age must still be collected; collected=%v", plain.ID, collected)
	}
	if skipped != 1 {
		t.Errorf("findAbandonedWisps reported %d protected-label skip(s), want 1", skipped)
	}

	// The unset setting behaves exactly as before the mechanism existed: the
	// labeled wisp goes with its age cohort.
	got, skipped, err = findAbandonedWisps(context.Background(), r, false, time.Hour, nil, workapi.ProtectedLabels{})
	if err != nil {
		t.Fatalf("findAbandonedWisps (unset setting): %v", err)
	}
	if len(got) != 2 || skipped != 0 {
		t.Errorf("findAbandonedWisps (unset setting) collected %d wisp(s) with %d protected-label skip(s); want both wisps and 0 skips", len(got), skipped)
	}
}

// failingConfigReader is a molReader whose labels.protected read fails. It
// embeds the molReader INTERFACE — like fixedWispsMolReader — so any read the
// resolver grows besides this one panics loudly rather than answering zero,
// and the one erroring method is the whole fake.
type failingConfigReader struct {
	molReader
	err error
}

func (r failingConfigReader) GetConfig(context.Context, string) (string, error) {
	return "", r.err
}

// TestWispGCProtectedLabelsSettingReadErrorIsSurfaced pins the wisp gc door's
// half of the read-error contract (PR #8747): the abandoned scan's hold-back
// set comes from resolveWispGCProtectedLabels, and a labels.protected read
// that fails must fail the run — an unreadable setting may not read as
// "protect nothing", or wisp gc deletes the beads the workspace named, which
// is the ga-g2o incident one migration hiccup away. The error names the
// setting, so the operator can tell which read failed.
func TestWispGCProtectedLabelsSettingReadErrorIsSurfaced(t *testing.T) {
	_, err := resolveWispGCProtectedLabels(context.Background(), failingConfigReader{
		err: errors.New("config table is being migrated"),
	})
	if err == nil {
		t.Fatal("resolveWispGCProtectedLabels swallowed the labels.protected read error; want it returned so the run fails closed")
	}
	if !strings.Contains(err.Error(), issueops.SettingKeyLabelsProtected) {
		t.Errorf("error = %v, want it to name %s", err, issueops.SettingKeyLabelsProtected)
	}
	if !strings.Contains(err.Error(), "config table is being migrated") {
		t.Errorf("error = %v, want it to carry the read error", err)
	}
}

// TestWispGCResultProtectedLabelSkippedMemberIsOptional pins the wire shape:
// protected_label_skipped rides the wisp gc JSON result only when the count
// is non-zero, so a run against a workspace that never set labels.protected
// answers with the memberless shape it always had.
func TestWispGCResultProtectedLabelSkippedMemberIsOptional(t *testing.T) {
	b, err := json.Marshal(WispGCResult{CleanedIDs: []string{}, CleanedCount: 0, DryRun: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(b, []byte("protected_label_skipped")) {
		t.Errorf("zero-count result carries the member: %s", b)
	}

	b, err = json.Marshal(WispGCResult{CleanedIDs: []string{}, CleanedCount: 0, DryRun: true, ProtectedLabelSkipped: 2})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !bytes.Contains(b, []byte(`"protected_label_skipped":2`)) {
		t.Errorf("non-zero count missing from the result: %s", b)
	}
}
