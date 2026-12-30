//go:build cgo

package embeddeddolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/storage/sqlbuild"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/utils"
)

// Compile-time interface checks.
var _ storage.DoltStorage = (*EmbeddedDoltStore)(nil)
var _ storage.StoreLocator = (*EmbeddedDoltStore)(nil)
var _ storage.ActiveDatabaseSizer = (*EmbeddedDoltStore)(nil)
var _ storage.GarbageCollector = (*EmbeddedDoltStore)(nil)
var _ storage.FullGarbageCollector = (*EmbeddedDoltStore)(nil)
var _ storage.Flattener = (*EmbeddedDoltStore)(nil)
var _ storage.Compactor = (*EmbeddedDoltStore)(nil)
var _ storage.SchemaMigrator = (*EmbeddedDoltStore)(nil)
var _ storage.EventsJournalConfigurer = (*EmbeddedDoltStore)(nil)
var _ storage.EventsJournalShapeChecker = (*EmbeddedDoltStore)(nil)
var _ storage.VersionedHistoryConfigurer = (*EmbeddedDoltStore)(nil)
var _ storage.VersionedHistoryDeferrer = (*EmbeddedDoltStore)(nil)
var _ storage.ExternalRefHistoryQuerier = (*EmbeddedDoltStore)(nil)

// EmbeddedDoltStore implements storage.DoltStorage backed by the embedded Dolt engine.
// Each method call takes a short-lived connection (a fresh driver session) on
// the store's engine, executes within an explicit SQL transaction, and closes
// the connection immediately. The store reuses one engine across calls and
// releases it once idle (engine_slot.go), which keeps the time it holds the
// embedded engine short, reducing contention when multiple processes access
// the same database concurrently.
//
// The dolthub/driver/v2 handles its own concurrency internally. File-level locking
// is only used during bd init to protect one-time initialization steps.
type EmbeddedDoltStore struct {
	dataDir       string
	beadsDir      string
	database      string
	branch        string
	credentialKey []byte
	closed        atomic.Bool
	// eventsJournalEnabled activates the durable events journal for THIS store
	// instance only (storage.EventsJournalConfigurer); never process-global.
	eventsJournalEnabled atomic.Bool
	// journalShape caches the ONE INFORMATION_SCHEMA probe SetEventsJournalEnabled
	// runs on activation (issueops.ProbeJournalShape, PR A1), as one operation
	// on the store's engine. Nil means the
	// journal is disabled or the probe produced no shape; transactions then get
	// the canonical column list — see journalActivationErr.
	journalShape atomic.Pointer[issueops.JournalShape]
	// journalActivationErr holds the probe's *issueops.JournalShapeError when
	// SetEventsJournalEnabled(true) found a table shape the journal cannot run
	// against (a missing required column, or a missing table). Nil otherwise,
	// including when the probe could not run at all
	// (issueops.JournalActivationError). See storage.EventsJournalShapeChecker.
	journalActivationErr atomic.Pointer[error]
	// versionedHistory activates dual-write issue-version history for THIS
	// store instance only (storage.VersionedHistoryConfigurer); never
	// process-global. Activation usually leaves it pending
	// (storage.VersionedHistoryDeferrer), for commitConn's first WRITE
	// transaction to answer: a read never opens an engine to read the row.
	versionedHistory issueops.VersionedHistorySwitch
	// readOnly marks a store opened via OpenReadOnly or
	// OpenForPreviewCommand: open-time mutations (CREATE DATABASE, schema
	// migrations) were skipped and write transactions are refused
	// (bd-6dnrw.32).
	readOnly bool
	// engine is the embedded engine this store reuses across operations, and
	// the slot that serializes them (engine_slot.go).
	engine *engineSlot
	// intent records why this store was opened, controlling how lenient
	// initSchema is about pending-migration refusals it would otherwise treat
	// as fatal. Unlike readOnly, a non-strict intent still allows writes
	// (e.g. the post-command autocommit net, or the commit itself) - only the
	// migration step is skipped.
	intent openIntent
}

// lenientSharedGateGuidance is the blunt migrate-or-adopt block shared by the
// lenient-open warnings. Before #6660 it was appended to the mode line and its
// first fragment continued that sentence on the same line; it now always leads
// the warning and so starts its own line, which is why the opening sentence is
// wrapped as a full line rather than as a continuation.
//
// The adopt bullet names `bd dolt pull` wherever that adopts
// (RemoteMigrateGateError.AdoptsByPull, gastownhall/beads#8974): its open
// fetches and fast-forwards a clone with nothing of its own to lose, while
// `bd bootstrap` never replaces an existing database. With the smart gate
// opted out this bd's pull cannot adopt, so that stop names the pull with the
// bd release the clone used before (RemoteMigrateGateError.OlderReleasePull),
// as the stop's own block does. Under dolt.local-only a plain pull fetches
// nothing, so the bullet names the pull that syncs anyway (RemoteSyncDisabled,
// schema.LocalOnlyPullCommand).
func lenientSharedGateGuidance(gateErr *schema.RemoteMigrateGateError) string {
	adopt := "    • every other clone (another already migrated and pushed), with the bd\n" +
		"      release it used before: " + gateErr.OlderReleasePull() + "\n"
	if gateErr.RemoteSyncDisabled {
		adopt += "      (remote sync is off here; the prefix syncs that one pull)\n"
	}
	if gateErr.AdoptsByPull() {
		adopt = "    • every other clone (another already migrated and pushed): bd dolt pull\n"
		if gateErr.RemoteSyncDisabled {
			adopt = "    • every other clone (another already migrated and pushed):\n" +
				"      " + schema.LocalOnlyPullCommand + "\n" +
				"      (remote sync is off here; the prefix syncs that one pull)\n"
		}
	}
	return "  This is a coordination decision, not an auto-fix - do NOT run a\n" +
		"  migration unless you are the single designated migrator (only ONE\n" +
		"  clone may migrate a shared remote, else the schema forks; #4259):\n" +
		"    • designated migrator (only ONE machine): bd migrate schema --force && bd dolt push\n" +
		adopt +
		"    • several machines: only ONE migrates; sync each other clone and run\n" +
		"      bd dolt pull after the migrator pushes, before upgrading it\n"
}

// lenientGateWarningBody preserves the generic migrate-or-adopt guidance for
// blunt gate refusals while allowing smart-gate decisions to explain their
// narrower recovery. A non-empty Decision means UserMessage has a shaped body;
// data-behind is the one shaped refusal deliberately represented as a fallback.
// The blunt arm swaps only UserMessage's body for the shared guidance and keeps
// the gate's Notes after it, where UserMessage (and so server mode) prints
// them: the smart gate's fallback reason is what tells an unreadable remote
// state apart from a below-floor database or a BD_SMART_GATE=0 opt-out, and
// each calls for a different next step (bd-1z1pc).
func lenientGateWarningBody(gateErr *schema.RemoteMigrateGateError) string {
	if gateErr.Decision != "" || gateErr.IsDataBehind() {
		return "Warning: " + gateErr.UserMessage()
	}
	return "Warning: " + gateErr.Error() + "\n" + lenientSharedGateGuidance(gateErr) + gateErr.Notes()
}

// openIntent classifies why a store is being opened. openStrict fails the
// open on any pending-migration refusal; openReadOnlyCommand and
// openWorkingSetReconcile relax both the #4259 remote-migrate gate refusal and
// the #4566 dirty-table refusal, each with its own warning text (see
// initSchema), and openWorkingSetReconcile alone also relaxes the
// migration-consent refusal (toleratesConsentRefusal); openRemoteSync relaxes
// exactly one gate refusal and nothing else.
type openIntent int

const (
	// openStrict is the default: any pending-migration refusal fails the
	// open. Used by Open.
	openStrict openIntent = iota
	// openReadOnlyCommand relaxes both refusals for read-only commands: they
	// must keep working on the current schema (while it has every column this
	// binary's reads select) until the operator makes the migrate-or-adopt
	// decision (bd-578h9.5), and must not be bricked by
	// dirty tables either. Used by OpenForReadOnlyCommand.
	openReadOnlyCommand
	// openWorkingSetReconcile relaxes both refusals for working-set-reconcile
	// commands (bd dolt commit, bd vc commit): their entire purpose is to
	// clear the dirty working set that a migration would otherwise refuse to
	// touch, so failing the open here would deadlock the documented recovery
	// (#4566). For the same reason it relaxes the migration-consent refusal,
	// which fires before the dirty-table guard. Used by
	// OpenForWorkingSetReconcile.
	openWorkingSetReconcile
	// openRemoteSync is the same shape of deadlock break as
	// openWorkingSetReconcile, for the #6575 data-behind gate refusal: that
	// refusal's entire remedy is `bd dolt pull`, which itself opens the store
	// and so hit the refusal that prescribed it — a fence with no gate. Unlike
	// the two intents above it relaxes exactly ONE refusal and nothing else:
	// only a gate error whose reason is data-behind
	// (RemoteMigrateGateError.IsDataBehind). Every other gate refusal, the
	// #4566 dirty-table guard, and the #5268 dependency re-key still fail this
	// open exactly as they do a strict one — the pull is being let through its
	// own precondition, not granted a general exemption. Used by
	// OpenForRemoteSync.
	openRemoteSync
	// openRemoteSyncAdopt is openRemoteSync for the one pull that may also
	// adopt a remote another clone already migrated
	// (gastownhall/beads#8974): `bd dolt pull` of the default remote with
	// remote sync enabled. It tolerates exactly what openRemoteSync
	// tolerates, and in addition fetches the default remote's branch before
	// the migrate gate routes, so a clone whose last fetch predates the
	// migrator's push takes the gate's loss-free fast-forward instead of
	// stopping. A dolt.local-only pull, or a pull of another remote, opens
	// with openRemoteSync and fetches nothing. Used by OpenForRemoteSyncAdopt.
	openRemoteSyncAdopt
)

