//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/types"
)

// TestGitAddFile_InWorktreeHook_StagesCorrectPath is a regression test for
// GH#3311: when bd's pre-commit hook calls git add with GIT_DIR inherited
// from the parent hook invocation, git defaults the work-tree to cwd and
// mis-stages the file at the root of the repo instead of under .beads/.
//
// This test verifies the file ends up staged at .beads/issues.jsonl, not
// at repo-root "issues.jsonl".
func TestGitAddFile_InWorktreeHook_StagesCorrectPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-gh3311-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	// Resolve symlinks so toplevel comparisons below match git's canonical view
	// (on macOS /var -> /private/var).
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	mainRepo := filepath.Join(tmpDir, "main")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
		}
	}
	runGit(mainRepo, "init", "-q")
	runGit(mainRepo, "config", "user.email", "t@t")
	runGit(mainRepo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainRepo, "add", "README.md")
	runGit(mainRepo, "commit", "-qm", "init")

	worktree := filepath.Join(tmpDir, "wt")
	runGit(mainRepo, "worktree", "add", worktree, "-b", "feat")
	t.Cleanup(func() {
		c := gitCommand("worktree", "remove", "--force", worktree)
		c.Dir = mainRepo
		_ = c.Run()
	})

	beadsDir := filepath.Join(worktree, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonlPath := filepath.Join(beadsDir, "issues.jsonl")
	if err := os.WriteFile(jsonlPath, []byte(`{"id":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate the environment inside a git pre-commit hook: GIT_DIR points
	// at the worktree's per-worktree gitdir.
	out, err := gitCommand("-C", worktree, "rev-parse", "--git-dir").Output()
	if err != nil {
		t.Fatal(err)
	}
	gitDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktree, gitDir)
	}
	if gitDir, err = filepath.EvalSymlinks(gitDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_DIR", gitDir)

	// Call the function under test from a state that matches the hook
	// subprocess: cwd not particularly interesting here, but gitAddFile sets
	// cmd.Dir = filepath.Dir(path) internally.
	t.Chdir(worktree)
	if err := gitAddFile(jsonlPath); err != nil {
		t.Fatalf("gitAddFile: %v", err)
	}

	// Inspect the worktree's index: the staged path must be ".beads/issues.jsonl",
	// NOT bare "issues.jsonl" at repo root.
	lsFiles := gitCommand("ls-files", "--stage")
	lsFiles.Dir = worktree
	data, err := lsFiles.CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-files: %v\n%s", err, data)
	}
	staged := string(data)
	if !strings.Contains(staged, ".beads/issues.jsonl") {
		t.Errorf("expected .beads/issues.jsonl to be staged, got:\n%s", staged)
	}
	// Regression guard: the pre-fix bug stages bare "issues.jsonl" at the root.
	for _, line := range strings.Split(strings.TrimSpace(staged), "\n") {
		// Each line is "<mode> <sha> <stage>\t<path>"
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		if parts[1] == "issues.jsonl" {
			t.Errorf("regression: issues.jsonl staged at repo root (GH#3311):\n%s", staged)
		}
	}
}

// TestScrubGitHookEnv verifies that the env-scrubbing helper drops exactly
// the git-hook-injected variables that would otherwise poison `git add`'s
// repo auto-discovery (or divert its object writes / config).
func TestScrubGitHookEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"GIT_DIR=/some/.git",
		"GIT_WORK_TREE=/some",
		"GIT_INDEX_FILE=/some/.git/index",
		"GIT_COMMON_DIR=/some/.git",
		"GIT_PREFIX=sub/",
		"GIT_OBJECT_DIRECTORY=/some/.git/objects",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/elsewhere/.git/objects",
		"GIT_CEILING_DIRECTORIES=/home",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM=1",
		"GIT_CONFIG=/etc/some.conf",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.worktree",
		"GIT_CONFIG_VALUE_0=/elsewhere",
		"GIT_CONFIG_PARAMETERS='core.worktree=/elsewhere'",
		"GIT_CONFIG_GLOBAL=/tmp/gcfg",
		"GIT_CONFIG_SYSTEM=/tmp/scfg",
		"GIT_CONFIG_NOSYSTEM=1",
		"HOME=/home/u",
		// Non-discovery vars that must pass through.
		"GIT_AUTHOR_NAME=kept",
		"GIT_COMMITTER_EMAIL=kept@example.com",
		"GIT_EDITOR=vim",
		"GIT_PAGER=less",
	}
	out := scrubGitHookEnv(in)
	joined := strings.Join(out, "\n")
	banned := []string{
		"GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=", "GIT_COMMON_DIR=",
		"GIT_PREFIX=", "GIT_OBJECT_DIRECTORY=", "GIT_ALTERNATE_OBJECT_DIRECTORIES=",
		"GIT_CEILING_DIRECTORIES=", "GIT_DISCOVERY_ACROSS_FILESYSTEM=",
		"GIT_CONFIG=", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_0=", "GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_PARAMETERS=", "GIT_CONFIG_GLOBAL=", "GIT_CONFIG_SYSTEM=", "GIT_CONFIG_NOSYSTEM=",
	}
	for _, b := range banned {
		if strings.Contains(joined, b) {
			t.Errorf("scrubGitHookEnv leaked %s\nresult:\n%s", b, joined)
		}
	}
	kept := []string{
		"PATH=/usr/bin", "HOME=/home/u",
		"GIT_AUTHOR_NAME=kept", "GIT_COMMITTER_EMAIL=kept@example.com",
		"GIT_EDITOR=vim", "GIT_PAGER=less",
	}
	for _, k := range kept {
		if !strings.Contains(joined, k) {
			t.Errorf("scrubGitHookEnv dropped %s\nresult:\n%s", k, joined)
		}
	}
}

func TestShouldRunPostCommandAutoExportSkipsReadOnlyCommands(t *testing.T) {
	if shouldRunPostCommandAutoExport(&cobra.Command{Use: "search"}, nil) {
		t.Fatal("search is read-only and must not trigger post-command auto-export")
	}
	if !shouldRunPostCommandAutoExport(&cobra.Command{Use: "create"}, nil) {
		t.Fatal("write commands should still trigger post-command auto-export")
	}
}

func TestShouldRunPostCommandAutoExportConfig(t *testing.T) {
	cfg := &cobra.Command{Use: "config"}
	set := &cobra.Command{Use: "set"}
	many := &cobra.Command{Use: "set-many"}
	cfg.AddCommand(set, many)

	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want bool
	}{
		{set, []string{"export.auto", "false"}, false},
		{many, []string{"export.interval=1ms", "export.auto=0"}, false},
		{set, []string{"export.auto", "true"}, true},
		{set, []string{"export.interval", "30m"}, true},
		{many, []string{"import.auto=false"}, true},
	} {
		if got := shouldRunPostCommandAutoExport(tc.cmd, tc.args); got != tc.want {
			t.Errorf("config %s %v: auto-export = %t, want %t", tc.cmd.Name(), tc.args, got, tc.want)
		}
	}
}

// fakeStateHashStore implements the storage.StateHasher optional interface
// plus the minimal DoltStorage surface maybeAutoExport touches. Any
// non-overridden method panics via the embedded nil interface.
type fakeStateHashStore struct {
	storage.DoltStorage
	stateHash          string
	stateHashCalls     int
	currentCommitCalls int
	issues             []*types.Issue
}

func (f *fakeStateHashStore) GetStateHash(_ context.Context) (string, error) {
	f.stateHashCalls++
	return f.stateHash, nil
}

func (f *fakeStateHashStore) GetCurrentCommit(_ context.Context) (string, error) {
	f.currentCommitCalls++
	return "head-commit-hash", nil
}

func (f *fakeStateHashStore) GetInfraTypes(_ context.Context) map[string]bool { return nil }

// GetConfig lets buildOwnerExcludeSet's database fallback lookup (for
// export.exclude_owners / export.exclude_owner) run without panicking;
// this fake has no config store, so every key is unset.
func (f *fakeStateHashStore) GetConfig(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (f *fakeStateHashStore) SearchIssues(_ context.Context, _ string, _ types.IssueFilter) ([]*types.Issue, error) {
	return f.issues, nil
}

// fakeHeadOnlyStore does NOT implement storage.StateHasher, forcing the
// GetCurrentCommit fallback.
type fakeHeadOnlyStore struct {
	storage.DoltStorage
	currentCommitCalls int
	issues             []*types.Issue
}

func (f *fakeHeadOnlyStore) GetCurrentCommit(_ context.Context) (string, error) {
	f.currentCommitCalls++
	return "head-commit-hash", nil
}

func (f *fakeHeadOnlyStore) GetInfraTypes(_ context.Context) map[string]bool { return nil }

// GetConfig lets buildOwnerExcludeSet's database fallback lookup (for
// export.exclude_owners / export.exclude_owner) run without panicking; this
// fake has no config store, so every key is unset.
func (f *fakeHeadOnlyStore) GetConfig(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (f *fakeHeadOnlyStore) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) ([]*types.Issue, error) {
	return autoExportTestIssues(f.issues, filter), nil
}

// The unfiltered presence check must see rows that the export sweep omits.
func autoExportTestIssues(issues []*types.Issue, filter types.IssueFilter) []*types.Issue {
	return slices.DeleteFunc(slices.Clone(issues), func(iss *types.Issue) bool {
		return filter.IsTemplate != nil && iss.IsTemplate != *filter.IsTemplate ||
			filter.Ephemeral != nil && iss.Ephemeral != *filter.Ephemeral ||
			slices.Contains(filter.ExcludeTypes, iss.IssueType)
	})
}

// The four bulk-relation loaders below let exportToFile's full-export path
// (maybeAutoExport's fallback when incremental isn't available) run to
// completion against this fake: it unconditionally calls all of them
// whenever SearchIssues returns at least one issue.
func (f *fakeHeadOnlyStore) GetLabelsForIssues(_ context.Context, _ []string) (map[string][]string, error) {
	return nil, nil
}

func (f *fakeHeadOnlyStore) GetDependencyRecordsForIssues(_ context.Context, _ []string) (map[string][]*types.Dependency, error) {
	return nil, nil
}

func (f *fakeHeadOnlyStore) GetCommentsForIssues(_ context.Context, _ []string) (map[string][]*types.Comment, error) {
	return nil, nil
}

func (f *fakeHeadOnlyStore) GetCommentCounts(_ context.Context, _ []string) (map[string]int, error) {
	return nil, nil
}

func (f *fakeHeadOnlyStore) GetDependencyCounts(_ context.Context, _ []string) (map[string]*types.DependencyCounts, error) {
	return nil, nil
}

// spyDiffStore wraps a real DoltStorage and counts ChangedIssueIDs calls,
// while delegating every method — including the optional StateHasher/
// DiffStore capability interfaces — to the wrapped store. It does NOT
// implement storage.Unwrapper, so storage.UnwrapStore returns the spy
// itself unchanged: maybeAutoExport's internal
// storage.UnwrapStore(store).(storage.DiffStore) / .(storage.StateHasher)
// type-assertions land on the spy's own overrides below, letting a test
// observe whether the real dolt_diff-backed incremental path actually ran,
// end-to-end through maybeAutoExport, against a real dolt server.
type spyDiffStore struct {
	storage.DoltStorage
	changedIssueIDsCalls int
}

func (s *spyDiffStore) ChangedIssueIDs(ctx context.Context, fromCommit, toCommit string) (storage.ChangedIssueIDs, error) {
	s.changedIssueIDsCalls++
	ds, ok := storage.UnwrapStore(s.DoltStorage).(storage.DiffStore)
	if !ok {
		return storage.ChangedIssueIDs{}, fmt.Errorf("spyDiffStore: wrapped store does not implement DiffStore")
	}
	return ds.ChangedIssueIDs(ctx, fromCommit, toCommit)
}

func (s *spyDiffStore) GetStateHash(ctx context.Context) (string, error) {
	sh, ok := storage.UnwrapStore(s.DoltStorage).(storage.StateHasher)
	if !ok {
		return s.DoltStorage.GetCurrentCommit(ctx)
	}
	return sh.GetStateHash(ctx)
}

// Forwarded for the same reason as the two above: the spy hides the concrete
// store from UnwrapStore, so any capability it does not re-declare simply
// vanishes from the guard's point of view. Without this the orphan guard's
// history proof silently degrades to "unproven" under the spy (GH#5896).
func (s *spyDiffStore) HistoricalIssueIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	hp, ok := storage.UnwrapStore(s.DoltStorage).(storage.HistoryPresence)
	if !ok {
		return nil, fmt.Errorf("spyDiffStore: wrapped store does not implement HistoryPresence")
	}
	return hp.HistoricalIssueIDs(ctx, ids)
}

func autoExportTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"database":"beads","backend":"dolt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("BEADS_DIR", beadsDir)
	return dir
}

// Regression test for wy-4ope: server-mode clients used to skip auto-export
// entirely, so `git push` published stale JSONL. maybeAutoExport must reach
// change detection and consult the working-set-aware state hash, not HEAD —
// server mode runs with dolt auto-commit off, so HEAD does not advance on
// writes.
func TestMaybeAutoExportUsesStateHashForChangeDetection(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)

	saveAndRestoreGlobals(t)
	fake := &fakeStateHashStore{stateHash: "working-set-hash"}
	store = fake

	dir := autoExportTestDir(t)
	saveExportAutoState(filepath.Join(dir, ".beads"), &exportAutoState{
		LastDoltCommit: "working-set-hash",
		Timestamp:      time.Now(),
	})

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("maybeAutoExport: %v", err)
	}

	if fake.stateHashCalls != 1 {
		t.Fatalf("GetStateHash calls = %d, want 1", fake.stateHashCalls)
	}
	if fake.currentCommitCalls != 0 {
		t.Fatalf("GetCurrentCommit calls = %d, want 0 (StateHasher must take precedence)", fake.currentCommitCalls)
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads", "issues.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unchanged state hash must not export, stat err=%v", err)
	}
}

// TestMaybeAutoExportExportsOnStateHashChange also pins cross-version state
// compatibility: LastDoltCommit is an opaque change-detection token, and the
// embedded store changed its form (HEAD commit → working-data hash, GH#6955)
// without a state-format version bump. A state file written by an older
// binary holds a token of the other form, the comparison below mismatches,
// and the safe outcome is exactly this — an extra export if anything changed,
// never a missed one.
func TestMaybeAutoExportExportsOnStateHashChange(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)

	saveAndRestoreGlobals(t)
	fake := &fakeStateHashStore{stateHash: "hash-after-write"}
	store = fake

	dir := autoExportTestDir(t)
	saveExportAutoState(filepath.Join(dir, ".beads"), &exportAutoState{
		LastDoltCommit: "hash-before-write",
		Timestamp:      time.Time{}, // zero: throttle window open
	})

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("maybeAutoExport: %v", err)
	}

	state := loadExportAutoState(filepath.Join(dir, ".beads"))
	if state.LastDoltCommit != "hash-after-write" {
		t.Fatalf("state LastDoltCommit = %q, want %q (export must run when the state hash moves)",
			state.LastDoltCommit, "hash-after-write")
	}
}

func TestMaybeAutoExportFallsBackToHeadCommit(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)

	saveAndRestoreGlobals(t)
	fake := &fakeHeadOnlyStore{}
	store = fake

	dir := autoExportTestDir(t)
	saveExportAutoState(filepath.Join(dir, ".beads"), &exportAutoState{
		LastDoltCommit: "head-commit-hash",
		Timestamp:      time.Now(),
	})

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("maybeAutoExport: %v", err)
	}

	if fake.currentCommitCalls != 1 {
		t.Fatalf("GetCurrentCommit calls = %d, want 1 (fallback when StateHasher is absent)", fake.currentCommitCalls)
	}
}

type fakeRewindDiffStateStore struct {
	fakeHeadOnlyStore
	stateHash            string
	changedIssueIDsCalls int
	changedResult        storage.ChangedIssueIDs
}

func (f *fakeRewindDiffStateStore) GetStateHash(_ context.Context) (string, error) {
	return f.stateHash, nil
}

func (f *fakeRewindDiffStateStore) CommitExists(_ context.Context, hash string) (bool, error) {
	return hash == "head-commit-hash", nil
}

func (f *fakeRewindDiffStateStore) HistoricalIssueIDs(_ context.Context, _ []string) (map[string]struct{}, error) {
	return nil, nil
}

func (f *fakeRewindDiffStateStore) ChangedIssueIDs(_ context.Context, _, _ string) (storage.ChangedIssueIDs, error) {
	f.changedIssueIDsCalls++
	return f.changedResult, nil
}

func (f *fakeRewindDiffStateStore) GetIssuesByIDs(_ context.Context, ids []string) ([]*types.Issue, error) {
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	var out []*types.Issue
	for _, iss := range f.issues {
		if _, ok := want[iss.ID]; ok {
			out = append(out, iss)
		}
	}
	return out, nil
}

func TestMaybeAutoExportRebuildsRewoundJSONLWhenStoreUnchanged(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1h")

	saveAndRestoreGlobals(t)
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{
			issues: []*types.Issue{
				{ID: "rw-1", Title: "Baseline issue", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
				{ID: "rw-2", Title: "Newer issue", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			},
		},
		stateHash: "state-hash-1",
	}
	store = fake

	dir := autoExportTestDir(t)
	beadsDir := filepath.Join(dir, ".beads")
	exportPath := filepath.Join(beadsDir, "issues.jsonl")

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("initial maybeAutoExport: %v", err)
	}
	initialState := loadExportAutoState(beadsDir)
	if initialState.LastExportSHA256 == "" {
		t.Fatal("initial auto-export did not record LastExportSHA256")
	}

	// Steady state: unchanged store and unchanged JSONL stays a no-op.
	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("steady-state maybeAutoExport: %v", err)
	}
	if fake.changedIssueIDsCalls != 0 {
		t.Fatalf("steady-state run called ChangedIssueIDs %d times, want 0", fake.changedIssueIDsCalls)
	}

	// Simulate `git stash` rewinding issues.jsonl to an older tracked snapshot
	// while leaving export-state.json untouched inside the throttle window.
	writeJSONLLines(t, exportPath,
		map[string]any{"_type": "issue", "id": "rw-1", "issue_type": "task", "title": "Baseline issue"},
	)

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("repair maybeAutoExport: %v", err)
	}

	titles := loadIssueTitles(t, exportPath)
	if titles["rw-1"] != "Baseline issue" || titles["rw-2"] != "Newer issue" {
		t.Fatalf("rewound JSONL was not repaired: got titles=%v", titles)
	}
	if fake.changedIssueIDsCalls != 0 {
		t.Fatalf("drifted file must bypass incremental patch and force full export, got ChangedIssueIDs calls=%d", fake.changedIssueIDsCalls)
	}
	// Both rw-1 and rw-2 are exported again, so the digest matches the initial export.
	repairedState := loadExportAutoState(beadsDir)
	if repairedState.LastExportSHA256 != initialState.LastExportSHA256 {
		t.Fatalf("repaired LastExportSHA256 = %q, want %q", repairedState.LastExportSHA256, initialState.LastExportSHA256)
	}
}

func TestMaybeAutoExportRebuildsDeletedJSONLWhenStoreUnchanged(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1h")

	saveAndRestoreGlobals(t)
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{
			issues: []*types.Issue{
				{ID: "del-1", Title: "Issue one", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			},
		},
		stateHash: "state-hash-del",
	}
	store = fake

	dir := autoExportTestDir(t)
	beadsDir := filepath.Join(dir, ".beads")
	exportPath := filepath.Join(beadsDir, "issues.jsonl")

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("initial maybeAutoExport: %v", err)
	}
	if err := os.Remove(exportPath); err != nil {
		t.Fatalf("remove issues.jsonl: %v", err)
	}

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("repair maybeAutoExport: %v", err)
	}
	titles := loadIssueTitles(t, exportPath)
	if titles["del-1"] != "Issue one" {
		t.Fatalf("deleted JSONL was not recreated, got %v", titles)
	}
}

func TestMaybeAutoExportPreservesJSONLOnlyRecordOnRewoundJSONL(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1h")

	saveAndRestoreGlobals(t)
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{
			issues: []*types.Issue{
				{ID: "rw-1", Title: "Store issue", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			},
		},
		stateHash: "state-hash-only",
	}
	store = fake

	dir := autoExportTestDir(t)
	beadsDir := filepath.Join(dir, ".beads")
	exportPath := filepath.Join(beadsDir, "issues.jsonl")

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("initial maybeAutoExport: %v", err)
	}
	savedState := loadExportAutoState(beadsDir)

	// Rewind to a file carrying a record absent from the store.
	writeJSONLLines(t, exportPath,
		map[string]any{"_type": "issue", "id": "rw-1", "issue_type": "task", "title": "Store issue"},
		map[string]any{"_type": "issue", "id": "foreign-only", "issue_type": "task", "title": "Only in rewound JSONL"},
		map[string]any{"_type": "memory", "key": "keep-me", "value": "private context"},
	)
	before := readFile(t, exportPath)

	stderr := captureStderr(t, func() {
		if err := maybeAutoExport(context.Background(), false); err != nil {
			t.Fatalf("maybeAutoExport: %v", err)
		}
	})
	if !strings.Contains(stderr, "refusing to overwrite") || !strings.Contains(stderr, "foreign-only") {
		t.Fatalf("expected refusal warning naming foreign-only, got %q", stderr)
	}
	if got := readFile(t, exportPath); got != before {
		t.Fatalf("refusal modified the mixed JSONL: %q", got)
	}
	if after := loadExportAutoState(beadsDir); after.LastExportSHA256 != savedState.LastExportSHA256 {
		t.Fatalf("refusal must not advance LastExportSHA256: got %q, want %q", after.LastExportSHA256, savedState.LastExportSHA256)
	}
}

func TestMaybeAutoExportForcesFullExportWhenDiffStoreFileRewound(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1h")

	saveAndRestoreGlobals(t)
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{
			issues: []*types.Issue{
				{ID: "inc-1", Title: "One", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
				{ID: "inc-2", Title: "Two", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			},
		},
		stateHash: "hash-1",
	}
	store = fake

	dir := autoExportTestDir(t)
	beadsDir := filepath.Join(dir, ".beads")
	exportPath := filepath.Join(beadsDir, "issues.jsonl")

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("initial maybeAutoExport: %v", err)
	}

	// Rewind JSONL on disk so inc-2 is missing, while a new write inc-3 lands in Dolt.
	writeJSONLLines(t, exportPath,
		map[string]any{"_type": "issue", "id": "inc-1", "issue_type": "task", "title": "One"},
	)
	fake.issues = append(fake.issues, &types.Issue{
		ID: "inc-3", Title: "Three", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
	})
	fake.stateHash = "hash-2"
	fake.changedResult = storage.ChangedIssueIDs{Upserted: []string{"inc-3"}}

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("repair maybeAutoExport: %v", err)
	}
	if fake.changedIssueIDsCalls != 0 {
		t.Fatalf("incremental diff must not run over a drifted JSONL (calls=%d)", fake.changedIssueIDsCalls)
	}
	titles := loadIssueTitles(t, exportPath)
	for _, id := range []string{"inc-1", "inc-2", "inc-3"} {
		if _, ok := titles[id]; !ok {
			t.Fatalf("expected %s in repaired export, got %v", id, titles)
		}
	}
}

// A manual export with memories can be restored by Git after the digest was
// saved. The diff only knows about the newest issue, not the rewind. The next
// ordinary write must still work when the store has no diff support at all.
func TestMaybeAutoExportDriftedFileWithMemoryLineIsBroughtUpToDate(t *testing.T) {
	for _, mode := range []string{"with-diff", "no-diff"} {
		t.Run(mode, func(t *testing.T) {
			isolateBeadsDirForTest(t)
			initConfigForTest(t)
			config.Set("export.auto", true)
			config.Set("export.interval", "1h")
			config.Set("export.git-add", true)
			config.Set("no-git-ops", false)
			saveAndRestoreGlobals(t)
			dir := autoExportTestDir(t)
			initGitRepoAt(t, dir)
			beadsDir := filepath.Join(dir, ".beads")
			path := filepath.Join(beadsDir, "issues.jsonl")
			// A full repair can't depend on all the live IDs fitting in a diff.
			limit := incrementalExportThreshold
			incrementalExportThreshold = 1
			t.Cleanup(func() { incrementalExportThreshold = limit })

			issues := []*types.Issue{wedgeHealIssue("mem-1", "One"), wedgeHealIssue("mem-2", "Two")}
			advance := func(hash, newest string) {
				base := fakeHeadOnlyStore{issues: append(slices.Clone(issues), &types.Issue{ID: "mem-tpl", IsTemplate: true})}
				if mode == "with-diff" {
					store = &fakeRewindDiffStateStore{
						fakeHeadOnlyStore: base, stateHash: hash,
						changedResult: storage.ChangedIssueIDs{Upserted: []string{newest}},
					}
				} else {
					store = &fakeMovingStateStore{fakeHeadOnlyStore: base, stateHash: hash}
				}
			}
			advance("hash-1", "mem-2")
			if err := maybeAutoExport(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if loadExportAutoState(beadsDir).LastExportSHA256 == "" {
				t.Fatal("fixture needs a recorded digest")
			}

			const memory = "  " + `{"_type":"memory", "key":"n1", "value":"a note"}` + " \r\n"
			const event = `{"_type":"event", "value":42}` + "\n"
			const template = `{"_type":"issue","id":"mem-tpl","is_template":true}` + "\n"
			older := `{"_type":"issue","id":"mem-1","title":"Old one"}` + "\n" + memory + event + template
			if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
				t.Fatal(err)
			}
			// WriteFile reuses the original mode when the file exists.
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}

			for _, next := range []struct{ hash, id, title string }{
				{"hash-2", "mem-3", "Three"}, {"hash-3", "mem-4", "Four"},
			} {
				issues = append(issues, wedgeHealIssue(next.id, next.title))
				advance(next.hash, next.id)
				stderr := captureStderr(t, func() {
					if err := maybeAutoExport(t.Context(), false); err != nil {
						t.Fatal(err)
					}
				})
				if strings.Contains(stderr, "refusing to overwrite") {
					t.Fatalf("%s: mixed export refused: %s", next.id, stderr)
				}
				if !strings.Contains(stderr, "Warning: auto-export left mixed JSONL unstaged") || strings.Contains(stderr, "a note") {
					t.Errorf("%s: expected staging warning without memory contents, got %q", next.id, stderr)
				}
				titles := loadIssueTitles(t, path)
				for _, issue := range issues {
					if got := titles[issue.ID]; got != issue.Title {
						t.Errorf("%s: title %q, want %q", issue.ID, got, issue.Title)
					}
				}
				got := readFile(t, path)
				if runtime.GOOS != "windows" {
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if perm := info.Mode().Perm(); perm != 0o600 {
						t.Errorf("%s: mixed export permissions = %o, want 0600", next.id, perm)
					}
				}
				for _, line := range []string{memory, event, template} {
					if strings.Count(got, line) != 1 {
						t.Errorf("expected one unchanged %q in %q", line, got)
					}
				}
				state := loadExportAutoState(beadsDir)
				if match, _ := exportFileMatchesState(path, state); !match || state.LastDoltCommit != next.hash || state.Memories != 1 {
					t.Fatalf("saved state did not track the mixed export: %+v", state)
				}
				config.Set("export.interval", "1ns")
			}
		})
	}
}

// No memory line is needed to make an export private. A preserved wisp
// must stay out of the index during both repair and the next diff patch.
func TestMaybeAutoExportLeavesPreservedWispUnstaged(t *testing.T) {
	isolateBeadsDirForTest(t)
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.git-add", true)
	config.Set("no-git-ops", false)
	config.Set("export.interval", "1ns")
	saveAndRestoreGlobals(t)
	dir := autoExportTestDir(t)
	initGitRepoAt(t, dir)
	path := filepath.Join(dir, ".beads", "issues.jsonl")
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{issues: []*types.Issue{
			wedgeHealIssue("w-1", "One"), {ID: "w-secret", Ephemeral: true},
		}},
		stateHash: "hash-1",
	}
	store = fake
	if err := maybeAutoExport(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	indexBlob := func() string {
		t.Helper()
		cmd := gitCommand("rev-parse", ":.beads/issues.jsonl")
		cmd.Dir = dir
		cmd.Env = testutil.WithoutGitRepoLocationEnv(os.Environ())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected an initially staged issue-only export: %v: %s", err, out)
		}
		return string(out)
	}
	before := indexBlob()
	const wisp = `{"_type":"issue","id":"w-secret","ephemeral":true}` + "\n"
	if err := os.WriteFile(path, []byte(readFile(t, path)+wisp), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"w-2", "w-3"} {
		fake.issues = append(fake.issues, wedgeHealIssue(id, id))
		fake.stateHash = id
		fake.changedResult = storage.ChangedIssueIDs{Upserted: []string{id}}
		if err := maybeAutoExport(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		if loadIssueTitles(t, path)[id] != id || strings.Count(readFile(t, path), wisp) != 1 {
			t.Fatalf("%s: missing new issue or preserved wisp", id)
		}
		if indexBlob() != before {
			t.Fatalf("%s: auto-export staged an existing wisp", id)
		}
	}
	if fake.changedIssueIDsCalls != 1 {
		t.Fatalf("expected a full repair then one incremental patch, got %d diffs", fake.changedIssueIDsCalls)
	}

	// A later compaction can remove a wisp without changing the file or
	// returning it in the issues-table diff. Staging must resume here too.
	fake.issues = slices.DeleteFunc(fake.issues, func(iss *types.Issue) bool { return iss.ID == "w-secret" })
	fake.stateHash = "compacted"
	fake.changedResult = storage.ChangedIssueIDs{}
	if err := maybeAutoExport(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(t, path), "w-secret") || indexBlob() == before {
		t.Fatal("compaction must remove the stale wisp and resume staging")
	}
}

func TestMaybeAutoExportDriftedMixedFileAfterLastDeletion(t *testing.T) {
	const event = `{"_type":"event","id":"mem-only","value":"unrelated"}` + "\n"
	const template = `{"_type":"issue","id":"tpl","is_template":true}` + "\n"
	const infra = `{"_type":"issue","id":"agent-1","issue_type":"agent"}` + "\n"
	for _, tc := range []struct {
		name, preserved string
		count           int
	}{
		{"event-only", event, 0},
		{"template-and-infra", template + infra, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateBeadsDirForTest(t)
			fake := newWedgeHealTestStore(t, wedgeHealIssue("mem-only", "Last issue"),
				&types.Issue{ID: "tpl", IsTemplate: true}, &types.Issue{ID: "agent-1", IssueType: "agent"})
			beadsDir, path := setupWedgeHealTest(t, fake)
			if err := maybeAutoExport(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(readFile(t, path)+tc.preserved), 0o600); err != nil {
				t.Fatal(err)
			}
			fake.deleteFromStore("mem-only")
			fake.headCommit = "head-2"
			if err := maybeAutoExport(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, path); got != tc.preserved {
				t.Fatalf("want only %q after proven deletion, got %q", tc.preserved, got)
			}
			state := loadExportAutoState(beadsDir)
			if match, _ := exportFileMatchesState(path, state); !match || state.LastDoltCommit != fake.headCommit || state.Issues != tc.count {
				t.Fatalf("state did not track the remaining record: %+v", state)
			}
		})
	}
}

func TestMaybeAutoExportLegacyStateWithoutDigestPreservesMixedFullExport(t *testing.T) {
	isolateBeadsDirForTest(t)
	fake := newWedgeHealTestStore(t, wedgeHealIssue("lg-1", "One"), wedgeHealIssue("lg-2", "Two"))
	beadsDir, path := setupWedgeHealTest(t, fake)

	// An older bd exported two issues, then a manual export added a memory.
	// The next create reached the store but the shrink guard blocked the file.
	writeWedgedExportState(t, beadsDir, "head-0", "head-0")
	if state := loadExportAutoState(beadsDir); state.Issues != 2 || state.LastExportSHA256 != "" {
		t.Fatalf("expected non-empty state without a digest, got %+v", state)
	}
	const memory = `{"_type":"memory","key":"keep-me","value":"private context"}`
	original := `{"_type":"issue","id":"lg-1"}` + "\n" + `{"_type":"issue","id":"lg-2"}` + "\n" + memory
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.issues = append(fake.issues, wedgeHealIssue("lg-3", "Before upgrade"))

	for _, next := range []struct{ head, id string }{{"head-1", "lg-4"}, {"head-2", "lg-5"}} {
		fake.headCommit = next.head
		fake.issues = append(fake.issues, wedgeHealIssue(next.id, "After upgrade"))
		if err := maybeAutoExport(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		titles := loadIssueTitles(t, path)
		for _, issue := range fake.issues {
			if titles[issue.ID] != issue.Title {
				t.Fatalf("%s: missing or stale issue %s in %v", next.head, issue.ID, titles)
			}
		}
		if strings.Count(readFile(t, path), memory) != 1 {
			t.Fatalf("%s: expected one unchanged memory", next.head)
		}
		state := loadExportAutoState(beadsDir)
		match, _ := exportFileMatchesState(path, state)
		if !match || state.LastDoltCommit != next.head || state.Issues != len(fake.issues) || state.Memories != 1 {
			t.Fatalf("%s: state did not track the mixed export: %+v", next.head, state)
		}
	}
}

// TestMaybeAutoExportLegacyStateWithoutDigestKeepsIncrementalPath pins the
// upgrade case: a state file written before LastExportSHA256 existed has no
// digest, and a missing digest is not evidence that the file drifted. The run
// must take the normal incremental path, which keeps a JSONL-only memory line
// the full export's shrink guard would refuse to overwrite, and then record
// the digest so the rewound-file protection starts from this export.
func TestMaybeAutoExportLegacyStateWithoutDigestKeepsIncrementalPath(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1h")

	saveAndRestoreGlobals(t)
	fake := &fakeRewindDiffStateStore{
		fakeHeadOnlyStore: fakeHeadOnlyStore{
			issues: []*types.Issue{
				{ID: "lg-1", Title: "One", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
				{ID: "lg-2", Title: "Two", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
			},
		},
		stateHash:     "hash-2",
		changedResult: storage.ChangedIssueIDs{Upserted: []string{"lg-2"}},
	}
	store = fake

	dir := autoExportTestDir(t)
	beadsDir := filepath.Join(dir, ".beads")
	exportPath := filepath.Join(beadsDir, "issues.jsonl")

	// Export written by the previous release: one issue plus a memory line that
	// auto-export never produces but the incremental patch preserves.
	writeJSONLLines(t, exportPath,
		map[string]any{"_type": "issue", "id": "lg-1", "issue_type": "task", "title": "One"},
		map[string]any{"_type": "memory", "key": "keep-me", "value": "private context"},
	)
	saveExportAutoState(beadsDir, &exportAutoState{
		LastDoltCommit: "hash-1",
		LastDiffAnchor: "head-commit-hash",
		Timestamp:      time.Now().Add(-2 * time.Hour),
		Issues:         1,
	})
	if got := loadExportAutoState(beadsDir); got.LastExportSHA256 != "" {
		t.Fatalf("fixture must be a legacy state without a digest, got %q", got.LastExportSHA256)
	}

	for run := 1; run <= 2; run++ {
		stderr := captureStderr(t, func() {
			if err := maybeAutoExport(context.Background(), false); err != nil {
				t.Fatalf("run %d maybeAutoExport: %v", run, err)
			}
		})
		if strings.Contains(stderr, "refusing to overwrite") {
			t.Fatalf("run %d: legacy state must not trip the shrink guard: %q", run, stderr)
		}
		titles := loadIssueTitles(t, exportPath)
		if titles["lg-2"] != "Two" {
			t.Fatalf("run %d: new record lg-2 missing from export: %v", run, titles)
		}
		if !strings.Contains(readFile(t, exportPath), "private context") {
			t.Fatalf("run %d: JSONL-only memory line was lost", run)
		}
	}
	if fake.changedIssueIDsCalls == 0 {
		t.Fatal("legacy state must take the incremental path, ChangedIssueIDs was never called")
	}
	if got := loadExportAutoState(beadsDir); got.LastExportSHA256 == "" {
		t.Fatal("upgrade run did not record LastExportSHA256")
	}
}

func TestGuardAutoExportOverwriteAllowsViewerScopedJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.jsonl")
	writeJSONLLines(t, path,
		map[string]any{"_type": "issue", "id": "bd-1", "issue_type": "task", "title": "kept"},
		map[string]any{"id": "bd-legacy", "issue_type": "bug", "title": "legacy issue record"},
	)

	if err := guardAutoExportOverwrite(path, map[string]bool{"agent": true}, false, nil); err != nil {
		t.Fatalf("guardAutoExportOverwrite: %v", err)
	}
}

// TestGuardAutoExportOverwriteBlocksRicherJSONL is #4069's regression test:
// infra/template rows that are STILL IN THE STORE must block the shrink
// guard, or the next auto-export silently overwrites the richer JSONL with
// the filtered subset (GH#4069 — 89% data loss in the reporter's workspace).
// bd-wisp is out-of-scope AND absent from the store (a compacted wisp,
// GH#4988's actual bug) and must NOT count toward the block — see the
// complement test TestGuardAutoExportOverwriteAllowsStaleEphemeralWisp,
// which isolates that half of the rule on its own.
func TestGuardAutoExportOverwriteBlocksRicherJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.jsonl")
	writeJSONLLines(t, path,
		map[string]any{"_type": "issue", "id": "bd-1", "issue_type": "task", "title": "kept"},
		map[string]any{"_type": "memory", "key": "keep-me", "value": "private context"},
		map[string]any{"_type": "issue", "id": "bd-agent", "issue_type": "agent", "title": "infra"},
		map[string]any{"_type": "issue", "id": "bd-template", "issue_type": "task", "is_template": true},
		map[string]any{"_type": "issue", "id": "bd-wisp", "issue_type": "task", "ephemeral": true},
		map[string]any{"_type": "event", "id": "bd-event"},
	)
	// bd-agent and bd-template are still in the store (the #4069 scenario);
	// bd-wisp has been compacted out of the store already (the #4988
	// scenario) and is deliberately absent here.
	storeIDs := map[string]struct{}{
		"bd-1":        {},
		"bd-agent":    {},
		"bd-template": {},
	}

	err := guardAutoExportOverwrite(path, map[string]bool{"agent": true}, false, storeIDs)
	if err == nil {
		t.Fatal("expected guardAutoExportOverwrite to reject richer JSONL, got nil")
	}
	msg := err.Error()
	for _, want := range []string{
		"refusing to overwrite",
		"4 record(s) outside auto-export scope",
		"1 memories",
		"2 infra/template/ephemeral issues",
		"1 unknown",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("guard error %q does not contain %q", msg, want)
		}
	}
}

// TestGuardAutoExportOverwriteAllowsStaleEphemeralWisp is the complement of
// TestGuardAutoExportOverwriteBlocksRicherJSONL: an out-of-scope row that is
// ALSO absent from the store (compacted away — GH#4988) does not block the
// rewrite, because nothing extra is lost versus what Dolt already lost.
func TestGuardAutoExportOverwriteAllowsStaleEphemeralWisp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.jsonl")
	writeJSONLLines(t, path,
		map[string]any{"_type": "issue", "id": "bd-1", "issue_type": "task", "title": "kept"},
		map[string]any{"_type": "issue", "id": "bd-wisp", "issue_type": "task", "ephemeral": true, "title": "stale wisp"},
	)
	// bd-1 is in the store; bd-wisp has been compacted away — not present.
	storeIDs := map[string]struct{}{"bd-1": {}}

	if err := guardAutoExportOverwrite(path, map[string]bool{"agent": true}, false, storeIDs); err != nil {
		t.Fatalf("stale ephemeral-only richer JSONL should be rewritable: %v", err)
	}
}

// A checkout can restore a wisp that has since been compacted (#4988).
// With no other private records the repaired file should be staged again.
func TestMaybeAutoExportDropsStaleFilteredIssuesAndStagesRepair(t *testing.T) {
	isolateBeadsDirForTest(t)
	fake := newWedgeHealTestStore(t, wedgeHealIssue("bd-1", "One"), wedgeHealIssue("bd-2", "Two"))
	beadsDir, path := setupWedgeHealTest(t, fake)
	dir := filepath.Dir(beadsDir)
	initGitRepoAt(t, dir)
	config.Set("export.git-add", true)
	config.Set("no-git-ops", false)
	if err := maybeAutoExport(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	const stale = `{"_type":"issue","id":"gone-wisp","ephemeral":true}
{"_type":"issue","id":"gone-template","is_template":true}
{"_type":"issue","id":"gone-agent","issue_type":"agent"}
`
	if err := os.WriteFile(path, []byte(readFile(t, path)+stale), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"bd-3", "bd-4"} {
		fake.issues = append(fake.issues, wedgeHealIssue(id, id))
		fake.headCommit = id
		stderr := captureStderr(t, func() {
			if err := maybeAutoExport(t.Context(), false); err != nil {
				t.Fatal(err)
			}
		})
		if strings.Contains(stderr, "unstaged") {
			t.Fatalf("issue-only repair still reported a staging skip: %s", stderr)
		}
		got := readFile(t, path)
		if strings.Contains(got, "gone-") || !jsonlHasIssueID(t, path, id) {
			t.Fatalf("expected %s without stale filtered rows: %s", id, got)
		}
		cmd := gitCommand("show", ":.beads/issues.jsonl")
		cmd.Dir = dir
		cmd.Env = testutil.WithoutGitRepoLocationEnv(os.Environ())
		staged, err := cmd.Output()
		if err != nil || string(staged) != got {
			t.Fatalf("%s: staged export does not match repaired file: %v\n%s", id, err, staged)
		}
	}
}

func TestIssueRecordsInJSONL_SkipsTombstoneAndNonIssue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.jsonl")
	writeJSONLLines(t, path,
		map[string]any{"_type": "issue", "id": "bd-1", "issue_type": "task", "ephemeral": false},
		map[string]any{"_type": "issue", "id": "bd-wisp", "issue_type": "task", "ephemeral": true},
		map[string]any{"_type": "issue", "id": "bd-gone", "status": "tombstone"},
		map[string]any{"_type": "memory", "key": "k", "value": "v"},
	)
	recs, err := issueRecordsInJSONL(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2 (tombstone+memory skipped): %+v", len(recs), recs)
	}
	byID := map[string]jsonlIssueRecord{}
	for _, r := range recs {
		byID[r.ID] = r
	}
	if !byID["bd-wisp"].Ephemeral {
		t.Fatal("expected bd-wisp ephemeral=true")
	}
}

func TestGuardAutoExportOverwriteAllowsMemoriesWhenIncluded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.jsonl")
	writeJSONLLines(t, path,
		map[string]any{"_type": "memory", "key": "keep-me", "value": "private context"},
	)

	if err := guardAutoExportOverwrite(path, nil, true, nil); err != nil {
		t.Fatalf("guardAutoExportOverwrite with memories included: %v", err)
	}
}

func writeJSONLLines(t *testing.T, path string, records ...map[string]any) {
	t.Helper()
	var b strings.Builder
	for _, rec := range records {
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPathInsideDir covers the common structural cases plus the
// fresh-file + symlinked-parent case that tripped the initial fix
// (macOS /tmp -> /private/tmp asymmetry when the target file doesn't
// yet exist).
func TestPathInsideDir(t *testing.T) {
	tmpRaw, err := os.MkdirTemp("", "bd-pathinside-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpRaw) })

	// Provoke a symlinked-parent asymmetry: keep `raw` as the un-resolved
	// tmp form (/tmp/...) and derive `real` as the canonical form
	// (/private/tmp/...) so tests can compare across the boundary.
	real, err := filepath.EvalSymlinks(tmpRaw)
	if err != nil {
		t.Fatal(err)
	}

	wt := filepath.Join(real, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	wtRaw := filepath.Join(tmpRaw, "wt") // un-resolved view of same dir

	existing := filepath.Join(wt, "existing.txt")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
		dir  string
		want bool
	}{
		{"identical paths", wt, wt, true},
		{"existing descendant", existing, wt, true},
		{"fresh nonexistent descendant", filepath.Join(wt, "not-yet.txt"), wt, true},
		{"sibling path with shared prefix", filepath.Join(real, "wt-other/x"), wt, false},
		{"outside dir", filepath.Join(real, "elsewhere/x"), wt, false},
		// The regression: fresh path expressed via /tmp symlink vs dir
		// expressed via /private/tmp canonical. Must still say "inside".
		{"fresh path with symlinked parent form", filepath.Join(wtRaw, "fresh.txt"), wt, true},
		{"existing path with symlinked parent form", filepath.Join(wtRaw, "existing.txt"), wt, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pathInsideDir(tc.path, tc.dir)
			if got != tc.want {
				t.Errorf("pathInsideDir(%q, %q) = %v, want %v", tc.path, tc.dir, got, tc.want)
			}
		})
	}
}

// TestHookWorkTreeRoot covers the documented GIT_DIR shapes and the
// not-a-hook case.
func TestHookWorkTreeRoot(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bd-hwt-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: GIT_DIR not set → "" (normal non-hook context).
	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	if got := hookWorkTreeRoot(); got != "" {
		t.Errorf("with GIT_DIR unset: hookWorkTreeRoot = %q, want \"\"", got)
	}

	// Case 2: linked-worktree style — GIT_DIR = main/.git/worktrees/<n>,
	// and that dir contains a `gitdir` file pointing at the worktree's
	// .git file. Worktree root = parent of that .git file.
	wtDotGit := filepath.Join(tmpDir, "wt", ".git")
	if err := os.MkdirAll(filepath.Dir(wtDotGit), 0o755); err != nil {
		t.Fatal(err)
	}
	linkedGitDir := filepath.Join(tmpDir, "main", ".git", "worktrees", "wt")
	if err := os.MkdirAll(linkedGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkedGitDir, "gitdir"), []byte(wtDotGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", linkedGitDir)
	if got, want := hookWorkTreeRoot(), filepath.Dir(wtDotGit); got != want {
		t.Errorf("linked worktree: hookWorkTreeRoot = %q, want %q", got, want)
	}

	// Case 3: plain repo — GIT_DIR = <repo>/.git. Worktree root is its parent.
	plainGitDir := filepath.Join(tmpDir, "plain", ".git")
	if err := os.MkdirAll(plainGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", plainGitDir)
	if got, want := hookWorkTreeRoot(), filepath.Dir(plainGitDir); got != want {
		t.Errorf("plain repo: hookWorkTreeRoot = %q, want %q", got, want)
	}

	// Case 4: unrecognized shape (no gitdir file, basename != .git) → "".
	// Bare-repo-ish; we conservatively decline to identify a worktree.
	bare := filepath.Join(tmpDir, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", bare)
	if got := hookWorkTreeRoot(); got != "" {
		t.Errorf("bare/unrecognized GIT_DIR: hookWorkTreeRoot = %q, want \"\"", got)
	}
}

// TestGitAddFile_NonHookContext_GuardDoesNotFire verifies the worktree
// guard is a no-op when GIT_DIR is not set (normal bd invocation, not
// inside a git hook). Regression guard so a future tightening of
// hookWorkTreeRoot does not silently break the common path.
func TestGitAddFile_NonHookContext_GuardDoesNotFire(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-nonhook-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(tmpDir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")

	target := filepath.Join(repo, ".beads", "issues.jsonl")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"id":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	if err := gitAddFile(target); err != nil {
		t.Fatalf("gitAddFile: %v", err)
	}

	c := gitCommand("ls-files", "--stage")
	c.Dir = repo
	data, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("ls-files: %v\n%s", err, data)
	}
	if !strings.Contains(string(data), ".beads/issues.jsonl") {
		t.Errorf("non-hook path did not stage .beads/issues.jsonl:\n%s", data)
	}
}

// TestGitAddFile_RelativePathDoesNotDoubleRoot is a regression test for
// GH#4351: gitAddFile sets cmd.Dir to filepath.Dir(path). When path is
// relative (e.g. ".beads/issues.jsonl"), passing that full path as the
// git-add argument becomes `cd .beads && git add .beads/issues.jsonl`,
// which looks for a non-existent nested path and exits 128. The fix is
// to pass filepath.Base(path) so the pathspec is relative to cmd.Dir.
func TestGitAddFile_RelativePathDoesNotDoubleRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-gh4351-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(tmpDir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-qm", "init")

	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".beads", "issues.jsonl"), []byte(`{"id":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	// Repo-relative path — the double-root trigger. Must stage successfully.
	t.Chdir(repo)
	relPath := filepath.Join(".beads", "issues.jsonl")
	if err := gitAddFile(relPath); err != nil {
		t.Fatalf("gitAddFile(%q): %v", relPath, err)
	}

	c := gitCommand("diff", "--cached", "--name-only")
	c.Dir = repo
	data, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git diff --cached: %v\n%s", err, data)
	}
	staged := strings.TrimSpace(string(data))
	if !strings.Contains(staged, ".beads/issues.jsonl") && !strings.Contains(staged, filepath.ToSlash(relPath)) {
		t.Errorf("expected .beads/issues.jsonl staged, got: %q", staged)
	}
}

// TestGitAddFile_CapturesStderrOnFailure verifies that when `git add` fails,
// the returned error wraps git's stderr text instead of just the bare exit
// status. Regression guard for the silent "Warning: auto-export: git add
// failed: exit status 1" noise where the user has no signal as to why.
func TestGitAddFile_CapturesStderrOnFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(tmpDir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")

	// Force git add to fail by gitignoring the target. Common real-world
	// trigger: a parent .gitignore excluding .beads/ that the user is
	// unaware of.
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".beads/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(repo, ".beads", "issues.jsonl")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"id":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	err = gitAddFile(target)
	if err == nil {
		t.Fatal("expected gitAddFile to fail on gitignored target, got nil")
	}
	msg := err.Error()
	// Bare-exit-status regression guard: pre-fix message was just "exit
	// status 1" with nothing else. Post-fix must include git's stderr.
	if !strings.Contains(strings.ToLower(msg), "ignored") {
		t.Errorf("expected error to surface git's stderr (containing 'ignored'), got: %q", msg)
	}
}

// TestGitAddFile_CapturesLockedIndexFailure verifies that a locked git index
// is surfaced as a rich, caller-visible error rather than a bare exit status.
func TestGitAddFile_CapturesLockedIndexFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-index-lock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(tmpDir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")

	target := filepath.Join(repo, ".beads", "issues.jsonl")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"id":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lockPath := filepath.Join(repo, ".git", "index.lock")
	if err := os.WriteFile(lockPath, []byte("held by another git process"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	err = gitAddFile(target)
	if err == nil {
		t.Fatal("expected gitAddFile to fail while index.lock exists, got nil")
	}
	if msg := err.Error(); !strings.Contains(msg, "index is locked") || !strings.Contains(msg, "index.lock") {
		t.Fatalf("expected index.lock error, got: %q", msg)
	}

	c := gitCommand("ls-files", "--stage")
	c.Dir = repo
	data, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("ls-files: %v\n%s", err, data)
	}
	if strings.Contains(string(data), ".beads/issues.jsonl") {
		t.Fatalf("gitAddFile staged target despite index.lock:\n%s", data)
	}
}

func TestAutoExportGitAddFailureExitsNonZero(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	bd := buildBDForInitTests(t)
	dir := t.TempDir()
	env := append(autoExportDataLossTestEnv(dir), "BD_NON_INTERACTIVE=1")

	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	run("init", "--prefix", "agf", "--quiet", "--non-interactive", "--skip-hooks", "--skip-agents")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".beads/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("config", "set", "export.interval", "1ms")
	run("config", "set", "export.auto", "true")
	run("config", "set", "export.git-add", "true")
	if err := os.Remove(filepath.Join(dir, ".beads", exportAutoStateFile)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	cmd := exec.Command(bd, "create", "caller visible git add failure", "-p", "2")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("bd create succeeded despite auto-export git add failure:\n%s", out)
	}
	output := string(out)
	if !strings.Contains(output, "Error: auto-export: git add failed") {
		t.Fatalf("expected caller-visible auto-export git add error, got:\n%s", output)
	}
	if !strings.Contains(strings.ToLower(output), "ignored") {
		t.Fatalf("expected git add stderr to explain ignored path, got:\n%s", output)
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads", exportAutoStateFile)); !os.IsNotExist(err) {
		t.Fatalf("git-add failure should not save export state, stat err=%v", err)
	}
}

// TestGitAddFile_RedirectCase_DoesNotStageInMainRepo regresses the
// silent-stage-in-main follow-up from the GH#3311 review: when a worktree
// has .beads/redirect -> main/.beads, the worktree's pre-commit hook must
// NOT stage the redirected path into main's index. That would silently
// pollute a repo the user did not tell us to touch. Expected behavior is
// to skip staging entirely (the file content on disk is still correct).
func TestGitAddFile_RedirectCase_DoesNotStageInMainRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-gh3311-redirect-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	mainRepo := filepath.Join(tmpDir, "main")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
		}
	}
	runGit(mainRepo, "init", "-q")
	runGit(mainRepo, "config", "user.email", "t@t")
	runGit(mainRepo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainRepo, "add", "README.md")
	runGit(mainRepo, "commit", "-qm", "init")

	// Create main's .beads directory with an issues.jsonl the hook would
	// target via the redirect.
	mainBeads := filepath.Join(mainRepo, ".beads")
	if err := os.MkdirAll(mainBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	mainJSONL := filepath.Join(mainBeads, "issues.jsonl")
	if err := os.WriteFile(mainJSONL, []byte(`{"id":"from-redirect"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create worktree; GIT_DIR env var simulation captures the hook context.
	worktree := filepath.Join(tmpDir, "wt")
	runGit(mainRepo, "worktree", "add", worktree, "-b", "feat")
	t.Cleanup(func() {
		c := gitCommand("worktree", "remove", "--force", worktree)
		c.Dir = mainRepo
		_ = c.Run()
	})

	out, err := gitCommand("-C", worktree, "rev-parse", "--git-dir").Output()
	if err != nil {
		t.Fatal(err)
	}
	gitDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktree, gitDir)
	}
	if gitDir, err = filepath.EvalSymlinks(gitDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", gitDir)

	// Act: stage the main-repo-resident path from inside the worktree hook.
	t.Chdir(worktree)
	if err := gitAddFile(mainJSONL); err != nil {
		t.Fatalf("gitAddFile: %v", err)
	}

	// Assert: neither the worktree's index nor main's index got a bogus
	// staging entry from the worktree's hook firing.
	checkNoStage := func(label, repoDir string) {
		t.Helper()
		c := gitCommand("ls-files", "--stage")
		c.Dir = repoDir
		data, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: ls-files: %v\n%s", label, err, data)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			parts := strings.SplitN(line, "\t", 2)
			if len(parts) != 2 {
				continue
			}
			if strings.Contains(parts[1], "issues.jsonl") {
				t.Errorf("%s staged issues.jsonl when it should not have; ls-files output:\n%s", label, data)
			}
		}
	}
	// Both checks use env with GIT_DIR unset so we observe each repo's
	// own index rather than routing through the inherited hook gitdir.
	// t.Setenv can only set (not unset); the outer Setenv of GIT_DIR has
	// a Cleanup that restores it, so unsetting here is safe for the rest
	// of this test and the outer cleanup will re-set if another test
	// relies on the parent env.
	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	checkNoStage("worktree", worktree)
	checkNoStage("main", mainRepo)
}

func TestPreCommitHasStagedBeadsFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmpDir, err := os.MkdirTemp("", "bd-staged-beads-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(tmpDir, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := gitCommand(args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")

	readme := filepath.Join(repo, "README.md")
	if err := os.WriteFile(readme, []byte("code\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	if preCommitHasStagedBeadsFiles(filepath.Join(repo, ".beads")) {
		t.Fatal("staged non-.beads file should not trigger pre-commit JSONL export")
	}

	configPath := filepath.Join(repo, ".beads", "config.yaml")
	if err := os.WriteFile(configPath, []byte("export:\n  auto: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".beads/config.yaml")
	if !preCommitHasStagedBeadsFiles(filepath.Join(repo, ".beads")) {
		t.Fatal("staged .beads file should trigger pre-commit JSONL export")
	}
}

func TestCommandAllowsEmptyAutoExport(t *testing.T) {
	commandMayEmptyJSONLExport.Store(false)
	t.Cleanup(func() { commandMayEmptyJSONLExport.Store(false) })

	if commandAllowsEmptyAutoExport(&cobra.Command{Use: "prune"}) {
		t.Fatal("prune should not allow an empty auto-export before deleting rows")
	}

	commandMayEmptyJSONLExport.Store(true)
	if !commandAllowsEmptyAutoExport(&cobra.Command{Use: "prune"}) {
		t.Fatal("prune should allow an intentional empty auto-export")
	}
	if !commandAllowsEmptyAutoExport(&cobra.Command{Use: "purge"}) {
		t.Fatal("purge should allow an intentional empty auto-export")
	}
	if commandAllowsEmptyAutoExport(&cobra.Command{Use: "create"}) {
		t.Fatal("create should not bypass empty auto-export protection")
	}
}

// TestShouldExport covers the pure throttle-window decision used by
// maybeAutoExport. Adapted from Jeremy Longshore's GH#4061 refactor.
func TestShouldExport(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		state    *exportAutoState
		interval time.Duration
		want     bool
	}{
		{
			name:     "first run always exports",
			state:    &exportAutoState{},
			interval: time.Minute,
			want:     true,
		},
		{
			name:     "throttle window active blocks",
			state:    &exportAutoState{Timestamp: now.Add(-10 * time.Second)},
			interval: time.Minute,
			want:     false,
		},
		{
			name:     "throttle window elapsed allows",
			state:    &exportAutoState{Timestamp: now.Add(-2 * time.Minute)},
			interval: time.Minute,
			want:     true,
		},
		{
			name:     "at interval boundary allows",
			state:    &exportAutoState{Timestamp: now.Add(-time.Minute)},
			interval: time.Minute,
			want:     true,
		},
		{
			name:     "zero interval allows",
			state:    &exportAutoState{Timestamp: now.Add(-time.Microsecond)},
			interval: 0,
			want:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldExport(tc.state, tc.interval); got != tc.want {
				t.Errorf("shouldExport(%+v, %s) = %v, want %v", tc.state, tc.interval, got, tc.want)
			}
		})
	}
}

// TestIssueRecordsInJSONL_CountsAndOrdersInScopeIDs pins the parse the
// pre-export guards read: exactly one record per id, memories and tombstones
// and id-less lines skipped, sorted by id. Both guards now take their counts
// and their candidate list from this one call.
func TestIssueRecordsInJSONL_CountsAndOrdersInScopeIDs(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "issues.jsonl")
	data := strings.Join([]string{
		`{"_type":"issue","id":"bd-1","status":"open"}`,
		`{"id":"bd-2","status":"closed"}`,
		`{"_type":"issue","id":"bd-2","status":"closed"}`,
		`{"_type":"memory","key":"note","value":"private"}`,
		`{"_type":"issue","id":"bd-3","status":"tombstone"}`,
		`{"_type":"issue","title":"missing id"}`,
		``,
	}, "\n")
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	records, err := issueRecordsInJSONL(path)
	if err != nil {
		t.Fatalf("issueRecordsInJSONL: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("issueRecordsInJSONL returned %d records, want 2: %v", len(records), records)
	}
	ids := make([]string, len(records))
	for i, rec := range records {
		ids[i] = rec.ID
	}
	if got := strings.Join(ids, ","); got != "bd-1,bd-2" {
		t.Fatalf("issueRecordsInJSONL ids = %q, want bd-1,bd-2", got)
	}
}

func TestAutoExportSkipsEmptyExportOverPopulatedJSONL(t *testing.T) {
	bd := buildBDForInitTests(t)
	dir := t.TempDir()
	env := autoExportDataLossTestEnv(dir)

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	run("init", "--prefix", "dl", "--non-interactive")
	run("config", "set", "export.path", "custom.jsonl")

	jsonlPath := filepath.Join(dir, ".beads", "custom.jsonl")
	original := []byte(`{"_type":"issue","id":"dl-1","title":"Recovered issue","priority":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}` + "\n")
	if err := os.WriteFile(jsonlPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	run("config", "set", "export.auto", "true")
	out := run("remember", "private context that should not be auto-exported")
	if !strings.Contains(out, "refusing to overwrite") {
		t.Fatalf("expected auto-export refusal warning, got:\n%s", out)
	}

	got, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("expected populated JSONL to remain: %v", err)
	}
	if string(got) != string(original) {
		t.Fatalf("populated JSONL was modified:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads", exportAutoStateFile)); !os.IsNotExist(err) {
		t.Fatalf("empty skipped auto-export should not save export state, stat err=%v", err)
	}
}

func TestAutoExportSkipsWhenExistingJSONLHasIDsMissingFromStore(t *testing.T) {
	bd := buildBDForInitTests(t)
	dir := t.TempDir()
	env := autoExportDataLossTestEnv(dir)

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	run("init", "--prefix", "dl", "--non-interactive")
	run("config", "set", "export.path", "custom.jsonl")
	run("create", "local issue", "-p", "2")

	jsonlPath := filepath.Join(dir, ".beads", "custom.jsonl")
	original := []byte(strings.Join([]string{
		`{"_type":"issue","id":"dl-1","title":"Local issue","priority":2,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		`{"_type":"issue","id":"dl-jsonl-only","title":"Only in JSONL","priority":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		``,
	}, "\n"))
	if err := os.WriteFile(jsonlPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	run("config", "set", "export.interval", "1ms")
	run("config", "set", "export.auto", "true")
	out := run("create", "another local issue", "-p", "2")
	if !strings.Contains(out, "JSONL-only issue record") || !strings.Contains(out, "dl-jsonl-only") {
		t.Fatalf("expected JSONL-only refusal warning, got:\n%s", out)
	}

	got, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("expected JSONL to remain: %v", err)
	}
	if string(got) != string(original) {
		t.Fatalf("JSONL-only records were overwritten:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads", exportAutoStateFile)); !os.IsNotExist(err) {
		t.Fatalf("skipped auto-export should not save export state, stat err=%v", err)
	}
}

func autoExportDataLossTestEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "BEADS_") {
			continue
		}
		env = append(env, e)
	}
	return append(env, "HOME="+home, "BEADS_DOLT_AUTO_START=0", "BEADS_NO_DAEMON=1", "BD_DISABLE_METRICS=1", "BD_DISABLE_EVENT_FLUSH=1")
}

// ---------------------------------------------------------------------------
// Unit tests — no Dolt required.
// ---------------------------------------------------------------------------

func TestOrderedIssueLines_PreservesInsertionOrderAndReplacesInPlace(t *testing.T) {
	o := newOrderedIssueLines()
	o.set("a", []byte(`{"id":"a","v":1}`))
	o.set("b", []byte(`{"id":"b","v":1}`))
	o.set("c", []byte(`{"id":"c","v":1}`))
	// Replace b in-place — must NOT move it to the end.
	o.set("b", []byte(`{"id":"b","v":2}`))
	// Remove a.
	o.remove("a")
	// Add d — appended at the end.
	o.set("d", []byte(`{"id":"d","v":1}`))

	var got []string
	o.each(func(id string, line []byte) {
		got = append(got, string(line))
	})
	want := []string{
		`{"id":"b","v":2}`,
		`{"id":"c","v":1}`,
		`{"id":"d","v":1}`,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLoadExistingIssueLines_ParsesIssuesPreservesMemories(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "issues.jsonl")
	content := strings.Join([]string{
		`{"id":"one","title":"first"}`,
		`{"id":"two","title":"second","comments":[{"id":"c1","text":"hi"}]}`,
		`{"_type":"memory","key":"k","value":"v"}`,
		`   `,
		`not valid json`,
		`{"id":"","title":"empty id"}`,
		`{"id":"three","title":"third"}`,
		``,
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	lines, err := loadExistingIssueLines(path)
	if err != nil {
		t.Fatalf("loadExistingIssueLines: %v", err)
	}

	var ids []string
	lines.each(func(id string, _ []byte) { ids = append(ids, id) })
	wantIDs := []string{"one", "two", "three"}
	if len(ids) != len(wantIDs) {
		t.Fatalf("got ids %v, want %v", ids, wantIDs)
	}
	for i, id := range wantIDs {
		if ids[i] != id {
			t.Errorf("order[%d] = %q, want %q", i, ids[i], id)
		}
	}

	// Memories must NOT be mixed into the issue-line ordering (a memory record
	// has no issue "id" to key on), but they also must not be silently
	// dropped: an incremental rewrite that never regenerates memories from
	// live config depends on loadExistingIssueLines carrying pre-existing
	// memory lines forward verbatim along with any other unknown records.
	lines.each(func(_ string, line []byte) {
		if strings.Contains(string(line), `"_type":"memory"`) {
			t.Errorf("memory record leaked into issue lines: %s", line)
		}
	})
	if lines.memories != 1 || len(lines.preserved) != 2 {
		t.Fatalf("want one memory and one unknown record: %q", lines.preserved)
	}
	if !strings.Contains(string(lines.preserved[0]), `"key":"k"`) {
		t.Errorf("preserved memory line = %s, want the original memory record verbatim", lines.preserved[0])
	}

	// Comment records have an "id" field too — confirm we grabbed the
	// OUTER id (which the json.Unmarshal probe does correctly because
	// Go's decoder overwrites repeated keys from left to right, and the
	// issue's "id" is first in the object).
	var two []byte
	lines.each(func(id string, line []byte) {
		if id == "two" {
			two = line
		}
	})
	if two == nil {
		t.Fatal("issue 'two' not loaded")
	}
	if !strings.Contains(string(two), `"comments":[{"id":"c1"`) {
		t.Errorf("comments not preserved verbatim: %s", two)
	}
}

func TestLoadExistingIssueLines_MissingFileReturnsEmpty(t *testing.T) {
	lines, err := loadExistingIssueLines(filepath.Join(t.TempDir(), "nope.jsonl"))
	if err != nil {
		t.Fatalf("missing file should not error, got %v", err)
	}
	called := false
	lines.each(func(_ string, _ []byte) { called = true })
	if called {
		t.Error("empty set yielded entries")
	}
}

// ---------------------------------------------------------------------------
// Integration tests — require the shared Dolt test server.
// ---------------------------------------------------------------------------

// setupIncrementalExportTest wires a fresh store, puts the cwd in a temp
// beads dir, and registers cleanup. Returns the store, beads dir, and ctx.
func setupIncrementalExportTest(t *testing.T) (*testHarness, context.Context) {
	t.Helper()
	return setupIncrementalExportTestWithReadTimeout(t, 0)
}

// bulkSeedPoolReadTimeout is the Config.PoolReadTimeout given to tests whose
// own write volume, not server health, needs more slack than
// defaultPoolReadTimeout's 10s (internal/storage/dolt/store.go). be-uoat
// round 2: TestTryIncrementalExport_ThresholdExceededFallsBack's 5001-row
// mustCreateBatch seed writes sequentially over one held connection
// (MaxOpenConns=1 on the shared-branch test path), so any single read
// stalling past 10s under host contention trips the pool timeout mid-batch
// ("invalid connection" / "i/o timeout") — independently reproduced 2 of 3
// runs at 269.44s/316.35s/67.80s wall-clock (release-gates/be-uoat-dolt-diff-
// export-gate.md), evidence of real contention, not a hung process. 5m
// reuses the same tier already established in this codebase for this exact
// class of host-contention stall (execWithLongTimeout's push/pull deadline,
// and testStoreOpenTimeout's 300s in test_helpers_test.go) rather than a
// guessed value — comfortably above any observed run, while still bounded
// so a genuine hang still fails.
const bulkSeedPoolReadTimeout = 5 * time.Minute

// setupIncrementalExportTestWithReadTimeout is setupIncrementalExportTest
// with a caller-specified Config.PoolReadTimeout (0 = defaultPoolReadTimeout,
// i.e. identical to setupIncrementalExportTest). See bulkSeedPoolReadTimeout.
func setupIncrementalExportTestWithReadTimeout(t *testing.T, readTimeout time.Duration) (*testHarness, context.Context) {
	t.Helper()
	if testDoltServerPort == 0 {
		t.Skip("Dolt test server not available")
	}
	if testutil.DoltContainerCrashed() {
		t.Skipf("Dolt test server crashed: %v", testutil.DoltContainerCrashError())
	}

	ensureTestMode(t)
	saveAndRestoreGlobals(t)

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	origWd, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	dbName := uniqueTestDBName(t)
	testDBPath := filepath.Join(beadsDir, "dolt")
	writeTestMetadata(t, testDBPath, dbName)
	s := newTestStoreWithPrefixAndReadTimeout(t, testDBPath, "test", readTimeout)
	store = s
	storeMutex.Lock()
	storeActive = true
	storeMutex.Unlock()
	t.Cleanup(func() {
		store = nil
		storeMutex.Lock()
		storeActive = false
		storeMutex.Unlock()
	})

	ctx := context.Background()
	rootCtx = ctx

	return &testHarness{store: s, beadsDir: beadsDir}, ctx
}

type testHarness struct {
	store    storage.DoltStorage
	beadsDir string
}

func (h *testHarness) mustCreate(t *testing.T, ctx context.Context, id, title string) {
	t.Helper()
	iss := &types.Issue{
		ID:        id,
		Title:     title,
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
	}
	if err := h.store.CreateIssue(ctx, iss, "tester"); err != nil {
		t.Fatalf("CreateIssue(%s): %v", id, err)
	}
}

// mustCreateBatch creates n issues (IDs "<prefix>NNNNN") in a single
// transaction via CreateIssuesWithFullOptions, instead of n separate
// CreateIssue round trips over the connection. SkipPrefixValidation matches
// mustCreate/CreateIssue's single-issue behavior so callers can keep using
// IDs that don't match the store's configured issue_prefix (as the existing
// "thr-*" ids here do).
func (h *testHarness) mustCreateBatch(t *testing.T, ctx context.Context, n int, prefix string) {
	t.Helper()
	issues := make([]*types.Issue, n)
	for i := 0; i < n; i++ {
		issues[i] = &types.Issue{
			ID:        fmt.Sprintf("%s%05d", prefix, i),
			Title:     fmt.Sprintf("t%05d", i),
			Status:    types.StatusOpen,
			Priority:  2,
			IssueType: types.TypeTask,
		}
	}
	if err := h.store.CreateIssuesWithFullOptions(ctx, issues, "tester", storage.BatchCreateOptions{SkipPrefixValidation: true}); err != nil {
		t.Fatalf("CreateIssuesWithFullOptions(%d issues): %v", n, err)
	}
}

func (h *testHarness) mustCommit(t *testing.T, ctx context.Context, msg string) string {
	t.Helper()
	if err := h.store.Commit(ctx, msg); err != nil {
		t.Fatalf("Commit(%q): %v", msg, err)
	}
	hash, err := h.store.GetCurrentCommit(ctx)
	if err != nil {
		t.Fatalf("GetCurrentCommit: %v", err)
	}
	return hash
}

func TestChangedIssueIDs_DetectsUpsertsAndRemovals(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	// Baseline: create three issues and commit.
	h.mustCreate(t, ctx, "cid-a", "Alpha")
	h.mustCreate(t, ctx, "cid-b", "Beta")
	h.mustCreate(t, ctx, "cid-c", "Gamma")
	c1 := h.mustCommit(t, ctx, "baseline")

	// Delta:
	//   - modify cid-a via UpdateIssue (touches issues row)
	//   - add a label to cid-b (touches labels row only)
	//   - delete cid-c (touches issues row, diff_type=removed)
	if err := h.store.UpdateIssue(ctx, "cid-a", map[string]interface{}{"title": "Alpha Prime"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	if err := h.store.AddLabel(ctx, "cid-b", "priority", "tester"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if err := h.store.DeleteIssue(ctx, "cid-c"); err != nil {
		t.Fatalf("DeleteIssue: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "delta")

	ds, ok := storage.UnwrapStore(h.store).(storage.DiffStore)
	if !ok {
		t.Fatal("DoltStore should implement DiffStore")
	}
	changed, err := ds.ChangedIssueIDs(ctx, c1, c2)
	if err != nil {
		t.Fatalf("ChangedIssueIDs: %v", err)
	}

	gotUpserted := idSetFromIDs(changed.Upserted)
	gotRemoved := idSetFromIDs(changed.Removed)

	for _, id := range []string{"cid-a", "cid-b"} {
		if !gotUpserted[id] {
			t.Errorf("%s missing from Upserted (got %v)", id, changed.Upserted)
		}
		if gotRemoved[id] {
			t.Errorf("%s wrongly in Removed", id)
		}
	}
	if !gotRemoved["cid-c"] {
		t.Errorf("cid-c missing from Removed (got %v)", changed.Removed)
	}
	if gotUpserted["cid-c"] {
		t.Error("cid-c wrongly in Upserted — a deleted issue must not be upserted even though cascade removes its label/dep rows")
	}
}

func TestTryIncrementalExport_PatchesChangedIssuesAndDropsRemoved(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	// Baseline: 5 issues, full export.
	h.mustCreate(t, ctx, "inc-a", "A")
	h.mustCreate(t, ctx, "inc-b", "B")
	h.mustCreate(t, ctx, "inc-c", "C")
	h.mustCreate(t, ctx, "inc-d", "D")
	h.mustCreate(t, ctx, "inc-e", "E")
	c1 := h.mustCommit(t, ctx, "baseline")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if _, _, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	}
	if got := countIssueLines(t, exportPath); got != 5 {
		t.Fatalf("baseline export has %d issues, want 5", got)
	}

	// Mutate: rename inc-a, delete inc-b.
	if err := h.store.UpdateIssue(ctx, "inc-a", map[string]interface{}{"title": "A-renamed"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	if err := h.store.DeleteIssue(ctx, "inc-b"); err != nil {
		t.Fatalf("DeleteIssue: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "mutate")

	issueCount, memoryCount, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport returned error: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to succeed")
	}
	if issueCount != 4 {
		t.Errorf("issueCount = %d, want 4 (5 baseline − 1 deleted)", issueCount)
	}
	_ = memoryCount

	// Verify file state: inc-b gone; inc-a has new title; others unchanged.
	titles := loadIssueTitles(t, exportPath)
	if _, ok := titles["inc-b"]; ok {
		t.Error("inc-b should have been dropped from export")
	}
	if titles["inc-a"] != "A-renamed" {
		t.Errorf("inc-a title = %q, want %q", titles["inc-a"], "A-renamed")
	}
	for _, id := range []string{"inc-c", "inc-d", "inc-e"} {
		if _, ok := titles[id]; !ok {
			t.Errorf("untouched issue %s missing from export", id)
		}
	}
}

func TestTryIncrementalExport_DropsIssueWhenFlippedToTemplate(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	h.mustCreate(t, ctx, "flip-a", "Alpha")
	h.mustCreate(t, ctx, "flip-b", "Beta")
	c1 := h.mustCommit(t, ctx, "baseline")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if _, _, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	}
	if got := countIssueLines(t, exportPath); got != 2 {
		t.Fatalf("baseline export has %d issues, want 2", got)
	}

	// Flip flip-a to a template in place. UpdateIssue doesn't toggle
	// is_template directly, so go through raw SQL — that mirrors what
	// bd's template-promotion flow eventually writes anyway.
	doltStore, ok := h.store.(interface {
		DB() *sql.DB
	})
	if !ok {
		t.Skip("store does not expose DB() for raw SQL; can't exercise template flip")
	}
	if _, err := doltStore.DB().ExecContext(ctx, `UPDATE issues SET is_template = 1 WHERE id = ?`, "flip-a"); err != nil {
		t.Fatalf("UPDATE is_template: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "promote to template")

	_, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to run")
	}

	titles := loadIssueTitles(t, exportPath)
	if _, stillThere := titles["flip-a"]; stillThere {
		t.Error("flip-a should have been dropped from export once flipped to a template")
	}
	if _, ok := titles["flip-b"]; !ok {
		t.Error("flip-b (untouched) must remain in the export")
	}
}

func TestTryIncrementalExport_FallsBackWhenFileMissing(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	h.mustCreate(t, ctx, "fb-a", "A")
	c1 := h.mustCommit(t, ctx, "first")
	h.mustCreate(t, ctx, "fb-b", "B")
	c2 := h.mustCommit(t, ctx, "second")

	// No existing file → must return didIncremental=false and leave the
	// disk untouched so the caller falls back to the full-export path.
	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	issueCount, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if didIncremental {
		t.Fatal("expected fallback when file is missing")
	}
	if issueCount != 0 {
		t.Errorf("issueCount on fallback = %d, want 0", issueCount)
	}
	if _, err := os.Stat(exportPath); !os.IsNotExist(err) {
		t.Error("fallback path must not create a file")
	}
}

func TestTryIncrementalExport_ThresholdExceededFallsBack(t *testing.T) {
	// The behavior under test is "more changes than the threshold -> full
	// export fallback", not the production value: seeding 5001 issues took
	// minutes (per-issue statements, under -race). Not parallel, so no other
	// test reads the threshold meanwhile.
	origThreshold := incrementalExportThreshold
	incrementalExportThreshold = 20
	t.Cleanup(func() { incrementalExportThreshold = origThreshold })

	h, ctx := setupIncrementalExportTestWithReadTimeout(t, bulkSeedPoolReadTimeout)

	// Seed one issue so the file exists; baseline commit.
	h.mustCreate(t, ctx, "thr-0", "seed")
	c1 := h.mustCommit(t, ctx, "seed")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if _, _, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	}
	sizeBefore, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}

	// Create more issues than the threshold in a single transaction/commit
	// (not incrementalExportThreshold+1 separate CreateIssue round trips —
	// be-fgd round-2: holding one connection open across 5001 sequential
	// writes intermittently tripped a mid-stream TCP read timeout ["write
	// commit result indeterminate after connection loss"], at a different
	// point in the loop on each of two consecutive runs).
	h.mustCreateBatch(t, ctx, incrementalExportThreshold+1, "thr-")
	c2 := h.mustCommit(t, ctx, "flood")

	_, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if didIncremental {
		t.Fatal("expected fallback when change count exceeds threshold")
	}

	// File should be byte-for-byte unchanged since fallback was taken.
	sizeAfter, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(sizeBefore) != len(sizeAfter) {
		t.Errorf("file was touched on fallback (size %d → %d)", len(sizeBefore), len(sizeAfter))
	}
}

// TestMaybeAutoExport_SecondRunTakesIncrementalPath_ServerMode is the be-shbed
// regression test for bee-ghosttrack's PR #5806 review finding: the root
// cause was DOLT_HASHOF_DB() (a working-set root hash) being fed straight
// into dolt_diff(), which only accepts real commits or the literal
// 'WORKING' — so dolt_diff always errored and every "incremental" export
// silently fell back to a full rewrite. This test proves the fix by driving
// maybeAutoExport itself (not tryIncrementalExport directly) end-to-end
// against the real dolt test server, and observing that the DiffStore path
// actually executes.
func TestMaybeAutoExport_SecondRunTakesIncrementalPath_ServerMode(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1ms")

	spy := &spyDiffStore{DoltStorage: h.store}
	store = spy

	h.mustCreate(t, ctx, "e2e-a", "Alpha")
	h.mustCreate(t, ctx, "e2e-b", "Beta")
	h.mustCreate(t, ctx, "e2e-c", "Gamma")
	h.mustCommit(t, ctx, "baseline")

	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("first maybeAutoExport: %v", err)
	}
	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if got := countIssueLines(t, exportPath); got != 3 {
		t.Fatalf("after first export, %d issue lines, want 3", got)
	}

	// Mutate: rename e2e-a, delete e2e-b, leave e2e-c untouched. Committed
	// (not just working-set-dirty) so the state hash unambiguously moves and
	// a second export is triggered.
	if err := h.store.UpdateIssue(ctx, "e2e-a", map[string]interface{}{"title": "Alpha renamed"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	if err := h.store.DeleteIssue(ctx, "e2e-b"); err != nil {
		t.Fatalf("DeleteIssue: %v", err)
	}
	h.mustCommit(t, ctx, "mutate")

	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("second maybeAutoExport: %v", err)
	}

	// Both ChangedIssueIDs call sites must have fired: the orphan guard's
	// proof-of-deletion probe (reconcileAutoExportJSONL, which runs
	// because deleting e2e-b leaves it JSONL-only) and tryIncrementalExport's
	// own diff. A bare "called at least once" check is NOT sufficient and was
	// the PR #5806 round-5 review finding: the guard's own call satisfies it
	// even when tryIncrementalExport falls back to a full export, so the test
	// would pass while proving nothing about the path it is named for.
	if spy.changedIssueIDsCalls != 2 {
		t.Errorf("ChangedIssueIDs called %d times, want 2 (orphan-guard deletion probe + incremental diff) — incremental export never actually reached the dolt_diff-backed DiffStore path (root-cause regression: WORKING-set hash fed to dolt_diff, silently falling back to full export every time)", spy.changedIssueIDsCalls)
	}

	// The load-bearing oracle for this test's name: dirtyIDs reaches
	// LastDirtyIDs only from a successful incremental patch — maybeAutoExport
	// explicitly nils it on the full-export fallback — so an exact {e2e-a}
	// here proves the export WAS incremental, not merely that a diff was
	// reached. e2e-a is the only upserted id: e2e-b was removed (not
	// upserted) and e2e-c was untouched.
	if got, want := loadExportAutoState(h.beadsDir).LastDirtyIDs, []string{"e2e-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("LastDirtyIDs = %v, want %v — a nil/empty value means the export fell back to a full rewrite instead of taking the incremental path", got, want)
	}

	titles := loadIssueTitles(t, exportPath)
	if _, stillThere := titles["e2e-b"]; stillThere {
		t.Error("e2e-b should have been dropped from export")
	}
	if titles["e2e-a"] != "Alpha renamed" {
		t.Errorf("e2e-a title = %q, want %q", titles["e2e-a"], "Alpha renamed")
	}
	if _, ok := titles["e2e-c"]; !ok {
		t.Error("untouched issue e2e-c missing from export")
	}

	// Content-equivalence control: the incrementally-patched file must
	// describe the same issue set as a fresh full export of the same final
	// state (field-for-field, not byte-for-byte — line order and formatting
	// are allowed to differ).
	controlPath := filepath.Join(t.TempDir(), "control.jsonl")
	if _, _, err := exportToFile(ctx, controlPath, false); err != nil {
		t.Fatalf("control exportToFile: %v", err)
	}
	got := jsonlRecordsByID(t, exportPath)
	want := jsonlRecordsByID(t, controlPath)
	if len(got) != len(want) {
		t.Fatalf("incremental export has %d records, control full export has %d", len(got), len(want))
	}
	for id, wantRec := range want {
		gotRec, ok := got[id]
		if !ok {
			t.Errorf("record %s present in control export, missing from incremental export", id)
			continue
		}
		if !reflect.DeepEqual(gotRec, wantRec) {
			t.Errorf("record %s differs between incremental and full export:\n  incremental: %v\n  full:        %v", id, gotRec, wantRec)
		}
	}
}

// TestMaybeAutoExport_HistoryRewindDoesNotProveDeletion is the PR #5806
// round-5 regression test for review ask 2: "removed since anchor" is not the
// same claim as "deleted by `bd delete`". dolt_diff(anchor, WORKING) reports a
// row as removed whenever it is absent at WORKING, which is equally true after
// the history is rewound out from under the anchor. Without an ancestry
// precondition the orphan guard accepted that as proof of deletion and let the
// export silently drop a live record from issues.jsonl — the exact #4988
// corruption class the guard exists to prevent.
func TestMaybeAutoExport_HistoryRewindDoesNotProveDeletion(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1ms")

	h.mustCreate(t, ctx, "rw-a", "Alpha")
	c1 := h.mustCommit(t, ctx, "baseline")
	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("first maybeAutoExport: %v", err)
	}
	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")

	// Second cycle: rw-x lands in both the store and issues.jsonl, and the
	// diff anchor advances past c1 to the commit that added it.
	h.mustCreate(t, ctx, "rw-x", "Rewound")
	h.mustCommit(t, ctx, "add rw-x")
	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("second maybeAutoExport: %v", err)
	}
	if titles := loadIssueTitles(t, exportPath); titles["rw-x"] != "Rewound" {
		t.Fatalf("setup: rw-x must be exported before the rewind, got %v", titles)
	}

	// Rewind the data dir underneath the anchor. rw-x is now absent from the
	// store but still present in issues.jsonl — indistinguishable from a real
	// `bd delete` if you only consult dolt_diff(anchor, WORKING).
	raw, ok := storage.UnwrapStore(h.store).(storage.RawDBAccessor)
	if !ok {
		t.Skip("store does not expose raw DB access")
	}
	if _, err := raw.DB().ExecContext(ctx, "CALL DOLT_RESET('--hard', ?)", c1); err != nil {
		t.Fatalf("CALL DOLT_RESET('--hard', %s): %v", c1, err)
	}

	// The guard must refuse rather than honor the bogus "removed" verdict:
	// the anchor is no longer reachable from HEAD, so nothing is proven.
	// maybeAutoExport returns nil either way (a refusal is a warn + skip), so
	// the file content is the oracle.
	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("third maybeAutoExport: %v", err)
	}
	if _, stillThere := loadIssueTitles(t, exportPath)["rw-x"]; !stillThere {
		t.Error("rw-x was silently dropped from issues.jsonl after a history rewind: the orphan guard treated a rewound-away row as a proven deletion instead of refusing to overwrite")
	}
}

// TestMaybeAutoExport_EmbeddedModeFallsBackToFullExportCleanly documents and
// locks in embedded mode's export contract: EmbeddedDoltStore still has no
// DiffStore, so it can never take the incremental path — but per the fix
// (be-shbed / PR #5806 review item 3) it must still fall back to a full
// export cleanly, rather than silently producing nothing. This is
// deliberately a fake-store unit test, not a real embedded-mode integration
// test: fakeHeadOnlyStore models a store with neither StateHasher nor
// DiffStore (a server too old for DOLT_HASHOF_DB, or any store predating the
// capability) so maybeAutoExport exercises its last-resort full-export arc.
// Embedded mode itself now implements StateHasher (working-data hashing,
// GH#6955, pinned for real in the embedded lane by the batch/off auto-commit
// test and the embeddeddolt StateHasher contract test) but still no
// DiffStore — a genuinely embedded-mode end-to-end test runs in the embedded
// lane, not here.
func TestMaybeAutoExport_EmbeddedModeFallsBackToFullExportCleanly(t *testing.T) {
	initConfigForTest(t)
	config.Set("export.auto", true)

	saveAndRestoreGlobals(t)
	fake := &fakeHeadOnlyStore{
		issues: []*types.Issue{
			{ID: "emb-a", Title: "Embedded Alpha", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
		},
	}
	store = fake

	dir := autoExportTestDir(t)
	saveExportAutoState(filepath.Join(dir, ".beads"), &exportAutoState{
		LastDoltCommit: "stale-hash",
		Timestamp:      time.Time{}, // zero: throttle window open
	})

	if err := maybeAutoExport(context.Background(), false); err != nil {
		t.Fatalf("maybeAutoExport: %v", err)
	}

	exportPath := filepath.Join(dir, ".beads", "issues.jsonl")
	titles := loadIssueTitles(t, exportPath)
	if titles["emb-a"] != "Embedded Alpha" {
		t.Errorf("emb-a title = %q, want %q (embedded mode must still produce a full export, not silently no-op)", titles["emb-a"], "Embedded Alpha")
	}

	state := loadExportAutoState(filepath.Join(dir, ".beads"))
	if state.LastDoltCommit != "head-commit-hash" {
		t.Errorf("state LastDoltCommit = %q, want %q (anchor must advance on a successful fallback export)", state.LastDoltCommit, "head-commit-hash")
	}
}

func TestTryIncrementalExport_NeverLeaksMemoriesIntoAutoExport(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	h.mustCreate(t, ctx, "mem-a", "Alpha")
	c1 := h.mustCommit(t, ctx, "baseline")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	// Baseline matches real auto-export usage: includeMemories=false.
	if _, memCount, err := exportToFile(ctx, exportPath, false); err != nil {
		t.Fatalf("exportToFile: %v", err)
	} else if memCount != 0 {
		t.Fatalf("baseline memoryCount = %d, want 0", memCount)
	}

	// User remembers something AFTER the baseline auto-export.
	if err := h.store.SetConfig(ctx, kvPrefix+memoryPrefix+"secret-key", "private context"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	// An unrelated issue mutation triggers the next auto-export cycle.
	if err := h.store.UpdateIssue(ctx, "mem-a", map[string]interface{}{"title": "Alpha updated"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "mutate")

	_, memCount, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to run")
	}
	if memCount != 0 {
		t.Errorf("incremental memoryCount = %d, want 0 (auto-export must never include memories)", memCount)
	}

	got := readFile(t, exportPath)
	if strings.Contains(got, "private context") {
		t.Error("incremental auto-export leaked a memory record that was written after the baseline export — auto-export must never regenerate memories from live config")
	}

	// Control: an explicit full export with memories included stays clean —
	// i.e. this isn't a case where the memory was never written at all.
	fullPath := filepath.Join(t.TempDir(), "full-control.jsonl")
	if _, memCount, err := exportToFile(ctx, fullPath, true); err != nil {
		t.Fatalf("exportToFile control: %v", err)
	} else if memCount != 1 {
		t.Fatalf("control export memoryCount = %d, want 1 (sanity: the memory really was written)", memCount)
	}
}

func TestTryIncrementalExport_PreservesPreExistingMemoryAcrossPatch(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	h.mustCreate(t, ctx, "mem-b", "Beta")
	c1 := h.mustCommit(t, ctx, "baseline")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if err := h.store.SetConfig(ctx, kvPrefix+memoryPrefix+"kept-key", "kept context"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	// A memory already exists in the file BEFORE any incremental patching —
	// e.g. from an explicit `bd export --include-memories` the user ran by
	// hand. Auto-export's incremental path must not destroy it.
	if _, memCount, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	} else if memCount != 1 {
		t.Fatalf("baseline memoryCount = %d, want 1", memCount)
	}

	if err := h.store.UpdateIssue(ctx, "mem-b", map[string]interface{}{"title": "Beta updated"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "mutate")

	_, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to run")
	}

	got := readFile(t, exportPath)
	if !strings.Contains(got, "kept context") {
		t.Error("incremental patch destroyed a pre-existing memory record instead of preserving it")
	}
}

// TestMaybeAutoExport_WorkingSetRevertIsCorrected is the be-shbed regression
// test for PR #5806 review item 4 (LastDirtyIDs): in server mode, dolt
// auto-commit is off, so uncommitted edits live only in the working set.
// dolt_diff(anchorCommit, 'WORKING') only reports rows that differ from the
// anchor COMMIT — if an issue is dirtied in export cycle N and then reverted
// back to its committed value before cycle N+1, the working set once again
// matches the anchor commit for that row, so dolt_diff reports no change —
// even though the file on disk still shows the stale dirty value from cycle
// N. Carrying forward the previous cycle's dirty IDs and re-patching them
// unconditionally is what corrects this.
func TestMaybeAutoExport_WorkingSetRevertIsCorrected(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)
	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.interval", "1ms")

	h.mustCreate(t, ctx, "revert-a", "Original title")
	h.mustCommit(t, ctx, "baseline")

	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("baseline maybeAutoExport: %v", err)
	}
	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if got := loadIssueTitles(t, exportPath)["revert-a"]; got != "Original title" {
		t.Fatalf("baseline title = %q, want %q", got, "Original title")
	}

	// Dirty the issue in the working set only (no commit) — matches server
	// mode with dolt auto-commit off.
	if err := h.store.UpdateIssue(ctx, "revert-a", map[string]interface{}{"title": "Dirty title"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue (dirty): %v", err)
	}
	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("dirty maybeAutoExport: %v", err)
	}
	if got := loadIssueTitles(t, exportPath)["revert-a"]; got != "Dirty title" {
		t.Fatalf("dirty title = %q, want %q", got, "Dirty title")
	}

	// Revert to the committed value, again without committing. dolt_diff
	// between the anchor commit and 'WORKING' now reports NO change for
	// revert-a — without carrying it forward as a dirty ID from the
	// previous cycle, the file would incorrectly keep showing "Dirty title".
	if err := h.store.UpdateIssue(ctx, "revert-a", map[string]interface{}{"title": "Original title"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue (revert): %v", err)
	}
	if err := maybeAutoExport(ctx, false); err != nil {
		t.Fatalf("revert maybeAutoExport: %v", err)
	}
	if got := loadIssueTitles(t, exportPath)["revert-a"]; got != "Original title" {
		t.Errorf("after working-set revert, title = %q, want %q (LastDirtyIDs must carry revert-a forward so it gets re-patched even though dolt_diff(anchor, WORKING) reports no change for it)", got, "Original title")
	}
}

func TestTryIncrementalExport_ExcludesConfiguredOwnerFromPatchedIssues(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)
	initConfigForTest(t)
	config.Set("export.exclude_owners", "bot-user")

	h.mustCreate(t, ctx, "own-a", "Kept")
	if err := h.store.CreateIssue(ctx, &types.Issue{
		ID: "own-b", Title: "Original", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
		CreatedBy: "bot-user",
	}, "bot-user"); err != nil {
		t.Fatalf("CreateIssue own-b: %v", err)
	}
	c1 := h.mustCommit(t, ctx, "baseline")

	// Baseline full export: exportToFile already applies owner-exclusion, so
	// own-b is correctly absent from the start — this test is about the
	// INCREMENTAL patch path, not the baseline.
	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if _, _, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	}
	if _, ok := loadIssueTitles(t, exportPath)["own-b"]; ok {
		t.Fatal("sanity check: baseline full export should already exclude own-b")
	}

	// Mutate the excluded-owner issue. If tryIncrementalExport patches
	// changed issues into the file without re-applying owner-exclusion,
	// own-b would leak in here even though it never should have appeared.
	if err := h.store.UpdateIssue(ctx, "own-b", map[string]interface{}{"title": "Mutated"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue own-b: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "mutate")

	_, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to run")
	}

	titles := loadIssueTitles(t, exportPath)
	if _, leaked := titles["own-b"]; leaked {
		t.Error("own-b belongs to an excluded owner but was patched into the export by the incremental path")
	}
	if _, ok := titles["own-a"]; !ok {
		t.Error("own-a (kept owner, untouched) missing from export")
	}
}

func TestTryIncrementalExport_PatchedLinesIncludeTypeField(t *testing.T) {
	h, ctx := setupIncrementalExportTest(t)

	h.mustCreate(t, ctx, "typ-a", "Alpha")
	c1 := h.mustCommit(t, ctx, "baseline")

	exportPath := filepath.Join(h.beadsDir, "issues.jsonl")
	if _, _, err := exportToFile(ctx, exportPath, true); err != nil {
		t.Fatalf("exportToFile: %v", err)
	}

	if err := h.store.UpdateIssue(ctx, "typ-a", map[string]interface{}{"title": "Alpha renamed"}, "tester"); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	c2 := h.mustCommit(t, ctx, "mutate")

	_, _, _, didIncremental, err := tryIncrementalExport(ctx, exportPath, c1, c2, nil, nil)
	if err != nil {
		t.Fatalf("tryIncrementalExport: %v", err)
	}
	if !didIncremental {
		t.Fatal("expected incremental path to run")
	}

	data, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec struct {
			ID   string `json:"id"`
			Type string `json:"_type"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal line %q: %v", line, err)
		}
		if rec.ID != "typ-a" {
			continue
		}
		found = true
		if rec.Type != "issue" {
			t.Errorf(`patched line for typ-a has _type=%q, want "issue" so the shrink guard can distinguish it from a memory or unknown record`, rec.Type)
		}
	}
	if !found {
		t.Fatal("typ-a not found in export after incremental patch")
	}
}

// TestNewTestStoreWithReadTimeout_AppliesConfiguredTimeout proves the
// PoolReadTimeout parameter added for be-uoat round 2 actually reaches the
// live connection, rather than just being accepted and ignored. An
// unreasonably short timeout must make store creation fail fast (the
// configured value is live); a normal one must still succeed (the plumbing
// doesn't break the default path). TestBuildServerDSN_PoolTimeouts
// (internal/storage/dolt/store_unit_test.go) already covers that
// Config.PoolReadTimeout is formatted into the DSN correctly — this test is
// at the cmd/bd harness layer instead, against the real test Dolt server, to
// prove the new newTestStoreSharedBranchWithReadTimeout/
// newTestStoreWithPrefixAndReadTimeout plumbing actually threads the caller's
// value through to that mechanism.
func TestNewTestStoreWithReadTimeout_AppliesConfiguredTimeout(t *testing.T) {
	if testDoltServerPort == 0 {
		t.Skip("Dolt test server not available")
	}
	if testutil.DoltContainerCrashed() {
		t.Skipf("Dolt test server crashed: %v", testutil.DoltContainerCrashError())
	}
	ensureTestMode(t)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, ".beads", "dolt")
	// 1ns can never survive a real handshake/query round trip — this is
	// not a race with a slow-but-real server, it's a guaranteed trip.
	s, err := tryNewTestStoreWithReadTimeout(t, dbPath, 1*time.Nanosecond)
	if err == nil {
		s.Close()
		t.Fatal("expected store creation to fail with an unreasonably short PoolReadTimeout, but it succeeded")
	}

	t.Run("normal timeout still succeeds", func(t *testing.T) {
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, ".beads", "dolt")
		s := newTestStoreWithPrefixAndReadTimeout(t, dbPath, "test", bulkSeedPoolReadTimeout)
		if s == nil {
			t.Fatal("expected non-nil store")
		}
	})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func idSetFromIDs(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func countIssueLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, `"_type":"memory"`) {
			continue
		}
		n++
	}
	return n
}

func loadIssueTitles(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	out := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, `"_type":"memory"`) {
			continue
		}
		var iss struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		if err := json.Unmarshal([]byte(line), &iss); err != nil {
			t.Errorf("unmarshal line %q: %v", line, err)
			continue
		}
		if iss.ID != "" {
			out[iss.ID] = iss.Title
		}
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(data)
}

