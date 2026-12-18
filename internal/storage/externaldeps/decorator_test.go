package externaldeps

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

type fakeStore struct {
	storage.DoltStorage
	ready       []*types.Issue
	blocked     []*types.BlockedIssue
	tree        []*types.TreeNode
	deps        map[string][]*types.Dependency
	labels      map[string][]*types.Issue
	labelErr    error
	claimed     []string
	isBlocked   bool
	blockerIDs  []string
	closed      []string
	lifecycle   publicops.Lifecycle
	batch       *fakeBatchCloser
	applier     *fakeBatchApplier
	enforced    bool
	enforcedErr error
	// liveProbes records storage.LivePolicyProbe for every policy probe, in
	// order.
	liveProbes []bool

	excludeIDsUnsupported bool
	// defaultPage, when positive, is how many rows a zero-Limit ready listing
	// returns, while GetReadyWorkWithCountsAndTotal's total still counts the
	// whole set: the shape httpclient.Store had while its wire omitted a zero
	// limit and the server answered with its default page. That store now
	// bounds an unlimited read itself, but the decorator still judges a window
	// by the rows that came back, which this keeps pinned. Zero keeps the SQL
	// stores' meaning, every row.
	defaultPage int
	// readyFilters records every GetReadyWorkWithCountsAndTotal filter, in
	// order.
	readyFilters []types.WorkFilter
}

func (f *fakeStore) IssueLifecycle() (publicops.Lifecycle, error) { return f.lifecycle, nil }

// ServerEnforcesExternalDependencyPolicy makes every fakeStore satisfy
// storage.ExternalDependencyPolicyProber. Defaulting to (false, nil) keeps
// every existing test's raw store on today's client-side-enforcement path
// unchanged; enforced:true is set explicitly only by the test below that
// pins loadBlockingState's skip branch.
func (f *fakeStore) ServerEnforcesExternalDependencyPolicy(ctx context.Context) (bool, error) {
	f.liveProbes = append(f.liveProbes, storage.LivePolicyProbe(ctx))
	return f.enforced, f.enforcedErr
}

// ExcludeIDsUnsupported likewise makes every fakeStore satisfy
// storage.ExcludeIDsUnsupportedStore. Defaulting to false keeps every existing
// test's exclusions folded into WorkFilter.ExcludeIDs; excludeIDsUnsupported:
// true models httpclient.Store, whose ready listings refuse ExcludeIDs (see
// GetReadyWork below), so the decorator must drop blocked rows client-side.
func (f *fakeStore) ExcludeIDsUnsupported() bool { return f.excludeIDsUnsupported }

// BatchCloser without BatchCloserWithPolicy models a backend that predates
// storage.PolicyBatchCloserSource.
func (f *fakeStore) BatchCloser() (publicops.BatchCloser, error) { return f.batch, nil }

type fakeBatchCloser struct{ closed int }

func (f *fakeBatchCloser) CloseBatch(_ context.Context, request publicops.CloseBatchRequest) (publicops.CloseBatchResult, error) {
	f.closed++
	return publicops.CloseBatchResult{Outcomes: make([]publicops.CloseOutcome, len(request.Items))}, nil
}

func (f *fakeStore) BatchApplier() (publicops.BatchApplier, error) { return f.applier, nil }

func (f *fakeStore) BatchApplierWithPolicy(policy storage.BatchClosePolicy) (publicops.BatchApplier, error) {
	f.applier.policy = policy
	f.applier.policied = true
	return f.applier, nil
}

type fakeBatchApplier struct {
	applied  int
	policy   storage.BatchClosePolicy
	policied bool
}

func (f *fakeBatchApplier) ApplyBatch(_ context.Context, request publicops.ApplyBatchRequest) (publicops.ApplyBatchResult, error) {
	f.applied++
	return publicops.ApplyBatchResult{Items: make([]publicops.ItemResult, len(request.Items))}, nil
}

type fakeLifecycle struct {
	publicops.Lifecycle
	closed  int
	updated int
}

func (f *fakeLifecycle) Close(context.Context, publicops.CloseRequest) (publicops.CloseResult, error) {
	f.closed++
	return publicops.CloseResult{}, nil
}

func (f *fakeLifecycle) Update(context.Context, publicops.UpdateRequest) (publicops.UpdateResult, error) {
	f.updated++
	return publicops.UpdateResult{}, nil
}

func (f *fakeStore) GetReadyWork(_ context.Context, filter types.WorkFilter) ([]*types.Issue, error) {
	candidates, err := f.readyCandidates(filter)
	if err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = f.defaultPage
	}
	return page(candidates, filter.Offset, limit), nil
}

// readyCandidates is the whole ready set filter admits, before paging.
func (f *fakeStore) readyCandidates(filter types.WorkFilter) ([]*types.Issue, error) {
	if f.excludeIDsUnsupported && len(filter.ExcludeIDs) > 0 {
		return nil, errors.New("fakeStore: ExcludeIDs cannot be expressed")
	}
	candidates := make([]*types.Issue, 0, len(f.ready))
	for _, issue := range f.ready {
		if !slices.Contains(filter.ExcludeIDs, issue.ID) {
			candidates = append(candidates, issue)
		}
	}
	return candidates, nil
}

func (f *fakeStore) GetReadyWorkWithCounts(ctx context.Context, filter types.WorkFilter) ([]*types.IssueWithCounts, error) {
	issues, err := f.GetReadyWork(ctx, filter)
	if err != nil {
		return nil, err
	}
	result := make([]*types.IssueWithCounts, 0, len(issues))
	for _, issue := range issues {
		result = append(result, &types.IssueWithCounts{Issue: issue})
	}
	return result, nil
}

