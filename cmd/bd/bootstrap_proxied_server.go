package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/issueops"
)

// bd bootstrap and bd init --proxied-server on a proxied-server workspace.
//
// A proxied-server workspace's database is <proxied root>/<db>: the root the
// workspace's managed dolt sql-server serves (resolveProxiedServerRootPath:
// BEADS_PROXIED_SERVER_ROOT_PATH, the sidecar's root_path, else .beads/dolt)
// and the database name its metadata.json records. bd bootstrap used to plan
// and clone such a workspace as an embedded one, into .beads/embeddeddolt,
// where no proxied open looks; every later command then refused the empty
// root. These helpers put the clone where the proxied open serves it, on
// managed-local workspaces only: an external server's databases are its
// operator's, and a team-server database is beads-team-server's.

// bootstrapProxiedTopology is the proxied-server shape of the workspace
// bootstrap sets up: resolveProxiedTopology on its own files, with a
// team-server marker in the configuration bootstrap loaded counted too.
func bootstrapProxiedTopology(beadsDir string, cfg *configfile.Config) ProxyTopology {
	if cfg != nil && cfg.IsTeamServerManaged() {
		return ProxyTopologyTeamServer
	}
	return resolveProxiedTopology(beadsDir)
}

// proxiedBootstrapRefusal is the plan for a proxied-server workspace whose
// database bd bootstrap does not provision: it never clones into a server bd
// does not own, nor into .beads/embeddeddolt, which no proxied open reads.
func proxiedBootstrapRefusal(plan BootstrapPlan, topology ProxyTopology) BootstrapPlan {
	plan.Action = "refuse"
	switch topology {
	case ProxyTopologyTeamServer:
		plan.Reason = "this proxied-server workspace's database is provisioned by beads-team-server (dolt_team_server in " +
			configfile.ConfigFileName + "), so bd bootstrap does not clone or create it; bd commands use it on that server"
	case ProxyTopologyExternalTCP, ProxyTopologyExternalUnix:
		plan.Reason = "this proxied-server workspace's database lives on a Dolt server bd does not own (the external server in " +
			configfile.ProxiedServerClientInfoFileName + "), so bd bootstrap does not clone into it; bd commands use the database there, and its operator provisions it"
	default:
		plan.Reason = "cannot tell where this proxied-server workspace's database lives (" +
			configfile.ProxiedServerClientInfoFileName + " could not be read), so bd bootstrap will not clone; repair or remove that file and re-run bd bootstrap"
	}
	return plan
}

// proxiedLocalActionRefusal turns a restore, jsonl-import or fresh-init
// plan for a managed-local proxied-server workspace (dbDir non-empty) into a
// refusal at plan time, naming the commands that do it there: those actions
// open the embedded or plain server store, which has no proxied-server route
// (errProxiedStoreUnrouted), so running them could only fail after the
// confirmation. A clone plan never reaches here. Blocked is derived by
// detectBootstrapAction, as for every other refusal.
func proxiedLocalActionRefusal(plan BootstrapPlan, dbDir string) BootstrapPlan {
	if dbDir == "" {
		return plan
	}
	missing := "this proxied-server workspace has no database at " + remedy.PrintedValue(dbDir) + " and no Dolt remote with history to clone"
	switch plan.Action {
	case "init":
		plan.Reason = missing + "; bd bootstrap does not create a proxied-server database: run bd init --proxied-server"
	case "restore":
		plan.Reason = missing + "; bd bootstrap cannot restore " + remedy.PrintedValue(plan.BackupDir) +
			" into a proxied-server workspace: run bd init --proxied-server, then bd backup restore --force " + remedy.PrintedValue(plan.BackupDir)
	case "jsonl-import":
		plan.Reason = missing + "; bd bootstrap cannot import " + remedy.PrintedValue(plan.JSONLFile) +
			" into a proxied-server workspace: run bd init --proxied-server, then bd import " + remedy.PrintedValue(plan.JSONLFile)
	default:
		return plan
	}
	plan.Action = "refuse"
	return plan
}

