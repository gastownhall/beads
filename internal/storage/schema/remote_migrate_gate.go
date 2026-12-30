package schema

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/storage/dberrors"
)

// AllowRemoteMigrateEnv, when set to a boolean true ("1", "true", ...), lets
// the designated migrator apply pending schema migrations to a remote-backed
// database despite the gate below. It is consulted only when the gate would
// otherwise fire, so exporting it permanently does not warn on every store open.
// The CLI-flag twin `bd migrate schema --force` is the preferred interactive
// form; this env var remains supported for scripted/CI use.
//
// It also unlocks the shared-store arm below, where a shared database has NO
// remote at all — "REMOTE" in the name is then a wart. It is deliberate: this
// is the single knob operators and CI already export for exactly this
// semantic ("I am the designated migrator; apply pending migrations to a
// database other clients depend on"), and a second variable would multiply
// the escape-hatch surface for no new meaning.
const AllowRemoteMigrateEnv = "BD_ALLOW_REMOTE_MIGRATE"

// forceAllowRemoteMigrate is the programmatic (in-process) twin of
// AllowRemoteMigrateEnv. Set by SetForceAllowRemoteMigrate before the store
// opens; unlike os.Setenv(AllowRemoteMigrateEnv), it cannot leak into child
// processes (git hooks, dolt subprocesses).
var forceAllowRemoteMigrate bool

// SetForceAllowRemoteMigrate sets (or clears) the programmatic override that
// allows a pending schema migration on a remote-backed database. It is called
// by `bd migrate --force` / `bd migrate schema --force` in the root
// PersistentPreRunE, before both autoMigrateOnVersionBump and the main store
// open. External test packages may reset it to false after each test case.
func SetForceAllowRemoteMigrate(v bool) { forceAllowRemoteMigrate = v }

// sharedMigrateConsent records that the operator typed the migrate verb
// itself. It unlocks ONLY the shared-store-without-a-remote arm of the gate:
// with no remote there is no cross-clone fork to risk, so the single hazard is
// locking out co-resident clients of the same server — a hazard the operator
// accepts by asking for a migration by name. A remote-backed database still
// needs --force / AllowRemoteMigrateEnv, because #4259 coordination is a
// stronger, different contract.
var sharedMigrateConsent bool

// SetSharedMigrateConsent sets (or clears) the verb consent above. Like
// SetForceAllowRemoteMigrate it is set unconditionally (set-or-clear) in the
// root PersistentPreRunE, before both autoMigrateOnVersionBump and the store
// open, and is process-local so it cannot leak into child processes. External
// test packages may reset it to false after each test case.
func SetSharedMigrateConsent(v bool) { sharedMigrateConsent = v }

// remoteSyncDisabled records that remote sync is off for this command: the
// project sets dolt.local-only, so `bd dolt pull` pulls nothing and its open
// fetches nothing (gastownhall/beads#8974). The gate stamps it on its
// refusals (RemoteMigrateGateError.RemoteSyncDisabled) so that a stop naming
// the pull as the adopt route names the pull that syncs anyway
// (LocalOnlyPullCommand).
var remoteSyncDisabled bool

// SetRemoteSyncDisabled sets (or clears) remoteSyncDisabled. Like the consent
// flags above it is set unconditionally in the root PersistentPreRunE, before
// both autoMigrateOnVersionBump and the store open, and is process-local.
// External test packages may reset it to false after each test case.
func SetRemoteSyncDisabled(v bool) { remoteSyncDisabled = v }

// LocalOnlyPullCommand is `bd dolt pull` for a project that sets
// dolt.local-only: the environment overrides the setting for this one run, so
// the pull syncs (and its open adopts) while the project's setting stays as it
// is. Turning the setting off first is no route here: `bd config set` and
// `bd config unset` open the store when a database exists, and the open is
// refused by the very stop that prescribes this (gastownhall/beads#8974).
const LocalOnlyPullCommand = localOnlyPullOverride + " bd dolt pull"

// localOnlyPullOverride is the environment assignment LocalOnlyPullCommand
// starts with. The plain adopt stop puts it in front of the older release's
// pull under dolt.local-only (plainAdoptBody): that release reads the same
// setting, and the same assignment overrides it for one run.
const localOnlyPullOverride = "BD_DOLT_LOCAL_ONLY=false"

// olderReleasePullCommand is the plain adopt stop's adopt command
// (plainAdoptBody): the pull, run with the bd release this clone used before
// this one. The gate knows schema versions, not releases, so the binary is a
// placeholder that the stop's text describes.
const olderReleasePullCommand = "<older bd> dolt pull"

// olderReleaseExportCommand is the copy the plain adopt stop suggests saving
// with the older release before its pull (plainAdoptBody).
const olderReleaseExportCommand = "<older bd> export --all -o backup.jsonl"

// adoptRecoveryURL is the upgrade-recovery section (docs/recovery/upgrade.md,
// "Another clone already migrated") that the plain adopt stop names for an
// operator who no longer has the older release.
const adoptRecoveryURL = "https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated"

// RemoteMigrateGateError is returned when bd is about to auto-apply pending
// schema migrations to an existing database that has a remote configured.
//
// gastownhall/beads#4259: bd auto-runs pending migrations the first time a new
// binary opens an existing database. If two clones that sync through a shared
// remote each upgrade independently, both migrate in place and the schema forks
// — `bd dolt pull` then fails to merge with no bd-level recovery. The supported
// flow is "only ONE machine migrates the database; every other client adopts the
// migrated database from the remote". This gate refuses the silent in-place
// migration and makes the operator choose migrate vs. adopt. It applies to both
// server mode and embedded mode (the mode the original report was filed against).
//
// The type also carries the shared-store refusal (Decision "shared-no-remote",
// gastownhall/beads#5920), where there is no remote at all and the hazard is
// co-resident clients of one server rather than forked clones. The name is
// imperfect for that arm; every consumer — the server retry loop's permanence
// classification, embedded's lenient handling, the CLI text and JSON
// rendering, the AgentDirective/Options contract — already handles this type,
// and a parallel error universe would cost far more than the imprecise name.
type RemoteMigrateGateError struct {
	CurrentVersion int
	LatestVersion  int
	Pending        int
	// UnrecognizedEnv carries a BD_ALLOW_REMOTE_MIGRATE value that was set but
	// not understood (only boolean values unlock, e.g. "1"/"true"), so a
	// typo'd escape hatch fails with a hint instead of silently staying locked
	// (bd-6dnrw.34).
	UnrecognizedEnv string

	// Decision records why the smart gate (#4516) stopped, when it is enabled.
	// Empty is the default blunt #4515 stop (also used for the smart gate's
	// "undetermined"/"below-floor" fallbacks); the messaging below is then
	// byte-identical to #4515. "adopt", "adopt-ff", and "fork-skew" tailor
	// the guidance. "adopt-ff" (mybd-ae1i piece 2) is a strict refinement of
	// "adopt": the remote is ahead with no skew AND this clone's local
	// history is a strict ancestor of the remote's with a clean working set,
	// so adopting is provably loss-free (unlike a plain "adopt").
	Decision string
	// SkewVersions lists the migration versions whose content diverged between
	// this clone and the remote (Decision == "fork-skew").
	SkewVersions []int

	// FallbackReason names why the smart gate (#4516) could not do better than
	// this blunt stop, when Decision is empty (gastownhall/beads#4551
	// follow-up: every fallback path used to produce the byte-identical #4515
	// block with no way to tell them apart). See the fallbackReason* constants
	// for the recognized values. Always empty when Decision is "adopt",
	// "adopt-ff", or "fork-skew" — those stops already explain themselves.
	FallbackReason string
	// Shared marks a refusal that came from a database served to co-resident
	// bd clients (gastownhall/beads#5920). It is set on EVERY arm of the
	// shared gate, not just "shared-no-remote": the remote-backed arms keep
	// their #4259 decisions, but their remedies carry an extra consequence
	// there — adopting or migrating promotes the schema for every client of
	// the server at once — so the guidance has to say so.
	Shared bool
	// UnrecognizedSmartGateEnv carries a BD_SMART_GATE value that was set but
	// not understood (only boolean values are recognized), mirroring
	// UnrecognizedEnv above but for the smart gate's own opt-out variable, so
	// a typo'd BD_SMART_GATE is surfaced instead of only its silent effect
	// (the gate staying enabled by default). Set only when
	// FallbackReason == fallbackReasonUnparseableEnv.
	UnrecognizedSmartGateEnv string

	// DataDiverged distinguishes the two shapes of the data-behind stop
	// (gastownhall/beads#6575). Both are "this clone is missing commits the
	// remote has", and both take the same remedy COMMAND — `bd dolt pull` —
	// but false means the clone has no commits of its own so the pull is a
	// pure fast-forward, and true means it has both, so the pull MERGES and
	// can report conflicts to resolve first. Set only when
	// FallbackReason == fallbackReasonDataBehind; meaningless otherwise.
	DataDiverged bool

	// Proxied marks a refusal raised on a proxied-server-mode open — the unit
	// of work provider, which reaches its database only through the dbproxy.
	// The proxied front door refuses `bd migrate schema` unless --force
	// (gastownhall/beads#6656), so the shared-no-remote stop names the forced
	// verb when this is set, and every stop that prescribes the forced verb
	// (shared-no-remote, the shared data-behind consent step, the blunt
	// stop's designated migrator) names the library clients to stop first.
	// A proxied workspace's `bd dolt pull` never adopts a migrated remote
	// (AdoptsByPull), since that would change the schema underneath those
	// clients too.
	//
	// Where `bd dolt pull` and `bd dolt push` can be run depends on the
	// topology as well, which PullRunsHere records. With Proxied set and
	// PullRunsHere clear, the front door refuses both
	// (proxy.dolt_pull.unsupported, proxy.dolt_push.unsupported,
	// cmd/bd/capability_registry.go), so the surfaces that name them say to
	// run them where the database lives.
	//
	// Deliberately set by the provider after the gate returns rather than
	// plumbed into the gate: the topology is the caller's fact, and every
	// other injection site would have to pass a constant false.
	Proxied bool

	// PullRunsHere marks a Proxied refusal from a proxied-server workspace
	// that runs `bd dolt pull` and `bd dolt push` itself: a managed-local
	// workspace, whose Dolt server is bd's own, on bd 1.5.1 and later. It is
	// false for external and team-server workspaces, where the front door
	// still refuses them, and meaningless without Proxied. With it set the
	// data-behind remedy is the plain pull, run here (its open tolerates that
	// stop), and the designated migrator's push is the plain `bd dolt push`;
	// the adopt stops still say the pull does not adopt, and give the manual
	// route (ManagedLocalAdoptRoute).
	//
	// The unit-of-work provider sets it, next to Proxied, only for a proxied
	// open of bd's own managed local server. That must agree with the rows of
	// cmd/bd's capability registry that honor push and pull on
	// ProxyTopologyManagedLocal only, and cmd/bd's registry test pins the
	// agreement.
	PullRunsHere bool

	// PullFastForwards marks an adopt-ff stop that `bd dolt pull` resolves
	// (gastownhall/beads#8974): the remote is exactly at this binary's latest
	// schema, so the pull's own open fetches, finds this same verdict, and
	// fast-forwards the clone to the migrated database (ExplicitPull) instead
	// of stopping. Only then may the stop name the pull as its adopt command.
	// A remote short of or past latest does not qualify: the fast-forward
	// must land exactly at latest (attemptFastForward), so there the pull
	// would stop on this same refusal. Set only with Decision "adopt-ff".
	PullFastForwards bool

	// RefreshError records that `bd dolt pull`'s own open tried to fetch the
	// remote before the smart gate routed (FastForwardAdopter.Refresh) and
	// could not (gastownhall/beads#8974): an unreachable remote, missing
	// credentials. The refusal then reflects the last successful fetch,
	// which may predate another clone's migration, and the pull cannot adopt
	// until that fetch works, so the guidance says so (Notes, and the adopt
	// bullet) instead of only sending the operator back to the pull. Empty on
	// every open that does not refresh.
	RefreshError string

	// RefreshSkippedPeer names the remote when that fetch did not run at all,
	// rather than failed: the remote is a federation peer with stored
	// credentials, which the pull cannot use before the database is open
	// (ErrRefreshSkippedForPeer). RefreshError says so too. The next pull
	// skips the fetch the same way, so the guidance names the fetch that
	// works instead of asking for this one to be fixed. Empty otherwise.
	RefreshSkippedPeer string

	// RemoteSyncDisabled records that remote sync is off for the command
	// that hit this stop (dolt.local-only, SetRemoteSyncDisabled). A plain
	// `bd dolt pull` then fetches nothing, so a stop that adopts by pulling
	// (AdoptsByPull) names LocalOnlyPullCommand instead (adoptPullCommands):
	// sending the operator to the plain pull would loop back to this stop.
	RemoteSyncDisabled bool
}

const (
	gateDecisionAdopt = "adopt"
	// gateDecisionAdoptFastForward (mybd-ae1i piece 2): a strict refinement of
	// gateDecisionAdopt. Set only when the smart router additionally proved
	// local HEAD a strict ancestor of the cached remote ref with a clean
	// working set — adopting is loss-free, unlike a plain adopt.
	gateDecisionAdoptFastForward = "adopt-ff"
	gateDecisionForkSkew         = "fork-skew"
	// gateDecisionSharedNoRemote (gastownhall/beads#5920): the database is
	// shared with co-resident bd clients (a dolt sql-server, directly or
	// through proxied-server mode) and has NO remote, so there is no fork to
	// reason about — but migrating still promotes the schema cursor for every
	// client at once and locks out each one still on an older binary. Unlocked
	// by the migrate verb, --force, or AllowRemoteMigrateEnv.
	gateDecisionSharedNoRemote = "shared-no-remote"
)

