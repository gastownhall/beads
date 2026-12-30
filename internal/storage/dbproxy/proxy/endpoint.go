package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/fdhygiene"
	"github.com/steveyegge/beads/internal/lockfile"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/identity"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
)

type ErrUpstreamMismatch struct {
	RootDir string
	Want    string
	Have    string
}

func (e *ErrUpstreamMismatch) Error() string {
	return fmt.Sprintf("proxy at %s fronts upstream %s, not %s", e.RootDir, e.Have, e.Want)
}

func IsUpstreamMismatch(err error) bool {
	var m *ErrUpstreamMismatch
	return errors.As(err, &m)
}

func intendedUpstreamID(opts OpenOpts) string {
	if opts.Backend == BackendExternal {
		return server.ExternalDoltServerID(opts.External)
	}
	return ""
}

type Endpoint struct {
	Host string
	Port int
}

func (e Endpoint) Address() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

type OpenOpts struct {
	IdleTimeout    time.Duration
	Backend        Backend
	ConfigFilePath string
	LogFilePath    string
	DoltBinPath    string
	Database       string
	Port           int
	External       configfile.ExternalDoltConfig

	// RotateLogFile lets the proxy start rotate an oversized LogFilePath
	// (internal/doltserver.MaybeRotateLogFile), and the running proxy bound
	// it (ProxyOpts.ServerLogPath, via db-proxy-child --rotate-logpath). Set
	// it only for a log bd owns: proxy.lock guards rootDir, not an
	// operator's log elsewhere, which another workspace's live proxy may
	// still be writing. rootDir/proxy.log is always rotated.
	RotateLogFile bool

	// ResolveExecutable, when set, names the binary that is exec'd as
	// `<binary> db-proxy-child` if no proxy is running for the root. Nil
	// means the package-level ResolveExecutable (os.Executable): the CLI,
	// which is bd itself. A library host that is not bd (the Go SDK) sets
	// it so it never execs its own binary; returning an error wrapping
	// ErrNoProxyExecutable makes the open fail at once rather than poll.
	// It is consulted only on the spawn path, so adopting a running proxy
	// never needs it. Setting it also marks the opener as a host that is
	// not bd: it never stops a proxy started by a bd older than the
	// request-MAC control handshake, and gets ErrPreUpgradeProxyRunning
	// instead.
	ResolveExecutable func() (string, error)

	// HeldByOpener keeps a proxy this open spawns up for as long as the
	// opening process lives, whatever its idleness (gastownhall/beads#8985).
	// The child is started with the opener's process identity (--owner-pid,
	// --owner-birth; ProxyOpts.Owner) and does not idle out while that
	// process verifies alive and the root still publishes the proxy. Once
	// the opener is gone, IdleTimeout applies as usual, so an opener that
	// exits by any means, SIGKILL included, does not leave the proxy running
	// forever the way IdleTimeoutNever does. It is consulted only on the
	// spawn path: adopting a running proxy never changes what holds it.
	HeldByOpener bool
}

// ErrNoProxyExecutable reports that no proxy is running for the root and
// OpenOpts.ResolveExecutable found no binary to spawn one with. It is
// terminal: GetCreateDatabaseProxyServerEndpoint returns it without waiting
// out the open deadline.
var ErrNoProxyExecutable = errors.New("no executable available to start the proxy")

// ErrPreUpgradeProxyRunning reports that the root is held by a live proxy
// started by a bd older than the request-MAC control handshake (bd 1.3.x
// and earlier), which this process cannot use, and that the opener set
// OpenOpts.ResolveExecutable, so it does not stop that proxy (see
// replacePreMACProxy). It is terminal, like ErrNoProxyExecutable.
var ErrPreUpgradeProxyRunning = errors.New("a proxy started by an older bd is running for this root")

const (
	openDeadline          = 15 * time.Second
	spawnReadyHardTimeout = 2 * time.Minute
	openPollInterval      = 100 * time.Millisecond
	identityProbeTimeout  = 500 * time.Millisecond
	backendExitTimeout    = 5 * time.Second
	// quarantineRetention bounds forensic pidfile accumulation; successful
	// spawns sweep only records older than 30 days.
	quarantineRetention = 30 * 24 * time.Hour

	spawnMarkerFileName = "proxy.spawn"
	stopEpochFileName   = "proxy.stop-epoch"
)

var ResolveExecutable = os.Executable

var (
	verifyProcessIdentity = procid.Verify
	resolveRootIdentity   = identity.RootID
	readControlSecret     = identity.ReadSecret
	removeSpawnMarkerFile = os.Remove
)

// ErrUnverifiableProcess marks lifecycle operations that refuse to signal a
// process because its workspace-scoped identity cannot be verified. Callers
// may use errors.Is to offer a narrower recovery path without treating
// unrelated shutdown failures as identity failures.
var ErrUnverifiableProcess = errors.New("proxy process identity is unverifiable")

type unverifiableLifecycleError struct {
	message string
}

func (e *unverifiableLifecycleError) Error() string {
	return e.message
}

func (e *unverifiableLifecycleError) Unwrap() error {
	return ErrUnverifiableProcess
}

var stopEpochSequence atomic.Uint64

// beforeProxyChildStart is a deterministic test hook for the otherwise tiny
// release-lock-before-exec scheduling window. Production leaves it as a no-op.
var beforeProxyChildStart = func() {}

type adoptionStatus uint8

const (
	adoptionAdopted adoptionStatus = iota
	adoptionNoRecord
	adoptionStaleDead
	adoptionIdentityMismatch
	adoptionUnverifiable
	adoptionLegacy
	adoptionMalformed
	adoptionIOErr
)

func (s adoptionStatus) String() string {
	switch s {
	case adoptionAdopted:
		return "adopted"
	case adoptionNoRecord:
		return "no record"
	case adoptionStaleDead:
		return "stale dead"
	case adoptionIdentityMismatch:
		return "identity mismatch"
	case adoptionUnverifiable:
		return "identity unverifiable"
	case adoptionLegacy:
		return "legacy"
	case adoptionMalformed:
		return "malformed"
	case adoptionIOErr:
		return "I/O error"
	default:
		return fmt.Sprintf("unknown adoption status %d", s)
	}
}

