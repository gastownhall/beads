package dolt

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// failOnSecondEventInsertTx wraps a real *sql.Tx and fails the second
// "INSERT INTO events" statement with context.Canceled. In CreateIssueInTx's
// statement order the first such insert is always the issue-created event and
// the second is the first label's "Added label" event — so this deterministically
// reproduces a label-event write failing mid-transaction (ga-xcq1ph) without
// racing a wall-clock timeout against a real Dolt contention window.
type failOnSecondEventInsertTx struct {
	*sql.Tx
	eventInsertCount int
	injected         bool
}

func (f *failOnSecondEventInsertTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if strings.Contains(query, "INSERT INTO events") {
		f.eventInsertCount++
		if f.eventInsertCount == 2 {
			f.injected = true
			return nil, context.Canceled
		}
	}
	return f.Tx.ExecContext(ctx, query, args...)
}

// TestCreateIssueRollsBackFullyOnLabelEventFailure is a regression test for
// ga-xcq1ph: a `bd create` with multiple labels, observed under real Dolt
// write contention, printed an error naming a generated issue ID ("failed to
// record label event ... context canceled / transaction has already been
// committed or rolled back") and that ID never persisted (confirmed by a
// later `bd show`). The open question was whether that is silent partial
// persistence (a real bug) or a fully-rolled-back transaction whose error
// text merely mentions the doomed ID (confusing, but safe).
//
// This test injects the exact failure shape at the exact point PersistLabels
// hits it (a label's "Added label" event insert returning context.Canceled)
// against a real Dolt transaction, then rolls back by hand the way
// DoltStore.commitWriteTx does on any callback error
// (errors.Join(err, tx.Rollback()), reached via withWriteTx). That mirrors
// the rollback half only; it does not exercise the wrapper itself — the
// wrapper the production `bd create` path (cmd/bd/create.go -> writeOps ->
// ops.Create -> issueOperations.Create -> runIssueOperationTx -> withRetryTx
// -> withWriteTx) actually runs
// CreateIssuesInTxWithResult/CreateIssueInTxWithResult under — and checks
// whether the issue or its first label leaked through anyway.
// withRetryTx never retries this failure: context.Canceled matches none of
// isDoltAutocommitRollbackError/isSerializationError/isRetryableError, so it
// falls to backoff.Permanent and surfaces to the CLI as a single failed
// attempt, exactly as reported.
//
// Exactly what is and is not mirrored: before calling its callback,
// commitWriteTx installs three transaction-scoped activations —
// scopeEventsJournalTransaction, scopeVersionedHistoryTransaction and
// issueops.ScopeBlockedRecheckTransaction — and on the success path runs a
// post-commit blocked recheck. The bare BeginTx below registers none of them,
// so this transaction cannot emit a bd_events_journal or issue_versions row
// at all (journalEnabled falls back to the unregistered-tx default, false).
// The three counts asserted below — issues, labels, events — are therefore
// the only ones this shape can meaningfully test: adding a journal or
// issue_versions cleanliness assertion here, or moving the injection point
// downstream of those seams, would pass vacuously.
//
// What this test does NOT cover: the injected context.Canceled never
// reaches the server, so the real transaction stays alive throughout and is
// rolled back manually above, once, by this test's own tx.Rollback() call.
// The original production report's error text named a second condition —
// "transaction has already been committed or rolled back" (sql.ErrTxDone) —
// which only occurs when database/sql's own background machinery has
// already torn the transaction down out from under the caller. See
// TestCreateIssueRollsBackFullyOnContextCancelMidTransaction below for that
// case.
func TestCreateIssueRollsBackFullyOnLabelEventFailure(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	ctx, cancel := testContext(t)
	defer cancel()

	const issueID = "create-rollback-label-event"
	issue := &types.Issue{
		ID:        issueID,
		Title:     "phantom create under label-event failure",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{"label-one", "label-two"},
	}

	realTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = realTx.Rollback() }() // no-op if already rolled back below

	faultyTx := &failOnSecondEventInsertTx{Tx: realTx}

	// CreateOnly matches issueops.ExecuteCreate's own BatchCreateOptions —
	// the facade cmd/bd/create.go actually calls (via writeOps/ops.Create) on
	// the production `bd create` path — so this test exercises the same
	// insert-vs-upsert branch in InsertIssueIfNew that production hits.
	bc, err := issueops.NewBatchContext(ctx, faultyTx, storage.BatchCreateOptions{CreateOnly: true, SkipPrefixValidation: true})
	if err != nil {
		t.Fatalf("new batch context: %v", err)
	}

	_, createErr := issueops.CreateIssueInTxWithResult(ctx, faultyTx, bc, issue, "tester")
	if createErr == nil {
		t.Fatal("expected CreateIssueInTxWithResult to fail when a label event insert is canceled, got nil error")
	}
	if !strings.Contains(createErr.Error(), "failed to record label event") {
		t.Fatalf("error = %v, want it to mention the failed label event (matches the production error text in issueops/create.go)", createErr)
	}
	if !errors.Is(createErr, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", createErr)
	}
	if !faultyTx.injected {
		t.Fatal("fault injector never fired (eventInsertCount never reached 2) — test setup is broken and proves nothing")
	}

	// The rollback half of what DoltStore.commitWriteTx does on any callback
	// error: unconditionally roll back (errors.Join(err, tx.Rollback()),
	// reached via withWriteTx). The transaction scopes this hand-rolled tx
	// does not install are named in the doc comment above.
	if err := realTx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	// The claim under test: does the issue, or its first label (inserted
	// successfully before the second event insert failed), leak through
	// despite the rollback?
	var issueCount int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issues WHERE id = ?", issueID).Scan(&issueCount); err != nil {
		t.Fatalf("post-rollback issue count: %v", err)
	}
	if issueCount != 0 {
		t.Fatalf("issue %s persisted despite mid-transaction label-event failure and rollback: found %d rows (this would confirm ga-xcq1ph as a real data-loss bug)", issueID, issueCount)
	}
	var labelCount int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM labels WHERE issue_id = ?", issueID).Scan(&labelCount); err != nil {
		t.Fatalf("post-rollback label count: %v", err)
	}
	if labelCount != 0 {
		t.Fatalf("label rows for %s persisted despite rollback: found %d rows", issueID, labelCount)
	}
	var eventCount int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events WHERE issue_id = ?", issueID).Scan(&eventCount); err != nil {
		t.Fatalf("post-rollback event count: %v", err)
	}
	if eventCount != 0 {
		t.Fatalf("event rows for %s persisted despite rollback: found %d rows", issueID, eventCount)
	}
}

