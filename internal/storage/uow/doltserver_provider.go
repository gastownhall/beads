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
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/privfile"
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

	// The managed Dolt server's root account has a password, kept 0600 in
	// the server root. The server is reachable by any local user who can
	// connect to its loopback port, so the password, not the loopback
	// listener, is what keeps them out. The proxy child that runs the server
	// reads the same file (server.DoltServer). A root that is the shared
	// server's data directory gets no password in this release, and an
	// existing root an older bd left passwordless keeps its passwordless
	// account until the workspace opts in with bd dolt secure-root
	// (server.ManagesRootPassword, decided the same way by the proxy
	// child): this open neither creates one nor sets one through the proxy,
	// and connects as root with no password, as the proxy child leaves the
	// account.
	managedRoot := backend == proxy.BackendLocalServer && server.ManagesRootPassword(absServerRootDir, serverConfigFilePath)
	createdPassword := false
	if managedRoot {
		if rootUser != server.RootUser {
			return nil, fmt.Errorf("uow: the managed server is opened as %q, not %q, the account whose password bd keeps", rootUser, server.RootUser)
		}
		privFile := server.PrivilegeFile(absServerRootDir, serverConfigFilePath)
		managedPassword, created, err := managedroot.EnsureBound(absServerRootDir, func(pw string) bool { return privfile.RootHoldsPassword(privFile, pw) })
		if err != nil {
			return nil, fmt.Errorf("uow: %w", err)
		}
		if rootPassword != "" && rootPassword != managedPassword {
			return nil, fmt.Errorf("uow: the root password passed for the managed server differs from %s", server.RootPasswordPath(absServerRootDir))
		}
		rootPassword = managedPassword
		createdPassword = created
	}

	resolved := applyProviderOptions(opts)
	// Only the constructor knows the backend is bd's own server; see
	// providerOptions.managedLocalBackend.
	resolved.managedLocalBackend = backend == proxy.BackendLocalServer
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
		HeldByOpener:      resolved.proxyHeldByOpener,
	})
	ep, err := discover()
	if err != nil {
		return nil, fmt.Errorf("uow: get proxy endpoint: %w", err)
	}

	dsnFor := func(password string) string {
		return buildDSN(proxy.DataNetwork, ep, "", rootUser, password, "")
	}
	provider, err := openAndInitSchema(ctx, proxy.DataNetwork, ep, "", database, rootUser, rootPassword, "", teamServer, expectedProjectID, resolved, newProxyEndpointResolver(discover))
	if err == nil || !managedRoot || !server.IsAccessDenied(err) {
		if err == nil {
			// A managed server start that secured a previously passwordless
			// root records any unexpected SQL accounts in a pending-audit
			// file; surface it to the user once (not only the server log).
			managedroot.FlushPendingAudit(absServerRootDir, resolved.advisory)
			warnIfProxiedServerUnconfinedFor(ctx, backend, provider, absServerRootDir)
		}
		return provider, err
	}
	// The server refused the stored password. A server started before its
	// root password existed (by an older bd, whose proxy this open adopted)
	// still has a passwordless root; Apply sets the password on it, through
	// the proxy, and fails unless the empty password is then refused. The
	// steady-state open never gets here, so it costs no extra session.
	changed, aerr := managedroot.Apply(ctx, dsnFor, rootPassword)
	if aerr != nil {
		// The server keeps running behind the adopted proxy until that
		// proxy idles out (never, with no idle timeout).
		return nil, fmt.Errorf("uow: %w; the Dolt server behind the running proxy keeps its root account as it is until it stops: stop it with bd dolt stop", aerr)
	}
	provider, err = openAndInitSchema(ctx, proxy.DataNetwork, ep, "", database, rootUser, rootPassword, "", teamServer, expectedProjectID, resolved, newProxyEndpointResolver(discover))
	if err == nil {
		// The adopted (older) proxy's child wrote no pending-audit file, so
		// audit directly here when this open's Apply secured the root.
		if changed || createdPassword {
			// Recorded, then shown where advisories go (or kept for a run
			// that shows them), the same way the proxy child's audit is.
			if warning := managedroot.UnexpectedAccountsWarningAt(ctx, dsnFor(rootPassword), absServerRootDir); warning != "" {
				_ = managedroot.WritePendingAudit(absServerRootDir, warning)
			}
		}
		managedroot.FlushPendingAudit(absServerRootDir, resolved.advisory)
		// Only now does this open hold an authenticated session: an older
		// bd's server (the one adopted here) is also the one most likely to
		// run without secure_file_priv.
		warnIfProxiedServerUnconfinedFor(ctx, backend, provider, absServerRootDir)
	}
	return provider, err
}

// warnIfProxiedServerUnconfinedFor runs warnIfProxiedServerUnconfined for a
// managed local backend: a backend an older bd's proxy child started runs
// without secure_file_priv until it stops, and this says so, once per
// process. It needs an authenticated provider, so it runs after the root
// password step.
func warnIfProxiedServerUnconfinedFor(ctx context.Context, backend proxy.Backend, provider UnitOfWorkProvider, rootDir string) {
	if backend == proxy.BackendLocalServer {
		warnIfProxiedServerUnconfined(ctx, provider, rootDir)
	}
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
