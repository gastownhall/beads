package httpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The unit half of the `bd history` client: the preflight, the paging, the
// encoding and the projection, over the real wire client against a doctored
// server. The served half runs against a real bd serve.

type historyDial struct {
	path  string // r.URL.EscapedPath()
	query url.Values
}

type historyStub struct {
	mu    sync.Mutex
	dials []historyDial
	// handle answers one non-handshake request.
	handle func(w http.ResponseWriter, r *http.Request)
}

func (h *historyStub) store(t *testing.T, caps ...string) *Store {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wire.PathContext {
			ctx := v0Context("proj-hist")
			ctx.Capabilities = caps
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ctx)
			return
		}
		h.mu.Lock()
		h.dials = append(h.dials, historyDial{path: r.URL.EscapedPath(), query: r.URL.Query()})
		h.mu.Unlock()
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		h.handle(w, r)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := wire.New(base, nil, wire.Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return New(Target{BaseURL: base}, client, nil)
}

func (h *historyStub) seen() []historyDial {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]historyDial(nil), h.dials...)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	ct := "application/json"
	if status >= 400 {
		ct = "application/problem+json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// eventsServer serves n events for one issue, newest first, paging by an
// integer offset cursor, so the client's cursor round trip is observable.
func eventsServer(n int) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 || limit > 1000 {
			writeJSON(w, http.StatusBadRequest, `{"status":400,"title":"Bad Request","code":"invalid_argument","param":"limit","request_id":"r"}`)
			return
		}
		off := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			off, _ = strconv.Atoi(strings.TrimPrefix(c, "c"))
		}
		type ev struct {
			ID        string    `json:"id"`
			IssueID   string    `json:"issue_id"`
			EventType string    `json:"event_type"`
			Actor     string    `json:"actor"`
			CreatedAt time.Time `json:"created_at"`
		}
		page := struct {
			Events     []ev    `json:"events"`
			NextCursor *string `json:"next_cursor,omitempty"`
		}{Events: []ev{}}
		base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		end := off + limit
		if end > n {
			end = n
		}
		for i := off; i < end; i++ {
			page.Events = append(page.Events, ev{
				ID: fmt.Sprintf("e%04d", i), IssueID: "bd-1", EventType: "updated",
				Actor: "alice", CreatedAt: base.Add(-time.Duration(i) * time.Second),
			})
		}
		if end < n {
			c := fmt.Sprintf("c%d", end)
			page.NextCursor = &c
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	}
}