// cancelOnSecondEventInsertTx wraps a real *sql.Tx and, right as the second
// "INSERT INTO events" statement is about to run (the first label's "Added
// label" event — see the statement-ordering note on failOnSecondEventInsertTx
// above), cancels the transaction's OWN context instead of faking an error.
// The call is then let through with that now-canceled context, so it fails
// the same way a real canceled request would.
type cancelOnSecondEventInsertTx struct {
	*sql.Tx
	cancel           context.CancelFunc
	eventInsertCount int
}

func (c *cancelOnSecondEventInsertTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if strings.Contains(query, "INSERT INTO events") {
		c.eventInsertCount++
		if c.eventInsertCount == 2 {
			c.cancel()
		}
	}
	return c.Tx.ExecContext(ctx, query, args...)
}

// TestCreateIssueRollsBackFullyOnContextCancelMidTransaction closes the gap
// the PR #5989 review (bee-ghosttrack, 2026-09-03) identified in
// TestCreateIssueRollsBackFullyOnLabelEventFailure above: that test's
// injected context.Canceled never reaches the real transaction, so the
// transaction stays alive throughout and is rolled back manually, once, by
// the test itself — it can't reach the state where partial persistence
// would actually be conceivable.
//
// That state is: database/sql's own background awaitDone goroutine (spawned
// by BeginTx whenever it's given a cancelable context) notices the context
// is done and tears the transaction down on its own, racing ahead of
// anything the caller does next. The original production report's error
// text — "...context canceled / transaction has already been committed or
// rolled back" — is two different errors from two different sources: the
// failing ExecContext call (context.Canceled), and a *later* tx.Rollback()
// call — the errors.Join(err, tx.Rollback()) cleanup in commitWriteTx,
// reached via withWriteTx — returning sql.ErrTxDone because the background
// goroutine had, by then, already won the race and rolled back for real.
//
// This test reproduces that: it cancels a real, BeginTx-scoped context
// mid-transaction (not a fabricated per-call error), confirms sql.ErrTxDone
// on the follow-up Rollback() exactly as reported, and then re-queries on
// store.db — a fresh connection from the pool, never the now-dead tx — to
// prove this state, too, still rolls back cleanly with no partial
// persistence.
func TestCreateIssueRollsBackFullyOnContextCancelMidTransaction(t *testing.T) {
	store, cleanup := setupConcurrentTestStore(t)
	defer cleanup()

	parent, parentCancel := testContext(t)
	defer parentCancel()
	ctx, cancel := context.WithCancel(parent)
	defer cancel() // no-op if already canceled below

	const issueID = "create-rollback-ctx-cancel"
	issue := &types.Issue{
		ID:        issueID,
		Title:     "phantom create under real mid-transaction context cancel",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{"label-one", "label-two"},
	}

	realTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	// Safety net for any early t.Fatal below (e.g. a future change to this
	// test, or an environment where the injector never fires): without this,
	// an unreached tx sits open against the shared test DB until this
	// process exits, which can stall store.Close() during cleanup. A
	// same-goroutine Rollback() after the transaction is already done (the
	// success path below calls it explicitly) is a harmless no-op returning
	// sql.ErrTxDone.
	defer func() { _ = realTx.Rollback() }()

	cancelingTx := &cancelOnSecondEventInsertTx{Tx: realTx, cancel: cancel}

	bc, err := issueops.NewBatchContext(ctx, cancelingTx, storage.BatchCreateOptions{CreateOnly: true, SkipPrefixValidation: true})
	if err != nil {
		t.Fatalf("new batch context: %v", err)
	}

	_, createErr := issueops.CreateIssueInTxWithResult(ctx, cancelingTx, bc, issue, "tester")
	if createErr == nil {
		t.Fatal("expected CreateIssueInTxWithResult to fail when its context is canceled mid-transaction, got nil error")
	}
	if !errors.Is(createErr, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", createErr)
	}
	if cancelingTx.eventInsertCount < 2 {
		t.Fatalf("cancel trigger never fired (eventInsertCount = %d) — test setup is broken and proves nothing", cancelingTx.eventInsertCount)
	}

	// Wait for database/sql's background awaitDone goroutine to actually
	// finish tearing the transaction down. It races cancel() above against
	// this goroutine, so there is no synchronous signal for "done" — poll a
	// read-only statement on the SAME tx, with a context that is NOT
	// canceled (so this specifically probes the tx's own done flag, not the
	// argument-context check), until it reports sql.ErrTxDone.
	deadline := time.Now().Add(3 * time.Second)
	var probeErr error
	for time.Now().Before(deadline) {
		var discard int
		probeErr = realTx.QueryRowContext(context.Background(), "SELECT 1").Scan(&discard)
		if errors.Is(probeErr, sql.ErrTxDone) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !errors.Is(probeErr, sql.ErrTxDone) {
		t.Fatalf("timed out waiting for database/sql to tear down the tx after context cancel; last probe error: %v", probeErr)
	}

	// The same rollback half commitWriteTx's errors.Join(err, tx.Rollback())
	// performs on a callback error, reached via withWriteTx — and, matching
	// the original production report verbatim, it returns sql.ErrTxDone here
	// because the background rollback just confirmed above already beat it to
	// the punch. As in test 1 this hand-rolled tx installs none of
	// commitWriteTx's three transaction scopes; driving the real wrapper is
	// deliberately out of scope here, because the behavior under test is
	// database/sql tearing the transaction down independently of any wrapper.
	rollbackErr := realTx.Rollback()
	if !errors.Is(rollbackErr, sql.ErrTxDone) {
		t.Fatalf("rollback error = %v, want sql.ErrTxDone (database/sql had already rolled back on its own after the context was canceled)", rollbackErr)
	}
	joined := errors.Join(createErr, rollbackErr)
	if !strings.Contains(joined.Error(), "transaction has already been committed or rolled back") {
		t.Fatalf("joined error = %q, want it to reproduce the original report's exact second half", joined.Error())
	}

	// The claim under test: does the issue, or its first label (inserted
	// successfully before the second event insert triggered the cancel),
	// leak through despite database/sql's own rollback? Query on store.db —
	// a fresh connection from the pool, never the now-dead realTx — so this
	// can't accidentally pass by reading stale state off a broken tx.
	verifyCtx := context.Background()
	var issueCount int
	if err := store.db.QueryRowContext(verifyCtx, "SELECT COUNT(*) FROM issues WHERE id = ?", issueID).Scan(&issueCount); err != nil {
		t.Fatalf("post-rollback issue count: %v", err)
	}
	if issueCount != 0 {
		t.Fatalf("issue %s persisted despite mid-transaction context cancel: found %d rows (this would confirm ga-xcq1ph as a real data-loss bug)", issueID, issueCount)
	}
	var labelCount int
	if err := store.db.QueryRowContext(verifyCtx, "SELECT COUNT(*) FROM labels WHERE issue_id = ?", issueID).Scan(&labelCount); err != nil {
		t.Fatalf("post-rollback label count: %v", err)
	}
	if labelCount != 0 {
		t.Fatalf("label rows for %s persisted despite context-cancel rollback: found %d rows", issueID, labelCount)
	}
	var eventCount int
	if err := store.db.QueryRowContext(verifyCtx, "SELECT COUNT(*) FROM events WHERE issue_id = ?", issueID).Scan(&eventCount); err != nil {
		t.Fatalf("post-rollback event count: %v", err)
	}
	if eventCount != 0 {
		t.Fatalf("event rows for %s persisted despite context-cancel rollback: found %d rows", issueID, eventCount)
	}
}

// overLengthLabel is one rune past types.MaxFieldLen, so the label persist
// step rejects it with types.ErrFieldTooLong after the create minted its ID.
var overLengthLabel = strings.Repeat("x", types.MaxFieldLen+1)

func countIssueRows(t *testing.T, ctx context.Context, store *DoltStore, table string) int {
	t.Helper()
	var n int
	//nolint:gosec // G201: table is a test-chosen constant
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s rows: %v", table, err)
	}
	return n
}

