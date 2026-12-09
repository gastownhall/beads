package schema

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The tests in this file pin the #8681 observed-capability half of
// fresh-bootstrap heal: the authority an open that did NOT create the database
// earns by proving the database is an abandoned, unclaimed bootstrap, the
// re-authorization that proof must survive under the migration lock, and the
// guard's own fallback for callers that hold no capability at all. The
// CREATE-winner half (#5012) stays pinned in lock_test.go.

// expectShowTablesListing mocks one showTableExists probe with the EXACT
// listing given, unlike expectShowTable's always-carried "issues" row: the
// unclaimed probes read the same four tables the listing itself names, so a
// forced carrier row would make the "issues is absent" pristine shape
// unmockable.
func expectShowTablesListing(mock sqlmock.Sqlmock, tables ...string) {
	rows := sqlmock.NewRows([]string{"Tables_in_testdb"})
	for _, table := range tables {
		rows.AddRow(table)
	}
	mock.ExpectQuery("^SHOW TABLES$").WillReturnRows(rows)
}

// markerTables is the listing of a database whose first pass got far enough to
// create every table the unclaimed probes read but never claimed any of them.
var markerTables = []string{"comments", "config", "issues", "metadata", "wisps"}

// expectUnclaimedProbesClean mocks unclaimedBootstrapProbes on the
// interrupted-mid-step shape: all four marker tables present with their
// markers absent, issues and wisps empty, and no remotes.
func expectUnclaimedProbesClean(mock sqlmock.Sqlmock) {
	expectUnclaimedProbesCleanBody(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM dolt_remotes", "COUNT(*)", 0)
}

// expectUnclaimedProbesMetadataClaimed mocks the probes on a database whose
// metadata marker appeared between observation and the locked re-check: the
// very first row probe finds it, so nothing after it runs (AC-6's race).
func expectUnclaimedProbesMetadataClaimed(mock sqlmock.Sqlmock) {
	expectShowTablesListing(mock, markerTables...)
	expectScalar(mock, "SELECT COUNT(*) FROM metadata WHERE `key` = ?", "COUNT(*)", 1)
}

// expectObserveIdentity mocks the observer's identity read: the database, the
// server, and the HEAD the capability will bind its reset authorization to.
func expectObserveIdentity(mock sqlmock.Sqlmock, database string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()", "@@server_uuid", "DOLT_HASHOF('HEAD')"}).
			AddRow(database, testBootstrapServerUUID, testBootstrapInitialHead))
}

// expectConvergedWorkChain mocks migrationWorkNeeded answering false: both
// cursors at latest with their sentinels healthy, both content_hash columns
// present, and no custom-types/statuses backfill owed. This is every read the
// (w) condition issues when it has no DirtyTablesError trigger to lean on.
func expectConvergedWorkChain(mock sqlmock.Sqlmock) {
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	mock.ExpectQuery(`SHOW COLUMNS FROM ignored_schema_migrations LIKE 'content_hash'`).
		WillReturnRows(showColumnsRows("content_hash"))
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "COUNT(*)", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "COUNT(*)", 1)
}

// expectDoltStatusTables mocks one committableDirtyTables read naming exactly
// the given tables, all working-set (not staged).
func expectDoltStatusTables(mock sqlmock.Sqlmock, tables ...string) {
	rows := sqlmock.NewRows([]string{"table_name", "staged"})
	for _, table := range tables {
		rows.AddRow(table, false)
	}
	mock.ExpectQuery("(?s)SELECT s\\.table_name, s\\.staged\\s+FROM dolt_status s").
		WillReturnRows(rows)
}

func testObservedFreshBootstrapHealCapability() *FreshBootstrapHealCapability {
	capability := testFreshBootstrapHealCapability()
	capability.observed = true
	return capability
}