// lenientGateWarning renders the complete stderr warning for an open that is
// continuing past a remote-migrate gate refusal, so the composed text is a
// pure function of (intent, gateErr) and can be asserted directly in tests.
// Every arm terminates with a newline: the warning is the last thing written
// before the command's own output, and an unterminated arm glues the two
// together (#6660 regressed exactly that when the shared guidance, which used
// to be the terminator of the two non-data-behind arms, moved to the front).
//
// #6575/#6660: lenientSharedGateGuidance is the blunt migrate-or-adopt block.
// On data-behind its bullets are measurably wrong — the forced migrate
// applies the migration this stop exists to prevent, the `bd dolt push` after
// it is rejected non-fast-forward while the clone is still behind, and
// `bd bootstrap` no-ops against an existing workspace. On the smart decisions
// they are instead redundant with the shaped body — and, for the
// forced-migrate bullet, contradicted by it (fork-skew's body says
// migrating cannot un-fork the schema). Either way gateErr's own UserMessage
// is where the right body lives, already branched per decision and, for
// data-behind, per fast-forward vs diverged pull. Printing %v (Error(), the
// one-line summary) and appending the bullets dropped it: a 1.1-era upgrader's
// first `bd list` and their `bd dolt commit` both land in the two arms below,
// so the first thing bd said to a data-behind clone was the wedge. Server
// mode's warnLenientOpenRefusal (dolt/store.go) has rendered UserMessage all
// along; these arms are the ones that lagged.
//
// The intent framing stays: the command in hand is still SUCCEEDING against
// the old schema, which UserMessage — written for the fatal refusal — does not
// say. So the mode line is appended to the shaped body rather than replacing
// it.
func lenientGateWarning(intent openIntent, gateErr *schema.RemoteMigrateGateError) string {
	body := lenientGateWarningBody(gateErr)
	switch intent {
	case openRemoteSync, openRemoteSyncAdopt:
		// This is the refusal's own prescribed remedy running. It gets
		// the short confirmation rather than the full data-behind body:
		// toleratesGateRefusal admits only the data-behind stop here, so
		// the operator has necessarily just been handed that body by the
		// command this pull is unblocking, and re-printing "pull first"
		// at the moment they are finally doing it is noise. What it must
		// never do is name a forced migrate.
		return fmt.Sprintf(
			"Warning: %[1]v\n"+
				"  Remote-sync command: continuing on schema v%[2]d without migrating, so\n"+
				"  this pull can bring in the commits this clone is behind on. Re-run the\n"+
				"  command you were blocked on once it completes.\n",
			gateErr, gateErr.CurrentVersion)
	case openWorkingSetReconcile:
		if gateErr.IsDataBehind() {
			return fmt.Sprintf(
				"%[1]s"+
					"  Working-set reconcile command: continuing on schema v%[2]d without\n"+
					"  migrating; the commit applies to the working set at the current\n"+
					"  schema. It does not resolve the schema — the pull above is what does.\n",
				body, gateErr.CurrentVersion)
		}
		return fmt.Sprintf(
			"%[1]s"+
				"  Working-set reconcile command: continuing on schema v%[2]d without\n"+
				"  migrating; the commit applies to the working set at the current\n"+
				"  schema.\n",
			body, gateErr.CurrentVersion)
	default: // openReadOnlyCommand
		if gateErr.IsDataBehind() {
			return fmt.Sprintf(
				"%[1]s"+
					"  Read-only command: continuing on schema v%[2]d without migrating, so\n"+
					"  this read succeeds against the old schema. Writes stay blocked until\n"+
					"  this clone has pulled.\n",
				body, gateErr.CurrentVersion)
		}
		return fmt.Sprintf(
			"%[1]s"+
				"  Read-only command: continuing on schema v%[2]d without migrating.\n"+
				"  Writes are blocked until the schema is reconciled.\n",
			body, gateErr.CurrentVersion)
	}
}

// requireReadableSchema bounds a read-only command's read-through. Having
// tolerated a migration refusal, the open goes on at the current schema, which
// this binary's issue reads can query only while it has every column the
// shared projection selects (schema.CheckReadableDrift). One that lacks any is
// refused here, as server mode's read-only open refuses it
// (dolt.Config.RequireReadableSchema), instead of opening and then failing
// every read on an unknown column. The other intents read no issues through
// this open and are left alone.
func (s *EmbeddedDoltStore) requireReadableSchema(ctx context.Context, conn *sql.Conn) error {
	if s.intent != openReadOnlyCommand {
		return nil
	}
	return schema.CheckReadableDrift(ctx, conn, "issues", sqlbuild.ColumnNames(sqlbuild.IssueBaseColumns))
}

// toleratesGateRefusal reports whether this open's intent may warn and
// continue past a remote-migrate gate refusal (#4259/#5920/#6575) instead of
// failing the open.
//
// openRemoteSync is deliberately conditional on the REASON rather than being
// another blanket exemption: it exists only so `bd dolt pull` can execute the
// #6575 data-behind refusal's own remedy, and widening it to every gate
// refusal would quietly let a pull through a fork-skew or shared-store stop
// that the pull cannot help with.
func (s *EmbeddedDoltStore) toleratesGateRefusal(gateErr *schema.RemoteMigrateGateError) bool {
	switch s.intent {
	case openReadOnlyCommand, openWorkingSetReconcile:
		return true
	case openRemoteSync, openRemoteSyncAdopt:
		return gateErr.IsDataBehind()
	default: // openStrict
		return false
	}
}

// toleratesMigrationRefusal reports whether this open's intent may warn and
// continue past a MigrateUp refusal that is not the gate: the #4566
// dirty-table guard and the #5268 dependency re-key conflict.
//
// openRemoteSync is absent on purpose. It is not listed as "not openStrict"
// because that phrasing is what would have silently enrolled it: the remote-
// sync exemption was granted for one gate reason, and a dirty working set or a
// re-key conflict is a different refusal with a different recovery.
func (s *EmbeddedDoltStore) toleratesMigrationRefusal() bool {
	return s.intent == openReadOnlyCommand || s.intent == openWorkingSetReconcile
}

// toleratesConsentRefusal reports whether this open's intent may warn and
// continue on the current schema past the migration-consent refusal
// (schema.MigrateConsentError) instead of failing the open.
//
// Only openWorkingSetReconcile may. MigrateUp checks consent before the #4566
// dirty-table guard, so on a database that is both behind and dirty a strict
// commit open rebuilds the #4566 deadlock one check earlier: `bd migrate
// schema` is refused as dirty and names `bd dolt commit`, which is refused
// for consent. The commit needs no migration, and MigrateUp refuses before
// any write, so it runs on the current schema.
//
// openReadOnlyCommand stays strict on purpose. The remote-migrate gate lets
// reads ride through because its migrate-or-adopt decision is cross-clone
// coordination that takes a while to settle; this decision is one local
// command either way (`bd migrate schema`, or keep the matching release), and
// the refusal is where the operator learns it is needed. openRemoteSync stays
// strict for the reason toleratesMigrationRefusal gives.
func (s *EmbeddedDoltStore) toleratesConsentRefusal() bool {
	return s.intent == openWorkingSetReconcile
}

