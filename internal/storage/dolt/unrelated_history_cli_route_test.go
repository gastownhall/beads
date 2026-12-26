//go:build integration

package dolt

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/types"
)

// TestPullRefusesUnrelatedHistoryCLIRoute is AC-1 (GH#8733) on the server
// store's CLI pull route: a git-protocol remote is fetched by a `dolt fetch`
// subprocess and merged by mergeTrackingRefAfterCLIFetch on a session of its
// own. A stale clone's pull of a squashed remote must be refused there too,
// before the merge, with the clone unchanged.
//
// The store is served by a local sql-server, so its CLI directory is its
// server's (see TestPushPullLogCLIRouteForGitProtocolRemote). The squash is
// made by a `dolt clone` of the remote: a soft reset onto the root commit,
// which predates the beads schema, and one commit, as bd flatten makes it.
func TestPullRefusesUnrelatedHistoryCLIRoute(t *testing.T) {
	store, setup, cleanup := setupEmbeddedGitRemote(t)
	defer cleanup()
	// This store's own server serves CLIDir; the port TestMain exports names
	// the suite's server instead.
	clearServerPortEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	for i, title := range []string{"one", "two"} {
		issue := &types.Issue{ID: fmt.Sprintf("uhcli-%d", i+1), Title: title, IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("create %s: %v", issue.ID, err)
		}
	}
	if _, err := store.CommitAll(ctx, "test: two beads"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := store.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	// The same bare repository under its git-protocol spelling: the name the
	// CLI route pulls through.
	gitURL := "git+file://" + setup.remoteDir
	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'gitorigin', ?)", gitURL)

	squasherDir := filepath.Join(setup.baseDir, "squasher")
	doltClone(t, setup.remoteURL, squasherDir)
	root := queryScalar(t, squasherDir, "SELECT commit_hash FROM dolt_log ORDER BY date ASC LIMIT 1")
	runDoltSQL(t, squasherDir, "CALL DOLT_RESET('--soft', '"+root+"'); CALL DOLT_COMMIT('-Am', 'flatten: squash all history into single commit')")
	runCmd(t, squasherDir, "dolt", "push", "--force", "origin", "main")
	squashed := queryScalar(t, squasherDir, "SELECT HASHOF('HEAD')")
	if n := queryCount(t, squasherDir, "SELECT COUNT(*) FROM dolt_log"); n != 2 {
		t.Fatalf("control broken: the squash left %d commits, want the root and one", n)
	}
	waitOutGitRemoteReadCache()

	before := readHistoryState(ctx, t, store)
	var pullErr error
	logged := captureRouteLog(t, func() { pullErr = store.PullRemote(ctx, "gitorigin") })
	if !strings.Contains(logged, "dolt pull route: CLI") {
		t.Fatalf("the pull did not take the CLI route; route log:\n%s", logged)
	}
	uh := requireRefused(t, "the stale clone's CLI-route pull", pullErr)
	if uh.Merge != nil || uh.MergeBase == "" || uh.RemoteHead != squashed || uh.Ref != "gitorigin/main" {
		t.Errorf("refusal = %+v, want a tip finding over the shared root, gitorigin/main at %s", uh, squashed)
	}
	requireHistoryUnchanged(ctx, t, store, "the refused CLI-route pull", before)
	if got := trackingTip(ctx, t, store.db, "gitorigin/main"); got != squashed {
		t.Errorf("gitorigin/main = %q after the refused pull, want the fetched squashed tip %s", got, squashed)
	}
}

// TestPushRefusesAMergeAfterTheSquashIsPublishedAgainCLIRoute is the GH#8733
// review's stale tracking ref on the server store's CLI push route: a
// git-protocol remote is pushed by a `dolt push` subprocess, so the outgoing
// check's fetch runs as `dolt fetch` there too. The clone published a merge
// of the old and the squashed history (as an older bd would), the squasher
// forced the squash back, and the clone's tracking ref still names the
// merge, which Dolt would fast-forward the remote onto: the plain push must
// be refused, with the remote left at the squash.
func TestPushRefusesAMergeAfterTheSquashIsPublishedAgainCLIRoute(t *testing.T) {
	store, setup, cleanup := setupEmbeddedGitRemote(t)
	defer cleanup()
	// This store's own server serves CLIDir; the port TestMain exports names
	// the suite's server instead.
	clearServerPortEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	for i, title := range []string{"one", "two"} {
		issue := &types.Issue{ID: fmt.Sprintf("uhclipush-%d", i+1), Title: title, IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("create %s: %v", issue.ID, err)
		}
	}
	if _, err := store.CommitAll(ctx, "test: two beads"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := store.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	gitURL := "git+file://" + setup.remoteDir
	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'gitorigin', ?)", gitURL)

	squasherDir := filepath.Join(setup.baseDir, "squasher")
	doltClone(t, setup.remoteURL, squasherDir)
	root := queryScalar(t, squasherDir, "SELECT commit_hash FROM dolt_log ORDER BY date ASC LIMIT 1")
	runDoltSQL(t, squasherDir, "CALL DOLT_RESET('--soft', '"+root+"'); CALL DOLT_COMMIT('-Am', 'flatten: squash all history into single commit')")
	runCmd(t, squasherDir, "dolt", "push", "--force", "origin", "main")
	squashed := queryScalar(t, squasherDir, "SELECT HASHOF('HEAD')")
	waitOutGitRemoteReadCache()

	// An older bd merges the squash into the old history and publishes it.
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_FETCH('gitorigin', 'main')"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := versioncontrolops.MergeAndSettle(ctx, conn, "gitorigin/main"); err != nil {
		t.Fatalf("merge gitorigin/main the pre-fix way: %v", err)
	}
	var merge string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&merge); err != nil {
		t.Fatalf("read the merge: %v", err)
	}
	_ = conn.Close()
	execOnStore(ctx, t, store, "CALL DOLT_PUSH('gitorigin', 'main')")
	if got := trackingTip(ctx, t, store.db, "gitorigin/main"); got != merge {
		t.Fatalf("control broken: gitorigin/main = %s after the merge was published, want %s", got, merge)
	}

	// The squasher publishes the squash again; the clone does not fetch.
	runCmd(t, squasherDir, "dolt", "push", "--force", "origin", "main")
	waitOutGitRemoteReadCache()
	if got := trackingTip(ctx, t, store.db, "gitorigin/main"); got != merge {
		t.Fatalf("control broken: the clone's gitorigin/main moved to %s before its push", got)
	}

	var pushErr error
	logged := captureRouteLog(t, func() { pushErr = store.PushRemote(ctx, "gitorigin", false) })
	if !strings.Contains(logged, "dolt push route: CLI") {
		t.Fatalf("the push did not take the CLI route; route log:\n%s", logged)
	}
	uh := requireRefused(t, "the plain CLI-route push after the squash was published again", pushErr)
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != squashed || uh.Ref != "gitorigin/main" {
		t.Errorf("refusal = %+v, want merge %s over gitorigin/main as fetched, at %s", uh, merge, squashed)
	}
	runCmd(t, squasherDir, "dolt", "fetch", "origin")
	if got := queryScalar(t, squasherDir, "SELECT HASHOF('origin/main')"); got != squashed {
		t.Fatalf("the refused push moved the remote %s -> %s", squashed, got)
	}
}
