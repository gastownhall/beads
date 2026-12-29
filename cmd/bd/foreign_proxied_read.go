package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/endpointtrust"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/backends"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/internal/workspacegate"
)

// openExternalDependencyProject opens an external: dependency's project for
// reading. A proxied-server project has no direct store (the factories refuse
// it, errProxiedStoreUnrouted), so it is read through its own proxy; every
// other project opens through openForeignStore.
func openExternalDependencyProject(ctx context.Context, projectRoot string) (externaldeps.ProjectStore, error) {
	beadsDir := filepath.Join(projectRoot, ".beads")
	cfg, err := admitForeignWorkspace(beadsDir)
	if err != nil {
		return nil, err
	}
	if cfg != nil && !backends.Registered(cfg.GetBackend()) && cfg.IsDoltProxiedServerMode() {
		return openForeignProxiedReader(ctx, beadsDir, cfg)
	}
	return openForeignStore(ctx, beadsDir, foreignRead)
}

// openForeignProxiedReader opens the proxied-server workspace at beadsDir,
// which admitForeignWorkspace admitted with metadata cfg, in the preview
// posture: the open creates no database, applies no migration and journals
// nothing. It starts the project's proxy when none is running, as bd run there
// would. The returned store holds the project's workspace gates until Close.
func openForeignProxiedReader(ctx context.Context, beadsDir string, cfg *configfile.Config) (_ externaldeps.ProjectStore, retErr error) {
	// The literal dolt_database: GetDoltDatabase lets this process's
	// BEADS_DOLT_SERVER_DATABASE name the database instead.
	if cfg.DoltDatabase == "" {
		return nil, fmt.Errorf("%s names no dolt_database", remedy.PrintedValue(configfile.MetadataFilePath(beadsDir)))
	}
	// ResolveProxiedTopology's configfile.Load migrates a legacy config.json
	// when there is no metadata.json.
	if _, err := os.Stat(configfile.ConfigPath(beadsDir)); err != nil {
		return nil, err
	}
	gates, err := holdForeignWorkspaceGates(ctx, beadsDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = gates.Release()
		}
	}()
	topology, err := proxiedopen.ResolveProxiedTopology(beadsDir, "", proxiedopen.AssertWorkspaceIdentity)
	if err != nil {
		return nil, err
	}
	topology.Database = cfg.DoltDatabase
	if err := checkForeignServerRoot(beadsDir, cfg, topology); err != nil {
		return nil, err
	}
	// When this process, not the project, chooses a managed server's root, only
	// the project's identity shows that the database found there is the
	// project's.
	// The plain open's --database excursion check permits a database with no
	// identity, so requireForeignProjectID asks for a match after the open.
	redirected, err := launcherRedirectsProxiedRead(beadsDir, topology)
	if err != nil {
		return nil, err
	}
	verifyIdentity := redirected && os.Getenv("BEADS_SKIP_IDENTITY_CHECK") != "1"
	if verifyIdentity && cfg.ProjectID == "" {
		return nil, fmt.Errorf("%s has no project_id to check a redirected server root against", remedy.PrintedValue(configfile.MetadataFilePath(beadsDir)))
	}
	// Never let a read initialize a database in another workspace.
	if err := proxiedopen.FreshStoreRefusal(beadsDir, topology); err != nil {
		return nil, err
	}
	if err := checkForeignExternalCredential(beadsDir, topology); err != nil {
		return nil, err
	}
	provider, err := proxiedopen.OpenTopology(ctx, beadsDir, topology, proxiedopen.Options{
		ProviderOptions: proxiedopen.ProxiedProviderOptions([]uow.ProviderOption{uow.WithPreview()}),
		Advisory:        cliAdvisory(quietFlag),
	})
	if err != nil {
		return nil, err
	}
	store := proxiedProjectStore{provider: provider, gates: gates}
	if verifyIdentity {
		if err := requireForeignProjectID(ctx, provider, topology.Database, cfg.ProjectID); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	return store, nil
}

// holdForeignWorkspaceGates holds the workspace and physical-root gates of the
// workspace at beadsDir SHARED, so maintenance there can see this read. The
// command already holds its own gates, so this never waits (nothing to
// deadlock on), and a workspace under maintenance is refused. It creates no
// gate file: a workspace that has never been gated is read unfenced. As for the
// command's own gates, any other failure continues ungated with a warning.
func holdForeignWorkspaceGates(ctx context.Context, beadsDir string) (*workspacegate.MultiHandle, error) {
	var handle *workspacegate.MultiHandle
	gates, err := buildWorkspaceGateSet(beadsDir)
	if err == nil {
		handle, err = workspacegate.AcquireAll(ctx, workspacegate.Shared, workspacegate.Options{ReadOnly: true}, gates...)
	}
	switch {
	case err == nil:
		return handle, nil
	case errors.Is(err, workspacegate.ErrBusy), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, fmt.Errorf("workspace gate of %s: %w", remedy.PrintedValue(beadsDir), err)
	default:
		if !quietFlag {
			fmt.Fprintf(os.Stderr, "warning: workspace gate unavailable for %s, reading it ungated: %v\n", remedy.PrintedValue(beadsDir), err)
		}
		return nil, nil
	}
}