func (f *fakeStore) GetReadyWorkWithCountsAndTotal(ctx context.Context, filter types.WorkFilter) ([]*types.IssueWithCounts, int, error) {
	f.readyFilters = append(f.readyFilters, filter)
	items, err := f.GetReadyWorkWithCounts(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	all, err := f.readyCandidates(filter)
	if err != nil {
		return nil, 0, err
	}
	return items, len(all), nil
}

func (f *fakeStore) GetBlockedIssues(_ context.Context, _ types.WorkFilter) ([]*types.BlockedIssue, error) {
	return slices.Clone(f.blocked), nil
}

func (f *fakeStore) IsBlocked(_ context.Context, _ string) (bool, []string, error) {
	return f.isBlocked, slices.Clone(f.blockerIDs), nil
}

func (f *fakeStore) IsBlockedBatch(_ context.Context, ids []string) (map[string]bool, error) {
	result := make(map[string]bool, len(ids))
	for _, id := range ids {
		result[id] = f.isBlocked
	}
	return result, nil
}

// BlockingAnnotator serves the decoration a local backend derives for these
// rows: no local blockers, and when asked, isBlocked as each row's stored
// flag.
func (f *fakeStore) BlockingAnnotator() (publicops.BlockingAnnotator, error) {
	return localAnnotator{f}, nil
}

type localAnnotator struct{ f *fakeStore }

func (a localAnnotator) AnnotateBlocking(ctx context.Context, req publicops.BlockingRequest) (publicops.BlockingResult, error) {
	items := make([]publicops.IssueBlocking, 0, len(req.IDs))
	for _, id := range req.IDs {
		item := publicops.IssueBlocking{ID: id}
		if issue, _ := a.f.GetIssue(ctx, id); issue != nil && req.IncludeIsBlocked {
			item.IsBlocked = boolPtr(a.f.isBlocked)
		}
		items = append(items, item)
	}
	return publicops.BlockingResult{Items: items}, nil
}

func (f *fakeStore) CloseIssueChecked(ctx context.Context, id, _ string, _ storage.CloseIssueOptions) (storage.CloseIssueResult, error) {
	issue, err := f.GetIssue(ctx, id)
	if err != nil {
		return storage.CloseIssueResult{}, err
	}
	if issue == nil {
		return storage.CloseIssueResult{}, storage.ErrNotFound
	}
	if issue.Status == types.StatusClosed {
		return storage.CloseIssueResult{Unchanged: true}, nil
	}
	issue.Status = types.StatusClosed
	f.closed = append(f.closed, id)
	return storage.CloseIssueResult{}, nil
}

func (f *fakeStore) GetAllDependencyRecords(_ context.Context) (map[string][]*types.Dependency, error) {
	return f.deps, nil
}

func (f *fakeStore) GetExternalBlockingDependencyRecords(_ context.Context) (map[string][]*types.Dependency, error) {
	return f.deps, nil
}

func (f *fakeStore) GetDependencyRecordsForIssues(_ context.Context, issueIDs []string) (map[string][]*types.Dependency, error) {
	result := make(map[string][]*types.Dependency)
	for _, id := range issueIDs {
		result[id] = f.deps[id]
	}
	return result, nil
}

func (f *fakeStore) GetIssuesByLabel(_ context.Context, label string) ([]*types.Issue, error) {
	if f.labelErr != nil {
		return nil, f.labelErr
	}
	return f.labels[label], nil
}

func (f *fakeStore) GetDependencyTree(_ context.Context, _ string, _ int, _ bool, _ bool) ([]*types.TreeNode, error) {
	return slices.Clone(f.tree), nil
}

func (f *fakeStore) ClaimIssue(_ context.Context, id, actor string) error {
	for _, issue := range f.ready {
		if issue.ID == id {
			if issue.Assignee != "" {
				return storage.ErrAlreadyClaimed
			}
			issue.Assignee = actor
			issue.Status = types.StatusInProgress
			f.claimed = append(f.claimed, id)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) ClaimReadyIssue(ctx context.Context, filter types.WorkFilter, actor string) (*types.Issue, error) {
	filter.Limit = 1
	issues, err := f.GetReadyWork(ctx, filter)
	if err != nil || len(issues) == 0 {
		return nil, err
	}
	if err := f.ClaimIssue(ctx, issues[0].ID, actor); err != nil {
		return nil, err
	}
	return f.GetIssue(ctx, issues[0].ID)
}

func (f *fakeStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	for _, issue := range f.ready {
		if issue.ID == id {
			return issue, nil
		}
	}
	for _, blocked := range f.blocked {
		if blocked.ID == id {
			return &blocked.Issue, nil
		}
	}
	return nil, nil
}

func (f *fakeStore) GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	result := make([]*types.Issue, 0, len(ids))
	for _, id := range ids {
		issue, err := f.GetIssue(ctx, id)
		if err != nil {
			return nil, err
		}
		if issue != nil {
			result = append(result, issue)
		}
	}
	return result, nil
}

func (f *fakeStore) Close() error { return nil }

func page[T any](items []*T, offset, limit int) []*T {
	if offset >= len(items) {
		return nil
	}
	if offset < 0 {
		offset = 0
	}
	end := len(items)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	return slices.Clone(items[offset:end])
}

func issue(id string) *types.Issue {
	return &types.Issue{ID: id, Title: id, Status: types.StatusOpen, IssueType: types.TypeTask}
}

func blockedIssueIDs(items []*types.BlockedIssue) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

func externalDep(source, ref string, depType types.DependencyType) *types.Dependency {
	return &types.Dependency{IssueID: source, DependsOnID: ref, Type: depType}
}

func testStore(raw storage.DoltStorage, foreign *fakeStore, configured bool) *Store {
	return New(
		raw,
		func(project ProjectName) (string, bool) {
			if !configured || project != "remote" {
				return "", false
			}
			return "/projects/remote", true
		},
		func(_ context.Context, path string) (storage.DoltStorage, error) {
			if path != "/projects/remote" {
				return nil, errors.New("unexpected path")
			}
			return foreign, nil
		},
	)
}

func TestGetReadyWorkFiltersExternalBlockerAndFillsPage(t *testing.T) {
	a, b, c := issue("be-a"), issue("be-b"), issue("be-c")
	raw := &fakeStore{
		ready: []*types.Issue{a, b, c},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	got, err := store.GetReadyWork(t.Context(), types.WorkFilter{Limit: 2})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if ids := issueIDs(got); !slices.Equal(ids, []string{"be-b", "be-c"}) {
		t.Fatalf("ready IDs = %v, want [be-b be-c]", ids)
	}
}

func TestGetReadyWorkHonorsShippedAndNonBlockingExternalRefs(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	raw := &fakeStore{
		ready: []*types.Issue{a, b},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
			b.ID: {externalDep(b.ID, "external:remote:future", types.DepTracks)},
		},
	}
	foreign := &fakeStore{labels: map[string][]*types.Issue{
		"provides:payments": {{ID: "remote-done", Status: types.StatusClosed}},
	}}
	store := testStore(raw, foreign, true)

	got, err := store.GetReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if ids := issueIDs(got); !slices.Equal(ids, []string{"be-a", "be-b"}) {
		t.Fatalf("ready IDs = %v, want [be-a be-b]", ids)
	}
}

func TestGetReadyWorkFailsClosedForUnconfiguredProject(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{
		ready: []*types.Issue{a},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, false)

	got, err := store.GetReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ready = %v, want no issues", issueIDs(got))
	}
}

// TestLoadBlockingStateSkipsClientSideEnforcementWhenServerReportsItEnforced
// pins design 3.6's skip branch in loadBlockingState (internal/storage/
// externaldeps/decorator.go) on its CURRENT shape: a remote store
// implementing storage.ExternalDependencyPolicyProber that reports
// enforced=true must stop this decorator from applying its own client-side
// exclusion at all. The S6 review's M5 mutation targeted an earlier, cruder
// "skip whenever the backend is remote" implementation that the HIGH-1 fix
// replaced with this probe-based design, so M5's exact mutation target no
// longer exists; this test gives the probe's own skip branch equivalent
// mutation coverage. Nothing else in the suite exercises enforced==true: see
// internal/httpclient/served_external_dependency_policy_test.go, which
// documents exercising only enforced==false against a real served server
// (its harness serves raw roles, so it withholds the capability).
//
// configured=false on the foreign-project locator reproduces the fail-closed
// path from TestGetReadyWorkFailsClosedForUnconfiguredProject: if the
// `if enforced { return blockingState{}, nil }` skip were removed or
// inverted, this would fall through to ordinary client-side enforcement,
// which cannot resolve "remote" and would exclude be-a. Seeing be-a survive
// is therefore proof the skip branch fired.
func TestLoadBlockingStateSkipsClientSideEnforcementWhenServerReportsItEnforced(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{
		ready: []*types.Issue{a},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
		enforced: true,
	}
	store := testStore(raw, &fakeStore{}, false)

	got, err := store.GetReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if ids := issueIDs(got); !slices.Equal(ids, []string{a.ID}) {
		t.Fatalf("ready IDs = %v, want [%s] (a server-enforced probe should skip this decorator's own client-side exclusion)", ids, a.ID)
	}
}

func TestGetReadyWorkFailsClosedWhenForeignReadFails(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
	}}
	store := testStore(raw, &fakeStore{labelErr: errors.New("foreign database unavailable")}, true)

	got, err := store.GetReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ready = %v, want no issues after foreign read failure", issueIDs(got))
	}
}

