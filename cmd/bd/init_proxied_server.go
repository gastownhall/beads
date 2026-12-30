package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/domain"
	domaingit "github.com/steveyegge/beads/internal/storage/domain/git"
	"github.com/steveyegge/beads/internal/storage/fs"
	"github.com/steveyegge/beads/internal/storage/git"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

type initProxiedServerInput struct {
	prefix                 string
	database               string
	roleFlag               string
	initRemote             string
	initRemoteChanged      bool
	destroyToken           string
	serverConfigPath       string
	serverLogPath          string
	serverRootPath         string
	serverProxyPort        int
	serverProxyIdleTimeout time.Duration
	externalConfig         *configfile.ExternalDoltConfig
	quiet                  bool
	stealth                bool
	skipHooks              bool
	skipAgents             bool
	keepHomeClean          bool // see guardInitInHomeDir
	reinitLocal            bool
	contributor            bool
	team                   bool
	teamServer             bool
	fromJSONL              bool
	nonInteractive         bool
	noAdopt                bool // --no-adopt: never derive a remote from git origin (GH#6099)
	assumeYes              bool // --yes: consent to adopting git origin's Dolt history (GH#6099)
	discardRemote          bool // --discard-remote (ADR-0002)
	force                  bool // --force, the deprecated alias already folded into reinitLocal
	// destroyTokenPrefix is the --prefix input the destroy confirmation
	// derives the expected token from, as on the direct route (runInit's
	// destroyTokenPrefix): before config/dirname fallback and normalization.
	destroyTokenPrefix string
}

