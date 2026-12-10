//go:build cgo

// The served half of `bd history <id> --events` over HTTP
// (history_events.go).

package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// TestServedHistoryEventsMatchTheAuditTable derives an issue's history from
// the served journal and holds it against the audit table the reference store
// wrote for the same mutations — the table a local `bd history --events`
// reads.
//
// Every mutation drives the reference store's own roles, the ones bd serve
// answers a request with (seeding never goes through the client); the client
// only reads. The comparison is on every event's type, actor, old_value,
// new_value and comment, as multisets: the local table orders by second-resolution created_at
// and cannot order two events in one second. Order is checked on the derived
// side alone, against the order the mutations were made in.
func TestServedHistoryEventsMatchTheAuditTable(t *testing.T) {
	env := newServedEnv(t, "hev")
	ctx := t.Context()
	env.reference.SetEventsJournalEnabled(true)
	t.Cleanup(func() { env.reference.SetEventsJournalEnabled(false) })
	k := newServedHistoryKit(t, env)

	t.Run("a lifecycle: assignment, re-arm, edits, labels, deps, close, reopen, claim, re-close", func(t *testing.T) {
		k := k.in(t)
		const a, b = "hev-a", "hev-b"
		k.create(a, "usr_dev", "triage")
		k.create(b, "usr_dev")
		k.update(a, "usr_dev", issueops.IssuePatch{
			Status:   issueops.Field[issueops.Status]{Set: true, Value: types.StatusInProgress},
			Assignee: issueops.Field[string]{Set: true, Value: "agent-a1"},
		})
		k.heartbeat(a, "agent-a1")
		k.update(a, "agent-a1", issueops.IssuePatch{Notes: issueops.Field[string]{Set: true, Value: "working"}})
		k.update(a, "agent-a1", issueops.IssuePatch{Labels: issueops.LabelPatch{Add: []string{"urgent"}}})
		k.update(a, "agent-a1", issueops.IssuePatch{Labels: issueops.LabelPatch{Remove: []string{"triage"}}})
		k.addDep(a, b, "agent-a1")
		k.removeDep(a, b, "agent-a1")
		k.close(a, "agent-a1", "done", false)
		k.reopen(a, "usr_dev", "regressed")
		k.claim(a, "agent-a1")
		k.comment(a, "agent-a1", "a structured comment records no audit event")
		k.close(a, "agent-a1", "done again", false)

		derived := k.derived(a)
		k.assertTypes(derived, []types.EventType{
			types.EventClosed, types.EventClaimed, types.EventCommented, types.EventReopened, types.EventClosed,
			types.EventDependencyRemoved, types.EventDependencyAdded, types.EventLabelRemoved, types.EventLabelAdded,
			types.EventUpdated, types.EventLeaseRearmed, types.EventStatusChanged, types.EventLabelAdded, types.EventCreated,
		})
		k.assertSameAsAuditTable(a, derived, nil)

		// What a script reading the history looks at: the closed/reopened
		// sequence, the close's actor, and the assignees in old_value/new_value.
		var sequence []types.EventType
		for i := len(derived) - 1; i >= 0; i-- {
			if e := derived[i]; e.EventType == types.EventClosed || e.EventType == types.EventReopened {
				sequence = append(sequence, e.EventType)
				if e.EventType == types.EventClosed && e.Actor != "agent-a1" {
					t.Errorf("closed event %s actor = %q, want agent-a1", e.ID, e.Actor)
				}
			}
		}
		if !slices.Equal(sequence, []types.EventType{types.EventClosed, types.EventReopened, types.EventClosed}) {
			t.Errorf("closed/reopened sequence = %v, want closed reopened closed", sequence)
		}
		if got := historyAssignees(derived); !slices.Contains(got, "agent-a1") {
			t.Errorf("assignees named in old/new values = %v, want agent-a1 among them", got)
		}
	})

	t.Run("a claim released is status_changed where local records unclaimed", func(t *testing.T) {
		k := k.in(t)
		const c = "hev-c"
		k.create(c, "usr_dev")
		k.claim(c, "agent-c")
		k.release(c, "agent-c")
		derived := k.derived(c)
		k.assertTypes(derived, []types.EventType{types.EventStatusChanged, types.EventClaimed, types.EventCreated})
		if got := *derived[0].NewValue; got != `{"assignee":"","status":"open"}` {
			t.Errorf("the release's new_value = %s, want local unclaimed's {\"assignee\":\"\",\"status\":\"open\"}", got)
		}
		// The documented difference (docs/reference/events-journal.md): the
		// journal cannot tell a release from an update that clears the claim.
		k.assertSameAsAuditTable(c, derived, map[types.EventType]types.EventType{"unclaimed": types.EventStatusChanged})
	})

	t.Run("a rename keeps the old id's history and adds renamed", func(t *testing.T) {
		k := k.in(t)
		const r, r2 = "hev-r", "hev-r2"
		k.create(r, "usr_dev", "x")
		k.create("hev-rb", "usr_dev")
		k.addDep(r, "hev-rb", "usr_dev")
		k.update(r, "usr_dev", issueops.IssuePatch{Title: issueops.Field[string]{Set: true, Value: "renamed soon"}})
		k.rename(r, r2, "usr_dev")
		k.close(r2, "usr_dev", "shipped", true)
		derived := k.derived(r2)
		k.assertTypes(derived, []types.EventType{
			types.EventClosed, historyEventRenamed, types.EventUpdated, types.EventDependencyAdded,
			types.EventLabelAdded, types.EventCreated,
		})
		for _, e := range derived {
			if e.IssueID != r2 {
				t.Errorf("event %s %s names %s, want %s", e.ID, e.EventType, e.IssueID, r2)
			}
		}
		if got := *derived[1].OldValue + " -> " + *derived[1].NewValue; got != r+" -> "+r2 {
			t.Errorf("renamed = %s", got)
		}
		k.assertSameAsAuditTable(r2, derived, nil)
		if old := k.derived(r); old != nil {
			t.Errorf("the old id derived %d events, want none: the issue is %s now", len(old), r2)
		}
	})

	// Closing a blocked issue settles its is_blocked in the same transaction,
	// and that derived update is journaled first, already closed; reopening one
	// recomputes it again. The lifecycle above removes its dependency before it
	// closes, so these hold the close and reopen rules where the derived
	// update rides along: exactly one closed, and one reopened, as locally.
	t.Run("a blocked issue's close is closed once, by close and by an update", func(t *testing.T) {
		k := k.in(t)
		const blocker, closed, updated = "hev-bk", "hev-bx", "hev-by"
		k.create(blocker, "usr_dev")
		for _, id := range []string{closed, updated} {
			k.create(id, "usr_dev")
			k.addDep(id, blocker, "usr_dev")
		}
		k.close(closed, "agent-a1", "done while blocked", true)
		k.updateRequest(issueops.UpdateRequest{Actor: "agent-a1", IssueID: updated, ForceClosePolicy: true,
			Patch: issueops.IssuePatch{Status: issueops.Field[issueops.Status]{Set: true, Value: types.StatusClosed}}})
		for _, id := range []string{closed, updated} {
			derived := k.derived(id)
			k.assertTypes(derived, []types.EventType{types.EventClosed, types.EventDependencyAdded, types.EventCreated})
			if derived[0].Actor != "agent-a1" {
				t.Errorf("%s: the close's actor = %q, want agent-a1", id, derived[0].Actor)
			}
			if n := countTypes(k.local(id), types.EventClosed); n != 1 {
				t.Errorf("%s: local recorded %d closed events, want 1", id, n)
			}
			k.assertSameAsAuditTable(id, derived, nil)
		}
	})

	t.Run("a closing update that names a session records it", func(t *testing.T) {
		k := k.in(t)
		const s = "hev-s"
		k.create(s, "usr_dev")
		k.updateRequest(issueops.UpdateRequest{Actor: "agent-a1", IssueID: s, Patch: issueops.IssuePatch{
			Status:          issueops.Field[issueops.Status]{Set: true, Value: types.StatusClosed},
			ClosedBySession: issueops.Field[string]{Set: true, Value: "sess-1"},
		}})
		derived := k.derived(s)
		k.assertTypes(derived, []types.EventType{types.EventClosed, types.EventCreated})
		if !strings.Contains(*derived[0].NewValue, `"closed_by_session":"sess-1"`) {
			t.Errorf("the close's new_value = %s, want the session", *derived[0].NewValue)
		}
		k.assertSameAsAuditTable(s, derived, nil)
	})

	t.Run("a blocked issue's reopen is reopened once, with a reason and without", func(t *testing.T) {
		k := k.in(t)
		const blocker, reasoned, bare = "hev-rk", "hev-rx", "hev-ry"
		k.create(blocker, "usr_dev")
		for _, id := range []string{reasoned, bare} {
			k.create(id, "usr_dev")
			k.addDep(id, blocker, "usr_dev")
			k.close(id, "agent-a1", "done while blocked", true)
		}
		k.reopen(reasoned, "usr_dev", "regressed")
		k.reopen(bare, "usr_dev", "")

		derived := k.derived(reasoned)
		k.assertTypes(derived, []types.EventType{types.EventCommented, types.EventReopened, types.EventClosed,
			types.EventDependencyAdded, types.EventCreated})
		k.assertSameAsAuditTable(reasoned, derived, nil)

		derived = k.derived(bare)
		k.assertTypes(derived, []types.EventType{types.EventReopened, types.EventClosed, types.EventDependencyAdded, types.EventCreated})
		if derived[0].Actor != "usr_dev" {
			t.Errorf("the reopen's actor = %q, want usr_dev", derived[0].Actor)
		}
		// The documented difference (docs/reference/events-journal.md): the
		// journal cannot tell a reopen without a reason from an update to
		// open, so its values are update-shaped where local's are empty.
		k.assertSameAsAuditTableValuesAside(bare, derived, types.EventReopened)
	})

	t.Run("a persistence move names nothing, as local records nothing", func(t *testing.T) {
		k := k.in(t)
		const w = "hev-w"
		k.createIssue("usr_dev", &types.Issue{ID: w, Title: "bead " + w, IssueType: types.TypeTask, Status: types.StatusOpen,
			Priority: 2, Ephemeral: true})
		k.update(w, "usr_dev", issueops.IssuePatch{Notes: issueops.Field[string]{Set: true, Value: "kept"}})
		k.update(w, "usr_dev", issueops.IssuePatch{
			Persistence: issueops.Field[issueops.PersistenceMode]{Set: true, Value: issueops.PersistenceModePersistent}})
		k.close(w, "usr_dev", "done", false)
		derived := k.derived(w)
		k.assertTypes(derived, []types.EventType{types.EventClosed, types.EventUpdated, types.EventCreated})
		k.assertSameAsAuditTable(w, derived, nil)
	})

	t.Run("a deleted issue and a missing id have no history", func(t *testing.T) {
		k := k.in(t)
		const d = "hev-d"
		k.create(d, "usr_dev")
		k.close(d, "usr_dev", "obsolete", true)
		if _, err := k.deleter.Delete(ctx, issueops.DeleteRequest{Actor: "usr_dev", IDs: []string{d}, Force: true}); err != nil {
			t.Fatalf("delete %s: %v", d, err)
		}
		if got := k.derived(d); got != nil {
			t.Errorf("a deleted issue derived %v, want none", historyTypes(got))
		}
		if got := k.local(d); len(got) != 0 {
			t.Errorf("local kept %d events for a deleted issue", len(got))
		}
		if got := k.derived("hev-nope"); got != nil {
			t.Errorf("a missing id derived %v, want none", historyTypes(got))
		}
	})
}

