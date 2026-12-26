package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// These cover the transport half of the two issue-history reads: the limit
// bounds, the cursor codec, the projection and the 409 mapping. The order,
// the plane routing and the paging semantics are issueops.IssueHistory's,
// pinned by backend/conformance/issue_history_contract.go on every leg.

func newIssueHistoryServer(t *testing.T, role *roleIssueHistory) *testServer {
	t.Helper()
	return newTestServer(t, rolesConfig(Config{IssueHistory: role}))
}

func historyEvent(id string, at time.Time) *types.Event {
	return &types.Event{ID: id, IssueID: "bd-1", EventType: types.EventUpdated, Actor: "alice", CreatedAt: at}
}

func TestListIssueEventsDefaultsAndBounds(t *testing.T) {
	cases := []struct {
		query     string
		wantCode  int
		wantLimit int
	}{
		{"", http.StatusOK, 100},
		{"?limit=1", http.StatusOK, 1},
		{"?limit=1000", http.StatusOK, 1000},
		{"?limit=0", http.StatusBadRequest, 0},
		{"?limit=1001", http.StatusBadRequest, 0},
		{"?limit=-3", http.StatusBadRequest, 0},
		{"?limit=x", http.StatusBadRequest, 0},
		{"?since=1", http.StatusBadRequest, 0},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			role := &roleIssueHistory{}
			ts := newIssueHistoryServer(t, role)
			resp := ts.get(t, "/v0/beads/issues/bd-1/events"+tc.query)
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.wantCode, readAll(t, resp))
			}
			calls := role.eventsRequests()
			if tc.wantCode != http.StatusOK {
				body := decodeBody(t, resp)
				if body["code"] != string(CodeInvalidArgument) {
					t.Errorf("code = %v, want invalid_argument", body["code"])
				}
				if len(calls) != 0 {
					t.Errorf("role calls = %d, want 0", len(calls))
				}
				return
			}
			if len(calls) != 1 || calls[0].IssueID != "bd-1" || calls[0].Limit != tc.wantLimit || calls[0].After != nil {
				t.Fatalf("role requests = %+v, want one {bd-1 %d nil}", calls, tc.wantLimit)
			}
		})
	}
}

func TestListIssueEventsEmptyIsArrayAndNoCursor(t *testing.T) {
	ts := newIssueHistoryServer(t, &roleIssueHistory{})
	resp := ts.get(t, "/v0/beads/issues/bd-missing/events")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, readAll(t, resp))
	}
	raw := readAll(t, resp)
	if strings.TrimSpace(raw) != `{"events":[]}` {
		t.Fatalf("body = %s, want {\"events\":[]}", raw)
	}
}

