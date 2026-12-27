package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/issueops"
	"golang.org/x/mod/module"
)

// localVersionFile is the gitignored file that stores the last bd version used locally.
// This prevents the upgrade notification from firing repeatedly when git operations
// reset the tracked metadata.json file.
const localVersionFile = ".local_version"

// trackBdVersion checks if bd version has changed since last run and updates the local version file.
// This function is best-effort - failures are silent to avoid disrupting commands.
// Sets global variables versionUpgradeDetected and previousVersion if upgrade detected.
//
// An upgrade is not written here. .local_version is the one-shot signal the
// version-bump maintenance reads, so rewriting it before that maintenance
// knows its outcome consumed the retry of every failed upgrade
// (gastownhall/beads#6929): a dirty-table refusal left later commands with a
// matching marker, no reconciliation, and raw missing-table errors. The write
// comes back as a pending marker instead, and runVersionBumpMaintenance
// persists it once the maintenance has settled. Every other change (first
// run, a downgrade, an unordered stamp) is written immediately, as before.
func trackBdVersion() *pendingVersionMarker {
	return trackBdVersionFile(true)
}

// trackBdVersionPreview does the same detection but leaves .local_version
// alone.
//
// The file is a ONE-SHOT signal: the version-bump reconciliation
// (autoMigrateOnVersionBump, including the pre-0.56 recovery path) fires only
// while the recorded version differs from this binary's. A preview command
// correctly skips that reconciliation — but if it had also rewritten the file,
// it would have consumed the signal on the way past, and the next ordinary
// command would see a matching version and never reconcile at all. Whichever
// command happened to be first after an upgrade would silently decide whether
// the upgrade was ever finished.
//
// Not writing is safe in the other direction too: the marker is advisory and
// the very next non-preview command writes it.
func trackBdVersionPreview() {
	_ = trackBdVersionFile(false) // persist=false never yields a pending write
}

// pendingVersionMarker is a .local_version write held back until the
// version-bump maintenance it would consume has settled (see trackBdVersion).
// It records the resolved marker path at detection, so a caller that scopes
// detection to another workspace (bd doctor <path>) persists into that
// workspace, not whichever one BEADS_DIR names by then.
type pendingVersionMarker struct {
	path    string
	version string
}

// persist writes the held-back marker. A nil marker (nothing pending) is a
// no-op, so callers need not check.
func (p *pendingVersionMarker) persist() {
	if p == nil {
		return
	}
	_ = writeLocalVersion(p.path, p.version) // Best effort: version tracking is advisory
}

func trackBdVersionFile(persist bool) *pendingVersionMarker {
	// Find the beads directory
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		// No .beads directory found - this is fine (e.g., bd init, bd version, etc.)
		return nil
	}

	// Read last version from local (gitignored) file
	localVersionPath := filepath.Join(beadsDir, localVersionFile)
	lastVersion := readLocalVersion(localVersionPath)

	// Check if version changed (only flag actual upgrades, not downgrades).
	//
	// Homebrew --HEAD stamps (HEAD-<sha>) carry no ordering, so CompareVersions
	// reads them as 0.0.0: a reinstall onto a newer HEAD registers as no change
	// at all, and moving a release workspace onto HEAD registers as a
	// downgrade. Treat a changed stamp with a HEAD build on either side as an
	// upgrade, so the one-shot post-upgrade reconciliation actually runs; brew
	// reinstalls only move forward. If that assumption is ever wrong the
	// misfire is bounded — recoverPreV56IfNeeded refuses a non-semver
	// predecessor, and the workspace's own version markers still refuse a
	// genuine downgrade. (Those markers cannot arbitrate direction here: they
	// compare with the same dotted scan and read HEAD stamps as 0.0.0 too.)
	//
	// The decision below reads this call's own detection, not the sticky
	// global: a caller that already detected an upgrade elsewhere in the
	// process must not turn this workspace's write into a pending one.
	detected := false
	if lastVersion != "" && lastVersion != Version {
		if doctor.CompareVersions(Version, lastVersion) > 0 ||
			doctor.IsBrewHeadVersion(Version) || doctor.IsBrewHeadVersion(lastVersion) {
			// Version upgrade detected!
			detected = true
			versionUpgradeDetected = true
			previousVersion = lastVersion
		}
	}

	// Update local version file (best effort)
	// Only write if version actually changed to minimize I/O
	if !persist || lastVersion == Version {
		return nil
	}
	if detected {
		return &pendingVersionMarker{path: localVersionPath, version: Version}
	}
	_ = writeLocalVersion(localVersionPath, Version) // Best effort: version tracking is advisory
	return nil
}

