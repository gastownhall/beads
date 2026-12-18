package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// This file holds the semantic contract every implementation of
// publicops.IssueHistory must satisfy: what issueops/issuehistory.go promises,
// asserted on every leg so `bd history` answers one trail whichever route it
// takes.
//
// HOW MANY VOTES: dolt and embedded dolt share one body per method
// (internal/storage/issueops/issue_history.go), and the unit of work reaches
// the same Events body through the domain repository and the same HistoryInTx
// through the use case. So a three-leg run is ONE reading of the SQL plus a
// check of three wrappers (transaction scope, request fields, error identity),
// which is why the cases assert sentinels and request-field effects. The
// served HTTP leg is the independent vote: it pages through the wire cursor.
//
// The pure parts (the look-ahead truncation, the snapshot limit) are pinned
// without a database in internal/storage/issueops/issue_history_test.go.

// IssueHistoryFixture supplies adapter-specific storage access for the
// issue-history assertions.
type IssueHistoryFixture struct {
	// IssuePrefix namespaces the ids each case seeds.
	IssuePrefix string
	// IssueHistory is the surface under test.
	IssueHistory publicops.IssueHistory
	// CreateIssue seeds a durable issue in the issues plane.
	CreateIssue func(context.Context, *types.Issue, string) error
	// CreateWisp seeds an ephemeral issue in the wisps plane.
	CreateWisp func(context.Context, *types.Issue, string) error
	// Exec runs raw statements on one session, OUT OF BAND: it is how a case
	// writes audit rows at chosen instants, which no role can produce (every
	// write stamps "now"). A nil Exec means this leg cannot seed audit rows,
	// and the cases that need it skip loudly.
	Exec func(ctx context.Context, statements []SQLStatement) error
	// Commit records one version-control commit of the working set, OUT OF
	// BAND, so the snapshot case has at least one snapshot to read on a leg
	// that keeps commit history. A nil Commit means this leg cannot make one,
	// and the snapshot case skips loudly rather than pass on an empty answer.
	Commit func(ctx context.Context, message string) error
}

// RunIssueHistory runs every issue-history case as a subtest of t.
func RunIssueHistory(t *testing.T, ctx context.Context, fixture IssueHistoryFixture) {
	t.Helper()
	t.Run("EventsOrderIsCreatedAtThenIDDescending", func(t *testing.T) { runIssueHistoryEventsOrder(t, ctx, fixture) })
	t.Run("EventsPagesWithoutDropOrRepeat", func(t *testing.T) { runIssueHistoryEventsPaging(t, ctx, fixture) })
	t.Run("EventsReadsTheWispPlane", func(t *testing.T) { runIssueHistoryEventsWispPlane(t, ctx, fixture) })
	t.Run("MissingIDIsEmptyNotAnError", func(t *testing.T) { runIssueHistoryMissingID(t, ctx, fixture) })
	t.Run("RefusesInvalidRequests", func(t *testing.T) { runIssueHistoryValidation(t, ctx, fixture) })
	t.Run("SnapshotsAreTheIssueNewestFirst", func(t *testing.T) { runIssueHistorySnapshots(t, ctx, fixture) })
}

func ihID(f IssueHistoryFixture, suffix string) string { return f.IssuePrefix + "-ih-" + suffix }

func ihSeed(t *testing.T, ctx context.Context, f IssueHistoryFixture, id string, wisp bool) {
	t.Helper()
	issue := &types.Issue{ID: id, Title: "history " + id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	create := f.CreateIssue
	if wisp {
		issue.Ephemeral = true
		create = f.CreateWisp
	}
	if err := create(ctx, issue, "seed"); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

// ihInsertEvents writes audit rows at chosen instants into table.
func ihInsertEvents(t *testing.T, ctx context.Context, f IssueHistoryFixture, table, issueID string, rows map[string]time.Time) {
	t.Helper()
	if f.Exec == nil {
		t.Skip("fixture cannot write raw SQL: Exec is nil, and no role writes an audit row at a chosen instant")
	}
	stmts := make([]SQLStatement, 0, len(rows))
	for id, at := range rows {
		stmts = append(stmts, SQLStatement{
			Query: fmt.Sprintf("INSERT INTO %s (id, issue_id, event_type, actor, created_at) VALUES (?, ?, ?, ?, ?)", table),
			Args:  []any{id, issueID, string(types.EventUpdated), "contract", at.UTC().Format("2006-01-02 15:04:05")},
		})
	}
	if err := f.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed %s rows for %s: %v", table, issueID, err)
	}
}

func ihAllEvents(t *testing.T, ctx context.Context, f IssueHistoryFixture, id string) []*types.Event {
	t.Helper()
	page, err := f.IssueHistory.Events(ctx, publicops.IssueEventsRequest{IssueID: id, Limit: 0})
	if err != nil {
		t.Fatalf("Events(%s): %v", id, err)
	}
	if page.Events == nil {
		t.Fatalf("Events(%s).Events is nil; the leaf promises an empty slice", id)
	}
	if page.More {
		t.Fatalf("Events(%s) with Limit 0 reported More", id)
	}
	return page.Events
}

// ihAssertOrdered checks the leaf's pinned order over a whole trail.
func ihAssertOrdered(t *testing.T, events []*types.Event) {
	t.Helper()
	for i := 1; i < len(events); i++ {
		a, b := events[i-1], events[i]
		if a.CreatedAt.Before(b.CreatedAt) || (a.CreatedAt.Equal(b.CreatedAt) && a.ID < b.ID) {
			t.Fatalf("events[%d]=(%v,%s) sorts before events[%d]=(%v,%s); want created_at DESC, id DESC",
				i-1, a.CreatedAt, a.ID, i, b.CreatedAt, b.ID)
		}
	}
}

func ihIDs(events []*types.Event) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.ID)
	}
	return out
}

