package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// deferPerIDFailureExitCode is the exit code bd defer and bd undefer give
// TODAY on the direct route when one id's write fails and the other ids still
// run. Native fix C1 (bdp-cli-conflict-20261107-fixes-c-exit-flags) makes it
// 1; until that ruling it is a pin, and the PR that lands C1 changes this
// line. The proxied route's twin is proxied_lookup_failure_test.go's exitsZero.
const deferPerIDFailureExitCode = 0

// deferPerIDFailureStore fails the write for one id, which no real store does
// on demand. The embedded nil DoltStorage makes any other call panic, so a
// command that wanders off the path under test fails loudly.
type deferPerIDFailureStore struct {
	storage.DoltStorage
	issues     map[string]*types.Issue
	failID     string
	failLoadID string
	written    []string
}

func (s *deferPerIDFailureStore) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range filter.IDs {
		if issue, ok := s.issues[id]; ok {
			out = append(out, issue)
		}
	}
	return out, nil
}

func (s *deferPerIDFailureStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	if id == s.failLoadID {
		return nil, errors.New("the read failed")
	}
	return s.issues[id], nil
}

func (s *deferPerIDFailureStore) UpdateIssue(_ context.Context, id string, _ map[string]interface{}, _ string) error {
	if id == s.failID {
		return errors.New("the write failed")
	}
	s.written = append(s.written, id)
	return nil
}

// IssueLifecycle answers for the same write, so the pin holds whichever way
// the commands reach the store: native fix B8 moves them onto the role.
func (s *deferPerIDFailureStore) IssueLifecycle() (issueops.Lifecycle, error) {
	return deferPerIDFailureLifecycle{store: s}, nil
}

type deferPerIDFailureLifecycle struct {
	issueops.Lifecycle
	store *deferPerIDFailureStore
}

func (l deferPerIDFailureLifecycle) Update(ctx context.Context, req issueops.UpdateRequest) (issueops.UpdateResult, error) {
	if err := l.store.UpdateIssue(ctx, req.IssueID, nil, req.Actor); err != nil {
		return issueops.UpdateResult{}, err
	}
	return issueops.UpdateResult{Issue: l.store.issues[req.IssueID]}, nil
}

// TestDeferRefusesClosedIssue pins the direct route's closed-issue refusal at
// the command seam (bd-g416b2): deferring a closed issue would run storage's
// reopen branch and silently wipe closed_at/close_reason/closed_by_session,
// so bd defer refuses it, keeps the rest of the batch running, and exits 1 —
// unlike a generic per-ID write or lookup failure, which stays exit 0
// (TestDeferAndUndeferPerIDWriteFailureExitCode below).
func TestDeferRefusesClosedIssue(t *testing.T) {
	t.Run("mixed_batch_defers_open_ids", func(t *testing.T) {
		stub := &deferPerIDFailureStore{issues: map[string]*types.Issue{
			"t-closed": {ID: "t-closed", Status: types.StatusClosed},
			"t-open":   {ID: "t-open", Status: types.StatusOpen},
		}}
		oldStore, oldDidWrite := store, commandDidWrite.Load()
		store = stub
		t.Cleanup(func() {
			store = oldStore
			commandDidWrite.Store(oldDidWrite)
		})

		var err error
		stderr := captureStderrDuring(t, func() { err = deferCmd.RunE(deferCmd, []string{"t-closed", "t-open"}) })

		code := 0
		if err != nil {
			code = 1 // what main does with an error that names no code
			if c, ok := exitCodeFromError(err); ok {
				code = c
			}
		}
		if code != 1 {
			t.Errorf("bd defer with a closed id: exit %d (err %v), want 1", code, err)
		}
		if !strings.Contains(stderr, "Cannot defer t-closed") {
			t.Errorf("stderr = %q, want a refusal naming t-closed", stderr)
		}
		if !strings.Contains(stderr, "bd reopen t-closed") {
			t.Errorf("stderr = %q, want a 'bd reopen t-closed' hint", stderr)
		}
		if !slices.Equal(stub.written, []string{"t-open"}) {
			t.Errorf("wrote %v, want the open id deferred and the closed id untouched", stub.written)
		}
	})

	t.Run("closed_alone_writes_nothing", func(t *testing.T) {
		stub := &deferPerIDFailureStore{issues: map[string]*types.Issue{
			"t-closed": {ID: "t-closed", Status: types.StatusClosed},
		}}
		oldStore, oldDidWrite := store, commandDidWrite.Load()
		store = stub
		t.Cleanup(func() {
			store = oldStore
			commandDidWrite.Store(oldDidWrite)
		})

		var err error
		stderr := captureStderrDuring(t, func() { err = deferCmd.RunE(deferCmd, []string{"t-closed"}) })

		code := 0
		if err != nil {
			code = 1 // what main does with an error that names no code
			if c, ok := exitCodeFromError(err); ok {
				code = c
			}
		}
		if code != 1 {
			t.Errorf("bd defer on a closed id: exit %d (err %v), want 1", code, err)
		}
		if !strings.Contains(stderr, "Cannot defer t-closed") {
			t.Errorf("stderr = %q, want a refusal naming t-closed", stderr)
		}
		if len(stub.written) != 0 {
			t.Errorf("wrote %v, want nothing written for an all-closed batch", stub.written)
		}
	})

	t.Run("closed_id_given_twice", func(t *testing.T) {
		// Each occurrence is refused on its own line; nothing is written.
		stub := &deferPerIDFailureStore{issues: map[string]*types.Issue{
			"t-closed": {ID: "t-closed", Status: types.StatusClosed},
		}}
		oldStore, oldDidWrite := store, commandDidWrite.Load()
		store = stub
		t.Cleanup(func() {
			store = oldStore
			commandDidWrite.Store(oldDidWrite)
		})

		var err error
		stderr := captureStderrDuring(t, func() { err = deferCmd.RunE(deferCmd, []string{"t-closed", "t-closed"}) })

		code := 0
		if err != nil {
			code = 1 // what main does with an error that names no code
			if c, ok := exitCodeFromError(err); ok {
				code = c
			}
		}
		if code != 1 {
			t.Errorf("bd defer on a repeated closed id: exit %d (err %v), want 1", code, err)
		}
		if n := strings.Count(stderr, "Cannot defer t-closed"); n != 2 {
			t.Errorf("refusal printed %d times, want exactly twice\nstderr:\n%s", n, stderr)
		}
		if len(stub.written) != 0 {
			t.Errorf("wrote %v, want nothing written", stub.written)
		}
	})
}

