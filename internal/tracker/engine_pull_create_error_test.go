package tracker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// failingCreateStore fails every local create, as a store rejecting a new
// pulled issue does.
type failingCreateStore struct {
	*pullHashStore
}

func (s *failingCreateStore) CreateIssue(context.Context, *types.Issue, string) error {
	return errors.New("create rejected")
}

// TestEnginePullCountsFailedCreate pins that a pull which cannot create the
// local issue for a new remote issue counts it as an error, so callers that
// key on Stats.Errors do not report the dropped issue as a success.
func TestEnginePullCountsFailedCreate(t *testing.T) {
	f := newPushHashFixture()
	f.mock.issues = append(f.mock.issues, TrackerIssue{
		ID: "EXT-2", Identifier: "EXT-2", URL: "https://test.test/EXT-2", Title: "new",
		UpdatedAt: f.mock.issues[0].UpdatedAt,
	})
	engine := NewEngine(f.mock, &failingCreateStore{f.store}, "sync")
	engine.PushHooks = titlePushHooks()

	result := runSync(t, engine, SyncOptions{Pull: true})
	if result.PullStats.Errors != 1 || result.Stats.Errors != 1 {
		t.Fatalf("errors = pull %d, total %d; want 1 and 1", result.PullStats.Errors, result.Stats.Errors)
	}
	if result.Stats.Created != 0 {
		t.Fatalf("created = %d, want 0", result.Stats.Created)
	}
	found := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "Failed to create issue for EXT-2") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings %q lack the failed create of EXT-2", result.Warnings)
	}
}
