package uow

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/doltremote"
	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
	db "github.com/steveyegge/beads/internal/storage/domain/db"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/storage/sqlbuild"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

const (
	defaultBranch           = "main"
	defaultProxyIdleTimeout = configfile.DefaultProxyIdleTimeout
)

type doltSQLProvider struct {
	defaultBranch string
	// dbMu guards db against Close: a library host (internal/storage/uowstore)
	// may begin a unit of work or read the pool on one goroutine while another
	// closes the provider. Readers go through pool().
	dbMu sync.RWMutex
	db   *sql.DB
	// serverEndpoint is the exact transport endpoint used by the migration
	// connection. Fresh-bootstrap reset authority is bound to it together with
	// the Dolt server UUID, database name, and initial HEAD.
	serverEndpoint string
	// endpointResolver re-resolves the proxy endpoint for new physical
	// connections of db once the provider is handed out; nil when the
	// provider's pool keeps a fixed address. See proxyEndpointResolver.
	endpointResolver *proxyEndpointResolver
	// teamServer: schema is owned by beads-team-server (bts) — bd never
	// creates the database or migrates, only verifies the schema version.
	teamServer bool
	// expectedProjectID is the calling workspace's project identity, asserted
	// on open: strictly against a team-server database (checkTeamServerIdentity),
	// and leniently on a plain open, where the CLI sets it only for a
	// --database/--db excursion (checkExcursionIdentity). Empty means "no
	// assertion available" (bd init, which adopts; server-wide maintenance; a
	// workspace predating project identity; a plain open of the configured
	// database) and skips the check.
	expectedProjectID string
	// preview: the command that opened this provider is an explicitly
	// non-mutating preview (--dry-run, --inspect). The open creates no
	// database and applies no migration; see providerOptions.preview.
	preview bool
	// readOnly: the command that opened this provider only reads. Unlike
	// preview it still bootstraps and migrates normally — it only changes what
	// happens when the migration gate REFUSES; see providerOptions.readOnly.
	readOnly bool
	// proxiedServerMode: the workspace that opened this provider is in
	// proxied-server mode, so the commands the proxied front door refuses are
	// off the table for its operator; see providerOptions.proxiedServerMode.
	proxiedServerMode bool
	// pullRunsHere: a proxied-server open of bd's own managed local server,
	// whose workspace runs `bd dolt pull` and `bd dolt push` itself
	// (schema.RemoteMigrateGateError.PullRunsHere). Set by openAndInitSchema
	// from providerOptions.managedLocalBackend.
	pullRunsHere bool
	// remoteSyncOpen and refreshRemote: see providerOptions.remoteSyncOpen.
	remoteSyncOpen bool
	refreshRemote  string
	// eventsJournalEnabled activates the durable events journal for THIS
	// provider instance only. See SetEventsJournalEnabled.
	eventsJournalEnabled atomic.Bool
	// journalShape caches the ONE INFORMATION_SCHEMA probe SetEventsJournalEnabled
	// runs on activation (issueops.ProbeJournalShape, PR A1). Nil means the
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
	// provider instance only. See SetVersionedHistoryEnabled and
	// DeferVersionedHistory.
	versionedHistory issueops.VersionedHistorySwitch
}

// SetEventsJournalEnabled activates the durable events journal for every unit
// of work this provider begins from now on. Per instance, never process-global:
// a process can hold several providers at once, and enabling one must not
// enable the rest.
//
// Emission itself lives at the issueops seam that the domain/db repositories
// call, but the seam only emits for a transaction activation is BOUND to (see
// BeginTx). Without that binding the uow plumbing writes mutations while
// journaling nothing — the failure is invisible, because the code runs and the
// write lands and the journal is simply empty.
//
// Activating also probes bd_events_journal's actual shape ONCE
// (issueops.ProbeJournalShape, PR A1), bounded by
// issueops.JournalShapeProbeTimeout, and caches the result for this
// instance's lifetime; EventsJournalActivationError reports whether that
// probe found a shape the journal cannot run against. A probe that could not
// run degrades to the canonical shape (issueops.JournalActivationError).
// Deactivating clears both and skips the probe entirely — a disabled provider
// accepts any shape. After Close the probe is skipped too (the pool is gone);
// a pool closed mid-probe fails the probe, which degrades as above.
func (p *doltSQLProvider) SetEventsJournalEnabled(enabled bool) {
	p.eventsJournalEnabled.Store(enabled)
	if !enabled {
		p.journalShape.Store(nil)
		p.journalActivationErr.Store(nil)
		return
	}
	db, err := p.pool()
	if err != nil {
		// Closed: there is no pool to probe, and no write can follow.
		p.journalShape.Store(nil)
		p.journalActivationErr.Store(nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), issueops.JournalShapeProbeTimeout)
	defer cancel()
	shape, err := issueops.ProbeJournalShape(ctx, db)
	p.journalShape.Store(shape)
	if activationErr := issueops.JournalActivationError(err); activationErr != nil {
		p.journalActivationErr.Store(&activationErr)
		return
	}
	p.journalActivationErr.Store(nil)
}

