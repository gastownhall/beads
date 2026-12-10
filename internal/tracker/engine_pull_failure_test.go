package tracker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type pullTestTransaction struct {
	storage.Transaction
	issue       *types.Issue
	addLabelErr error
}

func (t *pullTestTransaction) UpdateIssue(_ context.Context, _ string, updates map[string]interface{}, _ string) error {
	if title, ok := updates["title"].(string); ok {
		t.issue.Title = title
	}
	if description, ok := updates["description"].(string); ok {
		t.issue.Description = description
	}
	if assignee, ok := updates["assignee"].(string); ok {
		t.issue.Assignee = assignee
	}
	if issueType, ok := updates["issue_type"].(string); ok {
		t.issue.IssueType = types.IssueType(issueType)
	}
	if ref, ok := updates["external_ref"].(string); ok {
		t.issue.ExternalRef = &ref
	}
	if status, ok := updates["status"]; ok {
		switch value := status.(type) {
		case types.Status:
			t.issue.Status = value
		case string:
			t.issue.Status = types.Status(value)
		}
	}
	return nil
}

func (t *pullTestTransaction) ReopenIssueWithResult(_ context.Context, _ string, _ string, _ string) (bool, error) {
	t.issue.Status = types.StatusOpen
	t.issue.ClosedAt = nil
	return true, nil
}

func (t *pullTestTransaction) GetIssue(_ context.Context, _ string) (*types.Issue, error) {
	return t.issue, nil
}

func (t *pullTestTransaction) GetLabels(context.Context, string) ([]string, error) {
	return append([]string(nil), t.issue.Labels...), nil
}
func (t *pullTestTransaction) AddLabel(_ context.Context, _ string, label string, _ string) error {
	if t.addLabelErr != nil {
		return t.addLabelErr
	}
	for _, existing := range t.issue.Labels {
		if existing == label {
			return nil
		}
	}
	t.issue.Labels = append(t.issue.Labels, label)
	return nil
}
func (t *pullTestTransaction) RemoveLabel(_ context.Context, _ string, label string, _ string) error {
	for i, existing := range t.issue.Labels {
		if existing == label {
			t.issue.Labels = append(t.issue.Labels[:i], t.issue.Labels[i+1:]...)
			break
		}
	}
	return nil
}

type pullFailureStore struct {
	*pureTestStore
	tx      *pullTestTransaction
	commits int
}

func (s *pullFailureStore) RunInTransaction(_ context.Context, _ string, fn func(storage.Transaction) error) error {
	before := *s.tx.issue
	if err := fn(s.tx); err != nil {
		*s.tx.issue = before
		return err
	}
	s.commits++
	return nil
}

func (s *pullFailureStore) RunInIssueLifecycleTransaction(_ context.Context, _ string, fn func(storage.IssueLifecycleTransaction) error) error {
	before := *s.tx.issue
	if err := fn(s.tx); err != nil {
		*s.tx.issue = before
		return err
	}
	s.commits++
	return nil
}

func (s *pullFailureStore) GetIssueByExternalRef(_ context.Context, ref string) (*types.Issue, error) {
	for _, issue := range s.issues {
		if issue.ExternalRef != nil && *issue.ExternalRef == ref {
			return issue, nil
		}
	}
	return nil, nil
}

func TestEngineSyncFailedPullIsNotPushed(t *testing.T) {
	remoteUpdated := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	for _, test := range []struct {
		name         string
		localID      string
		identifier   string
		externalRef  string
		localUpdated time.Time
	}{
		{
			name:         "create-eligible",
			localID:      "pull-failure-create",
			identifier:   "EXT-CREATE",
			localUpdated: remoteUpdated,
		},
		{
			name:         "update-eligible",
			localID:      "pull-failure-update",
			identifier:   "EXT-UPDATE",
			externalRef:  "https://test.test/EXT-UPDATE",
			localUpdated: remoteUpdated.Add(time.Hour),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			local := &types.Issue{
				ID:        test.localID,
				Title:     "local",
				Status:    types.StatusOpen,
				Priority:  2,
				IssueType: types.TypeTask,
				UpdatedAt: test.localUpdated,
			}
			if test.externalRef != "" {
				ref := test.externalRef
				local.ExternalRef = &ref
			}
			store := &pullFailureStore{
				pureTestStore: newPureTestStore(local),
				tx: &pullTestTransaction{
					issue: local, addLabelErr: errors.New("label write failed"),
				},
			}
			mock := newMockTracker("test")
			mock.issues = []TrackerIssue{{
				ID: test.identifier, Identifier: test.identifier, Title: "remote", UpdatedAt: remoteUpdated,
			}}
			mock.fieldMapper = &mockMapper{issueToBeads: func(*TrackerIssue) *IssueConversion {
				return &IssueConversion{Issue: &types.Issue{
					ID: test.localID, Title: "remote", Status: types.StatusClosed,
					Priority: 2, IssueType: types.TypeTask, Labels: []string{"remote"},
				}}
			}}

			result, err := NewEngine(mock, store, "sync").Sync(ctx, SyncOptions{Pull: true, Push: true})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if result.PullStats.Errors != 1 || result.PullStats.Created != 0 || result.PullStats.Updated != 0 {
				t.Fatalf("PullStats = %+v, want one error and no create/update", result.PullStats)
			}
			if result.PushStats.Created != 0 || result.PushStats.Updated != 0 || len(mock.created) != 0 || len(mock.updated) != 0 {
				t.Fatalf("%s failed pull was pushed: PushStats=%+v create calls=%d update calls=%d",
					test.name, result.PushStats, len(mock.created), len(mock.updated))
			}
			if store.commits != 0 || local.Status != types.StatusOpen ||
				local.Title != "local" || len(local.Labels) != 0 || !local.UpdatedAt.Equal(test.localUpdated) {
				t.Fatalf("%s failed pull committed state: commits=%d issue=%+v", test.name, store.commits, local)
			}
			if test.externalRef == "" {
				if local.ExternalRef != nil {
					t.Fatalf("create-eligible failed pull left external_ref %q", *local.ExternalRef)
				}
			} else if local.ExternalRef == nil || *local.ExternalRef != test.externalRef {
				t.Fatalf("update-eligible failed pull changed external_ref to %v", local.ExternalRef)
			}
		})
	}
}