func runInitProxiedServer(cmd *cobra.Command, ctx context.Context, in initProxiedServerInput) error {
	if in.fromJSONL {
		return fmt.Errorf("--from-jsonl is not supported with --proxied-server")
	}
	if in.contributor {
		return fmt.Errorf("--contributor is not supported with --proxied-server")
	}
	if in.team {
		return fmt.Errorf("--team is not supported with --proxied-server")
	}

	// Preflight the external dolt binary before any .beads/ write below
	// (checkExistingBeadsData onward). This only applies to managed
	// proxied-server mode (in.externalConfig == nil): external mode talks
	// to a remote/pre-existing dolt sql-server over the network and never
	// spawns a local dolt binary, so it has nothing to preflight here.
	// Failing here means a missing/broken dolt, or one older than
	// doltversion.RequiredMin, produces a clean preflight error instead of
	// a half-initialized .beads/ directory from a later failure in
	// newManagedProxiedServerUOWProvider.
	//
	// Shares resolveAndProbeDolt (uow_factory.go) with
	// newManagedProxiedServerUOWProvider, which this same `bd init
	// --proxied-server` invocation goes on to call a few lines below via
	// newProxiedServerUOWProviderInitializing: the shared doltVersionWarnOnce means the
	// version advisory prints at most once for the command, not once per
	// call site.
	if in.externalConfig == nil {
		// in.quiet, not the global quietFlag: init's local --quiet shadows
		// the persistent flag, so the global is false under `bd init -q`.
		if _, err := resolveAndProbeDolt(ctx, "bd init --proxied-server", in.quiet || quietFlag); err != nil {
			return err
		}
	}

	if err := config.Initialize(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to initialize config: %v\n", err)
	}

	if !in.initRemoteChanged {
		if _, err := resolveSyncRemoteChecked(); err != nil {
			return err
		}
	}

	// --reinit-local bypasses the local data-safety guard only (ADR-0002), and
	// only on a managed-local workspace, whose database bd owns: the destroy
	// confirmation below (runProxiedReinitLocal) takes its place. Elsewhere
	// the database belongs to a server bd does not own, or to
	// beads-team-server, and the guard keeps refusing, saying why.
	if initBeadsDir := resolveInitBeadsDir(); !in.reinitLocal || !proxiedInitManagedLocal(in, initBeadsDir) {
		if err := checkExistingBeadsData(in.prefix); err != nil {
			if in.reinitLocal && errors.Is(err, errWorkspaceAlreadyInitialized) {
				return proxiedReinitLocalRefusal(initBeadsDir, proxiedInitTopology(in, initBeadsDir))
			}
			return err
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %v", err)
	}

	fsProvider := fs.NewFileSystemProvider(cwd, newBeadsDirTemplates(), newInitFileSystemAdapters(cwd))
	fsUseCase := fsProvider.BeadsDirFSUseCase()
	gitUC := git.NewGitProvider(cwd).GitUseCase()

	prefix, err := resolveInitPrefix(in.prefix)
	if err != nil {
		return err
	}

	proxiedInit, err := fsUseCase.ResolveProxiedInit(ctx, domain.ResolveProxiedInitParams{
		Prefix: prefix,
		DBFlag: in.database,
	})
	if err != nil {
		return fmt.Errorf("resolving proxied init: %v", err)
	}
	beadsDir, hasExplicitBeadsDir := proxiedInit.BeadsDir, proxiedInit.HasExplicit
	dbName, projectID := proxiedInit.DBName, proxiedInit.ProjectID
	beadsDirIsLocal := proxiedInit.IsLocal
	useLocalBeads := !hasExplicitBeadsDir || beadsDirIsLocal
	in.teamServer = proxiedInitTeamServer(in.teamServer, proxiedInit.Existing)

	if in.teamServer && proxiedInit.DBNameDerived {
		return fmt.Errorf(
			"--team-server requires --database (or an existing .beads/metadata.json naming the database): bd cannot guess the name of the bts-provisioned database (guessed %q from the prefix)",
			dbName)
	}

	if strings.Contains(filepath.Clean(cwd), string(filepath.Separator)+".beads"+string(filepath.Separator)) ||
		strings.HasSuffix(filepath.Clean(cwd), string(filepath.Separator)+".beads") {
		return fmt.Errorf("cannot initialize bd inside a .beads directory\nCurrent directory: %s", cwd)
	}

	// Cross-boundary safety (bd-q83 / ADR 0002), on a managed-local
	// workspace: resolve and probe the remote and route it through
	// CheckRemoteSafety BEFORE any workspace write below, as runInit's early
	// block does. External and team-server workspaces keep their handling.
	managedLocal := proxiedInitManagedLocal(in, beadsDir)
	var remote proxiedInitRemote
	if managedLocal {
		_, dbDir, err := proxiedBootstrapTarget(beadsDir, dbName)
		if err != nil {
			return fmt.Errorf("resolve proxied server root: %w", err)
		}
		if remote, err = decideProxiedInitRemote(ctx, cwd, in, prefix, dbDir); err != nil {
			return err
		}
		if in.reinitLocal {
			release, err := runProxiedReinitLocal(ctx, beadsDir, dbName, in)
			if err != nil {
				return err
			}
			defer release()
		}
	}

	if in.stealth {
		if err := fsUseCase.SetupStealthMode(ctx, !in.quiet); err != nil {
			return fmt.Errorf("setting up stealth mode: %v", err)
		}
		in.skipHooks = true
	}

	if !hasExplicitBeadsDir {
		// Bootstrap routing is handled separately in follow-up #6460.
		res, err := gitUC.EnsureGitRepo(ctx)
		if err != nil {
			return fmt.Errorf("failed to initialize git repository: %v", err)
		}
		if res.DidInit && !in.quiet {
			fmt.Printf("  %s Initialized git repository\n", ui.RenderPass("✓"))
		}
	}

	metadataBody, err := composeProxiedServerMetadataJSON(proxiedMetadataInputs{
		existing:   proxiedInit.Existing,
		dbName:     dbName,
		projectID:  projectID,
		teamServer: in.teamServer,
	})
	if err != nil {
		return fmt.Errorf("composing metadata.json: %v", err)
	}
	configYAMLBody := proxiedInitConfigYAMLBody(beadsDir)

	clientInfo, err := buildProxiedServerClientInfo(in.serverRootPath, in.serverConfigPath, in.serverLogPath, in.serverProxyPort, in.serverProxyIdleTimeout, in.externalConfig)
	if err != nil {
		return err
	}

	fsParams := domain.InitializeBeadsDirParams{
		MetadataJSONBody:        metadataBody,
		ConfigYAMLBody:          configYAMLBody,
		ProxiedServerClientInfo: clientInfo,
		SetNoCOW:                true,
		WriteProjectGitignore:   useLocalBeads && beadsDirIsLocal && !in.keepHomeClean,
	}
	if useLocalBeads {
		fsParams.LocalVersion = Version
	}

	fsResult, err := fsUseCase.InitializeBeadsDir(ctx, fsParams)
	if err != nil {
		return fmt.Errorf("initializing .beads directory: %v", err)
	}
	if fsResult.NoCOWErr != nil && !in.quiet {
		fmt.Fprintf(os.Stderr, "Warning: failed to set FS_NOCOW_FL on %s: %v\n", beadsDir, fsResult.NoCOWErr)
	}
	if fsResult.LocalVersionErr != nil && !in.quiet {
		fmt.Fprintf(os.Stderr, "Warning: failed to initialize version tracking: %v\n", fsResult.LocalVersionErr)
	}

	// A remote the safety decision adopted is cloned into the proxied root
	// now that the workspace files name it; the open below then serves the
	// clone and adopts the identity it carries.
	cloned, err := cloneProxiedInitRemote(ctx, beadsDir, dbName, remote, in.quiet)
	if err != nil {
		return err
	}

	// Initializing, not Adopting: init is the one open allowed to create the
	// managed-local store (every other open refuses an empty root).
	// init's own --quiet also silences the open's advisories (the account
	// audit is kept for a later command that shows them).
	initOpts := cliProxiedOptions("", proxiedopen.AdoptWorkspaceIdentity, proxiedopen.AllowFreshStore, nil)
	if in.quiet {
		initOpts.Advisory = nil
	}
	initUOWProvider, err := proxiedopen.Open(ctx, beadsDir, initOpts)
	if err != nil {
		return proxiedInitOpenError(err, cloned, remote.url)
	}
	defer func() { _ = initUOWProvider.Close(ctx) }()

	remoteURL := remote.url
	if !managedLocal {
		remoteURL = resolveProxiedInitRemoteURL(ctx, cwd, in)
	}

	// Unlike the origin lookup above, ComputeRepoID and GetCloneID still inherit
	// Git routing: under an inherited GIT_DIR/GIT_WORK_TREE, repo_id and clone_id
	// can describe a different repository than remoteURL, or fail to resolve.
	var repoID, cloneID string
	if id, err := beads.ComputeRepoID(); err == nil {
		repoID = id
	} else if !in.quiet {
		fmt.Fprintf(os.Stderr, "Warning: could not compute repository ID: %v\n", err)
	}
	if id, err := beads.GetCloneID(); err == nil {
		cloneID = id
	} else if !in.quiet {
		fmt.Fprintf(os.Stderr, "Warning: could not compute clone ID: %v\n", err)
	}

	// The order is VERIFY, then bootstrap or adopt: Bootstrapper REFUSES an
	// already-identified substrate, and asking first is how a front door tells a
	// re-init from the collision that guard exists for.
	verifier, err := proxiedInitVerifier(initUOWProvider)
	if err != nil {
		return HandleError("%v", err)
	}

	adoptedPrefix, adoptedProjectID := prefix, projectID
	if in.teamServer {
		// bts owns the shared database: adopt identity and write nothing — no
		// identity, no tracking metadata (repo_id/clone_id are per-clone
		// fingerprints; last-init-wins overwrites feed false cross-project
		// mismatch diagnostics), no Dolt remote.
		adoptedPrefix, adoptedProjectID, err = adoptTeamServerIdentity(ctx, verifier, dbName, prefix, in.prefix != "", projectID)
		if err != nil {
			return HandleError("%v", err)
		}
	} else {
		existing, err := verifier.VerifyIdentity(ctx, issueops.VerifyIdentityRequest{})
		if err != nil {
			return HandleError("reading project identity from database %q: %v", dbName, err)
		}
		switch {
		case existing.Prefix != "" || existing.ProjectID != "":
			// Another rig — or an earlier init — already identified this
			// database. ADOPT it: this route used to rewrite the prefix and the
			// project id every time, which renamed the ids a co-tenant was
			// about to mint.
			adoptedPrefix, adoptedProjectID = existing.Prefix, existing.ProjectID
			if !in.quiet {
				fmt.Printf("  %s Adopted project identity from existing database\n", ui.RenderPass("✓"))
			}
		default:
			bootstrapper, err := proxiedBootstrapper(initUOWProvider)
			if err != nil {
				return HandleError("%v", err)
			}
			result, err := bootstrapper.Bootstrap(ctx, issueops.BootstrapRequest{
				Prefix:    prefix,
				ProjectID: projectID,
			})
			if err != nil {
				return HandleError("bootstrap project: %v", err)
			}
			adoptedPrefix, adoptedProjectID = result.Prefix, result.ProjectID
		}

		// The per-clone tracking state is written on EVERY init, adopt or not,
		// which is why it is not on the role: a fresh clone of an
		// already-identified database needs its own fingerprints precisely
		// because it bootstrapped nothing.
		if err := recordProxiedInitTrackingState(ctx, initUOWProvider, repoID, cloneID); err != nil {
			return HandleError("%v", err)
		}

		// The Dolt remote is configured SEPARATELY from the identity, the way
		// the direct route has always configured it: folding them into one call
		// is what let a remote that could not be created fail a bootstrap that
		// had already succeeded.
		if remoteURL != "" {
			if err := configureProxiedInitDoltRemote(ctx, initUOWProvider, remoteURL); err != nil {
				return HandleError("%v", err)
			}
		}
	}

	// metadata.json was written with a locally-minted project id before any
	// DB connection existed; the adopted id must replace it before the tail
	// git-commits .beads/. A database cloned from the remote carries the
	// remote's identity, which this workspace now shares.
	if (in.teamServer || cloned) && adoptedProjectID != "" && adoptedProjectID != projectID {
		fileCfg, err := configfile.Load(beadsDir)
		if err != nil || fileCfg == nil {
			return HandleError("failed to reload %s to adopt the provisioned project identity: %v", configfile.ConfigFileName, err)
		}
		fileCfg.ProjectID = adoptedProjectID
		if err := fileCfg.Save(beadsDir); err != nil {
			return HandleError("failed to save the provisioned project identity to %s: %v", configfile.ConfigFileName, err)
		}
	}

	// Record the remote as sync.remote, as direct init does, so a fresh clone
	// of this repository bootstraps from it (managed-local only: external and
	// team-server workspaces keep their handling).
	if managedLocal {
		if err := persistInitSyncRemote(beadsDir, in.initRemote, remote.url, cloned, remote.url != "" && remote.source != initSyncRemoteNone, remote.derived); err != nil {
			return fmt.Errorf("failed to persist sync.remote to config.yaml: %v", err)
		}
	}

	return runInitProxiedServerTail(cmd, ctx, in, runInitTailContext{
		workDir:       cwd,
		beadsDir:      beadsDir,
		prefix:        adoptedPrefix,
		dbName:        dbName,
		useLocalBeads: useLocalBeads,
		remoteURL:     remoteURL,
		fsUseCase:     fsUseCase,
		gitUC:         gitUC,
	})
}

// proxiedInitCommitParams is the bootstrap commit of the proxied-server tail
// in workDir, staging what direct init does (commitEmbeddedInitArtifacts). A
// workspace that sets gitignore.manage: false gets bd's own .beads files by name
// (initTrackedBeadsPaths) instead of the whole directory, and keeps its project
// .gitignore out of the commit, since bd did not change it.
func proxiedInitCommitParams(workDir string) domain.CommitInitArtifactsParams {
	params := domain.CommitInitArtifactsParams{
		BeadsDir: ".beads/",
		OptionalPaths: []string{
			config.SafeAgentsFile(),
			filepath.Join(".claude", "settings.json"),
			"CLAUDE.md",
		},
		Message:   "bd init: initialize beads issue tracking",
		NoVerify:  true,
		SkipHooks: true,
	}
	if config.GitignoreManaged(filepath.Join(workDir, ".beads")) {
		params.OptionalPaths = append(params.OptionalPaths, ".gitignore")
	} else {
		params.BeadsPaths = initTrackedBeadsPaths()
	}
	return params
}

func resolveInitPrefix(flagPrefix string) (string, error) {
	prefix := flagPrefix
	if prefix == "" {
		prefix = config.GetString("issue-prefix")
	}
	if prefix == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("failed to get current directory: %v", err)
		}
		prefix = filepath.Base(cwd)
	}
	prefix = strings.TrimLeft(prefix, ".")
	prefix = strings.TrimRight(prefix, "-")
	prefix = strings.ReplaceAll(prefix, ".", "_")
	if len(prefix) > 0 && !((prefix[0] >= 'a' && prefix[0] <= 'z') || (prefix[0] >= 'A' && prefix[0] <= 'Z') || prefix[0] == '_') {
		prefix = "bd_" + prefix
	}
	return prefix, nil
}