// TestListIssueEventsCursorRoundTrip: a page reporting More carries a cursor
// naming its last row, and sending it back reaches the role as that position.
func TestListIssueEventsCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	role := &roleIssueHistory{page: issueops.IssueEventsPage{
		Events: []*types.Event{historyEvent("e-3", at), historyEvent("e-2", at)},
		More:   true,
	}}
	ts := newIssueHistoryServer(t, role)
	resp := ts.get(t, "/v0/beads/issues/bd-1/events?limit=2")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, readAll(t, resp))
	}
	var page struct {
		Events     []types.Event `json:"events"`
		NextCursor *string       `json:"next_cursor"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 2 || page.NextCursor == nil {
		t.Fatalf("page = %+v, want 2 events and a cursor", page)
	}

	role.page = issueops.IssueEventsPage{Events: []*types.Event{historyEvent("e-1", at)}}
	resp = ts.get(t, "/v0/beads/issues/bd-1/events?limit=2&cursor="+*page.NextCursor)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second page status = %d: %s", resp.StatusCode, readAll(t, resp))
	}
	raw := readAll(t, resp)
	if strings.Contains(raw, "next_cursor") {
		t.Errorf("last page carries a cursor: %s", raw)
	}
	calls := role.eventsRequests()
	if len(calls) != 2 || calls[1].After == nil || calls[1].After.ID != "e-2" || !calls[1].After.CreatedAt.Equal(at) {
		t.Fatalf("second request = %+v, want After {%v e-2}", calls, at)
	}
}

func TestListIssueEventsRefusesForeignAndBadCursors(t *testing.T) {
	at := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	foreign := encodeIssueEventsCursor("bd-other", issueops.IssueEventPosition{CreatedAt: at, ID: "e-1"})
	for name, cursor := range map[string]string{
		"foreign issue": foreign,
		"garbage":       "nope",
		"bad base64":    issueEventsCursorVersion + ".!!",
		"other version": "v2." + strings.SplitN(foreign, ".", 2)[1],
		"empty pos":     encodeIssueEventsCursor("bd-1", issueops.IssueEventPosition{}),
	} {
		t.Run(name, func(t *testing.T) {
			role := &roleIssueHistory{}
			ts := newIssueHistoryServer(t, role)
			resp := ts.get(t, "/v0/beads/issues/bd-1/events?cursor="+cursor)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
			}
			if body := decodeBody(t, resp); body["code"] != string(CodeInvalidCursor) {
				t.Errorf("code = %v, want invalid_cursor", body["code"])
			}
			if n := len(role.eventsRequests()); n != 0 {
				t.Errorf("role calls = %d, want 0", n)
			}
		})
	}
}

func TestListIssueEventsProjectsTheEventVerbatim(t *testing.T) {
	at := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	oldV, newV := "a", "b"
	ev := &types.Event{ID: "e-1", IssueID: "bd-1", EventType: types.EventStatusChanged, Actor: "bob", OldValue: &oldV, NewValue: &newV, CreatedAt: at}
	ts := newIssueHistoryServer(t, &roleIssueHistory{page: issueops.IssueEventsPage{Events: []*types.Event{ev, nil}}})
	resp := ts.get(t, "/v0/beads/issues/bd-1/events")
	raw := readAll(t, resp)
	want, _ := json.Marshal(map[string]any{"events": []*types.Event{ev}})
	if strings.TrimSpace(raw) != string(want) {
		t.Fatalf("body = %s\nwant   %s", raw, want)
	}
}

func TestListIssueHistoryLimitAndProjection(t *testing.T) {
	at := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	role := &roleIssueHistory{snapshots: []issueops.IssueSnapshot{
		{CommitHash: "c2", Committer: "alice", CommitDate: at, Issue: &types.Issue{ID: "bd-1", Title: "new"}},
		{CommitHash: "c-nil", Committer: "x", CommitDate: at},
	}}
	ts := newIssueHistoryServer(t, role)
	resp := ts.get(t, "/v0/beads/issues/bd-1/history?limit=5")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, readAll(t, resp))
	}
	var body struct {
		Entries []map[string]json.RawMessage `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Entries) != 1 {
		t.Fatalf("entries = %d, want 1 (the issue-less snapshot dropped)", len(body.Entries))
	}
	for _, k := range []string{"commit_hash", "committer", "commit_date", "issue"} {
		if _, ok := body.Entries[0][k]; !ok {
			t.Errorf("entry lacks %q: %v", k, body.Entries[0])
		}
	}
	if calls := role.historyRequests(); len(calls) != 1 || calls[0] != (issueops.IssueHistoryRequest{IssueID: "bd-1", Limit: 5}) {
		t.Fatalf("role requests = %+v", calls)
	}

	resp = ts.get(t, "/v0/beads/issues/bd-1/history")
	_ = readAll(t, resp)
	if calls := role.historyRequests(); len(calls) != 2 || calls[1].Limit != 0 {
		t.Fatalf("absent limit reached the role as %+v, want 0", calls)
	}
	for _, q := range []string{"?limit=0", "?limit=10001", "?cursor=x"} {
		resp = ts.get(t, "/v0/beads/issues/bd-1/history"+q)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, resp.StatusCode)
		}
		_ = readAll(t, resp)
	}
}