// EventsJournalActivationError implements storage.EventsJournalShapeChecker:
// nil unless the last SetEventsJournalEnabled(true) call found a table shape
// the journal cannot run against (PR A1).
func (p *doltSQLProvider) EventsJournalActivationError() error {
	if ptr := p.journalActivationErr.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// SetVersionedHistoryEnabled activates dual-write issue-version history for
// every unit of work this provider begins from now on. Per instance, never
// process-global — see SetEventsJournalEnabled.
func (p *doltSQLProvider) SetVersionedHistoryEnabled(enabled bool) {
	p.versionedHistory.Set(enabled)
}

// DeferVersionedHistory leaves this provider's switch to resolve
// (storage.VersionedHistoryDeferrer). BeginTx answers it inside the first
// unit of work, after START TRANSACTION: one SELECT on a session that is
// pinned anyway, rather than a unit of work of its own at construction. A
// unit of work does not say whether it will write, so that first one may be a
// read.
func (p *doltSQLProvider) DeferVersionedHistory(resolve storage.VersionedHistoryResolver) {
	p.versionedHistory.Defer(resolve)
}

type bootstrapPreparationError struct {
	err       error
	retryable bool
}

func (e *bootstrapPreparationError) Error() string {
	return e.err.Error()
}

func (e *bootstrapPreparationError) Unwrap() error {
	return e.err
}

func classifyInitSchemaError(err error) error {
	var preparationErr *bootstrapPreparationError
	if errors.As(err, &preparationErr) {
		if preparationErr.retryable {
			return fmt.Errorf("uow: bootstrap preparation: %w", err)
		}
		return backoff.Permanent(err)
	}
	if isSerializationError(err) || schema.IsMigrationLockError(err) {
		return fmt.Errorf("uow: migrate: %w", err)
	}
	return backoff.Permanent(fmt.Errorf("uow: migrate: %w", err))
}

// ProviderOption tunes how a SQL-server unit-of-work provider opens. Options
// are variadic so the existing constructor call sites — every one of which
// wants the ordinary mutating open — stay unchanged.
type ProviderOption func(*providerOptions)

type providerOptions struct {
	// advisory receives the managed root password's one-time account audit
	// (managedroot.FlushPendingAudit). nil keeps the audit for a later open
	// that takes advisories (a person's command, not --json, --quiet or a
	// probe).
	advisory io.Writer
	// preview opens for a command that promised not to mutate anything
	// (--dry-run, --inspect). Such a command must reach its own RunE before
	// anything writes, so the open may neither CREATE DATABASE nor run
	// MigrateUpWithLock: both happen during root pre-run, before the flag the
	// user passed has had any effect. An absent or behind database is
	// reported by the preview's own query rather than repaired implicitly —
	// the same contract embeddeddolt.OpenForPreviewCommand gives the embedded
	// path.
	preview bool
	// readOnly opens for a command that only reads (bd list, show, …). It is
	// deliberately weaker than preview: the open still creates and migrates as
	// usual, because a read command on a fresh or behind workspace has always
	// been served by the ordinary open. It changes exactly one thing — when
	// the shared-store migration gate refuses, the open warns and attaches to
	// the database at its current schema instead of failing, so reads keep
	// working through the upgrade window while the current schema has every
	// column this binary's reads select. That is the same warn-and-continue
	// contract embeddeddolt gives its read-only-command intent.
	readOnly bool
	// workingSetReconcile opens for a command that commits the working set
	// rather than writing beads (bd dolt commit; the provider-side
	// counterpart of dolt.Config.LenientOpen's commands). It changes nothing
	// about the open itself. It exists so OpensForBeadWrites can tell such an
	// open from one that writes beads.
	workingSetReconcile bool
	// proxiedServerMode records that the WORKSPACE is in proxied-server mode,
	// which this provider cannot infer: it is the single funnel for the
	// proxied CLI and for `bd serve`'s own provider on a SERVER-mode
	// workspace, and both front a Dolt sql-server through the same dbproxy.
	// The distinction matters to the guidance the migration gate's refusals
	// print, which depends on what the front door runs. A proxied front door
	// refuses the bare `bd migrate schema` (#6656). An external or
	// team-server one also refuses `bd dolt pull` and `bd dolt push` before
	// they open anything (proxy.dolt_pull.unsupported), so the #6575
	// data-behind stop has to name where that pull can be run; a
	// managed-local one runs them (managedLocalBackend). On a server-mode
	// workspace all of them work, and saying otherwise would be the same
	// class of wrong guidance in the other direction.
	proxiedServerMode bool
	// managedLocalBackend records that the provider fronts bd's own managed
	// local server (NewDoltServerUOWProvider with proxy.BackendLocalServer),
	// not an external one. The constructor sets it; it is not an option a
	// caller can pass. Together with proxiedServerMode it marks a
	// managed-local proxied-server workspace, whose gate refusals carry
	// schema.RemoteMigrateGateError.PullRunsHere.
	managedLocalBackend bool
	// remoteSyncOpen opens for `bd dolt pull` on a proxied-server workspace
	// (cmd/bd's isRemoteSyncCommand), the provider-side counterpart of
	// dolt.Config.RemoteSyncOpen. It changes exactly one thing: when the
	// migration gate refuses with the #6575 data-behind stop, whose remedy
	// is that pull, the open warns and attaches to the database at its
	// current schema instead of failing. Every other refusal still fails
	// the open.
	remoteSyncOpen bool
	// refreshRemote, set only with remoteSyncOpen, names the remote the
	// gate's adopter fetches before the smart gate reads its cached ref
	// (gastownhall/beads#8974's Refresh), so the stop a proxied pull prints
	// reflects the remote as it is now. cmd/bd passes "origin" only for a
	// pull of the default remote with remote sync enabled
	// (remoteSyncAdopts); empty means no fetch. Unlike the server store's
	// RemoteSyncAdopt it never arms the fast-forward: a proxied pull does
	// not adopt a migrated remote.
	refreshRemote string
	// rotateServerLog lets the proxy start rotate the server log
	// (proxy.OpenOpts.RotateLogFile). Only the caller knows whether bd owns
	// that file: bd sets it for its default server.log, never for a log path
	// the operator chose.
	rotateServerLog bool
	// proxyExecutable resolves the binary spawned as the proxy child when no
	// proxy is running (proxy.OpenOpts.ResolveExecutable). Nil keeps the
	// proxy package default, the running executable: right for bd, wrong
	// for a library host.
	proxyExecutable func() (string, error)
	// proxyHeldByOpener keeps a proxy this provider spawns up for as long as
	// this process lives (proxy.OpenOpts.HeldByOpener,
	// gastownhall/beads#8985). Only `bd serve`'s server-mode provider sets
	// it: that proxy has serve as its only client and would otherwise idle
	// out in every quiet period. A proxied workspace's proxy is shared by
	// every bd process on the workspace and keeps its configured idle
	// timeout.
	proxyHeldByOpener bool
}

// WithPreview opens the provider for a non-mutating preview command.
func WithPreview() ProviderOption {
	return func(o *providerOptions) { o.preview = true }
}

// WithReadOnly opens the provider for a command that only reads.
func WithReadOnly() ProviderOption {
	return func(o *providerOptions) { o.readOnly = true }
}

// WithWorkingSetReconcile marks the provider as opened for a command that
// commits the working set rather than writing beads.
func WithWorkingSetReconcile() ProviderOption {
	return func(o *providerOptions) { o.workingSetReconcile = true }
}

// OpensForBeadWrites reports whether a provider opened with opts is going to
// write beads: false for a preview, a read-only open, or a working-set
// reconcile. Events-journal activation reads it to decide whether a journal
// table the journal cannot run against refuses the open (eventsjournal.Apply).
func OpensForBeadWrites(opts ...ProviderOption) bool {
	resolved := applyProviderOptions(opts)
	return !resolved.preview && !resolved.readOnly && !resolved.workingSetReconcile
}

// WithProxiedServerMode marks the open as belonging to a proxied-server-mode
// workspace. See providerOptions.proxiedServerMode: only the refusal guidance
// depends on it, and only the proxied CLI open may set it.
func WithProxiedServerMode() ProviderOption {
	return func(o *providerOptions) { o.proxiedServerMode = true }
}

// WithRemoteSyncOpen opens the provider for `bd dolt pull`; see
// providerOptions.remoteSyncOpen and providerOptions.refreshRemote. A
// non-empty refreshRemote also fetches that remote's branch once before the
// migration gate routes.
func WithRemoteSyncOpen(refreshRemote string) ProviderOption {
	return func(o *providerOptions) {
		o.remoteSyncOpen = true
		o.refreshRemote = refreshRemote
	}
}

// WithAdvisory sends the one-time account audit of a managed server whose
// root this open or its proxy child just secured to w. Without it the audit
// is kept for a later open that passes one.
func WithAdvisory(w io.Writer) ProviderOption {
	return func(o *providerOptions) { o.advisory = w }
}

// WithServerLogRotation lets the proxy start rotate an oversized server log.
// See providerOptions.rotateServerLog: pass it only for a log bd owns.
func WithServerLogRotation() ProviderOption {
	return func(o *providerOptions) { o.rotateServerLog = true }
}

// WithProxyExecutable names the binary to spawn as `<binary> db-proxy-child`
// when no proxy is running for the root, instead of the running executable.
// The Go SDK passes a resolver for `bd` on PATH so it never execs its host.
// The resolver is consulted lazily, only on the spawn path (including
// rediscovery after the proxy retires on idle); an error wrapping
// proxy.ErrNoProxyExecutable fails the open without waiting.
func WithProxyExecutable(resolve func() (string, error)) ProviderOption {
	return func(o *providerOptions) { o.proxyExecutable = resolve }
}

// WithProxyHeldByOpener keeps a proxy this provider spawns up for as long as
// the calling process lives; see providerOptions.proxyHeldByOpener.
func WithProxyHeldByOpener() ProviderOption {
	return func(o *providerOptions) { o.proxyHeldByOpener = true }
}

func applyProviderOptions(opts []ProviderOption) providerOptions {
	var resolved providerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&resolved)
		}
	}
	return resolved
}

var (
	_ UnitOfWorkProvider                 = (*doltSQLProvider)(nil)
	_ TxProvider                         = (*doltSQLProvider)(nil)
	_ storage.EventsJournalConfigurer    = (*doltSQLProvider)(nil)
	_ storage.EventsJournalShapeChecker  = (*doltSQLProvider)(nil)
	_ storage.VersionedHistoryConfigurer = (*doltSQLProvider)(nil)
	_ storage.VersionedHistoryDeferrer   = (*doltSQLProvider)(nil)
	_ SQLDBSource                        = (*doltSQLProvider)(nil)
)

func (p *doltSQLProvider) NewUOW(ctx context.Context) (UnitOfWork, error) {
	return NewUOW(ctx, p)
}

// SQLDBSource is implemented by a provider that can hand out its connection
// pool. It exists for library hosts (internal/storage/uowstore) that must
// offer the same raw-SQL escape hatch DoltStore.UnderlyingDB does.
type SQLDBSource interface {
	UnderlyingDB() *sql.DB
}

// UnderlyingDB returns the provider's connection pool, or nil once the
// provider is closed. For a proxied provider every connection speaks BDPROXY1
// to the per-root proxy, so the pool is already authenticated.
//
// RAW-SQL ESCAPE HATCH: statements on this pool bypass units of work, so they
// fire no hooks, write nothing to the events journal or versioned history,
// and mint no Dolt commit. The caveat is DoltStore.UnderlyingDB's.
func (p *doltSQLProvider) UnderlyingDB() *sql.DB {
	db, _ := p.pool()
	return db
}

// ErrProviderClosed is returned by a provider operation that needs the
// connection pool after Close released it.
var ErrProviderClosed = errors.New("uow: provider is closed")

// pool returns the connection pool, or ErrProviderClosed after Close.
func (p *doltSQLProvider) pool() (*sql.DB, error) {
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	if p.db == nil {
		return nil, ErrProviderClosed
	}
	return p.db, nil
}

func (p *doltSQLProvider) Close(ctx context.Context) error {
	// Stop rediscovery first, so no discovery worker outlives the provider.
	if p.endpointResolver != nil {
		p.endpointResolver.close()
	}
	p.dbMu.Lock()
	db := p.db
	p.db = nil
	p.dbMu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}

