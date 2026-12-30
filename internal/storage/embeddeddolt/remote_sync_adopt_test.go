//go:build cgo

package embeddeddolt_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestEmbeddedOpenForRemoteSync_AdoptsMigratedRemote is the embedded half of
// gastownhall/beads#8974. A clone that upgraded bd before pulling ran
// `bd dolt pull`, whose open read the clone's cached remote-tracking ref: that
// ref predated the migrator's push, so the clone looked level with its remote,
// the smart gate took it for a first-mover, and with no consent the
// migration-consent refusal failed the open. The pull never ran, so it never
// saw the migration it was run to adopt, and the refusal's own remedy
// (`bd migrate schema`) would have migrated this clone independently.
//
// The pull's adopting open (OpenForRemoteSyncAdopt) now fetches that ref
// before the gate routes, finds the remote already migrated, and
// fast-forwards. Consent is withheld throughout, as for an operator who has
// not consented on this clone: the adoption needs none, because nothing is
// migrated here. The non-adopting remote-sync open (OpenForRemoteSync, for a
// dolt.local-only pull or a pull of another remote) fetches nothing, and
// neither does the adopting open for an origin that is a federation peer with
// stored credentials. When the adopting open's fetch fails (an unreachable
// remote) or is skipped (that peer), it decides from its last fetch and the
// migration-consent check refuses; that refusal says the fetch failed, or, for
// the peer, that it was skipped and which fetch works instead.
func TestEmbeddedOpenForRemoteSync_AdoptsMigratedRemote(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	ctx := t.Context()
	t.Setenv(schema.SmartGateEnv, "1")
	t.Setenv(schema.AllowRemoteMigrateEnv, "")
	t.Setenv(schema.AllowMigrateEnv, "")
	schema.SetForceAllowRemoteMigrate(false)
	schema.SetLocalMigrateConsent(false)
	t.Cleanup(func() { schema.SetLocalMigrateConsent(true) })

	latest := schema.LatestVersion()
	const database = "testdb"
	remoteDir := filepath.Join(t.TempDir(), "remote")
	if err := os.MkdirAll(remoteDir, 0o700); err != nil {
		t.Fatalf("create remote dir: %v", err)
	}
	remoteURL := "file://" + remoteDir

	// --- the migrator publishes C0, one migration below latest. ---
	migratorBeads := filepath.Join(t.TempDir(), "migrator", ".beads")
	migratorData := filepath.Join(migratorBeads, "embeddeddolt")
	created, err := embeddeddolt.Open(ctx, migratorBeads, database, "main")
	if err != nil {
		t.Fatalf("Open (create migrator): %v", err)
	}
	closeEmbeddedDoltStore(t, created)
	var latestHash string
	withRawConn(t, migratorData, database, func(conn *sql.Conn) {
		if err := conn.QueryRowContext(ctx,
			"SELECT content_hash FROM schema_migrations WHERE version = ?", latest).Scan(&latestHash); err != nil {
			t.Fatalf("read latest content_hash: %v", err)
		}
		mustExecOn(t, ctx, conn, "DELETE FROM schema_migrations WHERE version = ?", latest)
		mustExecOn(t, ctx, conn, "CALL DOLT_ADD('-A')")
		mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('--allow-empty', '-m', 'test: one migration below latest (C0)')")
		mustExecOn(t, ctx, conn, "CALL DOLT_REMOTE('add', 'origin', ?)", remoteURL)
		mustExecOn(t, ctx, conn, "CALL DOLT_PUSH('origin', 'main')")
	})

	// --- the clone is taken before the migration. ---
	cloneBeads := filepath.Join(t.TempDir(), "clone", ".beads")
	cloneData := filepath.Join(cloneBeads, "embeddeddolt")
	if err := os.MkdirAll(cloneData, 0o700); err != nil {
		t.Fatalf("create clone data dir: %v", err)
	}
	withRawConn(t, cloneData, "", func(conn *sql.Conn) {
		mustExecOn(t, ctx, conn, "CALL DOLT_CLONE(?, ?)", remoteURL, database)
	})

	// --- the migrator migrates to latest (C1) and pushes. ---
	var remoteHead string
	withRawConn(t, migratorData, database, func(conn *sql.Conn) {
		mustExecOn(t, ctx, conn, "INSERT INTO schema_migrations (version, content_hash) VALUES (?, ?)", latest, latestHash)
		mustExecOn(t, ctx, conn, "CALL DOLT_ADD('-A')")
		mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-m', 'test: migrate to latest (C1)')")
		mustExecOn(t, ctx, conn, "CALL DOLT_PUSH('origin', 'main')")
		if err := conn.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = 'main'").Scan(&remoteHead); err != nil {
			t.Fatalf("read migrator head: %v", err)
		}
	})

	cloneState := func() (version int, head string, ahead, behind int) {
		withRawConn(t, cloneData, database, func(conn *sql.Conn) {
			if err := conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
				t.Fatalf("read clone version: %v", err)
			}
			if err := conn.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = 'main'").Scan(&head); err != nil {
				t.Fatalf("read clone head: %v", err)
			}
			if err := conn.QueryRowContext(ctx, `
				SELECT
					(SELECT COUNT(*) FROM dolt_log WHERE commit_hash NOT IN
						(SELECT commit_hash FROM dolt_log AS OF 'remotes/origin/main')),
					(SELECT COUNT(*) FROM dolt_log AS OF 'remotes/origin/main' WHERE commit_hash NOT IN
						(SELECT commit_hash FROM dolt_log))
			`).Scan(&ahead, &behind); err != nil {
				t.Fatalf("measure clone ahead/behind: %v", err)
			}
		})
		return version, head, ahead, behind
	}

	// Fixture: the clone has not fetched the migration. Its cached ref is
	// level with its own HEAD, which is what made it look like a first-mover.
	if v, _, ahead, behind := cloneState(); v != latest-1 || ahead != 0 || behind != 0 {
		t.Fatalf("fixture: clone at v%d, ahead %d, behind %d against its cached ref; want v%d, level", v, ahead, behind, latest-1)
	}

	// consentRefusal asserts err is the migration-consent refusal, and what it
	// reports about this open's fetch: nothing (fetch ""), a failed fetch
	// ("failed"), or a fetch skipped because origin is a federation peer with
	// stored credentials ("skipped"). Only the adopting open fetches, so only
	// its refusal may report either.
	consentRefusal := func(stage string, err error, fetch string) {
		t.Helper()
		var consentErr *schema.MigrateConsentError
		if !errors.As(err, &consentErr) {
			t.Fatalf("%s: want the migration-consent refusal, got %v", stage, err)
		}
		msg := consentErr.UserMessage()
		switch fetch {
		case "":
			if consentErr.RefreshError != "" || consentErr.RefreshSkippedPeer != "" {
				t.Fatalf("%s: the refusal reports a fetch, but this open does not fetch: %q (skipped peer %q)",
					stage, consentErr.RefreshError, consentErr.RefreshSkippedPeer)
			}
		case "failed":
			if !strings.HasPrefix(consentErr.RefreshError, "could not fetch origin: ") || consentErr.RefreshSkippedPeer != "" {
				t.Errorf("%s: RefreshError = %q, RefreshSkippedPeer = %q; want the failed fetch of origin and no skip",
					stage, consentErr.RefreshError, consentErr.RefreshSkippedPeer)
			}
			if !strings.Contains(msg, "Note: this pull could not fetch origin") {
				t.Errorf("%s: the refusal does not say the fetch failed:\n%s", stage, msg)
			}
		case "skipped":
			// The next pull's open skips the fetch the same way, so the
			// refusal names the fetch that works instead of asking for this
			// one to be fixed.
			if !strings.HasPrefix(consentErr.RefreshError, "did not fetch origin: origin is a federation peer with stored credentials") || consentErr.RefreshSkippedPeer != "origin" {
				t.Errorf("%s: RefreshError = %q, RefreshSkippedPeer = %q; want the skipped fetch of origin",
					stage, consentErr.RefreshError, consentErr.RefreshSkippedPeer)
			}
			for _, want := range []string{"Note: this pull did not fetch origin", "`bd federation status --peer origin`"} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s: the refusal does not say %q:\n%s", stage, want, msg)
				}
			}
			if strings.Contains(msg, "fix the fetch") {
				t.Errorf("%s: the refusal asks for the skipped fetch to be fixed:\n%s", stage, msg)
			}
		default:
			t.Fatalf("consentRefusal: unknown fetch %q", fetch)
		}
	}

	// An ordinary open still refuses without consent and moves nothing.
	if s, err := embeddeddolt.Open(ctx, cloneBeads, database, "main"); err == nil {
		closeEmbeddedDoltStore(t, s)
		t.Fatal("an ordinary open of an unconsented, level-looking clone must refuse")
	} else {
		consentRefusal("ordinary open", err, "")
	}
	if v, _, _, _ := cloneState(); v != latest-1 {
		t.Fatalf("the refused ordinary open migrated the clone to v%d", v)
	}

	cachedRef := func() (ref string) {
		withRawConn(t, cloneData, database, func(conn *sql.Conn) {
			err := conn.QueryRowContext(ctx,
				"SELECT hash FROM dolt_remote_branches WHERE name = 'remotes/origin/main'").Scan(&ref)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("read cached remote ref: %v", err)
			}
		})
		return ref
	}
	staleRef := cachedRef()
	if staleRef == remoteHead {
		t.Fatalf("fixture: the clone's cached ref already shows the migration")
	}

	// A remote-sync open that may not adopt — a dolt.local-only pull, or a
	// pull of another remote (OpenForRemoteSync) — neither fetches nor
	// adopts: it refuses as it did before gastownhall/beads#8974.
	if s, err := embeddeddolt.OpenForRemoteSync(ctx, cloneBeads, database, "main"); err == nil {
		closeEmbeddedDoltStore(t, s)
		t.Fatal("a non-adopting remote-sync open of a level-looking clone must refuse")
	} else {
		consentRefusal("non-adopting remote-sync open", err, "")
	}
	if v, _, _, _ := cloneState(); v != latest-1 {
		t.Fatalf("the non-adopting remote-sync open moved the clone to v%d", v)
	}
	if got := cachedRef(); got != staleRef {
		t.Fatalf("the non-adopting remote-sync open fetched (cached ref %q -> %q)", staleRef, got)
	}

	// An unreachable remote: the adopting open's fetch fails, so it decides
	// from its last fetch, which still looks level. The gate passes it as a
	// first-mover, the migration-consent check refuses, and that refusal is
	// all the operator sees, so it says the fetch failed. Nothing moves.
	if err := os.Rename(remoteDir, remoteDir+".gone"); err != nil {
		t.Fatalf("take the remote away: %v", err)
	}
	unreachableStore, unreachableErr := embeddeddolt.OpenForRemoteSyncAdopt(ctx, cloneBeads, database, "main")
	if err := os.Rename(remoteDir+".gone", remoteDir); err != nil {
		t.Fatalf("restore the remote: %v", err)
	}
	if unreachableErr == nil {
		closeEmbeddedDoltStore(t, unreachableStore)
		t.Fatal("the adopting open of an unreachable remote adopted or migrated")
	}
	consentRefusal("adopting open, remote unreachable", unreachableErr, "failed")
	if v, _, _, _ := cloneState(); v != latest-1 {
		t.Fatalf("the adopting open of an unreachable remote moved the clone to v%d", v)
	}
	if got := cachedRef(); got != staleRef {
		t.Fatalf("the adopting open of an unreachable remote changed the cached ref (%q -> %q)", staleRef, got)
	}

	// An origin that is also a federation peer with stored credentials is
	// not fetched by the adopting open: the pull authenticates it with the
	// stored pair, which this half-open store cannot resolve, and fetching
	// with the environment's pair instead would send it to a remote whose
	// peer row stores its own. The open falls back to its last fetch. (The
	// peer row is left uncommitted, so the fast-forward could not run here
	// either way; what shows the guard is that nothing was fetched.)
	withRawConn(t, cloneData, database, func(conn *sql.Conn) {
		mustExecOn(t, ctx, conn,
			"INSERT INTO federation_peers (name, remote_url, username) VALUES ('origin', ?, 'peer-user')", remoteURL)
	})
	if s, err := embeddeddolt.OpenForRemoteSyncAdopt(ctx, cloneBeads, database, "main"); err == nil {
		closeEmbeddedDoltStore(t, s)
		t.Fatal("the adopting open fetched a peer-backed origin with the environment's credentials and adopted it")
	} else {
		// The last fetch's verdict, and the refusal says the fetch was skipped.
		consentRefusal("adopting open of a peer-backed origin", err, "skipped")
	}
	if got := cachedRef(); got != staleRef {
		t.Fatalf("the adopting open fetched a peer-backed origin (cached ref %q -> %q)", staleRef, got)
	}
	withRawConn(t, cloneData, database, func(conn *sql.Conn) {
		mustExecOn(t, ctx, conn, "DELETE FROM federation_peers WHERE name = 'origin'")
	})

	// `bd dolt pull`'s adopting open adopts the migration.
	var store *embeddeddolt.EmbeddedDoltStore
	stderr := captureStderr(t, func() {
		store, err = embeddeddolt.OpenForRemoteSyncAdopt(ctx, cloneBeads, database, "main")
	})
	if err != nil {
		t.Fatalf("the pull's open must adopt a migrated remote it can fast-forward to, got %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "fast-forwarded to remote's migrated schema") {
		t.Errorf("the pull's open did not report the fast-forward:\n%s", stderr)
	}
	if strings.Contains(stderr, "auto-applying") {
		t.Errorf("the pull's open announced an in-place migration:\n%s", stderr)
	}
	if err := store.Pull(ctx); err != nil {
		t.Errorf("Pull after the adopting open: %v", err)
	}
	closeEmbeddedDoltStore(t, store)

	// Adopted, not migrated: HEAD is the migrator's commit, not one of its own.
	v, head, ahead, behind := cloneState()
	if v != latest || head != remoteHead || ahead != 0 || behind != 0 {
		t.Fatalf("after the pull: v%d, head %s, ahead %d, behind %d; want v%d at the migrator's head %s, level",
			v, head, ahead, behind, latest, remoteHead)
	}
}