// remoteHasStoredPeerCredentials reports whether remote is also a federation
// peer whose row stores a username or a password (gastownhall/beads#8974).
// withPeerAuth authenticates such a remote with the stored pair and never
// with the environment's, so the pull's pre-gate fetch, which can only use
// the environment's, must not run for it. It reads the row on db, the
// connection initSchema already holds: the store's own connections are not
// available until the open completes. A database without the table has no
// peers.
func remoteHasStoredPeerCredentials(ctx context.Context, db schema.DBConn, remote string) (bool, error) {
	var username sql.NullString
	var password []byte
	err := db.QueryRowContext(ctx,
		"SELECT username, password_encrypted FROM federation_peers WHERE name = ?", remote).Scan(&username, &password)
	switch {
	case errors.Is(err, sql.ErrNoRows), dberrors.IsTableNotExist(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read federation peer %s: %w", remote, err)
	}
	return username.String != "" || len(password) > 0, nil
}

// errClosed is returned when a method is called after Close.
var errClosed = errors.New("embeddeddolt: store is closed")

// IsClosed reports whether the store has been closed. Implements
// storage.LifecycleManager so that callers (e.g., maybeAutoCommit) can
// skip operations on a closed store without triggering errClosed.
func (s *EmbeddedDoltStore) IsClosed() bool {
	return s.closed.Load()
}

// newStore creates an EmbeddedDoltStore using the embedded Dolt engine.
// beadsDir is the .beads/ root; the data directory is derived as <beadsDir>/embeddeddolt/.
// The database is created automatically if it doesn't exist (initSchema handles this).
//
// The dolthub/driver/v2 handles its own concurrency internally. File-level locking
// is only used during bd init (via util.TryLock in the init command) to protect
// one-time initialization steps — the store itself does not hold any lock.
func newStore(ctx context.Context, beadsDir, database, branch string, intent openIntent) (*EmbeddedDoltStore, error) {
	if database == "" {
		return nil, fmt.Errorf("embeddeddolt: database name must not be empty (caller should default to %q)", "beads")
	}

	// Resolve to absolute path — the embedded dolt driver resolves file://
	// DSN paths relative to its data directory, so relative paths cause
	// doubled-path errors on subsequent opens.
	absBeadsDir, err := filepath.Abs(beadsDir)
	if err != nil {
		return nil, fmt.Errorf("embeddeddolt: resolving beads dir: %w", err)
	}
	dataDir := filepath.Join(absBeadsDir, "embeddeddolt")
	if err := os.MkdirAll(dataDir, config.BeadsDirPerm); err != nil {
		return nil, fmt.Errorf("embeddeddolt: creating data directory: %w", err)
	}

	s := &EmbeddedDoltStore{
		dataDir:  dataDir,
		beadsDir: absBeadsDir,
		database: database,
		branch:   branch,
		intent:   intent,
		engine:   newEngineSlot(OpenSQL),
	}

	if err := s.initSchema(ctx); err != nil {
		return nil, fmt.Errorf("embeddeddolt: init schema: %w", err)
	}

	return s, nil
}

// OpenReadOnly opens an existing embedded database for read-only access,
// skipping every mutating open-time step: no data-directory creation, no
// CREATE DATABASE, no remote-migrate gate, and no schema migrations
// (bd-6dnrw.32). It is the embedded equivalent of server mode's
// Config.ReadOnly open, used for cross-repo hydration of foreign projects
// (GH#3231) where opening must not write anything — not even a one-time
// migration backfill commit — into the target's history. Drift in either
// direction is checked at open: forward (the database AHEAD of this binary)
// because stale-binary reads fail cryptically, and behind (the database
// BEHIND this binary) because these paths used to auto-migrate and would
// otherwise fail at query time with unknown-column errors (bd-578h9.12).
//
// Read-only stores bypass the Open cache in both directions: they must not be
// handed a future writable Open (which would skip migrations), and writable
// opens of the same directory keep their own lifecycle. Write transactions on
// the returned store are refused.
//
// Outside Windows the store never waits for the database's lock: when another
// process holds it, each engine open (at open and after every idle expiry)
// waits Dolt's 100 ms lock timeout per database and then reads, without the
// lock, the committed state the database has when the engine opens. On
// Windows it waits for the lock as a writable store does (see
// lockFreeReadOnlyOpen).
func OpenReadOnly(ctx context.Context, beadsDir, database, branch string) (*EmbeddedDoltStore, error) {
	return openReadOnly(ctx, beadsDir, database, branch, true)
}

// OpenForPreviewCommand opens an existing embedded database without any
// open-time mutation and refuses all write transactions. Unlike
// OpenReadOnly, it permits a behind schema cursor so --dry-run/--inspect can
// still validate state that is query-compatible with the current binary. A
// missing column or other genuine incompatibility is reported by the preview
// query itself; it is never repaired implicitly. Like OpenReadOnly, outside
// Windows it never waits for the database's lock: under contention it reads
// the committed state the database has when its engine opens.
func OpenForPreviewCommand(ctx context.Context, beadsDir, database, branch string) (*EmbeddedDoltStore, error) {
	return openReadOnly(ctx, beadsDir, database, branch, false)
}

func openReadOnly(ctx context.Context, beadsDir, database, branch string, checkBehind bool) (*EmbeddedDoltStore, error) {
	if database == "" {
		return nil, fmt.Errorf("embeddeddolt: database name must not be empty (caller should default to %q)", "beads")
	}
	if !validIdentifier.MatchString(database) {
		return nil, fmt.Errorf("embeddeddolt: invalid database name: %q", database)
	}
	absBeadsDir, err := filepath.Abs(beadsDir)
	if err != nil {
		return nil, fmt.Errorf("embeddeddolt: resolving beads dir: %w", err)
	}
	dataDir := filepath.Join(absBeadsDir, "embeddeddolt")
	if _, err := os.Stat(dataDir); err != nil {
		return nil, fmt.Errorf("%w at %s: %w", ErrNoEmbeddedDatabase, remedy.PrintedValue(dataDir), remedy.PrintedError(err))
	}

	s := &EmbeddedDoltStore{
		dataDir:  dataDir,
		beadsDir: absBeadsDir,
		database: database,
		branch:   branch,
		readOnly: true,
		engine:   newEngineSlot(openSQLReadOnly),
	}

	db, cleanup, err := openSQLReadOnly(ctx, dataDir, database, branch)
	if err != nil {
		return nil, fmt.Errorf("embeddeddolt: open db: %w", err)
	}
	defer func() { _ = cleanup() }()
	if err := schema.CheckForwardDrift(ctx, db); err != nil {
		return nil, err
	}
	if checkBehind {
		if err := schema.CheckBehindDrift(ctx, db); err != nil {
			return nil, err
		}
	}

	return s, nil
}

// withConn opens a short-lived database connection configured for the store's
// database and branch, begins an explicit SQL transaction, and passes it to
// fn. If commit is true and fn returns nil, the transaction is committed;
// otherwise it is rolled back. The connection is closed before withConn
// returns regardless of outcome.
//
// The database must already exist (created during initSchema).
func (s *EmbeddedDoltStore) withConn(ctx context.Context, commit bool, fn func(tx *sql.Tx) error) error {
	pending, err := s.commitConn(ctx, commit, fn)
	if err != nil {
		return err
	}
	logBlockedRecheckFailure(pending, s.recheckBlockedAfterCommit(ctx, pending))
	return nil
}

// logBlockedRecheckFailure reports a post-commit recheck failure instead of
// returning it. The write it followed is committed and durable, and every
// caller of a store write reads an error as "the mutation did not land":
// surfacing this one would make automated callers retry and double-apply.
// What is left behind is the stale is_blocked flag `bd doctor` and
// `bd recompute-blocked` repair, which is the state every write had before
// the recheck existed.
//
// The sentence is issueops.BlockedRecheckFailureMessage, shared with the Dolt
// store; only the sink differs. This store has no metrics registry, so unlike
// the Dolt store's counter this line is the whole signal.
func logBlockedRecheckFailure(pending issueops.BlockedRecheck, err error) {
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "warning: %s\n", issueops.BlockedRecheckFailureMessage(pending, err))
}

// recheckBlockedAfterCommit recomputes the blocked state of the dependents a
// committed unblocking write recorded, on a fresh snapshot
// (gastownhall/beads#6716).
//
// Embedded operations serialize: each holds the store's engine slot
// (engine_slot.go) for its whole run, including its commit, so two
// transactions never run against overlapping snapshots in one store, and the
// skew of #6716 cannot occur here; no embedded reproduction exists. The
// recheck is kept so the embedded store honors the same contract as the
// server store — a stale row recorded by one transaction is settled after its
// commit — and it runs as its own operation after the first has released the
// slot, so it cannot deadlock on itself. It runs no SQL when nothing was
// recorded.
//
// It runs on issueops.BlockedRecheckContext: the write it follows is durable,
// so the repair must outlive that write's cancellation, and a recheck must
// never start another recheck. The returned failure is for the caller to log,
// never to return — see logBlockedRecheckFailure.
func (s *EmbeddedDoltStore) recheckBlockedAfterCommit(ctx context.Context, pending issueops.BlockedRecheck) error {
	if pending.Empty() || issueops.InBlockedRecheck(ctx) {
		return nil
	}
	ctx, cancel := issueops.BlockedRecheckContext(ctx)
	defer cancel()
	if _, err := s.commitConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.RecomputeIsBlockedInTx(ctx, tx, pending.IssueIDs, pending.WispIDs, pending.Actor)
	}); err != nil {
		return issueops.BlockedRecheckFailed(err)
	}
	return nil
}

