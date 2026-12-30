// Package doltserver manages the lifecycle of a local dolt sql-server process.
// It provides transparent auto-start so that `bd init` and `bd <command>` work
// without manual server management.
//
// Port assignment uses OS-assigned ephemeral ports by default. When no explicit
// port is configured (env var, config.yaml, metadata.json), Start() asks the OS
// for a free port via net.Listen(":0"), passes it to dolt sql-server, and writes
// the actual port to dolt-server.port. This eliminates the birthday-problem
// collisions that plagued the old hash-derived port scheme (GH#2098, GH#2372).
//
// Users with explicit port config via BEADS_DOLT_SERVER_PORT env var or
// config.yaml always use that port instead, with conflict detection via
// reclaimPort.
//
// Server state files (PID, port, log, lock) live in the .beads/ directory.
package doltserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
	_ "github.com/go-sql-driver/mysql"
	"gopkg.in/yaml.v3"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/fdhygiene"
	"github.com/steveyegge/beads/internal/githooksenv"
	"github.com/steveyegge/beads/internal/gittraceenv"
	"github.com/steveyegge/beads/internal/lockfile"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// ErrServerNotRunning is returned by Stop when the Dolt server is not running.
// Callers can use errors.Is to distinguish this expected condition from real
// failures (GH#2670).
var ErrServerNotRunning = errors.New("dolt server is not running")

// IgnoreNotRunning strips ErrServerNotRunning from err and returns any
// remaining errors (typically cleanup failures). If the only error was the
// sentinel, it returns nil. Handles both errors.Join (multi-unwrap) and
// standard fmt.Errorf wrapping (single-unwrap).
//
// IMPORTANT: call directly on Stop()/StopWithForce() return values only.
// Do not wrap the error before passing it here — wrapping may hide joined
// cleanup errors from the multi-unwrap path.
func IgnoreNotRunning(err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrServerNotRunning) {
		return err // unrelated error, pass through
	}
	// Multi-error from errors.Join: filter out the sentinel, keep the rest.
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var remaining []error
		for _, e := range joined.Unwrap() {
			if e != nil && !errors.Is(e, ErrServerNotRunning) {
				remaining = append(remaining, e)
			}
		}
		return errors.Join(remaining...)
	}
	// Single-wrapped error (e.g., fmt.Errorf("%w", ErrServerNotRunning)):
	// the sentinel is the only meaningful content, so treat as pure sentinel.
	return nil
}

// PIDFileName and PortFileName are the canonical state file names used by the
// Dolt server lifecycle. They are exported so cross-package tests can reference
// the same names as the production code.
const (
	PIDFileName  = "dolt-server.pid"
	PortFileName = "dolt-server.port"
)

// maxEphemeralPortAttempts is the number of times Start() retries ephemeral
// port allocation when the TOCTOU race causes a bind failure.
const maxEphemeralPortAttempts = 10

// DefaultSharedServerPort is the default port for shared server mode.
// Uses 3308 to avoid conflict with the orchestrator which uses 3307.
const DefaultSharedServerPort = 3308

// GlobalDatabaseName is the SQL database name for the project-agnostic
// global issue database in shared-server mode.
const GlobalDatabaseName = "beads_global"

// GlobalIssuePrefix is the issue prefix used in the global database.
const GlobalIssuePrefix = "global"

// GlobalProjectID is the well-known sentinel UUID for the global database.
// Used for project identity verification — the global DB doesn't belong to
// any single project, so it uses this fixed value instead of a random UUID.
const GlobalProjectID = "00000000-0000-0000-0000-000000000000"

// IsSharedServerMode returns true if shared server mode is enabled.
// Checks (in priority order):
//  1. BEADS_DOLT_SHARED_SERVER env var ("1" or "true")
//  2. dolt.shared-server in config.yaml
//
// Shared server mode means all projects on this machine share a single
// dolt sql-server process at SharedServerDir(), each using its own
// database (already unique via prefix-based naming in bd init).
func IsSharedServerMode() bool {
	if v := os.Getenv("BEADS_DOLT_SHARED_SERVER"); v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	return config.GetBool("dolt.shared-server")
}

// IsSharedServerModeForDir resolves shared-server mode for a diagnostic target.
// A process environment override remains authoritative. Otherwise an explicit
// target config wins over the active workspace's merged config.
func IsSharedServerModeForDir(beadsDir string) bool {
	if raw, ok := os.LookupEnv("BEADS_DOLT_SHARED_SERVER"); ok && strings.TrimSpace(raw) != "" {
		enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
		return err == nil && enabled
	}
	if raw := strings.TrimSpace(config.GetStringFromDir(beadsDir, "dolt.shared-server")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		return err == nil && enabled
	}
	return config.GetBool("dolt.shared-server")
}

// ResolveServerDirForTarget returns the state directory belonging to a
// diagnostic target rather than whichever workspace launched the process.
func ResolveServerDirForTarget(beadsDir string) string {
	if IsSharedServerModeForDir(beadsDir) {
		if dir, err := SharedServerPath(); err == nil {
			return dir
		}
	}
	return beadsDir
}

func IsDebugMode() bool {
	if v := os.Getenv("BEADS_DOLT_DEBUG"); v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	return config.GetBool("dolt.debug")
}

func DebugProfileDir(beadsDir string) string {
	p := filepath.Join(resolveServerDir(beadsDir), "dolt-pprof")
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

const debugProfileFilename = "cpu.pprof"

func rotateDebugProfile(beadsDir string) {
	profDir := DebugProfileDir(beadsDir)
	src := filepath.Join(profDir, debugProfileFilename)
	info, err := os.Stat(src)
	if err != nil || info.Size() == 0 {
		// No profile to rotate (server killed before flush, or never started in debug).
		return
	}
	ts := time.Now().UTC().Format("20060102T150405Z")
	dst := filepath.Join(profDir, fmt.Sprintf("cpu-%s.pprof", ts))
	if err := os.Rename(src, dst); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not rotate %s → %s: %v\n", src, dst, err)
		return
	}
	fmt.Fprintf(os.Stderr, "Debug: cpu profile rotated to %s\n", dst)
}

// IsAutoStartDisabled returns true if the dolt server should NOT be
// auto-started or managed by bd. When true, KillStaleServers and
// auto-start are suppressed — the server is externally managed (e.g.,
// by systemd).
//
// Either source can disable auto-start independently — there is no way
// to force-enable via env when the config file says disabled. Accepted
// disable values: any value strconv.ParseBool recognizes as false
// ("0", "f", "F", "false", "FALSE", "False") plus "off" (case-insensitive)
// for backward compatibility.
//
// This is used by KillStaleServers and Start to avoid killing or
// interfering with externally-managed dolt processes (GH#2641).
func IsAutoStartDisabled() bool {
	if isFalsyBool(os.Getenv("BEADS_DOLT_AUTO_START")) {
		return true
	}
	return isFalsyBool(config.GetString("dolt.auto-start"))
}

// externalNonLocalhostHost reports the configured Dolt server host when
// bd does not run its server there (configfile.BdRunsServerAt): another
// machine, the IPv6 loopback, or another loopback address. Returns
// (host, true) when external, ("", false) otherwise.
//
// Used to branch error messages in EnsureRunning so operators with a
// non-localhost server are not told to "bd dolt start" — that command
// won't help them and reinforces a wrong mental model (GH#3518).
//
// Falls back to a zero Config when no metadata.json exists in beadsDir
// so env-only configurations (BEADS_DOLT_SERVER_HOST set, no on-disk
// config) are still detected. Metadata read errors are treated as "not
// external" — the existing local-flavored error message is the safer
// fallback and the configfile error will surface elsewhere. The metadata is
// read without migrating it (LoadForDiscovery): an error message must not
// rewrite a legacy config.json, in a workspace bd may not have admitted.
func externalNonLocalhostHost(beadsDir string) (string, bool) {
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil {
		return "", false
	}
	if cfg == nil {
		cfg = &configfile.Config{}
	}
	if !cfg.IsDoltServerMode() {
		return "", false
	}
	host := cfg.GetDoltServerHost()
	if configfile.BdRunsServerAt(host) {
		return "", false
	}
	return host, true
}

// isFalsyBool returns true when s is a recognized "false" value:
// anything strconv.ParseBool accepts as false, or "off" (case-insensitive).
// Leading/trailing whitespace is trimmed before parsing.
func isFalsyBool(s string) bool {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") {
		return true
	}
	b, err := strconv.ParseBool(s)
	return err == nil && !b
}

// readyTimeout returns the timeout awaitOwnedListener uses when starting the
// dolt sql-server. Defaults to 10 seconds, but can be overridden via the
// BEADS_DOLT_READY_TIMEOUT environment variable (positive integer seconds).
// First-run Dolt SQL engine initialization can take ~60s on slower hardware
// where the privileges.db, stats subrepo, and other bootstrap work must
// happen before the MySQL listener accepts TCP connections. See GH#3142.
func readyTimeout() time.Duration {
	const defaultTimeout = 10 * time.Second
	v := strings.TrimSpace(os.Getenv("BEADS_DOLT_READY_TIMEOUT"))
	if v == "" {
		return defaultTimeout
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 1 {
		fmt.Fprintf(os.Stderr,
			"Warning: BEADS_DOLT_READY_TIMEOUT=%q is not a positive integer; using default %s\n",
			v, defaultTimeout)
		return defaultTimeout
	}
	return time.Duration(secs) * time.Second
}

// SharedServerPath returns the directory for shared server state files without
// creating it. Override with BEADS_SHARED_SERVER_DIR for testing or custom
// layouts; otherwise it resolves to ~/.beads/shared-server/.
// relativeSharedDirWarning says once per process that a relative
// BEADS_SHARED_SERVER_DIR is ignored.
var relativeSharedDirWarning sync.Once

func SharedServerPath() (string, error) {
	// Only an absolute path counts: a relative one would name a different
	// directory in every working directory bd runs in.
	// (doltsecure.SharedServerDirFromEnv, which a kept secure_file_priv is
	// also checked against.)
	if d, relative := doltsecure.SharedServerDirFromEnv(); d != "" {
		return d, nil
	} else if relative != "" {
		relativeSharedDirWarning.Do(func() {
			fmt.Fprintf(os.Stderr, "beads: ignoring BEADS_SHARED_SERVER_DIR=%q: it must be an absolute path\n", relative)
		})
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, ".beads", "shared-server"), nil
}

// SharedServerDir returns the directory for shared server state files.
// Returns ~/.beads/shared-server/ (created on first use).
// Override with BEADS_SHARED_SERVER_DIR env var for testing or custom layouts.
func SharedServerDir() (string, error) {
	dir, err := SharedServerPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, config.BeadsDirPerm); err != nil {
		return "", fmt.Errorf("cannot create shared server directory %s: %w", dir, err)
	}
	return dir, nil
}

// SharedDoltDir returns the dolt data directory for the shared server.
// Returns ~/.beads/shared-server/dolt/ (created on first use).
func SharedDoltDir() (string, error) {
	serverDir, err := SharedServerDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(serverDir, "dolt")
	if err := os.MkdirAll(dir, config.BeadsDirPerm); err != nil {
		return "", fmt.Errorf("cannot create shared dolt directory %s: %w", dir, err)
	}
	return dir, nil
}

// resolveServerDir returns the canonical server directory for dolt state files.
// In shared server mode, returns ~/.beads/shared-server/ instead of the
// project's .beads/ directory.
func resolveServerDir(beadsDir string) string {
	if IsSharedServerMode() {
		dir, err := SharedServerDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: shared server directory unavailable, using per-project mode: %v\n", err)
			return beadsDir
		}
		return dir
	}
	return beadsDir
}

// ResolveServerDir is the exported version of resolveServerDir.
// CLI commands use this to resolve the server directory before calling
// Start, Stop, or IsRunning.
func ResolveServerDir(beadsDir string) string {
	return resolveServerDir(beadsDir)
}

// ResolveDoltDir returns the dolt data directory for the given beadsDir.
// It checks the BEADS_DOLT_DATA_DIR env var and metadata.json for a custom
// dolt_data_dir, falling back to the default .beads/dolt/ path.
//
// Note: we check for metadata.json existence before calling configfile.Load
// to avoid triggering the config.json → metadata.json migration side effect,
// which would create files in the .beads/ directory unexpectedly.
func ResolveDoltDir(beadsDir string) string {
	// Shared server mode: use centralized dolt data directory
	if IsSharedServerMode() {
		dir, err := SharedDoltDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: shared dolt directory unavailable, using per-project mode: %v\n", err)
		} else {
			return dir
		}
	}

	// Env var, metadata.json dolt_data_dir (stat-guarded), then default —
	// shared with the side-effect-free DoltDirPath so the two resolvers
	// cannot drift.
	return projectDoltDirPath(beadsDir)
}

// Config holds the server configuration.
type Config struct {
	BeadsDir string     // Path to .beads/ directory
	Port     int        // MySQL protocol port (0 = allocate ephemeral port on Start)
	Host     string     // Bind address (default: 127.0.0.1)
	Mode     ServerMode // Server ownership mode (Owned, External, Embedded)
	// RemotesAPIPort is the configured Dolt remotesapi listener. Zero means
	// disabled. Unlike the SQL port, bd never assigns this implicitly: opening a
	// network replication endpoint must be an explicit operator decision.
	//
	// CAVEAT: dolt sql-server binds the remotesapi listener on all interfaces
	// and serves it unauthenticated, unlike the managed SQL listener on
	// cfg.Host (normally 127.0.0.1). Only enable it where a firewall, private
	// interface, or tunnel bounds who can reach the port.
	RemotesAPIPort int

	// PortSource records which step of the precedence chain (see
	// portSources) resolved Port. PortSourceUnset when Port == 0. Callers
	// that auto-start a replacement server use this to decide whether
	// silently retargeting to a different port is safe (GH#4052): safe for
	// bd's own port-file bookkeeping, not safe for a source where the user
	// (or config on the user's behalf) explicitly asserted the port.
	PortSource PortSource

	// PortSharedServer records whether Port was resolved in shared-server
	// mode (BEADS_DOLT_SHARED_SERVER=1): either because port resolution
	// consulted the shared server directory's sources, or because no source
	// resolved a port and DefaultConfig fell back to DefaultSharedServerPort.
	// Orthogonal to PortSource — a shared-mode port can come from any source
	// (env, port file, config.yaml, ...). Callers use this together with
	// PortSource.IsAuthoritative() to decide whether auto-starting a
	// repo-local server on a different port is safe: it never is here,
	// because the shared server is a different database than whatever
	// auto-start would create locally (GH#4052).
	PortSharedServer bool
}