// TestServedHistoryEventsRefusesAJournalOffWorkspace is the 409: a project
// whose journal is off refuses the read with the typed sentinel cmd/bd renders.
func TestServedHistoryEventsRefusesAJournalOffWorkspace(t *testing.T) {
	env := newServedEnv(t, "hevo", func(cfg *httpapi.Config) {
		cfg.EventsJournalEnabled = false
	})
	k := newServedHistoryKit(t, env)
	k.create("hevo-a", "usr_dev")
	_, err := env.subject.IterEvents(t.Context(), "hevo-a", 0)
	if !errors.Is(err, wire.ErrEventsJournalDisabled) {
		t.Fatalf("IterEvents against a journal-off workspace = %v, want wire.ErrEventsJournalDisabled", err)
	}
}

// TestServedHistoryEventsAfterAPruneIsPartial is the 410: a journal pruned past
// the issue's creation is read from its floor, and the history says it is
// partial.
func TestServedHistoryEventsAfterAPruneIsPartial(t *testing.T) {
	env := newServedEnv(t, "hevt")
	ctx := t.Context()
	env.reference.SetEventsJournalEnabled(true)
	t.Cleanup(func() { env.reference.SetEventsJournalEnabled(false) })
	k := newServedHistoryKit(t, env)

	const id = "hevt-a"
	k.create(id, "usr_dev")
	k.update(id, "usr_dev", issueops.IssuePatch{Title: issueops.Field[string]{Set: true, Value: "edited"}})
	cursor, ok := any(env.reference).(storage.EventsJournalCursor)
	if !ok {
		t.Fatalf("%T does not implement storage.EventsJournalCursor", env.reference)
	}
	page, err := cursor.ReadEventsJournalPage(ctx, 0, 0)
	if err != nil || len(page.Rows) == 0 {
		t.Fatalf("read the journal: %d rows, %v", len(page.Rows), err)
	}
	last := page.Rows[len(page.Rows)-1].Seq
	if _, err := env.reference.PruneEventsJournal(ctx, last, 0, 0); err != nil {
		t.Fatalf("prune the journal below %d: %v", last, err)
	}
	k.close(id, "usr_dev", "done", true)

	var notes bytes.Buffer
	derived := k.derivedWithNotes(WithHistoryNotes(ctx, &notes), id)
	k.assertTypes(derived, []types.EventType{types.EventClosed})
	if !strings.Contains(notes.String(), "does not reach back to the creation of "+id) {
		t.Errorf("partial-history note = %q", notes.String())
	}
}

