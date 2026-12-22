//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain/db"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// runBatchScriptInTx is a tiny helper that mirrors what batchCmd.RunE does,
// minus the cobra/flag plumbing, so tests can drive batch execution against
// a *dolt.DoltStore without spawning a 'bd' subprocess.
func runBatchScriptInTx(t *testing.T, ctx context.Context, st storage.DoltStorage, script string) error {
	t.Helper()
	ops, err := parseBatchScript(strings.NewReader(script))
	if err != nil {
		return err
	}
	ops, err = prepareBatchOps(ops, time.Now())
	if err != nil {
		return err
	}
	return st.RunInTransaction(ctx, "test: bd batch", func(tx storage.Transaction) error {
		for _, op := range ops {
			if _, err := runBatchOp(ctx, tx, op); err != nil {
				return err
			}
		}
		return nil
	})
}

// seedBatchTestIssues creates three open issues for batch tests to operate on.
func seedBatchTestIssues(t *testing.T, ctx context.Context, st storage.DoltStorage, ids ...string) {
	t.Helper()
	for _, id := range ids {
		issue := &types.Issue{
			ID:        id,
			Title:     "seed " + id,
			Status:    types.StatusOpen,
			Priority:  2,
			IssueType: types.TypeTask,
		}
		if err := st.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatalf("seed CreateIssue %s: %v", id, err)
		}
	}
}

// TestBatch_AppliesAllInOneTransaction verifies that a batch with several
// supported operations commits atomically and all writes are visible
// afterwards.
func TestBatch_AppliesAllInOneTransaction(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tb")
	ctx := context.Background()

	seedBatchTestIssues(t, ctx, st, "tb-1", "tb-2", "tb-3")

	script := `# batch test: close one, update one, link two
close tb-1 done in batch
update tb-2 status=in_progress priority=1
dep add tb-3 tb-2
`
	if err := runBatchScriptInTx(t, ctx, st, script); err != nil {
		t.Fatalf("batch run: %v", err)
	}

	// Verify the close
	got1, err := st.GetIssue(ctx, "tb-1")
	if err != nil {
		t.Fatalf("GetIssue tb-1: %v", err)
	}
	if got1.Status != types.StatusClosed {
		t.Errorf("tb-1 status = %q, want closed", got1.Status)
	}

	// Verify the update
	got2, err := st.GetIssue(ctx, "tb-2")
	if err != nil {
		t.Fatalf("GetIssue tb-2: %v", err)
	}
	if string(got2.Status) != "in_progress" {
		t.Errorf("tb-2 status = %q, want in_progress", got2.Status)
	}
	if got2.Priority != 1 {
		t.Errorf("tb-2 priority = %d, want 1", got2.Priority)
	}

	// Verify the dependency
	deps, err := st.GetDependencies(ctx, "tb-3")
	if err != nil {
		t.Fatalf("GetDependencies tb-3: %v", err)
	}
	found := false
	for _, d := range deps {
		if d.ID == "tb-2" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected tb-3 to depend on tb-2, got %+v", deps)
	}
}

// TestBatch_RollbackOnError verifies that if any op in the batch fails the
// entire transaction is rolled back and earlier writes are not visible.
//
// The trigger here is `dep add` referencing nonexistent issue IDs, which
// fails the foreign-key constraint on the dependencies table.
func TestBatch_RollbackOnError(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbr")
	ctx := context.Background()

	seedBatchTestIssues(t, ctx, st, "tbr-1", "tbr-2")

	// Op 1 succeeds (close tbr-1), op 2 succeeds (update tbr-2), op 3
	// references nonexistent IDs and must fail (FK violation). The whole tx
	// should roll back; tbr-1 must remain open and tbr-2 must remain P2.
	script := `close tbr-1 should-roll-back
update tbr-2 priority=0
dep add tbr-DOES-NOT-EXIST tbr-ALSO-MISSING
`
	err := runBatchScriptInTx(t, ctx, st, script)
	if err == nil {
		t.Fatal("expected batch to fail because of foreign key violation")
	}

	// tbr-1 should still be open
	got1, gerr := st.GetIssue(ctx, "tbr-1")
	if gerr != nil {
		t.Fatalf("GetIssue tbr-1: %v", gerr)
	}
	if got1.Status == types.StatusClosed {
		t.Errorf("tbr-1 was closed despite rollback (status=%q)", got1.Status)
	}

	// tbr-2 should still be P2
	got2, gerr := st.GetIssue(ctx, "tbr-2")
	if gerr != nil {
		t.Fatalf("GetIssue tbr-2: %v", gerr)
	}
	if got2.Priority != 2 {
		t.Errorf("tbr-2 priority = %d, want 2 (rollback)", got2.Priority)
	}
}