func drainEvents(t *testing.T, it storage.Iter[types.Event]) []types.Event {
	t.Helper()
	defer func() { _ = it.Close() }()
	var out []types.Event
	for it.Next(t.Context()) {
		out = append(out, *it.Value())
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIterEventsPagesToExhaustionFollowingTheCursor(t *testing.T) {
	stub := &historyStub{handle: eventsServer(2345)}
	s := stub.store(t, "issues.events")

	it, err := s.IterEvents(t.Context(), "bd-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := drainEvents(t, it)
	if len(got) != 2345 {
		t.Fatalf("IterEvents(limit 0) read %d events, want 2345", len(got))
	}
	for i, ev := range got {
		if want := fmt.Sprintf("e%04d", i); ev.ID != want {
			t.Fatalf("event %d = %s, want %s (server order kept)", i, ev.ID, want)
		}
	}
	dials := stub.seen()
	if len(dials) != 3 {
		t.Fatalf("%d pages dialed, want 3", len(dials))
	}
	wantCursor := []string{"", "c1000", "c2000"}
	for i, d := range dials {
		if d.path != "/v0/beads/issues/bd-1/events" {
			t.Errorf("page %d path = %s", i, d.path)
		}
		if d.query.Get("limit") != "1000" {
			t.Errorf("page %d limit = %q, want 1000", i, d.query.Get("limit"))
		}
		if d.query.Get("cursor") != wantCursor[i] {
			t.Errorf("page %d cursor = %q, want %q", i, d.query.Get("cursor"), wantCursor[i])
		}
	}
}

func TestIterEventsStopsAtTheLimit(t *testing.T) {
	stub := &historyStub{handle: eventsServer(5000)}
	s := stub.store(t, "issues.events")

	it, err := s.IterEvents(t.Context(), "bd-1", 1500)
	if err != nil {
		t.Fatal(err)
	}
	if got := drainEvents(t, it); len(got) != 1500 {
		t.Fatalf("IterEvents(limit 1500) read %d events, want 1500", len(got))
	}
	dials := stub.seen()
	if len(dials) != 2 || dials[0].query.Get("limit") != "1000" || dials[1].query.Get("limit") != "500" {
		t.Fatalf("dials = %+v, want limit 1000 then 500", dials)
	}

	stub2 := &historyStub{handle: eventsServer(5000)}
	s2 := stub2.store(t, "issues.events")
	it, err = s2.IterEvents(t.Context(), "bd-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := drainEvents(t, it); len(got) != 3 {
		t.Fatalf("IterEvents(limit 3) read %d events, want 3", len(got))
	}
	if d := stub2.seen(); len(d) != 1 || d[0].query.Get("limit") != "3" {
		t.Fatalf("dials = %+v, want one page of 3", d)
	}
}

func TestIterEventsOfAMissingIssueIsEmpty(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"events":[]}`)
	}}
	s := stub.store(t, "issues.events")
	it, err := s.IterEvents(t.Context(), "bd-nope", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := drainEvents(t, it); got != nil {
		t.Fatalf("events = %v, want nil (the CLI prints null, as locally)", got)
	}
}

func TestIterEventsRefusesACursorOnAnEmptyPage(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"events":[],"next_cursor":"x"}`)
	}}
	s := stub.store(t, "issues.events")
	if _, err := s.IterEvents(t.Context(), "bd-1", 0); err == nil {
		t.Fatal("IterEvents accepted an empty page carrying a cursor; it would loop forever")
	}
}

func TestHistoryReadsEscapeTheIDIntoOneSegment(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			writeJSON(w, http.StatusOK, `{"events":[]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"entries":[]}`)
	}}
	s := stub.store(t, "issues.events", "issues.history")
	if _, err := s.IterEvents(t.Context(), "a/b:c", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.History(t.Context(), "a/b:c"); err != nil {
		t.Fatal(err)
	}
	dials := stub.seen()
	want := []string{"/v0/beads/issues/a%2Fb%3Ac/events", "/v0/beads/issues/a%2Fb%3Ac/history"}
	if len(dials) != 2 || dials[0].path != want[0] || dials[1].path != want[1] {
		t.Fatalf("paths = %+v, want %v", dials, want)
	}
	if len(dials[1].query) != 0 {
		t.Errorf("history query = %v, want none (the CLI truncates)", dials[1].query)
	}
	if _, err := s.History(t.Context(), ""); err == nil {
		t.Error("History(\"\") dialed the collection instead of refusing")
	}
}