func TestGetReadyWorkOpensEachForeignProjectOnce(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	raw := &fakeStore{
		ready: []*types.Issue{a, b},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
			b.ID: {externalDep(b.ID, "external:remote:identity", types.DepBlocks)},
		},
	}
	foreign := &fakeStore{}
	openCount := 0
	store := New(
		raw,
		func(ProjectName) (string, bool) { return "/projects/remote", true },
		func(context.Context, string) (storage.DoltStorage, error) {
			openCount++
			return foreign, nil
		},
	)

	if _, err := store.GetReadyWork(t.Context(), types.WorkFilter{}); err != nil {
		t.Fatalf("GetReadyWork: %v", err)
	}
	if openCount != 1 {
		t.Fatalf("foreign project opens = %d, want 1", openCount)
	}
}

func TestClaimReadyIssueSkipsExternalBlocker(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	raw := &fakeStore{
		ready: []*types.Issue{a, b},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	got, err := store.ClaimReadyIssue(t.Context(), types.WorkFilter{}, "worker")
	if err != nil {
		t.Fatalf("ClaimReadyIssue: %v", err)
	}
	if got == nil || got.ID != b.ID {
		t.Fatalf("claimed = %+v, want %s", got, b.ID)
	}
	if !slices.Equal(raw.claimed, []string{b.ID}) {
		t.Fatalf("claim attempts = %v, want [%s]", raw.claimed, b.ID)
	}
}

func TestCountReadyWorkUsesExternalPolicy(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	raw := &fakeStore{
		ready: []*types.Issue{a, b},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	got, err := store.CountReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("CountReadyWork: %v", err)
	}
	if got != 1 {
		t.Fatalf("ready count = %d, want 1", got)
	}
}

// TestReadyPageTotalUsesExternalPolicy: the page `bd ready --json` lists and
// the total it prints beside it must both exclude externally blocked work. The
// decorator embeds the inner store, so without its own override this method
// would pass straight through and count the excluded rows.
func TestReadyPageTotalUsesExternalPolicy(t *testing.T) {
	a, b, c := issue("be-a"), issue("be-b"), issue("be-c")
	raw := &fakeStore{
		ready: []*types.Issue{a, b, c},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	items, total, err := store.GetReadyWorkWithCountsAndTotal(t.Context(), types.WorkFilter{Limit: 1})
	if err != nil {
		t.Fatalf("GetReadyWorkWithCountsAndTotal: %v", err)
	}
	if len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("page = %v, want [%s]", items, b.ID)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (be-a is externally blocked)", total)
	}
}

// TestReadyTotalsAgreeAcrossOutputModes: text `bd ready` sizes a full page
// through the ReadyCounter role, `bd ready --json` through the in-band total.
// With an externally blocked issue present both must exclude it; before the
// decorator overrode ReadyCounter, the text total passed through to the inner
// store and counted it.
func TestReadyTotalsAgreeAcrossOutputModes(t *testing.T) {
	a, b, c := issue("be-a"), issue("be-b"), issue("be-c")
	raw := &fakeStore{
		ready: []*types.Issue{a, b, c},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	counter, err := store.ReadyCounter()
	if err != nil {
		t.Fatalf("ReadyCounter: %v", err)
	}
	text, err := counter.CountReady(t.Context(), publicops.ReadyRequest{})
	if err != nil {
		t.Fatalf("CountReady: %v", err)
	}
	_, jsonTotal, err := store.GetReadyWorkWithCountsAndTotal(t.Context(), types.WorkFilter{Limit: 1})
	if err != nil {
		t.Fatalf("GetReadyWorkWithCountsAndTotal: %v", err)
	}
	if text.Total != 2 || int(text.Total) != jsonTotal {
		t.Fatalf("text total = %d, json total = %d; want both 2 (be-a is externally blocked)", text.Total, jsonTotal)
	}
}

// TestReadyTotalsWhenStoreCannotExpressExcludeIDs pins the path httpclient.Store
// takes: the decorator bumps Limit and drops externally blocked rows
// client-side, and the page, its total, and CountReadyWork must all still
// exclude them. be-a comes back first, ahead of the rows kept — the order in
// which compacting the fetched rows in place once overwrote be-a before the
// total's blocked-row count reached it, so the total came out 3, not 2.
func TestReadyTotalsWhenStoreCannotExpressExcludeIDs(t *testing.T) {
	a, b, c := issue("be-a"), issue("be-b"), issue("be-c")
	raw := &fakeStore{
		ready: []*types.Issue{a, b, c},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
		},
		excludeIDsUnsupported: true,
	}
	store := testStore(raw, &fakeStore{}, true)

	for _, tc := range []struct {
		name    string
		limit   int
		wantIDs []string
	}{
		{name: "unlimited", limit: 0, wantIDs: []string{b.ID, c.ID}},
		// The bumped window (2+1) holds the whole ready set: the total is exact.
		{name: "window holds the set", limit: 2, wantIDs: []string{b.ID, c.ID}},
		// The ready set outgrows the bumped window (1+1): the total is the
		// inner total less every externally blocked issue.
		{name: "set outgrows the window", limit: 1, wantIDs: []string{b.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := types.WorkFilter{Limit: tc.limit}
			issues, err := store.GetReadyWork(t.Context(), filter)
			if err != nil {
				t.Fatalf("GetReadyWork: %v", err)
			}
			if ids := issueIDs(issues); !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("GetReadyWork IDs = %v, want %v", ids, tc.wantIDs)
			}
			rows, total, err := store.GetReadyWorkWithCountsAndTotal(t.Context(), filter)
			if err != nil {
				t.Fatalf("GetReadyWorkWithCountsAndTotal: %v", err)
			}
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			if !slices.Equal(ids, tc.wantIDs) || total != 2 {
				t.Fatalf("page = %v, total = %d; want %v, total 2 (be-a is externally blocked)", ids, total, tc.wantIDs)
			}
		})
	}

	got, err := store.CountReadyWork(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("CountReadyWork: %v", err)
	}
	if got != 2 {
		t.Fatalf("ready count = %d, want 2 (be-a is externally blocked)", got)
	}
}