// fallbackReason* enumerates why the smart gate (#4516) fell back to the
// blunt #4515 stop instead of resolving or tailoring it. Exactly one applies
// per blunt stop (gastownhall/beads#4551 follow-up).
const (
	// fallbackReasonUnreadableState: the remote's cached schema state could
	// not be read (no cached ref, a stale/pre-content_hash one, or the cached
	// remote is simply behind this clone and so not a safe first-mover).
	fallbackReasonUnreadableState = "unreadable-remote-state"
	// fallbackReasonBelowFloor: remote and local agree, but a legacy
	// non-deterministic migration is still pending (below the convergence
	// floor the smart gate trusts for an unattended first-mover migrate).
	fallbackReasonBelowFloor = "below-convergence-floor"
	// fallbackReasonOptedOut: the operator disabled the smart gate outright
	// (BD_SMART_GATE=0).
	fallbackReasonOptedOut = "opted-out"
	// fallbackReasonUnparseableEnv: BD_SMART_GATE was set but not a
	// recognized boolean, so the gate stayed enabled by default (same as
	// unset) but still could not resolve this particular stop.
	fallbackReasonUnparseableEnv = "unparseable-env"
	// fallbackReasonSharedStore (gastownhall/beads#5920): the smart gate
	// resolved a safe first-mover migrate, but this store is shared, so
	// auto-executing it would promote the schema for every co-resident client.
	// Structural, not a routing outcome — it outranks the other reasons.
	fallbackReasonSharedStore = "shared-store"
	// fallbackReasonDataBehind (gastownhall/beads#6575): schema parity with
	// the cached remote ref held, but this clone's local HEAD is a strict
	// ancestor of that ref — it is behind the remote in data commits it has
	// not pulled, so it is not the first-mover the smart gate may
	// auto-resolve. Unlike the reasons above, this one has a one-command
	// remedy the operator can run right now (`bd dolt pull`), after which the
	// migrate is a true first-mover.
	fallbackReasonDataBehind = "data-behind"
)

// DataBehindRemedyCommand is the one command that moves a data-behind clone
// forward, and the single source for every surface that names it: the human
// body and note, the agent directive, the JSON option, and the store-open
// classification that has to let this command through the very refusal that
// prescribes it (gastownhall/beads#6575 F1 — a refusal whose documented
// recovery is blocked by the refusal is a fence with no gate; the #4566
// precedent for `bd dolt commit` is the same shape).
const DataBehindRemedyCommand = "bd dolt pull"

// IsDataBehind reports whether this refusal is the #6575 data-behind stop:
// the clone is level with the cached remote ref on schema but missing commits
// the ref has, so the pending migration must not be applied until it pulls.
//
// It is exported because the recovery for this particular stop is itself a
// store-opening command (DataBehindRemedyCommand), so the mode-specific store
// opens have to recognize this reason — and ONLY this reason — to open
// leniently for it. Every other refusal stays fatal on those opens.
func (e *RemoteMigrateGateError) IsDataBehind() bool {
	return e != nil && e.Decision == "" && e.FallbackReason == fallbackReasonDataBehind
}

// DataBehindPull is the data-behind stop's remedy as the stop names it:
// DataBehindRemedyCommand, or under dolt.local-only (RemoteSyncDisabled)
// LocalOnlyPullCommand, the pull that syncs anyway. A plain pull prints
// "Nothing to pull." there and leaves the clone behind, so naming it sent the
// operator back to this same stop (gastownhall/beads#8995). A managed-local
// proxied-server workspace (PullRunsHere) runs that same command here. An
// external one names it too, to run on the server host: that is often this
// same project with direct access, whose configuration then sets
// dolt.local-only too, and the prefix is harmless where it does not.
func (e *RemoteMigrateGateError) DataBehindPull() string {
	if e.RemoteSyncDisabled {
		return LocalOnlyPullCommand
	}
	return DataBehindRemedyCommand
}

// RemoteSyncOpenWarning is what a remote-sync open prints when it continues
// past this refusal instead of failing: the open of `bd dolt pull`, which
// tolerates exactly the #6575 data-behind stop (IsDataBehind), whose remedy is
// that pull. The server store (dolt.Config.RemoteSyncOpen) and the proxied
// unit-of-work provider (uow.WithRemoteSyncOpen) both print it, so their
// warnings cannot drift apart. It leads with the stop's own block and ends
// with what the open does instead of migrating.
func (e *RemoteMigrateGateError) RemoteSyncOpenWarning() string {
	return fmt.Sprintf("Warning: %s"+
		"  Remote-sync command: continuing on schema v%d without migrating, so this\n"+
		"  pull can bring in the commits this clone is behind on. Re-run the command\n"+
		"  you were blocked on once it completes.\n",
		e.UserMessage(), e.CurrentVersion)
}

// PullRefusedHere reports whether the front door of the workspace that hit
// this refusal refuses `bd dolt pull` and `bd dolt push`: a proxied-server
// workspace that is not managed-local (Proxied without PullRunsHere). The
// surfaces that name the pull or the push send them where the database lives
// exactly when this holds.
func (e *RemoteMigrateGateError) PullRefusedHere() bool {
	return e != nil && e.Proxied && !e.PullRunsHere
}

// managedLocal reports whether this refusal was raised on a managed-local
// proxied-server workspace (PullRunsHere), whose pull runs here but does not
// adopt a migrated remote.
func (e *RemoteMigrateGateError) managedLocal() bool {
	return e != nil && e.Proxied && e.PullRunsHere
}

// ManagedLocalAdoptRoute is how a managed-local proxied-server workspace
// (RemoteMigrateGateError.PullRunsHere) adopts a remote another clone already
// migrated, when this clone has nothing unpushed. Its `bd dolt pull` does not
// take the migration (ManagedLocalNoAdoptReason) and `bd bootstrap` never
// replaces an existing database, so the route is Dolt's own pull with the
// proxy stopped: the 1.4.0-rc.4 known issue's route. It completes a sentence
// such as "adopt the remote by hand: ". The fork-skew stop never names it: a
// pull cannot merge a forked schema.
const ManagedLocalAdoptRoute = "stop every client of this workspace, run `bd dolt stop`, then run " +
	"`dolt pull origin main` in the database's directory under the root `bd dolt status` prints " +
	"(by default `.beads/dolt/<database>`), then run a bd command, which restarts the proxy"

// ManagedLocalNoAdoptReason says why a managed-local proxied-server
// workspace's `bd dolt pull` does not adopt a migrated remote
// (gastownhall/beads#6656): taking the migration would change the schema
// underneath the library clients of the proxy, which bd cannot see or stop.
const ManagedLocalNoAdoptReason = "this proxied-server workspace's `bd dolt pull` does not take a schema " +
	"migration from the remote: it would change the schema underneath the library clients connected to " +
	"this proxy (#6656)"

// managedLocalAdoptBlock is the managed-local adopt route as the stops' text
// blocks print it: ManagedLocalNoAdoptReason, bootstrap, and the manual
// steps, with the recovery guide for a clone that has unpushed work.
func managedLocalAdoptBlock() string {
	return "" +
		"  This proxied-server workspace's `bd dolt pull` does not take a schema\n" +
		"  migration from the remote: it would change the schema underneath the\n" +
		"  library clients connected to this proxy (#6656). `bd bootstrap` never\n" +
		"  replaces an existing database. If this clone has nothing unpushed, adopt\n" +
		"  the remote by hand:\n" +
		"    1. Stop every client of this workspace: anything that runs bd here,\n" +
		"       and the library clients connected to this proxy.\n" +
		"    2. Run `bd dolt stop`.\n" +
		"    3. In the database's directory under the root `bd dolt status` prints\n" +
		"       (by default `.beads/dolt/<database>`), run:\n" +
		"        dolt pull origin main\n" +
		"    4. Run a bd command: it restarts the proxy.\n" +
		"  If this clone has unpushed work, follow\n" +
		"  " + adoptRecoveryURL + "\n"
}

// indentLines prefixes every line of block, a run of newline-terminated
// lines, with indent, so a text block can be nested under a bullet.
func indentLines(block, indent string) string {
	lines := strings.SplitAfter(block, "\n")
	var b strings.Builder
	for _, l := range lines {
		if l == "" {
			continue
		}
		b.WriteString(indent + l)
	}
	return b.String()
}

// managedLocalAdoptRisk is the managed-local adopt route as an option's risk
// and an agent directive say it, in one sentence.
func managedLocalAdoptRisk() string {
	return "no bd command adopts this clone: " + ManagedLocalNoAdoptReason + ", and `bd bootstrap` never " +
		"replaces an existing database. If this clone has nothing unpushed, adopt the remote by hand: " +
		ManagedLocalAdoptRoute + ". If it has unpushed work, follow " + adoptRecoveryURL
}

// IsBluntStop reports whether this refusal is the blunt #4515 stop: no smart
// gate decision, and not the #6575 data-behind stop, which shares its empty
// Decision but has a remedy of its own. The blunt stop's designated-migrator
// step is the forced verb (gastownhall/beads#8975), so the surfaces that
// retarget that verb under --global key on this one predicate.
func (e *RemoteMigrateGateError) IsBluntStop() bool {
	return e != nil && e.Decision == "" && !e.IsDataBehind()
}

// AdoptsByPull reports whether this refusal may name `bd dolt pull` as the way
// to adopt a remote another clone already migrated (gastownhall/beads#8974).
// The pull's own open fetches before the gate routes and, when this clone can
// fast-forward to a remote at exactly this binary's latest schema, adopts it
// (FastForwardAdopter.Refresh, ExplicitPull), on a shared store too. When the
// clone cannot, the pull stops on the precise refusal instead of merging.
//
//   - adopt-ff: when PullFastForwards, i.e. the remote is at latest.
//   - the blunt stop: unless the smart gate is opted out (BD_SMART_GATE=0),
//     which turns off the routing the pull relies on, so the pull would stop
//     on this same block. The data-behind stop names its pull for a different
//     reason (DataBehindRemedyCommand) and is not covered here.
//   - never a plain adopt (unpushed commits or uncommitted changes: the pull
//     would have to merge), a fork, or a proxied workspace: an external one's
//     front door refuses the pull, and a managed-local one's pull does not
//     take a schema migration from the remote (ManagedLocalNoAdoptReason).
//
// Under dolt.local-only (RemoteSyncDisabled) a plain pull fetches nothing, so
// the route is adoptPullCommands: the pull that syncs anyway.
func (e *RemoteMigrateGateError) AdoptsByPull() bool {
	if e == nil || e.Proxied {
		return false
	}
	switch {
	case e.Decision == gateDecisionAdoptFastForward:
		return e.PullFastForwards
	case e.IsBluntStop():
		return e.FallbackReason != fallbackReasonOptedOut
	default:
		return false
	}
}

// adoptPullCommands is the adopt-by-pull route's command (AdoptsByPull):
// `bd dolt pull`, or under dolt.local-only (RemoteSyncDisabled) the pull that
// syncs anyway, LocalOnlyPullCommand, since a plain pull fetches nothing there
// and so adopts nothing.
func (e *RemoteMigrateGateError) adoptPullCommands() []string {
	if e.RemoteSyncDisabled {
		return []string{LocalOnlyPullCommand}
	}
	return []string{"bd dolt pull"}
}

// adoptPullLines renders adoptPullCommands one per line, at the command
// indent the adopt-ff body and the blunt adopt bullet share.
func (e *RemoteMigrateGateError) adoptPullLines() string {
	var b strings.Builder
	for _, c := range e.adoptPullCommands() {
		b.WriteString("        " + c + "\n")
	}
	return b.String()
}

// adoptPullRisk is what the adopt-by-pull option adds to its risk under
// dolt.local-only: the pull reaches the remote although the project turned
// remote sync off, for that one run.
func (e *RemoteMigrateGateError) adoptPullRisk() string {
	if !e.RemoteSyncDisabled {
		return ""
	}
	return "; this project sets dolt.local-only, and the BD_DOLT_LOCAL_ONLY=false prefix makes this one pull reach the remote anyway, leaving the setting as it is"
}

func (e *RemoteMigrateGateError) Error() string {
	unit := "migrations"
	if e.Pending == 1 {
		unit = "migration"
	}
	switch e.Decision {
	case gateDecisionAdopt:
		return fmt.Sprintf("refusing to migrate a remote-backed database (v%d -> v%d): the remote is already migrated — adopt it instead of migrating here (#4259)",
			e.CurrentVersion, e.LatestVersion)
	case gateDecisionAdoptFastForward:
		return fmt.Sprintf("refusing to migrate a remote-backed database (v%d -> v%d): the remote is already migrated and this clone can fast-forward to it losslessly — adopt instead of migrating here (#4259)",
			e.CurrentVersion, e.LatestVersion)
	case gateDecisionForkSkew:
		return fmt.Sprintf("refusing to migrate a remote-backed database (v%d -> v%d): this clone and the remote applied different content for migration(s) %s — the schema has already forked (#4259)",
			e.CurrentVersion, e.LatestVersion, FormatMigrationVersions(e.SkewVersions))
	case gateDecisionSharedNoRemote:
		return fmt.Sprintf("refusing to auto-apply %d pending schema %s to a shared server database (v%d -> v%d): migrating would lock out every co-resident bd client still on the old schema (#5920)",
			e.Pending, unit, e.CurrentVersion, e.LatestVersion)
	default:
		return fmt.Sprintf("refusing to auto-apply %d pending schema %s to a remote-backed database (v%d -> v%d): migrating clones independently forks the schema (#4259)",
			e.Pending, unit, e.CurrentVersion, e.LatestVersion)
	}
}

// FormatMigrationVersions renders migration versions as zero-padded 4-digit ids.
func FormatMigrationVersions(versions []int) string {
	if len(versions) == 0 {
		return ""
	}
	parts := make([]string, len(versions))
	for i, v := range versions {
		parts[i] = fmt.Sprintf("%04d", v)
	}
	return strings.Join(parts, ", ")
}

// UserMessage returns the full multi-line error block for terminal output.
func (e *RemoteMigrateGateError) UserMessage() string {
	return e.Error() + "\n" + e.userBody() + e.Notes()
}

