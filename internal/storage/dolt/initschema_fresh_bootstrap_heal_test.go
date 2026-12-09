package dolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestFreshBootstrapHealSelfHealsAfterMidPassFailure is the server-mode
// (internal/storage/dolt) regression test for gastownhall/beads#5012,
// porting the proxied/uow path's
// TestNewExternalDoltServerUOWProvider_FreshInitSelfHealsAfterMidPassFailure
// (merged #5042) to initSchemaOnDBWithRetryAndGateOwnership.
//
// The shape of the failure: New's openServerConnection proves this open
// created the fresh target database (bare CREATE DATABASE succeeds), but the
// first migration attempt dies mid-pass — simulated here by a per-step fault
// hook that dirties a table right after migration 0001 commits and then
// fails with a retryable error, the same shape as a session dying between a
// step's SQL and its per-step Dolt commit. The outer retry
// (initSchemaOnDBWithRetryAndGateOwnership) re-runs MigrateUpWithLock; its
// #4566 dirty-table guard would normally treat that leftover debris as
// pre-existing dirty user data and fail the open permanently — unless the
// fresh-bootstrap ownership signal threaded from openServerConnection arms
// schema.WithFreshBootstrapHeal, in which case the guard discards the debris
// and the pass converges.
func TestFreshBootstrapHealSelfHealsAfterMidPassFailure(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)

	tmpDir, err := os.MkdirTemp("", "dolt-fresh-heal-*")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	dbName := uniqueTestDBName(t)

	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 1 || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_freshheal_debris INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		// Message text must land in isRetryableError's substring
		// classification (internal/storage/dolt/store.go matches on
		// err.Error() text, unlike the uow path's mysql-error-code-based
		// isSerializationError) so the outer retry loop re-attempts instead
		// of failing this open permanently on the very first attempt.
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg := &Config{
		Path:            tmpDir,
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
		Database:        dbName,
		MaxOpenConns:    1,
		CreateIfMissing: true, // fresh database: this open must win the create race
	}

	store, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New must converge after a mid-pass transient failure on a database it created, "+
			"not trip the #4566 guard on its own bootstrap debris: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if !fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}

	var debrisCols int
	if err := store.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_name = 'issues' AND column_name = 'bd_freshheal_debris'",
	).Scan(&debrisCols); err != nil {
		t.Fatalf("count debris column: %v", err)
	}
	if debrisCols != 0 {
		t.Fatalf("bootstrap debris column survived the self-heal, count = %d", debrisCols)
	}

	var version int
	if err := store.db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations",
	).Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != schema.LatestVersion() {
		t.Fatalf("schema version = %d, want %d (latest)", version, schema.LatestVersion())
	}

	var dirtyIssues int
	if err := store.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_status WHERE table_name = 'issues'",
	).Scan(&dirtyIssues); err != nil {
		t.Fatalf("count dirty issues rows: %v", err)
	}
	if dirtyIssues != 0 {
		t.Fatalf("issues still dirty in dolt_status after init, count = %d", dirtyIssues)
	}
}

// TestFreshBootstrapHealNotArmedWhenDatabasePreexists is the
// ownership-negative counterpart: an open that did NOT create the database
// (it already existed, so openServerConnection's bare CREATE DATABASE loses
// the race with "database exists") must keep the #4566 guard's refusal and
// must not DOLT_RESET the working set — the dirt it sees could be another
// actor's legitimate uncommitted state, which only the proven creator may
// discard.
//
// It is also the AC-7 regression for gastownhall/beads#8681: this open sets
// CreateIfMissing without InitBootstrapAuthority (a library or `bd
// bootstrap` open), so the observation that arms `bd init` on a pre-created
// database must not arm it.
func TestFreshBootstrapHealNotArmedWhenDatabasePreexists(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)

	if testServerPort == 0 {
		t.Skip("no Dolt test server available")
	}

	dbName := uniqueTestDBName(t)

	// Pre-create the database directly, outside of New(), so this test's own
	// open loses openServerConnection's bare-CREATE ownership race:
	// createdDatabase must come back false, and WithFreshBootstrapHeal must
	// not be armed.
	initDSN := doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: "root"}.String()
	initDB, err := sql.Open("mysql", initDSN)
	if err != nil {
		t.Fatalf("open init connection: %v", err)
	}
	defer initDB.Close()
	if _, err := initDB.ExecContext(context.Background(), "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}

	tmpDir, err := os.MkdirTemp("", "dolt-fresh-heal-negative-*")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 1 || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_freshheal_negative_debris INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := &Config{
		Path:            tmpDir,
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
		Database:        dbName,
		MaxOpenConns:    1,
		CreateIfMissing: true,
	}

	store, err := New(ctx, cfg)
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Fatal("New must not silently heal a database it did not create; expected the #4566 guard's refusal")
	}
	if !strings.Contains(err.Error(), "dirty tables") {
		t.Fatalf("New error = %v, want the #4566 dirty-table guard refusal", err)
	}
	if !fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}
}

