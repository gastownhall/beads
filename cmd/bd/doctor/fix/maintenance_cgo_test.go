//go:build cgo

package fix

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/types"
)

func TestPatrolPollution_DeletesFromDoltWithoutJSONL(t *testing.T) {
	requireFixDoltContainer(t)
	port := fixTestServerPort()

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads: %v", err)
	}

	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerHost = "127.0.0.1"
	cfg.DoltServerPort = port
	h := sha256.Sum256([]byte(t.Name() + fmt.Sprintf("%d", time.Now().UnixNano())))
	cfg.DoltDatabase = "doctest_" + hex.EncodeToString(h[:6])
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	ctx := context.Background()
	store, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{CreateIfMissing: true})
	if err != nil {
		t.Fatalf("dolt.NewFromConfigWithOptions against running test container: %v", err)
	}
	if err := store.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		_ = store.Close()
		t.Fatalf("failed to set issue_prefix: %v", err)
	}

	createIssue := func(title string) {
		t.Helper()
		issue := &types.Issue{
			Title:     title,
			Status:    types.StatusOpen,
			Priority:  2,
			IssueType: types.TypeTask,
		}
		if err := store.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatalf("failed to create issue %q: %v", title, err)
		}
	}

	createEphemeralIssue := func(title string) {
		t.Helper()
		issue := &types.Issue{
			Title:     title,
			Status:    types.StatusOpen,
			Priority:  2,
			IssueType: types.TypeTask,
			Ephemeral: true,
		}
		if err := store.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatalf("failed to create ephemeral issue %q: %v", title, err)
		}
	}

	createIssue("Digest: mol-abc-patrol")
	createIssue("Session ended: cleanup check")
	createIssue("Normal issue should remain")
	createEphemeralIssue("Session ended: ephemeral wisp should remain")

	if err := store.Close(); err != nil {
		t.Fatalf("failed to close setup store: %v", err)
	}

	if _, err := os.Stat(filepath.Join(beadsDir, "issues.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expected no JSONL file before fix, stat err=%v", err)
	}

	if err := PatrolPollution(tmpDir); err != nil {
		t.Fatalf("PatrolPollution returned error: %v", err)
	}

	verifyStore, err := dolt.NewFromConfig(ctx, beadsDir)
	if err != nil {
		t.Fatalf("failed to reopen store for verification: %v", err)
	}
	defer func() { _ = verifyStore.Close() }()

	ephemeralFalse := false
	remaining, err := verifyStore.SearchIssues(ctx, "", types.IssueFilter{Ephemeral: &ephemeralFalse})
	if err != nil {
		t.Fatalf("failed to query remaining issues: %v", err)
	}
	if len(remaining) != 1 {
		t.Fatalf("len(remaining) = %d, want 1 persistent issue", len(remaining))
	}
	if remaining[0].Title != "Normal issue should remain" {
		t.Fatalf("remaining issue title = %q, want normal issue", remaining[0].Title)
	}

	ephemeralTrue := true
	wisps, err := verifyStore.SearchIssues(ctx, "", types.IssueFilter{Ephemeral: &ephemeralTrue})
	if err != nil {
		t.Fatalf("failed to query remaining wisps: %v", err)
	}
	if len(wisps) != 1 {
		t.Fatalf("len(wisps) = %d, want 1", len(wisps))
	}
	if wisps[0].Title != "Session ended: ephemeral wisp should remain" {
		t.Fatalf("wisp title = %q, want ephemeral session wisp", wisps[0].Title)
	}
}

