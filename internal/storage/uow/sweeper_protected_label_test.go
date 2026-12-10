package uow

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestSweepInUOWHoldsBackProtectedLabels pins the unit-of-work sweep body's
// read of labels.protected on its own unit of work: a closed candidate
// carrying one of the setting's labels is held back and counted while its
// unlabelled cohort goes, no request field releases the hold-back — a
// retaining sweep (RetainIDs), which releases the retained-type protection,
// still holds it — and a read of the setting that does not exist yet
// protects nothing (PR #8747).
//
// Dolt-backed like the contract beside it: one provider, no t.Parallel.
func TestSweepInUOWHoldsBackProtectedLabels(t *testing.T) {
	ctx := context.Background()

	seedSetting := func(fixture conformance.SweeperFixture, value string) {
		t.Helper()
		if err := fixture.Exec(ctx, []conformance.SQLStatement{
			{Query: "INSERT INTO config (`key`, value) VALUES (?, ?)", Args: []any{publicops.SettingKeyLabelsProtected, value}},
		}); err != nil {
			t.Fatalf("seeding %s: %v", publicops.SettingKeyLabelsProtected, err)
		}
	}
	seedClosed := func(fixture conformance.SweeperFixture, name string, labels []string) string {
		t.Helper()
		closedAt := time.Now().Add(-48 * time.Hour).UTC()
		issue := &types.Issue{
			ID:        fixture.IssuePrefix + "-" + name,
			Title:     name,
			Status:    types.StatusClosed,
			Priority:  2,
			IssueType: types.TypeTask,
			ClosedAt:  &closedAt,
			Labels:    labels,
		}
		if err := fixture.CreateIssue(ctx, issue, "protected-label-seed"); err != nil {
			t.Fatalf("seeding %s: %v", issue.ID, err)
		}
		return issue.ID
	}
	countRows := func(fixture conformance.SweeperFixture, id string) int {
		t.Helper()
		var got int
		if err := fixture.QueryScalar(ctx, "SELECT COUNT(*) FROM issues WHERE id = ?", []any{id}, &got); err != nil {
			t.Fatalf("counting rows for %s: %v", id, err)
		}
		return got
	}

	t.Run("HoldsTheLabeledRowBackUnderEveryRequest", func(t *testing.T) {
		fixture := newUOWSweeperFixture(t, ctx, "swppl")
		seedSetting(fixture, `["gt:merge-request"]`)
		labeled := seedClosed(fixture, "labeled", []string{"gt:merge-request"})
		plain := seedClosed(fixture, "plain", nil)

		result, err := fixture.Sweeper.Sweep(ctx, publicops.SweepRequest{
			Tier:      publicops.SweepDurable,
			IDPattern: fixture.IssuePrefix + "-*",
		})
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if result.Swept != 1 {
			t.Errorf("Swept = %d, want 1 — only the unlabelled cohort goes", result.Swept)
		}
		if result.Skipped.ProtectedLabel != 1 {
			t.Errorf("Skipped.ProtectedLabel = %d, want 1", result.Skipped.ProtectedLabel)
		}
		if rows := countRows(fixture, labeled); rows != 1 {
			t.Errorf("labeled row survived %d time(s), want 1 — a database check, not the sweep's own report", rows)
		}
		if rows := countRows(fixture, plain); rows != 0 {
			t.Errorf("plain row still present %d time(s), want 0", rows)
		}
	})

	t.Run("RetainIDsDoesNotReleaseTheHoldBack", func(t *testing.T) {
		fixture := newUOWSweeperFixture(t, ctx, "swprt")
		seedSetting(fixture, `["gt:merge-request"]`)
		labeled := seedClosed(fixture, "labeled", []string{"gt:merge-request"})
		plain := seedClosed(fixture, "plain", nil)

		result, err := fixture.Sweeper.Sweep(ctx, publicops.SweepRequest{
			Tier:      publicops.SweepDurable,
			IDPattern: fixture.IssuePrefix + "-*",
			RetainIDs: true,
		})
		if err != nil {
			t.Fatalf("Sweep (RetainIDs): %v", err)
		}
		if result.Swept != 1 || result.Skipped.ProtectedLabel != 1 {
			t.Errorf("Sweep (RetainIDs) = swept %d, protected-label skips %d; want 1 and 1 — RetainIDs releases the retained types, never the labels",
				result.Swept, result.Skipped.ProtectedLabel)
		}
		if rows := countRows(fixture, labeled); rows != 1 {
			t.Errorf("labeled row survived %d time(s) under RetainIDs, want 1", rows)
		}
		if rows := countRows(fixture, plain); rows != 0 {
			t.Errorf("plain row still present %d time(s) under RetainIDs, want 0", rows)
		}
	})

	t.Run("AnUnsetSettingProtectsNothing", func(t *testing.T) {
		fixture := newUOWSweeperFixture(t, ctx, "swpnu")
		labeled := seedClosed(fixture, "labeled", []string{"gt:merge-request"})
		_ = labeled

		result, err := fixture.Sweeper.Sweep(ctx, publicops.SweepRequest{
			Tier:      publicops.SweepDurable,
			IDPattern: fixture.IssuePrefix + "-*",
		})
		if err != nil {
			t.Fatalf("Sweep (no setting): %v", err)
		}
		if result.Swept != 1 || result.Skipped.ProtectedLabel != 0 {
			t.Errorf("Sweep (no setting) = swept %d, protected-label skips %d; want 1 and 0 — an unset setting changes nothing",
				result.Swept, result.Skipped.ProtectedLabel)
		}
	})
}