// Notes returns what UserMessage appends after its guidance body: the smart
// gate's reason for falling back to this stop (fallbackReasonNote) and a
// set-but-unrecognized AllowRemoteMigrateEnv value. Empty when neither
// applies. A renderer that pairs Error() with guidance of its own instead of
// userBody (embeddeddolt's lenient-open warning) appends it, so swapping the
// body does not drop these diagnostics with it (bd-1z1pc).
func (e *RemoteMigrateGateError) Notes() string {
	msg := e.fallbackReasonNote()
	// "with bd 1.3 or later": bd 1.0.x, 1.1.x and 1.2.2 fetch an embedded peer
	// with DOLT_REMOTE_USER/PASSWORD instead of the stored pair.
	if e.RefreshSkippedPeer != "" {
		msg += fmt.Sprintf("\n"+
			"  Note: this command did not fetch %[1]s: %[1]s is a federation peer with\n"+
			"  stored credentials, which bd cannot use before the database is open, so\n"+
			"  this stop reflects the last fetch, and running `bd dolt pull` again will\n"+
			"  not fetch either. To adopt a migration another clone pushed, fetch %[1]s\n"+
			"  with the bd release this database was last used with (with bd 1.3 or\n"+
			"  later, `bd federation status --peer %[1]s` fetches it with the stored\n"+
			"  credentials), then run `bd dolt pull` again with this release.\n",
			e.RefreshSkippedPeer)
	} else if e.RefreshError != "" {
		msg += "\n" +
			"  Note: this command " + e.RefreshError + ", so this stop reflects\n" +
			"  the last successful fetch. Adopting a migration another clone pushed\n" +
			"  needs that fetch to work: fix the remote's reachability or credentials,\n" +
			"  then run `bd dolt pull` again.\n"
	}
	if e.UnrecognizedEnv != "" {
		msg += "\n" +
			"  Note: " + AllowRemoteMigrateEnv + "=" + e.UnrecognizedEnv + " is set but was not recognized —\n" +
			"  use " + AllowRemoteMigrateEnv + "=1 to unlock.\n"
	}
	return msg
}

// fallbackReasonNote returns the self-explaining line naming why the smart
// gate (#4516) fell back to this blunt stop instead of resolving or
// tailoring it (gastownhall/beads#4551 follow-up). Empty when FallbackReason
// is unset — the smart-tailored adopt and fork-skew stops never set it and
// already explain themselves in userBody.
func (e *RemoteMigrateGateError) fallbackReasonNote() string {
	var why string
	switch e.FallbackReason {
	case fallbackReasonUnreadableState:
		why = "it could not read the remote's cached schema state (no cached ref, a stale/pre-content_hash one, or the cached remote is behind this clone)"
	case fallbackReasonBelowFloor:
		why = "this database is below the convergence floor — a legacy non-deterministic migration is still pending, so an unattended first-mover migrate is not safe to trust"
	case fallbackReasonOptedOut:
		why = "it is disabled (" + SmartGateEnv + "=0)"
	case fallbackReasonUnparseableEnv:
		why = SmartGateEnv + "=" + e.UnrecognizedSmartGateEnv + " is set but was not recognized (only boolean values enable/disable it), so it stayed enabled by default but still could not resolve this stop"
	case fallbackReasonSharedStore:
		why = "this store is shared (dolt sql-server); the first-mover auto-migrate is disabled here because it would lock out co-resident clients (#5920)"
	case fallbackReasonDataBehind:
		// UserMessage prints this note AFTER userBody, so on a proxied
		// workspace whose front door refuses the pull an unqualified remedy
		// makes the LAST paragraph tell the operator to type here the command
		// the paragraph above just said the front door refuses. Gate it the
		// same way dataBehindBody and Options() already do. A managed-local
		// workspace runs the pull here (PullRunsHere), so it keeps the plain
		// remedy.
		remedy := "Run `" + e.DataBehindPull() + "` first, then retry"
		if e.PullRefusedHere() {
			remedy = "Run `" + e.DataBehindPull() + "` on the server host first (this workspace is in proxied-server mode, which refuses it — proxy.dolt_pull.unsupported), then retry here"
		}
		why = "this clone is behind the remote in data commits it has not pulled, so it is not the first-mover it looks like on schema alone — migrating in place would diverge from those commits, and can leave every later `bd dolt pull` refusing to merge (#6575, #6368). " + remedy + ": this clone is then the true first-mover it looked like"
		// Only promise the retry resolves itself where it actually does. On a
		// shared store the first-mover auto-migrate is suppressed regardless
		// (fallbackReasonSharedStore, #5920), so pulling clears THIS stop but
		// the retry still needs explicit consent — saying otherwise would send
		// the operator in a loop.
		if !e.Shared {
			why += " and the migrate proceeds on its own"
		} else {
			// #5920's consequence has to travel with this reason too. Before
			// this arm existed a shared, data-behind store reported
			// fallbackReasonSharedStore, whose note names the co-resident
			// lockout; data-behind now outranks it, so without this clause the
			// operator loses the warning that promoting the schema on a shared
			// server locks out every co-resident client still on an older bd.
			why += " — but on this shared store the migrate still needs explicit consent (`" + SharedConsentCommandForced + "`), because it promotes the schema for every co-resident bd client at once and clients still on an older binary will refuse this database until they are upgraded (#5920)"
		}
	default:
		return ""
	}
	return "\n  Smart gate (#4516): " + why + ".\n"
}

// dataBehindBody is the guidance block for the #6575 data-behind stop. It
// REPLACES the blunt migrate-or-adopt body rather than decorating it, because
// in this state both of that body's options are wrong and were measured wrong:
// its forced migrate is exactly the migration this stop exists to prevent
// (and the `bd dolt push` that follows it is rejected as a non-fast-forward,
// since the clone is still behind), and `bd bootstrap` against an existing
// workspace reports "Database already exists … Nothing to do." and exits 0.
// The one command that moves this clone forward is the pull.
func (e *RemoteMigrateGateError) dataBehindBody() string {
	body := "\n" +
		"  This clone is BEHIND the remote: the remote has commits this clone has not\n" +
		"  pulled. On schema alone it looks like a first-mover, which is why the line\n" +
		"  above reads the way it does — but applying the pending migration here would\n" +
		"  put new schema commits on a history that is missing those commits. Once a\n" +
		"  migration moves a tracked table onto Dolt's ignore plane (0062's `events`),\n" +
		"  every later `" + DataBehindRemedyCommand + "` refuses to merge and this clone can no longer\n" +
		"  fetch the commits it was already behind on (#6575, #6368).\n" +
		"\n"
	// Under dolt.local-only a plain pull fetches nothing, so the remedy is the
	// pull that syncs anyway (DataBehindPull), worded as the adopt stops word
	// it (gastownhall/beads#8995).
	if e.RemoteSyncDisabled {
		body += "" +
			"  Pull first — that is the whole remedy. Remote sync is off for this project\n" +
			"  (dolt.local-only=true), so a plain pull fetches nothing; this one syncs for\n" +
			"  that run only and leaves the setting as it is:\n"
	} else {
		body += "  Pull first — that is the whole remedy:\n"
	}
	body += "        " + e.DataBehindPull() + "\n"
	if e.DataDiverged {
		strategy := "" +
			"  finish before retrying (`" + DataBehindRemedyCommand + " --strategy ours|theirs` decides them\n" +
			"  in bulk on embedded storage; `bd conflicts resolve` on a server store).\n"
		if e.RemoteSyncDisabled {
			strategy = "" +
				"  finish before retrying (the same pull with `--strategy ours|theirs` decides\n" +
				"  them in bulk on embedded storage; `bd conflicts resolve` on a server store).\n"
		}
		body += "" +
			"  This clone also has commits of its own, so the pull MERGES rather than\n" +
			"  fast-forwards. If it reports conflicts, resolve them and let the pull\n" +
			strategy
	} else {
		body += "" +
			"  This clone has no commits of its own, so the pull is a pure fast-forward:\n" +
			"  nothing local is merged or discarded.\n"
	}
	if e.managedLocal() {
		// A managed-local workspace runs the pull here, and the pull's own
		// open tolerates this one stop (the uow provider's remote-sync open),
		// so the line above is runnable as it stands. What differs from a
		// direct workspace is the conflict tooling the shape clause names:
		// `bd conflicts` and the pull's --strategy stay refused here.
		body += "" +
			"\n" +
			"  This workspace is in proxied-server mode, and that pull runs here: its open\n" +
			"  allows this stop and migrates nothing.\n"
		if e.DataDiverged {
			body += "" +
				"  `bd conflicts` and the pull's `--strategy` are refused in this mode; if the\n" +
				"  pull reports conflicts, follow the steps it prints.\n"
		}
	} else if e.Proxied {
		// The remedy is the same command; what changes is where it can be
		// typed. This workspace reaches the database through the dbproxy, and
		// its front door refuses `bd dolt pull` outright — so leaving the line
		// above unqualified would name a command this very binary rejects
		// (gastownhall/beads#6575 follow-up). It sits after the shape clause
		// because the conflict handling that clause describes moves to the
		// same machine.
		body += "" +
			"\n" +
			"  That pull cannot be run from here: this workspace is in proxied-server mode,\n" +
			"  which refuses `" + DataBehindRemedyCommand + "` at the front door (proxy.dolt_pull.unsupported),\n" +
			"  along with `bd dolt push`, the bare `bd migrate` and `bd conflicts`. Run\n" +
			"  it — and any conflict resolution it needs — where the database lives: on\n" +
			"  the server host, from a workspace with direct access to that database.\n"
	}
	body += "" +
		"\n" +
		"  Then re-run what you just ran.\n"
	if e.Shared {
		// #5920: on a shared store the first-mover auto-migrate stays
		// suppressed after the pull, so the retry needs explicit consent.
		// Saying "it proceeds on its own" here would loop the operator.
		// The command is the FORCED verb, not the bare one: this stop always
		// has a remote (that is where behind-ness is read from), and the bare
		// verb's consent is only read on the no-remote arm — see
		// SharedConsentCommandForced.
		body += "" +
			"  This database is served to co-resident bd clients, so the migration itself\n" +
			"  still needs explicit consent afterwards — it promotes the schema for EVERY\n" +
			"  client at once, and clients still on an older bd will refuse this database\n" +
			"  until they are upgraded (#5920). Once the pull above has completed:\n" +
			"        " + SharedConsentCommandForced + "\n" +
			"        (" + SharedConsentCommandForcedGlobal + " for the shared global database)\n"
		if e.Proxied {
			// Unlike the pull, this consent step is NOT refused here, and
			// saying otherwise would be wrong in the unsafe direction. The
			// proxied capability registry keys on the command path
			// (cmd/bd/capability_registry.go): it refuses the bare `migrate`
			// verb and its hooks/issues/sync children, and refuses
			// `migrate schema` only WITHOUT --force (gastownhall/beads#6656),
			// so the forced two-word path passes
			// validateProxyRegistryBeforeProvider to a proxied arm that
			// reports the migration the provider open just applied under this
			// verb's consent. A reader told it is blocked here tries it to
			// confirm — and forceOrEnvConsent is honored BEFORE this stop is
			// ever routed, so the wedge lands on the one topology that can
			// still take it. State the real precondition instead: not where,
			// but when.
			if e.PullRunsHere {
				body += "" +
					"  That consent step can be run from here too: the proxied front door refuses\n" +
					"  the bare `bd migrate` verb, not `" + SharedConsentCommandForced + "`, and the\n" +
					"  provider open applies the migration under it. That is exactly why it has\n" +
					"  to wait — run it only after the pull completes.\n"
			} else {
				body += "" +
					"  Unlike the pull, that consent step CAN be run from here: the proxied front\n" +
					"  door refuses the bare `bd migrate` verb, not `" + SharedConsentCommandForced + "`,\n" +
					"  and the provider open applies the migration under it. That is exactly why\n" +
					"  it has to wait — run it only after the pull on the server host completes.\n"
			}
			// gastownhall/beads#6656: the same open changes the schema
			// underneath every library client of the proxy's backend. The
			// front door's refusal of the bare verb names that route, but an
			// operator following this block types the forced verb and never
			// sees that refusal.
			body += "" +
				"  Stop every library client connected to this proxy's backend before it,\n" +
				"  and restart them once it completes: the proxy does not track them, and\n" +
				"  the migration changes the schema underneath them.\n"
		}
	} else {
		body += "" +
			"  The migration then runs on its own: with nothing left to pull, this clone\n" +
			"  is the first-mover it looked like.\n"
	}
	// The forced verb is named in both spellings (gastownhall/beads#8975):
	// every other surface now prescribes the two-word form for the designated
	// migrator, so a warning naming only `bd migrate --force` would read as
	// leaving `bd migrate schema --force` open.
	body += "" +
		"\n" +
		"  Do NOT use `" + SharedConsentCommandForced + "` (or `bd migrate --force`) to get past\n" +
		"  this. It applies the migration while this clone is still behind — the\n" +
		"  exact state this stop exists to prevent — and the `bd dolt push` that would\n" +
		"  follow is rejected as a non-fast-forward, because the clone is still\n" +
		"  missing the remote's commits.\n"
	if e.Shared {
		// The consent command this arm prescribes is that same forced
		// migrate, so the warning above has to say what makes that one
		// different: the pull having already landed, not the flag.
		body += "" +
			"  The consent step above is that same command, so the same applies to it\n" +
			"  until the pull has finished: what makes it safe then is that there is\n" +
			"  nothing left to pull.\n"
	}
	if e.Proxied {
		// Only the BARE `bd migrate` the warning above names is refused here.
		// Two other surfaces carry the same forced consent and are both
		// reachable from this workspace: `migrate schema --force`, which the
		// two-word path's proxy refusal row lets through (it refuses only the
		// unforced form, gastownhall/beads#6656), and the env hatch, which no
		// command dispatch touches at all. forceOrEnvConsent reads both before
		// this stop is routed, so a proxied warning that implies the topology
		// already blocks the wedge would leave it open on the one topology
		// that can still take it.
		body += "" +
			"  Being in proxied-server mode does not put that out of reach: the front door\n" +
			"  refuses the bare `bd migrate` verb, not `" + SharedConsentCommandForced + "`, and\n" +
			"  " + AllowRemoteMigrateEnv + "=1 grants the same consent to ANY command, including\n" +
			"  the one you just ran. Both are honored before this stop is even reached, so\n" +
			"  do not reach for either to get past it.\n"
	}
	return body
}