func TestListIssueHistoryMapsUnavailableTo409(t *testing.T) {
	role := &roleIssueHistory{err: fmt.Errorf("engine: %w", issueops.ErrHistoryUnavailable)}
	ts := newIssueHistoryServer(t, role)
	resp := ts.get(t, "/v0/beads/issues/bd-1/history")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["code"] != string(CodeHistoryUnavailable) {
		t.Errorf("code = %v, want history_unavailable", body["code"])
	}
}

func TestListIssueHistoryEmptyIsArray(t *testing.T) {
	ts := newIssueHistoryServer(t, &roleIssueHistory{})
	resp := ts.get(t, "/v0/beads/issues/bd-1/history")
	if raw := strings.TrimSpace(readAll(t, resp)); raw != `{"entries":[]}` {
		t.Fatalf("body = %s", raw)
	}
	// An id no row could hold answers the same empty body without asking.
	role := &roleIssueHistory{}
	ts = newIssueHistoryServer(t, role)
	long := strings.Repeat("x", 300)
	resp = ts.get(t, "/v0/beads/issues/"+long+"/history")
	if raw := strings.TrimSpace(readAll(t, resp)); raw != `{"entries":[]}` {
		t.Fatalf("over-long id body = %s", raw)
	}
	if n := len(role.historyRequests()); n != 0 {
		t.Errorf("role asked %d times for an impossible id", n)
	}
}

func TestListIssueEventsRoleErrorIsClassified(t *testing.T) {
	ts := newIssueHistoryServer(t, &roleIssueHistory{err: errors.New("boom")})
	resp := ts.get(t, "/v0/beads/issues/bd-1/events")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
}

// TestIssueHistoryDeadlineIs503Busy pins the document's promise for both reads:
// a read that outlives the request deadline answers 503 `busy` with a
// Retry-After, never a 500 and never a partial body.
func TestIssueHistoryDeadlineIs503Busy(t *testing.T) {
	for _, path := range []string{"/v0/beads/issues/bd-1/events", "/v0/beads/issues/bd-1/history"} {
		t.Run(path, func(t *testing.T) {
			role := &roleIssueHistory{err: fmt.Errorf("scan dolt_history_issues: %w", context.DeadlineExceeded)}
			ts := newIssueHistoryServer(t, role)
			resp := ts.get(t, path)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", resp.StatusCode, readAll(t, resp))
			}
			if ra := resp.Header.Get("Retry-After"); ra == "" {
				t.Errorf("no Retry-After on the 503")
			}
			if body := decodeBody(t, resp); body["code"] != string(CodeBusy) {
				t.Errorf("code = %v, want busy", body["code"])
			}
		})
		t.Run(path+"/client hung up", func(t *testing.T) { issueHistoryHangUpIsClientClosed(t, path) })
	}
}

// issueHistoryHangUpIsClientClosed is TestIssueHistoryDeadlineIs503Busy's
// control: a request whose client went away (context.Canceled) keeps
// failErr's client-closed accounting. It is not the deadline's 503 busy and
// books no request_error.
func issueHistoryHangUpIsClientClosed(t *testing.T, path string) {
	role := &roleIssueHistory{err: fmt.Errorf("scan: %w", context.Canceled)}
	ts := newIssueHistoryServer(t, role)
	resp := ts.get(t, path)
	if resp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("a client hang-up answered 503 busy: %s", readAll(t, resp))
	}
	_ = readAll(t, resp)
	want := "code=" + string(codeClientClosed)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(ts.stderr.String(), want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(ts.stderr.String(), want) {
		t.Fatalf("request line does not carry %q:\n%s", want, ts.stderr.String())
	}
	if strings.Contains(ts.stderr.String(), "event=request_error") {
		t.Errorf("a client hang-up booked a request_error:\n%s", ts.stderr.String())
	}
}
