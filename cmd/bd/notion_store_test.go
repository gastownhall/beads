//go:build cgo

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/beads/internal/notion"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

func TestGetNotionConfigReadsDBPathWhenStoreUnset(t *testing.T) {
	saveAndRestoreGlobals(t)
	tempDir := t.TempDir()
	testDBPath := filepath.Join(tempDir, "test.db")
	// Its own database, not a branch of the shared one: getNotionConfig
	// reopens the store from metadata.json, which can name a database but
	// not a test branch.
	testStore := newTestStoreIsolatedDB(t, testDBPath, "test")
	defer testStore.Close()

	ctx := context.Background()
	if err := testStore.SetConfig(ctx, "notion.token", "path-token"); err != nil {
		t.Fatalf("SetConfig(notion.token): %v", err)
	}
	if err := testStore.SetConfig(ctx, "notion.data_source_id", "path-ds"); err != nil {
		t.Fatalf("SetConfig(notion.data_source_id): %v", err)
	}

	store = nil
	dbPath = testDBPath
	t.Setenv("NOTION_TOKEN", "")
	t.Setenv("NOTION_DATA_SOURCE_ID", "")
	t.Setenv("NOTION_VIEW_URL", "")

	cfg := getNotionConfig()
	if cfg.DataSourceID != "path-ds" {
		t.Fatalf("config = %+v", cfg)
	}
}

// BenchmarkNotionShouldPush runs one push's issue filter over 200 issues
// against an embedded store. Set BEADS_TEST_EMBEDDED_DOLT=1 to run.
func BenchmarkNotionShouldPush(b *testing.B) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		b.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt benchmarks")
	}
	ctx := b.Context()
	embedded, err := embeddeddolt.Open(ctx, filepath.Join(b.TempDir(), ".beads"), "bench", "main")
	if err != nil {
		b.Fatalf("open embedded store: %v", err)
	}
	oldStore := store
	store = embedded
	b.Cleanup(func() {
		store = oldStore
		_ = embedded.Close()
	})

	issue := &types.Issue{ID: "bench-1", IssueType: types.TypeTask}
	for b.Loop() {
		hooks := buildNotionPushHooks(ctx, &notion.Tracker{}, newNotionUnsupportedPushStats())
		for range 200 {
			hooks.ShouldPush(issue)
		}
	}
}
