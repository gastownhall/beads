package dolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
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

// precreateBootstrapTestDatabase creates dbName on the test server outside
// New(), the way an operator pre-creates the database for
// `bd init --external` (gastownhall/beads#8681).
func precreateBootstrapTestDatabase(t *testing.T, dbName string) {
	t.Helper()
	if testServerPort == 0 {
		t.Skip("no Dolt test server available")
	}
	initDSN := doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: "root"}.String()
	initDB, err := sql.Open("mysql", initDSN)
	if err != nil {
		t.Fatalf("open init connection: %v", err)
	}
	defer initDB.Close()
	if _, err := initDB.ExecContext(context.Background(), "CREATE DATABASE `"+dbName+"`"); err != nil {
		t.Fatalf("pre-create database: %v", err)
	}
}

// clearMigrateConsentForTest removes every migrate consent this process could
// hold, so the open runs the way a plain `bd init` does: no BD_ALLOW_MIGRATE,
// no local consent. Not parallel-safe; restored on cleanup.
func clearMigrateConsentForTest(t *testing.T) {
	t.Helper()
	t.Setenv(schema.AllowMigrateEnv, "")
	t.Setenv(schema.AllowRemoteMigrateEnv, "")
	schema.SetLocalMigrateConsent(false)
	// testmain_test.go grants local consent package-wide; give it back.
	t.Cleanup(func() { schema.SetLocalMigrateConsent(true) })
}

// installBootstrapDebrisHook makes the migration pass die once right after
// step `version` commits, leaving a debris column on issues and failing with
// an error isRetryableError classifies as transient: the shape of a session
// lost under load between a step's SQL and the next step.
func installBootstrapDebrisHook(t *testing.T, version int, column string) *bool {
	t.Helper()
	fired := new(bool)
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, v int) error {
		if v != version || *fired {
			return nil
		}
		*fired = true
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN "+column+" INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
	})
	t.Cleanup(restore)
	return fired
}

// requireBootstrapConverged asserts the open left the database at the latest
// schema with no debris column and a clean working set.
func requireBootstrapConverged(t *testing.T, ctx context.Context, db *sql.DB, debrisColumn string) {
	t.Helper()
	var debrisCols int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issues' AND column_name = ?",
		debrisColumn,
	).Scan(&debrisCols); err != nil {
		t.Fatalf("count debris column: %v", err)
	}
	if debrisCols != 0 {
		t.Fatalf("bootstrap debris column %s survived, count = %d", debrisColumn, debrisCols)
	}
	var version int
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != schema.LatestVersion() {
		t.Fatalf("schema version = %d, want %d (latest)", version, schema.LatestVersion())
	}
	var dirty []string
	rows, err := db.QueryContext(ctx, "SELECT table_name FROM dolt_status")
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		dirty = append(dirty, name)
	}
	if len(dirty) != 0 {
		t.Fatalf("working set still dirty after init: %v", dirty)
	}
}

// TestInitBootstrapHealArmedForPristinePrecreatedDatabase is
// gastownhall/beads#8681: the operator pre-creates an empty database and runs
// `bd init --external` against it with no migrate consent. The first
// migration pass dies after a step and leaves debris. Init holds
// InitBootstrapAuthority and the database is an unclaimed bd bootstrap, so
// the open's own retry discards the debris and converges instead of being
// refused by the consent gate or the #4566 guard.
func TestInitBootstrapHealArmedForPristinePrecreatedDatabase(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	precreateBootstrapTestDatabase(t, dbName)
	fired := installBootstrapDebrisHook(t, 1, "bd_initheal_debris")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	store, err := New(ctx, &Config{
		Path:                   t.TempDir(),
		CommitterName:          "test",
		CommitterEmail:         "test@example.com",
		Database:               dbName,
		MaxOpenConns:           1,
		CreateIfMissing:        true,
		OpenedByInit:           true,
		InitBootstrapAuthority: true,
	})
	if err != nil {
		t.Fatalf("init on a pre-created pristine database must converge after a mid-pass failure: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if !*fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}
	requireBootstrapConverged(t, ctx, store.db, "bd_initheal_debris")
}

// installRepeatingDebrisHook fails the pass after each step in versions, once
// per version, leaving a per-version debris column on issues. A nil versions
// fails after every step, every time.
func installRepeatingDebrisHook(t *testing.T, versions []int, errFor func(attempt int) error) *int {
	t.Helper()
	fires := new(int)
	done := map[int]bool{}
	restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, v int) error {
		if versions != nil {
			if done[v] || !slices.Contains(versions, v) {
				return nil
			}
			done[v] = true
		}
		*fires++
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE issues ADD COLUMN bd_budget_debris_%d INT", v)); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		return errFor(*fires)
	})
	t.Cleanup(restore)
	return fires
}