// TestObserveUnclaimedBootstrapHealCapability pins who the observed capability
// is issued to (gastownhall/beads#8681): a database that is unclaimed,
// remote-free, and behind on work — pristine or interrupted mid-step — earns
// the authority; any identity marker, any issue or wisp row, any remote, or a
// converged database does not, and a probe error is reported rather than
// silently treated as either answer.
func TestObserveUnclaimedBootstrapHealCapability(t *testing.T) {
	tests := []struct {
		name string
		mock func(sqlmock.Sqlmock)
		// wantCap: expect a capability with observed=true; wantErr: expect an
		// error whose text contains this substring. Neither: (nil, nil).
		wantCap bool
		wantErr string
	}{
		{
			name: "pristine",
			mock: func(mock sqlmock.Sqlmock) {
				// Nothing exists yet: every existence probe sees an empty
				// listing, and a missing table counts as absent.
				for range 4 {
					expectShowTablesListing(mock)
				}
				expectScalar(mock, "SELECT COUNT(*) FROM dolt_remotes", "COUNT(*)", 0)
				// Work needed: no cursor table at all.
				expectCursorProbe(mock, "schema_migrations", false)
				expectObserveIdentity(mock, "testdb")
			},
			wantCap: true,
		},
		{
			name: "interrupted mid-step and unclaimed",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesClean(mock)
				// Work needed: the main cursor sits below 0062, so atLatest
				// declines without reading the ignored series.
				expectCursorProbe(mock, "schema_migrations", true)
				expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", eventsFlipVersion-1)
				expectObserveIdentity(mock, "testdb")
			},
			wantCap: true,
		},
		{
			name: "claimed by metadata marker",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesMetadataClaimed(mock)
			},
		},
		{
			name: "claimed by config issue_prefix",
			mock: func(mock sqlmock.Sqlmock) {
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM metadata WHERE `key` = ?", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM config WHERE `key` = ?", "COUNT(*)", 1)
			},
		},
		{
			name: "claimed by an issue row",
			mock: func(mock sqlmock.Sqlmock) {
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM metadata WHERE `key` = ?", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM config WHERE `key` = ?", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM issues", "COUNT(*)", 3)
			},
		},
		{
			name: "claimed by a wisp row",
			mock: func(mock sqlmock.Sqlmock) {
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM metadata WHERE `key` = ?", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM config WHERE `key` = ?", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM issues", "COUNT(*)", 0)
				expectShowTablesListing(mock, markerTables...)
				expectScalar(mock, "SELECT COUNT(*) FROM wisps", "COUNT(*)", 1)
			},
		},
		{
			name: "remote configured",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesCleanExceptRemotes(mock, 2)
			},
		},
		{
			name: "already converged",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesClean(mock)
				expectConvergedWorkChain(mock)
			},
		},
		{
			name: "probe failure is reported",
			mock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("^SHOW TABLES$").WillReturnError(errors.New("catalog read failed"))
			},
			wantErr: "catalog read failed",
		},
		{
			name: "identity read failure is reported",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesClean(mock)
				expectCursorProbe(mock, "schema_migrations", true)
				expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", eventsFlipVersion-1)
				mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')")).
					WillReturnError(errors.New("identity read failed"))
			},
			wantErr: "identity read failed",
		},
		{
			name: "identity names a different database",
			mock: func(mock sqlmock.Sqlmock) {
				expectUnclaimedProbesClean(mock)
				expectCursorProbe(mock, "schema_migrations", true)
				expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", eventsFlipVersion-1)
				expectObserveIdentity(mock, "otherdb")
			},
			wantErr: `database is "otherdb", want "testdb"`,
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

			tt.mock(mock)
			capability, err := ObserveUnclaimedBootstrapHealCapability(ctx, conn, testBootstrapEndpoint, "testdb")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ObserveUnclaimedBootstrapHealCapability() error = %v, want containing %q", err, tt.wantErr)
				}
				if capability != nil {
					t.Fatalf("ObserveUnclaimedBootstrapHealCapability() capability = %+v alongside error, want nil", capability)
				}
			} else if err != nil {
				t.Fatalf("ObserveUnclaimedBootstrapHealCapability() error = %v", err)
			}
			if tt.wantCap {
				if capability == nil {
					t.Fatal("ObserveUnclaimedBootstrapHealCapability() capability = nil, want observed authority")
				}
				if !capability.observed {
					t.Fatal("capability.observed = false, want the observed marker that gates the (u)(r)(w)(d) re-authorization")
				}
				if capability.endpoint != testBootstrapEndpoint ||
					capability.serverUUID != testBootstrapServerUUID ||
					capability.databaseName != "testdb" ||
					capability.initialHead != testBootstrapInitialHead {
					t.Fatalf("capability bound to %+v, want the observed identity", capability)
				}
				if capability.FreshBootstrapResetCount() != 0 {
					t.Fatalf("capability reset count = %d at issue, want 0", capability.FreshBootstrapResetCount())
				}
			} else if tt.wantErr == "" && capability != nil {
				t.Fatalf("ObserveUnclaimedBootstrapHealCapability() capability = %v, want nil without error", capability)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// expectUnclaimedProbesCleanExceptRemotes is expectUnclaimedProbesClean with
// the remotes count the caller names — the (r) condition declines on any row.
func expectUnclaimedProbesCleanExceptRemotes(mock sqlmock.Sqlmock, remotes int) {
	expectUnclaimedProbesCleanBody(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM dolt_remotes", "COUNT(*)", remotes)
}

// expectUnclaimedProbesCleanBody is the (u) half of the clean probes.
func expectUnclaimedProbesCleanBody(mock sqlmock.Sqlmock) {
	expectShowTablesListing(mock, markerTables...)
	expectScalar(mock, "SELECT COUNT(*) FROM metadata WHERE `key` = ?", "COUNT(*)", 0)
	expectShowTablesListing(mock, markerTables...)
	expectScalar(mock, "SELECT COUNT(*) FROM config WHERE `key` = ?", "COUNT(*)", 0)
	expectShowTablesListing(mock, markerTables...)
	expectScalar(mock, "SELECT COUNT(*) FROM issues", "COUNT(*)", 0)
	expectShowTablesListing(mock, markerTables...)
	expectScalar(mock, "SELECT COUNT(*) FROM wisps", "COUNT(*)", 0)
}

// TestObserveUnclaimedBootstrapHealCapabilityRequiresNames pins that the
// observer refuses to issue authority it cannot bind: an empty endpoint or
// database name is an error before any probe runs.
func TestObserveUnclaimedBootstrapHealCapabilityRequiresNames(t *testing.T) {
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

	if _, err := ObserveUnclaimedBootstrapHealCapability(ctx, conn, "", "testdb"); err == nil {
		t.Fatal("ObserveUnclaimedBootstrapHealCapability(\"\") error = nil, want empty-endpoint refusal")
	}
	if _, err := ObserveUnclaimedBootstrapHealCapability(ctx, conn, testBootstrapEndpoint, ""); err == nil {
		t.Fatal("ObserveUnclaimedBootstrapHealCapability(database: \"\") error = nil, want empty-database refusal")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestDirtyTablesExplainedByRemainingWork pins condition (d): every committable
// dirty table must be named by the work this pass would still run. At cursor 48
// the first pending migration is 0049, whose ALTERs touch issues, wisps, and
// comments — the exact debris an interrupted first pass leaves — so that debris
// is explained while any fourth table is not, whoever wrote it.
func TestDirtyTablesExplainedByRemainingWork(t *testing.T) {
	tests := []struct {
		name  string
		dirty []string
		want  bool
	}{
		{name: "empty working set is trivially explained", dirty: nil, want: true},
		{name: "0049's own debris is explained", dirty: []string{"comments", "issues"}, want: true},
		{name: "wisps debris is explained", dirty: []string{"wisps"}, want: true},
		{name: "a foreign dirty table is not explained", dirty: []string{"issues", "operator_notes"}, want: false},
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

			dirty := make(map[string]dirtyTableState, len(tt.dirty))
			for _, table := range tt.dirty {
				dirty[table] = dirtyTableState{}
			}
			if len(dirty) > 0 {
				// mainSource.pendingMigrationDirtyTables: the cursor read
				// (48 leaves 0049+ pending), then the SQL scan itself.
				expectCursorProbe(mock, "schema_migrations", true)
				expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 48)
				// ignoredSource.pendingMigrationDirtyTables: no ignored cursor
				// table, so the series has nothing pending.
				expectCursorProbe(mock, "ignored_schema_migrations", false)
				// The aux-rekey exemption half: the main cursor again, then
				// the ignored pending list, then each pass's rekey state.
				expectCursorProbe(mock, "schema_migrations", true)
				expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 48)
				expectCursorProbe(mock, "ignored_schema_migrations", false)
				for range auxRekeyPasses {
					mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
						WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
				}
			}

			got, err := dirtyTablesExplainedByRemainingWork(ctx, conn, dirty)
			if err != nil {
				t.Fatalf("dirtyTablesExplainedByRemainingWork() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("dirtyTablesExplainedByRemainingWork(%v) = %v, want %v", tt.dirty, got, tt.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// TestHealUnclaimedBootstrapDebris pins the guard's own fallback for callers
// without a capability: it discards exactly an unclaimed bootstrap's
// first-pending-migration debris, and nothing else — a foreign dirty table, a
// claimed database, or a probe error each keeps today's refusal instead of a
// destructive reset.
func TestHealUnclaimedBootstrapDebris(t *testing.T) {
	t.Run("discards the interrupted first pass's debris", func(t *testing.T) {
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

		expectUnclaimedProbesClean(mock)
		// firstPendingMainMigrationSQL: cursor 48 leaves 0049 first.
		expectCursorProbe(mock, "schema_migrations", true)
		expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 48)
		// The fresh committable read: exactly 0049's tables.
		expectDoltStatusTables(mock, "comments", "issues")
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_RESET('--hard')")).
			WillReturnRows(sqlmock.NewRows([]string{"status"}))
		// The post-reset clean check finds nothing left to DOLT_CLEAN.
		expectDoltStatusRows(mock)

		var out bytes.Buffer
		orig := stderr
		stderr = &out
		t.Cleanup(func() { stderr = orig })

		healed, err := healUnclaimedBootstrapDebris(ctx, conn)
		if err != nil {
			t.Fatalf("healUnclaimedBootstrapDebris() error = %v", err)
		}
		if !healed {
			t.Fatal("healUnclaimedBootstrapDebris() healed = false, want the debris discarded")
		}
		if msg := out.String(); !strings.Contains(msg, "Discarding the interrupted first pass's working set (comments, issues)") {
			t.Fatalf("stderr = %q, want the discard notice naming the debris", msg)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("leaves debris the first pending migration cannot explain", func(t *testing.T) {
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

		expectUnclaimedProbesClean(mock)
		expectCursorProbe(mock, "schema_migrations", true)
		expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 48)
		// operator_notes is nobody's migration work; refusing it keeps the
		// operator's rows in the working set for the guard to speak up about.
		expectDoltStatusTables(mock, "issues", "operator_notes")

		var out bytes.Buffer
		orig := stderr
		stderr = &out
		t.Cleanup(func() { stderr = orig })

		healed, err := healUnclaimedBootstrapDebris(ctx, conn)
		if err != nil {
			t.Fatalf("healUnclaimedBootstrapDebris() error = %v", err)
		}
		if healed {
			t.Fatal("healUnclaimedBootstrapDebris() healed = true, want the foreign table to keep the refusal")
		}
		if msg := out.String(); strings.Contains(msg, "Discarding") {
			t.Fatalf("stderr = %q, want no discard notice", msg)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("leaves a claimed database alone", func(t *testing.T) {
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

		expectUnclaimedProbesMetadataClaimed(mock)

		healed, err := healUnclaimedBootstrapDebris(ctx, conn)
		if err != nil {
			t.Fatalf("healUnclaimedBootstrapDebris() error = %v", err)
		}
		if healed {
			t.Fatal("healUnclaimedBootstrapDebris() healed = true on a claimed database, want the refusal")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("fails closed on a probe error", func(t *testing.T) {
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

		mock.ExpectQuery("^SHOW TABLES$").WillReturnError(errors.New("catalog read failed"))

		healed, err := healUnclaimedBootstrapDebris(ctx, conn)
		if err != nil {
			t.Fatalf("healUnclaimedBootstrapDebris() error = %v, want the probe error swallowed into a refusal", err)
		}
		if healed {
			t.Fatal("healUnclaimedBootstrapDebris() healed = true despite a probe error, want fail-closed refusal")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})
}

// TestMigrateUpWithLockObservedHealRefusesWhenClaimedUnderLock pins the race
// AC-6 guards: the database earned observed authority at open time, a
// concurrent claim lands before the locked pass runs, and BOTH authorization
// sites — discard-first and the guard-triggered backstop — re-prove (u) and
// refuse, spending no budget and returning the guard's typed refusal.
func TestMigrateUpWithLockObservedHealRefusesWhenClaimedUnderLock(t *testing.T) {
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
	capability := testObservedFreshBootstrapHealCapability()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first reads the debris, then authorizeReset: incarnation probes
	// pass, the (u) re-probe finds the marker that landed since observation.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	expectUnclaimedProbesMetadataClaimed(mock)
	// Refused: the pass runs and its #4566 guard refuses.
	expectDirtyGuardRefusal(t, mock)
	// Backstop: the same fresh re-read, the same passing incarnation probes,
	// the same marker — refused again, original refusal returned.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	expectUnclaimedProbesMetadataClaimed(mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	applied, err := MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(capability, testBootstrapEndpoint))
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
	if got := capability.FreshBootstrapResetCount(); got != 0 {
		t.Fatalf("capability reset count = %d, want the claim race to spend no budget", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestMigrateUpWithLockObservedHealRefusesWhenConverged pins condition (w)
// without a trigger: observed authority must not reset a database whose
// migrations have finished — the dirty table is someone's working data now,
// not debris of a pass that never completed. The (w) probe runs because
// discard-first has no DirtyTablesError trigger to lean on, declines, and the
// pass runs converged without ever reaching the guard.
func TestMigrateUpWithLockObservedHealRefusesWhenConverged(t *testing.T) {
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
	capability := testObservedFreshBootstrapHealCapability()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, ?)")).
		WithArgs(lockName, migrationLockAcquireTimeoutSeconds).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	// Discard-first sees a dirty table, the incarnation and (u)(r) probes
	// pass, and (w) declines: no work is pending on this database.
	expectDoltStatusDirtyEvents(mock)
	expectFreshBootstrapIdentityMatch(mock)
	expectUnclaimedProbesClean(mock)
	expectConvergedWorkChain(mock)
	// The pass then runs as the consented pass it is, and converges without
	// touching the working set: seed noop, ignored-cursor heal noop, and the
	// same no-work chain again.
	expectIgnorePatternSeedNoop(mock, LatestVersion())
	expectIgnoredCursorHealNoop(mock)
	expectConvergedWorkChain(mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

	var out bytes.Buffer
	orig := stderr
	stderr = &out
	t.Cleanup(func() { stderr = orig })

	applied, err := MigrateUpWithLock(ctx, conn, "testdb",
		WithFreshBootstrapHeal(capability, testBootstrapEndpoint))
	if err != nil {
		t.Fatalf("MigrateUpWithLock() error = %v, want the converged pass to succeed", err)
	}
	if applied != 0 {
		t.Fatalf("MigrateUpWithLock() applied = %d, want 0", applied)
	}
	if got := capability.FreshBootstrapResetCount(); got != 0 {
		t.Fatalf("capability reset count = %d, want a converged database to refuse the reset", got)
	}
	if msg := out.String(); strings.Contains(msg, "Discarding") {
		t.Fatalf("stderr = %q, want no discard notice", msg)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