// commitConn is withConn's transaction: it hands back the dependents the
// transaction's unblocking writes recorded once it has committed.
func (s *EmbeddedDoltStore) commitConn(ctx context.Context, commit bool, fn func(tx *sql.Tx) error) (pending issueops.BlockedRecheck, err error) {
	if s.closed.Load() {
		err = errClosed
		return
	}
	if commit && s.readOnly {
		err = ErrReadOnly
		return
	}

	committed := false
	var cleanupErr error
	err, cleanupErr = s.withEngine(ctx, func(db *sql.DB) (bool, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return false, fmt.Errorf("embeddeddolt: begin tx: %w", err)
		}
		// Ends the transaction before withEngine disposes the engine when fn
		// panics; every other path below finishes tx itself.
		finished := false
		defer func() {
			if !finished {
				_ = tx.Rollback()
			}
		}()
		// rollback finishes tx after a failure; the engine stays reusable
		// when the rollback itself succeeded.
		rollback := func(opErr error) (bool, error) {
			finished = true
			rbErr := tx.Rollback()
			return rbErr == nil, errors.Join(opErr, rbErr)
		}
		// The activation switch deliberately does NOT depend on the cached shape:
		// an enabled store whose probe produced no shape writes with the canonical
		// column list, so a table the journal cannot run against fails the write
		// loudly instead of letting the mutation commit with no journal row
		// (storage.EventsJournalShapeChecker). Reads (commit=false callers) are
		// never gated by this switch — only by the shape — since ReadEventsJournal
		// has no enabled/disabled concept of its own.
		clearJournalScope := issueops.ScopeEventsJournalTransaction(tx, s.eventsJournalEnabled.Load())
		defer clearJournalScope()
		clearJournalShapeScope := issueops.ScopeEventsJournalShape(tx, s.journalShape.Load())
		defer clearJournalShapeScope()
		// Only a transaction that commits answers a pending switch: a read rolls
		// back whatever it does, so the row is read inside the first write and
		// costs a read-only command nothing. A write whose read fails is rolled
		// back before fn runs (issueops.VersionedHistorySwitch.ResolveIn).
		versioned := s.versionedHistory.Enabled()
		if commit {
			if versioned, err = s.versionedHistory.ResolveIn(ctx, tx); err != nil {
				return rollback(err)
			}
		}
		clearVersionScope := issueops.ScopeVersionedHistoryTransaction(tx, versioned)
		defer clearVersionScope()
		clearRecheckScope := issueops.ScopeBlockedRecheckTransaction(tx)
		defer clearRecheckScope()

		if fnErr := fn(tx); fnErr != nil {
			return rollback(fnErr)
		}

		if !commit {
			return rollback(nil)
		}

		finished = true
		if cErr := commitEmbeddedTx(tx); cErr != nil {
			return false, cErr
		}
		committed = true
		pending = issueops.TakeBlockedRecheck(tx)
		return true, nil
	})
	err = joinTransactionCleanupError(err, cleanupErr, committed)
	return
}

// SetEventsJournalEnabled activates the journal for this store instance only.
//
// Activating probes bd_events_journal's actual shape ONCE
// (issueops.ProbeJournalShape, PR A1), as one operation on the store's
// engine, and caches the result for this instance's lifetime;
// EventsJournalActivationError reports whether that probe found a shape the
// journal cannot run against. The open and the probe share one
// issueops.JournalShapeProbeTimeout, and either failing to run degrades to
// the canonical shape (issueops.JournalActivationError). Deactivating clears
// both and skips the probe entirely — a disabled store accepts any shape.
func (s *EmbeddedDoltStore) SetEventsJournalEnabled(enabled bool) {
	s.eventsJournalEnabled.Store(enabled)
	if !enabled {
		s.journalShape.Store(nil)
		s.journalActivationErr.Store(nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), issueops.JournalShapeProbeTimeout)
	defer cancel()
	shape, err := s.probeJournalShape(ctx)
	s.journalShape.Store(shape)
	if activationErr := issueops.JournalActivationError(err); activationErr != nil {
		s.journalActivationErr.Store(&activationErr)
		return
	}
	s.journalActivationErr.Store(nil)
}

// probeJournalShape runs issueops.ProbeJournalShape over a connection opened
// and closed just for it.
func (s *EmbeddedDoltStore) probeJournalShape(ctx context.Context) (*issueops.JournalShape, error) {
	var shape *issueops.JournalShape
	probed := false
	err, _ := s.withEngine(ctx, func(db *sql.DB) (bool, error) {
		probed = true
		var probeErr error
		shape, probeErr = issueops.ProbeJournalShape(ctx, db)
		return true, probeErr
	})
	if err != nil && !probed {
		return nil, fmt.Errorf("journal: open connection to probe shape: %w", err)
	}
	return shape, err
}

// EventsJournalActivationError implements storage.EventsJournalShapeChecker:
// nil unless the last SetEventsJournalEnabled(true) call found a table shape
// the journal cannot run against.
func (s *EmbeddedDoltStore) EventsJournalActivationError() error {
	if p := s.journalActivationErr.Load(); p != nil {
		return *p
	}
	return nil
}

// SetVersionedHistoryEnabled activates dual-write issue-version history for
// this store instance only.
func (s *EmbeddedDoltStore) SetVersionedHistoryEnabled(enabled bool) {
	s.versionedHistory.Set(enabled)
}

// DeferVersionedHistory leaves this store's switch to resolve, read by the
// first write transaction (storage.VersionedHistoryDeferrer).
func (s *EmbeddedDoltStore) DeferVersionedHistory(resolve storage.VersionedHistoryResolver) {
	s.versionedHistory.Defer(resolve)
}

// commitEmbeddedTx classifies an unconfirmed SQL commit response as
// indeterminate: the engine may have applied it before the connection failed.
func commitEmbeddedTx(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return wrapCommitIndeterminate("embeddeddolt: commit tx", err)
	}
	return nil
}

func joinTransactionCleanupError(operationErr, cleanupErr error, committed bool) error {
	if committed && cleanupErr != nil {
		cleanupErr = wrapCommitIndeterminate("embeddeddolt: cleanup after SQL commit", cleanupErr)
	}
	return errors.Join(operationErr, cleanupErr)
}

func (s *EmbeddedDoltStore) ApplySchemaMigrations(ctx context.Context) (int, error) {
	if s.closed.Load() {
		return 0, errClosed
	}
	if s.readOnly {
		return 0, ErrReadOnly
	}
	var applied int
	opened := false
	err, _ := s.withEngine(ctx, func(db *sql.DB) (bool, error) {
		opened = true
		conn, err := db.Conn(ctx)
		if err != nil {
			return true, fmt.Errorf("embeddeddolt: pin connection: %w", err)
		}
		defer conn.Close()
		var migrateErr error
		applied, migrateErr = schema.MigrateUp(ctx, conn)
		return true, migrateErr
	})
	if err != nil && !opened {
		return 0, fmt.Errorf("embeddeddolt: open db: %w", err)
	}
	return applied, err
}