// TestCreateIssueFailureRestoresAutoMintedID reproduces bd-wm5ahf (GH#8457):
// a singular CreateIssue with an empty ID that fails permanently after the ID
// was minted (ErrFieldTooLong on an over-length label) must hand the caller's
// struct back with the empty ID it passed in, while an explicit ID survives
// the same failure, and no row is written.
func TestCreateIssueFailureRestoresAutoMintedID(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx, cancel := testContext(t)
	defer cancel()

	before := countIssueRows(t, ctx, store, "issues")

	auto := &types.Issue{
		Title:     "auto-minted create that fails permanently",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{overLengthLabel},
	}
	err := store.CreateIssue(ctx, auto, "tester")
	if !errors.Is(err, types.ErrFieldTooLong) {
		t.Fatalf("auto-minted CreateIssue error = %v, want types.ErrFieldTooLong", err)
	}
	if auto.ID != "" {
		t.Fatalf("auto.ID = %q after a failed auto-minted create, want \"\" (minted ID leaked onto the caller's struct)", auto.ID)
	}

	explicit := &types.Issue{
		ID:        "test-explicit",
		Title:     "explicit-ID create that fails permanently",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{overLengthLabel},
	}
	err = store.CreateIssue(ctx, explicit, "tester")
	if !errors.Is(err, types.ErrFieldTooLong) {
		t.Fatalf("explicit-ID CreateIssue error = %v, want types.ErrFieldTooLong", err)
	}
	if explicit.ID != "test-explicit" {
		t.Fatalf("explicit.ID = %q after a failed create, want the caller-supplied %q", explicit.ID, "test-explicit")
	}

	if after := countIssueRows(t, ctx, store, "issues"); after != before {
		t.Fatalf("issues rows = %d after two failed creates, want %d (unchanged)", after, before)
	}
}