func TestReimportIssuePreservesLabels(t *testing.T) {
	ctx := context.Background()
	local := &types.Issue{
		ID:        "reimport-labels",
		Title:     "local",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Labels:    []string{"keep-local-label"},
	}
	store := &pullFailureStore{
		pureTestStore: newPureTestStore(local),
		tx:            &pullTestTransaction{issue: local},
	}
	mock := newMockTracker("test")
	mock.issues = []TrackerIssue{{ID: "EXT-2", Identifier: "EXT-2", Title: "remote"}}
	mock.fieldMapper = &mockMapper{issueToBeads: func(*TrackerIssue) *IssueConversion {
		return &IssueConversion{Issue: &types.Issue{
			Title: "remote", Status: types.StatusClosed, Priority: 1, IssueType: types.TypeTask,
		}}
	}}

	engine := NewEngine(mock, store, "sync")
	engine.reimportIssue(ctx, Conflict{IssueID: local.ID, ExternalIdentifier: "EXT-2"})

	if store.commits != 1 {
		t.Fatalf("reimport transaction commits = %d, want 1", store.commits)
	}
	if local.Status != types.StatusClosed || local.Title != "remote" {
		t.Fatalf("reimport result = %+v", local)
	}
	if len(local.Labels) != 1 || local.Labels[0] != "keep-local-label" {
		t.Fatalf("reimport changed local labels: %v", local.Labels)
	}
}

// createFailStore is a pullFailureStore whose CreateIssue refuses every
// issue, so a pull reaches its create branch and fails there.
type createFailStore struct {
	*pullFailureStore
}

func (s *createFailStore) CreateIssue(context.Context, *types.Issue, string) error {
	return errors.New("store refused create")
}

// TestEngineSyncCountsFailedPullCreate pins that a pull which cannot create
// the local issue for a fetched tracker issue counts the drop, so a caller
// reading Stats.Errors does not report the sync as complete.
func TestEngineSyncCountsFailedPullCreate(t *testing.T) {
	ctx := context.Background()
	store := &createFailStore{pullFailureStore: &pullFailureStore{
		pureTestStore: newPureTestStore(),
		tx:            &pullTestTransaction{issue: &types.Issue{}},
	}}
	mock := newMockTracker("test")
	mock.issues = []TrackerIssue{{
		ID: "EXT-NEW", Identifier: "EXT-NEW", URL: "https://test.test/EXT-NEW",
		Title: "new remote issue", UpdatedAt: time.Now().UTC(),
	}}
	mock.fieldMapper = &mockMapper{issueToBeads: func(ti *TrackerIssue) *IssueConversion {
		return &IssueConversion{Issue: &types.Issue{
			Title: ti.Title, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
		}}
	}}
	engine := NewEngine(mock, store, "sync")

	result, err := engine.Sync(ctx, SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if result.PullStats.Errors != 1 || result.Stats.Errors != 1 {
		t.Errorf("PullStats.Errors = %d, Stats.Errors = %d, want 1 and 1",
			result.PullStats.Errors, result.Stats.Errors)
	}
	if result.PullStats.Created != 0 {
		t.Errorf("PullStats.Created = %d, want 0", result.PullStats.Created)
	}
	named := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "EXT-NEW") {
			named = true
		}
	}
	if !named {
		t.Errorf("warnings = %q, want one naming EXT-NEW", result.Warnings)
	}
}

// TestEngineSyncCountsFailedPushUpdate pins the drop #8700 reported: a push
// whose tracker refuses the update of a linked, locally edited issue (Jira's
// 400 on a priority name its scheme lacks) counts the issue in Stats.Errors
// and names it in a warning, so a caller reading Stats.Errors does not
// report the sync as complete.
func TestEngineSyncCountsFailedPushUpdate(t *testing.T) {
	ctx := context.Background()
	store := newPureTestStore(&types.Issue{
		ID: "bd-edited", Title: "edited locally", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2,
		ExternalRef: strPtr("https://test.test/EXT-7"),
		UpdatedAt:   time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
	})
	mock := newMockTracker("test")
	mock.issues = []TrackerIssue{{
		ID: "EXT-7", Identifier: "EXT-7", URL: "https://test.test/EXT-7",
		Title: "remote", UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}}
	mock.updateErr = errors.New(`api returned 400: {"priority":"The priority selected is invalid."}`)
	engine := NewEngine(mock, store, "sync")

	result, err := engine.Sync(ctx, SyncOptions{Push: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if result.PushStats.Errors != 1 || result.Stats.Errors != 1 {
		t.Errorf("PushStats.Errors = %d, Stats.Errors = %d, want 1 and 1",
			result.PushStats.Errors, result.Stats.Errors)
	}
	if result.PushStats.Updated != 0 || result.PushStats.Skipped != 0 {
		t.Errorf("PushStats.Updated = %d, Skipped = %d, want 0 and 0",
			result.PushStats.Updated, result.PushStats.Skipped)
	}
	named := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "bd-edited") && strings.Contains(w, "The priority selected is invalid") {
			named = true
		}
	}
	if !named {
		t.Errorf("warnings = %q, want one naming bd-edited and the refusal", result.Warnings)
	}
}