func (s *EmbeddedDoltStore) initSchema(ctx context.Context) error {
	db, cleanup, err := OpenSQL(ctx, s.dataDir, "", "")
	if err != nil {
		return fmt.Errorf("embeddeddolt: open db: %w", err)
	}
	defer func() { _ = cleanup() }()

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("embeddeddolt: pin connection: %w", err)
	}
	defer conn.Close()

	if s.database != "" {
		if !validIdentifier.MatchString(s.database) {
			msg := fmt.Sprintf("embeddeddolt: invalid database name: %q", s.database)
			if strings.ContainsRune(s.database, '-') {
				msg += "; hyphens are not allowed in embedded mode — replace with underscores in .beads/metadata.json dolt_database field, or run 'bd doctor'"
			}
			return errors.New(msg)
		}
		if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+s.database+"`"); err != nil {
			return fmt.Errorf("embeddeddolt: creating database: %w", err)
		}
		if _, err := conn.ExecContext(ctx, "USE `"+s.database+"`"); err != nil {
			return fmt.Errorf("embeddeddolt: switching to database: %w", err)
		}
		if s.branch != "" {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET @@%s_head_ref = %s", s.database, sqlStringLiteral(s.branch))); err != nil {
				return fmt.Errorf("embeddeddolt: setting branch: %w", err)
			}
		}
	}

	// Forward-drift guard: if this database's schema is AHEAD of the binary,
	// fail fast with a clear "upgrade bd" message before MigrateUp no-ops and a
	// later query dies on a dropped/renamed column. Embedded mode is the mode
	// the stale-binary incident (#4135/#4137) was observed in. The read-only
	// embedded open (OpenReadOnly) already guards this; the writable open did
	// not. Runs after the USE switch so the version read resolves against the
	// target database.
	if err := schema.CheckForwardDrift(ctx, conn); err != nil {
		return err
	}

	// #4259: refuse to silently apply pending migrations to a remote-backed,
	// already-initialized database — independently migrating each clone forks the
	// schema. Embedded mode (the mode the original report was filed against) syncs
	// via Dolt remotes too, so it needs the same gate as server mode.
	//
	// adopt injects the driver-side fast-forward ancestry primitives
	// (mybd-ae1i) so the smart gate can distinguish a losslessly
	// fast-forwardable remote-ahead case (smartAdoptFastForward) from the
	// plain destructive adopt, and auto-execute it: CheckRemoteMigrateGate*
	// calls FastForward and returns nil (proceed, nothing pending) once HEAD
	// has actually advanced; any execution failure (dirty working set raced
	// in, non-fast-forward, concurrent writer) falls back to the plain
	// destructive adopt directive instead of forcing the write.
	adopt := &schema.FastForwardAdopter{
		IsStrictAncestor: func(ctx context.Context, db schema.DBConn, ref string) (bool, error) {
			return versioncontrolops.LocalIsStrictAncestorOf(ctx, db, ref)
		},
		// The raw counts the equal-version data-behind check needs
		// (gastownhall/beads#6575): behind >= 1 whatever ahead is, plus
		// which shape it is so the refusal names the pull the operator
		// will actually get.
		AheadBehind: func(ctx context.Context, db schema.DBConn, ref string) (int, int, error) {
			return versioncontrolops.LocalAheadBehind(ctx, db, ref)
		},
		WorkingSetClean: func(ctx context.Context, db schema.DBConn) (bool, error) {
			return versioncontrolops.WorkingSetClean(ctx, db)
		},
		FastForward: func(ctx context.Context, db schema.DBConn, ref string) error {
			return versioncontrolops.FastForwardAdopt(ctx, db, ref)
		},
		// ReadOnly is deliberately left unset (false) here: this initSchema
		// path is only ever reached via newStore (openStrict,
		// openReadOnlyCommand, or openWorkingSetReconcile intents), all of
		// which perform a writable open — s.readOnly is never true for any
		// of them. The genuinely read-only embedded open, OpenReadOnly,
		// skips initSchema (and this gate) entirely, so there is no
		// read-only signal to plumb through at this injection site the way
		// server mode's cfg.ReadOnly is (dolt/store.go initSchema). If that
		// ever changes — e.g. initSchema starts running on a store that can
		// report readOnly true — wire it here too.
	}
	// gastownhall/beads#8974: `bd dolt pull`'s own open fetches the ref the
	// gate is about to read. Without that, a clone whose last fetch predated
	// the migrator's push looked level with the remote, so the router took
	// it for a first-mover and the migration-consent refusal then failed the
	// open — the pull never ran, and never saw the migration it was run to
	// adopt. With the ref fresh, the fast-forward below adopts it. Only the
	// openRemoteSyncAdopt intent arms this: a dolt.local-only pull, or a
	// pull of another remote, must not fetch the default remote here.
	//
	// It authenticates the way the pull does for a remote with no stored
	// federation credentials (withPeerAuth's fallback): DOLT_REMOTE_USER and
	// DOLT_REMOTE_PASSWORD from the environment. A remote that does have a
	// federation peer row with credentials is not fetched here at all
	// (remoteHasStoredPeerCredentials): resolving the stored pair needs a
	// store connection this half-open store cannot take, and fetching with
	// the ambient pair instead would send the environment's credentials to
	// a remote whose peer row stores its own, which withPeerAuth refuses to
	// do. If the fetch is skipped or fails, routing reads the cached ref, as
	// before, and the refusal says why. A skip returns
	// schema.ErrRefreshSkippedForPeer, so the refusal names the fetch that
	// works rather than asking for this one to be fixed: every pull's open
	// skips it the same way. ExplicitPull is set for symmetry
	// with server mode; an embedded store is not shared, so the fast-forward
	// ran here already.
	if s.intent == openRemoteSyncAdopt {
		adopt.ExplicitPull = true
		adopt.Refresh = func(ctx context.Context, db schema.DBConn, remote string) error {
			stored, err := remoteHasStoredPeerCredentials(ctx, db, remote)
			if err != nil {
				return err
			}
			if stored {
				return schema.ErrRefreshSkippedForPeer
			}
			federationEnvMutex.Lock()
			defer federationEnvMutex.Unlock()
			if s.branch == "" {
				return versioncontrolops.Fetch(ctx, db, remote, remoteAuthUser())
			}
			return versioncontrolops.FetchBranch(ctx, db, remote, s.branch, remoteAuthUser())
		}
	}
	if err := schema.CheckRemoteMigrateGateWithAdopt(ctx, conn, adopt); err != nil {
		var gateErr *schema.RemoteMigrateGateError
		if errors.As(err, &gateErr) && s.toleratesGateRefusal(gateErr) {
			// The gate exists to stop in-place migration on a remote-backed,
			// already-initialized database (#4259), not to block reads or a
			// working-set commit. Warn and continue on the current schema;
			// a plain (openStrict) open still fails with the full
			// migrate-or-adopt guidance.
			// lenientGateWarning owns the rendering (and the rationale for
			// preferring gateErr's shaped body over the blunt bullets).
			if err := s.requireReadableSchema(ctx, conn); err != nil {
				return err
			}
			fmt.Fprint(os.Stderr, lenientGateWarning(s.intent, gateErr))
			return nil
		}
		return err
	}

	// Embedded mode relies on the dolthub/driver/v2's local file/concurrency
	// controls; schema.MigrateUpWithLock requires a sql-server session lock.
	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		// gastownhall/beads#8974: a pull whose pre-gate fetch failed, or was
		// skipped for a federation peer, can pass the gate on its last fetch
		// (the first-mover arm) and be refused here instead of adopting. This
		// refusal is all the operator sees, so it says the fetch failed.
		adopt.AnnotateConsentRefusal(err)
		var consentErr *schema.MigrateConsentError
		if s.toleratesConsentRefusal() && errors.As(err, &consentErr) {
			fmt.Fprint(os.Stderr, consentErr.WorkingSetWarning())
			return nil
		}
		var dirtyErr *schema.DirtyTablesError
		if s.toleratesMigrationRefusal() && errors.As(err, &dirtyErr) {
			// The guard exists to keep dirty user data from being entangled
			// with a migration, but its documented recovery - committing the
			// working set - also opens the store and would otherwise hit
			// this same refusal before it ever runs, deadlocking (#4566). A
			// read-only command must not be bricked by dirty tables either,
			// so both non-strict intents warn and continue on the current
			// schema instead of failing the open.
			if err := s.requireReadableSchema(ctx, conn); err != nil {
				return err
			}
			switch s.intent {
			case openWorkingSetReconcile:
				fmt.Fprintf(os.Stderr,
					"Warning: %v\n"+
						"  Committing the working set at the current schema; when it completes,\n"+
						"  re-run 'bd migrate schema'.\n",
					dirtyErr)
			default: // openReadOnlyCommand
				fmt.Fprintf(os.Stderr,
					"Warning: %v\n"+
						"  Continuing without migrating. Run 'bd dolt commit' to commit the\n"+
						"  working set at the current schema, then re-run 'bd migrate schema'.\n",
					dirtyErr)
			}
			return nil
		}
		var rekeyErr *schema.DependencyRekeyConflictError
		if s.toleratesMigrationRefusal() && errors.As(err, &rekeyErr) {
			// Same principle for the dependency re-key's refusal (#5268): it is
			// a convergence repair, not a precondition for reading, and before
			// that pass existed these clones opened fine. Bricking 'bd list' and
			// 'bd show' on latent id corruption the user cannot even inspect
			// without them would be a worse outcome than a stale primary key.
			// Nothing is lost by continuing: the 0026 marker stays unrecorded,
			// so the next open retries the repair.
			fmt.Fprintf(os.Stderr,
				"Warning: %v\n"+
					"  Continuing without re-keying dependencies. Dependency ids stay as\n"+
					"  they are until the conflict is resolved; run 'bd doctor' to inspect.\n",
				rekeyErr)
			return nil
		}
		return fmt.Errorf("embeddeddolt: migrate: %w", err)
	}

	return nil
}

// GetIssue is implemented in get_issue.go.

func (s *EmbeddedDoltStore) GetIssueByExternalRef(ctx context.Context, externalRef string) (*types.Issue, error) {
	var id string
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		id, err = issueops.GetIssueByExternalRefInTx(ctx, tx, externalRef)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetIssue(ctx, id)
}

// GetIssuesByIDs is implemented in dependencies.go.

// UpdateIssue is implemented in issues.go.

// CloseIssue is implemented in issues.go.

func (s *EmbeddedDoltStore) DeleteIssue(ctx context.Context, id string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		// storage.DeleteIssue carries no actor, so the journal rows record none.
		return issueops.DeleteIssueInTx(ctx, tx, id, issueops.NoRequestActor)
	})
}

// AddDependency is implemented in dependencies.go.

// RemoveDependency is implemented in dependencies.go.

