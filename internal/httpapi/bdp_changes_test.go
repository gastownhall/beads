package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
)

// changesServer serves both protocols over one live journal, with the watch
// cadences shrunk as watchServer shrinks them.
func changesServer(t *testing.T, journal storage.EventsJournalCursor, enabled bool) *testServer {
	t.Helper()
	return newTestServer(t, rolesConfig(Config{EventsJournal: journal, EventsJournalEnabled: enabled, Protocol: ServeProtocolBoth}),
		func(s *Server) {
			s.watchPoll = 5 * time.Millisecond
			s.watchBeat = 40 * time.Millisecond
		})
}

// commitEveryOp writes one record of each journal op that names an issue (the
// two memory ops are committed by the tests that need them), the delete with no
// surviving issue, and returns how many it wrote.
func commitEveryOp(journal *liveEventsJournal) int {
	rows := []storage.EventsJournalRow{
		{Op: "create", IssueID: "bd-1", Actor: "ann"},
		{Op: "update", IssueID: "bd-1", Actor: "ann", IssueJSON: `{"id":"bd-1","title":"t"}`},
		{Op: "dep_add", IssueID: "bd-1", DepJSON: `{"kind":"blocks","target":"bd-2","metadata":null}`},
		{Op: "comment", IssueID: "bd-1", CommentJSON: `{"id":"c1","author":"ann","text":"hi","created_at":"2026-01-02T03:04:05Z","source":""}`},
		{Op: "close", IssueID: "bd-1"},
		{Op: "delete", IssueID: "bd-1", IssueJSON: "null"},
	}
	for _, row := range rows {
		journal.commit(row)
	}
	return len(rows)
}

