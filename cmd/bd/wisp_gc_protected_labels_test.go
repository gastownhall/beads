package main

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

// mrLabel is the label gastown puts on its merge-request beads (ga-g2o). Beads
// itself never names it: the protection is the workspace's labels.protected
// setting, which these tests set to it.
const mrLabel = "gt:merge-request"

func mrProtected() workapi.ProtectedLabels {
	return workapi.ProtectedLabelsFromSetting(mrLabel)
}

// TestFindAbandonedWispsSkipsMRLabelledWisps is the incident shape at the scan
// (ga-g2o, PR #8747): with labels.protected naming gt:merge-request, an idle
// open MR wisp (the merge queue record) is never selected by the age scan,
// however old, while an unlabelled wisp of the same age is.
func TestFindAbandonedWispsSkipsMRLabelledWisps(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	wispGCNow = func() time.Time { return now }

	mr := &types.Issue{ID: "ga-wisp-32g", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		Labels: []string{"other", mrLabel}, UpdatedAt: now.Add(-2 * time.Hour)}
	plain := &types.Issue{ID: "ga-wisp-plain", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		Labels: []string{"other"}, UpdatedAt: now.Add(-2 * time.Hour)}
	r := fixedWispsMolReader{wisps: []*types.Issue{mr, plain}}

	got, held, err := findAbandonedWisps(context.Background(), r, false, time.Hour, nil, mrProtected())
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	if ids := sortedIssueIDs(got); !slices.Equal(ids, []string{plain.ID}) {
		t.Errorf("selected %v, want only %s (the %s wisp is protected)", ids, plain.ID, mrLabel)
	}
	if held != 1 {
		t.Errorf("held back %d wisp(s) for a protected label, want 1", held)
	}

	// --all does not release it either.
	got, held, err = findAbandonedWisps(context.Background(), r, true, 0, nil, mrProtected())
	if err != nil {
		t.Fatalf("findAbandonedWisps(--all --age 0s): %v", err)
	}
	if ids := sortedIssueIDs(got); slices.Contains(ids, mr.ID) || held != 1 {
		t.Errorf("--all --age 0s selected %v (held %d); the %s wisp must stay protected", ids, held, mrLabel)
	}
}

// TestFindAbandonedWispsSkipsMergeRequestLabelledWisps is the triage repro of
// bd-cz8h5k kept under its name, keyed to the configured set: an unscoped gc
// must never select a live wisp labelled gt:merge-request when the workspace
// protects that label.
func TestFindAbandonedWispsSkipsMergeRequestLabelledWisps(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	old := wispGCNow
	t.Cleanup(func() { wispGCNow = old })
	wispGCNow = func() time.Time { return now }

	mr := &types.Issue{ID: "ga-wisp-32g", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		Labels: []string{mrLabel}, UpdatedAt: now.Add(-48 * time.Hour)}
	got, _, err := findAbandonedWisps(context.Background(), fixedWispsMolReader{wisps: []*types.Issue{mr}}, false, time.Hour, nil, mrProtected())
	if err != nil {
		t.Fatalf("findAbandonedWisps: %v", err)
	}
	for _, issue := range got {
		if issue.ID == mr.ID {
			t.Fatalf("findAbandonedWisps selected gt:merge-request wisp %q for deletion; want it protected", mr.ID)
		}
	}
}

// wispGCStubStore is the direct route's store for an in-process
// `bd mol wisp gc`: the scans (abandoned and closed), the setting reads, the
// cascade reads, the per-id resolution deleteBatch makes, and Deleter. Rows
// live in issues; config answers GetConfig, and configErr fails a read of
// labels.protected. The embedded nil DoltStorage makes any other call panic.
type wispGCStubStore struct {
	storage.DoltStorage
	issues     map[string]*types.Issue
	order      []string
	config     map[string]string
	configErr  error
	labelErr   error
	dependents map[string][]string
	deleter    *wispPurgeStubDeleter
}

func newWispGCStubStore(rows ...*types.Issue) *wispGCStubStore {
	s := &wispGCStubStore{
		issues:     map[string]*types.Issue{},
		config:     map[string]string{"issue_prefix": "fx"},
		dependents: map[string][]string{},
		deleter:    &wispPurgeStubDeleter{deleted: map[string]bool{}, dependents: map[string][]string{}},
	}
	for _, row := range rows {
		s.issues[row.ID] = row
		s.order = append(s.order, row.ID)
	}
	return s
}

