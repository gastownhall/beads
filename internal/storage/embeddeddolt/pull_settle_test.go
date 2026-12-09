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
// commit (what `bd dolt push` sends) and the local working set agree. The
// peer also untracks the dolt_ignore'd tables GH#8689 is about: the
// --strategy conclusion must carry that drop too.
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
	seedIgnoredTrackedTables(t, ctx, conn, gh8689Tables...)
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
	untrackIgnoredTables(t, ctx, conn, gh8689Tables...)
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
	if tracked := headTrackedTables(t, ctx, conn, gh8689Tables...); len(tracked) != 0 {
		t.Errorf("--strategy merge commit still tracks %v, which the merged-in side untracked: this clone's next push re-tracks them on the remote (GH#8689)", tracked)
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
// the drop. The peer also untracks the dolt_ignore'd tables GH#8689 is
// about: the FK-repair conclusion must carry that drop like every other.
func TestEmbeddedMergeAndSettleFKRepairKeepsCleanMergedTables(t *testing.T) {
	te := newTestEnv(t, "fkridealong")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	seedIgnoredTrackedTables(t, ctx, conn, gh8689Tables...)
	tc := embeddedFKCascadeCases[1] // labels — any synced child table works
	peerBranch := seedEmbeddedFKCascadeDivergence(t, ctx, conn, tc)
	// The peer's ride-alongs: the untrack of the ignored tables and a
	// metadata row the merge integrates cleanly beside the violating label.
	if _, err := conn.ExecContext(ctx, "CALL DOLT_CHECKOUT(?)", peerBranch); err != nil {
		t.Fatalf("checkout peer: %v", err)
	}
	untrackIgnoredTables(t, ctx, conn, gh8689Tables...)
	for _, step := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO metadata (`key`, value) VALUES ('fk_ride_along', 'peer')", nil},
		{"CALL DOLT_COMMIT('-Am', 'peer metadata ride-along')", nil},
		{"CALL DOLT_CHECKOUT('main')", nil},
	} {
		if _, err := conn.ExecContext(ctx, step.query, step.args...); err != nil {
			t.Fatalf("%s: %v", step.query, err)
		}
	}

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
	if tracked := headTrackedTables(t, ctx, conn, gh8689Tables...); len(tracked) != 0 {
		t.Errorf("FK-repair merge commit still tracks %v, which the merged-in side untracked: this clone's next push re-tracks them on the remote (GH#8689)", tracked)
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

// gh8689Tables are the dolt_ignore'd tables the reporter of GH#8689 still
// tracked (the state older releases left behind, #4356): a peer's untrack of
// them must survive every conclusion path of a conflicted pull, or this
// clone's next push puts them back on the shared remote. The report's own
// names (leases, bd_events_journal, bd_events_seq) all exist in a fresh
// store — leases as a synced table, the events tables untracked by ignored
// migration 0022 — so the repro stands in scratch names with the exact
// tracked-and-ignored shape the legacy state had.
var gh8689Tables = []string{"repro_leases", "repro_bd_events_journal", "repro_bd_events_seq"}

// seedIgnoredTrackedTables creates tables, stages each with DOLT_ADD('-f', …)
// — a plain add of an ignore-matched name is a silent no-op, which is the
// whole premise of GH#8689 — and commits them tracked at HEAD, then commits
// dolt_ignore patterns matching them. Each table ends with the one row
// (id=1, v='a'). The caller is left on its starting branch with a clean
// working set.
func seedIgnoredTrackedTables(t *testing.T, ctx context.Context, conn *sql.Conn, tables ...string) {
	t.Helper()
	for _, table := range tables {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(
			"CREATE TABLE %s (id INT PRIMARY KEY, v VARCHAR(64))", table)); err != nil {
			t.Fatalf("create %s: %v", table, err)
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 'a')", table)); err != nil {
			t.Fatalf("seed %s row: %v", table, err)
		}
		if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('-f', ?)", table); err != nil {
			t.Fatalf("force-stage %s: %v", table, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-m', 'seed ignored-but-tracked tables')"); err != nil {
		t.Fatalf("commit tracked ignored tables: %v", err)
	}
	for _, table := range tables {
		if _, err := conn.ExecContext(ctx, "INSERT INTO dolt_ignore VALUES (?, true)", table); err != nil {
			t.Fatalf("ignore %s: %v", table, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'ignore the tracked tables')"); err != nil {
		t.Fatalf("commit ignore patterns: %v", err)
	}
	if tracked := headTrackedTables(t, ctx, conn, tables...); len(tracked) != len(tables) {
		t.Fatalf("setup: HEAD tracks %v of %v after the seed commits", tracked, tables)
	}
}

// untrackIgnoredTables drops tables on the checked-out branch and commits the
// drop with a forced stage — the reporter's remedy (GH#8689 step 1), and what
// a peer clone does before this clone's pull must carry the drop.
func untrackIgnoredTables(t *testing.T, ctx context.Context, conn *sql.Conn, tables ...string) {
	t.Helper()
	for _, table := range tables {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("DROP TABLE %s", table)); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
		if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('-f', ?)", table); err != nil {
			t.Fatalf("force-stage the %s drop: %v", table, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-m', 'untrack ignored tables')"); err != nil {
		t.Fatalf("commit the untrack: %v", err)
	}
}

// headTrackedTables returns the subset of tables tracked at HEAD. SHOW TABLES
// takes no bind argument for its LIKE pattern, and the names are the
// constants above.
func headTrackedTables(t *testing.T, ctx context.Context, conn *sql.Conn, tables ...string) []string {
	t.Helper()
	var tracked []string
	for _, table := range tables {
		rows, err := conn.QueryContext(ctx, fmt.Sprintf("SHOW TABLES AS OF 'HEAD' LIKE '%s'", table))
		if err != nil {
			t.Fatalf("list HEAD tables like %s: %v", table, err)
		}
		if rows.Next() {
			tracked = append(tracked, table)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatalf("read HEAD tables like %s: %v", table, err)
		}
	}
	return tracked
}

// TestEmbeddedMergeAndSettleCommitsPeerUntrackOfIgnoredTables (GH#8689): a
// peer's untrack of dolt_ignore'd tables reaches a clone that still tracks
// them beside an auto-resolvable conflict, the reporter's exact shape. The
// conflict routes the pull through CommitResolvedConflicts, whose
// stageMergeResult staged its selection with a plain DOLT_ADD: a silent
// no-op on an ignore-matched name, so the auto-resolve merge commit kept
// HEAD's copy of every dropped table and this clone's next push re-tracked
// them on the remote. The conclusion must carry the drop: HEAD tracks none
// of the three tables, issue X carries both sides' edits, and nothing is
// left uncommitted.
func TestEmbeddedMergeAndSettleCommitsPeerUntrackOfIgnoredTables(t *testing.T) {
	te := newTestEnv(t, "iguntrack")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) VALUES ('igu-1', 'X', '', '', '', '', 'open', 2, 'task')")
	exec("CALL DOLT_COMMIT('-Am', 'seed issue')")
	seedIgnoredTrackedTables(t, ctx, conn, gh8689Tables...)
	exec("CALL DOLT_BRANCH('igupeer', 'HEAD')")
	// main (clone B) edits one field of X with the later updated_at.
	exec("UPDATE issues SET priority = 3, updated_at = '2026-01-02 00:00:00' WHERE id = 'igu-1'")
	exec("CALL DOLT_COMMIT('-Am', 'main raises priority')")
	exec("CALL DOLT_CHECKOUT('igupeer')")
	// The peer (clone A) edits a different field of X with the earlier
	// updated_at and untracks the ignored tables.
	exec("UPDATE issues SET design = 'peer design', updated_at = '2026-01-01 00:00:00' WHERE id = 'igu-1'")
	exec("CALL DOLT_ADD('issues')")
	untrackIgnoredTables(t, ctx, conn, gh8689Tables...)
	exec("CALL DOLT_CHECKOUT('main')")

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "igupeer"); err != nil {
		t.Fatalf("MergeAndSettle: %v", err)
	}

	var msg string
	if err := conn.QueryRowContext(ctx,
		"SELECT message FROM dolt_log ORDER BY date DESC LIMIT 1").Scan(&msg); err != nil {
		t.Fatalf("read HEAD message: %v", err)
	}
	if !strings.HasPrefix(msg, "auto-resolve merge conflicts") {
		t.Fatalf("HEAD message = %q, want the auto-resolve conclusion: the conflicted path did not run", msg)
	}
	if tracked := headTrackedTables(t, ctx, conn, gh8689Tables...); len(tracked) != 0 {
		t.Errorf("auto-resolve merge commit still tracks %v, which the merged-in side untracked: this clone's next push re-tracks them on the remote (GH#8689)", tracked)
	}
	var priority int
	var design string
	if err := conn.QueryRowContext(ctx,
		"SELECT priority, design FROM issues AS OF 'HEAD' WHERE id = 'igu-1'").Scan(&priority, &design); err != nil {
		t.Fatalf("read merged issue: %v", err)
	}
	if priority != 3 || design != "peer design" {
		t.Errorf("merged issue = (priority %d, design %q), want (3, %q): the field-level merge lost a side's edit", priority, design, "peer design")
	}
	assertMergeConcluded(t, ctx, conn)
}