func TestHistoryReadsRefuseBeforeTheDialWithoutTheirToken(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{}`)
	}}
	s := stub.store(t, "issues.list", "events.list")

	_, evErr := s.IterEvents(t.Context(), "bd-1", 0)
	_, hErr := s.History(t.Context(), "bd-1")
	for _, tc := range []struct {
		err   error
		token string
	}{{evErr, "issues.events"}, {hErr, "issues.history"}} {
		var capErr *wire.CapabilityError
		if !errors.As(tc.err, &capErr) || capErr.Capability != tc.token {
			t.Errorf("refusal = %v, want *wire.CapabilityError naming %s", tc.err, tc.token)
		}
		var unsupported *storage.ErrUnsupported
		if !errors.As(tc.err, &unsupported) || unsupported.Capability != tc.token {
			t.Errorf("refusal = %v, want it to unwrap to *storage.ErrUnsupported{Capability: %s}", tc.err, tc.token)
		}
		if tc.err != nil && !strings.Contains(tc.err.Error(), tc.token) {
			t.Errorf("refusal %q does not name %s", tc.err, tc.token)
		}
	}
	if n := len(stub.seen()); n != 0 {
		t.Errorf("%d requests reached a server without the tokens, want 0", n)
	}
}

func TestHistoryMapsTheSnapshotEntries(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"entries":[
			{"commit_hash":"abc123","committer":"alice","commit_date":"2026-12-02T10:00:00Z",
			 "issue":{"id":"bd-1","title":"second","status":"in_progress","priority":1,"issue_type":"task"}},
			{"commit_hash":"def456","committer":"bob","commit_date":"2026-12-01T09:00:00Z",
			 "issue":{"id":"bd-1","title":"first","status":"open","priority":2,"issue_type":"task"}}]}`)
	}}
	s := stub.store(t, "issues.history")
	got, err := s.History(t.Context(), "bd-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d entries, want 2", len(got))
	}
	e := got[0]
	if e.CommitHash != "abc123" || e.Committer != "alice" ||
		!e.CommitDate.Equal(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("entry 0 = %+v", e)
	}
	if e.Issue == nil || e.Issue.ID != "bd-1" || e.Issue.Title != "second" ||
		e.Issue.Status != types.StatusInProgress || e.Issue.Priority != 1 {
		t.Errorf("entry 0 issue = %+v", e.Issue)
	}
	if got[1].Issue == got[0].Issue || got[1].Issue.Title != "first" || got[1].CommitHash != "def456" {
		t.Errorf("entry 1 = %+v (issue %+v)", got[1], got[1].Issue)
	}

	empty := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"entries":[]}`)
	}}
	none, err := empty.store(t, "issues.history").History(t.Context(), "bd-nope")
	if err != nil || none != nil {
		t.Fatalf("History(missing) = %v, %v; want nil, nil (the CLI prints null, as locally)", none, err)
	}
}

func TestHistoryUnavailableIsATypedRefusalPointingAtEvents(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusConflict, `{"status":409,"title":"Conflict","code":"history_unavailable","request_id":"r1"}`)
	}}
	s := stub.store(t, "issues.history")
	_, err := s.History(t.Context(), "bd-7")
	var hu *HistoryUnavailableError
	if !errors.As(err, &hu) {
		t.Fatalf("History on a history-less server = %v, want *HistoryUnavailableError", err)
	}
	if hu.ID != "bd-7" {
		t.Errorf("ID = %q, want bd-7", hu.ID)
	}
	if !errors.Is(err, ErrHistoryUnavailable) || !errors.Is(err, issueops.ErrHistoryUnavailable) {
		t.Errorf("%v does not match ErrHistoryUnavailable", err)
	}
	want := "this workspace's server keeps no commit history; bd history bd-7 --events shows its audit trail"
	if err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
	var problem *wire.ProblemError
	if !errors.As(err, &problem) || problem.Code != "history_unavailable" {
		t.Errorf("the problem is not reachable under the refusal: %v", err)
	}
	if n := len(stub.seen()); n != 1 {
		t.Errorf("%d dials, want 1 (a 409 is not retried)", n)
	}
}

func TestHistoryReadsMapOtherProblemsThroughTheSharedClassifier(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"not_found", http.StatusNotFound, "not_found", issueops.ErrNotFound},
		{"invalid_cursor", http.StatusBadRequest, "invalid_cursor", wire.ErrInvalidCursor},
		{"db_unavailable", http.StatusServiceUnavailable, "db_unavailable", wire.ErrDBUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"status":%d,"title":"x","code":%q,"request_id":"r"}`, tc.status, tc.code)
			stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, tc.status, body)
			}}
			s := stub.store(t, "issues.events", "issues.history")
			if _, err := s.IterEvents(t.Context(), "bd-1", 0); !errors.Is(err, tc.want) {
				t.Errorf("IterEvents = %v, want errors.Is %v", err, tc.want)
			}
			_, err := s.History(t.Context(), "bd-1")
			if !errors.Is(err, tc.want) {
				t.Errorf("History = %v, want errors.Is %v", err, tc.want)
			}
			var hu *HistoryUnavailableError
			if errors.As(err, &hu) {
				t.Errorf("History mapped %s to the history-unavailable refusal", tc.code)
			}
		})
	}
}

