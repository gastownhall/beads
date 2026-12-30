package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/testutil"
)

// These tests run the proxied-route pull primitives against a real dolt
// sql-server, the shape the proxied provider's maintenance connection has:
// one pinned session on a server other sessions share. Each fixture is two
// databases on one test server: "local", the database PullInTx runs on, and
// "peer", a clone of a file:// remote local pushed to, standing in for another
// clone of the workspace. Everything stays inside the server's own
// filesystem, so the fixture does not care whether the server is a container
// or a host process.

type pullFixture struct {
	t         *testing.T
	ctx       context.Context
	local     *sql.DB
	peer      *sql.DB
	remoteURL string
}

// newPullFixture creates local, seeds it with seed (statements run on one
// pinned session, then everything committed), pushes it to a file:// remote
// and clones peer from that remote. beads runs the real bd schema migrations
// on local first.
func newPullFixture(t *testing.T, beads bool, seed ...string) *pullFixture {
	t.Helper()
	port := testutil.StartIsolatedDoltContainerHandle(t).Port
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)

	name := fmt.Sprintf("pull_%d", time.Now().UnixNano())
	peerName := name + "_peer"
	root, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%s)/", port))
	if err != nil {
		t.Fatalf("open server: %v", err)
	}
	defer root.Close()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}

	open := func(db string) *sql.DB {
		h, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%s)/%s?parseTime=true&multiStatements=true", port, db))
		if err != nil {
			t.Fatalf("open %s: %v", db, err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	f := &pullFixture{t: t, ctx: ctx, local: open(name)}

	conn := f.conn(f.local)
	if beads {
		if _, err := schema.MigrateUp(ctx, conn); err != nil {
			t.Fatalf("MigrateUp: %v", err)
		}
	}
	f.exec(conn, seed...)
	f.commitAll(conn, "seed")
	_ = conn.Close()

	f.remoteURL = "file://" + filepath.Join(t.TempDir(), "remote")
	f.exec(f.local,
		fmt.Sprintf("CALL DOLT_REMOTE('add', 'origin', '%s')", f.remoteURL),
		"CALL DOLT_PUSH('origin', 'main')",
		fmt.Sprintf("CALL DOLT_CLONE('%s', '%s')", f.remoteURL, peerName),
	)
	f.peer = open(peerName)
	return f
}

func (f *pullFixture) exec(db DBConn, queries ...string) {
	f.t.Helper()
	for _, q := range queries {
		if _, err := db.ExecContext(f.ctx, q); err != nil {
			f.t.Fatalf("%s: %v", q, err)
		}
	}
}

func (f *pullFixture) commitAll(db DBConn, msg string) {
	f.t.Helper()
	if err := schema.DrainCall(f.ctx, db, "CALL DOLT_COMMIT('-Am', ?)", msg); err != nil && !issueops.IsNothingToCommitError(err) {
		f.t.Fatalf("commit %q: %v", msg, err)
	}
}

// peerPush commits queries on peer and pushes them to the remote.
func (f *pullFixture) peerPush(msg string, queries ...string) {
	f.t.Helper()
	f.exec(f.peer, queries...)
	f.commitAll(f.peer, msg)
	f.exec(f.peer, "CALL DOLT_PUSH('origin', 'main')")
}

func (f *pullFixture) conn(db *sql.DB) *sql.Conn {
	f.t.Helper()
	c, err := db.Conn(f.ctx)
	if err != nil {
		f.t.Fatalf("pin connection: %v", err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	return c
}

func (f *pullFixture) head(db DBConn) string {
	f.t.Helper()
	h, err := BranchHash(f.ctx, db, "main")
	if err != nil || h == "" {
		f.t.Fatalf("BranchHash(main) = (%q, %v)", h, err)
	}
	return h
}

func (f *pullFixture) count(db DBConn, query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := db.QueryRowContext(f.ctx, query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *pullFixture) value(db DBConn, query string, args ...any) string {
	f.t.Helper()
	var v string
	if err := db.QueryRowContext(f.ctx, query, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return v
}

// status returns local's dolt_status as sorted "table:staged" entries.
func (f *pullFixture) status() []string {
	f.t.Helper()
	rows, err := f.local.QueryContext(f.ctx, "SELECT table_name, staged FROM dolt_status")
	if err != nil {
		f.t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		var staged bool
		if err := rows.Scan(&name, &staged); err != nil {
			f.t.Fatalf("scan dolt_status: %v", err)
		}
		out = append(out, fmt.Sprintf("%s:%v", name, staged))
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read dolt_status: %v", err)
	}
	sort.Strings(out)
	return out
}

// wantFlagsReset checks PullInTx left the pinned session's flags at 0: the
// session goes back to the provider's pool.
func (f *pullFixture) wantFlagsReset(conn *sql.Conn) {
	f.t.Helper()
	for _, v := range []string{"@@dolt_allow_commit_conflicts", "@@dolt_force_transaction_commit"} {
		if got := f.value(conn, "SELECT "+v); got != "0" {
			f.t.Errorf("%s on the pinned session after PullInTx = %s, want 0", v, got)
		}
	}
}

func (f *pullFixture) pull(conn *sql.Conn) (MergeReport, error) {
	return PullInTx(f.ctx, conn, PullParams{Remote: "origin", Branch: "main"})
}

var simpleSeed = []string{
	"CREATE TABLE t (id INT PRIMARY KEY, v VARCHAR(64))",
	"CREATE TABLE config (`key` VARCHAR(255) PRIMARY KEY, value TEXT)",
	"INSERT INTO t VALUES (1, 'base')",
	"INSERT INTO config VALUES ('mode', 'base')",
}

// A peer's commit fast-forwards local; the merge row says so, the
// post-condition verifies, and a repeated pull is a quiet no-op.
func TestPullInTxFastForwardDolt(t *testing.T) {
	f := newPullFixture(t, false, simpleSeed...)
	f.peerPush("peer row", "INSERT INTO t VALUES (2, 'peer')")
	peerHead := f.head(f.peer)

	conn := f.conn(f.local)
	preHead := f.head(conn)
	var sawRef string
	var refVersionOK bool
	report, err := PullInTx(f.ctx, conn, PullParams{
		Remote: "origin", Branch: "main",
		BeforeMerge: func(ctx context.Context, tx *sql.Tx, ref string) error {
			sawRef = ref
			// The tracking ref is readable AS OF inside the tx; this
			// fixture has no schema_migrations, which is "unknown".
			_, ok, err := schema.MigrationVersionAt(ctx, tx, ref)
			refVersionOK = ok
			return err
		},
	})
	if err != nil {
		t.Fatalf("PullInTx: %v", err)
	}
	if sawRef != "remotes/origin/main" || refVersionOK {
		t.Errorf("BeforeMerge saw ref %q with version ok=%v, want remotes/origin/main and ok=false", sawRef, refVersionOK)
	}
	if !report.Reported || !report.Merged || !report.FastForward {
		t.Errorf("report = %+v, want a merged fast-forward", report)
	}
	if got := f.head(f.local); got != peerHead {
		t.Errorf("local head = %s, want the peer's %s (a fast-forward)", got, peerHead)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM t WHERE id = 2"); n != 1 {
		t.Errorf("peer row on local: %d, want 1", n)
	}
	if err := VerifyPullLanded(f.ctx, conn, "origin", "main", "", preHead); err != nil {
		t.Errorf("VerifyPullLanded after a merged pull = %v", err)
	}
	f.wantFlagsReset(conn)

	// Control: nothing to merge still succeeds, reports no merge, and the
	// post-condition (which now takes the refresh path) still verifies.
	again, err := f.pull(conn)
	if err != nil {
		t.Fatalf("repeated PullInTx: %v", err)
	}
	if again.Merged {
		t.Errorf("repeated pull report = %+v, want no merge", again)
	}
	if err := VerifyPullLanded(f.ctx, conn, "origin", "main", "", f.head(conn)); err != nil {
		t.Errorf("VerifyPullLanded after a no-op pull = %v", err)
	}
	if st := f.status(); len(st) != 0 {
		t.Errorf("dolt_status after the pulls = %v, want clean", st)
	}
}

// Diverged histories merge three-way into a merge commit, inside the tx.
func TestPullInTxThreeWayMergeDolt(t *testing.T) {
	f := newPullFixture(t, false, simpleSeed...)
	f.peerPush("peer row", "INSERT INTO t VALUES (2, 'peer')")
	f.exec(f.local, "INSERT INTO t VALUES (3, 'local')")
	f.commitAll(f.local, "local row")

	conn := f.conn(f.local)
	preHead := f.head(conn)
	report, err := f.pull(conn)
	if err != nil {
		t.Fatalf("PullInTx: %v", err)
	}
	if !report.Merged || report.FastForward {
		t.Errorf("report = %+v, want a merged three-way merge", report)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM t WHERE id IN (2, 3)"); n != 2 {
		t.Errorf("rows of both sides on local: %d, want 2", n)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('main')"); n != 2 {
		t.Errorf("local head has %d parents, want a two-parent merge commit", n)
	}
	if st := f.status(); len(st) != 0 {
		t.Errorf("dolt_status after the merge = %v, want clean (the merge is committed)", st)
	}
	if err := VerifyPullLanded(f.ctx, conn, "origin", "main", "", preHead); err != nil {
		t.Errorf("VerifyPullLanded after a three-way merge = %v", err)
	}
	f.wantFlagsReset(conn)
}

// A conflict the resolver declines (a non-memory config key changed both
// ways) rolls the whole pull back: on the shared server no other session ever
// sees the conflicted merge, the working set is as it was, and another
// session's write, SQL-committed but not Dolt-committed before the attempt,
// survives. After the attempt that session can still commit: nothing is
// wedged.
//
// The other session writes BEFORE the pull's transaction opens, not during
// it: a write committed while the transaction is open makes Dolt fail the
// pull's own commit with a serialization error, which would hide a pull that
// wrongly committed its conflicted merge instead of rolling it back.
func TestPullInTxDeclinedConflictRollsBackDolt(t *testing.T) {
	f := newPullFixture(t, false, simpleSeed...)
	f.peerPush("peer mode", "UPDATE config SET value = 'peer' WHERE `key` = 'mode'")
	f.exec(f.local, "UPDATE config SET value = 'local' WHERE `key` = 'mode'")
	f.commitAll(f.local, "local mode")
	headBefore := f.head(f.local)

	conn := f.conn(f.local)
	other := f.conn(f.local)
	// Another client's autocommit write, pending in the shared working set.
	f.exec(other, "INSERT INTO t VALUES (500, 'other client')")
	_, err := f.pull(conn)
	var mce *MergeConflictsError
	if !errors.As(err, &mce) {
		t.Fatalf("PullInTx error = %v, want *MergeConflictsError", err)
	}
	if len(mce.Conflicts) != 1 || mce.Conflicts[0].Field != "config" {
		t.Errorf("conflicts = %+v, want the config table", mce.Conflicts)
	}

	if n := f.count(f.local, "SELECT COUNT(*) FROM dolt_conflicts"); n != 0 {
		t.Errorf("dolt_conflicts after the rollback has %d tables, want none", n)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM dolt_merge_status WHERE is_merging"); n != 0 {
		t.Errorf("a merge is open after the rollback")
	}
	if got := strings.Join(f.status(), ","); got != "t:false" {
		t.Errorf("dolt_status after the rollback = %q, want only the other session's unstaged write (t:false)", got)
	}
	if got := f.head(f.local); got != headBefore {
		t.Errorf("local head moved to %s, want %s", got, headBefore)
	}
	if got := f.value(f.local, "SELECT value FROM config WHERE `key` = 'mode'"); got != "local" {
		t.Errorf("config mode = %q, want the local value", got)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM t WHERE id = 500"); n != 1 {
		t.Errorf("the other session's write is gone after the rollback")
	}
	f.wantFlagsReset(conn)

	// After the attempt another session writes and Dolt-commits normally.
	f.exec(other, "INSERT INTO t VALUES (501, 'after')")
	f.commitAll(other, "after the declined pull")
	if st := f.status(); len(st) != 0 {
		t.Errorf("dolt_status after the other session's commit = %v, want clean", st)
	}
}

// insertIssueSQL inserts an open task with the real bd schema.
func insertIssueSQL(id string) string {
	return fmt.Sprintf("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type, created_at, updated_at) "+
		"VALUES ('%s', '%s', '', '', '', '', 'open', 2, 'task', NOW(6), NOW(6))", id, id)
}

// One clone deletes an issue while the other labels it: the merge carries an
// FK violation, which the in-tx cascade repair applies and concludes.
func TestPullInTxRepairsFKCascadeDolt(t *testing.T) {
	f := newPullFixture(t, true, insertIssueSQL("pt-z"))
	f.peerPush("peer deletes z", "DELETE FROM issues WHERE id = 'pt-z'")
	f.exec(f.local, "INSERT INTO labels (issue_id, label) VALUES ('pt-z', 'keep')")
	f.commitAll(f.local, "local labels z")

	conn := f.conn(f.local)
	if _, err := f.pull(conn); err != nil {
		t.Fatalf("PullInTx: %v", err)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM issues WHERE id = 'pt-z'"); n != 0 {
		t.Errorf("deleted issue is back after the merge")
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM labels WHERE issue_id = 'pt-z'"); n != 0 {
		t.Errorf("the dangling label survived the cascade repair")
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM dolt_constraint_violations"); n != 0 {
		t.Errorf("constraint violations remain after the repair")
	}
	if got := f.value(f.local, "SELECT message FROM dolt_log LIMIT 1"); got != fkRepairCommitMsg {
		t.Errorf("head commit message = %q, want the FK repair conclusion", got)
	}
	if st := f.status(); len(st) != 0 {
		t.Errorf("dolt_status after the repaired merge = %v, want clean", st)
	}
	f.wantFlagsReset(conn)
}

func isBlockedOn(f *pullFixture, id string) bool {
	f.t.Helper()
	return f.count(f.local, "SELECT is_blocked FROM issues WHERE id = ?", id) != 0
}

// The bd-6dnrw.3 merge hazard end to end: the peer closes blocker X while
// local adds "Y depends on X" and, seeing X open, writes Y.is_blocked=1. The
// merge combines both; only the post-pull recompute brings Y back to 0. Its
// commit stages issues alone, so another client's pending config write stays
// out of it.
func TestRecomputeBlockedAfterPullOnConnDolt(t *testing.T) {
	f := newPullFixture(t, true, insertIssueSQL("pt-x"), insertIssueSQL("pt-y"))
	f.peerPush("peer closes x", "UPDATE issues SET status = 'closed', closed_at = NOW(6), updated_at = NOW(6) WHERE id = 'pt-x'")
	f.exec(f.local,
		fmt.Sprintf("INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_by) VALUES ('%s', 'pt-y', 'pt-x', 'blocks', 'local')",
			depid.New("pt-y", "pt-x")),
		"UPDATE issues SET is_blocked = 1 WHERE id = 'pt-y'",
	)
	f.commitAll(f.local, "local: y depends on x")

	conn := f.conn(f.local)
	preHead := f.head(conn)
	report, err := f.pull(conn)
	if err != nil {
		t.Fatalf("PullInTx: %v", err)
	}
	if !report.Merged || report.FastForward {
		t.Fatalf("report = %+v, want a three-way merge", report)
	}
	if v, ok, err := schema.MigrationVersionAt(f.ctx, conn, "remotes/origin/main"); err != nil || !ok || v != schema.LatestVersion() {
		t.Errorf("MigrationVersionAt(remotes/origin/main) = (%d, %v, %v), want (%d, true, nil)", v, ok, err, schema.LatestVersion())
	}
	if !isBlockedOn(f, "pt-y") {
		t.Fatal("control: pt-y must still read blocked before the recompute (that staleness is the hazard)")
	}

	// Another client's SQL-committed, not Dolt-committed write.
	f.exec(f.conn(f.local), "INSERT INTO config (`key`, value) VALUES ('other.client', 'pending')")

	if err := RecomputeBlockedAfterPullOnConn(f.ctx, conn, preHead, testAuthor); err != nil {
		t.Fatalf("RecomputeBlockedAfterPullOnConn: %v", err)
	}
	if isBlockedOn(f, "pt-y") {
		t.Error("pt-y is_blocked=1 after the post-pull recompute though its only blocker is closed")
	}
	if got := f.value(f.local, "SELECT message FROM dolt_log LIMIT 1"); got != PullRecomputeCommitMsg {
		t.Errorf("head commit message = %q, want %q", got, PullRecomputeCommitMsg)
	}
	if n := f.count(f.local, "SELECT COUNT(*) FROM issues AS OF 'HEAD' WHERE id = 'pt-y' AND is_blocked = 0"); n != 1 {
		t.Error("the recomputed flag is not in the recompute commit")
	}
	if got := strings.Join(f.status(), ","); got != "config:false" {
		t.Errorf("dolt_status after the recompute commit = %q, want only the other client's config write (config:false)", got)
	}
}