// TestBatch_EmptyScriptIsNoOp verifies that an empty input is treated as a
// successful no-op (matches `bd list ... | bd batch` with an empty pipeline).
func TestBatch_EmptyScriptIsNoOp(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbe")
	ctx := context.Background()

	if err := runBatchScriptInTx(t, ctx, st, ""); err != nil {
		t.Errorf("empty script: %v", err)
	}
	if err := runBatchScriptInTx(t, ctx, st, "# only a comment\n\n"); err != nil {
		t.Errorf("comment-only script: %v", err)
	}
}

// TestBatch_UnsupportedCommandFailsBeforeWrites verifies that an unknown
// command anywhere in the input causes a parse-time failure with a clear
// message and no operations are executed (the test confirms the error
// surfaces before any writes hit the database).
func TestBatch_UnsupportedCommandFailsBeforeWrites(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbu")
	ctx := context.Background()

	seedBatchTestIssues(t, ctx, st, "tbu-1")

	script := `close tbu-1 will-not-happen
show tbu-1
`
	err := runBatchScriptInTx(t, ctx, st, script)
	if err == nil {
		t.Fatal("expected error for unsupported command")
	}
	if !strings.Contains(err.Error(), "unsupported batch command") {
		t.Errorf("error should mention unsupported command, got: %v", err)
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("error should reference the offending line, got: %v", err)
	}

	// Confirm tbu-1 is still open (parse failed before any tx ran).
	got, gerr := st.GetIssue(ctx, "tbu-1")
	if gerr != nil {
		t.Fatalf("GetIssue tbu-1: %v", gerr)
	}
	if got.Status == types.StatusClosed {
		t.Errorf("tbu-1 was closed even though parse should have failed first")
	}
}

// TestBatch_DepRemoveInBatch verifies the dep.remove path inside a batch.
func TestBatch_DepRemoveInBatch(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbd")
	ctx := context.Background()

	seedBatchTestIssues(t, ctx, st, "tbd-1", "tbd-2")
	if err := st.AddDependency(ctx, &types.Dependency{
		IssueID: "tbd-1", DependsOnID: "tbd-2", Type: types.DepBlocks,
	}, "test"); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}

	if err := runBatchScriptInTx(t, ctx, st, "dep remove tbd-1 tbd-2\n"); err != nil {
		t.Fatalf("batch dep remove: %v", err)
	}

	deps, err := st.GetDependencies(ctx, "tbd-1")
	if err != nil {
		t.Fatalf("GetDependencies: %v", err)
	}
	for _, d := range deps {
		if d.ID == "tbd-2" {
			t.Errorf("dependency tbd-1 -> tbd-2 still present after dep remove")
		}
	}
}

// TestBatch_RollbackTriggerStillFailsAtStorageLayer is a guard against the
// rollback test silently passing if a future change makes
// tx.AddDependency tolerate missing issue IDs. If this test fails (i.e.
// AddDependency stops returning an error for unknown IDs), the rollback test
// must be rewritten to use a different failure trigger.
func TestBatch_RollbackTriggerStillFailsAtStorageLayer(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbg")
	ctx := context.Background()

	err := st.RunInTransaction(ctx, "test: trigger guard", func(tx storage.Transaction) error {
		return tx.AddDependency(ctx, &types.Dependency{
			IssueID:     "tbg-MISSING-A",
			DependsOnID: "tbg-MISSING-B",
			Type:        types.DepBlocks,
		}, "test")
	})
	if err == nil {
		t.Fatal("expected AddDependency on missing IDs to fail; if not, rewrite TestBatch_RollbackOnError")
	}
}

func TestBatch_UpdateScheduleRefAndMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	st := newTestStoreWithPrefix(t, filepath.Join(tmpDir, ".beads", "beads.db"), "tbm")
	ctx := context.Background()

	seedBatchTestIssues(t, ctx, st, "tbm-1", "tbm-2")
	if err := st.UpdateIssue(ctx, "tbm-2", map[string]interface{}{
		"status":       string(types.StatusInProgress),
		"defer_until":  time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC),
		"due_at":       time.Date(2099, 2, 3, 0, 0, 0, 0, time.UTC),
		"external_ref": "gh-old",
		"metadata":     json.RawMessage(`{"keep":"yes","drop":"me"}`),
	}, "test"); err != nil {
		t.Fatalf("seed UpdateIssue tbm-2: %v", err)
	}

	script := `update tbm-1 defer=2099-05-01 due=2099-06-01 external_ref=gh-55 metadata="{\"team\":\"core\"}"
update tbm-2 defer=- due= external_ref=- set_metadata=points=8 unset_metadata=drop
`
	if err := runBatchScriptInTx(t, ctx, st, script); err != nil {
		t.Fatalf("batch run: %v", err)
	}

	got1, err := st.GetIssue(ctx, "tbm-1")
	if err != nil {
		t.Fatalf("GetIssue tbm-1: %v", err)
	}
	if got1.Status != types.StatusDeferred {
		t.Errorf("tbm-1 status = %q, want deferred", got1.Status)
	}
	if got1.DeferUntil == nil || got1.DueAt == nil {
		t.Fatalf("tbm-1 timestamps missing: defer=%v due=%v", got1.DeferUntil, got1.DueAt)
	}
	if got1.ExternalRef == nil || *got1.ExternalRef != "gh-55" {
		t.Errorf("tbm-1 external_ref = %v, want gh-55", got1.ExternalRef)
	}

	got2, err := st.GetIssue(ctx, "tbm-2")
	if err != nil {
		t.Fatalf("GetIssue tbm-2: %v", err)
	}
	if got2.Status != types.StatusInProgress {
		t.Errorf("tbm-2 status = %q, want in_progress preserved when clearing stale defer", got2.Status)
	}
	if got2.DeferUntil != nil || got2.DueAt != nil || got2.ExternalRef != nil {
		t.Errorf("tbm-2 expected cleared defer/due/external_ref, got defer=%v due=%v ext=%v",
			got2.DeferUntil, got2.DueAt, got2.ExternalRef)
	}
}

type embeddedSQLUOWProvider struct{ sqlDB *sql.DB }

func (p embeddedSQLUOWProvider) BeginTx(ctx context.Context) (uow.Tx, error) {
	tx, err := p.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &embeddedSQLUOWTx{tx: tx}, nil
}

func (p embeddedSQLUOWProvider) NewUOW(ctx context.Context) (uow.UnitOfWork, error) {
	return uow.NewUOW(ctx, p)
}

func (p embeddedSQLUOWProvider) Close(context.Context) error { return nil }

type embeddedSQLUOWTx struct {
	tx        *sql.Tx
	committed bool
}

func (t *embeddedSQLUOWTx) Runner() db.Runner { return t.tx }

func (t *embeddedSQLUOWTx) Commit(_ context.Context, _ string) error {
	if err := t.tx.Commit(); err != nil {
		return err
	}
	t.committed = true
	return nil
}

func (t *embeddedSQLUOWTx) Rollback(_ context.Context) error { return t.tx.Rollback() }

func (t *embeddedSQLUOWTx) RollbackUnlessCommitted(_ context.Context) {
	if !t.committed {
		_ = t.tx.Rollback()
	}
}

type retryableSQLStateError struct{}

func (retryableSQLStateError) Error() string    { return "simulated serialization failure" }
func (retryableSQLStateError) SQLState() string { return "40001" }

type retryOnceSQLUOWProvider struct {
	sqlDB    *sql.DB
	attempts int
	onFirst  func(tx *sql.Tx) error
}

func (p *retryOnceSQLUOWProvider) BeginTx(ctx context.Context) (uow.Tx, error) {
	tx, err := p.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	p.attempts++
	return &retryOnceSQLUOWTx{
		tx:      tx,
		attempt: p.attempts,
		onFirst: p.onFirst,
	}, nil
}

func (p *retryOnceSQLUOWProvider) NewUOW(ctx context.Context) (uow.UnitOfWork, error) {
	return uow.NewUOW(ctx, p)
}

func (p *retryOnceSQLUOWProvider) Close(context.Context) error { return nil }

