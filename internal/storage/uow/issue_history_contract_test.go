package uow

import (
	"context"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// TestIssueHistoryContract runs the IssueHistory contract against the
// unit-of-work provider, through its own capability accessor.
func TestIssueHistoryContract(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "hist")
	source, ok := provider.(IssueHistorySource)
	if !ok {
		t.Fatalf("provider %T does not offer the IssueHistory accessor", provider)
	}
	history, err := source.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	kit := newUOWRoleFixtureKit(provider, "hist")
	conformance.RunIssueHistory(t, ctx, conformance.IssueHistoryFixture{
		IssuePrefix:  kit.IssuePrefix,
		IssueHistory: history,
		CreateIssue:  kit.CreateIssue,
		CreateWisp:   kit.CreateWisp,
		// Out of band, inside ONE committing unit of work: audit rows at chosen
		// instants, which no role writes.
		Exec: func(ctx context.Context, statements []conformance.SQLStatement) error {
			return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
				for _, stmt := range statements {
					if _, err := uw.RawSQLUseCase().Exec(ctx, stmt.Query, stmt.Args...); err != nil {
						return "", fmt.Errorf("%s: %w", stmt.Query, err)
					}
				}
				return "seed audit rows", nil
			})
		},
	})
}