// TestCountReadyWorkFallbackFetchesABoundedPage pins what CountReadyWork asks
// of a store with no ReadyWorkCounter: a one-row Lite page whose total is the
// store's own count, never a zero Limit. Over http a zero Limit is an
// unlimited read, which would download every ready row to report one number
// and be refused past BEADS_HTTP_UNLIMITED_READ_CAP.
func TestCountReadyWorkFallbackFetchesABoundedPage(t *testing.T) {
	a, b, c := issue("be-a"), issue("be-b"), issue("be-c")
	for _, tc := range []struct {
		name string
		deps map[string][]*types.Dependency
		want int
		// wantFirst is the first fetch's Limit: the one-row page, bumped by
		// every externally blocked id, since this store drops them itself.
		wantFirst int
	}{
		{name: "nothing externally blocked", want: 3, wantFirst: 1},
		{
			name: "one issue externally blocked",
			deps: map[string][]*types.Dependency{
				a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
			},
			want:      2,
			wantFirst: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := &fakeStore{ready: []*types.Issue{a, b, c}, deps: tc.deps, excludeIDsUnsupported: true}
			got, err := testStore(raw, &fakeStore{}, true).CountReadyWork(t.Context(), types.WorkFilter{})
			if err != nil {
				t.Fatalf("CountReadyWork: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ready count = %d, want %d", got, tc.want)
			}
			if len(raw.readyFilters) == 0 {
				t.Fatal("CountReadyWork fetched nothing; the fallback is not on the path")
			}
			if first := raw.readyFilters[0]; first.Limit != tc.wantFirst || !first.Lite {
				t.Errorf("first fetch: Limit %d, Lite %v; want Limit %d, Lite true", first.Limit, first.Lite, tc.wantFirst)
			}
			for i, f := range raw.readyFilters {
				if f.Limit <= 0 {
					t.Errorf("fetch %d asked for every row (Limit %d)", i, f.Limit)
				}
			}
		})
	}
}

// TestReadyTotalsWhenAnUnlimitedFetchComesBackAsOnePage pins the shape
// httpclient.Store once had and an every-row Limit==0 fake hid: the wire
// omitted a zero Limit, the server answered with its default page, and the
// total still counted the whole ready set. CountReadyWork, text-mode bd
// ready's total, fetched with Limit 0 then, so be-z (ready, externally
// blocked, and past that page) stayed in its total because the decorator took
// a zero Limit for a window that held every row. The count now asks for a
// one-row page and the JSON total below still asks with Limit 0: both must
// leave be-z out.
func TestReadyTotalsWhenAnUnlimitedFetchComesBackAsOnePage(t *testing.T) {
	const defaultPage = 100 // workapi.DefaultReadyLimit, the server's page for an omitted limit
	ready := make([]*types.Issue, 0, defaultPage+2)
	for i := range defaultPage + 1 {
		ready = append(ready, issue(fmt.Sprintf("be-%03d", i)))
	}
	z := issue("be-z")
	raw := &fakeStore{
		ready: append(ready, z),
		deps: map[string][]*types.Dependency{
			z.ID: {externalDep(z.ID, "external:remote:payments", types.DepBlocks)},
		},
		excludeIDsUnsupported: true,
		defaultPage:           defaultPage,
	}
	store := testStore(raw, &fakeStore{}, true)
	const want = defaultPage + 1 // every ready issue but be-z

	counter, err := store.ReadyCounter()
	if err != nil {
		t.Fatalf("ReadyCounter: %v", err)
	}
	text, err := counter.CountReady(t.Context(), publicops.ReadyRequest{})
	if err != nil {
		t.Fatalf("CountReady: %v", err)
	}
	if text.Total != want {
		t.Fatalf("text total = %d, want %d (be-z is externally blocked)", text.Total, want)
	}
	// The JSON total must agree, whether the page is unlimited (the server's
	// default page comes back) or the CLI's default limit (bumped by one).
	for _, limit := range []int{0, defaultPage} {
		rows, total, err := store.GetReadyWorkWithCountsAndTotal(t.Context(), types.WorkFilter{Limit: limit})
		if err != nil {
			t.Fatalf("GetReadyWorkWithCountsAndTotal(Limit %d): %v", limit, err)
		}
		if len(rows) != defaultPage || total != want {
			t.Fatalf("Limit %d: %d rows, total %d; want %d rows, total %d (be-z is externally blocked)", limit, len(rows), total, defaultPage, want)
		}
	}
}

// TestReadyTotalsIgnoreExternallyBlockedIssuesOutsideTheReadySet pins the
// total of a ready set bigger than the window that came back. refsByIssue
// names every workspace issue with an unsatisfied external blocker, closed
// ones and ones the filter excludes included, but only those in the filtered
// ready set were ever in the inner total, so subtracting all of them once
// reported 100 of 101 ready issues as soon as an issue outside the ready set
// held an external blocker.
func TestReadyTotalsIgnoreExternallyBlockedIssuesOutsideTheReadySet(t *testing.T) {
	const defaultPage = 100 // workapi.DefaultReadyLimit, the server's page for an omitted limit
	for _, tc := range []struct {
		name string
		// readyBlocked adds be-z: ready, externally blocked, and past the page.
		readyBlocked bool
		// outside is how many externally blocked issues are not ready.
		outside int
	}{
		{name: "one blocked issue outside the ready set", outside: 1},
		{name: "blocked issues inside and outside the ready set", readyBlocked: true, outside: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := make([]*types.Issue, 0, defaultPage+2)
			for i := range defaultPage + 1 {
				ready = append(ready, issue(fmt.Sprintf("be-%03d", i)))
			}
			deps := make(map[string][]*types.Dependency)
			if tc.readyBlocked {
				z := issue("be-z")
				ready = append(ready, z)
				deps[z.ID] = []*types.Dependency{externalDep(z.ID, "external:remote:payments", types.DepBlocks)}
			}
			for i := range tc.outside {
				id := fmt.Sprintf("be-done-%02d", i)
				deps[id] = []*types.Dependency{externalDep(id, "external:remote:payments", types.DepBlocks)}
			}
			raw := &fakeStore{
				ready:                 ready,
				deps:                  deps,
				excludeIDsUnsupported: true,
				defaultPage:           defaultPage,
			}
			store := testStore(raw, &fakeStore{}, true)
			const want = defaultPage + 1 // every ready issue but be-z

			counter, err := store.ReadyCounter()
			if err != nil {
				t.Fatalf("ReadyCounter: %v", err)
			}
			text, err := counter.CountReady(t.Context(), publicops.ReadyRequest{})
			if err != nil {
				t.Fatalf("CountReady: %v", err)
			}
			if text.Total != want {
				t.Fatalf("text total = %d, want %d", text.Total, want)
			}
			for _, limit := range []int{0, defaultPage} {
				rows, total, err := store.GetReadyWorkWithCountsAndTotal(t.Context(), types.WorkFilter{Limit: limit})
				if err != nil {
					t.Fatalf("GetReadyWorkWithCountsAndTotal(Limit %d): %v", limit, err)
				}
				if len(rows) != defaultPage || total != want {
					t.Fatalf("Limit %d: %d rows, total %d; want %d rows, total %d", limit, len(rows), total, defaultPage, want)
				}
			}
		})
	}
}

