package schema

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/steveyegge/beads/internal/debug"
)

const (
	migrationLockPrefix        = "bd_schema_init:"
	migrationLockNameMaxLength = 64
	// Keep this below the server-mode callers' retry budgets so a contended
	// lock wait can time out and still leave room for a real retry.
	migrationLockAcquireTimeoutSeconds = 5
	migrationLockCleanupTimeout        = 5 * time.Second
	// freshBootstrapResetAttempts bounds the heal path's DOLT_RESET retries.
	// Small on purpose: this is a last-chance recovery, not a general retry
	// budget, and a reset that is genuinely refused must still fail fast.
	freshBootstrapResetAttempts = 3
	// freshBootstrapHealMaxResets bounds the destructive resets one logical
	// open may run under a fresh-bootstrap heal capability, across every
	// outer retry. More than one is needed because a busy server can kill a
	// second pass the same way it killed the first (gastownhall/beads#8681);
	// a small bound keeps a pass that fails every time from resetting
	// forever.
	freshBootstrapHealMaxResets = 3
	// freshBootstrapResetRetryDelay spaces those attempts. The aborts this
	// absorbs land within a millisecond, so the delay only has to let the
	// session settle, not to wait out load.
	freshBootstrapResetRetryDelay = 50 * time.Millisecond
)

var (
	// ErrMigrationLockUnavailable marks transient failures to acquire the
	// per-database migration lock.
	ErrMigrationLockUnavailable = errors.New("schema migration lock unavailable")

	// ErrMigrationLockRelease marks uncertain lock cleanup after migrations.
	ErrMigrationLockRelease = errors.New("schema migration lock release failed")
)

// IsMigrationLockError reports whether err came from migration lock acquisition
// or cleanup and should be treated as retryable by callers with a retry budget.
func IsMigrationLockError(err error) bool {
	return errors.Is(err, ErrMigrationLockUnavailable) || errors.Is(err, ErrMigrationLockRelease)
}

// MigrationLockName returns a Dolt/MySQL named-lock key within the documented
// 64-byte limit while preserving readable names when they already fit.
func MigrationLockName(databaseName string) string {
	raw := migrationLockPrefix + databaseName
	if len(raw) <= migrationLockNameMaxLength {
		return raw
	}

	h := fnv.New64a()
	_, _ = h.Write([]byte(databaseName))
	return fmt.Sprintf("%s%016x", migrationLockPrefix, h.Sum64())
}

// MigrateLockOption configures MigrateUpWithLock.
type MigrateLockOption func(*migrateLockOptions)

type migrateLockOptions struct {
	freshBootstrapHeal *freshBootstrapHealRequest
	lockedPreparation  *lockedPreparationRequest
	databaseSelector   DatabaseSelector
	migrationGate      MigrationGate
}

type freshBootstrapHealRequest struct {
	capability *FreshBootstrapHealCapability
	endpoint   string
}

type lockedPreparationRequest struct {
	endpoint string
	fn       LockedPreparation
}

// LockedPreparation performs bootstrap work under MigrateUpWithLock's pinned
// connection and database-scoped migration lock. It may return a fresh
// bootstrap heal capability to enable the existing guarded recovery path.
type LockedPreparation func(context.Context, *sql.Conn) (*FreshBootstrapHealCapability, error)

// FreshBootstrapHealCapability is a bounded authorization to discard an
// interrupted bootstrap working set. It is bound to the exact endpoint,
// server, database, and initial Dolt commit observed immediately after a
// successful bare CREATE DATABASE. Its fields are intentionally private so a
// caller cannot manufacture authority from a boolean.
//
// A capability may be shared by the server-mode migration retry loop. An
// atomic reset counter ensures that the whole logical open attempts at most
// freshBootstrapHealMaxResets destructive resets, however many outer retries
// a run of transient errors causes.
//
// An observed capability (ObserveUnclaimedBootstrapHealCapability) carries the
// same identity binding but proves less at issue time: only that the database
// was an unclaimed bd bootstrap when `bd init` opened it. Every reset it
// authorizes therefore re-reads, on the locked session, that the database is
// still unclaimed, still has no remote, still has migration work left, and
// holds no dirty table the bd migration series does not own.
type FreshBootstrapHealCapability struct {
	endpoint     string
	serverUUID   string
	databaseName string
	initialHead  string
	observed     bool
	resets       atomic.Int32
	// passes counts MigrateUpWithLock passes run under this capability. A
	// created-database capability's first pass runs on the pristine database
	// it was captured from, so only its later passes (retries) can find an
	// earlier pass's debris to discard before migrating.
	passes atomic.Int32
}

