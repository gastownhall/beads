// Package beads provides a minimal public API for extending bd with custom orchestration.
//
// Most extensions should use direct SQL queries against bd's database.
// This package exports only the essential types and functions needed for
// Go-based extensions that want to use bd's storage layer programmatically.
//
// For a working extension example, see examples/bd-example-extension-go.
//
// This is the CONSUMER surface: it opens and uses bd's own storage. To
// IMPLEMENT a storage backend out of tree — and prove it with the
// conformance suite — use github.com/steveyegge/beads/backend and
// github.com/steveyegge/beads/backend/conformance instead.
package beads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/backends"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/storage/uowstore"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workspacegate"
)

// Storage is the interface for beads storage operations. Its
// RunInTransaction callback is invoked at most once per public call; callers
// retry it explicitly after a callback has started when their operation is
// safe to repeat.
type Storage = beads.Storage

// OpenOptions carries per-open injections (Credential, HTTPClient,
// UserAgent) for OpenBestAvailableWith. A registered backend's OpenWith may
// use these; Dolt and embedded Dolt have no per-open seam and never see
// them — instead, a non-nil Credential, non-nil HTTPClient, or non-empty
// UserAgent is always refused rather than silently dropped (see
// OpenBestAvailableWith). A nil Credential means "use the backend's own
// default authentication, which may include ambient environment state
// (env vars, a config file, a logged-in CLI session, ...)"; a multi-tenant
// embedder (one process serving many workspaces, such as gc, Gas City) MUST
// pass a non-nil Credential for every open, since ambient auth cannot
// distinguish one tenant's workspace from another's.
type OpenOptions = backends.OpenOptions

// Credential is the opaque per-open credential marker OpenOptions.Credential
// carries. See backends.Credential for the full contract: this package
// assigns it no methods and performs no assertions against it, so an
// embedder (for example gc, Gas City) can carry a per-workspace credential
// through OpenBestAvailableWith without this package knowing its shape.
type Credential = backends.Credential

// ErrCredentialWithoutOpenWith is returned by OpenBestAvailableWith when
// opts.Credential is set but nothing can honor it: either a registered
// backend has no OpenWith, or no backend is registered at all and the
// workspace is plain Dolt, which has no per-open credential seam. It is
// aliased here, not just in internal/storage/backends, because that package
// is unimportable outside this module: an embedder checking this error with
// errors.Is must do it through the public beads package.
var ErrCredentialWithoutOpenWith = backends.ErrCredentialWithoutOpenWith

// ErrHTTPClientWithoutOpenWith is returned by OpenBestAvailableWith when
// opts.HTTPClient is set but nothing can honor it. Same fail-closed family
// and aliasing rationale as ErrCredentialWithoutOpenWith.
var ErrHTTPClientWithoutOpenWith = backends.ErrHTTPClientWithoutOpenWith

// ErrUserAgentWithoutOpenWith is returned by OpenBestAvailableWith when
// opts.UserAgent is set but nothing can honor it. Same fail-closed family
// and aliasing rationale as ErrCredentialWithoutOpenWith.
var ErrUserAgentWithoutOpenWith = backends.ErrUserAgentWithoutOpenWith

// ErrUnsupportedCredential is the typed refusal a registered backend's
// OpenWith returns (directly or wrapped) when opts.Credential is non-nil but
// does not match the concrete credential type that backend's OpenWith
// expects. See backends.ErrUnsupportedCredential for the full contract.
// Aliased here for the same reason as ErrCredentialWithoutOpenWith: callers
// outside this module cannot import internal/storage/backends directly.
var ErrUnsupportedCredential = backends.ErrUnsupportedCredential

// ErrProxyUnavailable is returned by OpenBestAvailable and
// OpenBestAvailableWith for a proxied-server workspace (dolt_mode
// "proxied-server") when no bd proxy the library can use is running for its
// server root and none can be started: either none is running and no `bd`
// executable is on PATH to start one (run any bd command in the workspace,
// or put bd on PATH, and retry), or the running proxy was started by a bd
// older than 1.4, which the library cannot talk to and does not stop, since
// every older bd on the workspace shares it (upgrade the bd on PATH and run
// a bd command in the workspace, which replaces it, or wait for its idle
// exit, and retry; a workspace still at a 1.3.x schema then also needs the
// one-way `bd migrate schema --force`, run in the workspace with its library
// clients stopped, because a proxied-server workspace refuses the bare verb,
// and, if the database has a Dolt remote, on one clone of that remote only).
// The refused open creates no embedded store and starts or stops no proxy
// (it may still create the server root directory and write the proxied
// sql-server config); an open refused later, for example by a schema gate,
// can leave a proxy it started running until the proxy's idle exit. The
// library never starts the proxy from the host executable. Match it with
// errors.Is.
var ErrProxyUnavailable = proxiedopen.ErrProxyUnavailable