// proxiedBootstrapTarget is <proxied root>/<db>, where a managed-local
// proxied-server workspace's database lives.
func proxiedBootstrapTarget(beadsDir, dbName string) (root, dbDir string, err error) {
	root, err = resolveProxiedServerRootPath(beadsDir)
	if err != nil {
		return "", "", err
	}
	return root, filepath.Join(root, dbName), nil
}

// proxiedDatabaseExists reports whether dbDir holds a Dolt database.
func proxiedDatabaseExists(dbDir string) bool {
	info, err := os.Stat(filepath.Join(dbDir, ".dolt"))
	return err == nil && info.IsDir()
}

// existingProxiedBootstrapPlan is existingBootstrapDBPlan for a proxied-server
// workspace. settled is true when the plan is decided here: a refusal for a
// topology bootstrap does not provision, or "none" for a managed-local
// database that already exists. Otherwise the caller runs the ordinary
// sync.remote / git origin / local-file detection, and dbDir names the clone
// target. .beads/embeddeddolt is never the answer: a database there (left by
// a bd 1.5.0 bootstrap) is reported and left alone.
func existingProxiedBootstrapPlan(beadsDir string, cfg *configfile.Config) (plan BootstrapPlan, dbDir string, settled bool) {
	plan = BootstrapPlan{BeadsDir: beadsDir, Database: cfg.GetDoltDatabase()}
	if topology := bootstrapProxiedTopology(beadsDir, cfg); topology != ProxyTopologyManagedLocal {
		return proxiedBootstrapRefusal(plan, topology), "", true
	}
	_, dbDir, err := proxiedBootstrapTarget(beadsDir, cfg.GetDoltDatabase())
	if err != nil {
		return proxiedBootstrapRefusal(plan, ProxyTopologyUnknown), "", true
	}
	if leftover := filepath.Join(beadsDir, "embeddeddolt"); doltserver.HasDoltDatabase(leftover) {
		fmt.Fprintf(os.Stderr, "note: %s holds a Dolt database, which this proxied-server workspace never uses (its database is %s); bd bootstrap leaves it alone, and it can be removed once it is no longer needed\n",
			remedy.PrintedValue(leftover), remedy.PrintedValue(dbDir))
	}
	if proxiedDatabaseExists(dbDir) {
		plan.HasExisting = true
		plan.Action = "none"
		plan.Reason = "Database already exists at " + remedy.PrintedValue(dbDir)
		return plan, dbDir, true
	}
	return BootstrapPlan{}, dbDir, false
}

// proxiedCloneIntoRoot is the clone itself. Injectable for testing.
var proxiedCloneIntoRoot = dolt.BootstrapFromRemoteIntoDB

// cloneIntoProxiedRoot clones remoteURL into <proxied root>/<dbName> of a
// managed-local proxied-server workspace, with the dolt binary its proxy
// serves with, and records the version witness the next command's legacy
// guard reads. A live proxy or backend on the root refuses: the root can be
// shared with other workspaces, and a running server does not load a
// database directory written under it. Shared by bd bootstrap and bd init.
func cloneIntoProxiedRoot(ctx context.Context, beadsDir, remoteURL, dbName, errPrefix string, quiet bool) error {
	root, dbDir, err := proxiedBootstrapTarget(beadsDir, dbName)
	if err != nil {
		return fmt.Errorf("resolve proxied server root: %w", err)
	}
	if st := proxy.ReadStatus(root); st.ProxyRunning || st.BackendRunning {
		return fmt.Errorf("a Dolt server is running for the proxied-server root %s, and a database cloned into it now would not be loaded by that server (the root may be shared with other workspaces); "+
			"stop it with bd dolt stop (in each workspace that uses this root), then re-run %s",
			remedy.PrintedValue(root), errPrefix)
	}
	if err := os.MkdirAll(root, config.BeadsDirPerm); err != nil {
		return fmt.Errorf("create proxied server root %s: %w", remedy.PrintedValue(root), err)
	}
	doltBin, err := resolveAndProbeDolt(ctx, errPrefix, quiet)
	if err != nil {
		return err
	}
	if err := secureNewProxiedRoot(beadsDir, root); err != nil {
		return err
	}
	synced, err := proxiedCloneIntoRoot(ctx, doltBin, root, remoteURL, dbName, "")
	if err != nil {
		return fmt.Errorf("sync from remote: %w", err)
	}
	if !synced {
		return fmt.Errorf("did not clone %s: %s already holds a Dolt database; run bd commands against it, or move it aside and re-run %s",
			remedy.PrintedValue(redactRemoteURL(remoteURL)), remedy.PrintedValue(dbDir), errPrefix)
	}
	recordCloneVersionWitness(beadsDir)
	if !quiet {
		fmt.Fprintf(os.Stderr, "Synced database from %s (into %s)\n", remedy.PrintedValue(redactRemoteURL(remoteURL)), remedy.PrintedValue(dbDir))
	}
	return nil
}

