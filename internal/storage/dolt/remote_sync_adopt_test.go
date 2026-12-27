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
// The fixture is the report's, inside one test Dolt server: "source" publishes
// commit C0 one migration below latest to a file:// remote, two genuine
// server-side clones of it are taken at C0 ("adopter" and "diverged"), and
// source then migrates to latest (C1) and pushes. Neither clone fetches. The
// stores are opened through New with no BeadsDir, so sharedServerDatabase
// treats them as shared, as it does every server bd did not start for that
// workspace.
//
// It walks the states the fix must and must not change:
//
//   - remote not yet migrated: the pull's open still refuses, and migrates
//     nothing (the pull is not consent to migrate in place);
//   - remote migrated, ordinary writable open: still refused (#5920 stands);
//   - remote migrated, the pull's open: fetches, fast-forwards to C1 (schema
//     at latest, HEAD equal to origin/main), and the pull itself then runs;
//   - remote migrated, clone with a commit of its own: the pull's open refuses
//     (a merge is not an adoption) and moves nothing.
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
	openConn := func(database string) *sql.DB {
		t.Helper()
		conn, err := sql.Open("mysql", doltutil.ServerDSN{
			Host: "127.0.0.1", Port: testServerPort, User: "root", Database: database,
		}.String())
		if err != nil {
			t.Fatalf("open %s: %v", database, err)
		}
		conn.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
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
	// open is how the CLI opens a server-mode store: RemoteSyncOpen is what
	// cmd/bd sets for `bd dolt pull` (isRemoteSyncCommand).
	open := func(database string, remoteSync bool) (*DoltStore, string, error) {
		var store *DoltStore
		var openErr error
		stderr := captureNewStderr(t, func() {
			store, openErr = New(ctx, &Config{
				Path:           tmpDir,
				CommitterName:  "test",
				CommitterEmail: "test@example.com",
				Database:       database,
				RemoteSyncOpen: remoteSync,
			})
		})
		return store, stderr, openErr
	}
	wantRefusal := func(stage string, err error, decision, reason string) {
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

	// --- two clones taken before the migration. ---
	adopterDB, divergedDB := uniqueTestDBName(t), uniqueTestDBName(t)
	cloneDBs = append(cloneDBs, adopterDB, divergedDB)
	mustExec("clone adopter", sdb, "CALL DOLT_CLONE(?, ?)", remoteURL, adopterDB)
	mustExec("clone diverged", sdb, "CALL DOLT_CLONE(?, ?)", remoteURL, divergedDB)
	adopter, diverged := openConn(adopterDB), openConn(divergedDB)

	// --- remote not migrated yet: the pull is not consent to migrate. ---
	{
		before := head(adopter)
		store, stderr, err := open(adopterDB, true)
		if err == nil {
			store.Close()
			t.Fatalf("the pull's open of a clone level with an unmigrated remote must still refuse on a shared store")
		}
		wantRefusal("unmigrated remote, pull's open", err, "", "shared-store")
		if got := version(adopter); got != pBehind {
			t.Fatalf("unmigrated remote: schema version = %d after the pull's open, want %d (nothing migrated)", got, pBehind)
		}
		if got := head(adopter); got != before {
			t.Fatalf("unmigrated remote: HEAD moved from %s to %s", before, got)
		}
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

	// The adopter's cached ref still shows C0: nothing on it has fetched since.
	var cached string
	if err := adopter.QueryRowContext(ctx,
		"SELECT hash FROM dolt_remote_branches WHERE name = 'remotes/origin/main'").Scan(&cached); err != nil {
		t.Fatalf("read the adopter's cached ref: %v", err)
	}
	if cached == remoteHead {
		t.Fatalf("fixture: the adopter's cached ref already shows the migration; the report's clone had not fetched")
	}

	// --- an ordinary writable open still refuses: #5920 stands off the pull. ---
	{
		before := head(adopter)
		store, _, err := open(adopterDB, false)
		if err == nil {
			store.Close()
			t.Fatalf("an ordinary open of a shared store must not adopt or migrate on its own")
		}
		if !schema.IsRemoteMigrateGateError(err) {
			t.Fatalf("ordinary open: want the gate refusal, got %v", err)
		}
		if got := head(adopter); got != before || version(adopter) != pBehind {
			t.Fatalf("ordinary open moved the clone: HEAD %s -> %s, version %d", before, got, version(adopter))
		}
	}

	// --- the pull's open adopts the migration by fast-forward. ---
	{
		store, stderr, err := open(adopterDB, true)
		if err != nil {
			t.Fatalf("the pull's open of a clone the migrated remote can fast-forward must adopt it, got %v\nstderr:\n%s", err, stderr)
		}
		if got := version(adopter); got != latest {
			t.Errorf("schema version after the pull's open = %d, want %d (adopted from the remote)", got, latest)
		}
		ahead, behind, err := versioncontrolops.LocalAheadBehind(ctx, adopter, "remotes/origin/main")
		if err != nil {
			t.Fatalf("LocalAheadBehind: %v", err)
		}
		if ahead != 0 || behind != 0 || head(adopter) != remoteHead {
			t.Errorf("after the pull's open: ahead=%d behind=%d head=%s, want 0/0 at the remote's head %s",
				ahead, behind, head(adopter), remoteHead)
		}
		for _, want := range []string{"fast-forwarded to remote's migrated schema", "co-resident"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("the pull's open stderr is missing %q:\n%s", want, stderr)
			}
		}
		// The rest of `bd dolt pull`: the pull itself, now a no-op.
		if err := store.Pull(ctx); err != nil {
			t.Errorf("Pull after the adopting open: %v", err)
		}
		store.Close()
	}

	// --- a clone with a commit of its own is not adopted: that would merge. ---
	{
		mustExec("diverged local edit", diverged, "REPLACE INTO config (`key`, value) VALUES ('local-marker', 'L1')")
		mustExec("diverged local commit", diverged, "CALL DOLT_COMMIT('-Am', 'test: local-only commit')")
		before := head(diverged)
		store, _, err := open(divergedDB, true)
		if err == nil {
			store.Close()
			t.Fatalf("the pull's open of a clone with a commit of its own must refuse rather than merge into the migrated history")
		}
		wantRefusal("diverged clone, pull's open", err, "adopt", "")
		if got := head(diverged); got != before || version(diverged) != pBehind {
			t.Fatalf("diverged clone moved: HEAD %s -> %s, version %d", before, got, version(diverged))
		}
	}
}
