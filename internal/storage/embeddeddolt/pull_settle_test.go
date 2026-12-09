//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// These tests run the bd-6dnrw.4 / GH#2466 merge-settlement coverage against
// the EMBEDDED engine (bd-6dnrw.40): the embedded pull path
// (versioncontrolops.Pull → MergeAndSettle) historically had no conflict
// auto-resolution and no FK cascade repair, so a delete-vs-insert merge
// failed with a raw "constraint violations" error and could never converge.
// The merge ref here is a local peer branch — production pulls merge the
// remote tracking ref, which exercises the identical merge/settle code; only
// the DOLT_FETCH step is skipped.

// openSettleConn opens a raw SQL connection to the test env's database and
// pins a single *sql.Conn, mirroring withPinnedDBConn: MergeAndSettle's
// session flags must be visible to every subsequent statement.
func openSettleConn(t *testing.T, ctx context.Context, te *testEnv) *sql.Conn {
	t.Helper()
	db, cleanup, err := embeddeddolt.OpenSQL(ctx, te.dataDir, te.database, "main")
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// embeddedFKCascadeCase mirrors the server-mode fkCascadeCase: insert runs on
// the peer branch and must reference issue fkc-x-<name>; orphanQuery counts
// the dangling rows the merge would leave (1 before repair, 0 after).
type embeddedFKCascadeCase struct {
	name        string
	insert      string
	orphanQuery string
}

var embeddedFKCascadeCases = []embeddedFKCascadeCase{
	{
		// The dangling reference is on depends_on_issue_id (the edge's target),
		// NOT issue_id — the repair must cover both FK columns.
		name: "dependencies",
		insert: "INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_at, created_by) " +
			"VALUES (UUID(), 'fkc-w-%[1]s', 'fkc-x-%[1]s', 'blocks', NOW(), 'peer')",
		orphanQuery: "SELECT COUNT(*) FROM dependencies WHERE depends_on_issue_id = 'fkc-x-%[1]s'",
	},
	{
		name:        "labels",
		insert:      "INSERT INTO labels (issue_id, label) VALUES ('fkc-x-%[1]s', 'late-label')",
		orphanQuery: "SELECT COUNT(*) FROM labels WHERE issue_id = 'fkc-x-%[1]s'",
	},
	{
		// comments.id lost its DB-side default in 0051 (bd-2rd37); inserts
		// must supply an explicit id like the app does (bd-6dnrw.18).
		name: "comments",
		insert: "INSERT INTO comments (id, issue_id, author, text, created_at) " +
			"VALUES (UUID(), 'fkc-x-%[1]s', 'peer', 'late comment', NOW())",
		orphanQuery: "SELECT COUNT(*) FROM comments WHERE issue_id = 'fkc-x-%[1]s'",
	},
}

// seedEmbeddedFKCascadeDivergence seeds issues fkc-x-<name> (to be deleted)
// and fkc-w-<name>, commits, then diverges: main deletes X (the FK cascade
// removes any local children) while the returned peer branch runs the case's
// insert referencing X. Leaves main checked out on conn's session.
func seedEmbeddedFKCascadeDivergence(t *testing.T, ctx context.Context, conn *sql.Conn, tc embeddedFKCascadeCase) (peerBranch string) {
	t.Helper()

	x, w := "fkc-x-"+tc.name, "fkc-w-"+tc.name
	for _, id := range []string{x, w} {
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES (?, ?, '', '', '', '', 'open', 2, 'task')",
			id, id); err != nil {
			t.Fatalf("seed issue %s: %v", id, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'seed issues')"); err != nil {
		t.Fatalf("commit seed: %v", err)
	}

	peerBranch = "fkpeer_" + tc.name
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH(?, 'HEAD')", peerBranch); err != nil {
		t.Fatalf("create peer branch: %v", err)
	}

	// main (clone A): delete issue X — FK cascade removes children.
	if _, err := conn.ExecContext(ctx, "DELETE FROM issues WHERE id = ?", x); err != nil {
		t.Fatalf("delete issue on main: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'delete issue x')"); err != nil {
		t.Fatalf("commit delete: %v", err)
	}

	// Peer branch (clone B): insert a new child row referencing X.
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT(?)", peerBranch); err != nil {
		t.Fatalf("checkout peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(tc.insert, tc.name)); err != nil {
		t.Fatalf("peer insert into %s: %v", tc.name, err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'peer adds child row')"); err != nil {
		t.Fatalf("commit peer insert: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('main')"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}
	return peerBranch
}

// TestEmbeddedMergeAndSettleFKCascadeRepair is the embedded-engine
// counterpart of TestFKCascadeViolationRepairOnSQLPull: the delete-vs-insert
// merge converges through MergeAndSettle — the dangling child row is removed
// (cascade semantics), the violations are cleared, and the result is
// committable.
func TestEmbeddedMergeAndSettleFKCascadeRepair(t *testing.T) {
	for _, tc := range embeddedFKCascadeCases {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestEnv(t, "fksettle")
			ctx := t.Context()
			conn := openSettleConn(t, ctx, te)

			peerBranch := seedEmbeddedFKCascadeDivergence(t, ctx, conn, tc)

			if err := versioncontrolops.MergeAndSettle(ctx, conn, peerBranch); err != nil {
				t.Fatalf("settling FK-violating merge: %v", err)
			}

			var orphans int
			if err := conn.QueryRowContext(ctx, fmt.Sprintf(tc.orphanQuery, tc.name)).Scan(&orphans); err != nil {
				t.Fatalf("count dangling rows: %v", err)
			}
			if orphans != 0 {
				t.Errorf("repair left %d dangling %s row(s) referencing the deleted issue", orphans, tc.name)
			}
			var violations int
			if err := conn.QueryRowContext(ctx,
				"SELECT COALESCE(SUM(num_violations),0) FROM dolt_constraint_violations").Scan(&violations); err != nil {
				t.Fatalf("read dolt_constraint_violations: %v", err)
			}
			if violations != 0 {
				t.Errorf("%d constraint violations survive the repair", violations)
			}
			// The merged, repaired state must be committable — the unrepaired
			// state was not. An already-finalized merge ("nothing to commit")
			// is equally converged.
			if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'merge with cascade repair')"); err != nil &&
				!isNothingToCommit(err) {
				t.Errorf("post-repair DOLT_COMMIT: %v", err)
			}
		})
	}
}