func lostConnectionErr(int) error {
	return fmt.Errorf("test-injected session death: lost connection to MySQL server during query")
}

// TestInitBootstrapHealRecoversFromTwoFailedPasses is the AC-2 recovery half
// of gastownhall/beads#8681: under load a second pass can die the way the
// first did. Both passes' debris is discarded and the init converges, for a
// database init created and for one the operator pre-created.
func TestInitBootstrapHealRecoversFromTwoFailedPasses(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	for _, precreate := range []bool{true, false} {
		t.Run(fmt.Sprintf("precreated=%t", precreate), func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			if precreate {
				precreateBootstrapTestDatabase(t, dbName)
			}
			resets := 0
			t.Cleanup(schema.SetFreshBootstrapResetHookForTest(func() { resets++ }))
			fires := installRepeatingDebrisHook(t, []int{1, 5}, lostConnectionErr)

			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			store, err := New(ctx, &Config{
				Path:                   t.TempDir(),
				CommitterName:          "test",
				CommitterEmail:         "test@example.com",
				Database:               dbName,
				MaxOpenConns:           1,
				CreateIfMissing:        true,
				OpenedByInit:           true,
				InitBootstrapAuthority: true,
			})
			if err != nil {
				t.Fatalf("init must converge after two failed passes: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			if *fires != 2 {
				t.Fatalf("fault hook fired %d times, want 2", *fires)
			}
			if resets != 2 {
				t.Fatalf("resets = %d, want 2 (one per failed pass)", resets)
			}
			requireBootstrapConverged(t, ctx, store.db, "bd_budget_debris_1")
			requireBootstrapConverged(t, ctx, store.db, "bd_budget_debris_5")
		})
	}
}

