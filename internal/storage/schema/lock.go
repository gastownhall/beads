package schema

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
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

// FreshBootstrapHealCapability is an authorization to discard an interrupted
// bootstrap working set. It is bound to the exact endpoint, server, database,
// and initial Dolt commit observed either immediately after a successful bare
// CREATE DATABASE (#5012) or while observing an unclaimed bootstrap (#8681).
// Its fields are intentionally private so a caller cannot manufacture
// authority from a boolean.
//
// A capability may be shared by the server-mode migration retry loop. An
// atomic reset counter bounds the whole logical open to
// freshBootstrapHealMaxResets destructive resets, so transient failures can be
// retried without turning the heal into an unbounded reset loop, and a spent
// capability still fails closed.
type FreshBootstrapHealCapability struct {
	endpoint     string
	serverUUID   string
	databaseName string
	initialHead  string
	// observed marks a capability issued by observing an unclaimed bootstrap
	// (ObserveUnclaimedBootstrapHealCapability) rather than by winning the
	// bare CREATE DATABASE (CaptureFreshBootstrapHealCapability). The creator
	// owns everything about the database it made; an observer only proved the
	// database was nobody's at observation time, so authorizeReset re-proves
	// that under the lock before every reset it authorizes.
	observed bool
	resets   atomic.Int32
}

// FreshBootstrapResetCount reports how many destructive resets this
// capability has authorized. Test-only: production callers must never branch
// on it, only on authorizeReset's verdict.
func (c *FreshBootstrapHealCapability) FreshBootstrapResetCount() int {
	if c == nil {
		return 0
	}
	return int(c.resets.Load())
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

// WithFreshBootstrapHeal enables the fresh-bootstrap self-heal for the #4566
// dirty-table guard (gastownhall/beads#5012). The capability must have been
// captured immediately after this logical open's exact CREATE DATABASE, and
// endpoint must identify the connection pool used for migration. Before any
// DOLT_RESET, MigrateUpWithLock revalidates the capability against the pinned,
// locked session and consumes it atomically.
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

	// Discard-first (#8681, Approach 5): under heal authority, an earlier
	// attempt of this open (the outer retry) or of an earlier process (an
	// observed abandoned bootstrap) may have left uncommitted migration debris
	// in the working set. Discard it BEFORE the pass runs instead of after the
	// guard refuses it, so the pass never reads a half-applied step's tables,
	// and so debris the guard would not refuse on its own (the aux-rekey
	// exemption can hide aux debris on lineages below 51/61, letting it ride
	// 0040/0041/0062's internal DOLT_COMMIT('-Am', …)) cannot slip into a step
	// commit. Authorization — and the budget — is checked here exactly as at
	// the guard-triggered backstop below; a refusal falls through to the pass,
	// whose guard returns the same typed refusal it always has.
	if o.freshBootstrapHeal != nil {
		dirty, dErr := committableDirtyTables(ctx, conn)
		if dErr != nil {
			debug.Logf("schema: discard-first could not read %q's working set, continuing into the pass: %v\n",
				databaseName, dErr)
		} else if len(dirty) > 0 &&
			o.freshBootstrapHeal.capability.authorizeReset(
				ctx, conn, databaseName, o.freshBootstrapHeal.endpoint, dirty, nil) {
			fmt.Fprintf(stderr, "Discarding interrupted-bootstrap working set (%s) and re-running migrations…\n",
				strings.Join(sortedDirtyTableNames(dirty), ", "))
			if resetErr := drainFreshBootstrapReset(ctx, conn); resetErr != nil {
				return 0, fmt.Errorf("schema: fresh-bootstrap reset: %w", resetErr)
			}
			if cleanErr := cleanUntrackedBootstrapTables(ctx, conn, dirty); cleanErr != nil {
				return 0, cleanErr
			}
		}
	}

	applied, err = migrate(ctx, conn)
	var dirtyErr *DirtyTablesError
	if err != nil && o.freshBootstrapHeal != nil && errors.As(err, &dirtyErr) {
		// Authorization is checked after the dirty guard fires and while the
		// database-scoped migration lock is still held. A mismatch, missing
		// ancestor, probe error, or spent budget returns the original
		// DirtyTablesError without attempting a destructive reset.
		dirty, dErr := committableDirtyTables(ctx, conn)
		if dErr != nil {
			debug.Logf("schema: guard heal could not re-read %q's working set, returning the refusal: %v\n",
				databaseName, dErr)
			return applied, err
		}
		if !o.freshBootstrapHeal.capability.authorizeReset(
			ctx, conn, databaseName, o.freshBootstrapHeal.endpoint, dirty, dirtyErr,
		) {
			return applied, err
		}

		// The budget is spent before the reset call. Thus a reset error or a
		// transient failure in the following migration pass cannot re-arm
		// reset after reset in the caller's outer retry loop beyond
		// freshBootstrapHealMaxResets.
		fmt.Fprintf(stderr, "Discarding interrupted-bootstrap working set (%s) and re-running migrations…\n",
			strings.Join(dirtyErr.Tables, ", "))
		if resetErr := drainFreshBootstrapReset(ctx, conn); resetErr != nil {
			return applied, errors.Join(err, fmt.Errorf("schema: fresh-bootstrap reset: %w", resetErr))
		}
		if cleanErr := cleanUntrackedBootstrapTables(ctx, conn, dirty); cleanErr != nil {
			return applied, errors.Join(err, cleanErr)
		}
		applied, err = migrate(ctx, conn)
	}
	return applied, err
}