// CaptureFreshBootstrapHealCapability records the identity of a database that
// the caller has just created with an exact, successful bare CREATE DATABASE.
// The database must still be pristine: one initial commit and an empty working
// set. Any uncertainty fails closed instead of issuing reset authority.
func CaptureFreshBootstrapHealCapability(
	ctx context.Context,
	conn *sql.Conn,
	endpoint string,
	expectedDatabase string,
) (*FreshBootstrapHealCapability, error) {
	if endpoint == "" {
		return nil, errors.New("schema: capture fresh-bootstrap identity: empty endpoint")
	}
	if expectedDatabase == "" {
		return nil, errors.New("schema: capture fresh-bootstrap identity: empty database name")
	}

	var databaseName, serverUUID, initialHead string
	if err := conn.QueryRowContext(ctx,
		"SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')",
	).Scan(&databaseName, &serverUUID, &initialHead); err != nil {
		return nil, fmt.Errorf("schema: capture fresh-bootstrap identity: %w", err)
	}
	if databaseName != expectedDatabase {
		return nil, fmt.Errorf("schema: capture fresh-bootstrap identity: database is %q, want %q", databaseName, expectedDatabase)
	}
	if serverUUID == "" {
		return nil, errors.New("schema: capture fresh-bootstrap identity: empty server UUID")
	}
	if initialHead == "" {
		return nil, errors.New("schema: capture fresh-bootstrap identity: empty initial HEAD")
	}

	var commitCount, dirtyCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_log").Scan(&commitCount); err != nil {
		return nil, fmt.Errorf("schema: verify fresh-bootstrap history: %w", err)
	}
	if commitCount != 1 {
		return nil, fmt.Errorf("schema: verify fresh-bootstrap history: got %d commits, want 1", commitCount)
	}
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_status").Scan(&dirtyCount); err != nil {
		return nil, fmt.Errorf("schema: verify fresh-bootstrap working set: %w", err)
	}
	if dirtyCount != 0 {
		return nil, fmt.Errorf("schema: verify fresh-bootstrap working set: got %d dirty entries, want 0", dirtyCount)
	}

	return &FreshBootstrapHealCapability{
		endpoint:     endpoint,
		serverUUID:   serverUUID,
		databaseName: databaseName,
		initialHead:  initialHead,
	}, nil
}

// ObserveUnclaimedBootstrapHealCapability is `bd init`'s counterpart to
// CaptureFreshBootstrapHealCapability for a database that already existed
// when init opened it: one the operator pre-created with CREATE DATABASE
// before `bd init --external`, or one an earlier init created and then died
// in the middle of bootstrapping (gastownhall/beads#8681).
//
// It returns a capability only when the database is an unclaimed bd
// bootstrap: no _project_id in metadata, no issue_prefix in config, no
// issue or wisp rows, no Dolt remote, and migration work still pending. Init
// writes its identity rows only after its open has finished migrating, so a
// database a completed init has claimed never qualifies, and nothing in an
// unclaimed one is user data a reset could lose. Anything else returns
// (nil, nil); a probe error returns it, and callers fail closed on both.
//
// The capability is bound to the identity and HEAD observed here, and every
// reset it authorizes re-checks these conditions under the migration lock.
func ObserveUnclaimedBootstrapHealCapability(
	ctx context.Context,
	conn *sql.Conn,
	endpoint string,
	expectedDatabase string,
) (*FreshBootstrapHealCapability, error) {
	if endpoint == "" {
		return nil, errors.New("schema: observe unclaimed bootstrap: empty endpoint")
	}
	if expectedDatabase == "" {
		return nil, errors.New("schema: observe unclaimed bootstrap: empty database name")
	}

	var databaseName, serverUUID, initialHead string
	if err := conn.QueryRowContext(ctx,
		"SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')",
	).Scan(&databaseName, &serverUUID, &initialHead); err != nil {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: %w", err)
	}
	if databaseName != expectedDatabase {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: database is %q, want %q", databaseName, expectedDatabase)
	}
	if serverUUID == "" {
		return nil, errors.New("schema: observe unclaimed bootstrap identity: empty server UUID")
	}
	if initialHead == "" {
		return nil, errors.New("schema: observe unclaimed bootstrap identity: empty HEAD")
	}

	unclaimed, err := unclaimedBootstrap(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: %w", err)
	}
	if !unclaimed {
		return nil, nil
	}
	workNeeded, err := migrationWorkNeeded(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: %w", err)
	}
	if !workNeeded {
		return nil, nil
	}

	return &FreshBootstrapHealCapability{
		endpoint:     endpoint,
		serverUUID:   serverUUID,
		databaseName: databaseName,
		initialHead:  initialHead,
		observed:     true,
	}, nil
}

