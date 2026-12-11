package dolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/types"
)

// GH#8733 (bd-f72aet) on the server store. bd flatten / compact squash onto
// the database's root commit, which predates the beads schema, so a clone
// still holding the old history shares only that commit with the squashed
// remote, and Dolt merges the two without a conflict. These tests run the
// server store's own routes against a real sql-server: each must refuse with
// versioncontrolops.ErrUnrelatedHistory and leave the clone, and the remote,
// as they were. A check that silently erred on a route would pass the
// embedded tests and let the merge through here.

// newUnrelatedHistoryStore opens a store on a fresh database of the test
// server, writes two beads, commits and pushes them to origin, a file://
// remote the server creates in its own filesystem, and returns the store and
// the remote's URL.
func newUnrelatedHistoryStore(ctx context.Context, t *testing.T) (*DoltStore, string) {
	t.Helper()
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)

	tmpDir := t.TempDir()
	dbName := uniqueTestDBName(t)
	store, err := New(ctx, &Config{
		Path:            tmpDir,
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
		Database:        dbName,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = store.db.ExecContext(dropCtx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		store.Close()
	})
	if err := store.SetConfig(ctx, "issue_prefix", "uh"); err != nil {
		t.Fatalf("set prefix: %v", err)
	}
	for i, title := range []string{"one", "two"} {
		issue := &types.Issue{ID: fmt.Sprintf("uh-%d", i+1), Title: title, IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2}
		if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
			t.Fatalf("create %s: %v", issue.ID, err)
		}
	}
	if _, err := store.CommitAll(ctx, "test: two beads"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	remoteURL := "file://" + filepath.Join(tmpDir, "remote")
	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'origin', ?)", remoteURL)
	execOnStore(ctx, t, store, "CALL DOLT_PUSH('origin', 'main')")
	store.remote, store.branch = "origin", "main"
	return store, remoteURL
}

func execOnStore(ctx context.Context, t *testing.T, store *DoltStore, query string, args ...any) {
	t.Helper()
	if _, err := store.db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// squashRemote clones remoteURL into a second database on store's server,
// flattens its history the way bd flatten does, and force-pushes it: the
// squashed remote a stale clone meets on its next pull. It returns that
// database, which can read the remote again, and the squashed tip.
func squashRemote(ctx context.Context, t *testing.T, store *DoltStore, remoteURL string) (*sql.DB, string) {
	t.Helper()
	name := store.database + "_squasher"
	execOnStore(ctx, t, store, "CALL DOLT_CLONE(?, ?)", remoteURL, name)
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = store.db.ExecContext(dropCtx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name))
	})
	squasher := openPeerDB(t, store.connStr, name)
	t.Cleanup(func() { _ = squasher.Close() })
	conn, err := squasher.Conn(ctx)
	if err != nil {
		t.Fatalf("squasher conn: %v", err)
	}
	defer conn.Close()
	if err := versioncontrolops.Flatten(ctx, conn); err != nil {
		t.Fatalf("flatten: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_PUSH('--force', 'origin', 'main')"); err != nil {
		t.Fatalf("force-push the squash: %v", err)
	}
	var tip string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&tip); err != nil {
		t.Fatalf("squashed tip: %v", err)
	}
	return squasher, tip
}

// remoteTip fetches origin into db and returns the remote's main.
func remoteTip(ctx context.Context, t *testing.T, db *sql.DB) string {
	t.Helper()
	if _, err := db.ExecContext(ctx, "CALL DOLT_FETCH('origin')"); err != nil {
		t.Fatalf("fetch origin: %v", err)
	}
	return trackingTip(ctx, t, db, "origin/main")
}

// trackingTip returns db's remote-tracking ref ref ("origin/main"), "" when
// there is none.
func trackingTip(ctx context.Context, t *testing.T, db *sql.DB, ref string) string {
	t.Helper()
	var hash string
	err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_remote_branches WHERE name = ?", "remotes/"+ref).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read %s: %v", ref, err)
	}
	return hash
}

// historyState is a clone's branch head and commit count.
type historyState struct {
	head    string
	commits int
}