// userBody returns the decision-specific guidance block. The default (blunt
// #4515) body is byte-identical to before the smart gate existed.
func (e *RemoteMigrateGateError) userBody() string {
	// The #6575 stop is a blunt stop (empty Decision) with a remedy the blunt
	// body contradicts, so it is keyed on the fallback reason instead.
	if e.IsDataBehind() {
		return e.dataBehindBody()
	}
	switch e.Decision {
	case gateDecisionAdopt:
		return e.plainAdoptBody()
	case gateDecisionAdoptFastForward:
		if e.AdoptsByPull() {
			// gastownhall/beads#8974: `bd bootstrap` never replaces an
			// existing database (on a shared server it fails with "database
			// exists"), while the pull's own open fast-forwards to this very
			// remote.
			body := "\n" +
				"  The remote has already been migrated by another clone, and this clone's local\n" +
				"  history is a strict ancestor of the remote's with a clean working set — nothing\n" +
				"  local would be lost by adopting it. Adopt it by pulling:\n"
			if e.RemoteSyncDisabled {
				body = "\n" +
					"  The remote has already been migrated by another clone, and this clone's local\n" +
					"  history is a strict ancestor of the remote's with a clean working set — nothing\n" +
					"  local would be lost by adopting it. Adopt it by pulling. Remote sync is off for\n" +
					"  this project (dolt.local-only=true), so a plain pull fetches nothing; this one\n" +
					"  syncs for that run only and leaves the setting as it is:\n"
			}
			body += e.adoptPullLines() +
				"  The pull fast-forwards this clone to the remote's migrated database. This\n" +
				"  clone migrates nothing itself, and it has no unpushed commits or uncommitted\n" +
				"  changes to lose.\n"
			if e.Shared {
				body += "" +
					"  This database is served to co-resident bd clients, so the adopted schema is\n" +
					"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
			}
			return body
		}
		return e.olderReleaseFastForwardBody()
	case gateDecisionSharedNoRemote:
		body := "\n" +
			"  This database is served to multiple clients (dolt sql-server /\n" +
			"  proxied-server mode). Applying schema migrations promotes the schema\n" +
			"  version for EVERY client at once: bd clients still running an older\n" +
			"  version will refuse this database until they are upgraded.\n" +
			"\n" +
			"  To migrate (explicit consent):\n" +
			"    1. Upgrade bd on every client of this server first (or accept that\n" +
			"       older clients refuse until they are upgraded).\n"
		if e.Proxied {
			// gastownhall/beads#6656: the proxied front door refuses the bare
			// verb, because on this topology the provider open IS the
			// migration and the proxy cannot see the library clients it would
			// change the schema under. The env hatch is left out: it skips
			// that refusal and its warning alike, so it is not the route to
			// prescribe where the clients have to be stopped first.
			body += "" +
				"    2. Stop every library client connected to this proxy's backend: the\n" +
				"       proxy does not track them, and the migration changes the schema\n" +
				"       underneath them.\n" +
				"    3. Then run, once, from a workspace already set up against this\n" +
				"       server:\n" +
				"        " + SharedConsentCommandForced + "\n" +
				"        (" + SharedConsentCommandForcedGlobal + " for the shared global database)\n" +
				"       In proxied-server mode the front door refuses the bare\n" +
				"       `" + SharedConsentCommand + "` without --force.\n" +
				"    4. Restart those clients once it completes.\n"
		} else {
			body += "" +
				"    2. Then run, once, from a workspace already set up against this\n" +
				"       server:\n" +
				"        " + SharedConsentCommand + "\n" +
				"        (" + SharedConsentCommandGlobal + " for the shared global database;\n" +
				"        " + AllowRemoteMigrateEnv + "=1 bd <cmd> in scripted/CI use)\n"
		}
		return body +
			"\n" +
			"  Writes stay refused until the schema is migrated, and so are reads that\n" +
			"  need a column the pending migrations add; they fail with\n" +
			"  \"schema version mismatch\". Coming from bd 1.3.x that is every read,\n" +
			"  export and backup included.\n" +
			"\n" +
			"  If the migration then reports dirty tables, that working set has to be\n" +
			"  committed first — see the recovery the dirty-table error names; do not\n" +
			"  re-run this command in a loop.\n"
	case gateDecisionForkSkew:
		return "\n" +
			"  This clone and the remote already applied DIFFERENT content for migration(s) " +
			FormatMigrationVersions(e.SkewVersions) + ".\n" +
			"  The schema has forked (#4259); `bd dolt pull` can no longer merge. Migrating\n" +
			"  cannot un-fork it. This is a data-loss decision, not an auto-fix:\n" +
			"    • Pick ONE clone as canonical, then re-bootstrap every other clone from it —\n" +
			"      unpushed work on the discarded clones is LOST. Export it first\n" +
			"      (`bd export --all -o backup.jsonl`) if you need it.\n" +
			"        bd bootstrap\n"
	default:
		if e.Proxied {
			return e.proxiedBluntBody()
		}
		return "\n" +
			"  This database syncs with a remote. Applying schema migrations on more than\n" +
			"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
			"  merge — the break is silent and unrecoverable.\n" +
			"\n" +
			"  Choose one:\n" +
			"    • You are the designated migrator (only ONE machine should be): migrate,\n" +
			"      then publish the migrated database to the remote:\n" +
			"        " + SharedConsentCommandForced + "\n" +
			"        (or " + AllowRemoteMigrateEnv + "=1 " + SharedConsentCommand + " in scripted/CI use)\n" +
			"        bd dolt push\n" +
			e.bluntAdoptBullet() +
			"\n" +
			"  Several machines on one remote? Only ONE migrates. Get every other clone\n" +
			"  fully in sync on its current binary, then after the migrator pushes run\n" +
			"  `bd dolt pull` on each before upgrading it — its upgrade then has nothing\n" +
			"  to migrate and needs no re-clone.\n"
	}
}

// plainAdoptBody is the guidance block for the plain adopt stop: another
// clone migrated the remote, and this clone cannot be fast-forwarded to it.
// Off proxied-server mode that means it has unpushed commits or uncommitted
// changes (routeAdoptFastForward); a proxied-server workspace's gate has no
// ancestry check, so there it stops here whatever the clone holds.
//
// The remedy it used to name, `bd bootstrap`, never replaces an existing
// database (gastownhall/beads#8974): it reports "Database already exists",
// says there is nothing to do and leaves the clone on its schema, and from a
// proxied-server workspace it clones a separate local database instead.
// Pushing first does not work in this state either. This bd's push opens the
// store and stops on this same refusal, and the older release's push is
// rejected as a non-fast-forward, because the remote already holds the
// migration. This bd's own pull stops here too: it does not merge across a
// migration.
//
// What adopts the remote is a pull with the bd release this clone used before
// this one, the release whose schema the clone is still at. That release has
// nothing to migrate, so its pull merges the migrated database with the
// clone's own work and migrates nothing itself; the older release refuses the
// database from then on. Whether this bd then has migrations left depends on
// which release migrated the remote, so the text does not promise it. The
// gate knows schema versions, not releases, so the text names the release by
// what it is to the operator: the one they upgraded from. The copy step names
// that release too: it reads its own schema, while this bd's export refuses a
// database whose schema lacks columns this bd's reads select. An external
// proxied-server front door refuses `bd dolt pull` on every release, so that
// variant sends the pull to where the database lives, as the data-behind and
// blunt bodies do. A managed-local one runs the pull, but the pull of no
// release adopts there (ManagedLocalNoAdoptReason), so that variant gives the
// manual route instead (managedLocalAdoptBlock). Under dolt.local-only the
// older release's pull fetches nothing either, so the command carries the
// override LocalOnlyPullCommand does.
func (e *RemoteMigrateGateError) plainAdoptBody() string {
	if e.managedLocal() {
		body := "\n" +
			"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
			"  adopt the remote's migrated database instead.\n" +
			managedLocalAdoptBlock()
		if e.Shared {
			body += "" +
				"  This database is served to co-resident bd clients, so the adopted schema is\n" +
				"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
		}
		return body
	}
	pull := e.OlderReleasePull()
	var body string
	if e.Proxied {
		body = "\n" +
			"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
			"  adopt the remote's migrated database instead, by pulling it with the bd\n" +
			"  release you upgraded from, after saving a copy with it if you want one\n" +
			"  (`<older bd> export --all -o backup.jsonl`). The pull cannot be run from\n" +
			"  here: this workspace is in proxied-server mode, which refuses `bd dolt pull`\n" +
			"  at the front door (proxy.dolt_pull.unsupported). Run it where the database\n" +
			"  lives: on the server host, from a workspace with direct access to that\n" +
			"  database:\n"
	} else {
		body = "\n" +
			"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
			"  adopt the remote's migrated database instead. This clone may have unpushed\n" +
			"  commits or uncommitted changes — this bd could not confirm a fast-forward to\n" +
			"  the remote — so its `bd dolt pull` stops on this same refusal. Pull with the\n" +
			"  bd release you upgraded from, after saving a copy with it if you want one\n"
		if e.RemoteSyncDisabled {
			body += "" +
				"  (`<older bd> export --all -o backup.jsonl`). Remote sync is off for this\n" +
				"  project (dolt.local-only=true), so a plain pull fetches nothing; this one\n" +
				"  syncs for that run only and leaves the setting as it is:\n"
		} else {
			body += "  (`<older bd> export --all -o backup.jsonl`):\n"
		}
	}
	body += "" +
		"        " + pull + "\n" +
		"  That pull merges the migrated database with this clone's own work and\n" +
		"  migrates nothing itself. If it reports conflicts, resolve them with that\n" +
		"  release: `--strategy ours|theirs` on the pull (embedded storage) or\n" +
		"  `bd conflicts resolve` (a server store). " + olderReleaseAfterwards
	if e.Shared {
		body += "" +
			"  This database is served to co-resident bd clients, so the merged schema is\n" +
			"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
	}
	return body +
		"  Without the older release, follow\n" +
		"  " + adoptRecoveryURL + "\n"
}

// olderReleaseAfterwards is what the stops that adopt with the older release's
// pull say comes after it. This bd is the one to use then only when the remote
// is at its schema; a remote a newer release migrated needs that release, and
// the gate does not record which, so the sentence is conditional.
const olderReleaseAfterwards = "" +
	"Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n"

// olderReleaseFastForwardBody is the adopt-fast-forward stop's guidance where
// this bd's pull does not adopt (AdoptsByPull): the remote is not at this bd's
// schema, so the pull's open stops on this same refusal instead of
// fast-forwarding, or the workspace is proxied-server, whose pull does not
// adopt. `bd bootstrap`, which it used to name, never replaces an existing
// database. What adopts the clone is the pull of the release it was upgraded
// from, which has nothing to migrate and so fast-forwards it
// (OlderReleasePull), as the option and directive say
// (olderReleaseFastForwardRoute); on a managed-local proxied-server
// workspace, which runs no release's adopting pull, it is the manual route
// (managedLocalAdoptBlock).
func (e *RemoteMigrateGateError) olderReleaseFastForwardBody() string {
	body := "\n" +
		"  The remote has already been migrated by another clone, and this clone's local\n" +
		"  history is a strict ancestor of the remote's with a clean working set — nothing\n" +
		"  local would be lost by adopting it. "
	if e.managedLocal() {
		body += "Do NOT migrate here.\n" + managedLocalAdoptBlock()
		if e.Shared {
			body += "" +
				"  This database is served to co-resident bd clients, so the adopted schema is\n" +
				"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
		}
		return body
	}
	switch {
	case e.Proxied:
		body += "" +
			"The pull that adopts it cannot be run from\n" +
			"  here: this workspace is in proxied-server mode, which refuses `bd dolt pull`\n" +
			"  at the front door (proxy.dolt_pull.unsupported). Run it where the database\n" +
			"  lives, on the server host, from a workspace with direct access to that\n" +
			"  database, with the bd release you upgraded from:\n"
	case e.RemoteSyncDisabled:
		body += "" +
			"The remote is not at this bd's schema, so\n" +
			"  this bd's `bd dolt pull` stops on this same refusal rather than fast-forward.\n" +
			"  Pull with the bd release you upgraded from. Remote sync is off for this\n" +
			"  project (dolt.local-only=true), so a plain pull fetches nothing; this one\n" +
			"  syncs for that run only and leaves the setting as it is:\n"
	default:
		body += "" +
			"The remote is not at this bd's schema, so\n" +
			"  this bd's `bd dolt pull` stops on this same refusal rather than fast-forward.\n" +
			"  Pull with the bd release you upgraded from:\n"
	}
	body += "" +
		"        " + e.OlderReleasePull() + "\n" +
		"  That pull fast-forwards this clone to the remote's migrated database and\n" +
		"  migrates nothing itself. " + olderReleaseAfterwards
	if e.Shared {
		body += "" +
			"  This database is served to co-resident bd clients, so the adopted schema is\n" +
			"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
	}
	return body +
		"  Without the older release, follow\n" +
		"  " + adoptRecoveryURL + "\n"
}

// OlderReleasePull is the plain adopt stop's adopt command, the pull with the
// bd release this clone used before this one (plainAdoptBody), so that the
// upgrade notice names the same command. Under dolt.local-only it carries the
// override that makes that one pull reach the remote. A proxied-server refusal
// sends the pull to the server host, outside this workspace's settings, so
// there it carries none.
func (e *RemoteMigrateGateError) OlderReleasePull() string {
	if e.RemoteSyncDisabled && !e.Proxied {
		return localOnlyPullOverride + " " + olderReleasePullCommand
	}
	return olderReleasePullCommand
}

// OlderReleaseCommandsGlobal aims the older release's commands named in s, a
// stop's risk or directive, at the global database: its export and its pull
// (OlderReleasePull). A refusal raised under --global refused the global
// database, and --global is a root flag in the older release too, so without
// it those commands act on the project database. The stops that name them
// carry no command for them (an option's commands are ones this bd runs), so
// their text is the only place to aim them.
func OlderReleaseCommandsGlobal(s string) string {
	return olderReleaseGlobal.Replace(s)
}

var olderReleaseGlobal = strings.NewReplacer(
	olderReleasePullCommand+"`", olderReleasePullCommand+" --global`",
	olderReleaseExportCommand+"`", olderReleaseExportCommand+" --global`",
	// The plain adopt directive (AgentDirective) names the same pull in words.
	"The adopt is `bd dolt pull` run", "The adopt is `bd dolt pull --global` run",
)