func (p *doltSQLProvider) BeginTx(ctx context.Context) (Tx, error) {
	db, err := p.pool()
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("uow: pin connection: %w", err)
	}

	_, err = conn.ExecContext(ctx, "START TRANSACTION;")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("uow: failed to start transaction: %w", err)
	}

	// A pending versioned-history switch is answered inside this transaction.
	// When that read fails the unit of work does not begin: it would otherwise
	// run scoped off (issueops.VersionedHistorySwitch.ResolveIn).
	versioned, err := p.versionedHistory.ResolveIn(ctx, conn)
	if err != nil {
		return nil, (&doltServerTx{conn: conn}).closeOpenTxAfterFailure(ctx, fmt.Errorf("uow: %w", err))
	}

	// Bind journal and versioned-history activation to the connection this unit
	// of work is pinned to, AFTER START TRANSACTION so the seq allocation's
	// UPDATE and the SELECT that must observe it are inside one transaction on
	// one session. Both scopes are released when the connection is
	// (doltServerTx.releaseConn / poisonConn), so an entry cannot outlive its
	// transaction. The blocked-recheck scope is bound and released the same
	// way; Commit takes what it recorded once the transaction has committed.
	// The shape scope carries the probe SetEventsJournalEnabled cached. The
	// activation switch deliberately does NOT depend on it: an enabled provider
	// whose probe produced no shape writes with the canonical column list, so a
	// table the journal cannot run against fails the write loudly instead of
	// letting the mutation commit with no journal row
	// (storage.EventsJournalShapeChecker). Reads share this same BeginTx, and
	// are never gated by the activation switch — only by the shape — since
	// EventsJournalCursor has no enabled/disabled concept of its own.
	return &doltServerTx{
		conn:              conn,
		clearJournalScope: issueops.ScopeEventsJournalTransaction(conn, p.eventsJournalEnabled.Load()),
		clearJournalShape: issueops.ScopeEventsJournalShape(conn, p.journalShape.Load()),
		clearVersionScope: issueops.ScopeVersionedHistoryTransaction(conn, versioned),
		clearRecheckScope: issueops.ScopeBlockedRecheckTransaction(conn),
	}, nil
}

// selectProbeDatabase lets schema's pre-lock convergence probe reach the
// database on a session that is not yet on one. openAndInitSchema has two entry
// shapes since wy-s8ytnw, and only one of them needs this: the steady-state
// open connects straight to the target database, so the probe reads it from
// DATABASE() and returns before consulting the selector at all
// (schema.selectTargetDatabase). The fall-through open still pins its
// schema-init pool with an EMPTY DSN database, and there, without this, the
// probe reads NULL from DATABASE(), declines, and every invocation queues on
// the server-wide migration lock it exists to skip.
//
// The USE MUST remain the DDL repository's own UseDatabase — the exact
// statement prepareBootstrap issues below. That identity is the reason the
// probe may skip locked preparation when it reports converged: preparation's
// contribution on an existing database is precisely this USE (its bare CREATE
// DATABASE can only have failed with "database exists" and captured no heal
// authority). Reimplementing the statement here, or letting the two quote
// identifiers differently, would silently break that argument.
//
// It is injected rather than reached for from schema/: domain/db's own test
// suite migrates a scratch database with schema, so a schema -> domain/db
// import compiles as a library and then fails the domain/db TEST build with
// "import cycle not allowed in test". uow already depends on both, so the
// dependency is legal exactly here.
func selectProbeDatabase(ctx context.Context, conn schema.DBConn, database string) (string, error) {
	quoted, err := db.QuoteIdentifier(database)
	if err != nil {
		return "", err
	}
	if err := db.NewDDLSQLRepository(conn).UseDatabase(ctx, database); err != nil {
		return "", err
	}
	return quoted, nil
}

// migrateUpWithLock is schema.MigrateUpWithLock, declared as a variable so a
// test can stand in for its converged fast path — which issues no statement a
// test could script without coupling to schema-private SQL. The same seam
// pattern as dolt.ensureRunningDetailed / dolt.dialServer.
var migrateUpWithLock = schema.MigrateUpWithLock

func (p *doltSQLProvider) initSchema(ctx context.Context, database string) error {
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = 25 * time.Millisecond
	// This budget must outwait a peer holding the migration lock through a
	// full cold-start migration pass (every migration + a Dolt commit each),
	// not just a transient blip — it grows as migrations accumulate.
	bo.MaxElapsedTime = 60 * time.Second
	// One preparer per initSchema call carries the sticky fresh-bootstrap state
	// (created/heal) across every backoff attempt; see bootstrapPreparer.
	preparer := &bootstrapPreparer{provider: p, database: database}
	// One refresh per initSchema call too: the fetch runs at most once per
	// open, and a retry sees the first attempt's outcome.
	refresh := remoteSyncRefresh(p.remoteSyncOpen, p.refreshRemote)
	return backoff.Retry(func() error {
		return p.initSchemaAttempt(ctx, database, preparer, refresh)
	}, backoff.WithContext(bo, ctx))
}

// gateRefresh is a schema.FastForwardAdopter.Refresh.
type gateRefresh = func(ctx context.Context, db schema.DBConn, remote string) error

// remoteSyncRefresh returns the one-shot Refresh for the migration gate's
// adopter on a remote-sync open that names refreshRemote, or nil. It fetches
// the remote's branch over the gate's own connection with
// `CALL DOLT_FETCH(remote, <active branch>)`, adding '--user' from
// DOLT_REMOTE_USER as the server store does for the default remote, and
// returns the first call's result to every later one. A free function, like
// readThroughRefusedMigration, so the provider's method set (the capability
// surface the notifying wrapper's parity test enumerates) does not grow a
// startup helper.
func remoteSyncRefresh(remoteSyncOpen bool, refreshRemote string) gateRefresh {
	if !remoteSyncOpen || refreshRemote == "" {
		return nil
	}
	var refreshed bool
	var refreshErr error
	return func(ctx context.Context, db schema.DBConn, remote string) error {
		if !refreshed {
			refreshed = true
			refreshErr = fetchRemoteActiveBranch(ctx, db, remote)
		}
		return refreshErr
	}
}

// fetchRemoteActiveBranch fetches remote's copy of the session's active
// branch, refreshing its remote-tracking ref and nothing else. The error is
// redacted: it can carry the remote URL, credentials included.
func fetchRemoteActiveBranch(ctx context.Context, db schema.DBConn, remote string) error {
	branch, err := versioncontrolops.CurrentBranch(ctx, db)
	if err != nil {
		return err
	}
	query, args := "CALL DOLT_FETCH(?, ?)", []any{remote, branch}
	if user := os.Getenv("DOLT_REMOTE_USER"); user != "" {
		query, args = "CALL DOLT_FETCH('--user', ?, ?, ?)", []any{user, remote, branch}
	}
	if err := schema.DrainCall(ctx, db, query, args...); err != nil {
		return fmt.Errorf("fetch from %s/%s: %w", remote, branch, doltremote.RedactError(err))
	}
	return nil
}