func TestGetBlockedIssuesAddsUnsatisfiedExternalRefs(t *testing.T) {
	a, c := issue("be-a"), issue("be-c")
	raw := &fakeStore{
		ready: []*types.Issue{a},
		blocked: []*types.BlockedIssue{{
			Issue:          *c,
			BlockedByCount: 1,
			BlockedBy:      []string{"be-local"},
		}},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
			c.ID: {externalDep(c.ID, "external:remote:identity", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	got, err := store.GetBlockedIssues(t.Context(), types.WorkFilter{})
	if err != nil {
		t.Fatalf("GetBlockedIssues: %v", err)
	}
	byID := make(map[string]*types.BlockedIssue, len(got))
	for _, blocked := range got {
		byID[blocked.ID] = blocked
	}
	if !slices.Equal(byID[a.ID].BlockedBy, []string{"external:remote:payments"}) {
		t.Fatalf("%s blockers = %v", a.ID, byID[a.ID].BlockedBy)
	}
	if !slices.Equal(byID[c.ID].BlockedBy, []string{"be-local", "external:remote:identity"}) {
		t.Fatalf("%s blockers = %v", c.ID, byID[c.ID].BlockedBy)
	}
}

func TestIssueLifecycleRefusesExternalCloseAndDoneUpdate(t *testing.T) {
	issue := issue("be-external")
	lifecycle := &fakeLifecycle{}
	raw := &fakeStore{
		ready:     []*types.Issue{issue},
		lifecycle: lifecycle,
		deps: map[string][]*types.Dependency{
			issue.ID: {externalDep(issue.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, false)
	ops, err := store.IssueLifecycle()
	if err != nil {
		t.Fatalf("IssueLifecycle: %v", err)
	}
	_, err = ops.Close(t.Context(), publicops.CloseRequest{IssueID: issue.ID})
	if !errors.Is(err, storage.ErrCloseBlocked) {
		t.Fatalf("Close error = %v, want ErrCloseBlocked", err)
	}
	assertExternalCloseBlockers(t, err, issue.ID, "external:remote:payments")
	if _, err := ops.Update(t.Context(), publicops.UpdateRequest{IssueID: issue.ID, Patch: publicops.IssuePatch{
		Status: publicops.Field[types.Status]{Set: true, Value: types.StatusClosed},
	}}); !errors.Is(err, storage.ErrCloseBlocked) {
		t.Fatalf("Update error = %v, want ErrCloseBlocked", err)
	}
	if lifecycle.closed != 0 || lifecycle.updated != 0 {
		t.Fatalf("inner lifecycle calls = close:%d update:%d, want zero", lifecycle.closed, lifecycle.updated)
	}
}

func TestIssueLifecycleClaimExternalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		depType        types.DependencyType
		providerStatus types.Status
		labelErr       error
		wantBlocked    bool
	}{
		{"unshipped", types.DepBlocks, types.StatusOpen, nil, true},
		{"shipped", types.DepBlocks, types.StatusClosed, nil, false},
		{"unreadable", types.DepBlocks, types.StatusClosed, errors.New("foreign read failed"), true},
		{"nonblocking", types.DepRelated, types.StatusOpen, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycle := &fakeLifecycle{}
			raw := &fakeStore{lifecycle: lifecycle, deps: map[string][]*types.Dependency{
				"be-consumer": {externalDep("be-consumer", "external:remote:payments", tc.depType)},
			}}
			foreign := &fakeStore{labelErr: tc.labelErr, labels: map[string][]*types.Issue{
				"provides:payments": {{ID: "remote-provider", Status: tc.providerStatus}},
			}}
			ops, err := testStore(raw, foreign, true).IssueLifecycle()
			if err != nil {
				t.Fatal(err)
			}
			_, err = ops.Update(t.Context(), publicops.UpdateRequest{IssueID: "be-consumer", Actor: "worker", Claim: true})
			if errors.Is(err, storage.ErrCloseBlocked) != tc.wantBlocked {
				t.Fatalf("claim error = %v, want blocked=%v", err, tc.wantBlocked)
			}
			if !tc.wantBlocked && err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if tc.wantBlocked {
				wantCalls = 0
			}
			if lifecycle.updated != wantCalls {
				t.Fatalf("inner updates = %d, want %d", lifecycle.updated, wantCalls)
			}
		})
	}
}

// TestIssueLifecycleClaimExternalPolicyIgnoresForce pins the scope split the
// forced blocked-claim override documents (bd-ltvqa9 AC-7): ForceClaimBlocked
// covers LOCAL blockers only. The external claim guard stays in force with it
// — the decorator's Update passes a hard-coded force=false for claims — so
// both attempts refuse with the external policy's own refusal and neither
// reaches the inner lifecycle.
func TestIssueLifecycleClaimExternalPolicyIgnoresForce(t *testing.T) {
	lifecycle := &fakeLifecycle{}
	raw := &fakeStore{lifecycle: lifecycle, deps: map[string][]*types.Dependency{
		"be-consumer": {externalDep("be-consumer", "external:remote:payments", types.DepBlocks)},
	}}
	foreign := &fakeStore{labels: map[string][]*types.Issue{
		"provides:payments": {{ID: "remote-provider", Status: types.StatusOpen}},
	}}
	ops, err := testStore(raw, foreign, true).IssueLifecycle()
	if err != nil {
		t.Fatal(err)
	}
	for _, forced := range []bool{false, true} {
		_, err := ops.Update(t.Context(), publicops.UpdateRequest{
			IssueID: "be-consumer", Actor: "worker", Claim: true, ForceClaimBlocked: forced,
		})
		if !errors.Is(err, storage.ErrCloseBlocked) {
			t.Fatalf("claim with force=%v: error = %v, want ErrCloseBlocked (the override covers local blockers only)",
				forced, err)
		}
	}
	if lifecycle.updated != 0 {
		t.Fatalf("inner updates = %d, want 0 (neither attempt writes)", lifecycle.updated)
	}
}

// A backend without policy support still closes a batch that no external
// blocker touches. A blocked item or a next claim, which must exclude every
// blocked candidate, still refuses rather than bypassing the policy.
func TestBatchCloserScopesPolicyWithoutClaim(t *testing.T) {
	for _, tc := range []struct {
		name            string
		items           []string
		claimNext       bool
		wantUnsupported bool
	}{
		{"unrelated_blocker", []string{"be-free"}, false, false},
		{"blocked_item", []string{"be-free", "be-consumer"}, false, true},
		{"claim_next", []string{"be-free"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &fakeBatchCloser{}
			raw := &fakeStore{batch: batch, deps: map[string][]*types.Dependency{
				"be-consumer": {externalDep("be-consumer", "external:remote:payments", types.DepBlocks)},
			}}
			foreign := &fakeStore{labels: map[string][]*types.Issue{
				"provides:payments": {{ID: "remote-provider", Status: types.StatusOpen}},
			}}
			closer, err := testStore(raw, foreign, true).BatchCloser()
			if err != nil {
				t.Fatal(err)
			}
			request := publicops.CloseBatchRequest{Actor: "worker"}
			for _, id := range tc.items {
				request.Items = append(request.Items, publicops.BatchCloseItem{IssueID: id})
			}
			if tc.claimNext {
				request.ClaimNext = &publicops.ReadyRequest{}
			}
			_, err = closer.CloseBatch(t.Context(), request)
			var unsupported *storage.ErrUnsupported
			if errors.As(err, &unsupported) != tc.wantUnsupported {
				t.Fatalf("close batch error = %v, want unsupported=%v", err, tc.wantUnsupported)
			}
			if !tc.wantUnsupported && err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if tc.wantUnsupported {
				wantCalls = 0
			}
			if batch.closed != wantCalls {
				t.Fatalf("inner batches = %d, want %d", batch.closed, wantCalls)
			}
		})
	}
}

func TestBatchApplierScopesPolicyToCloseTargets(t *testing.T) {
	closeItem := func(id string, force bool) publicops.ApplyItem {
		return publicops.ApplyItem{Kind: publicops.ItemClose, Close: &publicops.CloseItem{Target: publicops.Ref{ID: id}, Force: force}}
	}
	updateItem := publicops.ApplyItem{Kind: publicops.ItemUpdate, Update: &publicops.UpdateItem{Target: publicops.Ref{ID: "be-consumer"}}}
	for _, tc := range []struct {
		name     string
		items    []publicops.ApplyItem
		policied bool
		refused  bool
	}{
		{"update_only", []publicops.ApplyItem{updateItem}, false, false},
		{"unrelated_close", []publicops.ApplyItem{closeItem("be-free", false)}, false, false},
		{"forced_close", []publicops.ApplyItem{closeItem("be-consumer", true)}, false, false},
		{"blocked_close", []publicops.ApplyItem{closeItem("be-free", false), closeItem("be-consumer", false)}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applier := &fakeBatchApplier{}
			raw := &fakeStore{applier: applier, deps: map[string][]*types.Dependency{
				"be-consumer": {externalDep("be-consumer", "external:remote:payments", types.DepBlocks)},
			}}
			foreign := &fakeStore{labels: map[string][]*types.Issue{
				"provides:payments": {{ID: "remote-provider", Status: types.StatusOpen}},
			}}
			batch, err := testStore(raw, foreign, true).BatchApplier()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := batch.ApplyBatch(t.Context(), publicops.ApplyBatchRequest{Actor: "worker", Items: tc.items}); err != nil {
				t.Fatal(err)
			}
			if applier.applied != 1 {
				t.Fatalf("inner applies = %d, want 1", applier.applied)
			}
			if applier.policied != tc.policied {
				t.Fatalf("policy forwarded = %v, want %v", applier.policied, tc.policied)
			}
			if got := errors.Is(applier.policy.CheckClose("be-consumer", false), storage.ErrCloseBlocked); got != tc.refused {
				t.Fatalf("policy refuses be-consumer = %v, want %v", got, tc.refused)
			}
		})
	}
}

func TestGetBlockedIssuesPaginatesCombinedExternalResults(t *testing.T) {
	local, external := issue("be-local"), issue("be-external")
	createdAt := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	local.Priority, external.Priority = 0, 0
	local.CreatedAt, external.CreatedAt = createdAt, createdAt
	raw := &fakeStore{
		ready:   []*types.Issue{external},
		blocked: []*types.BlockedIssue{{Issue: *local, BlockedBy: []string{"be-local-blocker"}, BlockedByCount: 1}},
		deps: map[string][]*types.Dependency{
			external.ID: {externalDep(external.ID, "external:remote:payments", types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, false)

	first, err := store.GetBlockedIssues(t.Context(), types.WorkFilter{Limit: 1})
	if err != nil {
		t.Fatalf("GetBlockedIssues first page: %v", err)
	}
	if ids := blockedIssueIDs(first); !slices.Equal(ids, []string{external.ID}) {
		t.Fatalf("first page IDs = %v, want [%s]", ids, external.ID)
	}
	second, err := store.GetBlockedIssues(t.Context(), types.WorkFilter{Offset: 1, Limit: 1})
	if err != nil {
		t.Fatalf("GetBlockedIssues second page: %v", err)
	}
	if ids := blockedIssueIDs(second); !slices.Equal(ids, []string{local.ID}) {
		t.Fatalf("second page IDs = %v, want [%s]", ids, local.ID)
	}
	_, err = store.GetBlockedIssues(t.Context(), types.WorkFilter{MaxRows: 1, MaxRowsSource: "--max-rows"})
	var capErr *issueops.ErrTooManyRows
	if !errors.As(err, &capErr) {
		t.Fatalf("GetBlockedIssues MaxRows error = %v, want ErrTooManyRows", err)
	}
}

func TestIsBlockedIncludesUnsatisfiedExternalRef(t *testing.T) {
	a := issue("be-a")
	ref := "external:remote:payments"
	raw := &fakeStore{
		ready: []*types.Issue{a},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, ref, types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, true)

	blocked, blockers, err := store.IsBlocked(t.Context(), a.ID)
	if err != nil {
		t.Fatalf("IsBlocked: %v", err)
	}
	if !blocked || !slices.Equal(blockers, []string{ref}) {
		t.Fatalf("IsBlocked = %v, %v; want true, [%s]", blocked, blockers, ref)
	}
}

func TestIsBlockedBatchIncludesUnsatisfiedExternalRef(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	ref := "external:remote:payments"
	raw := &fakeStore{ready: []*types.Issue{a, b}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, ref, types.DepBlocks)},
	}}
	store := testStore(raw, &fakeStore{}, true)

	got, err := store.IsBlockedBatch(t.Context(), []string{a.ID, b.ID})
	if err != nil {
		t.Fatalf("IsBlockedBatch: %v", err)
	}
	if !got[a.ID] || got[b.ID] {
		t.Fatalf("IsBlockedBatch = %v, want only %s blocked", got, a.ID)
	}
}

// TestBlockingAnnotatorFlagsUnsatisfiedExternalRef: the annotation's
// is_blocked flag keeps IsBlockedBatch's invariant, so a row the stored column
// calls unblocked reads blocked while an external ref still blocks it.
func TestBlockingAnnotatorFlagsUnsatisfiedExternalRef(t *testing.T) {
	a, b := issue("be-a"), issue("be-b")
	ref := "external:remote:payments"
	raw := &fakeStore{ready: []*types.Issue{a, b}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, ref, types.DepBlocks)},
	}}
	annotator, err := testStore(raw, &fakeStore{}, true).BlockingAnnotator()
	if err != nil {
		t.Fatalf("BlockingAnnotator: %v", err)
	}

	result, err := annotator.AnnotateBlocking(t.Context(), publicops.BlockingRequest{IDs: []string{a.ID, b.ID}, IncludeIsBlocked: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking: %v", err)
	}
	if got, want := blockedFlags(result), map[string]string{a.ID: "true", b.ID: "false"}; !maps.Equal(got, want) {
		t.Fatalf("AnnotateBlocking is_blocked = %v, want %v", got, want)
	}
}

