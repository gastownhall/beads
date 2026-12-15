//go:build cgo

package embeddeddolt_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// TestEmbeddedCrossPrefixLocalBlocksReadiness: a blocks edge whose target has
// another prefix but lives in this same database must block readiness
// (GH#8299). The prefix mismatch alone must not route it to
// depends_on_external, where readiness never sees it.
func TestEmbeddedCrossPrefixLocalBlocksReadiness(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()

	const dependent, blocker = "a-x1", "b-y1"
	for _, id := range []string{dependent, blocker} {
		issue := &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
		if err := te.store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("CreateIssue %s: %v", id, err)
		}
	}
	if err := te.store.AddDependency(ctx, &types.Dependency{IssueID: dependent, DependsOnID: blocker, Type: types.DepBlocks}, "tester"); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}

	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", dependent, blocker, "depends_on_issue_id")
	assertCrossPrefixIsBlocked(t, ctx, te, "issues", dependent, 1)
	if crossPrefixReady(t, ctx, te, dependent) {
		t.Fatalf("%s is ready while its local blocker %s is open", dependent, blocker)
	}
	blocked, err := te.store.GetBlockedIssues(ctx, types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetBlockedIssues: %v", err)
	}
	explained := false
	for _, issue := range blocked {
		if issue.ID == dependent {
			explained = slices.Contains(issue.BlockedBy, blocker)
			if !explained {
				t.Errorf("%s blocked_by = %v, want it to name %s", dependent, issue.BlockedBy, blocker)
			}
		}
	}
	if !explained {
		t.Fatalf("GetBlockedIssues does not explain %s as blocked by %s", dependent, blocker)
	}

	if err := te.store.CloseIssue(ctx, blocker, "done", "tester", ""); err != nil {
		t.Fatalf("CloseIssue %s: %v", blocker, err)
	}
	assertCrossPrefixIsBlocked(t, ctx, te, "issues", dependent, 0)
	if !crossPrefixReady(t, ctx, te, dependent) {
		t.Fatalf("%s is not ready after its only blocker %s closed", dependent, blocker)
	}
}

// assertCrossPrefixEdgeColumn checks that the edge from source to target holds
// its target in column and in no other typed target column.
func assertCrossPrefixEdgeColumn(t *testing.T, ctx context.Context, te *testEnv, table, source, target, column string) {
	t.Helper()
	var issueCol, wispCol, externalCol *string
	te.queryScalar(t, ctx,
		"SELECT depends_on_issue_id, depends_on_wisp_id, depends_on_external FROM "+table+
			" WHERE issue_id = ? AND COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external) = ?",
		[]any{source, target}, &issueCol, &wispCol, &externalCol)
	got := map[string]*string{"depends_on_issue_id": issueCol, "depends_on_wisp_id": wispCol, "depends_on_external": externalCol}
	for col, value := range got {
		switch {
		case col == column && (value == nil || *value != target):
			t.Errorf("%s edge %s -> %s: %s = %v, want %s", table, source, target, col, value, target)
		case col != column && value != nil:
			t.Errorf("%s edge %s -> %s: %s = %q, want NULL (target belongs in %s)", table, source, target, col, *value, column)
		}
	}
}

func assertCrossPrefixIsBlocked(t *testing.T, ctx context.Context, te *testEnv, table, id string, want int) {
	t.Helper()
	var got int
	te.queryScalar(t, ctx, "SELECT is_blocked FROM "+table+" WHERE id = ?", []any{id}, &got)
	if got != want {
		t.Errorf("%s.is_blocked for %s = %d, want %d", table, id, got, want)
	}
}