// secureNewProxiedRoot sets the managed root password (internal/managedroot)
// on a root bd is about to clone into, as the first open of a fresh
// `bd init --proxied-server` does before its server starts. The provider
// decides with server.ManagesRootPassword, and server.ServerRootIsNew counts
// a root that holds a database as not new, so once the clone lands, a root no
// server has ever run on would read as an older bd's passwordless one and
// keep its root account open to every local user. On a root that is not new
// (another database is already there) ManagesRootPassword answers from that
// root's own state, as at any open.
func secureNewProxiedRoot(beadsDir, root string) error {
	configPath, err := proxiedopen.EnsureConfig(beadsDir)
	if err != nil {
		return err
	}
	if !server.ManagesRootPassword(root, configPath) {
		return nil
	}
	if _, err := server.EnsureRootPassword(root, server.PrivilegeFile(root, configPath)); err != nil {
		return fmt.Errorf("secure the proxied server root %s: %w", remedy.PrintedValue(root), err)
	}
	return nil
}

// executeProxiedSyncAction is executeSyncAction for a managed-local
// proxied-server workspace (the only proxied topology a "sync" plan is made
// for): clone into the proxied root, finalize without touching the team's
// tracked files, then open the clone through the proxied provider, which
// starts the proxy on it, creates the wisp tables and runs the migrate gate.
// Every failure of that open is fatal: the warning the embedded path prints
// instead is what hid a workspace no command could open.
func executeProxiedSyncAction(ctx context.Context, plan BootstrapPlan, cfg *configfile.Config) error {
	if err := os.MkdirAll(plan.BeadsDir, 0o750); err != nil {
		return fmt.Errorf("create beads directory: %w", err)
	}
	dbName := cfg.GetDoltDatabase()
	var err error
	_ = config.WithBeadsDir(plan.BeadsDir, func() {
		if err = cloneIntoProxiedRoot(ctx, plan.BeadsDir, plan.SyncRemote, dbName, "bd bootstrap", quietFlag || jsonOutput); err != nil {
			return
		}
		err = finalizeSyncedBootstrap(plan.BeadsDir, plan.SyncRemote, cfg, dbName)
	})
	if err != nil {
		return err
	}

	// An explicit bootstrap is consent for the freshly cloned database's
	// schema, as on the direct route; the remote-migrate gate is unaffected.
	schema.SetLocalMigrateConsent(true)

	_ = config.WithBeadsDir(plan.BeadsDir, func() {
		err = warmUpProxiedClone(ctx, plan.BeadsDir, cfg.ProjectID)
	})
	if err == nil {
		return nil
	}
	var gateErr *schema.RemoteMigrateGateError
	if errors.As(err, &gateErr) {
		if !jsonOutput {
			printBootstrapRemoteBehindGuidance(os.Stderr, gateErr, plan.SyncRemote, "bd bootstrap")
		}
		unit := "migrations"
		if gateErr.Pending == 1 {
			unit = "migration"
		}
		return fmt.Errorf("clone from %s succeeded, but the database needs %d schema %s (v%d -> v%d) that bd will not auto-apply to a remote-backed database (#4259)",
			remedy.PrintedValue(redactRemoteURL(plan.SyncRemote)), gateErr.Pending, unit, gateErr.CurrentVersion, gateErr.LatestVersion)
	}
	return fmt.Errorf("open the database cloned from %s: %w", remedy.PrintedValue(redactRemoteURL(plan.SyncRemote)), err)
}