// clearMigrateConsentForTest puts this test below the consent gate, the way a
// plain `bd init` process is: TestMain grants package-wide consent because
// most tests exercise the machinery below the gate, so the gate-behavior
// tests (#8681) manage the latch themselves. Also clears the env override.
// The test must not run in parallel: the consent latch, the fault hook and
// the reset observer are all process-global.
func clearMigrateConsentForTest(t *testing.T) {
	t.Helper()
	schema.SetLocalMigrateConsent(false)
	t.Setenv(schema.AllowMigrateEnv, "")
	t.Cleanup(func() { schema.SetLocalMigrateConsent(true) })
}

// openTestServerRootConn returns a root connection to the suite's Dolt test
// server with no database selected, for arranging database state out of band
// (pre-creating the target database, injecting claim markers).
func openTestServerRootConn(t *testing.T) *sql.DB {
	t.Helper()
	if testServerPort == 0 {
		t.Skip("no Dolt test server available")
	}
	db, err := sql.Open("mysql",
		doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: "root"}.String())
	if err != nil {
		t.Fatalf("open root connection: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// initAuthorityConfig is the Config shape `bd init --server` builds for an
// externally pre-created database: CreateIfMissing to tolerate the lost
// create race, InitBootstrapAuthority because this open is init itself.
func initAuthorityConfig(path, dbName string) *Config {
	return &Config{
		Path:                   path,
		CommitterName:          "test",
		CommitterEmail:         "test@example.com",
		Database:               dbName,
		MaxOpenConns:           1,
		CreateIfMissing:        true,
		InitBootstrapAuthority: true,
	}
}

// countColumn reports how many columns named column table carries, so debris
// assertions can prove a discarded column is gone from the schema.
func countColumn(ctx context.Context, t *testing.T, db *sql.DB, table, column string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
		table, column,
	).Scan(&n); err != nil {
		t.Fatalf("count column %s.%s: %v", table, column, err)
	}
	return n
}

// assertConvergedFreshInit pins the postcondition every healing test shares:
// the main cursor is at LatestVersion and the working set is clean.
func assertConvergedFreshInit(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	var version int
	if err := db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations",
	).Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != schema.LatestVersion() {
		t.Fatalf("schema version = %d, want %d (latest)", version, schema.LatestVersion())
	}
	var dirty int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status").Scan(&dirty); err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	if dirty != 0 {
		t.Fatalf("dolt_status rows = %d, want 0 (clean working set)", dirty)
	}
}

// dirtyTableNamesOnServer lists the database's dirty working-set tables, for
// asserting debris survived a refusal untouched.
func dirtyTableNamesOnServer(ctx context.Context, t *testing.T, db *sql.DB, dbName string) []string {
	t.Helper()
	if _, err := db.ExecContext(ctx, "USE `"+dbName+"`"); err != nil {
		t.Fatalf("USE %s: %v", dbName, err)
	}
	rows, err := db.QueryContext(ctx, "SELECT table_name FROM dolt_status")
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan dolt_status row: %v", err)
		}
		names = append(names, name)
	}
	return names
}

