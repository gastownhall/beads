package sqlbuild

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

func TestSearchCountsSQLScoped(t *testing.T) {
	ids := []string{"one", "two"}
	for _, tables := range []FilterTables{IssuesFilterTables, WispsFilterTables} {
		for _, wisps := range []bool{true, false} {
			for _, hyd := range []CountsHydration{{}, {SkipLabels: true}, {SkipCounts: true}, {SkipLabels: true, SkipCounts: true}} {
				q, args := SearchCountsSQLScoped(tables, nil, ids, "WHERE x = ? OR z = ?", "ORDER BY y", "LIMIT 201", wisps, hyd)
				_, byArgs := SearchCountsSQL(tables, ids, "", "", "", wisps, hyd)
				if strings.Count(q, "?") != 2+len(args) || !slices.Equal(args, byArgs) {
					t.Fatalf("wrong scoped bindings for %s wisps=%t hydration=%+v: %v", tables.Main, wisps, hyd, args)
				}
				want := []string{"WHERE (x = ? OR z = ?) AND i.id IN (?,?)", "ORDER BY y", "LIMIT 201", "WHERE type = 'parent-child' AND issue_id IN (?,?)", "FROM " + tables.Dependencies + " WHERE issue_id IN (?,?) ORDER BY 1"}
				if !hyd.SkipLabels {
					want = append(want, "FROM "+tables.Labels+" WHERE issue_id IN (?,?)")
				}
				if !hyd.SkipCounts {
					want = append(want, "FROM "+tables.Comments+" WHERE issue_id IN (?,?)", "WHERE type = 'blocks' AND issue_id IN (?,?)", "depends_on_issue_id IN (?,?)")
				}
				normalized := strings.Join(strings.Fields(q), " ")
				for _, fragment := range want {
					if !strings.Contains(normalized, fragment) {
						t.Fatalf("missing %q in %s", fragment, q)
					}
				}
			}
		}
	}
	for _, tc := range []struct {
		scope []string
		where string
	}{
		{nil, "WHERE x = ?"},
		{ids, "x = ?"},
		{make([]string, MaxCountsScope+1), "WHERE x = ?"},
	} {
		q, args := SearchCountsSQLScoped(IssuesFilterTables, nil, tc.scope, tc.where, "", "", true, CountsHydration{})
		plain, _ := SearchCountsSQL(IssuesFilterTables, nil, tc.where, "", "", true, CountsHydration{})
		if q != plain || args != nil {
			t.Fatalf("unscoped fallback changed for %d IDs and %q", len(tc.scope), tc.where)
		}
	}
	q, args := SearchCountsSQLScoped(IssuesFilterTables, nil, make([]string, MaxCountsScope), "", "", "", true, CountsHydration{})
	if !strings.Contains(q, "WHERE i.id IN (") || len(args) != 12*MaxCountsScope || strings.Count(q, "?") != len(args) {
		t.Fatal("scope at the ceiling must constrain the driver and aggregates")
	}
	byIDs, byArgs := SearchCountsSQL(IssuesFilterTables, ids, "", "", "", false, CountsHydration{})
	q, args = SearchCountsSQLScoped(IssuesFilterTables, ids, []string{"other"}, "", "", "", false, CountsHydration{})
	if q != byIDs || !slices.Equal(args, byArgs) {
		t.Fatal("scope changed the by-IDs query")
	}
}

func TestOrderByKnownKeys(t *testing.T) {
	t.Parallel()

	cases := []struct {
		sortBy   string
		sortDesc bool
		table    string
		want     string
	}{
		{"", false, "", "ORDER BY priority ASC, created_at DESC, id ASC"},
		{"priority", true, "", "ORDER BY priority DESC, created_at DESC, id ASC"},
		{"created", false, "", "ORDER BY created_at DESC, id ASC"},
		{"created", true, "", "ORDER BY created_at ASC, id ASC"},
		{"title", false, "i", "ORDER BY LOWER(i.title) ASC, i.id ASC"},
		{"updated", false, "i", "ORDER BY i.updated_at DESC, i.id ASC"},
		{"bogus-key", false, "", "ORDER BY priority ASC, created_at DESC, id ASC"},
		{"id", false, "", ""}, // Go-side sort
	}
	for _, tc := range cases {
		if got := OrderBy(tc.sortBy, tc.sortDesc, tc.table); got != tc.want {
			t.Errorf("OrderBy(%q, %v, %q) = %q, want %q", tc.sortBy, tc.sortDesc, tc.table, got, tc.want)
		}
	}
}

// TestUnionSortColumnsCoverSortDefs pins that every SQL-side sort key has a
// sort_* alias in UnionSortColumnsSQL, so UNION consumers can order by any
// key OrderByForColumns may emit.
func TestUnionSortColumnsCoverSortDefs(t *testing.T) {
	t.Parallel()

	for key := range SortDefs {
		alias := "sort_" + key
		if key == "" {
			alias = "sort_priority"
		}
		if !strings.Contains(UnionSortColumnsSQL, alias) {
			t.Errorf("UnionSortColumnsSQL missing alias %q for sort key %q", alias, key)
		}
	}
}