// initSchemaAttempt runs a single backoff attempt of initSchema. It pins a
// connection and fans out to the team-server, preview, or migrating open path.
// Each path returns a bare error for a serialization retry and backoff.Permanent
// for a terminal failure.
//
// A failed attempt discards its pinned session instead of returning it to the
// pool (gastownhall/beads#6504). The failure may have left that session
// mid-script — a migration that died between `SET FOREIGN_KEY_CHECKS = 0` and
// its paired restore — or pinned to its pre-statement catalog snapshot by the
// failing statement (be-bv7x). The retry runs on this same pool, and on success
// openAndInitSchema hands the pool to live queries, so neither may reuse it.
// database/sql drops a driver connection only when it reports
// driver.ErrBadConn, so the attempt reports exactly that through conn.Raw.
// A successful attempt keeps its session: initialization must not force a
// fresh connection on every open.
func (p *doltSQLProvider) initSchemaAttempt(ctx context.Context, database string, preparer *bootstrapPreparer, refresh gateRefresh) (err error) {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: pin connection: %w", err)
		}
		return backoff.Permanent(fmt.Errorf("uow: pin connection: %w", err))
	}
	defer func() {
		if err != nil {
			// The cleanup results are ignored: the attempt's verdict is err,
			// and a session the lock release already discarded answers
			// sql.ErrConnDone here, which changes nothing.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()

	if p.teamServer {
		return p.verifyTeamServerSchema(ctx, conn, database)
	}
	// A plain open asserts identity only for a --database/--db excursion (the
	// CLI leaves expectedProjectID empty otherwise), and must refuse before
	// the preview attach or the migration below touches the database.
	if err := checkExcursionIdentity(ctx, conn, database, p.expectedProjectID); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: identity check: %w", err)
		}
		return backoff.Permanent(err)
	}
	if p.preview {
		return p.attachPreviewDatabase(ctx, conn, database)
	}
	// driftAsked records that the migration gate below already ran
	// schema.CheckForwardDrift on this attempt, so the check after the call
	// does not read the version (or print the BD_IGNORE_SCHEMA_SKEW warning)
	// twice. Per attempt: a retry asks again.
	driftAsked := false
	if _, err := migrateUpWithLock(ctx, conn, database,
		schema.WithDatabaseSelector(selectProbeDatabase),
		schema.WithLockedPreparation(p.serverEndpoint, preparer.prepare),
		// This provider serves a shared database by definition — an external
		// or proxied sql-server, or `bd serve`'s own daemon — so the same
		// refusal server mode gets applies here (gastownhall/beads#5920,
		// #5043). Passing it as a lock option rather than calling the gate
		// before MigrateUpWithLock is what keeps the steady-state open free:
		// the converged fast path returns before the lock, and the gate, are
		// ever reached. Preparation has already CREATEd and USEd the
		// database by the time it runs, so a fresh bootstrap reads version 0
		// and passes.
		//
		// Forward drift is asked here too, after the shared-store check passes
		// (gastownhall/beads#8121). That check finds nothing pending on a
		// database AHEAD of this binary and lets it through, and MigrateUp
		// then seeds dolt_ignore and reconciles before deciding it has no
		// work — writes into the newer schema. Asking inside the gate refuses
		// before the first of them. A behind database the shared-store check
		// refuses (or reads through) never reaches this read.
		schema.WithMigrationGate(func(ctx context.Context, c *sql.Conn) error {
			// The proxied form decides identically; it only words the warning
			// forced consent prints for the proxied front door (bd-5hl9dg).
			gate := schema.CheckSharedStoreMigrateGate
			switch {
			case p.pullRunsHere:
				gate = schema.CheckManagedLocalSharedStoreMigrateGate
			case p.proxiedServerMode:
				gate = schema.CheckProxiedSharedStoreMigrateGate
			}
			if err := gate(ctx, c, p.refreshRemote, nil, dataBehindAdopter(p.readOnly, refresh)); err != nil {
				return err
			}
			driftAsked = true
			return schema.CheckForwardDrift(ctx, c)
		})); err != nil {
		var gateErr *schema.RemoteMigrateGateError
		if errors.As(err, &gateErr) {
			// The gate reads the database, never the workspace, so it cannot
			// know which commands this operator's front door will refuse. A
			// proxied-server-mode workspace refuses the bare `bd migrate
			// schema`, and an external or team-server one `bd dolt pull` and
			// `bd dolt push` too, while this provider also serves `bd serve`
			// on a server-mode workspace, where all of them work — so the
			// flags are the caller's, not a property of being behind a proxy
			// (gastownhall/beads#6575 follow-up).
			gateErr.Proxied = p.proxiedServerMode
			gateErr.PullRunsHere = p.pullRunsHere
			if p.readOnly {
				return readThroughRefusedMigration(ctx, conn, database, gateErr)
			}
			if p.remoteSyncOpen && gateErr.IsDataBehind() {
				return attachForRemoteSync(ctx, conn, database, gateErr)
			}
			// Explicit, though classifyInitSchemaError would reach the same
			// verdict: a refusal must never be retried, because the retry
			// would be an attempt to perform the migration it just refused.
			return backoff.Permanent(gateErr)
		}
		// A forward-drift refusal from the gate is permanent even when the
		// lock release also failed: that failure wraps it in a migration-lock
		// error, which classifyInitSchemaError would retry. The whole error
		// is kept, so both stay reachable.
		if schema.IsSchemaSkewError(err) {
			return backoff.Permanent(err)
		}
		return classifyInitSchemaError(err)
	}
	if driftAsked {
		return nil
	}
	// Forward drift (gastownhall/beads#8121) on the paths that did not run the
	// gate: the converged fast path, which returns before the lock, and a fresh
	// bootstrap, whose capability skips the gate. The fast path answers
	// "converged" for a database AHEAD of this binary
	// (schema.TestAlreadyConvergedOnForwardSkew): whether this binary may use
	// that schema is the caller's question, and every other open path asks it
	// with schema.CheckForwardDrift. Ask it on the session MigrateUpWithLock
	// left on the database, so an older bd refuses a newer schema rather than
	// reading and writing it unawares. The converged fast path wrote nothing
	// to get here; a fresh bootstrap has just migrated its own new database to
	// latest, so the check passes there.
	return checkProxiedForwardDrift(ctx, conn)
}

// checkProxiedForwardDrift runs schema.CheckForwardDrift for initSchemaAttempt
// and classifies the result for backoff: a skew refusal is permanent (a retry
// would read the same version and refuse again), a serialization failure is
// retried, anything else is terminal — the same split verifyTeamServerSchema
// uses. BD_IGNORE_SCHEMA_SKEW=1 is honored inside CheckForwardDrift, with its
// usual warning.
func checkProxiedForwardDrift(ctx context.Context, conn *sql.Conn) error {
	err := schema.CheckForwardDrift(ctx, conn)
	switch {
	case err == nil:
		return nil
	case schema.IsSchemaSkewError(err):
		return backoff.Permanent(err)
	case isSerializationError(err):
		return fmt.Errorf("uow: forward-drift check: %w", err)
	default:
		return backoff.Permanent(fmt.Errorf("uow: forward-drift check: %w", err))
	}
}

// dataBehindAdopter injects the one ancestry fact the smart gate's #6575
// data-behind check needs on this path. Without it localDataBehind short-
// circuits on a nil adopter, so a proxied store that is level on schema and
// BEHIND the remote in data could never route to smartDataBehind: it reported
// the blunt shared-store refusal instead, whose body names a forced migrate
// and `bd dolt push` — the designated-migrator recipe, which in this state is
// the #6368 wedge the stop exists to prevent. The refusal itself was always
// safe here (the shared arm suppresses the first-mover auto-migrate whatever
// the ancestry says); the guidance it printed was not.
//
// Only AheadBehind is wired, deliberately. It is the complete data-behind
// predicate (behind >= 1 whatever ahead is, plus which shape), so the stop is
// fully covered — while leaving IsStrictAncestor/WorkingSetClean nil keeps
// routeAdoptFastForward returning false, so the remote-AHEAD arm still routes
// to the same plain adopt directive it does today. Nothing but the data-behind
// state changes message. FastForward stays nil for a stronger reason: the
// fast-forward is a WRITE that would promote the schema for every co-resident
// client of this server, which is exactly what the shared gate refuses to do
// unattended (#5920), and CheckSharedStoreMigrateGate suppresses it on a
// shared store regardless.
//
// refresh is the #8974 Refresh of a remote-sync open (remoteSyncRefresh), or
// nil. It only fetches, so the stop a proxied `bd dolt pull` prints matches
// the remote as it is now; ExplicitPull stays false and FastForward nil, so
// that pull still never adopts a migrated remote.
func dataBehindAdopter(readOnly bool, refresh gateRefresh) *schema.FastForwardAdopter {
	return &schema.FastForwardAdopter{
		AheadBehind: func(ctx context.Context, db schema.DBConn, ref string) (int, int, error) {
			return versioncontrolops.LocalAheadBehind(ctx, db, ref)
		},
		Refresh: refresh,
		// No FastForward is wired above, so canAutoFastForward is already
		// false and this flag changes nothing today. Set anyway so the
		// adopter's safety invariant ("ReadOnly means cannot write here")
		// does not come to depend on that coincidence.
		ReadOnly: readOnly,
	}
}

// attachForRemoteSync lets `bd dolt pull`'s open (providerOptions.remoteSyncOpen)
// continue past the #6575 data-behind stop, whose remedy is that pull: warn
// with the server store's text (schema.RemoteMigrateGateError.RemoteSyncOpenWarning),
// attach at the current schema without migrating, and carry on. Unlike
// readThroughRefusedMigration it does not check that this binary's reads can
// query the current schema: this is a write command whose whole purpose is to
// bring in the commits the stop is waiting on, and its fetch and merge do not
// read the projection. A free function for the same reason that one is.
func attachForRemoteSync(ctx context.Context, conn *sql.Conn, database string, gateErr *schema.RemoteMigrateGateError) error {
	if err := db.NewDDLSQLRepository(conn).UseDatabase(ctx, database); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: switching to database: %w", err)
		}
		return backoff.Permanent(gateErr)
	}
	fmt.Fprint(os.Stderr, gateErr.RemoteSyncOpenWarning())
	return nil
}

