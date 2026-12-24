package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/endpointtrust"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/backends"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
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
// would.
func openForeignProxiedReader(ctx context.Context, beadsDir string, cfg *configfile.Config) (externaldeps.ProjectStore, error) {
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
	topology, err := proxiedopen.ResolveProxiedTopology(beadsDir, "", proxiedopen.AssertWorkspaceIdentity)
	if err != nil {
		return nil, err
	}
	topology.Database = cfg.DoltDatabase
	// When this process, not the project, chooses the server root, only the
	// project's identity shows that the database found there is the project's.
	// The plain open's --database excursion check permits a database with no
	// identity, so requireForeignProjectID asks for a match after the open.
	verifyIdentity := launcherChoosesProxiedRoot() && os.Getenv("BEADS_SKIP_IDENTITY_CHECK") != "1"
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
	store := proxiedProjectStore{provider: provider}
	if verifyIdentity {
		if err := requireForeignProjectID(ctx, provider, topology.Database, cfg.ProjectID); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	return store, nil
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

// launcherChoosesProxiedRoot reports whether this process's settings, rather
// than the target workspace's, can decide which directory a proxied server
// serves (proxiedopen.ResolveRootPath and ResolveConfigPath).
func launcherChoosesProxiedRoot() bool {
	for _, key := range []string{"BEADS_PROXIED_SERVER_ROOT_PATH", "BEADS_PROXIED_SERVER_CONFIG", "BEADS_DOLT_DATA_DIR"} {
		if os.Getenv(key) != "" {
			return true
		}
	}
	return doltserver.IsSharedServerMode()
}

// checkForeignExternalCredential refuses to hand this process's external-server
// password to a remote endpoint only the target workspace names. Loopback, a
// socket that is not another user's, an endpoint already pinned as trusted for
// the target, and the endpoint this workspace itself uses pass (the last is
// then pinned for the target).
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
// client of the external server at e's host and port.
func ownExternalEndpoint(e *configfile.ExternalDoltConfig) bool {
	info, err := configfile.LoadProxiedServerClientInfo(beads.FindBeadsDir())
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
// provider.
type proxiedProjectStore struct{ provider uow.UnitOfWorkProvider }

func (s proxiedProjectStore) GetIssuesByLabel(ctx context.Context, label string) ([]*types.Issue, error) {
	return uow.RunTxRead(ctx, s.provider, func(ctx context.Context, uw uow.UnitOfWork) ([]*types.Issue, error) {
		page, err := uw.IssueUseCase().SearchIssues(ctx, "", types.IssueFilter{Labels: []string{label}})
		return page.Items, err
	})
}

// Close releases the pool. The proxy is shared per server root and exits on
// its own idle timeout.
func (s proxiedProjectStore) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), foreignCloseTimeout)
	defer cancel()
	return s.provider.Close(ctx)
}
