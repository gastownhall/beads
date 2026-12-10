package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dolt"
)

// serverModeBeadsDir writes a server-mode metadata.json into a fresh beads dir
// and returns it. Nothing here starts a server: every assertion below is about
// the topology resolution, which happens before anything is dialed.
func serverModeBeadsDir(t *testing.T, cfg *configfile.Config) string {
	t.Helper()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	require.NoError(t, os.MkdirAll(beadsDir, config.BeadsDirPerm))
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	require.NoError(t, cfg.Save(beadsDir))
	// doltserver.DefaultConfig consults these before metadata.json; an
	// inherited value from the developer's shell would decide the assertions.
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "")
	t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", "")
	return beadsDir
}

// The proxy serve builds must never reap itself. serve is its only client, and
// serve's pool drops its last connection after 5 minutes of no requests — at
// which point a finite-idle proxy exits and takes the OS-assigned port the
// provider's DSN already pinned, permanently, with serve still answering
// /healthz.
//
// Without the fix this resolves to a zero idle timeout, which
// NewExternalDoltServerUOWProvider turns into the 30s default.
func TestResolveServerModeUOWTopology_ProxyNeverIdlesOut(t *testing.T) {
	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerHost: "127.0.0.1",
		DoltServerPort: 3521,
		DoltDatabase:   "beads_serve",
	})

	topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.NoError(t, err)

	assert.Equal(t, proxy.IdleTimeoutNever, topology.ProxyIdle,
		"a finite idle timeout lets the proxy exit during a quiet period and strands serve on a dead port")
	// A zero timeout is the specific value that reads as "use the default"
	// downstream, so pin that it is not what we send.
	assert.NotZero(t, topology.ProxyIdle,
		"zero is the sentinel NewExternalDoltServerUOWProvider replaces with the 30s default")
}

// The database the handshake reports and the database the provider opens are
// the same string, and this is where it is decided. --global swaps it, so the
// swap has to be visible to the caller that reports it (runServe).
func TestResolveServerModeUOWTopology_GlobalSelectsTheGlobalDatabase(t *testing.T) {
	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerHost: "127.0.0.1",
		DoltServerPort: 3521,
		DoltDatabase:   "beads_project",
	})
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")

	old := globalFlag
	globalFlag = true
	t.Cleanup(func() { globalFlag = old })

	topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, "beads_global", topology.Database)
}

// The no-metadata.json corner. The CLI store open in this same process takes
// the literal default database name there (main.go's cfg == nil branch), and
// the whole point of routing serve through the same resolution is that the two
// cannot disagree about which database this workspace is.
//
// BEADS_DOLT_SERVER_DATABASE not being honored on that branch is a real gap,
// but it is the CLI's gap: fixing it on serve's side alone would give one
// process two databases.
func TestResolveServerModeUOWTopology_NoMetadataMatchesTheCLIDatabase(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	require.NoError(t, os.MkdirAll(beadsDir, config.BeadsDirPerm))
	t.Setenv("BEADS_DOLT_SERVER_PORT", "3521")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.1")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "from_the_environment")
	t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", "")

	topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, configfile.DefaultDoltDatabase, topology.Database,
		"serve must open the database the CLI opens in this corner; main.go's cfg == nil branch ignores the env var")
}

// A stale socket path with a live TCP server is a workspace the CLI works in:
// dolt's store open probes the socket and transparently falls back to TCP. Serve
// has to make the same call or the parity this resolution exists for is a claim
// rather than a fact.
//
// Without the fix the socket wins unconditionally and serve fails to connect in
// a workspace where every CLI command succeeds.
func TestResolveServerModeUOWTopology_FallsBackToTCPWhenTheSocketIsDead(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port

	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerHost:   "127.0.0.1",
		DoltServerPort:   port,
		DoltServerSocket: filepath.Join(t.TempDir(), "not-a-live-socket.sock"),
		DoltDatabase:     "beads_serve",
	})
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

	topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.NoError(t, err)

	assert.Empty(t, topology.External.Socket,
		"a dead socket must not win over a live TCP port; the CLI falls back and serve has to agree")
	assert.Equal(t, port, topology.External.Port)
	assert.Equal(t, "127.0.0.1", topology.External.Host)
}

// An IPv6 host may be configured bracketed ("[::1]") as well as bare, in
// metadata.json or BEADS_DOLT_SERVER_HOST, and the CLI store dials both. Serve
// shares this resolution, so it must hand its proxy the bare host:
// ExternalDoltServer joins it with net.JoinHostPort, which turned a bracketed
// host into "[[::1]]:P" and left serve unable to reach a server the CLI used.
func TestResolveServerModeUOWTopology_UnbracketsAnIPv6Host(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata string
		env      string
	}{
		{name: "metadata bracketed", metadata: "[::1]"},
		{name: "metadata bare", metadata: "::1"},
		{name: "env bracketed", metadata: "127.0.0.1", env: "[::1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beadsDir := serverModeBeadsDir(t, &configfile.Config{
				DoltServerHost: tc.metadata,
				DoltServerPort: 3521,
				DoltDatabase:   "beads_serve",
			})
			if tc.env != "" {
				t.Setenv("BEADS_DOLT_SERVER_HOST", tc.env)
			}

			topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
			require.NoError(t, err)
			assert.Empty(t, topology.External.Socket)
			assert.Equal(t, "::1", topology.External.Host)
			assert.Equal(t, 3521, topology.External.Port)
		})
	}
}

