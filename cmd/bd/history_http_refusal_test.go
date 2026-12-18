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