// warmUpProxiedClone opens the cloned database through the proxied provider
// and compares the project identity it carries with metadata.json's.
func warmUpProxiedClone(ctx context.Context, beadsDir, wantProjectID string) error {
	provider, err := newProxiedServerUOWProviderAdopting(ctx, beadsDir, "")
	if err != nil {
		return err
	}
	defer func() { _ = provider.Close(ctx) }()
	verifier, err := proxiedInitVerifier(provider)
	if err != nil {
		return err
	}
	identity, err := verifier.VerifyIdentity(ctx, issueops.VerifyIdentityRequest{})
	if err != nil {
		return fmt.Errorf("read the cloned database's project identity: %w", err)
	}
	return proxiedCloneIdentityMismatch(beadsDir, wantProjectID, identity.ProjectID)
}

// proxiedCloneIdentityMismatch refuses a clone whose project identity is not
// the one metadata.json records: the remote holds another project's
// database. Nothing to compare (either id empty) is no mismatch.
func proxiedCloneIdentityMismatch(beadsDir, want, got string) error {
	if want == "" || got == "" || want == got {
		return nil
	}
	dbDir := "<root>/<db>"
	if cfg, err := configfile.LoadForDiscovery(beadsDir); err == nil && cfg != nil {
		if _, dir, err := proxiedBootstrapTarget(beadsDir, cfg.GetDoltDatabase()); err == nil {
			dbDir = remedy.PrintedValue(dir)
		}
	}
	// Every value precedes the first bd command in the text: the remedy
	// census (internal/remedy) refuses a clone-controlled value pasted into a
	// command without a shell-word printer, and these are prose, not
	// arguments.
	return fmt.Errorf("the cloned database at %s belongs to another project: its project id is %s, and %s records %s, "+
		"so the remote holds another project's history. To recover, stop the server (bd dolt stop), move that "+
		"directory aside, point sync.remote (or git origin) at this project's Dolt remote, and re-run bd bootstrap",
		dbDir, remedy.PrintedValue(got), configfile.ConfigFileName, remedy.PrintedValue(want))
}

// saveProxiedMetadataIfChanged writes metadata.json only when what it would
// write differs from what is there in meaning. A joining clone's
// metadata.json is the team's tracked file, and bootstrap must leave `git
// status` clean: a file that omits a default bootstrap fills in (backend, the
// legacy database placeholder) is left as it is.
func saveProxiedMetadataIfChanged(beadsDir string, cfg *configfile.Config) error {
	if existing, err := configfile.LoadForDiscovery(beadsDir); err == nil && existing != nil {
		want, have := *cfg, *existing
		normalize := func(c *configfile.Config) {
			// Config.Save drops an absolute dolt_data_dir.
			if filepath.IsAbs(c.DoltDataDir) {
				c.DoltDataDir = ""
			}
			if c.Backend == "" {
				c.Backend = configfile.BackendDolt
			}
			if c.Database == "" || c.Database == beads.CanonicalDatabaseName {
				c.Database = "dolt"
			}
		}
		normalize(&want)
		normalize(&have)
		if reflect.DeepEqual(want, have) {
			return nil
		}
	}
	return cfg.Save(beadsDir)
}

// proxiedBootstrapWritesSyncRemote reports whether bootstrap records
// sync.remote in a proxied-server workspace's config.yaml: only when the file
// is new or git does not track it. A tracked config.yaml is the team's, and
// the URL was derivable from it or from git origin, which is how bootstrap
// found it.
func proxiedBootstrapWritesSyncRemote(beadsDir string, configExisted bool) bool {
	return !configExisted || !gitTracksBeadsConfig(beadsDir)
}