// Socket selection belongs to the Dolt transport policy. The UOW topology
// must preserve the policy's answer, even when that answer is a socket that
// cannot be probed by this test.
func TestResolveServerModeUOWTopology_KeepsSocketSelectedByTransportPolicy(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "not-a-live-socket.sock")
	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerHost:   "127.0.0.1",
		DoltServerPort:   3521,
		DoltServerSocket: socket,
		DoltDatabase:     "beads_serve",
	})

	resolverCalls := 0
	topology, err := resolveServerModeUOWTopologyWithTransportResolver(context.Background(), beadsDir, nil,
		func(gotSocket, gotHost string, gotPort int, gotTimeout time.Duration) string {
			resolverCalls++
			assert.Equal(t, socket, gotSocket)
			assert.Equal(t, "127.0.0.1", gotHost)
			assert.Equal(t, 3521, gotPort)
			assert.Equal(t, serverModeSocketProbeTimeout, gotTimeout)
			return socket
		})
	require.NoError(t, err)
	require.Equal(t, 1, resolverCalls, "transport policy must be invoked exactly once")
	assert.Equal(t, socket, topology.External.Socket)
	assert.Zero(t, topology.External.Host, "a selected socket is the transport; host must stay unset")
	assert.Zero(t, topology.External.Port, "a selected socket is the transport; port must stay unset")
}

// The gateway refusal must be decided from the CONFIGURATION, never from the
// result of running the credential command. Reaching it any other way means
// every refused `bd serve` has already spawned the operator's command and
// minted a short-lived identity token it is about to throw away.
//
// The command here fails loudly if it ever runs: without the fix the test sees
// that failure instead of the refusal.
func TestResolveServerModeUOWTopology_RefusesGatewayWithoutRunningTheCommand(t *testing.T) {
	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerHost: "127.0.0.1",
		DoltServerPort: 3521,
		DoltDatabase:   "beads_serve",
	})
	t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", "exit 17")

	_, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "BEADS_DOLT_CREDENTIAL_COMMAND",
		"the refusal has to name what to change")
	assert.Contains(t, err.Error(), "short-lived")
	assert.NotContains(t, err.Error(), "resolving dolt credential command",
		"that wrapper means the command was executed before the refusal was decided")
	assert.NotContains(t, err.Error(), "17",
		"the command's own exit status can only appear if the command ran")
}

// The refusal names the knob to change and what serve cannot do, and stays a
// plain error: storage.ErrUnsupported carries a BACKEND, and typing this one
// would tell a caller that bd serve does not support dolt.
func TestErrServeGatewayCredential_SaysWhatItCannotDo(t *testing.T) {
	err := errServeGatewayCredential()
	require.Error(t, err)

	var unsupported *storage.ErrUnsupported
	assert.False(t, errors.As(err, &unsupported),
		"this is not a backend limitation: bd serve supports dolt, it cannot hold a refreshing identity")
	assert.Contains(t, err.Error(), "BEADS_DOLT_CREDENTIAL_COMMAND")
	assert.Contains(t, err.Error(), "cannot refresh it")
}

// fellBackStore stands in for the workspace's store after dolt.New refused
// the endpoint the environment named and opened the project's declared one
// (dolt.(*DoltStore).DeclaredEndpointConnection).
type fellBackStore struct {
	storage.DoltStorage
	opened dolt.ServerConnection
	ok     bool
}

func (s fellBackStore) DeclaredEndpointConnection() (dolt.ServerConnection, bool) {
	return s.opened, s.ok
}

// bd-wwnw0a: a shell that inherited another workspace's BEADS_DOLT_SERVER_PORT
// (E) runs `bd serve` in a project that declares its own server (D), and E
// holds a database of the same name owned by another project. The root
// pre-run's store open refuses E's database and falls back to D. Resolved
// again on its own, serve's connection puts the environment first and lands
// on E, and nothing on serve's path checks the project's identity: serve
// answered every request from the other project's database while the CLI in
// the same workspace used D. The provider has to follow the store.
func TestResolveServerModeUOWTopology_FollowsTheStoresDeclaredEndpoint(t *testing.T) {
	const envPort, declaredPort = 43201, 43202
	beadsDir := serverModeBeadsDir(t, &configfile.Config{
		DoltServerPort: declaredPort,
		DoltDatabase:   "beads_serve",
	})
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(envPort))
	t.Setenv("BEADS_DOLT_PASSWORD", "")
	opened := dolt.ServerConnection{Host: "127.0.0.1", Port: declaredPort, User: "proj-user", Password: "d-pass", TLS: true}

	// Resolved alone, the connection is the environment's E: what serve
	// fronted before it followed the store.
	unaware, err := resolveServerModeUOWTopology(context.Background(), beadsDir, nil)
	require.NoError(t, err)
	require.Equal(t, envPort, unaware.External.Port)

	// A store whose open did not fall back changes nothing.
	unchanged, err := resolveServerModeUOWTopology(context.Background(), beadsDir, fellBackStore{opened: opened})
	require.NoError(t, err)
	assert.Equal(t, envPort, unchanged.External.Port)

	// serve hands over the root pre-run's store behind its decorators, so the
	// report has to be read through them.
	store := storage.NewHookFiringStore(fellBackStore{opened: opened, ok: true}, nil)
	topology, err := resolveServerModeUOWTopology(context.Background(), beadsDir, store)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", topology.External.Host)
	assert.Equal(t, declaredPort, topology.External.Port,
		"serve must front the server the store opened, not the environment's")
	assert.Empty(t, topology.External.Socket)
	assert.Equal(t, "proj-user", topology.External.User)
	assert.Equal(t, "d-pass", topology.RootPassword,
		"the provider presents the identity the store's open presented there")
	assert.True(t, topology.External.TLSRequired)
	assert.Equal(t, "beads_serve", topology.Database)
}