// requireForeignProjectID refuses a database that does not carry the project
// identity want. A database with no stored identity is refused too.
func requireForeignProjectID(ctx context.Context, provider uow.UnitOfWorkProvider, database, want string) error {
	got, err := uow.RunTxRead(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		return uw.ConfigUseCase().GetMetadata(ctx, "_project_id")
	})
	switch {
	case err != nil:
		return fmt.Errorf("reading the project identity of database %s: %w", remedy.PrintedValue(database), err)
	case got == "":
		return fmt.Errorf("database %s at the redirected server root has no project identity", remedy.PrintedValue(database))
	case got != want:
		return fmt.Errorf("database %s at the redirected server root belongs to project %s, not %s",
			remedy.PrintedValue(database), remedy.PrintedValue(got), remedy.PrintedValue(want))
	}
	return nil
}

// checkForeignServerRoot refuses a managed project whose own settings put its
// database somewhere this read would not look: bd run inside the project also
// reads its config files and .beads/.env. A database left behind where this
// read looks, say from before the project moved to the shared server, carries
// the project's own identity, so requireForeignProjectID cannot tell it from
// the one the project uses. An external server is the sidecar's, which both
// read, so only the database name can differ there.
//
// bd ignores the root path and the two directory variables in a project .env
// (creds.ServerDataDirEnvKeys), so refusing those is extra caution.
func checkForeignServerRoot(beadsDir string, cfg *configfile.Config, topology proxiedopen.Topology) error {
	env := foreignEnvironment(beadsDir)
	unfollowed := func(key string) error {
		if v := env(key); v == "" || v == os.Getenv(key) {
			return nil
		}
		return fmt.Errorf("%s sets %s, which this read does not follow", remedy.PrintedValue(filepath.Join(beadsDir, ".env")), key)
	}
	if env("BEADS_DOLT_SERVER_DATABASE") != cfg.DoltDatabase {
		if err := unfollowed("BEADS_DOLT_SERVER_DATABASE"); err != nil {
			return err
		}
	}
	if topology.External != nil {
		return nil
	}
	for _, key := range []string{"BEADS_PROXIED_SERVER_ROOT_PATH", "BEADS_PROXIED_SERVER_CONFIG"} {
		if err := unfollowed(key); err != nil {
			return err
		}
	}
	// The variable, then the sidecar's root_path, win over everything below.
	if os.Getenv("BEADS_PROXIED_SERVER_ROOT_PATH") != "" {
		return nil
	}
	info, err := configfile.LoadProxiedServerClientInfo(beadsDir)
	if err != nil {
		return err
	}
	if info.ResolvedRootPath(beadsDir) != "" {
		return nil
	}
	shared, err := foreignSharedServerMode(beadsDir, env)
	if err != nil {
		return err
	}
	if shared != doltserver.IsSharedServerMode() {
		return fmt.Errorf("dolt.shared-server is %t for %s and %t for this command, so this read would not look where the project keeps its database",
			shared, remedy.PrintedValue(beadsDir), !shared)
	}
	if shared {
		return unfollowed("BEADS_SHARED_SERVER_DIR")
	}
	return unfollowed("BEADS_DOLT_DATA_DIR")
}

// foreignEnvironment looks a variable up as bd run inside beadsDir would find
// it: the value exported to this process, else the one beadsDir/.env sets. A
// value this process imported from its own .beads/.env does not reach there.
func foreignEnvironment(beadsDir string) func(key string) string {
	// bd there imports nothing from a file it cannot read or parse.
	values, _, _ := readBeadsEnvFile(filepath.Join(beadsDir, ".env"))
	file := make(map[string]string, len(values))
	for key, value := range values {
		// loadBeadsEnvFile sets the variable under its upper-case name.
		file[strings.ToUpper(strings.TrimSpace(key))] = value
	}
	return func(key string) string {
		if v, ok := os.LookupEnv(key); ok && !config.IsDotenvKey(key) {
			return v
		}
		return file[key]
	}
}

// foreignSharedServerMode reports whether bd run inside beadsDir would be in
// shared-server mode: doltserver.IsSharedServerMode over the environment and
// config layers merged there. sharedServerModeForWorkspace does not answer
// this: it skips the user config for a project that names a dolt_mode, as
// these all do, and reads an unreadable project config as off.
func foreignSharedServerMode(beadsDir string, env func(string) string) (bool, error) {
	if v := env("BEADS_DOLT_SHARED_SERVER"); v == "1" || strings.EqualFold(v, "true") {
		return true, nil
	}
	raw := env("BD_DOLT_SHARED_SERVER")
	if raw == "" {
		// The layers config.Initialize merges there, highest priority first:
		// the project's config.local.yaml and config.yaml, then each user
		// config.yaml. It merges no config.local.yaml beside a user file.
		value, present, err := config.WorkspaceYamlSettingWithLocal(beadsDir, "dolt.shared-server")
		for _, path := range slices.Backward(config.UserConfigYamlSearchPaths()) {
			if present || err != nil {
				break
			}
			value, present, err = config.YamlSettingAtPath(path, "dolt.shared-server")
		}
		if err != nil {
			return false, err
		}
		raw = value
	}
	// A value that is not a boolean is off, as it is to config.GetBool.
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	return err == nil && enabled, nil
}