// SchemaSkewError reports a database whose schema is newer than this
// library. Match it with errors.As. Aliased here because internal/storage/schema
// is unimportable outside this module.
type SchemaSkewError = schema.SchemaSkewError

// RemoteMigrateGateError reports an open refused because applying this
// library's pending schema migrations in place would silently migrate a
// database other clients share. Match it with errors.As.
type RemoteMigrateGateError = schema.RemoteMigrateGateError

// MigrateConsentError reports schema migrations that need operator
// consent: BD_ALLOW_MIGRATE=1 (or BD_ALLOW_REMOTE_MIGRATE=1) in the
// process environment, or `bd migrate schema` run in the workspace
// (`bd migrate schema --force` on a proxied-server workspace, which refuses
// the bare verb). AllowSharedSchemaMigration does not clear it. Match it
// with errors.As.
type MigrateConsentError = schema.MigrateConsentError

// proxiedCloseTimeout bounds the provider close on a failed proxied open,
// matching the bound uowstore.Store.Close applies to the same call.
const proxiedCloseTimeout = 10 * time.Second

// openProxiedServer is the proxied-server arm of OpenBestAvailableWith, shared
// verbatim by the cgo and CGO_ENABLED=0 builds: it opens the workspace through
// the per-root bd proxy, exactly as the bd CLI does (GH#8323), and never
// creates an embedded store or dials around the proxy.
//
// The posture is a root bd command's: on a team-server workspace the
// workspace's project identity is asserted (other proxied-server workspaces
// are checked only when bd's --database or --db names a database other than
// the configured one, which this open never does), and a managed-local root
// holding no Dolt database is refused rather than initialized. A running
// proxy is adopted; with none, one is started from `bd` on PATH, and with no
// bd there the open fails with ErrProxyUnavailable. The events journal is
// activated under the same workspace switches as the CLI's; versioned
// history only by the store's own versioned-history.enabled row (the CLI's
// environment and config.yaml switches do not reach the library). The
// returned store's Close releases this handle's connections and leaves the
// shared proxy running.
func openProxiedServer(ctx context.Context, beadsDir string) (Storage, error) {
	p, err := proxiedopen.Open(ctx, beadsDir, proxiedopen.Options{
		Identity:        proxiedopen.AssertWorkspaceIdentity,
		FreshStore:      proxiedopen.RefuseFreshStore,
		ProxyExecutable: proxiedopen.BDExecutableOnPath(beadsDir),
	})
	if err != nil {
		return nil, err
	}
	st, err := uowstore.New(p)
	if err != nil {
		// Bounded like Store.Close: a wedged pool must not hang the open.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), proxiedCloseTimeout)
		_ = p.Close(closeCtx)
		cancel()
		return nil, err
	}
	return st, nil
}

// routesThroughProxy reports whether OpenBestAvailableWith opens cfg's
// workspace through its bd proxy (openProxiedServer): a proxied-server
// workspace, unless the environment forces server mode and names the port
// to dial. On a proxied workspace only BEADS_DOLT_SERVER_MODE or
// BEADS_DOLT_SHARED_SERVER makes IsDoltServerMode true (host inference
// exempts the mode). Such an open keeps the server arm when
// BEADS_DOLT_SERVER_PORT names a port, parsed as dolt.ResolveServerPort
// parses it, because that port outranks every other source the server arm
// reads; this is the named-port exemption (proposed in #8476). An
// embedder that pins its own server settings (no auto-start, the commit
// author, the pool bound) opens that way; the named port must be a plain
// Dolt server's, because the data port of a proxy that bd 1.4 or later
// started accepts only bd.
// The legacy BEADS_DOLT_PORT does not count, because a port persisted in
// config.yaml or metadata.json outranks it. Without a named port the server
// arm would dial a port bd resolves itself, never the proxy's data port, so
// that open goes through the proxy.
func routesThroughProxy(cfg *configfile.Config) bool {
	if !cfg.IsDoltProxiedServerMode() {
		return false
	}
	if !cfg.IsDoltServerMode() {
		return true
	}
	port, err := strconv.Atoi(os.Getenv("BEADS_DOLT_SERVER_PORT"))
	return err != nil || port <= 0
}

// configuredBackendUnavailable is the public open path's fail-closed refusal for
// metadata naming a removed or unrecognized backend. beadsDir and cfg let the
// refusal detect an already-present Dolt database and name the exact
// metadata.json edit that heals the workspace, instead of the export-and-
// reinitialize path that would destroy it.
func configuredBackendUnavailable(backend, beadsDir string, cfg *configfile.Config) error {
	switch backend {
	case configfile.BackendPostgres, configfile.BackendMySQL, configfile.BackendSQLite:
		return configfile.RemovedBackendErrorAt(backend, beadsDir, cfg)
	default:
		return configfile.UnknownBackendErrorAt(backend, beadsDir, cfg)
	}
}