func (s *wispGCStubStore) live(id string) (*types.Issue, bool) {
	issue, ok := s.issues[id]
	if !ok || s.deleter.deleted[id] {
		return nil, false
	}
	clone := *issue
	clone.Labels = slices.Clone(issue.Labels)
	return &clone, true
}

func (s *wispGCStubStore) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	if len(filter.IDs) > 0 {
		for _, id := range filter.IDs {
			if issue, ok := s.live(id); ok {
				out = append(out, issue)
			}
		}
		return out, nil
	}
	for _, id := range s.order {
		issue, ok := s.live(id)
		if !ok {
			continue
		}
		if filter.Status != nil && issue.Status != *filter.Status {
			continue
		}
		out = append(out, issue)
	}
	return out, nil
}

func (s *wispGCStubStore) SearchIssueIDs(context.Context, string, types.IssueFilter) ([]string, error) {
	return nil, nil
}

func (s *wispGCStubStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	if issue, ok := s.live(id); ok {
		return issue, nil
	}
	return nil, storage.ErrNotFound
}

func (s *wispGCStubStore) GetIssuesByIDs(_ context.Context, ids []string) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range ids {
		if issue, ok := s.live(id); ok {
			out = append(out, issue)
		}
	}
	return out, nil
}

func (s *wispGCStubStore) GetConfig(_ context.Context, key string) (string, error) {
	if key == issueops.SettingKeyLabelsProtected && s.configErr != nil {
		return "", s.configErr
	}
	return s.config[key], nil
}

func (s *wispGCStubStore) GetAllConfig(context.Context) (map[string]string, error) {
	return map[string]string{"issue_prefix": "fx"}, nil
}

func (s *wispGCStubStore) IsInfraTypeCtx(_ context.Context, t types.IssueType) bool {
	return t == "agent"
}

func (s *wispGCStubStore) GetBlockedIssues(context.Context, types.WorkFilter) ([]*types.BlockedIssue, error) {
	return nil, nil
}

func (s *wispGCStubStore) GetCustomStatusesDetailed(context.Context) ([]types.CustomStatus, error) {
	return nil, nil
}