// drainFreshBootstrapReset discards an interrupted bootstrap's working set,
// retrying an attempt that the server refused for a reason that is not the
// caller's own cancellation.
//
// Retrying matters here specifically because each attempt already spends one
// unit of the capability's reset budget. authorizeReset spends it before the
// first attempt, so whatever this call returns is final for this attempt — a
// reset that fails has left the interrupted bootstrap where it was, and a
// caller that re-arms spends fresh budget (bounded by
// freshBootstrapHealMaxResets): a reset that fails every time leaves the
// interrupted bootstrap refusing every future migration with DirtyTablesError,
// and the only way back is a human running 'bd dolt commit'. Treating a single
// refusal as final wastes budget on a failure the next attempt would not have
// hit.
//
// Dolt does abort a statement that way. On a healthy pinned session, with no
// other session on the server and the statements either side of it succeeding,
// CALL DOLT_RESET can come back as Error 1105 "context canceled" about a
// millisecond after the server logs it starting — an abort from inside the
// server, not a cancellation from this process (gastownhall/beads#5836 lane,
// TestFreshBootstrapHealIncarnation).
//
// Retrying is safe: DOLT_RESET('--hard') is idempotent, and this stays inside
// one authorized heal — same locked session, same incarnation, one budget
// unit. ctx.Err() is what separates the server aborting us from us being
// canceled; the latter is not transient and must not spend the attempts left.
func drainFreshBootstrapReset(ctx context.Context, db DBConn) error {
	if freshBootstrapResetObserverForTest != nil {
		freshBootstrapResetObserverForTest()
	}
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
		if err = DrainCall(ctx, db, "CALL DOLT_RESET('--hard')"); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
	}
	return err
}

// freshBootstrapResetObserverForTest is a test-only seam, the reset-side twin
// of migrateStepFaultHook: when non-nil it is notified once for every
// authorized bootstrap reset cycle (one call to drainFreshBootstrapReset, from
// any of its three call sites), so integration tests above this package can
// count resets without reaching into the capability. Production leaves it nil.
var freshBootstrapResetObserverForTest func()

// SetFreshBootstrapResetObserverForTest installs fn as the bootstrap-reset
// observer and returns a function that restores the previous value.
// Test-only.
func SetFreshBootstrapResetObserverForTest(fn func()) func() {
	prev := freshBootstrapResetObserverForTest
	freshBootstrapResetObserverForTest = fn
	return func() { freshBootstrapResetObserverForTest = prev }
}

// authorizeReset validates c against the locked session and spends one unit
// of its reset budget. All probes run on the same pinned session while
// MigrateUpWithLock holds the migration lock. Query errors deliberately
// collapse to false so callers preserve and return the original
// DirtyTablesError.
//
// The checks, in order:
//
//   - budget: a capability whose resets are spent (or nearly so, concurrently)
//     must not cost the locked session a single probe;
//   - incarnation: endpoint, database name, live server UUID, and the initial
//     HEAD still present in dolt_log — the CREATE-winner's whole proof (#5012);
//   - observed capabilities additionally re-prove the conditions their
//     authority was issued under (#8681): (u) unclaimed and (r) remote-free
//     again, (w) work still pending unless the trigger is the pass's own
//     DirtyTablesError (which by construction names pending work), and (d)
//     every dirty table named by the remaining work, so a foreign dirty table
//     refuses.
func (c *FreshBootstrapHealCapability) authorizeReset(
	ctx context.Context,
	conn *sql.Conn,
	databaseName string,
	endpoint string,
	dirty map[string]dirtyTableState,
	trigger *DirtyTablesError,
) bool {
	if c == nil {
		return false
	}
	if c.resets.Load() >= freshBootstrapHealMaxResets {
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

	if c.observed {
		unclaimed, err := unclaimedBootstrapProbes(ctx, conn)
		if err != nil || !unclaimed {
			return false
		}
		if trigger == nil {
			needed, err := migrationWorkNeeded(ctx, conn)
			if err != nil || !needed {
				return false
			}
		}
		explained, err := dirtyTablesExplainedByRemainingWork(ctx, conn, dirty)
		if err != nil || !explained {
			return false
		}
	}

	return c.resets.Add(1) <= freshBootstrapHealMaxResets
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