// TestInitBootstrapHealResetBudgetBoundsAlwaysFailingOpen is the AC-2 bound:
// when every pass dies, one open runs at most three resets and then fails.
func TestInitBootstrapHealResetBudgetBoundsAlwaysFailingOpen(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	dbName := uniqueTestDBName(t)
	precreateBootstrapTestDatabase(t, dbName)
	resets := 0
	t.Cleanup(schema.SetFreshBootstrapResetHookForTest(func() { resets++ }))
	fires := installRepeatingDebrisHook(t, nil, lostConnectionErr)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	store, err := New(ctx, &Config{
		Path:                   t.TempDir(),
		CommitterName:          "test",
		CommitterEmail:         "test@example.com",
		Database:               dbName,
		MaxOpenConns:           1,
		CreateIfMissing:        true,
		OpenedByInit:           true,
		InitBootstrapAuthority: true,
	})
	if store != nil {
		store.Close()
	}
	if err == nil {
		t.Fatal("an open whose every pass dies must fail")
	}
	if resets > 3 {
		t.Fatalf("resets = %d, want at most 3", resets)
	}
	if resets != 3 {
		t.Fatalf("resets = %d, want the whole budget of 3 spent before failing (err: %v)", resets, err)
	}
	if *fires < 4 {
		t.Fatalf("fault hook fired %d times, want at least 4 failed passes", *fires)
	}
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
	precreateBootstrapTestDatabase(t, dbName)
	const attempts = 3
	installRepeatingDebrisHook(t, []int{1, 3, 5}, func(fire int) error {
		if fire == attempts {
			return &bootstrapFinalAttemptError{}
		}
		return &bootstrapAttemptError{attempt: fire}
	})

	stop := captureDebugStderr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	store, err := New(ctx, &Config{
		Path:                   t.TempDir(),
		CommitterName:          "test",
		CommitterEmail:         "test@example.com",
		Database:               dbName,
		MaxOpenConns:           1,
		CreateIfMissing:        true,
		OpenedByInit:           true,
		InitBootstrapAuthority: true,
	})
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

// TestInitBootstrapHealReRunHealsInterruptedInit is AC-4 of
// gastownhall/beads#8681: an init dies mid-pass (here its context is
// cancelled after a step, as when the process is killed) and leaves a
// partial cursor and debris. A plain `bd init` re-run in a new process, with
// no BD_ALLOW_* consent, on a database no bd-owned server serves (no
// BeadsDir, so the #5920 shared-store gate applies), discards the debris and
// completes. Both shapes are covered: the database the first init created,
// and one the operator pre-created.
func TestInitBootstrapHealReRunHealsInterruptedInit(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	for _, precreate := range []bool{false, true} {
		t.Run(fmt.Sprintf("precreated=%t", precreate), func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			if precreate {
				precreateBootstrapTestDatabase(t, dbName)
			}
			initCfg := func() *Config {
				return &Config{
					Path:                   t.TempDir(),
					CommitterName:          "test",
					CommitterEmail:         "test@example.com",
					Database:               dbName,
					MaxOpenConns:           1,
					CreateIfMissing:        true,
					OpenedByInit:           true,
					InitBootstrapAuthority: true,
				}
			}

			// Run 1: interrupted after step 20, with debris in the working set.
			ctx1, cancel1 := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel1()
			fired := false
			restore := schema.SetMigrateStepFaultHookForTest(func(ctx context.Context, db schema.DBConn, v int) error {
				if v != 20 || fired {
					return nil
				}
				fired = true
				if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN bd_rerun_debris INT"); err != nil {
					return fmt.Errorf("injecting mid-step debris: %w", err)
				}
				cancel1()
				return ctx1.Err()
			})
			store, err := New(ctx1, initCfg())
			restore()
			if store != nil {
				store.Close()
			}
			if err == nil {
				t.Fatal("run 1 must fail: its context was cancelled mid-pass")
			}
			if !fired {
				t.Fatal("fault hook never fired; run 1 was not interrupted")
			}

			// Run 2: a fresh init, no consent, no fault.
			ctx2, cancel2 := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel2()
			cfg := initCfg()
			if !sharedServerDatabase(cfg) {
				t.Fatal("run 2 must be an open the #5920 shared-store gate applies to")
			}
			store, err = New(ctx2, cfg)
			if err != nil {
				t.Fatalf("re-running init on an interrupted bootstrap must heal it: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			requireBootstrapConverged(t, ctx2, store.db, "bd_rerun_debris")
		})
	}
}

// interruptBootstrapInit runs an init that dies right after step `version`
// with debris column `column` on issues, the way a killed `bd init` leaves a
// database: partial cursor, uncommitted debris, no _project_id.
func interruptBootstrapInit(t *testing.T, dbName string, version int, column string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	fired := false
	restore := schema.SetMigrateStepFaultHookForTest(func(hctx context.Context, db schema.DBConn, v int) error {
		if v != version || fired {
			return nil
		}
		fired = true
		if _, err := db.ExecContext(hctx, "ALTER TABLE issues ADD COLUMN "+column+" INT"); err != nil {
			return fmt.Errorf("injecting mid-step debris: %w", err)
		}
		cancel()
		return ctx.Err()
	})
	defer restore()
	store, err := New(ctx, &Config{
		Path:                   t.TempDir(),
		CommitterName:          "test",
		CommitterEmail:         "test@example.com",
		Database:               dbName,
		MaxOpenConns:           1,
		CreateIfMissing:        true,
		OpenedByInit:           true,
		InitBootstrapAuthority: true,
	})
	if store != nil {
		store.Close()
	}
	if err == nil || !fired {
		t.Fatalf("interrupted init: err = %v, fired = %t; want a failed open after the fault", err, fired)
	}
}

// bootstrapTestDatabaseState is what a refused init must leave untouched.
type bootstrapTestDatabaseState struct {
	head  string
	dirty []string
}

func openBootstrapTestDatabase(t *testing.T, dbName string) *sql.DB {
	t.Helper()
	dsn := doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: "root", Database: dbName}.String()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open %s: %v", dbName, err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func readBootstrapTestDatabaseState(t *testing.T, ctx context.Context, db *sql.DB) bootstrapTestDatabaseState {
	t.Helper()
	var st bootstrapTestDatabaseState
	if err := db.QueryRowContext(ctx, "SELECT DOLT_HASHOF('HEAD')").Scan(&st.head); err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	rows, err := db.QueryContext(ctx, "SELECT table_name FROM dolt_status ORDER BY table_name")
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		st.dirty = append(st.dirty, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate dolt_status: %v", err)
	}
	return st
}