// runIssueHistoryEventsOrder pins issuehistory.go's "created_at descending,
// then id descending": three rows in one instant come back by id descending,
// below a newer row and above an older one.
func runIssueHistoryEventsOrder(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	id := ihID(f, "order")
	ihSeed(t, ctx, f, id, false)
	same := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	ihInsertEvents(t, ctx, f, "events", id, map[string]time.Time{
		id + "-e-b":     same,
		id + "-e-c":     same,
		id + "-e-a":     same,
		id + "-e-newer": same.Add(time.Hour),
		id + "-e-older": same.Add(-time.Hour),
	})
	events := ihAllEvents(t, ctx, f, id)
	ihAssertOrdered(t, events)
	var seeded []string
	for _, e := range events {
		if e.CreatedAt.Year() == 2001 {
			seeded = append(seeded, e.ID)
		}
	}
	want := []string{id + "-e-newer", id + "-e-c", id + "-e-b", id + "-e-a", id + "-e-older"}
	if fmt.Sprint(seeded) != fmt.Sprint(want) {
		t.Fatalf("seeded rows in order %v, want %v", seeded, want)
	}
	for _, e := range events {
		if e.IssueID != id {
			t.Fatalf("event %s belongs to %s, want %s", e.ID, e.IssueID, id)
		}
	}
}

// runIssueHistoryEventsPaging pins "a keyset page boundary never drops or
// repeats a row": walking Limit 2 pages with After set to each page's last row
// reproduces the Limit 0 trail exactly, and the last page reports no More.
func runIssueHistoryEventsPaging(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	id := ihID(f, "paging")
	ihSeed(t, ctx, f, id, false)
	same := time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC)
	ihInsertEvents(t, ctx, f, "events", id, map[string]time.Time{
		id + "-p1": same, id + "-p2": same, id + "-p3": same, id + "-p4": same,
		id + "-p5": same.Add(-time.Minute),
	})
	full := ihAllEvents(t, ctx, f, id)
	if len(full) < 5 {
		t.Fatalf("trail has %d events, want at least the 5 seeded", len(full))
	}

	var walked []*types.Event
	req := publicops.IssueEventsRequest{IssueID: id, Limit: 2}
	for pages := 0; ; pages++ {
		if pages > len(full) {
			t.Fatalf("paging did not terminate after %d pages", pages)
		}
		page, err := f.IssueHistory.Events(ctx, req)
		if err != nil {
			t.Fatalf("Events page %d: %v", pages, err)
		}
		if len(page.Events) > 2 {
			t.Fatalf("page %d has %d events, over the limit 2", pages, len(page.Events))
		}
		walked = append(walked, page.Events...)
		if !page.More {
			break
		}
		if len(page.Events) == 0 {
			t.Fatalf("page %d reported More with no events", pages)
		}
		last := page.Events[len(page.Events)-1]
		req = publicops.IssueEventsRequest{IssueID: id, Limit: 2, After: &publicops.IssueEventPosition{CreatedAt: last.CreatedAt, ID: last.ID}}
	}
	if fmt.Sprint(ihIDs(walked)) != fmt.Sprint(ihIDs(full)) {
		t.Fatalf("paged walk %v, want the whole trail %v", ihIDs(walked), ihIDs(full))
	}
}