func (s *EmbeddedDoltStore) GetDependencies(ctx context.Context, issueID string) ([]*types.Issue, error) {
	var result []*types.Issue
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetDependenciesInTx(ctx, tx, issueID)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetDependents(ctx context.Context, issueID string) ([]*types.Issue, error) {
	var result []*types.Issue
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetDependentsInTx(ctx, tx, issueID)
		return err
	})
	return result, err
}

// GetDependenciesWithMetadata is implemented in dependencies.go.

// GetDependentsWithMetadata is implemented in dependencies.go.

func (s *EmbeddedDoltStore) GetDependencyTree(ctx context.Context, issueID string, maxDepth int, showAllPaths bool, reverse bool) ([]*types.TreeNode, error) {
	var result []*types.TreeNode
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetDependencyTreeInTx(ctx, tx, issueID, maxDepth, showAllPaths, reverse)
		return err
	})
	return result, err
}

// AddLabel is implemented in labels.go.

// RemoveLabel is implemented in labels.go.

// GetLabels is implemented in labels.go.

func (s *EmbeddedDoltStore) GetIssuesByLabel(ctx context.Context, label string) ([]*types.Issue, error) {
	var ids []string
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		ids, err = issueops.GetIssuesByLabelInTx(ctx, tx, label)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetIssuesByIDs(ctx, ids)
}

// GetReadyWork is implemented in queries.go.

func (s *EmbeddedDoltStore) GetBlockedIssues(ctx context.Context, filter types.WorkFilter) ([]*types.BlockedIssue, error) {
	var result []*types.BlockedIssue
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetBlockedIssuesInTx(ctx, tx, filter)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetEpicsEligibleForClosure(ctx context.Context) ([]*types.EpicStatus, error) {
	var result []*types.EpicStatus
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetEpicsEligibleForClosureInTx(ctx, tx)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) AddIssueComment(ctx context.Context, issueID, author, text string) (*types.Comment, error) {
	var result *types.Comment
	err := s.withConn(ctx, true, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.AddIssueCommentInTx(ctx, tx, issueID, author, text)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetIssueComments(ctx context.Context, issueID string) ([]*types.Comment, error) {
	var result []*types.Comment
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetIssueCommentsInTx(ctx, tx, issueID)
		return err
	})
	return result, err
}

// GetIssueCommentsPage returns one keyset page of an issue's comments in
// (created_at ASC, id ASC) order, resuming strictly after the cursor. See the
// storage.Storage doc for the ordering, sargability, and page-walk-equals-full-
// read contract.
func (s *EmbeddedDoltStore) GetIssueCommentsPage(ctx context.Context, issueID string, after storage.CommentPageCursor, limit int) ([]*types.Comment, error) {
	var result []*types.Comment
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetIssueCommentsPageInTx(ctx, tx, issueID, after, limit)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetEvents(ctx context.Context, issueID string, limit int) ([]*types.Event, error) {
	var result []*types.Event
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetEventsInTx(ctx, tx, issueID, limit)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetAllEventsSince(ctx context.Context, since time.Time) ([]*types.Event, error) {
	var result []*types.Event
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetAllEventsSinceInTx(ctx, tx, since)
		return err
	})
	return result, err
}

// EventsSince returns durable events strictly after the keyset cursor, ordered
// by (created_at ASC, id ASC) and bounded by limit. Durable events table only.
// issueID != "" scopes the feed to one bead's history.
func (s *EmbeddedDoltStore) EventsSince(ctx context.Context, cursor storage.EventCursor, issueID string, limit int) ([]*types.Event, error) {
	var result []*types.Event
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.EventsSinceInTx(ctx, tx, cursor.CreatedAt, cursor.ID, issueID, limit)
		return err
	})
	return result, err
}

// RecordProvenanceEvent appends a provenance event idempotently. inserted is
// false when the deterministic id already existed. Append-only — no update path.
func (s *EmbeddedDoltStore) RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error) {
	err = s.withConn(ctx, true, func(tx *sql.Tx) error {
		var txErr error
		id, inserted, txErr = issueops.RecordProvenanceEventInTx(ctx, tx, ev)
		return txErr
	})
	if err != nil {
		return "", false, err
	}
	return id, inserted, nil
}

func (s *EmbeddedDoltStore) GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	var result []types.ProvenanceEvent
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetProvenanceEventsInTx(ctx, tx, issueID, kindFilter)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	var result []types.ProvenanceEvent
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetProvenanceByRefInTx(ctx, tx, ref)
		return err
	})
	return result, err
}

// RunInTransaction is implemented in transaction.go.

// Close decrements the reference count if this store was opened via Open (the
// process-scoped cache). When other references remain, Close is a no-op — the
// store stays alive for the remaining callers. When the last reference calls
// Close (or if the store was created directly via newStore), the underlying
// resources are released: the final Close waits for the operation in
// progress, if any, then releases the engine, and Closes racing it return
// once it has. Operations still waiting to start fail with a closed-store
// error. Because Close waits for running operations, it must not be called
// from inside one of the store's own callbacks (a RunInTransaction function,
// for one): that operation cannot finish until Close returns.
//
// It is safe to call multiple times.
func (s *EmbeddedDoltStore) Close() error {
	if closeCached(s) {
		return nil
	}
	if s.closed.CompareAndSwap(false, true) {
		err := s.closeEngine()
		s.cleanGitRemoteCacheGarbage()
		return err
	}
	<-s.engine.disposed
	return nil
}

// DoltGC runs Dolt's default, generational garbage collection to reclaim disk
// space.
func (s *EmbeddedDoltStore) DoltGC(ctx context.Context) error {
	return s.withMutatingDBConn(ctx, func(db versioncontrolops.DBConn) error {
		return versioncontrolops.DoltGC(ctx, db)
	})
}

// DoltGCFull runs a full Dolt garbage collection across all storage
// generations.
func (s *EmbeddedDoltStore) DoltGCFull(ctx context.Context) error {
	return s.withMutatingDBConn(ctx, func(db versioncontrolops.DBConn) error {
		return versioncontrolops.DoltGCFull(ctx, db)
	})
}

// ListRemoteRefs returns the names of all cached remote-tracking refs.
func (s *EmbeddedDoltStore) ListRemoteRefs(ctx context.Context) ([]string, error) {
	var refs []string
	err := s.withDBConn(ctx, func(db versioncontrolops.DBConn) error {
		var err error
		refs, err = versioncontrolops.ListRemoteRefs(ctx, db)
		return err
	})
	return refs, err
}

// PruneRemoteRefs deletes all cached remote-tracking refs so a post-squash GC
// can reclaim the history they anchor (bd-agctw). Returns the deleted names.
func (s *EmbeddedDoltStore) PruneRemoteRefs(ctx context.Context) ([]string, error) {
	var pruned []string
	err := s.withMutatingDBConn(ctx, func(db versioncontrolops.DBConn) error {
		var err error
		pruned, err = versioncontrolops.PruneRemoteRefs(ctx, db)
		return err
	})
	return pruned, err
}

// ListTags returns the names of all Dolt tags.
func (s *EmbeddedDoltStore) ListTags(ctx context.Context) ([]string, error) {
	var tags []string
	err := s.withDBConn(ctx, func(db versioncontrolops.DBConn) error {
		var err error
		tags, err = versioncontrolops.ListTags(ctx, db)
		return err
	})
	return tags, err
}

// ImportJSONLData atomically checks if the database is empty and, if so,
// imports parsed issues and config key/value pairs in a single transaction.
// Returns the count of issues imported and, deduplicated in file order, the
// ids it skipped because a retaining retention sweep retired them (an import
// never resurrects a swept row, and they are not counted as imported), or 0
// and nil if the database was not empty. A database holding only tombstones
// has no issue rows, so it counts as empty.
// Does NOT issue DOLT_COMMIT — the caller is responsible for committing
// (e.g. via the PersistentPostRun auto-commit hook).
func (s *EmbeddedDoltStore) ImportJSONLData(
	ctx context.Context,
	issues []*types.Issue,
	configEntries map[string]string,
	actor string,
) (int, []string, error) {
	var imported int
	var retiredIDs []string
	err := s.withConn(ctx, true, func(tx *sql.Tx) error {
		// Atomically check: is the database empty?
		stats := &types.Statistics{}
		if err := issueops.ScanIssueCountsInTx(ctx, tx, stats); err != nil {
			return fmt.Errorf("checking issue count: %w", err)
		}
		if stats.TotalIssues > 0 {
			return nil // database is not empty — skip import
		}

		// Import config entries (memories, etc.)
		for key, value := range configEntries {
			if err := issueops.SetConfigInTx(ctx, tx, key, value); err != nil {
				return fmt.Errorf("importing config %q: %w", key, err)
			}
		}

		if len(issues) == 0 {
			return nil
		}

		// Auto-detect prefix from first issue if not already provided
		if _, hasPrefix := configEntries["issue_prefix"]; !hasPrefix {
			firstPrefix := utils.ExtractIssuePrefix(issues[0].ID)
			if firstPrefix != "" {
				if err := issueops.SetConfigInTx(ctx, tx, "issue_prefix", firstPrefix); err != nil {
					return fmt.Errorf("setting issue_prefix: %w", err)
				}
			}
		}

		// Create all issues in the same transaction
		retired := make(map[string]bool)
		if err := issueops.CreateIssuesInTx(ctx, tx, issues, actor, storage.BatchCreateOptions{
			SkipPrefixValidation: true,
			// Defense-in-depth (GH#3955): the embedded fast-path is the primary
			// auto-import route for 1.0+ users and is gated by the in-transaction
			// emptiness check above. Make it insert-if-new too so a regression in
			// that check cannot clobber live rows — matching the server-mode
			// fallback's conflict-skip behavior.
			ConflictSkip: true,
			// A row whose id a retaining sweep retired is skipped, never
			// written; the callback names it so the count below leaves it out.
			OnRetiredID: func(issueID string) { retired[issueID] = true },
		}); err != nil {
			return err
		}

		imported, retiredIDs = 0, nil
		listed := make(map[string]bool, len(retired))
		for _, issue := range issues {
			if !retired[issue.ID] {
				imported++
			} else if !listed[issue.ID] {
				listed[issue.ID] = true
				retiredIDs = append(retiredIDs, issue.ID)
			}
		}
		return nil
	})
	return imported, retiredIDs, err
}