// TestInitBootstrapHealArmedForPristinePrecreatedDatabase is #8681 AC-1: the
// operator pre-created the database, `bd init`'s first pass dies after a
// migration step with a retryable error leaving debris, and the SAME init
// completes — no migrate consent anywhere, so only the observed unclaimed
// bootstrap authority can discard the debris. At base this open wedges on the
// consent gate (or, with consent, the #4566 guard) exactly as reported.
func TestInitBootstrapHealArmedForPristinePrecreatedDatabase(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	ctx := context.Background()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}

	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 1 || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_freshheal_debris INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	resets := 0
	restoreResets := schema.SetFreshBootstrapResetObserverForTest(func() { resets++ })
	t.Cleanup(restoreResets)

	openCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	store, err := New(openCtx, initAuthorityConfig(t.TempDir(), dbName))
	if err != nil {
		t.Fatalf("New must converge after a mid-pass transient failure on a pristine pre-created "+
			"database observed as an unclaimed bootstrap, not wedge on its own debris: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if !fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}
	if resets == 0 {
		t.Fatal("no bootstrap reset ran; the debris was not discarded on the retry")
	}
	if got := countColumn(openCtx, t, store.db, "issues", "bd_freshheal_debris"); got != 0 {
		t.Fatalf("bootstrap debris column survived the heal, count = %d", got)
	}
	assertConvergedFreshInit(openCtx, t, store.db)
}

// TestInitBootstrapHealDiscardsDebrisAcrossTwoFailedAttempts is #8681 AC-2's
// convergence half: an init under load loses SEVERAL attempts in a row, each
// leaving its own debris, and the shared budget absorbs every discard — the
// one-shot #5012 authority would have wedged exactly this open. Attempts die
// at versions 1 and 2, each once, on a pre-created database and on one the
// open creates itself.
func TestInitBootstrapHealDiscardsDebrisAcrossTwoFailedAttempts(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	// precreated=true is the observed capability (the operator ran CREATE
	// DATABASE); precreated=false is the CREATE-winner capability, which the
	// budget now also lets take more than one reset in a single open.
	for _, precreate := range []bool{true, false} {
		t.Run(fmt.Sprintf("precreated=%t", precreate), func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			ctx := context.Background()
			if precreate {
				root := openTestServerRootConn(t)
				if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
					t.Fatalf("pre-create database: %v", err)
				}
			}

			failed := map[int]bool{}
			restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
				if failed[version] || (version != 1 && version != 2) {
					return nil
				}
				failed[version] = true
				if _, err := db.ExecContext(ctx,
					fmt.Sprintf("ALTER TABLE issues ADD COLUMN bd_two_attempt_debris_v%d INT", version),
				); err != nil {
					return fmt.Errorf("injecting mid-step debris: %w", err)
				}
				return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
			})
			t.Cleanup(restore)

			resets := 0
			restoreResets := schema.SetFreshBootstrapResetObserverForTest(func() { resets++ })
			t.Cleanup(restoreResets)

			openCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()

			store, err := New(openCtx, initAuthorityConfig(t.TempDir(), dbName))
			if err != nil {
				t.Fatalf("New must converge after two mid-pass failures, one reset per retry: %v", err)
			}
			t.Cleanup(func() { store.Close() })

			if len(failed) != 2 {
				t.Fatalf("fault hook failed at versions %v, want both 1 and 2", failed)
			}
			if resets != 2 {
				t.Fatalf("bootstrap resets = %d, want one per failed attempt (2)", resets)
			}
			if got := countColumn(openCtx, t, store.db, "issues", "bd_two_attempt_debris_v1"); got != 0 {
				t.Fatalf("first attempt's debris column survived, count = %d", got)
			}
			if got := countColumn(openCtx, t, store.db, "issues", "bd_two_attempt_debris_v2"); got != 0 {
				t.Fatalf("second attempt's debris column survived, count = %d", got)
			}
			assertConvergedFreshInit(openCtx, t, store.db)
		})
	}
}

// TestInitBootstrapHealBudgetCapsResetsWhenEveryAttemptFails is #8681 AC-2's
// bound half: when every attempt dies at its first step, the open may
// not reset forever. Exactly freshBootstrapHealMaxResets (3) resets run, the
// next authorization is refused before it costs a probe, and the open fails
// with the guard's typed refusal.
func TestInitBootstrapHealBudgetCapsResetsWhenEveryAttemptFails(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	ctx := context.Background()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}

	fires := 0
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		// Fault at each attempt's FIRST step, not a fixed version: the hook
		// runs after the step's per-step commit, so a fault at a fixed version
		// leaves that version committed and the next attempt sails past it to
		// convergence. Advancing the faulted version by one per fire keeps
		// every attempt dying mid-open until the reset budget is spent and
		// the guard's refusal ends the open.
		if version != fires+1 {
			return nil
		}
		fires++
		if _, err := db.ExecContext(ctx,
			fmt.Sprintf("ALTER TABLE issues ADD COLUMN bd_budget_debris_%d INT", fires),
		); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	resets := 0
	restoreResets := schema.SetFreshBootstrapResetObserverForTest(func() { resets++ })
	t.Cleanup(restoreResets)

	openCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	store, err := New(openCtx, initAuthorityConfig(t.TempDir(), dbName))
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Fatal("New must fail when every attempt dies, not loop forever")
	}
	if !strings.Contains(err.Error(), "dirty tables") {
		t.Fatalf("New error = %v, want the #4566 dirty-table guard refusal once the budget is spent", err)
	}
	if fires < 4 {
		t.Fatalf("fault hook fired %d times, want at least one attempt beyond the budget (4+)", fires)
	}
	if resets != 3 {
		t.Fatalf("bootstrap resets = %d, want exactly the budget (freshBootstrapHealMaxResets = 3)", resets)
	}
}