// jsonlRecordsByID parses every issue record in an export file (skipping
// memory records) into a generic map, keyed by "id". Used for
// content-equivalence comparisons between an incrementally-patched export
// and a fresh full export of the same state, where line order and byte
// layout are allowed to differ but the field content must match exactly.
func jsonlRecordsByID(t *testing.T, path string) map[string]map[string]interface{} {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	out := make(map[string]map[string]interface{})
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, `"_type":"memory"`) {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal line %q: %v", line, err)
		}
		id, _ := rec["id"].(string)
		if id == "" {
			continue
		}
		out[id] = rec
	}
	return out
}

// TestAutoExportReadCommandsAndChainedClosesGH4135 reproduces the two
// concrete embedded-mode claims of GH#4135: (2a) read commands against an
// empty database with export.auto on must not truncate or delete the
// populated issues.jsonl, and (6) several `bd close` calls run back to back
// in one shell invocation must all persist.
func TestAutoExportReadCommandsAndChainedClosesGH4135(t *testing.T) {
	bd := buildBDForInitTests(t)
	dir := t.TempDir()
	env := autoExportDataLossTestEnv(dir)

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	mustRun := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	mustRun("init", "--prefix", "gh", "--non-interactive")
	jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
	original := []byte(`{"_type":"issue","id":"gh-1","title":"Tracked in git","priority":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}` + "\n")
	if err := os.WriteFile(jsonlPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun("config", "set", "export.auto", "true")

	for _, args := range [][]string{{"count"}, {"list"}, {"show", "gh-1"}, {"count"}} {
		// show misses gh-1 in the empty database and exits non-zero;
		// count and list must succeed.
		if args[0] == "show" {
			run(args...)
		} else {
			mustRun(args...)
		}
		got, err := os.ReadFile(jsonlPath)
		if err != nil {
			t.Fatalf("2a: bd %v against an empty DB removed issues.jsonl: %v", args, err)
		}
		if string(got) != string(original) {
			t.Fatalf("2a: bd %v against an empty DB rewrote issues.jsonl:\n%s", args, got)
		}
	}

	// Failure mode 6: chained closes in one shell invocation.
	if err := os.Remove(jsonlPath); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, title := range []string{"A", "B", "C"} {
		out := mustRun("create", title, "--json")
		var created struct {
			ID string `json:"id"`
		}
		if i := strings.Index(out, "{"); i < 0 || json.NewDecoder(strings.NewReader(out[i:])).Decode(&created) != nil || created.ID == "" {
			t.Fatalf("6: parse bd create %s:\n%s", title, out)
		}
		id := created.ID
		ids = append(ids, id)
	}
	sh := exec.Command("sh", "-c", fmt.Sprintf(`"$BD" close %s -r one && "$BD" close %s -r two && "$BD" close %s -r three`, ids[0], ids[1], ids[2]))
	sh.Dir = dir
	sh.Env = append(append([]string{}, env...), "BD="+bd)
	if out, err := sh.CombinedOutput(); err != nil {
		t.Fatalf("6: chained close failed: %v\n%s", err, out)
	}
	for _, id := range ids {
		var shown []struct {
			Status string `json:"status"`
		}
		out := mustRun("show", id, "--json")
		if err := json.Unmarshal([]byte(out[strings.Index(out, "["):]), &shown); err != nil || len(shown) != 1 {
			t.Fatalf("6: parse bd show %s: %v\n%s", id, err, out)
		}
		if shown[0].Status != "closed" {
			t.Fatalf("6: %s status = %q after chained close, want closed", id, shown[0].Status)
		}
	}
}