// bluntAdoptBullet is the blunt body's adopt route. It is `bd dolt pull`
// wherever that adopts (AdoptsByPull, gastownhall/beads#8974): `bd bootstrap`
// never replaces an existing database, so the re-clone it names only works
// after the local database is moved aside, and on a shared server it fails
// with "database exists". With the smart gate opted out this bd's pull cannot
// adopt either, since its open does not route, so that stop names the older
// release's pull, as the plain adopt stop does (OlderReleasePull); pushing
// first is refused there too once the remote holds the migration. Under
// dolt.local-only the bullet names the pull that syncs anyway
// (adoptPullCommands, OlderReleasePull).
func (e *RemoteMigrateGateError) bluntAdoptBullet() string {
	if e.AdoptsByPull() {
		bullet := "" +
			"    • Another machine has already migrated and pushed: adopt its database\n" +
			"      instead of migrating here, by pulling it:\n"
		if e.RemoteSyncDisabled {
			bullet = "" +
				"    • Another machine has already migrated and pushed: adopt its database\n" +
				"      instead of migrating here, by pulling it. Remote sync is off for this\n" +
				"      project (dolt.local-only=true), so a plain pull fetches nothing; this\n" +
				"      one syncs for that run only and leaves the setting as it is:\n"
		}
		bullet += e.adoptPullLines() +
			"      When this clone has no unpushed commits and no uncommitted changes, the\n" +
			"      pull fast-forwards it to the migrated database and nothing local is lost;\n" +
			"      otherwise it stops without merging and says why.\n"
		if e.RefreshSkippedPeer != "" {
			bullet += "" +
				"      This pull did not fetch the remote (see the note below), and running\n" +
				"      it again will not fetch either.\n"
		} else if e.RefreshError != "" {
			bullet += "" +
				"      This pull could not fetch the remote just now (see the note below),\n" +
				"      and it cannot adopt until it can.\n"
		}
		return bullet
	}
	bullet := "" +
		"    • Another machine has already migrated and pushed: adopt its database\n" +
		"      instead of migrating here. With the smart gate off this bd's pull\n" +
		"      cannot adopt it, so pull with the bd release you upgraded from, after\n" +
		"      saving a copy with it if you want one\n"
	if e.RemoteSyncDisabled {
		bullet += "" +
			"      (`<older bd> export --all -o backup.jsonl`). Remote sync is off for\n" +
			"      this project (dolt.local-only=true), so a plain pull fetches nothing;\n" +
			"      this one syncs for that run only and leaves the setting as it is:\n"
	} else {
		bullet += "      (`<older bd> export --all -o backup.jsonl`):\n"
	}
	return bullet +
		"        " + e.OlderReleasePull() + "\n" +
		"      That pull brings this clone the migrated database, merging any work of\n" +
		"      its own, and migrates nothing itself.\n"
}

// proxiedBluntBody is the blunt #4515 body for a proxied-server workspace
// (bd-5hl9dg). The ordinary body's remedies are `bd migrate schema --force`,
// `BD_ALLOW_REMOTE_MIGRATE=1 bd migrate schema`, `bd dolt push`,
// `bd dolt pull` and `bd bootstrap`. The proxied front door lets only the
// first through (cmd/bd/capability_registry.go; the env form lacks --force,
// gastownhall/beads#6656), and bootstrap does not adopt the served database
// from here: it creates a separate local one (bd-0mxde7). So the
// designated-migrator route keeps the forced two-word verb, with the library
// clients to stop around it, and the steps that need direct access to the
// database are sent to where it lives. The env hatch is left out, as
// on the shared-no-remote stop: the front door refuses
// `BD_ALLOW_REMOTE_MIGRATE=1 bd migrate schema` without --force
// (gastownhall/beads#6656), and on any other command it skips the warning
// that names the library clients to stop. The decision and the consent it
// takes are unchanged.
//
// A managed-local workspace (PullRunsHere) runs `bd dolt push` and
// `bd dolt pull` itself, so there the designated migrator pushes from here,
// and the adopt route is the manual one, since the pull does not adopt
// (managedLocalAdoptBlock).
func (e *RemoteMigrateGateError) proxiedBluntBody() string {
	if e.PullRunsHere {
		return "\n" +
			"  This database syncs with a remote. Applying schema migrations on more than\n" +
			"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
			"  merge — the break is silent and unrecoverable.\n" +
			"\n" +
			"  This workspace is in proxied-server mode. Its front door refuses the bare\n" +
			"  `bd migrate`.\n" +
			"\n" +
			"  Choose one:\n" +
			"    • You are the designated migrator (migrate on ONE clone of that remote\n" +
			"      only): stop every library client connected to this proxy's backend,\n" +
			"      then run, once, from this workspace:\n" +
			"        " + SharedConsentCommandForced + "\n" +
			"      Restart those clients once it completes, then publish the migrated\n" +
			"      database:\n" +
			"        bd dolt push\n" +
			"    • Another clone has already migrated: do NOT migrate here.\n" +
			indentLines(managedLocalAdoptBlock(), "    ") +
			"\n" +
			"  Several machines on one remote? Only ONE migrates; every other clone\n" +
			"  adopts its result instead of migrating too.\n"
	}
	return "\n" +
		"  This database syncs with a remote. Applying schema migrations on more than\n" +
		"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
		"  merge — the break is silent and unrecoverable.\n" +
		"\n" +
		"  This workspace is in proxied-server mode. Its front door refuses\n" +
		"  `bd dolt pull`, `bd dolt push` and the bare `bd migrate`, and `bd bootstrap`\n" +
		"  does not adopt the served database from here, so do not use them here.\n" +
		"\n" +
		"  Choose one:\n" +
		"    • You are the designated migrator (migrate on ONE clone of that remote\n" +
		"      only): stop every library client connected to this proxy's backend,\n" +
		"      then run, once, from this workspace:\n" +
		"        " + SharedConsentCommandForced + "\n" +
		"      Restart those clients once it completes, then publish the migrated\n" +
		"      database with `bd dolt push` where the database lives: on the server\n" +
		"      host, from a workspace with direct access to it.\n" +
		"    • Another clone has already migrated: do NOT migrate here. Adopt its\n" +
		"      database where this one lives, on the server host, from a workspace\n" +
		"      with direct access to it.\n" +
		"\n" +
		"  Several machines on one remote? Only ONE migrates; every other clone\n" +
		"  adopts its result instead of migrating too.\n"
}

// EscapeHint returns the escape-hatch string for JSON error output.
func (e *RemoteMigrateGateError) EscapeHint() string {
	if e.Decision == gateDecisionSharedNoRemote {
		// No remote, so there is no designated-migrator coordination to force
		// past: typing the verb IS the consent. A proxied front door refuses
		// the bare verb, though (gastownhall/beads#6656), so there the hint is
		// the one it lets through.
		if e.Proxied {
			return SharedConsentCommandForced
		}
		return SharedConsentCommand
	}
	// The forced two-word verb on every topology (gastownhall/beads#8975): the
	// proxied front door refuses the bare `bd migrate` on every arm
	// (bd-5hl9dg), and `bd migrate schema --force` is the one forced form that
	// server, embedded and proxied-server mode all accept.
	return SharedConsentCommandForced
}

// AgentDirective is the non-runnable instruction surfaced to agents in place of
// a ready-to-run migrate command. Migrating a shared remote is a coordination
// decision — only ONE clone may migrate, and a second clone migrating
// independently forks the schema unrecoverably (#4259) — so bd deliberately does
// NOT hand an agent an auto-runnable "fix". The agent should surface the options
// to the operator and let them choose, per the AgentDiagnostic contract ("Go
// observes and reports, the agent decides and acts").
func (e *RemoteMigrateGateError) AgentDirective() string {
	// #6575: the data-behind stop is the one refusal in this type with a
	// single, safe, non-destructive, auto-runnable remedy — pulling commits
	// this clone is already behind on takes nothing away and needs no
	// cross-clone coordination. Saying so is the point: the default directive
	// below sends the agent to remote_migrate_gate.options, and if those
	// options were the blunt migrate-or-adopt pair the agent would surface
	// the migration this stop exists to prevent (whose follow-up push is
	// rejected non-fast-forward anyway) and a bootstrap that no-ops.
	if e.IsDataBehind() {
		d := "Pull, do NOT migrate: this clone is level with the remote on schema but is missing commits the remote " +
			"has, so the pending migration would land on a history without them and can wedge every later " +
			"`" + DataBehindRemedyCommand + "` (#6575, #6368). The remedy is `" + e.DataBehindPull() + "`, which is in " +
			"remote_migrate_gate.options as the single option."
		if e.RemoteSyncDisabled {
			d += " Remote sync is off for this project (dolt.local-only=true), so a plain pull fetches nothing; the " +
				"prefix syncs that one pull and leaves the setting as it is."
		}
		if e.DataDiverged {
			d += " This clone also has commits of its own, so that pull MERGES rather than fast-forwards and may " +
				"report conflicts to resolve before it completes — surface a conflict outcome to the operator " +
				"rather than forcing past it."
		} else {
			d += " This clone has no commits of its own, so that pull is a pure fast-forward and discards nothing."
		}
		if e.managedLocal() {
			d += " This workspace is in proxied-server mode, and that pull runs here: its open allows this stop and " +
				"migrates nothing."
		} else if e.Proxied {
			d += " This workspace is in proxied-server mode, where `" + DataBehindRemedyCommand + "` is refused at the " +
				"front door (proxy.dolt_pull.unsupported) — do NOT attempt it here. The pull has to be run where the " +
				"database lives (the server host, from a workspace with direct access to it); surface that to the " +
				"operator rather than retrying locally."
		}
		if e.Shared {
			d += " After the pull the migration still needs the operator's explicit consent (" + SharedConsentCommandForced +
				" — this store is remote-backed, so the bare verb does not unlock it; see SharedConsentCommandForced): " +
				"this database is shared with co-resident bd clients and migrating promotes the schema for all of " +
				"them at once (#5920). Do NOT auto-run it, and do NOT run it before the pull has completed."
			if e.Proxied {
				// gastownhall/beads#6656: on this topology the consent step
				// also changes the schema underneath the library clients the
				// proxy does not track, and only the operator can stop them.
				d += " On this proxied workspace the operator also has to stop every library client connected to " +
					"the proxy's backend before it and restart them after: the proxy does not track them, and the " +
					"migration changes the schema underneath them."
			}
		} else {
			d += " After the pull, re-running the original command migrates on its own; nothing else is needed."
		}
		return d
	}
	switch e.Decision {
	case gateDecisionAdopt:
		// No command this bd runs adopts this clone (Options), so the route
		// is said here: the older release's pull, as the stop's text says.
		d := "Adopt, do NOT migrate: the remote is already migrated, so migrating here would fork it (#4259). "
		if e.managedLocal() {
			// No release's pull adopts here, so the older-release tail below
			// does not apply: the route is the manual one.
			d += strings.ToUpper(managedLocalAdoptRisk()[:1]) + managedLocalAdoptRisk()[1:] + ". That is why the adopt " +
				"option in remote_migrate_gate.options carries no command. It is an operator decision: surface it to the " +
				"operator rather than running anything yourself"
			if e.Shared {
				d += "; on this shared server the adopted schema is promoted for every co-resident client, and clients " +
					"still on an older bd will refuse the database until upgraded (#5920)"
			}
			return d + "."
		}
		if e.Proxied {
			d += "No command this workspace runs adopts this clone: it is in proxied-server mode, which refuses `bd dolt pull` " +
				"(proxy.dolt_pull.unsupported), and `bd bootstrap` run here clones a separate local database. The adopt is " +
				"`bd dolt pull` run on the server host, from a workspace with direct access to the database, with the bd " +
				"release this clone was upgraded from"
		} else {
			d += "No command this bd runs adopts this clone: it may have unpushed commits or uncommitted changes (this bd could not confirm a fast-forward), so this bd's " +
				"`bd dolt pull` stops on this refusal, and `bd bootstrap` never replaces an existing database. The adopt is " +
				"`bd dolt pull` run with the bd release this clone was upgraded from"
			if e.RemoteSyncDisabled {
				d += " (as `" + e.OlderReleasePull() + "`: this project sets dolt.local-only, so a plain pull fetches nothing)"
			}
		}
		d += ", which merges the migrated database with this clone's own work and can stop on conflicts to resolve; the " +
			"older release refuses the database afterwards. That is why the adopt option in remote_migrate_gate.options " +
			"carries no command. It is an operator decision: surface it to the operator rather than running anything yourself"
		if e.Shared {
			d += "; on this shared server the merged schema is promoted for every co-resident client, and clients still on " +
				"an older bd will refuse the database until upgraded (#5920)"
		}
		return d + "."
	case gateDecisionAdoptFastForward:
		if e.AdoptsByPull() {
			d := "Adopt, do NOT migrate: the remote is already migrated, and this clone's local history is a strict " +
				"ancestor of the remote's with a clean working set, so adopting is loss-free (no unpushed commits, no " +
				"uncommitted changes discarded). The adopt is `bd dolt pull` (remote_migrate_gate.options): it fast-forwards " +
				"this clone to the remote's migrated database and migrates nothing here. Surface it to the operator rather " +
				"than auto-running it"
			if e.Shared {
				d += ": on this shared server the adopted schema is promoted for every co-resident client, and clients " +
					"still on an older bd will refuse the database until upgraded (#5920)"
			}
			d += "."
			if e.RemoteSyncDisabled {
				d += " Remote sync is off for this project (dolt.local-only=true), so a plain pull fetches nothing: the " +
					"option's command is `" + LocalOnlyPullCommand + "`, which syncs that one pull and leaves the setting " +
					"as it is."
			}
			return d
		}
		// Where this bd's pull does not adopt, nothing this bd runs does
		// (Options), so the route is said here.
		return "Adopt, do NOT migrate: the remote is already migrated, and this clone's local history is a strict " +
			"ancestor of the remote's with a clean working set, so adopting is loss-free (no unpushed commits, no " +
			"uncommitted changes discarded). " + strings.ToUpper(e.olderReleaseFastForwardRoute()[:1]) +
			e.olderReleaseFastForwardRoute()[1:] + ". That is why the adopt-fast-forward option in " +
			"remote_migrate_gate.options carries no command. Surface it to the operator rather than running anything yourself."
	case gateDecisionForkSkew:
		return "Do NOT migrate: this clone and the remote already applied different content for migration(s) " +
			FormatMigrationVersions(e.SkewVersions) + " — the schema has forked (#4259) and migrating cannot un-fork it. " +
			"Resolving requires picking a canonical clone and re-bootstrapping the others, discarding their unpushed " +
			"work — a data-loss decision. Surface remote_migrate_gate.options to the operator; do NOT auto-run anything."
	case gateDecisionSharedNoRemote:
		return "Coordination decision required: this database is shared with co-resident bd clients, and migrating " +
			"promotes the schema for all of them at once — every client still on an older bd refuses the database " +
			"until it is upgraded (#5920). Other clients' binary versions are not observable from this process, so " +
			"do NOT auto-run the migration: surface remote_migrate_gate.options to the operator and let them confirm " +
			"the fleet is upgraded first. Until the migration, writes are refused, and so are reads that need a " +
			"column the pending migrations add (coming from bd 1.3.x, every read, export and backup included), so do not count on reads meanwhile."
	default:
		return "Coordination decision required: only ONE clone may migrate a shared remote; " +
			"a second clone migrating independently forks the schema unrecoverably (#4259). " +
			"Do NOT auto-run a migration — surface remote_migrate_gate.options to the operator and let them choose."
	}
}