func (s *wispGCStubStore) FindWispDependentsRecursive(_ context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	queue := slices.Clone(ids)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, dep := range s.dependents[id] {
			if !out[dep] {
				out[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return out, nil
}

func (s *wispGCStubStore) Deleter() (issueops.Deleter, error) {
	return s.deleter, nil
}

// useWispGCStub installs s as the direct route's store and restores every
// global the command touches.
func useWispGCStub(t *testing.T, s *wispGCStubStore, asJSON bool) {
	t.Helper()
	ensureCleanGlobalState(t)
	saveAndRestoreGlobals(t)
	t.Setenv("BEADS_DIR", t.TempDir())

	oldCtx, oldJSON, oldQuiet, oldProxied, oldActor := rootCtx, jsonOutput, quietFlag, proxiedServerMode, actor
	oldDidWrite := commandDidWrite.Load()
	oldNow := wispGCNow
	t.Cleanup(func() {
		rootCtx, jsonOutput, quietFlag, proxiedServerMode, actor = oldCtx, oldJSON, oldQuiet, oldProxied, oldActor
		commandDidWrite.Store(oldDidWrite)
		commandDeletedIssueIDs.reset()
		wispGCNow = oldNow
	})
	commandDidWrite.Store(false)
	commandDeletedIssueIDs.reset()
	store, rootCtx, jsonOutput, quietFlag, proxiedServerMode, actor = s, context.Background(), asJSON, false, false, "test"
}

// newWispGCTestCmd is a command carrying wisp gc's flags, so runWispGC reads
// them as it does from the real command.
func newWispGCTestCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	c := &cobra.Command{Use: "gc"}
	c.Flags().Bool("dry-run", false, "")
	c.Flags().String("age", "1h", "")
	c.Flags().Bool("all", false, "")
	c.Flags().Bool("closed", false, "")
	c.Flags().Bool("force", false, "")
	c.Flags().StringSlice("exclude-type", nil, "")
	if err := c.Flags().Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return c
}

func deletedIDs(d *wispPurgeStubDeleter) []string {
	var ids []string
	for _, req := range d.requests {
		if req.DryRun {
			continue
		}
		ids = append(ids, req.IDs...)
	}
	sort.Strings(ids)
	return ids
}

// TestWispGCDirectHoldsBackProtectedLabelWisp is AC-1 on the direct route:
// `bd mol wisp gc --force --json` with the default --age deletes the idle
// unlabelled wisp, keeps the gt:merge-request one, and reports the hold-back
// on stderr — the deleteBatch JSON shape it shares with `bd delete` is
// unchanged.
func TestWispGCDirectHoldsBackProtectedLabelWisp(t *testing.T) {
	now := time.Now().UTC()
	mr := &types.Issue{ID: "fx-wisp-mr", Title: "mr", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		Labels: []string{mrLabel}, UpdatedAt: now.Add(-2 * time.Hour)}
	plain := &types.Issue{ID: "fx-wisp-plain", Title: "plain", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		UpdatedAt: now.Add(-2 * time.Hour)}
	s := newWispGCStubStore(mr, plain)
	s.config[issueops.SettingKeyLabelsProtected] = mrLabel
	useWispGCStub(t, s, true)

	stdout, stderr, err := captureWispGC(t, func() error {
		return runWispGC(newWispGCTestCmd(t, "--force"), nil)
	})
	if err != nil {
		t.Fatalf("runWispGC: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got := deletedIDs(s.deleter); !slices.Equal(got, []string{plain.ID}) {
		t.Errorf("deleted %v, want only %s", got, plain.ID)
	}
	if !strings.Contains(stderr, "Skipping 1 wisp(s) carrying a protected label") {
		t.Errorf("stderr lacks the protected-label skip line:\n%s", stderr)
	}
	obj := decodeSingleJSONObject(t, stdout)
	if _, ok := obj["protected_label_skipped"]; ok {
		t.Errorf("the deleteBatch JSON shape grew protected_label_skipped: %v", obj)
	}
}

// wispGCFakeUOW is the proxied route's unit of work over a wispGCStubStore:
// the scan, cascade, setting and infra reads the abandoned and closed modes
// make, and DeleteIssues. Every other use-case method is a nil call.
type wispGCFakeUOW struct {
	uow.UnitOfWork
	s *wispGCStubStore
}

func (u wispGCFakeUOW) Close(context.Context)                       {}
func (u wispGCFakeUOW) Commit(context.Context, string) error        { return nil }
func (u wispGCFakeUOW) IssueUseCase() domain.IssueUseCase           { return wispGCFakeIssues{s: u.s} }
func (u wispGCFakeUOW) LabelUseCase() domain.LabelUseCase           { return wispGCFakeLabels{s: u.s} }
func (u wispGCFakeUOW) ConfigUseCase() domain.ConfigUseCase         { return wispGCFakeConfig{s: u.s} }
func (u wispGCFakeUOW) DependencyUseCase() domain.DependencyUseCase { return nil }
func (u wispGCFakeUOW) CommentUseCase() domain.CommentUseCase       { return nil }

type wispGCFakeIssues struct {
	domain.IssueUseCase
	s *wispGCStubStore
}

func (f wispGCFakeIssues) SearchIssues(ctx context.Context, q string, filter types.IssueFilter) (domain.SearchPage, error) {
	items, err := f.s.SearchIssues(ctx, q, filter)
	return domain.SearchPage{Items: items}, err
}

func (f wispGCFakeIssues) GetBlockedIssues(context.Context, types.WorkFilter) ([]*types.BlockedIssue, error) {
	return nil, nil
}

func (f wispGCFakeIssues) FindWispDependentsRecursive(ctx context.Context, ids []string) (map[string]bool, error) {
	return f.s.FindWispDependentsRecursive(ctx, ids)
}

func (f wispGCFakeIssues) GetIssuesByIDs(context.Context, []string) ([]*types.Issue, error) {
	return nil, nil
}

// GetWispsByIDs answers without labels, as the real use case does: the
// port hydrates them through the label use case.
func (f wispGCFakeIssues) GetWispsByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	rows, err := f.s.GetIssuesByIDs(ctx, ids)
	for _, row := range rows {
		row.Labels = nil
	}
	return rows, err
}

func (f wispGCFakeIssues) DeleteIssues(ctx context.Context, params domain.DeleteIssuesParams, _ string) (domain.DeleteIssuesResult, error) {
	res, err := f.s.deleter.Delete(ctx, issueops.DeleteRequest{IDs: params.IDs})
	if err != nil {
		return domain.DeleteIssuesResult{}, err
	}
	return domain.DeleteIssuesResult{DeletedCount: res.Deleted, DeletedIDs: res.DeletedIDs}, nil
}

type wispGCFakeLabels struct {
	domain.LabelUseCase
	s *wispGCStubStore
}

func (f wispGCFakeLabels) GetLabelsForIssues(context.Context, []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}

func (f wispGCFakeLabels) GetLabelsForWisps(_ context.Context, ids []string) (map[string][]string, error) {
	if f.s.labelErr != nil {
		return nil, f.s.labelErr
	}
	out := map[string][]string{}
	for _, id := range ids {
		if issue, ok := f.s.live(id); ok {
			out[id] = issue.Labels
		}
	}
	return out, nil
}

type wispGCFakeConfig struct {
	domain.ConfigUseCase
	s *wispGCStubStore
}

func (f wispGCFakeConfig) GetConfig(ctx context.Context, key string) (string, error) {
	return f.s.GetConfig(ctx, key)
}

func (f wispGCFakeConfig) IsInfraTypeCtx(ctx context.Context, t types.IssueType) (bool, error) {
	return f.s.IsInfraTypeCtx(ctx, t), nil
}

func (f wispGCFakeConfig) GetCustomStatuses(context.Context) ([]types.CustomStatus, error) {
	return nil, nil
}

type wispGCFakeProvider struct{ s *wispGCStubStore }

func (p wispGCFakeProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return wispGCFakeUOW{s: p.s}, nil
}

func (p wispGCFakeProvider) Close(context.Context) error { return nil }

// useWispGCProxiedStub routes the command through the proxied-server route
// over s.
func useWispGCProxiedStub(t *testing.T, s *wispGCStubStore, asJSON bool) {
	t.Helper()
	useWispGCStub(t, s, asJSON)
	oldProvider := uowProvider
	t.Cleanup(func() { uowProvider = oldProvider })
	uowProvider = wispGCFakeProvider{s: s}
	store, proxiedServerMode = nil, true
}

// TestWispGCProxiedHoldsBackProtectedLabelWisp is AC-1 on the proxied-server
// route: the same selection, and its own --json delete result carries
// protected_label_skipped.
func TestWispGCProxiedHoldsBackProtectedLabelWisp(t *testing.T) {
	now := time.Now().UTC()
	mr := &types.Issue{ID: "fx-wisp-mr", Title: "mr", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		Labels: []string{mrLabel}, UpdatedAt: now.Add(-2 * time.Hour)}
	plain := &types.Issue{ID: "fx-wisp-plain", Title: "plain", Status: types.StatusOpen, IssueType: types.TypeTask, Ephemeral: true,
		UpdatedAt: now.Add(-2 * time.Hour)}
	s := newWispGCStubStore(mr, plain)
	s.config[issueops.SettingKeyLabelsProtected] = mrLabel
	useWispGCProxiedStub(t, s, true)

	stdout, stderr, err := captureWispGC(t, func() error {
		return runWispGCProxiedServer(context.Background(), false, time.Hour, false, false, true, nil)
	})
	if err != nil {
		t.Fatalf("runWispGCProxiedServer: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got := deletedIDs(s.deleter); !slices.Equal(got, []string{plain.ID}) {
		t.Errorf("deleted %v, want only %s", got, plain.ID)
	}
	obj := decodeSingleJSONObject(t, stdout)
	if got, _ := obj["protected_label_skipped"].(float64); got != 1 {
		t.Errorf("protected_label_skipped = %v, want 1 in %v", obj["protected_label_skipped"], obj)
	}
}
