package dolt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// errRollbackProbe is the sentinel a journal test returns from a transaction
// callback to force a rollback without any real failure.
var errRollbackProbe = errors.New("journal test: deliberate rollback")

// enableJournalForTest activates only this store. Journal tests run alongside
// unrelated store tests, so a process-global switch would leak across them.
func enableJournalForTest(t *testing.T, store *DoltStore) {
	t.Helper()
	store.SetEventsJournalEnabled(true)
	t.Cleanup(func() { store.SetEventsJournalEnabled(false) })
}

// jrow is one journal row read back in seq order.
type jrow struct {
	seq int64
	op  string
	id  string
}

func readJournalRows(t *testing.T, store *DoltStore) []jrow {
	t.Helper()
	rows, err := store.db.QueryContext(context.Background(),
		`SELECT seq, op, issue_id FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatalf("query journal: %v", err)
	}
	defer rows.Close()
	var out []jrow
	for rows.Next() {
		var r jrow
		if err := rows.Scan(&r.seq, &r.op, &r.id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func clearJournal(t *testing.T, store *DoltStore) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), "DELETE FROM bd_events_journal"); err != nil {
		t.Fatalf("clear journal: %v", err)
	}
}

// journalActorFor returns the actor column of the LAST journal row with the
// given op for id, and whether such a row exists.
func journalActorFor(t *testing.T, store *DoltStore, op, id string) (string, bool) {
	t.Helper()
	var actor string
	err := store.db.QueryRowContext(context.Background(),
		`SELECT actor FROM bd_events_journal WHERE op = ? AND issue_id = ? ORDER BY seq DESC LIMIT 1`,
		op, id).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("query journal actor: %v", err)
	}
	return actor, true
}

// hasOpFor reports whether the journal holds a row with the given op for id.
func hasOpFor(rows []jrow, op, id string) bool {
	for _, r := range rows {
		if r.op == op && r.id == id {
			return true
		}
	}
	return false
}

// journalDepDeltas renders the journal as op:id[->target:kind] strings, the
// form the relationship-delta assertions compare against.
func journalDepDeltas(t *testing.T, store *DoltStore) []string {
	t.Helper()
	rows, err := store.db.QueryContext(context.Background(),
		`SELECT op, issue_id, dep_json FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatalf("query journal: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var op, id string
		var depJSON []byte
		if err := rows.Scan(&op, &id, &depJSON); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if len(depJSON) == 0 {
			got = append(got, op+":"+id)
			continue
		}
		var dep issueops.EventDep
		if err := json.Unmarshal(depJSON, &dep); err != nil {
			t.Fatalf("decode dep payload: %v", err)
		}
		got = append(got, op+":"+id+"->"+dep.Target+":"+dep.Kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return got
}

// TestEventsJournal_SeamEntryPoints drives the mutation entry points the
// op-by-op tests do not — rename, wisps, reopen, ready-claim, lease reclaim,
// by-source-repo bulk delete, unclaim, and creation-time dependencies — through
// the real DoltStore and asserts each lands in the journal at the issueops seam.
func TestEventsJournal_SeamEntryPoints(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: "t-" + id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}

	t.Run("rename", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-rn-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		iss, err := store.GetIssue(ctx, "bd-rn-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		clearJournal(t, store)
		if err := store.UpdateIssueID(ctx, "bd-rn-1", "bd-rn-2", iss, "actor"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		rows := readJournalRows(t, store)
		if !hasOpFor(rows, "delete", "bd-rn-1") || !hasOpFor(rows, "create", "bd-rn-2") {
			t.Fatalf("rename must journal an old-node delete and new-node create; got %+v", rows)
		}
	})

	t.Run("wisp create/update/close", func(t *testing.T) {
		clearJournal(t, store)
		w := &types.Issue{Title: "wisp work", IssueType: types.TypeTask, Status: types.StatusOpen, Ephemeral: true}
		if err := store.CreateIssue(ctx, w, "actor"); err != nil {
			t.Fatalf("create wisp: %v", err)
		}
		if err := store.UpdateIssue(ctx, w.ID, map[string]interface{}{"title": "wisp renamed"}, "actor"); err != nil {
			t.Fatalf("update wisp: %v", err)
		}
		if err := store.CloseIssue(ctx, w.ID, "done", "actor", ""); err != nil {
			t.Fatalf("close wisp: %v", err)
		}
		rows := readJournalRows(t, store)
		for _, op := range []string{"create", "update", "close"} {
			if !hasOpFor(rows, op, w.ID) {
				t.Fatalf("wisp must journal %q for %s; got %+v", op, w.ID, rows)
			}
		}
	})

	t.Run("active wisp delete", func(t *testing.T) {
		w := &types.Issue{Title: "wisp doomed", IssueType: types.TypeTask, Status: types.StatusOpen, Ephemeral: true}
		if err := store.CreateIssue(ctx, w, "actor"); err != nil {
			t.Fatalf("create wisp: %v", err)
		}
		clearJournal(t, store)
		if err := store.DeleteIssue(ctx, w.ID); err != nil {
			t.Fatalf("delete wisp: %v", err)
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "delete", w.ID) {
			t.Fatalf("active wisp delete must journal a delete for %s; got %+v", w.ID, rows)
		}
	})

	t.Run("wisp slot set/clear", func(t *testing.T) {
		// Wisp slot writes route through mergeMetadataWisp/clearMetadataWisp,
		// which mint their own transaction rather than going through
		// withWriteTx. That branch journaled nothing while the identical
		// permanent-issue branch journaled fine — the asymmetry this covers.
		w := &types.Issue{Title: "wisp slots", IssueType: types.TypeTask, Status: types.StatusOpen, Ephemeral: true}
		if err := store.CreateIssue(ctx, w, "actor"); err != nil {
			t.Fatalf("create wisp: %v", err)
		}
		clearJournal(t, store)
		if err := store.SlotSet(ctx, w.ID, "phase", "build", "actor"); err != nil {
			t.Fatalf("slot set on wisp: %v", err)
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", w.ID) {
			t.Fatalf("wisp SlotSet must journal an update for %s; got %+v", w.ID, rows)
		}
		clearJournal(t, store)
		if err := store.SlotClear(ctx, w.ID, "phase", "actor"); err != nil {
			t.Fatalf("slot clear on wisp: %v", err)
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", w.ID) {
			t.Fatalf("wisp SlotClear must journal an update for %s; got %+v", w.ID, rows)
		}
	})

	t.Run("transaction comment writes", func(t *testing.T) {
		// The storage.Transaction surface writes comment rows directly rather
		// than through the journaling issueops leaves, so both methods must
		// journal on their own.
		if err := store.CreateIssue(ctx, mk("bd-tx-comment-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		clearJournal(t, store)
		imported := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		if err := store.RunInTransaction(ctx, "journal transaction comments", func(tx storage.Transaction) error {
			if _, err := tx.ImportIssueComment(ctx, "bd-tx-comment-1", "alice", "imported in tx", imported); err != nil {
				return err
			}
			return tx.AddComment(ctx, "bd-tx-comment-1", "bob", "audit in tx")
		}); err != nil {
			t.Fatalf("transaction comments: %v", err)
		}
		rows := readJournalRows(t, store)
		var comments int
		for _, r := range rows {
			if r.op == "comment" && r.id == "bd-tx-comment-1" {
				comments++
			}
		}
		if comments != 2 {
			t.Fatalf("transaction comment writes must each journal a comment op; got %+v", rows)
		}
	})

	t.Run("transaction label writes", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-tx-label-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		clearJournal(t, store)
		if err := store.RunInTransaction(ctx, "journal transaction labels", func(tx storage.Transaction) error {
			if err := tx.AddLabel(ctx, "bd-tx-label-1", "demo", "actor"); err != nil {
				return err
			}
			return tx.RemoveLabel(ctx, "bd-tx-label-1", "demo", "actor")
		}); err != nil {
			t.Fatalf("transaction labels: %v", err)
		}
		rows := readJournalRows(t, store)
		if len(rows) != 2 || !hasOpFor(rows, "update", "bd-tx-label-1") {
			t.Fatalf("transaction add/remove label must each journal an update; got %+v", rows)
		}
	})

	t.Run("reopen", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-ro-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := store.CloseIssue(ctx, "bd-ro-1", "done", "actor", ""); err != nil {
			t.Fatalf("close: %v", err)
		}
		clearJournal(t, store)
		if err := store.ReopenIssue(ctx, "bd-ro-1", "back", "actor"); err != nil {
			t.Fatalf("reopen: %v", err)
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", "bd-ro-1") {
			t.Fatalf("reopen must journal an update; got %+v", rows)
		}
	})

	t.Run("ready-claim and unclaim", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-rc-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		clearJournal(t, store)
		claimed, err := store.ClaimReadyIssue(ctx, types.WorkFilter{}, "worker")
		if err != nil {
			t.Fatalf("claim-ready: %v", err)
		}
		if claimed == nil {
			t.Fatalf("claim-ready returned no issue")
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", claimed.ID) {
			t.Fatalf("ready-claim must journal an update for %s; got %+v", claimed.ID, rows)
		}
		clearJournal(t, store)
		if err := store.UnclaimIssue(ctx, claimed.ID, "worker", false); err != nil {
			t.Fatalf("unclaim: %v", err)
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", claimed.ID) {
			t.Fatalf("unclaim must journal an update for %s; got %+v", claimed.ID, rows)
		}
	})

	t.Run("lease reclaim", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-lease-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := store.ClaimIssue(ctx, "bd-lease-1", "worker"); err != nil {
			t.Fatalf("claim: %v", err)
		}
		clearJournal(t, store)
		// Negative olderThan pushes the cutoff into the future so the fresh lease
		// counts as expired and is reclaimed deterministically.
		reclaimed, err := store.ReclaimExpiredLeases(ctx, -24*time.Hour, types.ReclaimFilter{}, "reaper")
		if err != nil {
			t.Fatalf("reclaim: %v", err)
		}
		if len(reclaimed) == 0 {
			t.Fatalf("expected at least one reclaimed lease")
		}
		if rows := readJournalRows(t, store); !hasOpFor(rows, "update", reclaimed[0].ID) {
			t.Fatalf("lease reclaim must journal an update for %s; got %+v", reclaimed[0].ID, rows)
		}
	})

	t.Run("delete by source repo", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("bd-sr-1"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := store.CreateIssue(ctx, mk("bd-sr-2"), "actor"); err != nil {
			t.Fatalf("create: %v", err)
		}
		// source_repo is internal routing state not set on the create path here;
		// stamp it directly so the bulk delete has a repo to match.
		if _, err := store.db.ExecContext(ctx,
			"UPDATE issues SET source_repo = 'repo-z' WHERE id IN ('bd-sr-1','bd-sr-2')"); err != nil {
			t.Fatalf("stamp source_repo: %v", err)
		}
		clearJournal(t, store)
		n, err := store.DeleteIssuesBySourceRepo(ctx, "repo-z")
		if err != nil {
			t.Fatalf("delete by source repo: %v", err)
		}
		if n != 2 {
			t.Fatalf("expected 2 deleted, got %d", n)
		}
		rows := readJournalRows(t, store)
		if !hasOpFor(rows, "delete", "bd-sr-1") || !hasOpFor(rows, "delete", "bd-sr-2") {
			t.Fatalf("by-source-repo bulk delete must journal each row; got %+v", rows)
		}
	})

	t.Run("creation-time comments", func(t *testing.T) {
		// Bulk import carries comments inline on the issue. Issue hydration
		// joins labels but NOT comments, so the create snapshot cannot carry
		// them — without their own ops an imported comment is unreplayable,
		// which is the whole point of the comment op.
		clearJournal(t, store)
		withComments := mk("test-ct-comments")
		withComments.Comments = []*types.Comment{
			{Author: "alice", Text: "first imported", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
			{Author: "bob", Text: "second imported", CreatedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)},
		}
		if err := store.CreateIssues(ctx, []*types.Issue{withComments}, "actor"); err != nil {
			t.Fatalf("create with comments: %v", err)
		}
		rows := readJournalRows(t, store)
		var createSeq int64
		var commentSeqs []int64
		for _, r := range rows {
			if r.id != "test-ct-comments" {
				continue
			}
			switch r.op {
			case "create":
				createSeq = r.seq
			case "comment":
				commentSeqs = append(commentSeqs, r.seq)
			}
		}
		if createSeq == 0 {
			t.Fatalf("create must journal; got %+v", rows)
		}
		if len(commentSeqs) != 2 {
			t.Fatalf("each creation-time comment must journal a comment op; got %+v", rows)
		}
		for _, seq := range commentSeqs {
			if seq <= createSeq {
				t.Fatalf("comment op at seq %d must follow the create at seq %d — a consumer must not be told about a comment on a bead it has not seen created", seq, createSeq)
			}
		}
		// The payload must carry the replayable text, not just a snapshot.
		var payloads []issueops.EventComment
		crows, err := store.db.QueryContext(ctx,
			`SELECT comment_json FROM bd_events_journal WHERE op = 'comment' AND issue_id = ? ORDER BY seq`, "test-ct-comments")
		if err != nil {
			t.Fatal(err)
		}
		defer crows.Close()
		for crows.Next() {
			var raw []byte
			if err := crows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var c issueops.EventComment
			if err := json.Unmarshal(raw, &c); err != nil {
				t.Fatal(err)
			}
			payloads = append(payloads, c)
		}
		if err := crows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(payloads) != 2 || payloads[0].Text != "first imported" || payloads[1].Text != "second imported" {
			t.Fatalf("creation-time comment payloads = %+v, want both texts replayable", payloads)
		}
		if payloads[0].ID == "" || payloads[0].Author != "alice" {
			t.Fatalf("creation-time comment payload missing id/author: %+v", payloads[0])
		}
	})

	t.Run("creation-time dependency", func(t *testing.T) {
		if err := store.CreateIssue(ctx, mk("test-ct-target"), "actor"); err != nil {
			t.Fatalf("create target: %v", err)
		}
		clearJournal(t, store)
		dep := mk("test-ct-dep")
		dep.Dependencies = []*types.Dependency{{
			IssueID: "test-ct-dep", DependsOnID: "test-ct-target", Type: types.DepBlocks,
		}}
		if err := store.CreateIssues(ctx, []*types.Issue{dep}, "actor"); err != nil {
			t.Fatalf("create with dep: %v", err)
		}
		rows := readJournalRows(t, store)
		if !hasOpFor(rows, "create", "test-ct-dep") {
			t.Fatalf("create must journal; got %+v", rows)
		}
		if !hasOpFor(rows, "dep_add", "test-ct-dep") {
			t.Fatalf("creation-time dependency must journal a dep_add for the source; got %+v", rows)
		}
	})
}

// TestEventsJournal_RenameRelationshipDeltas proves a cursor consumer can
// replay a rename without querying current graph state. Both source and target
// endpoints are explicit in old-edge removals and new-edge additions.
func TestEventsJournal_RenameRelationshipDeltas(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	for _, id := range []string{"bd-rn-old", "bd-rn-out", "bd-rn-in"} {
		if err := store.CreateIssue(ctx, mk(id), "actor"); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, dep := range []*types.Dependency{
		{IssueID: "bd-rn-old", DependsOnID: "bd-rn-out", Type: types.DepBlocks},
		{IssueID: "bd-rn-in", DependsOnID: "bd-rn-old", Type: types.DepRelated},
	} {
		if err := store.AddDependency(ctx, dep, "actor"); err != nil {
			t.Fatalf("add dependency %+v: %v", dep, err)
		}
	}
	clearJournal(t, store)
	issue, err := store.GetIssue(ctx, "bd-rn-old")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateIssueID(ctx, "bd-rn-old", "bd-rn-new", issue, "actor"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	got := journalDepDeltas(t, store)
	want := []string{
		"dep_remove:bd-rn-in->bd-rn-old:related",
		"dep_remove:bd-rn-old->bd-rn-out:blocks",
		"delete:bd-rn-old",
		"create:bd-rn-new",
		"dep_add:bd-rn-in->bd-rn-new:related",
		"dep_add:bd-rn-new->bd-rn-out:blocks",
	}
	if len(got) != len(want) {
		t.Fatalf("rename journal = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rename journal[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

// TestEventsJournal_DeleteRelationshipDeltas guards the direct-store path:
// both incoming and outgoing edges are explicit dep_remove rows before the
// deleted node, so replay never relies on implicit database cascades.
func TestEventsJournal_DeleteRelationshipDeltas(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	for _, id := range []string{"bd-del-center", "bd-del-in", "bd-del-out"} {
		if err := store.CreateIssue(ctx, mk(id), "actor"); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, dep := range []*types.Dependency{
		{IssueID: "bd-del-center", DependsOnID: "bd-del-out", Type: types.DepBlocks},
		{IssueID: "bd-del-in", DependsOnID: "bd-del-center", Type: types.DepRelated},
	} {
		if err := store.AddDependency(ctx, dep, "actor"); err != nil {
			t.Fatalf("add dependency %+v: %v", dep, err)
		}
	}
	clearJournal(t, store)
	if err := store.DeleteIssue(ctx, "bd-del-center"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	got := journalDepDeltas(t, store)
	want := []string{
		"dep_remove:bd-del-center->bd-del-out:blocks",
		"dep_remove:bd-del-in->bd-del-center:related",
		"delete:bd-del-center",
	}
	if len(got) != len(want) {
		t.Fatalf("delete journal = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delete journal[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

// TestEventsJournal_CascadeDeleteJournalsEveryChild asserts a cascade delete
// records every bead it removes — the finding the decorator design could not
// cover.
func TestEventsJournal_CascadeDeleteJournalsEveryChild(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	for _, id := range []string{"bd-cd-parent", "bd-cd-child", "bd-cd-grandchild"} {
		if err := store.CreateIssue(ctx, mk(id), "actor"); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, dep := range []*types.Dependency{
		{IssueID: "bd-cd-child", DependsOnID: "bd-cd-parent", Type: types.DepParentChild},
		{IssueID: "bd-cd-grandchild", DependsOnID: "bd-cd-child", Type: types.DepParentChild},
	} {
		if err := store.AddDependency(ctx, dep, "actor"); err != nil {
			t.Fatalf("add dependency %+v: %v", dep, err)
		}
	}
	clearJournal(t, store)

	if _, err := store.DeleteIssues(ctx, []string{"bd-cd-parent"}, true, true, false); err != nil {
		t.Fatalf("cascade delete: %v", err)
	}
	rows := readJournalRows(t, store)
	for _, id := range []string{"bd-cd-parent", "bd-cd-child", "bd-cd-grandchild"} {
		if !hasOpFor(rows, "delete", id) {
			t.Fatalf("cascade delete must journal %s; got %+v", id, rows)
		}
	}
}

// TestEventsJournal_ReplayFromZero proves the journal is a complete, ordered,
// replayable record: applying every row in seq order (set snapshot on
// create/update/close/comment/dep_*, drop on delete) reconstructs exactly the
// store's final live set.
func TestEventsJournal_ReplayFromZero(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)
	clearJournal(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: "t-" + id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must(store.CreateIssue(ctx, mk("bd-rp-1"), "a"), "create 1")
	must(store.CreateIssue(ctx, mk("bd-rp-2"), "a"), "create 2")
	must(store.CreateIssue(ctx, mk("bd-rp-3"), "a"), "create 3")
	must(store.UpdateIssue(ctx, "bd-rp-1", map[string]interface{}{"title": "renamed"}, "a"), "update")
	must(store.CloseIssue(ctx, "bd-rp-2", "done", "a", ""), "close")
	must(store.DeleteIssue(ctx, "bd-rp-3"), "delete")

	live := map[string]bool{}
	for _, r := range readJournalRows(t, store) {
		if r.op == "delete" {
			delete(live, r.id)
			continue
		}
		live[r.id] = true
	}

	got := make([]string, 0, len(live))
	for id := range live {
		got = append(got, id)
	}
	sort.Strings(got)
	// The store's actual surviving set: rp-1 (updated) and rp-2 (closed but still
	// a row); rp-3 was deleted.
	want := []string{"bd-rp-1", "bd-rp-2"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("replayed live set %v, want %v", got, want)
	}
	for _, id := range want {
		if _, err := store.GetIssue(ctx, id); err != nil {
			t.Fatalf("replayed id %s should still exist in the store: %v", id, err)
		}
	}
	if _, err := store.GetIssue(ctx, "bd-rp-3"); err == nil {
		t.Fatalf("bd-rp-3 was deleted; replay must not resurrect it")
	}
}

// TestEventsJournal_DependencySnapshotsFollowBlockedState proves that a
// consumer never observes a dependency delta whose issue snapshot predates the
// derived is_blocked state committed with that graph change. It also pins the
// exact metadata replacement payload used to replay same-type refreshes.
func TestEventsJournal_DependencySnapshotsFollowBlockedState(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	for _, id := range []string{"bd-js-source", "bd-js-target"} {
		if err := store.CreateIssue(ctx, mk(id), "actor"); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	clearJournal(t, store)

	add := func(metadata string) {
		t.Helper()
		if err := store.AddDependency(ctx, &types.Dependency{IssueID: "bd-js-source", DependsOnID: "bd-js-target", Type: types.DepBlocks, Metadata: metadata}, "actor"); err != nil {
			t.Fatalf("add dependency: %v", err)
		}
	}
	readLast := func() (types.Issue, issueops.EventDep) {
		t.Helper()
		var issueJSON, depJSON []byte
		if err := store.db.QueryRowContext(ctx, `SELECT issue_json, dep_json FROM bd_events_journal ORDER BY seq DESC LIMIT 1`).Scan(&issueJSON, &depJSON); err != nil {
			t.Fatalf("read journal: %v", err)
		}
		var issue types.Issue
		var dep issueops.EventDep
		if err := json.Unmarshal(issueJSON, &issue); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(depJSON, &dep); err != nil {
			t.Fatal(err)
		}
		return issue, dep
	}

	add(`{"revision":"A"}`)
	issue, dep := readLast()
	if !issue.IsBlocked || dep.Metadata != `{"revision":"A"}` {
		t.Fatalf("initial dep_add = issue(blocked=%v), dep=%+v; want blocked snapshot and metadata A", issue.IsBlocked, dep)
	}
	add(`{"revision":"B"}`)
	issue, dep = readLast()
	if !issue.IsBlocked || dep.Metadata != `{"revision":"B"}` {
		t.Fatalf("metadata refresh = issue(blocked=%v), dep=%+v; want blocked snapshot and metadata B", issue.IsBlocked, dep)
	}
	if err := store.RemoveDependency(ctx, "bd-js-source", "bd-js-target", "actor"); err != nil {
		t.Fatalf("remove dependency: %v", err)
	}
	issue, dep = readLast()
	if issue.IsBlocked || dep.Metadata != `{"revision":"B"}` {
		t.Fatalf("dep_remove = issue(blocked=%v), dep=%+v; want unblocked snapshot and metadata B", issue.IsBlocked, dep)
	}
}

// TestEventsJournal_DerivedBlockedStateChanges proves that mutations affecting
// another bead's persisted readiness emit a post-recompute update for that
// bead. Without these rows, cursor consumers retain stale is_blocked values
// until a later full reconciliation.
//
// Each derived update carries the actor of the mutation that caused it — the
// value that mutation's own record carries — and names no one only when no
// request is behind it: storage.DeleteIssue's actorless surface and the full
// repair `bd recompute-blocked` runs.
func TestEventsJournal_DerivedBlockedStateChanges(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}
	mustCreate := func(tb testing.TB, ids ...string) {
		tb.Helper()
		for _, id := range ids {
			if err := store.CreateIssue(ctx, mk(id), "actor"); err != nil {
				tb.Fatalf("create %s: %v", id, err)
			}
		}
	}
	mustAdd := func(tb testing.TB, source, target string, kind types.DependencyType) {
		tb.Helper()
		if err := store.AddDependency(ctx, &types.Dependency{
			IssueID: source, DependsOnID: target, Type: kind,
		}, "actor"); err != nil {
			tb.Fatalf("add dependency %s -> %s (%s): %v", source, target, kind, err)
		}
	}
	assertBlocked := func(tb testing.TB, id string, want bool) {
		tb.Helper()
		var got int
		if err := store.db.QueryRowContext(ctx, "SELECT is_blocked FROM issues WHERE id = ?", id).Scan(&got); err != nil {
			tb.Fatalf("read is_blocked for %s: %v", id, err)
		}
		if (got != 0) != want {
			tb.Fatalf("%s is_blocked = %d, want %v", id, got, want)
		}
	}
	assertJournalUpdate := func(tb testing.TB, id string, wantBlocked bool, wantActor string) {
		tb.Helper()
		rows, err := store.db.QueryContext(ctx,
			`SELECT issue_json, actor FROM bd_events_journal WHERE op = 'update' AND issue_id = ? ORDER BY seq`, id)
		if err != nil {
			tb.Fatal(err)
		}
		defer rows.Close()
		var snapshots []types.Issue
		for rows.Next() {
			var raw []byte
			var actor string
			if err := rows.Scan(&raw, &actor); err != nil {
				tb.Fatal(err)
			}
			if actor != wantActor {
				tb.Errorf("derived update of %s names actor %q, want %q", id, actor, wantActor)
			}
			var issue types.Issue
			if err := json.Unmarshal(raw, &issue); err != nil {
				tb.Fatal(err)
			}
			snapshots = append(snapshots, issue)
		}
		if err := rows.Err(); err != nil {
			tb.Fatal(err)
		}
		if len(snapshots) != 1 || snapshots[0].IsBlocked != wantBlocked {
			tb.Fatalf("journal updates for %s = %+v, want one snapshot with is_blocked=%v", id, snapshots, wantBlocked)
		}
	}

	t.Run("closing blocker updates depender", func(t *testing.T) {
		mustCreate(t, "bd-derived-close-source", "bd-derived-close-target")
		mustAdd(t, "bd-derived-close-source", "bd-derived-close-target", types.DepBlocks)
		assertBlocked(t, "bd-derived-close-source", true)
		clearJournal(t, store)

		if err := store.CloseIssue(ctx, "bd-derived-close-target", "done", "actor", ""); err != nil {
			t.Fatal(err)
		}
		assertBlocked(t, "bd-derived-close-source", false)
		assertJournalUpdate(t, "bd-derived-close-source", false, "actor")
	})

	t.Run("deleting blocker updates depender", func(t *testing.T) {
		mustCreate(t, "bd-derived-delete-source", "bd-derived-delete-target")
		mustAdd(t, "bd-derived-delete-source", "bd-derived-delete-target", types.DepBlocks)
		assertBlocked(t, "bd-derived-delete-source", true)
		clearJournal(t, store)

		if err := store.DeleteIssue(ctx, "bd-derived-delete-target"); err != nil {
			t.Fatal(err)
		}
		assertBlocked(t, "bd-derived-delete-source", false)
		// storage.DeleteIssue is an actorless system surface: no request is
		// behind the delete, so its derived row names no one either.
		assertJournalUpdate(t, "bd-derived-delete-source", false, "")
	})

	t.Run("removing parent blocker updates descendant", func(t *testing.T) {
		mustCreate(t, "bd-derived-parent", "bd-derived-child", "bd-derived-parent-target")
		mustAdd(t, "bd-derived-child", "bd-derived-parent", types.DepParentChild)
		mustAdd(t, "bd-derived-parent", "bd-derived-parent-target", types.DepBlocks)
		assertBlocked(t, "bd-derived-parent", true)
		assertBlocked(t, "bd-derived-child", true)
		clearJournal(t, store)

		if err := store.RemoveDependency(ctx, "bd-derived-parent", "bd-derived-parent-target", "actor"); err != nil {
			t.Fatal(err)
		}
		assertBlocked(t, "bd-derived-parent", false)
		assertBlocked(t, "bd-derived-child", false)
		assertJournalUpdate(t, "bd-derived-child", false, "actor")
	})

	t.Run("full repair names no one", func(t *testing.T) {
		mustCreate(t, "bd-derived-repair-source", "bd-derived-repair-target")
		mustAdd(t, "bd-derived-repair-source", "bd-derived-repair-target", types.DepBlocks)
		assertBlocked(t, "bd-derived-repair-source", true)
		// A stale flag only a repair settles.
		if _, err := store.db.ExecContext(ctx, "UPDATE issues SET is_blocked = 0 WHERE id = ?", "bd-derived-repair-source"); err != nil {
			t.Fatal(err)
		}
		clearJournal(t, store)

		// The repair body, on the store's journal-scoped write transaction.
		if err := store.withRetryTx(ctx, func(tx *sql.Tx) error {
			_, err := issueops.RecomputeAllIsBlockedInTx(ctx, tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		assertBlocked(t, "bd-derived-repair-source", true)
		// `bd recompute-blocked` / `bd doctor --fix`: no request is behind the
		// repair, so it keeps the documented system behaviour.
		assertJournalUpdate(t, "bd-derived-repair-source", true, "")
	})
}

// TestEventsJournal_CommentPayloads pins the exact comment record returned by
// the structured, imported, and audit-comment write paths.
func TestEventsJournal_CommentPayloads(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)
	issue := &types.Issue{ID: "bd-jc", Title: "comments", IssueType: types.TypeTask, Status: types.StatusOpen}
	if err := store.CreateIssue(ctx, issue, "actor"); err != nil {
		t.Fatal(err)
	}
	clearJournal(t, store)

	first, err := store.AddIssueComment(ctx, issue.ID, "alice", "structured")
	if err != nil {
		t.Fatal(err)
	}
	importedAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	second, err := store.ImportIssueComment(ctx, issue.ID, "bob", "imported", importedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddComment(ctx, issue.ID, "carol", "audit"); err != nil {
		t.Fatal(err)
	}

	rows, err := store.db.QueryContext(ctx, `SELECT op, comment_json FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []issueops.EventComment
	for rows.Next() {
		var op string
		var raw []byte
		if err := rows.Scan(&op, &raw); err != nil {
			t.Fatal(err)
		}
		if op != string(issueops.EventCommentWrite) {
			t.Fatalf("op = %q, want comment", op)
		}
		var comment issueops.EventComment
		if err := json.Unmarshal(raw, &comment); err != nil {
			t.Fatal(err)
		}
		got = append(got, comment)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("comment rows = %+v, want three", got)
	}
	if got[0].ID != first.ID || got[0].Author != "alice" || got[0].Text != "structured" || got[0].Source != "structured" {
		t.Fatalf("structured comment = %+v", got[0])
	}
	if got[1].ID != second.ID || !got[1].CreatedAt.Equal(importedAt) || got[1].Source != "structured" {
		t.Fatalf("imported comment = %+v, want id %s timestamp %s", got[1], second.ID, importedAt)
	}
	if got[2].ID == "" || got[2].Author != "carol" || got[2].Text != "audit" || got[2].Source != "audit" || got[2].CreatedAt.IsZero() {
		t.Fatalf("audit comment = %+v", got[2])
	}
}

// TestEventsJournal_ActorAttribution pins WHO each journal row records: the
// same acting identity the audit-events table resolves for the mutation,
// threaded to the journal seam as an explicit parameter (bd-mbrxm). An LWW
// semantic-conflict detector reconciling replicas attributes each mutation
// from this column, so the update, close and system (defer-wake) cases are
// each pinned against the real store.
func TestEventsJournal_ActorAttribution(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	iss := &types.Issue{ID: "bd-actor-1", Title: "attributed", IssueType: types.TypeTask, Status: types.StatusOpen}
	if err := store.CreateIssue(ctx, iss, "creator-1"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "create", iss.ID); !ok || actor != "creator-1" {
		t.Errorf("create row actor = %q, %v; want %q", actor, ok, "creator-1")
	}

	if err := store.UpdateIssue(ctx, iss.ID, map[string]interface{}{"title": "attributed rename"}, "updater-1"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "update", iss.ID); !ok || actor != "updater-1" {
		t.Errorf("update row actor = %q, %v; want %q", actor, ok, "updater-1")
	}

	if err := store.CloseIssue(ctx, iss.ID, "done", "closer-1", ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "close", iss.ID); !ok || actor != "closer-1" {
		t.Errorf("close row actor = %q, %v; want %q", actor, ok, "closer-1")
	}

	// A structured comment journals under the comment's AUTHOR (caller-
	// asserted; structured comments emit no audit event) — the one seam where
	// the actor is derived rather than passed.
	if _, err := store.AddIssueComment(ctx, iss.ID, "commenter-1", "attributed comment"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "comment", iss.ID); !ok || actor != "commenter-1" {
		t.Errorf("comment row actor = %q, %v; want %q", actor, ok, "commenter-1")
	}

	// dep_add / dep_remove carry the dependency call's actor, same as their
	// audit events.
	target := &types.Issue{ID: "bd-actor-3", Title: "dep target", IssueType: types.TypeTask, Status: types.StatusOpen}
	if err := store.CreateIssue(ctx, target, "creator-1"); err != nil {
		t.Fatalf("create dep target: %v", err)
	}
	if err := store.AddDependency(ctx, &types.Dependency{IssueID: iss.ID, DependsOnID: target.ID, Type: types.DepBlocks}, "linker-1"); err != nil {
		t.Fatalf("add dep: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "dep_add", iss.ID); !ok || actor != "linker-1" {
		t.Errorf("dep_add row actor = %q, %v; want %q", actor, ok, "linker-1")
	}
	if err := store.RemoveDependency(ctx, iss.ID, target.ID, "unlinker-1"); err != nil {
		t.Fatalf("remove dep: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "dep_remove", iss.ID); !ok || actor != "unlinker-1" {
		t.Errorf("dep_remove row actor = %q, %v; want %q", actor, ok, "unlinker-1")
	}

	// A defer auto-wake is the system honoring the defer date, not something
	// the reader who happened to trigger the sweep did — it journals under
	// issueops.DeferWakeActor, exactly like its audit event.
	deferred := &types.Issue{ID: "bd-actor-2", Title: "deferred", IssueType: types.TypeTask, Status: types.StatusOpen}
	if err := store.CreateIssue(ctx, deferred, "creator-1"); err != nil {
		t.Fatalf("create deferred: %v", err)
	}
	if err := store.UpdateIssue(ctx, deferred.ID, map[string]interface{}{
		"status":      "deferred",
		"defer_until": time.Now().UTC().Add(-time.Hour),
	}, "updater-1"); err != nil {
		t.Fatalf("defer: %v", err)
	}
	clearJournal(t, store)
	if _, err := store.GetReadyWork(ctx, types.WorkFilter{}); err != nil {
		t.Fatalf("ready work (wake sweep): %v", err)
	}
	if actor, ok := journalActorFor(t, store, "update", deferred.ID); !ok || actor != issueops.DeferWakeActor {
		t.Errorf("defer auto-wake row actor = %q, %v; want %q", actor, ok, issueops.DeferWakeActor)
	}

	// storage.DeleteIssue is the ACTORLESS SYSTEM SURFACE — the interface gc
	// decay, molecule cleanup and `bd doctor --fix` reach for, which has no
	// request behind it and no actor to record. Its row is empty by contract,
	// not by omission: the role-path case below is what pins the attributed
	// half, and the two together are the whole of the 0066 promise.
	if err := store.DeleteIssue(ctx, iss.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if actor, ok := journalActorFor(t, store, "delete", iss.ID); !ok || actor != "" {
		t.Errorf("delete row actor = %q, %v; want empty (actorless system surface)", actor, ok)
	}
}

// TestEventsJournal_DeleteRoleAttributesTheRequester is the #5985 regression:
// `bd delete <id> --force --actor A` must land `actor = A` on the delete row AND
// on the cascade dep_remove rows the same request produces.
//
// It goes through the ROLE (store.Deleter()), which is what every user-initiated
// delete reaches — not storage.DeleteIssue, the actorless system surface the
// case above pins. That distinction is the whole bug: the actor was in hand at
// the role body, which already passed it to the reference rewrite, and was
// dropped one call below.
//
// The assertions read the DATABASE rather than a returned result, because the
// column is what an LWW consumer reconciling replicas actually attributes from.
func TestEventsJournal_DeleteRoleAttributesTheRequester(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	enableJournalForTest(t, store)

	target := &types.Issue{ID: "bd-delrole-target", Title: "doomed", IssueType: types.TypeTask, Status: types.StatusOpen}
	dependent := &types.Issue{ID: "bd-delrole-dependent", Title: "survivor", IssueType: types.TypeTask, Status: types.StatusOpen}
	for _, iss := range []*types.Issue{target, dependent} {
		if err := store.CreateIssue(ctx, iss, "creator-1"); err != nil {
			t.Fatalf("create %s: %v", iss.ID, err)
		}
	}
	// An INBOUND edge, so the delete has an edge to cascade off and needs Force
	// to orphan its dependent — the shape #5985 reported.
	if err := store.AddDependency(ctx, &types.Dependency{
		IssueID: dependent.ID, DependsOnID: target.ID, Type: types.DepBlocks,
	}, "linker-1"); err != nil {
		t.Fatalf("add dep: %v", err)
	}
	clearJournal(t, store)

	deleter, err := store.Deleter()
	if err != nil {
		t.Fatalf("Deleter(): %v", err)
	}
	if _, err := deleter.Delete(ctx, publicops.DeleteRequest{
		IDs: []string{target.ID}, Force: true, Actor: "deleter-1",
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if actor, ok := journalActorFor(t, store, "delete", target.ID); !ok || actor != "deleter-1" {
		t.Errorf("delete row actor = %q, %v; want %q", actor, ok, "deleter-1")
	}
	// The cascade edge removal is journaled under the edge's SOURCE — the
	// surviving dependent — and belongs to the identity whose delete removed it,
	// not to whoever created the edge.
	if actor, ok := journalActorFor(t, store, "dep_remove", dependent.ID); !ok || actor != "deleter-1" {
		t.Errorf("cascade dep_remove row actor = %q, %v; want %q", actor, ok, "deleter-1")
	}
}

// TestEventsJournal_MemoryPayloads pins the memory-plane records the store
// route writes (memoryops.RememberInTx / ForgetInTx through DoltStore.Memories):
// one memory_remember per remember, carrying the user key verbatim, the content
// after the write and — on a replace — the value before it; one memory_forget
// per forget that removed something, carrying the previous value and no
// content; nothing at all for a forget that found no row. issue_id is empty and
// issue_json NULL on every one of them, because a memory is not a bead, and
// the actor is whatever the request carried, "" included.
func TestEventsJournal_MemoryPayloads(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()
	enableJournalForTest(t, store)
	clearJournal(t, store)

	memories, err := store.Memories()
	if err != nil {
		t.Fatal(err)
	}
	// A key with a space: verbatim user text, which is exactly why it travels
	// in the payload and not in issue_id.
	key := "journal memory key"
	if _, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "one", Actor: "alice"}); err != nil {
		t.Fatal(err)
	}
	replaced, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "two", Actor: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if !replaced.Replaced {
		t.Fatalf("second remember reported Replaced=false; the probe the journal's previous comes from is wrong")
	}
	forgot, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key, Actor: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	if !forgot.Found || forgot.Value != "two" {
		t.Fatalf("forget = %+v, want found with value two", forgot)
	}
	// A forget of a key nothing holds mutates nothing and must journal nothing.
	if again, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key, Actor: "carol"}); err != nil || again.Found {
		t.Fatalf("second forget = %+v, %v; want not found, nil", again, err)
	}
	// No actor: the column stays "" and the record reads as system/unknown.
	if _, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "three"}); err != nil {
		t.Fatal(err)
	}

	rows, err := store.db.QueryContext(ctx,
		`SELECT op, issue_id, actor, issue_json, dep_json, comment_json, memory_json FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type memRow struct {
		op, issueID, actor string
		memory             issueops.EventMemory
	}
	var got []memRow
	for rows.Next() {
		var (
			r                                   memRow
			issueJS, depJS, commentJS, memoryJS sql.NullString
		)
		if err := rows.Scan(&r.op, &r.issueID, &r.actor, &issueJS, &depJS, &commentJS, &memoryJS); err != nil {
			t.Fatal(err)
		}
		if issueJS.Valid || depJS.Valid || commentJS.Valid {
			t.Fatalf("memory row %q carries a bead payload (issue %v dep %v comment %v); a memory record must carry only memory_json", r.op, issueJS.Valid, depJS.Valid, commentJS.Valid)
		}
		if !memoryJS.Valid {
			t.Fatalf("memory row %q has NULL memory_json", r.op)
		}
		if err := json.Unmarshal([]byte(memoryJS.String), &r.memory); err != nil {
			t.Fatalf("memory_json %q: %v", memoryJS.String, err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("journal rows = %+v, want four (remember, replace, forget, actorless remember)", got)
	}

	str := func(p *string) string {
		if p == nil {
			return "<absent>"
		}
		return *p
	}
	want := []struct {
		op, actor, content, previous string
	}{
		{string(issueops.EventMemoryRemember), "alice", "one", "<absent>"},
		{string(issueops.EventMemoryRemember), "bob", "two", "one"},
		{string(issueops.EventMemoryForget), "carol", "<absent>", "two"},
		{string(issueops.EventMemoryRemember), "", "three", "<absent>"},
	}
	for i, w := range want {
		g := got[i]
		if g.op != w.op || g.issueID != "" || g.actor != w.actor || g.memory.Key != key ||
			str(g.memory.Content) != w.content || str(g.memory.Previous) != w.previous {
			t.Errorf("row %d = op %s issue_id %q actor %q key %q content %s previous %s; want op %s issue_id \"\" actor %q key %q content %s previous %s",
				i, g.op, g.issueID, g.actor, g.memory.Key, str(g.memory.Content), str(g.memory.Previous),
				w.op, w.actor, key, w.content, w.previous)
		}
	}
}

// TestEventsJournal_MemoryEmptyPreviousIsPresent pins the reason
// issueops.EventMemory holds pointers: a memory stored as the empty string is
// a row, so a write over it has a previous value, and that value is "". A
// record that left the member out would tell a consumer the key was new.
//
// The role refuses empty content, so the empty row is seeded by the raw config
// write, which is how such a row comes to exist on a real workspace.
func TestEventsJournal_MemoryEmptyPreviousIsPresent(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()
	enableJournalForTest(t, store)
	clearJournal(t, store)

	memories, err := store.Memories()
	if err != nil {
		t.Fatal(err)
	}
	const key = "seeded empty"
	seedEmpty := func() {
		t.Helper()
		if err := store.SetConfig(ctx, "kv.memory."+key, ""); err != nil {
			t.Fatal(err)
		}
	}
	seedEmpty()
	if res, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "filled"}); err != nil || !res.Replaced {
		t.Fatalf("remember over an empty row = %+v, %v; want Replaced", res, err)
	}
	seedEmpty()
	if res, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key}); err != nil || !res.Found || res.Value != "" {
		t.Fatalf("forget of an empty row = %+v, %v; want found with an empty value", res, err)
	}

	rows, err := store.db.QueryContext(ctx, `SELECT op, memory_json FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ops []string
	for rows.Next() {
		var (
			op       string
			memoryJS sql.NullString
			memory   issueops.EventMemory
		)
		if err := rows.Scan(&op, &memoryJS); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(memoryJS.String), &memory); err != nil {
			t.Fatalf("%s memory_json %q: %v", op, memoryJS.String, err)
		}
		if memory.Previous == nil || *memory.Previous != "" {
			t.Errorf("%s over an empty row: memory_json %s has no empty previous member", op, memoryJS.String)
		}
		ops = append(ops, op)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// The two seeds are raw config writes and record nothing.
	if len(ops) != 2 || ops[0] != string(issueops.EventMemoryRemember) || ops[1] != string(issueops.EventMemoryForget) {
		t.Fatalf("journal ops = %v, want one memory_remember and one memory_forget", ops)
	}
}

// TestEventsJournal_ImportMemory pins the one thing an import's memory line
// does that a remember does not: a line whose value the row already holds
// writes nothing and records nothing. Everything else is a remember: the
// record carries the actor and the previous value, an empty string included,
// and a line `bd remember` would refuse is recorded like any other.
func TestEventsJournal_ImportMemory(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()
	enableJournalForTest(t, store)
	clearJournal(t, store)

	if err := store.SetConfig(ctx, "kv.memory.empty", ""); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct {
		key, value string
		written    bool
	}{
		{"line", "one", true},
		{"line", "one", false},
		{"line", "two", true},
		{"blank", "  ", true},
		{"blank", "  ", false},
		{"empty", "", false},
		{"empty", "filled", true},
	} {
		written, err := store.ImportMemory(ctx, step.key, step.value, "importer")
		if err != nil || written != step.written {
			t.Fatalf("step %d: ImportMemory(%q, %q) = %v, %v; want written %v", i, step.key, step.value, written, err, step.written)
		}
		if got, err := store.GetConfig(ctx, "kv.memory."+step.key); err != nil || got != step.value {
			t.Fatalf("step %d: stored %q, %v; want %q", i, got, err, step.value)
		}
	}

	rows, err := store.db.QueryContext(ctx, `SELECT op, actor, memory_json FROM bd_events_journal ORDER BY seq ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	str := func(p *string) string {
		if p == nil {
			return "<absent>"
		}
		return *p
	}
	type record struct{ op, actor, key, content, previous string }
	var got []record
	for rows.Next() {
		var (
			op, actor string
			memoryJS  sql.NullString
			memory    issueops.EventMemory
		)
		if err := rows.Scan(&op, &actor, &memoryJS); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(memoryJS.String), &memory); err != nil {
			t.Fatalf("%s memory_json %q: %v", op, memoryJS.String, err)
		}
		got = append(got, record{op, actor, memory.Key, str(memory.Content), str(memory.Previous)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	const remember = string(issueops.EventMemoryRemember)
	want := []record{
		{remember, "importer", "line", "one", "<absent>"},
		{remember, "importer", "line", "two", "one"},
		{remember, "importer", "blank", "  ", "<absent>"},
		{remember, "importer", "empty", "filled", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("journal = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("record %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