// TestInitBootstrapHealRecoversInterruptedInitFromANewProcess is #8681 AC-4:
// the reporter's exact two-process shape. Run 1 is an init killed under load
// (its context is cancelled mid-step after the debris lands), run 2 is a
// fresh, plain init process — no BD_ALLOW_* env, no flags, no consent — on a
// database sharedServerDatabase classifies as shared. At base run 2 is
// refused by the #5920 remote-migrate gate before consent or the guard ever
// run; with observed authority it discards the debris and converges.
func TestInitBootstrapHealRecoversInterruptedInitFromANewProcess(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	// precreated=true is the reporter's operator-created database;
	// precreated=false is a database run 1 CREATEd itself, whose CREATE-winner
	// capability died with run 1, so run 2 holds only what it observes.
	for _, precreate := range []bool{true, false} {
		t.Run(fmt.Sprintf("precreated=%t", precreate), func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			ctx := context.Background()
			if precreate {
				root := openTestServerRootConn(t)
				if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
					t.Fatalf("pre-create database: %v", err)
				}
			}

			// Run 1: an init whose process dies mid-step. The cancellation makes the
			// failure final (no in-process retry), which is what leaves the debris
			// behind for run 2.
			interruptCtx, interrupt := context.WithCancel(context.Background())
			fired := false
			restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
				if version != 1 || fired {
					return nil
				}
				fired = true
				if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_interrupted_debris INT"); err != nil {
					return fmt.Errorf("injecting mid-step debris: %w", err)
				}
				interrupt()
				return fmt.Errorf("test-injected process death: lost connection to MySQL server during query")
			})
			t.Cleanup(restore)

			run1, err := New(interruptCtx, initAuthorityConfig(t.TempDir(), dbName))
			if run1 != nil {
				run1.Close()
			}
			if err == nil {
				t.Fatal("the interrupted first init must fail, not converge")
			}
			if !fired {
				t.Fatal("fault hook never fired; run 1 did not exercise the interruption")
			}
			restore()

			// Run 2: a new process's plain `bd init` — fresh context, no fault, no
			// env consent (cleared for the whole test), shared database topology.
			resets := 0
			restoreResets := schema.SetFreshBootstrapResetObserverForTest(func() { resets++ })
			t.Cleanup(restoreResets)

			cfg2 := initAuthorityConfig(t.TempDir(), dbName)
			if !sharedServerDatabase(cfg2) {
				t.Fatal("test config must present the shared topology the #5920 gate exists for (no BeadsDir)")
			}

			run2Ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			store, err := New(run2Ctx, cfg2)
			if err != nil {
				t.Fatalf("a plain re-run of init must discard the interrupted bootstrap's debris and "+
					"converge instead of being refused by the #5920 gate, consent, or the #4566 guard: %v", err)
			}
			t.Cleanup(func() { store.Close() })

			if resets == 0 {
				t.Fatal("no bootstrap reset ran in run 2; the debris was not discarded")
			}
			if got := countColumn(run2Ctx, t, store.db, "issues", "bd_interrupted_debris"); got != 0 {
				t.Fatalf("interrupted init's debris column survived run 2, count = %d", got)
			}
			assertConvergedFreshInit(run2Ctx, t, store.db)
		})
	}
}