func isNothingToCommit(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "nothing to commit") ||
		strings.Contains(err.Error(), "no changes added to commit"))
}

// TestEmbeddedMergeAndSettleRefusesUnknownTable proves the repair's allowlist
// on the embedded engine: a foreign-key violation on a table bd does not own
// fails the merge, and the abort restores the pre-merge working set so a
// retry is possible (the autocommit stand-in for server mode's tx rollback).
func TestEmbeddedMergeAndSettleRefusesUnknownTable(t *testing.T) {
	te := newTestEnv(t, "fkrefuse")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	if _, err := conn.ExecContext(ctx, `CREATE TABLE custom_notes (
		id INT PRIMARY KEY,
		issue_id VARCHAR(255) NOT NULL,
		CONSTRAINT fk_custom_notes_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE
	)`); err != nil {
		t.Fatalf("create custom table: %v", err)
	}

	tc := embeddedFKCascadeCase{
		name:        "custom",
		insert:      "INSERT INTO custom_notes (id, issue_id) VALUES (1, 'fkc-x-%[1]s')",
		orphanQuery: "SELECT COUNT(*) FROM custom_notes WHERE issue_id = 'fkc-x-%[1]s'",
	}
	peerBranch := seedEmbeddedFKCascadeDivergence(t, ctx, conn, tc)

	if err := versioncontrolops.MergeAndSettle(ctx, conn, peerBranch); err == nil {
		t.Fatal("expected the merge to fail on a violation bd cannot repair, but it succeeded")
	}

	// The abort left nothing behind: the table bd does not own keeps its row
	// on the peer branch and main never absorbed the merge.
	var rows int
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(tc.orphanQuery, tc.name)).Scan(&rows); err != nil {
		t.Fatalf("count custom rows: %v", err)
	}
	if rows != 0 {
		t.Errorf("refused merge still landed %d row(s) in the working set", rows)
	}
	var violations int
	if err := conn.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(num_violations),0) FROM dolt_constraint_violations").Scan(&violations); err != nil {
		t.Fatalf("read dolt_constraint_violations: %v", err)
	}
	if violations != 0 {
		t.Errorf("refused merge left %d constraint violations in the working set", violations)
	}
}