// TestLessMirrorsOrderBy spot-checks that the Go-side comparator agrees with
// the SQL default ordering on the documented tie-break chain: priority ASC,
// then created_at DESC, then id ASC.
func TestLessMirrorsOrderBy(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	older := now.Add(-time.Hour)
	a := &types.Issue{ID: "a", Priority: 1, CreatedAt: now}
	b := &types.Issue{ID: "b", Priority: 2, CreatedAt: now}
	if !Less(a, b, "", false) || Less(b, a, "", false) {
		t.Error("default sort must order priority 1 before priority 2")
	}
	c := &types.Issue{ID: "c", Priority: 1, CreatedAt: older}
	if !Less(a, c, "", false) {
		t.Error("equal priority must order newer created_at first (created_at DESC)")
	}
	d := &types.Issue{ID: "d", Priority: 1, CreatedAt: now}
	if !Less(a, d, "", false) || Less(d, a, "", false) {
		t.Error("full tie must break by id ASC")
	}
}

// TestLessIDHonorsSortDesc pins the bd-jao3t half of the reversed-id bug:
// Less ignored sortDesc for "id" (the one Go-side sort key), so every merge
// sort that fed a reversed id page kept the byte-FIRST rows.
func TestLessIDHonorsSortDesc(t *testing.T) {
	a := &types.Issue{ID: "bd-001"}
	b := &types.Issue{ID: "bd-002"}

	if !Less(a, b, "id", false) || Less(b, a, "id", false) {
		t.Error("id ascending must be byte order")
	}
	if !Less(b, a, "id", true) || Less(a, b, "id", true) {
		t.Error("id descending must be reversed byte order, not the ascending order sortDesc used to be ignored into")
	}
}

// TestLessSummaryMirrorsOrderBy is TestLessMirrorsOrderBy's sibling for
// LessSummary/types.IssueSummary. Less and LessSummary share the lessFields
// core, so this mostly guards against a future adapter (summarySortFields)
// dropping or mis-mapping a field rather than the tie-break logic itself.
func TestLessSummaryMirrorsOrderBy(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	older := now.Add(-time.Hour)
	a := &types.IssueSummary{ID: "a", Priority: 1, CreatedAt: now}
	b := &types.IssueSummary{ID: "b", Priority: 2, CreatedAt: now}
	if !LessSummary(a, b, "", false) || LessSummary(b, a, "", false) {
		t.Error("default sort must order priority 1 before priority 2")
	}
	c := &types.IssueSummary{ID: "c", Priority: 1, CreatedAt: older}
	if !LessSummary(a, c, "", false) {
		t.Error("equal priority must order newer created_at first (created_at DESC)")
	}
	d := &types.IssueSummary{ID: "d", Priority: 1, CreatedAt: now}
	if !LessSummary(a, d, "", false) || LessSummary(d, a, "", false) {
		t.Error("full tie must break by id ASC")
	}
}

// TestLessSummaryMatchesLessAcrossSortKeys is TestLessSummaryMirrorsOrderBy's
// broader sibling: instead of spot-checking only the default tie-break chain,
// it sorts a parallel Issue/IssueSummary fixture with Less and LessSummary
// for every SortDefs key (plus "id") in both directions and asserts the two
// produce identical ID order. Less and LessSummary already share the
// lessFields core, so this mainly guards summarySortFields: if a future field
// is added to sortFields without updating summarySortFields, the two
// adapters silently diverge and this is what would catch it.
func TestLessSummaryMatchesLessAcrossSortKeys(t *testing.T) {
	t.Parallel()

	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	closedOn := func(d int) *time.Time { c := day(d); return &c }

	type row struct {
		id        string
		priority  int
		createdAt time.Time
		updatedAt time.Time
		closedAt  *time.Time
		status    types.Status
		issueType types.IssueType
		assignee  string
		title     string
	}
	// Distinct (and, for priority, partially tied) values on every field so
	// each sort key — including the tie-break chain the "" and "priority"
	// keys share — produces a non-trivial, checkable order.
	rows := []row{
		{"p1", 3, day(1), day(5), nil, types.StatusOpen, types.TypeBug, "alice", "Zebra"},
		{"p2", 1, day(3), day(2), closedOn(10), types.StatusBlocked, types.TypeEpic, "bob", "apple"},
		{"p3", 2, day(5), day(4), closedOn(8), types.StatusClosed, types.TypeTask, "carol", "Mango"},
		{"p4", 1, day(2), day(1), nil, types.StatusInProgress, types.TypeChore, "dave", "banana"},
		{"p5", 4, day(4), day(3), closedOn(6), types.StatusOpen, types.TypeBug, "eve", "Orange"},
	}

	issues := make([]*types.Issue, len(rows))
	summaries := make([]*types.IssueSummary, len(rows))
	for i, r := range rows {
		issues[i] = &types.Issue{
			ID: r.id, Priority: r.priority, CreatedAt: r.createdAt, UpdatedAt: r.updatedAt,
			ClosedAt: r.closedAt, Status: r.status, IssueType: r.issueType, Assignee: r.assignee, Title: r.title,
		}
		summaries[i] = &types.IssueSummary{
			ID: r.id, Priority: r.priority, CreatedAt: r.createdAt, UpdatedAt: r.updatedAt,
			ClosedAt: r.closedAt, Status: r.status, IssueType: r.issueType, Assignee: r.assignee, Title: r.title,
		}
	}

	keys := make([]string, 0, len(SortDefs)+1)
	for key := range SortDefs {
		keys = append(keys, key)
	}
	keys = append(keys, "id")

	for _, key := range keys {
		for _, desc := range []bool{false, true} {
			name := key
			if name == "" {
				name = "default"
			}
			if desc {
				name += "/desc"
			} else {
				name += "/asc"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				sortedIssues := append([]*types.Issue(nil), issues...)
				sort.Slice(sortedIssues, func(i, j int) bool {
					return Less(sortedIssues[i], sortedIssues[j], key, desc)
				})
				sortedSummaries := append([]*types.IssueSummary(nil), summaries...)
				sort.Slice(sortedSummaries, func(i, j int) bool {
					return LessSummary(sortedSummaries[i], sortedSummaries[j], key, desc)
				})

				gotIssues := make([]string, len(sortedIssues))
				for i, is := range sortedIssues {
					gotIssues[i] = is.ID
				}
				gotSummaries := make([]string, len(sortedSummaries))
				for i, s := range sortedSummaries {
					gotSummaries[i] = s.ID
				}

				if !slices.Equal(gotIssues, gotSummaries) {
					t.Errorf("Less vs LessSummary order diverge for sortBy=%q sortDesc=%v:\n  Less:        %v\n  LessSummary: %v",
						key, desc, gotIssues, gotSummaries)
				}
			})
		}
	}
}

