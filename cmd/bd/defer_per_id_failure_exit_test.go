package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// deferPerIDFailureExitCode is the exit code bd defer and bd undefer give on
// the direct route when one id's write fails and the other ids still run: a
// failed write is a failure, so the command exits 1 once the other ids have
// run (gastownhall/bdp#870, where a defer over bd connect that wrote nothing
// exited 0). An undefer of an issue that is not deferred is a no-op, not a
// failed write; protocol/exit_codes_test.go pins that case. The proxied
// route's twin is proxied_lookup_failure_test.go's exitsZero.
const deferPerIDFailureExitCode = 1

// deferPerIDFailureStore fails the write for one id, which no real store does
// on demand. The embedded nil DoltStorage makes any other call panic, so a
// command that wanders off the path under test fails loudly.
type deferPerIDFailureStore struct {
	storage.DoltStorage
	issues  map[string]*types.Issue
	failID  string
	failErr error // what the failing write returns; a plain error when nil
	written []string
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
	return s.issues[id], nil
}

func (s *deferPerIDFailureStore) UpdateIssue(_ context.Context, id string, _ map[string]interface{}, _ string) error {
	if id == s.failID {
		if s.failErr != nil {
			return s.failErr
		}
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

// TestDeferAndUndeferRefusedByHTTPBackendExitNonZero is gastownhall/bdp#870's
// case: on a workspace connected with bd connect, the http backend refuses the
// write, so nothing is written, and the command must not exit 0.
func TestDeferAndUndeferRefusedByHTTPBackendExitNonZero(t *testing.T) {
	refused := &httpclient.ErrHTTPUnsupported{
		Unsup:     &storage.ErrUnsupported{Op: "UpdateIssue", Backend: httpclient.Backend},
		ServerURL: "http://127.0.0.1:1",
	}
	for _, tc := range []struct {
		name   string
		run    func() error
		status types.Status
		says   string
	}{
		{
			name:   "defer",
			run:    func() error { return deferCmd.RunE(deferCmd, []string{"t-only"}) },
			status: types.StatusOpen,
			says:   "Error deferring t-only: " + refused.Error(),
		},
		{
			name:   "undefer",
			run:    func() error { return undeferCmd.RunE(undeferCmd, []string{"t-only"}) },
			status: types.StatusDeferred,
			says:   "Error undeferring t-only: " + refused.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &deferPerIDFailureStore{failID: "t-only", failErr: refused, issues: map[string]*types.Issue{
				"t-only": {ID: "t-only", Status: tc.status},
			}}
			oldStore, oldDidWrite := store, commandDidWrite.Load()
			store = stub
			t.Cleanup(func() {
				store = oldStore
				commandDidWrite.Store(oldDidWrite)
			})

			var err error
			stderr := captureStderrDuring(t, func() { err = tc.run() })

			code, ok := exitCodeFromError(err)
			if err == nil || !ok || code != 1 {
				t.Errorf("bd %s refused by the http backend: err %v, want exit 1", tc.name, err)
			}
			if !strings.Contains(stderr, tc.says) {
				t.Errorf("stderr = %q, want %q", stderr, tc.says)
			}
			if len(stub.written) != 0 {
				t.Errorf("wrote %v, want nothing", stub.written)
			}
		})
	}
}