// readLocalVersion reads the last bd version from the local version file.
// Returns empty string if file doesn't exist or can't be read.
func readLocalVersion(path string) string {
	// #nosec G304 - path is constructed from beadsDir + constant
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// writeLocalVersion writes the current version to the local version file.
// The value is main.Version verbatim, which release tooling sets by ldflags and
// may be a release candidate, a build carrying metadata, or a Go pseudo-version.
// Readers must accept every shape this can write; see classifyVersionWitness.
func writeLocalVersion(path, version string) error {
	return os.WriteFile(path, []byte(version+"\n"), 0600)
}

// getVersionsSince returns all version changes since the given version.
// If sinceVersion is empty, returns all known versions.
// Returns changes in chronological order (oldest first).
//
// Note: versionChanges array is in reverse chronological order (newest first),
// so we return elements before the found index and reverse the slice.
func getVersionsSince(sinceVersion string) []VersionChange {
	if sinceVersion == "" {
		// Return all versions (already in reverse chronological, but kept for compatibility)
		return versionChanges
	}

	// A brew --HEAD stamp names no changelog entry; without this the
	// unknown-version fallback below would report the entire release history
	// as new after every --HEAD reinstall.
	if doctor.IsBrewHeadVersion(sinceVersion) {
		return []VersionChange{}
	}

	// Find the index of sinceVersion
	// versionChanges is ordered newest-first: [0.23.0, 0.22.1, 0.22.0, 0.21.0]
	startIdx := -1
	for i, vc := range versionChanges {
		if vc.Version == sinceVersion {
			startIdx = i
			break
		}
	}

	if startIdx == -1 {
		// sinceVersion not found in our changelog - return all versions
		// (user might be upgrading from a very old version)
		return versionChanges
	}

	if startIdx == 0 {
		// Already on the newest version
		return []VersionChange{}
	}

	// Return versions before sinceVersion (those are newer)
	// Then reverse to get chronological order (oldest first)
	newerVersions := versionChanges[:startIdx]

	// Reverse the slice to get chronological order
	result := make([]VersionChange, len(newerVersions))
	for i := range newerVersions {
		result[i] = newerVersions[len(newerVersions)-1-i]
	}

	return result
}

// displayVersion formats a version stamp for user-facing messages: semver
// stamps get the conventional "v" prefix, while a brew --HEAD stamp is shown
// verbatim ("vHEAD-f925f3f" reads as a typo).
func displayVersion(version string) string {
	if doctor.IsBrewHeadVersion(version) {
		return version
	}
	return "v" + version
}

// maybeShowUpgradeNotification displays a one-time upgrade notification if version changed.
// This is called by commands like 'bd ready' and 'bd list' to inform users of upgrades.
func maybeShowUpgradeNotification() {
	// Only show if upgrade detected and not yet acknowledged
	if !versionUpgradeDetected || upgradeAcknowledged {
		return
	}

	// Mark as acknowledged so we only show once per session
	upgradeAcknowledged = true

	// Display notification
	fmt.Printf("🔄 bd upgraded from %s to %s since last use\n", displayVersion(previousVersion), displayVersion(Version))
	fmt.Println("💡 Run 'bd upgrade review' to see what changed")
	if usesSQLServer() {
		fmt.Println("💊 Run 'bd doctor' to verify upgrade completed cleanly")
	}

	fmt.Println()
}

// runVersionBumpMaintenance runs the version-bump maintenance for beadsDir
// and persists the marker trackBdVersion held back only once that maintenance
// has settled. A failure that should be retried leaves the old marker in
// place, so the next command detects the same upgrade and tries again
// (gastownhall/beads#6929).
func runVersionBumpMaintenance(pending *pendingVersionMarker, beadsDir string) {
	if autoMigrateOnVersionBump(beadsDir) {
		pending.persist()
	}
}

// autoMigrateOnVersionBump automatically migrates the database when CLI version changes.
// This function is best-effort - failures are silent to avoid disrupting commands.
// Called from PersistentPreRun before opening DB for main operation.
//
// IMPORTANT: This must be called BEFORE opening the database to avoid opening DB twice.
//
// beadsDir is the path to the .beads directory.
//
// It reports whether the version bump has settled: there was nothing to do
// here, or the reconciliation ran. A false return (the config could not be
// read, or the database could not be opened or reconciled) means the upgrade
// is still pending and the caller must keep the old .local_version, so the
// next command retries it.
func autoMigrateOnVersionBump(beadsDir string) bool {
	// Only migrate if version upgrade was detected
	if !versionUpgradeDetected {
		return true
	}

	// Validate beadsDir
	if beadsDir == "" {
		debug.Logf("auto-migrate: skipping migration, no beads directory")
		return true
	}

	// Load config to determine the correct database path for this backend
	cfg, err := configfile.Load(beadsDir)
	if err != nil {
		debug.Logf("auto-migrate: failed to load config: %v", err)
		return false
	}
	if cfg == nil {
		cfg = configfile.DefaultConfig()
	}
	if cfg.GetBackend() != configfile.BackendDolt {
		debug.Logf("auto-migrate: skipping Dolt migration for backend %q", cfg.GetBackend())
		return true
	}

	if cfg.IsDoltProxiedServerMode() {
		debug.Logf("auto-migrate: skipping embedded migration, proxied-server handled after UOW provider init")
		return true
	}

	// Check if database exists at the backend-appropriate path
	dbPath := cfg.DatabasePath(beadsDir)
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		// No database - nothing to migrate
		debug.Logf("auto-migrate: skipping migration, database does not exist: %s", dbPath)
		return true
	}

	recovered := recoverPreV56IfNeeded(previousVersion, dbPath)

	// Open database using factory (respects backend config from metadata.json)
	// Use rootCtx if available and not canceled, otherwise use Background
	ctx := rootCtx
	if ctx == nil || ctx.Err() != nil {
		// rootCtx is nil or canceled - use fresh background context
		ctx = context.Background()
	}

	err = reconcileVersionBump(ctx, beadsDir)
	if err != nil {
		debug.Logf("auto-migrate: %v", err)
		noticeSharedMigrateRefusal(err)
		noticeDirtyTablesRefusal(err, beadsDir)
	}
	// A performed pre-0.56 recovery settles the bump whatever followed it:
	// it deleted .dolt, and the compatibility witness that would stop it
	// happening again is best-effort, so retrying could repeat the deletion.
	if recovered && !versionBumpSettled(err) {
		debug.Logf("auto-migrate: pre-v56 recovery ran; not retrying the version bump")
	}
	return recovered || versionBumpSettled(err)
}