// GateOption is one conditional remediation path for the remote-migrate gate
// (and the migration-consent gate, MigrateConsentError.Options).
// It is intentionally conditional (When) and carries its Risk, so an agent
// cannot treat any single command as the unconditional fix.
type GateOption struct {
	ID       string   `json:"id"`
	When     string   `json:"when"`
	Commands []string `json:"commands"`
	Risk     string   `json:"risk"`
}

// Options returns the two mutually-exclusive remediation paths — migrate (as the
// single designated migrator) or adopt (re-clone the already-migrated DB) — each
// gated on its precondition and annotated with its risk. The migrate command is
// present but reachable only through its "single designated migrator" condition,
// never as a top-level hint.
func (e *RemoteMigrateGateError) Options() []GateOption {
	// On a shared store every remedy below lands on the database the whole
	// server is serving, so each one's risk gains a consequence that has
	// nothing to do with local data (gastownhall/beads#5920). Adopting is the
	// case that reads most wrong without it: its risk is otherwise annotated
	// purely in terms of what this machine loses.
	sharedRisk := ""
	if e.Shared {
		sharedRisk = "; on this shared server it also promotes the schema for every co-resident client, and clients still on an older bd will refuse the database until upgraded"
	}
	// The adopt option for a clone that no pull this bd runs adopts: the plain
	// adopt stop (a clone with work of its own) and the blunt stop with the
	// smart gate opted out. The `bd bootstrap` it used to run never replaces an
	// existing database, and the pull that does adopt is the older release's
	// (OlderReleasePull), a binary this process cannot name. So the option
	// carries no command, and its risk says the route, as the proxied adopt
	// option already does. The proxied blunt option keeps its own risk text.
	reCloneRisk := "re-clones and replaces the local database; push or export unpushed work first or it is lost" + sharedRisk
	adopt := GateOption{
		ID:       "adopt",
		When:     "another machine has already migrated and pushed",
		Commands: []string{},
		Risk:     e.olderReleaseAdoptRisk() + sharedRisk,
	}
	// #6575: exactly ONE option, and it is the pull. The blunt pair below is
	// actively wrong in this state — its forced migrate is the bug, its
	// `bd dolt push` is rejected non-fast-forward while the clone is still
	// behind, and `bd bootstrap` no-ops against an existing workspace — so
	// offering them here would hand an agent two dead ends and no exit.
	// Unlike every other option in this type it carries no precondition the
	// operator has to confirm: pulling commits this clone is already behind on
	// is not a coordination decision.
	if e.IsDataBehind() {
		risk := "none — a pure fast-forward; this clone has no commits of its own, so nothing local is merged or discarded"
		when := "always, for this stop: this clone is behind the remote and must pull before it may migrate"
		if e.DataDiverged {
			risk = "this clone also has commits of its own, so the pull MERGES; it can report conflicts that must be resolved before it completes (" + e.DataBehindPull() + " --strategy ours|theirs on embedded storage, bd conflicts resolve on a server store). Nothing is discarded without that resolution"
		}
		// Under dolt.local-only the command carries the override
		// (DataBehindPull), and the risk says so as the adopt options do.
		risk += e.adoptPullRisk()
		id := "pull-first"
		if e.PullRefusedHere() {
			// An option an agent can read as runnable-here is the harm on this
			// topology: the proxied front door refuses the command. Say WHERE
			// in both the id and the precondition, so neither a Commands-only
			// reader nor an id-only reader is misled.
			id = "pull-first-on-server-host"
			when = "always, for this stop, but NOT from this workspace: it is in proxied-server mode, where " +
				DataBehindRemedyCommand + " is refused (proxy.dolt_pull.unsupported). Run it on the machine that " +
				"hosts this database, from a workspace with direct access to it, then retry here"
			risk += "; running it from this proxied workspace fails with proxy.dolt_pull.unsupported and changes nothing"
		}
		pull := GateOption{
			ID:       id,
			When:     when,
			Commands: []string{e.DataBehindPull()},
			Risk:     risk,
		}
		if e.Shared {
			// The pull itself is still safe; what the shared store changes is
			// what happens AFTER it, so the consent step becomes a second
			// option rather than a footnote on the first (#5920). It carries
			// the FORCED verb because this stop is always remote-backed and
			// the bare verb's consent is read only on the no-remote arm — an
			// option whose command cannot succeed in the state that printed it
			// is worse than no option (see SharedConsentCommandForced).
			consentWhen := "the pull above has completed AND every co-resident bd client of this server is upgraded to this binary (confirmed with the operator)"
			consentRisk := "co-resident clients still on an older bd will refuse this database until upgraded; running it before the pull completes is the wedge this stop prevents. Its --force consents to migrating a remote-backed shared store (the bare verb's consent is read only with no remote configured); it does not make migrating while behind safe"
			if e.Proxied {
				// Unlike the pull, this command is NOT refused here: the
				// capability registry refuses the two-word "migrate schema"
				// path only without --force (gastownhall/beads#6656), so this
				// forced form gets through and the provider open applies the
				// migration under its consent. The precondition is therefore
				// temporal, not locational — and it is the only thing between
				// an agent on this topology and the wedge, because forced
				// consent is honored before this stop is routed at all.
				if e.PullRunsHere {
					consentWhen += ". Like the pull, this one is runnable from this proxied workspace — the front door refuses the bare `bd migrate`, not this two-word path — so the pull-first half of this precondition is load-bearing here, not a formality"
					consentRisk += ". Running it from this proxied workspace does NOT fail closed: the consent is honored before this stop is routed, and the provider open applies the migration"
				} else {
					consentWhen += ". Unlike the pull this one IS runnable from this proxied workspace — the front door refuses the bare `bd migrate`, not this two-word path — so the pull-first half of this precondition is load-bearing here, not a formality"
					consentRisk += ". Running it from this proxied workspace does NOT fail closed the way the pull does: the consent is honored before this stop is routed, and the provider open applies the migration"
				}
				// gastownhall/beads#6656: the precondition the front door's
				// refusal of the bare verb states, carried onto the forced
				// verb this option hands out directly.
				consentWhen += ", AND every library client connected to this proxy's backend is stopped first and restarted after it completes (the proxy does not track them)"
				consentRisk += "; library clients left running have the schema changed underneath them"
			}
			return []GateOption{pull, {
				ID:       "migrate-shared-after-pulling",
				When:     consentWhen,
				Commands: []string{SharedConsentCommandForced},
				Risk:     consentRisk,
			}}
		}
		return []GateOption{pull}
	}
	switch e.Decision {
	case gateDecisionAdopt:
		// Remote is confirmed ahead: migrate is not a valid path, only adopt.
		adopt.When = "the remote is already migrated (confirmed by the gate) — adopt it"
		return []GateOption{adopt}
	case gateDecisionAdoptFastForward:
		// Remote is confirmed ahead AND this clone is a strict ancestor with a
		// clean working set: adopting is loss-free, unlike the plain-adopt case.
		// "Risk: none" is a statement about LOCAL data, and it stays true —
		// but on a shared store it is not the whole risk, and an agent reading
		// only this field would treat the adopt as free.
		ffRisk := "none — this clone's local history is a strict ancestor of the remote's, so nothing local is discarded"
		if e.Shared {
			ffRisk = "nothing local is discarded (this clone's history is a strict ancestor of the remote's), but on this shared server the adopted schema is promoted for every co-resident client, and clients still on an older bd will refuse the database until upgraded"
		}
		// Where this bd's pull does not adopt (the remote is not at this bd's
		// schema), nothing this bd runs does: `bd bootstrap` never replaces an
		// existing database, and the pull that fast-forwards the clone is the
		// older release's, a binary this process cannot name. So the option
		// carries no command, and its risk says the route.
		ffCommands := []string{}
		if e.AdoptsByPull() {
			ffCommands = e.adoptPullCommands() // gastownhall/beads#8974; see AdoptsByPull
			ffRisk += e.adoptPullRisk()
		} else {
			ffRisk += "; " + e.olderReleaseFastForwardRoute()
		}
		return []GateOption{{
			ID:       "adopt-fast-forward",
			When:     "the remote is already migrated and this clone can fast-forward to it losslessly (no unpushed commits, clean working set)",
			Commands: ffCommands,
			Risk:     ffRisk,
		}}
	case gateDecisionForkSkew:
		// Already forked: neither migrate nor a plain adopt is unconditionally
		// safe; the operator must choose a canonical clone first.
		return []GateOption{{
			ID:       "reconcile-fork",
			When:     "the schema has already forked (different content for migration(s) " + FormatMigrationVersions(e.SkewVersions) + "); choose ONE clone as canonical",
			Commands: []string{"bd export --all -o backup.jsonl", "bd bootstrap"},
			Risk:     "re-bootstrapping the non-canonical clones discards their unpushed work; export it first",
		}}
	case gateDecisionSharedNoRemote:
		// No remote means no adopt path — the database is the single copy every
		// client shares. The only question is whether the fleet is ready.
		migrate := GateOption{
			ID:       "migrate-shared",
			When:     "every co-resident bd client of this server is upgraded to this binary (confirmed with the operator), run from a workspace already set up against this server",
			Commands: []string{SharedConsentCommand},
			Risk:     "co-resident clients still on an older bd will refuse this database until upgraded",
		}
		if e.Proxied {
			// The front door refuses the bare verb here (gastownhall/beads#6656),
			// and what it guards against becomes the option's precondition.
			migrate.When += ", AND every library client connected to this proxy's backend is stopped first and restarted after it completes (the proxy does not track them)"
			migrate.Commands = []string{SharedConsentCommandForced}
			migrate.Risk += "; library clients left running have the schema changed underneath them. The bare " +
				SharedConsentCommand + " is refused in proxied-server mode (proxy.migrate.unsupported)"
		}
		return []GateOption{migrate}
	default:
		if e.Proxied {
			return e.proxiedBluntOptions(reCloneRisk)
		}
		if e.AdoptsByPull() {
			// gastownhall/beads#8974: the pull is what adopts an existing
			// clone; see bluntAdoptBullet.
			adopt = GateOption{
				ID:       "adopt",
				When:     "another machine has already migrated and pushed",
				Commands: e.adoptPullCommands(),
				Risk:     "none when this clone has no unpushed commits and no uncommitted changes: the pull fast-forwards it to the migrated database; otherwise the pull stops without merging and names the refusal that applies" + sharedRisk + e.adoptPullRisk(),
			}
		}
		return []GateOption{
			{
				ID:       "migrate",
				When:     "you are the single designated migrator (only ONE machine, confirmed with the operator) and no other clone has migrated yet",
				Commands: []string{SharedConsentCommandForced, "bd dolt push"},
				Risk:     "if another clone also migrates independently, the schema forks unrecoverably (#4259)",
			},
			adopt,
		}
	}
}

// olderReleaseAdoptRisk is the adopt option's risk where no pull this bd runs
// adopts (Options): the plain adopt stop, and the blunt stop with the smart
// gate opted out. It names the route the stop's text names, the older
// release's pull (OlderReleasePull), which the option cannot carry as a
// command: an option's commands are ones this bd can run.
func (e *RemoteMigrateGateError) olderReleaseAdoptRisk() string {
	const saveCopy = "after saving a copy with it (`<older bd> export --all -o backup.jsonl`)"
	if e.managedLocal() {
		// No release's pull adopts on a managed-local proxied workspace.
		return managedLocalAdoptRisk()
	}
	if e.Proxied {
		return "no command this workspace runs adopts this clone: it is in proxied-server mode, which refuses `bd dolt pull` " +
			"(proxy.dolt_pull.unsupported), and `bd bootstrap` run here clones a separate local database. Adopt it on the server " +
			"host, from a workspace with direct access to the database, with the bd release this clone was upgraded from, " +
			saveCopy + ": `<older bd> dolt pull` merges the migrated database with this clone's own work and can stop on " +
			"conflicts to resolve. The older release refuses the database once it holds the newer schema"
	}
	why, work := "it may have unpushed commits or uncommitted changes (this bd could not confirm a fast-forward)", "this clone's own work"
	if e.IsBluntStop() {
		why, work = "the smart gate is off ("+SmartGateEnv+"=0)", "any work of this clone's own"
	}
	return "no command this bd runs adopts this clone: " + why + ", so this bd's `bd dolt pull` stops on this same " +
		"refusal, and `bd bootstrap` never replaces an existing database. Adopt it with the bd release this clone was " +
		"upgraded from, " + saveCopy + ": `" + e.OlderReleasePull() + "` merges the migrated database with " + work +
		" and can stop on conflicts to resolve. The older release refuses the database once it holds the newer schema" +
		e.olderReleasePullRisk()
}

