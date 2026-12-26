//go:build cgo

package httpclient

import (
	"slices"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestServedGetIssuesByIDsAgreesWithTheReferenceStore runs GetIssuesByIDs
// through a real bd serve and holds the answer to the one the store it serves
// gives for the same ids: every row the listing would hide by default (closed,
// pinned, template, gate, the ephemeral plane) is found, a missing id is
// absent, a repeated id is answered once, and labels are hydrated.
func TestServedGetIssuesByIDsAgreesWithTheReferenceStore(t *testing.T) {
	ctx := t.Context()
	e := newServedEnv(t, "gbi")
	for _, issue := range []*types.Issue{
		{ID: "gbi-open", Status: types.StatusOpen, IssueType: types.TypeTask, Labels: []string{"alpha", "beta"}},
		{ID: "gbi-closed", Status: types.StatusClosed, IssueType: types.TypeTask},
		{ID: "gbi-pinned", Status: types.StatusOpen, IssueType: types.TypeTask, Pinned: true},
		{ID: "gbi-template", Status: types.StatusOpen, IssueType: types.TypeTask, IsTemplate: true},
		{ID: "gbi-gate", Status: types.StatusOpen, IssueType: types.IssueType("gate")},
	} {
		issue.Title, issue.Priority = issue.ID, 2
		if err := e.createIssue(ctx, issue, "seed"); err != nil {
			t.Fatalf("seed %s: %v", issue.ID, err)
		}
	}
	wisp := &types.Issue{ID: "gbi-wisp", Title: "gbi-wisp", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2}
	if err := e.createWisp(ctx, wisp, "seed"); err != nil {
		t.Fatalf("seed wisp: %v", err)
	}

	ids := []string{"gbi-wisp", "gbi-open", "gbi-missing", "gbi-closed", "gbi-pinned", "gbi-template", "gbi-gate", "gbi-open"}
	want, err := e.reference.GetIssuesByIDs(ctx, ids)
	if err != nil {
		t.Fatalf("reference GetIssuesByIDs: %v", err)
	}
	got, err := e.subject.GetIssuesByIDs(ctx, ids)
	if err != nil {
		t.Fatalf("served GetIssuesByIDs: %v", err)
	}

	type row struct {
		id     string
		status types.Status
		labels []string
	}
	summarize := func(issues []*types.Issue) []row {
		out := make([]row, 0, len(issues))
		for _, issue := range issues {
			labels := slices.Clone(issue.Labels)
			slices.Sort(labels)
			out = append(out, row{issue.ID, issue.Status, labels})
		}
		slices.SortFunc(out, func(a, b row) int {
			switch {
			case a.id < b.id:
				return -1
			case a.id > b.id:
				return 1
			}
			return 0
		})
		return out
	}
	gotRows, wantRows := summarize(got), summarize(want)
	if len(wantRows) != 6 {
		t.Fatalf("reference found %d rows, want the 6 seeded (fixture drift): %v", len(wantRows), wantRows)
	}
	if !slices.EqualFunc(gotRows, wantRows, func(a, b row) bool {
		return a.id == b.id && a.status == b.status && slices.Equal(a.labels, b.labels)
	}) {
		t.Errorf("served answer differs from the reference store's:\n got  %v\n want %v", gotRows, wantRows)
	}

	// The served answer keeps the caller's order (deduped), with the missing
	// id simply absent.
	order := []string{"gbi-wisp", "gbi-open", "gbi-closed", "gbi-pinned", "gbi-template", "gbi-gate"}
	if !slices.Equal(lookupIDs(got), order) {
		t.Errorf("served order = %v, want %v", lookupIDs(got), order)
	}
}