// TestEmbeddedMergeAndSettleMetadataConflict is the embedded-engine
// counterpart of TestPullAutoResolveMetadataConflicts (GH#2466): a
// metadata-only merge conflict is auto-resolved with "theirs".
func TestEmbeddedMergeAndSettleMetadataConflict(t *testing.T) {
	te := newTestEnv(t, "metasettle")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	if _, err := conn.ExecContext(ctx,
		"INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'aaa')"); err != nil {
		t.Fatalf("insert metadata on main: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'local metadata')"); err != nil {
		t.Fatalf("commit on main: %v", err)
	}

	// Divergent peer branch from before the local write, with a conflicting value.
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH('metapeer', 'HEAD~1')"); err != nil {
		t.Fatalf("create peer branch: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('metapeer')"); err != nil {
		t.Fatalf("checkout peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'bbb')"); err != nil {
		t.Fatalf("insert metadata on peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'peer metadata')"); err != nil {
		t.Fatalf("commit on peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('main')"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "metapeer"); err != nil {
		t.Fatalf("settling metadata-conflicted merge: %v", err)
	}

	var value string
	if err := conn.QueryRowContext(ctx,
		"SELECT value FROM metadata WHERE `key` = 'dolt_auto_push_commit'").Scan(&value); err != nil {
		t.Fatalf("read resolved metadata: %v", err)
	}
	if value != "bbb" {
		t.Errorf("expected metadata value 'bbb' (theirs), got %q", value)
	}
}

// TestEmbeddedMergeAndSettleDirtyWorkingSetSurvivesRefusedMerge pins the
// bd-578h9.2 fix: when DOLT_MERGE refuses to start because the working set
// is dirty, no merge state exists, so DOLT_MERGE('--abort') fails too — and
// the old abortMerge fell back to DOLT_RESET('--hard'), silently destroying
// the uncommitted rows the merge never touched. The hard reset is now gated
// on the working set having been clean before the merge ran.
// TestEmbeddedMergeAndSettleReportsOperatorConflicts covers bd-578h9.15: a
// semantic conflict the resolver declines (here: both sides retitle the same
// issue) must surface as MergeConflictsError with the conflicted tables
// captured BEFORE the abort. The settle machinery aborts such merges, so a
// post-hoc GetConflicts sees an empty set — which had turned PullFrom's
// conflict-reporting contract into dead code.
func TestEmbeddedMergeAndSettleReportsOperatorConflicts(t *testing.T) {
	te := newTestEnv(t, "opconflict")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	if _, err := conn.ExecContext(ctx,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('opc-1', 'base', '', '', '', '', 'open', 2, 'task')"); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'seed issue')"); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH('opcpeer', 'HEAD')"); err != nil {
		t.Fatalf("create peer branch: %v", err)
	}
	// Pin both updates to the same timestamp so the issues LWW resolver
	// declines this semantic conflict as ambiguous. Automatic timestamps make
	// this test timing-dependent: if they differ, the resolver may settle it.
	if _, err := conn.ExecContext(ctx, "UPDATE issues SET title = 'ours', updated_at = '2026-01-01 00:00:00' WHERE id = 'opc-1'"); err != nil {
		t.Fatalf("retitle on main: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'retitle ours')"); err != nil {
		t.Fatalf("commit main retitle: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('opcpeer')"); err != nil {
		t.Fatalf("checkout peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE issues SET title = 'theirs', updated_at = '2026-01-01 00:00:00' WHERE id = 'opc-1'"); err != nil {
		t.Fatalf("retitle on peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'retitle theirs')"); err != nil {
		t.Fatalf("commit peer retitle: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('main')"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}

	err := versioncontrolops.MergeAndSettle(ctx, conn, "opcpeer")
	var mce *versioncontrolops.MergeConflictsError
	if !errors.As(err, &mce) {
		t.Fatalf("want MergeConflictsError, got: %v", err)
	}
	foundIssues := false
	for _, c := range mce.Conflicts {
		if c.Field == "issues" {
			foundIssues = true
		}
	}
	if !foundIssues {
		t.Errorf("captured conflicts %+v do not name the issues table", mce.Conflicts)
	}

	// The merge must have been aborted: no live conflicts, local value intact.
	var liveConflicts int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_conflicts").Scan(&liveConflicts); err != nil {
		t.Fatalf("count live conflicts: %v", err)
	}
	if liveConflicts != 0 {
		t.Errorf("%d conflicted table(s) remain after the abort", liveConflicts)
	}
	var title string
	if err := conn.QueryRowContext(ctx,
		"SELECT title FROM issues WHERE id = 'opc-1'").Scan(&title); err != nil {
		t.Fatalf("read title: %v", err)
	}
	if title != "ours" {
		t.Errorf("local title = %q after aborted merge, want %q", title, "ours")
	}
}

func TestEmbeddedMergeAndSettleDirtyWorkingSetSurvivesRefusedMerge(t *testing.T) {
	te := newTestEnv(t, "dirtysettle")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	// Seed and commit a baseline, then diverge a peer branch so the merge
	// has real work to do (a fast-forward can succeed on a dirty set).
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('dirty-base', 'base', '', '', '', '', 'open', 2, 'task')"); err != nil {
		t.Fatalf("seed base issue: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'seed base')"); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH('dirtypeer', 'HEAD')"); err != nil {
		t.Fatalf("create peer branch: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('dirtypeer')"); err != nil {
		t.Fatalf("checkout peer: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('dirty-peer', 'peer', '', '', '', '', 'open', 2, 'task')"); err != nil {
		t.Fatalf("seed peer issue: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'peer work')"); err != nil {
		t.Fatalf("commit peer: %v", err)
	}
	// Diverge main too so the merge is a true three-way merge.
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT('main')"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('dirty-main', 'main', '', '', '', '', 'open', 2, 'task')"); err != nil {
		t.Fatalf("seed main issue: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'main work')"); err != nil {
		t.Fatalf("commit main: %v", err)
	}

	// The user's uncommitted work: present in the working set, never committed.
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('dirty-uncommitted', 'precious', '', '', '', '', 'open', 2, 'task')"); err != nil {
		t.Fatalf("insert uncommitted issue: %v", err)
	}

	mergeErr := versioncontrolops.MergeAndSettle(ctx, conn, "dirtypeer")
	if mergeErr == nil {
		t.Logf("note: this Dolt version merged over a dirty working set without refusing")
	} else {
		t.Logf("merge refused as expected: %v", mergeErr)
	}

	var count int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM issues WHERE id = 'dirty-uncommitted'").Scan(&count); err != nil {
		t.Fatalf("count uncommitted issue: %v", err)
	}
	if count != 1 {
		t.Fatalf("uncommitted working-set row was destroyed by the merge abort path (count=%d)", count)
	}
}

// TestEmbeddedMergeAndSettleStrategyKeepsNonConflictedLabels (bd-cdo628,
// GH#7811): a `--strategy ours` pull that settles a notes-only issues
// conflict must COMMIT the peer's non-conflicted label change, so the merge
// commit (what `bd dolt push` sends) and the local working set agree.
func TestEmbeddedMergeAndSettleStrategyKeepsNonConflictedLabels(t *testing.T) {
	te := newTestEnv(t, "stratlabels")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('sl-1', 'X', '', '', '', '', 'open', 3, 'bug')")
	exec("INSERT INTO labels (issue_id, label) VALUES ('sl-1', 'needs-triage')")
	exec("CALL DOLT_COMMIT('-Am', 'seed')")
	exec("CALL DOLT_BRANCH('slpeer', 'HEAD')")
	// Same updated_at on both sides so the LWW resolver declines the notes
	// conflict and the strategy escape hatch is what settles it.
	exec("UPDATE issues SET notes = 'B', updated_at = '2026-01-01 00:00:00' WHERE id = 'sl-1'")
	exec("CALL DOLT_COMMIT('-Am', 'notes B (ours)')")
	exec("CALL DOLT_CHECKOUT('slpeer')")
	exec("DELETE FROM labels WHERE issue_id = 'sl-1' AND label = 'needs-triage'")
	exec("INSERT INTO labels (issue_id, label) VALUES ('sl-1', 'ready-for-agent')")
	exec("UPDATE issues SET notes = 'A', updated_at = '2026-01-01 00:00:00' WHERE id = 'sl-1'")
	exec("CALL DOLT_COMMIT('-Am', 'relabel + notes A (theirs)')")
	exec("CALL DOLT_CHECKOUT('main')")

	if err := versioncontrolops.MergeAndSettleWithStrategy(ctx, conn, "slpeer", "ours"); err != nil {
		t.Fatalf("MergeAndSettleWithStrategy(ours): %v", err)
	}

	labelsAt := func(q string) string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatalf("scan label: %v", err)
			}
			got = append(got, l)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate labels: %v", err)
		}
		return strings.Join(got, ",")
	}
	working := labelsAt("SELECT label FROM labels WHERE issue_id = 'sl-1' ORDER BY label")
	committed := labelsAt("SELECT label FROM labels AS OF 'HEAD' WHERE issue_id = 'sl-1' ORDER BY label")
	if committed != "ready-for-agent" {
		t.Errorf("HEAD (pushed) labels = %q, want %q: the strategy merge commit reverted the peer's label change", committed, "ready-for-agent")
	}
	if working != committed {
		t.Errorf("working-set labels %q != HEAD labels %q: local reads diverge from what a push sends", working, committed)
	}
	var notes string
	if err := conn.QueryRowContext(ctx, "SELECT notes FROM issues AS OF 'HEAD' WHERE id = 'sl-1'").Scan(&notes); err != nil {
		t.Fatalf("read notes: %v", err)
	}
	if notes != "B" {
		t.Errorf("HEAD notes = %q, want %q (ours)", notes, "B")
	}
	var dirty int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status").Scan(&dirty); err != nil {
		t.Fatalf("count dolt_status: %v", err)
	}
	if dirty != 0 {
		t.Errorf("%d uncommitted table(s) left after the strategy merge", dirty)
	}
}

// TestEmbeddedMergeAndSettleAutoResolveKeepsCleanMergedTables (bd-cdo628,
// GH#7811): the same drop for the auto-resolve conclusion. A pull whose only
// conflict is an auto-resolvable metadata add/add rides together with the
// peer's cleanly merged label swap; CommitResolvedConflicts must commit both
// the resolved conflict and the merge's clean output, or the merge commit
// reverts the peer's label (what a push sends) — the routine metadata sweep
// of TestEmbeddedMergeAndSettleMetadataConflict plus a label ride-along.
func TestEmbeddedMergeAndSettleAutoResolveKeepsCleanMergedTables(t *testing.T) {
	te := newTestEnv(t, "arlabels")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('arl-1', 'X', '', '', '', '', 'open', 3, 'bug')")
	exec("INSERT INTO labels (issue_id, label) VALUES ('arl-1', 'needs-triage')")
	exec("CALL DOLT_COMMIT('-Am', 'seed issue + label')")
	exec("CALL DOLT_BRANCH('arlpeer', 'HEAD')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'aaa')")
	exec("CALL DOLT_COMMIT('-Am', 'main metadata aaa')")
	exec("CALL DOLT_CHECKOUT('arlpeer')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'bbb')")
	exec("DELETE FROM labels WHERE issue_id = 'arl-1' AND label = 'needs-triage'")
	exec("INSERT INTO labels (issue_id, label) VALUES ('arl-1', 'ready-for-agent')")
	exec("CALL DOLT_COMMIT('-Am', 'peer metadata bbb + relabel')")
	exec("CALL DOLT_CHECKOUT('main')")

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "arlpeer"); err != nil {
		t.Fatalf("MergeAndSettle: %v", err)
	}

	// The metadata add/add is auto-resolved with "theirs"...
	var value string
	if err := conn.QueryRowContext(ctx,
		"SELECT value FROM metadata AS OF 'HEAD' WHERE `key` = 'dolt_auto_push_commit'").Scan(&value); err != nil {
		t.Fatalf("read resolved metadata: %v", err)
	}
	if value != "bbb" {
		t.Errorf("metadata value = %q, want %q (theirs)", value, "bbb")
	}
	// ...and the merge's clean label output must reach the same commit.
	labels := headLabels(t, ctx, conn, "arl-1")
	if len(labels) != 1 || labels[0] != "ready-for-agent" {
		t.Errorf("HEAD labels = %v, want [ready-for-agent]: the auto-resolve merge commit did not carry the peer's label swap", labels)
	}
	var dirty int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status").Scan(&dirty); err != nil {
		t.Fatalf("count dolt_status: %v", err)
	}
	if dirty != 0 {
		t.Errorf("%d uncommitted table(s) left after the auto-resolve merge", dirty)
	}
}

// TestEmbeddedMergeAndSettleFKRepairKeepsCleanMergedTables (GH#7811): a pull
// whose only artifact is an FK cascade violation the repair clears must be
// concluded by the settle pass itself, with the full merge result. Left open,
// the merge was concluded by the embedded pull's is_blocked commit, which
// stages only issues, so the peer's cleanly merged metadata row never reached
// the merge commit a push sends. No trailing DOLT_COMMIT('-Am') here: that
// sweep is what kept TestEmbeddedMergeAndSettleFKCascadeRepair from seeing
// the drop. The peer also untracks dolt_ignore'd tables the base tracks
// (GH#8689), which the repaired conclusion must commit too.
func TestEmbeddedMergeAndSettleFKRepairKeepsCleanMergedTables(t *testing.T) {
	te := newTestEnv(t, "fkridealong")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	// GH#8689: the merge base tracks dolt_ignore'd tables the peer untracks
	// beside its ride-along, and the repaired conclusion must take the drop.
	trackIgnoredTables(t, ctx, conn, gh8689IgnoredTables...)
	tc := embeddedFKCascadeCases[1] // labels — any synced child table works
	peerBranch := seedEmbeddedFKCascadeDivergence(t, ctx, conn, tc)
	// The peer's ride-along: a metadata row the merge integrates cleanly
	// beside the violating label, plus the untrack of the ignored tables.
	mustExecOn(t, ctx, conn, "CALL DOLT_CHECKOUT(?)", peerBranch)
	mustExecOn(t, ctx, conn, "INSERT INTO metadata (`key`, value) VALUES ('fk_ride_along', 'peer')")
	untrackIgnoredTables(t, ctx, conn, gh8689IgnoredTables...)
	mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-Am', 'peer metadata ride-along + untrack ignored tables')")
	mustExecOn(t, ctx, conn, "CALL DOLT_CHECKOUT('main')")

	if err := versioncontrolops.MergeAndSettle(ctx, conn, peerBranch); err != nil {
		t.Fatalf("settling FK-violating merge: %v", err)
	}

	var value string
	if err := conn.QueryRowContext(ctx,
		"SELECT value FROM metadata AS OF 'HEAD' WHERE `key` = 'fk_ride_along'").Scan(&value); err != nil {
		t.Fatalf("read the peer's metadata row AS OF 'HEAD' (the merge commit does not carry it): %v", err)
	}
	if value != "peer" {
		t.Errorf("HEAD metadata fk_ride_along = %q, want %q", value, "peer")
	}
	var orphans int
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(tc.orphanQuery, tc.name)).Scan(&orphans); err != nil {
		t.Fatalf("count dangling rows: %v", err)
	}
	if orphans != 0 {
		t.Errorf("repair left %d dangling %s row(s) referencing the deleted issue", orphans, tc.name)
	}
	for _, table := range gh8689IgnoredTables {
		if trackedAtHead(t, ctx, conn, table) {
			t.Errorf("repaired merge commit still tracks %s, which the merged-in side dropped (GH#8689)", table)
		}
	}
	assertMergeConcluded(t, ctx, conn)
}