func TestCloseIssueCheckedRefusesUnsatisfiedExternalRef(t *testing.T) {
	a := issue("be-a")
	ref := "external:remote:payments"
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, ref, types.DepBlocks)},
	}}
	store := testStore(raw, &fakeStore{}, true)

	_, err := store.CloseIssueChecked(t.Context(), a.ID, "tester", storage.CloseIssueOptions{})
	if !errors.Is(err, storage.ErrCloseBlocked) {
		t.Fatalf("CloseIssueChecked error = %v, want ErrCloseBlocked", err)
	}
	assertExternalCloseBlockers(t, err, a.ID, ref)
	if len(raw.closed) != 0 {
		t.Fatalf("raw close calls = %v, want none", raw.closed)
	}
	if _, err := store.CloseIssueChecked(t.Context(), a.ID, "tester", storage.CloseIssueOptions{Force: true}); err != nil {
		t.Fatalf("forced CloseIssueChecked: %v", err)
	}
}

func TestGetDependencyTreeAddsResolvedExternalLeaf(t *testing.T) {
	root := issue("be-root")
	ref := "external:remote:payments"
	raw := &fakeStore{
		tree: []*types.TreeNode{{Issue: *root}},
		deps: map[string][]*types.Dependency{
			root.ID: {externalDep(root.ID, ref, types.DepBlocks)},
		},
	}
	foreign := &fakeStore{labels: make(map[string][]*types.Issue)}
	store := testStore(raw, foreign, true)

	tree, err := store.GetDependencyTree(t.Context(), root.ID, 10, false, false)
	if err != nil {
		t.Fatalf("GetDependencyTree: %v", err)
	}
	if len(tree) != 2 {
		t.Fatalf("tree length = %d, want 2", len(tree))
	}
	leaf := tree[1]
	if leaf.ID != ref || leaf.Status != types.StatusOpen || leaf.ParentID != root.ID || leaf.EdgeFromParent != types.DepBlocks {
		t.Fatalf("external leaf = %+v", leaf)
	}

	foreign.labels["provides:payments"] = []*types.Issue{{ID: "remote-done", Status: types.StatusClosed}}
	tree, err = store.GetDependencyTree(t.Context(), root.ID, 10, false, false)
	if err != nil {
		t.Fatalf("GetDependencyTree after ship: %v", err)
	}
	if tree[1].Status != types.StatusClosed {
		t.Fatalf("shipped external status = %s, want closed", tree[1].Status)
	}
}

