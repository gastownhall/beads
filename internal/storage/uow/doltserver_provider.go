package uow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
)

func NewDoltServerUOWProvider(
	ctx context.Context,
	serverRootDir string,
	database string,
	serverLogFilePath string,
	serverConfigFilePath string,
	backend proxy.Backend,
	rootUser string,
	rootPassword string,
	doltBinExec string,
	proxyPort int,
	idleTimeout time.Duration,
	teamServer bool,
	expectedProjectID string,
	opts ...ProviderOption,
) (UnitOfWorkProvider, error) {
	if idleTimeout == 0 {
		idleTimeout = defaultProxyIdleTimeout
	}
	if database == "" {
		return nil, fmt.Errorf("uow: database name must not be empty (caller should default to %q)", "beads")
	}
	if err := backend.Validate(); err != nil {
		return nil, fmt.Errorf("uow: backend: %w", err)
	}
	if rootUser == "" {
		return nil, fmt.Errorf("uow: rootUser must not be empty")
	}
	if doltBinExec == "" {
		return nil, fmt.Errorf("uow: doltBinExec must not be empty")
	}

	absServerRootDir, err := filepath.Abs(serverRootDir)
	if err != nil {
		return nil, fmt.Errorf("uow: resolving server root dir: %w", err)
	}
	absDoltBinExec, err := filepath.Abs(doltBinExec)
	if err != nil {
		return nil, fmt.Errorf("uow: resolving dolt bin exec: %w", err)
	}

	if err := os.MkdirAll(absServerRootDir, config.BeadsDirPerm); err != nil {
		return nil, fmt.Errorf("uow: creating server root directory: %w", err)
	}

	resolved := applyProviderOptions(opts)
	discover := workspaceProxyDiscovery(absServerRootDir, proxy.OpenOpts{
		Backend:           backend,
		ConfigFilePath:    serverConfigFilePath,
		LogFilePath:       serverLogFilePath,
		RotateLogFile:     resolved.rotateServerLog,
		DoltBinPath:       absDoltBinExec,
		Database:          database,
		IdleTimeout:       idleTimeout,
		Port:              proxyPort,
		ResolveExecutable: resolved.proxyExecutable,
	})
	ep, err := discover()
	if err != nil {
		return nil, fmt.Errorf("uow: get proxy endpoint: %w", err)
	}

	provider, err := openAndInitSchema(ctx, proxy.DataNetwork, ep, "", database, rootUser, rootPassword, "", teamServer, expectedProjectID, resolved, newProxyEndpointResolver(discover))
	if err != nil {
		return nil, err
	}
	// A backend an older bd's proxy child started runs without
	// secure_file_priv until it stops: say so, once per process.
	if backend == proxy.BackendLocalServer {
		warnIfProxiedServerUnconfined(ctx, provider, absServerRootDir)
	}
	return provider, nil
}

// warnIfProxiedServerUnconfined writes doltsecure's warning to stderr when
// the managed proxied server behind provider reports no secure_file_priv.
func warnIfProxiedServerUnconfined(ctx context.Context, provider UnitOfWorkProvider, rootDir string) {
	p, ok := provider.(*doltSQLProvider)
	if !ok {
		return
	}
	db, err := p.pool()
	if err != nil {
		return
	}
	doltsecure.WarnIfUnconfined(ctx, db, os.Stderr, doltsecure.ProxiedServerMode, rootDir)
}