func resolveProxiedInitRemoteURL(ctx context.Context, workDir string, in initProxiedServerInput) string {
	url, source := resolveInitConfiguredSyncRemote(in.initRemote, in.initRemoteChanged, resolveSyncRemote)
	if url != "" {
		return url
	}
	if source != initSyncRemoteNone {
		return ""
	}
	// Under keepHomeClean the repository around the home is not the project's,
	// so its origin is not this workspace's remote (see guardInitInHomeDir).
	// --no-adopt / BD_NO_REMOTE_ADOPT: no remote is derived from origin.
	if !in.stealth && !in.keepHomeClean && !initSkipsDerivedRemote(in.noAdopt) {
		// Origin belongs to the selected project, independently of Beads storage.
		gitUC := domain.NewGitUseCase(workDir, domaingit.NewInitGitRepository(workDir))
		if originURL, err := gitUC.OriginRemoteURL(ctx); err == nil && originURL != "" {
			return normalizeRemoteURL(originURL)
		}
	}
	return ""
}

// proxiedInitVerifier and proxiedBootstrapper hand back the two identity
// surfaces through the provider's own capability accessors.
//
// They are asked for SEPARATELY, and team-server mode is what that separation
// is for: it holds a verifier and never obtains a bootstrapper, so the path bd
// must not write on cannot reach the write.
func proxiedInitVerifier(provider uow.UnitOfWorkProvider) (issueops.InitVerifier, error) {
	src, ok := provider.(uow.InitVerifierSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the identity-read surface", provider)
	}
	return src.InitVerifier()
}

