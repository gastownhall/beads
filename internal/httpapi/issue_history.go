package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Audit-trail paging bounds: the document's `limit` on listIssueEvents.
const (
	issueEventsDefaultLimit = 100
	issueEventsMaxLimit     = issueops.MaxIssueEventsPage
	// issueHistoryMaxLimit is listIssueHistory's ceiling on `limit`, which
	// only truncates (there is no cursor and absent means every entry).
	issueHistoryMaxLimit = 10000
)

// handleListIssueEvents answers GET /v0/beads/issues/{id}/events: one page of
// the issue's audit trail, from issueops.IssueHistory.Events. The role owns the
// plane routing, the order and the look-ahead; this handler owns the limit
// bound, the cursor codec and the envelope.
func (s *Server) handleListIssueEvents(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r.URL.Query())
	limit := q.boundedLimit(issueEventsDefaultLimit, issueEventsMaxLimit)
	rawCursor := q.str("cursor")
	if !s.acceptQuery(w, r, q) {
		return
	}
	id, ok := historyAnchor(r)
	if !ok {
		writeJSON(w, apigen.IssueEventsPage{Events: []apigen.Event{}})
		return
	}
	req := issueops.IssueEventsRequest{IssueID: id, Limit: limit}
	if rawCursor != "" {
		pos, ok := decodeIssueEventsCursor(rawCursor, id)
		if !ok {
			s.fail(w, r, InvalidCursor())
			return
		}
		req.After = &pos
	}

	role, err := s.issueHistoryRole(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	page, err := role.Events(r.Context(), req)
	if err != nil {
		s.failIssueHistoryErr(w, r, err)
		return
	}
	out := apigen.IssueEventsPage{Events: wireIssueEvents(page.Events)}
	if page.More && len(out.Events) > 0 {
		last := out.Events[len(out.Events)-1]
		next := encodeIssueEventsCursor(id, issueops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: last.ID})
		out.NextCursor = &next
	}
	writeJSON(w, out)
}

// handleListIssueHistory answers GET /v0/beads/issues/{id}/history: the
// issue's committed snapshots, newest first, from
// issueops.IssueHistory.Snapshots. An engine that keeps no commit history is
// the 409 history_unavailable, never an empty 200.
func (s *Server) handleListIssueHistory(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r.URL.Query())
	limit := 0
	if v := q.integer("limit"); v != nil {
		if *v < 1 || *v > issueHistoryMaxLimit {
			q.invalid("limit", "limit must be between 1 and 10000; omit it for every entry")
		} else {
			limit = *v
		}
	}
	if !s.acceptQuery(w, r, q) {
		return
	}
	id, ok := historyAnchor(r)
	if !ok {
		writeJSON(w, apigen.IssueHistory{Entries: []apigen.HistoryEntry{}})
		return
	}

	role, err := s.issueHistoryRole(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	snapshots, err := role.Snapshots(r.Context(), issueops.IssueHistoryRequest{IssueID: id, Limit: limit})
	if err != nil {
		if errors.Is(err, issueops.ErrHistoryUnavailable) {
			s.fail(w, r, HistoryUnavailable())
			return
		}
		s.failIssueHistoryErr(w, r, err)
		return
	}
	writeJSON(w, apigen.IssueHistory{Entries: wireIssueHistory(snapshots)})
}

// failIssueHistoryErr answers a failed history read. A read that outlived the
// request deadline is the documented 503 `busy` with a Retry-After, never the
// generic 500 failErr gives an expired deadline elsewhere: a commit-history
// scan on a mature repository can legitimately take tens of seconds (design
// R7), and that is load, not a fault. No partial answer is ever written. A
// client that hung up keeps failErr's accounting. Everything else goes through
// the one mapping in problem.go.
func (s *Server) failIssueHistoryErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		res := newResult(CodeBusy, "")
		res.RetryAfterSeconds = retryAfterContention
		s.fail(w, r, res)
		s.event("request_error", "request_id", requestInfo(r.Context()).id, "error", err.Error())
		return
	}
	s.failReadErr(w, r, err)
}

// historyAnchor reads the path id. An id no row could hold (empty, over the
// column, or carrying a control character) names nothing, and both reads
// answer an id that names nothing with an EMPTY body rather than a 404, so the
// caller answers it that way without a database round trip: a client cannot
// tell the two apart, which is the point.
func historyAnchor(r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if id == "" || types.CheckFieldLen("id", id) != nil || strings.ContainsFunc(id, isControlChar) {
		return "", false
	}
	return id, true
}

// wireIssueEvents projects the role's page onto the envelope's element, an
// alias of types.Event. `events` is never null.
func wireIssueEvents(events []*types.Event) []apigen.Event {
	out := make([]apigen.Event, 0, len(events))
	for _, e := range events {
		if e == nil {
			continue
		}
		out = append(out, *e)
	}
	return out
}

// wireIssueHistory projects the role's snapshots onto the snake_case wire
// element. `entries` is never null, and an entry with no issue is dropped
// rather than sent with a null `issue`, which the document marks required.
func wireIssueHistory(snapshots []issueops.IssueSnapshot) []apigen.HistoryEntry {
	out := make([]apigen.HistoryEntry, 0, len(snapshots))
	for _, snap := range snapshots {
		if snap.Issue == nil {
			continue
		}
		out = append(out, apigen.HistoryEntry{
			CommitHash: snap.CommitHash,
			Committer:  snap.Committer,
			CommitDate: snap.CommitDate,
			Issue:      *snap.Issue,
		})
	}
	return out
}

// issueEventsCursorVersion prefixes every audit-trail token. It is distinct
// from the issue listing's cursor version so a listing token replayed here is
// refused rather than misread.
const issueEventsCursorVersion = "ev1"

// issueEventsCursor is the position an audit-trail token carries: the issue it
// was minted for and the last event's (created_at, id). The issue is carried
// so a token replayed against another issue is refused (the document says
// so) instead of answering a page of that issue from a meaningless position.
type issueEventsCursor struct {
	IssueID   string    `json:"s"`
	CreatedAt time.Time `json:"t"`
	ID        string    `json:"i"`
}

func encodeIssueEventsCursor(issueID string, pos issueops.IssueEventPosition) string {
	blob, err := json.Marshal(issueEventsCursor{IssueID: issueID, CreatedAt: pos.CreatedAt, ID: pos.ID})
	if err != nil {
		return "" // unreachable: two strings and a time
	}
	return issueEventsCursorVersion + "." + base64.RawURLEncoding.EncodeToString(blob)
}

// decodeIssueEventsCursor reads a token minted for issueID. Every failure —
// wrong version, undecodable, malformed, empty position, another issue — is
// the same answer, because the position cannot be salvaged.
func decodeIssueEventsCursor(raw, issueID string) (issueops.IssueEventPosition, bool) {
	version, body, ok := strings.Cut(raw, ".")
	if !ok || version != issueEventsCursorVersion {
		return issueops.IssueEventPosition{}, false
	}
	blob, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return issueops.IssueEventPosition{}, false
	}
	var c issueEventsCursor
	if err := json.Unmarshal(blob, &c); err != nil {
		return issueops.IssueEventPosition{}, false
	}
	if c.IssueID != issueID || c.ID == "" || c.CreatedAt.IsZero() {
		return issueops.IssueEventPosition{}, false
	}
	return issueops.IssueEventPosition{CreatedAt: c.CreatedAt, ID: c.ID}, true
}