// bootstrapClaimProbes are the rows whose presence means a database is no
// longer an unfinished bd bootstrap: init's project identity (written after
// its open completes) and any issue or wisp. A missing table counts as no row.
var bootstrapClaimProbes = []struct {
	table string
	query string
}{
	{"metadata", "SELECT 1 FROM metadata WHERE `key` = '_project_id' LIMIT 1"},
	{"config", "SELECT 1 FROM config WHERE `key` = 'issue_prefix' LIMIT 1"},
	{"issues", "SELECT 1 FROM issues LIMIT 1"},
	{"wisps", "SELECT 1 FROM wisps LIMIT 1"},
}

// unclaimedBootstrap reports whether the session's database carries no claim
// marker (bootstrapClaimProbes) and no Dolt remote. Remotes are checked apart
// from row counts: an empty database with a remote can still fork the schema
// from its peers (#4259), so it is never treated as bd's own debris.
func unclaimedBootstrap(ctx context.Context, db DBConn) (bool, error) {
	tables, err := currentDatabaseTables(ctx, db)
	if err != nil {
		return false, err
	}
	for _, probe := range bootstrapClaimProbes {
		if _, ok := tables[probe.table]; !ok {
			continue
		}
		var one int
		err := db.QueryRowContext(ctx, probe.query).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return false, fmt.Errorf("probing %s: %w", probe.table, err)
		default:
			return false, nil
		}
	}
	var remotes int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_remotes").Scan(&remotes); err != nil {
		return false, fmt.Errorf("probing dolt_remotes: %w", err)
	}
	return remotes == 0, nil
}