func crossPrefixReady(t *testing.T, ctx context.Context, te *testEnv, id string) bool {
	t.Helper()
	ready, err := te.store.GetReadyWork(ctx, types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	return slices.ContainsFunc(ready, func(issue *types.Issue) bool { return issue.ID == id })
}

// TestEmbeddedCrossPrefixWispTargetBlocksLikeASamePrefixWisp: an active wisp of
// another prefix is a local wisp target (GH#8299). From an issue source and
// from a wisp source the edge files it in depends_on_wisp_id, and the source's
// blocked state follows it exactly as it follows a same-prefix wisp.
func TestEmbeddedCrossPrefixWispTargetBlocksLikeASamePrefixWisp(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()

	const crossWisp, sameWisp = "b-xw1", "a-sw1"
	type pair struct {
		source, table, sourceTable, target string
	}
	pairs := []pair{
		{"a-xi1", "dependencies", "issues", crossWisp},
		{"a-xws1", "wisp_dependencies", "wisps", crossWisp},
		{"a-si1", "dependencies", "issues", sameWisp},
		{"a-sws1", "wisp_dependencies", "wisps", sameWisp},
	}
	for _, seed := range []struct {
		id        string
		ephemeral bool
	}{
		{crossWisp, true}, {sameWisp, true},
		{"a-xi1", false}, {"a-xws1", true}, {"a-si1", false}, {"a-sws1", true},
	} {
		issue := &types.Issue{ID: seed.id, Title: seed.id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: seed.ephemeral}
		if err := te.store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("CreateIssue %s: %v", seed.id, err)
		}
	}
	for _, p := range pairs {
		if err := te.store.AddDependency(ctx, &types.Dependency{IssueID: p.source, DependsOnID: p.target, Type: types.DepBlocks}, "tester"); err != nil {
			t.Fatalf("AddDependency %s -> %s: %v", p.source, p.target, err)
		}
		assertCrossPrefixEdgeColumn(t, ctx, te, p.table, p.source, p.target, "depends_on_wisp_id")
		assertCrossPrefixIsBlocked(t, ctx, te, p.sourceTable, p.source, 1)
	}

	for _, id := range []string{crossWisp, sameWisp} {
		if err := te.store.CloseIssue(ctx, id, "done", "tester", ""); err != nil {
			t.Fatalf("CloseIssue %s: %v", id, err)
		}
	}
	for _, p := range pairs {
		assertCrossPrefixIsBlocked(t, ctx, te, p.sourceTable, p.source, 0)
	}
}