// TestEmbeddedMergeAndSettleCommitsPeerTableChanges (GH#7811) covers the
// table-level shapes the conclusion must stage beside a resolved conflict: a
// table the peer added (dolt_diff_summary's to_table_name), dropped
// (from_table_name), or renamed, which dolt_status reports as one
// "<from> -> <to>" row that matches neither column, and a table whose primary
// key the peer changed (more key columns, or a new key type), which
// dolt_diff_summary omits and only dolt_schema_diff names. The conflict is
// the auto-resolvable metadata add/add of
// TestEmbeddedMergeAndSettleAutoResolveKeepsCleanMergedTables.
func TestEmbeddedMergeAndSettleCommitsPeerTableChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		peerDDL string
		// atHead maps each scratch table to whether HEAD must have it.
		atHead map[string]bool
		// headSchema, when set, is a fragment scratch_base's CREATE TABLE
		// must contain at HEAD.
		headSchema string
	}{
		{"added", "CREATE TABLE scratch_added (id INT PRIMARY KEY)",
			map[string]bool{"scratch_base": true, "scratch_added": true}, ""},
		{"dropped", "DROP TABLE scratch_base",
			map[string]bool{"scratch_base": false}, ""},
		{"renamed", "RENAME TABLE scratch_base TO scratch_renamed",
			map[string]bool{"scratch_base": false, "scratch_renamed": true}, ""},
		{"rekeyed", "ALTER TABLE scratch_base DROP PRIMARY KEY, ADD PRIMARY KEY (id, v)",
			map[string]bool{"scratch_base": true}, "PRIMARY KEY (`id`,`v`)"},
		{"retyped", "ALTER TABLE scratch_base MODIFY id BIGINT",
			map[string]bool{"scratch_base": true}, "`id` bigint NOT NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestEnv(t, "peertable"+tc.name)
			ctx := t.Context()
			conn := openSettleConn(t, ctx, te)

			exec := func(q string) {
				t.Helper()
				if _, err := conn.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			exec("CREATE TABLE scratch_base (id INT PRIMARY KEY, v VARCHAR(16))")
			exec("INSERT INTO scratch_base VALUES (1, 'base')")
			exec("CALL DOLT_COMMIT('-Am', 'seed scratch table')")
			exec("CALL DOLT_BRANCH('tablepeer', 'HEAD')")
			exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'aaa')")
			exec("CALL DOLT_COMMIT('-Am', 'main metadata aaa')")
			exec("CALL DOLT_CHECKOUT('tablepeer')")
			exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'bbb')")
			exec(tc.peerDDL)
			exec("CALL DOLT_COMMIT('-Am', 'peer metadata bbb + table change')")
			exec("CALL DOLT_CHECKOUT('main')")

			if err := versioncontrolops.MergeAndSettle(ctx, conn, "tablepeer"); err != nil {
				t.Fatalf("MergeAndSettle: %v", err)
			}

			for table, want := range tc.atHead {
				// The names are the constants above; SHOW TABLES takes no
				// bind argument for its LIKE pattern.
				rows, err := conn.QueryContext(ctx, fmt.Sprintf("SHOW TABLES AS OF 'HEAD' LIKE '%s'", table))
				if err != nil {
					t.Fatalf("list HEAD tables like %s: %v", table, err)
				}
				got := rows.Next()
				if err := errors.Join(rows.Err(), rows.Close()); err != nil {
					t.Fatalf("read HEAD tables like %s: %v", table, err)
				}
				if got != want {
					t.Errorf("table %s at HEAD = %v, want %v: the merge commit did not carry the peer's table change", table, got, want)
				}
			}
			if tc.headSchema != "" {
				var name, create string
				if err := conn.QueryRowContext(ctx,
					"SHOW CREATE TABLE scratch_base AS OF 'HEAD'").Scan(&name, &create); err != nil {
					t.Fatalf("show scratch_base at HEAD: %v", err)
				}
				if !strings.Contains(create, tc.headSchema) {
					t.Errorf("scratch_base at HEAD lacks %s: the merge commit did not carry the peer's key change:\n%s", tc.headSchema, create)
				}
			}
			assertMergeConcluded(t, ctx, conn)
		})
	}
}