// servedHistoryKit drives the reference store's roles and reads both sides.
type servedHistoryKit struct {
	t         *testing.T
	env       *servedEnv
	lifecycle issueops.Lifecycle
	claimer   issueops.Claimer
	releaser  issueops.Releaser
	beats     issueops.Heartbeater
	deps      issueops.DependencyEditor
	commenter issueops.Commenter
	deleter   issueops.Deleter
}

func newServedHistoryKit(t *testing.T, env *servedEnv) *servedHistoryKit {
	t.Helper()
	k := &servedHistoryKit{t: t, env: env}
	var err error
	must := func(name string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s(): %v", name, err)
		}
	}
	k.lifecycle, err = env.reference.IssueLifecycle()
	must("IssueLifecycle")
	k.claimer, err = env.reference.IssueClaimer()
	must("IssueClaimer")
	k.releaser, err = env.reference.Releaser()
	must("Releaser")
	k.beats, err = env.reference.Heartbeater()
	must("Heartbeater")
	k.deps, err = env.reference.DependencyEditor()
	must("DependencyEditor")
	k.commenter, err = env.reference.Commenter()
	must("Commenter")
	k.deleter, err = env.reference.Deleter()
	must("Deleter")
	return k
}

// in is the kit bound to a subtest, so a failure stops that subtest.
func (k *servedHistoryKit) in(t *testing.T) *servedHistoryKit {
	bound := *k
	bound.t = t
	return &bound
}

