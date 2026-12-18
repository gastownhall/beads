package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The two reads behind `bd history`, issueops.IssueHistory over
// listIssueEvents (GET /v0/beads/issues/{id}/events) and listIssueHistory
// (GET /v0/beads/issues/{id}/history).
//
// Both dial through Store.dispatch, so their tokens (issues.events,
// issues.history) are preflighted: a server that does not advertise one is
// refused BEFORE the dial with *wire.CapabilityError naming the token, which
// unwraps to *storage.ErrUnsupported{Capability: ...}. Neither is ever composed
// client-side from the events journal: the audit table and the commit graph
// are the server's, and the journal is a different, optional record.

// ErrHistoryUnavailable is the sentinel a HistoryUnavailableError matches with
// errors.Is: the served storage engine keeps no commit history. It is the
// role's own sentinel, so one errors.Is arm classifies every backend.
var ErrHistoryUnavailable = issueops.ErrHistoryUnavailable

// HistoryUnavailableError is the typed refusal of listIssueHistory's 409
// history_unavailable: the server's storage engine keeps no commit history, so
// no issue has snapshots there. The issue's audit trail is still served, and
// the message points at it.
type HistoryUnavailableError struct {
	// ID is the issue the caller asked about.
	ID string
	// Err is the mapped problem; it matches issueops.ErrHistoryUnavailable.
	Err error
}

func (e *HistoryUnavailableError) Error() string {
	// The id is pasted into a command, so it goes through remedy.CommandArg:
	// an id this client did not mint could carry shell syntax.
	arg, note := remedy.CommandArg(runtime.GOOS, e.ID, "<id>")
	return fmt.Sprintf("this workspace's server keeps no commit history; bd history %s --events shows its audit trail%s", arg, note)
}

func (e *HistoryUnavailableError) Unwrap() error { return e.Err }

// IssueHistory serves issueops.IssueHistory over listIssueEvents and
// listIssueHistory. See history.go.
func (s *Store) IssueHistory() (issueops.IssueHistory, error) {
	return &httpIssueHistory{store: s}, nil
}

// httpIssueHistory is one role instance. It remembers the cursor the server
// minted after the page it last returned, so a caller walking the trail
// through the role (After = the last event of the previous page) resumes with
// the server's own cursor rather than one this client constructs.
type httpIssueHistory struct {
	store *Store

	mu     sync.Mutex
	resume *eventsResume
}

// eventsResume is where the last returned page ended: the issue, the last
// event's (created_at, id), and the cursor the server minted after it.
type eventsResume struct {
	issueID string
	after   issueops.IssueEventPosition
	cursor  string
}

var _ issueops.IssueHistory = (*httpIssueHistory)(nil)