func TestBuildReadyWorkOrderPriorityFIFO(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		policy types.SortPolicy
		want   string
	}{
		{
			name:   "priority",
			policy: types.SortPolicyPriority,
			want:   "ORDER BY priority ASC, created_at ASC, id ASC",
		},
		{
			name:   "fallback",
			policy: types.SortPolicy("unknown"),
			want:   "ORDER BY priority ASC, created_at ASC, id ASC",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := BuildReadyWorkOrder(tc.policy, "created_at", "priority")
			if got.SQL != tc.want {
				t.Fatalf("BuildReadyWorkOrder(%q).SQL = %q, want %q", tc.policy, got.SQL, tc.want)
			}
		})
	}
}

func TestReadyWorkExcludeTypes(t *testing.T) {
	t.Parallel()

	base := ReadyWorkExcludeTypes(nil)
	seen := make(map[types.IssueType]bool, len(base))
	for _, typ := range base {
		if seen[typ] {
			t.Errorf("duplicate type %q in default exclude list", typ)
		}
		seen[typ] = true
	}
	for _, want := range []types.IssueType{"merge-request", types.TypeGate, types.TypeMolecule, "agent", "rig", "role", "message"} {
		if !seen[want] {
			t.Errorf("default exclude list missing %q", want)
		}
	}

	extended := ReadyWorkExcludeTypes([]types.IssueType{"custom", "", types.TypeGate})
	if got, want := len(extended), len(base)+1; got != want {
		t.Errorf("extras must dedupe and drop empties: len = %d, want %d", got, want)
	}
}

func TestBuildReadyWorkWhereBatchesIDSets(t *testing.T) {
	t.Parallel()

	ids := make([]string, QueryBatchSize+1)
	for i := range ids {
		ids[i] = "x-" + strings.Repeat("a", 3)
	}
	where, args, err := BuildReadyWorkWhere(types.WorkFilter{}, IssuesFilterTables, ReadyWorkWhereInputs{DeferredChildIDs: ids})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Count(where, "id NOT IN (?"); got != 2 {
		t.Errorf("expected 2 batched NOT IN clauses for %d IDs, got %d", len(ids), got)
	}
	wantArgs := len(ids) + len(ReadyWorkExcludeTypes(nil))
	if len(args) != wantArgs {
		t.Errorf("args = %d, want %d", len(args), wantArgs)
	}
}