type adoptionResult struct {
	status   adoptionStatus
	endpoint Endpoint
	pidfile  *pidfile.PidFile
	err      error
}

type spawnMarker struct {
	Schema      int    `json:"schema"`
	PID         int    `json:"pid"`
	Birth       string `json:"birth"`
	StopEpoch   string `json:"stop_epoch"`
	StartedUnix int64  `json:"started_unix"`
}

var errStartInterrupted = errors.New("proxy startup interrupted by concurrent shutdown")

func PickFreePort() (int, error) {
	// The managed proxy no longer uses this bind-close allocator: its child
	// binds port 0 and publishes the kernel-assigned port. The remaining
	// production caller allocates the Dolt config port. Another process can
	// take that port before dolt binds it; server.DoltServer detects that
	// (dolt's own ready line, not a bare dial, proves readiness) and, for a
	// Beads-chosen port, retries on a fresh port through a runtime copy of
	// the config; the config file itself is never rewritten.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func GetCreateDatabaseProxyServerEndpoint(rootDir string, opts OpenOpts) (Endpoint, error) {
	if err := opts.Backend.Validate(); err != nil {
		return Endpoint{}, fmt.Errorf("OpenOpts.Backend: %w", err)
	}
	if opts.Port != 0 && (opts.Port < 1 || opts.Port > 65535) {
		return Endpoint{}, fmt.Errorf("OpenOpts.Port: must be 0 or 1-65535, got %d", opts.Port)
	}
	switch opts.Backend {
	case BackendLocalServer:
		if opts.ConfigFilePath == "" {
			return Endpoint{}, fmt.Errorf("OpenOpts.ConfigFilePath is required for backend %q", opts.Backend)
		}
		if opts.LogFilePath == "" {
			return Endpoint{}, fmt.Errorf("OpenOpts.LogFilePath is required for backend %q", opts.Backend)
		}
		if opts.DoltBinPath == "" {
			return Endpoint{}, fmt.Errorf("OpenOpts.DoltBinPath is required for backend %q", opts.Backend)
		}
	case BackendExternal:
		if opts.LogFilePath == "" {
			return Endpoint{}, fmt.Errorf("OpenOpts.LogFilePath is required for backend %q", opts.Backend)
		}
		if err := opts.External.Validate(); err != nil {
			return Endpoint{}, fmt.Errorf("OpenOpts.External: %w", err)
		}
	}
	stopEpoch, err := readStopEpoch(rootDir)
	if err != nil {
		return Endpoint{}, fmt.Errorf("read proxy stop epoch: %w", err)
	}
	deadline := time.Now().Add(openDeadline)

	timeout := time.NewTimer(openDeadline)
	defer timeout.Stop()
	poll := time.NewTicker(openPollInterval)
	defer poll.Stop()

	want := intendedUpstreamID(opts)

	// lastSpawnErr is the last spawn's error, and informativeSpawnErr the
	// last that was not the open deadline cutting a spawn short: when the
	// deadline ends the open, it is the better account of what went wrong.
	var lastSpawnErr, informativeSpawnErr error
	for {
		discovery := readAndDial(rootDir)
		switch discovery.status {
		case adoptionAdopted:
			ep, err := adoptedEndpoint(rootDir, want, discovery)
			if err == nil {
				registerDataAddress(rootDir, ep)
			}
			return ep, err
		case adoptionIOErr:
			return Endpoint{}, fmt.Errorf("discover proxy from %s: %w", pidfile.Path(rootDir, PIDFileName), discovery.err)
		}

		lock, err := util.TryLock(filepath.Join(rootDir, LockFileName))
		switch {
		case err == nil:
			// Re-read under proxy.lock. Another opener may have replaced the
			// record after our lock-free discovery.
			discovery = readAndDial(rootDir)
			if discovery.status == adoptionAdopted {
				lock.Unlock()
				ep, err := adoptedEndpoint(rootDir, want, discovery)
				if err == nil {
					registerDataAddress(rootDir, ep)
				}
				return ep, err
			}
			if discovery.status == adoptionIOErr {
				lock.Unlock()
				return Endpoint{}, fmt.Errorf("discover proxy from %s under lock: %w", pidfile.Path(rootDir, PIDFileName), discovery.err)
			}

			markerActive, markerErr := inspectSpawnMarkerLocked(rootDir)
			if markerErr != nil {
				lock.Unlock()
				return Endpoint{}, markerErr
			}
			if markerActive {
				lock.Unlock()
				lastSpawnErr = nil
				// This break exits the switch only; the outer discovery loop
				// continues with its normal bounded poll.
				break
			}

			var ep Endpoint
			ep, lastSpawnErr = spawnAndHandoff(rootDir, opts, deadline, stopEpoch, lock, discovery)
			if lastSpawnErr == nil {
				registerDataAddress(rootDir, ep)
				return ep, nil
			}
			// A refusal to confine the server's file access, and a server
			// whose root password cannot be applied, would only repeat on
			// every respawn until the deadline.
			if errors.Is(lastSpawnErr, errStartInterrupted) || errors.Is(lastSpawnErr, ErrNoProxyExecutable) ||
				errors.Is(lastSpawnErr, ErrConfinementRefused) || errors.Is(lastSpawnErr, ErrRootPassword) {
				return Endpoint{}, lastSpawnErr
			}
			if !errors.Is(lastSpawnErr, errSpawnDeadline) {
				informativeSpawnErr = lastSpawnErr
			}
		case !lockfile.IsLocked(err):
			return Endpoint{}, fmt.Errorf("probe proxy lock: %w", err)
		case discovery.status == adoptionLegacy:
			recordPath := pidfile.Path(rootDir, PIDFileName)
			return Endpoint{}, fmt.Errorf(
				"legacy proxy record %s is protected by held lock %s; stop the pre-upgrade proxy with the old bd binary or wait for its idle exit, then quarantine the record manually by renaming %s to %s.stale-<unix-timestamp> before retrying",
				recordPath,
				filepath.Join(rootDir, LockFileName),
				recordPath,
				recordPath,
			)
		case isPreMACIdentRefusal(discovery):
			if stopErr := replacePreMACProxy(rootDir, opts, discovery.pidfile); stopErr != nil {
				return Endpoint{}, stopErr
			}
		}

		select {
		case <-timeout.C:
			if lastSpawnErr != nil {
				return Endpoint{}, preferInformativeSpawnErr(lastSpawnErr, informativeSpawnErr)
			}
			return Endpoint{}, fmt.Errorf("timeout waiting for proxy on %s", rootDir)
		case <-poll.C:
		}
	}
}