func proxiedBootstrapper(provider uow.UnitOfWorkProvider) (issueops.Bootstrapper, error) {
	src, ok := provider.(uow.BootstrapperSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the identity-seeding surface", provider)
	}
	return src.Bootstrapper()
}

// recordProxiedInitTrackingState seeds the per-clone bookkeeping: the
// repository and clone fingerprints, the synced-at marker and the recorded
// binary version.
//
// It is separate from the identity because its LIFETIME is: the identity is
// written once and then adopted forever, while these four describe the clone
// running init and are refreshed every time it runs. In the refusable one-time
// write, a re-init on a shared database would silently stop recording them.
func recordProxiedInitTrackingState(ctx context.Context, provider uow.UnitOfWorkProvider, repoID, cloneID string) error {
	return uow.RunTx(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		cfg := uw.ConfigUseCase()
		// An absent fingerprint is recorded as nothing rather than as "": an
		// empty row reads back to cross-project verification as a clone whose
		// fingerprint failed to compute.
		if repoID != "" {
			if err := cfg.SetMetadata(ctx, "repo_id", repoID); err != nil {
				return "", fmt.Errorf("record repo_id: %w", err)
			}
		}
		if cloneID != "" {
			if err := cfg.SetMetadata(ctx, "clone_id", cloneID); err != nil {
				return "", fmt.Errorf("record clone_id: %w", err)
			}
		}
		if err := cfg.SetMetadata(ctx, "last_import_time", time.Now().UTC().Format(time.RFC3339)); err != nil {
			return "", fmt.Errorf("record last_import_time: %w", err)
		}
		if err := cfg.SetLocalMetadata(ctx, workapi.MetadataKeyVersion, Version); err != nil {
			return "", fmt.Errorf("record bd_version: %w", err)
		}
		return "bd init", nil
	})
}