// TestEmbeddedMergeAndSettleCommitsPeerRowChangesOfIgnoredTable (GH#8689):
// the row-level shape. A merge source that changed rows of a dolt_ignore'd
// table HEAD tracks — instead of dropping it — must see those rows in the
// merge commit: a conflict-free merge commits them, so the auto-resolve
// conclusion must too. A plain DOLT_ADD skipped the ignore-matched table and
// recorded HEAD's rows while the working set kept the merged ones.
func TestEmbeddedMergeAndSettleCommitsPeerRowChangesOfIgnoredTable(t *testing.T) {
	te := newTestEnv(t, "igrows")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	seedIgnoredTrackedTables(t, ctx, conn, gh8689Tables[0])
	exec("CALL DOLT_BRANCH('igrpeer', 'HEAD')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'aaa')")
	exec("CALL DOLT_COMMIT('-Am', 'main metadata aaa')")
	exec("CALL DOLT_CHECKOUT('igrpeer')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'bbb')")
	exec("UPDATE repro_leases SET v = 'peer edit' WHERE id = 1")
	exec("CALL DOLT_ADD('-f', 'repro_leases')")
	exec("CALL DOLT_ADD('metadata')")
	exec("CALL DOLT_COMMIT('-m', 'peer metadata bbb + repro_leases edit')")
	exec("CALL DOLT_CHECKOUT('main')")

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "igrpeer"); err != nil {
		t.Fatalf("MergeAndSettle: %v", err)
	}

	var value string
	if err := conn.QueryRowContext(ctx,
		"SELECT value FROM metadata AS OF 'HEAD' WHERE `key` = 'dolt_auto_push_commit'").Scan(&value); err != nil {
		t.Fatalf("read resolved metadata: %v", err)
	}
	if value != "bbb" {
		t.Errorf("metadata value = %q, want %q (theirs)", value, "bbb")
	}
	var headV, workingV string
	if err := conn.QueryRowContext(ctx, "SELECT v FROM repro_leases AS OF 'HEAD' WHERE id = 1").Scan(&headV); err != nil {
		t.Fatalf("read HEAD repro_leases row: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT v FROM repro_leases WHERE id = 1").Scan(&workingV); err != nil {
		t.Fatalf("read working-set repro_leases row: %v", err)
	}
	if headV != "peer edit" {
		t.Errorf("HEAD repro_leases row = %q, want %q: the merge commit did not carry the peer's row change to the tracked ignored table (GH#8689)", headV, "peer edit")
	}
	if workingV != headV {
		t.Errorf("working-set repro_leases row %q != HEAD row %q: local reads diverge from what a push sends", workingV, headV)
	}
	assertMergeConcluded(t, ctx, conn)
}