// GH#3268: ready trusted a bare is_blocked = 0, so a stale flag on a row with
// no ready-affecting dependency rows hid it. The stale rows are resolved per
// family (StaleBlockedIDsSQL) and listed by id; with none, the WHERE keeps the
// bare indexed is_blocked = 0, so the common case reads no dependency table.
func TestBuildReadyWorkWhereIsBlockedGuard(t *testing.T) {
	t.Parallel()

	blockedTerm := func(t *testing.T, where string) string {
		t.Helper()
		for _, term := range strings.Split(strings.TrimPrefix(where, "WHERE "), " AND ") {
			if strings.Contains(term, "is_blocked") {
				return strings.TrimSpace(term)
			}
		}
		t.Fatalf("no is_blocked clause at all; blocked rows would be ready: %s", where)
		return ""
	}

	for _, tables := range []FilterTables{IssuesFilterTables, WispsFilterTables} {
		t.Run(tables.Main+"/no_stale_flag", func(t *testing.T) {
			where, _, err := BuildReadyWorkWhere(types.WorkFilter{}, tables, ReadyWorkWhereInputs{})
			if err != nil {
				t.Fatalf("BuildReadyWorkWhere: %v", err)
			}
			if got := blockedTerm(t, where); got != "is_blocked = 0" {
				t.Errorf("blocked term = %q, want the bare indexed is_blocked = 0", got)
			}
			if strings.Contains(where, tables.Dependencies+" WHERE issue_id IS NOT NULL") || strings.Contains(where, "type IN (") {
				t.Errorf("the WHERE must not read the dependency table when no flag is stale: %s", where)
			}
		})

		t.Run(tables.Main+"/stale_flags", func(t *testing.T) {
			stale := make([]string, QueryBatchSize+2)
			for i := range stale {
				stale[i] = fmt.Sprintf("st-%d", i)
			}
			where, args, err := BuildReadyWorkWhere(types.WorkFilter{Status: types.StatusOpen}, tables,
				ReadyWorkWhereInputs{StaleBlockedIDs: map[string][]string{tables.Main: stale}})
			if err != nil {
				t.Fatalf("BuildReadyWorkWhere: %v", err)
			}
			got := blockedTerm(t, where)
			if !strings.HasPrefix(got, "(is_blocked = 0 OR id IN (?") || !strings.HasSuffix(got, ")") {
				t.Fatalf("blocked term = %q, want (is_blocked = 0 OR id IN (...) ...)", got)
			}
			if n := strings.Count(got, "id IN (?"); n != 2 {
				t.Errorf("%d stale ids rendered %d IN batches, want 2: %s", len(stale), n, got)
			}
			// The status arg leads, then the stale ids in order.
			if len(args) < 1+len(stale) || args[0] != string(types.StatusOpen) {
				t.Fatalf("args = %v, want the status arg then %d stale ids", args, len(stale))
			}
			for i, id := range stale {
				if args[1+i] != id {
					t.Fatalf("args[%d] = %v, want stale id %q", 1+i, args[1+i], id)
				}
			}
		})

		// The set is keyed by family: an id can name a row in both tables,
		// and the other family's stale row must not unhide this one.
		t.Run(tables.Main+"/other_familys_stale_flags", func(t *testing.T) {
			other := IssuesFilterTables.Main
			if tables.Main == other {
				other = WispsFilterTables.Main
			}
			where, args, err := BuildReadyWorkWhere(types.WorkFilter{}, tables,
				ReadyWorkWhereInputs{StaleBlockedIDs: map[string][]string{other: {"st-1"}}})
			if err != nil {
				t.Fatalf("BuildReadyWorkWhere: %v", err)
			}
			if got := blockedTerm(t, where); got != "is_blocked = 0" {
				t.Errorf("blocked term = %q, want the bare is_blocked = 0: the stale id is the %s family's", got, other)
			}
			if slices.Contains(args, any("st-1")) {
				t.Errorf("args carry the other family's stale id: %v", args)
			}
		})

		t.Run(tables.Main+"/stale_query", func(t *testing.T) {
			q := StaleBlockedIDsSQL(tables)
			if !strings.HasPrefix(q, "SELECT t.id FROM "+tables.Main+" t WHERE t.is_blocked = 1 AND NOT EXISTS (") {
				t.Fatalf("stale query must select the family's flagged rows with no edge of their own: %s", q)
			}
			if !strings.Contains(q, "FROM "+tables.Dependencies+" d WHERE d.issue_id = t.id AND ") {
				t.Fatalf("stale query must probe %s by the row's own id: %s", tables.Dependencies, q)
			}
			typesStart := strings.Index(q, "d.type IN (")
			if typesStart < 0 {
				t.Fatalf("stale query does not restrict dependency types: %s", q)
			}
			list := q[typesStart+len("d.type IN ("):]
			list = list[:strings.Index(list, ")")]
			got := map[string]bool{}
			for _, lit := range strings.Split(list, ",") {
				got[strings.Trim(strings.TrimSpace(lit), "'")] = true
			}
			want := map[string]bool{}
			for _, d := range types.ReadyAffectingDependencyTypes() {
				want[string(d)] = true
			}
			if len(got) != len(want) {
				t.Errorf("stale query types = %v, want %v", got, want)
			}
			for d := range want {
				if !got[d] {
					t.Errorf("stale query omits ready-affecting type %q: %s", d, q)
				}
			}
		})
	}
}

func TestBuildReadyWorkWhereAppliesPolicyIDExclusions(t *testing.T) {
	t.Parallel()

	ids := make([]string, QueryBatchSize+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("be-external-%d", i)
	}
	where, args, err := BuildReadyWorkWhere(
		types.WorkFilter{ExcludeIDs: ids},
		IssuesFilterTables,
		ReadyWorkWhereInputs{},
	)
	if err != nil {
		t.Fatalf("BuildReadyWorkWhere: %v", err)
	}
	if got := strings.Count(where, "id NOT IN (?"); got != 2 {
		t.Fatalf("external policy exclusions produced %d NOT IN clauses, want 2", got)
	}
	wantArgs := len(ids) + len(ReadyWorkExcludeTypes(nil))
	if len(args) != wantArgs {
		t.Fatalf("args = %d, want %d", len(args), wantArgs)
	}
}

