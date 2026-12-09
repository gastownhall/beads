package schema

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMigrationLockNameUsesRawNameWhenBounded(t *testing.T) {
	got := MigrationLockName("testdb_short")
	want := migrationLockPrefix + "testdb_short"
	if got != want {
		t.Fatalf("MigrationLockName() = %q, want %q", got, want)
	}
}

func TestMigrationLockNameHashesLongNames(t *testing.T) {
	dbName := strings.Repeat("a", 64)
	got := MigrationLockName(dbName)
	if len(got) > migrationLockNameMaxLength {
		t.Fatalf("MigrationLockName() length = %d, want <= %d", len(got), migrationLockNameMaxLength)
	}
	if got == migrationLockPrefix+dbName {
		t.Fatalf("MigrationLockName() used over-limit raw name %q", got)
	}
	if got != MigrationLockName(dbName) {
		t.Fatal("MigrationLockName() is not deterministic")
	}
}

func TestIsMigrationLockError(t *testing.T) {
	err := errors.Join(ErrMigrationLockUnavailable, errors.New("timeout"))
	if !IsMigrationLockError(err) {
		t.Fatal("IsMigrationLockError() = false, want true")
	}
}

func TestMigrateUpRunsWithoutAdvisoryLock(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	expectOnePendingMigration(t, mock)

	applied, err := MigrateUp(context.Background(), db)
	if err != nil {
		t.Fatalf("MigrateUp() error = %v", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUp() applied = %d, want 1", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestMigrateUpWithLockUsesDatabaseScopedLockOnly(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	expectConvergedFastPathMiss(mock, "testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	expectOnePendingMigration(t, mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb", WithDatabaseSelector(testDatabaseSelector))
	if err != nil {
		t.Fatalf("MigrateUpWithLock() error = %v", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestMigrateUpWithLockPreparationErrorReleasesAndJoinsReleaseFailure(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	expectConvergedFastPathMiss(mock, "testdb")
	preparationErr := errors.New("bootstrap preparation failed")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnError(errors.New("release failed"))

	called := 0
	applied, err := MigrateUpWithLock(ctx, conn, "testdb", WithDatabaseSelector(testDatabaseSelector), WithLockedPreparation("tcp:test", func(context.Context, *sql.Conn) (*FreshBootstrapHealCapability, error) {
		called++
		return nil, preparationErr
	}))
	if applied != 0 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
	}
	if called != 1 {
		t.Fatalf("locked preparation calls = %d, want 1", called)
	}
	if !errors.Is(err, preparationErr) {
		t.Fatalf("MigrateUpWithLock() error = %v, want preparation error", err)
	}
	if !errors.Is(err, ErrMigrationLockRelease) || !IsMigrationLockError(err) {
		t.Fatalf("MigrateUpWithLock() error = %v, want classifiable release failure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockMigrationErrorNotMaskedByReleaseFailure covers the
// sibling failure shape of the preparation-error case above: MigrateUp itself
// fails AND the deferred lock release also fails. The combiner must not
// introduce a separator newline between the two errors (for single-line
// constituent errors like these fixtures the whole message stays on one
// line), and the primary migration failure must lead, so a last-line-only
// capture (`tail -1` in a triage script) cannot see only the generic release
// wrapper. Classification is unchanged from the case above.
func TestMigrateUpWithLockMigrationErrorNotMaskedByReleaseFailure(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	expectConvergedFastPathMiss(mock, "testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// MigrateUp's first statement fails with a structural error, standing in
	// for a migration hard-failing on a malformed clone.
	migrationCause := errors.New("column 'is_blocked' could not be found in any table in scope")
	releaseCause := errors.New("driver: bad connection")
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO dolt_ignore VALUES (?, true)")).
		WillReturnError(migrationCause)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnError(releaseCause)

	applied, err := MigrateUpWithLock(ctx, conn, "testdb", WithDatabaseSelector(testDatabaseSelector))
	if applied != 0 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
	}
	if err == nil {
		t.Fatal("MigrateUpWithLock() error = nil, want the migration failure")
	}

	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("MigrateUpWithLock() error is multi-line, want one line so a last-line-only capture cannot drop the primary error: %q", msg)
	}
	primaryIdx := strings.Index(msg, "is_blocked")
	releaseIdx := strings.Index(msg, "release migration lock")
	if primaryIdx < 0 {
		t.Fatalf("MigrateUpWithLock() error = %q, want the primary migration diagnostic present", msg)
	}
	if releaseIdx < 0 {
		t.Fatalf("MigrateUpWithLock() error = %q, want the lock-release diagnostic present too", msg)
	}
	if primaryIdx > releaseIdx {
		t.Fatalf("MigrateUpWithLock() error = %q, want the primary migration error printed before the lock-release error", msg)
	}

	if !errors.Is(err, migrationCause) {
		t.Fatalf("MigrateUpWithLock() error = %v, want errors.Is against the original migration cause", err)
	}
	if !errors.Is(err, releaseCause) {
		t.Fatalf("MigrateUpWithLock() error = %v, want errors.Is against the original release cause", err)
	}
	if !errors.Is(err, ErrMigrationLockRelease) || !IsMigrationLockError(err) {
		t.Fatalf("MigrateUpWithLock() error = %v, want classifiable release failure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpSeedsIgnorePatternsWhenNoWorkNeeded is the regression guard for
// out-of-band-materialized databases: one whose migration cursors arrived
// at-latest WITHOUT executing the seeding migrations (out-of-band table
// copy/rename) reports no migration work, but MigrateUp must still re-assert
// the full canonical dolt_ignore pattern set before the short-circuit, or the
// copied database is never healed (1 pattern instead of 5, wisp churn in
// dolt_status, dirty-gate block on subsequent migrations).
func TestMigrateUpSeedsIgnorePatternsWhenNoWorkNeeded(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	expectIgnorePatternSeed(mock, LatestVersion())
	// #4356: the open-time untrack reconcile runs right after the seed and
	// before the no-work short-circuit. On a healthy database it is two reads
	// and no writes.
	expectIgnoredCursorHealNoop(mock)
	// migrationWorkNeeded: both cursors at latest, both content_hash columns
	// present, no custom backfill pending -> no work, MigrateUp short-circuits.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	expectContentHashColumnExists(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
	// The seed inserted rows and no migration pass follows to commit them, so
	// MigrateUp must commit the heal itself, scoped and labeled.
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_ADD('dolt_ignore')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-m', 'schema: seed dolt_ignore patterns', '--skip-empty')")).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))

	applied, err := MigrateUp(context.Background(), db)
	if err != nil {
		t.Fatalf("MigrateUp() error = %v", err)
	}
	if applied != 0 {
		t.Fatalf("MigrateUp() applied = %d, want 0", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations (ignore-pattern seed must run before the no-work short-circuit and be committed when it changed rows): %v", err)
	}
}

// TestMigrateUpSkipsSeedCommitWhenNothingChanged is the negative counterpart:
// on a healthy database every INSERT IGNORE is a no-op (0 rows affected), so
// the no-work short-circuit must NOT stage or commit dolt_ignore — sqlmock
// fails the test on any unexpected DOLT_ADD/DOLT_COMMIT call.
func TestMigrateUpSkipsSeedCommitWhenNothingChanged(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	expectIgnorePatternSeedNoop(mock, LatestVersion())
	// #4356: the open-time untrack reconcile runs right after the seed and
	// before the no-work short-circuit. On a healthy database it is two reads
	// and no writes.
	expectIgnoredCursorHealNoop(mock)
	// migrationWorkNeeded: no work, MigrateUp short-circuits.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	expectContentHashColumnExists(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)

	applied, err := MigrateUp(context.Background(), db)
	if err != nil {
		t.Fatalf("MigrateUp() error = %v", err)
	}
	if applied != 0 {
		t.Fatalf("MigrateUp() applied = %d, want 0", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations (no-op seed must not trigger a scoped commit): %v", err)
	}
}

// expectedIgnoreSeedCandidates is the pattern set the seed asserts at a given
// main cursor: the canonical set plus the version-gated ones that qualify.
func expectedIgnoreSeedCandidates(mainVersion int) []string {
	candidates := append([]string(nil), doltIgnorePatterns...)
	for _, gated := range versionGatedDoltIgnorePatterns {
		if mainVersion < gated.minMainVersion {
			continue
		}
		candidates = append(candidates, gated.pattern)
	}
	return candidates
}

// expectIgnoreSeedProbe mocks the seed's read half: the cursor probe that
// decides the version-gated patterns, then the single presence SELECT.
// alreadyPresent is what dolt_ignore reports back.
func expectIgnoreSeedProbe(mock sqlmock.Sqlmock, mainVersion int, alreadyPresent []string) {
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", mainVersion)
	args := make([]driver.Value, 0, len(doltIgnorePatterns)+len(versionGatedDoltIgnorePatterns))
	for _, pattern := range expectedIgnoreSeedCandidates(mainVersion) {
		args = append(args, pattern)
	}
	rows := sqlmock.NewRows([]string{"pattern"})
	for _, pattern := range alreadyPresent {
		rows.AddRow(pattern)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pattern FROM dolt_ignore WHERE pattern IN (")).
		WithArgs(args...).
		WillReturnRows(rows)
}

// expectIgnorePatternSeed mocks the dolt_ignore pattern seed MigrateUp runs
// before anything else on an UNDER-SEEDED database: the probe finds nothing,
// so every pattern is inserted (RowsAffected=1). mainVersion is what the
// seed's cursor probe reports; version-gated patterns (events, >= 0062) are
// only expected when it qualifies them.
func expectIgnorePatternSeed(mock sqlmock.Sqlmock, mainVersion int) {
	expectIgnoreSeedProbe(mock, mainVersion, nil)
	for _, pattern := range expectedIgnoreSeedCandidates(mainVersion) {
		mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO dolt_ignore VALUES (?, true)")).
			WithArgs(pattern).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
}

// expectIgnorePatternSeedNoop mocks the seed on a healthy database: the probe
// finds every pattern already registered, so NO statement is issued at all.
// This is the shape a fenced wire client must produce — it holds no write
// grant on dolt_ignore, so an INSERT here is an error, not a no-op.
func expectIgnorePatternSeedNoop(mock sqlmock.Sqlmock, mainVersion int) {
	expectIgnoreSeedProbe(mock, mainVersion, expectedIgnoreSeedCandidates(mainVersion))
}

func expectOnePendingMigration(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	expectOnePendingMigrationAtSetting(t, mock, 0, nil)
}

// expectOnePendingMigrationAtSetting is expectOnePendingMigration with an
// explicit session dolt_transaction_commit value for the pass (see
// expectTransactionCommitSuspend): a non-zero value additionally expects the
// pass's SET on entry and the deferred restoration on exit. restoreErr, when
// non-nil, is the error the restoration itself fails with (MigrateUp must
// report it).
func expectOnePendingMigrationAtSetting(t *testing.T, mock sqlmock.Sqlmock, transactionCommit int, restoreErr error) {
	t.Helper()

	latest := LatestVersion()
	latestIgnored := LatestIgnoredVersion()

	expectIgnorePatternSeed(mock, latest-1)
	// #4356: the open-time untrack reconcile runs right after the seed and
	// before the no-work short-circuit. On a healthy database it is two reads
	// and no writes.
	expectIgnoredCursorHealNoop(mock)
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", latest-1)
	expectTransactionCommitSuspend(mock, transactionCommit)
	expectDoltStatusRows(mock)
	// The seed changed rows (expectIgnorePatternSeed reports RowsAffected=1),
	// so MigrateUp commits it scoped+labeled before the pass runs (#4566: the
	// seed must not ride the per-step pass commits).
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_ADD('dolt_ignore')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-m', 'schema: seed dolt_ignore patterns', '--skip-empty')")).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	expectDoltStatusRows(mock)
	// MigrateUp captures the pre-pass main cursor for the aux re-key watershed
	// (bd-578h9.4) before the main migrations run — read up front now because the
	// dirtyBefore exemption below is derived from it.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", latest-1)
	// auxRekeyExemptTables scopes the aux-table dirtyBefore exemption to exactly
	// the tables the upcoming re-key rewrites: it reads the ignored cursor to see
	// which passes' markers are pending, then each pass's clone-local state. This
	// mocked world has no local_metadata table, so each per-pass read stops at
	// the existence probe and nothing is exempted.
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", latestIgnored)
	expectIgnoredSentinelProbes(mock, true)
	for range auxRekeyPasses {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	mock.ExpectExec("(?s)^CREATE TABLE IF NOT EXISTS schema_migrations").
		WillReturnResult(sqlmock.NewResult(0, 0))
	expectContentHashColumnExists(mock)
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", latest-1)
	if latest == 53 {
		// The v53 pre-repair probes the six rig/agent columns on issues, the
		// local wisps table, and then the local wisp_dependencies table; this
		// mocked world has all issue columns and no local wisps or
		// wisp_dependencies table, so no ALTERs follow.
		for _, col := range []string{"hook_bead", "role_bead", "agent_state", "last_activity", "role_type", "rig"} {
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS`).
				WithArgs("issues", col).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		}
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WithArgs("wisps").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WithArgs("wisp_dependencies").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	// Per-step commit (#4566) snapshots the working set before the migration
	// runs so it can force-stage only the tables this step newly dirties.
	expectDoltStatusRows(mock)
	// The pending (latest) migration is 0063_create_provenance_events, a
	// plain CREATE TABLE body with no bare CALL — execMigrationBody routes
	// such bodies through ExecContext, not DrainCall.
	mock.ExpectExec("(?s).*").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO schema_migrations (version, content_hash) VALUES (?, ?)")).
		WithArgs(latest, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// Per-step commit (#4566): re-read the working set (no table newly dirtied
	// in this mocked world), force-stage the cursor table, and commit the step.
	expectDoltStatusRows(mock)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_ADD('-f', ?)")).
		WithArgs("schema_migrations").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-m', ?)")).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
	// rekeyDependencyIDs probes whether each edge table has an id column; this
	// mocked world has no such table, so both probes return 0 and the re-key
	// no-ops without scanning/updating rows.
	expectColumnExists(mock, false)
	expectColumnExists(mock, false)
	// rekeyAuxRowIDsAllPasses reads the ignored cursor to see whether any
	// pass's clone-local marker is pending; at latest none is. Each pass then
	// reads the clone-local re-key state — its crash sentinel and the #4380
	// drift record, either of which would re-admit it; this mocked world has no
	// local_metadata table, so each read stops at the table-existence probe and
	// the re-key no-ops.
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", latestIgnored)
	expectIgnoredSentinelProbes(mock, true)
	for range auxRekeyPasses {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	mock.ExpectExec("(?s)^CREATE TABLE IF NOT EXISTS ignored_schema_migrations").
		WillReturnResult(sqlmock.NewResult(0, 0))
	expectContentHashColumnExists(mock)
	// The applier reads the ignored cursor through the guarded currentVersion
	// (gh 5033), so a non-zero cursor is followed by the sentinel probes here
	// too, not just in migrationWorkNeeded.
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", latestIgnored)
	expectIgnoredSentinelProbes(mock, true)
	expectDoltStatusRows(mock)
	expectDoltStatusRows(mock)
	mock.ExpectQuery("(?s)SELECT t\\.TABLE_NAME\\s+FROM INFORMATION_SCHEMA\\.TABLES t").
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("schema_migrations"))
	// DOLT_ADD and DOLT_COMMIT run through DrainCall (QueryContext) so their
	// proc result sets are consumed on the pinned conn; mock them as queries.
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_ADD('-f', ?)")).
		WithArgs("schema_migrations").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-m', 'schema: apply migrations')")).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	if transactionCommit != 0 {
		// The deferred restoration is the pass's last statement (#4470).
		expectTransactionCommitRestore(mock, transactionCommit, restoreErr)
	}
}

// expectTransactionCommitSuspend mocks the session-setting read at the top of
// a needed migration pass (#4470), plus — when the setting is enabled — the
// SET that suspends it for the pass.
func expectTransactionCommitSuspend(mock sqlmock.Sqlmock, value int) {
	expectTransactionCommitRead(mock, value)
	if value != 0 {
		expectSetTransactionCommit(mock, "0").WillReturnResult(sqlmock.NewResult(0, 0))
	}
}

// expectTransactionCommitRestore mocks the deferred restoration a pass with a
// suspended setting performs as it exits: it must be the last statement of
// the mocked flow. restoreErr, when non-nil, is what the restoration fails
// with.
func expectTransactionCommitRestore(mock sqlmock.Sqlmock, value int, restoreErr error) {
	exec := expectSetTransactionCommit(mock, strconv.Itoa(value))
	if restoreErr != nil {
		exec.WillReturnError(restoreErr)
		return
	}
	exec.WillReturnResult(sqlmock.NewResult(0, 0))
}

// expectColumnExists mocks the INFORMATION_SCHEMA.COLUMNS probe still used by
// the dependency/aux id-column re-key paths (dep_id_backfill.go).
func expectColumnExists(mock sqlmock.Sqlmock, present bool) {
	n := 0
	if present {
		n = 1
	}
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
}

// expectContentHashColumnExists mocks the idempotent ensureContentHashColumn
// probe, reporting that the content_hash column already exists (so no ALTER
// runs). The probe is a single-table SHOW COLUMNS, not an
// INFORMATION_SCHEMA scan.
func expectContentHashColumnExists(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SHOW COLUMNS FROM \w+ LIKE 'content_hash'`).
		WillReturnRows(showColumnsRows("content_hash"))
}

func expectScalar(mock sqlmock.Sqlmock, query, column string, value any) {
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WillReturnRows(sqlmock.NewRows([]string{column}).AddRow(value))
}

// expectCursorProbe mocks the existence probe that migrationSource.currentVersion
// issues before it ever reads the cursor table: the schemata read proving the
// session has a usable current database, then the SHOW TABLES listing. The
// probe was added by be-bv7x so a not-yet-created cursor table never poisons
// the pooled Dolt session with a failing statement.
func expectCursorProbe(mock sqlmock.Sqlmock, table string, exists bool) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	expectShowTable(mock, table, exists)
}

func expectDoltStatusRows(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("(?s)SELECT s\\.table_name, s\\.staged\\s+FROM dolt_status s").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}))
}

// expectDirtyGuardRefusal mocks a MigrateUp invocation that walks up to the
// #4566 pre-flight guard and gets refused: the cursor is one migration behind,
// `issues` is dirty in the working set, and the pending (latest) migration
// touches `issues`. This is the interrupted-fresh-bootstrap shape from
// gastownhall/beads#5012 — a previous attempt's step debris, read by a retry.
// It relies on the latest migration touching `issues`; if a future latest
// migration stops doing so, sqlmock will fail loudly on the unexpected query
// flow and this helper should dirty a table that migration does touch.
// eventsFlipVersion is 0062_events_dolt_ignore, the migration whose body
// drops and recreates `events`. The dirty-guard shape below needs a pending
// migration that touches the dirty table, so the mocked cursor is pinned just
// below THIS version rather than to an offset from LatestVersion() — an offset
// silently stops covering 0062 the moment anything newer lands (it did, when
// 0063/0064 arrived).
const eventsFlipVersion = 62

func expectDirtyGuardRefusal(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	expectDirtyGuardRefusalAtSetting(t, mock, 0, nil)
}

// expectDirtyGuardRefusalAtSetting is expectDirtyGuardRefusal with an explicit
// session dolt_transaction_commit value (see expectTransactionCommitSuspend):
// a non-zero value additionally expects the pass's entry SET and exit
// restoration straddling the refusal. restoreErr, when non-nil, is the error
// the restoration itself fails with.
func expectDirtyGuardRefusalAtSetting(t *testing.T, mock sqlmock.Sqlmock, transactionCommit int, restoreErr error) {
	t.Helper()

	expectDirtyGuardMainIntersection(t, mock, transactionCommit)
	// The ignored series is intersected before either series migrates
	// (#5816); no ignored cursor table here, so its read stops at the
	// existence probe and the merged list is the DirtyTablesError.
	expectCursorProbe(mock, "ignored_schema_migrations", false)
	if transactionCommit != 0 {
		// The deferred restoration runs as the pass unwinds from the
		// refusal (#4470): it is the mocked flow's last statement.
		expectTransactionCommitRestore(mock, transactionCommit, restoreErr)
	}
}

// expectDirtyGuardMainIntersection is expectDirtyGuardRefusalAtSetting up to
// and including the main series' pending-migration intersection, which finds
// `events`; the ignored series' read is the next statement.
func expectDirtyGuardMainIntersection(t *testing.T, mock sqlmock.Sqlmock, transactionCommit int) {
	t.Helper()

	cursor := eventsFlipVersion - 1

	expectIgnorePatternSeedNoop(mock, cursor)
	// #4356: the open-time untrack reconcile runs right after the seed and
	// before the no-work short-circuit. On a healthy database it is two reads
	// and no writes.
	expectIgnoredCursorHealNoop(mock)
	// migrationWorkNeeded: main cursor behind -> work needed (short-circuits).
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	expectTransactionCommitSuspend(mock, transactionCommit)
	// dirtyBeforeAll: `events` dirty (working set only, not staged).
	expectDoltStatusDirtyEvents(mock)
	// Nothing staged -> no unstage exec; seed was a no-op -> no seed commit.
	// committableDirtyTables re-reads dolt_status (ignored tables excluded).
	expectDoltStatusDirtyEvents(mock)
	// MigrateUp captures the pre-pass main cursor up front now (it drives the
	// aux-rekey dirtyBefore exemption); the guard refusal is still reached
	// before the main migrations run.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	// auxRekeyExemptTables: read the ignored cursor, then each pass's clone-local
	// re-key state. No ignored cursor table and no local_metadata here, so
	// nothing is exempted — in particular the dirty `events` aux table stays in
	// dirtyBefore and still trips the pending-0062 guard below.
	expectCursorProbe(mock, "ignored_schema_migrations", false)
	for range auxRekeyPasses {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	// pendingMigrationDirtyTables: cursor read, then pending 0062's SQL
	// touches `events`.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
}

func expectDoltStatusDirtyEvents(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("(?s)SELECT s\\.table_name, s\\.staged\\s+FROM dolt_status s").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}).AddRow("events", false))
}

const (
	testBootstrapEndpoint    = "tcp:127.0.0.1:3307"
	testBootstrapServerUUID  = "11111111-2222-3333-4444-555555555555"
	testBootstrapInitialHead = "abcdefghijklmnopqrstuvwx12345678"
)

func testFreshBootstrapHealCapability() *FreshBootstrapHealCapability {
	return &FreshBootstrapHealCapability{
		endpoint:     testBootstrapEndpoint,
		serverUUID:   testBootstrapServerUUID,
		databaseName: "testdb",
		initialHead:  testBootstrapInitialHead,
	}
}

func expectFreshBootstrapIdentityMatch(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
		WillReturnRows(sqlmock.NewRows([]string{"database", "server_uuid"}).
			AddRow("testdb", testBootstrapServerUUID))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_log WHERE commit_hash = ?")).
		WithArgs(testBootstrapInitialHead).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
}

// TestMigrateUpWithLockDirtyGuardStaysFatalWithoutHeal pins the default
// behavior: without WithFreshBootstrapHeal, the #4566 guard refusal surfaces
// as *DirtyTablesError and no DOLT_RESET runs (sqlmock's ordered expectations
// fail the test on any unexpected reset call).
func TestMigrateUpWithLockDirtyGuardStaysFatalWithoutHeal(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	expectConvergedFastPathMiss(mock, "testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	expectDirtyGuardRefusal(t, mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb", WithDatabaseSelector(testDatabaseSelector))
	if applied != 0 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUpWithLock() error = %v, want *DirtyTablesError", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockFreshBootstrapHealResetsAndRetries is the unit-level
// regression for gastownhall/beads#5012: with WithFreshBootstrapHeal (the
// caller created the database within this init), a #4566 guard refusal is
// healed under the held migration lock — DOLT_RESET('--hard') discards the
// interrupted bootstrap's working-set debris and the pass re-runs to
// completion on the same session. The discard-first read at the top of the
// locked pass finds a clean working set here (the leading empty dolt_status),
// so the heal this pins is the guard-triggered backstop; the discard-first
// unit below covers the other order.
func TestMigrateUpWithLockFreshBootstrapHealResetsAndRetries(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first finds the working set clean and does nothing.
	expectDoltStatusRows(mock)
	// First MigrateUp: refused by the dirty guard.
	expectDirtyGuardRefusal(t, mock)
	// Heal: re-read the debris fresh, revalidate the exact database
	// incarnation, spend one unit of the capability's reset budget, and
	// discard the bootstrap debris on the same locked session; the post-reset
	// clean check finds no new-table debris.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	expectDoltStatusRows(mock)
	// Second MigrateUp: clean working set, one pending migration applies.
	expectOnePendingMigration(t, mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(testFreshBootstrapHealCapability(), testBootstrapEndpoint))
	if err != nil {
		t.Fatalf("MigrateUpWithLock() error = %v", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockFreshBootstrapHealDiscardsDebrisBeforePass pins
// discard-first (#8681, Approach 5): under heal authority the interrupted
// working set is discarded BEFORE the pass runs, so the #4566 guard never sees
// the debris at all — no refusal, no backstop, one reset, and the pass that
// follows starts clean.
func TestMigrateUpWithLockFreshBootstrapHealDiscardsDebrisBeforePass(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first: the retry finds the interrupted attempt's debris, and the
	// CREATE-winner's incarnation proof authorizes discarding it.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	// Post-reset clean check: no new-table debris survived.
	expectDoltStatusRows(mock)
	// The pass then runs on a clean working set and applies the one pending
	// migration. It never reads a dirty events row.
	expectOnePendingMigration(t, mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	capability := testFreshBootstrapHealCapability()
	applied, err := MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(capability, testBootstrapEndpoint))
	if err != nil {
		t.Fatalf("MigrateUpWithLock() error = %v", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
	}
	if got := capability.FreshBootstrapResetCount(); got != 1 {
		t.Fatalf("capability reset count = %d, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockFreshBootstrapHealRetriesAbortedReset covers the reset
// the server aborts rather than refuses. Treating that abort as final would
// strand the interrupted bootstrap on DirtyTablesError for good; the heal has
// to finish on a later attempt of the same authorized reset (one budget unit
// no matter how many attempts that reset needs).
func TestMigrateUpWithLockFreshBootstrapHealRetriesAbortedReset(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first finds the working set clean; the heal this pins is the
	// guard-triggered backstop.
	expectDoltStatusRows(mock)
	expectDirtyGuardRefusal(t, mock)
	// The backstop re-reads the debris before it authorizes the reset.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	// The abort Dolt actually produces: a server-side Error 1105 raised about a
	// millisecond in, on a session that is fine before and after it.
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
		WillReturnError(errors.New("Error 1105 (HY000): context canceled"))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	// Post-reset clean check, then the pass.
	expectDoltStatusRows(mock)
	expectOnePendingMigration(t, mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	capability := testFreshBootstrapHealCapability()
	applied, err := MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(capability, testBootstrapEndpoint))
	if err != nil {
		t.Fatalf("MigrateUpWithLock() error = %v, want the retried reset to heal", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
	}
	if got := capability.FreshBootstrapResetCount(); got != 1 {
		t.Fatalf("capability reset count = %d, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockFreshBootstrapHealResetFailureStaysFatal pins the other
// half: retrying is bounded, and a reset the server keeps refusing still fails
// the migration with both the original refusal and the reset error. sqlmock's
// ordered expectations fail the test on a fourth attempt.
func TestMigrateUpWithLockFreshBootstrapHealResetFailureStaysFatal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first finds the working set clean; the heal this pins is the
	// guard-triggered backstop.
	expectDoltStatusRows(mock)
	expectDirtyGuardRefusal(t, mock)
	// The backstop re-reads the debris before it authorizes the reset.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	for range freshBootstrapResetAttempts {
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
			WillReturnError(errors.New("reset refused"))
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	_, err = MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(testFreshBootstrapHealCapability(), testBootstrapEndpoint))
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUpWithLock() error = %v, want the original *DirtyTablesError joined in", err)
	}
	if !strings.Contains(err.Error(), "reset refused") {
		t.Fatalf("MigrateUpWithLock() error = %v, want the reset failure reported", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// expectIgnoredSentinelProbes mocks the schema lookups currentVersion issues
// to confirm a non-zero ignored cursor against the schema it claims (gh 5033):
// a SHOW TABLES probe per sentinel and floored table (showTableExists), then
// per sentinel column its carrier table's existence and a SHOW COLUMNS read
// (expectSentinelColumnProbe). None of them uses INFORMATION_SCHEMA, whose
// predicates Dolt does not push down, because all of them run on every store
// open. They fire only for a non-zero cursor, in ignoredSource's table then
// floored-table then column sentinel order.
func expectIgnoredSentinelProbes(mock sqlmock.Sqlmock, present bool) {
	for _, table := range ignoredSource.sentinelTables {
		expectShowTable(mock, table, present)
	}
	if present {
		for _, st := range ignoredSource.sentinelFlooredTables {
			expectShowTable(mock, st.table, true)
		}
		for _, sc := range ignoredSource.sentinelColumns {
			expectSentinelColumnProbe(mock, sc, true, true)
		}
	}
}

// expectShowTable mocks one showTableExists probe: the database's unfiltered
// SHOW TABLES listing, which holds table only when it exists. An absent table
// is a listing without it, never a zero count. The listing always carries an
// unrelated table, so a probe that took any row as presence fails.
func expectShowTable(mock sqlmock.Sqlmock, table string, exists bool) {
	rows := sqlmock.NewRows([]string{"Tables_in_testdb"}).AddRow("issues")
	if exists {
		rows.AddRow(table)
	}
	mock.ExpectQuery("^SHOW TABLES$").WillReturnRows(rows)
}

func TestMigrateUpWithLockFreshBootstrapHealProbeFailuresStayFatal(t *testing.T) {
	tests := []struct {
		name        string
		endpoint    string
		expectProbe func(sqlmock.Sqlmock)
	}{
		{
			name:     "endpoint mismatch",
			endpoint: "tcp:127.0.0.1:9999",
		},
		{
			name:     "identity query failure",
			endpoint: testBootstrapEndpoint,
			expectProbe: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
					WillReturnError(errors.New("identity probe failed"))
			},
		},
		{
			name:     "database mismatch",
			endpoint: testBootstrapEndpoint,
			expectProbe: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
					WillReturnRows(sqlmock.NewRows([]string{"database", "server_uuid"}).
						AddRow("replacement", testBootstrapServerUUID))
			},
		},
		{
			name:     "server mismatch",
			endpoint: testBootstrapEndpoint,
			expectProbe: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
					WillReturnRows(sqlmock.NewRows([]string{"database", "server_uuid"}).
						AddRow("testdb", "replacement-server"))
			},
		},
		{
			name:     "ancestry query failure",
			endpoint: testBootstrapEndpoint,
			expectProbe: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
					WillReturnRows(sqlmock.NewRows([]string{"database", "server_uuid"}).
						AddRow("testdb", testBootstrapServerUUID))
				mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_log WHERE commit_hash = ?")).
					WithArgs(testBootstrapInitialHead).
					WillReturnError(errors.New("ancestry probe failed"))
			},
		},
		{
			name:     "initial head missing from ancestry",
			endpoint: testBootstrapEndpoint,
			expectProbe: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid")).
					WillReturnRows(sqlmock.NewRows([]string{"database", "server_uuid"}).
						AddRow("testdb", testBootstrapServerUUID))
				mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_log WHERE commit_hash = ?")).
					WithArgs(testBootstrapInitialHead).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("create sql mock: %v", err)
			}
			defer db.Close()

			ctx := context.Background()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin mock connection: %v", err)
			}
			defer conn.Close()

			lockName := MigrationLockName("testdb")
			mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
				WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
				WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
			// Discard-first finds the working set clean, so the probes this
			// table fails are the backstop's. The backstop re-reads the debris
			// before it authorizes anything.
			expectDoltStatusRows(mock)
			expectDirtyGuardRefusal(t, mock)
			expectDoltStatusDirtyEvents(mock)
			if tt.expectProbe != nil {
				tt.expectProbe(mock)
			}
			mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
				WithArgs(lockName).
				WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

			capability := testFreshBootstrapHealCapability()
			applied, err := MigrateUpWithLock(ctx, conn, "testdb",
				WithFreshBootstrapHeal(capability, tt.endpoint))
			if applied != 0 {
				t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
			}
			var dirtyErr *DirtyTablesError
			if !errors.As(err, &dirtyErr) {
				t.Fatalf("MigrateUpWithLock() error = %v, want original *DirtyTablesError", err)
			}
			if err != dirtyErr {
				t.Fatalf("MigrateUpWithLock() wrapped or replaced DirtyTablesError: %T %v", err, err)
			}
			if capability.FreshBootstrapResetCount() != 0 {
				t.Fatal("failed identity probe spent reset budget")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// TestMigrateUpWithLockFreshBootstrapHealBudgetCapsResets pins the #8681
// budget: a capability shared across an outer retry loop may run at most
// freshBootstrapHealMaxResets destructive resets — an init under load can
// lose several attempts in a row, and each retry must discard the last one's
// debris again — but the (max+1)-th authorization is refused before it costs
// the locked session a single probe, and the caller gets the guard's typed
// refusal back. Replaces the #5012 one-shot test: the spent-capability half
// is the fourth call below, the reset-then-transient shape the first three.
func TestMigrateUpWithLockFreshBootstrapHealBudgetCapsResets(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	capability := testFreshBootstrapHealCapability()
	option := WithFreshBootstrapHeal(capability, testBootstrapEndpoint)

	// freshBootstrapHealMaxResets outer retries, each: discard the last
	// attempt's debris (one budget unit), then fail transiently inside the
	// pass — the shape that causes the next outer retry.
	expectOneTransientDiscardAttempt := func() {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
			WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
		expectDoltStatusDirtyEvents(mock)
		expectFreshBootstrapIdentityMatch(mock)
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
			WillReturnRows(sqlmock.NewRows([]string{"status"}))
		expectDoltStatusRows(mock)
		// The reset returns to the HEAD expectDirtyGuardRefusal's cursor
		// pins. The rerun repeats main's unconditional ignore-pattern seed and
		// the #4356 reconcile gate before reaching migrationWorkNeeded, where
		// the injected transient failure occurs.
		expectIgnorePatternSeedNoop(mock, eventsFlipVersion-1)
		expectIgnoredCursorHealNoop(mock)
		expectCursorProbe(mock, "schema_migrations", true)
		expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", eventsFlipVersion-1)
		expectTransactionCommitRead(mock, 0)
		mock.ExpectQuery("(?s)SELECT s\\.table_name, s\\.staged\\s+FROM dolt_status s").
			WillReturnError(errors.New("connection reset"))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
			WithArgs(lockName).
			WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))
	}
	for range freshBootstrapHealMaxResets {
		expectOneTransientDiscardAttempt()
		if _, err := MigrateUpWithLock(ctx, conn, "testdb", option); err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("MigrateUpWithLock() error = %v, want transient rerun failure", err)
		}
	}
	if got := capability.FreshBootstrapResetCount(); got != freshBootstrapHealMaxResets {
		t.Fatalf("capability reset count = %d, want %d", got, freshBootstrapHealMaxResets)
	}

	// The budget is spent: the next discard-first reads the debris but the
	// authorization refuses BEFORE any probe, the pass's guard refuses, and
	// the backstop's re-read meets the same spent budget. The original
	// *DirtyTablesError comes back unwrapped, with no fourth reset.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	expectDoltStatusDirtyEvents(mock)
	expectDirtyGuardRefusal(t, mock)
	expectDoltStatusDirtyEvents(mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb", option)
	if applied != 0 {
		t.Fatalf("final MigrateUpWithLock() applied = %d, want 0", applied)
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("final MigrateUpWithLock() error = %v, want original *DirtyTablesError", err)
	}
	if err != dirtyErr {
		t.Fatalf("final MigrateUpWithLock() wrapped or replaced DirtyTablesError: %T %v", err, err)
	}
	if got := capability.FreshBootstrapResetCount(); got != freshBootstrapHealMaxResets {
		t.Fatalf("capability reset count after spent budget = %d, want %d", got, freshBootstrapHealMaxResets)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// expectMigrateConsentReads mocks checkMigrateConsent's reads when no consent
// is held: the main cursor once for the fresh-database exemption, and again
// for the pending count.
func expectMigrateConsentReads(mock sqlmock.Sqlmock, cursor int) {
	for range 2 {
		expectCursorProbe(mock, "schema_migrations", true)
		expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	}
}

// TestMigrateUpWithLockFreshBootstrapHealIsMigrateConsent pins that heal
// authority is consent for MigrateUp's own gate, not just for the caller's
// migration gate. A retried server bootstrap finds the non-zero cursor its
// first pass left behind, and server-mode `bd init` records no local consent,
// so a version-only consent check would refuse the init the database it just
// created. Both migration passes are covered; sqlmock's ordered expectations
// fail either case on a consent read.
func TestMigrateUpWithLockFreshBootstrapHealIsMigrateConsent(t *testing.T) {
	cases := map[string]func(t *testing.T, mock sqlmock.Sqlmock){
		"partially migrated": func(t *testing.T, mock sqlmock.Sqlmock) {
			expectOnePendingMigration(t, mock)
		},
		"partially migrated with dirty debris": func(t *testing.T, mock sqlmock.Sqlmock) {
			// Discard-first sees the debris before the pass ever reaches the
			// #4566 guard, discards it, and the consented pass runs clean.
			expectDoltStatusDirtyEvents(mock)
			expectFreshBootstrapIdentityMatch(mock)
			mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
				WillReturnRows(sqlmock.NewRows([]string{"status"}))
			expectDoltStatusRows(mock)
			expectOnePendingMigration(t, mock)
		},
	}
	for name, expectPasses := range cases {
		t.Run(name, func(t *testing.T) {
			failOnSwallowedAdvisory(t)
			resetConsentState(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("create sql mock: %v", err)
			}
			defer db.Close()

			ctx := context.Background()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin mock connection: %v", err)
			}
			defer conn.Close()

			lockName := MigrationLockName("testdb")
			mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
				WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
				WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
			expectPasses(t, mock)
			mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
				WithArgs(lockName).
				WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

			applied, err := MigrateUpWithLock(ctx, conn, "testdb",
				WithFreshBootstrapHeal(testFreshBootstrapHealCapability(), testBootstrapEndpoint))
			if err != nil {
				t.Fatalf("MigrateUpWithLock() error = %v", err)
			}
			if applied != 1 {
				t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// TestMigrateUpWithLockRefusesUnconsentedMigration is the control for the
// test above: the same behind database, opened without heal authority or
// consent, is refused under the lock before any write, and the lock is still
// released.
func TestMigrateUpWithLockRefusesUnconsentedMigration(t *testing.T) {
	failOnSwallowedAdvisory(t)
	resetConsentState(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	lockName := MigrationLockName("testdb")
	expectConvergedFastPathMiss(mock, "testdb")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	expectMigrateConsentReads(mock, LatestVersion()-1)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb", WithDatabaseSelector(testDatabaseSelector))
	if applied != 0 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
	}
	var consentErr *MigrateConsentError
	if !errors.As(err, &consentErr) {
		t.Fatalf("MigrateUpWithLock() error = %v, want *MigrateConsentError", err)
	}
	if consentErr.CurrentVersion != LatestVersion()-1 || consentErr.Pending != 1 {
		t.Fatalf("refusal = v%d with %d pending, want v%d with 1 pending",
			consentErr.CurrentVersion, consentErr.Pending, LatestVersion()-1)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockMigrationGate pins where WithMigrationGate's callback
// sits: after the lock and after locked preparation (so the gate reads a
// prepared, selected database), before MigrateUp (so a refusal applies no
// migration), and inside the deferred release (so refusing cannot leak the
// lock).
func TestMigrateUpWithLockMigrationGate(t *testing.T) {
	t.Run("refusal stops before MigrateUp and releases the lock", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("create sql mock: %v", err)
		}
		defer db.Close()

		ctx := context.Background()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin mock connection: %v", err)
		}
		defer conn.Close()

		lockName := MigrationLockName("testdb")
		expectConvergedFastPathMiss(mock, "testdb")
		mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
			WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
		// No migration statements between here and the release: the refusal
		// must land before MigrateUp issues its first one.
		mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
			WithArgs(lockName).
			WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

		refusal := &RemoteMigrateGateError{CurrentVersion: 1, LatestVersion: 2, Pending: 1, Decision: gateDecisionSharedNoRemote}
		prepared := 0
		gated := 0
		applied, err := MigrateUpWithLock(ctx, conn, "testdb",
			WithDatabaseSelector(testDatabaseSelector),
			WithLockedPreparation("tcp:test", func(context.Context, *sql.Conn) (*FreshBootstrapHealCapability, error) {
				prepared++
				if gated != 0 {
					t.Error("the gate ran before locked preparation; it must read a prepared database")
				}
				return nil, nil
			}),
			WithMigrationGate(func(context.Context, *sql.Conn) error {
				gated++
				return refusal
			}))
		if applied != 0 {
			t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
		}
		if prepared != 1 || gated != 1 {
			t.Fatalf("preparation calls = %d, gate calls = %d, want 1 and 1", prepared, gated)
		}
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr != refusal {
			t.Fatalf("MigrateUpWithLock() error = %v, want the gate refusal unwrapped", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	// Regression: the gate must not fire on an init that CREATED this
	// database. Gating on the version alone was not enough — a first pass that
	// died part-way leaves a non-zero cursor, so the retry read "existing
	// database, migrations pending" and the init refused to finish migrating
	// the database it had just created (caught by uow's #5012 self-heal test).
	// Heal authority is the durable proof of creation, so it is what the skip
	// keys on.
	t.Run("fresh-bootstrap heal authority skips the gate", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("create sql mock: %v", err)
		}
		defer db.Close()

		ctx := context.Background()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin mock connection: %v", err)
		}
		defer conn.Close()

		lockName := MigrationLockName("testdb")
		mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
			WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
		expectOnePendingMigration(t, mock)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
			WithArgs(lockName).
			WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

		gated := 0
		applied, err := MigrateUpWithLock(ctx, conn, "testdb",
			WithFreshBootstrapHeal(testFreshBootstrapHealCapability(), testBootstrapEndpoint),
			WithMigrationGate(func(context.Context, *sql.Conn) error {
				gated++
				return errors.New("the gate must not run on a database this init created")
			}))
		if err != nil {
			t.Fatalf("MigrateUpWithLock() error = %v", err)
		}
		if applied != 1 {
			t.Fatalf("MigrateUpWithLock() applied = %d, want 1", applied)
		}
		if gated != 0 {
			t.Fatalf("gate calls = %d, want 0 — creating a database is consent for its schema", gated)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("converged fast path never reaches the gate", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("create sql mock: %v", err)
		}
		defer db.Close()

		ctx := context.Background()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin mock connection: %v", err)
		}
		defer conn.Close()

		expectConvergedProbe(mock, "testdb")

		gated := 0
		applied, err := MigrateUpWithLock(ctx, conn, "testdb",
			WithDatabaseSelector(testDatabaseSelector),
			WithMigrationGate(func(context.Context, *sql.Conn) error {
				gated++
				return errors.New("the gate must not run on a converged database")
			}))
		if err != nil {
			t.Fatalf("MigrateUpWithLock() error = %v", err)
		}
		if applied != 0 {
			t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
		}
		if gated != 0 {
			t.Fatalf("gate calls = %d, want 0 — the steady-state open must cost the gate nothing", gated)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})
}

// TestMigrateUpMergesMainAndIgnoredDirtyTables pins the #5816 refusal shape:
// both series are intersected with the committable dirty set before either
// migrates, and a table both touch (`events`: main 0062 drops and recreates
// it, ignored 0019 creates it) is named once in the sorted list.
func TestMigrateUpMergesMainAndIgnoredDirtyTables(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	expectDirtyGuardRefusal(t, mock)
	applied, err := MigrateUp(ctx, conn)
	if applied != 0 {
		t.Fatalf("MigrateUp() applied = %d, want 0", applied)
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUp() error = %v (%T), want *DirtyTablesError", err, err)
	}
	if !slices.Equal(dirtyErr.Tables, []string{"events"}) {
		t.Fatalf("DirtyTablesError.Tables = %v, want [events]", dirtyErr.Tables)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpIgnoredReadFailureKeepsTheMainRefusal pins the precedence the
// #5816 reordering keeps: the ignored series is now read before the main
// refusal returns, and when that read fails while the main series already
// refuses, MigrateUp still returns the typed refusal the reconcile opens
// recover from, not the untyped read error.
func TestMigrateUpIgnoredReadFailureKeepsTheMainRefusal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	expectDirtyGuardMainIntersection(t, mock, 0)
	// The ignored cursor's existence probe fails.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
		WillReturnError(errors.New("connection reset"))
	applied, err := MigrateUp(ctx, conn)
	if applied != 0 {
		t.Fatalf("MigrateUp() applied = %d, want 0", applied)
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUp() error = %v (%T), want *DirtyTablesError", err, err)
	}
	if !slices.Equal(dirtyErr.Tables, []string{"events"}) {
		t.Fatalf("DirtyTablesError.Tables = %v, want [events]", dirtyErr.Tables)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