func (k *servedHistoryKit) check(what string, err error) {
	k.t.Helper()
	if err != nil {
		k.t.Fatalf("%s: %v", what, err)
	}
}

func (k *servedHistoryKit) create(id, actor string, labels ...string) {
	k.t.Helper()
	k.createIssue(actor, &types.Issue{
		ID: id, Title: "bead " + id, IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2, Labels: labels,
	})
}

func (k *servedHistoryKit) createIssue(actor string, issue *types.Issue) {
	k.t.Helper()
	_, err := k.lifecycle.Create(k.t.Context(), issueops.CreateRequest{Actor: actor, Issue: issue})
	k.check("create "+issue.ID, err)
}

func (k *servedHistoryKit) update(id, actor string, patch issueops.IssuePatch) {
	k.t.Helper()
	k.updateRequest(issueops.UpdateRequest{Actor: actor, IssueID: id, Patch: patch})
}

func (k *servedHistoryKit) updateRequest(req issueops.UpdateRequest) {
	k.t.Helper()
	_, err := k.lifecycle.Update(k.t.Context(), req)
	k.check("update "+req.IssueID, err)
}

func (k *servedHistoryKit) heartbeat(id, actor string) {
	k.t.Helper()
	_, err := k.beats.Heartbeat(k.t.Context(), issueops.HeartbeatRequest{Actor: actor, IssueID: id})
	k.check("heartbeat "+id, err)
}