// wireClient is bd's own client for base, speaking protocol.
func wireClient(t *testing.T, base string, protocol wire.Protocol) *wire.Client {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	c, err := wire.New(u, nil, wire.Options{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// drain reads n events from WatchEvents(since) through c.
func drain(t *testing.T, c *wire.Client, since int64, n int) []wire.StreamEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.WatchEvents(ctx, since)
	if err != nil {
		t.Fatalf("WatchEvents(%d) over %s: %v", since, c.Protocol(), err)
	}
	defer stream.Close()
	var out []wire.StreamEvent
	for len(out) < n {
		ev, err := stream.Next()
		if err != nil {
			t.Fatalf("Next over %s after %d events: %v", c.Protocol(), len(out), err)
		}
		out = append(out, ev)
	}
	return out
}

// TestBDPChangesStreamIsTheV0Stream: bd's client, following the journal over
// BDP (`pull` on /sys/changes/-/pull, sse), hands back exactly the events it hands
// back over v0's watchEvents: the same seqs, the same names, the same record
// bytes, for every journal op that names an issue, from the start and from a
// resume point. The two memory ops are the whole difference, and the test
// states it exactly: v0 delivers them, BDP delivers neither, and every record
// around them, the one committed after them included, is the same on both.
func TestBDPChangesStreamIsTheV0Stream(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	commitEveryOp(journal)
	memorySeqs := map[int64]bool{
		journal.commit(storage.EventsJournalRow{Op: "memory_remember", Actor: "ann", MemoryJSON: `{"key":"k","content":"v"}`}): true,
		journal.commit(storage.EventsJournalRow{Op: "memory_forget", Actor: "ann", MemoryJSON: `{"key":"k","previous":"v"}`}):  true,
	}
	n := int(journal.commit(storage.EventsJournalRow{Op: "update", IssueID: "bd-2", IssueJSON: `{"id":"bd-2","title":"after the memory records"}`}))

	v0 := wireClient(t, ts.base, wire.ProtocolV0)
	bdp := wireClient(t, ts.base+BDPMountPath, wire.ProtocolBDP)
	for _, since := range []int64{0, 3} {
		all := drain(t, v0, since, n-int(since))
		var want []wire.StreamEvent
		for _, ev := range all {
			if !memorySeqs[ev.Seq] {
				want = append(want, ev)
			}
		}
		if len(all)-len(want) != len(memorySeqs) {
			t.Fatalf("since %d: v0 delivered %d of the %d memory records; it must carry them whole", since, len(all)-len(want), len(memorySeqs))
		}
		got := drain(t, bdp, since, len(want))
		for i := range want {
			if got[i].Seq != want[i].Seq || got[i].Name != want[i].Name || string(got[i].Data) != string(want[i].Data) {
				t.Errorf("since %d, event %d:\n bdp %d %q %s\n  v0 %d %q %s", since, i,
					got[i].Seq, got[i].Name, got[i].Data, want[i].Seq, want[i].Name, want[i].Data)
			}
		}
	}

	// Live: a record committed while the stream is open arrives too.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := bdp.WatchEvents(ctx, int64(n))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	seq := journal.commit(storage.EventsJournalRow{IssueID: "bd-live"})
	ev, err := stream.Next()
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Seq     int64  `json:"seq"`
		IssueID string `json:"issue_id"`
	}
	if err := json.Unmarshal(ev.Data, &rec); err != nil || ev.Seq != seq || rec.Seq != seq || rec.IssueID != "bd-live" {
		t.Errorf("live event = seq %d %s (%v), want seq %d bd-live", ev.Seq, ev.Data, err, seq)
	}
}

// TestBDPChangesStreamFramesChangeEvents: on the wire each record is a
// ChangeEvent whose arm follows the op, carrying the record in `v0`.
func TestBDPChangesStreamFramesChangeEvents(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	n := commitEveryOp(journal)

	ws := openWatch(t, ts, BDPMountPath+bdpChangesPullPath, http.Header{"Format": {"sse"}})
	wantKinds := []string{"created", "updated", "updated", "updated", "updated", "deleted"}
	got := 0
	for got < n {
		frame := ws.next(t)
		if !strings.Contains(frame, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(dataOf(t, frame)), &ev); err != nil {
			t.Fatalf("frame %q: %v", frame, err)
		}
		if ev["kind"] != wantKinds[got] {
			t.Errorf("event %d kind = %v, want %s", got, ev["kind"], wantKinds[got])
		}
		if ord, _ := ev["ordinal"].(float64); int(ord) != got+1 {
			t.Errorf("event %d ordinal = %v", got, ev["ordinal"])
		}
		if _, ok := ev["v0"].(map[string]any); !ok {
			t.Errorf("event %d carries no v0 record: %s", got, frame)
		}
		got++
	}
}

// TestBDPChangesPage is the page transport: the window, the cursor that
// resumes it, `from`, and `head`.
func TestBDPChangesPage(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	n := commitEveryOp(journal)

	read := func(query string) (items []map[string]any, cursor string, head bool) {
		t.Helper()
		status, raw := ts.send(t, http.MethodGet, BDPMountPath+bdpChangesPullPath+query, "", nil)
		if status != http.StatusOK {
			t.Fatalf("pull%s = %d %s", query, status, raw)
		}
		var page struct {
			Items  []map[string]any `json:"items"`
			Cursor *string          `json:"cursor"`
			Head   bool             `json:"head"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || page.Cursor == nil {
			t.Fatalf("pull%s = %s (%v); want a Page with a cursor", query, raw, err)
		}
		return page.Items, *page.Cursor, page.Head
	}

	items, cursor, head := read("?limit=4")
	if len(items) != 4 || head {
		t.Fatalf("first window: %d items, head %v; want 4, not head", len(items), head)
	}
	rest, cursor2, head2 := read("?after=" + url.QueryEscape(cursor))
	if len(rest) != n-4 || !head2 {
		t.Fatalf("resumed window: %d items, head %v; want %d at head", len(rest), head2, n-4)
	}
	if ord, _ := rest[0]["ordinal"].(float64); int(ord) != 5 {
		t.Errorf("resumed at ordinal %v, want 5", rest[0]["ordinal"])
	}
	if empty, cursor3, head3 := read("?after=" + cursor2); len(empty) != 0 || !head3 || cursor3 != cursor2 {
		t.Errorf("caught-up read: %d items, head %v, cursor %q; want none, head, cursor %q", len(empty), head3, cursor3, cursor2)
	}
	if from, _, _ := read("?from=6"); len(from) != 1 || from[0]["kind"] != "deleted" {
		t.Errorf("from=6 = %v, want the one delete", from)
	}
}

// commitAroundMemoryOps writes an issue's create, the two memory ops and the
// issue's close, and returns the seq of the last.
func commitAroundMemoryOps(journal *liveEventsJournal) int64 {
	journal.commit(storage.EventsJournalRow{Op: "create", IssueID: "bd-1", Actor: "ann"})
	journal.commit(storage.EventsJournalRow{Op: "memory_remember", Actor: "ann", MemoryJSON: `{"key":"k","content":"v"}`})
	journal.commit(storage.EventsJournalRow{Op: "memory_forget", Actor: "ann", MemoryJSON: `{"key":"k","previous":"v"}`})
	return journal.commit(storage.EventsJournalRow{Op: "close", IssueID: "bd-1"})
}

// TestBDPChangesPageSkipsMemoryRecords: a memory write names no issue, so the
// page carries no event for it, and the cursor still moves past it. A window
// that holds only memory records is empty and resumes after them.
func TestBDPChangesPageSkipsMemoryRecords(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	last := commitAroundMemoryOps(journal)

	read := func(query string) (items []map[string]any, cursor string, head bool) {
		t.Helper()
		status, raw := ts.send(t, http.MethodGet, BDPMountPath+bdpChangesPullPath+query, "", nil)
		if status != http.StatusOK {
			t.Fatalf("pull%s = %d %s", query, status, raw)
		}
		var page struct {
			Items  []map[string]any `json:"items"`
			Cursor *string          `json:"cursor"`
			Head   bool             `json:"head"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || page.Cursor == nil {
			t.Fatalf("pull%s = %s (%v); want a Page with a cursor", query, raw, err)
		}
		return page.Items, *page.Cursor, page.Head
	}

	items, cursor, head := read("")
	if len(items) != 2 || !head || cursor != strconv.FormatInt(last, 10) {
		t.Fatalf("whole feed: %d items, head %v, cursor %q; want the 2 issue events, head, cursor %d", len(items), head, cursor, last)
	}
	for i, want := range []struct {
		kind    string
		ordinal int
	}{{"created", 1}, {"updated", 4}} {
		subject, _ := items[i]["subject"].(map[string]any)
		if ord, _ := items[i]["ordinal"].(float64); items[i]["kind"] != want.kind || int(ord) != want.ordinal || subject["id"] != "bd-1" {
			t.Errorf("item %d = kind %v, ordinal %v, subject %v; want %s at %d on bd-1", i, items[i]["kind"], items[i]["ordinal"], subject, want.kind, want.ordinal)
		}
	}

	// The window after the create holds the two memory records and nothing else.
	only, cursor2, head2 := read("?after=1&limit=2")
	if len(only) != 0 || head2 || cursor2 != "3" {
		t.Fatalf("memory-only window: %d items, head %v, cursor %q; want none, not head, cursor 3", len(only), head2, cursor2)
	}
	rest, _, head3 := read("?after=" + cursor2)
	if len(rest) != 1 || !head3 || rest[0]["kind"] != "updated" {
		t.Errorf("after the memory records: %v, head %v; want the one close at head", rest, head3)
	}
}

// TestBDPChangesStreamSkipsMemoryRecords: on the sse transport a memory record
// is a frame with its id and no data, which dispatches no event and moves the
// client's last event id past the record.
func TestBDPChangesStreamSkipsMemoryRecords(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	last := commitAroundMemoryOps(journal)

	ws := openWatch(t, ts, BDPMountPath+bdpChangesPullPath, http.Header{"Format": {"sse"}})
	var kinds, ids []string
	for len(ids) < int(last) {
		frame := ws.next(t)
		id := ""
		for _, l := range strings.Split(frame, "\n") {
			if strings.HasPrefix(l, "id:") {
				id = strings.TrimSpace(strings.TrimPrefix(l, "id:"))
			}
		}
		if id == "" {
			continue
		}
		ids = append(ids, id)
		if !strings.Contains(frame, "data:") {
			kinds = append(kinds, "")
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(dataOf(t, frame)), &ev); err != nil {
			t.Fatalf("frame %q: %v", frame, err)
		}
		kind, _ := ev["kind"].(string)
		kinds = append(kinds, kind)
	}
	if got, want := strings.Join(ids, ","), "1,2,3,4"; got != want {
		t.Errorf("frame ids = %s, want %s", got, want)
	}
	if got, want := strings.Join(kinds, ","), "created,,,updated"; got != want {
		t.Errorf("frame kinds = %q, want %q (no data on the two memory records)", got, want)
	}
}

// TestBDPChangesRefusals: the request errors are Core's, and the journal's
// own refusals are Core Problems carrying v0's problem.
func TestBDPChangesRefusals(t *testing.T) {
	journal := &liveEventsJournal{}
	ts := changesServer(t, journal, true)
	commitEveryOp(journal)

	for _, tc := range []struct {
		query   string
		headers map[string]string
		status  int
		code    string
	}{
		{"?after=1&from=1", nil, 400, "malformed-request"},
		{"?after=x", nil, 400, "invalid-parameter"},
		{"?from=0", nil, 400, "invalid-parameter"},
		{"?limit=0", nil, 400, "invalid-parameter"},
		{"?since=0", nil, 400, "invalid-parameter"},
		{"", map[string]string{"format": "jsonl"}, 400, "invalid-parameter"},
		{"?limit=2", map[string]string{"format": "sse"}, 400, "invalid-parameter"},
	} {
		status, raw := ts.send(t, http.MethodGet, BDPMountPath+bdpChangesPullPath+tc.query, "", tc.headers)
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &p)
		if status != tc.status || p.Code != tc.code {
			t.Errorf("pull%s %v = %d %s, want %d %s", tc.query, tc.headers, status, raw, tc.status, tc.code)
		}
	}

	// Pruned past: cursor-expired, with v0's truncation problem inside, and
	// bd's client reads it back as v0's 410.
	journal.prune(4)
	for _, headers := range []map[string]string{nil, {"format": "sse"}} {
		status, raw := ts.send(t, http.MethodGet, BDPMountPath+bdpChangesPullPath+"?after=0", "", headers)
		var p struct {
			Code string `json:"code"`
			V0   struct {
				Code string `json:"code"`
			} `json:"v0"`
		}
		_ = json.Unmarshal(raw, &p)
		if status != http.StatusGone || p.Code != "cursor-expired" || p.V0.Code != "events_journal_truncated" {
			t.Errorf("pull after a prune %v = %d %s", headers, status, raw)
		}
	}
	_, err := wireClient(t, ts.base+BDPMountPath, wire.ProtocolBDP).WatchEvents(context.Background(), 0)
	var prob *wire.ProblemError
	if !errors.As(err, &prob) || prob.Status != http.StatusGone || prob.Code != "events_journal_truncated" {
		t.Errorf("WatchEvents over BDP after a prune = %v, want v0's 410 events_journal_truncated", err)
	}

	// No journal: the channel does not exist here.
	off := changesServer(t, &liveEventsJournal{}, false)
	status, raw := off.send(t, http.MethodGet, BDPMountPath+bdpChangesPullPath, "", nil)
	if status != http.StatusNotFound {
		t.Errorf("pull with the journal off = %d %s, want 404", status, raw)
	}
	_, err = wireClient(t, off.base+BDPMountPath, wire.ProtocolBDP).WatchEvents(context.Background(), 0)
	if !errors.As(err, &prob) || prob.Status != http.StatusConflict || prob.Code != "events_journal_disabled" {
		t.Errorf("WatchEvents over BDP with the journal off = %v, want v0's 409 events_journal_disabled", err)
	}
}

// TestBDPChangesAdvertised: discovery links the changefeed and the
// capabilities offer pull with sse only.
func TestBDPChangesAdvertised(t *testing.T) {
	ts := changesServer(t, &liveEventsJournal{}, true)
	_, raw := ts.send(t, http.MethodGet, BDPMountPath+"/", "", nil)
	var d struct {
		Links struct {
			Changes string `json:"changes"`
		} `json:"links"`
	}
	if json.Unmarshal(raw, &d) != nil || d.Links.Changes != ts.base+BDPMountPath+bdpChangesPath {
		t.Errorf("discovery = %s, want links.changes = %s", raw, ts.base+BDPMountPath+bdpChangesPath)
	}
	_, raw = ts.send(t, http.MethodGet, BDPMountPath+"/sys/capabilities", "", nil)
	var c struct {
		Body struct {
			Core struct {
				Pull *struct {
					SSE, JSONL, Filter, Selector bool
				} `json:"pull"`
			} `json:"core"`
		} `json:"body"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Body.Core.Pull == nil || !c.Body.Core.Pull.SSE || c.Body.Core.Pull.JSONL {
		t.Errorf("capabilities = %s, want core.pull {sse: true, jsonl: false}", raw)
	}
}

// TestBDPChangesDescriptor: a bare GET on the changefeed is `get` of its
// descriptor (core.lumen#pull, gastownhall/bdp#649), the intrinsic
// rep<Channel> Core reserves at /sys/changes: a source of core's
// ChangeEvent, cited at the pinned commit, broadcast, kept for the
// journal's retain-rows floor.
func TestBDPChangesDescriptor(t *testing.T) {
	ts := newTestServer(t, rolesConfig(Config{EventsJournal: &liveEventsJournal{}, EventsJournalEnabled: true, Protocol: ServeProtocolBoth, EventsJournalRetainRows: 1234}))
	status, hdr, body := ts.bdpDo(t, http.MethodGet, BDPMountPath+bdpChangesPath, "")
	if status != http.StatusOK {
		t.Fatalf("GET %s = %d %v, want 200", bdpChangesPath, status, body)
	}
	if got := hdr.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	want := map[string]any{
		"id":           map[string]any{"id": "sys/changes"},
		"type":         "channel",
		"storageClass": "intrinsic",
		"body": map[string]any{
			"memberName": "sys/changes",
			"pullSchema": map[string]any{
				"kind": "json-type",
				"jsonSchema": map[string]any{
					"kind": "url",
					"url":  "https://raw.githubusercontent.com/gastownhall/bdp/" + bdpSpecCommit + "/specs/generated/schema/core.schema.json",
				},
				"id": "#/$defs/ChangeEvent",
			},
			"direction":   "source",
			"retention":   map[string]any{"kind": "window", "by": "count", "amount": float64(1234)},
			"cardinality": "broadcast",
		},
	}
	got, _ := json.Marshal(body)
	wantRaw, _ := json.Marshal(want)
	if string(got) != string(wantRaw) {
		t.Errorf("descriptor =\n%s\nwant\n%s", got, wantRaw)
	}

	// No floor promises nothing: a count window of zero, never forever.
	zero := newTestServer(t, rolesConfig(Config{EventsJournal: &liveEventsJournal{}, EventsJournalEnabled: true, Protocol: ServeProtocolBDP, EventsJournalRetainRows: -1}))
	_, _, body = zero.bdpDo(t, http.MethodGet, BDPMountPath+bdpChangesPath, "")
	b, _ := body["body"].(map[string]any)
	if r, _ := json.Marshal(b["retention"]); string(r) != `{"amount":0,"by":"count","kind":"window"}` {
		t.Errorf("retention with no floor = %s, want a zero count window", r)
	}
}

// TestBDPChangesDescriptorRefusals: get here offers no selector and no
// revision, and the descriptor takes no other method: each is a Core Problem.
// A workspace whose journal is off has no changefeed, so no descriptor.
func TestBDPChangesDescriptorRefusals(t *testing.T) {
	off := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	if status, _, body := off.bdpDo(t, http.MethodGet, BDPMountPath+bdpChangesPath, ""); status != http.StatusNotFound || body["code"] != "resource-not-found" {
		t.Errorf("GET %s with the journal off = %d %v, want 404 resource-not-found", bdpChangesPath, status, body["code"])
	}
	ts := newTestServer(t, rolesConfig(Config{EventsJournal: &liveEventsJournal{}, EventsJournalEnabled: true, Protocol: ServeProtocolBoth}))
	for _, tc := range []struct {
		method, query string
		status        int
		code          string
	}{
		{http.MethodGet, "?select=body", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "?include=/body", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "?omit=/body", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "?expand=x", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "?revision=1", http.StatusBadRequest, "invalid-parameter"},
		{http.MethodGet, "?after=0", http.StatusBadRequest, "invalid-parameter"},
		// The writes are primitives bd serve does not offer anywhere.
		{http.MethodPut, "", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodPatch, "", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodDelete, "", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodPost, "", http.StatusNotFound, "resource-not-found"},
	} {
		status, hdr, body := ts.bdpDo(t, tc.method, BDPMountPath+bdpChangesPath+tc.query, "")
		if status != tc.status || body["code"] != tc.code {
			t.Errorf("%s %s%s = %d %v, want %d %s", tc.method, bdpChangesPath, tc.query, status, body["code"], tc.status, tc.code)
			continue
		}
		if got := hdr.Get("Content-Type"); got != "application/problem+json" {
			t.Errorf("%s %s%s: Content-Type = %q", tc.method, bdpChangesPath, tc.query, got)
		}
	}
}