func readHistoryState(ctx context.Context, t *testing.T, store *DoltStore) historyState {
	t.Helper()
	head, err := store.GetCurrentCommit(ctx)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	return historyState{head: head, commits: doltCommitCount(ctx, t, store)}
}

// requireRefused checks err is the GH#8733 refusal and returns it.
func requireRefused(t *testing.T, what string, err error) *versioncontrolops.UnrelatedHistoryError {
	t.Helper()
	var uh *versioncontrolops.UnrelatedHistoryError
	if !errors.Is(err, versioncontrolops.ErrUnrelatedHistory) || !errors.As(err, &uh) {
		t.Fatalf("%s returned %v, want the unrelated-history refusal", what, err)
	}
	return uh
}

func requireHistoryUnchanged(ctx context.Context, t *testing.T, store *DoltStore, what string, before historyState) {
	t.Helper()
	if after := readHistoryState(ctx, t, store); after != before {
		t.Fatalf("%s changed the clone's history: before %+v, after %+v", what, before, after)
	}
}

// AC-1 on the server store's SQL route: the stale clone's pull is refused
// before anything merges, and the fetched tracking ref is left at the
// squashed tip.
func TestPullRefusesUnrelatedHistoryAfterFlatten(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, remoteURL := newUnrelatedHistoryStore(ctx, t)
	_, squashed := squashRemote(ctx, t, store, remoteURL)
	before := readHistoryState(ctx, t, store)
	// The clone pushed its head, so until the pull fetches, its tracking ref
	// names that head. The SQL route fetches inside the transaction it merges
	// in, where dolt_remote_branches still lists the ref as it was when the
	// transaction began: a check reading it there compares the head with
	// itself and lets the merge through.
	if got := trackingTip(ctx, t, store.db, "origin/main"); got != before.head {
		t.Fatalf("control broken: origin/main = %q before the pull, want the clone's own head %s", got, before.head)
	}

	var pullErr error
	logged := captureRouteLog(t, func() { pullErr = store.Pull(ctx) })
	if !strings.Contains(logged, "dolt pull route: SQL") {
		t.Fatalf("the pull did not take the SQL route; route log:\n%s", logged)
	}
	uh := requireRefused(t, "the stale clone's pull", pullErr)
	if uh.Merge != nil || uh.MergeBase == "" || uh.RemoteHead != squashed || uh.LocalHead != before.head {
		t.Errorf("refusal = %+v, want a tip finding over the shared schema-less root, local %s, remote %s", uh, before.head, squashed)
	}
	requireHistoryUnchanged(ctx, t, store, "the refused pull", before)
	if got := trackingTip(ctx, t, store.db, "origin/main"); got != squashed {
		t.Errorf("origin/main = %q after the refused pull, want the fetched squashed tip %s", got, squashed)
	}
}

// AC-4: the squasher pulling before it force-pushed keeps its squash.
func TestPullRefusesUnrelatedHistoryBeforeTheSquashIsPublished(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, _ := newUnrelatedHistoryStore(ctx, t)
	if err := store.Flatten(ctx); err != nil {
		t.Fatalf("flatten: %v", err)
	}
	before := readHistoryState(ctx, t, store)
	if before.commits > 2 {
		t.Fatalf("control broken: the flattened clone has %d commits", before.commits)
	}

	uh := requireRefused(t, "the squasher's pull", store.Pull(ctx))
	if uh.Merge != nil || uh.LocalHead != before.head {
		t.Errorf("refusal = %+v, want a tip finding for local head %s", uh, before.head)
	}
	requireHistoryUnchanged(ctx, t, store, "the refused pull", before)
}

// mergeUnrelatedThePreFixWay merges origin/main into store the way bd's pull
// did before GH#8733 (fetch, then MergeAndSettle), as an older bd still does,
// and returns the merge commit.
func mergeUnrelatedThePreFixWay(ctx context.Context, t *testing.T, store *DoltStore) string {
	t.Helper()
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CALL DOLT_FETCH('origin', 'main')"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := versioncontrolops.MergeAndSettle(ctx, conn, "origin/main"); err != nil {
		t.Fatalf("merge origin/main the pre-fix way: %v", err)
	}
	var head string
	var parents int
	if err := conn.QueryRowContext(ctx,
		"SELECT HASHOF('HEAD'), (SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('HEAD'))").Scan(&head, &parents); err != nil {
		t.Fatalf("read the merge: %v", err)
	}
	if parents != 2 {
		t.Fatalf("control broken: the pre-fix merge made a commit with %d parents", parents)
	}
	return head
}