func (k *servedHistoryKit) claim(id, actor string) {
	k.t.Helper()
	_, err := k.claimer.Claim(k.t.Context(), issueops.ClaimRequest{Actor: actor, IssueID: id})
	k.check("claim "+id, err)
}

func (k *servedHistoryKit) release(id, actor string) {
	k.t.Helper()
	_, err := k.releaser.Release(k.t.Context(), issueops.ReleaseRequest{Actor: actor, IssueID: id})
	k.check("release "+id, err)
}

func (k *servedHistoryKit) addDep(from, to, actor string) {
	k.t.Helper()
	_, err := k.deps.AddDependencies(k.t.Context(), issueops.AddDependenciesRequest{Actor: actor,
		Edges: []issueops.DependencyEdge{{IssueID: from, DependsOnID: to, Type: types.DepBlocks}}})
	k.check("add dependency "+from+" -> "+to, err)
}

func (k *servedHistoryKit) removeDep(from, to, actor string) {
	k.t.Helper()
	_, err := k.deps.RemoveDependency(k.t.Context(), issueops.RemoveDependencyRequest{Actor: actor, IssueID: from, DependsOnID: to})
	k.check("remove dependency "+from+" -> "+to, err)
}

func (k *servedHistoryKit) close(id, actor, reason string, force bool) {
	k.t.Helper()
	_, err := k.lifecycle.Close(k.t.Context(), issueops.CloseRequest{Actor: actor, IssueID: id, Reason: reason, Force: force})
	k.check("close "+id, err)
}

func (k *servedHistoryKit) reopen(id, actor, reason string) {
	k.t.Helper()
	_, err := k.lifecycle.Reopen(k.t.Context(), issueops.ReopenRequest{Actor: actor, IssueID: id, Reason: reason})
	k.check("reopen "+id, err)
}

func (k *servedHistoryKit) comment(id, author, text string) {
	k.t.Helper()
	_, err := k.commenter.AddComment(k.t.Context(), issueops.AddCommentRequest{Author: author, IssueID: id, Text: text})
	k.check("comment on "+id, err)
}

// rename is `bd rename`'s store call; no wire operation renames, so a served
// journal holds one only when the served database was renamed in directly.
func (k *servedHistoryKit) rename(from, to, actor string) {
	k.t.Helper()
	issue, err := k.env.reference.GetIssue(k.t.Context(), from)
	k.check("read "+from, err)
	k.check("rename "+from+" -> "+to, k.env.reference.UpdateIssueID(k.t.Context(), from, to, issue, actor))
}

// derived is the client's answer, newest first.
func (k *servedHistoryKit) derived(id string) []*types.Event {
	k.t.Helper()
	return k.derivedWithNotes(WithHistoryNotes(k.t.Context(), &bytes.Buffer{}), id)
}

func (k *servedHistoryKit) derivedWithNotes(ctx context.Context, id string) []*types.Event {
	k.t.Helper()
	events := collectHistoryForTest(k.t, k.env.subject, ctx, id, 0)
	idShape := regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
	for _, e := range events {
		if !idShape.MatchString(e.ID) {
			k.t.Errorf("event id %q is not <seq>.<n>", e.ID)
		}
		if e.CreatedAt.Nanosecond() != 0 || e.CreatedAt.IsZero() {
			k.t.Errorf("event %s created_at = %s, want a whole second", e.ID, e.CreatedAt.Format(time.RFC3339Nano))
		}
	}
	return events
}

