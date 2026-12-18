package dolt

import (
	"context"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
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
	})
}