type retryOnceSQLUOWTx struct {
	tx      *sql.Tx
	done    bool
	attempt int
	onFirst func(tx *sql.Tx) error
}

func (t *retryOnceSQLUOWTx) Runner() db.Runner { return t.tx }

func (t *retryOnceSQLUOWTx) Commit(_ context.Context, _ string) error {
	if t.attempt == 1 {
		if t.onFirst != nil {
			if err := t.onFirst(t.tx); err != nil {
				t.rollbackOnce()
				return err
			}
		}
		t.rollbackOnce()
		return retryableSQLStateError{}
	}
	if err := t.tx.Commit(); err != nil {
		return err
	}
	t.done = true
	return nil
}

func (t *retryOnceSQLUOWTx) rollbackOnce() {
	if !t.done {
		t.done = true
		_ = t.tx.Rollback()
	}
}

func (t *retryOnceSQLUOWTx) Rollback(_ context.Context) error {
	if t.done {
		return nil
	}
	t.done = true
	return t.tx.Rollback()
}

func (t *retryOnceSQLUOWTx) RollbackUnlessCommitted(_ context.Context) {
	t.rollbackOnce()
}

func bdBatchFail(t *testing.T, bd, dir, script string) string {
	t.Helper()
	cmd := exec.Command(bd, "batch")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd batch %q to fail, but it succeeded:\n%s", script, out)
	}
	return string(out)
}

func embeddedDoltCommitCount(t *testing.T, beadsDir, database string) int {
	t.Helper()
	sqlDB, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(beadsDir, "embeddeddolt"), database, "main")
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	defer func() { _ = cleanup() }()
	var count int
	if err := sqlDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM dolt_log").Scan(&count); err != nil {
		t.Fatalf("count dolt_log: %v", err)
	}
	return count
}

func unmarshalIssueMetadata(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	if len(raw) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal metadata %s: %v", string(raw), err)
	}
	return out
}