func issueHistoryOf(t *testing.T, s *Store) issueops.IssueHistory {
	t.Helper()
	role, err := s.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	return role
}

func TestIssueHistoryRoleEventsAnswersOnePageAndReportsMore(t *testing.T) {
	stub := &historyStub{handle: eventsServer(2500)}
	role := issueHistoryOf(t, stub.store(t, "issues.events"))

	page, err := role.Events(t.Context(), issueops.IssueEventsRequest{IssueID: "bd-1", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 10 || !page.More || page.Events[0].ID != "e0000" {
		t.Fatalf("page = %d events (first %v), More %v; want 10, e0000, true", len(page.Events), page.Events[0], page.More)
	}
	all, err := role.Events(t.Context(), issueops.IssueEventsRequest{IssueID: "bd-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Events) != 2500 || all.More {
		t.Fatalf("Limit 0 = %d events, More %v; want 2500, false", len(all.Events), all.More)
	}
	last, err := role.Events(t.Context(), issueops.IssueEventsRequest{IssueID: "bd-1", Limit: 1000})
	if err != nil || !last.More {
		t.Fatalf("Limit 1000 of 2500 = More %v, %v; want true", last.More, err)
	}

	empty := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"events":[]}`)
	}}
	none, err := issueHistoryOf(t, empty.store(t, "issues.events")).Events(t.Context(), issueops.IssueEventsRequest{IssueID: "bd-nope", Limit: 5})
	if err != nil || none.Events == nil || len(none.Events) != 0 || none.More {
		t.Fatalf("missing id = %+v, %v; want an empty non-nil page", none, err)
	}
}

func TestIssueHistoryRoleRefusesBadRequestsBeforeTheDial(t *testing.T) {
	stub := &historyStub{handle: eventsServer(5)}
	role := issueHistoryOf(t, stub.store(t, "issues.events", "issues.history"))
	for name, req := range map[string]issueops.IssueEventsRequest{
		"empty id":   {Limit: 1},
		"negative":   {IssueID: "bd-1", Limit: -1},
		"over max":   {IssueID: "bd-1", Limit: issueops.MaxIssueEventsPage + 1},
		"with after": {IssueID: "bd-1", Limit: 1, After: &issueops.IssueEventPosition{ID: "e1", CreatedAt: time.Now()}},
	} {
		if _, err := role.Events(t.Context(), req); !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("%s: Events = %v, want ErrValidation", name, err)
		}
	}
	for name, req := range map[string]issueops.IssueHistoryRequest{
		"empty id": {},
		"negative": {IssueID: "bd-1", Limit: -1},
	} {
		if _, err := role.Snapshots(t.Context(), req); !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("%s: Snapshots = %v, want ErrValidation", name, err)
		}
	}
	if n := len(stub.seen()); n != 0 {
		t.Errorf("%d requests sent for refused requests, want 0", n)
	}
}

func TestIssueHistoryRoleSnapshotsSendsTheLimit(t *testing.T) {
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"entries":[{"commit_hash":"abc","committer":"alice","commit_date":"2026-12-02T10:00:00Z","issue":{"id":"bd-1","title":"t","status":"open","priority":2,"issue_type":"task"}}]}`)
	}}
	role := issueHistoryOf(t, stub.store(t, "issues.history"))
	snaps, err := role.Snapshots(t.Context(), issueops.IssueHistoryRequest{IssueID: "bd-1", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].CommitHash != "abc" || snaps[0].Issue == nil || snaps[0].Issue.ID != "bd-1" {
		t.Fatalf("snapshots = %+v", snaps)
	}
	if d := stub.seen(); len(d) != 1 || d[0].query.Get("limit") != "5" {
		t.Fatalf("dials = %+v, want one with limit=5", d)
	}
}