// wy-jpd3.2: --label-any was silently dropped on the ready/claim path (with or
// without --parent). BuildReadyWorkWhere must now emit an OR-set membership
// clause for LabelsAny that AND-combines with the AND-set Labels and the parent
// filter, so an atomic claim is actually fenced by the label filter it names.
func TestBuildReadyWorkWhereLabelsAny(t *testing.T) {
	t.Parallel()

	parent := "wy-jpd3"
	filter := types.WorkFilter{
		Labels:    []string{"tier:opus"},
		LabelsAny: []string{"lane-a", "lane-c"},
		ParentID:  &parent,
	}
	where, args, err := BuildReadyWorkWhere(filter, IssuesFilterTables, ReadyWorkWhereInputs{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// OR-set: one subquery with an IN over all --label-any values.
	wantAny := "id IN (SELECT issue_id FROM " + IssuesFilterTables.Labels + " WHERE label IN (?, ?))"
	if !strings.Contains(where, wantAny) {
		t.Errorf("LabelsAny OR clause missing.\n where = %s\n want substring = %s", where, wantAny)
	}
	// AND-set still emits its own per-label subquery (equality, not IN).
	wantAnd := "id IN (SELECT issue_id FROM " + IssuesFilterTables.Labels + " WHERE label = ?)"
	if !strings.Contains(where, wantAnd) {
		t.Errorf("Labels AND clause missing.\n where = %s\n want substring = %s", where, wantAnd)
	}
	// Parent filter must survive alongside the label clauses.
	if !strings.Contains(where, "LIKE CONCAT(?, '.%')") {
		t.Errorf("parent filter clause missing when combined with labels.\n where = %s", where)
	}
	// The label + parent args land in filter order (AND labels, then LabelsAny
	// values, then the parent LIKE arg) as the tail of the arg list — the
	// default issue_type exclusion prepends its own args.
	wantTail := []interface{}{"tier:opus", "lane-a", "lane-c", parent}
	if len(args) < len(wantTail) {
		t.Fatalf("args = %v, want at least %d trailing values %v", args, len(wantTail), wantTail)
	}
	tail := args[len(args)-len(wantTail):]
	for i := range wantTail {
		if tail[i] != wantTail[i] {
			t.Errorf("tail[%d] = %v, want %v (full args: %v)", i, tail[i], wantTail[i], args)
		}
	}
}

// ga-hqchm: filter.LabelPattern was parsed from --label-pattern and stored
// on WorkFilter, but BuildReadyWorkWhere never read it — the flag was dead
// code on the ready path and silently returned unfiltered results.
// BuildIssueFilterClauses coverage for LabelPattern/LabelRegex lives with
// the list path (be402a022, #3971); this covers only the ready path's own
// clause shape, which mirrors filter.go's LIKE ... ESCAPE '|' pattern.
func TestBuildReadyWorkWhereLabelPattern(t *testing.T) {
	t.Parallel()

	where, args, err := BuildReadyWorkWhere(types.WorkFilter{LabelPattern: "tech-*"}, IssuesFilterTables, ReadyWorkWhereInputs{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantClause := "id IN (SELECT issue_id FROM " + IssuesFilterTables.Labels + " WHERE label LIKE ? ESCAPE '|')"
	if !strings.Contains(where, wantClause) {
		t.Errorf("LabelPattern clause missing.\n where = %s\n want substring = %s", where, wantClause)
	}
	if len(args) == 0 || args[len(args)-1] != "tech-%" {
		t.Errorf("args tail = %v, want last arg %q", args, "tech-%")
	}
}

// #4884 intent: filter.LabelRegex was likewise dead on the ready path.
// BuildReadyWorkWhere must emit a REGEXP subquery mirroring filter.go's
// LabelRegex clause.
func TestBuildReadyWorkWhereLabelRegex(t *testing.T) {
	t.Parallel()

	where, args, err := BuildReadyWorkWhere(types.WorkFilter{LabelRegex: "^tech-"}, IssuesFilterTables, ReadyWorkWhereInputs{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantClause := "id IN (SELECT issue_id FROM " + IssuesFilterTables.Labels + " WHERE label REGEXP ?)"
	if !strings.Contains(where, wantClause) {
		t.Errorf("LabelRegex clause missing.\n where = %s\n want substring = %s", where, wantClause)
	}
	if len(args) == 0 || args[len(args)-1] != "^tech-" {
		t.Errorf("args tail = %v, want last arg %q", args, "^tech-")
	}
}

func TestSearchCountsSQLShape(t *testing.T) {
	t.Parallel()

	sql, args := SearchCountsSQL(WispsFilterTables, nil, "WHERE x = ?", "ORDER BY y", "LIMIT 5", true, CountsHydration{})
	if args != nil {
		t.Errorf("predicate form must not return generated args, got %d", len(args))
	}
	for _, want := range []string{
		"FROM wisps i",
		"FROM wisp_dependencies",
		"FROM wisp_comments",
		"FROM wisp_labels",
		"UNION ALL", // wisp reverse deps included
		"WHERE x = ?",
		"ORDER BY y",
		"LIMIT 5",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("counts SQL missing %q", want)
		}
	}

	// Filter-before-join structure (predicate form): whereSQL is applied to the
	// main table in a derived table that closes before the first aggregate LEFT
	// JOIN. Locking this prevents a regression back to the filter-after-join
	// shape that materialized every aggregate before pruning. "SELECT i.*" is
	// the derived driver's marker — "FROM (" alone is ambiguous, since the
	// reverse-blocker subquery also nests one.
	driverEnd := strings.Index(sql, ") i")
	firstJoin := strings.Index(sql, "LEFT JOIN")
	if !strings.Contains(sql, "SELECT i.*") || driverEnd < 0 {
		t.Fatalf("counts SQL must wrap the main table in a derived subquery; got:\n%s", sql)
	}
	if firstJoin < 0 || driverEnd > firstJoin {
		t.Fatalf("derived driver must close before the first aggregate LEFT JOIN")
	}
	if idx := strings.Index(sql, "WHERE x = ?"); idx < 0 || idx > driverEnd {
		t.Errorf("WHERE filter must appear inside the derived driver (before %q)", ") i")
	}
	// ORDER BY and LIMIT must stay AFTER the joins, and appear exactly once —
	// the ready-work path passes a parameterized ORDER BY, so duplicating it
	// would desync the placeholder/arg counts.
	for _, outer := range []string{"ORDER BY y", "LIMIT 5"} {
		if strings.Count(sql, outer) != 1 {
			t.Errorf("%q must appear exactly once, got %d", outer, strings.Count(sql, outer))
		}
		if idx := strings.Index(sql, outer); idx < firstJoin {
			t.Errorf("%q must appear after the aggregate joins", outer)
		}
	}

	noWispDeps, _ := SearchCountsSQL(IssuesFilterTables, nil, "", "", "", false, CountsHydration{SkipLabels: true})
	if strings.Contains(noWispDeps, "UNION ALL") {
		t.Error("counts SQL must not union wisp reverse deps when probe says absent")
	}
	// An empty whereSQL keeps the plain driver: there is no predicate to push
	// down, so the derived-table wrapper would be pure overhead for the
	// unfiltered list/counts path.
	if strings.Contains(noWispDeps, "SELECT i.*") {
		t.Errorf("empty-where counts SQL must keep the plain driver, not a derived table:\n%s", noWispDeps)
	}
	if strings.Contains(noWispDeps, "JSON_ARRAYAGG(label)") {
		t.Error("counts SQL must skip the labels join when skipLabels is set")
	}
	if !strings.Contains(noWispDeps, "NULL AS labels_json") {
		t.Error("counts SQL must project NULL labels_json when skipLabels is set")
	}

	// By-IDs form: driver and every subquery are constrained to the ids, and the
	// arg count matches the placeholder injection points (labels, dc, three
	// rc-deps branches, three rc-wisp branches, cc, pc, d, driver = 12 for the
	// wisp family with labels).
	byIDs, idArgs := SearchCountsSQL(WispsFilterTables, []string{"a", "b"}, "", "", "", true, CountsHydration{})
	if !strings.Contains(byIDs, "WHERE i.id IN (?,?)") {
		t.Errorf("by-IDs counts SQL missing driver id filter:\n%s", byIDs)
	}
	// The by-IDs form keeps the plain "FROM wisps i" driver: its subqueries are
	// already id-constrained, so there is no join-then-filter blowup to avoid and
	// no reason to interpose a derived table.
	if strings.Contains(byIDs, "SELECT i.*") {
		t.Errorf("by-IDs counts SQL must keep the plain driver, not a derived table:\n%s", byIDs)
	}
	if strings.Contains(byIDs, "ORDER BY") || strings.Contains(byIDs, "LIMIT") {
		t.Error("by-IDs counts SQL must not carry ORDER BY / LIMIT (order restored in Go)")
	}
	if len(idArgs) != 12*2 {
		t.Errorf("by-IDs args = %d, want %d", len(idArgs), 12*2)
	}

	// skipLabels drops the labels point and !includeWispReverseDeps drops the
	// three rc-wisp branches, leaving 8 injection points (dc, three rc-deps
	// branches, cc, pc, d, driver).
	_, idArgsNoLabels := SearchCountsSQL(IssuesFilterTables, []string{"a", "b"}, "", "", "", false, CountsHydration{SkipLabels: true})
	if len(idArgsNoLabels) != 8*2 {
		t.Errorf("by-IDs args (skipLabels, no wisp deps) = %d, want %d", len(idArgsNoLabels), 8*2)
	}

	// SkipCounts drops the three cardinality joins and projects constants in
	// their place, so the six extra columns the scan reads positionally stay
	// six and in the same order.
	skipCounts, _ := SearchCountsSQL(IssuesFilterTables, nil, "", "", "", true, CountsHydration{SkipCounts: true})
	for _, gone := range []string{"dc ON dc.issue_id", "rc ON rc.dep_id", "cc ON cc.issue_id", "COALESCE(dc.cnt, 0)", "UNION ALL"} {
		if strings.Contains(skipCounts, gone) {
			t.Errorf("counts SQL must drop %q when SkipCounts is set:\n%s", gone, skipCounts)
		}
	}
	for _, want := range []string{"0 AS dep_count", "0 AS rdep_count", "0 AS comment_count", "pc.parent_id     AS parent_id", "d.deps_json      AS deps_json"} {
		if !strings.Contains(skipCounts, want) {
			t.Errorf("counts SQL missing %q under SkipCounts:\n%s", want, skipCounts)
		}
	}
	// Labels survive SkipCounts: the two opt-outs are independent.
	if !strings.Contains(skipCounts, "JSON_ARRAYAGG(label)") {
		t.Error("SkipCounts must not drop the labels join")
	}

	// By-IDs: SkipCounts removes the dc, rc-deps, rc-wisp and cc injection
	// points, leaving labels, pc, d and the driver.
	_, idArgsNoCounts := SearchCountsSQL(WispsFilterTables, []string{"a", "b"}, "", "", "", true, CountsHydration{SkipCounts: true})
	if len(idArgsNoCounts) != 4*2 {
		t.Errorf("by-IDs args (skipCounts) = %d, want %d", len(idArgsNoCounts), 4*2)
	}
	// Both opt-outs together leave pc, d and the driver.
	_, idArgsNeither := SearchCountsSQL(WispsFilterTables, []string{"a", "b"}, "", "", "", true, CountsHydration{SkipLabels: true, SkipCounts: true})
	if len(idArgsNeither) != 3*2 {
		t.Errorf("by-IDs args (skipLabels+skipCounts) = %d, want %d", len(idArgsNeither), 3*2)
	}
}

// TestSearchCountsSQLByIDsReverseBlockersIndexable pins the by-IDs form's
// reverse-blocker (rc) match (#7635). Matching COALESCE(depends_on_issue_id,
// depends_on_wisp_id, depends_on_external) IN (ids) can use no index, so every
// by-IDs batch re-read every blocks edge in both dependency tables. The match
// is one branch per target column instead, each an IN on that column — the
// column its own index serves — and each later branch requires the earlier
// columns NULL. That guard is what keeps the rewrite equal to COALESCE on a
// row with two targets, which ck_dep_one_target / ck_wisp_dep_one_target
// forbid but a store can still hold (schema/dep_id_backfill.go leaves such
// rows for bd doctor): COALESCE files such a row under its FIRST non-NULL
// target only, and so do the guarded branches.
//
// The predicate form keeps its keyless COALESCE projection: it groups the
// whole table either way, and has no id list to push.
func TestSearchCountsSQLByIDsReverseBlockersIndexable(t *testing.T) {
	t.Parallel()

	ids := []string{"a", "b", "c"}
	branches := func(table string) []string {
		return []string{
			"SELECT depends_on_issue_id AS dep_id FROM " + table + " WHERE type = 'blocks' AND depends_on_issue_id IN (?,?,?)",
			"SELECT depends_on_wisp_id AS dep_id FROM " + table + " WHERE type = 'blocks' AND depends_on_issue_id IS NULL AND depends_on_wisp_id IN (?,?,?)",
			"SELECT depends_on_external AS dep_id FROM " + table + " WHERE type = 'blocks' AND depends_on_issue_id IS NULL AND depends_on_wisp_id IS NULL AND depends_on_external IN (?,?,?)",
		}
	}
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }

	byIDs, _ := SearchCountsSQL(WispsFilterTables, ids, "", "", "", true, CountsHydration{})
	flat := squash(byIDs)
	for _, table := range []string{"dependencies", "wisp_dependencies"} {
		for _, want := range branches(table) {
			if !strings.Contains(flat, want) {
				t.Errorf("by-IDs rc missing branch %q:\n%s", want, byIDs)
			}
		}
	}
	if strings.Contains(flat, DepTargetExpr+" IN (") {
		t.Errorf("by-IDs rc must not match on the unindexable %s:\n%s", DepTargetExpr, byIDs)
	}

	// Without the wisp dependency table only the dependencies branches render.
	noWisp, _ := SearchCountsSQL(IssuesFilterTables, ids, "", "", "", false, CountsHydration{})
	if strings.Contains(noWisp, "wisp_dependencies") {
		t.Errorf("by-IDs rc must not read wisp_dependencies when the probe says absent:\n%s", noWisp)
	}
	for _, want := range branches("dependencies") {
		if !strings.Contains(squash(noWisp), want) {
			t.Errorf("by-IDs rc (no wisp deps) missing branch %q", want)
		}
	}

	// The predicate form's rc is unchanged: keyless, one COALESCE projection
	// per table.
	pred, _ := SearchCountsSQL(WispsFilterTables, nil, "", "", "", true, CountsHydration{})
	for _, table := range []string{"dependencies", "wisp_dependencies"} {
		want := "SELECT " + DepTargetExpr + " AS dep_id FROM " + table + " WHERE type = 'blocks' UNION ALL"
		if table == "wisp_dependencies" {
			want = "SELECT " + DepTargetExpr + " AS dep_id FROM " + table + " WHERE type = 'blocks' ) all_blockers"
		}
		if !strings.Contains(squash(pred), want) {
			t.Errorf("predicate rc changed; missing %q:\n%s", want, pred)
		}
	}
}

// TestSearchCountsSQLByIDsArgsMatchPlaceholders pins that the by-IDs form
// returns exactly one arg per placeholder, for every hydration and both wisp
// reverse-dependency settings. Every injection point binds the same id list,
// so the count is the whole lockstep contract: a branch added to the SQL
// without its args (or the reverse) fails here rather than as a driver error.
func TestSearchCountsSQLByIDsArgsMatchPlaceholders(t *testing.T) {
	t.Parallel()

	ids := []string{"a", "b", "c"}
	for _, tables := range []FilterTables{IssuesFilterTables, WispsFilterTables} {
		for _, wispDeps := range []bool{false, true} {
			for _, hyd := range []CountsHydration{
				{}, {SkipLabels: true}, {SkipCounts: true}, {SkipLabels: true, SkipCounts: true},
				{Lite: true}, {Lite: true, SkipLabels: true, SkipCounts: true},
			} {
				q, args := SearchCountsSQL(tables, ids, "", "", "", wispDeps, hyd)
				if got := strings.Count(q, "?"); got != len(args) {
					t.Errorf("%s wispDeps=%v %+v: %d placeholders, %d args", tables.Main, wispDeps, hyd, got, len(args))
				}
				if len(args)%len(ids) != 0 {
					t.Errorf("%s wispDeps=%v %+v: %d args is not a whole number of id lists", tables.Main, wispDeps, hyd, len(args))
				}
			}
		}
	}
}

func TestBuildReadyWorkWhereStatusFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		filter          types.WorkFilter
		wantClause      string
		rejectClause    string // must NOT appear in the WHERE; "" skips the check
		wantLeadingArgs []any
	}{
		{
			name:            "StatusesInClause",
			filter:          types.WorkFilter{Statuses: []types.Status{"open", "blocked", "pinned"}},
			wantClause:      "status IN (?,?,?)",
			wantLeadingArgs: []any{"open", "blocked", "pinned"},
		},
		{
			name:            "SingularStatusWinsOverStatuses",
			filter:          types.WorkFilter{Status: "open", Statuses: []types.Status{"blocked", "pinned"}},
			wantClause:      "(status = ? OR status IN (SELECT name FROM custom_statuses WHERE category = 'active'))",
			rejectClause:    "status IN (?",
			wantLeadingArgs: []any{"open"},
		},
		{
			name:            "OpenIncludesCustomActiveCategory",
			filter:          types.WorkFilter{Status: types.StatusOpen},
			wantClause:      "status IN (SELECT name FROM custom_statuses WHERE category = 'active')",
			rejectClause:    "status IN ('open', 'in_progress')",
			wantLeadingArgs: []any{"open"},
		},
		{
			name:            "NonOpenSingularStatusStaysExact",
			filter:          types.WorkFilter{Status: types.StatusInProgress},
			wantClause:      "status = ?",
			rejectClause:    "custom_statuses",
			wantLeadingArgs: []any{"in_progress"},
		},
		{
			name:         "EmptyFilterLegacyDefault",
			filter:       types.WorkFilter{},
			wantClause:   "status IN ('open', 'in_progress')",
			rejectClause: "status = ?",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			where, args, err := BuildReadyWorkWhere(tt.filter, IssuesFilterTables, ReadyWorkWhereInputs{})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(where, tt.wantClause) {
				t.Errorf("status clause %q missing.\n where = %s", tt.wantClause, where)
			}
			if tt.rejectClause != "" && strings.Contains(where, tt.rejectClause) {
				t.Errorf("unexpected status clause %q present.\n where = %s", tt.rejectClause, where)
			}
			if len(args) < len(tt.wantLeadingArgs) {
				t.Fatalf("args = %v, want at least the %d leading status args %v", args, len(tt.wantLeadingArgs), tt.wantLeadingArgs)
			}
			for i, want := range tt.wantLeadingArgs {
				if args[i] != want {
					t.Errorf("args[%d] = %v, want %v (status args must lead)", i, args[i], want)
				}
			}
		})
	}
}

// TestOptionalWispTable pins the set a wisp query may treat as "no wisps".
// leases and wisp_labels are joined or hydrated by that query but are not the
// wisp plane being absent, so tolerating them turns a broken database into an
// empty result.
func TestOptionalWispTable(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"wisps", "wisp_dependencies", "WISPS"} {
		if !OptionalWispTable(name) {
			t.Errorf("OptionalWispTable(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"leases", "wisp_labels", "issues", "labels", "", "wisp"} {
		if OptionalWispTable(name) {
			t.Errorf("OptionalWispTable(%q) = true, want false", name)
		}
	}
}

// TestColumnNames pins the split the readable-schema check depends on: every
// entry of the row projection comes back bare, with arrival_seq last, and
// QualifyColumns rebuilds the list from the same entries.
func TestColumnNames(t *testing.T) {
	t.Parallel()

	names := ColumnNames(IssueBaseColumns)
	if got, want := names[0], "id"; got != want {
		t.Errorf("first column = %q, want %q", got, want)
	}
	if got, want := names[len(names)-1], "arrival_seq"; got != want {
		t.Errorf("last column = %q, want %q", got, want)
	}
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, " \t\n,") {
			t.Errorf("ColumnNames entry %q is not a bare column name", name)
		}
	}
	if got, want := QualifyColumns(IssueBaseColumns, "i."), "i."+strings.Join(names, ", i."); got != want {
		t.Errorf("QualifyColumns = %q, want %q", got, want)
	}
}

