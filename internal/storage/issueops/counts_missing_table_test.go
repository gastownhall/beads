package issueops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/types"
)

// countsEntryPoint is one read path that answers a count (or a counted page)
// by merging the wisp plane into the durable one. Every one of them used to
// classify *any* table-not-exist error from its wisp query as "there are no
// wisps", which is only true for the tables a database may legitimately not
// have. The wisp queries reach past those: the counts mega-query's FROM
// carries sqlbuild.LeaseJoin, and hydration reads wisp_labels.
//
// prime installs the query expectations for one run, with wispErr returned by
// the wisp leg; run drives the entry point and renders the answer so a
// tolerating path reports what it silently produced rather than just "nil".
type countsEntryPoint struct {
	name string
	// missing lists the tables this entry point's wisp query can actually be
	// broken by, and the three lists below are deliberately not the same.
	// Every form reaches wisp_labels, through filter subqueries or the
	// by-label grouping. Beyond that the reach is the FROM clause's: the
	// plain COUNT(*) forms (countTableInTx, countByColumnInTx) build
	// `SELECT COUNT(*) FROM <wisps> [WHERE ...]` and nothing else, so they
	// stop there; searchTableInTxT adds sqlbuild.LeaseJoin, so leases joins
	// the list; and only the counts mega-query also LEFT JOINs the comment
	// table (sqlbuild/counts.go:198, the sole non-test use of
	// FilterTables.Comments), so wisp_comments is reachable there alone.
	missing       []string
	prime         func(mock sqlmock.Sqlmock, wispErr error)
	run           func(ctx context.Context, tx *sql.Tx) (string, error)
	wantTolerated string
}

// readyProbeSQL matches the one-statement ready probe (probeReadyWorkInTx).
const readyProbeSQL = `^SELECT EXISTS \(SELECT 1 FROM wisps\), EXISTS \(SELECT 1 FROM wisp_dependencies\)`

// readyProbeRows answers the ready probe: wisps present, wisp_dependencies
// present, a stale is_blocked flag in issues and in wisps, then any further
// flags the caller's probe asks for.
func readyProbeRows(flags ...bool) *sqlmock.Rows {
	cols := make([]string, len(flags))
	vals := make([]driver.Value, len(flags))
	for i, f := range flags {
		cols[i] = fmt.Sprintf("f%d", i)
		vals[i] = f
	}
	return sqlmock.NewRows(cols).AddRow(vals...)
}

func scalarCountRows(n int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"count"}).AddRow(n)
}

func groupRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"k", "n"}).AddRow("open", 1)
}

// emptyCountsRows stands in for a counts mega-query that matched nothing.
// scanCountsRowsInTx never scans a column here, so the narrow column set is
// enough and the test does not have to restate the mega-query's projection.
func emptyCountsRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id"})
}

// wispPlaneAndLeases is the reach of a wide wisp projection: label subqueries
// plus the lease overlay searchTableInTxT adds (search.go:381).
var wispPlaneAndLeases = []string{"wisp_labels", "leases"}

// countsMegaQueryTables is the reach of sqlbuild.SearchCountsSQL, which is
// wispPlaneAndLeases plus the comment-count LEFT JOIN at
// sqlbuild/counts.go:198. Only the three entry points that render the counts
// mega-query can be broken by wisp_comments; the plain COUNT(*) forms never
// name it.
var countsMegaQueryTables = []string{"wisp_labels", "wisp_comments", "leases"}