// errSpawnDeadline is spawnAndHandoff's error when the open's deadline cut
// a spawn short.
var errSpawnDeadline = errors.New("timeout waiting for proxy to become ready")

// ErrRootPassword reports that the proxy child could not start its backend
// because the managed Dolt server's root password could not be read or
// applied (it exited with RootPasswordExitCode). The open fails at once: a
// respawn meets the same refusal.
var ErrRootPassword = errors.New("the bd-managed Dolt server's root password could not be applied")

// preferInformativeSpawnErr is the error an open ends with when the open
// deadline passed: last, unless last only says the deadline cut a spawn
// short and an earlier spawn said why it failed, which then leads.
func preferInformativeSpawnErr(last, informative error) error {
	if informative == nil || !errors.Is(last, errSpawnDeadline) {
		return last
	}
	return fmt.Errorf("%w (then: %v)", informative, last)
}

// isPreMACIdentRefusal reports whether a silent IDENT refusal comes from a
// pre-upgrade proxy that cannot answer the request-MAC handshake: its
// pidfile predates the ControlProto marker MAC-capable proxies publish. A
// current proxy can also close a probe silently — its control handler
// drops requests once the ident slots are full or the read deadline trips
// — so refusal alone is never evidence enough to send a kill; a marked
// record falls back to the normal bounded poll instead.
func isPreMACIdentRefusal(discovery adoptionResult) bool {
	return discovery.status == adoptionIdentityMismatch &&
		errors.Is(discovery.err, identity.ErrIdentRefused) &&
		discovery.pidfile != nil &&
		discovery.pidfile.ControlProto < pidfile.ControlProtoIdentMAC
}

func adoptedEndpoint(rootDir, want string, discovery adoptionResult) (Endpoint, error) {
	if want != "" && discovery.pidfile.UpstreamID != "" && discovery.pidfile.UpstreamID != want {
		return Endpoint{}, &ErrUpstreamMismatch{
			RootDir: rootDir,
			Want:    want,
			Have:    discovery.pidfile.UpstreamID,
		}
	}
	return discovery.endpoint, nil
}

// replacePreMACProxy makes way for a fresh proxy when a pre-upgrade proxy
// holds the root. The bd CLI stops it (stopVerifiedPreMACProxy), and the next
// discovery round finds proxy.lock free and starts a proxy from the CLI's own
// executable. A host that is not bd (opts.ResolveExecutable is set, as in the
// Go SDK) is refused before anything is touched. The old proxy serves every
// bd 1.3.x process on the workspace, and the host cannot know whether the
// binary it would start can replace it: a bd on PATH as old as the proxy
// cannot. Stopping the proxy could leave the workspace with none.
func replacePreMACProxy(rootDir string, opts OpenOpts, pf *pidfile.PidFile) error {
	if opts.ResolveExecutable != nil {
		return fmt.Errorf("%w: pid %d (record %s) predates the authenticated control handshake of bd 1.4, so this process cannot use it, and a host that is not bd leaves it running; upgrade the bd on PATH and run a bd command such as `bd list` in the workspace, which replaces the old proxy, or wait for its idle exit, then retry",
			ErrPreUpgradeProxyRunning, pf.Pid, pidfile.Path(rootDir, PIDFileName))
	}
	return stopVerifiedPreMACProxy(rootDir, pf)
}

func stopVerifiedPreMACProxy(rootDir string, pf *pidfile.PidFile) error {
	if pf == nil {
		return nil
	}
	if err := validateKillRecord(rootDir, pf, pidfile.KindProxy, killRecordChecks{VerifyRoot: true}); err != nil {
		return nil
	}
	handle, dead, err := openRecordedProcess(pf)
	if err != nil || dead {
		return err
	}
	if err := handle.Kill(); err != nil {
		_ = handle.Close()
		return fmt.Errorf("stop pre-upgrade proxy pid %d: %w", pf.Pid, err)
	}
	_ = handle.Close()
	_ = waitForRecordedProcessExit(pf, shutdownPostKillMinimum)
	return nil
}