// olderReleaseFastForwardRoute is the adopt-fast-forward option's route where
// this bd's pull does not adopt: the remote is not at this bd's schema
// (PullFastForwards), so the pull that fast-forwards the clone is the one the
// release it was upgraded from runs, which has nothing to migrate.
func (e *RemoteMigrateGateError) olderReleaseFastForwardRoute() string {
	if e.managedLocal() {
		return managedLocalAdoptRisk()
	}
	if e.Proxied {
		return "no command this workspace runs adopts it: it is in proxied-server mode, which refuses `bd dolt pull` " +
			"(proxy.dolt_pull.unsupported), and `bd bootstrap` run here clones a separate local database. Adopt it on the " +
			"server host, from a workspace with direct access to the database, with the bd release this clone was upgraded " +
			"from: `<older bd> dolt pull` fast-forwards it to the remote"
	}
	return "no command this bd runs adopts it: the remote is not at this bd's schema, so this bd's `bd dolt pull` stops " +
		"on this same refusal, and `bd bootstrap` never replaces an existing database. Adopt it with the bd release this " +
		"clone was upgraded from: `" + e.OlderReleasePull() + "` fast-forwards it to the remote, and the older release " +
		"refuses the database afterwards" + e.olderReleasePullRisk()
}

// olderReleasePullRisk is what the older release's pull adds to a risk under
// dolt.local-only: the BD_DOLT_LOCAL_ONLY=false prefix OlderReleasePull
// carries makes that one pull reach the remote, leaving the setting as it is.
func (e *RemoteMigrateGateError) olderReleasePullRisk() string {
	if !e.RemoteSyncDisabled || e.Proxied {
		return ""
	}
	return "; this project sets dolt.local-only, and the " + localOnlyPullOverride + " prefix makes that one pull reach the remote anyway, leaving the setting as it is"
}

// proxiedBluntOptions is the blunt stop's migrate-or-adopt pair for a
// proxied-server workspace (bd-5hl9dg), the JSON twin of proxiedBluntBody.
// The ordinary pair hands out `bd dolt push`, which that front door refuses
// (proxy.dolt_push.unsupported), and `bd bootstrap`, which does not adopt the
// served database from there; its forced migrate does run there, but only
// with the proxy's library clients stopped around it. Each option keeps its
// precondition and risk; what moves is the one command the workspace can
// run, and where the rest of the work happens. The adopt path carries no
// command because nothing run from this workspace adopts: its id and
// precondition say where to do it.
//
// A managed-local workspace (PullRunsHere) runs `bd dolt push`, so there the
// migrate option carries the push after the forced migrate, and the adopt
// option, still without a command, names the manual route in its risk.
func (e *RemoteMigrateGateError) proxiedBluntOptions(adoptRisk string) []GateOption {
	if e.PullRunsHere {
		return []GateOption{
			{
				ID: "migrate",
				When: "you are the single designated migrator (migrate on ONE clone of that remote only, confirmed with the operator) and no other clone has migrated yet, " +
					"AND every library client connected to this proxy's backend is stopped first and restarted after the migration completes (the proxy does not track them). " +
					"Then publish the migrated database with `bd dolt push`",
				Commands: []string{SharedConsentCommandForced, "bd dolt push"},
				Risk: "if another clone also migrates independently, the schema forks unrecoverably (#4259); library clients left running have the schema changed underneath them. " +
					"The bare `bd migrate` is refused in proxied-server mode (proxy.migrate.unsupported)",
			},
			{
				ID:       "adopt",
				When:     "another clone has already migrated and pushed: do NOT migrate here",
				Commands: []string{},
				Risk:     managedLocalAdoptRisk(),
			},
		}
	}
	return []GateOption{
		{
			ID: "migrate",
			When: "you are the single designated migrator (migrate on ONE clone of that remote only, confirmed with the operator) and no other clone has migrated yet, " +
				"AND every library client connected to this proxy's backend is stopped first and restarted after it completes (the proxy does not track them). " +
				"Then publish the migrated database with `bd dolt push` on the server host, from a workspace with direct access to the database: " +
				"this proxied-server workspace refuses it (proxy.dolt_push.unsupported)",
			Commands: []string{SharedConsentCommandForced},
			Risk: "if another clone also migrates independently, the schema forks unrecoverably (#4259); library clients left running have the schema changed underneath them. " +
				"The bare `bd migrate` is refused in proxied-server mode (proxy.migrate.unsupported)",
		},
		{
			ID: "adopt-on-server-host",
			When: "another clone has already migrated and pushed: do NOT migrate here. Adopt its database on the server host, from a workspace with direct access to the database — " +
				"`bd bootstrap` does not adopt the served database from this proxied-server workspace",
			Commands: []string{},
			Risk:     adoptRisk,
		},
	}
}

// IsRemoteMigrateGateError reports whether err (or any error it wraps) is a
// *RemoteMigrateGateError.
func IsRemoteMigrateGateError(err error) bool {
	var e *RemoteMigrateGateError
	return errors.As(err, &e)
}

// CheckRemoteMigrateGate refuses to auto-apply pending schema migrations when the
// database already has a recorded schema version, has pending migrations, and has
// a remote configured — unless the designated-migrator escape hatch is set. It
// returns nil (allow) for a fresh database, an already-current database, or one
// with no remote. Call it before MigrateUp/MigrateUpWithLock on every read/write
// store open. Embedded mode uses this form: its dolt_remotes table already
// reflects remotes persisted in .dolt/config on a fresh open.
func CheckRemoteMigrateGate(ctx context.Context, db DBConn) error {
	return checkRemoteMigrateGate(ctx, db, "", nil, nil, false)
}

// CheckRemoteMigrateGateWithAdopt is CheckRemoteMigrateGate plus the injected
// fast-forward ancestry callbacks (mybd-ae1i piece 2): when the remote is
// ahead with no skew, adopt additionally lets the smart router check whether
// this clone can adopt losslessly (smartAdoptFastForward) instead of only
// ever directing a destructive re-clone. adopt may be nil — the router then
// behaves exactly as CheckRemoteMigrateGate. Embedded mode uses this form
// alongside CheckRemoteMigrateGate's no-remote-name default.
func CheckRemoteMigrateGateWithAdopt(ctx context.Context, db DBConn, adopt *FastForwardAdopter) error {
	return checkRemoteMigrateGate(ctx, db, "", nil, adopt, false)
}

// CheckRemoteMigrateGateForRemoteWithRemoteCheckAndAdopt is
// CheckRemoteMigrateGateWithAdopt plus an explicit sync remote name for the
// smart gate's cached remote-ref read and an on-disk fallback remote probe.
//
// The remote name only chooses which remote-tracking ref the opt-in smart
// router compares against; the blunt gate still trips when any Dolt remote
// exists. extraHasRemote covers the window where dolt_remotes reads empty
// even though a remote is configured: a freshly (auto-)started dolt
// sql-server re-registers CLI remotes from .dolt/config only later, during the
// post-open sync (GH#2315), so an SQL-only check would see no remote on the
// first write open after an upgrade. It is consulted only when the database
// has a pending migration AND the SQL table shows no remote, so the
// (subprocess-backed) filesystem probe stays off the common open path; a nil
// extraHasRemote disables the fallback.
//
// This is the non-shared form of what server mode now calls through
// CheckSharedStoreMigrateGate, and it is what internal/storage/dolt's
// smart-gate tests exercise to pin the embedded-semantics routing that the
// shared form deliberately narrows. Two thinner wrappers of the same shape
// were deleted with the swap to the shared gate: they had no callers left.
func CheckRemoteMigrateGateForRemoteWithRemoteCheckAndAdopt(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter) error {
	return checkRemoteMigrateGate(ctx, db, remoteName, extraHasRemote, adopt, false)
}

// CheckSharedStoreMigrateGate is the gate for a database that is served to
// co-resident bd clients — an internal/storage/dolt sql-server store, or the
// proxied/`bd serve` unit-of-work provider. It adds two refusals on top of the
// remote-backed #4259 flow (gastownhall/beads#5920):
//
//   - With NO remote, where the ordinary gate allows a silent in-place
//     migration, it refuses unless the operator consented (the migrate verb,
//     --force, or AllowRemoteMigrateEnv). Promoting the schema cursor on a
//     shared server locks out every co-resident client still on an older bd.
//   - With a remote, it suppresses the smart gate's two auto-EXECUTE arms
//     (first-mover auto-migrate and auto-fast-forward). Both were written for
//     a clone this process owns; on a shared server neither can observe the
//     other clients, and the first-mover arm firing is exactly the #5920
//     mechanism. The refusal directives are unchanged.
//
// A fresh database (current == 0) still migrates: creating a database is
// consent for its schema.
func CheckSharedStoreMigrateGate(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter) error {
	return checkRemoteMigrateGateMode(ctx, db, remoteName, extraHasRemote, adopt, true, frontDirect)
}

// CheckProxiedSharedStoreMigrateGate is CheckSharedStoreMigrateGate for a
// proxied-server-mode open. The decisions are identical; only the warning the
// gate prints itself, once forced consent lets a remote-backed migration
// through, is worded for that front door (bd-5hl9dg): it refuses the
// `bd dolt push` the warning would otherwise prescribe, and the only forced
// verb it lets through is `bd migrate schema --force`. A refusal still leaves
// the gate unmarked; the provider sets RemoteMigrateGateError.Proxied.
func CheckProxiedSharedStoreMigrateGate(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter) error {
	return checkRemoteMigrateGateMode(ctx, db, remoteName, extraHasRemote, adopt, true, frontProxied)
}

// CheckManagedLocalSharedStoreMigrateGate is CheckProxiedSharedStoreMigrateGate
// for a managed-local proxied-server workspace, which runs `bd dolt push`
// itself (RemoteMigrateGateError.PullRunsHere). The decisions are identical;
// only the warning forced consent prints names the push as runnable here.
func CheckManagedLocalSharedStoreMigrateGate(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter) error {
	return checkRemoteMigrateGateMode(ctx, db, remoteName, extraHasRemote, adopt, true, frontProxiedPushRunsHere)
}

// gateFront is the front door of the workspace whose open runs the gate, as
// far as the warning forced consent prints depends on it.
type gateFront int

const (
	// frontDirect: embedded, server mode, or `bd serve`'s provider.
	frontDirect gateFront = iota
	// frontProxied: a proxied-server workspace whose front door refuses
	// `bd dolt push` (external, team-server).
	frontProxied
	// frontProxiedPushRunsHere: a managed-local proxied-server workspace,
	// which runs `bd dolt push` itself.
	frontProxiedPushRunsHere
)

func checkRemoteMigrateGate(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter, shared bool) error {
	return checkRemoteMigrateGateMode(ctx, db, remoteName, extraHasRemote, adopt, shared, frontDirect)
}

