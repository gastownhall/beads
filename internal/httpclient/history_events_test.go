package httpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/eventsjournal"
	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/journalops"
)

// The derivation's rule table (history_events.go deriveHistory), one case
// per rule and per edge case, plus the transport's
// behavior against a stub wire: paging, the response-size shrink, the 410
// restart, the one-request 409, the missing id and --limit.

// historyTimeline builds one issue's journal records the way the server's
// write paths journal them: every record carries the issue as the mutation
// left it. Each record is one second after the last, so a case can read its
// events' created_at off the seq.
type historyTimeline struct {
	t     *testing.T
	id    string
	seq   int64
	start time.Time
	rows  []journalops.Row
	state map[string]any
	raw   string
}

func newHistoryTimeline(t *testing.T, id string) *historyTimeline {
	t.Helper()
	return &historyTimeline{t: t, id: id, start: time.Date(2026, 11, 17, 21, 0, 0, 0, time.UTC)}
}

// ts is seq's record time: whole seconds plus a sub-second part the derived
// created_at must drop.
func (tl *historyTimeline) ts(seq int64) string {
	return tl.start.Add(time.Duration(seq)*time.Second + 581923*time.Microsecond).Format(time.RFC3339Nano)
}

// at is seq's record time at whole seconds, the created_at its events carry.
func (tl *historyTimeline) at(seq int64) time.Time {
	return tl.start.Add(time.Duration(seq) * time.Second)
}

// set applies kv (name, value pairs; a nil value removes the member) to the
// current state and returns the new raw snapshot.
func (tl *historyTimeline) set(kv ...any) string {
	tl.t.Helper()
	next := map[string]any{}
	for k, v := range tl.state {
		next[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		name := kv[i].(string)
		if kv[i+1] == nil {
			delete(next, name)
			continue
		}
		next[name] = kv[i+1]
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		tl.t.Fatalf("marshal snapshot: %v", err)
	}
	tl.state, tl.raw = next, string(encoded)
	return tl.raw
}

func (tl *historyTimeline) record(op, actor, issue, dep, comment string) int64 {
	tl.seq++
	tl.rows = append(tl.rows, journalops.Row{
		Seq: tl.seq, TS: tl.ts(tl.seq), Op: op, IssueID: tl.id, Actor: actor,
		IssueJSON: issue, DepJSON: dep, CommentJSON: comment,
	})
	return tl.seq
}

// create journals a create of a fresh issue carrying kv.
func (tl *historyTimeline) create(actor string, kv ...any) int64 {
	tl.state, tl.raw = nil, ""
	base := []any{"id", tl.id, "title", "a bead", "status", "open", "priority", 2, "issue_type", "task",
		"created_at", tl.ts(tl.seq + 1), "updated_at", tl.ts(tl.seq + 1)}
	raw := tl.set(append(base, kv...)...)
	return tl.record(historyOpCreate, actor, raw, "", "")
}

// update journals an update applying kv.
func (tl *historyTimeline) update(actor string, kv ...any) int64 {
	raw := tl.set(append([]any{"updated_at", tl.ts(tl.seq + 1)}, kv...)...)
	return tl.record(historyOpUpdate, actor, raw, "", "")
}

// upsert journals the synthetic create an import upsert writes for a row that
// already exists.
func (tl *historyTimeline) upsert(actor string, kv ...any) int64 {
	raw := tl.set(append([]any{"updated_at", tl.ts(tl.seq + 1)}, kv...)...)
	return tl.record(historyOpCreate, actor, raw, "", "")
}

// close journals bd close.
func (tl *historyTimeline) close(actor, reason string) int64 {
	raw := tl.set("status", "closed", "close_reason", reason, "closed_at", tl.ts(tl.seq+1),
		"heartbeat_at", nil, "lease_expires_at", nil)
	return tl.record(historyOpClose, actor, raw, "", "")
}

// comment journals a comment write; kv is a state change the record carries.
func (tl *historyTimeline) comment(actor, source, text string, kv ...any) int64 {
	raw := tl.set(kv...)
	payload, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("c%d", tl.seq+1), "author": actor, "text": text,
		"created_at": tl.ts(tl.seq + 1), "source": source})
	return tl.record(historyOpComment, actor, raw, "", string(payload))
}

func (tl *historyTimeline) dep(op, actor, kind, target string, withState bool) int64 {
	payload, _ := json.Marshal(map[string]any{"kind": kind, "target": target, "metadata": ""})
	issue := ""
	if withState {
		issue = tl.raw
	}
	return tl.record(op, actor, issue, string(payload), "")
}

// remove journals a delete: the issue is null.
func (tl *historyTimeline) remove(actor string) int64 {
	tl.state, tl.raw = nil, ""
	return tl.record(historyOpDelete, actor, "", "", "")
}

// wantEvent is one expected derived event.
type wantEvent struct {
	seq     int64
	n       int
	typ     types.EventType
	actor   string
	old     *string
	new     *string
	comment *string
}

func sp(s string) *string { return &s }

func historyPtrString(p *string) string {
	if p == nil {
		return "<absent>"
	}
	return strconv.Quote(*p)
}

// assertHistory compares derived events (chronological) with want.
func assertHistory(t *testing.T, tl *historyTimeline, got []*types.Event, want []wantEvent) {
	t.Helper()
	render := func(events []*types.Event) string {
		var b strings.Builder
		for _, e := range events {
			fmt.Fprintf(&b, "\n  %s %s actor=%q old=%s new=%s comment=%s at=%s",
				e.ID, e.EventType, e.Actor, historyPtrString(e.OldValue), historyPtrString(e.NewValue),
				historyPtrString(e.Comment), e.CreatedAt.Format(time.RFC3339Nano))
		}
		return b.String()
	}
	if len(got) != len(want) {
		t.Fatalf("derived %d events, want %d:%s", len(got), len(want), render(got))
	}
	for i, w := range want {
		e := got[i]
		wantID := fmt.Sprintf("%d.%d", w.seq, w.n)
		if e.ID != wantID || e.EventType != w.typ || e.Actor != w.actor || e.IssueID != tl.id {
			t.Errorf("event %d = %s %s actor=%q issue=%s, want %s %s actor=%q issue=%s", i,
				e.ID, e.EventType, e.Actor, e.IssueID, wantID, w.typ, w.actor, tl.id)
		}
		if historyPtrString(e.OldValue) != historyPtrString(w.old) {
			t.Errorf("event %d (%s) old_value = %s, want %s", i, w.typ, historyPtrString(e.OldValue), historyPtrString(w.old))
		}
		if historyPtrString(e.NewValue) != historyPtrString(w.new) {
			t.Errorf("event %d (%s) new_value = %s, want %s", i, w.typ, historyPtrString(e.NewValue), historyPtrString(w.new))
		}
		if historyPtrString(e.Comment) != historyPtrString(w.comment) {
			t.Errorf("event %d (%s) comment = %s, want %s", i, w.typ, historyPtrString(e.Comment), historyPtrString(w.comment))
		}
		if !e.CreatedAt.Equal(tl.at(w.seq)) || e.CreatedAt.Nanosecond() != 0 {
			t.Errorf("event %d (%s) created_at = %s, want %s (the record's ts at whole seconds)", i, w.typ,
				e.CreatedAt.Format(time.RFC3339Nano), tl.at(w.seq).Format(time.RFC3339))
		}
	}
}

