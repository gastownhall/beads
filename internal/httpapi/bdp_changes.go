package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The changefeed (v0 bridge, slice 4; plan:
// docs/plans/2026-12-07-bd-serve-bdp-call.md). `pull` on /v-bdp/sys/changes
// reads the same durable events journal v0's listEvents pages and
// watchEvents streams: the page transport runs the listEvents row, the sse
// transport runs the watchEvents row, each under its own posture, and every
// journal record that names an issue comes back as a core.lumen#ChangeEvent.
//
// A record maps to a resource arm by its op: `create` is Created, `delete`
// is Deleted, and every other op on an issue (update, close, dep_add,
// dep_remove, comment, and any such op v0 adds later) is Updated with the
// full post-image.
//
// The two memory ops (memory_remember, memory_forget) name no issue, and a
// ChangeEvent needs a subject, so they are the one place this feed and v0
// differ: no event is sent for them and the cursor moves past them
// (bdpIssueless). A client that needs memory writes reads v0's events routes.
// The subject is the issue, its rev the record's seq, and the record itself
// rides verbatim in a `v0` member, as a fault carries its v0 problem, so a
// v0 client rebuilds exactly the record v0 would have sent.
//
// The ordinal and the cursor are both the record's seq; the cursor is the
// seq in decimal, which is opaque to callers and is the `since` v0 takes.
// `from` N starts at ordinal N, so it is since N-1.

// bdpChangesPath is the changefeed channel's well-known id under the scope:
// the channel discovery links as `changes`.
const bdpChangesPath = "/sys/changes"

// bdpChangesPullPath is where `pull` reads the changefeed's events: the
// channel behind BDP's action fence (core.lumen#pull, gastownhall/bdp#649).
// The bare channel path is a `get` of the channel's descriptor
// (bdpChangesDescriptor).
const bdpChangesPullPath = bdpChangesPath + "/-/pull"

// bdpCoreSchemaURL is core.schema.json at the pinned bdp commit: the
// document the changefeed descriptor cites for its events' schema.
const bdpCoreSchemaURL = "https://raw.githubusercontent.com/gastownhall/bdp/" + bdpSpecCommit + "/specs/generated/schema/core.schema.json"

// bdpChannelRep is the changefeed's representation: a core.lumen#rep of
// core.lumen#Channel. Core reserves the changefeed at /sys/changes with type
// `channel` and storage class intrinsic (core.lumen#PathString, FIXED CORE
// TYPE PATHS), and `pull` offered means a changefeed is there
// (core.lumen#CoreCapabilities).
type bdpChannelRep struct {
	ID struct {
		ID string `json:"id"`
	} `json:"id"`
	Type         string         `json:"type"`
	StorageClass string         `json:"storageClass"`
	Body         bdpChannelBody `json:"body"`
}

// bdpChannelBody is core.lumen#Channel. These readings are bd's, chosen
// where the spec leaves the value open, and they match the descriptor
// bdp-rs serves for its own changefeed:
//   - memberName is the channel's path in the scope. There is no
//     packageAuthority, and the envelope has no authority, since the core
//     authority has no URL to cite (as on /sys/capabilities).
//   - pullSchema names core's ChangeEvent through the JsonType escape, by
//     URL at the pinned commit: a structural BeadSchema for ChangeEvent would
//     be bd's invention, and Ref is a ref<T>, not a type citation.
//   - retention is a count window of the journal's retain-rows floor. The
//     journal is pruned, so it is never forever. Its other floor,
//     retain-days, is not stated: Retention's time window gives its amount
//     no unit, and either floor alone is a true lower bound.
//   - cardinality is broadcast: every reader sees every event.
type bdpChannelBody struct {
	MemberName  string           `json:"memberName"`
	PullSchema  bdpJSONTypeByURL `json:"pullSchema"`
	Direction   string           `json:"direction"`
	Retention   bdpRetention     `json:"retention"`
	Cardinality string           `json:"cardinality"`
}

// bdpRetention is core.lumen#Retention's Window arm.
type bdpRetention struct {
	Kind   string `json:"kind"`
	By     string `json:"by"`
	Amount int    `json:"amount"`
}

// bdpJSONTypeByURL is core.lumen#BeadSchema's JsonType arm with a URL
// document (gastownhall/bdp#653).
type bdpJSONTypeByURL struct {
	Kind       string `json:"kind"`
	JSONSchema struct {
		Kind string `json:"kind"`
		URL  string `json:"url"`
	} `json:"jsonSchema"`
	ID string `json:"id"`
}

// bdpChangesDescriptor answers GET /v-bdp/sys/changes: `get` of the
// changefeed's descriptor (core.lumen#pull: a bare GET /{channel} reads the
// channel's rep<Channel>). get is offered without a selector, so a
// projection is refused as an un-offered capability. The scope is
// unversioned and the descriptor has no revision, so a pinned read is
// refused too (what one should answer is gastownhall/bdp#716). A workspace
// whose journal is off has no changefeed, so its descriptor is absent, the
// same 404 `pull` answers there.
func (s *Server) bdpChangesDescriptor(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.EventsJournalEnabled {
		s.failBDP(w, r, "resource-not-found", strings.TrimPrefix(bdpChangesPath, "/")+": this workspace's events journal is off, so it has no changefeed")
		return
	}
	for name := range r.URL.Query() {
		switch name {
		case "select", "include", "omit", "expand":
			s.failBDP(w, r, "capability-not-supported", "get: this scope offers no selector")
			return
		case "revision":
			s.failBDP(w, r, "invalid-parameter", "revision: this scope is unversioned and "+strings.TrimPrefix(bdpChangesPath, "/")+" has no revisions")
			return
		default:
			s.failBDP(w, r, "invalid-parameter", "unknown query parameter "+name)
			return
		}
	}
	var rep bdpChannelRep
	rep.ID.ID = strings.TrimPrefix(bdpChangesPath, "/")
	rep.Type = "channel"
	rep.StorageClass = "intrinsic"
	rep.Body.MemberName = rep.ID.ID
	rep.Body.PullSchema.Kind = "json-type"
	rep.Body.PullSchema.JSONSchema.Kind = "url"
	rep.Body.PullSchema.JSONSchema.URL = bdpCoreSchemaURL
	rep.Body.PullSchema.ID = "#/$defs/ChangeEvent"
	rep.Body.Direction = "source"
	rep.Body.Retention = bdpRetention{Kind: "window", By: "count", Amount: max(s.cfg.EventsJournalRetainRows, 0)}
	rep.Body.Cardinality = "broadcast"
	writeJSON(w, rep)
}

// bdpIssueType is the subjectType and representation type of a journal
// record's issue.
const bdpIssueType = "v0/Issue"

// bdpChanges answers GET /v-bdp/sys/changes/-/pull: `pull` on the changefeed.
func (s *Server) bdpChanges(w http.ResponseWriter, r *http.Request) {
	rec := requestInfo(r.Context())
	q := r.URL.Query()
	for name := range q {
		switch name {
		case "after", "from", "limit", "format":
		default:
			s.failBDP(w, r, "invalid-parameter", "unknown query parameter "+name)
			return
		}
	}
	format := r.Header.Get("format")
	if qf := q.Get("format"); qf != "" {
		if format != "" && format != qf {
			s.failBDP(w, r, "malformed-request", "format: the header and the query name different transports")
			return
		}
		format = qf
	}
	switch format {
	case "", "page", "sse":
	case "jsonl":
		s.failBDP(w, r, "invalid-parameter", "format: this scope does not offer jsonl on pull (core.pull.jsonl is false)")
		return
	default:
		s.failBDP(w, r, "invalid-parameter", "format: want page or sse, not "+strconv.Quote(format))
		return
	}
	if q.Has("after") && q.Has("from") {
		s.failBDP(w, r, "malformed-request", "after and from are mutually exclusive")
		return
	}
	since := int64(0)
	switch {
	case q.Has("after"):
		n, err := strconv.ParseInt(q.Get("after"), 10, 64)
		if err != nil || n < 0 {
			s.failBDP(w, r, "invalid-parameter", "after: not a cursor of this changefeed")
			return
		}
		since = n
	case q.Has("from"):
		n, err := strconv.ParseInt(q.Get("from"), 10, 64)
		if err != nil || n < 1 {
			s.failBDP(w, r, "invalid-parameter", "from: want an ordinal of at least 1")
			return
		}
		since = n - 1
	}

	v0q := url.Values{}
	v0q.Set("since", strconv.FormatInt(since, 10))
	op := OpListEvents
	if format == "sse" {
		if q.Has("limit") {
			s.failBDP(w, r, "invalid-parameter", "limit: the sse transport follows the live edge and takes no limit")
			return
		}
		op = OpWatchEvents
	} else {
		// The page form is an ordinary request: it gets the deadline the
		// stream does not (bdpStreamRoute).
		ctx, cancel := context.WithTimeout(r.Context(), requestDeadline)
		defer cancel()
		r = r.WithContext(ctx)
		if q.Has("limit") {
			n, err := strconv.Atoi(q.Get("limit"))
			if err != nil || n < 1 {
				s.failBDP(w, r, "invalid-parameter", "limit: want a positive integer")
				return
			}
			v0q.Set("limit", strconv.Itoa(n))
		}
	}
	rec.op = "bdpPull:" + bdpChangesPath

	rt := bdpRouteRow(op)
	target := rt.pattern + "?" + v0q.Encode()
	v0 := r.Clone(r.Context())
	v0.Method = http.MethodGet
	v0.URL = &url.URL{Path: rt.pattern, RawQuery: v0q.Encode()}
	v0.RequestURI = target
	v0.Pattern = ""
	v0.Header = r.Header.Clone()
	v0.Header.Del("format")
	v0.Body = http.NoBody
	v0.ContentLength = 0
	innerRec := &reqInfo{id: rec.id, status: http.StatusOK}
	v0 = v0.WithContext(context.WithValue(r.Context(), reqInfoKey{}, innerRec))

	if op == OpWatchEvents {
		v0.Header.Set("Accept", "text/event-stream")
		sw := &bdpChangeStream{w: w}
		s.route(rt).ServeHTTP(sw, v0)
		rec.semWait, rec.uowWait = innerRec.semWait, innerRec.uowWait
		sw.finish(rec)
		return
	}

	cw := &bdpCaptureWriter{header: http.Header{}}
	s.bdpServeV0(s.route(rt), cw, v0)
	rec.semWait, rec.uowWait = innerRec.semWait, innerRec.uowWait
	status := cw.status
	if status == 0 {
		status = http.StatusOK
	}
	if status < 200 || status >= 300 {
		bdpWriteChangesFault(w, rec, status, cw.header, cw.body.Bytes())
		return
	}
	var page struct {
		Records []json.RawMessage `json:"records"`
		Head    int64             `json:"head"`
	}
	if err := json.Unmarshal(cw.body.Bytes(), &page); err != nil {
		bdpWriteChangesFault(w, rec, http.StatusInternalServerError, nil, cw.body.Bytes())
		return
	}
	out := bdpChangePage{Items: make([]json.RawMessage, 0, len(page.Records))}
	last := since
	for _, raw := range page.Records {
		ev, seq, err := bdpChangeEvent(raw)
		if err != nil {
			bdpWriteChangesFault(w, rec, http.StatusInternalServerError, nil, raw)
			return
		}
		// A record the feed does not carry (bdpChangeEvent) still moves the
		// cursor, so the next read resumes after it.
		if ev != nil {
			out.Items = append(out.Items, ev)
		}
		last = seq
	}
	// A live source always carries a cursor: where the next read resumes.
	out.Cursor = strconv.FormatInt(last, 10)
	out.Head = last >= page.Head
	writeJSON(w, out)
}

// bdpChangePage is core.lumen#Page of ChangeEvent.
type bdpChangePage struct {
	Items  []json.RawMessage `json:"items"`
	Cursor string            `json:"cursor"`
	Head   bool              `json:"head"`
}

// bdpJournalRecord is the part of a v0 EventRecord the mapping reads.
type bdpJournalRecord struct {
	Seq     int64           `json:"seq"`
	TS      string          `json:"ts"`
	Op      string          `json:"op"`
	IssueID string          `json:"issue_id"`
	Issue   json.RawMessage `json:"issue"`
}

// bdpIssueless reports whether op is a journal op that names no issue: a
// memory write (bd remember, bd forget). Every subject of this feed is an
// issue, so such a record has no ChangeEvent here; mapped like the rest it
// would read as an update of an issue with an empty id. The v0 events
// routes carry it whole.
func bdpIssueless(op string) bool {
	return op == "memory_remember" || op == "memory_forget"
}

// bdpChangeEvent is the ChangeEvent for one journal record, and its seq. The
// event is nil for a record the feed does not carry (bdpIssueless); its seq
// still comes back, so a reader's cursor moves past it.
func bdpChangeEvent(raw json.RawMessage) (json.RawMessage, int64, error) {
	var jr bdpJournalRecord
	if err := json.Unmarshal(raw, &jr); err != nil {
		return nil, 0, err
	}
	if bdpIssueless(jr.Op) {
		return nil, jr.Seq, nil
	}
	rev := strconv.FormatInt(jr.Seq, 10)
	ev := map[string]any{
		"ordinal": jr.Seq,
		"at":      jr.TS,
		// The journal names no commit: one record is its own token. Records
		// one v0 commit wrote share no token here (gastownhall/bdp bdpbridge
		// issue: changefeed transaction).
		"transaction": "v0-seq-" + rev,
		"subject":     map[string]any{"id": jr.IssueID, "rev": rev},
		"subjectType": bdpIssueType,
		"v0":          raw,
	}
	representation := func() map[string]any {
		return map[string]any{
			"id":   map[string]any{"id": jr.IssueID, "rev": rev},
			"type": bdpIssueType,
			"body": jr.Issue,
		}
	}
	switch jr.Op {
	case "create":
		ev["kind"] = "created"
		ev["representation"] = representation()
	case "delete":
		ev["kind"] = "deleted"
		// No principal is invented for the actor (core.lumen#Provenance);
		// the actor rides in the v0 record.
		ev["provenance"] = map[string]any{"principals": []any{}, "inception": "unknown", "committedAt": jr.TS}
	default:
		ev["kind"] = "updated"
		ev["content"] = map[string]any{"kind": "full", "representation": representation()}
	}
	out, err := json.Marshal(ev)
	return out, jr.Seq, err
}

// bdpWriteChangesFault answers a pull the journal refused as a bare Core
// Problem carrying the v0 problem in `v0`. A disabled journal is a channel
// that does not exist here (404 resource-not-found); a checkpoint pruned
// past is cursor-expired (410); the rest take the call layer's table. A
// relayed 401 carries the inner response's challenge (inner, its header).
func bdpWriteChangesFault(w http.ResponseWriter, rec *reqInfo, v0Status int, inner http.Header, raw []byte) {
	status, code := bdpFaultCode(v0Status)
	if v0Status == http.StatusConflict && bdpV0Code(raw) == "events_journal_disabled" {
		status, code = http.StatusNotFound, "resource-not-found"
	}
	rec.code = Code(code)
	w.Header().Set("Content-Type", "application/problem+json")
	relayChallenge(w, status, inner)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(bdpChangesProblem(status, code, raw))
}

// bdpChangesProblem is the Core Problem for a v0 problem raw.
func bdpChangesProblem(status int, code string, raw []byte) bdpV0Upstream {
	var v0 struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	payload := json.RawMessage(bytes.TrimSpace(raw))
	if json.Unmarshal(raw, &v0) != nil || !json.Valid(payload) {
		quoted, _ := json.Marshal(string(raw))
		payload = quoted
	}
	title := v0.Title
	if title == "" {
		title = "v0 fault"
	}
	return bdpV0Upstream{
		bdpProblem: bdpProblem{
			Type:   bdpProblemTypePrefix + code,
			Title:  title,
			Status: status,
			Code:   code,
			Retry:  bdpRetry(status),
			Detail: v0.Detail,
		},
		V0: payload,
	}
}

// bdpChangeStream is the ResponseWriter the watchEvents row writes to under
// pull's sse transport. A refusal (any non-2xx, decided before a stream
// byte) is held and answered as a Core Problem by finish. A stream is
// passed through frame by frame: a record's `data:` becomes its ChangeEvent,
// the `truncated` event's problem becomes the Core cursor-expired problem
// carrying it, and everything else (ids, retry advisories, heartbeats) is
// written as it came. Flush writes every complete frame first, so a record
// reaches the client when v0 would have sent it.
type bdpChangeStream struct {
	w       http.ResponseWriter
	header  http.Header
	status  int
	stream  bool
	pending []byte
	held    bytes.Buffer
}

func (c *bdpChangeStream) Header() http.Header {
	if c.header == nil {
		c.header = http.Header{}
	}
	return c.header
}

func (c *bdpChangeStream) WriteHeader(status int) {
	if c.status != 0 {
		return
	}
	c.status = status
	if status < 200 || status >= 300 {
		return
	}
	c.stream = true
	for k, v := range c.header {
		c.w.Header()[k] = v
	}
	c.w.WriteHeader(status)
}

func (c *bdpChangeStream) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.WriteHeader(http.StatusOK)
	}
	if !c.stream {
		return c.held.Write(p)
	}
	c.pending = append(c.pending, p...)
	if err := c.drain(); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush writes every complete frame and flushes the client connection.