// TestCreateIssueRetryAfterFailedAutoMintKeepsPeerRow pins the consequence of
// GH#8457 in counter mode: the failed create's counter increment rolls back,
// so a peer's next create receives the same ID. A caller that then retries
// its own struct must mint a new ID rather than upsert over the peer's row.
func TestCreateIssueRetryAfterFailedAutoMintKeepsPeerRow(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx, cancel := testContext(t)
	defer cancel()

	if err := store.SetConfig(ctx, "issue_id_mode", "counter"); err != nil {
		t.Fatalf("set issue_id_mode: %v", err)
	}
	seed := &types.Issue{Title: "seed", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	if err := store.CreateIssue(ctx, seed, "tester"); err != nil {
		t.Fatalf("seed create: %v", err)
	}

	issue := &types.Issue{
		Title:     "caller",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{overLengthLabel},
	}
	if err := store.CreateIssue(ctx, issue, "tester"); !errors.Is(err, types.ErrFieldTooLong) {
		t.Fatalf("failing create error = %v, want types.ErrFieldTooLong", err)
	}

	peer := &types.Issue{Title: "peer", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	if err := store.CreateIssue(ctx, peer, "peer"); err != nil {
		t.Fatalf("peer create: %v", err)
	}

	issue.Labels = []string{"ok"}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("retry create: %v", err)
	}
	if issue.ID == peer.ID {
		t.Fatalf("retry reused the peer's ID %q: the rolled-back minted ID stayed on the caller's struct and the retry upserted over the peer's row", issue.ID)
	}

	got, err := store.GetIssue(ctx, peer.ID)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", peer.ID, err)
	}
	if got.Title != "peer" {
		t.Fatalf("peer issue %s title = %q after the caller's retry, want %q", peer.ID, got.Title, "peer")
	}
}