// readThroughRefusedMigration serves a read command from a database the
// migration gate refused to migrate: warn, attach at the current schema, and
// carry on. Writes remain refused (they open without WithReadOnly), so the
// database cannot be quietly written at a schema this binary believes is
// behind.
//
// This mirrors embedded mode's read-only-command intent (bd-578h9.5), and the
// warning keeps the body-then-mode-line shape of embeddeddolt's
// lenientGateWarning: a refusal the smart gate shaped leads with its own
// UserMessage body, and only the blunt fallback leads with the one-line
// summary. Without the read-through, extending the gate to the proxied path
// would newly brick every read on a workspace waiting for its operator to
// consent, even where this binary's reads can still query the current schema.
// (The gate's message promises no more than that: reads that need a column
// the pending migrations add are refused too.)
// A read that cannot carry on, because this binary's reads cannot query the
// current schema, still reports a stop the smart gate shaped
// (reportsStopOnDrift) rather than only the drift.
// It is a free function rather than a provider method on purpose: it needs no
// provider state, and the parity test that enumerates doltSQLProvider's method
// set as the capability surface a caller can reach through a
// UnitOfWorkProvider would otherwise demand the notifying wrapper answer a
// startup helper.
func readThroughRefusedMigration(ctx context.Context, conn *sql.Conn, database string, gateErr *schema.RemoteMigrateGateError) error {
	if err := db.NewDDLSQLRepository(conn).UseDatabase(ctx, database); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: switching to database: %w", err)
		}
		// The gate refused AND the database cannot even be attached: report
		// the refusal, which is the actionable half.
		return backoff.Permanent(gateErr)
	}
	// Reading on at the current schema works only while this binary's issue
	// reads can query it. A schema that lacks a column the shared projection
	// selects would answer every one of them with an unknown-column error, so
	// it is refused here as server mode's read-only open refuses it
	// (dolt.Config.RequireReadableSchema).
	if err := schema.CheckReadableDrift(ctx, conn, "issues", sqlbuild.ColumnNames(sqlbuild.IssueBaseColumns)); err != nil {
		// On a proxied workspace whose database has a remote, the drift
		// error's stock remedy (the bare `bd migrate schema`) is refused, so
		// let it name the forced verb and the one-clone rule (bd-5hl9dg).
		// Only the plain undecided refusal gets it: shared-no-remote has no
		// remote, and a smart-gate stop (adopt, adopt-ff, fork-skew) or the
		// data-behind stop must keep the bare verb, which reaches the gate and
		// prints the stop — `--force` is checked before the gate decides and
		// would skip it.
		var behind *schema.SchemaBehindError
		if gateErr.Proxied && gateErr.Decision == "" && !gateErr.IsDataBehind() && errors.As(err, &behind) {
			behind.ProxiedRemote = true
		}
		if isSerializationError(err) {
			return err
		}
		// The read cannot run, but a stop the smart gate shaped is still the
		// actionable half, as when the database cannot be attached at all. On
		// a proxied workspace a read like this one is where the operator is
		// sent to see that stop: the front door refuses the bare
		// `bd migrate schema` whose open used to print it, and the forced verb
		// skips it (gastownhall/beads#6656). The drift error alone would hide
		// the stop behind a remedy that names the refused bare verb. So the
		// open fails with the refusal, which cmd/bd's renderTypedOpenError and
		// its JSON twin print, and the drift stays in the chain for errors.As.
		if reportsStopOnDrift(gateErr) && schema.IsSchemaBehindError(err) {
			return backoff.Permanent(errors.Join(gateErr, err))
		}
		return backoff.Permanent(err)
	}
	// A refusal the smart gate shaped — any Decision, or the #6575 data-behind
	// stop — carries its own per-decision body in UserMessage. Print that
	// block, which REPLACES the template below rather than decorating it, and
	// say only what read-through adds on top. It keys on the same predicate as
	// embeddeddolt's lenientGateWarningBody (bd-mfsky, #6660). The template's
	// consent sentence would contradict each of those bodies: the data-behind
	// remedy is the pull, adopt and fork-skew say not to migrate here at all,
	// and on those remote-backed arms the bare verb's consent is never read
	// (schema.SharedConsentCommandForced). shared-no-remote's body already
	// prescribes that verb itself.
	if gateErr.Decision != "" || gateErr.IsDataBehind() {
		fmt.Fprintf(os.Stderr,
			"Warning: %[1]s"+
				"  Read-only command: continuing on schema v%[2]d without migrating.\n"+
				"  Writes stay blocked until the steps above are done.\n",
			gateErr.UserMessage(), gateErr.CurrentVersion)
		return nil
	}
	fmt.Fprintf(os.Stderr,
		"Warning: %[1]v\n"+
			"  Read-only command: continuing on schema v%[2]d without migrating.\n"+
			"%[3]s",
		gateErr, gateErr.CurrentVersion, bluntReadThroughRemedy(gateErr))
	return nil
}

// reportsStopOnDrift reports whether a read that the drift check stops must
// still report gateErr: a stop the smart gate shaped, by the predicate the
// read-through warning keys on, except shared-no-remote. That body adds
// nothing the drift error does not already say (such reads are refused until
// the migration), and its remedy is the forced verb the proxied front door's
// refusal names anyway. The blunt fallback is left out too. It is none of
// the stops (adopt, pull first, forked schema) that the forced verb's caveat
// sends the operator to look for, and its UserMessage body prescribes the
// designated-migrator recipe, whose `bd dolt push` a proxied front door
// refuses.
func reportsStopOnDrift(gateErr *schema.RemoteMigrateGateError) bool {
	if gateErr.IsDataBehind() {
		return true
	}
	return gateErr.Decision != "" && gateErr.Decision != "shared-no-remote"
}

// bluntReadThroughRemedy is how the blunt read-through warning says to
// reconcile the schema the gate would not migrate. The blunt stop is
// remote-backed by construction (with no remote the shared gate decides
// shared-no-remote instead), so its choice is adopt or migrate as the single
// designated migrator. That migrate route is the forced verb on every
// topology (gastownhall/beads#8975): with a remote configured the bare
// `bd migrate schema` consent is never read (schema.SharedConsentCommandForced).
// On a proxied workspace the library clients of the proxy's backend are
// stopped around the migration (gastownhall/beads#6656). An external or
// team-server front door also refuses `bd dolt push`, so there the push runs
// from a workspace with direct access to the database. A managed-local one
// (PullRunsHere) runs the push, and its pull does not adopt, so there the
// adopt route is the manual one (schema.ManagedLocalAdoptRoute).
func bluntReadThroughRemedy(gateErr *schema.RemoteMigrateGateError) string {
	if !gateErr.Proxied {
		return "" +
			"  Writes are blocked until the schema is reconciled. If another clone has\n" +
			"  already migrated and pushed, adopt its database instead of migrating here.\n" +
			"  Otherwise, and only as the single designated migrator, once every client\n" +
			"  of this server is upgraded: run '" + schema.SharedConsentCommandForced + "', then publish\n" +
			"  the result with 'bd dolt push'.\n"
	}
	if gateErr.PullRunsHere {
		return "" +
			"  Writes are blocked until the schema is reconciled. If another clone has\n" +
			"  already migrated and pushed, adopt its database instead of migrating here:\n" +
			"  this workspace's 'bd dolt pull' does not take a schema migration, so with\n" +
			"  nothing unpushed, stop every client of this workspace, run 'bd dolt stop',\n" +
			"  run 'dolt pull origin main' in the database's directory under the root\n" +
			"  'bd dolt status' prints, then run a bd command.\n" +
			"  Otherwise, and only as the single designated migrator, once every client\n" +
			"  of this server is upgraded: stop every library client connected to this\n" +
			"  proxy's backend, run '" + schema.SharedConsentCommandForced + "', restart them, and push\n" +
			"  with 'bd dolt push'.\n"
	}
	return "" +
		"  Writes are blocked until the schema is reconciled. If another clone has\n" +
		"  already migrated and pushed, adopt its database instead of migrating here.\n" +
		"  Otherwise, and only as the single designated migrator, once every client\n" +
		"  of this server is upgraded: stop every library client connected to this\n" +
		"  proxy's backend, run '" + schema.SharedConsentCommandForced + "', restart them, and push\n" +
		"  with 'bd dolt push' from a workspace with direct access to the database\n" +
		"  (this proxied-server workspace refuses it).\n"
}

// verifyTeamServerSchema is the team-server open path: the schema is owned by
// beads-team-server (bts), so bd never creates the database or migrates. It
// attaches to the existing database and verifies the schema version, then the
// project identity — identity is checked only after the schema check proves the
// metadata table exists at this binary's version.
func (p *doltSQLProvider) verifyTeamServerSchema(ctx context.Context, conn *sql.Conn, database string) error {
	ddl := db.NewDDLSQLRepository(conn)
	if err := ddl.UseDatabase(ctx, database); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: switching to database: %w", err)
		}
		return backoff.Permanent(classifyUseDatabaseError(err, database, teamServerUseDatabaseRemedy))
	}
	// A USE that returns no error is not proof the session moved: see
	// assertSessionDatabase.
	if err := assertSessionDatabase(ctx, conn, database); err != nil {
		if isSerializationError(err) {
			return err
		}
		return backoff.Permanent(err)
	}
	if err := checkTeamServerSchema(ctx, conn, database); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: team-server schema check: %w", err)
		}
		return backoff.Permanent(err)
	}
	if err := checkTeamServerIdentity(ctx, conn, database, p.expectedProjectID); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: team-server identity check: %w", err)
		}
		return backoff.Permanent(err)
	}
	return nil
}

