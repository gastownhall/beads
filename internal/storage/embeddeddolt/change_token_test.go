//go:build cgo

package embeddeddolt_test

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// pastEngineIdle is well past the time an idle store keeps its engine open
// (defaultEngineIdle, 200 ms).
const pastEngineIdle = 600 * time.Millisecond

func TestChangeTokenStableAcrossReadsChangesOnWrites(t *testing.T) {
	env := newTestEnv(t, "ct")
	ctx := context.Background()
	store := env.store
	store.SetEventsJournalEnabled(true)

	read := func(what string) string {
		t.Helper()
		tok, err := store.ChangeToken(ctx)
		if err != nil {
			t.Fatalf("ChangeToken after %s: %v", what, err)
		}
		if tok == "" {
			t.Fatalf("ChangeToken after %s is empty, want a token from the embedded store", what)
		}
		return tok
	}
	// token is the token once the store has released its engine: a write may
	// show only then, and the release after a write moves the token by itself.
	// Taking the token opens no engine, so it is there when the token has
	// stood still past the idle time.
	token := func(what string) string {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for last := read(what); ; {
			time.Sleep(pastEngineIdle)
			tok := read(what)
			if tok == last {
				return tok
			}
			if time.Now().After(deadline) {
				t.Fatalf("ChangeToken after %s does not come to rest", what)
			}
			last = tok
		}
	}
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	mk := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: "t-" + id, IssueType: types.TypeTask, Status: types.StatusOpen}
	}

	must(store.CreateIssue(ctx, mk("ct-1"), "actor"), "seed create")
	before := token("seed")

	_, err := store.ReadEventsJournal(ctx, 0, 0)
	must(err, "journal read")
	_, err = store.GetIssue(ctx, "ct-1")
	must(err, "get issue")
	_, err = store.SearchIssues(ctx, "", types.IssueFilter{})
	must(err, "search")
	if got := token("reads"); got != before {
		t.Fatalf("token changed across reads: %q -> %q", before, got)
	}

	must(store.CreateIssue(ctx, mk("ct-2"), "actor"), "create")
	afterCreate := token("create")
	if afterCreate == before {
		t.Fatal("token unchanged across a create")
	}

	must(store.UpdateIssue(ctx, "ct-2", map[string]interface{}{"title": "renamed"}, "actor"), "update")
	afterUpdate := token("update")
	if afterUpdate == afterCreate {
		t.Fatal("token unchanged across an update")
	}

	rows, err := store.ReadEventsJournal(ctx, 0, 0)
	must(err, "journal read before prune")
	if len(rows) < 2 {
		t.Fatalf("journal has %d rows, want at least 2 to prune", len(rows))
	}
	n, err := store.PruneEventsJournal(ctx, rows[len(rows)-1].Seq, 0, 0)
	must(err, "prune")
	if n == 0 {
		t.Fatal("prune deleted nothing; the test needs a prune that writes")
	}
	if got := token("prune"); got == afterUpdate {
		t.Fatal("token unchanged across a prune")
	}
}

func TestChangeTokenThroughStoreChangeToken(t *testing.T) {
	env := newTestEnv(t, "cs")
	ctx := context.Background()
	direct, err := env.store.ChangeToken(ctx)
	if err != nil {
		t.Fatalf("ChangeToken: %v", err)
	}
	got, err := storage.StoreChangeToken(ctx, env.store)
	if err != nil {
		t.Fatalf("StoreChangeToken: %v", err)
	}
	if got == "" || got != direct {
		t.Fatalf("StoreChangeToken = %q, want the store's own token %q", got, direct)
	}
}
