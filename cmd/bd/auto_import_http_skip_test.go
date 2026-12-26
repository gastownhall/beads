package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// emptyHTTPWorkspaceStore is an http workspace's store that reports an EMPTY
// server: the one shape every auto-import guard below the http skip lets
// through (a non-empty issues.jsonl beside a server with no issues). Its
// GetStatistics answers zero issues, and Unwrap hands storage.UnwrapStore the
// *httpclient.Store, as the hook and telemetry decorators do.
type emptyHTTPWorkspaceStore struct {
	*httpclient.Store
	statsCalls atomic.Int32
}

func (s *emptyHTTPWorkspaceStore) GetStatistics(context.Context) (*types.Statistics, error) {
	s.statsCalls.Add(1)
	return &types.Statistics{}, nil
}

func (s *emptyHTTPWorkspaceStore) Unwrap() storage.DoltStorage { return s.Store }

// TestMaybeAutoImportJSONLSkipsAnHTTPWorkspace pins the explicit skip that
// retires ledger row L6: a local issues.jsonl is never auto-imported into a
// shared server as a pre-run side effect, now that the http store serves bd
// import. The skip comes before any read of the server (no GetStatistics), no
// importer runs, no stamp is written, and nothing is printed.
func TestMaybeAutoImportJSONLSkipsAnHTTPWorkspace(t *testing.T) {
	dir := t.TempDir()
	writeAutoImportFixtureJSONL(t, dir)
	count := swapFallbackImporter(t, errors.New("the fallback importer must not run for an http workspace"))

	base, err := url.Parse("https://api.example.test")
	if err != nil {
		t.Fatal(err)
	}
	s := &emptyHTTPWorkspaceStore{Store: httpclient.New(httpclient.Target{BaseURL: base}, nil, nil)}
	if !isHTTPWorkspaceStore(s) {
		t.Fatal("isHTTPWorkspaceStore does not see through the decorator to the http store")
	}

	stderr := captureHookStderr(t, func() { maybeAutoImportJSONL(context.Background(), s, dir) })

	if got := count.Load(); got != 0 {
		t.Errorf("the fallback importer ran %d time(s) against an http workspace", got)
	}
	if got := s.statsCalls.Load(); got != 0 {
		t.Errorf("GetStatistics was called %d time(s); the http skip must come before any server read", got)
	}
	if _, err := os.Stat(autoImportStampPath(dir)); !os.IsNotExist(err) {
		t.Errorf("an auto-import stamp was written for an http workspace (stat err %v)", err)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Errorf("the skip printed %q; it is silent", stderr)
	}
}

// TestMaybeAutoImportJSONLStillRunsForALocalStore is the skip's control: the
// same fixture beside an empty LOCAL store still auto-imports, so the test
// above fails for the skip and not for a fixture that never imports.
func TestMaybeAutoImportJSONLStillRunsForALocalStore(t *testing.T) {
	dir := t.TempDir()
	writeAutoImportFixtureJSONL(t, dir)
	count := swapFallbackImporter(t, nil)

	maybeAutoImportJSONL(context.Background(), &fakeFallbackStore{statsTotalIssues: 0}, dir)

	if got := count.Load(); got != 1 {
		t.Fatalf("the fallback importer ran %d time(s) for an empty local store, want 1", got)
	}
}
