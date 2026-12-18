//go:build cgo && integration
// +build cgo,integration

package fixtures

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/types"
)

// newFixtureStore opens a store for one test on the shared test server, in a
// database of the test's own that the open creates. A dolt.Config with only a
// Path names the default database "beads", which no test server holds, and an
// open without CreateIfMissing refuses a database that is not there, so each
// test names a testdb_ database and asks for it to be made. The database is
// not dropped: the server belongs to this test process and ends with it.
func newFixtureStore(t *testing.T) *dolt.DoltStore {
	t.Helper()
	testutil.RequireDoltContainer(t)
	// The open refuses a testdb_ database unless the server is declared a
	// test server. This one is: RequireDoltContainer started it for this
	// process.
	t.Setenv("BEADS_TEST_SERVER", "1")

	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("Failed to generate a database name: %v", err)
	}
	store, err := dolt.New(context.Background(), &dolt.Config{
		Path:            t.TempDir(),
		CommitterName:   "fixtures",
		CommitterEmail:  "fixtures@example.com",
		Database:        "testdb_" + hex.EncodeToString(buf),
		ServerPort:      testutil.DoltContainerPortInt(),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestLargeDolt(t *testing.T) {
	store := newFixtureStore(t)

	ctx := context.Background()

	// Initialize database with prefix
	if err := store.SetConfig(ctx, "issue_prefix", "bd-"); err != nil {
		t.Fatalf("Failed to set issue_prefix: %v", err)
	}

	if err := LargeDolt(ctx, store); err != nil {
		t.Fatalf("LargeDolt failed: %v", err)
	}

	// Verify issue count
	allIssues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("Failed to search issues: %v", err)
	}

	if len(allIssues) != 10000 {
		t.Errorf("Expected 10000 issues, got %d", len(allIssues))
	}

	// Verify we have epics, features, and tasks
	var epics, features, tasks int
	for _, issue := range allIssues {
		switch issue.IssueType {
		case types.TypeEpic:
			epics++
		case types.TypeFeature:
			features++
		case types.TypeTask:
			tasks++
		}
	}

	if epics == 0 || features == 0 || tasks == 0 {
		t.Errorf("Missing issue types: epics=%d, features=%d, tasks=%d", epics, features, tasks)
	}

	t.Logf("Created %d epics, %d features, %d tasks", epics, features, tasks)
}

func TestXLargeDolt(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping XLarge test in short mode")
	}

	store := newFixtureStore(t)

	ctx := context.Background()

	// Initialize database with prefix
	if err := store.SetConfig(ctx, "issue_prefix", "bd-"); err != nil {
		t.Fatalf("Failed to set issue_prefix: %v", err)
	}

	if err := XLargeDolt(ctx, store); err != nil {
		t.Fatalf("XLargeDolt failed: %v", err)
	}

	// Verify issue count
	allIssues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("Failed to search issues: %v", err)
	}

	if len(allIssues) != 20000 {
		t.Errorf("Expected 20000 issues, got %d", len(allIssues))
	}
}

func TestLargeFromJSONL(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping JSONL test in short mode")
	}

	store := newFixtureStore(t)

	ctx := context.Background()

	// Initialize database with prefix
	if err := store.SetConfig(ctx, "issue_prefix", "bd-"); err != nil {
		t.Fatalf("Failed to set issue_prefix: %v", err)
	}

	tempDir := t.TempDir()

	if err := LargeFromJSONL(ctx, store, tempDir); err != nil {
		t.Fatalf("LargeFromJSONL failed: %v", err)
	}

	// Verify issue count
	allIssues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("Failed to search issues: %v", err)
	}

	if len(allIssues) != 10000 {
		t.Errorf("Expected 10000 issues, got %d", len(allIssues))
	}
}