func spawnAndHandoff(
	rootDir string,
	opts OpenOpts,
	deadline time.Time,
	stopEpoch string,
	lock *util.Lock,
	discovery adoptionResult,
) (Endpoint, error) {
	handedOff := false
	defer func() {
		if !handedOff {
			lock.Unlock()
		}
	}()

	currentEpoch, err := readStopEpoch(rootDir)
	if err != nil {
		return Endpoint{}, fmt.Errorf("read proxy stop epoch under lock: %w", err)
	}
	if currentEpoch != stopEpoch {
		return Endpoint{}, fmt.Errorf("%w for %s", errStartInterrupted, rootDir)
	}

	// Resolve the executable before anything is mutated: a library host with
	// no binary to spawn (ErrNoProxyExecutable) must fail leaving the root's
	// records and backend exactly as it found them.
	resolve := opts.ResolveExecutable
	if resolve == nil {
		resolve = ResolveExecutable
	}
	self, err := resolve()
	if err != nil {
		return Endpoint{}, fmt.Errorf("locate bd executable: %w", err)
	}
	opts.ResolveExecutable = func() (string, error) { return self, nil }

	if err := quarantineForSpawn(rootDir, discovery); err != nil {
		return Endpoint{}, err
	}
	if err := cleanupOrphanBackend(rootDir); err != nil {
		return Endpoint{}, err
	}

	handedOff = true
	child, err := forkExecChild(rootDir, opts, opts.Port, stopEpoch, lock)
	if err != nil {
		return Endpoint{}, fmt.Errorf("fork child: %w", err)
	}
	defer func() { _ = clearOwnSpawnMarker(rootDir, child.marker) }()
	defer func() {
		if child.handle != nil {
			_ = child.handle.Close()
		}
	}()

	hard := time.NewTimer(spawnReadyHardTimeout)
	defer hard.Stop()
	poll := time.NewTicker(openPollInterval)
	defer poll.Stop()

	for {
		discovered := readAndDial(rootDir)
		if discovered.status == adoptionAdopted {
			if err := sweepOldQuarantines(rootDir, time.Now()); err != nil {
				log.Printf("dbproxy: could not sweep old quarantined records in %s: %v", rootDir, err)
			}
			return discovered.endpoint, nil
		}
		if discovered.status == adoptionIOErr {
			return Endpoint{}, fmt.Errorf("discover spawned proxy: %w", discovered.err)
		}
		select {
		case childErr := <-child.done:
			if interrupted, ierr := stopEpochChanged(rootDir, stopEpoch); ierr != nil {
				return Endpoint{}, ierr
			} else if interrupted {
				return Endpoint{}, fmt.Errorf("%w for %s", errStartInterrupted, rootDir)
			}
			if childErr == nil {
				childErr = errors.New("child exited without reporting an error")
			}
			// A LockHeldExitCode exit is a lost spawn race, not a listen
			// failure; a ConfinementRefusedExitCode or RootPasswordExitCode
			// exit is a refusal a respawn would repeat; any exit but a lost race gets the child's
			// log path so the real error (listen, backend start, ...) is
			// findable.
			var exitErr *exec.ExitError
			if errors.As(childErr, &exitErr) && exitErr.ExitCode() == LockHeldExitCode {
				return Endpoint{}, fmt.Errorf(
					"proxy child lost the proxy.lock spawn race for %s: %w",
					rootDir, childErr,
				)
			}
			if errors.As(childErr, &exitErr) && exitErr.ExitCode() == ConfinementRefusedExitCode {
				return Endpoint{}, fmt.Errorf("%w (see %s)", ErrConfinementRefused, opts.LogFilePath)
			}
			if errors.As(childErr, &exitErr) && exitErr.ExitCode() == RootPasswordExitCode {
				if reason := rootPasswordFailureReason(opts.LogFilePath); reason != "" {
					return Endpoint{}, fmt.Errorf("%w: %s (log: %s)", ErrRootPassword, reason, opts.LogFilePath)
				}
				return Endpoint{}, fmt.Errorf("%w; the reason is in %s", ErrRootPassword, opts.LogFilePath)
			}
			if opts.Port != 0 {
				return Endpoint{}, fmt.Errorf(
					"proxy child exited before becoming ready on explicitly configured port %d (see %s): %w",
					opts.Port, opts.LogFilePath, childErr,
				)
			}
			return Endpoint{}, fmt.Errorf(
				"proxy child exited before publishing its OS-assigned port (see %s): %w",
				opts.LogFilePath, childErr,
			)
		case <-hard.C:
			if err := killSpawnedChild(child); err != nil {
				return Endpoint{}, fmt.Errorf("hard timeout waiting for proxy on %s; safe child kill failed: %w", describeSpawnPort(opts.Port), err)
			}
			return Endpoint{}, fmt.Errorf("hard timeout (%s) waiting for proxy on %s", spawnReadyHardTimeout, describeSpawnPort(opts.Port))
		case <-poll.C:
		}
		if time.Now().After(deadline) {
			if err := killSpawnedChild(child); err != nil {
				return Endpoint{}, fmt.Errorf("timeout waiting for proxy on %s; safe child kill failed: %w", describeSpawnPort(opts.Port), err)
			}
			return Endpoint{}, fmt.Errorf("%w on %s", errSpawnDeadline, describeSpawnPort(opts.Port))
		}
	}
}

// rootPasswordTailBytes bounds how much of the server log
// rootPasswordFailureReason reads.
const rootPasswordTailBytes = 64 << 10

// rootPasswordFailureReason is the reason a proxy child that exited with
// RootPasswordExitCode printed on its last line starting
// RootPasswordFailurePrefix in logPath, or "" when there is none.
func rootPasswordFailureReason(logPath string) string {
	f, err := os.Open(logPath) //nolint:gosec // G304: the server log the parent opened for the child
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > rootPasswordTailBytes {
		if _, err := f.Seek(info.Size()-rootPasswordTailBytes, io.SeekStart); err != nil {
			return ""
		}
	}
	tail, err := io.ReadAll(io.LimitReader(f, rootPasswordTailBytes))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(tail), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(strings.TrimRight(lines[i], "\r"), RootPasswordFailurePrefix); ok {
			return rest
		}
	}
	return ""
}

// describeSpawnPort renders a requested spawn port for wait/timeout
// messages: 0 is the default OS-assigned path, not a literal "port 0".
func describeSpawnPort(port int) string {
	if port == 0 {
		return "its OS-assigned port"
	}
	return fmt.Sprintf("port %d", port)
}

type spawnedProxyChild struct {
	cmd    *exec.Cmd
	done   <-chan error
	handle *procid.Handle
	marker spawnMarker
}