// TestInitBootstrapHealRefusesClaimedAndForeignDatabases is #8681 AC-5: every
// way a database stops being a disposable unclaimed bootstrap must keep
// today's refusal, with the working set and dolt_log head untouched (no
// DOLT_RESET, no DOLT_CLEAN). Each variant interrupts an init at migration 49
// — deep enough that the marker tables exist — injects the claim, and re-runs
// init with authority.
func TestInitBootstrapHealRefusesClaimedAndForeignDatabases(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	variants := []struct {
		name  string
		claim func(t *testing.T, root *sql.DB, dbName string)
	}{
		{
			name: "project identity marker",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, "INSERT INTO metadata (`key`, value) VALUES ('_project_id', 'claimed-project')")
			},
		},
		{
			name: "issue prefix marker",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, "INSERT INTO config (`key`, value) VALUES ('issue_prefix', 'gh')")
			},
		},
		{
			name: "an issue row",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, "INSERT INTO issues (id, title, description, design, acceptance_criteria, notes) "+
					"VALUES ('claimed-1', 'someone data', '', '', '', '')")
			},
		},
		{
			name: "a wisp row",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, "INSERT INTO wisps (id, title) VALUES ('claimed-w1', 'someone data')")
			},
		},
		{
			name: "a configured remote",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, fmt.Sprintf("CALL DOLT_REMOTE('add', 'origin', '%s')", t.TempDir()))
			},
		},
		{
			name: "a dirty table no pending migration touches",
			claim: func(t *testing.T, root *sql.DB, dbName string) {
				mustExec(t, root, dbName, "CREATE TABLE operator_notes (id INT PRIMARY KEY, note TEXT)")
				mustExec(t, root, dbName, "INSERT INTO operator_notes VALUES (1, 'not bd work')")
			},
		},
	}

	for _, tt := range variants {
		t.Run(tt.name, func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			root := openTestServerRootConn(t)
			ctx := context.Background()
			if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
				t.Fatalf("pre-create database: %v", err)
			}

			// Run 1: interrupt an init deep in the series so the marker
			// tables exist, leaving 0049-era debris on `issues`.
			interruptCtx, interrupt := context.WithCancel(context.Background())
			fired := false
			restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
				if version != 49 || fired {
					return nil
				}
				fired = true
				if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_claimed_debris INT"); err != nil {
					return fmt.Errorf("injecting mid-step debris: %w", err)
				}
				interrupt()
				return fmt.Errorf("test-injected process death: lost connection to MySQL server during query")
			})
			t.Cleanup(restore)

			run1, err := New(interruptCtx, initAuthorityConfig(t.TempDir(), dbName))
			if run1 != nil {
				run1.Close()
			}
			if err == nil || !fired {
				t.Fatalf("the interrupted first init must fail after injecting debris (err=%v, fired=%v)", err, fired)
			}
			restore()

			tt.claim(t, root, dbName)

			headBefore := doltLogHead(ctx, t, root, dbName)
			debrisBefore := dirtyTableNamesOnServer(ctx, t, root, dbName)

			resets := 0
			restoreResets := schema.SetFreshBootstrapResetObserverForTest(func() { resets++ })
			t.Cleanup(restoreResets)

			run2Ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			store, err := New(run2Ctx, initAuthorityConfig(t.TempDir(), dbName))
			if store != nil {
				store.Close()
			}
			if err == nil {
				t.Fatal("New must refuse a database that stopped being an unclaimed bootstrap")
			}
			if !schema.IsRemoteMigrateGateError(err) && !strings.Contains(err.Error(), "dirty tables") {
				t.Fatalf("New error = %v, want today's refusal (#5920 gate for claimed databases, #4566 guard for foreign debris)", err)
			}
			if resets != 0 {
				t.Fatalf("bootstrap resets = %d, want none: the working set is not init's to discard", resets)
			}
			debrisAfter := dirtyTableNamesOnServer(ctx, t, root, dbName)
			if len(debrisAfter) == 0 {
				t.Fatalf("debris %v disappeared; the working set must be untouched", debrisBefore)
			}
			foundIssues := false
			for _, table := range debrisAfter {
				if table == "issues" {
					foundIssues = true
				}
			}
			if !foundIssues {
				t.Fatalf("debris after refusal = %v, want `issues` still dirty", debrisAfter)
			}
			if headAfter := doltLogHead(ctx, t, root, dbName); headAfter != headBefore {
				t.Fatalf("dolt_log head moved %q -> %q; a refused open must not commit", headBefore, headAfter)
			}
		})
	}
}