// Flatten squashes all Dolt commit history into a single commit.
// Pins a single *sql.Conn for session-scoped stored procedures.
func (s *EmbeddedDoltStore) Flatten(ctx context.Context) error {
	return s.withMutatingDBConn(ctx, func(db versioncontrolops.DBConn) error {
		if pooled, ok := db.(*sql.DB); ok {
			conn, err := pooled.Conn(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			return versioncontrolops.Flatten(ctx, conn)
		}
		return versioncontrolops.Flatten(ctx, db)
	})
}

// Compact squashes old Dolt commits while preserving recent ones.
// Pins a single *sql.Conn for session-scoped stored procedures.
func (s *EmbeddedDoltStore) Compact(ctx context.Context, initialHash, boundaryHash, headHash string, oldCommits int, recentHashes []string) error {
	return s.withMutatingDBConn(ctx, func(db versioncontrolops.DBConn) error {
		// withDBConn returns *sql.DB; pin a single connection for
		// session-scoped operations (checkout, reset, cherry-pick).
		if pooled, ok := db.(*sql.DB); ok {
			conn, err := pooled.Conn(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			return versioncontrolops.Compact(ctx, conn, initialHash, boundaryHash, headHash, oldCommits, recentHashes)
		}
		return versioncontrolops.Compact(ctx, db, initialHash, boundaryHash, headHash, oldCommits, recentHashes)
	})
}

// Path returns the embedded dolt data directory (.beads/embeddeddolt/).
func (s *EmbeddedDoltStore) Path() string {
	return s.dataDir
}

// CLIDir returns the directory for dolt CLI operations (push/pull/remote).
// This is the actual database directory within the data dir.
func (s *EmbeddedDoltStore) CLIDir() string {
	if s.dataDir == "" {
		return ""
	}
	return filepath.Join(s.dataDir, s.database)
}

// ActiveDatabaseSize returns the approximate size of this store's active
// database directory. Sibling databases under the embedded data root are not
// part of the result.
func (s *EmbeddedDoltStore) ActiveDatabaseSize(ctx context.Context) (int64, error) {
	if s.closed.Load() {
		return 0, errClosed
	}
	activeDir := s.CLIDir()
	if activeDir == "" {
		return 0, fmt.Errorf("embeddeddolt: active database directory is empty")
	}
	size, err := storage.MeasureDirectorySize(ctx, activeDir)
	if err != nil {
		return 0, fmt.Errorf("measure active database directory %q: %w", activeDir, err)
	}
	return size, nil
}

// ---------------------------------------------------------------------------
// storage.VersionControl
// ---------------------------------------------------------------------------

// Branch, Checkout, CurrentBranch, DeleteBranch, ListBranches are
// implemented in version_control.go via versioncontrolops.

// CommitPending commits all working set changes and reports whether a commit
// actually landed. It gets that from commitAll's returned bool rather than
// inspecting Commit's error or reading HEAD before and after: as of GH#3886,
// Commit itself tolerates Dolt's "nothing to commit" response (matching the
// server store) and returns nil for it, so an error-based check here would
// report every clean-store call as "committed", and a HEAD-before/HEAD-after
// comparison would cost two extra engine opens on every call (this runs on
// every embedded pull/sync) and race against any concurrent HEAD movement.
func (s *EmbeddedDoltStore) CommitPending(ctx context.Context, actor string) (bool, error) {
	msg := fmt.Sprintf("bd: commit pending changes by %s", actor)
	return s.commitAll(ctx, msg, true)
}

// CommitExists is implemented in version_control.go via versioncontrolops.

func (s *EmbeddedDoltStore) GetCurrentCommit(ctx context.Context) (string, error) {
	var hash string
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&hash)
	})
	return hash, err
}

// Status, Log, Merge, GetConflicts, ResolveConflicts are implemented in
// version_control.go via versioncontrolops.

// ---------------------------------------------------------------------------
// storage.HistoryViewer
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) History(ctx context.Context, issueID string) ([]*storage.HistoryEntry, error) {
	var result []*storage.HistoryEntry
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.HistoryInTx(ctx, tx, issueID)
		return err
	})
	return result, err
}

// ListVersions implements storage.VersionLister over issue_versions.
func (s *EmbeddedDoltStore) ListVersions(ctx context.Context, issueID string) ([]storage.IssueVersion, error) {
	var result []storage.IssueVersion
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.ListVersionsInTx(ctx, tx, issueID)
		return err
	})
	return result, err
}

// ParticipatingIssueIDs implements storage.HistoryParticipation: which of ids
// name an issues-table row whose participation_generation is set.
func (s *EmbeddedDoltStore) ParticipatingIssueIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	var participating map[string]struct{}
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		participating, err = issueops.ParticipatingIssueIDsInTx(ctx, tx, ids)
		return err
	})
	return participating, err
}

var _ storage.HistoryParticipation = (*EmbeddedDoltStore)(nil)

func (s *EmbeddedDoltStore) AsOf(ctx context.Context, issueID string, ref string) (*types.Issue, error) {
	var result *types.Issue
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.AsOfInTx(ctx, tx, issueID, ref)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) Diff(ctx context.Context, fromRef, toRef string) ([]*storage.DiffEntry, error) {
	var result []*storage.DiffEntry
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.DiffInTx(ctx, tx, fromRef, toRef)
		return err
	})
	return result, err
}

// PreviousExternalRef returns the external_ref value recorded for issueID
// as of the most recent commit at or before asOf.
// Implements storage.ExternalRefHistoryQuerier.
func (s *EmbeddedDoltStore) PreviousExternalRef(ctx context.Context, issueID string, asOf time.Time) (string, bool, error) {
	var ref string
	var found bool
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		ref, found, err = issueops.PreviousExternalRefInTx(ctx, tx, issueID, asOf)
		return err
	})
	return ref, found, err
}

// ---------------------------------------------------------------------------
// storage.RemoteStore
// ---------------------------------------------------------------------------

// RemoveRemote, ListRemotes, Push, Pull, ForcePush, Fetch, PushTo, PullFrom
// are implemented in version_control.go via versioncontrolops.

// ---------------------------------------------------------------------------
// storage.SyncStore
// ---------------------------------------------------------------------------

// Sync and SyncStatus are implemented in federation.go.

// ---------------------------------------------------------------------------
// storage.FederationStore
// ---------------------------------------------------------------------------

// AddFederationPeer, GetFederationPeer, ListFederationPeers, RemoveFederationPeer
// are implemented in federation.go via issueops.

// ---------------------------------------------------------------------------
// storage.BulkIssueStore
// ---------------------------------------------------------------------------

// CreateIssuesWithFullOptions is implemented in create_issue.go.

func (s *EmbeddedDoltStore) DeleteIssues(ctx context.Context, ids []string, cascade bool, force bool, dryRun bool) (*types.DeleteIssuesResult, error) {
	var result *types.DeleteIssuesResult
	err := s.withConn(ctx, !dryRun, func(tx *sql.Tx) error {
		var err error
		// storage.DeleteIssues carries no actor, so the journal rows record none.
		result, err = issueops.DeleteIssuesInTx(ctx, tx, ids, cascade, force, dryRun, issueops.NoRequestActor)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) DeleteIssuesBySourceRepo(ctx context.Context, sourceRepo string) (int, error) {
	var count int
	err := s.withConn(ctx, true, func(tx *sql.Tx) error {
		var err error
		count, err = issueops.DeleteIssuesBySourceRepoInTx(ctx, tx, sourceRepo)
		return err
	})
	return count, err
}

func (s *EmbeddedDoltStore) UpdateIssueID(ctx context.Context, oldID, newID string, issue *types.Issue, actor string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.UpdateIssueIDInTx(ctx, tx, oldID, newID, issue, actor)
	})
}