// Events answers one page, or (Limit 0) the rest of the trail with More false.
//
// The wire pages with an OPAQUE server cursor, not a (created_at, id)
// position, and a client must not construct one. So After is honored only
// when it names the end of the page this role instance last returned, for the
// same issue: the request then resumes with the cursor the server minted for
// that page. Any other After is refused as a validation error.
func (h *httpIssueHistory) Events(ctx context.Context, req issueops.IssueEventsRequest) (issueops.IssueEventsPage, error) {
	if err := validateIssueEventsRequest(req); err != nil {
		return issueops.IssueEventsPage{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cursor := ""
	if req.After != nil {
		r := h.resume
		if r == nil || r.issueID != req.IssueID || r.after.ID != req.After.ID || !r.after.CreatedAt.Equal(req.After.CreatedAt) {
			return issueops.IssueEventsPage{}, fmt.Errorf("%w: the http backend resumes only from the page it last returned", issueops.ErrValidation)
		}
		cursor = r.cursor
	}
	events, next, err := h.store.readIssueEvents(ctx, req.IssueID, req.Limit, cursor)
	if err != nil {
		return issueops.IssueEventsPage{}, err
	}
	h.resume = nil
	if next != "" && len(events) > 0 {
		last := events[len(events)-1]
		h.resume = &eventsResume{
			issueID: req.IssueID,
			after:   issueops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: last.ID},
			cursor:  next,
		}
	}
	if events == nil {
		events = []*types.Event{}
	}
	return issueops.IssueEventsPage{Events: events, More: next != ""}, nil
}

// Snapshots answers the committed snapshots, newest first. Limit > 0 is sent
// as `limit`; 0 sends none and reads every entry. A server whose engine keeps
// none answers 409 history_unavailable, returned as *HistoryUnavailableError.
func (h *httpIssueHistory) Snapshots(ctx context.Context, req issueops.IssueHistoryRequest) ([]issueops.IssueSnapshot, error) {
	if req.IssueID == "" {
		return nil, fmt.Errorf("%w: issue id is required", issueops.ErrValidation)
	}
	if req.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must not be negative", issueops.ErrValidation)
	}
	path, err := wire.IssueHistoryPath(req.IssueID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	// listIssueHistory refuses a limit over its ceiling, while the role (and
	// `bd history --limit`) accepts any positive one. Over the ceiling the
	// limit is omitted and the answer truncated here instead, so a large
	// --limit reads every entry rather than failing with a 400.
	if req.Limit > 0 && req.Limit <= maxIssueHistoryWireLimit {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	var body apigen.IssueHistory
	if err := h.store.dispatch(ctx, wire.Request{
		Op:      wire.OpListIssueHistory,
		Method:  http.MethodGet,
		Path:    path,
		Query:   q,
		IssueID: req.IssueID,
	}, &body); err != nil {
		if errors.Is(err, issueops.ErrHistoryUnavailable) {
			return nil, &HistoryUnavailableError{ID: req.IssueID, Err: err}
		}
		return nil, err
	}
	out := make([]issueops.IssueSnapshot, 0, len(body.Entries))
	for i := range body.Entries {
		e := &body.Entries[i]
		issue := e.Issue
		out = append(out, issueops.IssueSnapshot{
			CommitHash: e.CommitHash,
			Committer:  e.Committer,
			CommitDate: e.CommitDate,
			Issue:      &issue,
		})
	}
	if req.Limit > 0 && len(out) > req.Limit {
		out = out[:req.Limit]
	}
	return out, nil
}

// maxIssueHistoryWireLimit is listIssueHistory's `limit` maximum in the
// document (openapi.v0.yaml, 1..10000).
const maxIssueHistoryWireLimit = 10000

func validateIssueEventsRequest(req issueops.IssueEventsRequest) error {
	switch {
	case req.IssueID == "":
		return fmt.Errorf("%w: issue id is required", issueops.ErrValidation)
	case req.Limit < 0:
		return fmt.Errorf("%w: limit must not be negative", issueops.ErrValidation)
	case req.Limit > issueops.MaxIssueEventsPage:
		return fmt.Errorf("%w: limit %d is over the maximum page of %d", issueops.ErrValidation, req.Limit, issueops.MaxIssueEventsPage)
	}
	return nil
}

// readIssueEvents reads the trail newest first, starting at the server cursor
// (empty for the start). limit <= 0 reads to the end at the largest page;
// limit > 0 stops after limit events. next is the cursor the server minted
// after the last returned event, empty when nothing follows (and always empty
// for limit <= 0).
func (s *Store) readIssueEvents(ctx context.Context, issueID string, limit int, cursor string) (events []*types.Event, next string, err error) {
	path, err := wire.IssueEventsPath(issueID)
	if err != nil {
		return nil, "", err
	}
	for {
		page := issueops.MaxIssueEventsPage
		if limit > 0 && limit-len(events) < page {
			page = limit - len(events)
		}
		q := url.Values{}
		q.Set("limit", strconv.Itoa(page))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var body apigen.IssueEventsPage
		if err := s.dispatch(ctx, wire.Request{
			Op:      wire.OpListIssueEvents,
			Method:  http.MethodGet,
			Path:    path,
			Query:   q,
			IssueID: issueID,
		}, &body); err != nil {
			return nil, "", err
		}
		if len(body.Events) > page {
			return nil, "", fmt.Errorf("%s over http: bd serve answered %d events to a limit of %d", wire.OpListIssueEvents, len(body.Events), page)
		}
		for i := range body.Events {
			events = append(events, &body.Events[i])
		}
		next = ""
		if body.NextCursor != nil {
			next = *body.NextCursor
		}
		if next == "" || (limit > 0 && len(events) >= limit) {
			return events, next, nil
		}
		if len(body.Events) == 0 {
			// A server that hands back a cursor with an empty page would loop
			// this client forever; the document forbids it, so it is refused.
			return nil, "", fmt.Errorf("%s over http: bd serve returned an empty page with a next_cursor", wire.OpListIssueEvents)
		}
		cursor = next
	}
}

// IterEvents reads the issue's audit trail, newest first ((created_at, id)
// descending, the order the local read uses). limit <= 0 reads the whole trail,
// following next_cursor at the operation's maximum page size; limit > 0 stops
// after limit events. An id that names nothing is an empty iterator, as the
// table answers locally.
func (s *Store) IterEvents(ctx context.Context, issueID string, limit int) (storage.Iter[types.Event], error) {
	events, _, err := s.readIssueEvents(ctx, issueID, limit, "")
	if err != nil {
		return nil, err
	}
	return storage.NewSliceIter(events), nil
}

// History reads the issue's committed snapshots, newest commit first, through
// the role. The whole list is read (the CLI truncates to --limit, as it does
// locally). No entries is nil, as the local read answers, so
// `bd history <id> --json` prints the same `null` on both.
func (s *Store) History(ctx context.Context, issueID string) ([]*storage.HistoryEntry, error) {
	snaps, err := (&httpIssueHistory{store: s}).Snapshots(ctx, issueops.IssueHistoryRequest{IssueID: issueID})
	if err != nil {
		return nil, err
	}
	var entries []*storage.HistoryEntry
	for _, snap := range snaps {
		entries = append(entries, &storage.HistoryEntry{
			CommitHash: snap.CommitHash,
			Committer:  snap.Committer,
			CommitDate: snap.CommitDate,
			Issue:      snap.Issue,
		})
	}
	return entries, nil
}