var countsEntryPoints = []countsEntryPoint{
	{
		name:    "CountIssuesInTx/ephemeral",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM wisps`).WillReturnError(wispErr)
			// Only the tolerating path reaches the durable table. Priming it
			// makes the untightened behaviour a clean answer rather than an
			// unexpected-query error that would read like a pass.
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM issues`).WillReturnRows(scalarCountRows(1))
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			n, err := CountIssuesInTx(ctx, tx, "", types.IssueFilter{Ephemeral: boolPtr(true)})
			return fmt.Sprintf("count=%d", n), err
		},
		wantTolerated: "count=1",
	},
	{
		name:    "CountIssuesInTx/merge",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM issues`).WillReturnRows(scalarCountRows(1))
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM wisps`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			n, err := CountIssuesInTx(ctx, tx, "", types.IssueFilter{})
			return fmt.Sprintf("count=%d", n), err
		},
		wantTolerated: "count=1",
	},
	{
		name:    "CountIssuesByGroupInTx/ephemeral",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`(?s)FROM wisps.*GROUP BY status`).WillReturnError(wispErr)
			mock.ExpectQuery(`(?s)FROM issues.*GROUP BY status`).WillReturnRows(groupRows())
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			m, err := CountIssuesByGroupInTx(ctx, tx, types.IssueFilter{Ephemeral: boolPtr(true)}, "status")
			return fmt.Sprintf("groups=%v", m), err
		},
		wantTolerated: "groups=map[open:1]",
	},
	{
		name:    "CountIssuesByGroupInTx/merge",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`(?s)FROM issues.*GROUP BY status`).WillReturnRows(groupRows())
			mock.ExpectQuery(`(?s)FROM wisps.*GROUP BY status`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			m, err := CountIssuesByGroupInTx(ctx, tx, types.IssueFilter{}, "status")
			return fmt.Sprintf("groups=%v", m), err
		},
		wantTolerated: "groups=map[open:1]",
	},
	// An unbounded read keeps the predicate form only when its id probe
	// overflows the ids-first ceiling; these two pin that form's failures.
	{
		name:    "SearchIssuesWithCountsInTx/ephemeral",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps`).WillReturnRows(probeOverflowRows("bw"))
			mock.ExpectQuery(`(?s)FROM wisps i`).WillReturnError(wispErr)
			mock.ExpectQuery(`^SELECT issues\.id FROM issues`).WillReturnRows(probeOverflowRows("bd"))
			mock.ExpectQuery(`(?s)FROM issues i`).WillReturnRows(emptyCountsRows())
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Ephemeral: boolPtr(true)})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "SearchIssuesWithCountsInTx/merge",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(`^SELECT issues\.id FROM issues`).WillReturnRows(probeOverflowRows("bd"))
			mock.ExpectQuery(`(?s)FROM issues i`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps`).WillReturnRows(probeOverflowRows("bw"))
			mock.ExpectQuery(`(?s)FROM wisps i`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "SearchIssuesWithCountsInTx/merge/unbounded-probe-hydrate",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT issues\.id FROM issues .*LIMIT 201$`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps .*LIMIT 201$`).WillReturnRows(idRows("bw-1"))
			mock.ExpectQuery(`(?s)FROM wisps i\s.*WHERE i\.id IN \(\?\)`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	// A bounded page is answered ids-first (#7635): the id scan, then by-IDs
	// hydration. Either statement can be the one a broken wisp plane fails,
	// and the same tolerance applies to both. The scan joins wisp_labels for
	// the label filter; the hydration reaches every counts table.
	{
		name:    "SearchIssuesWithCountsInTx/ephemeral/bounded-idscan",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT /\*\+ JOIN_ORDER\(label_filter_0, wisps\) LOOKUP_JOIN\(label_filter_0, wisps\) \*/ DISTINCT wisps\.id FROM wisps JOIN wisp_labels`).WillReturnError(wispErr)
			mock.ExpectQuery(`^SELECT /\*\+ JOIN_ORDER\(label_filter_0, issues\) LOOKUP_JOIN\(label_filter_0, issues\) \*/ DISTINCT issues\.id FROM issues JOIN labels`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Ephemeral: boolPtr(true), Labels: []string{"hot"}, Limit: 5})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "SearchIssuesWithCountsInTx/merge/bounded-idscan",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT /\*\+ JOIN_ORDER\(label_filter_0, issues\) LOOKUP_JOIN\(label_filter_0, issues\) \*/ DISTINCT issues\.id FROM issues JOIN labels`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT /\*\+ JOIN_ORDER\(label_filter_0, wisps\) LOOKUP_JOIN\(label_filter_0, wisps\) \*/ DISTINCT wisps\.id FROM wisps JOIN wisp_labels`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Labels: []string{"hot"}, Limit: 5})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "SearchIssuesWithCountsInTx/merge/bounded-hydrate",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT issues\.id FROM issues`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps`).WillReturnRows(idRows("bw-1"))
			mock.ExpectQuery(`(?s)FROM wisps i\s.*WHERE i\.id IN \(\?\)`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Limit: 5})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	// An id scan that finds nothing still runs one by-IDs statement (over a
	// sentinel id, rows discarded), so a page that matches nothing over a
	// broken plane fails the way the predicate form did instead of answering
	// an empty success.
	{
		name:    "SearchIssuesWithCountsInTx/ephemeral/bounded-empty-scan",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM wisps i\s.*WHERE i\.id IN \(\?\)`).WillReturnError(wispErr)
			mock.ExpectQuery(`^SELECT issues\.id FROM issues`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Ephemeral: boolPtr(true), Limit: 5})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "SearchIssuesWithCountsInTx/merge/bounded-empty-scan",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT issues\.id FROM issues`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM issues i\s.*WHERE i\.id IN \(\?\)`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnRows(probeRow())
			mock.ExpectQuery(`^SELECT wisps\.id FROM wisps`).WillReturnRows(idRows())
			mock.ExpectQuery(`(?s)FROM wisps i\s.*WHERE i\.id IN \(\?\)`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := SearchIssuesWithCountsInTx(ctx, tx, "", types.IssueFilter{Limit: 5})
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "GetReadyWorkWithCountsInTx",
		missing: countsMegaQueryTables,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(readyProbeSQL).WillReturnRows(readyProbeRows(true, true, false, false))
			mock.ExpectQuery(`(?s)FROM issues i`).WillReturnRows(emptyCountsRows())
			mock.ExpectQuery(`(?s)FROM wisps i`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := GetReadyWorkWithCountsInTx(ctx, tx, readyFilter())
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "CountReadyWorkInTx",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			// Both families are counted in one statement; when its wisp half
			// names a table the database may lack, the issues count is taken
			// on its own.
			mock.ExpectQuery(readyProbeSQL).WillReturnRows(readyProbeRows(true, true, false, false, false))
			mock.ExpectQuery(`SELECT \(SELECT COUNT\(\*\) FROM issues .*\), \(SELECT COUNT\(\*\) FROM wisps`).WillReturnError(wispErr)
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM issues`).WillReturnRows(scalarCountRows(1))
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			n, err := CountReadyWorkInTx(ctx, tx, readyFilter())
			return fmt.Sprintf("count=%d", n), err
		},
		wantTolerated: "count=1",
	},
	{
		name:    "GetReadyWorkInTx/unbounded",
		missing: wispPlaneAndLeases,
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(staleBlockedQueryRegex("issues")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`SELECT id FROM issues`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(staleBlockedQueryRegex("wisps")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`(?s)FROM wisps`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			out, err := GetReadyWorkInTx(ctx, tx, readyFilter())
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
	{
		name:    "GetReadyWorkInTx/paged",
		missing: []string{"wisp_labels"},
		prime: func(mock sqlmock.Sqlmock, wispErr error) {
			mock.ExpectQuery(staleBlockedQueryRegex("issues")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`SELECT id FROM issues`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
			mock.ExpectQuery(staleBlockedQueryRegex("wisps")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery(`(?s)FROM wisps`).WillReturnError(wispErr)
		},
		run: func(ctx context.Context, tx *sql.Tx) (string, error) {
			filter := readyFilter()
			filter.Limit = 5
			out, err := GetReadyWorkInTx(ctx, tx, filter)
			return fmt.Sprintf("rows=%d", len(out)), err
		},
		wantTolerated: "rows=0",
	},
}

// readyFilter keeps the ready-work predicate builder query-free
// (IncludeDeferred skips the deferred-parent scan, and no ParentID means no
// descendant walk) so each expectation below belongs to the path under test.
func readyFilter() types.WorkFilter {
	return types.WorkFilter{IncludeDeferred: true}
}

// TestCountsBrokenWispPlaneIsAnError is the counts/ready twin of
// TestSearchInTxBrokenWispPlaneIsAnError: a wisp query that failed because a
// table it reads but the wisp plane does not own has gone missing was reported
// as "no wisps", so `bd count`, `bd count --by-*`, `bd search --counts` and
// `bd ready` answered a durable-only number over a broken database and told
// the caller nothing.
//
// The assertion is errors.Is against the primed driver error rather than a
// substring of the message: the query text names the joined tables, so a
// substring check would pass on any error that merely echoes the query.
func TestCountsBrokenWispPlaneIsAnError(t *testing.T) {
	for _, tc := range countsEntryPoints {
		for _, missing := range tc.missing {
			t.Run(tc.name+"/"+missing, func(t *testing.T) {
				_, mock, tx := beginMockTx(t)
				gone := tableNotFound(missing)
				tc.prime(mock, gone)

				got, err := tc.run(context.Background(), tx)
				if err == nil {
					t.Fatalf("%s succeeded with no %s table, answering %s", tc.name, missing, got)
				}
				if !errors.Is(err, gone) {
					t.Fatalf("%s: error is not the missing-%s failure: %v", tc.name, missing, err)
				}
			})
		}
	}
}

// TestCountsMissingWispPlaneIsNotAnError is the control the tightened guard
// must keep green: a pre-migration database has no wisp plane at all, and a
// count over it really does have no wisps to add. Over-tightening to "never
// tolerate" passes every must-error assertion above and fails here.
func TestCountsMissingWispPlaneIsNotAnError(t *testing.T) {
	for _, tc := range countsEntryPoints {
		for _, table := range []string{"wisps", "wisp_dependencies"} {
			t.Run(tc.name+"/"+table, func(t *testing.T) {
				_, mock, tx := beginMockTx(t)
				tc.prime(mock, tableNotFound(table))

				got, err := tc.run(context.Background(), tx)
				if err != nil {
					t.Fatalf("%s errored on a database with no %s: %v", tc.name, table, err)
				}
				if got != tc.wantTolerated {
					t.Fatalf("%s answered %s, want %s", tc.name, got, tc.wantTolerated)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s: unmet sql expectations: %v", tc.name, err)
				}
			})
		}
	}
}

// TestCountsUnrelatedErrorPropagates is the second control: the tolerance must
// not be a blanket catch in either direction. A deadlock or a dropped
// connection was never a missing table and must still reach the caller.
func TestCountsUnrelatedErrorPropagates(t *testing.T) {
	for _, tc := range countsEntryPoints {
		t.Run(tc.name, func(t *testing.T) {
			_, mock, tx := beginMockTx(t)
			boom := errors.New("connection refused")
			tc.prime(mock, boom)

			if _, err := tc.run(context.Background(), tx); !errors.Is(err, boom) {
				t.Fatalf("%s did not propagate a failed wisp query: %v", tc.name, err)
			}
		})
	}
}

// TestCountsHealthyPlaneStillMerges is the GH#4387 parity control: on a
// database whose wisp plane is intact, both legs answer and the merged number
// is unchanged by the tightening.
func TestCountsHealthyPlaneStillMerges(t *testing.T) {
	_, mock, tx := beginMockTx(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM issues`).WillReturnRows(scalarCountRows(3))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM wisps`).WillReturnRows(scalarCountRows(2))

	n, err := CountIssuesInTx(context.Background(), tx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("CountIssuesInTx over a healthy database: %v", err)
	}
	if n != 5 {
		t.Fatalf("CountIssuesInTx = %d, want 5 (3 issues + 2 wisps)", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestReadyProbeFallsBackOnPreWispDatabase pins the one-statement ready probe's
// escape hatch. A pre-migration database has no wisps table, so the combined
// probe (which names it) fails as a whole; the ready read must then fall back
// to the per-table probes — whose missing-table tolerance is the documented
// contract — and answer issues-only, for the page, its in-band total and the
// separate count alike.
func TestReadyProbeFallsBackOnPreWispDatabase(t *testing.T) {
	primeFallback := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(readyProbeSQL).WillReturnError(tableNotFound("wisps"))
		mock.ExpectQuery(`SELECT 1 FROM wisp_dependencies LIMIT 1`).WillReturnError(tableNotFound("wisp_dependencies"))
		mock.ExpectQuery(`SELECT 1 FROM wisps LIMIT 1`).WillReturnError(tableNotFound("wisps"))
		// The probe never answered whether a flag is stale, so the issues
		// family's stale-flagged rows are read on their own.
		mock.ExpectQuery(staleBlockedQueryRegex("issues")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}

	t.Run("page_and_total", func(t *testing.T) {
		_, mock, tx := beginMockTx(t)
		primeFallback(mock)
		mock.ExpectQuery(`^SELECT id, COUNT\(\*\) OVER \(\) FROM issues`).
			WillReturnRows(sqlmock.NewRows([]string{"id", "total"}))
		filter := readyFilter()
		filter.Limit = 1
		out, total, err := GetReadyWorkWithCountsAndTotalInTx(context.Background(), tx, filter)
		if err != nil {
			t.Fatalf("GetReadyWorkWithCountsAndTotalInTx on a pre-wisp database: %v", err)
		}
		if len(out) != 0 || total != 0 {
			t.Fatalf("got %d rows, total %d; want an empty issues-only answer", len(out), total)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet sql expectations: %v", err)
		}
	})

	t.Run("count", func(t *testing.T) {
		_, mock, tx := beginMockTx(t)
		primeFallback(mock)
		mock.ExpectQuery(`^SELECT COUNT\(\*\) FROM issues WHERE`).WillReturnRows(scalarCountRows(4))
		n, err := CountReadyWorkInTx(context.Background(), tx, readyFilter())
		if err != nil {
			t.Fatalf("CountReadyWorkInTx on a pre-wisp database: %v", err)
		}
		if n != 4 {
			t.Fatalf("CountReadyWorkInTx = %d, want the issues-only 4", n)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet sql expectations: %v", err)
		}
	})

	// The fallback is for a MISSING table only; any other probe failure is
	// the caller's error, never a quietly issues-only answer.
	t.Run("unrelated_error_propagates", func(t *testing.T) {
		_, mock, tx := beginMockTx(t)
		boom := errors.New("connection refused")
		mock.ExpectQuery(readyProbeSQL).WillReturnError(boom)
		if _, _, err := GetReadyWorkWithCountsAndTotalInTx(context.Background(), tx, readyFilter()); !errors.Is(err, boom) {
			t.Fatalf("probe failure not propagated: %v", err)
		}
	})
}
