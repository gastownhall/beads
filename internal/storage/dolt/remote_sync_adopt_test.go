package dolt

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// captureNewStderr runs fn with os.Stderr redirected and returns what it
// wrote: the gate prints its fast-forward notice there.
func captureNewStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	saved := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	func() {
		defer func() {
			os.Stderr = saved
			_ = w.Close()
		}()
		fn()
	}()
	return <-done
}

// TestDoltNew_RemoteSyncOpenAdoptsMigratedRemote_RealDolt reproduces
// gastownhall/beads#8974 against a real Dolt server: a server-mode clone that
// upgraded bd before pulling could not adopt a remote another clone had
// already migrated. `bd dolt pull` opens its store with Config.RemoteSyncOpen,
// and that open ran the shared-store migrate gate against the clone's cached
// remote-tracking ref, which the pull had not refreshed yet: the clone looked
// level with the remote, the gate refused, and the pull never ran. Fetching
// the ref by hand did not help either, because a shared store refused the
// fast-forward the pull asks for, and the refusal named `bd bootstrap`, which
// fails on a shared server with "database exists".
//
// The fixture is the report's, inside one test Dolt server: "source"
// publishes commit C0 one migration below latest to a file:// remote, and
// genuine server-side clones of it are taken at C0. Source then migrates to
// latest (C1) and pushes. The stores are opened through New with no BeadsDir,
// so sharedServerDatabase treats them as shared, as it does every server bd
// did not start for that workspace.
//
// Each clone covers one state the fix must, or must not, change:
//
//   - stale: never fetches, the report's clone. Before the migration the
//     pull's open refuses and migrates nothing (a pull is not consent to
//     migrate in place). After it, an open marked RemoteSyncOpen but not
//     RemoteSyncAdopt (a dolt.local-only pull, or a pull of another remote)
//     still refuses and fetches nothing; the pull's adopting open fetches and
//     fast-forwards to C1, and the pull itself then runs.
//   - fetched: fetches C1 by hand, so its ordinary open reaches the gate's
//     fast-forward arm: it must refuse with adopt-ff and move nothing, as must
//     the remote-sync open without RemoteSyncAdopt. This is what pins the
//     pull-only scope of the shared-store fast-forward.
//   - diverged: has a commit of its own. The pull's open refuses (a merge is
//     not an adoption) and moves nothing.
//   - dirty: has an uncommitted change. The pull's open refuses, moves
//     nothing, and leaves the change in place.
func TestDoltNew_RemoteSyncOpenAdoptsMigratedRemote_RealDolt(t *testing.T) {
	skipIfNoDolt(t)
	t.Setenv(schema.SmartGateEnv, "1")
	t.Setenv(schema.AllowRemoteMigrateEnv, "0")

	ctx, cancel := testContext(t)
	defer cancel()

	latest := schema.LatestVersion()
	if latest-1 < schema.LastNonDeterministicMigration {
		t.Skipf("latest=%d too close to the convergence floor to build the fixture", latest)
	}
	pBehind := latest - 1

	tmpDir := t.TempDir()
	sourceDB := uniqueTestDBName(t)
	source, err := New(ctx, &Config{
		Path:            tmpDir,
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
		Database:        sourceDB,
		CreateIfMissing: true,
		MaxOpenConns:    1,
	})
	if err != nil {
		t.Fatalf("New (source): %v", err)
	}
	sdb := source.db
	var cloneDBs []string
	defer func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 5*testTimeout)
		defer dropCancel()
		for _, name := range append(cloneDBs, sourceDB) {
			_, _ = sdb.ExecContext(dropCtx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name))
		}
		source.Close()
	}()

	mustExec := func(stage string, db *sql.DB, q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
	}
	version := func(db *sql.DB) int {
		t.Helper()
		var v int
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v); err != nil {
			t.Fatalf("read schema version: %v", err)
		}
		return v
	}
	head := func(db *sql.DB) string {
		t.Helper()
		var h string
		if err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = 'main'").Scan(&h); err != nil {
			t.Fatalf("read main head: %v", err)
		}
		return h
	}
	// cachedRef is the clone's remote-tracking ref for origin/main, "" when it
	// has none. Only a fetch moves it, so it shows whether an open fetched.
	cachedRef := func(db *sql.DB) string {
		t.Helper()
		var h string
		err := db.QueryRowContext(ctx,
			"SELECT hash FROM dolt_remote_branches WHERE name = 'remotes/origin/main'").Scan(&h)
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		if err != nil {
			t.Fatalf("read cached remote ref: %v", err)
		}
		return h
	}
	dirtyTables := func(db *sql.DB) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status").Scan(&n); err != nil {
			t.Fatalf("read dolt_status: %v", err)
		}
		return n
	}
	// open is how the CLI opens a server-mode store for a command:
	// RemoteSyncOpen and RemoteSyncAdopt are what cmd/bd sets for
	// `bd dolt pull` (isRemoteSyncCommand, remoteSyncAdopts).
	open := func(database string, remoteSync, adopt bool) (*DoltStore, string, error) {
		var store *DoltStore
		var openErr error
		stderr := captureNewStderr(t, func() {
			store, openErr = New(ctx, &Config{
				Path:            tmpDir,
				CommitterName:   "test",
				CommitterEmail:  "test@example.com",
				Database:        database,
				RemoteSyncOpen:  remoteSync,
				RemoteSyncAdopt: adopt,
			})
		})
		return store, stderr, openErr
	}
	wantRefusal := func(stage string, err error, decision, reason string) *schema.RemoteMigrateGateError {
		t.Helper()
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("%s: want a remote-migrate gate refusal, got %v", stage, err)
		}
		if gateErr.Decision != decision || gateErr.FallbackReason != reason {
			t.Fatalf("%s: Decision = %q, FallbackReason = %q; want %q, %q",
				stage, gateErr.Decision, gateErr.FallbackReason, decision, reason)
		}
		if !gateErr.Shared {
			t.Fatalf("%s: the refusal is not marked Shared; the fixture no longer exercises the shared gate", stage)
		}
		return gateErr
	}
	// unmoved asserts an open left the clone exactly where it was: HEAD,
	// schema version and working set.
	unmoved := func(stage string, db *sql.DB, wantHead string, wantDirty int) {
		t.Helper()
		if got := head(db); got != wantHead {
			t.Fatalf("%s: HEAD moved from %s to %s", stage, wantHead, got)
		}
		if got := version(db); got != pBehind {
			t.Fatalf("%s: schema version = %d, want %d (nothing migrated)", stage, got, pBehind)
		}
		if got := dirtyTables(db); got != wantDirty {
			t.Fatalf("%s: %d dirty tables, want %d (working set untouched)", stage, got, wantDirty)
		}
	}

	remoteURL := "file://" + filepath.Join(tmpDir, "migrated-remote")

	var latestHash string
	if err := sdb.QueryRowContext(ctx,
		"SELECT content_hash FROM schema_migrations WHERE version = ?", latest).Scan(&latestHash); err != nil {
		t.Fatalf("read latest content_hash: %v", err)
	}

	// --- source publishes C0, one migration below latest. ---
	mustExec("regress to pBehind", sdb, "DELETE FROM schema_migrations WHERE version = ?", latest)
	mustExec("stage C0", sdb, "CALL DOLT_ADD('-A')")
	mustExec("commit C0", sdb, "CALL DOLT_COMMIT('--allow-empty', '-m', 'test: one migration below latest (C0)')")
	mustExec("add remote", sdb, "CALL DOLT_REMOTE('add', 'origin', ?)", remoteURL)
	mustExec("push C0", sdb, "CALL DOLT_PUSH('origin', 'main')")

	// --- clones taken before the migration. ---
	clone := func(stage string) (string, *sql.DB) {
		t.Helper()
		name := uniqueTestDBName(t)
		cloneDBs = append(cloneDBs, name)
		mustExec("clone "+stage, sdb, "CALL DOLT_CLONE(?, ?)", remoteURL, name)
		conn, err := sql.Open("mysql", doltutil.ServerDSN{
			Host: "127.0.0.1", Port: testServerPort, User: "root", Database: name,
		}.String())
		if err != nil {
			t.Fatalf("open %s: %v", stage, err)
		}
		conn.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = conn.Close() })
		return name, conn
	}
	staleDB, stale := clone("stale")
	fetchedDB, fetched := clone("fetched")
	divergedDB, diverged := clone("diverged")
	dirtyDB, dirty := clone("dirty")

	// --- remote not migrated yet: the pull is not consent to migrate. ---
	{
		before := head(stale)
		store, stderr, err := open(staleDB, true, true)
		if err == nil {
			store.Close()
			t.Fatalf("the pull's open of a clone level with an unmigrated remote must still refuse on a shared store")
		}
		wantRefusal("unmigrated remote, pull's open", err, "", "shared-store")
		unmoved("unmigrated remote, pull's open", stale, before, 0)
		if strings.Contains(stderr, "auto-applying") || strings.Contains(stderr, "fast-forwarded") {
			t.Fatalf("unmigrated remote: the pull's open announced a migration:\n%s", stderr)
		}
	}

	// --- source migrates to latest (C1, a child of C0) and pushes. ---
	mustExec("re-add latest row", sdb, "INSERT INTO schema_migrations (version, content_hash) VALUES (?, ?)", latest, latestHash)
	mustExec("stage C1", sdb, "CALL DOLT_ADD('-A')")
	mustExec("commit C1", sdb, "CALL DOLT_COMMIT('-m', 'test: migrate to latest (C1)')")
	mustExec("push C1", sdb, "CALL DOLT_PUSH('origin', 'main')")
	remoteHead := head(sdb)

	// --- fetched: its ordinary open reaches the fast-forward arm and must
	// still refuse. ---
	mustExec("fetch C1 by hand", fetched, "CALL DOLT_FETCH('origin')")
	if cachedRef(fetched) != remoteHead {
		t.Fatalf("fixture: the fetched clone's cached ref does not show the migration")
	}
	{
		before := head(fetched)
		store, _, err := open(fetchedDB, false, false)
		if err == nil {
			store.Close()
			t.Fatalf("an ordinary open of a shared store must not fast-forward on its own (#5920)")
		}
		gateErr := wantRefusal("fetched clone, ordinary open", err, "adopt-ff", "")
		if !gateErr.PullFastForwards || !gateErr.AdoptsByPull() {
			t.Errorf("fetched clone, ordinary open: PullFastForwards = %v, AdoptsByPull = %v; the pull adopts this remote",
				gateErr.PullFastForwards, gateErr.AdoptsByPull())
		}
		unmoved("fetched clone, ordinary open", fetched, before, 0)
	}

	// --- a remote-sync open without RemoteSyncAdopt (a dolt.local-only pull,
	// or a pull of another remote) neither fetches nor fast-forwards. ---
	{
		before := head(fetched)
		store, _, err := open(fetchedDB, true, false)
		if err == nil {
			store.Close()
			t.Fatalf("a remote-sync open without RemoteSyncAdopt must not fast-forward a shared store")
		}
		wantRefusal("fetched clone, remote-sync open without adopt", err, "adopt-ff", "")
		unmoved("fetched clone, remote-sync open without adopt", fetched, before, 0)
	}
	{
		before, ref := head(stale), cachedRef(stale)
		if ref == remoteHead {
			t.Fatalf("fixture: the stale clone already fetched the migration")
		}
		store, _, err := open(staleDB, true, false)
		if err == nil {
			store.Close()
			t.Fatalf("a remote-sync open without RemoteSyncAdopt must still refuse a stale clone")
		}
		wantRefusal("stale clone, remote-sync open without adopt", err, "", "shared-store")
		unmoved("stale clone, remote-sync open without adopt", stale, before, 0)
		if got := cachedRef(stale); got != ref {
			t.Fatalf("stale clone, remote-sync open without adopt: the open fetched (cached ref %q -> %q)", ref, got)
		}
	}

	// --- the pull's open adopts the migration by fast-forward, from a stale
	// ref (it fetches first) and from a fresh one. ---
	for _, c := range []struct {
		stage    string
		database string
		db       *sql.DB
	}{
		{stage: "stale clone", database: staleDB, db: stale},
		{stage: "fetched clone", database: fetchedDB, db: fetched},
	} {
		store, stderr, err := open(c.database, true, true)
		if err != nil {
			t.Fatalf("%s: the pull's open must adopt a migrated remote it can fast-forward to, got %v\nstderr:\n%s", c.stage, err, stderr)
		}
		if got := version(c.db); got != latest {
			t.Errorf("%s: schema version after the pull's open = %d, want %d (adopted from the remote)", c.stage, got, latest)
		}
		ahead, behind, err := versioncontrolops.LocalAheadBehind(ctx, c.db, "remotes/origin/main")
		if err != nil {
			t.Fatalf("%s: LocalAheadBehind: %v", c.stage, err)
		}
		if ahead != 0 || behind != 0 || head(c.db) != remoteHead {
			t.Errorf("%s: after the pull's open ahead=%d behind=%d head=%s, want 0/0 at the remote's head %s",
				c.stage, ahead, behind, head(c.db), remoteHead)
		}
		for _, want := range []string{"fast-forwarded to remote's migrated schema", "co-resident"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("%s: the pull's open stderr is missing %q:\n%s", c.stage, want, stderr)
			}
		}
		// The rest of `bd dolt pull`: the pull itself, now a no-op.
		if err := store.Pull(ctx); err != nil {
			t.Errorf("%s: Pull after the adopting open: %v", c.stage, err)
		}
		store.Close()
	}

	// --- a clone with a commit of its own is not adopted: that would merge. ---
	{
		mustExec("diverged local edit", diverged, "REPLACE INTO config (`key`, value) VALUES ('local-marker', 'L1')")
		mustExec("diverged local commit", diverged, "CALL DOLT_COMMIT('-Am', 'test: local-only commit')")
		before := head(diverged)
		store, _, err := open(divergedDB, true, true)
		if err == nil {
			store.Close()
			t.Fatalf("the pull's open of a clone with a commit of its own must refuse rather than merge into the migrated history")
		}
		wantRefusal("diverged clone, pull's open", err, "adopt", "")
		unmoved("diverged clone, pull's open", diverged, before, 0)
	}

	// --- a clone with uncommitted changes is not adopted either: the
	// fast-forward would have to carry or discard them. ---
	{
		mustExec("dirty local edit", dirty, "REPLACE INTO config (`key`, value) VALUES ('uncommitted-marker', 'U1')")
		before, wantDirty := head(dirty), dirtyTables(dirty)
		if wantDirty == 0 {
			t.Fatalf("fixture: the dirty clone's working set is clean")
		}
		store, _, err := open(dirtyDB, true, true)
		if err == nil {
			store.Close()
			t.Fatalf("the pull's open of a clone with uncommitted changes must refuse rather than fast-forward over them")
		}
		wantRefusal("dirty clone, pull's open", err, "adopt", "")
		unmoved("dirty clone, pull's open", dirty, before, wantDirty)
		var marker string
		if err := dirty.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = 'uncommitted-marker'").Scan(&marker); err != nil || marker != "U1" {
			t.Fatalf("dirty clone: the uncommitted change is gone (value %q, err %v)", marker, err)
		}
	}
}