// TestDeferredParentPredicate pins the joined-row form of the deferred-parent
// rule (GH#7300): a parent is deferred by its deferred status, which plain
// `bd defer` sets with no date, or by a defer_until still in the future.
func TestDeferredParentPredicate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		alias string
		want  string
	}{
		{"parent", "(parent.status = 'deferred' OR (parent.defer_until IS NOT NULL AND parent.defer_until > UTC_TIMESTAMP()))"},
		{"", "(status = 'deferred' OR (defer_until IS NOT NULL AND defer_until > UTC_TIMESTAMP()))"},
	}
	for _, tc := range cases {
		if got := DeferredParentPredicate(tc.alias); got != tc.want {
			t.Errorf("DeferredParentPredicate(%q) =\n  %s\nwant\n  %s", tc.alias, got, tc.want)
		}
	}
}

// TestAnyDeferredParentSQL pins the existence form: one EXISTS per branch of
// the rule, so each leg can range-scan its own index rather than relying on
// the planner to merge two indexes for an OR inside one WHERE.
func TestAnyDeferredParentSQL(t *testing.T) {
	t.Parallel()

	for _, table := range []string{"issues", "wisps"} {
		want := "(EXISTS (SELECT 1 FROM " + table + " WHERE status = 'deferred')" +
			" OR EXISTS (SELECT 1 FROM " + table + " WHERE defer_until IS NOT NULL AND defer_until > UTC_TIMESTAMP()))"
		if got := AnyDeferredParentSQL(table); got != want {
			t.Errorf("AnyDeferredParentSQL(%q) =\n  %s\nwant\n  %s", table, got, want)
		}
	}
}
