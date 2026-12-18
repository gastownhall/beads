//go:build cgo

package embeddeddolt_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// TestIssueHistoryContract runs the IssueHistory contract against the
// embedded store, through its own accessor.
func TestIssueHistoryContract(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "hist")
	history, err := te.store.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	kit := newEmbeddedRoleFixtureKit(te, "hist")
	conformance.RunIssueHistory(t, t.Context(), conformance.IssueHistoryFixture{
		IssuePrefix:  kit.IssuePrefix,
		IssueHistory: history,
		CreateIssue:  kit.CreateIssue,
		CreateWisp:   kit.CreateWisp,
		// Out of band: audit rows at chosen instants, which no role writes.
		Exec: func(ctx context.Context, statements []conformance.SQLStatement) error {
			db, cleanup, err := embeddeddolt.OpenSQL(ctx, te.dataDir, te.database, "main")
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()
			conn, err := db.Conn(ctx)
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
		// Out of band: one allow-empty commit on its own handle, as Exec.
		Commit: func(ctx context.Context, message string) error {
			db, cleanup, err := embeddeddolt.OpenSQL(ctx, te.dataDir, te.database, "main")
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()
			_, err = db.ExecContext(ctx, "CALL DOLT_COMMIT('-A', '--allow-empty', '-m', ?)", message)
			return err
		},
	})
}