// TestInitBootstrapHealRefusesClaimedOrForeignDatabase is AC-5 of
// gastownhall/beads#8681: a database left by an interrupted init that has
// since been claimed (a _project_id, an issue_prefix, an issue or wisp row,
// a Dolt remote) or holds a dirty table bd's migrations do not own is never
// reset. Init returns a refusal, and the working set and the commit graph
// are exactly as they were.
func TestInitBootstrapHealRefusesClaimedOrForeignDatabase(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	clearMigrateConsentForTest(t)

	for _, tc := range []struct {
		name  string
		claim []string
	}{
		{name: "project_id", claim: []string{"INSERT INTO metadata (`key`, value) VALUES ('_project_id', 'proj-8681')"}},
		{name: "issue_prefix", claim: []string{"INSERT INTO config (`key`, value) VALUES ('issue_prefix', 'op')"}},
		{name: "issue_row", claim: []string{"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes) VALUES ('op-1', 'kept', '', '', '', '')"}},
		{name: "wisp_row", claim: []string{"INSERT INTO wisps (id, title, description, design, acceptance_criteria, notes) VALUES ('op-wisp-1', 'kept', '', '', '', '')"}},
		{name: "remote", claim: []string{"CALL DOLT_REMOTE('add', 'origin', 'https://remote.invalid/bd/bd-8681')"}},
		{name: "foreign_dirty_table", claim: []string{
			"CREATE TABLE operator_notes (id INT PRIMARY KEY, note TEXT)",
			"INSERT INTO operator_notes VALUES (1, 'kept')",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbName := uniqueTestDBName(t)
			precreateBootstrapTestDatabase(t, dbName)
			interruptBootstrapInit(t, dbName, 20, "bd_claimed_debris")

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			direct := openBootstrapTestDatabase(t, dbName)
			for _, stmt := range tc.claim {
				if _, err := direct.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("claim %q: %v", stmt, err)
				}
			}
			before := readBootstrapTestDatabaseState(t, ctx, direct)
			if !slices.Contains(before.dirty, "issues") {
				t.Fatalf("setup: debris on issues not in dolt_status %v", before.dirty)
			}

			resets := 0
			t.Cleanup(schema.SetFreshBootstrapResetHookForTest(func() { resets++ }))
			store, err := New(ctx, &Config{
				Path:                   t.TempDir(),
				CommitterName:          "test",
				CommitterEmail:         "test@example.com",
				Database:               dbName,
				MaxOpenConns:           1,
				CreateIfMissing:        true,
				OpenedByInit:           true,
				InitBootstrapAuthority: true,
			})
			if store != nil {
				store.Close()
			}
			if err == nil {
				t.Fatal("init must refuse a claimed or foreign database with debris")
			}
			var dirtyErr *schema.DirtyTablesError
			if !schema.IsRemoteMigrateGateError(err) && !schema.IsMigrateConsentError(err) && !errors.As(err, &dirtyErr) {
				t.Fatalf("err = %v, want the gate, consent or #4566 refusal", err)
			}
			if resets != 0 {
				t.Fatalf("resets = %d, want 0", resets)
			}
			after := readBootstrapTestDatabaseState(t, ctx, direct)
			if after.head != before.head {
				t.Fatalf("HEAD moved from %s to %s", before.head, after.head)
			}
			if !slices.Equal(after.dirty, before.dirty) {
				t.Fatalf("working set changed: dolt_status %v, want %v", after.dirty, before.dirty)
			}
			var debris int
			if err := direct.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issues' AND column_name = 'bd_claimed_debris'",
			).Scan(&debris); err != nil {
				t.Fatalf("count debris column: %v", err)
			}
			if debris != 1 {
				t.Fatal("debris column was discarded; a refused init must not reset")
			}
		})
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
	precreateBootstrapTestDatabase(t, dbName)
	fired := installBootstrapDebrisHook(t, 1, "bd_noauthority_debris")
	resets := 0
	t.Cleanup(schema.SetFreshBootstrapResetHookForTest(func() { resets++ }))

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
	if !*fired {
		t.Fatal("fault hook never fired; test no longer exercises the mid-pass failure path")
	}
	if resets != 0 {
		t.Fatalf("resets = %d, want 0", resets)
	}
	var debris int
	if err := openBootstrapTestDatabase(t, dbName).QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issues' AND column_name = 'bd_noauthority_debris'",
	).Scan(&debris); err != nil {
		t.Fatalf("count debris column: %v", err)
	}
	if debris != 1 {
		t.Fatal("debris column was discarded by an open without init authority")
	}
}
