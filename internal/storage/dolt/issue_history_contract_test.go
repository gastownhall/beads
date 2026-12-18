package dolt

import (
	"context"
	"fmt"
	"testing"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// TestIssueHistoryContract runs the IssueHistory contract against the
// server-backed store, through its own accessor.
func TestIssueHistoryContract(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()
	history, err := store.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	kit := newDoltRoleFixtureKit(store, "hist")
	conformance.RunIssueHistory(t, ctx, conformance.IssueHistoryFixture{
		IssuePrefix:  kit.IssuePrefix,
		IssueHistory: history,
		CreateIssue:  kit.CreateIssue,
		CreateWisp:   kit.CreateWisp,
		// Out of band: audit rows at chosen instants, which no role writes.
		Exec: func(ctx context.Context, statements []conformance.SQLStatement) error {
			conn, err := store.db.Conn(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			for _, stmt := range statements {
				if _, err := conn.ExecContext(ctx, stmt.Query, stmt.Args...); err != nil {
					return fmt.Errorf("%s: %w", stmt.Query, err)
				}
			}
			return nil
		},
		// Out of band: one allow-empty commit, so the snapshot case has a
		// committed version of the issue to read.
		Commit: func(ctx context.Context, message string) error {
			_, err := store.db.ExecContext(ctx, "CALL DOLT_COMMIT('-A', '--allow-empty', '-m', ?)", message)
			return err
		},
	})
}

// TestIssueHistorySnapshotsUsesDedicatedLongTimeoutConnection is
// TestHistory_UsesDedicatedLongTimeoutConnection for the role: Snapshots must
// read through withReadTxLongTimeout (a fresh connection parsed from
// store.connStr), never the shared pool and its 10s ReadTimeout (ga-ahnxx).
// Breaking connStr after a successful read must make Snapshots fail; a
// Snapshots that still answers is reading the shared pool. Events is the
// control: it is a point read on the shared pool and keeps answering.
func TestIssueHistorySnapshotsUsesDedicatedLongTimeoutConnection(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx, cancel := testContext(t)
	defer cancel()

	issue := &types.Issue{ID: "ihx-timeout", Title: "v1", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.Commit(ctx, "v1"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	history, err := store.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	snaps, err := history.Snapshots(ctx, issueops.IssueHistoryRequest{IssueID: issue.ID})
	if err != nil || len(snaps) == 0 {
		t.Fatalf("Snapshots before breaking connStr = %d, %v; want at least one", len(snaps), err)
	}

	cfg, err := mysql.ParseDSN(store.connStr)
	if err != nil {
		t.Fatalf("parse connStr: %v", err)
	}
	cfg.Addr = "ihx-long-timeout-test.invalid:3306"
	store.connStr = cfg.FormatDSN()

	if _, err := history.Snapshots(ctx, issueops.IssueHistoryRequest{IssueID: issue.ID}); err == nil {
		t.Fatal("Snapshots succeeded after store.connStr was broken: it reads the shared pool, not withReadTxLongTimeout")
	}
	if _, err := history.Events(ctx, issueops.IssueEventsRequest{IssueID: issue.ID}); err != nil {
		t.Fatalf("Events (shared pool) failed after breaking connStr: %v", err)
	}
}