// TestDeferLookupFailureWithoutReasonKeepsExitZero pins the per-ID failure
// contract for a batch with no closed issue (bd-g416b2): the direct route now
// loads every issue for the closed guard, so a per-ID read failure is
// reported as "Error loading <id>" and keeps exit 0 even without --reason,
// where the base never read the issue at all and deferred it blindly.
func TestDeferLookupFailureWithoutReasonKeepsExitZero(t *testing.T) {
	stub := &deferPerIDFailureStore{failLoadID: "t-loadfail", issues: map[string]*types.Issue{
		"t-loadfail": {ID: "t-loadfail", Status: types.StatusOpen},
		"t-open":     {ID: "t-open", Status: types.StatusOpen},
	}}
	oldStore, oldDidWrite := store, commandDidWrite.Load()
	store = stub
	t.Cleanup(func() {
		store = oldStore
		commandDidWrite.Store(oldDidWrite)
	})

	var err error
	stderr := captureStderrDuring(t, func() { err = deferCmd.RunE(deferCmd, []string{"t-loadfail", "t-open"}) })

	if err != nil {
		t.Errorf("bd defer with one id's read failing: err %v, want nil (exit 0)", err)
	}
	if !strings.Contains(stderr, "Error loading t-loadfail: the read failed") {
		t.Errorf("stderr = %q, want an 'Error loading t-loadfail' line", stderr)
	}
	if !slices.Equal(stub.written, []string{"t-open"}) {
		t.Errorf("wrote %v, want the other id to have run", stub.written)
	}
}

// TestDeferAndUndeferPerIDWriteFailureExitCode pins the direct route at the
// command's seam: one id's write fails, it is reported, the other id still
// runs, and the command exits deferPerIDFailureExitCode.
func TestDeferAndUndeferPerIDWriteFailureExitCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		run    func() error
		status types.Status
		says   string
	}{
		{
			name:   "defer",
			run:    func() error { return deferCmd.RunE(deferCmd, []string{"t-bad", "t-good"}) },
			status: types.StatusOpen,
			says:   "Error deferring t-bad: the write failed",
		},
		{
			name:   "undefer",
			run:    func() error { return undeferCmd.RunE(undeferCmd, []string{"t-bad", "t-good"}) },
			status: types.StatusDeferred,
			says:   "Error undeferring t-bad: the write failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &deferPerIDFailureStore{failID: "t-bad", issues: map[string]*types.Issue{
				"t-bad":  {ID: "t-bad", Status: tc.status},
				"t-good": {ID: "t-good", Status: tc.status},
			}}
			oldStore, oldDidWrite := store, commandDidWrite.Load()
			store = stub
			t.Cleanup(func() {
				store = oldStore
				commandDidWrite.Store(oldDidWrite)
			})

			var err error
			stderr := captureStderrDuring(t, func() { err = tc.run() })

			code := 0
			if err != nil {
				code = 1 // what main does with an error that names no code
				if c, ok := exitCodeFromError(err); ok {
					code = c
				}
			}
			if code != deferPerIDFailureExitCode {
				t.Errorf("bd %s with one id's write failing: exit %d (err %v), want %d", tc.name, code, err, deferPerIDFailureExitCode)
			}
			if !strings.Contains(stderr, tc.says) {
				t.Errorf("stderr = %q, want %q", stderr, tc.says)
			}
			if !slices.Equal(stub.written, []string{"t-good"}) {
				t.Errorf("wrote %v, want the other id to have run", stub.written)
			}
		})
	}
}