func TestIssueHistoryRoleEventsResumesFromThePageItLastReturned(t *testing.T) {
	stub := &historyStub{handle: eventsServer(5)}
	role := issueHistoryOf(t, stub.store(t, "issues.events"))

	var seen []string
	req := issueops.IssueEventsRequest{IssueID: "bd-1", Limit: 2}
	for i := 0; ; i++ {
		if i > 5 {
			t.Fatal("the walk did not end")
		}
		page, err := role.Events(t.Context(), req)
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		for _, ev := range page.Events {
			seen = append(seen, ev.ID)
		}
		if !page.More {
			break
		}
		last := page.Events[len(page.Events)-1]
		req.After = &issueops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if strings.Join(seen, ",") != "e0000,e0001,e0002,e0003,e0004" {
		t.Fatalf("walk = %v", seen)
	}
	wantCursor := []string{"", "c2", "c4"}
	dials := stub.seen()
	if len(dials) != len(wantCursor) {
		t.Fatalf("%d dials, want %d", len(dials), len(wantCursor))
	}
	for i, d := range dials {
		if d.query.Get("cursor") != wantCursor[i] {
			t.Errorf("dial %d cursor = %q, want %q (the server's own cursor)", i, d.query.Get("cursor"), wantCursor[i])
		}
	}

	// A position that is not where the last page ended, or another issue's,
	// is refused before any request.
	before := len(stub.seen())
	first, err := role.Events(t.Context(), issueops.IssueEventsRequest{IssueID: "bd-1", Limit: 2})
	if err != nil || !first.More {
		t.Fatalf("restart = %+v, %v", first, err)
	}
	last := first.Events[1]
	for name, req := range map[string]issueops.IssueEventsRequest{
		"other id":    {IssueID: "bd-2", Limit: 2, After: &issueops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: last.ID}},
		"other event": {IssueID: "bd-1", Limit: 2, After: &issueops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: "e9999"}},
		"other time":  {IssueID: "bd-1", Limit: 2, After: &issueops.IssueEventPosition{CreatedAt: last.CreatedAt.Add(time.Second), ID: last.ID}},
	} {
		if _, err := role.Events(t.Context(), req); !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("%s: Events = %v, want ErrValidation", name, err)
		}
	}
	if n := len(stub.seen()) - before; n != 1 {
		t.Errorf("%d requests after the restart, want 1 (the refusals send nothing)", n)
	}
}

// TestIssueHistoryRoleSnapshotsOverTheWireCeilingTruncatesLocally: a limit
// above listIssueHistory's 10000 maximum is not sent (the server would answer
// 400); the whole history is read and the newest limit entries kept.
func TestIssueHistoryRoleSnapshotsOverTheWireCeilingTruncatesLocally(t *testing.T) {
	entry := func(h string) string {
		return `{"commit_hash":"` + h + `","committer":"alice","commit_date":"2026-12-02T10:00:00Z","issue":{"id":"bd-1","title":"t","status":"open","priority":2,"issue_type":"task"}}`
	}
	stub := &historyStub{handle: func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"entries":[`+entry("c3")+`,`+entry("c2")+`,`+entry("c1")+`]}`)
	}}
	role := issueHistoryOf(t, stub.store(t, "issues.history"))
	snaps, err := role.Snapshots(t.Context(), issueops.IssueHistoryRequest{IssueID: "bd-1", Limit: 10001})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 3 || snaps[0].CommitHash != "c3" {
		t.Fatalf("snapshots = %+v, want all three, newest first", snaps)
	}
	if d := stub.seen(); len(d) != 1 || d[0].query.Has("limit") {
		t.Fatalf("dials = %+v, want one with no limit", d)
	}

	// A server answering more than asked is truncated to the limit too.
	snaps, err = role.Snapshots(t.Context(), issueops.IssueHistoryRequest{IssueID: "bd-1", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 || snaps[1].CommitHash != "c2" {
		t.Fatalf("limit 2 = %+v, want the newest two", snaps)
	}
}