// local is the audit table's answer for id — what `bd history --events` reads
// in a local workspace.
func (k *servedHistoryKit) local(id string) []*types.Event {
	k.t.Helper()
	events, err := k.env.reference.GetEvents(k.t.Context(), id, 0)
	k.check("read the audit table for "+id, err)
	return events
}

func (k *servedHistoryKit) assertTypes(events []*types.Event, want []types.EventType) {
	k.t.Helper()
	if got := historyTypes(events); !slices.Equal(got, want) {
		var b strings.Builder
		for _, e := range events {
			fmt.Fprintf(&b, "\n  %s %s actor=%s new=%s comment=%s", e.ID, e.EventType, e.Actor,
				historyPtrString(e.NewValue), historyPtrString(e.Comment))
		}
		k.t.Fatalf("derived history (newest first) = %v\nwant %v%s", got, want, b.String())
	}
}

// assertSameAsAuditTable compares the derived events with the audit table's
// for id as multisets of historyProjection. local maps a local event type to
// the derived type a documented difference reads it as.
func (k *servedHistoryKit) assertSameAsAuditTable(id string, derived []*types.Event, local map[types.EventType]types.EventType) {
	k.t.Helper()
	var got, want []string
	for _, e := range derived {
		got = append(got, historyProjection(e, nil))
	}
	for _, e := range k.local(id) {
		want = append(want, historyProjection(e, local))
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		k.t.Errorf("derived history of %s differs from the audit table:\n derived:\n  %s\n local:\n  %s",
			id, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// assertSameAsAuditTableValuesAside is assertSameAsAuditTable with the
// events of one type compared on type and actor alone, for the type a documented
// difference spells with other values.
func (k *servedHistoryKit) assertSameAsAuditTableValuesAside(id string, derived []*types.Event, aside types.EventType) {
	k.t.Helper()
	project := func(e *types.Event) string {
		if e.EventType == aside {
			return fmt.Sprintf("%s actor=%s (values aside)", e.EventType, e.Actor)
		}
		return historyProjection(e, nil)
	}
	var got, want []string
	for _, e := range derived {
		got = append(got, project(e))
	}
	for _, e := range k.local(id) {
		want = append(want, project(e))
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		k.t.Errorf("derived history of %s differs from the audit table:\n derived:\n  %s\n local:\n  %s",
			id, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// historyProjection is what the comparison reads of one event: its type (after
// rename), actor, comment, and the old and new values (an object canonically
// re-encoded, anything else as written).
func historyProjection(e *types.Event, rename map[types.EventType]types.EventType) string {
	eventType := e.EventType
	if renamed, ok := rename[eventType]; ok {
		eventType = renamed
	}
	return fmt.Sprintf("%s actor=%s new=%s old=%s comment=%s", eventType, e.Actor,
		historyCanonical(e.NewValue), historyCanonical(e.OldValue), historyPtrString(e.Comment))
}

func historyCanonical(value *string) string {
	if value == nil {
		return "<absent>"
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(*value), &object); err != nil || object == nil {
		return fmt.Sprintf("%q", *value)
	}
	encoded, _ := json.Marshal(object)
	return string(encoded)
}

// historyAssignees lists the assignees the old and new values name.
func historyAssignees(events []*types.Event) []string {
	var out []string
	for _, e := range events {
		for _, value := range []*string{e.OldValue, e.NewValue} {
			var object map[string]any
			if value != nil && json.Unmarshal([]byte(*value), &object) == nil {
				if assignee, ok := object["assignee"].(string); ok && assignee != "" {
					out = append(out, assignee)
				}
			}
		}
	}
	return out
}

func historyTypes(events []*types.Event) []types.EventType {
	var out []types.EventType
	for _, e := range events {
		out = append(out, e.EventType)
	}
	return out
}

func countTypes(events []*types.Event, eventType types.EventType) int {
	n := 0
	for _, e := range events {
		if e.EventType == eventType {
			n++
		}
	}
	return n
}