// mustExec runs one statement on the named database through the root conn.
func mustExec(t *testing.T, root *sql.DB, dbName, query string) {
	t.Helper()
	if _, err := root.ExecContext(context.Background(), "USE `"+dbName+"`"); err != nil {
		t.Fatalf("USE %s: %v", dbName, err)
	}
	if _, err := root.ExecContext(context.Background(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// doltLogHead returns the current HEAD commit hash of the named database.
func doltLogHead(ctx context.Context, t *testing.T, root *sql.DB, dbName string) string {
	t.Helper()
	if _, err := root.ExecContext(ctx, "USE `"+dbName+"`"); err != nil {
		t.Fatalf("USE %s: %v", dbName, err)
	}
	var head string
	if err := root.QueryRowContext(ctx,
		"SELECT commit_hash FROM dolt_log ORDER BY date DESC LIMIT 1",
	).Scan(&head); err != nil {
		t.Fatalf("read dolt_log head: %v", err)
	}
	return head
}

// TestInitBootstrapHealCleansUntrackedNewTableDebris is the new-table edge of
// the reset, and the brief's decision probe for whether DOLT_CLEAN is needed:
// a dying step may leave a table it CREATEd uncommitted, which
// DOLT_RESET('--hard') can leave behind the way `git reset --hard` leaves
// untracked files. The debris table here carries the NAME of a table the next
// pending migration creates (0002 dependencies), whose CREATE TABLE IF NOT
// EXISTS would silently absorb a surviving debris shape instead of colliding
// with it — so the pin is the recreated table's REAL columns: the heal must
// DOLT_CLEAN the untracked debris by name, or `dependencies` keeps the debris
// shape and loses issue_id.
func TestInitBootstrapHealCleansUntrackedNewTableDebris(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	ctx := context.Background()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}

	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 1 || fired {
			return nil
		}
		fired = true
		// A wrong-shaped stand-in for the table 0002 creates: same name, so
		// the discard-first authorization sees it as remaining work's own
		// debris; wrong columns, so survival is observable.
		if _, err := db.ExecContext(ctx, "CREATE TABLE dependencies (id INT PRIMARY KEY)"); err != nil {
			return fmt.Errorf("injecting new-table debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	openCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	store, err := New(openCtx, initAuthorityConfig(t.TempDir(), dbName))
	if err != nil {
		t.Fatalf("New must converge past untracked new-table debris: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if got := countColumn(openCtx, t, store.db, "dependencies", "issue_id"); got != 1 {
		t.Fatalf("dependencies carries the debris shape (issue_id column count = %d, want 1): untracked new-table debris survived the heal", got)
	}
	assertConvergedFreshInit(openCtx, t, store.db)
}

// TestInitBootstrapHealDiscardsAuxDebrisBeforeTheAmMigrations is the
// discard-FIRST ordering pin: aux-table debris on a lineage below the rekey
// exemption boundary (51/61) is invisible to the #4566 guard — the exemption
// drops it from dirtyBefore — so a guard-only heal would let 0040/0041's
// internal DOLT_COMMIT('-Am', …) swallow it into history. Discarding before
// the pass runs is what prevents that; the debris column must be gone, not
// committed.
func TestInitBootstrapHealDiscardsAuxDebrisBeforeTheAmMigrations(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	ctx := context.Background()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}

	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 39 || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE comments ADD COLUMN bd_aux_debris INT"); err != nil {
			return fmt.Errorf("injecting aux debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)

	openCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	store, err := New(openCtx, initAuthorityConfig(t.TempDir(), dbName))
	if err != nil {
		t.Fatalf("New must converge past aux-table debris below the rekey boundary: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if got := countColumn(openCtx, t, store.db, "comments", "bd_aux_debris"); got != 0 {
		t.Fatalf("aux debris column survived (committed by an -Am step instead of discarded), count = %d", got)
	}
	assertConvergedFreshInit(openCtx, t, store.db)
}

// bootstrapAttemptError is a distinct error type per failed attempt, so the
// AC-3 test can check errors.As finds the first and the last one. Its text
// carries "lost connection" so the open's retry loop retries it.
type bootstrapAttemptError struct{ attempt int }

func (e *bootstrapAttemptError) Error() string {
	return fmt.Sprintf("test-injected attempt %d failure: lost connection to MySQL server during query", e.attempt)
}

type bootstrapFinalAttemptError struct{}

func (e *bootstrapFinalAttemptError) Error() string {
	return "test-injected final attempt failure (not retryable)"
}

// captureDebugStderr turns BD_DEBUG output on and returns a func that stops
// the capture and returns what was written to stderr.
func captureDebugStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	debug.SetVerbose(true)
	out := make(chan string, 1)
	go func() {
		var b strings.Builder
		_, _ = io.Copy(&b, r)
		out <- b.String()
	}()
	stopped := false
	stop := func() string {
		if stopped {
			return ""
		}
		stopped = true
		debug.SetVerbose(false)
		os.Stderr = orig
		_ = w.Close()
		return <-out
	}
	t.Cleanup(func() { stop() })
	return stop
}

// TestInitBootstrapHealFailedOpenReportsFirstAndLastAttempt is AC-3 of
// gastownhall/beads#8681: the reporter saw only the #4566 refusal, never the
// failure that started the wedge. When every attempt fails, each with its own
// error, the returned error names the first and the last, errors.As finds
// both, and BD_DEBUG lists every failed attempt.
func TestInitBootstrapHealFailedOpenReportsFirstAndLastAttempt(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	if _, err := root.ExecContext(context.Background(), "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}
	const attempts = 3
	// Each attempt dies once, after a later step than the last, leaving a
	// debris column; the last fire is not retryable, so the open stops there.
	fires := 0
	done := map[int]bool{}
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, v int) error {
		if done[v] || (v != 1 && v != 3 && v != 5) {
			return nil
		}
		done[v] = true
		fires++
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE issues ADD COLUMN bd_attempt_debris_%d INT", v)); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		if fires == attempts {
			return &bootstrapFinalAttemptError{}
		}
		return &bootstrapAttemptError{attempt: fires}
	})
	t.Cleanup(restore)

	stop := captureDebugStderr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cfg := initAuthorityConfig(t.TempDir(), dbName)
	cfg.OpenedByInit = true
	store, err := New(ctx, cfg)
	logged := stop()
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Fatal("an open whose every attempt fails must fail")
	}
	first := (&bootstrapAttemptError{attempt: 1}).Error()
	last := (&bootstrapFinalAttemptError{}).Error()
	for _, want := range []string{first, last} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	var firstErr *bootstrapAttemptError
	if !errors.As(err, &firstErr) || firstErr.attempt != 1 {
		t.Errorf("errors.As did not find the first attempt's error in %v (got %+v)", err, firstErr)
	}
	var lastErr *bootstrapFinalAttemptError
	if !errors.As(err, &lastErr) {
		t.Errorf("errors.As did not find the last attempt's error in %v", err)
	}
	for n := 1; n <= attempts; n++ {
		if !strings.Contains(logged, fmt.Sprintf("schema init attempt %d failed", n)) {
			t.Errorf("BD_DEBUG output does not list failed attempt %d:\n%s", n, logged)
		}
	}
}

// TestInitBootstrapHealNotArmedWithoutInitAuthority is the AC-7 regression
// for gastownhall/beads#8681 without migrate consent: an open that is not
// init's (here CreateIfMissing plus the advice-only OpenedByInit, but no
// InitBootstrapAuthority) of a pristine pre-created database whose pass dies
// mid-step gets no capability. It is refused as before and resets nothing.
func TestInitBootstrapHealNotArmedWithoutInitAuthority(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	root := openTestServerRootConn(t)
	if _, err := root.ExecContext(context.Background(), "CREATE DATABASE IF NOT EXISTS `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}
	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != 1 || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_noauthority_debris INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)
	resets := 0
	t.Cleanup(schema.SetFreshBootstrapResetObserverForTest(func() { resets++ }))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	store, err := New(ctx, &Config{
		Path:            t.TempDir(),
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
		Database:        dbName,
		MaxOpenConns:    1,
		CreateIfMissing: true,
		OpenedByInit:    true,
	})
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Fatal("an open without init authority must not heal a pre-created database")
	}
	var dirtyErr *schema.DirtyTablesError
	if !schema.IsMigrateConsentError(err) && !schema.IsRemoteMigrateGateError(err) && !errors.As(err, &dirtyErr) {
		t.Fatalf("err = %v, want the consent, gate or #4566 refusal", err)
	}
	if !fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}
	if resets != 0 {
		t.Fatalf("resets = %d, want 0", resets)
	}
	var debris int
	if err := root.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = ? AND table_name = 'issues' AND column_name = 'bd_noauthority_debris'",
		dbName,
	).Scan(&debris); err != nil {
		t.Fatalf("count debris column: %v", err)
	}
	if debris != 1 {
		t.Fatal("debris column was discarded by an open without init authority")
	}
}