// gh8689IgnoredTables are the dolt_ignore'd tables GH#8689 saw re-tracked:
// older releases left them committed (#4356), a peer untracked them (DROP +
// DOLT_ADD('-f') + commit), and an auto-resolve merge commit put them back.
var gh8689IgnoredTables = []string{"leases", "bd_events_journal", "bd_events_seq"}

// trackIgnoredTables commits the given dolt_ignore'd tables on the checked-out
// branch, the pre-#4356 state a peer's untrack has to undo. It guards both
// halves of that state, or a test built on it would pass vacuously: each
// table matches a dolt_ignore pattern, and HEAD tracks it afterwards.
func trackIgnoredTables(t *testing.T, ctx context.Context, conn *sql.Conn, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var patterns int
		if err := conn.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM dolt_ignore WHERE pattern = ? AND ignored", table).Scan(&patterns); err != nil {
			t.Fatalf("read dolt_ignore pattern %s: %v", table, err)
		}
		if patterns != 1 {
			t.Fatalf("setup: %s is not a dolt_ignore'd table (%d pattern rows)", table, patterns)
		}
		mustExecOn(t, ctx, conn, "CALL DOLT_ADD('-f', ?)", table)
	}
	mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-m', 'track ignored tables (pre-#4356 state)')")
	for _, table := range tables {
		if !trackedAtHead(t, ctx, conn, table) {
			t.Fatalf("setup: HEAD does not track %s after DOLT_ADD('-f') + commit", table)
		}
	}
}

