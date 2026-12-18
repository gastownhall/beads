package httpclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// lookupWire answers listIssues the way a server holding exactly `rows` would:
// every requested `id` that names a held row comes back, the rest are absent.
// It records every dial so a test can read the chunking off the wire.
type lookupWire struct {
	fakeWire
	held   map[string]bool
	dialed []wire.Request
}

func newLookupWire(held ...string) *lookupWire {
	w := &lookupWire{held: map[string]bool{}}
	for _, id := range held {
		w.held[id] = true
	}
	w.preflight = func(context.Context, string) error { return nil }
	w.do = func(_ context.Context, req wire.Request, out any) error {
		w.dialed = append(w.dialed, req)
		if req.Op != wire.OpListIssues {
			return fmt.Errorf("lookupWire: unexpected op %q", req.Op)
		}
		page, ok := out.(*apigen.IssuesPage)
		if !ok {
			return fmt.Errorf("lookupWire: unexpected decode target %T", out)
		}
		// Answer in REVERSE request order, so a client that returned rows in
		// wire order rather than the caller's would fail the order check.
		ids := slices.Clone(req.Query["id"])
		slices.Reverse(ids)
		for _, id := range ids {
			if w.held[id] {
				page.Items = append(page.Items, apigen.IssueWithCounts{Issue: &types.Issue{ID: id, Labels: []string{"l-" + id}}})
			}
		}
		return nil
	}
	return w
}

func lookupStore(t *testing.T, w *lookupWire, caps ...string) *Store {
	t.Helper()
	if caps == nil {
		caps = []string{"issues.list", wire.CapListIDs}
	}
	return New(testTarget(t), w, &apigen.ContextResponse{Capabilities: caps})
}

func lookupIDs(issues []*types.Issue) []string {
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		out = append(out, issue.ID)
	}
	return out
}

func seqIDs(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return out
}

// TestGetIssuesByIDsChunksAtTheServerBound: listIssues refuses more than 200
// `id` values (httpapi maxListIDs), so a larger set is split into requests of
// at most 200, every id is asked for exactly once, and the answer is the whole
// set in the caller's order.
func TestGetIssuesByIDsChunksAtTheServerBound(t *testing.T) {
	ids := seqIDs("bd", 450)
	w := newLookupWire(ids...)
	got, err := lookupStore(t, w).GetIssuesByIDs(t.Context(), ids)
	if err != nil {
		t.Fatalf("GetIssuesByIDs: %v", err)
	}
	if !slices.Equal(lookupIDs(got), ids) {
		t.Fatalf("answer ids differ from the request (got %d rows)", len(got))
	}
	if len(w.dialed) != 3 {
		t.Fatalf("dialed %d requests, want 3 (200 + 200 + 50)", len(w.dialed))
	}
	var sent []string
	for i, req := range w.dialed {
		n := len(req.Query["id"])
		if n > 200 {
			t.Errorf("request %d carries %d ids, over the server's 200", i, n)
		}
		sent = append(sent, req.Query["id"]...)
	}
	if !slices.Equal(sent, ids) {
		t.Errorf("ids sent across the chunks differ from the request: each id must be asked for exactly once")
	}
	for _, issue := range got {
		if !slices.Equal(issue.Labels, []string{"l-" + issue.ID}) {
			t.Errorf("%s labels = %v, want the wire's [l-%s]", issue.ID, issue.Labels, issue.ID)
		}
	}
}

// TestGetIssuesByIDsDedupesBeforeDialing: a repeated id is asked for once and
// answered once, as the local IN (...) query answers it.
func TestGetIssuesByIDsDedupesBeforeDialing(t *testing.T) {
	w := newLookupWire("bd-1", "bd-2")
	got, err := lookupStore(t, w).GetIssuesByIDs(t.Context(), []string{"bd-1", "bd-2", "bd-1", "bd-2", "bd-1"})
	if err != nil {
		t.Fatalf("GetIssuesByIDs: %v", err)
	}
	if want := []string{"bd-1", "bd-2"}; !slices.Equal(lookupIDs(got), want) {
		t.Errorf("answer = %v, want %v", lookupIDs(got), want)
	}
	if len(w.dialed) != 1 {
		t.Fatalf("dialed %d requests, want 1", len(w.dialed))
	}
	if sent := w.dialed[0].Query["id"]; !slices.Equal(sent, []string{"bd-1", "bd-2"}) {
		t.Errorf("sent ids = %v, want each once", sent)
	}
}

