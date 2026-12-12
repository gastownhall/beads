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

// runDeferWithStub runs bd defer's direct route over stub with args and
// returns the exit code main would give and the stderr it printed.
func runDeferWithStub(t *testing.T, stub *deferPerIDFailureStore, args ...string) (int, string) {
	t.Helper()
	oldStore, oldDidWrite := store, commandDidWrite.Load()
	store = stub
	t.Cleanup(func() {
		store = oldStore
		commandDidWrite.Store(oldDidWrite)
	})
	var err error
	stderr := captureStderrDuring(t, func() { err = deferCmd.RunE(deferCmd, args) })
	code := 0
	if err != nil {
		code = 1 // what main does with an error that names no code
		if c, ok := exitCodeFromError(err); ok {
			code = c
		}
	}
	return code, stderr
}

// TestDeferRefusesClosedIssue pins bd-g416b2 at the command's seam: deferring
// a closed issue would run storage's reopen path and wipe its close metadata,
// so bd defer refuses it, writes nothing for it, points at bd reopen, and
// exits 1.
func TestDeferRefusesClosedIssue(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantWritten []string
	}{
		{name: "closed_alone", args: []string{"t-closed"}},
		{name: "closed_twice", args: []string{"t-closed", "t-closed"}},
		// A closed issue is a per-issue conflict: the open issue named
		// beside it is still deferred, and the command still exits 1.
		{name: "mixed_batch", args: []string{"t-closed", "t-open"}, wantWritten: []string{"t-open"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &deferPerIDFailureStore{issues: map[string]*types.Issue{
				"t-closed": {ID: "t-closed", Status: types.StatusClosed},
				"t-open":   {ID: "t-open", Status: types.StatusOpen},
			}}
			code, stderr := runDeferWithStub(t, stub, tc.args...)
			if code != 1 {
				t.Errorf("bd defer %v on a closed issue: exit %d, want 1\nstderr:\n%s", tc.args, code, stderr)
			}
			for _, want := range []string{"Cannot defer t-closed", "it is closed", "bd reopen t-closed"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			}
			wantRefusals := strings.Count(strings.Join(tc.args, " "), "t-closed")
			if n := strings.Count(stderr, "Cannot defer t-closed"); n != wantRefusals {
				t.Errorf("refusal printed %d times, want once per closed argument (%d)\nstderr:\n%s", n, wantRefusals, stderr)
			}
			if !slices.Equal(stub.written, tc.wantWritten) {
				t.Errorf("wrote %v, want %v (nothing for a closed issue)", stub.written, tc.wantWritten)
			}
		})
	}
}

// TestDeferNonClosedIssuesUnchanged pins that the closed-issue refusal
// (bd-g416b2) leaves every other status alone: open, in-progress and
// already-deferred issues are all deferred, nothing is refused, and the
// command exits 0.
func TestDeferNonClosedIssuesUnchanged(t *testing.T) {
	stub := &deferPerIDFailureStore{issues: map[string]*types.Issue{
		"t-open":     {ID: "t-open", Status: types.StatusOpen},
		"t-progress": {ID: "t-progress", Status: types.StatusInProgress},
		"t-deferred": {ID: "t-deferred", Status: types.StatusDeferred},
	}}
	args := []string{"t-open", "t-progress", "t-deferred"}
	code, stderr := runDeferWithStub(t, stub, args...)
	if code != 0 {
		t.Errorf("bd defer %v: exit %d, want 0\nstderr:\n%s", args, code, stderr)
	}
	if strings.Contains(stderr, "Cannot defer") {
		t.Errorf("bd defer refused an issue that is not closed\nstderr:\n%s", stderr)
	}
	if !slices.Equal(stub.written, args) {
		t.Errorf("wrote %v, want %v", stub.written, args)
	}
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
	code, stderr := runDeferWithStub(t, stub, "t-loadfail", "t-open")
	if code != deferPerIDFailureExitCode {
		t.Errorf("bd defer with one id's read failing: exit %d, want %d\nstderr:\n%s", code, deferPerIDFailureExitCode, stderr)
	}
	if !strings.Contains(stderr, "Error loading t-loadfail: the read failed") {
		t.Errorf("stderr = %q, want an 'Error loading t-loadfail' line", stderr)
	}
	if !slices.Equal(stub.written, []string{"t-open"}) {
		t.Errorf("wrote %v, want the other id to have run", stub.written)
	}
}