// configureProxiedInitDoltRemote adds the sync remote, skipping a name that is
// already taken.
func configureProxiedInitDoltRemote(ctx context.Context, provider uow.UnitOfWorkProvider, remoteURL string) error {
	return uow.RunTx(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		remotes, err := uw.DoltRemoteUseCase().ListRemotes(ctx)
		if err != nil {
			return "", fmt.Errorf("list remotes: %w", err)
		}
		for _, r := range remotes {
			if r.Name == "origin" {
				return "", nil
			}
		}
		if err := uw.DoltRemoteUseCase().CreateRemote(ctx, "origin", remoteURL); err != nil {
			return "", fmt.Errorf("create remote origin: %w", err)
		}
		return "", nil
	})
}

// adoptTeamServerIdentity reads the bts-provisioned identity out of the shared
// database, following the gateway contract: adopt if present, hard error if
// absent — bd never writes identity in team-server mode.
//
// ABSENT means "unprovisioned, tell them to run bts init" and UNREADABLE means
// "the connection failed, say so"; keeping those apart is the InitVerifier
// role's promise. The two markers arrive as ONE snapshot, so the prefix and the
// project id cannot come from either side of a concurrent write.
func adoptTeamServerIdentity(ctx context.Context, verifier issueops.InitVerifier, dbName, localPrefix string, prefixIsExplicit bool, localProjectID string) (prefix, projectID string, err error) {
	identity, readErr := verifier.VerifyIdentity(ctx, issueops.VerifyIdentityRequest{})
	if _, err := resolveInitIssuePrefix(true, identity.Prefix, dbName, localPrefix, readErr); err != nil {
		if readErr == nil {
			return "", "", fmt.Errorf(
				"database %q has no project identity (config.issue_prefix) — provision it with 'bts init' (or heal an older bts database with 'bts migrate')",
				dbName)
		}
		return "", "", err
	}
	// An explicit --prefix that disagrees must not be silently ignored; a
	// merely derived prefix adopts silently.
	if prefixIsExplicit && identity.Prefix != localPrefix {
		return "", "", fmt.Errorf(
			"--prefix %q conflicts with issue_prefix %q provisioned in database %q; omit --prefix to adopt the provisioned one",
			localPrefix, identity.Prefix, dbName)
	}

	adoptedID, _, err := resolveInitProjectID(true, localProjectID, identity.ProjectID, dbName, readErr)
	if err != nil {
		if readErr == nil {
			return "", "", fmt.Errorf(
				"database %q has no project identity (metadata._project_id) — provision it with 'bts init' (or heal an older bts database with 'bts migrate')",
				dbName)
		}
		return "", "", err
	}
	return identity.Prefix, adoptedID, nil
}