// versionBumpSettled classifies the outcome of reconcileVersionBump: nil (the
// reconciliation ran, or there was nothing to reconcile) settles the bump, and
// so does a writable open the migrate gate or the consent check refused. Those
// are deliberate deferrals: the operator decides when to migrate or adopt, the
// commands that do it open the store themselves, and retrying the open on
// every command would only repeat the notice. Any other error leaves the bump
// pending for the next command.
func versionBumpSettled(err error) bool {
	if err == nil {
		return true
	}
	var gateErr *schema.RemoteMigrateGateError
	var consentErr *schema.MigrateConsentError
	return errors.As(err, &gateErr) || errors.As(err, &consentErr)
}

// reconcileVersionBump is the store-touching tail of autoMigrateOnVersionBump,
// a variable so tests can stand in for the database without a server.
var reconcileVersionBump = reconcileVersionBumpStore

// reconcileVersionBumpStore probes, opens and reconciles the workspace
// database. It returns nil when the database is already current or the role
// reconciled it (including a refused downgrade, which is the role's answer,
// not a failure), and the wrapped open, role or reconcile error otherwise.
func reconcileVersionBumpStore(ctx context.Context, beadsDir string) error {
	// Read-only probe: if the DB is already at the current version, skip the
	// writeable open. On current main the writeable-open gate reads remotes
	// via doltutil.PersistedRemotes, a fast on-disk repo_state.json probe —
	// not a `dolt remote -v` subprocess — so this doesn't save a 12s hang;
	// it saves an unnecessary initSchema round-trip when no migration is
	// needed. (be-1he)
	//
	// The probe asks the ROLE for the marker rather than reading the metadata
	// key itself: a store opened read-only can answer it.
	if roStore, roErr := dolt.NewFromConfigWithOptions(ctx, beadsDir, &dolt.Config{ReadOnly: true}); roErr == nil {
		recorded, probeErr := recordedWorkspaceVersion(ctx, roStore)
		_ = roStore.Close()
		if probeErr == nil && recorded == Version {
			debug.Logf("auto-migrate: database already at version %s (ro probe)", Version)
			return nil
		}
	}

	store, err := dolt.NewFromConfig(ctx, beadsDir)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			debug.Logf("auto-migrate: warning: failed to close database: %v", err)
		}
	}()

	// Everything the version markers mean — is this an upgrade, is it a
	// downgrade to refuse, does the high-water mark move — is the role's. This
	// front door reads the outcome and logs it.
	//
	// No Dolt commit is needed after it: local_metadata is dolt-ignored and
	// persists in the working set for the lifetime of the server session.
	reconciler, err := store.VersionReconciler()
	if err != nil {
		return fmt.Errorf("version markers unavailable: %w", err)
	}
	result, err := reconciler.ReconcileVersion(ctx, issueops.VersionReconcileRequest{CLIVersion: Version})
	if err != nil {
		return fmt.Errorf("failed to reconcile database version: %w", err)
	}

	switch {
	case result.Downgrade:
		debug.Logf("auto-migrate: refusing downgrade from %s to %s", result.Previous, Version)
	case result.Migrated:
		debug.Logf("auto-migrate: successfully migrated database from %s to version %s", result.Previous, result.Current)
	default:
		debug.Logf("auto-migrate: database already at version %s", Version)
	}
	return nil
}

