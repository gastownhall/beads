package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
)

var (
	dbProxyChildRoot               string
	dbProxyChildPort               int
	dbProxyChildIdleTimeout        time.Duration
	dbProxyChildBackend            string
	dbProxyChildConfig             string
	dbProxyChildLogPath            string
	dbProxyChildDoltBin            string
	dbProxyChildDatabase           string
	dbProxyChildExternalHost       string
	dbProxyChildExternalPort       int
	dbProxyChildExternalSocketPath string
	dbProxyChildExternalKeepAlive  time.Duration
	dbProxyChildStopEpoch          string
	dbProxyChildRotateLogPath      bool
	dbProxyChildOwnerPID           int
	dbProxyChildOwnerBirth         string
)

var dbProxyChildCmd = &cobra.Command{
	Use:    "db-proxy-child",
	Hidden: true,
	Short:  "Internal: run as the database proxy child process",
	Long: `db-proxy-child runs the long-lived per-rootDir TCP proxy that fronts a
DatabaseServer. It is spawned by the parent bd process via fork+exec and is
not intended to be invoked directly by users.`,

	PersistentPreRun:  func(cmd *cobra.Command, args []string) {},
	PersistentPostRun: func(cmd *cobra.Command, args []string) {},

	// The child's stderr is the server log: an error there needs no usage
	// text after it.
	SilenceUsage: true,

	RunE: func(cmd *cobra.Command, _ []string) error {
		// A server that runs until it is stopped: give it every P the
		// runtime would, not the CLI bound main keeps (see
		// releaseServerProcs).
		releaseServerProcs()

		backend := proxy.Backend(dbProxyChildBackend)
		if err := backend.Validate(); err != nil {
			return err
		}
		if (dbProxyChildOwnerPID > 0) != (dbProxyChildOwnerBirth != "") {
			return fmt.Errorf("--owner-pid and --owner-birth must be given together")
		}

		external := configfile.ExternalDoltConfig{
			Host:            dbProxyChildExternalHost,
			Port:            dbProxyChildExternalPort,
			Socket:          dbProxyChildExternalSocketPath,
			KeepAlivePeriod: dbProxyChildExternalKeepAlive,
		}

		srv, err := newDatabaseServer(backend, dbProxyChildRoot, dbProxyChildConfig, dbProxyChildLogPath, dbProxyChildDoltBin, dbProxyChildDatabase, external)
		if err != nil {
			return err
		}
		defer func() { _ = srv.Stop(context.Background()) }()

		p := proxy.NewProxyServer(dbProxyChildProxyOpts(srv))
		if err := p.ListenAndServe(cmd.Context()); err != nil {
			return dbProxyChildExit(cmd, os.Stderr, err)
		}
		return nil
	},
}

// dbProxyChildExit maps the error ListenAndServe returned to the child's
// exit. A lost spawn race exits with LockHeldExitCode. A database server that
// refused to start because bd cannot confine its SQL file access
// (server.ErrFileConfinement) exits with ConfinementRefusedExitCode, and one
// whose root password could not be applied (managedroot.IsApplyError) exits
// with RootPasswordExitCode. Both tell the spawning bd not to spawn it again,
// after writing the reason to stderr, the server log: the root-password line
// starts with proxy.RootPasswordFailurePrefix, which the spawning bd reads
// back. Anything else is returned as it is.
func dbProxyChildExit(cmd *cobra.Command, stderr io.Writer, err error) error {
	switch {
	case errors.Is(err, proxy.ErrLockHeld):
		return &exitError{Code: proxy.LockHeldExitCode}
	case errors.Is(err, server.ErrFileConfinement):
		_, _ = fmt.Fprintf(stderr, "Error: %s\n", remedy.PrintedText(err.Error()))
		// The line above is the error; cobra's own line would only repeat it.
		cmd.SilenceErrors = true
		return &exitError{Code: proxy.ConfinementRefusedExitCode}
	case managedroot.IsApplyError(err):
		_, _ = fmt.Fprintln(stderr, rootPasswordFailureLine(err))
		cmd.SilenceErrors = true
		return &exitError{Code: proxy.RootPasswordExitCode}
	}
	return err
}

// rootPasswordFailureLine is the line db-proxy-child prints for a root
// password failure: proxy.RootPasswordFailurePrefix and the error, on one
// line.
func rootPasswordFailureLine(err error) string {
	return proxy.RootPasswordFailurePrefix + strings.Join(strings.Fields(err.Error()), " ")
}

