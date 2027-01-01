package sqlbuild

import (
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

func TestSelectKeyword(t *testing.T) {
	t.Parallel()
	open := types.StatusOpen
	tests := []struct {
		name   string
		filter types.IssueFilter
		tables FilterTables
		ids    string // the caller does not join leases
		full   string // the caller joins leases
	}{
		{"no labels", types.IssueFilter{}, IssuesFilterTables,
			"SELECT ",
			"SELECT /*+ LOOKUP_JOIN(issues, leases) */ "},
		{"no labels, wisps", types.IssueFilter{}, WispsFilterTables,
			"SELECT ",
			"SELECT /*+ LOOKUP_JOIN(wisps, leases) */ "},
		{"one label", types.IssueFilter{Labels: []string{"a"}}, IssuesFilterTables,
			"SELECT /*+ JOIN_ORDER(label_filter_0, issues) LOOKUP_JOIN(label_filter_0, issues) */ DISTINCT ",
			"SELECT /*+ JOIN_ORDER(label_filter_0, issues, leases) LOOKUP_JOIN(label_filter_0, issues) */ DISTINCT "},
		{"any label, wisps", types.IssueFilter{LabelsAny: []string{"a", "b"}}, WispsFilterTables,
			"SELECT /*+ JOIN_ORDER(label_filter_any, wisps) LOOKUP_JOIN(label_filter_any, wisps) */ DISTINCT ",
			"SELECT /*+ JOIN_ORDER(label_filter_any, wisps, leases) LOOKUP_JOIN(label_filter_any, wisps) */ DISTINCT "},
		// Which label is the rarest is not known here, so naming more than one
		// must not force the search to enter by any of them.
		{"two labels", types.IssueFilter{Labels: []string{"a", "b"}}, IssuesFilterTables,
			"SELECT DISTINCT ",
			"SELECT DISTINCT "},
		{"label and any label", types.IssueFilter{Labels: []string{"a"}, LabelsAny: []string{"b", "c"}}, IssuesFilterTables,
			"SELECT DISTINCT ",
			"SELECT DISTINCT "},
		{"the same label twice", types.IssueFilter{Labels: []string{"a", "a"}}, IssuesFilterTables,
			"SELECT DISTINCT ",
			"SELECT DISTINCT "},
		{"label and status", types.IssueFilter{Labels: []string{"a"}, Status: &open}, IssuesFilterTables,
			"SELECT DISTINCT ",
			"SELECT DISTINCT "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := BuildLabelDrivenSearch(tt.filter, tt.tables)
			if got := plan.SelectKeyword(false); got != tt.ids {
				t.Errorf("without leases:\n got %q\nwant %q", got, tt.ids)
			}
			if got := plan.SelectKeyword(true); got != tt.full {
				t.Errorf("with leases:\n got %q\nwant %q", got, tt.full)
			}
		})
	}
	if got, want := LeaseSelect("issues"), "SELECT /*+ LOOKUP_JOIN(issues, leases) */ "; got != want {
		t.Errorf("LeaseSelect = %q, want %q", got, want)
	}
}

func TestLabelSearchKeepsPlannerOrderBesideIndexedPredicate(t *testing.T) {
	t.Parallel()
	status, issueType, text, n, yes, now := types.StatusOpen, types.TypeTask, "x", 1, true, time.Now()
	indexed := map[string]types.IssueFilter{
		"Status":         {Status: &status},
		"Statuses":       {Statuses: []types.Status{status}},
		"ExcludeStatus":  {ExcludeStatus: []types.Status{types.StatusClosed}},
		"Assignee":       {Assignee: &text},
		"NoAssignee":     {NoAssignee: true},
		"IssueType":      {IssueType: &issueType},
		"Priority":       {Priority: &n},
		"PriorityMin":    {PriorityMin: &n},
		"PriorityMax":    {PriorityMax: &n},
		"IDs":            {IDs: []string{"x-1"}},
		"IDPrefix":       {IDPrefix: "x-"},
		"SpecIDPrefix":   {SpecIDPrefix: "x"},
		"ExternalRef":    {ExternalRef: &text},
		"IsBlocked":      {IsBlocked: &yes},
		"CreatedAfter":   {CreatedAfter: &now},
		"CreatedBefore":  {CreatedBefore: &now},
		"AfterCreatedAt": {AfterCreatedAt: &now},
		"DeferAfter":     {DeferAfter: &now},
		"DeferBefore":    {DeferBefore: &now},
	}
	for name, filter := range indexed {
		filter.Labels = []string{"a"}
		if got := BuildLabelDrivenSearch(filter, IssuesFilterTables).SelectKeyword(false); got != "SELECT DISTINCT " {
			t.Errorf("%s: %q, want no join hint", name, got)
		}
	}

	notIndexed := map[string]types.IssueFilter{
		"ExcludeTypes":  {ExcludeTypes: []types.IssueType{issueType}},
		"TitleContains": {TitleContains: "x"},
		"Ephemeral":     {Ephemeral: &yes},
		"NoParent":      {NoParent: true},
	}
	for name, filter := range notIndexed {
		filter.Labels = []string{"a"}
		if got := BuildLabelDrivenSearch(filter, IssuesFilterTables).SelectKeyword(false); got == "SELECT DISTINCT " {
			t.Errorf("%s: the label search is not driven from the label index", name)
		}
	}
}