// runIssueHistoryEventsWispPlane pins "a live wisp's id reads the wisp-plane
// table": a row in wisp_events is answered for a wisp id.
func runIssueHistoryEventsWispPlane(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	id := ihID(f, "wisp")
	ihSeed(t, ctx, f, id, true)
	ihInsertEvents(t, ctx, f, "wisp_events", id, map[string]time.Time{id + "-w1": time.Date(2003, 1, 1, 0, 0, 0, 0, time.UTC)})
	events := ihAllEvents(t, ctx, f, id)
	found := false
	for _, e := range events {
		if e.ID == id+"-w1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("wisp trail %v lacks the wisp_events row %s-w1", ihIDs(events), id)
	}
}

// runIssueHistoryMissingID pins "an id that names nothing is an empty page,
// never ErrNotFound" for Events, and "an empty answer" for Snapshots.
func runIssueHistoryMissingID(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	id := ihID(f, "never-created")
	if events := ihAllEvents(t, ctx, f, id); len(events) != 0 {
		t.Fatalf("Events(%s) = %v, want empty", id, ihIDs(events))
	}
	page, err := f.IssueHistory.Events(ctx, publicops.IssueEventsRequest{IssueID: id, Limit: 10})
	if err != nil || len(page.Events) != 0 || page.More {
		t.Fatalf("Events(%s, 10) = %+v, %v; want empty, no More, nil", id, page, err)
	}
	snaps, err := f.IssueHistory.Snapshots(ctx, publicops.IssueHistoryRequest{IssueID: id})
	if errors.Is(err, publicops.ErrHistoryUnavailable) {
		t.Skip("this leg keeps no commit history")
	}
	if err != nil || len(snaps) != 0 {
		t.Fatalf("Snapshots(%s) = %v, %v; want empty, nil", id, snaps, err)
	}
}

// runIssueHistoryValidation pins the leaf's ErrValidation clause.
func runIssueHistoryValidation(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	for name, req := range map[string]publicops.IssueEventsRequest{
		"empty id":       {IssueID: "", Limit: 1},
		"negative limit": {IssueID: ihID(f, "v"), Limit: -1},
		"over the max":   {IssueID: ihID(f, "v"), Limit: publicops.MaxIssueEventsPage + 1},
	} {
		if _, err := f.IssueHistory.Events(ctx, req); !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("Events(%s) error = %v, want ErrValidation", name, err)
		}
	}
	for name, req := range map[string]publicops.IssueHistoryRequest{
		"empty id":       {IssueID: "", Limit: 0},
		"negative limit": {IssueID: ihID(f, "v"), Limit: -1},
	} {
		if _, err := f.IssueHistory.Snapshots(ctx, req); !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("Snapshots(%s) error = %v, want ErrValidation", name, err)
		}
	}
}

// runIssueHistorySnapshots pins "committed versions, newest commit first" and
// the Limit truncation to the newest. It commits out of band first, so the
// answer is never vacuously empty on a leg that keeps commit history.
func runIssueHistorySnapshots(t *testing.T, ctx context.Context, f IssueHistoryFixture) {
	id := ihID(f, "snap")
	ihSeed(t, ctx, f, id, false)
	if f.Commit == nil {
		t.Skip("fixture cannot make a commit: Commit is nil, so no snapshot can be guaranteed to exist")
	}
	if err := f.Commit(ctx, "issue history contract: "+id); err != nil {
		t.Fatalf("commit %s: %v", id, err)
	}
	snaps, err := f.IssueHistory.Snapshots(ctx, publicops.IssueHistoryRequest{IssueID: id, Limit: 0})
	if errors.Is(err, publicops.ErrHistoryUnavailable) {
		t.Skip("this leg keeps no commit history")
	}
	if err != nil {
		t.Fatalf("Snapshots(%s): %v", id, err)
	}
	if len(snaps) == 0 {
		t.Fatalf("Snapshots(%s) is empty after a commit that holds the issue; want at least one snapshot", id)
	}
	for i, s := range snaps {
		if s.Issue == nil || s.Issue.ID != id || s.CommitHash == "" {
			t.Fatalf("snapshot %d = %+v, want this issue at a commit", i, s)
		}
		if i > 0 && snaps[i-1].CommitDate.Before(s.CommitDate) {
			t.Fatalf("snapshot %d is newer than snapshot %d; want newest first", i, i-1)
		}
	}
	{
		one, err := f.IssueHistory.Snapshots(ctx, publicops.IssueHistoryRequest{IssueID: id, Limit: 1})
		if err != nil || len(one) != 1 || one[0].CommitHash != snaps[0].CommitHash {
			t.Fatalf("Snapshots(Limit 1) = %+v, %v; want the newest %s", one, err, snaps[0].CommitHash)
		}
	}
}