// TestEmbeddedCrossPrefixBatchCreate: a batch create whose edges target local
// issues of another prefix — one created earlier, one created in the same
// batch — files both in depends_on_issue_id, so they gate readiness (GH#8299).
func TestEmbeddedCrossPrefixBatchCreate(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()

	const existing, inBatch, source = "c-pre1", "b-new1", "a-bsrc1"
	// Batch create validates explicit ids against the configured prefixes.
	if err := te.store.SetConfig(ctx, "allowed_prefixes", "b,c"); err != nil {
		t.Fatalf("SetConfig allowed_prefixes: %v", err)
	}
	if err := te.store.CreateIssue(ctx, &types.Issue{ID: existing, Title: existing, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}, "tester"); err != nil {
		t.Fatalf("CreateIssue %s: %v", existing, err)
	}
	batch := []*types.Issue{
		{ID: inBatch, Title: inBatch, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
		{ID: source, Title: source, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Dependencies: []*types.Dependency{
			{DependsOnID: existing, Type: types.DepBlocks},
			{DependsOnID: inBatch, Type: types.DepBlocks},
		}},
	}
	if err := te.store.CreateIssues(ctx, batch, "tester"); err != nil {
		t.Fatalf("CreateIssues: %v", err)
	}

	for _, target := range []string{existing, inBatch} {
		assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", source, target, "depends_on_issue_id")
	}
	assertCrossPrefixIsBlocked(t, ctx, te, "issues", source, 1)
	if crossPrefixReady(t, ctx, te, source) {
		t.Fatalf("%s is ready while its local blockers %s and %s are open", source, existing, inBatch)
	}
}

// TestEmbeddedCrossPrefixImportBatchTargetAfterSources: an import-shaped
// batch (SkipPrefixValidation, explicit foreign-prefix ids) whose sources
// block on a pre-existing cross-prefix target and on one created later in
// the same batch files both edges in depends_on_issue_id. The dependency pass
// runs after every row of the batch is written, so the batch's presence reads
// see the target even though it follows its source (GH#8299).
func TestEmbeddedCrossPrefixImportBatchTargetAfterSources(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()

	if err := te.store.CreateIssue(ctx, &types.Issue{
		ID: "b-pre", Title: "pre-existing cross-prefix target", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
	}, "tester"); err != nil {
		t.Fatalf("CreateIssue b-pre: %v", err)
	}
	batch := []*types.Issue{
		{ID: "a-isrc1", Title: "import source one", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
			Dependencies: []*types.Dependency{{DependsOnID: "b-pre", Type: types.DepBlocks}}},
		{ID: "a-isrc2", Title: "import source two", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
			Dependencies: []*types.Dependency{{DependsOnID: "b-itgt", Type: types.DepBlocks}}},
		{ID: "b-itgt", Title: "cross-prefix target created after its source", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
	}
	if err := te.store.CreateIssuesWithFullOptions(ctx, batch, "tester", storage.BatchCreateOptions{
		SkipPrefixValidation: true,
	}); err != nil {
		t.Fatalf("CreateIssuesWithFullOptions: %v", err)
	}

	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", "a-isrc1", "b-pre", "depends_on_issue_id")
	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", "a-isrc2", "b-itgt", "depends_on_issue_id")
}

// TestEmbeddedCrossPrefixRepoRemoveKeepsEdgesOntoItsIssues: `bd repo remove`
// (DeleteIssuesBySourceRepo) drops a hydrated repo's issues from this
// database, not from the repo. An edge from this database's own issue or wisp
// onto one of them with another prefix is local while the issue is here
// (GH#8299), and outlives it as the unverified external edge every such edge
// was before: the row keeps its id, type and metadata, its source stops being
// blocked by it, and no dep_remove is journaled for it. Re-syncing the repo
// could not restore it, since the repo's export does not carry it. An edge
// onto a removed issue of the source's own prefix still cascades, as do the
// removed issues' own edges, and each of those is journaled as removed.
func TestEmbeddedCrossPrefixRepoRemoveKeepsEdgesOntoItsIssues(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()
	te.store.SetEventsJournalEnabled(true)
	if err := te.store.EventsJournalActivationError(); err != nil {
		t.Fatalf("activate the events journal: %v", err)
	}

	const repo = "../repo-b"
	const ownIssue, ownWisp, ownSame = "a-rown1", "a-rownw1", "a-rown2"
	const hydrated, hydratedSame = "b-rhyd1", "a-rhyd2"
	for _, seed := range []struct {
		id        string
		ephemeral bool
	}{{ownIssue, false}, {ownWisp, true}, {ownSame, false}} {
		issue := &types.Issue{ID: seed.id, Title: seed.id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: seed.ephemeral}
		if err := te.store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("CreateIssue %s: %v", seed.id, err)
		}
	}
	// Hydrate the way `bd repo sync` does: the repo's own ids, whatever their
	// prefix, tagged with the repo they came from.
	if err := te.store.CreateIssuesWithFullOptions(ctx, []*types.Issue{
		{ID: hydrated, Title: hydrated, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, SourceRepo: repo},
		{ID: hydratedSame, Title: hydratedSame, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, SourceRepo: repo},
	}, "repo-sync", storage.BatchCreateOptions{SkipPrefixValidation: true}); err != nil {
		t.Fatalf("hydrate %s: %v", repo, err)
	}
	for _, dep := range []*types.Dependency{
		{IssueID: ownIssue, DependsOnID: hydrated, Type: types.DepBlocks, Metadata: `{"origin":"primary"}`},
		{IssueID: ownWisp, DependsOnID: hydrated, Type: types.DepBlocks},
		{IssueID: ownSame, DependsOnID: hydratedSame, Type: types.DepBlocks},
		{IssueID: hydrated, DependsOnID: ownSame, Type: types.DepBlocks},
	} {
		if err := te.store.AddDependency(ctx, dep, "tester"); err != nil {
			t.Fatalf("AddDependency %s -> %s: %v", dep.IssueID, dep.DependsOnID, err)
		}
	}
	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", ownIssue, hydrated, "depends_on_issue_id")
	assertCrossPrefixIsBlocked(t, ctx, te, "issues", ownIssue, 1)
	assertCrossPrefixIsBlocked(t, ctx, te, "wisps", ownWisp, 1)

	edgeRows := func(table, source, target string) int {
		t.Helper()
		var n int
		te.queryScalar(t, ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE issue_id = ? AND COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external) = ?",
			[]any{source, target}, &n)
		return n
	}
	before, err := te.store.ReadEventsJournalPage(ctx, 0, 0)
	if err != nil {
		t.Fatalf("ReadEventsJournalPage: %v", err)
	}
	n, err := te.store.DeleteIssuesBySourceRepo(ctx, repo)
	if err != nil {
		t.Fatalf("DeleteIssuesBySourceRepo: %v", err)
	}
	if n != 2 {
		t.Fatalf("DeleteIssuesBySourceRepo removed %d issue(s), want 2", n)
	}

	for _, kept := range []struct{ table, source string }{{"dependencies", ownIssue}, {"wisp_dependencies", ownWisp}} {
		if rows := edgeRows(kept.table, kept.source, hydrated); rows != 1 {
			t.Fatalf("%s edge %s -> %s has %d row(s) after %s was removed, want 1", kept.table, kept.source, hydrated, rows, repo)
		}
		assertCrossPrefixEdgeColumn(t, ctx, te, kept.table, kept.source, hydrated, "depends_on_external")
	}
	var id, depType, metadata string
	te.queryScalar(t, ctx,
		"SELECT id, type, metadata FROM dependencies WHERE issue_id = ? AND depends_on_external = ?",
		[]any{ownIssue, hydrated}, &id, &depType, &metadata)
	if want := depid.New(ownIssue, hydrated); id != want {
		t.Errorf("kept edge id = %s, want %s (depid of its source and target)", id, want)
	}
	if depType != string(types.DepBlocks) || !strings.Contains(metadata, "primary") {
		t.Errorf("kept edge type = %q, metadata = %q, want blocks with its {\"origin\":\"primary\"}", depType, metadata)
	}
	assertCrossPrefixIsBlocked(t, ctx, te, "issues", ownIssue, 0)
	assertCrossPrefixIsBlocked(t, ctx, te, "wisps", ownWisp, 0)
	for _, edge := range [][2]string{{ownSame, hydratedSame}, {hydrated, ownSame}} {
		if rows := edgeRows("dependencies", edge[0], edge[1]); rows != 0 {
			t.Errorf("edge %s -> %s has %d row(s) after %s was removed, want it cascaded", edge[0], edge[1], rows, repo)
		}
	}

	page, err := te.store.ReadEventsJournalPage(ctx, before.Head, 0)
	if err != nil {
		t.Fatalf("ReadEventsJournalPage after the removal: %v", err)
	}
	var removals []string
	for _, row := range page.Rows {
		if row.Op != string(issueops.EventDepRemove) {
			continue
		}
		var dep issueops.EventDep
		if err := json.Unmarshal([]byte(row.DepJSON), &dep); err != nil {
			t.Fatalf("decode dep_remove payload %q: %v", row.DepJSON, err)
		}
		removals = append(removals, row.IssueID+" -> "+dep.Target)
	}
	slices.Sort(removals)
	if want := []string{ownSame + " -> " + hydratedSame, hydrated + " -> " + ownSame}; !slices.Equal(removals, want) {
		t.Errorf("journaled dep_remove = %v, want %v (the kept edges record no removal)", removals, want)
	}
}

