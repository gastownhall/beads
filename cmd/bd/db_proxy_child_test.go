package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewDatabaseServer_BackendExternal(t *testing.T) {
	t.Run("valid tcp config builds an ExternalDoltServer", func(t *testing.T) {
		srv, err := newDatabaseServer(
			proxy.BackendExternal,
			"", "", "", "", "",
			configfile.ExternalDoltConfig{Host: "db.internal", Port: 3306},
		)
		require.NoError(t, err)
		require.NotNil(t, srv)
		_, ok := srv.(*server.ExternalDoltServer)
		assert.True(t, ok, "expected *server.ExternalDoltServer, got %T", srv)
	})

	t.Run("invalid config bubbles validation error", func(t *testing.T) {
		_, err := newDatabaseServer(
			proxy.BackendExternal,
			"", "", "", "", "",
			configfile.ExternalDoltConfig{},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ExternalDoltConfig")
	})

	t.Run("unix socket config builds an ExternalDoltServer", func(t *testing.T) {
		// ExternalDoltConfig.Validate() requires an absolute Socket via filepath.IsAbs,
		// which is platform-dependent: /var/run/dolt.sock is NOT absolute on Windows
		// (no volume). Use a platform-absolute socket path so the same construction
		// path is exercised everywhere.
		socket := "/var/run/dolt.sock"
		if runtime.GOOS == "windows" {
			socket = filepath.Join(t.TempDir(), "dolt.sock")
		}
		srv, err := newDatabaseServer(
			proxy.BackendExternal,
			"", "", "", "", "",
			configfile.ExternalDoltConfig{Socket: socket},
		)
		require.NoError(t, err)
		require.NotNil(t, srv)
		_, ok := srv.(*server.ExternalDoltServer)
		assert.True(t, ok)
	})
}

// TestDbProxyChildProxyOpts_TraceConnectionsFollowsDebug pins the only wiring
// that turns proxy.log's per-connection lines back on: db-proxy-child sets
// TraceConnections from debug.Enabled(), i.e. the BD_DEBUG it inherits.
func TestDbProxyChildProxyOpts_TraceConnectionsFollowsDebug(t *testing.T) {
	t.Cleanup(func() { debug.SetVerbose(false) })
	debug.SetVerbose(true)
	assert.True(t, dbProxyChildProxyOpts(nil).TraceConnections, "debug on must trace connections")
	debug.SetVerbose(false)
	// False unless BD_DEBUG is set in the test's own environment.
	assert.Equal(t, debug.Enabled(), dbProxyChildProxyOpts(nil).TraceConnections, "TraceConnections must follow debug.Enabled()")
}

// TestDbProxyChildProxyOpts_ServerLogPathFollowsRotateFlag: the child bounds
// the server log while it runs only when the spawning bd marked it as its
// own (--rotate-logpath); an operator's log path is never handed on.
func TestDbProxyChildProxyOpts_ServerLogPathFollowsRotateFlag(t *testing.T) {
	prevPath, prevRotate := dbProxyChildLogPath, dbProxyChildRotateLogPath
	t.Cleanup(func() { dbProxyChildLogPath, dbProxyChildRotateLogPath = prevPath, prevRotate })

	dbProxyChildLogPath = "/beads/dolt/server.log"
	dbProxyChildRotateLogPath = true
	assert.Equal(t, "/beads/dolt/server.log", dbProxyChildProxyOpts(nil).ServerLogPath)

	dbProxyChildRotateLogPath = false
	assert.Empty(t, dbProxyChildProxyOpts(nil).ServerLogPath)
}

// TestDbProxyChildProxyOpts_OwnerFollowsFlags: --owner-pid and --owner-birth
// are the process the spawning bd held the proxy for (proxy.OpenOpts.
// HeldByOpener, gastownhall/beads#8985), and reach the proxy as its Owner.
// Without them, as for every proxied workspace's proxy, the proxy has none.
func TestDbProxyChildProxyOpts_OwnerFollowsFlags(t *testing.T) {
	prevPID, prevBirth := dbProxyChildOwnerPID, dbProxyChildOwnerBirth
	t.Cleanup(func() { dbProxyChildOwnerPID, dbProxyChildOwnerBirth = prevPID, prevBirth })

	dbProxyChildOwnerPID, dbProxyChildOwnerBirth = 4242, "linux-v1:boot:123"
	assert.Equal(t, proxy.ProxyOwner{PID: 4242, Birth: "linux-v1:boot:123"}, dbProxyChildProxyOpts(nil).Owner)

	dbProxyChildOwnerPID, dbProxyChildOwnerBirth = 0, ""
	assert.Equal(t, proxy.ProxyOwner{}, dbProxyChildProxyOpts(nil).Owner)

	for _, name := range []string{"owner-pid", "owner-birth"} {
		require.NotNil(t, dbProxyChildCmd.Flags().Lookup(name), "db-proxy-child does not register --%s", name)
	}
}

// TestDbProxyChildRejectsAHalfOwner: an owner PID without its birth token
// could be held by a recycled PID, and a token without a PID names nothing,
// so the child refuses either before starting anything.
func TestDbProxyChildRejectsAHalfOwner(t *testing.T) {
	prevPID, prevBirth, prevBackend := dbProxyChildOwnerPID, dbProxyChildOwnerBirth, dbProxyChildBackend
	t.Cleanup(func() {
		dbProxyChildOwnerPID, dbProxyChildOwnerBirth, dbProxyChildBackend = prevPID, prevBirth, prevBackend
	})
	dbProxyChildBackend = string(proxy.BackendExternal)
	for name, owner := range map[string]proxy.ProxyOwner{
		"pid without birth": {PID: 4242},
		"birth without pid": {Birth: "linux-v1:boot:123"},
	} {
		t.Run(name, func(t *testing.T) {
			dbProxyChildOwnerPID, dbProxyChildOwnerBirth = owner.PID, owner.Birth
			err := dbProxyChildCmd.RunE(dbProxyChildCmd, nil)
			require.ErrorContains(t, err, "--owner-pid and --owner-birth must be given together")
		})
	}
}

func TestNewDatabaseServer_BackendLocalSharedServerStillStubbed(t *testing.T) {
	_, err := newDatabaseServer(
		proxy.BackendLocalSharedServer,
		"/tmp/root", "/tmp/cfg", "/tmp/log", "/usr/bin/dolt", "",
		configfile.ExternalDoltConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not yet implemented")
}

func TestNewDatabaseServer_UnknownBackendRejected(t *testing.T) {
	_, err := newDatabaseServer(
		proxy.Backend("bogus"),
		"", "", "", "", "",
		configfile.ExternalDoltConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown backend")
}

func TestDbProxyChildRegistersExternalFlags(t *testing.T) {
	cases := []struct {
		name        string
		defaultText string
	}{
		{"external-host", ""},
		{"external-port", "0"},
		{"external-socket-path", ""},
		{"external-keep-alive", "0s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := dbProxyChildCmd.Flags().Lookup(tc.name)
			require.NotNil(t, f, "db-proxy-child does not register --%s", tc.name)
			assert.Equal(t, tc.defaultText, f.DefValue, "--%s default", tc.name)
		})
	}
}

// TestDbProxyChildExit_ConfinementRefusal: a database server that refused to
// start because bd cannot confine its SQL file access ends the child with
// ConfinementRefusedExitCode, which tells the spawning bd not to spawn it
// again, after writing the reason once to the server log. A lost spawn race
// keeps LockHeldExitCode, and any other error stays the child's ordinary
// failure.
func TestDbProxyChildExit_ConfinementRefusal(t *testing.T) {
	refusal := server.PreflightFileConfinement(io.Discard, "/srv/config.yaml",
		[]byte("listener: {host: 127.0.0.1, port: 40001}\nsystem_variables: &sv {max_connections: 200}\n"))
	require.ErrorIs(t, refusal, server.ErrFileConfinement)
	err := fmt.Errorf("start database server: %w", refusal)

	cmd := &cobra.Command{}
	var log bytes.Buffer
	got := dbProxyChildExit(cmd, &log, err)
	var exit *exitError
	require.ErrorAs(t, got, &exit)
	assert.Equal(t, proxy.ConfinementRefusedExitCode, exit.Code)
	assert.True(t, cmd.SilenceErrors, "cobra must not add an \"exit code\" line")
	assert.Equal(t, "Error: "+remedy.PrintedText(err.Error())+"\n", log.String())

	got = dbProxyChildExit(&cobra.Command{}, io.Discard, fmt.Errorf("listen: %w", proxy.ErrLockHeld))
	require.ErrorAs(t, got, &exit)
	assert.Equal(t, proxy.LockHeldExitCode, exit.Code)

	other := errors.New("listen on 127.0.0.1:0: address in use")
	assert.Equal(t, other, dbProxyChildExit(&cobra.Command{}, io.Discard, other))
	assert.True(t, dbProxyChildCmd.SilenceUsage, "the child's errors go to the server log without usage text")
}

// TestDbProxyChildExit_RootPasswordFailure: a backend whose root password
// could not be applied (managedroot.ApplyError) ends the child with
// RootPasswordExitCode after one failure line the spawning bd reads back
// (proxy.RootPasswordFailurePrefix), and the three terminal or race codes
// stay distinct so the spawning bd can tell them apart.
func TestDbProxyChildExit_RootPasswordFailure(t *testing.T) {
	err := fmt.Errorf("start database server: %w",
		&managedroot.ApplyError{Err: errors.New("securing the root account offline:\n  dolt sql exited 1")})

	cmd := &cobra.Command{}
	var log bytes.Buffer
	got := dbProxyChildExit(cmd, &log, err)
	var exit *exitError
	require.ErrorAs(t, got, &exit)
	assert.Equal(t, proxy.RootPasswordExitCode, exit.Code)
	assert.True(t, cmd.SilenceErrors, "cobra must not add an \"exit code\" line")
	assert.Equal(t, proxy.RootPasswordFailurePrefix+"start database server: securing the root account offline: dolt sql exited 1\n", log.String())

	codes := map[int]string{
		proxy.LockHeldExitCode:           "LockHeldExitCode",
		proxy.RootPasswordExitCode:       "RootPasswordExitCode",
		proxy.ConfinementRefusedExitCode: "ConfinementRefusedExitCode",
	}
	assert.Len(t, codes, 3, "the proxy child's exit codes must be distinct: %v", codes)
}