// checkDiscoveredBackend refuses a workspace that OpenBestAvailableWith cannot
// open, reading its metadata as configfile.LoadForDiscovery does, which never
// rewrites the workspace: a historical SQLite workspace
// (configfile.LoadDiscoveredForOpen), or a removed or unrecognized backend
// (configuredBackendUnavailable). It runs before configfile.Load, which
// migrates a legacy config.json into metadata.json and drops the keys Config
// does not know, and before anything that creates a database or gate file, as
// the CLI's command admission checks the same read before any Load. Metadata
// that does not load is left to Load to report; no metadata at all (and no
// SQLite database) selects Dolt.
func checkDiscoveredBackend(beadsDir string) error {
	cfg, err := configfile.LoadDiscoveredForOpen(beadsDir)
	if err != nil {
		return err
	}
	if cfg != nil && !configfile.IsSupportedBackend(cfg.Backend) {
		return configuredBackendUnavailable(cfg.Backend, beadsDir, cfg)
	}
	return nil
}

// LegacyWorkspaceError is returned by Open, OpenBestAvailable,
// OpenBestAvailableWith, OpenFromConfig and OpenGated for a workspace a
// pre-Dolt bd left behind: a historical SQLite workspace, whose SQLite
// database is still the only copy of its data. Nothing was opened, created or
// modified, and its text is the refusal the bd CLI prints when run inside that
// workspace: migrate it explicitly first. Match it with errors.As. Aliased
// here because internal/configfile is unimportable outside this module.
type LegacyWorkspaceError = configfile.LegacyWorkspaceError

// Transaction provides atomic multi-operation support within a database transaction.
// Use Storage.RunInTransaction() to obtain a Transaction instance.
type Transaction = beads.Transaction

// DependencyAddOptions controls transaction-scoped dependency insertion for
// Transaction.AddDependencyWithOptions. Exported so embedders' bulk graph
// writers can set SkipCycleCheck per edge and run one whole-graph
// Transaction.CycleThroughEdges pass before commit (bd-6dnrw.8) instead of
// paying the recursive per-edge cycle query — which cannot finish inside a
// per-command budget on molecule-sized graphs (observed: a 67-node/100-edge
// batch blowing a 120s deadline mid-transaction, gascity 2026-07-17).
//
// Callers that set SkipCycleCheck MUST run Transaction.CycleThroughEdges before
// commit and fail on new blocks/conditional-blocks/parent-child cycles
// (waits-for is excluded); skipping the per-edge check trades per-edge cost for
// one whole-graph check, never graph integrity.
type DependencyAddOptions = storage.DependencyAddOptions

// DependencyRemoveOptions controls transaction-scoped dependency removal for
// Transaction.RemoveDependencyWithOptions. Exported so embedders can request the
// dependency_removed history event on an explicit edge removal; the plain
// RemoveDependency default stays silent for structural edge teardown, mirroring
// the DependencyAddOptions/AddDependencyWithOptions split.
type DependencyRemoveOptions = storage.DependencyRemoveOptions

// CloseIssueOptions carries the optional inputs to Storage.CloseIssueChecked —
// an atomic, guarded close that refuses a still-blocked issue with
// ErrCloseBlocked unless Force is set. Exported so consumers can name it without
// importing internal/storage.
type CloseIssueOptions = storage.CloseIssueOptions

// CloseIssueResult reports the outcome of Storage.CloseIssueChecked. Unchanged
// is true when the issue was already closed (idempotent no-op).
type CloseIssueResult = storage.CloseIssueResult

// UpdateIssueOptions carries the optional inputs to Storage.UpdateIssueChecked —
// an update with an optional ExpectedVersion compare-and-swap that refuses a
// concurrently-modified issue with ErrVersionMismatch. Exported so consumers can
// name it without importing internal/storage.
type UpdateIssueOptions = storage.UpdateIssueOptions

// CommentPageCursor is the resume position for Storage.GetIssueCommentsPage — the
// (created_at, id) of the last comment already returned, with the zero value
// starting a walk from the beginning of the thread. Exported so consumers can
// name it without importing internal/storage.
type CommentPageCursor = storage.CommentPageCursor

// ErrUnsupported reports that an operation is unavailable for a storage
// backend — for example Storage.IssueLifecycle on a backend that cannot serve
// guarded issue mutations. Exported so consumers can match it with errors.As
// without importing internal/storage.
type ErrUnsupported = storage.ErrUnsupported

// RemoteStore provides dolt remote management and replication operations.
// Use type assertion on a Storage value to access these methods:
//
//	if rs, ok := store.(beads.RemoteStore); ok {
//	    rs.Push(ctx)
//	}
type RemoteStore = storage.RemoteStore

