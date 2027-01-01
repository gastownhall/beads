//go:build cgo

package embeddeddolt_test

import (
	"context"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// journalProvenanceRow is one journal row's op, issue and provenance, read
// straight out of the table.
type journalProvenanceRow struct {
	op      string
	id      string
	model   string
	session string
}

func readJournalProvenanceRows(t *testing.T, env *testEnv) []journalProvenanceRow {
	t.Helper()
	ctx := context.Background()
	db, cleanup, err := embeddeddolt.OpenSQL(ctx, env.dataDir, env.database, "main")
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	defer cleanup()
	rows, err := db.QueryContext(ctx, "SELECT op, issue_id, model_id, session_id FROM bd_events_journal ORDER BY seq ASC")
	if err != nil {
		t.Fatalf("query journal: %v", err)
	}
	defer rows.Close()
	var out []journalProvenanceRow
	for rows.Next() {
		var r journalProvenanceRow
		if err := rows.Scan(&r.op, &r.id, &r.model, &r.session); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// TestEventsJournal_ProvenanceMatrixOnEmbedded runs one mutation of every
// journaled kind under a context that carries a model and a session, and
// asserts at the database that every row the workspace wrote names both.
//
// The two strings are not parameters: the journal seam reads them from the
// operation's context. So what needs proving is that the context a caller
// hands to a storage mutation is the one that reaches the seam, for every
// mutation kind, on both planes, and for the rows a request causes without
// asking for them (a cascade's dep_remove, a derived is_blocked update). A
// path that journals under some other context writes "" and fails here.
func TestEventsJournal_ProvenanceMatrixOnEmbedded(t *testing.T) {
	env := newTestEnv(t, "pm")
	store := env.store
	store.SetEventsJournalEnabled(true)
	const model, session = "vendor-model-9", "session-abc"
	ctx := issueops.WithJournalProvenance(context.Background(), issueops.JournalProvenance{
		ModelID: model, SessionID: session,
	})

	mustCreate := func(issue *types.Issue) {
		t.Helper()
		issue.Title = "t-" + issue.ID
		issue.IssueType = types.TypeTask
		issue.Status = types.StatusOpen
		if err := store.CreateIssue(ctx, issue, "alice"); err != nil {
			t.Fatalf("create %s: %v", issue.ID, err)
		}
	}

	mustCreate(&types.Issue{ID: "pm-a"})
	mustCreate(&types.Issue{ID: "pm-b"})
	// The wisp plane has its own insert path, and its create also stamps
	// arrival_seq through the journal seam.
	mustCreate(&types.Issue{ID: "pm-wisp-w", Ephemeral: true})
	if err := store.UpdateIssue(ctx, "pm-a", map[string]any{"title": "renamed"}, "alice"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := store.UpdateIssue(ctx, "pm-wisp-w", map[string]any{"title": "renamed wisp"}, "alice"); err != nil {
		t.Fatalf("update wisp: %v", err)
	}
	if err := store.AddLabel(ctx, "pm-a", "urgent", "alice"); err != nil {
		t.Fatalf("add label: %v", err)
	}
	if err := store.RemoveLabel(ctx, "pm-a", "urgent", "alice"); err != nil {
		t.Fatalf("remove label: %v", err)
	}
	if _, err := store.AddIssueComment(ctx, "pm-a", "alice", "a note"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if err := store.AddDependency(ctx, &types.Dependency{
		IssueID: "pm-b", DependsOnID: "pm-a", Type: types.DepBlocks,
	}, "alice"); err != nil {
		t.Fatalf("add dep: %v", err)
	}
	if err := store.RemoveDependency(ctx, "pm-b", "pm-a", "alice"); err != nil {
		t.Fatalf("remove dep: %v", err)
	}
	// Re-add, so the delete below has an edge to cascade off.
	if err := store.AddDependency(ctx, &types.Dependency{
		IssueID: "pm-b", DependsOnID: "pm-a", Type: types.DepBlocks,
	}, "alice"); err != nil {
		t.Fatalf("re-add dep: %v", err)
	}
	if err := store.CloseIssue(ctx, "pm-b", "done", "alice", ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	deleter, err := store.Deleter()
	if err != nil {
		t.Fatalf("Deleter(): %v", err)
	}
	if _, err := deleter.Delete(ctx, publicops.DeleteRequest{
		IDs: []string{"pm-a"}, Force: true, Actor: "alice",
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	rows := readJournalProvenanceRows(t, env)
	has := func(op, id string) bool {
		for _, r := range rows {
			if r.op == op && r.id == id {
				return true
			}
		}
		return false
	}
	// The spread is what makes the loop below mean something: each kind of
	// row has to be present before "every row carries both" covers it.
	for _, want := range []struct{ op, id string }{
		{"create", "pm-a"},
		{"create", "pm-wisp-w"},
		{"update", "pm-a"},
		{"update", "pm-wisp-w"},
		{"comment", "pm-a"},
		{"dep_add", "pm-b"},
		{"dep_remove", "pm-b"},
		{"close", "pm-b"},
		{"delete", "pm-a"},
		// The derived row: pm-b's is_blocked flips when its only blocker's
		// edge goes, and that update is journaled without being asked for.
		{"update", "pm-b"},
	} {
		if !has(want.op, want.id) {
			t.Errorf("no %s row for %s, so the matrix does not cover it\njournal: %+v", want.op, want.id, rows)
		}
	}
	for _, r := range rows {
		if r.model != model || r.session != session {
			t.Errorf("row %+v: model_id = %q, session_id = %q, want %q and %q: every row written under the context carries its provenance",
				r, r.model, r.session, model, session)
		}
	}

	// A mutation under a context that carries none records "" for both,
	// which is also what every row written before the columns existed reads
	// as. Nothing is inherited from an earlier write.
	if err := store.CreateIssue(context.Background(), &types.Issue{
		ID: "pm-plain", Title: "plain", IssueType: types.TypeTask, Status: types.StatusOpen,
	}, "alice"); err != nil {
		t.Fatalf("create under a plain context: %v", err)
	}
	var sawPlain bool
	for _, r := range readJournalProvenanceRows(t, env) {
		if r.id != "pm-plain" {
			continue
		}
		sawPlain = true
		if r.model != "" || r.session != "" {
			t.Errorf("row %+v written under a plain context: model_id = %q, session_id = %q, want both empty", r, r.model, r.session)
		}
	}
	if !sawPlain {
		t.Error("no journal row for pm-plain")
	}

	// The reader returns what the table holds.
	read, err := store.ReadEventsJournal(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("ReadEventsJournal: %v", err)
	}
	if len(read) == 0 {
		t.Fatal("ReadEventsJournal returned no rows")
	}
	for _, r := range read {
		wantModel, wantSession := model, session
		if r.IssueID == "pm-plain" {
			wantModel, wantSession = "", ""
		}
		if r.ModelID != wantModel || r.SessionID != wantSession {
			t.Errorf("read row seq=%d op=%s issue=%s: ModelID = %q, SessionID = %q, want %q and %q",
				r.Seq, r.Op, r.IssueID, r.ModelID, r.SessionID, wantModel, wantSession)
		}
	}
}

// TestAdaptiveJournal_PreProvenanceShape is the shape a workspace has when a
// binary that knows the model_id and session_id columns opens a table that
// does not carry them yet. The journal keeps working: activation succeeds and
// names both missing columns once, every write still lands, and the reader
// returns "" for both rather than failing its SELECT. Without the shape probe
// each of these writes would name a column the table lacks, and because the
// journal row commits in the mutation's own transaction, the user's write
// would roll back with it.
func TestAdaptiveJournal_PreProvenanceShape(t *testing.T) {
	te := newTestEnv(t, "pp")
	plain := context.Background()
	te.exec(t, plain, "ALTER TABLE bd_events_journal DROP COLUMN model_id")
	te.exec(t, plain, "ALTER TABLE bd_events_journal DROP COLUMN session_id")

	stderr := captureStderr(t, func() {
		te.store.SetEventsJournalEnabled(true)
	})
	if err := te.store.EventsJournalActivationError(); err != nil {
		t.Fatalf("activation on a table missing only the provenance columns must succeed, got: %v", err)
	}
	if n := strings.Count(stderr, "events journal:"); n != 1 {
		t.Fatalf("activation warning count = %d, want exactly 1:\n%s", n, stderr)
	}
	for _, want := range []string{"model_id", "session_id"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("activation warning does not name missing column %q:\n%s", want, stderr)
		}
	}

	ctx := issueops.WithJournalProvenance(plain, issueops.JournalProvenance{
		ModelID: "vendor-model-9", SessionID: "session-abc",
	})
	issue := &types.Issue{ID: "pp-1", Title: "before the columns", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	if err := te.store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("CreateIssue on a table without the provenance columns: %v", err)
	}
	if err := te.store.UpdateIssue(ctx, issue.ID, map[string]any{"title": "still writes"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue on a table without the provenance columns: %v", err)
	}

	rows, err := te.store.ReadEventsJournal(plain, 0, 0)
	if err != nil {
		t.Fatalf("ReadEventsJournal on a table without the provenance columns: %v", err)
	}
	var ops []string
	for _, r := range rows {
		if r.IssueID != issue.ID {
			continue
		}
		ops = append(ops, r.Op)
		if r.Actor != "tester" {
			t.Errorf("row op=%s: Actor = %q, want %q: a missing provenance column must not cost the row its actor", r.Op, r.Actor, "tester")
		}
		if r.ModelID != "" || r.SessionID != "" {
			t.Errorf("row op=%s: ModelID = %q, SessionID = %q, want both empty (the columns do not exist on this shape)", r.Op, r.ModelID, r.SessionID)
		}
	}
	if got, want := strings.Join(ops, ","), "create,update"; got != want {
		t.Fatalf("journaled ops for %s = %q, want %q", issue.ID, got, want)
	}
}