// ClaimIssue is implemented in issues.go.

func (s *EmbeddedDoltStore) PromoteFromEphemeral(ctx context.Context, id string, actor string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.PromoteFromEphemeralInTx(ctx, tx, id, actor)
	})
}

// PartitionWispIDs reports which of ids currently live in the wisps table
// (batched membership query; IDs absent from the wisps table are returned as
// permanent). Export's plane-marker stamping uses this to tell an unpromoted
// no-history wisp apart from a promoted one, which row flags cannot do
// (bd-r9uce).
func (s *EmbeddedDoltStore) PartitionWispIDs(ctx context.Context, ids []string) (wispIDs, permIDs []string, err error) {
	err = s.withConn(ctx, false, func(tx *sql.Tx) error {
		var inErr error
		wispIDs, permIDs, inErr = issueops.PartitionWispIDsInTx(ctx, tx, ids)
		return inErr
	})
	return wispIDs, permIDs, err
}

// GetNextChildID is implemented in child_id.go.

// ---------------------------------------------------------------------------
// storage.DependencyQueryStore
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) GetDependencyRecords(ctx context.Context, issueID string) ([]*types.Dependency, error) {
	var result []*types.Dependency
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		m, err := issueops.GetDependencyRecordsForIssuesInTx(ctx, tx, []string{issueID})
		if err != nil {
			return err
		}
		result = m[issueID]
		return nil
	})
	return result, err
}

// GetDependentRecords returns raw dependency rows whose target is targetID,
// without hydrating the source issues. Delegates to shared query logic.
func (s *EmbeddedDoltStore) GetDependentRecords(ctx context.Context, targetID string, depType string, limit int, afterID string) ([]*types.Dependency, error) {
	var result []*types.Dependency
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetDependentRecordsInTx(ctx, tx, targetID, depType, limit, afterID)
		return err
	})
	return result, err
}

// CountDependentRecords returns the total inbound-edge count of targetID across
// both dependency tables. Delegates to issueops.CountDependentRecordsInTx.
func (s *EmbeddedDoltStore) CountDependentRecords(ctx context.Context, targetID string, depType string) (int, error) {
	var n int
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		n, err = issueops.CountDependentRecordsInTx(ctx, tx, targetID, depType)
		return err
	})
	return n, err
}

// IsBlocked is implemented in issues.go.

// GetNewlyUnblockedByClose is implemented in issues.go.

// DetectCycles is implemented in dependencies.go.

func (s *EmbeddedDoltStore) FindWispDependentsRecursive(ctx context.Context, ids []string) (map[string]bool, error) {
	var result map[string]bool
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.FindWispDependentsRecursiveInTx(ctx, tx, ids)
		return err
	})
	return result, err
}

// ---------------------------------------------------------------------------
// storage.AnnotationQueryStore
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) AddComment(ctx context.Context, issueID, actor, comment string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.AddCommentEventInTx(ctx, tx, issueID, actor, comment)
	})
}

func (s *EmbeddedDoltStore) ImportIssueComment(ctx context.Context, issueID, author, text string, createdAt time.Time) (*types.Comment, error) {
	var result *types.Comment
	err := s.withConn(ctx, true, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.ImportIssueCommentInTx(ctx, tx, issueID, author, text, createdAt)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetCommentsForIssues(ctx context.Context, issueIDs []string) (map[string][]*types.Comment, error) {
	var result map[string][]*types.Comment
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetCommentsForIssuesInTx(ctx, tx, issueIDs)
		return err
	})
	return result, err
}

// ---------------------------------------------------------------------------
// storage.ConfigMetadataStore
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) DeleteConfig(ctx context.Context, key string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.DeleteConfigInTx(ctx, tx, key)
	})
}

func (s *EmbeddedDoltStore) GetCustomStatuses(ctx context.Context) ([]string, error) {
	detailed, err := s.GetCustomStatusesDetailed(ctx)
	if err != nil {
		return nil, err
	}
	return types.CustomStatusNames(detailed), nil
}

func (s *EmbeddedDoltStore) GetCustomStatusesDetailed(ctx context.Context) ([]types.CustomStatus, error) {
	var result []types.CustomStatus
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var txErr error
		result, txErr = issueops.ResolveCustomStatusesDetailedInTx(ctx, tx)
		return txErr
	})
	if err != nil {
		// DB unavailable — fall back to config.yaml.
		if yamlStatuses := config.GetCustomStatusesFromYAML(); len(yamlStatuses) > 0 {
			return issueops.ParseStatusFallback(yamlStatuses), nil
		}
		return nil, nil
	}
	return result, nil
}

func (s *EmbeddedDoltStore) GetCustomTypes(ctx context.Context) ([]string, error) {
	var result []string
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var txErr error
		result, txErr = issueops.ResolveCustomTypesInTx(ctx, tx)
		return txErr
	})
	if err != nil {
		// DB unavailable — fall back to config.yaml.
		if yamlTypes := config.GetCustomTypesFromYAML(); len(yamlTypes) > 0 {
			return yamlTypes, nil
		}
		return nil, err
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// storage.CompactionStore
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) CheckEligibility(ctx context.Context, issueID string, tier int) (bool, string, error) {
	var eligible bool
	var reason string
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		eligible, reason, err = issueops.CheckEligibilityInTx(ctx, tx, issueID, tier)
		return err
	})
	return eligible, reason, err
}

func (s *EmbeddedDoltStore) ApplyCompaction(ctx context.Context, issueID string, tier int, originalSize int, _ int, commitHash string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.ApplyCompactionInTx(ctx, tx, issueID, tier, originalSize, commitHash)
	})
}

func (s *EmbeddedDoltStore) SnapshotIssue(ctx context.Context, issueID string, tier int) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.SnapshotIssueInTx(ctx, tx, issueID, tier)
	})
}

func (s *EmbeddedDoltStore) GetCompactionSnapshot(ctx context.Context, issueID string) (*types.IssueSnapshot, error) {
	var snap *types.IssueSnapshot
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		snap, err = issueops.GetLatestSnapshotInTx(ctx, tx, issueID)
		return err
	})
	return snap, err
}

func (s *EmbeddedDoltStore) RestoreFromSnapshot(ctx context.Context, issueID string) (*types.IssueSnapshot, error) {
	var snap *types.IssueSnapshot
	err := s.withConn(ctx, true, func(tx *sql.Tx) error {
		var err error
		snap, err = issueops.RestoreFromSnapshotInTx(ctx, tx, issueID)
		return err
	})
	return snap, err
}

func (s *EmbeddedDoltStore) GetTier1Candidates(ctx context.Context) ([]*types.CompactionCandidate, error) {
	var result []*types.CompactionCandidate
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetTier1CandidatesInTx(ctx, tx)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetTier2Candidates(ctx context.Context) ([]*types.CompactionCandidate, error) {
	var result []*types.CompactionCandidate
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetTier2CandidatesInTx(ctx, tx)
		return err
	})
	return result, err
}

// ---------------------------------------------------------------------------
// storage.AdvancedQueryStore
// ---------------------------------------------------------------------------

func (s *EmbeddedDoltStore) GetRepoMtime(ctx context.Context, repoPath string) (int64, error) {
	var result int64
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetRepoMtimeInTx(ctx, tx, repoPath)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) SetRepoMtime(ctx context.Context, repoPath, jsonlPath string, mtimeNs int64) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.SetRepoMtimeInTx(ctx, tx, repoPath, jsonlPath, mtimeNs)
	})
}

func (s *EmbeddedDoltStore) ClearRepoMtime(ctx context.Context, repoPath string) error {
	return s.withConn(ctx, true, func(tx *sql.Tx) error {
		return issueops.ClearRepoMtimeInTx(ctx, tx, repoPath)
	})
}

// GetMoleculeProgress is implemented in queries.go.

func (s *EmbeddedDoltStore) GetMoleculeLastActivity(ctx context.Context, moleculeID string) (*types.MoleculeLastActivity, error) {
	var result *types.MoleculeLastActivity
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetMoleculeLastActivityInTx(ctx, tx, moleculeID)
		return err
	})
	return result, err
}

func (s *EmbeddedDoltStore) GetStaleIssues(ctx context.Context, filter types.StaleFilter) ([]*types.Issue, error) {
	var result []*types.Issue
	err := s.withConn(ctx, false, func(tx *sql.Tx) error {
		var err error
		result, err = issueops.GetStaleIssuesInTx(ctx, tx, filter)
		return err
	})
	return result, err
}

// Compile-time proof that this leg serves versions -- see the matching
// assertion in internal/storage/dolt/versioned.go for why it lives in the
// leg's own package.
var _ storage.VersionLister = (*EmbeddedDoltStore)(nil)