// TestStaleClosedIssues_KeepsRetainedTypes drives the stale-closed-issues fix
// against a server-mode workspace whose types.retained names chore: the old
// closed chore stays, the old closed task goes. The fix deletes with no
// tombstone, so a retained bead must never be its to take. A types.retained
// key in config.yaml naming task is ignored, and the fix says so before it
// selects: the setting is read from the workspace database only.
func TestStaleClosedIssues_KeepsRetainedTypes(t *testing.T) {
	requireFixDoltContainer(t)
	port := fixTestServerPort()

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads: %v", err)
	}
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerHost = "127.0.0.1"
	cfg.DoltServerPort = port
	cfg.StaleClosedIssuesDays = 1
	h := sha256.Sum256([]byte(t.Name() + fmt.Sprintf("%d", time.Now().UnixNano())))
	cfg.DoltDatabase = "doctest_" + hex.EncodeToString(h[:6])
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	ctx := context.Background()
	store, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{CreateIfMissing: true})
	if err != nil {
		t.Fatalf("dolt.NewFromConfigWithOptions against running test container: %v", err)
	}
	if err := store.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		_ = store.Close()
		t.Fatalf("failed to set issue_prefix: %v", err)
	}
	if err := store.SetConfig(ctx, "types.retained", "chore"); err != nil {
		_ = store.Close()
		t.Fatalf("failed to set types.retained: %v", err)
	}
	old := time.Now().AddDate(0, 0, -30)
	seed := func(id string, issueType types.IssueType) {
		t.Helper()
		issue := &types.Issue{ID: id, Title: id, Status: types.StatusClosed, ClosedAt: &old, Priority: 2, IssueType: issueType}
		if err := store.CreateIssue(ctx, issue, "test"); err != nil {
			_ = store.Close()
			t.Fatalf("failed to create %s: %v", id, err)
		}
	}
	seed("bd-keyed", types.TypeChore)
	seed("bd-stale", types.TypeTask)
	if err := store.Close(); err != nil {
		t.Fatalf("failed to close setup store: %v", err)
	}

	t.Chdir(tmpDir)
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
	config.Set("types.retained", "task")

	var fixErr error
	out := captureFixStdout(t, func() { fixErr = StaleClosedIssues(tmpDir) })
	if fixErr != nil {
		t.Fatalf("StaleClosedIssues returned error: %v\n%s", fixErr, out)
	}
	warning := strings.Index(out, "Warning: types.retained in config.yaml (task) is ignored")
	cleaned := strings.Index(out, "Cleaned up 1 stale closed issue(s)")
	if warning < 0 || cleaned < 0 || warning > cleaned {
		t.Errorf("StaleClosedIssues printed:\n%s\nwant the ignored config.yaml warning, then the one task cleaned up", out)
	}

	verifyStore, err := dolt.NewFromConfig(ctx, beadsDir)
	if err != nil {
		t.Fatalf("failed to reopen store for verification: %v", err)
	}
	defer func() { _ = verifyStore.Close() }()
	if _, err := verifyStore.GetIssue(ctx, "bd-keyed"); err != nil {
		t.Errorf("bd-keyed (a retained type) is gone after the fix: %v", err)
	}
	if _, err := verifyStore.GetIssue(ctx, "bd-stale"); err == nil {
		t.Errorf("bd-stale survived the fix; want it deleted")
	}
}