type proxiedMetadataInputs struct {
	existing   *configfile.Config // metadata.json as init found it; nil when there is none
	dbName     string
	projectID  string
	teamServer bool
}

// composeProxiedServerMetadataJSON renders the metadata.json init writes,
// starting from the workspace's existing file. It sets only what this route
// owns (backend, mode, database name, identity, the team-server marker, and
// `database` when it is unset or the legacy beads.db, as the direct route
// does) and keeps the rest. metadata.json is tracked, and init is the remedy
// every refused open names (proxiedFreshStoreRefusal), so rewriting the file
// from defaults made that remedy commit a revert of the team's file, and it
// dropped the dolt_data_dir or absolute database that chose the root the
// refusal named. An absolute dolt_data_dir stays too: Config.Save drops one
// so that bd never puts a machine path into the tracked file (GH#2251), but
// this one is already there, and dropping it would move every clone's root.
func composeProxiedServerMetadataJSON(in proxiedMetadataInputs) ([]byte, error) {
	cfg := configfile.DefaultConfig()
	if in.existing != nil {
		existing := *in.existing
		cfg = &existing
	}
	cfg.Backend = configfile.BackendDolt
	if cfg.Database == "" || cfg.Database == beads.CanonicalDatabaseName {
		cfg.Database = "dolt"
	}
	cfg.DoltDatabase = in.dbName
	cfg.DoltMode = configfile.DoltModeProxiedServer
	cfg.ProjectID = in.projectID
	cfg.DoltTeamServer = in.teamServer

	return json.MarshalIndent(cfg, "", "  ")
}

// proxiedInitConfigYAMLBody is the config.yaml init writes: the template for
// a workspace that has none, and nothing (InitializeBeadsDir then leaves the
// file alone) for one that does. config.yaml is tracked team configuration,
// so a re-init keeps it, as createConfigYaml keeps it on the direct route.
func proxiedInitConfigYAMLBody(beadsDir string) []byte {
	if _, err := os.Stat(filepath.Join(beadsDir, "config.yaml")); err == nil {
		return nil
	}
	return renderInitConfigYAML()
}

// proxiedInitTeamServer is the team-server posture init runs with: the
// --team-server flag, or a workspace whose metadata.json is already
// team-server managed. Without the flag, init on such a workspace used to
// rewrite the file as bd-managed, so its open treated a database
// beads-team-server owns as bd's to migrate, and init wrote bd's tracking
// rows into it. Leaving team-server management takes an edit of
// metadata.json, as the proxied-server mode migration already requires
// (migrate_dolt_mode.go).
func proxiedInitTeamServer(flag bool, existing *configfile.Config) bool {
	return flag || (existing != nil && existing.IsTeamServerManaged())
}

func buildProxiedServerClientInfo(rootPath, configPath, logPath string, port int, idleTimeout time.Duration, external *configfile.ExternalDoltConfig) (*configfile.ProxiedServerClientInfo, error) {
	if rootPath == "" && configPath == "" && logPath == "" && port == 0 && idleTimeout == 0 && external == nil {
		return nil, nil
	}
	clean := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("buildProxiedServerClientInfo: path %q is not absolute", p)
		}
		return filepath.Clean(p), nil
	}
	rootAbs, err := clean(rootPath)
	if err != nil {
		return nil, err
	}
	configAbs, err := clean(configPath)
	if err != nil {
		return nil, err
	}
	logAbs, err := clean(logPath)
	if err != nil {
		return nil, err
	}
	if external != nil {
		if err := external.Validate(); err != nil {
			return nil, fmt.Errorf("buildProxiedServerClientInfo: %w", err)
		}
	}
	return &configfile.ProxiedServerClientInfo{
		RootPath:    rootAbs,
		ConfigPath:  configAbs,
		LogPath:     logAbs,
		Port:        port,
		IdleTimeout: idleTimeout,
		External:    external,
	}, nil
}

