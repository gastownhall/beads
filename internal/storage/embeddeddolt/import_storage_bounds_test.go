//go:build cgo

// Contributed by gascity from bd-enterprise (internal/storage/embeddeddolt/import_storage_bounds_test.go@b5794e35)
// to OSS beads under the MIT license.
package embeddeddolt_test

import (
	"errors"
	"strings"
	"testing"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestDoltImportStorageBoundsMatchTheSchema pins DoltImportStorageBounds to
// the widths the migrated Dolt schema actually has, read from
// information_schema: a migration that widened (or narrowed) one of these
// columns without moving the bound would either refuse rows the schema now
// stores or let the column refuse them mid-transaction as a 500 again.
func TestDoltImportStorageBoundsMatchTheSchema(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "isb")
	kit := newEmbeddedRoleFixtureKit(te, "isb")
	ctx := t.Context()
	bounds := storageissueops.DoltImportStorageBounds
	for _, col := range []struct {
		table, column, measure string
		want                   int
	}{
		{"comments", "id", "character_maximum_length", bounds.CommentIDChars},
		{"wisp_comments", "id", "character_maximum_length", bounds.CommentIDChars},
		{"issues", "payload", "character_octet_length", bounds.PayloadBytes},
		{"wisps", "payload", "character_octet_length", bounds.PayloadBytes},
		{"issues", "waiters", "character_octet_length", bounds.WaitersBytes},
		{"wisps", "waiters", "character_octet_length", bounds.WaitersBytes},
	} {
		var got int
		//nolint:gosec // G201: measure is one of two hardcoded column names.
		query := "SELECT " + col.measure + " FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?"
		if err := kit.QueryScalar(ctx, query, []any{col.table, col.column}, &got); err != nil {
			t.Fatalf("read %s.%s width: %v", col.table, col.column, err)
		}
		if got != col.want {
			t.Errorf("%s.%s %s = %d, DoltImportStorageBounds says %d", col.table, col.column, col.measure, got, col.want)
		}
	}
}

// TestImporterRefusesAValueWiderThanTheDoltColumnByIndex: a value the Dolt
// schema cannot hold (a comment id past CHAR(36), a payload or waiters list
// past TEXT) is refused before any write as an *ImportRowError naming its
// row, matching ErrValidation and never quoting the value — where it used to
// surface from the engine as an anonymous driver error (a 500 on the wire).
// The same rows land on PostgreSQL, whose columns are unbounded text.
func TestImporterRefusesAValueWiderThanTheDoltColumnByIndex(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "isr")
	kit := newEmbeddedRoleFixtureKit(te, "isr")
	ctx := t.Context()
	importer, err := te.store.Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	row := func(id string) *types.Issue {
		return &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	}
	wide := strings.Repeat("v", types.MaxTextBytes+1)
	for _, test := range []struct {
		name  string
		shape func(*types.Issue)
	}{
		{"comment id past CHAR(36)", func(i *types.Issue) {
			i.Comments = []*types.Comment{{ID: strings.Repeat("c", 37), Author: "a", Text: "t"}}
		}},
		{"payload past TEXT", func(i *types.Issue) { i.Payload = wide }},
		{"waiters past TEXT", func(i *types.Issue) { i.Waiters = []string{wide} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				bad := row("isr-bad")
				test.shape(bad)
				_, err := importer.ImportBatch(ctx, publicops.ImportBatchRequest{
					Actor:                "importer",
					Issues:               []*types.Issue{row("isr-ok"), row("isr-ok2"), bad},
					SkipPrefixValidation: true,
					DryRun:               dryRun,
					Source:               "bounds",
				})
				var rowErr *publicops.ImportRowError
				if !errors.As(err, &rowErr) || rowErr.Index != 2 || rowErr.IssueID != "isr-bad" {
					t.Fatalf("dry_run=%v: ImportBatch error %v (%T), want an *ImportRowError naming row 2 (isr-bad)", dryRun, err, err)
				}
				if !errors.Is(err, publicops.ErrValidation) {
					t.Errorf("error %v does not match ErrValidation", err)
				}
				if strings.Contains(err.Error(), "vvvvvvvv") || strings.Contains(err.Error(), "cccccccc") {
					t.Errorf("the refusal quotes the row's value: %.200s", err.Error())
				}
				var n int
				if err := kit.QueryScalar(ctx, "SELECT COUNT(*) FROM issues WHERE id IN ('isr-ok','isr-ok2','isr-bad')", nil, &n); err != nil || n != 0 {
					t.Errorf("rows landed = %d (%v), want 0: a refused row refuses the batch", n, err)
				}
			}
		})
	}

	// At the bound, the row lands.
	edge := row("isr-edge")
	edge.Payload = strings.Repeat("p", types.MaxTextBytes)
	edge.Comments = []*types.Comment{{ID: strings.Repeat("c", 36), Author: "a", Text: "t"}}
	if _, err := importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor: "importer", Issues: []*types.Issue{edge}, SkipPrefixValidation: true, Source: "bounds-edge",
	}); err != nil {
		t.Fatalf("a row exactly at every bound: %v", err)
	}
}