// AC-5 on the server store: a clone already holding a merge of the old and
// the squashed history cannot push it, through the remote's name, through a
// second name for the same URL that it never fetched (the push fetches it
// first), nor to a new, empty remote, where there is nothing to fetch and the
// whole history is checked; --force can.
func TestPushRefusesAnUnrelatedMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, remoteURL := newUnrelatedHistoryStore(ctx, t)
	squasher, squashed := squashRemote(ctx, t, store, remoteURL)
	merge := mergeUnrelatedThePreFixWay(ctx, t, store)

	uh := requireRefused(t, "the push", store.Push(ctx))
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != squashed {
		t.Errorf("refusal = %+v, want merge %s over origin/main at %s", uh, merge, squashed)
	}
	if got := remoteTip(ctx, t, squasher); got != squashed {
		t.Fatalf("the refused push moved the remote %s -> %s", squashed, got)
	}

	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'mirror', ?)", remoteURL)
	if tip := trackingTip(ctx, t, store.db, "mirror/main"); tip != "" {
		t.Fatalf("control broken: mirror/main exists (%s) before any fetch", tip)
	}
	uh = requireRefused(t, "the push through an unfetched remote name", store.PushRemote(ctx, "mirror", false))
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != squashed || uh.Ref != "mirror/main" {
		t.Errorf("refusal = %+v, want merge %s over mirror/main as the push's fetch found it, at %s", uh, merge, squashed)
	}
	if got := remoteTip(ctx, t, squasher); got != squashed {
		t.Fatalf("the push through mirror moved the remote %s -> %s", squashed, got)
	}

	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'fresh', ?)", "file://"+filepath.Join(t.TempDir(), "fresh"))
	uh = requireRefused(t, "the push to a new, empty remote", store.PushRemote(ctx, "fresh", false))
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != "" || uh.Ref != "fresh/main" || uh.FetchErr != nil {
		t.Errorf("refusal = %+v, want merge %s found in the whole history, with nothing to fetch from fresh and no failed fetch", uh, merge)
	}

	// A remote the push cannot fetch at all says nothing about what it
	// holds, the merge included: the refusal names the failed fetch, so the
	// guidance offers no force push for it (GH#8733 review).
	execOnStore(ctx, t, store, "CALL DOLT_REMOTE('add', 'gone', ?)", "http://127.0.0.1:1/nowhere/db")
	uh = requireRefused(t, "the push to a remote it cannot fetch", store.PushRemote(ctx, "gone", false))
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != "" || uh.FetchErr == nil {
		t.Errorf("refusal = %+v, want merge %s found in the whole history, with the failed fetch named", uh, merge)
	}

	if err := store.PushRemote(ctx, "origin", true); err != nil {
		t.Fatalf("push --force refused: %v", err)
	}
	if got := remoteTip(ctx, t, squasher); got != merge {
		t.Fatalf("push --force left the remote at %s, want %s", got, merge)
	}
}

// bd federation sync fetches and merges <peer>/<branch> itself, never
// through a pull route: its merge must be refused too, as a failed sync.
func TestFederationSyncRefusesUnrelatedHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, remoteURL := newUnrelatedHistoryStore(ctx, t)
	_, squashed := squashRemote(ctx, t, store, remoteURL)
	before := readHistoryState(ctx, t, store)

	result, err := store.Sync(ctx, "origin", "")
	uh := requireRefused(t, "the federation sync", err)
	if uh.RemoteHead != squashed {
		t.Errorf("refusal = %+v, want origin/main at %s", uh, squashed)
	}
	if result == nil || !errors.Is(result.Error, versioncontrolops.ErrUnrelatedHistory) || result.Merged || result.Pushed {
		t.Errorf("sync result = %+v, want a failed sync that neither merged nor pushed", result)
	}
	requireHistoryUnchanged(ctx, t, store, "the refused federation sync", before)
}

