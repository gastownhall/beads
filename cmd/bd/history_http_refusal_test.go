package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// historyErrBackend answers History with a fixed error, the way an http store
// answers a server whose engine keeps no commit history.
type historyErrBackend struct{ err error }

func (b historyErrBackend) History(context.Context, string) ([]*storage.HistoryEntry, error) {
	return nil, b.err
}

func (b historyErrBackend) IterEvents(context.Context, string, int) (storage.Iter[types.Event], error) {
	return nil, b.err
}

// TestHistoryUnavailableMessagePointsAtEvents pins what a user reads when a
// connected server keeps no commit history (listIssueHistory's 409
// history_unavailable): the refusal names `bd history <id> --events`, which
// that server still serves, and the error stays classifiable.
func TestHistoryUnavailableMessagePointsAtEvents(t *testing.T) {
	err := &httpclient.HistoryUnavailableError{ID: "bd-7", Err: fmt.Errorf("wire: %w", issueops.ErrHistoryUnavailable)}
	if !errors.Is(err, issueops.ErrHistoryUnavailable) {
		t.Fatalf("errors.Is(%v, ErrHistoryUnavailable) = false", err)
	}
	prev := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = prev })

	var runErr error
	stderr := captureStderr(t, func() {
		runErr = runHistory(context.Background(), historyErrBackend{err: err}, "bd-7", 0, false)
	})
	if runErr == nil {
		t.Fatal("runHistory returned nil, want the refusal")
	}
	want := "this workspace's server keeps no commit history; bd history bd-7 --events shows its audit trail"
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want it to contain %q", stderr, want)
	}
}

// roleHistoryBackend publishes the IssueHistory role beside the legacy reads,
// as every storage.DoltStorage does, and records what the role was asked.
type roleHistoryBackend struct {
	historyErrBackend
	asked []issueops.IssueHistoryRequest
}

func (b *roleHistoryBackend) IssueHistory() (issueops.IssueHistory, error) { return b, nil }

func (b *roleHistoryBackend) Events(context.Context, issueops.IssueEventsRequest) (issueops.IssueEventsPage, error) {
	return issueops.IssueEventsPage{}, nil
}

func (b *roleHistoryBackend) Snapshots(_ context.Context, req issueops.IssueHistoryRequest) ([]issueops.IssueSnapshot, error) {
	b.asked = append(b.asked, req)
	return []issueops.IssueSnapshot{{CommitHash: "c9", Committer: "a", Issue: &types.Issue{ID: req.IssueID}}}, nil
}

// TestHistoryLimitReachesTheRole pins that `bd history --limit N` asks the
// backend for N snapshots (so a connected workspace sends `limit` to the
// server) rather than reading the whole history and truncating, and that no
// --limit keeps the legacy whole read.
func TestHistoryLimitReachesTheRole(t *testing.T) {
	b := &roleHistoryBackend{historyErrBackend: historyErrBackend{err: errors.New("legacy History must not be called with --limit")}}
	got, err := readHistory(context.Background(), b, "bd-3", 2)
	if err != nil {
		t.Fatalf("readHistory(limit 2): %v", err)
	}
	if len(b.asked) != 1 || b.asked[0] != (issueops.IssueHistoryRequest{IssueID: "bd-3", Limit: 2}) {
		t.Fatalf("role asked %+v, want one {bd-3 2}", b.asked)
	}
	if len(got) != 1 || got[0].CommitHash != "c9" || got[0].Issue.ID != "bd-3" {
		t.Fatalf("entries = %+v", got)
	}
	if _, err := readHistory(context.Background(), b, "bd-3", 0); err == nil || len(b.asked) != 1 {
		t.Fatalf("no --limit: err %v, role asks %d; want the legacy History read", err, len(b.asked))
	}
}

// emptyRoleHistoryBackend answers the role with no snapshots.
type emptyRoleHistoryBackend struct{ roleHistoryBackend }

func (b *emptyRoleHistoryBackend) IssueHistory() (issueops.IssueHistory, error) { return b, nil }

func (b *emptyRoleHistoryBackend) Snapshots(context.Context, issueops.IssueHistoryRequest) ([]issueops.IssueSnapshot, error) {
	return []issueops.IssueSnapshot{}, nil
}

// TestHistoryLimitEmptyPrintsNull: `bd history <id> --limit N --json` on an
// issue with no snapshots prints `null`, exactly as the read without --limit
// does, even though the role answers an empty (non-nil) slice.
func TestHistoryLimitEmptyPrintsNull(t *testing.T) {
	prev := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = prev })
	b := &emptyRoleHistoryBackend{}
	out := captureStdout(t, func() error {
		return runHistory(context.Background(), b, "bd-none", 3, false)
	})
	if strings.TrimSpace(out) != "null" {
		t.Fatalf("stdout = %q, want null", out)
	}
}