// launcherRedirectsProxiedRead reports whether this process's settings, rather
// than the target workspace's, can decide which databases the read reaches
// (proxiedopen.ResolveRootPath and ResolveConfigPath, in their precedence).
//
// An external server is the one the project's sidecar names, wherever its proxy
// keeps its files: a proxy already running at that root and recording another
// upstream is refused (proxy.ErrUpstreamMismatch). For a managed server, the
// sidecar's root_path wins over BEADS_DOLT_DATA_DIR and shared-server mode, but
// not over the two BEADS_PROXIED_SERVER_ variables. Shared-server mode that
// reaches here is on for the project too (checkForeignServerRoot), but its
// directory holds many projects' databases.
func launcherRedirectsProxiedRead(beadsDir string, topology proxiedopen.Topology) (bool, error) {
	if topology.External != nil {
		return false, nil
	}
	if os.Getenv("BEADS_PROXIED_SERVER_ROOT_PATH") != "" || os.Getenv("BEADS_PROXIED_SERVER_CONFIG") != "" {
		return true, nil
	}
	info, err := configfile.LoadProxiedServerClientInfo(beadsDir)
	if err != nil {
		return false, err
	}
	if info.ResolvedRootPath(beadsDir) != "" {
		return false, nil
	}
	return os.Getenv("BEADS_DOLT_DATA_DIR") != "" || doltserver.IsSharedServerMode(), nil
}

// checkForeignExternalCredential refuses to hand this process's external-server
// password to a remote endpoint only the target workspace names. Loopback, a
// socket that is not another user's, an endpoint already pinned as trusted for
// the target, and the endpoint this workspace itself uses pass (the last is
// then pinned for the target). With no workspace of its own, or one that is not
// in proxied-server mode, this process uses no endpoint.
func checkForeignExternalCredential(beadsDir string, topology proxiedopen.Topology) error {
	external := topology.External
	if external == nil {
		return nil
	}
	if err := external.Validate(); err != nil {
		return err
	}
	if topology.RootPassword == "" {
		return nil
	}
	if external.Socket != "" {
		return endpointtrust.Check(beadsDir, "dolt-server", "unix:"+external.Socket, false)
	}
	// The dial path accepts a bracketed IPv6 literal, and JoinHostPort would
	// bracket it again.
	host := configfile.UnbracketHost(external.Host)
	endpoint := "mysql://" + net.JoinHostPort(host, strconv.Itoa(external.Port))
	return endpointtrust.Check(beadsDir, "dolt-server", endpoint, ownExternalEndpoint(external))
}

// ownExternalEndpoint reports whether the workspace bd runs in is itself a
// client of the external server at e's host and port: a proxied-server
// workspace whose sidecar names it. A sidecar left in a workspace of another
// mode is not used by bd there, so it vouches for nothing.
func ownExternalEndpoint(e *configfile.ExternalDoltConfig) bool {
	// WorkspaceKey, not FindBeadsDir: a BEADS_DIR line in a committed
	// .beads/.env cannot move it. Empty must stop here, since the sidecar of ""
	// is a file in the working directory.
	beadsDir := endpointtrust.WorkspaceKey()
	if beadsDir == "" {
		return false
	}
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil || cfg == nil || !cfg.IsDoltProxiedServerMode() {
		return false
	}
	info, err := configfile.LoadProxiedServerClientInfo(beadsDir)
	if err != nil || info == nil || info.External == nil {
		return false
	}
	return info.External.Port == e.Port &&
		strings.EqualFold(configfile.UnbracketHost(info.External.Host), configfile.UnbracketHost(e.Host))
}

// foreignCloseTimeout bounds closing a foreign proxied provider, which only
// releases its connection pool.
const foreignCloseTimeout = 10 * time.Second

// proxiedProjectStore reads a proxied-server project through a unit-of-work
// provider, holding the project's workspace gates.
type proxiedProjectStore struct {
	provider uow.UnitOfWorkProvider
	gates    *workspacegate.MultiHandle
}

func (s proxiedProjectStore) GetIssuesByLabel(ctx context.Context, label string) ([]*types.Issue, error) {
	return uow.RunTxRead(ctx, s.provider, func(ctx context.Context, uw uow.UnitOfWork) ([]*types.Issue, error) {
		page, err := uw.IssueUseCase().SearchIssues(ctx, "", workapi.BuildCapabilityProviderFilter(label))
		return page.Items, err
	})
}

// Close releases the pool, then the gates. The proxy is shared per server root
// and exits on its own idle timeout.
func (s proxiedProjectStore) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), foreignCloseTimeout)
	defer cancel()
	return errors.Join(s.provider.Close(ctx), s.gates.Release())
}
