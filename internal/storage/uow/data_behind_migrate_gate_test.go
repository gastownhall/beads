package uow

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// dataBehindCurrent is a schema cursor at or above the convergence floor
// (schema.LastNonDeterministicMigration) and below this binary's latest, so the
// smart gate reaches the equal-version first-mover arm with migrations still
// pending — the only arm where the #6575 ancestry check runs.
const dataBehindCurrent = 65

// expectHeadContentHashProbes mocks the shape probes ReadMigrationContentHashes
// issues before its HEAD read when the cursor is fully present: the be-bv7x
// cursor-existence probe, then the content_hash column.
func expectHeadContentHashProbes(mock sqlmock.Sqlmock) {
	expectCursorProbe(mock, "schema_migrations", true)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM schema_migrations LIKE 'content_hash'")).
		WillReturnRows(sqlmock.NewRows([]string{"Field"}).AddRow("content_hash"))
}

// expectSmartGateDataBehindRoute mocks the smart router's reads for a clone
// that is LEVEL with the cached remote ref on schema and BEHIND it in data:
// the local hashes, the active branch, the remote ref's hashes (identical, so
// no skew and the same max version), and finally the ahead/behind commit
// counts the #6575 check reads through the injected adopter.
//
// The last query is the one that did not happen before this fix: with a nil
// adopter localDataBehind short-circuits, so the route ended at
// smartAutoMigrate and the refusal reported shared-store instead.
func expectSmartGateDataBehindRoute(mock sqlmock.Sqlmock, ahead, behind int) {
	hashes := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"version", "content_hash"}).
			AddRow(dataBehindCurrent-1, "hash-a").
			AddRow(dataBehindCurrent, "hash-b")
	}
	ref := "remotes/origin/main"

	// The local cursor's shape probes (be-bv7x) precede the HEAD read.
	expectHeadContentHashProbes(mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version, content_hash FROM schema_migrations")).
		WillReturnRows(hashes())
	mock.ExpectQuery(regexp.QuoteMeta("SELECT active_branch()")).
		WillReturnRows(sqlmock.NewRows([]string{"branch"}).AddRow("main"))
	mock.ExpectQuery(regexp.QuoteMeta(fmt.Sprintf("SHOW TABLES AS OF '%s' LIKE 'schema_migrations'", ref))).
		WillReturnRows(sqlmock.NewRows([]string{"table"}).AddRow("schema_migrations"))
	mock.ExpectQuery(regexp.QuoteMeta(fmt.Sprintf("SHOW COLUMNS FROM schema_migrations AS OF '%s' LIKE 'content_hash'", ref))).
		WillReturnRows(sqlmock.NewRows([]string{"column"}).AddRow("content_hash"))
	mock.ExpectQuery(regexp.QuoteMeta(fmt.Sprintf("SELECT version, content_hash FROM schema_migrations AS OF '%s'", ref))).
		WillReturnRows(hashes())
	// versioncontrolops.LocalAheadBehind — reached only through a wired
	// AheadBehind callback.
	mock.ExpectQuery(`FROM dolt_log AS OF`).
		WillReturnRows(sqlmock.NewRows([]string{"ahead", "behind"}).AddRow(ahead, behind))
}

