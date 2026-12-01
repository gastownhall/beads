package issueops

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

func TestBlockedFilterCarriesExactIDsWithoutAliasing(t *testing.T) {
	ids := []string{"bd-1", "bd-2"}
	filter := BlockedFilter(publicops.BlockedRequest{IDs: ids})
	if len(filter.IDs) != len(ids) || filter.IDs[0] != ids[0] || filter.IDs[1] != ids[1] {
		t.Fatalf("filter IDs = %v, want %v", filter.IDs, ids)
	}
	filter.IDs[0] = "changed"
	if ids[0] != "bd-1" {
		t.Fatalf("filter IDs alias request IDs: got %v", ids)
	}
}

func TestGetBlockedIssuesInTxScopesCandidateScanToIDs(t *testing.T) {
	ids := []string{"bd-1", "bd-2"}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	for _, table := range []string{"issues", "wisps"} {
		mock.ExpectQuery(blockedCandidateScanPattern(table, len(ids))).
			WithArgs(ids[0], ids[1]).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	got, err := GetBlockedIssuesInTx(context.Background(), db, types.WorkFilter{IDs: ids})
	if err != nil {
		t.Fatalf("GetBlockedIssuesInTx: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("blocked rows = %v, want none", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestGetBlockedIssuesInTxChunksLargeIDScopes(t *testing.T) {
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = fmt.Sprintf("bd-%d", i)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	for _, table := range []string{"issues", "wisps"} {
		for _, batch := range [][]string{ids[:200], ids[200:]} {
			args := make([]driver.Value, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			mock.ExpectQuery(blockedCandidateScanPattern(table, len(batch))).
				WithArgs(args...).
				WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
	}
	if _, err := GetBlockedIssuesInTx(context.Background(), db, types.WorkFilter{IDs: ids}); err != nil {
		t.Fatalf("GetBlockedIssuesInTx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func blockedCandidateScanPattern(table string, idCount int) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", idCount), ",")
	placeholders = strings.ReplaceAll(placeholders, "?", `\?`)
	return fmt.Sprintf(`(?s)SELECT id FROM %s\s+WHERE is_blocked = 1 AND status <> 'closed' AND status <> 'pinned' AND id IN \(%s\)`, table, placeholders)
}