// attachPreviewDatabase is the preview open path: attach to the database that is
// already there and stop. No CreateDatabase, no MigrateUpWithLock — a --dry-run
// or --inspect that migrated the workspace before rendering its plan would be the
// exact side effect the flag exists to prevent.
func (p *doltSQLProvider) attachPreviewDatabase(ctx context.Context, conn *sql.Conn, database string) error {
	ddl := db.NewDDLSQLRepository(conn)
	if err := ddl.UseDatabase(ctx, database); err != nil {
		if isSerializationError(err) {
			return fmt.Errorf("uow: switching to database: %w", err)
		}
		return backoff.Permanent(classifyUseDatabaseError(err, database, previewUseDatabaseRemedy))
	}
	return nil
}

// useDatabaseRemedy carries the advice classifyUseDatabaseError appends to the
// two failure shapes whose remedy depends on which open path asked: a database
// the server says is absent, and a failure it could not classify at all. Denial
// needs no variant — a refused credential is refused the same way everywhere,
// and only the server administrator can change that.
type useDatabaseRemedy struct {
	// missing is appended when the server reports the database does not exist.
	missing string
	// unclassified is appended when the driver error is neither a denial nor an
	// absence, so the message must not claim to know which.
	unclassified string
}

var (
	// teamServerUseDatabaseRemedy: the schema on this path is owned by the team
	// server, so bd never creates the database — an absent one is a
	// provisioning request, not something a retry can fix.
	teamServerUseDatabaseRemedy = useDatabaseRemedy{
		missing:      "it must be provisioned on the server; ask the server administrator to create it, then re-run init",
		unclassified: "the schema is managed by beads-team-server; ask your operator to run 'bts init' first",
	}
	// previewUseDatabaseRemedy: a preview open promised not to mutate anything,
	// so it neither creates nor migrates where the ordinary open would. That
	// answers both shapes, so both fields carry it.
	previewUseDatabaseRemedy = useDatabaseRemedy{
		missing:      previewRemedyText,
		unclassified: previewRemedyText,
	}
)

const previewRemedyText = "preview commands (--dry-run, --inspect) never create or migrate a database; run the command without the preview flag first"

// classifyUseDatabaseError describes a failed USE using only what the server
// actually said. The old wording called every failure "database %q not found",
// including the access-denied errors a scoped credential gets — which sent
// operators off to provision a database that already existed and only needed a
// grant. A server hides existence from a credential it has not granted the
// database (see isDatabaseNotFoundError), so on a denial bd must name both
// possibilities instead of picking one.
func classifyUseDatabaseError(err error, database string, remedy useDatabaseRemedy) error {
	switch {
	case isAccessDeniedError(err):
		return fmt.Errorf(
			"uow: access to database %q was denied for this credential — either the database is not provisioned on the server or this credential has not been granted access to it; ask the server administrator to provision the database and grant access: %w",
			database, err)
	case isDatabaseNotFoundError(err):
		return fmt.Errorf("uow: database %q does not exist on the server — %s: %w", database, remedy.missing, err)
	default:
		return fmt.Errorf("uow: could not switch to database %q — %s: %w", database, remedy.unclassified, err)
	}
}

// rowQuerier is the subset of *sql.Conn, *sql.DB, and *sql.Tx that
// assertSessionDatabase needs, so the assertion can be tested against a stub.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// assertSessionDatabase verifies the server actually placed this session on the
// database bd asked for.
//
// A front door that scopes connections by credential — a gateway, a proxy that
// rewrites routing — can accept a foreign database name in the handshake or a
// USE for it and serve its own database anyway. Nothing later on the open path
// notices: bd's identity reads are unqualified, so they return the SESSION's
// database while bd attributes them to the REQUESTED one. That is how
// `bd init --database=<other>` ends up reporting a prefix conflict against a
// database it never reached, and — with no --prefix to disagree — how a
// workspace silently adopts another project's identity and then reads and
// writes that project's data.
//
// Schema names compare case-insensitively, matching MySQL. A NULL or empty
// answer means the session is on no database at all, which is the same
// not-provisioned-or-not-granted situation classifyUseDatabaseError describes.
func assertSessionDatabase(ctx context.Context, q rowQuerier, want string) error {
	var current sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&current); err != nil {
		return fmt.Errorf("uow: reading the session database after selecting %q: %w", want, err)
	}
	switch {
	case !current.Valid || current.String == "":
		return fmt.Errorf(
			"uow: the server left this session on no database after selecting %q — either the database is not provisioned on the server or this credential has not been granted access to it; ask the server administrator to provision the database and grant access",
			want)
	case strings.EqualFold(current.String, want):
		return nil
	default:
		return fmt.Errorf(
			"uow: the server connected this session to database %q, not the requested %q — this credential appears to be scoped to %q. The requested database is not provisioned for this credential; ask the server administrator to provision it on the server (and grant this credential access), or re-run init without --database to use the provisioned one",
			current.String, want, current.String)
	}
}

// bootstrapPreparer carries the sticky fresh-bootstrap state across the backoff
// retry attempts of a single initSchema call and runs as MigrateUpWithLock's
// locked-preparation callback (see prepare).
//
// Fresh-bootstrap ownership proof for the #4566 guard self-heal
// (gastownhall/beads#5012): the first attempt issues a bare CREATE DATABASE (no
// IF NOT EXISTS), so the server arbitrates creation atomically — success proves
// THIS init created the database, and an already-exists refusal (1007) proves it
// did not. Only the proven creator captures and passes a one-shot
// FreshBootstrapHealCapability: on a database this init created, a retry attempt
// that finds dirty tables can only be seeing a previous attempt's own
// half-applied migration step (a session that died between a step's SQL and its
// per-step Dolt commit — the "busy buffer" shape on a loaded shared server),
// never pre-existing user data, so the migrate call may discard that debris and
// converge instead of failing the init permanently. The capability also binds
// that proof to the endpoint, server UUID, database, and initial HEAD, preventing
// a stale creator from resetting a drop/recreated name. A concurrent initializer
// that loses the create race keeps the guard's refusal unchanged.
type bootstrapPreparer struct {
	provider *doltSQLProvider
	database string
	// created is sticky across retry attempts for availability re-creation;
	// reset authority is captured only in the exact CREATE-winning attempt and is
	// never inferred again from probing or CREATE IF NOT EXISTS.
	created bool
	// heal is the one-shot capability captured in the CREATE-winning attempt and
	// re-returned unchanged on later attempts.
	heal *schema.FreshBootstrapHealCapability
}

// prepare is MigrateUpWithLock's locked-preparation callback. It (re)creates and
// selects the target database and, only in the attempt that won the bare CREATE,
// captures the fresh-bootstrap heal capability. See bootstrapPreparer.
func (b *bootstrapPreparer) prepare(ctx context.Context, conn *sql.Conn) (*schema.FreshBootstrapHealCapability, error) {
	ddl := db.NewDDLSQLRepository(conn)
	justCreated := false
	if b.created {
		// Re-assert on retries so a database dropped between attempts
		// (e.g. a concurrent clean-databases) is recreated rather than
		// failing the USE below.
		if err := ddl.CreateDatabaseIfNotExists(ctx, b.database); err != nil {
			return nil, &bootstrapPreparationError{err: fmt.Errorf("uow: creating database: %w", err)}
		}
	} else {
		switch err := ddl.CreateDatabase(ctx, b.database); {
		case err == nil:
			b.created = true
			justCreated = true
		case isDatabaseExistsError(err):
			// Pre-existing (or a concurrent initializer won the create
			// race): not ours, heal stays off.
		case isSerializationError(err):
			// Only the initial bare CREATE preserves its historical
			// serialization retry classification. The later sticky CREATE,
			// USE, and identity capture remain permanent regardless of
			// their nested driver error.
			return nil, &bootstrapPreparationError{
				err:       fmt.Errorf("uow: creating database: %w", err),
				retryable: true,
			}
		case isAccessDeniedError(err):
			// A server that provisions databases itself denies CREATE to the
			// credentials it hands out. Say so instead of surfacing the raw
			// driver error, and do not retry or fall back: bd must not go
			// looking for another way to create a database it was refused.
			return nil, &bootstrapPreparationError{err: fmt.Errorf(
				"uow: creating database %q was denied for this credential — this server provisions databases server-side; ask the server administrator to provision it, then re-run init: %w",
				b.database, err)}
		default:
			return nil, &bootstrapPreparationError{err: fmt.Errorf("uow: creating database: %w", err)}
		}
	}
	if err := ddl.UseDatabase(ctx, b.database); err != nil {
		return nil, &bootstrapPreparationError{err: fmt.Errorf("uow: switching to database: %w", err)}
	}
	if justCreated {
		// Capture authority only in the same attempt that won the exact bare
		// CREATE. A later retry may re-create a missing database for
		// availability, but it must never infer ownership of a replacement
		// incarnation from CREATE IF NOT EXISTS.
		var err error
		b.heal, err = schema.CaptureFreshBootstrapHealCapability(
			ctx, conn, b.provider.serverEndpoint, b.database,
		)
		if err != nil {
			return nil, &bootstrapPreparationError{err: fmt.Errorf("uow: capture fresh database identity: %w", err)}
		}
	}
	return b.heal, nil
}