// TestInitSchemaProxiedDataBehind covers the proxied/`bd serve` open path's
// half of gastownhall/beads#6575.
//
// The store-open gate on this path passed a nil adopter, so localDataBehind
// had no ancestry fact to read and the route could never emit smartDataBehind.
// A proxied clone that was level on schema and behind in data therefore
// reported the blunt shared-store refusal — whose body is the designated-
// migrator recipe, `bd migrate --force` then `bd dolt push`. In this state that
// recipe IS the #6368 wedge the stop exists to prevent, so the refusal was safe
// (the shared arm suppresses the auto-migrate either way) while the guidance it
// printed was not.
func TestInitSchemaProxiedDataBehind(t *testing.T) {
	// newProxiedProvider returns a provider over a fresh mock with the two
	// escape hatches pinned off, so the gate is reached on its own merits.
	newProxiedProvider := func(t *testing.T) (*doltSQLProvider, sqlmock.Sqlmock) {
		t.Helper()
		t.Setenv(schema.AllowRemoteMigrateEnv, "0")
		t.Setenv(schema.SmartGateEnv, "1")
		t.Cleanup(func() {
			schema.SetSharedMigrateConsent(false)
			schema.SetForceAllowRemoteMigrate(false)
		})
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("create sql mock: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return &doltSQLProvider{
			defaultBranch:     defaultBranch,
			db:                db,
			serverEndpoint:    "tcp:127.0.0.1:3306",
			proxiedServerMode: true,
		}, mock
	}

	t.Run("routes to the data-behind stop instead of the blunt shared-store one", func(t *testing.T) {
		p, mock := newProxiedProvider(t)

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 2)
		// Nothing between the route and the lock release: the refusal must land
		// before MigrateUp issues its first statement.
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("initSchema() error = %T (%v), want *schema.RemoteMigrateGateError", err, err)
		}
		if !gateErr.IsDataBehind() {
			t.Fatalf("FallbackReason = %q, Decision = %q — want the #6575 data-behind stop",
				gateErr.FallbackReason, gateErr.Decision)
		}
		if !gateErr.Shared {
			t.Error("Shared = false; this provider only ever serves a shared database")
		}
		if !gateErr.Proxied {
			t.Error("Proxied = false; every refusal from this provider is a proxied-server-mode refusal")
		}

		// The finding, stated as an assertion: the body an operator reads must
		// not hand them the migrate-in-place recipe while they are still behind.
		body := gateErr.UserMessage()
		for _, forbidden := range []string{"bd migrate --force\n", "designated migrator"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("proxied data-behind body still prescribes %q:\n%s", forbidden, body)
			}
		}
		if !strings.Contains(body, schema.DataBehindRemedyCommand) {
			t.Errorf("body must name the pull:\n%s", body)
		}
		// ...and because `bd dolt pull` is refused at the proxied front door,
		// the body has to say where it can actually be run.
		for _, want := range []string{"proxied-server mode", "proxy.dolt_pull.unsupported", "server host"} {
			if !strings.Contains(body, want) {
				t.Errorf("proxied body missing %q:\n%s", want, body)
			}
		}
		// The env hatch is not the only consent surface that stays reachable
		// here: the proxied capability registry keys on the command path and
		// permits `migrate schema`, so the forced schema verb gets through too
		// (pinned in cmd/bd by TestProxyMaintenanceAllowsTheSharedConsentVerb).
		// Both are read by forceOrEnvConsent before this stop is routed, so a
		// warning that names only the refused bare `bd migrate --force` leaves
		// the wedge reachable on exactly this topology.
		for _, want := range []string{schema.AllowRemoteMigrateEnv + "=1", schema.SharedConsentCommandForced} {
			if !strings.Contains(body, want) {
				t.Errorf("proxied body must warn about the reachable consent surface %q:\n%s", want, body)
			}
		}

		opts := gateErr.Options()
		if len(opts) != 2 || opts[0].ID != "pull-first-on-server-host" {
			t.Fatalf("Options() = %+v, want the host-qualified pull plus the consent step", opts)
		}
		for _, o := range opts {
			for _, c := range o.Commands {
				if c == "bd migrate --force" || c == "bd bootstrap" {
					t.Errorf("option %q offers %q, measured not to work in this state", o.ID, c)
				}
			}
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	// The counterfactual for the topology flag. This same provider is the one
	// `bd serve` builds for a SERVER-mode workspace, where `bd dolt pull` is
	// not refused — telling that operator to go find another machine would be
	// the same class of wrong guidance in the other direction.
	t.Run("a server-mode open keeps the runnable-here remedy", func(t *testing.T) {
		p, mock := newProxiedProvider(t)
		p.proxiedServerMode = false

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 2)
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("initSchema() error = %T (%v), want *schema.RemoteMigrateGateError", err, err)
		}
		if !gateErr.IsDataBehind() {
			t.Fatalf("FallbackReason = %q — the stop itself is topology-independent", gateErr.FallbackReason)
		}
		if gateErr.Proxied {
			t.Error("Proxied = true for a server-mode open")
		}
		if body := gateErr.UserMessage(); strings.Contains(body, "server host") {
			t.Errorf("server-mode body must keep the runnable-here pull:\n%s", body)
		}
		if id := gateErr.Options()[0].ID; id != "pull-first" {
			t.Errorf("server-mode pull option id = %q, want %q", id, "pull-first")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	// A managed-local proxied workspace runs `bd dolt pull` itself, so the
	// refusal carries PullRunsHere and names the plain pull, with no refusal
	// and no server host.
	t.Run("a managed-local open names the pull that runs here", func(t *testing.T) {
		p, mock := newProxiedProvider(t)
		p.pullRunsHere = true

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 2)
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) || !gateErr.IsDataBehind() {
			t.Fatalf("initSchema() error = %v, want the data-behind stop", err)
		}
		if !gateErr.Proxied || !gateErr.PullRunsHere {
			t.Errorf("Proxied = %v, PullRunsHere = %v, want both set", gateErr.Proxied, gateErr.PullRunsHere)
		}
		body := gateErr.UserMessage()
		for _, refused := range []string{"proxy.dolt_pull.unsupported", "server host"} {
			if strings.Contains(body, refused) {
				t.Errorf("managed-local body names %q:\n%s", refused, body)
			}
		}
		if id := gateErr.Options()[0].ID; id != "pull-first" {
			t.Errorf("managed-local pull option id = %q, want pull-first", id)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("a level clone is unaffected", func(t *testing.T) {
		// The counterfactual for the wiring: same route, behind == 0. Reading
		// the ancestry must not turn a genuine first-mover into a data-behind
		// stop — it stays the shared-store refusal it was before this fix.
		p, mock := newProxiedProvider(t)

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 0)
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("initSchema() error = %T (%v), want *schema.RemoteMigrateGateError", err, err)
		}
		if gateErr.IsDataBehind() {
			t.Error("a level clone must not reach the data-behind stop")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("read-only open prints the pull-first block, not the consent template", func(t *testing.T) {
		// readThroughRefusedMigration's blunt-fallback template names the
		// shared consent verb. For this stop that verb is doubly wrong: the
		// remedy is the pull, and a remote-backed shared store never reads the
		// bare verb's consent at all (schema.SharedConsentCommandForced).
		p, mock := newProxiedProvider(t)
		p.readOnly = true

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 1, 2) // diverged shape
		expectLockRelease(mock, lockName)
		mock.ExpectExec(regexp.QuoteMeta("USE `beads`")).
			WillReturnResult(sqlmock.NewResult(0, 0))
		expectIssuesProjection(mock, dataBehindCurrent, "")

		var initErr error
		stderr := captureStderr(t, func() {
			initErr = p.initSchema(context.Background(), "beads")
		})
		if initErr != nil {
			t.Fatalf("initSchema() error = %v, want nil — reads keep working on the old schema", initErr)
		}
		for _, want := range []string{
			"Read-only command", "without migrating",
			schema.DataBehindRemedyCommand, "MERGES", "server host",
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("read-through warning missing %q:\n%s", want, stderr)
			}
		}
		// Two-sided: the template's "run 'bd migrate schema'" line must be gone
		// for this stop. Scrub the forms that DO work first — every forced form
		// contains the bare verb as a substring.
		scrubbed := strings.ReplaceAll(stderr, schema.SharedConsentCommandForcedGlobal, "")
		scrubbed = strings.ReplaceAll(scrubbed, schema.SharedConsentCommandForced, "")
		if strings.Contains(scrubbed, schema.SharedConsentCommand) {
			t.Errorf("read-through still prescribes the bare consent verb:\n%s", stderr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("read-only open on a schema its reads cannot query fails with the pull-first stop", func(t *testing.T) {
		// gastownhall/beads#6656: the proxied front door refuses the bare
		// `bd migrate schema`, and its refusal sends the operator to a read
		// command to see this stop before forcing. On a schema without a
		// projected column (arrival_seq, every 1.3.4 database) the read cannot
		// run, and it must fail with the stop, not with a drift error alone.
		p, mock := newProxiedProvider(t)
		p.readOnly = true

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 1, 2)
		expectLockRelease(mock, lockName)
		mock.ExpectExec(regexp.QuoteMeta("USE `beads`")).
			WillReturnResult(sqlmock.NewResult(0, 0))
		expectIssuesProjection(mock, dataBehindCurrent, "arrival_seq")

		var initErr error
		stderr := captureStderr(t, func() {
			initErr = p.initSchema(context.Background(), "beads")
		})
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(initErr, &gateErr) || !gateErr.IsDataBehind() || !gateErr.Proxied {
			t.Fatalf("initSchema() error = %v, want the proxied data-behind stop", initErr)
		}
		if !schema.IsSchemaBehindError(initErr) {
			t.Errorf("initSchema() error = %v, want the drift kept in the chain", initErr)
		}
		if strings.Contains(stderr, "continuing on schema") {
			t.Errorf("the refused read still announced that it carries on:\n%s", stderr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("read-only open on a level clone names the forced route, not the bare verb", func(t *testing.T) {
		// The blunt shared-store stop, which a level remote-backed clone
		// reaches, reads through with the template. On this proxied workspace
		// the front door refuses the bare verb (gastownhall/beads#6656), so
		// the template names the forced one.
		p, mock := newProxiedProvider(t)
		p.readOnly = true

		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 0)
		expectLockRelease(mock, lockName)
		mock.ExpectExec(regexp.QuoteMeta("USE `beads`")).
			WillReturnResult(sqlmock.NewResult(0, 0))
		expectIssuesProjection(mock, dataBehindCurrent, "")

		var initErr error
		stderr := captureStderr(t, func() {
			initErr = p.initSchema(context.Background(), "beads")
		})
		if initErr != nil {
			t.Fatalf("initSchema() error = %v, want nil: reads keep working on the old schema", initErr)
		}
		for _, want := range []string{
			"Read-only command", "without migrating",
			"'" + schema.SharedConsentCommandForced + "'", "library client", "bd dolt push",
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("read-through warning missing %q:\n%s", want, stderr)
			}
		}
		scrubbed := strings.ReplaceAll(stderr, schema.SharedConsentCommandForced, "")
		if strings.Contains(scrubbed, schema.SharedConsentCommand) {
			t.Errorf("read-through prescribes the bare consent verb the front door refuses:\n%s", stderr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})
}

// TestDataBehindAdopterWiring pins the shape of the injected adopter, not just
// its effect. Only AheadBehind is wired: it is the complete #6575 predicate,
// while leaving IsStrictAncestor/WorkingSetClean nil keeps routeAdoptFastForward
// returning false, so the remote-AHEAD arm on this path keeps the plain adopt
// directive it had before. FastForward must stay nil — it is a WRITE that would
// promote the schema for every co-resident client of this server.
func TestDataBehindAdopterWiring(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		a := dataBehindAdopter(readOnly, nil)
		if a.Refresh != nil {
			t.Error("Refresh must stay nil on an open that is not a remote-sync open")
		}
		if a.ExplicitPull {
			t.Error("ExplicitPull must stay false: a proxied pull never adopts a migrated remote")
		}
		if a.AheadBehind == nil {
			t.Fatal("AheadBehind must be wired; it is the whole point of the injection")
		}
		if a.FastForward != nil {
			t.Error("FastForward must stay nil: a fast-forward here promotes the schema for every co-resident client")
		}
		if a.IsStrictAncestor != nil || a.WorkingSetClean != nil {
			t.Error("IsStrictAncestor/WorkingSetClean must stay nil so the remote-ahead arm is unchanged")
		}
		if a.ReadOnly != readOnly {
			t.Errorf("ReadOnly = %v, want %v", a.ReadOnly, readOnly)
		}
	}
}

// expectRefreshFetch mocks the one-shot fetch a remote-sync open's Refresh
// runs before the smart gate reads the cached ref: the active branch, then
// DOLT_FETCH of that branch from origin (with '--user' when user is set).
func expectRefreshFetch(mock sqlmock.Sqlmock, user string, fetchErr error) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT active_branch()")).
		WillReturnRows(sqlmock.NewRows([]string{"branch"}).AddRow("main"))
	var q *sqlmock.ExpectedQuery
	if user != "" {
		q = mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH('--user', ?, ?, ?)")).WithArgs(user, "origin", "main")
	} else {
		q = mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH(?, ?)")).WithArgs("origin", "main")
	}
	if fetchErr != nil {
		q.WillReturnError(fetchErr)
		return
	}
	q.WillReturnRows(sqlmock.NewRows([]string{"success"}).AddRow(1))
}

// TestInitSchemaRemoteSyncOpen covers the proxied open of `bd dolt pull`
// (WithRemoteSyncOpen). It tolerates exactly the #6575 data-behind stop,
// whose remedy is that pull: it warns with the server store's text, attaches
// at the current schema and migrates nothing. Every other refusal still
// fails the open, and an open without the option still fails on that stop.
// With a refresh remote the adopter fetches once before the smart gate reads
// the cached ref, and never adopts.
func TestInitSchemaRemoteSyncOpen(t *testing.T) {
	newProvider := func(t *testing.T, refreshRemote string) (*doltSQLProvider, sqlmock.Sqlmock) {
		t.Helper()
		t.Setenv(schema.AllowRemoteMigrateEnv, "0")
		t.Setenv(schema.SmartGateEnv, "1")
		t.Setenv("DOLT_REMOTE_USER", "")
		t.Cleanup(func() {
			schema.SetSharedMigrateConsent(false)
			schema.SetForceAllowRemoteMigrate(false)
		})
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("create sql mock: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return &doltSQLProvider{
			defaultBranch:     defaultBranch,
			db:                db,
			serverEndpoint:    "tcp:127.0.0.1:3306",
			proxiedServerMode: true,
			pullRunsHere:      true,
			remoteSyncOpen:    true,
			refreshRemote:     refreshRemote,
		}, mock
	}

	t.Run("tolerates the data-behind stop: warns, attaches, migrates nothing", func(t *testing.T) {
		p, mock := newProvider(t, "")
		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 1, 2)
		expectLockRelease(mock, lockName)
		// The attach, and nothing after it: no readable-drift check, no
		// migration statement.
		mock.ExpectExec(regexp.QuoteMeta("USE `beads`")).
			WillReturnResult(sqlmock.NewResult(0, 0))

		var initErr error
		stderr := captureStderr(t, func() {
			initErr = p.initSchema(context.Background(), "beads")
		})
		if initErr != nil {
			t.Fatalf("initSchema() error = %v, want nil: the pull's open continues past its own remedy's stop", initErr)
		}
		want := (&schema.RemoteMigrateGateError{
			CurrentVersion: dataBehindCurrent, LatestVersion: schema.LatestVersion(),
			Pending: schema.LatestVersion() - dataBehindCurrent, FallbackReason: "data-behind",
			DataDiverged: true, Shared: true, Proxied: true, PullRunsHere: true,
		}).RemoteSyncOpenWarning()
		if stderr != want {
			t.Errorf("warning =\n%s\nwant the shared remote-sync text:\n%s", stderr, want)
		}
		for _, refused := range []string{"proxy.dolt_pull.unsupported", "server host"} {
			if strings.Contains(stderr, refused) {
				t.Errorf("managed-local warning names %q:\n%s", refused, stderr)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("without the option the data-behind stop still fails the open", func(t *testing.T) {
		p, mock := newProvider(t, "")
		p.remoteSyncOpen = false
		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 2)
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) || !gateErr.IsDataBehind() {
			t.Fatalf("initSchema() error = %v, want the data-behind stop", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("another stop still fails the open", func(t *testing.T) {
		// A level clone: the blunt shared-store stop, which a pull cannot
		// resolve.
		p, mock := newProvider(t, "")
		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectSmartGateDataBehindRoute(mock, 0, 0)
		expectLockRelease(mock, lockName)

		var initErr error
		stderr := captureStderr(t, func() {
			initErr = p.initSchema(context.Background(), "beads")
		})
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(initErr, &gateErr) || gateErr.IsDataBehind() || gateErr.Decision != "" {
			t.Fatalf("initSchema() error = %v, want the blunt stop", initErr)
		}
		if !gateErr.Proxied || !gateErr.PullRunsHere {
			t.Errorf("Proxied = %v, PullRunsHere = %v, want both set on a managed-local open", gateErr.Proxied, gateErr.PullRunsHere)
		}
		if strings.Contains(stderr, "Remote-sync command") {
			t.Errorf("a refusal the pull cannot resolve was warned past:\n%s", stderr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("a refresh remote fetches before the smart gate reads the ref", func(t *testing.T) {
		for _, user := range []string{"", "remote-user"} {
			t.Run("user="+user, func(t *testing.T) {
				p, mock := newProvider(t, "origin")
				t.Setenv("DOLT_REMOTE_USER", user)
				lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
				expectSharedGateProbe(mock, dataBehindCurrent, 1)
				// The fetch sits between the gate's probe and the smart
				// router's first read of the cached ref.
				expectRefreshFetch(mock, user, nil)
				expectSmartGateDataBehindRoute(mock, 0, 2)
				expectLockRelease(mock, lockName)
				mock.ExpectExec(regexp.QuoteMeta("USE `beads`")).
					WillReturnResult(sqlmock.NewResult(0, 0))

				var initErr error
				_ = captureStderr(t, func() {
					initErr = p.initSchema(context.Background(), "beads")
				})
				if initErr != nil {
					t.Fatalf("initSchema() error = %v, want the fresh data-behind stop tolerated", initErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("unmet SQL expectations: %v", err)
				}
			})
		}
	})

	t.Run("a failed refresh is reported on the refusal", func(t *testing.T) {
		p, mock := newProvider(t, "origin")
		lockName := expectBehindDatabaseThroughPreparation(mock, "beads", dataBehindCurrent)
		expectSharedGateProbe(mock, dataBehindCurrent, 1)
		expectRefreshFetch(mock, "", errors.New("could not reach https://user:secret@example.com/repo"))
		expectSmartGateDataBehindRoute(mock, 0, 0)
		expectLockRelease(mock, lockName)

		err := p.initSchema(context.Background(), "beads")
		var gateErr *schema.RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("initSchema() error = %v, want the gate's refusal", err)
		}
		if !strings.Contains(gateErr.RefreshError, "could not fetch origin") {
			t.Errorf("RefreshError = %q, want the failed fetch", gateErr.RefreshError)
		}
		if strings.Contains(gateErr.RefreshError, "secret") {
			t.Errorf("RefreshError = %q carries the remote's credentials", gateErr.RefreshError)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})
}

// TestRemoteSyncRefreshRunsOnce pins that the remote-sync Refresh fetches at
// most once per open: initSchema builds one and hands it to every backoff
// attempt, and a later call returns the first call's outcome without
// touching the connection. It is nil when no remote is named.
func TestRemoteSyncRefreshRunsOnce(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	if r := remoteSyncRefresh(true, ""); r != nil {
		t.Error("remoteSyncRefresh() != nil with no refresh remote")
	}
	if r := remoteSyncRefresh(false, "origin"); r != nil {
		t.Error("remoteSyncRefresh() != nil on an open that is not a remote-sync open")
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer db.Close()
	expectRefreshFetch(mock, "", errors.New("unreachable"))

	refresh := remoteSyncRefresh(true, "origin")
	first := refresh(context.Background(), db, "origin")
	second := refresh(context.Background(), db, "origin")
	if first == nil || second != first {
		t.Errorf("refresh() = %v then %v, want the same failure twice", first, second)
	}
	a := dataBehindAdopter(false, refresh)
	if a.Refresh == nil || a.ExplicitPull || a.FastForward != nil || a.IsStrictAncestor != nil || a.WorkingSetClean != nil {
		t.Errorf("remote-sync adopter = %+v, want only AheadBehind and Refresh wired", a)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestProviderOptionsRemoteSyncOpen pins WithRemoteSyncOpen, and that no
// option can mark a provider as fronting bd's own managed server: only
// NewDoltServerUOWProvider knows its backend.
func TestProviderOptionsRemoteSyncOpen(t *testing.T) {
	got := applyProviderOptions([]ProviderOption{WithRemoteSyncOpen("origin"), WithProxiedServerMode()})
	if !got.remoteSyncOpen || got.refreshRemote != "origin" || got.managedLocalBackend {
		t.Errorf("applyProviderOptions = %+v, want remoteSyncOpen with refresh origin and no managed-local backend", got)
	}
	if got := applyProviderOptions([]ProviderOption{WithRemoteSyncOpen("")}); !got.remoteSyncOpen || got.refreshRemote != "" {
		t.Errorf("applyProviderOptions(WithRemoteSyncOpen(\"\")) = %+v", got)
	}
	if !OpensForBeadWrites(WithRemoteSyncOpen("origin")) {
		t.Error("a remote-sync open writes beads: the pull merges them")
	}
}
