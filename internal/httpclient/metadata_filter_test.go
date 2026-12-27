package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

// gastownhall/beads#8991: some servers ignore metadata_field and
// has_metadata_key and fail open. These tests stand up a wire that does
// exactly that and check that each read and the claim still answer for the
// filter the caller asked for.

// TestMetadataMatcherMirrorsDolt pins the client predicate to the server's
// SQL as Dolt 2.6.0 evaluates it (sqlbuild.AppendMetadataClauses), probed with
// `dolt sql`:
//
//	JSON_EXTRACT(metadata, '$."k"') IS NOT NULL                 -- has_metadata_key
//	JSON_UNQUOTE(JSON_EXTRACT(metadata, '$."k"')) = 'v'         -- metadata_field
//
// The invariant is that the client admits every row Dolt admits: a row a
// correct server returns is never dropped. Where Dolt rejects, the client
// rejects too, except for the documented slack on numbers and arrays/objects
// (compared as values, since the client sees them re-encoded), marked slack.
func TestMetadataMatcherMirrorsDolt(t *testing.T) {
	for _, tc := range []struct {
		stored string // the row's metadata
		want   string // metadata_field k=<want>
		dolt   bool   // what Dolt's comparison answers
		slack  bool   // the client admits where Dolt does not
	}{
		{stored: `{"k":"v"}`, want: "v", dolt: true},
		{stored: `{"k":"v"}`, want: "V", dolt: false},
		{stored: `{"k":"V"}`, want: "v", dolt: false},
		{stored: `{"k":"v"}`, want: " v", dolt: false},
		{stored: `{"k":"a\"b"}`, want: `a"b`, dolt: true},
		{stored: `{"k":null}`, want: "null", dolt: true},
		{stored: `{"k":null}`, want: "", dolt: false},
		{stored: `{"k":5}`, want: "5", dolt: true},
		{stored: `{"k":5}`, want: "5.0", dolt: false, slack: true},
		{stored: `{"k":1.50}`, want: "1.5", dolt: true},
		{stored: `{"k":1.5}`, want: "1.5", dolt: true},
		{stored: `{"k":1e3}`, want: "1000", dolt: true},
		{stored: `{"k":1000}`, want: "1000", dolt: true},
		{stored: `{"k":true}`, want: "true", dolt: true},
		{stored: `{"k":true}`, want: "1", dolt: false},
		{stored: `{"k":false}`, want: "false", dolt: true},
		{stored: `{"k":[1,2]}`, want: "[1, 2]", dolt: true},
		{stored: `{"k":[1,2]}`, want: "[1,2]", dolt: false, slack: true},
		{stored: `{"k":{"a":1}}`, want: `{"a": 1}`, dolt: true},
		{stored: `{}`, want: "v", dolt: false},
		{stored: `{"K":"v"}`, want: "v", dolt: false},
		{stored: `null`, want: "v", dolt: false},
		{stored: `["k"]`, want: "v", dolt: false},
		{stored: ``, want: "v", dolt: false},
	} {
		t.Run(tc.stored+"="+tc.want, func(t *testing.T) {
			issue := &types.Issue{Metadata: json.RawMessage(tc.stored)}
			got := newMetadataFilter("", map[string]string{"k": tc.want}).admits(issue)
			if tc.dolt && !got {
				t.Fatalf("Dolt admits metadata %s for k=%q and the client does not: a correct server's row would be dropped", tc.stored, tc.want)
			}
			if !tc.dolt && got && !tc.slack {
				t.Fatalf("Dolt rejects metadata %s for k=%q and the client admits it", tc.stored, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		stored string
		dolt   bool
	}{
		{stored: `{"k":"v"}`, dolt: true},
		{stored: `{"k":null}`, dolt: true}, // IS NOT NULL is true for a JSON null
		{stored: `{"k":0}`, dolt: true},
		{stored: `{"k":""}`, dolt: true},
		{stored: `{"K":"v"}`, dolt: false},
		{stored: `{}`, dolt: false},
		{stored: `null`, dolt: false},
		{stored: ``, dolt: false},
	} {
		t.Run("has_metadata_key k on "+tc.stored, func(t *testing.T) {
			got := newMetadataFilter("k", nil).admits(&types.Issue{Metadata: json.RawMessage(tc.stored)})
			if got != tc.dolt {
				t.Fatalf("has_metadata_key k on %s = %v, Dolt answers %v", tc.stored, got, tc.dolt)
			}
		})
	}

	// Every member must match, as the SQL ANDs them.
	f := newMetadataFilter("s", map[string]string{"a": "1", "b": "2"})
	for stored, want := range map[string]bool{
		`{"a":"1","b":"2","s":0}`: true,
		`{"a":"1","b":"2"}`:       false,
		`{"a":"1","b":"3","s":0}`: false,
	} {
		if got := f.admits(&types.Issue{Metadata: json.RawMessage(stored)}); got != want {
			t.Errorf("%s: admits = %v, want %v", stored, got, want)
		}
	}
	if newMetadataFilter("", nil) != nil {
		t.Error("a request with no metadata members built a filter")
	}
}

// TestDefaultReadyLimitMatchesTheSharedDefault pins the redeclared default
// against workapi's, which this package may not import.
func TestDefaultReadyLimitMatchesTheSharedDefault(t *testing.T) {
	if defaultReadyLimit != workapi.DefaultReadyLimit {
		t.Fatalf("defaultReadyLimit = %d, workapi.DefaultReadyLimit = %d", defaultReadyLimit, workapi.DefaultReadyLimit)
	}
}

// metadataRow is a listing row with an id and the given metadata.
func metadataRow(id, metadata string) apigen.IssueWithCounts {
	return apigen.IssueWithCounts{Issue: &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Metadata: json.RawMessage(metadata)}}
}

// ignoringRows is a front of ten rows, every third one carrying team=a: what a
// server that ignores the metadata filter answers with.
func ignoringRows() []apigen.IssueWithCounts {
	var rows []apigen.IssueWithCounts
	for i := 1; i <= 10; i++ {
		team := "b"
		if i%3 == 0 {
			team = "a"
		}
		rows = append(rows, metadataRow(fmt.Sprintf("bd-%d", i), `{"team":"`+team+`"}`))
	}
	return rows
}

func metadataRowIDs(rows []*types.IssueWithCounts) string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return strings.Join(ids, ",")
}

// ignoringWire answers listIssues (paged by limit and cursor) and
// listReadyWork (bounded by limit) from rows, applying neither metadata
// filter, and records every request it dialed.
func ignoringWire(rows []apigen.IssueWithCounts) *countingWire { return metadataWire(rows, false) }

// appliesMetadata is the fake server's own metadata filter: every
// metadata_field k=v (as a string) and has_metadata_key must hold.
func appliesMetadata(q url.Values, row apigen.IssueWithCounts) bool {
	var object map[string]any
	if json.Unmarshal(row.Metadata, &object) != nil {
		return false
	}
	if key := q.Get("has_metadata_key"); key != "" {
		if _, ok := object[key]; !ok {
			return false
		}
	}
	for _, field := range q["metadata_field"] {
		key, want, _ := strings.Cut(field, "=")
		if got, ok := object[key].(string); !ok || got != want {
			return false
		}
	}
	return true
}

// metadataWire is ignoringWire, except that when applies is set it filters the
// rows by the request's metadata parameters first, as bd serve does.
func metadataWire(all []apigen.IssueWithCounts, applies bool) *countingWire {
	w := newCountingWire("")
	w.do = func(_ context.Context, req wire.Request, out any) error {
		w.dialed = append(w.dialed, req)
		rows := all
		if applies {
			rows = nil
			for _, row := range all {
				if appliesMetadata(req.Query, row) {
					rows = append(rows, row)
				}
			}
		}
		limit, _ := strconv.Atoi(req.Query.Get("limit"))
		start, _ := strconv.Atoi(req.Query.Get("cursor"))
		end := len(rows)
		if limit > 0 && start+limit < end {
			end = start + limit
		}
		page, more := rows[start:end], end < len(rows)
		switch req.Op {
		case wire.OpListIssues:
			body := apigen.IssuesPage{Items: append([]apigen.IssueWithCounts(nil), page...), HasMore: more}
			if more {
				next := strconv.Itoa(end)
				body.NextCursor = &next
			}
			*out.(*apigen.IssuesPage) = body
		case wire.OpListReadyWork:
			*out.(*apigen.ReadyPage) = apigen.ReadyPage{Items: append([]apigen.IssueWithCounts(nil), page...), HasMore: more}
		default:
			return fmt.Errorf("unexpected operation %s", req.Op)
		}
		return nil
	}
	return w
}

// TestListMetadataTrustsAServerThatAppliesIt: against a server that applies the
// filter, as bd serve does, a metadata-filtered list is the one bounded request
// it always was: the sort pushdown, with the caller's limit and brief.
func TestListMetadataTrustsAServerThatAppliesIt(t *testing.T) {
	w := metadataWire(ignoringRows(), true)
	served := &apigen.ContextResponse{Capabilities: []string{"issues.list", wire.CapListSort}}
	reader, err := New(testTarget(t), w, served).IssueReader()
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.List(context.Background(), issueops.ListRequest{
		MetadataFields: map[string]string{"team": "a"},
		Limit:          ptr(2),
		Brief:          true,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(w.dialed) != 1 {
		t.Fatalf("dialed %d requests, want the one bounded request", len(w.dialed))
	}
	q := w.dialed[0].Query
	if q.Get("sort") == "" || q.Get("limit") != "2" || q.Get("brief") != "true" || q.Get("metadata_field") != "team=a" {
		t.Errorf("the request is %v, want the pushdown with limit=2, brief and the filter", q)
	}
	if got := metadataRowIDs(page.Items); got != "bd-3,bd-6" || !page.HasMore {
		t.Errorf("List = %s (has_more %v), want bd-3,bd-6 and more", got, page.HasMore)
	}
}

func TestListReFiltersByMetadataAServerIgnored(t *testing.T) {
	w := ignoringWire(ignoringRows())
	served := &apigen.ContextResponse{Capabilities: []string{"issues.list", wire.CapListSort}}
	reader, err := New(testTarget(t), w, served).IssueReader()
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.List(context.Background(), issueops.ListRequest{
		MetadataFields: map[string]string{"team": "a"},
		Limit:          ptr(2),
		Brief:          true,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	// The walk re-sorts into the display order, so the rows are checked as a
	// set: two of the three matching rows, and nothing else.
	if len(page.Items) != 2 {
		t.Fatalf("List rows = %s, want two of bd-3, bd-6, bd-9", metadataRowIDs(page.Items))
	}
	for _, row := range page.Items {
		if !strings.Contains(string(row.Metadata), `"a"`) {
			t.Errorf("List returned %s with metadata %s, which the filter does not admit", row.ID, row.Metadata)
		}
	}
	if !page.HasMore {
		t.Error("HasMore = false, but a third matching row exists")
	}
	// The first request is the one bd serve gets; its non-matching rows send
	// the listing to the walk.
	if len(w.dialed) < 2 || w.dialed[0].Query.Get("sort") == "" {
		t.Fatalf("requests = %v, want the pushdown and then the walk", w.dialed)
	}
	for _, req := range w.dialed[1:] {
		if req.Query.Get("sort") != "" {
			t.Errorf("the fallback took the pushdown leg, whose server LIMIT a filter-ignoring server applies first: %v", req.Query)
		}
		if req.Query.Get("brief") != "" {
			t.Errorf("the fallback asked for brief rows, which may omit metadata: %v", req.Query)
		}
	}
	for _, req := range w.dialed {
		if req.Query.Get("metadata_field") != "team=a" {
			t.Errorf("the filter itself was not sent: %v", req.Query)
		}
	}
}

// TestReadyMetadataTrustsAServerThatAppliesIt: against a server that applies
// the filter, a metadata-filtered ready read is the one bounded request it
// always was, on both doors.
func TestReadyMetadataTrustsAServerThatAppliesIt(t *testing.T) {
	w := metadataWire(ignoringRows(), true)
	reader, err := New(testTarget(t), w, nil).IssueReader()
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.Ready(context.Background(), issueops.ReadyRequest{
		MetadataFields: map[string]string{"team": "a"},
		Limit:          ptr(2),
		Brief:          true,
	})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	q := w.query(t)
	if q.Get("limit") != "2" || q.Get("brief") != "true" {
		t.Errorf("the request is %v, want the caller's limit and brief", q)
	}
	if got := metadataRowIDs(page.Items); got != "bd-3,bd-6" || !page.HasMore {
		t.Errorf("Ready = %s (has_more %v), want bd-3,bd-6 and more", got, page.HasMore)
	}

	w = metadataWire(ignoringRows(), true)
	rows, err := New(testTarget(t), w, nil).GetReadyWorkWithCounts(context.Background(), types.WorkFilter{
		Status: types.StatusOpen, MetadataFields: map[string]string{"team": "a"}, Limit: 2,
	})
	if err != nil {
		t.Fatalf("GetReadyWorkWithCounts: %v", err)
	}
	if q := w.query(t); q.Get("limit") != "2" {
		t.Errorf("the bridge request is %v, want limit=2", q)
	}
	if got := metadataRowIDs(rows); got != "bd-3,bd-6" {
		t.Errorf("GetReadyWorkWithCounts = %s, want bd-3,bd-6", got)
	}
}

func TestReadyReFiltersByMetadataAServerIgnored(t *testing.T) {
	w := ignoringWire(ignoringRows())
	reader, err := New(testTarget(t), w, nil).IssueReader()
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.Ready(context.Background(), issueops.ReadyRequest{
		MetadataFields: map[string]string{"team": "a"},
		Limit:          ptr(2),
		Brief:          true,
	})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	// A server honoring limit=2 but not the filter would have answered bd-1
	// and bd-2, neither of which matches.
	if got := metadataRowIDs(page.Items); got != "bd-3,bd-6" {
		t.Fatalf("Ready rows = %s, want bd-3,bd-6 in the server's order", got)
	}
	if !page.HasMore {
		t.Error("HasMore = false, but bd-9 matches too")
	}
	if len(w.dialed) != 2 {
		t.Fatalf("dialed %d requests, want the bounded one and the fallback", len(w.dialed))
	}
	if first := w.dialed[0].Query; first.Get("limit") != "2" || first.Get("brief") != "true" {
		t.Errorf("the first request is %v, want the caller's bounded one", first)
	}
	if fallback := w.dialed[1].Query; fallback.Get("limit") == "2" || fallback.Get("brief") != "" {
		t.Errorf("the fallback is %v, want it unbounded and without brief", fallback)
	}

	// The default page, and the end of the front.
	w = ignoringWire(ignoringRows())
	reader, _ = New(testTarget(t), w, nil).IssueReader()
	page, err = reader.Ready(context.Background(), issueops.ReadyRequest{HasMetadataKey: "team", MetadataFields: map[string]string{"team": "a"}})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if got := metadataRowIDs(page.Items); got != "bd-3,bd-6,bd-9" || page.HasMore {
		t.Fatalf("Ready rows = %s (has_more %v), want bd-3,bd-6,bd-9 and no more", got, page.HasMore)
	}
}

func TestReadyBridgeReFiltersByMetadataAServerIgnored(t *testing.T) {
	w := ignoringWire(ignoringRows())
	rows, err := New(testTarget(t), w, nil).GetReadyWork(context.Background(), types.WorkFilter{
		Status:         types.StatusOpen,
		MetadataFields: map[string]string{"team": "a"},
		Limit:          2,
	})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if got := strings.Join(ids, ","); got != "bd-3,bd-6" {
		t.Fatalf("GetReadyWork rows = %s, want bd-3,bd-6", got)
	}

	// The total comes from the filtered rows the fallback read, never from a
	// count the server would make without the filter: ignoringWire answers no
	// countReadyWork, so asking for one fails the call.
	w = ignoringWire(ignoringRows())
	page, total, err := New(testTarget(t), w, nil).GetReadyWorkWithCountsAndTotal(context.Background(), types.WorkFilter{
		Status:         types.StatusOpen,
		MetadataFields: map[string]string{"team": "a"},
		Limit:          2,
	})
	if err != nil {
		t.Fatalf("GetReadyWorkWithCountsAndTotal: %v", err)
	}
	if got := metadataRowIDs(page); got != "bd-3,bd-6" || total != 3 {
		t.Fatalf("GetReadyWorkWithCountsAndTotal = %s, total %d; want bd-3,bd-6 and total 3", got, total)
	}
}

// countWire answers issues:count and ready:count with total for any request,
// unless matchesProbe is set, in which case a request naming the probe key
// counts 0: a server that applies the metadata filter.
func countWire(total int64, applies bool) *countingWire {
	w := newCountingWire("")
	w.do = func(_ context.Context, req wire.Request, out any) error {
		w.dialed = append(w.dialed, req)
		n := total
		if applies && strings.Contains(req.Query.Encode(), metadataProbeKey) {
			n = 0
		}
		switch body := out.(type) {
		case *apigen.IssueCount:
			groups := map[string]int{"open": int(n)}
			*body = apigen.IssueCount{Total: n, Groups: &groups}
		case *apigen.ReadyCount:
			*body = apigen.ReadyCount{Total: n}
		default:
			return fmt.Errorf("unexpected body %T", out)
		}
		return nil
	}
	return w
}

func TestCountRefusesAServerThatIgnoresTheMetadataFilter(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		count func(s *Store) error
	}{
		{"Count", func(s *Store) error {
			c, _ := s.Counter()
			_, err := c.Count(ctx, issueops.CountRequest{MetadataFields: map[string]string{"team": "a"}})
			return err
		}},
		{"CountByGroup", func(s *Store) error {
			c, _ := s.Counter()
			_, err := c.CountByGroup(ctx, issueops.CountByGroupRequest{Filter: issueops.CountRequest{HasMetadataKey: "team"}, GroupBy: issueops.CountGroupStatus})
			return err
		}},
		{"CountReady", func(s *Store) error {
			c, _ := s.ReadyCounter()
			_, err := c.CountReady(ctx, issueops.ReadyRequest{MetadataFields: map[string]string{"team": "a"}})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := countWire(7, false)
			err := tc.count(New(testTarget(t), w, nil))
			var ignored *MetadataFilterIgnoredError
			if !errors.As(err, &ignored) {
				t.Fatalf("a count from a server that ignores the metadata filter was trusted (err %v)", err)
			}
			var unsupported *storage.ErrUnsupported
			if !errors.As(err, &unsupported) {
				t.Errorf("the refusal does not unwrap to *storage.ErrUnsupported: %v", err)
			}
			if len(w.dialed) != 1 {
				t.Errorf("dialed %d requests, want only the probe", len(w.dialed))
			}

			// A server that applies the filter answers the probe with 0 and
			// the real question with its count.
			w = countWire(7, true)
			if err := tc.count(New(testTarget(t), w, nil)); err != nil {
				t.Fatalf("a count from a server that applies the filter was refused: %v", err)
			}
		})
	}

	// Without a metadata filter nothing is probed.
	w := countWire(7, false)
	c, _ := New(testTarget(t), w, nil).Counter()
	if res, err := c.Count(ctx, issueops.CountRequest{Status: "open"}); err != nil || res.Total != 7 {
		t.Fatalf("Count = %+v, %v", res, err)
	}
	if len(w.dialed) != 1 {
		t.Errorf("a count with no metadata filter dialed %d requests, want 1", len(w.dialed))
	}
}

// claimWire is the claim fake: a ready front that ignores the metadata
// filter, and per-id claims answering the row as listed unless changed names
// metadata the row has by the time it is claimed.
type claimWire struct {
	*stubWire
	front   []apigen.IssueWithCounts
	changed map[string]string
	limits  []string
}

func (w *claimWire) ListReadyWork(_ context.Context, params url.Values) (*apigen.ReadyPage, error) {
	w.calls = append(w.calls, "listReadyWork")
	w.limits = append(w.limits, params.Get("limit"))
	limit, _ := strconv.Atoi(params.Get("limit"))
	rows := w.front
	more := false
	if limit > 0 && limit < len(rows) {
		rows, more = rows[:limit], true
	}
	return &apigen.ReadyPage{Items: rows, HasMore: more}, nil
}

func (w *claimWire) ClaimIssue(_ context.Context, id string, body apigen.ClaimRequest) (*apigen.ClaimResponse, error) {
	w.calls = append(w.calls, "claimIssue:"+id)
	for _, row := range w.front {
		if row.ID == id {
			issue := *row.Issue
			issue.Assignee, issue.Status = body.Actor, types.StatusInProgress
			if metadata, ok := w.changed[id]; ok {
				issue.Metadata = json.RawMessage(metadata)
			}
			return &apigen.ClaimResponse{Issue: issue}, nil
		}
	}
	return nil, issueops.ErrNotFound
}

func TestClaimNextWithMetadataNeverTakesTheServedLeg(t *testing.T) {
	ctx := context.Background()
	filtered := issueops.ClaimNextRequest{Actor: "ada", Filter: issueops.ReadyRequest{MetadataFields: map[string]string{"team": "a"}}}

	t.Run("claims the first matching row by id", func(t *testing.T) {
		w := &claimWire{stubWire: &stubWire{}, front: ignoringRows()}
		s := New(testTarget(t), w, &apigen.ContextResponse{Capabilities: []string{claimNextToken(t)}})
		res, err := claimNextRole(t, s).ClaimNext(ctx, filtered)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if res.Claimed == nil || res.Claimed.ID != "bd-3" {
			t.Fatalf("claimed %+v, want bd-3, the first row whose team is a", res.Claimed)
		}
		if got := strings.Join(w.calls, " "); got != "listReadyWork claimIssue:bd-3" {
			t.Fatalf("calls = %s: a metadata-filtered claim must not use issues:claimNext, and claims only a matching row", got)
		}
	})

	t.Run("releases a row whose metadata changed before the claim", func(t *testing.T) {
		w := &claimWire{stubWire: &stubWire{}, front: ignoringRows(), changed: map[string]string{"bd-3": `{"team":"b"}`}}
		s := New(testTarget(t), w, &apigen.ContextResponse{Capabilities: []string{claimNextToken(t)}})
		res, err := claimNextRole(t, s).ClaimNext(ctx, filtered)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if res.Claimed == nil || res.Claimed.ID != "bd-6" {
			t.Fatalf("claimed %+v, want bd-6 once bd-3 stopped matching", res.Claimed)
		}
		if got := strings.Join(w.calls, " "); got != "listReadyWork claimIssue:bd-3 releaseIssue:bd-3 claimIssue:bd-6" {
			t.Fatalf("calls = %s", got)
		}
		if w.lastRelease.ExpectedAssignee == nil || *w.lastRelease.ExpectedAssignee != "ada" {
			t.Errorf("the release is not a compare-and-set on the claiming actor: %+v", w.lastRelease)
		}
	})

	t.Run("reads the whole front when a full page has no match", func(t *testing.T) {
		var front []apigen.IssueWithCounts
		for i := 1; i <= readyClaimPage+5; i++ {
			team := "b"
			if i == readyClaimPage+3 {
				team = "a"
			}
			front = append(front, metadataRow(fmt.Sprintf("bd-%d", i), `{"team":"`+team+`"}`))
		}
		w := &claimWire{stubWire: &stubWire{}, front: front}
		s := New(testTarget(t), w, &apigen.ContextResponse{Capabilities: []string{claimNextToken(t)}})
		res, err := claimNextRole(t, s).ClaimNext(ctx, filtered)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		want := fmt.Sprintf("bd-%d", readyClaimPage+3)
		if res.Claimed == nil || res.Claimed.ID != want {
			t.Fatalf("claimed %+v, want %s beyond the first page", res.Claimed, want)
		}
		if len(w.limits) != 2 || w.limits[0] != strconv.Itoa(readyClaimPage) || w.limits[1] == strconv.Itoa(readyClaimPage) {
			t.Fatalf("ready reads used limits %v, want a page of %d and then the unbounded read", w.limits, readyClaimPage)
		}
	})

	t.Run("an empty match is an empty front, not a lost race", func(t *testing.T) {
		w := &claimWire{stubWire: &stubWire{}, front: []apigen.IssueWithCounts{metadataRow("bd-1", `{"team":"b"}`)}}
		s := New(testTarget(t), w, &apigen.ContextResponse{Capabilities: []string{claimNextToken(t)}})
		res, err := claimNextRole(t, s).ClaimNext(ctx, filtered)
		if err != nil || res.Claimed != nil {
			t.Fatalf("ClaimNext = %+v, %v; want nothing claimed and no error", res.Claimed, err)
		}
	})

	t.Run("an unfiltered claim still takes the served leg", func(t *testing.T) {
		w := &claimWire{stubWire: &stubWire{claimedNext: &apigen.ClaimNextResponse{}}, front: ignoringRows()}
		s := New(testTarget(t), w, &apigen.ContextResponse{Capabilities: []string{claimNextToken(t)}})
		if _, err := claimNextRole(t, s).ClaimNext(ctx, issueops.ClaimNextRequest{Actor: "ada"}); err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if got := strings.Join(w.calls, " "); got != "claimNextIssue" {
			t.Fatalf("calls = %s, want the served claimNextIssue alone", got)
		}
	})
}
