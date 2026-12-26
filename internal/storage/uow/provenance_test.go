package uow

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/hooks"
	"github.com/steveyegge/beads/internal/storage/domain"
	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// TestProvenanceThroughAUnitOfWork pins the proxied-server data path for
// `bd provenance` (GH#8694) on a real Dolt sql-server behind the bd proxy: the
// issueops provenance functions run through the unit of work's own
// ProvenanceUseCase, through the notifying wrapper the CLI's provider carries,
// and record and read what the store backends do. An inserted event commits
// exactly the provenance table under the shared message — never
// DOLT_COMMIT('-Am'), so another writer's uncommitted change to another table
// stays in the working set.
//
// The data-path shape is from PR #8712 (kyoto-bonsai), adapted to the use
// case.
func TestProvenanceThroughAUnitOfWork(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "pv")
	kit := newUOWRoleFixtureKit(provider, "pv")
	for _, issue := range []*types.Issue{
		{ID: "pv-1", Title: "provenance subject", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
		{ID: "pv-bystander", Title: "seed pv-bystander", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
	} {
		if err := kit.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatalf("seed %s: %v", issue.ID, err)
		}
	}

	// The CLI's provider is the hook-notifying one (main.go wires
	// wireProxiedUOWProvider); the use case must be reached through it.
	sink := &notifyRunner{}
	notifying := NewNotifyingProvider(provider, Sinks{Hook: sink})
	if _, ok := notifying.(*notifyingProvider); !ok {
		t.Fatalf("provider is %T, want the notifying wrapper", notifying)
	}

	// An uncommitted working-set change to another table, made before the
	// record: the record's scoped commit must leave it where it was. A
	// DOLT_COMMIT('-Am') would sweep it into the provenance commit instead.
	const retitled = "retitled before the record, still uncommitted after it"
	if _, err := RunTxEphemeral(ctx, notifying, func(ctx context.Context, uw UnitOfWork) (struct{}, error) {
		_, err := uw.RawSQLUseCase().Exec(ctx, "UPDATE issues SET title = ? WHERE id = ?", retitled, "pv-bystander")
		return struct{}{}, err
	}); err != nil {
		t.Fatalf("seed the bystander's working-set change: %v", err)
	}

	sha := "0123456789abcdef0123456789abcdef01234567"
	gitSHA := "git-sha"
	commit := types.ProvenanceEvent{IssueID: "pv-1", Kind: types.ProvCommit, Source: "git-hook",
		Ref: &sha, RefKind: &gitSHA}

	commitID, inserted, err := RecordProvenanceEvent(ctx, notifying, commit)
	if err != nil || !inserted {
		t.Fatalf("first record of the commit event = (%q, %v, %v), want inserted", commitID, inserted, err)
	}
	if want := storageissueops.ProvenanceEventID(commit); commitID != want {
		t.Errorf("recorded id = %q, want the deterministic id %q", commitID, want)
	}

	// Exactly one Dolt commit, under the shared message, changing exactly the
	// provenance table (plus the versioned-history tables a mint could have
	// required, when that is enabled).
	msg := storageissueops.ProvenanceCommitMessage(commit)
	var commits int
	if err := kit.QueryScalar(ctx, "SELECT COUNT(*) FROM dolt_log WHERE message = ?", []any{msg}, &commits); err != nil {
		t.Fatalf("count %q commits: %v", msg, err)
	}
	if commits != 1 {
		t.Errorf("dolt_log holds %d %q commits, want exactly 1", commits, msg)
	}
	changed := changedTables(t, ctx, notifying, "HEAD~1", "HEAD")
	allowed := append([]string{storageissueops.ProvenanceTable}, storageissueops.VersionedHistoryStagedTables()...)
	for _, table := range changed {
		if !slices.Contains(allowed, table) {
			t.Errorf("the provenance commit also changed %q: %v", table, changed)
		}
	}
	if !slices.Contains(changed, storageissueops.ProvenanceTable) {
		t.Errorf("the provenance commit changed %v, want provenance_events among them", changed)
	}

	// The bystander's change is still only in the working set, and the
	// provenance table has nothing pending: the commit staged exactly what it
	// named.
	var headTitle, workingTitle string
	if err := kit.QueryScalar(ctx, "SELECT title FROM issues AS OF 'HEAD' WHERE id = ?", []any{"pv-bystander"}, &headTitle); err != nil {
		t.Fatalf("read the bystander at HEAD: %v", err)
	}
	if err := kit.QueryScalar(ctx, "SELECT title FROM issues WHERE id = ?", []any{"pv-bystander"}, &workingTitle); err != nil {
		t.Fatalf("read the bystander in the working set: %v", err)
	}
	if headTitle != "seed pv-bystander" || workingTitle != retitled {
		t.Errorf("bystander title at HEAD = %q, working set = %q; want %q uncommitted at HEAD and %q in the working set",
			headTitle, workingTitle, "seed pv-bystander", retitled)
	}
	var pending int
	if err := kit.QueryScalar(ctx, "SELECT COUNT(*) FROM dolt_status WHERE table_name = ?", []any{storageissueops.ProvenanceTable}, &pending); err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	if pending != 0 {
		t.Errorf("provenance_events has %d pending dolt_status rows after its commit, want 0", pending)
	}

	// The identical record is a no-op: the same id, inserted=false, and
	// neither the table nor the Dolt log changes.
	againID, inserted, err := RecordProvenanceEvent(ctx, notifying, commit)
	if err != nil {
		t.Fatalf("re-record: %v", err)
	}
	if inserted || againID != commitID {
		t.Errorf("second record of the same event = (%q, %v, nil), want (%q, false, nil)", againID, inserted, commitID)
	}
	var rows, logAgain int
	if err := kit.QueryScalar(ctx, "SELECT COUNT(*) FROM provenance_events WHERE issue_id = ?", []any{"pv-1"}, &rows); err != nil {
		t.Fatalf("count provenance rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("pv-1 holds %d provenance rows after the re-record, want 1", rows)
	}
	if err := kit.QueryScalar(ctx, "SELECT COUNT(*) FROM dolt_log WHERE message = ?", []any{msg}, &logAgain); err != nil {
		t.Fatalf("count %q commits after the re-record: %v", msg, err)
	}
	if logAgain != 1 {
		t.Errorf("dolt_log holds %d %q commits after the re-record, want still exactly 1", logAgain, msg)
	}

	// A second event of another kind, keyed by --at (ref-less), then the log:
	// the same rows, order and kind filter the direct route's GetProvenanceEvents
	// returns — occurred_at ascending, events without one last.
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claim := types.ProvenanceEvent{IssueID: "pv-1", Kind: types.ProvClaim, Source: "test", OccurredAt: &at}
	claimID, inserted, err := RecordProvenanceEvent(ctx, notifying, claim)
	if err != nil || !inserted {
		t.Fatalf("record of the claim event = (%v, %v), want inserted", inserted, err)
	}

	readLog := func(kindFilter string) []types.ProvenanceEvent {
		t.Helper()
		events, err := GetProvenanceEvents(ctx, notifying, "pv-1", kindFilter)
		if err != nil {
			t.Fatalf("log (kind %q): %v", kindFilter, err)
		}
		return events
	}
	all := readLog("")
	if len(all) != 2 {
		t.Fatalf("log = %d events, want 2: %+v", len(all), all)
	}
	if all[0].Kind != types.ProvClaim || all[0].ID != claimID || all[0].OccurredAt == nil || !all[0].OccurredAt.Equal(at) {
		t.Errorf("log[0] = %+v, want the claim event at its --at", all[0])
	}
	if all[1].Kind != types.ProvCommit || all[1].ID != commitID || all[1].Ref == nil || *all[1].Ref != sha || all[1].RefKind == nil || *all[1].RefKind != gitSHA || all[1].OccurredAt != nil {
		t.Errorf("log[1] = %+v, want the ref-bound commit event, occurred_at-less, last", all[1])
	}
	if only := readLog(string(types.ProvCommit)); len(only) != 1 || only[0].ID != commitID {
		t.Errorf("log --kind commit = %+v, want only %s", only, commitID)
	}
	if none := readLog(string(types.ProvLand)); len(none) != 0 {
		t.Errorf("log --kind land = %+v, want none", none)
	}

	// By-ref: the sha's own view — exactly the events bound to it, and an
	// unknown ref is an empty list, never an error and never a panic (the
	// proxied-route defect called the method on the nil store and panicked).
	byRef := func(ref string) []types.ProvenanceEvent {
		t.Helper()
		events, err := GetProvenanceByRef(ctx, notifying, ref)
		if err != nil {
			t.Fatalf("by-ref %q: %v", ref, err)
		}
		return events
	}
	if bound := byRef(sha); len(bound) != 1 || bound[0].ID != commitID || bound[0].Kind != types.ProvCommit {
		t.Errorf("by-ref %q = %+v, want only the commit event %s", sha, bound, commitID)
	}
	if unknown := byRef("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"); len(unknown) != 0 {
		t.Errorf("by-ref of an unknown ref = %+v, want none", unknown)
	}

	// No hook fired for any provenance operation above: a provenance append
	// changes no bead, and the notifying wrapper the CLI's provider carries
	// must stay silent for it, exactly as the store plumbing is. The control
	// below proves the sink wiring itself is live: a real mutation through
	// the same provider does fire.
	if fired := sink.events(); len(fired) != 0 {
		t.Errorf("provenance operations fired %d hooks (%v), want none", len(fired), fired)
	}
	if _, err := RunTxScoped(ctx, notifying, func(ctx context.Context, uw UnitOfWork) (string, []string, string, error) {
		if err := uw.IssueUseCase().UpdateIssue(ctx, "pv-1", map[string]any{"title": "hook control retitle"}, "tester"); err != nil {
			return "", nil, "", err
		}
		return "", []string{"issues"}, "bd: provenance test hook control", nil
	}); err != nil {
		t.Fatalf("hook control mutation: %v", err)
	}
	if fired := sink.events(); len(fired) != 1 || fired[0].event != hooks.EventUpdate || fired[0].id != "pv-1" {
		t.Errorf("hook control fired %v, want exactly one update hook for pv-1", fired)
	}
}

// changedTables names the tables the Dolt commit between two refs changed.
func changedTables(t *testing.T, ctx context.Context, provider UnitOfWorkProvider, fromRef, toRef string) []string {
	t.Helper()
	result, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (*domain.RawSQLResult, error) {
		return uw.RawSQLUseCase().Query(ctx,
			"SELECT from_table_name, to_table_name FROM dolt_diff_summary(?, ?)", fromRef, toRef)
	})
	if err != nil {
		t.Fatalf("dolt_diff_summary(%s, %s): %v", fromRef, toRef, err)
	}
	var tables []string
	for _, row := range result.Rows {
		for _, col := range row {
			if s, ok := col.(string); ok && s != "" {
				tables = append(tables, s)
			}
		}
	}
	return tables
}