// untrackIgnoredTables stages the peer's untrack of the given tables, the
// remedy #4356/#6368 point to: DROP plus DOLT_ADD('-f'). The caller commits.
func untrackIgnoredTables(t *testing.T, ctx context.Context, conn *sql.Conn, tables ...string) {
	t.Helper()
	for _, table := range tables {
		//nolint:gosec // G202: test-local table names.
		mustExecOn(t, ctx, conn, "DROP TABLE "+table)
		mustExecOn(t, ctx, conn, "CALL DOLT_ADD('-f', ?)", table)
	}
}

// seedIgnoredPeerMerge builds the GH#8689 pull: main (clone B) tracks
// gh8689IgnoredTables, and both sides edit a different field of issueID with
// different updated_at values, so the merge is an issues conflict the
// field-level resolver settles. Main sets design (the older edit); the peer
// branch "ignpeer" (clone A) sets priority 1 (the newer edit) and runs
// peerChange before its commit. Leaves main checked out.
func seedIgnoredPeerMerge(t *testing.T, ctx context.Context, conn *sql.Conn, issueID string, peerChange func()) {
	t.Helper()
	mustExecOn(t, ctx, conn,
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES (?, 'X', '', '', '', '', 'open', 3, 'task')",
		issueID)
	mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-Am', 'seed issue')")
	trackIgnoredTables(t, ctx, conn, gh8689IgnoredTables...)
	mustExecOn(t, ctx, conn, "CALL DOLT_BRANCH('ignpeer', 'HEAD')")

	mustExecOn(t, ctx, conn,
		"UPDATE issues SET design = 'edit on B', updated_at = '2026-01-01 00:00:00' WHERE id = ?", issueID)
	mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-Am', 'B: design')")

	mustExecOn(t, ctx, conn, "CALL DOLT_CHECKOUT('ignpeer')")
	mustExecOn(t, ctx, conn,
		"UPDATE issues SET priority = 1, updated_at = '2026-01-02 00:00:00' WHERE id = ?", issueID)
	peerChange()
	mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-Am', 'A: priority + ignored-table change')")
	mustExecOn(t, ctx, conn, "CALL DOLT_CHECKOUT('main')")
}