func TestDeriveHistoryRules(t *testing.T) {
	type result struct {
		want     []wantEvent
		complete bool
		since    int64 // seq of the life's first retained record; 0 when none
	}
	for _, tc := range []struct {
		name  string
		build func(tl *historyTimeline) result
	}{
		{
			name: "rule 1: a create is created plus one label_added per label",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "labels", []string{"api", "backend"})
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{s, 2, types.EventLabelAdded, "alice", nil, nil, sp("Added label: api")},
					{s, 3, types.EventLabelAdded, "alice", nil, nil, sp("Added label: backend")},
				}}
			},
		},
		{
			name: "rule 2: a close is closed with the reason",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.close("bob", "done")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
				}}
			},
		},
		{
			name: "rule 2: a blocked issue's close journals its derived update first, and is closed once",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "is_blocked", true)
				tl.update("bob", "status", "closed", "is_blocked", nil, "close_reason", "done", "closed_at", tl.ts(2))
				c := tl.close("bob", "done")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
				}}
			},
		},
		{
			name: "rule 3: a blocked issue closed by an update is closed once, update-shaped",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "is_blocked", true)
				u := tl.update("bob", "status", "closed", "is_blocked", nil, "closed_at", tl.ts(2))
				tl.update("bob")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{u, 1, types.EventClosed, "bob", sp(`{"status":"open"}`), sp(`{"status":"closed"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: a claim arms a lease and is claimed, the assignee in both values",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.update("agent-a1", "status", "in_progress", "assignee", "agent-a1",
					"started_at", tl.ts(2), "heartbeat_at", tl.ts(2), "lease_expires_at", tl.ts(300))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClaimed, "agent-a1", sp(`{"assignee":null,"status":"open"}`), sp(`{"assignee":"agent-a1","status":"in_progress"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: a re-claim that keeps the assignee still names it",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "assignee", "agent-a1")
				c := tl.update("agent-a1", "status", "in_progress", "heartbeat_at", tl.ts(2), "lease_expires_at", tl.ts(300))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClaimed, "agent-a1", sp(`{"assignee":"agent-a1","status":"open"}`), sp(`{"assignee":"agent-a1","status":"in_progress"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: a guarded assignment arms no lease and is status_changed",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				u := tl.update("usr_dev", "status", "in_progress", "assignee", "agent-a1", "started_at", tl.ts(2))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{u, 1, types.EventStatusChanged, "usr_dev", sp(`{"assignee":null,"status":"open"}`), sp(`{"assignee":"agent-a1","status":"in_progress"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: a closing update names the session it was given, and only then",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.update("bob", "status", "closed", "closed_at", tl.ts(2), "closed_by_session", "sess-1")
				r := tl.update("bob", "status", "open", "closed_at", nil, "closed_by_session", nil)
				c2 := tl.update("bob", "status", "closed", "closed_at", tl.ts(4))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(`{"closed_by_session":null,"status":"open"}`), sp(`{"closed_by_session":"sess-1","status":"closed"}`), nil},
					{r, 1, types.EventReopened, "bob", sp(`{"status":"closed"}`), sp(`{"status":"open"}`), nil},
					{c2, 1, types.EventClosed, "bob", sp(`{"status":"open"}`), sp(`{"status":"closed"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: an update into closed is closed and out of closed is reopened, both update-shaped",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.update("bob", "status", "closed", "closed_at", tl.ts(2))
				r := tl.update("bob", "status", "open", "closed_at", nil, "assignee", "carol")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(`{"status":"open"}`), sp(`{"status":"closed"}`), nil},
					{r, 1, types.EventReopened, "bob", sp(`{"assignee":null,"status":"closed"}`), sp(`{"assignee":"carol","status":"open"}`), nil},
				}}
			},
		},
		{
			name: "rule 3: an unclaim clears the assignee, which reads as empty",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.update("agent-a1", "status", "in_progress", "assignee", "agent-a1",
					"started_at", tl.ts(2), "heartbeat_at", tl.ts(2), "lease_expires_at", tl.ts(300))
				u := tl.update("agent-a1", "status", "open", "assignee", nil, "started_at", nil,
					"heartbeat_at", nil, "lease_expires_at", nil)
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClaimed, "agent-a1", sp(`{"assignee":null,"status":"open"}`), sp(`{"assignee":"agent-a1","status":"in_progress"}`), nil},
					{u, 1, types.EventStatusChanged, "agent-a1", sp(`{"assignee":"agent-a1","status":"in_progress"}`), sp(`{"assignee":"","status":"open"}`), nil},
				}}
			},
		},
		{
			name: "rule 4: other members are updated with the changed ones, a cleared time as null",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "due_at", "2026-12-01T00:00:00Z")
				u := tl.update("bob", "notes", "first pass", "priority", 1)
				d := tl.update("bob", "due_at", nil)
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{u, 1, types.EventUpdated, "bob", sp(`{"notes":null,"priority":2}`), sp(`{"notes":"first pass","priority":1}`), nil},
					{d, 1, types.EventUpdated, "bob", sp(`{"due_at":"2026-12-01T00:00:00Z"}`), sp(`{"due_at":null}`), nil},
				}}
			},
		},
		{
			name: "rule 5: a label set change is label_added and label_removed",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "labels", []string{"api"})
				a := tl.update("bob", "labels", []string{"api", "urgent"})
				r := tl.update("bob", "labels", []string{"urgent"})
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{s, 2, types.EventLabelAdded, "alice", nil, nil, sp("Added label: api")},
					{a, 1, types.EventLabelAdded, "bob", nil, nil, sp("Added label: urgent")},
					{r, 1, types.EventLabelRemoved, "bob", nil, nil, sp("Removed label: api")},
				}}
			},
		},
		{
			name: "rule 6: a heartbeat re-arming a hand-doled claim is lease_rearmed, and only then",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				d := tl.update("usr_dev", "status", "in_progress", "assignee", "agent-a2", "started_at", tl.ts(2))
				h := tl.update("agent-a2", "heartbeat_at", tl.ts(3), "lease_expires_at", tl.ts(300))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{d, 1, types.EventStatusChanged, "usr_dev", sp(`{"assignee":null,"status":"open"}`), sp(`{"assignee":"agent-a2","status":"in_progress"}`), nil},
					{h, 1, types.EventLeaseRearmed, "agent-a2", sp(""), sp("agent-a2"), nil},
				}}
			},
		},
		{
			name: "rule 7: an is_blocked recompute or a timestamp alone is nothing",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				tl.update("bob", "is_blocked", true)
				tl.update("carol", "is_blocked", nil)
				tl.update("carol", "updated_at", tl.ts(9))
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
				}}
			},
		},
		{
			name: "rule 8: the served reopen journals its comment first, and the comment carries the reopen",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.close("bob", "done")
				r := tl.comment("bob", "audit", "regressed", "status", "open", "close_reason", nil, "closed_at", nil)
				tl.update("bob")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
					{r, 1, types.EventReopened, "bob", sp(""), sp("regressed"), nil},
					{r, 2, types.EventCommented, "bob", nil, nil, sp("regressed")},
				}}
			},
		},
		{
			name: "rule 8: the store-level reopen writes the row first, and is reopened once",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c := tl.close("bob", "done")
				u := tl.update("bob", "status", "open", "close_reason", nil, "closed_at", nil)
				m := tl.comment("bob", "audit", "regressed")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
					{u, 1, types.EventReopened, "bob", sp(`{"status":"closed"}`), sp(`{"status":"open"}`), nil},
					{m, 1, types.EventCommented, "bob", nil, nil, sp("regressed")},
				}}
			},
		},
		{
			name: "close, reopen and re-close in one second keep their commit order",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				c1 := tl.close("bob", "done")
				r := tl.comment("bob", "audit", "again", "status", "open", "close_reason", nil, "closed_at", nil)
				tl.update("bob")
				c2 := tl.close("bob", "done again")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{c1, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
					{r, 1, types.EventReopened, "bob", sp(""), sp("again"), nil},
					{r, 2, types.EventCommented, "bob", nil, nil, sp("again")},
					{c2, 1, types.EventClosed, "bob", sp(""), sp("done again"), nil},
				}}
			},
		},
		{
			name: "rule 9: a structured comment is nothing",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				tl.comment("bob", "structured", "looks good")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
				}}
			},
		},
		{
			name: "rule 10: dependency edits are named, and a source-less removal is not",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				a := tl.dep(historyOpDepAdd, "bob", "blocks", "hx-9", true)
				r := tl.dep(historyOpDepRemove, "bob", "blocks", "hx-9", true)
				tl.dep(historyOpDepRemove, "bob", "parent-child", "hx-7", false)
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{a, 1, types.EventDependencyAdded, "bob", sp(""), sp("Added dependency: " + tl.id + " blocks hx-9"), nil},
					{r, 1, types.EventDependencyRemoved, "bob", sp(""), sp("Removed dependency on hx-9"), nil},
				}}
			},
		},
		{
			name: "rule 11: a delete clears the history, and a later create starts a new one",
			build: func(tl *historyTimeline) result {
				tl.create("alice")
				tl.close("alice", "done")
				tl.remove("alice")
				s := tl.create("carol")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "carol", sp(""), sp(""), nil},
				}}
			},
		},
		{
			name: "a first record that is not the creation is a baseline, and the history is partial",
			build: func(tl *historyTimeline) result {
				tl.state = map[string]any{"id": tl.id, "title": "old bead", "status": "open", "priority": 2,
					"created_at": "2026-09-01T00:00:00Z"}
				raw := tl.set()
				tl.seq++
				first := tl.seq
				tl.rows = append(tl.rows, journalops.Row{Seq: first, TS: tl.ts(first), Op: historyOpUpdate, IssueID: tl.id, Actor: "alice", IssueJSON: raw})
				u := tl.update("bob", "title", "renamed bead")
				return result{complete: false, since: first, want: []wantEvent{
					{u, 1, types.EventUpdated, "bob", sp(`{"title":"old bead"}`), sp(`{"title":"renamed bead"}`), nil},
				}}
			},
		},
		{
			name: "a first record that is a close is still closed, and the history is partial",
			build: func(tl *historyTimeline) result {
				tl.state = map[string]any{"id": tl.id, "title": "old bead", "status": "in_progress", "priority": 2}
				c := tl.close("bob", "done")
				return result{complete: false, since: c, want: []wantEvent{
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
				}}
			},
		},
		{
			name: "an import upsert's synthetic create is compared, not a second created",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "labels", []string{"api"})
				u := tl.upsert("importer", "title", "imported title", "labels", []string{"api", "imported"})
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{s, 2, types.EventLabelAdded, "alice", nil, nil, sp("Added label: api")},
					{u, 1, types.EventUpdated, "importer", sp(`{"title":"a bead"}`), sp(`{"title":"imported title"}`), nil},
					{u, 2, types.EventLabelAdded, "importer", nil, nil, sp("Added label: imported")},
				}}
			},
		},
		{
			name: "a persistence move names nothing, and a wisp's events spell unset values as wisp_events does",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice", "ephemeral", true, "storage_class", "ephemeral", "labels", []string{"w"})
				u := tl.update("bob", "notes", "kept")
				tl.update("bob", "ephemeral", nil, "storage_class", nil, "no_history", nil)
				c := tl.close("bob", "done")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), sp("")},
					{s, 2, types.EventLabelAdded, "alice", sp(""), sp(""), sp("Added label: w")},
					{u, 1, types.EventUpdated, "bob", sp(`{"notes":null}`), sp(`{"notes":"kept"}`), sp("")},
					{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
				}}
			},
		},
		{
			name: "a change the read could not see is credited to no later record",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				tl.seq++
				tl.rows = append(tl.rows, journalops.Row{Seq: tl.seq, Op: historyOpUnreadable})
				tl.update("carol", "title", "changed by the unread record and this one")
				u := tl.update("dave", "priority", 1)
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{u, 1, types.EventUpdated, "dave", sp(`{"priority":2}`), sp(`{"priority":1}`), nil},
				}}
			},
		},
		{
			name: "an update without the issue's state is a gap the next one does not cross",
			build: func(tl *historyTimeline) result {
				s := tl.create("alice")
				tl.record(historyOpUpdate, "bob", "", "", "")
				tl.update("carol", "notes", "after the stateless record")
				u := tl.update("dave", "priority", 1)
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
					{u, 1, types.EventUpdated, "dave", sp(`{"priority":2}`), sp(`{"priority":1}`), nil},
				}}
			},
		},
		{
			name: "every event carries its own record's actor",
			build: func(tl *historyTimeline) result {
				s := tl.create("usr_creator")
				c := tl.close("usr_closer", "")
				return result{complete: true, since: s, want: []wantEvent{
					{s, 1, types.EventCreated, "usr_creator", sp(""), sp(""), nil},
					{c, 1, types.EventClosed, "usr_closer", sp(""), sp(""), nil},
				}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tl := newHistoryTimeline(t, "hx-1")
			want := tc.build(tl)
			derived := deriveHistory(tl.id, tl.rows, nil)
			assertHistory(t, tl, derived.events, want.want)
			if derived.complete != want.complete {
				t.Errorf("complete = %v, want %v", derived.complete, want.complete)
			}
			if want.since > 0 && derived.since != tl.ts(want.since) {
				t.Errorf("since = %q, want record %d's ts %q", derived.since, want.since, tl.ts(want.since))
			}
		})
	}
}

// TestDeriveHistoryCarriesARenamedIDsHistory pins the splice: the old id's
// events come first, relabeled with the new id as a local rename's cascade
// relabels them, then one `renamed`; the edges the rename re-added are not
// dependency_added, and an edge added later is.
func TestDeriveHistoryCarriesARenamedIDsHistory(t *testing.T) {
	old := newHistoryTimeline(t, "hx-old")
	s := old.create("alice", "labels", []string{"api"})
	c := old.close("bob", "done")
	old.dep(historyOpDepRemove, "carol", "blocks", "hx-9", false)
	prior := deriveHistory(old.id, old.rows, nil)

	tl := newHistoryTimeline(t, "hx-new")
	tl.seq = old.seq + 1 // the delete of hx-old
	r := tl.record(historyOpCreate, "carol", strings.Replace(old.raw, `"id":"hx-old"`, `"id":"hx-new"`, 1), "", "")
	tl.raw = tl.rows[len(tl.rows)-1].IssueJSON
	tl.dep(historyOpDepAdd, "carol", "blocks", "hx-9", true) // the rename's re-add
	later := tl.dep(historyOpDepAdd, "carol", "blocks", "hx-10", true)

	derived := deriveHistory(tl.id, tl.rows, map[int64]*historyRename{
		r: {from: "hx-old", prior: prior, edges: []historyDep{{Kind: "blocks", Target: "hx-9"}}},
	})
	assertHistory(t, tl, derived.events, []wantEvent{
		{s, 1, types.EventCreated, "alice", sp(""), sp(""), nil},
		{s, 2, types.EventLabelAdded, "alice", nil, nil, sp("Added label: api")},
		{c, 1, types.EventClosed, "bob", sp(""), sp("done"), nil},
		{r, 1, historyEventRenamed, "carol", sp("hx-old"), sp("hx-new"), nil},
		{later, 1, types.EventDependencyAdded, "carol", sp(""), sp("Added dependency: hx-new blocks hx-10"), nil},
	})
	if !derived.complete || derived.since != old.ts(s) {
		t.Errorf("complete=%v since=%q, want the old id's creation (%q) to complete the history", derived.complete, derived.since, old.ts(s))
	}
}

func TestHistoryNewestFirstAndLimit(t *testing.T) {
	events := []*types.Event{{ID: "1.1"}, {ID: "2.1"}, {ID: "2.2"}, {ID: "3.1"}}
	ids := func(events []*types.Event) []string {
		var out []string
		for _, e := range events {
			out = append(out, e.ID)
		}
		return out
	}
	if got := ids(historyNewestFirst(events, 0)); !slices.Equal(got, []string{"3.1", "2.2", "2.1", "1.1"}) {
		t.Errorf("newest first = %v", got)
	}
	if got := ids(historyNewestFirst(events, 2)); !slices.Equal(got, []string{"3.1", "2.2"}) {
		t.Errorf("--limit 2 = %v, want the two newest", got)
	}
	if got := historyNewestFirst(nil, 5); got != nil {
		t.Errorf("no events = %v, want nil (which prints null)", got)
	}
}

// historyStubJournal is a stub wire serving getIssue and listEvents from
// memory, recording every request.
type historyStubJournal struct {
	t        *testing.T
	exists   map[string]bool
	records  []apigen.EventRecord
	floor    int64 // the lowest retained seq; 0 keeps everything
	disabled bool
	// refuse, when set, answers a listEvents request instead of the journal.
	refuse   func(since int64, limit int) error
	requests []string
}

func (j *historyStubJournal) head() int64 {
	if len(j.records) == 0 {
		return 0
	}
	return j.records[len(j.records)-1].Seq
}

func (j *historyStubJournal) store(t *testing.T) *Store {
	t.Helper()
	return New(testTarget(t), &fakeWire{
		res:       &apigen.ContextResponse{},
		preflight: func(context.Context, string) error { return nil },
		do:        j.do,
	}, nil)
}

func (j *historyStubJournal) do(_ context.Context, req wire.Request, out any) error {
	switch req.Op {
	case wire.OpGetIssue:
		j.requests = append(j.requests, "getIssue "+req.IssueID)
		if !j.exists[req.IssueID] {
			return &wire.ProblemError{Op: req.Op, Status: http.StatusNotFound, Code: "not_found", Err: issueops.ErrNotFound}
		}
		details := out.(*types.IssueDetails)
		details.Issue = types.Issue{ID: req.IssueID, Title: "t"}
		details.Revision = "1"
		return nil
	case wire.OpListEvents:
		since, _ := strconv.ParseInt(req.Query.Get("since"), 10, 64)
		limit, _ := strconv.Atoi(req.Query.Get("limit"))
		j.requests = append(j.requests, fmt.Sprintf("listEvents since=%d limit=%d", since, limit))
		if j.disabled {
			return &wire.ProblemError{Op: req.Op, Status: http.StatusConflict, Code: "events_journal_disabled",
				Detail: "the events journal is not enabled; set `events-journal true` and restart the server", Err: wire.ErrEventsJournalDisabled}
		}
		if j.refuse != nil {
			if err := j.refuse(since, limit); err != nil {
				return err
			}
		}
		head := j.head()
		if j.floor > 0 && since+1 < j.floor {
			s, f, h := since, j.floor, head
			return &wire.ProblemError{Op: req.Op, Status: http.StatusGone, Code: "events_journal_truncated",
				Since: &s, Floor: &f, Head: &h, Err: wire.ErrEventsJournalTruncated}
		}
		page := out.(*apigen.EventsPage)
		page.Head = head
		page.Records = []apigen.EventRecord{}
		for _, record := range j.records {
			if record.Seq > since && len(page.Records) < limit {
				page.Records = append(page.Records, record)
			}
		}
		return nil
	}
	j.t.Fatalf("unexpected dispatch of %s", req.Op)
	return nil
}

// load puts timeline rows on the stub's journal.
func (j *historyStubJournal) load(rows ...[]journalops.Row) {
	for _, set := range rows {
		for _, row := range set {
			j.records = append(j.records, eventsjournal.NewRecord(row))
		}
	}
	slices.SortFunc(j.records, func(a, b apigen.EventRecord) int { return int(a.Seq - b.Seq) })
}

// filler returns n records of other issues starting at seq from, each with a
// payload of size bytes, so paging and sizing have something to cross.
func historyFiller(from int64, n, size int) []journalops.Row {
	var rows []journalops.Row
	pad := strings.Repeat("x", size)
	for i := 0; i < n; i++ {
		seq := from + int64(i)
		rows = append(rows, journalops.Row{Seq: seq, TS: time.Date(2026, 11, 17, 20, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
			Op: historyOpUpdate, IssueID: fmt.Sprintf("other-%d", seq), Actor: "x",
			IssueJSON: `{"id":"other","description":"` + pad + `"}`})
	}
	return rows
}

func TestIterEventsAnswersAMissingIDInOneRequest(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{}}
	tl := newHistoryTimeline(t, "hx-1")
	tl.create("alice")
	j.load(tl.rows)
	s := j.store(t)
	var notes bytes.Buffer
	events := collectHistoryForTest(t, s, WithHistoryNotes(context.Background(), &notes), "hx-404", 0)
	if events != nil {
		t.Errorf("a missing id derived %d events, want none (null)", len(events))
	}
	if !slices.Equal(j.requests, []string{"getIssue hx-404"}) {
		t.Errorf("a missing id sent %v, want exactly one getIssue and no journal read", j.requests)
	}
	if notes.Len() != 0 {
		t.Errorf("a missing id printed a note: %q", notes.String())
	}
}

func TestIterEventsPagesTheJournalAndSizesPagesFromTheRecords(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
	tl := newHistoryTimeline(t, "hx-1")
	tl.seq = 450
	created := tl.create("alice")
	closed := tl.close("bob", "done")
	// 450 filler records of ~20 KiB before the issue and 5000 small ones after:
	// the first page is historyPageStart records, the next pages follow the
	// observed record size.
	j.load(historyFiller(1, 450, 20<<10), tl.rows, historyFiller(closed+1, 5000, 10))
	s := j.store(t)
	events := collectHistoryForTest(t, s, context.Background(), "hx-1", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventClosed, types.EventCreated}) {
		t.Fatalf("events = %v, want closed, created (newest first)", got)
	}
	if events[0].ID != fmt.Sprintf("%d.1", closed) || events[1].ID != fmt.Sprintf("%d.1", created) {
		t.Errorf("event ids = %s, %s", events[0].ID, events[1].ID)
	}
	if j.requests[1] != "listEvents since=0 limit=200" {
		t.Errorf("first page = %q, want since=0 limit=%d", j.requests[1], historyPageStart)
	}
	// ~20 KiB records size the second page to the budget (about 400 records);
	// the small ones then open the page up to its maximum.
	second := j.requests[2]
	if !strings.HasPrefix(second, "listEvents since=200 limit=") {
		t.Fatalf("second page = %q", second)
	}
	if n, _ := strconv.Atoi(strings.TrimPrefix(second, "listEvents since=200 limit=")); n < 300 || n > 420 {
		t.Errorf("second page limit = %d, want the budget over ~20 KiB records (about 400)", n)
	}
	sawMax := false
	for _, r := range j.requests {
		sawMax = sawMax || strings.HasSuffix(r, fmt.Sprintf("limit=%d", historyPageMax))
	}
	if !sawMax {
		t.Errorf("small records never opened the page to %d: %v", historyPageMax, j.requests)
	}
}

func TestIterEventsShrinksAPageThatIsTooLarge(t *testing.T) {
	cut := func(err error) error {
		return &wire.ConnectError{Op: wire.OpListEvents, ServerURL: "https://example.com",
			Err: &wire.BodyReadError{Op: wire.OpListEvents, Status: http.StatusOK, Read: 32 << 20, Err: err}}
	}
	for _, tc := range []struct {
		name   string
		refuse error
	}{
		{"the client's response cap", &wire.ResponseTooLargeError{Op: wire.OpListEvents, ServerURL: "https://example.com", Limit: 32 << 20}},
		// How an aborted response reaches the client depends on the protocol
		// and the platform; the wire types every one of them as a body cut
		// off after the answer began
		// (TestIterEventsShrinksAPageAProxyAbortsOverTLS drives the real
		// transports).
		{"a body cut off over HTTP/1.1", cut(io.ErrUnexpectedEOF)},
		{"a body cut off by an HTTP/2 stream reset", cut(errors.New("stream error: stream ID 1; INTERNAL_ERROR; received from peer"))},
		{"a body cut off by a reset a Windows stack spells WSAECONNRESET", cut(syscall.Errno(10054))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
			tl := newHistoryTimeline(t, "hx-1")
			tl.create("alice")
			j.load(tl.rows)
			j.refuse = func(_ int64, limit int) error {
				if limit > 25 {
					return tc.refuse
				}
				return nil
			}
			events := collectHistoryForTest(t, j.store(t), context.Background(), "hx-1", 0)
			if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventCreated}) {
				t.Fatalf("events = %v, want the history read at a smaller page", got)
			}
			want := []string{"getIssue hx-1", "listEvents since=0 limit=200", "listEvents since=0 limit=100",
				"listEvents since=0 limit=50", "listEvents since=0 limit=25"}
			if !slices.Equal(j.requests, want) {
				t.Errorf("requests = %v, want halving from %d to 25", j.requests, historyPageStart)
			}
		})
	}

	// Failures that are not a page's size are returned after the one read.
	for _, tc := range []struct {
		name   string
		refuse func(cancel context.CancelFunc) error
		want   error
	}{
		{"a server that cannot be reached", func(context.CancelFunc) error {
			return &wire.ConnectError{Op: wire.OpListEvents, Err: &wire.DialError{Op: wire.OpListEvents, Addr: "127.0.0.1:1", Err: syscall.ECONNREFUSED}}
		}, syscall.ECONNREFUSED},
		{"a connection reset before the server answered", func(context.CancelFunc) error {
			return &wire.ConnectError{Op: wire.OpListEvents, ServerURL: "https://example.com", Err: syscall.ECONNRESET}
		}, syscall.ECONNRESET},
		{"the caller giving up while the body streamed", func(cancel context.CancelFunc) error {
			cancel()
			return cut(context.Canceled)
		}, context.Canceled},
	} {
		t.Run(tc.name+" is not a size problem", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
			j.refuse = func(int64, int) error { return tc.refuse(cancel) }
			_, err := j.store(t).IterEvents(ctx, "hx-1", 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(j.requests) != 2 {
				t.Errorf("requests = %v, want one journal read and no retry", j.requests)
			}
		})
	}
}

// TestIterEventsShrinksAPageAProxyAbortsOverTLS drives the shrink through
// the real transports: the journal's pages come from a TLS server that aborts
// a body past a size limit (http.ErrAbortHandler), read by a wire client
// built the way a CA-pinned workspace's is, so HTTP/2 is negotiated where the
// server offers it.
// Over HTTP/2 the abort arrives as a stream reset, over HTTP/1.1 as an
// unexpected EOF; either way the page is asked for again, smaller, and the
// history is whole.
func TestIterEventsShrinksAPageAProxyAbortsOverTLS(t *testing.T) {
	for _, tc := range []struct {
		name  string
		h2    bool
		proto string
	}{
		{"HTTP/2", true, "HTTP/2.0"},
		{"HTTP/1.1", false, "HTTP/1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
			tl := newHistoryTimeline(t, "hx-1")
			created := tl.create("alice", "description", strings.Repeat("d", 8<<10))
			for i := range 12 {
				tl.update("bob", "notes", fmt.Sprintf("pass %d %s", i, strings.Repeat("n", 8<<10)))
			}
			closed := tl.close("carol", "done")
			j.load(tl.rows)

			// The edge's cap: a page of more than three of these ~16 KiB
			// records is cut off. (The client's sizing assumes the real 32
			// MiB, so it keeps asking for more than fits; every refusal still
			// ends in a smaller page that does.)
			const edgeCap = 64 << 10
			var proto atomic.Value
			var cut atomic.Int64
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proto.Store(r.Proto)
				since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				page := apigen.EventsPage{Head: j.head(), Records: []apigen.EventRecord{}}
				for _, record := range j.records {
					if record.Seq > since && len(page.Records) < limit {
						page.Records = append(page.Records, record)
					}
				}
				body, err := json.Marshal(page)
				if err != nil {
					t.Errorf("encode page: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				if n, _ := io.Copy(w, io.LimitReader(bytes.NewReader(body), edgeCap+1)); n > edgeCap {
					cut.Add(1)
					panic(http.ErrAbortHandler)
				}
			}))
			srv.EnableHTTP2 = tc.h2
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.StartTLS()
			t.Cleanup(srv.Close)
			pool := x509.NewCertPool()
			pool.AddCert(srv.Certificate())
			transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // http.DefaultTransport is always *http.Transport
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
			t.Cleanup(transport.CloseIdleConnections)
			base, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse edge URL: %v", err)
			}
			edge, err := wire.New(base, nil, wire.Options{HTTPClient: &http.Client{Transport: transport, Timeout: time.Minute}})
			if err != nil {
				t.Fatalf("wire.New: %v", err)
			}
			s := New(testTarget(t), &fakeWire{
				res:       &apigen.ContextResponse{},
				preflight: func(context.Context, string) error { return nil },
				do: func(ctx context.Context, req wire.Request, out any) error {
					if req.Op == wire.OpListEvents {
						return edge.Do(ctx, req, out)
					}
					return j.do(ctx, req, out)
				},
			}, nil)

			events := collectHistoryForTest(t, s, context.Background(), "hx-1", 0)
			if got := proto.Load(); got != tc.proto {
				t.Fatalf("the edge saw %v, want %s", got, tc.proto)
			}
			if len(events) != 14 || events[0].EventType != types.EventClosed || events[0].ID != fmt.Sprintf("%d.1", closed) ||
				events[13].EventType != types.EventCreated || events[13].ID != fmt.Sprintf("%d.1", created) {
				t.Fatalf("events = %v, want closed, twelve updates and created", eventTypes(events))
			}
			if cut.Load() == 0 {
				t.Errorf("the edge cut off no page; the test did not cross its cap")
			}
		})
	}
}

// TestIterEventsKeepsTheShrunkPageUntilTheLargeRecordsArePast pins the
// ceiling: once a page was refused for its size, the pages after it grow back
// by doubling rather than jumping to what the small records in front of the
// large ones suggest, so a cluster of large records costs a few refused
// transfers, not one per page.
func TestIterEventsKeepsTheShrunkPageUntilTheLargeRecordsArePast(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
	tl := newHistoryTimeline(t, "hx-1")
	created := tl.create("alice")
	// 400 small records, a cluster of 40 large ones, then 6000 small ones.
	large := historyFiller(created+401, 40, 20<<10)
	small := historyFiller(created+441, 6000, 10)
	tl.seq = created + 6440
	closed := tl.close("bob", "done")
	j.load(tl.rows, historyFiller(created+1, 400, 10), large, small)
	// The stub's cap: a page carrying more than 16 of the large records is
	// cut off. (The client's own sizing assumes the real 32 MiB cap, so the
	// small records' estimate opens the page to historyPageMax.)
	inLarge := func(seq int64) bool { return seq > created+400 && seq <= created+440 }
	refused := 0
	j.refuse = func(since int64, limit int) error {
		n := 0
		for seq := since + 1; seq <= since+int64(limit); seq++ {
			if inLarge(seq) {
				n++
			}
		}
		if n > 16 {
			refused++
			return &wire.ResponseTooLargeError{Op: wire.OpListEvents, ServerURL: "https://example.com", Limit: 32 << 20}
		}
		return nil
	}
	events := collectHistoryForTest(t, j.store(t), context.Background(), "hx-1", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventClosed, types.EventCreated}) ||
		events[0].ID != fmt.Sprintf("%d.1", closed) {
		t.Fatalf("events = %v, want closed, created", got)
	}
	// Without the ceiling every page sized from the small records in front of
	// the cluster asks for all of it again and halves its way back down (over
	// twenty refusals here); with it, a page asks for at most twice the last
	// one that fit.
	if refused > 8 {
		t.Errorf("%d pages were refused for their size, want at most 8: %v", refused, j.requests)
	}
	reopened := false
	for _, r := range j.requests {
		var since int64
		var limit int
		if _, err := fmt.Sscanf(r, "listEvents since=%d limit=%d", &since, &limit); err == nil &&
			since > created+440 && limit == historyPageMax {
			reopened = true
		}
	}
	if !reopened {
		t.Errorf("no page past the large records asked for %d records again: %v", historyPageMax, j.requests)
	}
}

// TestIterEventsSkipsARecordNoPageCanCarry: one record over the cap on its own
// is asked for twice at one record, then skipped; the history is derived
// without naming anything across it, and says what it could not read.
func TestIterEventsSkipsARecordNoPageCanCarry(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
	tl := newHistoryTimeline(t, "hx-1")
	created := tl.create("alice")
	tl.update("bob", "notes", strings.Repeat("n", 64))
	giant := tl.update("carol", "title", "a giant change nobody can read")
	tl.update("dave", "priority", 1)
	closed := tl.close("erin", "done")
	j.load(tl.rows)
	j.refuse = func(since int64, limit int) error {
		if since < giant && since+int64(limit) >= giant {
			return &wire.ConnectError{Op: wire.OpListEvents, ServerURL: "https://example.com",
				Err: &wire.BodyReadError{Op: wire.OpListEvents, Status: http.StatusOK, Read: 32 << 20, Err: io.ErrUnexpectedEOF}}
		}
		return nil
	}
	var notes bytes.Buffer
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-1", 0)
	// The update after the skipped record is a baseline: its change and the
	// unread one cannot be told apart, so neither is credited to dave.
	got := eventTypes(events)
	if !slices.Equal(got, []types.EventType{types.EventClosed, types.EventUpdated, types.EventCreated}) {
		t.Fatalf("events = %v, want closed, updated (bob's notes), created", got)
	}
	if events[0].ID != fmt.Sprintf("%d.1", closed) || events[2].ID != fmt.Sprintf("%d.1", created) || events[1].Actor != "bob" {
		t.Errorf("events = %s %s %s by %s", events[0].ID, events[1].ID, events[2].ID, events[1].Actor)
	}
	if !strings.Contains(notes.String(), fmt.Sprintf("its record at seq %d is larger than the response cap on its own", giant)) {
		t.Errorf("notes = %q, want the unreadable record named", notes.String())
	}
	tries := 0
	for _, r := range j.requests {
		if r == fmt.Sprintf("listEvents since=%d limit=1", giant-1) {
			tries++
		}
	}
	if tries != 2 {
		t.Errorf("the record no page could carry was asked for %d times at one record, want 2: %v", tries, j.requests)
	}

	t.Run("a server that cuts off every body is not walked record by record", func(t *testing.T) {
		j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
		tl := newHistoryTimeline(t, "hx-1")
		tl.create("alice")
		j.load(tl.rows, historyFiller(2, 100, 10))
		j.refuse = func(int64, int) error {
			return &wire.ConnectError{Op: wire.OpListEvents, ServerURL: "https://example.com",
				Err: &wire.BodyReadError{Op: wire.OpListEvents, Status: http.StatusOK, Err: io.ErrUnexpectedEOF}}
		}
		_, err := j.store(t).IterEvents(context.Background(), "hx-1", 0)
		var cutErr *wire.BodyReadError
		if !errors.As(err, &cutErr) || !strings.Contains(err.Error(), fmt.Sprintf("%d such records were already skipped", historyMaxUnreadable)) {
			t.Fatalf("err = %v, want the cut-off body after %d skipped records", err, historyMaxUnreadable)
		}
		if n := len(j.requests); n > 40 {
			t.Errorf("%d requests before giving up, want a bounded handful", n)
		}
	})

	t.Run("a record past the client's own cap is skipped without asking again", func(t *testing.T) {
		j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
		tl := newHistoryTimeline(t, "hx-1")
		tl.create("alice")
		giant := tl.update("carol", "title", "a giant change nobody can read")
		tl.close("erin", "done")
		j.load(tl.rows)
		j.refuse = func(since int64, limit int) error {
			if since < giant && since+int64(limit) >= giant {
				return &wire.ResponseTooLargeError{Op: wire.OpListEvents, ServerURL: "https://example.com", Limit: 32 << 20}
			}
			return nil
		}
		var notes bytes.Buffer
		collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-1", 0)
		tries := 0
		for _, r := range j.requests {
			if r == fmt.Sprintf("listEvents since=%d limit=1", giant-1) {
				tries++
			}
		}
		if tries != 1 {
			t.Errorf("a record the client's own cap refuses was asked for %d times at one record, want 1: %v", tries, j.requests)
		}
		if !strings.Contains(notes.String(), fmt.Sprintf("its record at seq %d", giant)) {
			t.Errorf("notes = %q, want the unreadable record named", notes.String())
		}
	})

	t.Run("a cut-off error response is returned, not taken for a size", func(t *testing.T) {
		j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
		tl := newHistoryTimeline(t, "hx-1")
		tl.create("alice")
		j.load(tl.rows)
		j.refuse = func(int64, int) error {
			return &wire.ConnectError{Op: wire.OpListEvents, ServerURL: "https://example.com",
				Err: &wire.BodyReadError{Op: wire.OpListEvents, Status: http.StatusBadGateway, Err: io.ErrUnexpectedEOF}}
		}
		_, err := j.store(t).IterEvents(context.Background(), "hx-1", 0)
		var cutErr *wire.BodyReadError
		if !errors.As(err, &cutErr) {
			t.Fatalf("err = %v, want the cut-off 502 returned", err)
		}
		if n := len(j.requests); n != 2 {
			t.Errorf("%d requests, want getIssue and one listEvents: %v", n, j.requests)
		}
	})
}

// TestHistoryNotesAreIndependent: a record the read could not carry before
// the issue's creation cannot be the issue's, so a complete history gets no
// note for it; and a history that both starts after the creation and holds a
// stateless record gets both notes.
func TestHistoryNotesAreIndependent(t *testing.T) {
	t.Run("an unreadable record before the creation", func(t *testing.T) {
		tl := newHistoryTimeline(t, "hx-1")
		tl.rows = append(tl.rows, journalops.Row{Seq: 1, Op: historyOpUnreadable})
		tl.seq = 1
		tl.create("alice")
		tl.close("bob", "done")
		h := deriveHistory("hx-1", tl.rows, nil)
		if notes := historyNotes("hx-1", h); len(notes) != 0 {
			t.Errorf("notes = %q, want none: the history is complete", notes)
		}
	})
	t.Run("a stateless record in a history that starts after the creation", func(t *testing.T) {
		tl := newHistoryTimeline(t, "hx-1")
		tl.seq = 4
		tl.state = map[string]any{"id": "hx-1", "title": "old bead", "status": "open", "priority": 2}
		tl.update("bob", "title", "edited")
		tl.record(historyOpUpdate, "carol", "", "", "")
		tl.update("dave", "priority", 1)
		notes := strings.Join(historyNotes("hx-1", deriveHistory("hx-1", tl.rows, nil)), "\n")
		for _, want := range []string{"one of its records of hx-1 carries no issue state", "does not reach back to the creation of hx-1"} {
			if !strings.Contains(notes, want) {
				t.Errorf("notes = %q, want %q", notes, want)
			}
		}
	})
}

func TestIterEventsRestartsFromTheFloorOfATruncatedJournal(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true, "hx-2": true}}
	// hx-1 was created before the floor; hx-2 after it.
	one := newHistoryTimeline(t, "hx-1")
	one.create("alice")
	one.seq = 10
	reclosed := one.close("bob", "done")
	two := newHistoryTimeline(t, "hx-2")
	two.seq = 20
	created := two.create("carol")
	j.load(one.rows, two.rows)
	j.floor = 5 // seq 1 (hx-1's create) is pruned

	var notes bytes.Buffer
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-1", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventClosed}) || events[0].ID != fmt.Sprintf("%d.1", reclosed) {
		t.Fatalf("events = %v, want the retained close only", got)
	}
	if !slices.Equal(j.requests, []string{"getIssue hx-1", "listEvents since=0 limit=200", "listEvents since=4 limit=200"}) {
		t.Errorf("requests = %v, want one 410 and a restart from floor-1", j.requests)
	}
	if !strings.Contains(notes.String(), "does not reach back to the creation of hx-1") ||
		!strings.Contains(notes.String(), "events before 2026-11-17T21:00:11Z are not shown") {
		t.Errorf("partial-history note = %q", notes.String())
	}

	// A history whose creation is retained is whole, 410 or not.
	notes.Reset()
	events = collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-2", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventCreated}) || events[0].ID != fmt.Sprintf("%d.1", created) {
		t.Fatalf("hx-2 events = %v", got)
	}
	if notes.Len() != 0 {
		t.Errorf("a complete history printed a note: %q", notes.String())
	}
}

func TestIterEventsNotesAnExistingIssueWithNoRetainedRecords(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
	j.load(historyFiller(1, 3, 10))
	var notes bytes.Buffer
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-1", 0)
	if events != nil {
		t.Errorf("events = %v, want none", eventTypes(events))
	}
	if !strings.Contains(notes.String(), "holds no records of hx-1") {
		t.Errorf("note = %q, want the no-records note", notes.String())
	}
}

// TestIterEventsNotesRecordsWithoutTheIssuesState: a journal table from an
// older lineage can lack the issue column, so its creates and updates carry
// no state and name nothing. An issue with only such records prints null with
// a note saying why, rather than looking like an issue with no history; one
// whose later records carry state gets them, after a baseline, and the note.
func TestIterEventsNotesRecordsWithoutTheIssuesState(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true, "hx-2": true}}
	one := newHistoryTimeline(t, "hx-1")
	one.record(historyOpCreate, "alice", "", "", "")
	one.record(historyOpUpdate, "bob", "", "", "")
	two := newHistoryTimeline(t, "hx-2")
	two.seq = 10
	two.record(historyOpCreate, "alice", "", "", "")
	two.state = map[string]any{"id": "hx-2", "title": "t", "status": "open", "priority": 2}
	two.update("bob", "title", "first state the journal carries")
	u := two.update("carol", "priority", 1)
	j.load(one.rows, two.rows)

	var notes bytes.Buffer
	if events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-1", 0); events != nil {
		t.Errorf("hx-1 events = %v, want none (null)", eventTypes(events))
	}
	if !strings.Contains(notes.String(), "2 of its records of hx-1 carry no issue state") {
		t.Errorf("hx-1 note = %q, want the no-state note", notes.String())
	}

	notes.Reset()
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-2", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventUpdated}) || events[0].ID != fmt.Sprintf("%d.1", u) ||
		*events[0].OldValue != `{"priority":2}` {
		t.Fatalf("hx-2 events = %v, want carol's update only (bob's record is the baseline)", got)
	}
	if !strings.Contains(notes.String(), "one of its records of hx-2 carries no issue state") {
		t.Errorf("hx-2 note = %q, want the no-state note", notes.String())
	}
}

func TestIterEventsJournalOffIsOneRequest(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}, disabled: true}
	_, err := j.store(t).IterEvents(context.Background(), "hx-1", 0)
	if !errors.Is(err, wire.ErrEventsJournalDisabled) {
		t.Fatalf("err = %v, want wire.ErrEventsJournalDisabled", err)
	}
	if !slices.Equal(j.requests, []string{"getIssue hx-1", "listEvents since=0 limit=200"}) {
		t.Errorf("requests = %v, want exactly one journal read", j.requests)
	}
}

func TestIterEventsAppliesTheLimitToTheNewest(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-1": true}}
	tl := newHistoryTimeline(t, "hx-1")
	tl.create("alice")
	tl.update("bob", "notes", "n")
	last := tl.close("bob", "done")
	j.load(tl.rows)
	events := collectHistoryForTest(t, j.store(t), context.Background(), "hx-1", 2)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventClosed, types.EventUpdated}) {
		t.Fatalf("--limit 2 = %v, want the two newest", got)
	}
	if events[0].ID != fmt.Sprintf("%d.1", last) {
		t.Errorf("newest = %s", events[0].ID)
	}
}

// TestIterEventsFollowsARename drives the detection end to end: the rename's
// records (source-less removal, delete of the old id, create of the new one at
// the same created_at, re-add) are found among other ids' records, the old
// id's records are read by a second pass, and the history reads as the local
// one does after `bd rename`.
func TestIterEventsFollowsARename(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-new": true}}
	old := newHistoryTimeline(t, "hx-old")
	created := old.create("alice")
	updated := old.update("bob", "notes", "n")
	old.dep(historyOpDepAdd, "bob", "blocks", "hx-9", true)
	old.dep(historyOpDepRemove, "carol", "blocks", "hx-9", false) // the rename's removal
	deleted := old.remove("carol")

	tl := newHistoryTimeline(t, "hx-new")
	tl.seq = deleted
	// The renamed row keeps its created_at, and its updated_at is the
	// rename's own time (UpdateIssueIDInTx).
	snapshot := historyRenamedSnapshot(t, old.rows[1].IssueJSON, "hx-new", tl.ts(deleted+1))
	renamed := tl.record(historyOpCreate, "carol", snapshot, "", "")
	tl.raw = snapshot
	tl.dep(historyOpDepAdd, "carol", "blocks", "hx-9", true)
	closed := tl.close("dave", "shipped")
	j.load(old.rows, tl.rows)

	var notes bytes.Buffer
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-new", 0)
	got := eventTypes(events)
	want := []types.EventType{types.EventClosed, historyEventRenamed, types.EventDependencyAdded, types.EventUpdated, types.EventCreated}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, e := range events {
		if e.IssueID != "hx-new" {
			t.Errorf("event %s names %s, want every carried event relabeled hx-new", e.ID, e.IssueID)
		}
	}
	if events[0].ID != fmt.Sprintf("%d.1", closed) || events[1].ID != fmt.Sprintf("%d.1", renamed) ||
		events[3].ID != fmt.Sprintf("%d.1", updated) || events[4].ID != fmt.Sprintf("%d.1", created) {
		t.Errorf("event ids = %v", []string{events[0].ID, events[1].ID, events[3].ID, events[4].ID})
	}
	if events[1].OldValue == nil || *events[1].OldValue != "hx-old" || events[1].NewValue == nil || *events[1].NewValue != "hx-new" {
		t.Errorf("renamed = %s -> %s", historyPtrString(events[1].OldValue), historyPtrString(events[1].NewValue))
	}
	if notes.Len() != 0 {
		t.Errorf("a rename whose old history is retained printed a note: %q", notes.String())
	}
	scans := 0
	for _, r := range j.requests {
		if strings.HasPrefix(r, "listEvents since=0 ") {
			scans++
		}
	}
	if scans != 2 {
		t.Errorf("requests = %v, want the journal read twice (the old id's records on the second pass)", j.requests)
	}
}

// TestIterEventsDoesNotTakeADeleteThenCreateForARename: a delete of another
// id followed by a create of a NEW row by the same actor is not a rename when
// the two rows were created at different instants.
func TestIterEventsDoesNotTakeADeleteThenCreateForARename(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-2": true}}
	old := newHistoryTimeline(t, "hx-1")
	old.create("alice")
	deleted := old.remove("alice")
	tl := newHistoryTimeline(t, "hx-2")
	tl.seq = deleted
	created := tl.create("alice")
	j.load(old.rows, tl.rows)
	events := collectHistoryForTest(t, j.store(t), context.Background(), "hx-2", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventCreated}) || events[0].ID != fmt.Sprintf("%d.1", created) {
		t.Fatalf("events = %v, want a plain created", got)
	}
}

// TestIterEventsDoesNotTakeAnImportAfterADeleteForARename: an admin deletes a
// stale issue, whose other records are all outside the window, and then
// imports a backlog. The imported row was created long before its create
// record, as a renamed one is, but it keeps the updated_at its file carries,
// while a rename stamps the moment it ran: it is created, with its labels,
// and the history is whole.
func TestIterEventsDoesNotTakeAnImportAfterADeleteForARename(t *testing.T) {
	j := &historyStubJournal{t: t, exists: map[string]bool{"hx-imp": true}}
	stale := historyFiller(1, 40, 10)
	for i := range stale {
		stale[i].IssueID, stale[i].Actor = "hx-stale", "admin"
	}
	tl := newHistoryTimeline(t, "hx-imp")
	tl.seq = 41
	tl.rows = append(tl.rows, journalops.Row{Seq: 41, TS: tl.ts(41), Op: historyOpDelete, IssueID: "hx-stale", Actor: "admin"})
	imported, _ := json.Marshal(map[string]any{"id": "hx-imp", "title": "imported", "status": "open", "priority": 2,
		"issue_type": "task", "created_at": "2026-11-14T09:00:00Z", "updated_at": "2026-11-14T09:00:00Z", "labels": []string{"backlog"}})
	created := tl.record(historyOpCreate, "admin", string(imported), "", "")
	j.load(stale, tl.rows)
	j.floor = 41 // nothing of hx-stale but its delete is retained

	var notes bytes.Buffer
	events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-imp", 0)
	if got := eventTypes(events); !slices.Equal(got, []types.EventType{types.EventLabelAdded, types.EventCreated}) ||
		events[1].ID != fmt.Sprintf("%d.1", created) {
		t.Fatalf("events = %v, want created and the imported label (not renamed)", got)
	}
	if notes.Len() != 0 {
		t.Errorf("a whole history printed a note: %q", notes.String())
	}
	scans := 0
	for _, r := range j.requests {
		if strings.HasPrefix(r, "listEvents since=0 ") {
			scans++
		}
	}
	if scans != 1 {
		t.Errorf("requests = %v, want one pass over the journal", j.requests)
	}

	t.Run("a rename whose old id is outside the window is still renamed", func(t *testing.T) {
		j := &historyStubJournal{t: t, exists: map[string]bool{"hx-new": true}}
		tl := newHistoryTimeline(t, "hx-new")
		tl.seq = 41
		tl.rows = append(tl.rows, journalops.Row{Seq: 41, TS: tl.ts(41), Op: historyOpDelete, IssueID: "hx-gone", Actor: "admin"})
		snapshot := historyRenamedSnapshot(t, string(imported), "hx-new", tl.ts(42))
		renamed := tl.record(historyOpCreate, "admin", snapshot, "", "")
		j.load(stale, tl.rows)
		j.floor = 41
		var notes bytes.Buffer
		events := collectHistoryForTest(t, j.store(t), WithHistoryNotes(context.Background(), &notes), "hx-new", 0)
		if got := eventTypes(events); !slices.Equal(got, []types.EventType{historyEventRenamed}) || events[0].ID != fmt.Sprintf("%d.1", renamed) {
			t.Fatalf("events = %v, want renamed alone (the old id's events are outside the window)", got)
		}
		if !strings.Contains(notes.String(), "does not reach back to the creation of hx-new") {
			t.Errorf("notes = %q, want the partial-history note", notes.String())
		}
	})
}

// historyRenamedSnapshot is the snapshot a rename journals for the new id:
// the old row with its id replaced and its updated_at stamped at.
func historyRenamedSnapshot(t *testing.T, raw, id, at string) string {
	t.Helper()
	var members map[string]any
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	members["id"], members["updated_at"] = id, at
	encoded, err := json.Marshal(members)
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	return string(encoded)
}

func collectHistoryForTest(t *testing.T, s *Store, ctx context.Context, id string, limit int) []*types.Event {
	t.Helper()
	iter, err := s.IterEvents(ctx, id, limit)
	if err != nil {
		t.Fatalf("IterEvents(%s): %v", id, err)
	}
	defer func() { _ = iter.Close() }()
	var events []*types.Event
	for iter.Next(ctx) {
		events = append(events, iter.Value())
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	return events
}

func eventTypes(events []*types.Event) []types.EventType {
	var out []types.EventType
	for _, e := range events {
		out = append(out, e.EventType)
	}
	return out
}