// SyncStore provides high-level sync operations with peers.
type SyncStore = storage.SyncStore

// EventCursor is a keyset position in the durable events stream, ordered by
// (created_at, id). The zero value means "from the beginning".
type EventCursor = storage.EventCursor

// EventQuerier is the durable-event-feed surface of a Storage: keyset paging
// over the durable event log, beyond the base Storage's time-only
// GetAllEventsSince. It is a NARROW, hand-declared root interface exposing
// exactly what consumers need — not an alias of the internal EventQueryStore —
// so the published surface stays small and independent of the engine interface.
// Reach it via AsEventQuerier.
type EventQuerier interface {
	// EventsSince returns durable events strictly after cursor, ordered by
	// (created_at ASC, id ASC), bounded by limit (0 = a store default, capped).
	// issueID scopes the feed to one bead's history ("" = all).
	EventsSince(ctx context.Context, cursor EventCursor, issueID string, limit int) ([]*Event, error)
}

// DependentQuerier is the target-keyed dependents surface of a Storage: the raw
// inbound-edge reads that back group-membership. Like EventQuerier it is a
// NARROW hand-declared root interface (not an alias of DependencyQueryStore),
// exposing only the calls consumers use. Reach it via AsDependentQuerier.
type DependentQuerier interface {
	// GetDependentRecords returns raw dependency rows whose target is targetID,
	// paged by the dependency row id (afterID, "" = start). See the engine doc
	// for the two-table span and raw-read/policy-at-hydration contract.
	GetDependentRecords(ctx context.Context, targetID string, depType string, limit int, afterID string) ([]*Dependency, error)
	// GetDependentRecordsForIssues returns raw dependency rows keyed by TARGET id
	// — for a SET of target ids in one batched read, each id's inbound edges (its
	// dependents), across both dependency tables, ALL dep types, de-duped by row
	// id. The batched, target-keyed mirror of GetDependencyRecordsForIssues; same
	// two-table span and raw-read/policy-at-hydration contract as
	// GetDependentRecords, without paging.
	GetDependentRecordsForIssues(ctx context.Context, targetIDs []string) (map[string][]*Dependency, error)
	// CountDependentRecords returns the true total inbound-edge count of targetID
	// (depType "" = all) without paging.
	CountDependentRecords(ctx context.Context, targetID string, depType string) (int, error)
}

// BlockedQuerier is the transitive-blocked surface of a Storage: the
// denormalized is_blocked flag, single or batched. Like EventQuerier it is a
// NARROW hand-declared root interface (not an alias of DependencyQueryStore),
// exposing only the reads consumers use. IsBlockedBatch returns the is_blocked
// column for a whole page in one round-trip — the same transitive value
// IsBlocked returns per id, with no N-call fan-out. Reach it via AsBlockedQuerier.
type BlockedQuerier interface {
	// IsBlocked reports whether issueID is blocked (its denormalized transitive
	// is_blocked flag) and the open direct blockers for display.
	IsBlocked(ctx context.Context, issueID string) (bool, []string, error)
	// IsBlockedBatch returns the denormalized transitive is_blocked flag for each
	// of ids in one batched read. ids present in neither the issues nor wisps
	// table are absent from the map; callers treat absent as not-blocked.
	IsBlockedBatch(ctx context.Context, ids []string) (map[string]bool, error)
}

// AsEventQuerier returns the EventQuerier view of s, or (nil, false) when the
// backing store does not expose the durable-event feed. Assert once and fail
// loud. A single direct assertion is sufficient — see the decorator contract on
// AsIssueClaimer.
func AsEventQuerier(s Storage) (EventQuerier, bool) {
	q, ok := s.(EventQuerier)
	return q, ok
}

// AsBlockedQuerier returns the BlockedQuerier view of s, or (nil, false) when the
// backing store does not expose the transitive-blocked reads. Assert once and
// fail loud. A single direct assertion is sufficient — see the decorator
// contract on AsIssueClaimer.
func AsBlockedQuerier(s Storage) (BlockedQuerier, bool) {
	q, ok := s.(BlockedQuerier)
	return q, ok
}

// AsDependentQuerier returns the DependentQuerier view of s, or (nil, false) when
// the backing store does not expose the target-keyed dependents reads. Assert
// once and fail loud. A single direct assertion is sufficient — see the
// decorator contract on AsIssueClaimer.
func AsDependentQuerier(s Storage) (DependentQuerier, bool) {
	q, ok := s.(DependentQuerier)
	return q, ok
}

// ErrCircuitOpen is re-exported (aliased, so errors.Is works across the package
// boundary) from the Dolt storage layer: a read or write rejected because the
// Dolt circuit breaker is open wraps it. The claim sentinels ErrAlreadyClaimed
// and ErrNotClaimable — the ones ParseClaimConflict recovers assignee/status
// detail from — are re-exported with the other error sentinels below.
var (
	ErrCircuitOpen         = dolt.ErrCircuitOpen
	ErrCommitIndeterminate = storage.ErrCommitIndeterminate
)