// TestEmbeddedCrossPrefixCreateRefusesABlockerInItsOwnHierarchy: a create
// batch whose blocking edge targets a local grandparent of another prefix —
// an ancestry the same batch completes with parent-child edges declared after
// it — is a hierarchy conflict like any other (GH#8299). Without the skip
// option the batch is refused and writes nothing; with it, only the blocking
// edge is skipped and reported.
func TestEmbeddedCrossPrefixCreateRefusesABlockerInItsOwnHierarchy(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()
	if err := te.store.SetConfig(ctx, "allowed_prefixes", "b"); err != nil {
		t.Fatalf("SetConfig allowed_prefixes: %v", err)
	}

	const grand, parent, child = "b-hg1", "a-hp1", "a-hc1"
	batch := func() []*types.Issue {
		return []*types.Issue{
			{ID: child, Title: child, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Dependencies: []*types.Dependency{
				{DependsOnID: grand, Type: types.DepBlocks},
				{DependsOnID: parent, Type: types.DepParentChild},
			}},
			{ID: parent, Title: parent, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Dependencies: []*types.Dependency{
				{DependsOnID: grand, Type: types.DepParentChild},
			}},
			{ID: grand, Title: grand, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeEpic},
		}
	}
	countEdge := func(source, target string) int {
		t.Helper()
		var n int
		te.queryScalar(t, ctx,
			"SELECT COUNT(*) FROM dependencies WHERE issue_id = ? AND COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external) = ?",
			[]any{source, target}, &n)
		return n
	}

	err := te.store.CreateIssues(ctx, batch(), "tester")
	var conflict *domain.DependencyHierarchyConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("CreateIssues error = %v, want *DependencyHierarchyConflictError", err)
	}
	if conflict.IssueID != child || conflict.BlockerID != grand || !conflict.BlockerIsAncestor {
		t.Errorf("conflict = %#v, want %s gated on its ancestor %s", conflict, child, grand)
	}
	if n := countEdge(child, grand); n != 0 {
		t.Fatalf("refused batch stored %d blocking edge(s) %s -> %s, want 0", n, child, grand)
	}

	var skipped []string
	if err := te.store.CreateIssuesWithFullOptions(ctx, batch(), "tester", storage.BatchCreateOptions{
		SkipDependencyValidationErrors: true,
		OnSkippedDependency: func(issueID, dependsOnID, _ string) {
			skipped = append(skipped, issueID+" -> "+dependsOnID)
		},
	}); err != nil {
		t.Fatalf("CreateIssuesWithFullOptions(skip validation errors): %v", err)
	}
	if want := []string{child + " -> " + grand}; !slices.Equal(skipped, want) {
		t.Errorf("skipped edges = %v, want %v", skipped, want)
	}
	if n := countEdge(child, grand); n != 0 {
		t.Errorf("skip-mode batch stored %d blocking edge(s) %s -> %s, want 0", n, child, grand)
	}
	for _, edge := range [][2]string{{child, parent}, {parent, grand}} {
		if n := countEdge(edge[0], edge[1]); n != 1 {
			t.Errorf("parent-child edge %s -> %s stored %d time(s), want 1", edge[0], edge[1], n)
		}
	}
}