func checkRemoteMigrateGateMode(ctx context.Context, db DBConn, remoteName string, extraHasRemote func() bool, adopt *FastForwardAdopter, shared bool, front gateFront) error {
	// CurrentVersion treats a missing schema_migrations table as version 0, so a
	// brand-new database falls through the current==0 check below — nothing to fork.
	current, err := CurrentVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("remote-migrate gate: read current version: %w", err)
	}
	if current == 0 {
		return nil // fresh database — nothing to fork
	}

	pending, err := PendingVersions(ctx, db)
	if err != nil {
		return fmt.Errorf("remote-migrate gate: read pending versions: %w", err)
	}
	if len(pending) == 0 {
		return nil // already current — nothing to migrate
	}

	hasRemote, err := anyDoltRemoteConfigured(ctx, db)
	if err != nil {
		return fmt.Errorf("remote-migrate gate: read remotes: %w", err)
	}
	// dolt_remotes can read empty even when a remote is configured: a freshly
	// (auto-)started server has not yet synced CLI remotes from .dolt/config
	// (GH#2315). Consult the caller's on-disk probe before allowing migration.
	if !hasRemote && extraHasRemote != nil {
		hasRemote = extraHasRemote()
	}
	if !hasRemote {
		if !shared {
			return nil // no remote — no cross-clone fork risk
		}
		// A shared store has co-resident clients whether or not it has a
		// remote, and migrating promotes the schema cursor for all of them at
		// once (gastownhall/beads#5920).
		return sharedNoRemoteGate(current, len(pending))
	}

	consent := forceOrEnvConsent()
	if consent.allowed {
		fmt.Fprint(os.Stderr, remoteBackedConsentWarning(len(pending), consent, front))
		return nil
	}
	unrecognizedEnv := consent.unrecognizedEnv

	latest := LatestVersion()

	// Smart gate (#4516): on by default, BD_SMART_GATE=0 opts out. Once the
	// blunt gate would fire and the designated-migrator escape hatch is not
	// set, consult the remote's cached schema state and auto-resolve the one
	// provably-safe case (first-mover migrate). The undetermined/below-floor
	// verdicts fall through to the blunt #4515 block below, so opting out of
	// smart mode (or an unreadable remote ref) is always at least as safe as
	// before.
	//
	// fallbackReason/unrecognizedSmartGateEnv record WHY, for the blunt block
	// below: an operator hitting it otherwise cannot tell "couldn't read the
	// remote's cached state" apart from "below the convergence floor" apart
	// from "opted out" apart from "unparseable BD_SMART_GATE value" — every
	// path used to produce the byte-identical #4515 text (gastownhall/beads#4551
	// follow-up).
	fallbackReason := ""
	unrecognizedSmartGateEnv := ""
	// dataDiverged records which shape of the #6575 data-behind stop fired, so
	// the guidance names the pull the operator will actually get (a merge, not
	// a fast-forward). Meaningless unless fallbackReason is data-behind.
	dataDiverged := false
	// refreshErr is why the pull's own open could not refresh the cached ref
	// (gastownhall/beads#8974); every refusal below carries it, and
	// refreshSkippedPeer, the peer whose fetch it skipped, with it.
	refreshErr := ""
	refreshSkippedPeer := ""
	if SmartGateEnabled() {
		// `bd dolt pull`'s own open refreshes the ref it is about to read
		// (gastownhall/beads#8974); every other open reads it as cached.
		refreshErr = refreshCachedRemoteRef(ctx, db, remoteName, adopt)
		refreshSkippedPeer = adopt.skippedPeer()
		decision, skew, ref, atLatest := routeSmartGate(ctx, db, current, latest, remoteName, adopt)
		switch decision {
		case smartAutoMigrate:
			// The safe-first-mover argument is about clones, not clients: it
			// proves nothing about the co-resident bd processes attached to
			// this same server, and auto-executing it here IS the #5920
			// mechanism. Fall through to the blunt stop, naming why.
			if shared {
				fallbackReason = fallbackReasonSharedStore
				break
			}
			smartGateAllowMigrate(len(pending), current)
			return nil
		case smartAdopt:
			return &RemoteMigrateGateError{
				CurrentVersion:  current,
				LatestVersion:   latest,
				Pending:         len(pending),
				UnrecognizedEnv: unrecognizedEnv,
				RefreshError:    refreshErr,
				Shared:          shared,
				Decision:        gateDecisionAdopt,

				RemoteSyncDisabled: remoteSyncDisabled,
				RefreshSkippedPeer: refreshSkippedPeer,
			}
		case smartAdoptFastForward:
			// mybd-ae1i piece 3 (+ follow-up fix): turn a detected
			// smartAdoptFastForward verdict into action, but ONLY when the
			// fast-forward would land exactly at this binary's latest
			// migration (atLatest). Landing short of latest would leave
			// MigrateUp to apply the remainder unconditionally in place
			// right after, with no gate re-evaluation — reintroducing the
			// #4259 fork risk this gate exists to prevent. Landing past
			// latest would mean a newer binary already migrated the remote
			// further than this one understands (#4135/#4137 class).
			// Suppressed on a shared store for the same reason as the
			// first-mover arm above: the fast-forward is a WRITE that promotes
			// the schema for every co-resident client. The adopt-ff refusal
			// directive below is still accurate and still offered.
			//
			// Except on `bd dolt pull`'s own open (gastownhall/beads#8974):
			// taking the remote's history is what the operator asked for, so
			// promoting the schema the remote already carries is the consent
			// this arm otherwise lacks on a shared store. Every other
			// precondition below is unchanged, and the refusal it degrades to
			// is unchanged too.
			if (!shared || explicitPull(adopt)) && atLatest && canAutoFastForward(adopt) {
				// attemptFastForward re-verifies the ancestry/clean/
				// remoteMax-at-latest preconditions in this SAME db session
				// immediately before the write (TOCTOU guard) and performs
				// CALL DOLT_MERGE('--ff-only', ref) — never forcing it.
				if attemptFastForward(ctx, db, ref, adopt, latest) {
					smartGateNotifyFastForward(current, latest, shared)
					return nil
				}
				// A re-check miss or the merge itself refused (a dirty
				// working set raced in, non-fast-forward, concurrent
				// writer): the loss-free guarantee no longer holds
				// confidently — degrade to the plain destructive adopt,
				// never adopt-ff.
				return &RemoteMigrateGateError{
					CurrentVersion:  current,
					LatestVersion:   latest,
					Pending:         len(pending),
					UnrecognizedEnv: unrecognizedEnv,
					RefreshError:    refreshErr,
					Shared:          shared,
					Decision:        gateDecisionAdopt,

					RemoteSyncDisabled: remoteSyncDisabled,
					RefreshSkippedPeer: refreshSkippedPeer,
				}
			}
			// Disqualified from auto-execution — read-only store, no
			// FastForward callback wired, a shared store opened by anything
			// but the pull, or the fast-forward would not land exactly at
			// latest — but routeSmartGate already proved this clone a strict
			// ancestor of ref with a clean working set, so adopting is still
			// loss-free. Give the operator the accurate adopt-ff directive
			// instead of the generic destructive-adopt text. When the remote
			// is exactly at latest, that directive is `bd dolt pull`, whose
			// own open reaches the branch above (PullFastForwards).
			return &RemoteMigrateGateError{
				CurrentVersion:   current,
				LatestVersion:    latest,
				Pending:          len(pending),
				UnrecognizedEnv:  unrecognizedEnv,
				RefreshError:     refreshErr,
				Shared:           shared,
				Decision:         gateDecisionAdoptFastForward,
				PullFastForwards: atLatest,

				RemoteSyncDisabled: remoteSyncDisabled,
				RefreshSkippedPeer: refreshSkippedPeer,
			}
		case smartForkSkew:
			return &RemoteMigrateGateError{
				CurrentVersion:  current,
				LatestVersion:   latest,
				Pending:         len(pending),
				UnrecognizedEnv: unrecognizedEnv,
				RefreshError:    refreshErr,
				Shared:          shared,
				Decision:        gateDecisionForkSkew,
				SkewVersions:    skew,

				RemoteSyncDisabled: remoteSyncDisabled,
				RefreshSkippedPeer: refreshSkippedPeer,
			}
		case smartDataBehind, smartDataDiverged:
			// gastownhall/beads#6575: schema parity held but this clone is
			// missing commits the cached remote ref has. Stop, and carry the
			// pull-first remedy on every surface (body, note, agent directive,
			// options) — the blunt migrate-or-adopt guidance is wrong here,
			// not merely incomplete.
			//
			// This reason is reported even on a shared store, where
			// fallbackReasonSharedStore would otherwise outrank it: that one
			// says the gate WOULD have resolved and was overruled, which is
			// not true here. The gate refuses this state on its own merits,
			// and the pull-first remedy is a precondition the operator has to
			// satisfy either way; #5920's co-resident consequence is folded
			// into the data-behind guidance instead of being lost with the
			// reason it outranks.
			fallbackReason = fallbackReasonDataBehind
			// The two verdicts share the reason and the remedy command; they
			// differ in whether that command fast-forwards or merges.
			dataDiverged = decision == smartDataDiverged
		case smartBelowFloor:
			fallbackReason = fallbackReasonBelowFloor
		case smartUndetermined:
			fallbackReason = fallbackReasonUnreadableState
		}
		// An unparseable BD_SMART_GATE value defaults to enabled (same as
		// unset), so routing above still ran — but it is a more actionable
		// fact for the operator than the technical routing outcome, so it
		// takes priority as the surfaced reason. Not over shared-store: that
		// one is structural (the gate WOULD have resolved, and was overruled),
		// so fixing the env value would not change the outcome. Not over
		// data-behind either, for the same reason (gastownhall/beads#6575):
		// that stop stands whatever BD_SMART_GATE says, and it is the one
		// reason carrying a remedy the operator can act on right now, so
		// burying it behind an env-value complaint would cost them the fix.
		envState, envValue := smartGateEnvValue()
		if envState == smartGateEnvUnparseable &&
			fallbackReason != fallbackReasonSharedStore &&
			fallbackReason != fallbackReasonDataBehind {
			fallbackReason = fallbackReasonUnparseableEnv
			unrecognizedSmartGateEnv = envValue
		}
	} else {
		fallbackReason = fallbackReasonOptedOut
	}

	return &RemoteMigrateGateError{
		CurrentVersion:           current,
		LatestVersion:            latest,
		Pending:                  len(pending),
		UnrecognizedEnv:          unrecognizedEnv,
		RefreshError:             refreshErr,
		FallbackReason:           fallbackReason,
		Shared:                   shared,
		UnrecognizedSmartGateEnv: unrecognizedSmartGateEnv,
		DataDiverged:             dataDiverged,
		RemoteSyncDisabled:       remoteSyncDisabled,
		RefreshSkippedPeer:       refreshSkippedPeer,
	}
}

// migrateConsent is the outcome of the consent ladder. how names the surface
// that granted it, so each arm's warning can attribute itself accurately
// instead of hardcoding one command.
type migrateConsent struct {
	allowed bool
	how     string
	// unrecognizedEnv carries an AllowRemoteMigrateEnv value that was set but
	// is not a boolean, so a typo'd escape hatch fails with a hint rather than
	// silently staying locked (bd-6dnrw.34).
	unrecognizedEnv string
}

// forceOrEnvConsent runs the two consent surfaces BOTH arms share: the
// programmatic `--force` twin and AllowRemoteMigrateEnv.
//
// It exists so the parsing lives in one place. The two arms had hand-copied
// ladders that could drift, which is a real hazard for a variable whose own
// doc comment insists it is "the single knob" with one semantic.
//
// Both are consulted only once the gate would otherwise fire, so an operator
// who exports the env var in a shell profile is never warned on an open with
// nothing pending.
func forceOrEnvConsent() migrateConsent {
	// Process-local by design: unlike os.Setenv(AllowRemoteMigrateEnv), the
	// programmatic twin cannot leak into child processes (git hooks, dolt
	// subprocesses). Set by --force on `bd migrate` or `bd migrate schema` in
	// the root PersistentPreRunE before both autoMigrateOnVersionBump and the
	// main store open. The warnings name it by the two-word form whichever of
	// the two set it (gastownhall/beads#8975): that is the forced verb every
	// topology accepts, where the proxied front door refuses `bd migrate`, so
	// a warning quoting it hands no operator a command their workspace rejects.
	if forceAllowRemoteMigrate {
		return migrateConsent{allowed: true, how: SharedConsentCommandForced}
	}
	v := os.Getenv(AllowRemoteMigrateEnv)
	if v == "" {
		return migrateConsent{}
	}
	// Any boolean true ("1", "true", "TRUE", ...) unlocks; a set-but-
	// unparseable value is surfaced in the gate error instead of silently
	// staying locked.
	allowed, err := strconv.ParseBool(v)
	if err != nil {
		return migrateConsent{unrecognizedEnv: v}
	}
	if !allowed {
		return migrateConsent{}
	}
	return migrateConsent{allowed: true, how: AllowRemoteMigrateEnv + "=" + v}
}

// remoteBackedConsentWarning is what the gate prints when forced consent lets
// a migration of a remote-backed database through. On a proxied-server
// workspace whose front door refuses `bd dolt push` (bd-5hl9dg) the push is
// sent to a workspace with direct access to the database; a managed-local
// one runs it here. The programmatic consent is named for the one forced verb
// every topology accepts (forceOrEnvConsent): `bd migrate --force` is refused
// on a proxied workspace, so `bd migrate schema --force` is what the operator
// typed.
func remoteBackedConsentWarning(pending int, consent migrateConsent, front gateFront) string {
	switch front {
	case frontDirect:
		return fmt.Sprintf("Warning: applying %d pending schema migration(s) to a remote-backed database (%s); only one clone should migrate, then `bd dolt push`\n",
			pending, consent.how)
	case frontProxiedPushRunsHere:
		return fmt.Sprintf("Warning: applying %d pending schema migration(s) to a remote-backed database (%s); only one clone of that remote should migrate. Publish the result with `bd dolt push`\n",
			pending, consent.how)
	}
	return fmt.Sprintf("Warning: applying %d pending schema migration(s) to a remote-backed database (%s); only one clone of that remote should migrate. Publish the result with `bd dolt push` from a workspace with direct access to the database: this proxied-server workspace refuses it\n",
		pending, consent.how)
}

// SharedConsentCommand is the command that consents to migrating a shared
// database that has no remote. It is the single source for the gate's escape
// hint, its remediation option, and the warning it prints once consent is
// given, so those three can never name different commands.
//
// On the shared GLOBAL database (`beads_global`) the same command needs
// `--global` to route there; see SharedConsentCommandGlobal.
const SharedConsentCommand = "bd migrate schema"

// SharedConsentCommandGlobal is SharedConsentCommand aimed at the shared
// global database. `bd init` and any `--global` invocation refuse against
// their own database, so the remedy they print must carry the flag or it
// migrates the wrong one.
const SharedConsentCommandGlobal = SharedConsentCommand + " --global"

// SharedConsentCommandForced is the consent command for a shared database that
// IS remote-backed. Every #6575 data-behind stop is in that state by
// construction — behind-ness is read from `remotes/<name>/<branch>`, so there
// is always a remote — and there the bare verb above is a dead end:
// sharedMigrateConsent has exactly one reader, sharedNoRemoteGate, which
// checkRemoteMigrateGate reaches only on the !hasRemote branch. With a remote
// configured the retry routes through forceOrEnvConsent instead, so typing the
// bare verb sets a consent nothing reads and the operator lands on the blunt
// shared-store refusal, whose body prescribes the forced migrate this stop's
// own body tells them not to use.
//
// The fix is deliberately the command, not the gate: widening
// sharedNoRemoteGate's verb consent to the remote-backed arm would drop the
// designated-migrator confirmation that #4259's cross-clone fork risk demands
// whenever a remote exists, which is the very thing sharedNoRemoteGate's
// comment says is intentional. `--force` is what forceOrEnvConsent honors, and
// the CLI accepts it on this verb (cmd/bd.isForcedMigrate covers both
// `bd migrate` and `bd migrate schema`), so this is the narrowest command that
// still names the schema migration AND actually unlocks the retry.
const SharedConsentCommandForced = SharedConsentCommand + " --force"

// SharedConsentCommandForcedGlobal is SharedConsentCommandForced aimed at the
// shared global database, for the same reason SharedConsentCommandGlobal
// exists.
const SharedConsentCommandForcedGlobal = SharedConsentCommandGlobal + " --force"

// sharedNoRemoteGate decides the shared-store-without-a-remote arm
// (gastownhall/beads#5920). There is no remote, so none of the #4259
// migrate-vs-adopt machinery applies: the only question is whether the
// operator consented to promoting the schema for every co-resident client.
func sharedNoRemoteGate(current, pending int) error {
	consent := forceOrEnvConsent()
	// The migrate verb is the third surface, and unlike the other two it
	// unlocks ONLY here: with a remote configured, #4259's cross-clone fork
	// risk still demands the stronger designated-migrator confirmation.
	if !consent.allowed && sharedMigrateConsent {
		consent.allowed, consent.how = true, SharedConsentCommand
	}
	if consent.allowed {
		fmt.Fprintf(os.Stderr,
			"Warning: applying %d pending schema migration(s) to a shared server database (%s); co-resident bd clients still on an older binary will refuse this database until they are upgraded (#5920)\n",
			pending, consent.how)
		return nil
	}

	return &RemoteMigrateGateError{
		CurrentVersion:  current,
		LatestVersion:   LatestVersion(),
		Pending:         pending,
		UnrecognizedEnv: consent.unrecognizedEnv,
		Decision:        gateDecisionSharedNoRemote,
		Shared:          true,
	}
}

// anyDoltRemoteConfigured reports whether the database has any Dolt remote
// registered. dolt_remotes is always present in a Dolt database; a
// "table not found" is treated as "no remotes" so a missing system table can
// never wedge every store open.
func anyDoltRemoteConfigured(ctx context.Context, db DBConn) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_remotes").Scan(&count); err != nil {
		if dberrors.IsTableNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return count > 0, nil
}