// IssueClaimer is the atomic-claim surface of a Storage. ClaimIssue and
// ClaimReadyIssue live on the storage.BulkIssueStore extension rather than the
// base Storage interface, so callers reach them by type-assertion via
// AsIssueClaimer rather than off the Storage value directly.
type IssueClaimer interface {
	// ClaimIssue atomically claims id for actor using compare-and-swap
	// semantics (open ∧ unassigned-or-same-actor). Returns a wrapped
	// ErrAlreadyClaimed or ErrNotClaimable on conflict.
	ClaimIssue(ctx context.Context, id string, actor string) error
	// ClaimReadyIssue atomically claims the first ready issue matching filter,
	// or returns (nil, nil) when none is claimable.
	ClaimReadyIssue(ctx context.Context, filter WorkFilter, actor string) (*Issue, error)
}

// AsIssueClaimer returns the IssueClaimer view of s when the backing store
// supports atomic claim (Dolt-backed stores do), and (nil, false) otherwise.
// Assert once at startup and fail loud.
//
// DECORATOR CONTRACT: a single direct type-assertion is sufficient — no unwrap.
// ClaimIssue/ClaimReadyIssue (like EventsSince and the dependents reads) live on
// the engine interface storage.DoltStorage, and the compile-time drift guards
// below prove storage.DoltStorage satisfies each narrow surface. A store
// decorator therefore MUST embed storage.DoltStorage — as HookFiringStore does —
// which promotes these methods so the assertion reaches them THROUGH the
// decorator. (This is unlike the cmd/bd optional interfaces — StoreLocator,
// BackupStore, Flattener, … — which are NOT part of DoltStorage, do not promote,
// and so genuinely need storage.UnwrapStore.) A former storage.UnwrapStore
// fallback here was provably dead: whenever s satisfies storage.DoltStorage it
// already satisfies the narrow surface (drift guard), so the direct assertion
// always wins; and the only decorator, HookFiringStore, forwards by promotion.
func AsIssueClaimer(s Storage) (IssueClaimer, bool) {
	c, ok := s.(IssueClaimer)
	return c, ok
}

// Compile-time drift guards: the full engine interface storage.DoltStorage must
// satisfy each narrow public surface, so a signature change to the claim / event
// / dependents methods on the engine breaks the build here instead of silently
// making As* return false at runtime. Concrete-store conformance is asserted in
// the tests (both Dolt stores).
var (
	_ IssueClaimer     = (storage.DoltStorage)(nil)
	_ EventQuerier     = (storage.DoltStorage)(nil)
	_ DependentQuerier = (storage.DoltStorage)(nil)
	_ BlockedQuerier   = (storage.DoltStorage)(nil)
)

// VersionControlReader provides read-only version control operations.
// Write operations (Branch, Checkout, Merge, DeleteBranch) are not yet
// part of the public API. If you need them, please open an issue.
type VersionControlReader interface {
	CurrentBranch(ctx context.Context) (string, error)
	ListBranches(ctx context.Context) ([]string, error)
	CommitExists(ctx context.Context, commitHash string) (bool, error)
	GetCurrentCommit(ctx context.Context) (string, error)
	Status(ctx context.Context) (*VCStatus, error)
	Log(ctx context.Context, limit int) ([]CommitInfo, error)
}

// Replication and version control types from internal/storage
type (
	RemoteInfo  = storage.RemoteInfo
	SyncResult  = storage.SyncResult
	SyncStatus  = storage.SyncStatus
	Conflict    = storage.Conflict
	CommitInfo  = storage.CommitInfo
	VCStatus    = storage.Status
	StatusEntry = storage.StatusEntry
)