func forkExecChild(rootDir string, opts OpenOpts, port int, stopEpoch string, lock *util.Lock) (*spawnedProxyChild, error) {
	released := false
	defer func() {
		if !released {
			lock.Unlock()
		}
	}()

	resolve := opts.ResolveExecutable
	if resolve == nil {
		resolve = ResolveExecutable
	}
	self, err := resolve()
	if err != nil {
		return nil, fmt.Errorf("locate bd executable: %w", err)
	}

	idleTimeout := opts.IdleTimeout
	if idleTimeout < 0 {
		idleTimeout = IdleTimeoutNever
	}

	args := []string{
		"db-proxy-child",
		"--root", rootDir,
		"--port", strconv.Itoa(port),
		"--idle-timeout", idleTimeout.String(),
		"--backend", string(opts.Backend),
		"--stop-epoch", stopEpoch,
	}
	if opts.ConfigFilePath != "" {
		args = append(args, "--config", opts.ConfigFilePath)
	}
	if opts.LogFilePath != "" {
		args = append(args, "--logpath", opts.LogFilePath)
		if opts.RotateLogFile {
			// The child bounds a log bd owns while it runs, too.
			args = append(args, "--rotate-logpath")
		}
	}
	if opts.DoltBinPath != "" {
		args = append(args, "--dolt-bin", opts.DoltBinPath)
	}
	if opts.Database != "" {
		args = append(args, "--database", opts.Database)
	}
	if opts.Backend == BackendExternal {
		ext := opts.External
		if ext.Host != "" {
			args = append(args, "--external-host", ext.Host)
		}
		if ext.Port != 0 {
			args = append(args, "--external-port", strconv.Itoa(ext.Port))
		}
		if ext.Socket != "" {
			args = append(args, "--external-socket-path", ext.Socket)
		}
		if ext.KeepAlivePeriod != 0 {
			args = append(args, "--external-keep-alive", ext.KeepAlivePeriod.String())
		}
	}

	// Startup-only rotation (internal/doltserver/logrotate.go) of both logs.
	// proxy.lock is held, so the previous proxy has exited and nothing has
	// either file open; this must stay before the OpenFile below, or the
	// child's stdout would follow the renamed inode to <log>.1. The lock
	// says nothing about a server log bd does not own, so that one is
	// rotated only on RotateLogFile.
	if opts.RotateLogFile {
		doltserver.MaybeRotateLogFile(opts.LogFilePath)
	}
	doltserver.MaybeRotateLogFile(filepath.Join(rootDir, LogFileName))

	// O_NOFOLLOW: the server log is in the workspace, where a checkout
	// could put a symlink to another file of the user's for bd to append to.
	logFile, err := os.OpenFile(opts.LogFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|managedroot.OpenNoFollowFlag, 0o600) //nolint:gosec // G304: logFilePath is caller-derived (workspace path), not user-request input
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", opts.LogFilePath, err)
	}

	cmd := exec.Command(self, args...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = procAttrDetached()

	birth, err := procid.Capture(os.Getpid())
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("capture spawning process identity: %w", err)
	}
	if opts.HeldByOpener {
		// The same identity the spawn marker records: this process, which
		// the child stays up for (OpenOpts.HeldByOpener).
		cmd.Args = append(cmd.Args, "--owner-pid", strconv.Itoa(os.Getpid()), "--owner-birth", string(birth))
	}
	marker := spawnMarker{
		Schema:      1,
		PID:         os.Getpid(),
		Birth:       string(birth),
		StopEpoch:   stopEpoch,
		StartedUnix: time.Now().Unix(),
	}
	if err := writeSpawnMarker(rootDir, marker); err != nil {
		_ = logFile.Close()
		return nil, err
	}

	// The marker is durable before proxy.lock is released. Shutdown treats a
	// matching live owner as an in-progress start and waits; the child removes
	// it only after acquiring proxy.lock. This closes the release-before-Start
	// window without making the child deadlock on the parent's flock.
	released = true
	lock.Unlock()
	beforeProxyChildStart()

	// GH#4634: same hazard as the direct sql-server spawn, one hop further
	// out. The proxy child is detached and long-lived, and it starts the
	// sql-server itself, so a caller's non-CLOEXEC descriptor would otherwise
	// be inherited twice over and pinned for the proxy's whole lifetime.
	if leaked := fdhygiene.MarkInheritedCloexec(); len(leaked) > 0 {
		// debug.Logf, not log.Printf: this fires in normal operation whenever
		// the caller's environment leaves any fd open, and the parent's stderr
		// may be parsed script output.
		debug.Logf("dbproxy: marked %d inherited fd(s) close-on-exec before starting proxy child: %v", len(leaked), leaked)
	}

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		_ = clearOwnSpawnMarker(rootDir, marker)
		return nil, fmt.Errorf("start proxy child: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		waitErr := cmd.Wait()
		_ = logFile.Close()
		done <- waitErr
		close(done)
	}()

	// Theoretical race: the birth token is captured after Start, so the child
	// could exit and its PID be recycled before Capture runs, making the
	// handle describe the unrelated replacement. The window is a few
	// milliseconds against OS PID-reuse latency, and the OS has no primitive
	// to atomically capture identity at spawn, so this is accepted and
	// documented rather than defended.
	var handle *procid.Handle
	childBirth, captureErr := procid.Capture(cmd.Process.Pid)
	if captureErr == nil {
		handle, captureErr = procid.Open(cmd.Process.Pid, childBirth)
	}
	if captureErr != nil && !procid.IsProcessGone(captureErr) {
		log.Printf("dbproxy: could not open verified handle for newly spawned proxy pid %d: %v", cmd.Process.Pid, captureErr)
	}

	return &spawnedProxyChild{
		cmd:    cmd,
		done:   done,
		handle: handle,
		marker: marker,
	}, nil
}

func IsRunning(rootDir string) (bool, int) {
	discovery := readAndDial(rootDir)
	if discovery.status != adoptionAdopted {
		return false, 0
	}
	return true, discovery.pidfile.Pid
}

