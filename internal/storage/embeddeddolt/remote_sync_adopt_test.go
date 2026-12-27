//go:build cgo

package embeddeddolt_test

import (
	"database/sql"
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
// The pull's open now fetches that ref before the gate routes, finds the
// remote already migrated, and fast-forwards. Consent is withheld throughout,
// as for an operator who has not consented on this clone: the adoption needs
// none, because nothing is migrated here.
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

	// An ordinary open still refuses without consent and moves nothing.
	if s, err := embeddeddolt.Open(ctx, cloneBeads, database, "main"); err == nil {
		closeEmbeddedDoltStore(t, s)
		t.Fatal("an ordinary open of an unconsented, level-looking clone must refuse")
	} else if !schema.IsMigrateConsentError(err) {
		t.Fatalf("ordinary open: want the migration-consent refusal, got %v", err)
	}
	if v, _, _, _ := cloneState(); v != latest-1 {
		t.Fatalf("the refused ordinary open migrated the clone to v%d", v)
	}

	// `bd dolt pull`'s open adopts the migration.
	var store *embeddeddolt.EmbeddedDoltStore
	stderr := captureStderr(t, func() {
		store, err = embeddeddolt.OpenForRemoteSync(ctx, cloneBeads, database, "main")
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