// TestStaleClosedIssues_KeepsLiveDependents drives the stale-closed-issues fix
// against a server-mode workspace in which five old closed issues are each
// needed by a live one: a closed epic with an open child, a closed blocker of
// an open issue, a closed issue an open one tracks, and a closed epic whose
// closed child has an open child. The fix deletes the one old closed issue
// nothing depends on and keeps the five, and says so;
// every live issue keeps its edge. Before the hold-back the fix deleted the
// closed parent of an open child and left the child with no edge.
func TestStaleClosedIssues_KeepsLiveDependents(t *testing.T) {
	requireFixDoltContainer(t)
	port := fixTestServerPort()

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads: %v", err)
	}
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerHost = "127.0.0.1"
	cfg.DoltServerPort = port
	cfg.StaleClosedIssuesDays = 1
	h := sha256.Sum256([]byte(t.Name() + fmt.Sprintf("%d", time.Now().UnixNano())))
	cfg.DoltDatabase = "doctest_" + hex.EncodeToString(h[:6])
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	ctx := context.Background()
	store, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{CreateIfMissing: true})
	if err != nil {
		t.Fatalf("dolt.NewFromConfigWithOptions against running test container: %v", err)
	}
	if err := store.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		_ = store.Close()
		t.Fatalf("failed to set issue_prefix: %v", err)
	}
	old := time.Now().AddDate(0, 0, -30)
	seed := func(id string, status types.Status, issueType types.IssueType) {
		t.Helper()
		issue := &types.Issue{ID: id, Title: id, Status: status, Priority: 2, IssueType: issueType}
		if status == types.StatusClosed {
			issue.ClosedAt = &old
		}
		if err := store.CreateIssue(ctx, issue, "test"); err != nil {
			_ = store.Close()
			t.Fatalf("failed to create %s: %v", id, err)
		}
	}
	type edge struct {
		from, to string
		typ      types.DependencyType
	}
	edges := []edge{
		{"bd-child", "bd-parent", types.DepParentChild},
		{"bd-blocked", "bd-blocker", types.DepBlocks},
		{"bd-tracker", "bd-tracked", types.DepTracks},
		{"bd-middle", "bd-grandparent", types.DepParentChild},
		{"bd-grandchild", "bd-middle", types.DepParentChild},
	}
	seed("bd-parent", types.StatusClosed, types.TypeEpic)
	seed("bd-child", types.StatusOpen, types.TypeTask)
	seed("bd-blocker", types.StatusClosed, types.TypeTask)
	seed("bd-blocked", types.StatusOpen, types.TypeTask)
	seed("bd-tracked", types.StatusClosed, types.TypeTask)
	seed("bd-tracker", types.StatusOpen, types.TypeTask)
	seed("bd-grandparent", types.StatusClosed, types.TypeEpic)
	seed("bd-middle", types.StatusClosed, types.TypeEpic)
	seed("bd-grandchild", types.StatusOpen, types.TypeTask)
	seed("bd-lone", types.StatusClosed, types.TypeTask)
	for _, e := range edges {
		if err := store.AddDependency(ctx, &types.Dependency{IssueID: e.from, DependsOnID: e.to, Type: e.typ}, "test"); err != nil {
			_ = store.Close()
			t.Fatalf("failed to add %s edge %s -> %s: %v", e.typ, e.from, e.to, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("failed to close setup store: %v", err)
	}

	var fixErr error
	out := captureFixStdout(t, func() { fixErr = StaleClosedIssues(tmpDir) })
	if fixErr != nil {
		t.Fatalf("StaleClosedIssues returned error: %v\n%s", fixErr, out)
	}
	if !strings.Contains(out, "Cleaned up 1 stale closed issue(s)") || !strings.Contains(out, "Kept 5 closed issue(s) a live issue depends on") {
		t.Errorf("StaleClosedIssues printed:\n%s\nwant one issue cleaned up and five kept for a live dependent", out)
	}

	verifyStore, err := dolt.NewFromConfig(ctx, beadsDir)
	if err != nil {
		t.Fatalf("failed to reopen store for verification: %v", err)
	}
	defer func() { _ = verifyStore.Close() }()
	if _, err := verifyStore.GetIssue(ctx, "bd-lone"); err == nil {
		t.Errorf("bd-lone survived the fix; want it deleted, since nothing depends on it")
	}
	for _, e := range edges {
		for _, id := range []string{e.from, e.to} {
			if _, err := verifyStore.GetIssue(ctx, id); err != nil {
				t.Errorf("%s is gone after the fix, but a live issue depends on it or it is live: %v", id, err)
			}
		}
		deps, err := verifyStore.GetDependencyRecords(ctx, e.from)
		if err != nil {
			t.Fatalf("GetDependencyRecords(%s): %v", e.from, err)
		}
		found := false
		for _, dep := range deps {
			if dep.DependsOnID == e.to && dep.Type == e.typ {
				found = true
			}
		}
		if !found {
			t.Errorf("%s lost its %s edge to %s after the fix; its edges are %+v", e.from, e.typ, e.to, deps)
		}
	}
}