// TestCreateIssuesFailureRestoresFilledIDs pins GH#8457 for the batch arms of
// DoltStore.CreateIssues: when the batch transaction rolls back after the
// create filled caller-left-empty ID fields (a minted issue ID, a fresh
// comment's ID, a dependency's source IssueID), every one of them is empty
// again and every caller-supplied ID is unchanged.
func TestCreateIssuesFailureRestoresFilledIDs(t *testing.T) {
	newTask := func(title string) *types.Issue {
		return &types.Issue{Title: title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	}

	t.Run("durable/label", func(t *testing.T) {
		store, cleanup := setupTestStore(t)
		defer cleanup()
		ctx, cancel := testContext(t)
		defer cancel()

		explicit := newTask("explicit")
		explicit.ID = "test-explicit-e"
		// An auto-minted issue is never deferred, so A, comment included, is
		// fully written before B's over-length label fails the batch.
		a := newTask("auto A")
		a.Comments = []*types.Comment{{Author: "tester", Text: "fresh comment"}}
		b := newTask("auto B")
		b.Labels = []string{overLengthLabel}

		before := countIssueRows(t, ctx, store, "issues")
		err := store.CreateIssues(ctx, []*types.Issue{explicit, a, b}, "tester")
		if !errors.Is(err, types.ErrFieldTooLong) {
			t.Fatalf("CreateIssues error = %v, want types.ErrFieldTooLong", err)
		}
		if a.ID != "" || b.ID != "" {
			t.Errorf("auto IDs = %q, %q after a rolled-back batch, want both empty", a.ID, b.ID)
		}
		if got := a.Comments[0].ID; got != "" {
			t.Errorf("fresh comment ID = %q after a rolled-back batch, want empty", got)
		}
		if explicit.ID != "test-explicit-e" {
			t.Errorf("explicit ID = %q, want the caller-supplied %q", explicit.ID, "test-explicit-e")
		}
		if after := countIssueRows(t, ctx, store, "issues"); after != before {
			t.Errorf("issues rows = %d after a rolled-back batch, want %d", after, before)
		}
	})

	t.Run("durable/dependency", func(t *testing.T) {
		store, cleanup := setupTestStore(t)
		defer cleanup()
		ctx, cancel := testContext(t)
		defer cancel()

		grandparent := newTask("grandparent")
		if err := store.CreateIssue(ctx, grandparent, "tester"); err != nil {
			t.Fatalf("create grandparent: %v", err)
		}
		parent := newTask("parent")
		parent.Dependencies = []*types.Dependency{{DependsOnID: grandparent.ID, Type: types.DepParentChild}}
		if err := store.CreateIssues(ctx, []*types.Issue{parent}, "tester"); err != nil {
			t.Fatalf("create parent: %v", err)
		}

		// X becomes P's child and blocks on its own grandparent G: the
		// hierarchy check refuses that only after the dependency pass
		// backfilled each edge's empty IssueID from X's minted ID.
		x := newTask("child blocking on its grandparent")
		x.Dependencies = []*types.Dependency{
			{DependsOnID: parent.ID, Type: types.DepParentChild},
			{DependsOnID: grandparent.ID, Type: types.DepBlocks},
		}
		err := store.CreateIssues(ctx, []*types.Issue{x}, "tester")
		var conflict *domain.DependencyHierarchyConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("CreateIssues error = %v, want *domain.DependencyHierarchyConflictError", err)
		}
		if x.ID != "" {
			t.Errorf("auto ID = %q after a rolled-back batch, want empty", x.ID)
		}
		for i, dep := range x.Dependencies {
			if dep.IssueID != "" {
				t.Errorf("dependency %d IssueID = %q after a rolled-back batch, want empty", i, dep.IssueID)
			}
		}
		if parent.Dependencies[0].IssueID != parent.ID {
			t.Errorf("seed dependency IssueID = %q, want %q (a committed create keeps its fills)", parent.Dependencies[0].IssueID, parent.ID)
		}
	})

	t.Run("all-wisps", func(t *testing.T) {
		store, cleanup := setupTestStore(t)
		defer cleanup()
		ctx, cancel := testContext(t)
		defer cancel()

		first := newTask("wisp one")
		first.Ephemeral = true
		first.Comments = []*types.Comment{{Author: "tester", Text: "fresh wisp comment"}}
		second := newTask("wisp two")
		second.Ephemeral = true
		second.Labels = []string{overLengthLabel}

		before := countIssueRows(t, ctx, store, "wisps")
		err := store.CreateIssues(ctx, []*types.Issue{first, second}, "tester")
		if !errors.Is(err, types.ErrFieldTooLong) {
			t.Fatalf("CreateIssues error = %v, want types.ErrFieldTooLong", err)
		}
		if first.ID != "" || second.ID != "" {
			t.Errorf("auto wisp IDs = %q, %q after a rolled-back batch, want both empty", first.ID, second.ID)
		}
		if got := first.Comments[0].ID; got != "" {
			t.Errorf("fresh wisp comment ID = %q after a rolled-back batch, want empty", got)
		}
		if after := countIssueRows(t, ctx, store, "wisps"); after != before {
			t.Errorf("wisps rows = %d after a rolled-back batch, want %d", after, before)
		}
	})
}