// AllowSharedSchemaMigration authorizes this process to apply pending schema
// migrations to a database that is SHARED with other bd clients — a Dolt
// sql-server, where migrating promotes the schema version for every connected
// client at once and clients still running an older bd will refuse the
// database until they are upgraded (gastownhall/beads#5920).
//
// Without it, an embedder that upgrades its beads dependency across a schema
// bump gets a migration-gate error from every writable Open* call, whose
// guidance names CLI commands (`bd migrate schema`) that mean nothing inside a
// library process. This is the programmatic equivalent of that command for
// the shared-database gate only, on a database with no Dolt remote: it clears
// RemoteMigrateGateError there, while the consent gate (MigrateConsentError)
// still needs BD_ALLOW_MIGRATE=1, unlike `bd migrate schema` (`--force` on a
// proxied-server workspace), which clears both there.
//
// It is process-local and set-or-clear, which is the point: the alternative —
// os.Setenv("BD_ALLOW_REMOTE_MIGRATE", "1") — is process-GLOBAL and inherited
// by every child process the embedder spawns, including git hooks and dolt
// subprocesses.
//
// The parity with that env var is only in the process-local mechanism, not the
// reach: BD_ALLOW_REMOTE_MIGRATE=1 unlocks BOTH the no-remote and the
// remote-backed shared arms, while this authorizes ONLY the no-remote arm. A
// remote-backed shared store still needs --force / AllowRemoteMigrateEnv,
// because #4259 cross-clone coordination is a stronger, different contract.
//
// Call it before the Open* call that should perform the migration, and clear
// it afterwards. Only grant it once the operator has confirmed that every
// other client of the server is upgraded; it is a coordination decision the
// library cannot make, because other clients' versions are not observable from
// this process.
//
// Embedded (single-writer) databases never need it: the shared-database gate
// does not run on them. They do not auto-migrate either: an existing
// embedded database refuses its pending migrations without consent
// (MigrateConsentError).
func AllowSharedSchemaMigration(allow bool) {
	schema.SetSharedMigrateConsent(allow)
}

// Open opens a Dolt-backed beads database at the given path, connecting to
// a Dolt sql-server. Use OpenFromConfig to respect server mode settings
// from metadata.json. On a proxied-server workspace use OpenBestAvailable:
// this open goes around the proxy.
//
// The workspace holding dbPath (its parent directory) is refused, before
// anything is written there, when bd run in it would refuse it from its
// contents (checkDiscoveredBackend): a historical SQLite workspace
// (*LegacyWorkspaceError), or a removed or unknown backend. An existing
// database whose project ID differs from the one in that workspace's
// metadata.json is refused as well, with an untyped PROJECT IDENTITY
// MISMATCH error (GH#5559).
func Open(ctx context.Context, dbPath string) (Storage, error) {
	if err := checkDiscoveredBackend(filepath.Dir(dbPath)); err != nil {
		return nil, err
	}
	st, err := dolt.New(ctx, &dolt.Config{Path: dbPath, CreateIfMissing: true})
	if err != nil {
		// An untyped nil, as the other public opens return.
		return nil, err
	}
	return st, nil
}

// OpenFromConfig opens the Dolt implementation using configuration from
// metadata.json. Unlike Open, this respects Dolt server mode settings and database
// name configuration. On a proxied-server workspace use OpenBestAvailable:
// this open goes around the proxy.
// beadsDir is the path to the .beads directory.
func OpenFromConfig(ctx context.Context, beadsDir string) (Storage, error) {
	// NewFromConfigWithOptions refuses a historical SQLite workspace or an
	// unsupported backend (dolt.RequireDiscoveredDoltBackend) before its Load
	// can migrate a legacy config.json.
	st, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{CreateIfMissing: true})
	if err != nil {
		// An untyped nil, as the other public opens return: a nil
		// *DoltStore in the Storage interface is non-nil, and Close on it
		// panics.
		return nil, err
	}
	return st, nil
}