// TestEmbeddedMergeAndSettleKeepsLocalIgnoredTableWorkingChanges (GH#8689):
// the safety invariant of the force-staged conclusion. -f applies only to
// tables the selection proved are merge output (unstaged AND different
// between HEAD and the merge source), so a tracked dolt_ignore'd table with
// local uncommitted churn the source did not change is never selected: HEAD
// keeps its committed copy, the local change stays uncommitted in the
// working set, and a never-tracked ignored table (wisps) still never reaches
// HEAD.
func TestEmbeddedMergeAndSettleKeepsLocalIgnoredTableWorkingChanges(t *testing.T) {
	te := newTestEnv(t, "iglocal")
	ctx := t.Context()
	conn := openSettleConn(t, ctx, te)

	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	seedIgnoredTrackedTables(t, ctx, conn, gh8689Tables[0])
	exec("CALL DOLT_BRANCH('iglpeer', 'HEAD')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'aaa')")
	exec("CALL DOLT_COMMIT('-Am', 'main metadata aaa')")
	exec("CALL DOLT_CHECKOUT('iglpeer')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'bbb')")
	exec("CALL DOLT_COMMIT('-Am', 'peer metadata bbb')")
	exec("CALL DOLT_CHECKOUT('main')")

	// The local uncommitted work the merge must neither touch nor commit:
	// a row change to the tracked ignored table the source did not change,
	// and a wisp row (never-tracked, dolt_ignore'd since migration 0019).
	exec("UPDATE repro_leases SET v = 'local uncommitted' WHERE id = 1")
	exec("INSERT INTO wisps (id, title) VALUES ('igl-wisp', 'local wisp')")

	if err := versioncontrolops.MergeAndSettle(ctx, conn, "iglpeer"); err != nil {
		t.Fatalf("MergeAndSettle: %v", err)
	}

	var msg string
	if err := conn.QueryRowContext(ctx,
		"SELECT message FROM dolt_log ORDER BY date DESC LIMIT 1").Scan(&msg); err != nil {
		t.Fatalf("read HEAD message: %v", err)
	}
	if !strings.HasPrefix(msg, "auto-resolve merge conflicts") {
		t.Fatalf("HEAD message = %q, want the auto-resolve conclusion: the conflicted path did not run", msg)
	}
	if tracked := headTrackedTables(t, ctx, conn, "wisps"); len(tracked) != 0 {
		t.Errorf("never-tracked ignored table %v exists at HEAD after the merge conclusion", tracked)
	}
	var headV, workingV string
	if err := conn.QueryRowContext(ctx, "SELECT v FROM repro_leases AS OF 'HEAD' WHERE id = 1").Scan(&headV); err != nil {
		t.Fatalf("read HEAD repro_leases row: %v", err)
	}
	if headV != "a" {
		t.Errorf("HEAD repro_leases row = %q, want the pre-merge committed %q: the conclusion committed local churn the merge source did not change", headV, "a")
	}
	if err := conn.QueryRowContext(ctx, "SELECT v FROM repro_leases WHERE id = 1").Scan(&workingV); err != nil {
		t.Fatalf("read working-set repro_leases row: %v", err)
	}
	if workingV != "local uncommitted" {
		t.Errorf("working-set repro_leases row = %q, want the preserved local edit %q", workingV, "local uncommitted")
	}
	var wisps int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM wisps WHERE id = 'igl-wisp'").Scan(&wisps); err != nil {
		t.Fatalf("count local wisp: %v", err)
	}
	if wisps != 1 {
		t.Errorf("local wisp row count = %d, want 1: the merge conclusion must not drop local wisp state", wisps)
	}
	var parents int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('HEAD')").Scan(&parents); err != nil {
		t.Fatalf("count HEAD parents: %v", err)
	}
	if parents != 2 {
		t.Errorf("HEAD (a concluded merge) has %d parent(s), want 2", parents)
	}
	if mergeOpen(t, ctx, conn) {
		t.Error("merge left open (dolt_merge_status.is_merging = 1) after settlement")
	}
}