// Hold the first SQL commit after the create has filled the caller's IDs.
// A peer takes that ID before the commit, so withRetryTx must rerun the
// create as a mint, not as an explicit upsert over the peer (GH#8457).
func TestCreateAutomaticReplayKeepsPeerRow(t *testing.T) {
	skipIfNoServer(t)
	ctx, cancel := testContext(t)
	defer cancel()
	store := newMultiConnectionEpochStore(t, ctx, "create_replay")
	if err := store.SetConfig(ctx, "issue_prefix", "cr"); err != nil {
		t.Fatal(err)
	}
	gate := raceGatedStore(t, store)
	for _, mode := range []string{"single", "batch", "wisps", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			wisp := mode == "wisps"
			auto := &types.Issue{Title: mode, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: wisp}
			explicitID := "cr-fixed-" + mode
			fixed := &types.Issue{ID: explicitID, Title: "fixed", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: wisp || mode == "mixed"}
			comment := &types.Comment{Author: "tester", Text: "on the caller's row", CreatedAt: time.Now().UTC()}
			auto.Comments = []*types.Comment{comment}
			if mode == "batch" || wisp {
				auto.Dependencies = []*types.Dependency{{DependsOnID: explicitID, Type: types.DepBlocks}}
			}
			var firstID, firstComment string
			loser, winner := runHeldRace(ctx, t, gate, mode, mode+"-peer", func(ctx context.Context) raceOp {
				if mode == "single" {
					return raceOp{err: store.CreateIssue(ctx, auto, "tester")}
				}
				return raceOp{err: store.CreateIssues(ctx, []*types.Issue{fixed, auto}, "tester")}
			}, func(ctx context.Context) raceOp {
				firstID, firstComment = auto.ID, comment.ID
				if firstID == "" || firstComment == "" {
					return raceOp{err: errors.New("held before the create filled its IDs")}
				}
				peer := &types.Issue{ID: firstID, Title: "peer", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: wisp}
				return raceOp{err: store.CreateIssue(ctx, peer, "peer")}
			})
			if winner.err != nil || loser.err != nil || loser.Attempts < 2 {
				t.Fatalf("peer = %v, create = %v after %d attempts", winner.err, loser.err, loser.Attempts)
			}
			peer, err := store.GetIssue(ctx, firstID)
			if err != nil {
				t.Fatal(err)
			}
			if peer.Title != "peer" || auto.ID == firstID {
				t.Fatalf("peer at %q now has title %q; caller ID = %q", firstID, peer.Title, auto.ID)
			}
			if fixed.ID != explicitID || comment.ID == "" || comment.ID == firstComment {
				t.Fatalf("fixed ID = %q, comment ID = %q (first %q)", fixed.ID, comment.ID, firstComment)
			}
			comments, err := store.GetIssueComments(ctx, auto.ID)
			if err != nil || len(comments) != 1 || comments[0].ID != comment.ID {
				t.Fatalf("committed comments for %q = %v, %v; want %q", auto.ID, comments, err, comment.ID)
			}
			for _, dep := range auto.Dependencies {
				if dep.IssueID != auto.ID {
					t.Fatalf("dependency source = %q, want %q", dep.IssueID, auto.ID)
				}
			}
		})
	}
}