// OpenGated is OpenFromConfig plus participation in the workspace
// operation gate: it holds SHARED gates — the workspace gate and the
// physical database-root gate(s) — for the storage's lifetime (released by
// Close), so maintenance operations such as mode migration can DETECT
// this consumer and refuse to run over it, instead of running blind. The
// gate cannot force a holder out (there is no drain signal); it makes
// cooperating consumers visible and excludes new ones. Both levels matter:
// distinct workspaces can share one physical Dolt root, and a
// workspace-only gate would let maintenance replace that root under a
// consumer from another workspace. Library consumers that use the ungated
// Open/OpenFromConfig are invisible to the gate, and gate-aware
// maintenance operations refuse to proceed on workspaces they cannot
// prove quiet — prefer OpenGated in long-lived embedders. On a
// proxied-server workspace use OpenBestAvailable: this open goes around the
// proxy.
//
// The physical roots are the UNION of doltserver.ResolvePhysicalRoots
// (the side-effect-free CLI-parity resolver: embedded engine's
// embeddeddolt dir, shared-server dir, proxied-server client info) and
// doltserver.LibraryOpenRootPath (the root the library open below —
// which applies central-config defaults and is server-only — will
// actually use), so the gated directory always includes the one this
// store opens. A resolver failure is
// deliberately not fatal here: the same failure will surface from the
// storage open below with a better error, and the workspace gate alone
// still covers the workspace-level maintenance conflicts. For a remote
// server backend there is no local physical root and only the workspace
// gate is taken.
//
// wait bounds how long to poll for the gates when a maintenance
// operation holds one exclusively; zero means fail fast. A busy gate is
// reported as ErrGateBusy (match with errors.Is).
func OpenGated(ctx context.Context, beadsDir string, wait time.Duration) (Storage, error) {
	// Before the gates: taking them creates gate files in and beside a
	// workspace this build must leave untouched. This is the refusal the
	// Dolt open below makes before its own Load.
	if err := dolt.RequireDiscoveredDoltBackend(beadsDir); err != nil {
		return nil, err
	}
	wsGate, err := workspacegate.ForWorkspace(beadsDir)
	if err != nil {
		return nil, err
	}
	gates := []workspacegate.Gate{wsGate}

	// Gate the UNION of the CLI-parity resolver roots and the root the
	// library open path below will actually use (they differ: the library
	// path is server-only and applies central-config defaults, so an
	// embedded-metadata workspace still opens at DatabasePath). Over-gating
	// an extra root under a SHARED hold is benign; under-gating is the bug.
	// All gates go into the ONE AcquireAll — never nested.
	var roots []string
	if pr, rerr := doltserver.ResolvePhysicalRoots(beadsDir); rerr == nil {
		roots = append(roots, pr.Roots...)
	}
	roots = append(roots, doltserver.LibraryOpenRootPath(beadsDir))
	for _, root := range roots {
		// A root whose PARENT does not exist yet cannot be gated
		// (workspacegate requires the gate file's parent) and cannot
		// be holding data either; skip it rather than fail the open.
		if _, serr := os.Stat(filepath.Dir(root)); serr != nil {
			continue
		}
		physGate, gErr := workspacegate.ForPhysicalRoot(root)
		if gErr != nil {
			return nil, gErr
		}
		gates = append(gates, physGate)
	}

	h, err := workspacegate.AcquireAll(ctx, workspacegate.Shared,
		workspacegate.Options{Wait: wait}, gates...)
	if err != nil {
		return nil, err
	}
	st, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{CreateIfMissing: true})
	if err != nil {
		rerr := h.Release()
		return nil, errors.Join(err, rerr)
	}
	return &gatedStorage{DoltStorage: st, gate: h}, nil
}

// gatedStorage ties shared gate handles to the storage lifetime: the
// gates are held exactly as long as the store is open. Per the decorator
// contract documented on AsIssueClaimer, it embeds storage.DoltStorage —
// the full engine interface, not the narrow Storage — so every capability
// assertion (RemoteStore, SyncStore, VersionControlReader, EventQuerier,
// ...) keeps working when an embedder switches from OpenFromConfig to
// OpenGated, and it exposes Unwrap for the cmd/bd optional interfaces
// that genuinely need storage.UnwrapStore.
type gatedStorage struct {
	storage.DoltStorage
	gate *workspacegate.MultiHandle
}

var _ storage.DoltStorage = (*gatedStorage)(nil)

// Unwrap exposes the inner store for storage.UnwrapStore, matching
// HookFiringStore's decorator shape.
func (g *gatedStorage) Unwrap() storage.DoltStorage { return g.DoltStorage }

// Close closes the store, then releases the gates — but only on a clean
// close. A failed or timed-out close can leave in-flight queries against
// the database, and releasing the gates then would let an exclusive
// maintenance operation start against storage that has not quiesced; in
// that case the flocks are deliberately left to die with the process.
func (g *gatedStorage) Close() error {
	if err := g.DoltStorage.Close(); err != nil {
		// Say so out loud: a long-lived embedder that ignores this error
		// would otherwise silently keep excluding exclusive maintenance
		// for the rest of the process lifetime.
		fmt.Fprintf(os.Stderr,
			"warning: beads store close failed; workspace gates deliberately retained until process exit: %v\n", err)
		return err
	}
	return g.gate.Release()
}

// FindDatabasePath finds the beads database in the current directory tree
func FindDatabasePath() string {
	return beads.FindDatabasePath()
}

// FindBeadsDir finds the .beads/ directory in the current directory tree.
// Returns empty string if not found.
func FindBeadsDir() string {
	return beads.FindBeadsDir()
}

// DatabaseInfo contains information about a beads database
type DatabaseInfo = beads.DatabaseInfo

// FindAllDatabases finds all beads databases in the system
func FindAllDatabases() []DatabaseInfo {
	return beads.FindAllDatabases()
}

// RedirectInfo contains information about a beads directory redirect
type RedirectInfo = beads.RedirectInfo

// GetRedirectInfo checks if the current beads directory is redirected.
// Returns RedirectInfo with IsRedirected=true if a redirect is active.
func GetRedirectInfo() RedirectInfo {
	return beads.GetRedirectInfo()
}