// TestGetDependencyTreeKeepsEverySharedExternalEdge pins the external leaf's
// diamond rule, the same one the walk follows: two parents sharing one
// external ref each keep their edge, the second as a Deduped stub, and a stub
// parent (which has no descendants) gets no leaves of its own.
func TestGetDependencyTreeKeepsEverySharedExternalEdge(t *testing.T) {
	root, p1, p2 := issue("be-root"), issue("be-p1"), issue("be-p2")
	ref := "external:remote:payments"
	raw := &fakeStore{
		tree: []*types.TreeNode{
			{Issue: *root},
			{Issue: *p1, Depth: 1, ParentID: root.ID, EdgeFromParent: types.DepBlocks},
			{Issue: *p2, Depth: 1, ParentID: root.ID, EdgeFromParent: types.DepBlocks},
			{Issue: *p1, Depth: 2, ParentID: p2.ID, EdgeFromParent: types.DepBlocks, Deduped: true},
		},
		deps: map[string][]*types.Dependency{
			p1.ID: {externalDep(p1.ID, ref, types.DepBlocks)},
			p2.ID: {externalDep(p2.ID, ref, types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{labels: make(map[string][]*types.Issue)}, true)

	tree, err := store.GetDependencyTree(t.Context(), root.ID, 10, false, false)
	if err != nil {
		t.Fatalf("GetDependencyTree: %v", err)
	}
	if len(tree) != 6 {
		t.Fatalf("tree length = %d, want 6 (4 walked rows, the leaf and its stub)", len(tree))
	}
	leaf, stub := tree[4], tree[5]
	if leaf.ID != ref || leaf.ParentID != p1.ID || leaf.Depth != 2 || leaf.Deduped {
		t.Fatalf("external leaf = id %q parent %q depth %d deduped %v, want %s/%s/2/false", leaf.ID, leaf.ParentID, leaf.Depth, leaf.Deduped, ref, p1.ID)
	}
	if stub.ID != ref || stub.ParentID != p2.ID || stub.Depth != 2 || !stub.Deduped || stub.EdgeFromParent != types.DepBlocks {
		t.Fatalf("external stub = id %q parent %q depth %d deduped %v edge %q, want %s/%s/2/true/blocks",
			stub.ID, stub.ParentID, stub.Depth, stub.Deduped, stub.EdgeFromParent, ref, p2.ID)
	}

	// A tree that already holds both edges (a server that hung the leaves
	// itself) gets nothing added twice.
	raw.tree = tree
	again, err := store.GetDependencyTree(t.Context(), root.ID, 10, false, false)
	if err != nil {
		t.Fatalf("GetDependencyTree over a decorated tree: %v", err)
	}
	if len(again) != 6 {
		t.Fatalf("re-decorated tree length = %d, want 6", len(again))
	}
}

func TestUnavailableProjectWarnsOnce(t *testing.T) {
	a := issue("be-a")
	ref := "external:remote:payments"
	raw := &fakeStore{
		ready: []*types.Issue{a},
		deps: map[string][]*types.Dependency{
			a.ID: {externalDep(a.ID, ref, types.DepBlocks)},
		},
	}
	store := testStore(raw, &fakeStore{}, false)
	var warnings []ProjectName
	store.warnProject = func(project ProjectName) { warnings = append(warnings, project) }

	for range 2 {
		if _, err := store.GetReadyWork(t.Context(), types.WorkFilter{}); err != nil {
			t.Fatalf("GetReadyWork: %v", err)
		}
	}
	if !slices.Equal(warnings, []ProjectName{"remote"}) {
		t.Fatalf("warnings = %v, want [remote]", warnings)
	}
}

func TestUnwrapReturnsInnerStore(t *testing.T) {
	raw := &fakeStore{}
	store := testStore(raw, &fakeStore{}, true)
	if got := store.Unwrap(); got != raw {
		t.Fatalf("Unwrap() = %T %p, want raw %p", got, got, raw)
	}
}

func issueIDs(issues []*types.Issue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

// assertExternalCloseBlockers checks that an external close refusal carries the
// typed blocker list — the unsatisfied reference, as an external blocker with no
// reported edge type — and still spells the historical sentence.
func assertExternalCloseBlockers(t *testing.T, err error, issueID, ref string) {
	t.Helper()
	var blocked *publicops.BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("close refusal %v carries no *BlockedError", err)
	}
	want := []publicops.Blocker{{ID: ref}}
	if blocked.IssueID != issueID || !slices.Equal(blocked.Blockers, want) || !blocked.Blockers[0].External() {
		t.Errorf("BlockedError = %+v, want issue %s blocked by %+v (external)", blocked, issueID, want)
	}
	if wantText := "cannot close blocked issue: " + issueID + " is blocked by [" + ref + "]"; err.Error() != wantText {
		t.Errorf("refusal = %q, want %q", err.Error(), wantText)
	}
}

// TestIsBlockedBatchHonorsShippedExternalRef (bd-yewju3 store half): as
// GetReadyWork does, the flag leaves a row unblocked when its external ref's
// project has shipped it.
func TestIsBlockedBatchHonorsShippedExternalRef(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
	}}
	foreign := &fakeStore{labels: map[string][]*types.Issue{
		"provides:payments": {{ID: "remote-done", Status: types.StatusClosed}},
	}}

	got, err := testStore(raw, foreign, true).IsBlockedBatch(t.Context(), []string{a.ID})
	if err != nil {
		t.Fatalf("IsBlockedBatch: %v", err)
	}
	if want := map[string]bool{a.ID: false}; !maps.Equal(got, want) {
		t.Fatalf("IsBlockedBatch = %v, want %v", got, want)
	}
}

// TestBlockingAnnotatorLeavesShippedExternalRefUnblocked: the store arm's
// served flag reads IsBlocked, so a shipped ref leaves the row unblocked.
func TestBlockingAnnotatorLeavesShippedExternalRefUnblocked(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
	}}
	foreign := &fakeStore{labels: map[string][]*types.Issue{
		"provides:payments": {{ID: "remote-done", Status: types.StatusClosed}},
	}}
	annotator, err := testStore(raw, foreign, true).BlockingAnnotator()
	if err != nil {
		t.Fatalf("BlockingAnnotator: %v", err)
	}

	result, err := annotator.AnnotateBlocking(t.Context(), publicops.BlockingRequest{IDs: []string{a.ID}, IncludeIsBlocked: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking: %v", err)
	}
	if got, want := blockedFlags(result), map[string]string{a.ID: "false"}; !maps.Equal(got, want) {
		t.Fatalf("AnnotateBlocking is_blocked = %v, want %v", got, want)
	}
}