func readAndDial(rootDir string) adoptionResult {
	pf, err := pidfile.Read(rootDir, PIDFileName)
	if err != nil {
		if isMalformedPIDFileError(err) {
			return adoptionResult{status: adoptionMalformed, err: err}
		}
		return adoptionResult{status: adoptionIOErr, err: err}
	}
	if pf == nil {
		return adoptionResult{status: adoptionNoRecord}
	}
	if err := pf.ValidateV2(pidfile.KindProxy); err != nil {
		if errors.Is(err, pidfile.ErrLegacySchema) {
			return adoptionResult{status: adoptionLegacy, pidfile: pf, err: err}
		}
		return adoptionResult{status: adoptionMalformed, pidfile: pf, err: err}
	}

	matched, err := verifyProcessIdentity(pf.Pid, procid.Token(pf.Birth))
	if err != nil {
		// Discovery must not turn an identity-probe failure into a fatal
		// pidfile I/O error. In particular, Windows ERROR_ACCESS_DENIED on a
		// recycled PID belongs in this non-adopting path; proxy.lock still
		// gates quarantine and replacement.
		return adoptionResult{
			status:  adoptionUnverifiable,
			pidfile: pf,
			err:     fmt.Errorf("verify proxy pid %d: %w", pf.Pid, err),
		}
	}
	if !matched {
		return adoptionResult{status: adoptionStaleDead, pidfile: pf}
	}

	expectedRootID, err := resolveRootIdentity(rootDir)
	if err != nil {
		return adoptionResult{status: adoptionUnverifiable, pidfile: pf, err: err}
	}
	secret, err := readControlSecret(rootDir)
	if err != nil {
		return adoptionResult{status: adoptionUnverifiable, pidfile: pf, err: err}
	}
	reply, err := identity.Identify("127.0.0.1", pf.ControlPort, secret, identityProbeTimeout)
	if err != nil {
		return adoptionResult{status: adoptionIdentityMismatch, pidfile: pf, err: err}
	}
	// Accept schema v2 or newer, matching pidfile.ValidateV2's forward-compat
	// policy for records.
	if reply.Schema < pidfile.SchemaV2 ||
		reply.Role != pidfile.KindProxy ||
		reply.RootID != expectedRootID ||
		reply.RootID != pf.RootID ||
		reply.PID != pf.Pid ||
		reply.Birth != pf.Birth ||
		reply.DataPort != pf.Port ||
		reply.ControlPort != pf.ControlPort ||
		reply.UpstreamID != pf.UpstreamID {
		return adoptionResult{
			status:  adoptionIdentityMismatch,
			pidfile: pf,
			err:     errors.New("authenticated proxy identity does not match its pidfile or workspace"),
		}
	}

	// The authenticated identity reply above IS the liveness proof. Do not
	// add a dial-and-close TCP probe of the data port here: the proxy dials
	// its backend for every accepted client connection BEFORE any bytes flow
	// (handleConn), so a zero-byte probe costs the shared dolt server a full
	// MySQL session on every bd invocation while proving nothing the control
	// port did not — ListenAndServe binds the data listener before the
	// control listener exists, so an identity reply carrying this DataPort
	// already implies the data listener is bound (wy-s8ytnw).
	ep := Endpoint{Host: "127.0.0.1", Port: pf.Port}
	return adoptionResult{status: adoptionAdopted, endpoint: ep, pidfile: pf}
}

func isMalformedPIDFileError(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}

func quarantineForSpawn(rootDir string, discovery adoptionResult) error {
	switch discovery.status {
	case adoptionNoRecord:
		return nil
	case adoptionStaleDead:
		log.Printf("dbproxy: quarantining stale dead proxy record %s before restart", pidfile.Path(rootDir, PIDFileName))
	case adoptionIdentityMismatch:
		log.Printf(
			"dbproxy: refusing proxy identity at %s (%v); quarantining only its record and starting a fresh proxy",
			pidfile.Path(rootDir, PIDFileName), discovery.err,
		)
	case adoptionUnverifiable:
		log.Printf(
			"dbproxy: proxy identity at %s could not be verified (%v); quarantining only its record under proxy.lock and starting a fresh proxy",
			pidfile.Path(rootDir, PIDFileName), discovery.err,
		)
	case adoptionLegacy:
		log.Printf(
			"dbproxy: quarantining legacy proxy record %s; a pre-upgrade proxy may still be running and must be stopped with the old bd binary if it does not idle-exit",
			pidfile.Path(rootDir, PIDFileName),
		)
	case adoptionMalformed:
		log.Printf("dbproxy: quarantining malformed proxy record %s (%v) before restart", pidfile.Path(rootDir, PIDFileName), discovery.err)
	default:
		return fmt.Errorf("cannot spawn from proxy discovery status %s", discovery.status)
	}
	target, err := quarantineRecord(rootDir, PIDFileName, time.Now())
	if err != nil {
		return fmt.Errorf("quarantine proxy record: %w", err)
	}
	log.Printf("dbproxy: preserved proxy record as %s", target)
	return nil
}

func quarantineRecord(rootDir, name string, now time.Time) (string, error) {
	source := pidfile.Path(rootDir, name)
	for stamp := now.Unix(); ; stamp++ {
		target := filepath.Join(rootDir, name+".stale-"+strconv.FormatInt(stamp, 10))
		if _, err := os.Lstat(target); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("inspect quarantine target %s: %w", target, err)
		}
		if err := os.Rename(source, target); err != nil {
			return "", fmt.Errorf("rename %s to %s: %w", source, target, err)
		}
		return target, nil
	}
}

func sweepOldQuarantines(rootDir string, now time.Time) error {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return err
	}
	cutoff := now.Add(-quarantineRetention).Unix()
	prefixes := []string{
		PIDFileName + ".stale-",
		server.PIDFileName + ".stale-",
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		var stampText string
		for _, prefix := range prefixes {
			if strings.HasPrefix(entry.Name(), prefix) {
				stampText = strings.TrimPrefix(entry.Name(), prefix)
				break
			}
		}
		if stampText == "" {
			continue
		}
		stamp, err := strconv.ParseInt(stampText, 10, 64)
		if err != nil || stamp >= cutoff {
			continue
		}
		if err := os.Remove(filepath.Join(rootDir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove expired quarantine %s: %w", entry.Name(), err))
		}
	}
	return errors.Join(errs...)
}