// currentDatabaseTables lists the session database's tables once, so the
// claim probes never query a table that does not exist yet (a statement
// error would poison nothing here, but would read as a probe failure).
func currentDatabaseTables(ctx context.Context, db DBConn) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, "SHOW TABLES")
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	tables := make(map[string]struct{})
	for rows.Next() {
		dest := make([]any, len(cols))
		var name string
		dest[0] = &name
		for i := 1; i < len(dest); i++ {
			dest[i] = new(sql.RawBytes)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("listing tables: %w", err)
		}
		tables[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	return tables, nil
}

// bdMigrationsOwnTable reports whether any numbered bd migration, main or
// ignored series, names table. A dirty table no migration names cannot be
// debris from bd's own bootstrap (an operator's table, say), so an observed
// capability never discards a working set that holds one. The whole series
// is consulted, not only the pending tail: a step that recorded its cursor
// row but died before its per-step commit leaves its tables dirty with the
// step no longer pending, and that is still bd's own debris.
func bdMigrationsOwnTable(table string) (bool, error) {
	for _, src := range []migrationSource{mainSource, ignoredSource} {
		for _, mf := range src.list() {
			data, err := src.files.ReadFile(src.dir + "/" + mf.name)
			if err != nil {
				return false, fmt.Errorf("reading migration %s: %w", mf.name, err)
			}
			if migrationSQLTouchesTable(string(data), table) {
				return true, nil
			}
		}
	}
	return false, nil
}

// stillUnclaimedBootstrap re-authorizes an observed capability on the locked
// session immediately before a reset. trigger is the error that prompted the
// reset, nil for the discard-before-migrate path. Any probe error is false.
func stillUnclaimedBootstrap(ctx context.Context, conn *sql.Conn, trigger error) bool {
	unclaimed, err := unclaimedBootstrap(ctx, conn)
	if err != nil || !unclaimed {
		return false
	}
	var guardErr *DirtyTablesError
	ownGuard := errors.As(trigger, &guardErr)
	if !ownGuard {
		workNeeded, err := migrationWorkNeeded(ctx, conn)
		if err != nil || !workNeeded {
			return false
		}
	}
	dirty, err := committableDirtyTables(ctx, conn)
	if err != nil {
		return false
	}
	for table := range dirty {
		if ownGuard && slices.Contains(guardErr.Tables, table) {
			continue
		}
		owned, err := bdMigrationsOwnTable(table)
		if err != nil || !owned {
			return false
		}
	}
	return true
}

// WithFreshBootstrapHeal enables the fresh-bootstrap self-heal for the #4566
// dirty-table guard (gastownhall/beads#5012). The capability must have been
// captured immediately after this logical open's exact CREATE DATABASE, and
// endpoint must identify the connection pool used for migration. Before any
// DOLT_RESET, MigrateUpWithLock revalidates the capability against the pinned,
// locked session and draws one reset from its budget atomically.
func WithFreshBootstrapHeal(capability *FreshBootstrapHealCapability, endpoint string) MigrateLockOption {
	return func(o *migrateLockOptions) {
		o.freshBootstrapHeal = &freshBootstrapHealRequest{
			capability: capability,
			endpoint:   endpoint,
		}
	}
}

// WithLockedPreparation configures bootstrap work that must execute after the
// migration lock is acquired and before migrations run. A non-nil capability
// returned by fn enables the existing fresh-bootstrap recovery path.
func WithLockedPreparation(endpoint string, fn LockedPreparation) MigrateLockOption {
	return func(o *migrateLockOptions) {
		o.lockedPreparation = &lockedPreparationRequest{endpoint: endpoint, fn: fn}
	}
}

// DatabaseSelector puts a pinned session on databaseName for the pre-lock
// convergence probe and returns the identifier-quoted name the probe uses to
// schema-qualify its reads. Returning an error, like everything else in the
// probe, fails closed onto the locked path.
//
// It is injected rather than implemented here on purpose. Selecting a database
// and quoting an identifier belong to the DDL repository in
// internal/storage/domain/db — but that package's own test suite migrates a
// scratch database with this package, so a schema -> domain/db import compiles
// as a library and then fails the domain/db TEST build with "import cycle not
// allowed in test". Inverting the dependency lets the one caller that needs
// the probe to reach an unselected session hand in the repository's real
// implementation, so the fast path still issues preparation's exact statement
// without this package depending on it.
type DatabaseSelector func(ctx context.Context, conn DBConn, databaseName string) (quotedName string, err error)

// MigrationGate decides whether MigrateUpWithLock may apply the migrations it
// found pending. A non-nil error refuses the migration and is returned to the
// caller unchanged, so a typed refusal (*RemoteMigrateGateError) survives
// errors.As at the CLI boundary.
type MigrationGate func(context.Context, *sql.Conn) error

// WithMigrationGate installs a pre-migration gate for callers whose migration
// runs entirely inside MigrateUpWithLock — the proxied/`bd serve` provider,
// which has no separate pre-open gate hook of the kind internal/storage/dolt
// runs in its own retry loop.
//
// It runs after the migration lock is acquired and after any locked
// preparation, immediately before MigrateUp. That placement is the whole
// design:
//
//   - the steady-state alreadyConverged fast path above returns before the
//     lock is ever taken, so a converged open pays the gate zero statements;
//   - preparation has already CREATEd and USEd the database, so a fresh
//     bootstrap reads CurrentVersion == 0 and passes (creating a database is
//     consent for its schema);
//   - a refusal propagates out through the deferred lock release, so refusing
//     cannot leak the lock.
func WithMigrationGate(fn MigrationGate) MigrateLockOption {
	return func(o *migrateLockOptions) {
		o.migrationGate = fn
	}
}

// WithDatabaseSelector lets the convergence probe put the pinned session on
// the target database itself.
//
// Without it the probe cannot issue USE, so it declines unless the session is
// already on databaseName — correct for callers whose pool DSN already names
// the database (internal/storage/dolt). The proxied CLI open is the caller
// that needs it: it pins its schema-init pool with an EMPTY DSN database and
// USEs only inside the locked preparation, so an uninjected probe would read
// NULL from DATABASE() and decline on every single invocation, which is
// exactly the defect this option exists to close.
func WithDatabaseSelector(fn DatabaseSelector) MigrateLockOption {
	return func(o *migrateLockOptions) {
		o.databaseSelector = fn
	}
}

// MigrateUpWithLock serializes schema migrations for a single Dolt sql-server
// database. conn must be a pinned *sql.Conn because MySQL/Dolt named locks are
// session-scoped; GET_LOCK, migrations, and RELEASE_LOCK must run on the same
// server session. Embedded Dolt intentionally uses bare MigrateUp because it
// relies on the embedded driver's file/concurrency controls instead of
// sql-server session locks.
func MigrateUpWithLock(ctx context.Context, conn *sql.Conn, databaseName string, opts ...MigrateLockOption) (applied int, err error) {
	var o migrateLockOptions
	for _, opt := range opts {
		opt(&o)
	}

	// Steady-state fast path. In the overwhelmingly common case the database
	// is already at this binary's schema and the whole locked pass is a probe
	// that finds nothing to do — but running that probe under the
	// database-scoped GET_LOCK serialized every bd invocation on a shared Dolt
	// server behind every other one (96.7% lock saturation on an 18-seat rig;
	// see alreadyConverged). Answer the same question first, without the lock,
	// and take the lock only on the path that can actually migrate.
	//
	// Skipped when the caller carries fresh-bootstrap heal authority: that
	// capability is issued only to the init that just created the database, so
	// there is nothing converged to detect and the bootstrap path stays
	// exactly as it was. A caller's locked preparation is skipped only once
	// alreadyConverged has proved the database already existed and put the
	// session on it — preparation's CREATE DATABASE would then have failed
	// with "database exists" and captured no authority, and its USE is the
	// statement alreadyConverged itself issued.
	if o.freshBootstrapHeal == nil {
		converged, convergedErr := alreadyConverged(ctx, conn, databaseName, o.databaseSelector)
		switch {
		case convergedErr != nil:
			// Advisory only: the probe fails closed onto the locked path
			// below, so this is never fatal. But a silently discarded error is
			// a fast path that has quietly stopped firing — the exact failure
			// mode that leaves the GET_LOCK saturation this exists to remove
			// looking like a mystery. Say so where BD_DEBUG/-v can see it.
			debug.Logf("schema: convergence fast path unavailable for %q, taking the migration lock: %v\n",
				databaseName, convergedErr)
		case converged:
			return 0, nil
		}
	}

	lockName := MigrationLockName(databaseName)
	if err := AcquireMigrationLock(ctx, conn, lockName); err != nil {
		return 0, err
	}
	defer func() {
		if releaseErr := ReleaseMigrationLock(conn, lockName); releaseErr != nil {
			if err != nil {
				// Two %w verbs keep errors.Is/As working for both errors
				// without errors.Join's separator newline, primary first.
				err = fmt.Errorf("%w (lock release also failed: %w)", err, releaseErr)
			} else {
				err = errors.Join(err, releaseErr)
			}
		}
	}()
	if o.lockedPreparation != nil && o.lockedPreparation.fn != nil {
		capability, preparationErr := o.lockedPreparation.fn(ctx, conn)
		if preparationErr != nil {
			return 0, preparationErr
		}
		if capability != nil {
			o.freshBootstrapHeal = &freshBootstrapHealRequest{
				capability: capability,
				endpoint:   o.lockedPreparation.endpoint,
			}
		}
	}

	// Fresh-bootstrap heal authority is proof that THIS logical open performed
	// the exact bare CREATE DATABASE for the incarnation now being migrated —
	// so creating it was consent for its schema, and the gate has nothing to
	// protect. Checking the capability rather than re-reading the version is
	// what makes that hold across a retry: a first pass that died part-way
	// leaves a non-zero cursor behind, and a version-only test would then have
	// the init refuse to finish migrating the database it just created.
	if o.migrationGate != nil && o.freshBootstrapHeal == nil {
		if gateErr := o.migrationGate(ctx, conn); gateErr != nil {
			return 0, gateErr
		}
	}

	// The same authority is consent for MigrateUp's own gate, which is that
	// version-only test: an init that never sets local consent would otherwise
	// be refused the retry of its own interrupted bootstrap.
	migrate := MigrateUp
	if o.freshBootstrapHeal != nil {
		migrate = migrateUpConsented
	}

	// Discard before migrating. A pass that inherits an interrupted pass's
	// debris (an outer retry of this open, or a re-run of an init that died)
	// would otherwise migrate on top of it: the #4566 guard below catches
	// debris on a table a pending step touches, but debris it exempts (the
	// aux-rekey tables on old lineages) would be swept into a later step's
	// own commit. A refused authorization here is final for this pass, so
	// the guard's refusal below is returned without a second attempt.
	resetRefused := false
	if heal := o.freshBootstrapHeal; heal != nil && heal.capability.inheritsEarlierPass() {
		dirty, dirtyErr := committableDirtyTables(ctx, conn)
		if dirtyErr == nil && len(dirty) > 0 {
			if !heal.capability.consumeIfCurrentIncarnation(ctx, conn, databaseName, heal.endpoint, nil) {
				resetRefused = true
			} else {
				fmt.Fprintf(stderr, "Discarding interrupted-bootstrap working set (%s) before re-running migrations…\n",
					strings.Join(sortedDirtyTableNames(dirty), ", "))
				if resetErr := drainFreshBootstrapReset(ctx, conn); resetErr != nil {
					return 0, fmt.Errorf("schema: fresh-bootstrap reset: %w", resetErr)
				}
			}
		}
	}

	applied, err = migrate(ctx, conn)
	var dirtyErr *DirtyTablesError
	if err != nil && o.freshBootstrapHeal != nil && !resetRefused && errors.As(err, &dirtyErr) {
		// Authorization is checked after the dirty guard fires and while the
		// database-scoped migration lock is still held. A mismatch, missing
		// ancestor, probe error, or exhausted reset budget returns the
		// original DirtyTablesError without attempting a destructive reset.
		if !o.freshBootstrapHeal.capability.consumeIfCurrentIncarnation(
			ctx, conn, databaseName, o.freshBootstrapHeal.endpoint, err,
		) {
			return applied, err
		}

		// Consume occurs before the reset call. Thus a reset error or a
		// transient failure in the following migration pass cannot re-arm a
		// second reset in the caller's outer retry loop.
		fmt.Fprintf(stderr, "Discarding interrupted-bootstrap working set (%s) and re-running migrations…\n",
			strings.Join(dirtyErr.Tables, ", "))
		if resetErr := drainFreshBootstrapReset(ctx, conn); resetErr != nil {
			return applied, errors.Join(err, fmt.Errorf("schema: fresh-bootstrap reset: %w", resetErr))
		}
		applied, err = migrate(ctx, conn)
	}
	return applied, err
}

// drainFreshBootstrapReset discards an interrupted bootstrap's working set,
// retrying an attempt that the server refused for a reason that is not the
// caller's own cancellation.
//
// Retrying matters here specifically because this reset is already paid for.
// consumeIfCurrentIncarnation draws it from the capability's small budget
// before the first attempt, so no later pass can re-arm it, and a reset that
// fails leaves the interrupted bootstrap refusing migrations with
// DirtyTablesError for as long as the budget lasts. Treating a single refusal
// as final spends that reset on a failure the next attempt would not have hit.
//
// Dolt does abort a statement that way. On a healthy pinned session, with no
// other session on the server and the statements either side of it succeeding,
// CALL DOLT_RESET can come back as Error 1105 "context canceled" about a
// millisecond after the server logs it starting — an abort from inside the
// server, not a cancellation from this process (gastownhall/beads#5836 lane,
// TestFreshBootstrapHealIncarnation).
//
// Retrying is safe: DOLT_RESET('--hard') is idempotent, and this stays inside
// one authorized heal — same locked session, same incarnation, one reset
// drawn from the capability's budget. ctx.Err() is what separates the server aborting us from us being
// canceled; the latter is not transient and must not spend the attempts left.
func drainFreshBootstrapReset(ctx context.Context, conn *sql.Conn) error {
	var err error
	for attempt := range freshBootstrapResetAttempts {
		if attempt > 0 {
			fmt.Fprintf(stderr, "Bootstrap reset attempt %d/%d failed (%v); retrying…\n",
				attempt, freshBootstrapResetAttempts, err)
			select {
			case <-ctx.Done():
				return err
			case <-time.After(freshBootstrapResetRetryDelay):
			}
		}
		// Drained, not Exec'd: the very next thing this path does is re-run the
		// whole MigrateUp pass on this same pinned connection, so an
		// undrained proc result set here would poison every statement of it.
		if err = DrainCall(ctx, conn, "CALL DOLT_RESET('--hard')"); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
	}
	return err
}

// consumeIfCurrentIncarnation validates c and atomically draws one reset from
// its budget. All probes
// run on the same pinned session while MigrateUpWithLock holds the migration
// lock. Query errors deliberately collapse to false so callers preserve and
// return the original DirtyTablesError.
//
// An observed capability is additionally re-authorized here, after the
// identity checks: see stillUnclaimedBootstrap. trigger is the error that
// prompted the reset (nil when discarding before a pass).
func (c *FreshBootstrapHealCapability) consumeIfCurrentIncarnation(
	ctx context.Context,
	conn *sql.Conn,
	databaseName string,
	endpoint string,
	trigger error,
) bool {
	if c == nil || c.resets.Load() >= freshBootstrapHealMaxResets {
		return false
	}
	if endpoint == "" || endpoint != c.endpoint || databaseName != c.databaseName {
		return false
	}

	var currentDatabase, currentServerUUID string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE(), @@server_uuid").
		Scan(&currentDatabase, &currentServerUUID); err != nil {
		return false
	}
	if currentDatabase != databaseName || currentDatabase != c.databaseName || currentServerUUID != c.serverUUID {
		return false
	}

	var ancestorCount int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_log WHERE commit_hash = ?", c.initialHead,
	).Scan(&ancestorCount); err != nil {
		return false
	}
	if ancestorCount != 1 {
		return false
	}
	if c.observed && !stillUnclaimedBootstrap(ctx, conn, trigger) {
		return false
	}

	for {
		used := c.resets.Load()
		if used >= freshBootstrapHealMaxResets {
			return false
		}
		if c.resets.CompareAndSwap(used, used+1) {
			if freshBootstrapResetHook != nil {
				freshBootstrapResetHook()
			}
			return true
		}
	}
}