// TestBlockingAnnotatorAddsNoFlagUnasked: a request that did not ask for
// is_blocked answers exactly as before, even for an externally blocked row.
func TestBlockingAnnotatorAddsNoFlagUnasked(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
	}}
	annotator, err := testStore(raw, &fakeStore{}, true).BlockingAnnotator()
	if err != nil {
		t.Fatalf("BlockingAnnotator: %v", err)
	}

	result, err := annotator.AnnotateBlocking(t.Context(), publicops.BlockingRequest{IDs: []string{a.ID}})
	if err != nil {
		t.Fatalf("AnnotateBlocking: %v", err)
	}
	if got, want := blockedFlags(result), map[string]string{a.ID: "absent"}; !maps.Equal(got, want) {
		t.Fatalf("AnnotateBlocking is_blocked = %v, want %v", got, want)
	}
}

// TestBlockingAnnotatorColumnSkipsThePolicyFlag: a request for the stored
// column (IsBlockedColumn) keeps the backend's own flag, which has no external
// term, where the policy flag would call an unsatisfied external ref
// blocked; blocked_by stays the policy decoration either way. This is the
// store arm `bd serve` answers dependencies.blocking.isBlockedColumn from.
func TestBlockingAnnotatorColumnSkipsThePolicyFlag(t *testing.T) {
	a := issue("be-a")
	raw := &fakeStore{ready: []*types.Issue{a}, deps: map[string][]*types.Dependency{
		a.ID: {externalDep(a.ID, "external:remote:payments", types.DepBlocks)},
	}}
	annotator, err := testStore(raw, &fakeStore{}, true).BlockingAnnotator()
	if err != nil {
		t.Fatalf("BlockingAnnotator: %v", err)
	}

	policy, err := annotator.AnnotateBlocking(t.Context(), publicops.BlockingRequest{IDs: []string{a.ID}, IncludeIsBlocked: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking: %v", err)
	}
	if got, want := blockedFlags(policy), map[string]string{a.ID: "true"}; !maps.Equal(got, want) {
		t.Fatalf("policy is_blocked = %v, want %v", got, want)
	}
	column, err := annotator.AnnotateBlocking(t.Context(), publicops.BlockingRequest{IDs: []string{a.ID}, IncludeIsBlocked: true, IsBlockedColumn: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking(IsBlockedColumn): %v", err)
	}
	if got, want := blockedFlags(column), map[string]string{a.ID: "false"}; !maps.Equal(got, want) {
		t.Errorf("column is_blocked = %v, want %v", got, want)
	}
	if len(column.Items) != 1 || !slices.Contains(column.Items[0].BlockedBy, "external:remote:payments") {
		t.Errorf("column answer blocked_by = %+v, want the policy's external ref kept", column.Items)
	}
}