func cleanupOrphanBackend(rootDir string) error {
	recordPath := pidfile.Path(rootDir, server.PIDFileName)
	pf, readErr := pidfile.Read(rootDir, server.PIDFileName)

	childLockPath := filepath.Join(rootDir, server.LockFileName)
	childLock, lockErr := util.TryLock(childLockPath)
	switch {
	case lockErr == nil:
		childLock.Unlock()
	case lockfile.IsLocked(lockErr):
		pid := 0
		if pf != nil {
			pid = pf.Pid
		}
		return fmt.Errorf(
			"refusing backend cleanup: %s is held while proxy lock is free (recorded pid %d at %s); stop the process holding the child lock or remove the stale lock owner before retrying",
			childLockPath, pid, recordPath,
		)
	default:
		return fmt.Errorf("probe backend lock %s: %w", childLockPath, lockErr)
	}

	if readErr != nil {
		if isMalformedPIDFileError(readErr) {
			return unverifiableProcessError(
				"backend cleanup",
				recordPath,
				0,
				readErr,
				unverifiableProcessChecks{},
			)
		}
		return fmt.Errorf("read backend record %s: %w", recordPath, readErr)
	}
	if pf == nil {
		return nil
	}
	if err := pf.ValidateV2(pidfile.KindDoltBackend); err != nil {
		dead, live, probeErr := probeUnverifiablePID(pf.Pid)
		if dead {
			if _, quarantineErr := quarantineRecord(rootDir, server.PIDFileName, time.Now()); quarantineErr != nil {
				return fmt.Errorf("quarantine dead unverifiable backend record: %w", quarantineErr)
			}
			return nil
		}
		if probeErr != nil {
			err = errors.Join(err, fmt.Errorf("probe recorded pid: %w", probeErr))
		}
		return unverifiableProcessError(
			"backend cleanup",
			recordPath,
			pf.Pid,
			err,
			unverifiableProcessChecks{
				LiveEstablished: live,
			},
		)
	}
	expectedRootID, err := identity.RootID(rootDir)
	if err != nil {
		return fmt.Errorf("resolve backend root identity: %w", err)
	}
	if pf.RootID != expectedRootID {
		return unverifiableProcessError(
			"backend cleanup",
			recordPath,
			pf.Pid,
			fmt.Errorf("root identity mismatch (record has %q, workspace has %q)", pf.RootID, expectedRootID),
			unverifiableProcessChecks{},
		)
	}

	handle, dead, err := openRecordedProcess(pf)
	if err != nil {
		return unverifiableProcessError(
			"backend cleanup",
			recordPath,
			pf.Pid,
			err,
			unverifiableProcessChecks{},
		)
	}
	if dead {
		if _, err := quarantineRecord(rootDir, server.PIDFileName, time.Now()); err != nil {
			return fmt.Errorf("quarantine dead backend record: %w", err)
		}
		return nil
	}
	if err := handle.Kill(); err != nil {
		_ = handle.Close()
		return fmt.Errorf("kill verified orphan backend pid %d from %s: %w", pf.Pid, recordPath, err)
	}
	// Close before waiting: an open handle on Windows keeps the dead PID
	// allocated, so procid.Verify would keep matching it and the exit wait
	// below would always time out.
	if err := handle.Close(); err != nil {
		return fmt.Errorf("close verified backend process handle for pid %d: %w", pf.Pid, err)
	}
	if err := waitForRecordedProcessExit(pf, backendExitTimeout); err != nil {
		return fmt.Errorf("wait for verified orphan backend pid %d: %w", pf.Pid, err)
	}
	if _, err := quarantineRecord(rootDir, server.PIDFileName, time.Now()); err != nil {
		return fmt.Errorf("quarantine orphan backend record: %w", err)
	}
	return nil
}

type unverifiableProcessChecks struct {
	LiveEstablished bool
	LegacyProxy     bool
}

func unverifiableProcessError(
	operation string,
	recordPath string,
	pid int,
	cause error,
	checks unverifiableProcessChecks,
) error {
	liveness := ""
	if checks.LiveEstablished {
		liveness = " live"
	}
	stopGuidance := "stop the recorded process with the binary that started it"
	if checks.LegacyProxy && checks.LiveEstablished {
		stopGuidance = "stop the pre-upgrade proxy with the old bd binary"
	}
	return &unverifiableLifecycleError{message: fmt.Sprintf(
		"%s refused for unverifiable%s process pid %d recorded at %s: %v; %s, then quarantine the record manually by renaming %s to %s.stale-<unix-timestamp> before retrying",
		operation,
		liveness,
		pid,
		recordPath,
		cause,
		stopGuidance,
		recordPath,
		recordPath,
	)}
}

func probeUnverifiablePID(pid int) (dead bool, live bool, err error) {
	if pid <= 0 {
		return false, false, errors.New("record has no valid pid")
	}
	_, err = procid.Capture(pid)
	if err == nil {
		return false, true, nil
	}
	if procid.IsProcessGone(err) {
		return true, false, nil
	}
	return false, false, err
}

func openRecordedProcess(pf *pidfile.PidFile) (*procid.Handle, bool, error) {
	handle, err := procid.Open(pf.Pid, procid.Token(pf.Birth))
	if err == nil {
		return handle, false, nil
	}
	if procid.IsProcessGone(err) {
		return nil, true, nil
	}

	current, captureErr := procid.Capture(pf.Pid)
	if captureErr != nil {
		if procid.IsProcessGone(captureErr) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("open process identity: %w (recheck: %v)", err, captureErr)
	}
	if current != procid.Token(pf.Birth) {
		// A different birth token proves the recorded process exited, even
		// when the numeric PID has since been recycled.
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("open verified process handle: %w", err)
}

func waitForRecordedProcessExit(pf *pidfile.PidFile, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		matched, err := procid.Verify(pf.Pid, procid.Token(pf.Birth))
		if err != nil {
			return err
		}
		if !matched {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout (%s) waiting for process exit", timeout)
		}
		time.Sleep(shutdownConfirmPoll)
	}
}