// recoverPreV56IfNeeded rebuilds a Dolt database left behind by the pre-0.56
// embedded mode (GH#2137) — which means deleting .dolt — but only when the
// recorded predecessor is a release older than 0.56.0.
//
// Neither refusal below is redundant with the comparison:
//
//   - CompareVersions scans every dot-separated part with %d and leaves
//     whatever it cannot read at 0, so a stamp it cannot parse compares as
//     pre-0.56: Homebrew's "HEAD-<shortsha>" from a --HEAD install (#5603).
//     IsValidSemver rejects those shapes.
//   - A Go pseudo-version parses, but its numbers do not name a release.
//     "v0.55.5-0.<timestamp>-<hash>" is some commit after v0.55.4, and
//     "v0.0.0-<timestamp>-<hash>" a build with no tag in reach at all: the
//     prefix bounds the build from below, never from above, so it cannot show
//     that the workspace predates 0.56. IsValidSemver used to refuse the
//     v-prefixed ones some build paths stamp (#5650) only because it read
//     the "v" as a malformed part. Since it accepts a leading "v" (GH#6152),
//     a major-0 one can compare below 0.56.0, so pseudo-versions are refused
//     here explicitly, however they are spelled.
//
// A v-prefixed release ("v0.55.4") is compared numerically and still
// recovers. The .bd-dolt-ok marker RecoverPreV56DoltDir checks is the last
// gate, but only bd 0.58.0 and later write it: a database that only 0.56.x or
// 0.57.x has served has none, so for it these refusals are the only gate.
//
// It reports whether the recovery was performed — .dolt was removed — even
// when the re-initialization after it failed; autoMigrateOnVersionBump settles
// the bump on it.
func recoverPreV56IfNeeded(previousVersion, dbPath string) bool {
	if !doctor.IsValidSemver(previousVersion) || isGoPseudoVersion(previousVersion) {
		return false
	}
	if doctor.CompareVersions(previousVersion, "0.56.0") >= 0 {
		return false
	}

	recovered, recErr := doltserver.RecoverPreV56DoltDir(dbPath)
	if recErr != nil {
		debug.Logf("auto-migrate: pre-v56 recovery failed: %v", recErr)
	}
	if recovered {
		debug.Logf("auto-migrate: rebuilt pre-v56 dolt database at %s", dbPath)
	}
	return recovered
}