// TestEmbeddedCrossPrefixUpsertedBlockerStatusChangeRecomputesDependents: bd
// repo sync and bd import rewrite stored rows through the batch upsert. When
// the upsert moves a blocker between open and closed, what depends on it is
// recomputed, as bd close and bd reopen recompute it. A blocks edge onto a
// hydrated issue of another prefix blocks since GH#8299, so without this a
// blocker closed in its own repository left its dependent out of bd ready
// until bd recompute-blocked, and one reopened there left it ready. A
// same-prefix issue and a wisp that an import rewrites had the same gap.
func TestEmbeddedCrossPrefixUpsertedBlockerStatusChangeRecomputesDependents(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	te := newTestEnv(t, "a")
	ctx := t.Context()

	pairs := []struct {
		dependent, blocker string
		wisp               bool
	}{
		{"a-updep1", "b-upblk1", false}, // a hydrated issue of another prefix
		{"a-updep2", "a-upblk2", false}, // a same-prefix issue an import rewrites
		{"a-updep3", "a-upblk3", true},  // a wisp an import rewrites
	}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	step := 0
	upsertBlockers := func(status types.Status) {
		t.Helper()
		step++
		at := created.Add(time.Duration(step) * time.Hour)
		var batch []*types.Issue
		for _, p := range pairs {
			blocker := &types.Issue{
				ID: p.blocker, Title: p.blocker, Status: status, Priority: 2, IssueType: types.TypeTask,
				Ephemeral: p.wisp, SourceRepo: "../other", CreatedAt: created, UpdatedAt: at,
			}
			if status == types.StatusClosed {
				blocker.ClosedAt = &at
			}
			batch = append(batch, blocker)
		}
		if err := te.store.CreateIssuesWithFullOptions(ctx, batch, "repo-sync", storage.BatchCreateOptions{
			SkipPrefixValidation:           true,
			SkipDependencyValidationErrors: true,
		}); err != nil {
			t.Fatalf("upsert the blockers %s: %v", status, err)
		}
	}
	assertDependents := func(when string, wantBlocked bool) {
		t.Helper()
		want := 0
		if wantBlocked {
			want = 1
		}
		for _, p := range pairs {
			assertCrossPrefixIsBlocked(t, ctx, te, "issues", p.dependent, want)
			if ready := crossPrefixReady(t, ctx, te, p.dependent); ready == wantBlocked {
				t.Errorf("%s: %s ready = %v, want %v (blocker %s)", when, p.dependent, ready, !wantBlocked, p.blocker)
			}
		}
	}

	upsertBlockers(types.StatusOpen)
	for _, p := range pairs {
		if err := te.store.CreateIssue(ctx, &types.Issue{
			ID: p.dependent, Title: p.dependent, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
		}, "tester"); err != nil {
			t.Fatalf("CreateIssue %s: %v", p.dependent, err)
		}
		if err := te.store.AddDependency(ctx, &types.Dependency{IssueID: p.dependent, DependsOnID: p.blocker, Type: types.DepBlocks}, "tester"); err != nil {
			t.Fatalf("AddDependency %s -> %s: %v", p.dependent, p.blocker, err)
		}
	}
	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", "a-updep1", "b-upblk1", "depends_on_issue_id")
	assertCrossPrefixEdgeColumn(t, ctx, te, "dependencies", "a-updep3", "a-upblk3", "depends_on_wisp_id")
	assertDependents("blockers open", true)

	upsertBlockers(types.StatusClosed)
	assertDependents("after the upsert closed the blockers", false)

	upsertBlockers(types.StatusOpen)
	assertDependents("after the upsert reopened the blockers", true)
}