// publishMergeThenRestoreSquash plays an older bd publishing store's merge
// with a plain push, which leaves store's origin/main naming the merge, and
// then the squasher publishing the squash again with a force push. Until it
// fetches, store's tracking ref still names the merge.
func publishMergeThenRestoreSquash(ctx context.Context, t *testing.T, store *DoltStore, squasher *sql.DB, merge, squashed string) {
	t.Helper()
	execOnStore(ctx, t, store, "CALL DOLT_PUSH('origin', 'main')")
	if got := trackingTip(ctx, t, store.db, "origin/main"); got != merge {
		t.Fatalf("control broken: origin/main = %s after the merge was published, want %s", got, merge)
	}
	if _, err := squasher.ExecContext(ctx, "CALL DOLT_PUSH('--force', 'origin', 'main')"); err != nil {
		t.Fatalf("publish the squash again: %v", err)
	}
	if got := remoteTip(ctx, t, squasher); got != squashed {
		t.Fatalf("control broken: the remote is at %s after the squash was published again, want %s", got, squashed)
	}
	if got := trackingTip(ctx, t, store.db, "origin/main"); got != merge {
		t.Fatalf("control broken: the clone's origin/main moved to %s before its push", got)
	}
}

// A clone that published its merge keeps naming it in origin/main after the
// squasher forces the squash back over it, and Dolt fast-forwards the remote
// from the squash onto the merge. Its next plain push, with a new commit or
// without, must be refused all the same: the check compares against the
// remote as the push's fetch finds it, not against the stale ref.
func TestPushRefusesAMergeAfterTheSquashIsPublishedAgain(t *testing.T) {
	for _, newCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("new commit %v", newCommit), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			store, remoteURL := newUnrelatedHistoryStore(ctx, t)
			squasher, squashed := squashRemote(ctx, t, store, remoteURL)
			merge := mergeUnrelatedThePreFixWay(ctx, t, store)
			publishMergeThenRestoreSquash(ctx, t, store, squasher, merge, squashed)
			if newCommit {
				issue := &types.Issue{ID: "uh-3", Title: "after the merge", IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2}
				if err := store.CreateIssue(ctx, issue, "tester"); err != nil {
					t.Fatalf("create: %v", err)
				}
				if _, err := store.CommitAll(ctx, "test: a bead after the merge"); err != nil {
					t.Fatalf("commit: %v", err)
				}
			}

			var pushErr error
			logged := captureRouteLog(t, func() { pushErr = store.Push(ctx) })
			if !strings.Contains(logged, "dolt push route: SQL") {
				t.Fatalf("the push did not take the SQL route; route log:\n%s", logged)
			}
			uh := requireRefused(t, "the plain push after the squash was published again", pushErr)
			if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != squashed {
				t.Errorf("refusal = %+v, want merge %s over origin/main as fetched, at %s", uh, merge, squashed)
			}
			if got := remoteTip(ctx, t, squasher); got != squashed {
				t.Fatalf("the refused push moved the remote %s -> %s", squashed, got)
			}
		})
	}
}

// bd federation sync's push leg is a push too: a clone holding the merge,
// whose incoming check passes because the remote's squash is already in its
// history, must not publish it. The refusal is the sync's PushError.
func TestFederationSyncRefusesToPushAnUnrelatedMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, remoteURL := newUnrelatedHistoryStore(ctx, t)
	squasher, squashed := squashRemote(ctx, t, store, remoteURL)
	merge := mergeUnrelatedThePreFixWay(ctx, t, store)

	result, err := store.Sync(ctx, "origin", "")
	if err != nil {
		t.Fatalf("sync = %v; its merge leg has nothing to merge and must pass", err)
	}
	uh := requireRefused(t, "the federation sync's push", result.PushError)
	if uh.Merge == nil || uh.Merge.Hash != merge || uh.RemoteHead != squashed || result.Pushed {
		t.Errorf("sync result = %+v, refusal %+v; want merge %s refused over origin/main at %s, nothing pushed", result, uh, merge, squashed)
	}
	if got := remoteTip(ctx, t, squasher); got != squashed {
		t.Fatalf("the refused push moved the remote %s -> %s", squashed, got)
	}
}