// isGoPseudoVersion reports whether a version stamp is a Go pseudo-version,
// with or without the leading "v". The module parser requires the "v", so the
// stamp is normalized the way the doctor version helpers read it (trimmed, one
// optional "v") and then given one.
func isGoPseudoVersion(version string) bool {
	return module.IsPseudoVersion("v" + strings.TrimPrefix(strings.TrimSpace(version), "v"))
}

// noticeSharedMigrateRefusal turns the one failure autoMigrateOnVersionBump
// must not swallow into a one-line stderr notice.
//
// Every other failure here is genuinely best-effort — the command's own store
// open will report anything that matters. A gate refusal is different: it is
// the whole point of the version bump (there ARE pending migrations), it will
// not be reported by a read command's own open (read-only opens never touch
// the schema), and it is the moment gastownhall/beads#5920 used to silently
// promote the cursor for every co-resident client. Now nothing is promoted, so
// say what happened and what to do about it.
//
// It fires once per version bump, because a gate refusal settles the bump and
// .local_version is consumed in the same pre-run (versionBumpSettled) — which
// is exactly why the remedy it names has to be right for THIS refusal. The gate returns one error type for several very different
// decisions, and the remote-backed ones are not unlocked by the migrate verb
// at all (a clone whose remote is already migrated must adopt, not migrate),
// so the line is chosen per decision rather than printed unconditionally.
func noticeSharedMigrateRefusal(err error) {
	var gateErr *schema.RemoteMigrateGateError
	if !errors.As(err, &gateErr) {
		return
	}
	// --json puts a machine-readable gate block on this same stream when the
	// command's own open is refused a moment later; prose prepended to it
	// makes the documented contract unparseable. The human-output sibling
	// maybeShowUpgradeNotification takes the same care.
	if jsonOutput {
		return
	}

	consent := schema.SharedConsentCommand
	if globalFlag {
		consent = schema.SharedConsentCommandGlobal
	}
	// GH#6656: on a proxied workspace the bare consent verb is refused at
	// the front door, so the notice would have to prescribe the forced form,
	// the one route through that refusal, with the client-close precondition
	// that form declares. Defensive today: autoMigrateOnVersionBump, this
	// notice's only caller, returns before opening anything on a
	// proxied-server workspace (cfg.IsDoltProxiedServerMode), so no proxied
	// refusal reaches here. The branch keeps the notice from naming the
	// refused bare verb if that early return ever goes. usesProxiedServer()
	// is read alongside the gate's marker because the dolt.NewFromConfig open
	// that probe uses never sets gateErr.Proxied (only the uow provider does).
	proxied := gateErr.Proxied || usesProxiedServer()
	// The designated-migrator verb of the remote-backed arms: forced on every
	// topology, since only --force reaches forceOrEnvConsent there.
	forced := schema.SharedConsentCommandForced
	if globalFlag {
		forced = schema.SharedConsentCommandForcedGlobal
	}
	if proxied {
		consent = forced
	}
	pull := schema.DataBehindRemedyCommand
	if globalFlag {
		pull += " --global"
	}
	var remedy string
	switch gateErr.Decision {
	case "shared-no-remote":
		if proxied {
			remedy = fmt.Sprintf("Run '%s' once every client of this server is upgraded and the co-resident library clients are stopped; until then writes are refused, and reads may be too.", consent)
		} else {
			remedy = fmt.Sprintf("Run '%s' once every client of this server is upgraded; until then writes are refused, and reads may be too.", consent)
		}
	case "adopt", "adopt-ff":
		// The remote is already migrated: migrating here would fork it, and
		// the verb consent deliberately does not unlock this arm.
		remedy = "Another clone has already migrated this database — adopt it with 'bd bootstrap' rather than migrating here."
	case "fork-skew":
		remedy = "This database and its remote already applied different content for the same migration (#4259) — run 'bd doctor' and follow its migration-content-skew guidance; do not migrate."
	default:
		if gateErr.IsDataBehind() {
			// The #6575 data-behind stop has no Decision, so it lands here,
			// and it is the one empty-Decision refusal whose remedy is not
			// the blunt pair below: this clone is level with its remote on
			// schema but missing commits the remote has, and migrating
			// before it pulls them is the wedge that stop exists to prevent
			// (the push after it is rejected as a non-fast-forward). The read
			// that prints this notice succeeds, so the stop's own block may
			// never be shown; the notice therefore names only the pull, and
			// never a forced migrate — not even the consent step a shared
			// store needs afterwards, which the next refused command names
			// once there is nothing left to pull.
			if proxied {
				remedy = fmt.Sprintf("This clone is behind its remote in commits it has not pulled: run '%s' on the server host first (this proxied-server workspace refuses it). Do not force the migration before that pull has landed: migrating a clone that is behind its remote wedges it (#6575).", pull)
			} else {
				remedy = fmt.Sprintf("This clone is behind its remote in commits it has not pulled: run '%s' first. Do not force the migration before that pull has landed: migrating a clone that is behind its remote wedges it (#6575).", pull)
			}
		} else {
			// The blunt remote-backed stop, including the shared-store
			// first-mover suppression. Its full block names the designated-
			// migrator and adopt paths with their preconditions, and picking
			// one here would be guessing, so the notice names both and the
			// condition that picks between them. It names the forced
			// two-word verb, not a command to run "to see the options": bare
			// `bd migrate` only refuses here, the bare `bd migrate schema`
			// consent is never read with a remote configured (and can migrate
			// an unshared clone the smart gate calls a first-mover), and
			// `bd migrate schema --force` is the one forced form every
			// topology accepts (gastownhall/beads#8975).
			remedy = fmt.Sprintf("This database has a remote, so only ONE clone migrates it: on that designated migrator run '%s', then 'bd dolt push'. Every other clone adopts the migrated database instead of migrating.", forced)
		}
	}
	fmt.Fprintf(os.Stderr,
		"bd upgraded to %s: %d schema migration(s) pending on this database — not auto-applying (#5920).\n%s\n",
		displayVersion(Version), gateErr.Pending, remedy)
}

