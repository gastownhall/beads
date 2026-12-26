//go:build cgo

package httpclient

import (
	"slices"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// TestServedGetIssuesByLabelMatchesTheReferenceStore is GetIssuesByLabel's
// dual run: the served answer is the reference store's own, row for row and in
// the same order, over every row the local read reaches — closed, template,
// gate, the wisps table (ephemeral and no-history) — and none it does not (a
// row carrying another label).
func TestServedGetIssuesByLabelMatchesTheReferenceStore(t *testing.T) {
	ctx := t.Context()
	c := composition(t)
	const label = servedIssuePrefix + "-lbl-carrier"
	const other = servedIssuePrefix + "-lbl-other"
	base := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Hour)
	rows := []*types.Issue{
		{ID: "http-lbl-p2", Title: "p2", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
		{ID: "http-lbl-p0", Title: "p0 closed", Status: types.StatusClosed, Priority: 0, IssueType: types.TypeTask},
		{ID: "http-lbl-p1a", Title: "p1 older", Status: types.StatusOpen, Priority: 1, IssueType: types.TypeTask},
		{ID: "http-lbl-p1b", Title: "p1 newer", Status: types.StatusOpen, Priority: 1, IssueType: types.TypeTask},
		{ID: "http-lbl-tmpl", Title: "template", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, IsTemplate: true},
		{ID: "http-lbl-gate", Title: "gate", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeGate},
		{ID: "http-lbl-wisp", Title: "wisp", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: true},
		{ID: "http-lbl-nohist", Title: "no history", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, NoHistory: true},
	}
	for i, row := range rows {
		row.Labels = []string{label}
		row.CreatedAt = base.Add(time.Duration(i) * time.Minute)
		row.UpdatedAt = row.CreatedAt
		if row.Status == types.StatusClosed {
			closedAt := row.CreatedAt
			row.ClosedAt = &closedAt
		}
		if err := c.seedIssue(ctx, row, "seed"); err != nil {
			t.Fatalf("seed %s: %v", row.ID, err)
		}
	}
	if err := c.seedIssue(ctx, &types.Issue{
		ID: "http-lbl-elsewhere", Title: "other label", Status: types.StatusOpen, IssueType: types.TypeTask,
		Labels: []string{other},
	}, "seed"); err != nil {
		t.Fatalf("seed the other-label row: %v", err)
	}

	want, err := c.reference.GetIssuesByLabel(ctx, label)
	if err != nil {
		t.Fatalf("reference GetIssuesByLabel: %v", err)
	}
	if len(want) != len(rows) {
		t.Fatalf("precondition: the reference read answered %d rows (%v), want all %d seeded",
			len(want), orderedIssueIDs(want), len(rows))
	}
	got, err := c.client.GetIssuesByLabel(ctx, label)
	if err != nil {
		t.Fatalf("served GetIssuesByLabel: %v", err)
	}
	if !slices.Equal(orderedIssueIDs(got), orderedIssueIDs(want)) {
		t.Errorf("served = %v\nlocal  = %v", orderedIssueIDs(got), orderedIssueIDs(want))
	}
	for _, issue := range got {
		if issue.Title == "" || !slices.Contains(issue.Labels, label) {
			t.Errorf("%s came back without its title or label (%q, %v): the read must answer whole issues",
				issue.ID, issue.Title, issue.Labels)
		}
	}

	missing, err := c.client.GetIssuesByLabel(ctx, servedIssuePrefix+"-lbl-nobody")
	if err != nil || len(missing) != 0 {
		t.Errorf("a label no row carries: got %v, %v; want no rows and no error", orderedIssueIDs(missing), err)
	}
}
