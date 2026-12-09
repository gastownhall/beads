package uow

import (
	"context"
	"testing"
	"time"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// TestProvenanceThroughAUnitOfWork pins the proxied-server data path for
// `bd provenance` (GH#8694) on a real Dolt sql-server behind the bd proxy: the
// issueops provenance functions run on a unit of work's statement runner,
// through the notifying wrapper the CLI's provider carries, and record, read
// and refuse what the store backends do.
func TestProvenanceThroughAUnitOfWork(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "pv")
	kit := newUOWRoleFixtureKit(provider, "pv")
	subject := &types.Issue{ID: "pv-1", Title: "provenance subject", Status: types.StatusOpen,
		Priority: 2, IssueType: types.TypeTask}
	if err := kit.CreateIssue(ctx, subject, "test"); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	// The CLI's provider is the hook-notifying one (cmd/bd/storage_chain.go);
	// the statement runner must be reached through it.
	hooks := &notifyRunner{}
	notifying := NewNotifyingProvider(provider, Sinks{Hook: hooks})
	if _, ok := notifying.(*notifyingProvider); !ok {
		t.Fatalf("provider is %T, want the notifying wrapper", notifying)
	}

	record := func(ev types.ProvenanceEvent) (string, bool, error) {
		type out struct {
			id       string
			inserted bool
		}
		res, err := RunTxResult(ctx, notifying, func(ctx context.Context, uw UnitOfWork) (out, string, error) {
			id, inserted, err := RecordProvenanceEventInUOW(ctx, uw, ev)
			if err != nil || !inserted {
				return out{id: id}, "", err
			}
			return out{id: id, inserted: true}, "bd: provenance test", nil
		})
		return res.id, res.inserted, err
	}
	readLog := func(issueID, kind string) []types.ProvenanceEvent {
		t.Helper()
		events, err := RunTxRead(ctx, notifying, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
			return GetProvenanceEventsInUOW(ctx, uw, issueID, kind)
		})
		if err != nil {
			t.Fatalf("log %s (kind %q): %v", issueID, kind, err)
		}
		return events
	}

	sha := "0123456789abcdef0123456789abcdef01234567"
	gitSHA := "git-sha"
	commit := types.ProvenanceEvent{IssueID: "pv-1", Kind: types.ProvCommit, Source: "git-hook",
		Ref: &sha, RefKind: &gitSHA}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claim := types.ProvenanceEvent{IssueID: "pv-1", Kind: types.ProvClaim, Source: "test", OccurredAt: &at}

	commitID, inserted, err := record(commit)
	if err != nil || !inserted {
		t.Fatalf("first record of the commit event = (%q, %v, %v), want inserted", commitID, inserted, err)
	}
	if want := storageissueops.ProvenanceEventID(commit); commitID != want {
		t.Errorf("recorded id = %q, want the deterministic id %q", commitID, want)
	}
	againID, inserted, err := record(commit)
	if err != nil || inserted || againID != commitID {
		t.Errorf("second record of the same event = (%q, %v, %v), want (%q, false, nil)", againID, inserted, err, commitID)
	}
	if _, inserted, err := record(claim); err != nil || !inserted {
		t.Fatalf("record of the claim event = (%v, %v), want inserted", inserted, err)
	}

	all := readLog("pv-1", "")
	if len(all) != 2 {
		t.Fatalf("log = %d events, want 2: %+v", len(all), all)
	}
	// Store order: occurred_at ascending, events without one last.
	if all[0].Kind != types.ProvClaim || all[1].Kind != types.ProvCommit {
		t.Errorf("log order = [%s %s], want [claim commit]", all[0].Kind, all[1].Kind)
	}
	if all[1].ID != commitID || all[1].Ref == nil || *all[1].Ref != sha || all[1].RefKind == nil || *all[1].RefKind != gitSHA {
		t.Errorf("commit event read back as %+v", all[1])
	}
	if only := readLog("pv-1", string(types.ProvCommit)); len(only) != 1 || only[0].ID != commitID {
		t.Errorf("log --kind commit = %+v, want only %s", only, commitID)
	}
	if none := readLog("pv-1", string(types.ProvLand)); len(none) != 0 {
		t.Errorf("log --kind land = %+v, want none", none)
	}

	byRef, err := RunTxRead(ctx, notifying, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
		return GetProvenanceByRefInUOW(ctx, uw, sha)
	})
	if err != nil || len(byRef) != 1 || byRef[0].ID != commitID || byRef[0].IssueID != "pv-1" {
		t.Errorf("by-ref %s = (%+v, %v), want the commit event on pv-1", sha, byRef, err)
	}

	// The store's validation refuses an unknown kind.
	if _, _, err := record(types.ProvenanceEvent{IssueID: "pv-1", Kind: "bogus", Source: "test", OccurredAt: &at}); err == nil {
		t.Error("an unknown kind was recorded")
	}
	// An event on a missing issue writes nothing. The shared SQL is INSERT
	// IGNORE, so the foreign key skips the row without an error on every route;
	// the CLI refuses such an id earlier, when it resolves it.
	if _, inserted, err := record(types.ProvenanceEvent{IssueID: "pv-missing", Kind: types.ProvClaim, Source: "test", OccurredAt: &at}); err != nil || inserted {
		t.Errorf("record on a missing issue = (inserted %v, %v), want (false, nil)", inserted, err)
	}
	if got := readLog("pv-missing", ""); len(got) != 0 {
		t.Errorf("a missing issue holds events %+v", got)
	}
	if got := readLog("pv-1", ""); len(got) != 2 {
		t.Errorf("after the refusals the log holds %d events, want 2", len(got))
	}
	// Parity with the store backends, whose RecordProvenanceEvent fires no hook.
	if len(hooks.fired) != 0 {
		t.Errorf("provenance writes fired hooks %+v, want none", hooks.fired)
	}
}