// freshBootstrapResetHook is a test-only seam, called once for every reset a
// capability authorizes. Production leaves it nil.
var freshBootstrapResetHook func()

// SetFreshBootstrapResetHookForTest installs fn as the reset-authorization
// hook and returns a function that restores the previous value. Test-only.
func SetFreshBootstrapResetHookForTest(fn func()) func() {
	prev := freshBootstrapResetHook
	freshBootstrapResetHook = fn
	return func() { freshBootstrapResetHook = prev }
}

// inheritsEarlierPass reports whether the pass about to run under c can find
// an earlier pass's debris: always for an observed capability (its database
// existed, possibly half-bootstrapped, before this open), and for a
// created-database capability on every pass after its first.
func (c *FreshBootstrapHealCapability) inheritsEarlierPass() bool {
	if c == nil {
		return false
	}
	pass := c.passes.Add(1)
	return c.observed || pass > 1
}

// AcquireMigrationLock acquires the named schema migration lock on the pinned
// connection's current Dolt/MySQL session.
func AcquireMigrationLock(ctx context.Context, conn *sql.Conn, lockName string) error {
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", lockName, migrationLockAcquireTimeoutSeconds).Scan(&locked); err != nil {
		return fmt.Errorf("schema: acquire migration lock: %w: %w", ErrMigrationLockUnavailable, err)
	}
	if !locked.Valid {
		return fmt.Errorf("schema: acquire migration lock: %w: returned NULL", ErrMigrationLockUnavailable)
	}
	if locked.Int64 != 1 {
		return fmt.Errorf("schema: acquire migration lock: %w: timeout", ErrMigrationLockUnavailable)
	}
	return nil
}

// ReleaseMigrationLock releases the named schema migration lock from the same
// pinned Dolt/MySQL session used to acquire it.
func ReleaseMigrationLock(conn *sql.Conn, lockName string) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationLockCleanupTimeout)
	defer cancel()

	var released sql.NullInt64
	if err := conn.QueryRowContext(cleanupCtx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&released); err != nil {
		discardConn(conn)
		return fmt.Errorf("schema: release migration lock: %w: %w", ErrMigrationLockRelease, err)
	}
	if !released.Valid {
		discardConn(conn)
		return fmt.Errorf("schema: release migration lock: %w: returned NULL", ErrMigrationLockRelease)
	}
	if released.Int64 != 1 {
		discardConn(conn)
		return fmt.Errorf("schema: release migration lock: %w: returned %d", ErrMigrationLockRelease, released.Int64)
	}
	return nil
}

func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(driverConn any) error {
		return driver.ErrBadConn
	})
}
