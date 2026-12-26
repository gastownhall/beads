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

// deferPerIDFailureExitCode is the exit code bd defer and bd undefer give on
// the direct route when one id's write fails and the other ids still run.
// Native fix C1 (bdp-cli-conflict-20261107-fixes-c-exit-flags, #7972, #8919)
// made it 1: an exit 0 told a script the issue was deferred when nothing was
// written. The proxied route's twin is proxied_lookup_failure_test.go's
// exitsZero.
const deferPerIDFailureExitCode = 1

// deferPerIDFailureStore fails the write for one id, which no real store does
// on demand. The embedded nil DoltStorage makes any other call panic, so a
// command that wanders off the path under test fails loudly.
type deferPerIDFailureStore struct {
	storage.DoltStorage
	issues  map[string]*types.Issue
	failID  string
	written []string
	// commits records each Dolt commit the command asked the store for.
	commits []string
}

// Commit records the commit a partial failure makes of what it wrote before
// its nonzero exit (the exit skips the post-run hook that would make it).
func (s *deferPerIDFailureStore) Commit(_ context.Context, message string) error {
	s.commits = append(s.commits, message)
	return nil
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
			// Auto-commit on, as a workspace's default: the partial failure
			// then commits what it wrote (commitPendingIfEmbedded) before its
			// nonzero exit. Pinned here rather than left to whatever an
			// earlier test in the process set.
			oldStore, oldDidWrite, oldAutoCommit := store, commandDidWrite.Load(), doltAutoCommit
			store = stub
			doltAutoCommit = "on"
			t.Cleanup(func() {
				store = oldStore
				commandDidWrite.Store(oldDidWrite)
				doltAutoCommit = oldAutoCommit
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
			// On an embedded workspace the id that was written is committed
			// before the exit, under this command's name; the failed one is
			// not named. Off the embedded route nothing is committed here.
			if isEmbeddedMode() {
				if len(stub.commits) != 1 || !strings.Contains(stub.commits[0], tc.name+" ") ||
					!strings.Contains(stub.commits[0], "t-good") || strings.Contains(stub.commits[0], "t-bad") {
					t.Errorf("commits %q, want one bd %s commit naming t-good and not t-bad", stub.commits, tc.name)
				}
			} else if len(stub.commits) != 0 {
				t.Errorf("commits %q off the embedded route, want none", stub.commits)
			}
		})
	}
}