func killSpawnedChild(child *spawnedProxyChild) error {
	select {
	case <-child.done:
		return nil
	default:
	}
	if child.handle == nil {
		// No verified handle could be opened at spawn time. The child is our
		// own un-reaped process, so its PID cannot have been recycled and a
		// direct kill is safe; the alternative is leaking a live proxy child.
		if err := child.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill spawned proxy child pid %d: %w", child.cmd.Process.Pid, err)
		}
	} else if err := child.handle.Kill(); err != nil {
		return err
	}
	timer := time.NewTimer(shutdownConfirmDeadline)
	defer timer.Stop()
	select {
	case <-child.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("timeout (%s) waiting for pid %d", shutdownConfirmDeadline, child.cmd.Process.Pid)
	}
}

func readStopEpoch(rootDir string) (string, error) {
	path := filepath.Join(rootDir, stopEpochFileName)
	data, err := os.ReadFile(path) // #nosec G304 - path is a fixed control filename under the workspace proxy root
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func advanceStopEpoch(rootDir string) error {
	epoch := strconv.FormatInt(time.Now().UnixNano(), 10) +
		"-" + strconv.Itoa(os.Getpid()) +
		"-" + strconv.FormatUint(stopEpochSequence.Add(1), 10)
	if err := atomicfile.WriteFile(filepath.Join(rootDir, stopEpochFileName), []byte(epoch+"\n"), 0o600); err != nil {
		return err
	}
	return nil
}

func stopEpochChanged(rootDir, expected string) (bool, error) {
	current, err := readStopEpoch(rootDir)
	if err != nil {
		return false, fmt.Errorf("read proxy stop epoch: %w", err)
	}
	return current != expected, nil
}

func writeSpawnMarker(rootDir string, marker spawnMarker) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFile(filepath.Join(rootDir, spawnMarkerFileName), data, 0o600); err != nil {
		return fmt.Errorf("write spawn marker: %w", err)
	}
	return nil
}

func readSpawnMarker(rootDir string) (*spawnMarker, error) {
	path := filepath.Join(rootDir, spawnMarkerFileName)
	data, err := os.ReadFile(path) // #nosec G304 - path is a fixed control filename under the workspace proxy root
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var marker spawnMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if marker.Schema != 1 || marker.PID <= 0 || marker.Birth == "" {
		return nil, fmt.Errorf("invalid spawn marker %s", path)
	}
	return &marker, nil
}

func inspectSpawnMarkerLocked(rootDir string) (bool, error) {
	marker, err := readSpawnMarker(rootDir)
	if err != nil {
		return false, fmt.Errorf("inspect proxy spawn marker: %w", err)
	}
	if marker == nil {
		return false, nil
	}
	matched, err := verifyProcessIdentity(marker.PID, procid.Token(marker.Birth))
	if err != nil {
		return false, fmt.Errorf("verify proxy spawn owner pid %d: %w", marker.PID, err)
	}
	if matched {
		return true, nil
	}
	if err := os.Remove(filepath.Join(rootDir, spawnMarkerFileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("remove dead spawn marker: %w", err)
	}
	return false, nil
}

// spawnMarkerLive reports, without proxy.lock, whether rootDir's spawn marker
// names a live owner: a start which has released proxy.lock and not yet
// resolved. Waiting on a live start must not take proxy.lock, because that
// start needs the lock to clear its own marker (clearOwnSpawnMarker), and a
// waiter re-taking it on the same cadence can win every round until the
// clear gives up and leaves the marker behind (#7158). A missing, dead,
// unreadable or unverifiable marker reports false so the caller takes the
// lock and lets inspectSpawnMarkerLocked handle it.
func spawnMarkerLive(rootDir string) bool {
	marker, err := readSpawnMarker(rootDir)
	if err != nil || marker == nil {
		return false
	}
	live, err := verifyProcessIdentity(marker.PID, procid.Token(marker.Birth))
	return err == nil && live
}

func clearSpawnMarkerAfterLock(rootDir string) error {
	err := removeSpawnMarkerFile(filepath.Join(rootDir, spawnMarkerFileName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// clearOwnSpawnMarker removes this start's spawn marker under proxy.lock,
// unless it is already gone or no longer this start's. Its callers cannot
// act on a failure, so it logs one: a marker it leaves behind holds up proxy
// starts and stops for rootDir while this process lives.
func clearOwnSpawnMarker(rootDir string, own spawnMarker) (err error) {
	defer func() {
		if err != nil {
			log.Printf("dbproxy: could not clear this process's spawn marker in %s: %v", rootDir, err)
		}
	}()
	deadline := time.Now().Add(shutdownConfirmDeadline)
	for {
		marker, err := readSpawnMarker(rootDir)
		if err != nil || marker == nil {
			return err
		}
		if *marker != own {
			return nil
		}

		lock, err := util.TryLock(filepath.Join(rootDir, LockFileName))
		if err == nil {
			current, readErr := readSpawnMarker(rootDir)
			if readErr == nil && current != nil && *current == own {
				readErr = clearSpawnMarkerAfterLock(rootDir)
			}
			lock.Unlock()
			if readErr == nil {
				return nil
			}
			// Retry rather than leave a live-owner marker behind: on Windows
			// a waiter's lock-free read (spawnMarkerLive) briefly holds the
			// file open without FILE_SHARE_DELETE, failing the delete.
			err = readErr
		} else if !lockfile.IsLocked(err) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout clearing spawn marker %s: %w", filepath.Join(rootDir, spawnMarkerFileName), err)
		}
		time.Sleep(shutdownConfirmPoll)
	}
}