// TestGetIssuesByIDsLeavesAbsentIDsOut: an id that names no row is simply not
// in the answer — never an error — exactly as the local query answers.
func TestGetIssuesByIDsLeavesAbsentIDsOut(t *testing.T) {
	w := newLookupWire("bd-2")
	got, err := lookupStore(t, w).GetIssuesByIDs(t.Context(), []string{"bd-1", "bd-2", "bd-3"})
	if err != nil {
		t.Fatalf("GetIssuesByIDs: %v", err)
	}
	if want := []string{"bd-2"}; !slices.Equal(lookupIDs(got), want) {
		t.Errorf("answer = %v, want %v", lookupIDs(got), want)
	}

	// Nothing held at all is an empty answer, still without an error.
	got, err = lookupStore(t, newLookupWire()).GetIssuesByIDs(t.Context(), []string{"bd-9"})
	if err != nil || len(got) != 0 {
		t.Errorf("GetIssuesByIDs(no rows) = %v, %v; want empty, nil", lookupIDs(got), err)
	}
}

// TestGetIssuesByIDsAsksForEveryPlane: the local GetIssuesByIDs reads both
// tables with no status, template, gate, infra or plane suppression, so the
// listing must lift every one of them.
func TestGetIssuesByIDsAsksForEveryPlane(t *testing.T) {
	w := newLookupWire("bd-1")
	if _, err := lookupStore(t, w).GetIssuesByIDs(t.Context(), []string{"bd-1"}); err != nil {
		t.Fatalf("GetIssuesByIDs: %v", err)
	}
	if len(w.dialed) != 1 {
		t.Fatalf("dialed %d requests, want 1", len(w.dialed))
	}
	q := w.dialed[0].Query
	for _, param := range []string{"all", "include_templates", "include_gates", "include_infra", "include_ephemeral"} {
		if q.Get(param) != "true" {
			t.Errorf("query %s = %q, want true (full query: %v)", param, q.Get(param), q)
		}
	}
}

// TestGetIssuesByIDsRefusesLocallyWithoutTheIDsToken: against a server that
// does not advertise issues.list.ids, the `id` parameter would earn a 400 and
// dropping it would answer the whole workspace, so the call refuses before any
// dial with the typed capability error naming the token.
func TestGetIssuesByIDsRefusesLocallyWithoutTheIDsToken(t *testing.T) {
	w := newLookupWire("bd-1")
	_, err := lookupStore(t, w, "issues.list").GetIssuesByIDs(t.Context(), []string{"bd-1"})
	var unsup *storage.ErrUnsupported
	if !errors.As(err, &unsup) {
		t.Fatalf("error = %v, want *storage.ErrUnsupported", err)
	}
	if unsup.Op != "GetIssuesByIDs" || unsup.Capability != wire.CapListIDs {
		t.Errorf("refusal = {Op: %q, Capability: %q}, want {GetIssuesByIDs, %s}", unsup.Op, unsup.Capability, wire.CapListIDs)
	}
	if !strings.Contains(err.Error(), wire.CapListIDs) {
		t.Errorf("refusal text %q does not name %s", err, wire.CapListIDs)
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %d times, want 0", len(w.dialed))
	}
}

// TestGetIssuesByIDsAnswersEmptyAndUnaddressableWithoutDialing: an empty set
// asks nothing, and an id no row can carry (blank, padded, comma-bearing, a
// control character) is absent rather than a 400 that would fail the lookup of
// every other id in its chunk.
func TestGetIssuesByIDsAnswersEmptyAndUnaddressableWithoutDialing(t *testing.T) {
	w := newLookupWire("bd-1")
	s := lookupStore(t, w)
	for _, ids := range [][]string{nil, {}, {"", "  ", " bd-1", "bd-1 ", "a,b", "bd\x01"}} {
		got, err := s.GetIssuesByIDs(t.Context(), ids)
		if err != nil || len(got) != 0 {
			t.Errorf("GetIssuesByIDs(%q) = %v, %v; want empty, nil", ids, lookupIDs(got), err)
		}
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %d times, want 0", len(w.dialed))
	}

	// Mixed in with a real id, the unaddressable ones are dropped and the real
	// one is still found.
	got, err := s.GetIssuesByIDs(t.Context(), []string{"a,b", "bd-1", " bd-1"})
	if err != nil {
		t.Fatalf("GetIssuesByIDs: %v", err)
	}
	if want := []string{"bd-1"}; !slices.Equal(lookupIDs(got), want) {
		t.Errorf("answer = %v, want %v", lookupIDs(got), want)
	}
	if sent := w.dialed[0].Query["id"]; !slices.Equal(sent, []string{"bd-1"}) {
		t.Errorf("sent ids = %v, want [bd-1]", sent)
	}
}