type runInitTailContext struct {
	workDir       string
	beadsDir      string
	prefix        string
	dbName        string
	useLocalBeads bool
	remoteURL     string
	fsUseCase     domain.BeadsDirFSUseCase
	gitUC         domain.GitUseCase
}

func runInitProxiedServerTail(cmd *cobra.Command, ctx context.Context, in initProxiedServerInput, t runInitTailContext) error {
	gitUC := t.gitUC
	if t.workDir != "" {
		// Only the selected tail uses this scope; earlier bootstrap keeps its provider.
		// NewInitGitRepository runs `git rev-parse --git-dir` with Dir=workDir and
		// scrubbed routing, so dropping discovery ceilings can select a containing
		// parent repository, matching the role adapter's scrubbed reads and writes.
		gitUC = domain.NewGitUseCase(t.workDir, domaingit.NewInitGitRepository(t.workDir))
	}
	// One probe answers both the role gate and the artifact gates: gitUC is the
	// scrubbed selected-directory repository whenever workDir is set, and the
	// supplied use case otherwise, so a separate role probe could only repeat it.
	// Under keepHomeClean the repository it can find encloses the home instead
	// of holding the project, so the tail treats the home as outside every
	// repository: no role, no fork exclude, no upstream advice and no bootstrap
	// commit, which would stage the legacy ~/.beads and the home's agent files
	// into it (see guardInitInHomeDir). RunE sets skipHooks for the same case,
	// which also covers a colocated jj repository.
	isRepo := !in.keepHomeClean && gitUC.IsGitRepo(ctx)

	if isRepo {
		role := in.roleFlag
		if role == "" {
			role = "maintainer"
		}
		_, hasRole, _ := gitUC.BeadsRole(ctx)
		if !hasRole || in.roleFlag != "" {
			if err := gitUC.SetBeadsRole(ctx, role); err != nil && !in.quiet {
				fmt.Fprintf(os.Stderr, "Warning: failed to set beads.role: %v\n", err)
			}
		}
	}

	setupExclude, _ := cmd.Flags().GetBool("setup-exclude")
	if setupExclude {
		if err := t.fsUseCase.SetupForkExclude(ctx, !in.quiet); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to configure git exclude: %v\n", err)
		}
	} else if !in.stealth && isRepo {
		if isFork, upstreamURL, _ := gitUC.DetectFork(ctx); isFork {
			if in.nonInteractive {
				if err := t.fsUseCase.SetupForkExclude(ctx, !in.quiet); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to configure git exclude: %v\n", err)
				}
			} else {
				shouldExclude, err := promptForkExclude(upstreamURL, in.quiet)
				if err != nil && isCanceled(err) {
					fmt.Fprintln(os.Stderr, "Setup canceled.")
					return errCanceled()
				}
				if shouldExclude {
					if err := t.fsUseCase.SetupForkExclude(ctx, !in.quiet); err != nil {
						fmt.Fprintf(os.Stderr, "Warning: failed to configure git exclude: %v\n", err)
					}
				}
			}
		}
	}

	if !in.skipHooks {
		isJJ := gitUC.IsJujutsuRepo(ctx)
		isColocated := gitUC.IsColocatedJJGit(ctx)
		switch {
		case isJJ && !isColocated:
			// The install arm below took over the hook-status gate that used to
			// wrap this whole switch. Keep it here too, or a pure-JJ repo with
			// current hooks starts re-printing the alias hint on every init.
			if !in.quiet && (!hooksInstalled() || hooksNeedUpdate()) {
				printJJAliasInstructions()
			}
		case isColocated || isRepo:
			// Resolve only an eligible Git branch, never skip/pure-JJ/nonrepo paths.
			hookFS, hooks, err := withInitHooks(t.fsUseCase, t.workDir, t.beadsDir)
			if err != nil {
				if !in.quiet {
					fmt.Fprintf(os.Stderr, "\n%s Failed to resolve git hooks: %v\n", ui.RenderWarn("⚠"), err)
				}
			} else if !skipUnmanagedInitHooks(hooks, in.quiet) && (!hooks.installed() || hooks.needsUpdate()) {
				if hooks.installed() && !in.quiet {
					fmt.Printf("  Updating hooks to version %s...\n", Version)
				}
				if isColocated {
					if err := hookFS.InstallJJHooks(ctx); err != nil && !in.quiet {
						fmt.Fprintf(os.Stderr, "\n%s Failed to install jj hooks: %v\n", ui.RenderWarn("⚠"), err)
					} else if !in.quiet {
						fmt.Printf("  Hooks installed (jujutsu mode - no staging)\n")
						warnHookPATHBinary()
					}
				} else {
					hooksParams := domain.HooksInstallParams{HookNames: managedHookNames, BeadsHooks: true}
					if err := hookFS.InstallGitHooks(ctx, hooksParams); err != nil && !in.quiet {
						fmt.Fprintf(os.Stderr, "\n%s Failed to install git hooks to .beads/hooks/: %v\n", ui.RenderWarn("⚠"), err)
					} else if !in.quiet {
						fmt.Printf("  Hooks installed to: .beads/hooks/\n")
						warnHookPATHBinary()
					}
				}
			}
		}
	}

	if !in.stealth && !in.skipAgents {
		agentsTemplate, _ := cmd.Flags().GetString("agents-template")
		agentsProfileStr, _ := cmd.Flags().GetString("agents-profile")
		agentsFile, _ := cmd.Flags().GetString("agents-file")
		if agentsFile != "" {
			if err := config.ValidateAgentsFile(agentsFile); err != nil {
				return HandleError("invalid --agents-file: %v", err)
			}
			if err := t.fsUseCase.SetYAMLConfig(ctx, "agents.file", agentsFile); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to persist agents.file to config: %v\n", err)
			}
		}
		resolvedAgentsFile := agentsFile
		if resolvedAgentsFile == "" {
			resolvedAgentsFile = config.SafeAgentsFile()
		}
		isBare := gitUC.IsBareGitRepo(ctx)
		if isBare {
			if !in.quiet {
				fmt.Printf("  Skipping %s generation in bare repository\n", resolvedAgentsFile)
			}
		} else {
			_ = t.fsUseCase.AddAgentsInstructions(ctx, domain.AgentsFileParams{
				File:         resolvedAgentsFile,
				Verbose:      !in.quiet,
				TemplatePath: agentsTemplate,
				Profile:      agentsProfileStr,
				HasRemote:    t.remoteURL != "",
				NoPush:       config.GetBool("no-push"),
			})
			// As in direct init: --quiet drops the installer's progress,
			// a failure still reaches stderr.
			if err := t.fsUseCase.InstallClaudeProject(ctx, in.stealth, in.quiet); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to setup Claude hooks: %v\n", err)
			}
		}
	}

	if !in.stealth && isRepo && t.useLocalBeads {
		commitResult, err := gitUC.CommitInitArtifacts(ctx, proxiedInitCommitParams(t.workDir))
		switch {
		case err != nil && !in.quiet:
			fmt.Fprintf(os.Stderr, "Warning: failed to commit beads files: %v\n", err)
		case err == nil && commitResult.DidCommit && !in.quiet:
			fmt.Printf("  %s Committed beads files to git\n", ui.RenderPass("✓"))
		}
	}

	if isRepo && !in.quiet {
		if gitUC.HasAnyRemotes(ctx) && !gitUC.HasUpstream(ctx) {
			fmt.Fprintf(os.Stderr, "\n%s Git upstream not configured\n", ui.RenderWarn("⚠"))
			fmt.Fprintf(os.Stderr, "  For sync workflows, set your upstream with:\n")
			fmt.Fprintf(os.Stderr, "  %s\n\n", ui.RenderAccent("git remote add upstream <repo-url>"))
		}
		if !in.stealth && !in.initRemoteChanged && t.remoteURL == "" {
			printInitNoDoltRemoteWarning(false)
		}
	}

	if in.quiet {
		return nil
	}
	fmt.Printf("\n%s bd initialized successfully!\n\n", ui.RenderPass("✓"))
	fmt.Printf("  Backend: %s\n", ui.RenderAccent(configfile.BackendDolt))
	fmt.Printf("  Mode: %s\n", ui.RenderAccent("proxied-server"))
	fmt.Printf("  Database: %s\n", ui.RenderAccent(t.dbName))
	fmt.Printf("  Issue prefix: %s\n", ui.RenderAccent(t.prefix))
	fmt.Printf("  Issues will be named: %s\n\n", ui.RenderAccent(t.prefix+"-<hash> (e.g., "+t.prefix+"-a3f2dd)"))
	fmt.Printf("Run %s to get started.\n\n", ui.RenderAccent("bd quickstart"))
	return nil
}