// assertIgnoredPeerMergeAutoResolved asserts the pull took the conflicted
// auto-resolve path (or the test proves nothing about it) and that issueID
// carries both sides' edits at HEAD.
func assertIgnoredPeerMergeAutoResolved(t *testing.T, ctx context.Context, conn *sql.Conn, issueID string) {
	t.Helper()
	var msg string
	if err := conn.QueryRowContext(ctx,
		"SELECT message FROM dolt_log LIMIT 1").Scan(&msg); err != nil {
		t.Fatalf("read HEAD message: %v", err)
	}
	if !strings.HasPrefix(msg, "auto-resolve merge conflicts") {
		t.Fatalf("HEAD message = %q, want the auto-resolve conclusion: the conflicted path did not run", msg)
	}
	var design string
	var priority int
	if err := conn.QueryRowContext(ctx,
		"SELECT design, priority FROM issues AS OF 'HEAD' WHERE id = ?", issueID).Scan(&design, &priority); err != nil {
		t.Fatalf("read %s at HEAD: %v", issueID, err)
	}
	if design != "edit on B" || priority != 1 {
		t.Errorf("%s at HEAD = (design %q, priority %d), want (%q, 1): the field-level merge lost an edit", issueID, design, priority, "edit on B")
	}
}

// TestEmbeddedMergeAndSettleCommitsPeerUntrackOfIgnoredTables (GH#8689): a
// peer untracked dolt_ignore'd tables this clone still tracks, and the pull
// that brings the drop in auto-resolves a conflict. The concluding merge
// commit must take the drop, as a conflict-free merge does; a plain
// DOLT_ADD skips an ignore-matched name even when HEAD tracks it, so the
// commit kept HEAD's copy and the clone's next push re-tracked the tables on
// the remote.
func TestEmbeddedMergeAndSettleCommitsPeerUntrackOfIgnoredTables(t *testing.T) {
	te := newTestEnv(t, "ignuntrack")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	seedIgnoredPeerMerge(t, ctx, conn, "ign-1", func() {
		untrackIgnoredTables(t, ctx, conn, gh8689IgnoredTables...)
	})

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "ignpeer"); err != nil {
		t.Fatalf("MergeAndSettle: %v", err)
	}

	assertIgnoredPeerMergeAutoResolved(t, ctx, conn, "ign-1")
	for _, table := range gh8689IgnoredTables {
		if trackedAtHead(t, ctx, conn, table) {
			t.Errorf("auto-resolve merge commit still tracks %s, which the merged-in side dropped: the next push re-tracks it on the remote (GH#8689)", table)
		}
	}
	assertMergeConcluded(t, ctx, conn)
}

// leaseHolders lists the lease holders of the given ref ('HEAD', or ""
// for the working set), ordered, so two snapshots compare as strings.
func leaseHolders(t *testing.T, ctx context.Context, conn *sql.Conn, asOf string) string {
	t.Helper()
	q := "SELECT COALESCE(GROUP_CONCAT(holder ORDER BY issue_id SEPARATOR ','), '') FROM leases"
	if asOf != "" {
		q = "SELECT COALESCE(GROUP_CONCAT(holder ORDER BY issue_id SEPARATOR ','), '') FROM leases AS OF '" + asOf + "'"
	}
	var holders string
	if err := conn.QueryRowContext(ctx, q).Scan(&holders); err != nil {
		t.Fatalf("read lease holders (as of %q): %v", asOf, err)
	}
	return holders
}