func (c *bdpChangeStream) Flush() {
	_ = c.FlushError()
}

// FlushError is Flush for http.ResponseController.
func (c *bdpChangeStream) FlushError() error {
	if !c.stream {
		return nil
	}
	if err := c.drain(); err != nil {
		return err
	}
	return http.NewResponseController(c.w).Flush()
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (c *bdpChangeStream) Unwrap() http.ResponseWriter { return c.w }

// drain writes every complete frame in pending.
func (c *bdpChangeStream) drain() error {
	for {
		i := bytes.Index(c.pending, []byte("\n\n"))
		if i < 0 {
			return nil
		}
		frame := c.pending[:i+2]
		if _, err := c.w.Write(bdpTranslateFrame(frame)); err != nil {
			return err
		}
		c.pending = c.pending[i+2:]
	}
}

// finish settles a refusal. A stream that ended mid-frame drops the partial
// frame: SSE dispatches nothing without its blank line, so a client would
// discard it anyway.
func (c *bdpChangeStream) finish(rec *reqInfo) {
	if c.stream {
		return
	}
	status := c.status
	if status == 0 {
		status = http.StatusInternalServerError
	}
	bdpWriteChangesFault(c.w, rec, status, c.header, c.held.Bytes())
}

// bdpTranslateFrame rewrites one SSE frame (ending in a blank line). A frame
// whose data does not decode is passed through: the client meets it as v0's
// own poisoned record.
func bdpTranslateFrame(frame []byte) []byte {
	lines := strings.Split(strings.TrimSuffix(string(frame), "\n\n"), "\n")
	var name string
	var data []string
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(l, "event:"))
		case strings.HasPrefix(l, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(l, "data:"), " "))
		}
	}
	if len(data) == 0 {
		return frame
	}
	payload := []byte(strings.Join(data, "\n"))
	var out []byte
	switch name {
	case "":
		ev, _, err := bdpChangeEvent(payload)
		if err != nil {
			return frame
		}
		if ev == nil {
			// No event for this record: keep the frame's other lines and
			// drop its data. A frame with an id and no data dispatches
			// nothing and still sets the client's last event id, so a
			// reconnect resumes after the record.
			var b strings.Builder
			for _, l := range lines {
				if !strings.HasPrefix(l, "data:") {
					b.WriteString(l)
					b.WriteByte('\n')
				}
			}
			b.WriteByte('\n')
			return []byte(b.String())
		}
		out = ev
	case "truncated":
		var err error
		out, err = json.Marshal(bdpChangesProblem(http.StatusGone, "cursor-expired", payload))
		if err != nil {
			return frame
		}
	default:
		return frame
	}
	var b strings.Builder
	wrote := false
	for _, l := range lines {
		if strings.HasPrefix(l, "data:") {
			if !wrote {
				b.WriteString("data: ")
				b.Write(out)
				b.WriteByte('\n')
				wrote = true
			}
			continue
		}
		b.WriteString(l)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return []byte(b.String())
}

// bdpStreamRoute is bdpRoute without the request deadline, for the one BDP
// mount that may hold a response open (pull's sse transport; the page
// transport sets its own deadline).
func (s *Server) bdpStreamRoute(op string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := requestInfo(r.Context())
		rec.op = op
		if s.authenticating() && !s.bdpAuthorize(w, r, rec) {
			return
		}
		h(w, r)
	})
}