// dbProxyChildProxyOpts builds the child's proxy options from its flags.
func dbProxyChildProxyOpts(srv server.DatabaseServer) proxy.ProxyOpts {
	return proxy.ProxyOpts{
		RootDir:     dbProxyChildRoot,
		Port:        dbProxyChildPort,
		IdleTimeout: dbProxyChildIdleTimeout,
		Server:      srv,
		StopEpoch:   dbProxyChildStopEpoch,
		// The child inherits BD_DEBUG from the spawning bd; its
		// PersistentPreRun is a no-op, so --verbose never reaches it.
		TraceConnections: debug.Enabled(),
		ServerLogPath:    dbProxyChildServerLogPath(),
		Owner:            proxy.ProxyOwner{PID: dbProxyChildOwnerPID, Birth: dbProxyChildOwnerBirth},
	}
}

// dbProxyChildServerLogPath is the server log the running proxy bounds: the
// --logpath the spawning bd marked as its own with --rotate-logpath, never
// an operator's log.
func dbProxyChildServerLogPath() string {
	if !dbProxyChildRotateLogPath {
		return ""
	}
	return dbProxyChildLogPath
}

func newDatabaseServer(backend proxy.Backend, rootDir, configPath, logPath, doltBin, database string, external configfile.ExternalDoltConfig) (server.DatabaseServer, error) {
	switch backend {
	case proxy.BackendLocalServer:
		s, err := server.NewDoltServer(doltBin, rootDir, configPath, logPath, 0, database)
		if err != nil {
			return nil, err
		}
		s.SetConfigValidator(proxiedopen.ValidateManagedServerConfigPolicy)
		// A Beads-generated config's port was picked before dolt binds it;
		// if another process got there first, run on a free port instead.
		s.SetPortConflictPolicy(managedPortConflictPolicy)
		return s, nil
	case proxy.BackendExternal:
		return server.NewExternalDoltServer(external)
	case proxy.BackendLocalSharedServer:
		return nil, fmt.Errorf("backend %q: not yet implemented", backend)
	}
	return nil, fmt.Errorf("unknown backend %q", backend)
}

func init() {
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildRoot, "root", "", "root directory holding proxy.lock, proxy.pid, proxy.log")
	dbProxyChildCmd.Flags().IntVar(&dbProxyChildPort, "port", 0, "port to listen on")
	dbProxyChildCmd.Flags().DurationVar(&dbProxyChildIdleTimeout, "idle-timeout", 0, "idle timeout before shutdown (0 or negative = never shut down)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildBackend, "backend", "",
		"backend kind: "+strings.Join(proxy.KnownBackendNames(), " | "))
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildConfig, "config", "", "path to backend server config (e.g. dolt sql-server YAML)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildLogPath, "logpath", "", "path the backend server should write its stdout/stderr to")
	dbProxyChildCmd.Flags().BoolVar(&dbProxyChildRotateLogPath, "rotate-logpath", false, "bound --logpath's size while running (set only for a log bd owns)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildDoltBin, "dolt-bin", "", "path to the dolt executable")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildDatabase, "database", "", "database to select when running shutdown maintenance (local-server backend)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildExternalHost, "external-host", "", "external backend: hostname or IP of the dolt sql-server")
	dbProxyChildCmd.Flags().IntVar(&dbProxyChildExternalPort, "external-port", 0, "external backend: TCP port of the dolt sql-server")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildExternalSocketPath, "external-socket-path", "", "external backend: absolute path to a unix domain socket (overrides host/port)")
	dbProxyChildCmd.Flags().DurationVar(&dbProxyChildExternalKeepAlive, "external-keep-alive", 0, "external backend: TCP keepalive period (default 30s)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildStopEpoch, "stop-epoch", "", "stop epoch the parent observed at spawn; the proxy aborts before publishing if it advances")
	dbProxyChildCmd.Flags().IntVar(&dbProxyChildOwnerPID, "owner-pid", 0, "process the proxy stays up for, whatever its idleness, while it lives (with --owner-birth)")
	dbProxyChildCmd.Flags().StringVar(&dbProxyChildOwnerBirth, "owner-birth", "", "procid birth token of --owner-pid, so a recycled PID does not hold the proxy")
	_ = dbProxyChildCmd.MarkFlagRequired("root")
	_ = dbProxyChildCmd.MarkFlagRequired("port")
	_ = dbProxyChildCmd.MarkFlagRequired("backend")
	rootCmd.AddCommand(dbProxyChildCmd)
}