// TestEmbeddedMergeAndSettleIgnoredTrackedTableShapes (GH#8689) pins what the
// force-staged conclusion commits for a dolt_ignore'd table HEAD tracks,
// beside the auto-resolved issues conflict of
// TestEmbeddedMergeAndSettleCommitsPeerUntrackOfIgnoredTables:
//   - source_rows: the source changed the table's rows instead of dropping
//     it, and the merge commit holds the source's rows, as a conflict-free
//     merge commits them;
//   - local_churn: local uncommitted rows in a tracked ignored table the
//     source did not touch, and rows in a never-tracked ignored table
//     (wisps), stay out of the merge commit while the source's drops of the
//     other two tables land.
func TestEmbeddedMergeAndSettleIgnoredTrackedTableShapes(t *testing.T) {
	t.Run("source_rows", func(t *testing.T) {
		te := newTestEnv(t, "ignrows")
		ctx := t.Context()
		conn := openSettleConn(t, ctx, te)

		seedIgnoredPeerMerge(t, ctx, conn, "ign-2", func() {
			mustExecOn(t, ctx, conn,
				"INSERT INTO leases (issue_id, holder, granted_at, lease_expires_at, heartbeat_at) "+
					"VALUES ('ign-2', 'peer', '2026-01-02 00:00:00', '2026-01-03 00:00:00', '2026-01-02 00:00:00')")
			mustExecOn(t, ctx, conn, "CALL DOLT_ADD('-f', 'leases')")
		})
		if got := leaseHolders(t, ctx, conn, "ignpeer"); got != "peer" {
			t.Fatalf("setup: source leases = %q, want %q committed on the peer branch", got, "peer")
		}

		if err := versioncontrolops.MergeAndSettle(ctx, conn, "ignpeer"); err != nil {
			t.Fatalf("MergeAndSettle: %v", err)
		}

		assertIgnoredPeerMergeAutoResolved(t, ctx, conn, "ign-2")
		if got := leaseHolders(t, ctx, conn, "HEAD"); got != "peer" {
			t.Errorf("leases at HEAD = %q, want the source's rows %q: the merge commit kept HEAD's copy of a tracked ignored table (GH#8689)", got, "peer")
		}
		for _, table := range gh8689IgnoredTables {
			if !trackedAtHead(t, ctx, conn, table) {
				t.Errorf("%s is no longer tracked at HEAD, but neither side dropped it", table)
			}
		}
		assertMergeConcluded(t, ctx, conn)
	})

	t.Run("local_churn", func(t *testing.T) {
		te := newTestEnv(t, "ignchurn")
		ctx := t.Context()
		conn := openSettleConn(t, ctx, te)

		dropped := []string{"bd_events_journal", "bd_events_seq"}
		seedIgnoredPeerMerge(t, ctx, conn, "ign-3", func() {
			untrackIgnoredTables(t, ctx, conn, dropped...)
		})
		before := leaseHolders(t, ctx, conn, "HEAD")
		// Local churn the merge must not publish: a lease row in the tracked
		// ignored table the source left alone, and a never-tracked wisp.
		mustExecOn(t, ctx, conn,
			"INSERT INTO leases (issue_id, holder, granted_at, lease_expires_at, heartbeat_at) "+
				"VALUES ('ign-3', 'local', '2026-01-02 00:00:00', '2026-01-03 00:00:00', '2026-01-02 00:00:00')")
		mustExecOn(t, ctx, conn,
			"INSERT INTO wisps (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) "+
				"VALUES ('ign-wisp-1', 'w', '', '', '', '', 'open', 2, 'task')")
		if trackedAtHead(t, ctx, conn, "wisps") {
			t.Fatal("setup: wisps is tracked at HEAD; the never-tracked case needs it untracked")
		}

		if err := versioncontrolops.MergeAndSettle(ctx, conn, "ignpeer"); err != nil {
			t.Fatalf("MergeAndSettle: %v", err)
		}

		assertIgnoredPeerMergeAutoResolved(t, ctx, conn, "ign-3")
		if got := leaseHolders(t, ctx, conn, "HEAD"); got != before {
			t.Errorf("leases at HEAD = %q, want the pre-merge HEAD copy %q: the merge commit published local churn", got, before)
		}
		if got := leaseHolders(t, ctx, conn, ""); got != "local" {
			t.Errorf("working-set leases = %q, want the uncommitted local row %q kept", got, "local")
		}
		for _, table := range []string{"wisps", "wisp_events", "local_metadata"} {
			if trackedAtHead(t, ctx, conn, table) {
				t.Errorf("never-tracked ignored table %s reached the merge commit", table)
			}
		}
		var wisps int
		if err := conn.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM wisps WHERE id = 'ign-wisp-1'").Scan(&wisps); err != nil {
			t.Fatalf("count working-set wisps: %v", err)
		}
		if wisps != 1 {
			t.Errorf("working-set wisp rows = %d, want the local wisp kept", wisps)
		}
		for _, table := range dropped {
			if trackedAtHead(t, ctx, conn, table) {
				t.Errorf("merge commit still tracks %s, which the merged-in side dropped (GH#8689)", table)
			}
		}
		rows, err := conn.QueryContext(ctx, "SELECT table_name, staged FROM dolt_status ORDER BY table_name")
		if err != nil {
			t.Fatalf("read dolt_status: %v", err)
		}
		var status []string
		for rows.Next() {
			var name string
			var staged bool
			if err := rows.Scan(&name, &staged); err != nil {
				_ = rows.Close()
				t.Fatalf("scan dolt_status: %v", err)
			}
			status = append(status, fmt.Sprintf("%s staged=%v", name, staged))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatalf("iterate dolt_status: %v", err)
		}
		if got := strings.Join(status, "; "); got != "leases staged=false" {
			t.Errorf("dolt_status = [%s], want only the uncommitted local lease change [leases staged=false]", got)
		}
		if mergeOpen(t, ctx, conn) {
			t.Error("merge left open (dolt_merge_status.is_merging = 1) after settlement")
		}
	})
}
