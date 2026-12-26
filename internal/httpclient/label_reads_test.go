package httpclient

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
)

// pagedWire answers listIssues from a fixed sequence of page bodies, one per
// dial, and records every request it was sent.
type pagedWire struct {
	fakeWire
	pages  []string
	dialed []wire.Request
}

func newPagedWire(pages ...string) *pagedWire {
	w := &pagedWire{pages: pages}
	w.preflight = func(context.Context, string) error { return nil }
	w.do = func(_ context.Context, req wire.Request, out any) error {
		// The pager reuses one url.Values across pages: keep a copy.
		req.Query = maps.Clone(req.Query)
		w.dialed = append(w.dialed, req)
		i := len(w.dialed) - 1
		if i >= len(w.pages) {
			i = len(w.pages) - 1
		}
		return json.Unmarshal([]byte(w.pages[i]), out)
	}
	return w
}

// TestGetIssuesByLabelLiftsEveryExclusion pins the row set: the local
// GetIssuesByLabel unions the issues and wisps tables with no status, type or
// plane suppression, so the listIssues walk that serves it must name the label
// and lift every default exclusion. It must not ask for brief rows: callers
// (bd ship, bd template, rename --dry-run) read the whole issue.
func TestGetIssuesByLabelLiftsEveryExclusion(t *testing.T) {
	w := newPagedWire(`{"items":[],"has_more":false}`)
	got, err := New(testTarget(t), w, nil).GetIssuesByLabel(t.Context(), "fd:shared")
	if err != nil {
		t.Fatalf("GetIssuesByLabel: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("GetIssuesByLabel = %v, want none", got)
	}
	if len(w.dialed) != 1 {
		t.Fatalf("dialed %d times, want 1", len(w.dialed))
	}
	req := w.dialed[0]
	if req.Op != wire.OpListIssues {
		t.Fatalf("dialed %q, want %q", req.Op, wire.OpListIssues)
	}
	q := req.Query
	if got := q["label"]; !slices.Equal(got, []string{"fd:shared"}) {
		t.Errorf("label = %v, want [fd:shared] (query %v)", got, q)
	}
	for _, key := range []string{"all", "include_templates", "include_gates", "include_infra", "include_ephemeral"} {
		if got := q.Get(key); got != "true" {
			t.Errorf("%s = %q, want true (query %v)", key, got, q)
		}
	}
	if q.Has("brief") {
		t.Errorf("brief sent (%q); GetIssuesByLabel answers whole issues", q.Get("brief"))
	}
}

// TestGetIssuesByLabelWalksToExhaustion: the local read has no limit, so the
// walk follows next_cursor until the server says there is nothing more.
func TestGetIssuesByLabelWalksToExhaustion(t *testing.T) {
	restore := walkPageSize
	walkPageSize = 1
	t.Cleanup(func() { walkPageSize = restore })

	w := newPagedWire(
		`{"items":[{"id":"bd-a","title":"a","priority":2,"labels":["x"]}],"has_more":true,"next_cursor":"c1"}`,
		`{"items":[{"id":"bd-b","title":"b","priority":2,"labels":["x"]}],"has_more":true,"next_cursor":"c2"}`,
		`{"items":[{"id":"bd-c","title":"c","priority":2,"labels":["x"]}],"has_more":false}`,
	)
	got, err := New(testTarget(t), w, nil).GetIssuesByLabel(t.Context(), "x")
	if err != nil {
		t.Fatalf("GetIssuesByLabel: %v", err)
	}
	if len(w.dialed) != 3 {
		t.Fatalf("dialed %d times, want 3", len(w.dialed))
	}
	if cur := w.dialed[1].Query.Get("cursor"); cur != "c1" {
		t.Errorf("second page cursor = %q, want c1", cur)
	}
	if ids := orderedIssueIDs(got); !slices.Equal(ids, []string{"bd-a", "bd-b", "bd-c"}) {
		t.Errorf("ids = %v, want all three pages", ids)
	}
}

func orderedIssueIDs(issues []*types.Issue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

// TestOrderLabelCarriersLikeLocal pins the order the local route produces:
// durable rows by priority, then newest first, read back in id-ordered
// batches of 200; then the wisps table (ephemeral or no-history) by id.
func TestOrderLabelCarriersLikeLocal(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	issue := func(id string, priority int, age time.Duration, ephemeral, noHistory bool) *types.Issue {
		return &types.Issue{ID: id, Priority: priority, CreatedAt: base.Add(-age), Ephemeral: ephemeral, NoHistory: noHistory}
	}
	in := []*types.Issue{
		issue("bd-w2", 0, 0, true, false),
		issue("bd-d3", 2, time.Hour, false, false),
		issue("bd-nh", 0, 0, false, true),
		issue("bd-d1", 1, 0, false, false),
		issue("bd-w1", 4, 0, true, false),
		issue("bd-d2", 0, 0, false, false),
	}
	got := orderedIssueIDs(orderLabelCarriersLikeLocal(in))
	// One durable batch (< 200) is listed by id; the wisps table follows.
	want := []string{"bd-d1", "bd-d2", "bd-d3", "bd-nh", "bd-w1", "bd-w2"}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}

	// Past one hydration batch the priority order decides which rows fall in
	// which batch, and each batch is listed by id.
	var many []*types.Issue
	for i := range labelLocalHydrationBatch + 2 {
		// Ids ascend while priority descends, so the last two ids carry the
		// best priority and form the first batch's head.
		many = append(many, issue(idN(i), labelLocalHydrationBatch+2-i, 0, false, false))
	}
	ordered := orderedIssueIDs(orderLabelCarriersLikeLocal(many))
	firstBatch := ordered[:labelLocalHydrationBatch]
	if !slices.IsSorted(firstBatch) {
		t.Errorf("first batch not listed by id")
	}
	if slices.Contains(firstBatch, idN(0)) || slices.Contains(firstBatch, idN(1)) {
		t.Errorf("the two worst-priority rows landed in the first batch")
	}
	if tail := ordered[labelLocalHydrationBatch:]; !slices.Equal(tail, []string{idN(0), idN(1)}) {
		t.Errorf("second batch = %v, want the two worst-priority rows by id", tail)
	}
}

func idN(i int) string {
	const digits = "0123456789"
	return "bd-" + string(digits[i/100%10]) + string(digits[i/10%10]) + string(digits[i%10])
}