// buildDSN renders the MySQL DSN for a proxy endpoint over the given dial
// network: proxy.DataNetwork for managed connections (the bdproxy dialer
// sends the BDPROXY1 handshake) or "tcp" for a raw server in tests.
func buildDSN(network string, ep proxy.Endpoint, database, user, password, tlsConfigName string) string {
	return util.DoltServerDSN{
		Net:             network,
		Host:            ep.Host,
		Port:            ep.Port,
		User:            user,
		Password:        password,
		Database:        database,
		TLSConfigName:   tlsConfigName,
		ClientFoundRows: true,
	}.String()
}

// pinger is the subset of *sql.DB that pingWithRetry needs, narrowed so
// tests can script a sequence of transient failures without a real
// connection.
type pinger interface {
	PingContext(ctx context.Context) error
}

// pingAttemptTimeout bounds a single ping attempt. The DSN sets a dial
// Timeout (5s, internal/storage/dbproxy/util/dsn.go) but no ReadTimeout, so a
// server that accepts the TCP connection and then stalls mid-handshake is
// otherwise bounded only by the caller's context. Kept above the dial timeout
// so a genuine dial timeout still surfaces as itself instead of being masked
// by this cap.
const pingAttemptTimeout = 10 * time.Second

// isTransientPingError reports whether err is a connection-level failure worth
// retrying — the shapes a Dolt server produces when it drops or stalls a
// connection mid-handshake or mid-ping — as opposed to a durable rejection
// (bad credentials, unknown database) that retrying cannot fix.
//
// Any *net.OpError counts. Before the handshake completes there is no
// application-level rejection that can reach us as one, so at boot an OpError
// is always the connection itself: refused while the server restarts, reset,
// or broken pipe. MySQL's own rejections arrive as *mysql.MySQLError and stay
// permanent here. A name that does not resolve is the exception — it will not
// start resolving, so retrying only spends the whole budget before reporting
// the same misconfiguration.
//
// The db proxy's own upstream-outage report (proxy.IsUpstreamOutageError) is
// a *mysql.MySQLError too, so this function calls it permanent; pingWithRetry
// handles it first and retries it only for upstreamOutageRetryWindow.
//
// context.DeadlineExceeded counts only because pingWithRetry applies a
// per-attempt deadline and checks the caller's context *before* consulting
// this function, so a DeadlineExceeded that reaches here can only be that
// per-attempt cap. Do not call this without that guard: classifying the
// caller's own expiry as transient would retry a context that is already dead,
// which is the regression #6000 introduced from the other direction.
//
// Deliberately narrower than internal/storage/dolt's isRetryableError, which
// covers this same ground for query-time retries in server mode. That one
// matches on error text and additionally admits migration-lock, Dolt
// read-only, and MySQL-1105 shapes — server states that describe a *statement*
// being refused, which a boot ping cannot be in because nothing has executed on
// the connection yet. Matching sentinels and types with errors.Is/errors.As
// keeps this side typed, and keeps a bootstrap ping from inheriting retry
// semantics that only make sense mid-transaction.
func isTransientPingError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && !dnsErr.IsTemporary && !dnsErr.IsTimeout {
		return false
	}
	var opErr *net.OpError
	return errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, mysql.ErrInvalidConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &opErr)
}

// upstreamOutageRetryWindow is how long pingWithRetry keeps retrying the db
// proxy's report that its external upstream is unreachable (refused, socket
// gone, or closed before the greeting; see dbproxy/proxy/upstream_error.go).
// Long enough to ride out an endpoint that is flapping or rebinding (a Dolt
// restart, a front whose target is being replaced, a server briefly at its
// connection limit), short enough that a real outage fails within a couple of
// seconds instead of spending the full 30s bootstrap budget on a dead
// upstream. A var so tests can shorten it.
var upstreamOutageRetryWindow = time.Second

// outageWindowBackOff clamps the wait after an upstream-outage report so it
// does not run past the end of upstreamOutageRetryWindow, measured from the
// first report: the last attempt lands at the window's end rather than up to
// one backoff interval after it. Only the wait that follows an outage report
// is clamped. A wait after any other transient error keeps the wrapped
// backoff's own interval; clamping it to a deadline that has already passed
// would make it zero and spin the retry loop at CPU rate (#7183).
type outageWindowBackOff struct {
	backoff.BackOff
	deadline time.Time // zero until the first upstream-outage report
	armClamp bool      // the failure this wait follows was an outage report
}

func (b *outageWindowBackOff) NextBackOff() time.Duration {
	d := b.BackOff.NextBackOff()
	clamp := b.armClamp
	b.armClamp = false
	if d == backoff.Stop || b.deadline.IsZero() || !clamp {
		return d
	}
	if remaining := time.Until(b.deadline); remaining < d {
		return max(remaining, 0)
	}
	return d
}

// pingWithRetry pings until the server answers, the error proves durable, or
// the wrapped backoff's budget stops fitting another wait — an upper bound,
// not a promise to keep retrying for all of MaxElapsedTime. Each attempt gets
// its own deadline: backoff.Retry bounds the gap between attempts but cannot
// interrupt one already in flight, so without this cap a server that accepts
// TCP and then stalls blocks for the caller's entire context. The db proxy's
// upstream-outage report is retried only for upstreamOutageRetryWindow from
// the first time it is seen, and only the wait right after such a report is
// clamped to that window; waits after ordinary transient errors keep the
// wrapped backoff's own intervals.
func pingWithRetry(ctx context.Context, p pinger, bo *backoff.ExponentialBackOff, attemptTimeout time.Duration) error {
	window := &outageWindowBackOff{BackOff: bo}
	return backoff.Retry(func() error {
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		defer cancel()

		err := p.PingContext(attemptCtx)
		if err == nil {
			return nil
		}
		// The caller's context is spent, so nothing further can succeed and
		// its Canceled/DeadlineExceeded must not be read as a transient
		// per-attempt timeout. This check is what lets isTransientPingError
		// treat DeadlineExceeded as retryable at all.
		if ctx.Err() != nil {
			return backoff.Permanent(err)
		}
		if proxy.IsUpstreamOutageError(err) {
			if window.deadline.IsZero() {
				window.deadline = time.Now().Add(upstreamOutageRetryWindow)
			}
			if !time.Now().Before(window.deadline) {
				return backoff.Permanent(err)
			}
			window.armClamp = true
			return err
		}
		if isTransientPingError(err) {
			return err
		}
		return backoff.Permanent(err)
	}, backoff.WithContext(window, ctx))
}

// assertSessionDatabaseOnPool runs assertSessionDatabase on a connection pinned
// out of pool. A pool hands out a different connection per call, so the
// assertion has to name the connection it is asserting about.
func assertSessionDatabaseOnPool(ctx context.Context, pool *sql.DB, want string) error {
	conn, err := pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("uow: pin connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return assertSessionDatabase(ctx, conn, want)
}

// openDB opens dsn and waits out a server that is still coming up, retrying
// transient ping failures for up to 30s (#6003). resolver is optional; see
// openPool.
func openDB(ctx context.Context, dsn string, resolver *proxyEndpointResolver) (*sql.DB, error) {
	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = 30 * time.Second
	return openPool(dsn, resolver, func(conn *sql.DB) error {
		return pingWithRetry(ctx, conn, bo, pingAttemptTimeout)
	})
}

// openDBProbe opens dsn and proves it with ONE bounded ping instead of
// openDB's 30s retry budget. It exists for openAndInitSchema's fast path,
// whose failure is not terminal: every error there falls through to the
// historical open, which keeps the retry budget it has always owned. Retrying
// here as well would charge an unreachable server twice — this budget and then
// the fall-through's, ~60s where the pre-fast-path code spent 30s — to answer
// a question one ping answers. The sibling fast path in internal/storage/dolt
// (openServerConnection's bare PingContext ahead of its no-database init
// connection) is deliberately the same shape.
//
// The one attempt is still capped at pingAttemptTimeout, for the reason
// pingWithRetry caps its own attempts: the DSN sets no ReadTimeout, so a server
// that accepts TCP and then stalls mid-handshake is otherwise bounded only by
// the caller's context.
func openDBProbe(ctx context.Context, dsn string, resolver *proxyEndpointResolver) (*sql.DB, error) {
	return openPool(dsn, resolver, func(conn *sql.DB) error {
		pingCtx, cancel := context.WithTimeout(ctx, pingAttemptTimeout)
		defer cancel()
		return conn.PingContext(pingCtx)
	})
}

// openPool opens dsn and hands the pool to prove, which must establish that
// the server answers on it. The error texts are load-bearing — callers match
// on "uow: open db" and "uow: ping db" — and a pool whose prove fails is
// closed here rather than leaked to a caller that only sees an error.
//
// A non-nil resolver is installed as the driver's BeforeConnect hook, so every
// new physical connection of the pool resolves the proxy endpoint afresh; nil
// opens the same static pool sql.Open would.
func openPool(dsn string, resolver *proxyEndpointResolver, prove func(*sql.DB) error) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("uow: open db: %w", err)
	}
	if resolver != nil {
		if err := cfg.Apply(mysql.BeforeConnect(resolver.beforeConnect)); err != nil {
			return nil, fmt.Errorf("uow: open db: %w", err)
		}
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("uow: open db: %w", err)
	}
	conn := sql.OpenDB(connector)
	if err := prove(conn); err != nil {
		return nil, errors.Join(fmt.Errorf("uow: ping db: %w", err), conn.Close())
	}
	return conn, nil
}