// Core types from internal/types
type (
	Issue                       = types.Issue
	Status                      = types.Status
	IssueType                   = types.IssueType
	Dependency                  = types.Dependency
	DependencyType              = types.DependencyType
	Label                       = types.Label
	Comment                     = types.Comment
	Event                       = types.Event
	EventType                   = types.EventType
	BlockedIssue                = types.BlockedIssue
	TreeNode                    = types.TreeNode
	IssueFilter                 = types.IssueFilter
	WorkFilter                  = types.WorkFilter
	StaleFilter                 = types.StaleFilter
	DependencyCounts            = types.DependencyCounts
	IssueWithCounts             = types.IssueWithCounts
	IssueWithDependencyMetadata = types.IssueWithDependencyMetadata
	SortPolicy                  = types.SortPolicy
	EpicStatus                  = types.EpicStatus
	WispFilter                  = types.WispFilter
)

// Status constants
const (
	StatusOpen       = types.StatusOpen
	StatusInProgress = types.StatusInProgress
	StatusBlocked    = types.StatusBlocked
	StatusDeferred   = types.StatusDeferred
	StatusClosed     = types.StatusClosed
)

// IssueType constants
const (
	TypeBug     = types.TypeBug
	TypeFeature = types.TypeFeature
	TypeTask    = types.TypeTask
	TypeEpic    = types.TypeEpic
	TypeChore   = types.TypeChore
)

// DependencyType constants
const (
	DepBlocks            = types.DepBlocks
	DepRelated           = types.DepRelated
	DepParentChild       = types.DepParentChild
	DepDiscoveredFrom    = types.DepDiscoveredFrom
	DepConditionalBlocks = types.DepConditionalBlocks // B runs only if A fails (bd-kzda)
)

// SortPolicy constants
const (
	SortPolicyHybrid   = types.SortPolicyHybrid
	SortPolicyPriority = types.SortPolicyPriority
	SortPolicyOldest   = types.SortPolicyOldest
)

// EventType constants
const (
	EventCreated           = types.EventCreated
	EventUpdated           = types.EventUpdated
	EventClaimed           = types.EventClaimed
	EventStatusChanged     = types.EventStatusChanged
	EventCommented         = types.EventCommented
	EventClosed            = types.EventClosed
	EventReopened          = types.EventReopened
	EventDependencyAdded   = types.EventDependencyAdded
	EventDependencyRemoved = types.EventDependencyRemoved
	EventLabelAdded        = types.EventLabelAdded
	EventLabelRemoved      = types.EventLabelRemoved
	EventCompacted         = types.EventCompacted
)

// MaxFieldLen re-exports the maximum length (in characters) of the assignee,
// owner, and label fields, paired with the ErrFieldTooLong sentinel below.
const MaxFieldLen = types.MaxFieldLen

// Re-exported error sentinels so consumers match on errors.Is rather than
// on message text. Each is an ALIAS of the internal sentinel, so the identity
// is preserved across the package boundary.
var (
	ErrNotFound        = storage.ErrNotFound
	ErrAlreadyClaimed  = storage.ErrAlreadyClaimed
	ErrNotClaimable    = storage.ErrNotClaimable
	ErrCloseBlocked    = storage.ErrCloseBlocked
	ErrClaimBlocked    = storage.ErrClaimBlocked
	ErrVersionMismatch = storage.ErrVersionMismatch
	// ErrIdempotencyExpired matches a create refused because a retaining
	// retention sweep retired its id: the create that used the id already
	// happened and a create of it never runs again.
	ErrIdempotencyExpired = storage.ErrIdempotencyExpired
	ErrSelfDependency     = domain.ErrSelfDependency
	ErrDependencyCycle    = domain.ErrDependencyCycle
	// ErrDependencySourceNotFound and ErrDependencyTargetNotFound are the two
	// endpoint-existence refusals AddDependency and AddDependencies raise; the
	// typed value carrying the missing id is DependencyEndpointNotFoundError.
	ErrDependencySourceNotFound = domain.ErrDependencySourceNotFound
	ErrDependencyTargetNotFound = domain.ErrDependencyTargetNotFound
	ErrFieldTooLong             = types.ErrFieldTooLong
	// ErrGateBusy is returned by OpenGated when a maintenance operation
	// holds the workspace or physical-root gate exclusively and the wait
	// budget ran out. Alias of the internal sentinel so errors.Is works
	// across the package boundary.
	ErrGateBusy = workspacegate.ErrBusy
)

// DependencyTypeConflictError is returned by AddDependency when an edge of a
// different type already exists between the pair; callers errors.As it to read
// the existing/requested types instead of parsing the message.
type DependencyTypeConflictError = domain.DependencyTypeConflictError

// DependencyHierarchyConflictError is returned by AddDependency when a blocking
// edge would gate an issue on its own ancestor/descendant (a gate that can
// never clear).
type DependencyHierarchyConflictError = domain.DependencyHierarchyConflictError

// DependencyEndpointNotFoundError is returned by AddDependency when an edge
// names an endpoint this database can see the absence of; callers errors.As it
// to read the missing id instead of parsing the message.
type DependencyEndpointNotFoundError = domain.DependencyEndpointNotFoundError