// noticeDirtyTablesRefusal reports a version-bump migration refused by the
// dirty-table guard (schema.DirtyTablesError) as a short stderr notice. It
// used to reach only BD_DEBUG, and a read command's own open never migrates,
// so nothing else says why the upgrade did not apply (gastownhall/beads#6929).
//
// The remedy names the workspace the maintenance opened. That is beadsDir's
// own database — the pre-run opens it with NewFromConfig(beadsDir) before any
// --global override of the command's store, and doctor runs it against its
// target — so the notice prescribes the commit and the migration there rather
// than guessing at the command's later selection. It names the workspace
// (remedy.PrintedValue) instead of pasting it into the commands: a BEADS_DIR
// prefix has no per-command form on Windows, and an exported BEADS_DIR would
// send every later command, in every project, to this workspace.
//
// The refusal is only reached with migration consent in effect
// (schema.MigrateUp checks consent before the dirty-table guard; without it
// the bump settles on the consent refusal instead). The notice still
// prescribes 'bd migrate schema' rather than the next command: an exported
// consent variable (BD_ALLOW_MIGRATE, BD_ALLOW_REMOTE_MIGRATE) applies the
// migration on the first command after the commit, but consent given for one
// command does not carry over.
//
// Under --json it writes nothing: the command's own output (or its own
// refusal) is the machine-readable result on these streams. The marker stays
// pending either way, so the next command retries the maintenance.
func noticeDirtyTablesRefusal(err error, beadsDir string) {
	var dirtyErr *schema.DirtyTablesError
	if !errors.As(err, &dirtyErr) || jsonOutput {
		return
	}
	fmt.Fprintf(os.Stderr,
		"bd upgraded to %s: schema migration of %s refused — uncommitted changes in table(s) %s (#4566).\n"+
			"Commit them, then migrate: run 'bd dolt commit', then 'bd migrate schema', in that workspace. The upgrade stays pending until then.\n",
		displayVersion(Version), remedy.PrintedValue(beadsDir), remedy.PrintedList(dirtyErr.Tables, ", "))
}

// recordedWorkspaceVersion reads the marker through the role's accessor on a
// store the caller owns and closes. It takes the storage interface rather than
// the concrete store so the probe above cannot drift into using a seam the role
// hides.
func recordedWorkspaceVersion(ctx context.Context, store storage.Storage) (string, error) {
	reconciler, err := store.VersionReconciler()
	if err != nil {
		return "", err
	}
	recorded, err := reconciler.RecordedVersion(ctx, issueops.RecordedVersionRequest{})
	if err != nil {
		return "", err
	}
	return recorded.Recorded, nil
}