// requireServerDoltVersion refuses a dolt sql-server older than
// doltversion.RequiredMin before the provider runs schema work through q:
// one SELECT dolt_version() on the pool the open already proved. It covers
// managed proxied-server mode (whose binary resolveAndProbeDolt already
// checked; this checks the server it actually reached), external
// proxied-server mode, team-server opens and bd serve alike. A version that
// cannot be determined is not refused (see doltversion.CheckServer); it is
// logged under BD_DEBUG.
//
// backend names the server behind the proxy when bd does not run it
// (external proxied-server mode): the server the operator has to upgrade,
// which the proxy's loopback address ep does not name. It is empty when the
// proxy runs its own server.
func requireServerDoltVersion(ctx context.Context, q doltversion.RowQuerier, ep proxy.Endpoint, backend string) error {
	// Both addresses are configuration, so they are printed the way every
	// other remedy value is (internal/remedy).
	subject := "the dolt sql-server behind the bd proxy at " + remedy.PrintedValue(ep.Address())
	if backend != "" {
		subject = "the dolt sql-server at " + remedy.PrintedValue(backend) + " (behind the bd proxy at " + remedy.PrintedValue(ep.Address()) + ")"
	}
	return doltversion.CheckServer(ctx, q, subject, func(err error) {
		debug.Logf("uow: could not determine the version of %s; not checking it against the required minimum %s: %v\n",
			subject, doltversion.RequiredMin, remedy.PrintedError(err))
	})
}

// openAndInitSchema opens the provider through the endpoint ep over the
// given MySQL dial network — proxy.DataNetwork for a bd-managed proxy
// (which requires the BDPROXY1 handshake) or "tcp" for a raw server.
// backend names the server behind it when bd does not run that server
// (see requireServerDoltVersion), and is empty otherwise. resolver, when
// non-nil, re-resolves the proxy endpoint for each new physical connection
// of the pool handed to the provider (see proxyEndpointResolver).
func openAndInitSchema(ctx context.Context, network string, ep proxy.Endpoint, backend, database, rootUser, rootPassword, tlsConfigName string, teamServer bool, expectedProjectID string, opts providerOptions, resolver *proxyEndpointResolver) (UnitOfWorkProvider, error) {
	newProvider := func(pool *sql.DB) *doltSQLProvider {
		return &doltSQLProvider{
			defaultBranch:     defaultBranch,
			db:                pool,
			serverEndpoint:    "tcp:" + ep.Address(),
			teamServer:        teamServer,
			expectedProjectID: expectedProjectID,
			preview:           opts.preview,
			readOnly:          opts.readOnly,
			proxiedServerMode: opts.proxiedServerMode,
			// Team-server opens never run the migration gate; leave it
			// clear there so no refusal claims a pull a team server does
			// not run.
			pullRunsHere:   opts.proxiedServerMode && opts.managedLocalBackend && !teamServer,
			remoteSyncOpen: opts.remoteSyncOpen,
			refreshRemote:  opts.refreshRemote,
		}
	}
	// handOut gives the provider its resolver and arms it. It runs only once
	// the open has proven the pool it returns, so every bootstrap connection
	// used ep.
	handOut := func(provider *doltSQLProvider) UnitOfWorkProvider {
		if resolver != nil {
			provider.endpointResolver = resolver
			resolver.arm()
		}
		return provider
	}

	// Fast path (wy-s8ytnw): connect straight to the target database. A
	// successful connect IS the existence proof (the same reasoning the
	// dolt store applies to Gateway servers), so the steady-state open —
	// a database that already exists, which is every open but the very
	// first — costs ONE MySQL session instead of two: initSchema runs on
	// this pool (USE + the converged-schema reads, or a real migration
	// when one is pending; the bare CREATE DATABASE inside the locked
	// preparation is refused with 1007 exactly as it is on a no-database
	// connection, so `created` stays false and fresh-bootstrap heal can
	// never be armed by a database this call did not create), and the
	// same pool is then handed to the provider.
	//
	// Reusing the migrating pool is safe — but NOT because migrations leave
	// the session alone. They do not: six shipped migrations issue
	// `SET FOREIGN_KEY_CHECKS = 0` and restore `= 1` (0041, 0043, 0047,
	// 0050, 0053, 0058 under internal/storage/schema/migrations), and the
	// guarded ones leave user variables (`SET @sql`, `SET @needs_add`) set.
	// It is safe because of four narrower facts:
	//   - initSchemaAttempt pins ONE session per attempt (p.db.Conn), so a
	//     script's SET and its restoring SET cannot land on different
	//     sessions;
	//   - every script that clears FOREIGN_KEY_CHECKS restores it before it
	//     can report success, and a leftover user variable is inert: nothing
	//     outside these scripts reads one, and each script assigns before it
	//     reads;
	//   - every FAILED attempt discards its session (driver.ErrBadConn via
	//     conn.Raw in initSchemaAttempt), so a script that died between the
	//     two SETs — or a session a failing statement catalog-pinned
	//     (be-bv7x) — is never reused by the retry, nor by the live queries
	//     after a retry succeeds (gastownhall/beads#6504);
	//   - every initSchema failure below also closes this whole pool.
	// Failure is structural; success is a convention. Before this fast path
	// the schema-init pool was always discarded, so a migration could leak
	// session state with impunity. Now a migration that leaves a system
	// session variable changed on the SUCCESS path would leak it into live
	// query sessions, and only the script can restore it, so the paired SETs
	// stay mandatory. See internal/storage/schema/migrations/README.md.
	//
	// Any connect failure — the database does not exist yet (1049), the
	// server is down, bad credentials — falls through to the historical
	// no-database init connection, which owns creation, the ownership
	// signal, and every error message callers already match on. The probe is
	// single-shot (openDBProbe) precisely so that fall-through cannot cost a
	// second full retry budget.
	probeConn, probeErr := openDBProbe(ctx, buildDSN(network, ep, database, rootUser, rootPassword, tlsConfigName), resolver)
	if probeErr == nil {
		if err := requireServerDoltVersion(ctx, probeConn, ep, backend); err != nil {
			return nil, errors.Join(err, probeConn.Close())
		}
		provider := newProvider(probeConn)
		if err := provider.initSchema(ctx, database); err != nil {
			_ = probeConn.Close()
			return nil, fmt.Errorf("uow: init schema: %w", err)
		}
		return handOut(provider), nil
	}

	// Advisory only: the fall-through below is the historical open, so this is
	// never fatal. But a silently discarded error is a fast path that has
	// quietly stopped firing — here that means every bd invocation is back to
	// burning two MySQL sessions, the exact cost this path exists to remove,
	// with nothing to say so. Same reasoning as the convergence probe in
	// internal/storage/schema/lock.go.
	debug.Logf("uow: single-session open unavailable for %q, using the no-database init connection: %v\n",
		database, probeErr)

	// The no-database init pool is closed below and never handed out, so it
	// gets no resolver.
	initDB, err := openDB(ctx, buildDSN(network, ep, "", rootUser, rootPassword, tlsConfigName), nil)
	if err != nil {
		return nil, err
	}

	// Refuse an old server before initSchema can CREATE DATABASE on it.
	if err := requireServerDoltVersion(ctx, initDB, ep, backend); err != nil {
		return nil, errors.Join(err, initDB.Close())
	}

	initProvider := newProvider(initDB)

	if err := initProvider.initSchema(ctx, database); err != nil {
		_ = initDB.Close()
		return nil, fmt.Errorf("uow: init schema: %w", err)
	}

	if err := initDB.Close(); err != nil {
		return nil, fmt.Errorf("uow: close init db: %w", err)
	}

	dbConn, err := openDB(ctx, buildDSN(network, ep, database, rootUser, rootPassword, tlsConfigName), resolver)
	if err != nil {
		return nil, err
	}

	// This pool names the database in the MySQL handshake and never issues a
	// USE, so nothing has yet checked that the server honored the name. Every
	// unqualified read the caller makes — project identity above all — belongs
	// to whatever database this session actually landed on, so assert it once
	// here, on a pinned connection, before handing the pool out.
	if err := assertSessionDatabaseOnPool(ctx, dbConn, database); err != nil {
		return nil, errors.Join(err, dbConn.Close())
	}

	return handOut(newProvider(dbConn)), nil
}