// State holds runtime information about a managed server.
type State struct {
	Running        bool   `json:"running"`
	PID            int    `json:"pid"`
	Port           int    `json:"port"`
	RemotesAPIPort int    `json:"remotesapi_port,omitempty"`
	DataDir        string `json:"data_dir"`
}

// file paths within .beads/
func pidPath(beadsDir string) string  { return filepath.Join(beadsDir, PIDFileName) }
func logPath(beadsDir string) string  { return filepath.Join(beadsDir, "dolt-server.log") }
func lockPath(beadsDir string) string { return filepath.Join(beadsDir, "dolt-server.lock") }
func portPath(beadsDir string) string { return filepath.Join(beadsDir, PortFileName) }

// MaxDoltServers is the hard ceiling on concurrent dolt sql-server processes.
// Allows up to 3 (e.g., multiple projects).
func maxDoltServers() int {
	return 3
}

// allocateEphemeralPort asks the OS for a free TCP port on host.
// It binds to port 0, reads the assigned port, and closes the listener.
// The caller should pass the returned port to dolt sql-server promptly
// to minimize the TOCTOU window; Start still has to prove the server it
// launched is the one that bound it (see awaitOwnedListener). A var so tests
// can hand Start a port another process holds.
var allocateEphemeralPort = func(host string) (int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return 0, fmt.Errorf("allocating ephemeral port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

// isPortAvailable checks if a TCP port is available for binding.
func isPortAvailable(host string, port int) bool {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// reclaimPort ensures an explicit (user-configured) port is available for use.
// Only called for explicit ports (env var, config.yaml, metadata.json).
// If the port is busy:
//   - If our dolt server (same data dir) → return its PID for adoption
//   - If a stale/orphan dolt sql-server holds it → kill it and reclaim
//   - If another project's dolt or a non-dolt process → return error
//
// Returns (adoptPID, nil) when an existing server should be adopted.
// Returns (0, nil) when the port is free for a new server.
// Returns (0, err) when the port can't be used.
func reclaimPort(host string, port int, beadsDir string) (adoptPID int, err error) {
	if isPortAvailable(host, port) {
		return 0, nil // port is free
	}

	// Port is busy — find out what's using it
	pid := findPIDOnPort(port)
	if pid == 0 {
		// Can't identify the process; port may be in TIME_WAIT or transient use.
		// Wait briefly and retry.
		time.Sleep(2 * time.Second)
		if isPortAvailable(host, port) {
			return 0, nil
		}
		return 0, fmt.Errorf("port %d is busy but cannot identify the process.\n\nCheck with: %s", port, fmt.Sprintf(portConflictHint, port))
	}

	// Check if it's a dolt sql-server process
	if !isDoltProcess(pid) {
		return 0, fmt.Errorf("port %d is in use by a non-dolt process (PID %d).\n\n%s\n\nFree the port or configure a different one with: bd dolt set port <port>", port, pid, portConflictDiagnostics(port))
	}

	// It's a dolt process. Check if it's one we should adopt.

	// Check if the process is using our data directory (CWD matches our dolt dir).
	// dolt sql-server is started with cmd.Dir = doltDir, so CWD is the data dir.
	doltDir := ResolveDoltDir(beadsDir)
	if isProcessInDir(pid, doltDir) {
		return pid, nil // our server — adopt it
	}

	// Another beads project's Dolt server is on this port.
	return 0, fmt.Errorf("port %d is in use by another project's dolt server (PID %d).\n\n%s\n\nFree the port or use a different one with: bd dolt set port <port>", port, pid, portConflictDiagnostics(port))
}

// portConflictDiagnostics returns a multi-line block of operator-actionable
// hints for diagnosing what's holding a port. Combines the platform-specific
// listener-discovery command with a docker-in-the-loop hint that frequently
// applies in practice — operators running their own dolt sql-server in a
// container don't realize bd would otherwise try to start a competing
// instance and lose the race (GH#3516).
func portConflictDiagnostics(port int) string {
	return fmt.Sprintf("Identify the listener:\n  %s\n\n"+
		"If the listener is YOUR own Dolt instance (e.g., a docker container "+
		"or systemd unit you manage), bd does not need to start a new server. "+
		"Configure bd to talk to the existing server instead:\n"+
		"  export BEADS_DOLT_SERVER_HOST=<host>  # 127.0.0.1 for local container\n"+
		"  export BEADS_DOLT_SERVER_PORT=%d\n"+
		"  bd dolt status   # verify reachable",
		fmt.Sprintf(portConflictHint, port), port)
}

// readDoltProcesses reads the dolt sql-server process list. It is a variable
// so tests can simulate a process list that cannot be read.
var readDoltProcesses = readDoltProcessPIDs

// listDoltProcessPIDs returns PIDs of all running dolt sql-server processes,
// or nil when the process list cannot be read. Callers derive count (len) and
// membership (linear scan) from the returned slice.
func listDoltProcessPIDs() []int {
	pids, _ := readDoltProcesses()
	return pids
}

// countDoltProcesses returns the number of running dolt sql-server processes.
func countDoltProcesses() int { return len(listDoltProcessPIDs()) }

// isDoltProcess checks if a PID belongs to a running dolt sql-server. It
// returns false when the process list cannot be read; use doltProcessStatus
// where that case needs to be handled separately.
func isDoltProcess(pid int) bool {
	isDolt, _ := doltProcessStatus(pid)
	return isDolt
}

// doltProcessStatus reports whether pid belongs to a running dolt sql-server.
// known is false when the process list could not be read, in which case
// isDolt carries no information.
func doltProcessStatus(pid int) (isDolt, known bool) {
	pids, err := readDoltProcesses()
	if err != nil {
		debug.Logf("cannot confirm PID %d is a dolt sql-server: %v\n", pid, err)
		return false, false
	}
	for _, p := range pids {
		if p == pid {
			return true, true
		}
	}
	return false, true
}

// readPortFile reads the actual port from the port file, if it exists.
// Returns 0 if the file doesn't exist or is unreadable.
func readPortFile(beadsDir string) int {
	data, err := os.ReadFile(portPath(beadsDir))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return port
}

// writePortFile records the actual port the server is listening on.
// Write-temp-then-rename: a plain os.WriteFile truncates in place, so a
// concurrent readPortFile can observe an empty or partial file and resolve
// port 0 (or a truncated port). Rename within .beads is atomic.
func writePortFile(beadsDir string, port int) error {
	path := portPath(beadsDir)
	tmp, err := os.CreateTemp(beadsDir, PortFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) //nolint:errcheck // no-op after successful rename
	if _, err := tmp.WriteString(strconv.Itoa(port)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// EnsurePortFile makes the repo-local port file match the connected server port.
// This is a best-effort repair path for upgraded repos that are missing
// .beads/dolt-server.port even though commands can still connect.
func EnsurePortFile(beadsDir string, port int) error {
	if beadsDir == "" || port <= 0 {
		return nil
	}
	existing := readPortFile(beadsDir)
	if existing == port {
		return nil
	}
	if existing > 0 {
		fmt.Fprintf(os.Stderr, "Info: updating port file %d → %d in %s\n", existing, port, beadsDir)
	}
	return writePortFile(beadsDir, port)
}

// ReadPortFile returns the port from the project's dolt-server.port file,
// or 0 if the file doesn't exist or is invalid. Exported for use by bd init
// to detect whether this project has its own running server (GH#2336).
func ReadPortFile(beadsDir string) int {
	return readPortFile(beadsDir)
}

// ManagesLiveServerOnPort reports whether beadsDir has a dolt sql-server that
// bd brought under management FOR IT and that is still alive on port. It is
// the affirmative proof of ownership available from local state: bd writes
// both state files in Start(), so a workspace that can show a live PID beside
// a port file naming the port a caller is actually connected on is a workspace
// whose server bd started — or adopted — for itself. Two file reads and a
// signal 0 cannot separate those two, which is why the invariant is stated
// that way; see the residual gaps below.
//
// The absence of that proof is what matters at the call sites. An operator who
// points bd at an endpoint — through BEADS_DOLT_SERVER_PORT, a config.yaml
// pin, `bd init --server-port`, or a hand-built library Config — produces no
// state files at all, because bd never started anything. Nothing else about
// the connection distinguishes the two: both end as "a local TCP dolt
// sql-server on port N".
//
// Read-only, deliberately. IsRunning answers a similar question but repairs as
// it goes: it deletes stale PID and port files, and will stop an orphaned
// server whose port it cannot determine. Callers that are merely classifying a
// connection must not mutate a workspace's server state as a side effect, so
// this duplicates the two cheap checks rather than reusing IsRunning.
//
// Two residual gaps remain, both of which answer "owned" for a server bd did
// not launch. Both are narrower than what trusting the port file alone — or
// ResolveServerMode alone — left open, and #6123 owns closing them as part of
// reconciling the four resolvers that answer "is this dolt server ours?".
//
// Adopted server (the wider of the two). Start() writes these same two state
// files for a server it adopts rather than launches: reclaimPort returns the
// PID of a dolt process whose CWD is this workspace's dolt dir, and Start
// records that foreign PID and the port before reporting Running. So an
// operator running `dolt sql-server` over .beads/dolt under systemd or a
// container — exactly the operator portConflictDiagnostics addresses — mints
// this proof by typing `bd dolt start`.
//
// Typing it is not required, though, and the effect does not wear off. The
// storage layer dials with a 500 ms timeout, so any open that times out —
// under load, or inside a systemd/container restart window — reaches the same
// adopt branch through its auto-start path with no operator action at all.
// Nothing suppresses that by default for the topology this predicate exists to
// gate: when the endpoint comes only from BEADS_DOLT_SERVER_PORT,
// ResolveServerMode still answers Owned (that is the bug being closed here), so
// EnsureRunningDetailed's ServerModeExternal branch never fires and Start()
// proceeds. Once the adopt branch has written the two files they stay:
// IsRunning clears them only for a PID that is corrupt, dead, or missing from a
// readable process list, and an adopted server is a live dolt process on all three counts. The workspace
// then answers "owned" from that point on, so a single timed-out dial disarms
// the gate permanently.
//
// One setting does suppress it: `dolt.auto-start: false` (or
// BEADS_DOLT_AUTO_START=0) fails serverOpenCanAutoStart and IsAutoStartDisabled,
// so a timed-out open errors instead of adopting. That closes the incidental
// route only. `bd dolt start` consults IsAutoStartDisabled solely to refuse
// creating a new, empty database (bd-7pkvvd); a start over existing data still
// adopts, so the deliberate route above stays open. It is the one mitigation an
// operator has while #6123 is open.
//
// Closing it means recording adoption distinctly from launch (skip the write on
// the adopt branch, or mark it so this helper declines it), which is a behavior
// change on the auto-start path and belongs with #6123 rather than in a
// gate-hardening patch — though incidental and permanent is a sharper argument
// for #6123 than a resolver tidy-up would be. It is unix-only in practice:
// isProcessInDir returns false on Windows, so reclaimPort never takes the
// CWD-match adopt branch there.
//
// Recycled PID (narrower). This stops short of IsRunning's isDoltProcess()
// command-name check, which shells out to `ps` (PowerShell on Windows) —
// measured at hundreds of milliseconds on a busy machine, and this runs on
// every writable open. So: the recorded server died, an unrelated live process
// inherited its PID number, AND the port file still names the port some other
// server now answers on. It fails toward "owned" only when all three coincide.
// Note that isDoltProcess here would close only this gap, not the adopted-server
// one — reclaimPort already requires isDoltProcess before it will adopt. The
// liveness check here is the strict one: a PID this user may not signal
// (EPERM), such as a recorded PID recycled to another account's process, fails
// it, although IsRunning counts that process as alive.
//
// Callers needing certainty over latency should use IsRunning, or
// IsTrackedServerRunning when they must not mutate the state files.
func ManagesLiveServerOnPort(beadsDir string, port int) bool {
	if beadsDir == "" || port <= 0 {
		return false
	}
	// The port file first: it is the cheaper read, and a workspace pointed at
	// somebody else's endpoint usually has no port file at all.
	if readPortFile(beadsDir) != port {
		return false
	}
	data, err := os.ReadFile(pidPath(beadsDir))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	return isSignalableProcess(pid)
}

// IsTrackedServerRunning reports whether beadsDir's state files name a
// running dolt sql-server: the port file holds a port, and the PID file a live
// process that isDoltProcess accepts. With a port file present that is when
// IsRunning reports Running, so Start reports the tracked server instead of
// initializing the data dir and launching one. The exception is a process list
// that cannot be read: IsRunning then reports the tracked server as Running
// (GH#7214), while this answers false, the refusing direction for its caller.
//
// Read-only, unlike IsRunning, which deletes the state files of a PID that is
// dead or not dolt and can stop a server whose port it cannot determine.
// Unlike ManagesLiveServerOnPort it rejects a recycled PID, at the cost of a
// `ps` call (PowerShell on Windows), so keep it off the every-open path.
func IsTrackedServerRunning(beadsDir string) bool {
	if readPortFile(beadsDir) <= 0 {
		return false
	}
	data, err := os.ReadFile(pidPath(beadsDir))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	return isProcessAlive(pid) && isDoltProcess(pid)
}

// ServerInfoFileName is the file `dolt sql-server` keeps in the .dolt
// directory of the data directory it serves, as pid:port:secret, while it
// runs. A dolt CLI command run in a database that a live server holds reads
// it to hand the command to that server, through localhost:port.
const ServerInfoFileName = "sql-server.info"

// ServesDatabaseDirOnPort reports whether dir, a Dolt database directory, is
// served by a live dolt sql-server listening on port, by the test the dolt
// CLI makes before it hands a command run in dir to a server: the database
// is locked (databaseLocked), and the first server info file found, in dir's
// own .dolt (a server started in the database) or else in its parent's (a
// multi-database data directory, as bd's own server serves .beads/dolt),
// names a process that is live by the dolt CLI's own signal test
// (serverInfoProcessExists). That file must also name port. A database
// directory nothing serves is locked by nobody, even a copy that carries a
// live server's info file (a cp -a of .beads/dolt taken while the server
// ran), so a dolt CLI run there works on its files instead of handing the
// command to the server on port.
//
// The first file found decides, as for the dolt CLI. One whose process is
// gone does not hand the question to the parent's file: the dolt CLI command
// bd would run removes it and then works on the directory's files without
// reading the parent's, so that command never reaches the parent's server.
// Until something removes the file (any dolt CLI command run in the
// database does), bd takes the SQL route, which reaches that server anyway.
//
// A file a server left behind is no proof even where its PID now names
// another process (a reused PID, or the host's PID 1 for a file a stopped
// container server left on a bind mount, which a signal reaches with EPERM
// and so counts as live): the lock went with the server. Neither check needs
// ps, so the proof holds where the process list cannot be read (GH#7214). A
// server whose file is above the parent, where the dolt CLI also searches,
// gets bd's SQL route, which reaches it anyway. Read-only: it never removes a
// stale file, and never creates, writes or holds the lock.
func ServesDatabaseDirOnPort(dir string, port int) bool {
	if dir == "" || port <= 0 {
		return false
	}
	for _, d := range []string{dir, filepath.Dir(dir)} {
		data, err := os.ReadFile(filepath.Join(d, ".dolt", ServerInfoFileName)) //nolint:gosec // G304: fixed file name in the store's CLIDir or its parent
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false
		}
		parts := strings.Split(strings.TrimSpace(string(data)), ":")
		if len(parts) != 3 {
			return false
		}
		pid, perr := strconv.Atoi(parts[0])
		infoPort, portErr := -1, error(nil) // "-": a socket-only server
		if parts[1] != "-" {
			infoPort, portErr = strconv.Atoi(parts[1])
		}
		if perr != nil || portErr != nil || pid <= 0 {
			return false
		}
		return infoPort == port && serverInfoProcessExists(pid) && databaseLocked(dir)
	}
	return false
}

// databaseLocked reports whether a process holds the lock dolt takes on the
// database in dir, .dolt/noms/LOCK, which every dolt process that has the
// database open holds, a dolt sql-server for as long as it serves it. The
// dolt CLI tries to take it to tell whether a server has the database. This
// asks the same way, but for a shared lock and without waiting, and gives it
// straight back; a dolt process opening the database at that instant still
// gets the lock, since dolt waits up to 100ms for it. It never creates,
// writes or removes the file. On Windows the shared lock spans every byte
// (lockfile.FlockSharedNonBlock), so it meets the byte either of Dolt's lock
// libraries locks: byte 0 (github.com/dolthub/fslock, which older Dolt
// releases use) or byte 1<<63 (github.com/dolthub/file-locks). A lock that
// is busy (lockfile.ErrLockBusy) counts as locked: a dolt process holds it.
// A database with no lock file, one whose lock file this cannot open, or one
// whose lock call fails for any other reason counts as not locked: no dolt
// process has opened it, or a dolt CLI run there could not open it either,
// and ServesDatabaseDirOnPort's callers then take the SQL route. dir is the
// store's CLI directory (.beads/dolt/<db> by default, or <db> under a custom
// dolt_data_dir or under the shared server's data directory). This probe is the
// one exception AGENTS.md's storage boundary grants to its rule against
// beads-side flocks, until the Dolt driver can report whether a directory is
// served.
func databaseLocked(dir string) bool {
	f, err := os.Open(filepath.Join(dir, ".dolt", "noms", "LOCK")) //nolint:gosec // G304: fixed file name in the store's CLIDir
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if err := lockfile.FlockSharedNonBlock(f); err != nil {
		return errors.Is(err, lockfile.ErrLockBusy)
	}
	_ = lockfile.FlockUnlock(f)
	return false
}

// PortFileSnapshot captures the exact prior contents of a project's port
// file, so a caller that speculatively lets EnsureRunningDetailed write a
// new one can restore the pre-call state exactly if it later decides not to
// use the new server (GH#4052 fail-closed paths). Existed is false when the
// file did not exist before the snapshot; in that case Data is nil and
// RestorePortFile removes the file rather than rewriting it.
type PortFileSnapshot struct {
	Data    []byte
	Existed bool
}

// SnapshotPortFile captures the current on-disk state of beadsDir's port
// file (see PortFileSnapshot). Read-only; does not mutate anything.
func SnapshotPortFile(beadsDir string) (PortFileSnapshot, error) {
	data, err := os.ReadFile(portPath(beadsDir))
	if err != nil {
		if os.IsNotExist(err) {
			return PortFileSnapshot{}, nil
		}
		return PortFileSnapshot{}, err
	}
	// Copy: os.ReadFile's backing array should not be retained/mutated by
	// later callers of the same path.
	cp := make([]byte, len(data))
	copy(cp, data)
	return PortFileSnapshot{Data: cp, Existed: true}, nil
}

// RestorePortFile restores beadsDir's port file to the state captured by
// snap: removes the file if it did not exist before, or rewrites it with the
// exact prior bytes (write-temp-then-rename, matching writePortFile, so a
// concurrent reader never observes a partially written file). Used on
// fail-closed auto-start paths (GH#4052) that must leave no port-file trace
// of a server they decided not to use.
func RestorePortFile(beadsDir string, snap PortFileSnapshot) error {
	path := portPath(beadsDir)
	if !snap.Existed {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tmp, err := os.CreateTemp(beadsDir, PortFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) //nolint:errcheck // no-op after successful rename
	if _, err := tmp.Write(snap.Data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func configYamlPort(beadsDir string) int {
	return configYamlPortAtDoltDir(ResolveDoltDir(beadsDir))
}

// DoltConfigYamlPort is the port chain's step after the port file
// (PortSourceDoltConfigYaml) on its own: the listener.port of the Dolt
// server config.yaml in beadsDir's Dolt data directory, or 0 when there is
// no such file or it does not parse. It resolves that directory without
// creating it (DoltDirPath). A caller that ranks the chain's sources itself
// reads it here: resolving the chain prints metadata.json
// dolt_server_port's deprecation warning when it reaches that step.
func DoltConfigYamlPort(beadsDir string) int {
	return configYamlPortAtDoltDir(DoltDirPath(beadsDir))
}

func configYamlPortAtDoltDir(doltDir string) int {
	path := filepath.Join(doltDir, "config.yaml")
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, path)
	if err != nil {
		return 0
	}
	return cfg.Port()
}

// PortSource identifies which step of the port-resolution precedence chain
// (see portSources) produced a Config's Port. Callers use it to distinguish
// a port the user explicitly asserted (authoritative) from bd's own
// bookkeeping (the gitignored port file), which auto-start is free to
// replace without confirmation (GH#4052).
type PortSource string

const (
	// PortSourceUnset means no source resolved a port (Port == 0); Start()
	// will allocate an ephemeral port.
	PortSourceUnset PortSource = ""
	// PortSourceEnv is the BEADS_DOLT_SERVER_PORT environment variable.
	PortSourceEnv PortSource = "env"
	// PortSourcePortFile is the gitignored .beads/dolt-server.port file that
	// bd itself writes and rewrites as part of normal server bookkeeping.
	PortSourcePortFile PortSource = "port_file"
	// PortSourceDoltConfigYaml is the Dolt server's own config.yaml
	// (listener.port) in the dolt data directory.
	PortSourceDoltConfigYaml PortSource = "dolt_config_yaml"
	// PortSourceConfigYaml is Beads' project/global config.yaml (dolt.port).
	PortSourceConfigYaml PortSource = "config_yaml"
	// PortSourceGlobalConfig is retained as an alias of PortSourceConfigYaml
	// for callers that think of it as "global config" (~/.config/bd/config.yaml
	// resolves through the same config.GetYamlConfig("dolt.port") lookup).
	PortSourceGlobalConfig = PortSourceConfigYaml
	// PortSourceMetadataJSON is the deprecated metadata.json dolt_server_port
	// fallback. Still an explicit user/tooling assertion, not bd bookkeeping.
	PortSourceMetadataJSON PortSource = "metadata_json"
	// PortSourceExternalHostDefault is the documented default port (3307)
	// assumed for a host-inferred external server when no port source
	// resolved (GH#3545): the user asserted a remote host, so bd fills in
	// the default port rather than dialing :0 or allocating locally.
	PortSourceExternalHostDefault PortSource = "external_host_default"
	// PortSourceCallerExplicit is an already-nonzero Config.ServerPort set by
	// the caller before applyConfigDefaults runs (e.g. `bd init
	// --server-port`, or initGlobalDatabaseConfig's copy-forward of it) —
	// a direct user/tooling assertion, outranking the
	// BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT env vars (be-wf9a.1).
	PortSourceCallerExplicit PortSource = "caller_explicit"
	// PortSourceSharedServerDefault is DefaultSharedServerPort (3308), filled
	// in when shared-server mode is on and no other source resolved a port.
	// NOT authoritative: bd picked it on the user's behalf, exactly like the
	// port file. It exists so DefaultConfig never returns a nonzero Port with
	// PortSourceUnset — without it, a bd-chosen shared default is
	// indistinguishable from a caller assertion and applyConfigDefaults
	// stamps it PortSourceCallerExplicit, which silently disables the
	// BEADS_DOLT_SERVER_PORT override and turns a benign auto-start port
	// change into a hard failure (GH#4052, be-9tju).
	PortSourceSharedServerDefault PortSource = "shared_server_default"
)

// IsAuthoritative reports whether this source represents a user (or
// tooling-on-the-user's-behalf) assertion of where the Dolt server lives, as
// opposed to bd's own bookkeeping (the port file). Auto-start may freely
// replace a non-authoritative port; it must not silently replace an
// authoritative one (GH#4052).
func (s PortSource) IsAuthoritative() bool {
	switch s {
	case PortSourceEnv, PortSourceDoltConfigYaml, PortSourceConfigYaml, PortSourceMetadataJSON, PortSourceCallerExplicit:
		return true
	default:
		return false
	}
}

// portSource is one step in the port-resolution precedence chain that
// DefaultConfig walks. resolve reports (port, true) when this source has a
// usable value; DefaultConfig stops at the first true.
type portSource struct {
	label   string
	source  PortSource
	resolve func(beadsDir string) (int, bool)
}

// portSources is the single precedence chain for server-port resolution.
// DefaultConfig consumes it behaviorally; PortSourceLabels exposes the same
// slice's labels so callers like `bd dolt show-config` render the actual
// chain instead of hand-copying it out of sync (GH#4511).
var portSources = []portSource{
	{
		label:  "Environment variable (BEADS_DOLT_SERVER_PORT)",
		source: PortSourceEnv,
		resolve: func(beadsDir string) (int, bool) {
			p := os.Getenv("BEADS_DOLT_SERVER_PORT")
			if p == "" {
				return 0, false
			}
			port, err := strconv.Atoi(p)
			return port, err == nil
		},
	},
	{
		// Gitignored, local-only. Elevated above the YAML sources to prevent
		// git-tracked values from causing cross-project data leakage (GH#2372).
		label:  "Port file (.beads/dolt-server.port; shared-server dir in shared mode)",
		source: PortSourcePortFile,
		resolve: func(beadsDir string) (int, bool) {
			p := readPortFile(beadsDir)
			return p, p > 0
		},
	},
	{
		label:  "Dolt server config.yaml (listener.port, in the dolt data directory)",
		source: PortSourceDoltConfigYaml,
		resolve: func(beadsDir string) (int, bool) {
			p := configYamlPort(beadsDir)
			return p, p > 0
		},
	},
	{
		// ~/.config/bd/config.yaml or project config.yaml (GH#2073). Git-tracked,
		// so it ranks below the port file above.
		label:  "Beads config.yaml / global config (dolt.port)",
		source: PortSourceConfigYaml,
		resolve: func(beadsDir string) (int, bool) {
			p := config.GetYamlConfig("dolt.port")
			if p == "" {
				return 0, false
			}
			port, err := strconv.Atoi(p)
			return port, err == nil && port > 0
		},
	},
	{
		// Deprecated: git-tracked, propagates to all contributors, causing
		// cross-project data leakage (GH#2372). Kept as a fallback so existing
		// setups don't break silently.
		label:  "metadata.json dolt_server_port (deprecated fallback)",
		source: PortSourceMetadataJSON,
		resolve: func(beadsDir string) (int, bool) {
			// Read in place, never migrated: port resolution (DefaultConfig)
			// runs for workspaces bd was not launched in, such as a library
			// open of another path, before anything has admitted them.
			metaCfg, err := configfile.LoadForDiscovery(beadsDir)
			if err != nil || metaCfg == nil || metaCfg.DoltServerPort <= 0 {
				return 0, false
			}
			fmt.Fprintf(os.Stderr, "Warning: dolt_server_port in metadata.json is deprecated (can cause cross-project data leakage).\n")
			fmt.Fprintf(os.Stderr, "  The port file (.beads/dolt-server.port) is now the primary source.\n")
			fmt.Fprintf(os.Stderr, "  Remove dolt_server_port from .beads/metadata.json to silence this warning.\n")
			return metaCfg.DoltServerPort, true
		},
	},
}

// PortSourceLabels returns the operator-facing description of each step in
// the port-resolution precedence chain, in priority order.
func PortSourceLabels() []string {
	labels := make([]string, len(portSources))
	for i, s := range portSources {
		labels[i] = s.label
	}
	return labels
}

func resolveServerPortForMode(workspaceBeadsDir, serverDir string, sharedMode, skipPortFile bool) (int, PortSource) {
	if raw := strings.TrimSpace(os.Getenv("BEADS_DOLT_SERVER_PORT")); raw != "" {
		if port, err := strconv.Atoi(raw); err == nil && port > 0 {
			return port, PortSourceEnv
		}
	}
	if !skipPortFile {
		if port := readPortFile(serverDir); port > 0 {
			return port, PortSourcePortFile
		}
	}

	doltDir := projectDoltDirPath(workspaceBeadsDir)
	if sharedMode {
		if sharedDoltDir, err := SharedDoltPath(); err == nil {
			doltDir = sharedDoltDir
		}
	}
	if port := configYamlPortAtDoltDir(doltDir); port > 0 {
		return port, PortSourceDoltConfigYaml
	}

	if !sharedMode {
		if raw := strings.TrimSpace(config.GetStringFromDir(workspaceBeadsDir, "dolt.port")); raw != "" {
			if port, err := strconv.Atoi(raw); err == nil && port > 0 {
				return port, PortSourceConfigYaml
			}
		}
	}
	if raw := strings.TrimSpace(config.GetUserYamlConfig("dolt.port")); raw != "" {
		if port, err := strconv.Atoi(raw); err == nil && port > 0 {
			return port, PortSourceConfigYaml
		}
	}

	metadataDir := workspaceBeadsDir
	if sharedMode {
		metadataDir = serverDir
	}
	// Read in place, never migrated: DefaultConfigForMode resolves ports for
	// a workspace other than the active one.
	if cfg, err := configfile.LoadForDiscovery(metadataDir); err == nil && cfg != nil && cfg.DoltServerPort > 0 {
		return cfg.DoltServerPort, PortSourceMetadataJSON
	}
	return 0, PortSourceUnset
}

type serverPortResolver func(workspaceBeadsDir, serverDir string, sharedMode, skipPortFile bool) (int, PortSource)

func resolveServerPortFromActiveSources(_ string, serverDir string, sharedMode, skipPortFile bool) (int, PortSource) {
	for _, src := range portSources {
		if skipPortFile && src.source == PortSourcePortFile {
			continue
		}
		if port, ok := src.resolve(serverDir); ok {
			return port, src.source
		}
	}
	return 0, PortSourceUnset
}

const remotesAPIPortConfigKey = "dolt.remotesapi-port"

// ResolveRemotesAPIPort returns the effective port for a target workspace.
func ResolveRemotesAPIPort(beadsDir string) int {
	return ResolveRemotesAPIPortForMode(beadsDir, IsSharedServerModeForDir(beadsDir))
}

// ResolveRemotesAPIPortForMode resolves the effective remotesapi port for an
// already-classified target. Environment overrides every mode. A shared server
// then reads its one machine-global value, defaulting to disabled so merely
// enabling shared-server mode never opens a listener. Non-shared external
// federation retains the historical configfile default (8080).
func ResolveRemotesAPIPortForMode(beadsDir string, sharedMode bool) int {
	if raw, ok := os.LookupEnv("BEADS_DOLT_REMOTESAPI_PORT"); ok && strings.TrimSpace(raw) != "" {
		if port, valid := parseOptionalPort(raw); valid {
			return port
		}
		// A malformed override is not an instruction to disable a valid
		// persisted setting; follow the existing configfile getter convention
		// and fall through.
	}
	if sharedMode {
		if port, valid := parseOptionalPort(config.GetUserYamlConfig(remotesAPIPortConfigKey)); valid {
			return port
		}
		return 0
	}
	if _, err := os.Stat(configfile.ConfigPath(beadsDir)); err == nil {
		if cfg, loadErr := configfile.Load(beadsDir); loadErr == nil && cfg != nil {
			return cfg.GetDoltRemotesAPIPort()
		}
	}
	return configfile.DefaultDoltRemotesAPIPort
}

func checkRemotesAPIPortAvailable(port int) error {
	if port <= 0 {
		return nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("configured remotesapi port %d is unavailable: %w", port, err)
	}
	return listener.Close()
}

// ProbeRemotesAPI reports whether a local remotesapi listener accepts TCP
// connections. Unlike ProbeSQLServer there is no MySQL greeting to drain.
func ProbeRemotesAPI(port int) bool {
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func parseOptionalPort(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 0 || port > 65535 {
		return 0, false
	}
	return port, true
}

// DefaultConfig returns config with sensible defaults. Port resolution walks
// portSources in priority order (see PortSourceLabels) and returns port 0
// when no source provides one, meaning Start() should allocate an ephemeral
// port from the OS.
//
// The port file (dolt-server.port) is written by Start() with the actual
// listening port, so already-running-server connections use the right port.
//
// It never writes beadsDir: a legacy config.json is read in place, not
// migrated, since callers resolve workspaces bd was not launched in.
func DefaultConfig(beadsDir string) *Config {
	return defaultConfigForMode(beadsDir, IsSharedServerMode(), resolveServerPortFromActiveSources)
}

// DialConfig is DefaultConfig for a client that dials the server without
// opening the store (`bd dolt test`, `bd dolt clean-databases`, `bd doctor
// --perf`, `bd doctor --server`, EnsureRunning's externally managed refusal).
// It applies the legacy BEADS_DOLT_PORT, which is not in portSources, the way
// the store's applyConfigDefaults does: when BEADS_DOLT_SERVER_PORT is unset,
// a valid BEADS_DOLT_PORT, parsed untrimmed as the store parses it, replaces
// any port that is not authoritative (none, bd's own port file, or a
// bd-chosen default). These clients then dial and name the endpoint the store
// dials, not 127.0.0.1:0 or a leftover port-file port.
func DialConfig(beadsDir string) *Config {
	cfg := DefaultConfig(beadsDir)
	applyLegacyPortEnv(cfg)
	return cfg
}

// applyLegacyPortEnv applies the legacy BEADS_DOLT_PORT, which is not in
// portSources, by the store's applyConfigDefaults rule: when
// BEADS_DOLT_SERVER_PORT is unset, a valid BEADS_DOLT_PORT, parsed untrimmed,
// replaces a port that is not authoritative. A port from config.yaml
// dolt.port, listener.port or metadata.json dolt_server_port stays.
func applyLegacyPortEnv(cfg *Config) {
	if os.Getenv("BEADS_DOLT_SERVER_PORT") != "" || cfg.PortSource.IsAuthoritative() {
		return
	}
	if p, err := strconv.Atoi(os.Getenv("BEADS_DOLT_PORT")); err == nil && p > 0 {
		cfg.Port, cfg.PortSource = p, PortSourceEnv
	}
}

// LegacyPortEnvLabel is applyLegacyPortEnv's rule in an operator's words, for
// a list of PortSourceLabels (bd dolt show). The legacy BEADS_DOLT_PORT is no
// step of that order: it replaces only the ports some steps resolve, so the
// list names it beside them rather than by a rank.
const LegacyPortEnvLabel = "Legacy environment variable (BEADS_DOLT_PORT): when BEADS_DOLT_SERVER_PORT is unset, " +
	"it overrides the port file and the default ports, not listener.port, dolt.port or dolt_server_port"

// DefaultConfigForMode resolves server configuration for an already-classified
// target. Diagnostics use this when inspecting a workspace other than the
// active one so process-global mode cannot change its data/state/port paths.
func DefaultConfigForMode(beadsDir string, sharedMode bool) *Config {
	return defaultConfigForMode(beadsDir, sharedMode, resolveServerPortForMode)
}

func defaultConfigForMode(beadsDir string, sharedMode bool, resolvePort serverPortResolver) *Config {
	workspaceBeadsDir := beadsDir
	if sharedMode {
		if sharedDir, err := SharedServerDir(); err == nil {
			beadsDir = sharedDir
		}
	}

	mode := ResolveServerModeForMode(workspaceBeadsDir, sharedMode)
	cfg := &Config{
		BeadsDir: beadsDir,
		Host:     "127.0.0.1", // the one address configfile.BdRunsServerAt counts as bd's
		Mode:     mode,
	}
	if sharedMode {
		cfg.RemotesAPIPort = ResolveRemotesAPIPortForMode(workspaceBeadsDir, true)
	}
	cfg.Port, cfg.PortSource = resolvePort(workspaceBeadsDir, beadsDir, sharedMode, false)
	cfg.PortSharedServer = sharedMode

	// Port 0 means "no configured port". In shared mode, use the fixed
	// shared server port. In per-project mode, Start() will allocate an
	// ephemeral port from the OS (GH#2098, GH#2372).
	if cfg.Port == 0 && sharedMode {
		cfg.Port = DefaultSharedServerPort // 3308 - avoids orchestrator conflict on 3307
		cfg.PortSource = PortSourceSharedServerDefault
		cfg.PortSharedServer = true
	}

	// A server bd does not run (configfile.BdRunsServerAt): one on another
	// machine (host-inferred external config, GH#3545), or one at the IPv6
	// loopback or another loopback address, where bd's own server, which
	// listens on 127.0.0.1 only, never runs. Such a host is external only
	// when a setting makes it so, but in any mode it never takes bd's port
	// file.
	if !sharedMode && (cfg.Mode == ServerModeExternal || cfg.PortSource == PortSourcePortFile) {
		fc := &configfile.Config{}
		if _, err := os.Stat(configfile.ConfigPath(workspaceBeadsDir)); err == nil {
			if loaded, loadErr := configfile.Load(workspaceBeadsDir); loadErr == nil && loaded != nil {
				fc = loaded
			}
		}
		bdServer := configfile.BdRunsServerAt(fc.GetDoltServerHost())
		external := cfg.Mode == ServerModeExternal && !bdServer
		// The gitignored port file is bd's bookkeeping for a bd-owned
		// server on 127.0.0.1; pairing it with any other host dials that
		// host on a stale local ephemeral port (GH#2098, GH#2372). Discard
		// it and resume the precedence chain so lower-priority
		// authoritative sources (listener.port, dolt.port, metadata
		// dolt_server_port) still apply.
		if !bdServer && cfg.PortSource == PortSourcePortFile {
			cfg.Port, cfg.PortSource = resolvePort(workspaceBeadsDir, beadsDir, false, true)
			cfg.PortSharedServer = false
		}
		if external {
			// The legacy BEADS_DOLT_PORT is not in portSources, and the
			// store dials the port resolved here, so apply it by the
			// rule the store applies to a local server (#5835), once the
			// port file is gone: it fills in a port no setting names and
			// never replaces listener.port, dolt.port or
			// dolt_server_port. Credentials, probes and the connection
			// then agree on the port.
			applyLegacyPortEnv(cfg)
			// With no configured port, dial the documented default
			// 3307, not :0 — there is no local Start() to allocate
			// an ephemeral port for a server bd does not run.
			if cfg.Port == 0 {
				cfg.Port = configfile.DefaultDoltServerPort
				cfg.PortSource = PortSourceExternalHostDefault
			}
		}
	}

	return cfg
}

// IsRunning checks if a managed server is running for this beadsDir.
// Returns a State with Running=true if the PID file names a live dolt process,
// or a live process the process list could not be read to verify, provided the
// port file records its port (GH#7214).
func IsRunning(beadsDir string) (*State, error) {
	data, err := os.ReadFile(pidPath(beadsDir))
	if err != nil {
		if os.IsNotExist(err) {
			return &State{Running: false}, nil
		}
		return nil, fmt.Errorf("reading PID file: %w", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		// Corrupt PID file implies stale state; clear the port file too.
		_ = os.Remove(pidPath(beadsDir))
		_ = os.Remove(portPath(beadsDir))
		return &State{Running: false}, nil
	}

	// Check if process is alive
	if !isProcessAlive(pid) {
		// Process is dead — clear all tracked state for this server.
		_ = os.Remove(pidPath(beadsDir))
		_ = os.Remove(portPath(beadsDir))
		return &State{Running: false}, nil
	}

	// Verify it's actually a dolt sql-server process. Only a process list that
	// was read and lacks the PID proves the PID was reused. If the list cannot
	// be read (ps is refused inside a macOS sandbox, for example), the process
	// may be a healthy server shared with other bd processes (GH#7214).
	// Removing its files would make each of them try to start a competing
	// server, and reporting it as not running would make our caller start one
	// and overwrite them, so keep the tracked state and let the caller find out
	// whether it can connect. A stale file whose PID was reused then stays
	// until a bd that can read the process list checks it, or until the
	// operator removes it as Stop's refusal explains.
	isDolt, known := doltProcessStatus(pid)
	if known && !isDolt {
		// The list was read and lacks the PID: it was reused by another process.
		_ = os.Remove(pidPath(beadsDir))
		_ = os.Remove(portPath(beadsDir))
		return &State{Running: false}, nil
	}

	// Read actual port from port file; for a confirmed dolt server, fall back
	// to the config-derived port.
	port := readPortFile(beadsDir)
	if port == 0 && !known {
		// Neither the process nor its port can be confirmed. A configured port
		// (BEADS_DOLT_SERVER_PORT, the shared server's) says where a server
		// should listen, not that this PID is one, so only the port file Start
		// writes beside the pid file counts. Never signal a PID that may belong
		// to an unrelated process; leave its pid file alone too, as nothing
		// shows it is stale. With no port recorded, no other bd process
		// reaches a server through these files, so report not running and let
		// the caller act as it did before GH#7214: a start replaces the pid
		// file with the server it launches, and Stop removes it without
		// signaling the PID.
		return &State{Running: false}, nil
	}
	if port == 0 {
		cfg := DefaultConfig(beadsDir)
		port = cfg.Port
	}
	if port == 0 {
		// Server is running but we can't determine its port (port file
		// missing, no explicit config). Stop the orphan so that callers
		// (EnsureRunning) trigger a fresh Start() with a new port file.
		if !isSignalableProcess(pid) {
			// Signal 0 answered EPERM: the process is alive, but no signal
			// from this user reaches it. Leave its pid file, as for an
			// unverified PID above: a start replaces it.
			return &State{Running: false}, nil
		}
		fmt.Fprintf(os.Stderr, "Dolt server (PID %d) running but port unknown; stopping for restart\n", pid)
		if err := gracefulStop(pid, 5*time.Second); err != nil {
			// Best-effort kill
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Kill()
			}
		}
		_ = os.Remove(pidPath(beadsDir))
		return &State{Running: false}, nil
	}
	cfg := DefaultConfig(beadsDir)
	return &State{
		Running:        true,
		PID:            pid,
		Port:           port,
		RemotesAPIPort: cfg.RemotesAPIPort,
		DataDir:        ResolveDoltDir(beadsDir),
	}, nil
}

// EnsureRunning starts the server if it is not already running.
// This is the main auto-start entry point. Thread-safe via file lock.
// Returns the port the server is listening on.
//
// When metadata.json specifies an explicit dolt_server_port (indicating an
// external/shared server, e.g. managed by systemd), EnsureRunning will NOT
// start a new server. The external server's lifecycle is not bd's
// responsibility — starting a per-project server would conflict with (or
// kill) the shared server. See GH#2554.
func EnsureRunning(beadsDir string) (int, error) {
	port, _, err := EnsureRunningDetailed(beadsDir)
	return port, err
}

// EnsureRunningDetailed is like EnsureRunning but also reports whether a new
// server was started (startedByUs=true) vs. an already-running server was
// adopted (startedByUs=false). Callers that need to clean up auto-started
// servers (e.g. test teardown) should use this variant.
func EnsureRunningDetailed(beadsDir string) (port int, startedByUs bool, err error) {
	serverDir := resolveServerDir(beadsDir)

	// Inform when an orchestrator is also running on this machine
	if IsSharedServerMode() && os.Getenv("GT_ROOT") != "" {
		fmt.Fprintf(os.Stderr, "Info: Orchestrator detected (GT_ROOT set). Shared server uses port %d to avoid conflict.\n", DefaultSharedServerPort)
	}

	// Steady-state fast path, deliberately lock-free. This is every bd
	// command's store-open path, and it mutates no lifecycle state. Taking the
	// exclusive lifecycle flock here would queue every bd command on the
	// machine behind a single wedged holder, with no timeout and nothing
	// printed. Racing a concurrent start is safe: the slow path below
	// re-checks under the lock and startLocked re-checks again, so the worst
	// case for a stale "not running" read is one wasted acquire.
	state, err := IsRunning(serverDir)
	if err != nil {
		return 0, false, err
	}
	if state.Running {
		return adoptRunningServer(serverDir, state), false, nil
	}

	lockF, lockErr := acquireLifecycleLock(serverDir)
	if lockErr != nil {
		return 0, false, lockErr
	}
	locked := true
	defer func() {
		if locked {
			releaseLifecycleLock(lockF)
		}
	}()

	// Re-check under the lock: another bd process may have started the server
	// while we were waiting to acquire.
	state, err = IsRunning(serverDir)
	if err != nil {
		return 0, false, err
	}
	if state.Running {
		// Release before adopting. adoptRunningServer dials the remotesapi
		// listener, and a per-waiter 500ms probe inside the exclusive region
		// is precisely the serialization the fast path above exists to avoid.
		releaseLifecycleLock(lockF)
		locked = false
		return adoptRunningServer(serverDir, state), false, nil
	}

	// If the server mode is External (explicit port in metadata.json,
	// shared server mode, etc.), do not start a per-project server —
	// it would conflict with the external one.
	mode := ResolveServerMode(beadsDir)
	if mode == ServerModeExternal {
		cfg := DialConfig(beadsDir)
		if host, ok := externalNonLocalhostHost(beadsDir); ok {
			// Configured for a non-localhost external server:
			// "bd dolt start" is not the right advice (GH#3518).
			return 0, false, &externallyManagedError{fmt.Sprintf("Dolt server at %s is unreachable, and bd will not "+
				"start a local server because an external one is configured.\n\n"+
				"%s\n"+
				"  bd dolt status   # detailed external-server check",
				doltutil.PrintedServerAddr(host, cfg.Port), remoteServerAdvice(host, cfg.Port))}
		}
		// A named port declares the server external: "bd dolt start" would
		// start bd's own server on it instead of the one that belongs there.
		// DialConfig names the legacy BEADS_DOLT_PORT the way the store
		// dials it.
		if advice := UnreachableEndpointAdvice(beadsDir, cfg.Host, cfg.Port, cfg.PortSource); advice != "" {
			return 0, false, &externallyManagedError{fmt.Sprintf("Dolt server is not running on port %d.\n\n%s",
				cfg.Port, advice)}
		}
		return 0, false, &externallyManagedError{fmt.Sprintf("Dolt server is not running on port %d, and auto-start is suppressed "+
			"because the server is externally managed (dolt.auto-start: false or explicit port configured).\n\n"+
			"Start the external server, or enable auto-start to allow bd to manage the server.\n"+
			"  To start manually: bd dolt start\n"+
			"  To check status: bd dolt status", cfg.Port)}
	}

	// Defense-in-depth: if dolt.auto-start is explicitly disabled in
	// config.yaml or env, never spawn a server even if the caller
	// somehow reached this point (e.g. stale AutoStart=true in config).
	if IsAutoStartDisabled() {
		cfg := DefaultConfig(beadsDir)
		if host, ok := externalNonLocalhostHost(beadsDir); ok {
			return 0, false, fmt.Errorf("Configured Dolt server at %s is unreachable, and auto-start "+
				"is disabled (dolt.auto-start: false in config.yaml or BEADS_DOLT_AUTO_START=0).\n\n"+
				"This is an external server; bd will not start it. Verify it is running:\n"+
				"  %s\n"+
				"  bd dolt status   # detailed external-server check",
				doltutil.PrintedServerAddr(host, cfg.Port), ReachabilityCheck(host, cfg.Port))
		}
		return 0, false, fmt.Errorf("Dolt server unreachable (port %d) and auto-start is disabled "+
			"(dolt.auto-start: false in config.yaml or BEADS_DOLT_AUTO_START=0).\n\n"+
			"Start the server manually or enable auto-start.\n"+
			"  To start manually: bd dolt start\n"+
			"  To check status: bd dolt status", cfg.Port)
	}

	s, err := startLocked(serverDir)
	if err != nil {
		return 0, false, err
	}
	return s.Port, true, nil
}

// doltServerLogLevel is the --loglevel value passed to `dolt sql-server`.
//
// Dolt's sql-server logs every new connection and connection close at INFO
// level (`msg=NewConnection` / `msg=ConnectionClosed`). Because beads opens
// a fresh MySQL connection for each `bd` invocation, a busy project can
// produce millions of lines of connection churn noise, which in one field
// report filled dolt-server.log with ~380 MB of useless entries, generated
// significant btrfs write pressure, and buried real error signals.
//
// Raising the floor to `warning` silences that chatter while still surfacing
// warnings, errors, and fatal messages. Valid dolt levels are:
// trace, debug, info, warning, error, fatal. Platforms without a listener
// ownership check use info instead (serverLogLevel) so startup can require
// Dolt's ready line.
const doltServerLogLevel = "warning"

func serverLogLevel(debug bool) string {
	if debug {
		return "debug"
	}
	if !listenerOwnershipChecked {
		return "info"
	}
	return doltServerLogLevel
}

func startupReadyLineLogged(debug bool) bool {
	return debug || !listenerOwnershipChecked
}

// ServerSpawnEnv returns the environment for a spawned dolt sql-server (the
// directly-managed spawn here and the proxied one in dbproxy/server). The
// server runs CALL DOLT_PUSH/FETCH itself, so the guards must be in the
// child's environment: templated git hooks disabled (GH#4272; approach from
// PR #4281 by pmgledhill102) and stderr-directed git tracing scrubbed (see
// internal/gittraceenv). It also carries the server's memory limit; see
// withServerMemoryLimit.
func ServerSpawnEnv() []string {
	return withServerMemoryLimit(githooksenv.DisabledEnv(gittraceenv.ScrubEnv(os.Environ())))
}

// serverMemoryLimitConfigKey names the GOMEMLIMIT bd gives the dolt sql-server
// it starts. It is a per-machine key (config.IsUserGlobalKey), read from the
// user config.yaml directly, so the proxied spawn in a db-proxy-child, which
// never loads bd's merged config, sees the same value as a direct Start.
const serverMemoryLimitConfigKey = "dolt.memory-limit"

// withServerMemoryLimit adds GOMEMLIMIT=<dolt.memory-limit> to env (GH#7287).
//
// A long-lived dolt sql-server keeps heap it has freed and lets GOGC grow the
// heap to about twice the live set, and Dolt sizes its per-database caches
// from GOMEMLIMIT (dolthub/dolt#10820), falling back to fixed sizes per
// database when it is unset. A shared server holding many beads databases
// therefore grows until a supervisor kills it. The limit has to be in the
// server's own environment, and bd starts the server from whichever command
// happens to run first, so a shell export is not a reliable place for it.
//
// A non-empty GOMEMLIMIT already in env wins: it is the operator's explicit
// choice for this process tree. An invalid configured value is dropped with a
// warning, because the Go runtime aborts at startup on a GOMEMLIMIT it cannot
// parse.
func withServerMemoryLimit(env []string) []string {
	if envHasValue(env, "GOMEMLIMIT", runtime.GOOS == "windows") {
		return env
	}
	limit := config.GetUserYamlConfig(serverMemoryLimitConfigKey)
	if limit == "" {
		return env
	}
	if !config.ValidGoMemLimit(limit) {
		fmt.Fprintf(os.Stderr, "Warning: ignoring %s %q: not a GOMEMLIMIT value (want e.g. 4GiB, or off); the Dolt server starts without a memory limit\n", serverMemoryLimitConfigKey, limit)
		return env
	}
	return append(env, "GOMEMLIMIT="+limit)
}

// envHasValue reports whether env sets name to a non-empty value. Windows
// variable names are case-insensitive, both to os/exec, which keeps the last
// of two spellings, and to the Go runtime that reads GOMEMLIMIT, so an
// inherited GoMemLimit there is the operator's limit and must be found too.
func envHasValue(env []string, name string, caseInsensitive bool) bool {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		if k == name || (caseInsensitive && strings.EqualFold(k, name)) {
			return true
		}
	}
	return false
}

// buildDoltServerArgs returns the argv passed to `dolt` (excluding argv[0]/
// the binary itself). It is factored out of Start so it can be asserted on
// in unit tests without spawning a real server.
//
// The `--loglevel` flag MUST be included here — see doltServerLogLevel for
// the rationale. If you remove or reorder these args, update the tests in
// doltserver_test.go accordingly.
//
// When debug is true, the argv begins with `--prof cpu --prof-path <profDir>`.
// These top-level dolt flags MUST appear before the `sql-server` subcommand:
// dolt's argv loop stops scanning debug flags on the first unknown token
// (see ~/cursor_src/dolt/go/cmd/dolt/dolt.go runMain). The caller must
// ensure profDir already exists — dolt panics if it does not.
//
// Debug mode also raises the log level; platforms without listener ownership
// proof use info so startup can require Dolt's ready line.
func buildDoltServerArgs(host string, port, remotesAPIPort int, debug bool, profDir string) []string {
	var args []string
	if debug {
		args = append(args, "--prof", "cpu", "--prof-path", profDir)
	}
	args = append(args,
		"sql-server",
		"-H", host,
		"-P", strconv.Itoa(port),
	)
	if remotesAPIPort > 0 {
		args = append(args, "--remotesapi-port", strconv.Itoa(remotesAPIPort))
	}
	args = append(args, "--loglevel="+serverLogLevel(debug))
	return args
}

// doltServerConfigFileName is the YAML config Start() writes when the
// resolved external dolt binary supports auto_gc_behavior.archive_level
// (see SupportsArchiveLevelConfig). It lives alongside the other gitignored
// server state files in beadsDir, not inside the Dolt data directory.
const doltServerConfigFileName = "dolt-server-config.yaml"

func doltServerConfigPath(beadsDir string) string {
	return filepath.Join(beadsDir, doltServerConfigFileName)
}

// ServerFilesDirName is the directory a proxied config generated by
// `bd init --proxied-server` names beside the proxied root. The launch
// replaces that value with the root's private directory (internal/doltsecure).
const ServerFilesDirName = "dolt-server-files"

// doltServerFilesDir creates or checks, and returns, the secure_file_priv of
// a server launched from the generated config: doltsecure.Dir(beadsDir), a
// "files" directory in a private 0700 directory under ~/.beads, outside the
// workspace (doltsecure.EnsureDir refuses one that is a symlink, is not the
// user's, or that others can write).
//
// Dolt's default is "", which allows any path the server process can reach.
// The managed server runs as the user with a passwordless root that holds the
// FILE privilege, so with the default any local process that can open the
// loopback port reads and writes the user's files through SQL, including a
// process that is sandboxed away from the file system itself.
//
// bd does not create files itself. While it does not exist the server
// refuses every one of those statements (LOAD_FILE returns NULL), which is
// the setting bd itself needs: it never reads or writes a file through SQL.
// An operator who wants server-side file access creates it.
func doltServerFilesDir(beadsDir string) (string, error) {
	abs, err := filepath.Abs(beadsDir)
	if err != nil {
		return "", err
	}
	return doltsecure.EnsureDir(abs)
}

// flagLaunchInfo is the line Start prints when it could not confirm that
// doltBin accepts auto_gc_behavior.archive_level, so the generated config
// leaves that key out. RequireDoltBinaryVersion has already refused a dolt
// shown to be older than bd's minimum, which is above
// MinDoltVersionForArchiveLevelConfig, so the launch that reaches this line is
// in practice one whose `dolt version` failed, timed out or printed a version
// bd could not read in full. The line says that bd could not confirm the
// version, and does not say the dolt is old. The server is still launched from
// its generated config, with its secure_file_priv.
func flagLaunchInfo(doltBin string) string {
	return fmt.Sprintf(
		"Info: bd could not confirm that the dolt at %s is Dolt %s or newer, so this managed server's generated "+
			"config leaves out auto_gc_behavior.archive_level, and the server's background auto-GC may produce zstd archives.\n",
		doltBin, MinDoltVersionForArchiveLevelConfig)
}

// doltCfgDirName mirrors commands.DefaultCfgDirName in the pinned dolt
// module (cmd/dolt/commands/sql.go) — the on-disk directory name Dolt looks
// in for privileges.db (users/passwords) and branch_control.db.
const doltCfgDirName = ".doltcfg"

// ErrMultipleDoltCfgDirs is returned by resolveCfgDir when both a parent
// and a data-directory .doltcfg exist. Mirrors Dolt's own ambiguous case
// (commands.ErrMultipleDoltCfgDirs in the pinned module) — guessing which
// one to use risks the same silent user/branch-control loss this function
// exists to prevent, so this is surfaced as a hard Start() failure instead.
var ErrMultipleDoltCfgDirs = errors.New("multiple .doltcfg directories detected")

// resolveCfgDir replicates Dolt's own flag-mode .doltcfg discovery
// (setupDoltConfig in cmd/dolt/commands/sqlserver/sqlserver.go, pinned
// module) for our generated --config YAML. setupDoltConfig returns
// immediately when --config is passed, so a deployment that previously ran
// this launcher in CLI-flag mode — where dolt auto-discovers a parent
// ../.doltcfg holding privileges.db/branch_control.db — would otherwise
// silently fall back to a fresh $data_dir/.doltcfg under --config mode:
// existing users and branch controls abandoned, new passwordless root
// (gastownhall/beads#4986).
//
// doltDir is the server's data directory (== process cwd, since neither
// --data-dir nor --doltcfg-dir are ever passed). Mirrors Dolt exactly:
//   - parent ../.doltcfg (relative to doltDir) if it exists and is a dir
//   - else doltDir/.doltcfg
//   - ErrMultipleDoltCfgDirs if BOTH exist — ambiguous, matches Dolt's own
//     ErrMultipleDoltCfgDirs case rather than guessing.
//
// doltDir is resolved to its physical (symlink-free) location before
// computing the parent. filepath.Join/Clean strip ".." lexically without
// touching the filesystem: if doltDir is itself a symlink, a naive
// filepath.Join(doltDir, "..") resolves to the symlink's own lexical
// parent directory, not the physical parent of whatever it points at. On
// Linux, chdir into a symlink makes the kernel track the process's cwd
// physically, so the actual `dolt` child process's own "../.doltcfg"
// lookup (a bare relative path, resolved against its real, physically
// tracked cwd — see setupDoltConfig) sees the PHYSICAL parent. Using
// filepath.EvalSymlinks here keeps this resolution consistent with what
// the child process itself does; skipping it would let a symlinked data
// directory miss the very parent .doltcfg this function exists to find,
// re-abandoning existing privileges/branch-control (gastownhall/beads#4986
// round 3).
//
// Returns an absolute path.
func resolveCfgDir(doltDir string) (string, error) {
	// Fall back to the lexical doltDir on error (e.g. it does not exist
	// yet) rather than failing outright — resolveCfgDir has no dependency
	// on doltDir already existing beyond this best-effort symlink check,
	// and ensureDoltInit already runs before this is called from Start().
	physicalDoltDir := doltDir
	if resolved, err := filepath.EvalSymlinks(doltDir); err == nil {
		physicalDoltDir = resolved
	}

	parentDirCfg := filepath.Join(physicalDoltDir, "..", doltCfgDirName)
	parentInfo, parentErr := os.Stat(parentDirCfg)
	parentExists := parentErr == nil && parentInfo.IsDir()

	currDirCfg := filepath.Join(physicalDoltDir, doltCfgDirName)
	currInfo, currErr := os.Stat(currDirCfg)
	currExists := currErr == nil && currInfo.IsDir()

	if parentExists && currExists {
		absParent, err := filepath.Abs(parentDirCfg)
		if err != nil {
			absParent = parentDirCfg
		}
		absCurr, err := filepath.Abs(currDirCfg)
		if err != nil {
			absCurr = currDirCfg
		}
		return "", fmt.Errorf("%w: %q and %q; remove or merge one before starting the managed dolt server "+
			"(matches Dolt's own ambiguous-.doltcfg case; see --doltcfg-dir in `dolt sql-server --help`)",
			ErrMultipleDoltCfgDirs, absParent, absCurr)
	}

	chosen := currDirCfg
	if parentExists {
		chosen = parentDirCfg
	}
	abs, err := filepath.Abs(chosen)
	if err != nil {
		return "", fmt.Errorf("resolving .doltcfg path %q: %w", chosen, err)
	}
	return abs, nil
}

// buildDoltServerYAMLConfig renders a minimal sql-server YAML config
// equivalent to buildDoltServerArgs' CLI flags (host, port, log level), plus
// auto_gc_behavior.archive_level: 0 so this managed server's background
// auto-GC writes classic Snappy table files instead of zstd archives
// (gastownhall/beads#4986). Auto-GC itself is left enabled (archive_level's
// sibling "enable" key is omitted, which Dolt defaults to true). cfgDir must
// be pre-resolved via resolveCfgDir — --config mode skips Dolt's own
// flag-mode .doltcfg discovery entirely, so this is the one place that
// behavior must be replicated.
//
// secureFilePriv becomes system_variables.secure_file_priv (see
// doltServerFilesDir). It must be absolute: the server resolves a relative
// one against its own working directory, the Dolt data directory. The config
// file is the only way to set it, because the variable is read-only from SQL
// and sql-server has no flag for it, so Start always launches from this
// config. system_variables has been a config key since Dolt 1.11.1, older
// than bd's minimum.
//
// archiveLevelKey must be false unless SupportsArchiveLevelConfig(doltBin)
// reports true — an older external dolt's own YAMLConfig struct may lack
// that field, and Dolt's YAML loader uses yaml.UnmarshalStrict, so an
// unrecognized key is a hard parse error at server startup, not a
// silently-ignored one.
func buildDoltServerYAMLConfig(host string, port, remotesAPIPort int, debug bool, cfgDir, secureFilePriv string, archiveLevelKey bool) ([]byte, error) {
	logLevel := serverLogLevel(debug)
	archiveLevel := 0
	yc := &servercfg.YAMLConfig{
		LogLevelStr: &logLevel,
		ListenerConfig: servercfg.ListenerYAMLConfig{
			HostStr:    &host,
			PortNumber: &port,
		},
		CfgDirStr: &cfgDir,
		// Dolt expands ${VAR} and "$$" when it reads the file, so a '$' in
		// the path is written doubled.
		SystemVars_: map[string]interface{}{"secure_file_priv": doltsecure.ConfigValue(secureFilePriv)},
	}
	if archiveLevelKey {
		yc.BehaviorConfig.AutoGCBehavior = &servercfg.AutoGCBehaviorYAMLConfig{
			ArchiveLevel_: &archiveLevel,
		}
	}
	if remotesAPIPort > 0 {
		yc.RemotesapiConfig.Port_ = &remotesAPIPort
	}
	return yaml.Marshal(yc)
}

// buildDoltServerArgsWithConfig is the --config counterpart to
// buildDoltServerArgs. Dolt's sql-server subcommand ignores all other
// command-line parameters when --config is present, so host/port/log-level
// must come from the YAML file at configPath (see buildDoltServerYAMLConfig)
// rather than from flags here. The top-level --prof/--prof-path flags are
// unaffected — they are consumed by the outer `dolt` command dispatcher
// before the sql-server subcommand's own arg parser ever sees --config.
func buildDoltServerArgsWithConfig(configPath string, debug bool, profDir string) []string {
	var args []string
	if debug {
		args = append(args, "--prof", "cpu", "--prof-path", profDir)
	}
	args = append(args, "sql-server", "--config", configPath)
	return args
}

// acquireLifecycleLock takes the exclusive lifecycle flock for beadsDir.
//
// The wait is unbounded, so it follows the two-step pattern the pre-unification
// Start used: try once without blocking, and only if another bd process holds
// the lock say so on stderr before blocking. A silent indefinite hang is the
// one failure mode an untimed flock must not have.
func acquireLifecycleLock(beadsDir string) (*os.File, error) {
	lockF, err := os.OpenFile(lockPath(beadsDir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating lifecycle lock: %w", err)
	}
	err = lockfile.FlockExclusiveNonBlocking(lockF)
	if err == nil {
		return lockF, nil
	}
	if !lockfile.IsLocked(err) {
		_ = lockF.Close()
		return nil, fmt.Errorf("acquiring lifecycle lock: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Info: waiting for dolt lifecycle lock held by another bd process...")
	if err := lockfile.FlockExclusiveBlocking(lockF); err != nil {
		_ = lockF.Close()
		return nil, fmt.Errorf("acquiring lifecycle lock: %w", err)
	}
	return lockF, nil
}

// adoptRunningServer does the already-running bookkeeping for
// EnsureRunningDetailed and returns the port to serve on. It is called with no
// lifecycle lock held: verifyRemotesAPIState dials the remotesapi listener,
// which must not happen inside the exclusive region.
func adoptRunningServer(serverDir string, state *State) int {
	if verified, verr := verifyRemotesAPIState(DefaultConfig(serverDir), state); verr != nil {
		// BEADS_DOLT_REMOTESAPI_PORT predates this listener wiring as a
		// federation-check knob, so a running server that has not been
		// restarted since the setting appeared is an expected state, not a
		// broken install. Keep the auto-start fast path serving SQL and
		// surface the gap as a warning; the explicit lifecycle paths
		// (Start, adoption) still fail hard with the stop/start remedy.
		fmt.Fprintf(os.Stderr, "Warning: %v\n", verr)
	} else {
		state = verified
	}
	_ = EnsurePortFile(serverDir, state.Port)
	return state.Port
}

func releaseLifecycleLock(lockF *os.File) {
	_ = lockfile.FlockUnlock(lockF)
	_ = lockF.Close()
}

func validateDistinctServerPorts(sqlPort, remotesAPIPort int) error {
	if remotesAPIPort > 0 && remotesAPIPort == sqlPort {
		return fmt.Errorf("configured remotesapi port %d equals SQL port %d; choose distinct ports", remotesAPIPort, sqlPort)
	}
	return nil
}

func verifyRemotesAPIState(cfg *Config, state *State) (*State, error) {
	state.RemotesAPIPort = cfg.RemotesAPIPort
	if err := validateDistinctServerPorts(state.Port, cfg.RemotesAPIPort); err != nil {
		return nil, fmt.Errorf("%w and run 'bd dolt stop && bd dolt start'", err)
	}
	if cfg.RemotesAPIPort > 0 && !ProbeRemotesAPI(cfg.RemotesAPIPort) {
		return nil, fmt.Errorf(
			"Dolt server is running on SQL port %d, but configured remotesapi port %d is not reachable; run 'bd dolt stop && bd dolt start' to apply the shared-server setting",
			state.Port,
			cfg.RemotesAPIPort,
		)
	}
	return state, nil
}

// Start explicitly starts a dolt sql-server for the project.
// Returns the State of the started server, or an error.
func Start(beadsDir string) (*State, error) {
	lockF, err := acquireLifecycleLock(beadsDir)
	if err != nil {
		return nil, err
	}
	defer releaseLifecycleLock(lockF)
	return startLocked(beadsDir)
}

func startLocked(beadsDir string) (*State, error) {
	cfg := DefaultConfig(beadsDir)
	doltDir := ResolveDoltDir(beadsDir)

	// Re-check after acquiring the lifecycle lock. A tracked process is only a
	// successful start when every configured listener is ready.
	if state, _ := IsRunning(beadsDir); state != nil && state.Running {
		return verifyRemotesAPIState(cfg, state)
	}

	// Clean up orphaned dolt sql-server processes INSIDE the lock.
	// This MUST happen under the lock to prevent a race where one process
	// kills a server that another process is in the middle of starting
	// (PID file not yet written). Without this, concurrent bd processes
	// can cause journal corruption (GH#2430).
	if killed, killErr := KillStaleServers(beadsDir); killErr == nil && len(killed) > 0 {
		fmt.Fprintf(os.Stderr, "Info: cleaned up %d orphaned dolt sql-server process(es)\n", len(killed))
	}

	// Ensure dolt binary exists
	doltBin, err := exec.LookPath("dolt")
	if err != nil {
		return nil, fmt.Errorf("dolt is not installed (not found in PATH)\n\nInstall from: https://docs.dolthub.com/introduction/installation")
	}

	// Refuse a dolt older than the minimum bd requires before launching it:
	// every server-mode open would refuse the server it starts anyway, and
	// this says so once, naming the binary to upgrade.
	if err := RequireDoltBinaryVersion(doltBin); err != nil {
		return nil, err
	}

	// Prefer a generated YAML config (via --config) over plain CLI flags when
	// the resolved external dolt is new enough to safely accept
	// auto_gc_behavior.archive_level: 0. This is what keeps this managed
	// server's background auto-GC producing Snappy table files instead of
	// zstd archives (gastownhall/beads#4986). On an older/undetectable dolt
	// we fail closed and keep the existing CLI-flag launch unchanged — never
	// risk a refuse-to-start over an unrecognized YAML key.
	//
	// The probe decides only whether the generated config carries
	// archive_level. The server is always launched from that config, the only
	// place secure_file_priv can be set: a probe that fails or times out must
	// not start the server unconfined.
	useArchiveLevelConfig := SupportsArchiveLevelConfig(doltBin)
	if !useArchiveLevelConfig {
		fmt.Fprint(os.Stderr, flagLaunchInfo(doltBin))
	}
	const useGeneratedConfig = true

	// Ensure dolt identity is configured
	if err := ensureDoltIdentity(); err != nil {
		return nil, fmt.Errorf("configuring dolt identity: %w", err)
	}

	// Debug mode: create the pprof output dir before exec, since dolt's
	// --prof-path panics on a missing directory (see dolt/dolt.go runMain).
	debug := IsDebugMode()
	var profDir string
	if debug {
		profDir = DebugProfileDir(beadsDir)
		if err := os.MkdirAll(profDir, config.BeadsDirPerm); err != nil {
			return nil, fmt.Errorf("creating pprof directory %s: %w", profDir, err)
		}
	}

	// Launch dolt sql-server.
	var (
		pid        int
		actualPort int
		lastErr    error
		attempts   int
		// notReady is set when a launched server neither came up nor
		// reported a port conflict (it timed out or exited).
		notReady    error
		notReadyPID int
		started     *startedServer
	)
	{
		// Ensure dolt database directory is initialized
		if err := ensureDoltInit(doltDir); err != nil {
			return nil, fmt.Errorf("initializing dolt database: %w", err)
		}

		// Rotate the log if it has grown past the configured ceiling. This is a
		// startup-only check — dolt owns the fd directly once launched, so we can
		// only intervene between runs. See logrotate.go for the caveat discussion.
		maybeRotateLog(beadsDir)

		// Resolve .doltcfg once, before the port retry loop — it does not
		// depend on the port, and an ambiguous both-exist result must fail
		// Start() outright rather than retry into a fresh unintended
		// $data_dir/.doltcfg (see resolveCfgDir).
		var cfgDir string
		// secureFilePriv is absolute for the reason configPath is, below: the
		// child's cwd is doltDir.
		var secureFilePriv string
		if useGeneratedConfig {
			cfgDir, err = resolveCfgDir(doltDir)
			if err != nil {
				return nil, fmt.Errorf("resolving .doltcfg directory: %w", err)
			}
			secureFilePriv, err = doltServerFilesDir(beadsDir)
			if err != nil {
				return nil, fmt.Errorf("refusing to start the managed sql-server: %w", err)
			}
		}
		// The shared server's data is served without a root password in
		// this release: record that (so a proxied-server workspace on this
		// data agrees in any environment), and take back off a managed
		// password a bd that did not see the data as shared set on it, which
		// shared-server clients could not log in with.
		if IsSharedDoltRoot(doltDir) {
			defer MarkSharedRoot(doltDir)
			if cfgDir != "" {
				if cleared, cerr := ClearManagedRootPasswordOnSharedData(doltDir, filepath.Join(cfgDir, "privileges.db")); cerr != nil {
					return nil, fmt.Errorf("refusing to start the shared sql-server: a managed root password on the shared data could not be cleared: %w", cerr)
				} else if cleared {
					fmt.Fprintf(os.Stderr, "Note: took a managed root password off the shared server's data (%s), which shared-server mode serves without one.\n", doltDir)
				}
			}
		}

		// Open log file
		logFile, err := os.OpenFile(logPath(beadsDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600) //nolint:gosec // G304: logPath derives from user-configured beadsDir
		if err != nil {
			return nil, fmt.Errorf("opening log file: %w", err)
		}

		// Resolve the port to use. Explicit ports (env/config) go through
		// reclaimPort for conflict detection. Port 0 means ephemeral — allocate
		// a fresh port from the OS with retry for TOCTOU races.
		actualPort = cfg.Port
		explicitPort := actualPort > 0
		// movable: Start may move to a fresh ephemeral port when the one it
		// launched on turns out to be held by another process. True for a
		// port bd chose itself: none configured (ephemeral), or bd's own
		// port-file record outside shared-server mode (GH#4052: auto-start
		// may replace non-authoritative ports). Operator-configured ports and
		// the shared-server port stay pinned.
		movable := !explicitPort || (cfg.PortSource == PortSourcePortFile && !cfg.PortSharedServer)

		if explicitPort {
			// Explicit port: check for conflicts and adopt existing servers.
			adoptPID, reclaimErr := reclaimPort(cfg.Host, actualPort, beadsDir)
			if reclaimErr != nil {
				_ = logFile.Close()
				return nil, fmt.Errorf("cannot start dolt server on port %d: %w", actualPort, reclaimErr)
			}
			if adoptPID > 0 {
				_ = logFile.Close()
				_ = os.WriteFile(pidPath(beadsDir), []byte(strconv.Itoa(adoptPID)), 0o600)
				_ = writePortFile(beadsDir, actualPort)
				return verifyRemotesAPIState(cfg, &State{
					Running:        true,
					PID:            adoptPID,
					Port:           actualPort,
					RemotesAPIPort: cfg.RemotesAPIPort,
					DataDir:        doltDir,
				})
			}
		}
		if err := checkRemotesAPIPortAvailable(cfg.RemotesAPIPort); err != nil {
			_ = logFile.Close()
			return nil, err
		}

		if explicitPort {
			if err := validateDistinctServerPorts(actualPort, cfg.RemotesAPIPort); err != nil {
				_ = logFile.Close()
				return nil, err
			}
		}

		// Start dolt sql-server, with retry loop for ephemeral port TOCTOU.
		pid = 0
		lastErr = nil
		attempts = 1
		if movable {
			attempts = maxEphemeralPortAttempts
		}

		for i := range attempts {
			if !explicitPort || i > 0 {
				p, allocErr := allocateEphemeralPort(cfg.Host)
				if allocErr != nil {
					lastErr = allocErr
					continue
				}
				if err := validateDistinctServerPorts(p, cfg.RemotesAPIPort); err != nil {
					lastErr = err
					continue
				}
				actualPort = p
			}

			var cmdArgs []string
			if useGeneratedConfig {
				cfgBody, cfgErr := buildDoltServerYAMLConfig(cfg.Host, actualPort, cfg.RemotesAPIPort, debug, cfgDir, secureFilePriv, useArchiveLevelConfig)
				if cfgErr != nil {
					lastErr = fmt.Errorf("rendering managed sql-server config: %w", cfgErr)
					if movable {
						continue
					}
					break
				}
				// filepath.Abs defensively: the child's cwd is doltDir (cmd.Dir
				// below), so a relative configPath would resolve against the
				// wrong directory (matches the sibling dbproxy/server path,
				// which abs's its configPath in NewDoltServer).
				absConfigPath, absErr := filepath.Abs(doltServerConfigPath(beadsDir))
				if absErr != nil {
					lastErr = fmt.Errorf("resolving managed sql-server config path: %w", absErr)
					if movable {
						continue
					}
					break
				}
				if werr := os.WriteFile(absConfigPath, cfgBody, 0600); werr != nil {
					lastErr = fmt.Errorf("writing managed sql-server config: %w", werr)
					if movable {
						continue
					}
					break
				}
				cmdArgs = buildDoltServerArgsWithConfig(absConfigPath, debug, profDir)
			} else {
				cmdArgs = buildDoltServerArgs(cfg.Host, actualPort, cfg.RemotesAPIPort, debug, profDir)
			}

			cmd := exec.Command(doltBin, cmdArgs...) //nolint:gosec // doltBin is resolved from PATH, not user input
			cmd.Dir = doltDir
			cmd.Stdout = logFile
			cmd.Stderr = logFile
			cmd.Stdin = nil
			cmd.SysProcAttr = procAttrDetached()
			cmd.Env = ServerSpawnEnv()

			// GH#4634: the server outlives the caller, so any descriptor the
			// caller left non-CLOEXEC (a shell `exec 9>lock`, a CI harness, an
			// editor terminal) would be pinned by the server until it is
			// restarted. os/exec does not close those; mark them first.
			sanitizeInheritedFDs()

			logOffset := logSize(logFile)
			srv, startErr := launchServer(cmd)
			if startErr != nil {
				lastErr = startErr
				if movable {
					continue // retry with a new ephemeral port
				}
				break
			}

			// Record the server before waiting on it, as soon as it exists:
			// if bd is interrupted during the wait, the next bd (or bd dolt
			// stop / killall) must still find the dolt that holds the
			// database lock. Both files, with the real port: IsRunning stops
			// a tracked server whose port it cannot determine.
			if werr := writeServerStateFiles(beadsDir, srv.pid, actualPort); werr != nil {
				srv.killAndWait()
				removeServerStateFiles(beadsDir)
				lastErr = werr
				break
			}

			// Wait until this child, not whatever else holds the port, is
			// accepting connections. A port another process holds shows up
			// as ErrPortInUse: a port bd chose itself moves to a fresh one;
			// an operator-configured port stays pinned.
			waitErr := awaitOwnedListener(srv, startupProbe{
				host:            cfg.Host,
				port:            actualPort,
				logPath:         logPath(beadsDir),
				logOffset:       logOffset,
				readyLineLogged: startupReadyLineLogged(debug),
				timeout:         readyTimeout(),
			})
			if waitErr != nil {
				srv.killAndWait()
				removeServerStateFiles(beadsDir)
				if errors.Is(waitErr, ErrPortInUse) {
					if movable {
						lastErr = fmt.Errorf("%w (attempt %d/%d)", waitErr, i+1, attempts)
						continue
					}
					lastErr = fmt.Errorf("%w; %s", waitErr, pinnedPortRemedy(cfg, beadsDir, actualPort))
					break
				}
				notReady, notReadyPID = waitErr, srv.pid
				break
			}

			started = srv
			pid = srv.pid
			lastErr = nil
			break
		}
		_ = logFile.Close()

		if notReady != nil {
			if hasJournalCorruption, logErr := logHasCorruptJournalError(logPath(beadsDir)); logErr == nil && hasJournalCorruption {
				return nil, fmt.Errorf("server started (PID %d) but not accepting connections on port %d: %w\n\n%s",
					notReadyPID, actualPort, notReady, corruptJournalRecoveryHint(beadsDir))
			}
			if dirs, detErr := detectCorruptManifest(beadsDir, doltDir); detErr == nil && len(dirs) > 0 {
				return nil, fmt.Errorf("server started (PID %d) but not accepting connections on port %d: %w\n"+
					"Corrupt manifest with no recoverable data detected (GH#3290) in:\n  %s\n"+
					"Run 'bd doctor --fix' to back up the corrupt database(s) and reinitialize.\nCheck logs: %s",
					notReadyPID, actualPort, notReady, strings.Join(dirs, "\n  "), logPath(beadsDir))
			}
			return nil, fmt.Errorf("server started (PID %d) but not accepting connections on port %d: %w\nCheck logs: %s",
				notReadyPID, actualPort, notReady, logPath(beadsDir))
		}

		if lastErr != nil {
			// GH#3290 / bd-6dnrw.6: unclean-shutdown manifest corruption is
			// detected here but never auto-repaired — reinitializing .dolt is
			// destructive, so repair stays behind explicit bd doctor --fix.
			if dirs, detErr := detectCorruptManifest(beadsDir, doltDir); detErr == nil && len(dirs) > 0 {
				return nil, fmt.Errorf("failed to start dolt server after %d attempts: %w\n"+
					"Corrupt manifest with no recoverable data detected (GH#3290) in:\n  %s\n"+
					"Run 'bd doctor --fix' to back up the corrupt database(s) and reinitialize.\nCheck logs: %s",
					attempts, lastErr, strings.Join(dirs, "\n  "), logPath(beadsDir))
			}
			return nil, fmt.Errorf("failed to start dolt server after %d attempts: %w\nCheck logs: %s",
				attempts, lastErr, logPath(beadsDir))
		}
	}

	// The PID and port files were written when the server was launched.
	if err := waitForRemotesAPI(cfg.RemotesAPIPort, readyTimeout()); err != nil {
		started.killAndWait()
		removeServerStateFiles(beadsDir)
		return nil, fmt.Errorf("server started (PID %d) but remotesapi is not accepting connections on port %d: %w\nCheck logs: %s",
			pid, cfg.RemotesAPIPort, err, logPath(beadsDir))
	}

	return &State{
		Running:        true,
		PID:            pid,
		Port:           actualPort,
		RemotesAPIPort: cfg.RemotesAPIPort,
		DataDir:        doltDir,
	}, nil
}

// EnsureGlobalDatabase connects to the shared Dolt server and creates the
// beads_global database if it doesn't already exist. This is idempotent and
// safe to call on every shared server init. Schema initialization and config
// seeding (issue prefix, project ID) are handled by the store layer when the
// global database is first opened with CreateIfMissing=true.
//
// Returns nil if the database already exists or was successfully created,
// and an error wrapping doltversion.ErrBelowRequiredMin, before creating
// anything, if the server is older than bd's minimum.
func EnsureGlobalDatabase(host string, port int, user, password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dsn := doltutil.ServerDSN{
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
	}.String()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("ensure global db: failed to open connection: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(10 * time.Second)

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ensure global db: server not reachable: %w", err)
	}

	// Refuse a server older than bd's minimum before creating a database on
	// it: the store open that follows refuses it anyway, and would leave the
	// empty database behind. A version it cannot determine is not refused
	// (doltversion.CheckServer).
	if err := doltversion.CheckServer(ctx, db, "dolt sql-server at "+doltutil.PrintedServerAddr(host, port), nil); err != nil {
		return err
	}

	// CREATE DATABASE IF NOT EXISTS is idempotent — safe on every call.
	// GlobalDatabaseName is a constant ("beads_global"), not user input.
	_, err = db.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`", GlobalDatabaseName)) //nolint:gosec // G201: constant database name
	if err != nil {
		errLower := strings.ToLower(err.Error())
		if !strings.Contains(errLower, "database exists") && !strings.Contains(errLower, "1007") {
			return fmt.Errorf("ensure global db: failed to create %s: %w", GlobalDatabaseName, err)
		}
	}

	return nil
}

// FlushWorkingSet connects to the running Dolt server and records any pending
// working set changes across all databases as Dolt history commits. It is a
// best-effort recording, not a persistence step: with Dolt's default chunk
// journal, SQL-committed changes are already durable on disk, so this flush
// decides whether they also land in history before a stop or restart
// (TestLifecycle_SharedServerSQLCommitSurvivesKill). Returns nil if there's
// nothing to flush or if the server is not reachable (best-effort).
func FlushWorkingSet(host string, port int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dsn := doltutil.ServerDSN{
		Host: host,
		Port: port,
		User: "root",
	}.String()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("flush: failed to open connection: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(10 * time.Second)

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("flush: server not reachable: %w", err)
	}

	// List all databases, skipping system databases
	rows, err := db.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return fmt.Errorf("flush: failed to list databases: %w", err)
	}
	var databases []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			continue
		}
		// Skip Dolt system databases
		if name == "information_schema" || name == "mysql" || name == "performance_schema" {
			continue
		}
		databases = append(databases, name)
	}
	_ = rows.Close()

	if len(databases) == 0 {
		return nil
	}

	var flushed int
	for _, dbName := range databases {
		// Check for uncommitted changes via dolt_status
		var hasChanges bool
		row := db.QueryRowContext(ctx, doltStatusQuery(dbName))
		if err := row.Scan(&hasChanges); err != nil {
			// dolt_status may not exist for non-beads databases; skip
			continue
		}
		if !hasChanges {
			continue
		}

		// Commit all uncommitted changes
		_, err := db.ExecContext(ctx, useDatabaseStatement(dbName))
		if err != nil {
			fmt.Fprintf(os.Stderr, "flush: failed to USE %s: %v\n", dbName, err)
			continue
		}
		_, err = db.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', 'auto-flush: commit working set before server stop')")
		if err != nil {
			errStr := strings.ToLower(err.Error())
			if strings.Contains(errStr, "nothing to commit") || strings.Contains(errStr, "no changes") {
				continue
			}
			fmt.Fprintf(os.Stderr, "flush: failed to commit %s: %v\n", dbName, err)
			continue
		}
		flushed++
	}

	if flushed > 0 {
		fmt.Fprintf(os.Stderr, "Flushed working set for %d database(s) before server stop\n", flushed)
	}
	return nil
}

// Stop is idempotent: when the server is already stopped it returns
// ErrServerNotRunning after cleaning up any leftover state files.
// Callers should use errors.Is(err, ErrServerNotRunning) to distinguish
// this expected condition from real failures.
func Stop(beadsDir string) error {
	return StopWithForce(beadsDir, false)
}

// Restart gracefully replaces a managed server while holding the lifecycle
// lock for the entire stop/start transition. The live SQL port is restored as
// desired state so a per-project ephemeral server does not move merely because
// it was restarted.
func Restart(beadsDir string) (*State, error) {
	lockF, err := acquireLifecycleLock(beadsDir)
	if err != nil {
		return nil, err
	}
	defer releaseLifecycleLock(lockF)

	previousPort := 0
	if state, stateErr := IsRunning(beadsDir); stateErr == nil && state != nil {
		previousPort = state.Port
	}
	if err := IgnoreNotRunning(stopLocked(beadsDir)); err != nil {
		return nil, fmt.Errorf("stopping Dolt server for restart: %w", err)
	}
	if previousPort > 0 {
		if err := EnsurePortFile(beadsDir, previousPort); err != nil {
			return nil, fmt.Errorf("restoring SQL port %d for restart: %w", previousPort, err)
		}
	}
	state, err := startLocked(beadsDir)
	if err != nil {
		var restoreErr error
		if previousPort > 0 {
			restoreErr = EnsurePortFile(beadsDir, previousPort)
		}
		restartErr := fmt.Errorf("restarting Dolt server (server remains stopped; check %s): %w", logPath(beadsDir), err)
		if restoreErr != nil {
			return nil, errors.Join(restartErr, fmt.Errorf("restoring SQL port %d after failed restart: %w", previousPort, restoreErr))
		}
		return nil, restartErr
	}
	return state, nil
}

// StopWithForce is like Stop but with an optional force flag.
func StopWithForce(beadsDir string, force bool) error {
	lockF, err := acquireLifecycleLock(beadsDir)
	if err != nil {
		// Preserve the established idempotent stopped contract when the state
		// directory itself is unwritable. A live server is never stopped
		// outside the lock.
		if state, stateErr := IsRunning(beadsDir); stateErr == nil && (state == nil || !state.Running) {
			return stopLocked(beadsDir)
		}
		return err
	}
	defer releaseLifecycleLock(lockF)
	return stopLocked(beadsDir)
}

func stopLocked(beadsDir string) error {
	state, err := IsRunning(beadsDir)
	if err != nil {
		return err
	}
	if !state.Running {
		// Server not running — still clean up any leftover state files
		// so bd dolt status won't report stale state (GH#2670). That
		// includes the pid file IsRunning leaves for a live PID it could not
		// verify and has no port file for (GH#7214): the PID is not signaled,
		// and with no port recorded no other bd process reaches a server
		// through that file.
		// Join cleanup errors with the sentinel so callers can still use
		// errors.Is(err, ErrServerNotRunning) while operators see filesystem issues.
		cleanupErr := cleanupStateFiles(beadsDir)
		return errors.Join(ErrServerNotRunning, cleanupErr)
	}

	// IsRunning keeps the tracked state when the process list cannot be read
	// (GH#7214), so the PID is not confirmed to be a dolt server and may be a
	// stale PID reused by an unrelated process. Do not flush or signal it, and
	// leave the files for a bd that can read the process list. The exception
	// is a server this process launched, such as one newServerMode's
	// auto-start started and then declined (GH#4052): stop it, or the port
	// file that newServerMode restores would sit beside that server's pid file.
	isDolt, known := doltProcessStatus(state.PID)
	if !known && launchedHere(state.PID) {
		isDolt, known = true, true
	}
	if !known {
		return fmt.Errorf("not stopping PID %d: the process list could not be read, "+
			"so it is not confirmed to be a dolt sql-server.\n"+
			"Run 'bd dolt stop' where the process list can be read, or confirm PID %d "+
			"is a dolt sql-server (%s) and stop it yourself.\n"+
			"If PID %d is not a dolt sql-server, the server recorded here is gone: "+
			"remove %s and %s",
			state.PID, state.PID, processListHint, state.PID, pidPath(beadsDir), portPath(beadsDir))
	}
	if !isDolt {
		// The list is read again here, so it can be readable now even though it
		// was not inside IsRunning. A readable list without the PID means the PID
		// was reused and the server is gone: clean up as IsRunning would have.
		return errors.Join(ErrServerNotRunning, cleanupStateFiles(beadsDir))
	}

	// Record pending working set changes in Dolt history before stopping the
	// server, best-effort. With Dolt's default chunk journal, SQL-committed
	// changes are already durable; this flush preserves them in history, it
	// does not save them from loss.
	cfg := DefaultConfig(beadsDir)
	if flushErr := FlushWorkingSet(cfg.Host, state.Port); flushErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not flush working set before stop: %v\n", flushErr)
	}

	if err := gracefulStop(state.PID, 5*time.Second); err != nil {
		return errors.Join(err, cleanupStateFiles(beadsDir))
	}

	// In debug mode, rotate cpu.pprof → cpu-<timestamp>.pprof so the next
	// server start does not overwrite this run's profile. Only meaningful
	// after a graceful (SIGTERM) exit — SIGKILL skips pkg/profile's
	// deferred flush, leaving nothing to rotate. Best-effort.
	if IsDebugMode() {
		rotateDebugProfile(beadsDir)
	}

	return cleanupStateFiles(beadsDir)
}

// sanitizeInheritedFDs marks descriptors bd inherited but did not open
// close-on-exec, so the detached sql-server does not pin them for its whole
// lifetime (GH#4634). It is a free function rather than an inline call because
// the spawn path shadows the debug package with a local `debug bool`.
func sanitizeInheritedFDs() {
	if leaked := fdhygiene.MarkInheritedCloexec(); len(leaked) > 0 {
		debug.Logf("marked %d inherited fd(s) close-on-exec before starting dolt sql-server: %v", len(leaked), leaked)
	}
}

// cleanupStateFiles removes all server state files (PID and port).
// Returns a joined error for non-NotExist removal failures so callers
// can surface filesystem problems while still treating "already clean"
// as success. Logs non-NotExist errors at debug level (GH#2670).
func cleanupStateFiles(beadsDir string) error {
	var errs []error
	for _, path := range []string{pidPath(beadsDir), portPath(beadsDir)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			debug.Logf("failed to remove server state file %s: %v", path, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func StateFilePaths(beadsDir string) []string {
	return []string{
		pidPath(beadsDir),
		portPath(beadsDir),
		lockPath(beadsDir),
		logPath(beadsDir),
		logPath(beadsDir) + ".1",
		DebugProfileDir(beadsDir),
		doltServerConfigPath(beadsDir),
	}
}

func RemoveStateFiles(beadsDir string) []error {
	var errs []error
	for _, path := range StateFilePaths(beadsDir) {
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// LogPath returns the path to the server log file.
func LogPath(beadsDir string) string {
	return logPath(beadsDir)
}

func LockPath(beadsDir string) string {
	return lockPath(beadsDir)
}

// killStaleServersForDir finds and kills orphan dolt sql-server processes for
// the current repo's Dolt data directory that are not tracked by the canonical
// PID file. Only processes that beads started (tracked via the PID file) are
// eligible for cleanup. Externally-managed servers are never killed.
//
// A process is considered "external" (never kill) when any of:
//   - ResolveServerModeIgnoringPortEnv() returns ServerModeExternal (explicit
//     port/shared server declaration, embedded, etc.)
//   - No PID file exists (beads has no record of starting a server)
func killStaleServersForDir(beadsDir string, allPIDs []int, inDir func(int, string) bool, kill func(int) error) ([]int, error) {
	if len(allPIDs) == 0 {
		return nil, nil
	}

	// If auto-start is disabled the server is externally managed (e.g., by
	// systemd or a manual bd dolt start), so we must not kill any processes.
	// IsAutoStartDisabled covers the BEADS_DOLT_AUTO_START env var and
	// dolt.auto-start config; resolveServerModeIgnoringPortEnv covers explicit
	// port/shared server/embedded configurations. Both indicate "not our
	// server" (GH#2641).
	//
	// This deliberately uses ResolveServerModeIgnoringPortEnv, not the public
	// ResolveServerMode: BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT are also set
	// ambiently on multi-agent rigs purely to route bd's own client
	// connections to a shared coordination server, which says nothing about
	// who owns beadsDir's own local server lifecycle. Honoring that env var
	// here would make this guard skip orphan cleanup for a directory beads
	// still owns, defeating the GH#2430 protection below for every process
	// on such a rig.
	if IsAutoStartDisabled() || ResolveServerModeIgnoringPortEnv(beadsDir) == ServerModeExternal {
		return nil, nil
	}

	serverDir := resolveServerDir(beadsDir)

	// Read the canonical PID from the PID file. If there is no PID file,
	// beads has no record of having started a server for this directory,
	// so there is nothing stale to clean up. This prevents killing
	// externally-started servers (systemd, other repos sharing a data dir).
	var canonicalPID int
	if data, readErr := os.ReadFile(pidPath(serverDir)); readErr == nil {
		if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pid > 0 {
			canonicalPID = pid
		}
	}
	if canonicalPID == 0 {
		// No valid PID file → no beads-owned server to compare against.
		// Nothing is stale from our perspective.
		return nil, nil
	}

	// The canonical PID itself is alive and tracked — never kill it.
	// Only kill OTHER dolt processes in our data dir (orphans from a
	// previous beads-started server that lost its PID file tracking).
	ownedDoltDir := ResolveDoltDir(serverDir)

	var killed []int
	for _, pid := range allPIDs {
		if pid == os.Getpid() {
			continue
		}
		if pid == canonicalPID {
			continue // preserve canonical server
		}
		if !inDir(pid, ownedDoltDir) {
			continue // preserve other repos' Dolt servers
		}
		if err := kill(pid); err == nil {
			killed = append(killed, pid)
		}
	}
	return killed, nil
}

// KillStaleServers finds and kills orphan dolt sql-server processes for the
// current repo's Dolt data directory that are not tracked by the canonical PID
// file. Returns the PIDs of killed processes.
//
// When auto-start is disabled (BEADS_DOLT_AUTO_START=0 or dolt.auto-start:
// false), this function is a no-op — the dolt server is externally managed
// and must not be killed by bd (GH#2641).
func KillStaleServers(beadsDir string) ([]int, error) {
	if IsAutoStartDisabled() {
		return nil, nil
	}
	allPIDs := listDoltProcessPIDs()
	return killStaleServersForDir(
		beadsDir,
		allPIDs,
		isProcessInDir,
		func(pid int) error {
			proc, err := os.FindProcess(pid)
			if err != nil {
				return err
			}
			return proc.Kill()
		},
	)
}

func waitForRemotesAPI(port int, timeout time.Duration) error {
	if port <= 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ProbeRemotesAPI(port) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("timeout after %s waiting for remotesapi at 127.0.0.1:%d", timeout, port)
}

// ensureDoltIdentity sets dolt global user identity from git config if not already set.
func ensureDoltIdentity() error {
	// Check if dolt identity is already configured
	nameCmd := exec.Command("dolt", "config", "--global", "--get", "user.name")
	if out, err := nameCmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return nil // Already configured
	}

	// Try to get identity from git
	gitName := "beads"
	gitEmail := "beads@localhost"

	if out, err := exec.Command("git", "config", "user.name").Output(); err == nil {
		if name := strings.TrimSpace(string(out)); name != "" {
			gitName = name
		}
	}
	if out, err := exec.Command("git", "config", "user.email").Output(); err == nil {
		if email := strings.TrimSpace(string(out)); email != "" {
			gitEmail = email
		}
	}

	if out, err := exec.Command("dolt", "config", "--global", "--add", "user.name", gitName).CombinedOutput(); err != nil {
		return fmt.Errorf("setting dolt user.name: %w\n%s", err, out)
	}
	if out, err := exec.Command("dolt", "config", "--global", "--add", "user.email", gitEmail).CombinedOutput(); err != nil {
		return fmt.Errorf("setting dolt user.email: %w\n%s", err, out)
	}

	return nil
}

// bdDoltMarker is written after a current bd process creates or acknowledges a
// local Dolt repository. Its absence in an existing .dolt/ directory indicates
// the database was created by a pre-0.56 bd version (which used embedded mode).
// Those databases are incompatible with the current server-only architecture.
const bdDoltMarker = ".bd-dolt-ok"

// MarkDoltDirCompatible writes the canonical bd compatibility marker when
// doltDir contains a local Dolt repository. It no-ops when there is no .dolt/
// directory, which lets server and repair paths call it defensively.
func MarkDoltDirCompatible(doltDir string) error {
	if doltDir == "" {
		return errors.New("dolt directory is required")
	}
	dotDolt := filepath.Join(doltDir, ".dolt")
	if info, err := os.Stat(dotDolt); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("checking dolt metadata directory %s: %w", dotDolt, err)
	} else if !info.IsDir() {
		return fmt.Errorf("dolt metadata path %s is not a directory", dotDolt)
	}
	markerPath := filepath.Join(doltDir, bdDoltMarker)
	if _, err := os.Stat(markerPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("checking dolt compatibility marker %s: %w", markerPath, err)
	}
	if err := os.WriteFile(markerPath, []byte("ok\n"), 0600); err != nil {
		return fmt.Errorf("writing dolt compatibility marker %s: %w", markerPath, err)
	}
	return nil
}

// HasDoltDatabase reports whether doltDir already holds a Dolt database in
// either layout `dolt sql-server` serves: doltDir/.dolt, or <child>/.dolt in
// an immediate child. It is read-only (unlike ensureDoltInit it never creates
// the directory or the compatibility marker). A missing doltDir is false; any
// other read error is true, because it cannot prove that a start there would
// create a fresh database.
func HasDoltDatabase(doltDir string) bool {
	if _, err := os.Stat(filepath.Join(doltDir, ".dolt")); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		return true
	}
	entries, err := os.ReadDir(doltDir)
	if err != nil {
		return !os.IsNotExist(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(doltDir, entry.Name(), ".dolt")); err == nil || !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

// ensureDoltInit initializes a dolt database directory if .dolt/ doesn't exist.
// If .dolt/ exists, seeds the .bd-dolt-ok marker for existing working databases.
// See GH#2137 for background on pre-0.56 database compatibility.
func ensureDoltInit(doltDir string) error {
	if err := os.MkdirAll(doltDir, config.BeadsDirPerm); err != nil {
		return fmt.Errorf("creating dolt directory: %w", err)
	}

	dotDolt := filepath.Join(doltDir, ".dolt")

	if _, err := os.Stat(dotDolt); err == nil {
		// .dolt/ exists — seed the marker if missing.
		// This is the non-destructive path: we just mark existing databases
		// as known. The destructive recovery path (RecoverPreV56DoltDir) is
		// triggered separately during version upgrades.
		_ = MarkDoltDirCompatible(doltDir)
		return nil // Already initialized
	}

	cmd := exec.Command("dolt", "init")
	cmd.Dir = doltDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("dolt init: %w\n%s", err, out)
	}

	// Write version marker so future runs know this database is compatible.
	_ = MarkDoltDirCompatible(doltDir)

	return nil
}

// RecoverPreV56DoltDir removes and reinitializes a dolt database that was
// created by a pre-0.56 bd version. Call this during version upgrade detection
// (e.g., from autoMigrateOnVersionBump when previousVersion < 0.56).
//
// Pre-0.56 databases used embedded Dolt mode with a different Dolt library
// version that may produce nil DoltDB values, causing panics (GH#2137).
// The data is unrecoverable — the fix is to start fresh.
//
// Returns true if recovery was performed, false if not needed.
func RecoverPreV56DoltDir(doltDir string) (bool, error) {
	dotDolt := filepath.Join(doltDir, ".dolt")
	if _, err := os.Stat(dotDolt); os.IsNotExist(err) {
		return false, nil // No .dolt/ directory — nothing to recover
	}

	markerPath := filepath.Join(doltDir, bdDoltMarker)
	if _, err := os.Stat(markerPath); err == nil {
		return false, nil // Marker exists — database is from 0.56+
	}

	fmt.Fprintf(os.Stderr, "Detected dolt database from an older bd version (pre-0.56).\n")
	fmt.Fprintf(os.Stderr, "Rebuilding dolt database at %s ...\n", doltDir)

	if err := os.RemoveAll(dotDolt); err != nil {
		return false, fmt.Errorf("cannot remove old dolt database at %s: %w\n\n"+
			"Manually delete %s and retry", dotDolt, err, dotDolt)
	}

	// Reinitialize
	if err := ensureDoltInit(doltDir); err != nil {
		return true, fmt.Errorf("recovery: %w", err)
	}

	return true, nil
}

// IsPreV56DoltDir returns true if doltDir contains a .dolt/ directory that
// was NOT created by bd 0.56+ (missing .bd-dolt-ok marker). These databases
// were created by the old embedded Dolt mode and may be incompatible.
// Used by doctor checks to detect potentially problematic dolt databases.
func IsPreV56DoltDir(doltDir string) bool {
	dotDolt := filepath.Join(doltDir, ".dolt")
	if _, err := os.Stat(dotDolt); os.IsNotExist(err) {
		return false // No .dolt/ at all
	}
	markerPath := filepath.Join(doltDir, bdDoltMarker)
	_, err := os.Stat(markerPath)
	return os.IsNotExist(err)
}

// doltStatusQuery builds the dolt_status probe for a SHOW DATABASES name,
// identifier-quoting it so the name cannot break out of the identifier.
func doltStatusQuery(dbName string) string {
	//nolint:gosec // G201: identifier quoted+escaped via doltutil.QuoteIdentifierUnvalidated
	return fmt.Sprintf("SELECT COUNT(*) > 0 FROM %s.dolt_status", doltutil.QuoteIdentifierUnvalidated(dbName))
}

// useDatabaseStatement builds a USE statement for a SHOW DATABASES name,
// identifier-quoting it so the name cannot break out of the identifier.
func useDatabaseStatement(dbName string) string {
	//nolint:gosec // G201: identifier quoted+escaped via doltutil.QuoteIdentifierUnvalidated
	return fmt.Sprintf("USE %s", doltutil.QuoteIdentifierUnvalidated(dbName))
}