func TestEmbeddedBatchUpdateKeys(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	t.Run("cli_set_clear_and_single_dolt_commit", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "ebu")
		cfg, err := configfile.Load(beadsDir)
		if err != nil || cfg == nil {
			t.Fatalf("load config: %v", err)
		}
		dbName := cfg.GetDoltDatabase()

		a := bdCreate(t, bd, dir, "Set schedule and metadata", "--type", "task", "--metadata", `{"keep":"yes","drop":"me"}`)
		b := bdCreate(t, bd, dir, "Deferred to clear", "--type", "task", "--defer", "2099-01-02", "--due", "2099-02-03", "--external-ref", "gh-10")
		c := bdCreate(t, bd, dir, "In-progress stale defer", "--type", "task", "--due", "2099-02-03", "--external-ref", "gh-20")
		bdUpdate(t, bd, dir, c.ID, "--defer", "2099-01-02", "--status", "in_progress")
		d := bdCreate(t, bd, dir, "Deferred explicit status on clear", "--type", "task", "--defer", "2099-01-02")
		e := bdCreate(t, bd, dir, "Past defer stays open", "--type", "task")

		commitsBefore := embeddedDoltCommitCount(t, beadsDir, dbName)

		script := "" +
			"update " + a.ID + " defer=2099-05-01T00:00:00Z due=2099-06-01T00:00:00Z external_ref=gh-99 set_metadata=team=core set_metadata=points=5 unset_metadata=drop\n" +
			"update " + b.ID + " defer= due=- external_ref=- metadata=\"{\\\"merged\\\":true,\\\"tag\\\":\\\"v1\\\"}\"\n" +
			"update " + c.ID + " defer=- due= external_ref=\n" +
			"update " + d.ID + " defer= status=blocked\n" +
			"update " + e.ID + " defer=2020-01-02\n"
		bdBatchOK(t, bd, dir, script)

		commitsAfter := embeddedDoltCommitCount(t, beadsDir, dbName)
		if gotDelta := commitsAfter - commitsBefore; gotDelta != 1 {
			t.Errorf("dolt_log commit delta = %d (before=%d after=%d), want exactly 1 commit for 5 batch updates",
				gotDelta, commitsBefore, commitsAfter)
		}

		gotA := bdShow(t, bd, dir, a.ID)
		if gotA.Status != types.StatusDeferred {
			t.Errorf("a.Status = %q, want deferred", gotA.Status)
		}
		if gotA.DeferUntil == nil || !gotA.DeferUntil.Equal(time.Date(2099, 5, 1, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("a.DeferUntil = %v, want 2099-05-01T00:00:00Z", gotA.DeferUntil)
		}
		if gotA.DueAt == nil || !gotA.DueAt.Equal(time.Date(2099, 6, 1, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("a.DueAt = %v, want 2099-06-01T00:00:00Z", gotA.DueAt)
		}
		if gotA.ExternalRef == nil || *gotA.ExternalRef != "gh-99" {
			t.Errorf("a.ExternalRef = %v, want gh-99", gotA.ExternalRef)
		}
		metaA := unmarshalIssueMetadata(t, gotA.Metadata)
		if metaA["keep"] != "yes" || metaA["team"] != "core" || metaA["points"] != float64(5) {
			t.Errorf("a.Metadata = %v, want keep=yes team=core points=5", metaA)
		}
		if _, exists := metaA["drop"]; exists {
			t.Errorf("a.Metadata still holds unset key 'drop': %v", metaA)
		}

		gotB := bdShow(t, bd, dir, b.ID)
		if gotB.Status != types.StatusOpen {
			t.Errorf("b.Status = %q, want open after clearing defer on deferred issue", gotB.Status)
		}
		if gotB.DeferUntil != nil || gotB.DueAt != nil || gotB.ExternalRef != nil {
			t.Errorf("b expected nil defer/due/external_ref, got defer=%v due=%v ext=%v",
				gotB.DeferUntil, gotB.DueAt, gotB.ExternalRef)
		}
		if rawB := bdShowJSON(t, bd, dir, b.ID); strings.Contains(rawB, `"external_ref"`) {
			t.Errorf("expected cleared external_ref omitted from JSON, got: %s", rawB)
		}
		metaB := unmarshalIssueMetadata(t, gotB.Metadata)
		if metaB["merged"] != true || metaB["tag"] != "v1" {
			t.Errorf("b.Metadata = %v, want merged=true tag=v1", metaB)
		}

		ready := readyJSONIDs(t, bd, dir, "--limit", "0")
		if ready[a.ID] {
			t.Errorf("future-deferred issue %s should not appear in bd ready", a.ID)
		}
		if !ready[b.ID] {
			t.Errorf("undeferred issue %s should appear in bd ready", b.ID)
		}

		gotC := bdShow(t, bd, dir, c.ID)
		if gotC.Status != types.StatusInProgress {
			t.Errorf("c.Status = %q, want in_progress preserved when clearing stale defer_until", gotC.Status)
		}
		if gotC.DeferUntil != nil || gotC.DueAt != nil || gotC.ExternalRef != nil {
			t.Errorf("c expected nil defer/due/external_ref, got defer=%v due=%v ext=%v",
				gotC.DeferUntil, gotC.DueAt, gotC.ExternalRef)
		}

		gotD := bdShow(t, bd, dir, d.ID)
		if gotD.Status != types.StatusBlocked || gotD.DeferUntil != nil {
			t.Errorf("d status=%q defer=%v, want blocked and nil defer_until", gotD.Status, gotD.DeferUntil)
		}

		gotE := bdShow(t, bd, dir, e.ID)
		if gotE.Status != types.StatusOpen || gotE.DeferUntil == nil {
			t.Errorf("e status=%q defer=%v, want open with past defer_until recorded", gotE.Status, gotE.DeferUntil)
		}
	})

	t.Run("cli_rollback_on_bad_timestamp_and_metadata", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "ebr")
		cfg, err := configfile.Load(beadsDir)
		if err != nil || cfg == nil {
			t.Fatalf("load config: %v", err)
		}
		dbName := cfg.GetDoltDatabase()

		victim := bdCreate(t, bd, dir, "Must roll back", "--type", "task", "--priority", "2")
		other := bdCreate(t, bd, dir, "Bad line target", "--type", "task")
		commitsBefore := embeddedDoltCommitCount(t, beadsDir, dbName)

		badLines := []string{
			"update " + other.ID + " defer=not-a-valid-time",
			"update " + other.ID + " due=+3mo",
			"update " + other.ID + " set_metadata=bad-key=1",
			"update " + other.ID + " metadata=\"{\\\"a\\\":1}\" set_metadata=b=2",
		}
		for _, badLine := range badLines {
			script := "update " + victim.ID + " priority=0 external_ref=gh-leaked\n" + badLine + "\n"
			out := bdBatchFail(t, bd, dir, script)
			if !strings.Contains(out, "line 2") {
				t.Errorf("failing line %q did not report line 2:\n%s", badLine, out)
			}
			got := bdShow(t, bd, dir, victim.ID)
			if got.Priority != 2 || got.ExternalRef != nil {
				t.Fatalf("rollback failed after %q: priority=%d external_ref=%v", badLine, got.Priority, got.ExternalRef)
			}
		}
		if commitsAfter := embeddedDoltCommitCount(t, beadsDir, dbName); commitsAfter != commitsBefore {
			t.Errorf("rolled-back batches changed dolt_log count: before=%d after=%d", commitsBefore, commitsAfter)
		}
	})

	t.Run("uow_proxied_backend_in_process", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "ebw")
		cfg, err := configfile.Load(beadsDir)
		if err != nil || cfg == nil {
			t.Fatalf("load config: %v", err)
		}
		a := bdCreate(t, bd, dir, "UOW set", "--type", "task", "--metadata", `{"keep":"yes","drop":"me"}`)
		b := bdCreate(t, bd, dir, "UOW clear deferred", "--type", "task", "--defer", "2099-01-02", "--due", "2099-02-03", "--external-ref", "gh-10")
		c := bdCreate(t, bd, dir, "UOW clear stale defer", "--type", "task")
		bdUpdate(t, bd, dir, c.ID, "--defer", "2099-01-02", "--status", "in_progress")

		sqlDB, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(beadsDir, "embeddeddolt"), cfg.GetDoltDatabase(), "main")
		if err != nil {
			t.Fatalf("OpenSQL: %v", err)
		}
		var cleaned bool
		closeSQL := func() {
			if !cleaned {
				cleaned = true
				_ = cleanup()
			}
		}
		t.Cleanup(closeSQL)

		provider := embeddedSQLUOWProvider{sqlDB: sqlDB}
		runUOWBatch := func(script string) error {
			ops, parseErr := parseBatchScript(strings.NewReader(script))
			if parseErr != nil {
				return parseErr
			}
			_, txErr := uow.RunTxResult(t.Context(), provider, func(ctx context.Context, uw uow.UnitOfWork) ([]batchOpResult, string, error) {
				var res []batchOpResult
				for _, op := range ops {
					r, rerr := runBatchOpUOW(ctx, uw, op)
					if rerr != nil {
						return nil, "", rerr
					}
					res = append(res, r)
				}
				return res, "test: uow batch", nil
			})
			return txErr
		}

		script := "" +
			"update " + a.ID + " defer=2099-05-01 due=2099-06-01 external_ref=gh-77 set_metadata=team=uow set_metadata=count=3 unset_metadata=drop\n" +
			"update " + b.ID + " defer= due=- external_ref=- metadata=\"{\\\"via\\\":\\\"uow\\\"}\"\n" +
			"update " + c.ID + " defer=-\n"
		if err := runUOWBatch(script); err != nil {
			t.Fatalf("runUOWBatch: %v", err)
		}

		// Rollback check on UOW path: line 1 updates b.Priority=0, line 2 fails on bad metadata key.
		rollbackScript := "update " + b.ID + " priority=0\nupdate " + a.ID + " set_metadata=bad-key=1\n"
		if err := runUOWBatch(rollbackScript); err == nil {
			t.Fatal("expected runUOWBatch to fail on invalid metadata key")
		}

		closeSQL()

		gotA := bdShow(t, bd, dir, a.ID)
		if gotA.Status != types.StatusDeferred || gotA.DeferUntil == nil || gotA.DueAt == nil {
			t.Errorf("UOW a: status=%q defer=%v due=%v", gotA.Status, gotA.DeferUntil, gotA.DueAt)
		}
		if gotA.ExternalRef == nil || *gotA.ExternalRef != "gh-77" {
			t.Errorf("UOW a.ExternalRef = %v, want gh-77", gotA.ExternalRef)
		}
		metaA := unmarshalIssueMetadata(t, gotA.Metadata)
		if metaA["keep"] != "yes" || metaA["team"] != "uow" || metaA["count"] != float64(3) {
			t.Errorf("UOW a.Metadata = %v", metaA)
		}
		if _, exists := metaA["drop"]; exists {
			t.Errorf("UOW a.Metadata kept 'drop': %v", metaA)
		}

		gotB := bdShow(t, bd, dir, b.ID)
		if gotB.Status != types.StatusOpen || gotB.Priority != 2 {
			t.Errorf("UOW b: status=%q priority=%d, want open/2", gotB.Status, gotB.Priority)
		}
		if gotB.DeferUntil != nil || gotB.DueAt != nil || gotB.ExternalRef != nil {
			t.Errorf("UOW b expected cleared defer/due/ext, got %v/%v/%v", gotB.DeferUntil, gotB.DueAt, gotB.ExternalRef)
		}
		if metaB := unmarshalIssueMetadata(t, gotB.Metadata); metaB["via"] != "uow" {
			t.Errorf("UOW b.Metadata = %v, want via=uow", metaB)
		}

		gotC := bdShow(t, bd, dir, c.ID)
		if gotC.Status != types.StatusInProgress || gotC.DeferUntil != nil {
			t.Errorf("UOW c: status=%q defer=%v, want in_progress and nil defer_until", gotC.Status, gotC.DeferUntil)
		}
	})

	t.Run("cli_zero_delay_defer_preserves_status", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "ebz")
		inProg := bdCreate(t, bd, dir, "In-progress zero defer", "--type", "task")
		bdUpdate(t, bd, dir, inProg.ID, "--status", "in_progress")
		openIss := bdCreate(t, bd, dir, "Open zero defer", "--type", "task")
		explicitDef := bdCreate(t, bd, dir, "Explicit deferred zero defer", "--type", "task")

		script := "" +
			"update " + inProg.ID + " defer=+0h\n" +
			"update " + openIss.ID + " defer=0min\n" +
			"update " + explicitDef.ID + " defer=+0h status=deferred\n"
		bdBatchOK(t, bd, dir, script)

		gotInProg := bdShow(t, bd, dir, inProg.ID)
		if gotInProg.Status != types.StatusInProgress || gotInProg.DeferUntil == nil {
			t.Errorf("inProg after defer=+0h: status=%q defer=%v, want in_progress with non-nil defer_until",
				gotInProg.Status, gotInProg.DeferUntil)
		}
		gotOpen := bdShow(t, bd, dir, openIss.ID)
		if gotOpen.Status != types.StatusOpen || gotOpen.DeferUntil == nil {
			t.Errorf("openIss after defer=0min: status=%q defer=%v, want open with non-nil defer_until",
				gotOpen.Status, gotOpen.DeferUntil)
		}
		gotExplicit := bdShow(t, bd, dir, explicitDef.ID)
		if gotExplicit.Status != types.StatusDeferred || gotExplicit.DeferUntil == nil {
			t.Errorf("explicitDef after defer=+0h status=deferred: status=%q defer=%v, want deferred with non-nil defer_until",
				gotExplicit.Status, gotExplicit.DeferUntil)
		}
	})

	t.Run("uow_forced_retry_with_changed_file_and_changed_row", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "ebt")
		cfg, err := configfile.Load(beadsDir)
		if err != nil || cfg == nil {
			t.Fatalf("load config: %v", err)
		}

		x := bdCreate(t, bd, dir, "Retry clear defer target", "--type", "task", "--defer", "2099-01-02", "--metadata", `{"seed":"x"}`)
		y := bdCreate(t, bd, dir, "Retry file metadata target", "--type", "task", "--metadata", `{"seed":"y"}`)
		z := bdCreate(t, bd, dir, "Retry forced close parent", "--type", "task")
		_ = bdCreate(t, bd, dir, "Open child gating close", "--type", "task", "--parent", z.ID)

		metaFile := filepath.Join(t.TempDir(), "batch-retry-meta.json")
		if err := os.WriteFile(metaFile, []byte(`{"from_file":"before_retry"}`), 0o600); err != nil {
			t.Fatalf("write metaFile: %v", err)
		}

		sqlDB, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(beadsDir, "embeddeddolt"), cfg.GetDoltDatabase(), "main")
		if err != nil {
			t.Fatalf("OpenSQL: %v", err)
		}
		var cleaned bool
		closeSQL := func() {
			if !cleaned {
				cleaned = true
				_ = cleanup()
			}
		}
		t.Cleanup(closeSQL)

		var attempt1Defer time.Time
		var provider *retryOnceSQLUOWProvider
		provider = &retryOnceSQLUOWProvider{
			sqlDB: sqlDB,
			onFirst: func(tx *sql.Tx) error {
				var staged sql.NullTime
				if err := tx.QueryRowContext(t.Context(), "SELECT defer_until FROM issues WHERE id = ?", y.ID).Scan(&staged); err != nil {
					return err
				}
				if !staged.Valid {
					return errors.New("expected staged defer_until on attempt 1")
				}
				attempt1Defer = staged.Time.UTC()

				if err := tx.Rollback(); err != nil {
					return err
				}

				if err := os.WriteFile(metaFile, []byte(`{"from_file":"mutated_during_retry"}`), 0o600); err != nil {
					return err
				}
				if _, err := sqlDB.ExecContext(t.Context(),
					"UPDATE issues SET status = ?, defer_until = NULL, metadata = ? WHERE id = ?",
					string(types.StatusInProgress), `{"seed":"x","concurrent":"winner"}`, x.ID); err != nil {
					return err
				}
				if _, err := sqlDB.ExecContext(t.Context(),
					"UPDATE issues SET metadata = ? WHERE id = ?",
					`{"seed":"y","concurrent":"winner"}`, y.ID); err != nil {
					return err
				}

				for !time.Now().Add(2 * time.Hour).UTC().Round(time.Second).After(attempt1Defer) {
					time.Sleep(20 * time.Millisecond)
				}
				return nil
			},
		}

		prevProvider := uowProvider
		uowProvider = provider
		t.Cleanup(func() { uowProvider = prevProvider })

		script := "" +
			"update " + x.ID + " defer=- set_metadata=batch_flag=true\n" +
			"update " + y.ID + " defer=+2h metadata=@" + metaFile + "\n" +
			"update " + z.ID + " status=closed force=true\n"
		ops, err := parseBatchScript(strings.NewReader(script))
		if err != nil {
			t.Fatalf("parseBatchScript: %v", err)
		}

		results, err := runBatchProxiedServer(t.Context(), ops, "test: forced retry batch")
		if err != nil {
			t.Fatalf("runBatchProxiedServer: %v", err)
		}
		if provider.attempts != 2 {
			t.Fatalf("provider.attempts = %d, want 2", provider.attempts)
		}
		if len(results) != 3 {
			t.Fatalf("len(results) = %d, want 3", len(results))
		}

		closeSQL()

		gotX := bdShow(t, bd, dir, x.ID)
		if gotX.Status != types.StatusInProgress || gotX.DeferUntil != nil {
			t.Errorf("x after retry: status=%q defer=%v, want in_progress (concurrent update preserved) and nil defer_until",
				gotX.Status, gotX.DeferUntil)
		}
		metaX := unmarshalIssueMetadata(t, gotX.Metadata)
		if metaX["seed"] != "x" || metaX["concurrent"] != "winner" || metaX["batch_flag"] != true {
			t.Errorf("x.Metadata = %v, want seed=x concurrent=winner batch_flag=true", metaX)
		}

		gotY := bdShow(t, bd, dir, y.ID)
		if gotY.Status != types.StatusDeferred || gotY.DeferUntil == nil {
			t.Fatalf("y after retry: status=%q defer=%v, want deferred with non-nil defer_until",
				gotY.Status, gotY.DeferUntil)
		}
		if !gotY.DeferUntil.UTC().Equal(attempt1Defer) {
			t.Errorf("y.DeferUntil changed across retry: got %v, want attempt-1 timestamp %v",
				gotY.DeferUntil.UTC(), attempt1Defer)
		}
		metaY := unmarshalIssueMetadata(t, gotY.Metadata)
		if metaY["seed"] != "y" || metaY["concurrent"] != "winner" || metaY["from_file"] != "before_retry" {
			t.Errorf("y.Metadata = %v, want seed=y concurrent=winner from_file=before_retry", metaY)
		}

		gotZ := bdShow(t, bd, dir, z.ID)
		if gotZ.Status != types.StatusClosed {
			t.Errorf("z.Status = %q, want closed (force=true preserved across retry)", gotZ.Status)
		}
	})
}
