package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v4"
	"golang.org/x/sync/errgroup"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/lockfile"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/identity"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
)

const IdleTimeoutNever time.Duration = -1

type ProxyOpts struct {
	RootDir     string
	Port        int
	IdleTimeout time.Duration
	Server      server.DatabaseServer
	// StopEpoch is the proxy stop epoch the spawning parent observed under
	// proxy.lock before forking this proxy. ListenAndServe re-reads the
	// epoch immediately before publishing proxy.pid and aborts if it has
	// advanced, so a slow backend start cannot outlast a concurrent
	// `bd dolt stop` and publish a running proxy after the stop returned.
	// Empty means "no stop had ever run", which readStopEpoch also reports
	// for a missing epoch file, so the zero value stays correct for direct
	// (non-forked) callers such as tests.
	StopEpoch string
	// Stats is optional. When non-nil, the proxy records per-event counters
	// against it; tests use Snapshot() to assert. Production code should
	// leave this nil.
	Stats *Stats
	// TraceConnections writes the per-connection trace lines (accept,
	// handleConn start/end, backend dial ok, copy done) to proxy.log. Every
	// bd command opens connections through the proxy, so these lines are
	// off by default; db-proxy-child sets this from BD_DEBUG. Lifecycle and
	// error lines are always written.
	TraceConnections bool
	// ServerLogPath is the backend server log the proxy bounds while it
	// runs, alongside proxy.log (see logSizeWatcher). Set it only for a log
	// bd owns (OpenOpts.RotateLogFile); empty leaves the server log alone.
	ServerLogPath string
	// LogSizeCheckInterval is how often the running proxy checks its logs'
	// size; zero means defaultLogSizeCheckInterval.
	LogSizeCheckInterval time.Duration
	// Owner, when set, is the process this proxy stays up for, whatever its
	// idleness (OpenOpts.HeldByOpener, gastownhall/beads#8985): the proxy
	// does not idle out while Owner verifies alive and RootDir still
	// publishes this proxy. Once the owner is gone, or another proxy's record
	// has replaced this one's, IdleTimeout applies as usual. The zero value
	// holds nothing, and a never-idle proxy (IdleTimeout <= 0) is unaffected.
	Owner ProxyOwner
}

// ProxyOwner identifies the process a held proxy stays up for (ProxyOpts.Owner)
// by PID and procid birth token, so a recycled PID is not mistaken for it.
type ProxyOwner struct {
	PID   int
	Birth string
}

type proxyServer struct {
	rootDir     string
	port        int
	idleTimeout time.Duration
	server      server.DatabaseServer
	stats       *Stats
	stopEpoch   string

	traceConnections bool
	// data authenticates every data-port connection (data_auth.go); its
	// zero value admits none.
	data dataAuth

	serverLogPath        string
	logSizeCheckInterval time.Duration

	// reportUpstreamOutage answers a connection whose upstream is not
	// serving with a MySQL error instead of a bare close; see
	// upstream_error.go. Set for external backends only.
	reportUpstreamOutage bool

	logger      *log.Logger
	listener    net.Listener
	activeConns atomic.Int64
	conns       errgroup.Group

	// lastActivity is the latest authenticated connection start or end, as
	// nanoseconds since activityBase. Measuring from a fixed base keeps the
	// idle clock monotonic. idleWatcher seeds it when it starts.
	activityBase time.Time
	lastActivity atomic.Int64

	// owner is ProxyOpts.Owner. ownerReleased and ownerCheckErrLogged belong
	// to idleWatcher's goroutine alone (ownerHolds).
	owner               ProxyOwner
	ownerReleased       bool
	ownerCheckErrLogged bool
	// selfPID and selfBirth are this process as its own record names it,
	// set before idleWatcher starts, so ownerHolds can tell whether the
	// root still publishes this proxy.
	selfPID   int
	selfBirth string
}

const (
	PIDFileName  = "proxy.pid"
	LogFileName  = "proxy.log"
	LockFileName = "proxy.lock"
)

// LockHeldExitCode is the exit code a child proxy should use when
// ListenAndServe returns ErrLockHeld. The spawning parent treats this
// (EX_TEMPFAIL) as "lost the spawn race" and retries via readAndDial.
const LockHeldExitCode = 75

// RootPasswordExitCode is the exit code a child proxy uses when its backend
// cannot be started because its root password cannot be read or applied
// (managedroot.ApplyError and the root password file's refusals). That is
// no race a respawn could win, so the spawning parent stops at once and
// reports the reason, which the child prints to the server log on a line
// starting RootPasswordFailurePrefix.
const RootPasswordExitCode = 76

// RootPasswordFailurePrefix starts the line the child proxy prints, last, to
// its log before it exits with RootPasswordExitCode.
const RootPasswordFailurePrefix = "bd db-proxy-child: managed Dolt server root password: " //nolint:gosec // G101: a log-line prefix naming what failed, not a credential

// errBackendGone is handleConn's refusal of a backend connection made after
// the backend exited.
var errBackendGone = errors.New("backend dolt sql-server is no longer running; another process may hold its port")

// ErrLockHeld is returned from ListenAndServe when another proxy already
// holds proxy.lock for the same rootDir. It is a normal "lost the race"
// outcome, not a failure: callers spawned as children should map it to
// LockHeldExitCode and exit cleanly.
var ErrLockHeld = errors.New("proxy lock held by another proxy on this rootDir")

// ConfinementRefusedExitCode is the exit code a child proxy uses when its
// database server refused to start because bd could not confine the
// server's SQL file access (server.ErrFileConfinement). Only a change to the
// config fixes that, so the spawning parent does not spawn again: it returns
// ErrConfinementRefused. 78 is EX_CONFIG.
const ConfinementRefusedExitCode = 78

// ErrConfinementRefused matches (errors.Is) the error a proxy start returns
// when its child exited with ConfinementRefusedExitCode.
var ErrConfinementRefused = errors.New("the proxied Dolt server refused to start because bd cannot confine its SQL file access")

const (
	serverReadyTimeout     = 30 * time.Second
	readyDialTimeout       = 2 * time.Second
	readyInitialBackoff    = 50 * time.Millisecond
	readyMaxBackoff        = 1 * time.Second
	backendDialTimeout     = 5 * time.Second
	idleWatcherMinInterval = 1 * time.Second
	backendStopTimeout     = 5 * time.Minute
	tcpKeepAlivePeriod     = 30 * time.Second
	backendHealthInterval  = 100 * time.Millisecond
)

var errIdleTimeout = errors.New("idle timeout reached")

func NewProxyServer(opts ProxyOpts) *proxyServer {
	return &proxyServer{
		rootDir:     opts.RootDir,
		port:        opts.Port,
		idleTimeout: opts.IdleTimeout,
		server:      opts.Server,
		stats:       opts.Stats,
		stopEpoch:   opts.StopEpoch,

		traceConnections: opts.TraceConnections,

		serverLogPath:        opts.ServerLogPath,
		logSizeCheckInterval: opts.LogSizeCheckInterval,

		reportUpstreamOutage: reportsUpstreamOutage(opts.Server),

		activityBase: time.Now(),

		owner: opts.Owner,
	}
}

// markActivity records now as the latest connection activity. A goroutine
// delayed between reading the clock and publishing must not move the stamp
// back past a newer one, so it only ever advances.
func (p *proxyServer) markActivity() {
	now := int64(time.Since(p.activityBase))
	for {
		last := p.lastActivity.Load()
		if now <= last || p.lastActivity.CompareAndSwap(last, now) {
			return
		}
	}
}

// sinceActivity is how long ago the activity stamp last was.
func (p *proxyServer) sinceActivity(last int64) time.Duration {
	return time.Since(p.activityBase) - time.Duration(last)
}

func (p *proxyServer) tracef(format string, args ...any) {
	p.logger.Printf(format, args...)
}

// connTracef writes a per-connection trace line, only when TraceConnections
// is set. Lifecycle and error lines use tracef and are always written.
func (p *proxyServer) connTracef(format string, args ...any) {
	if p.traceConnections {
		p.logger.Printf(format, args...)
	}
}

func (p *proxyServer) ListenAndServe(parentCtx context.Context) error {
	lock, err := util.TryLock(filepath.Join(p.rootDir, LockFileName))
	if err != nil {
		if lockfile.IsLocked(err) {
			return ErrLockHeld
		}
		return fmt.Errorf("acquire %s: %w", LockFileName, err)
	}
	// proxy.lock is held for the proxy's whole lifetime, but a doomed start
	// must be able to release it early (before its backend teardown) without
	// the deferred release double-unlocking. Only the main goroutine touches
	// this.
	lockHeld := true
	releaseLock := func() {
		if lockHeld {
			lockHeld = false
			lock.Unlock()
		}
	}
	defer releaseLock()
	if err := clearSpawnMarkerAfterLock(p.rootDir); err != nil {
		return fmt.Errorf("clear proxy spawn marker: %w", err)
	}

	// Fast-abort: a concurrent `bd dolt stop` advances the stop epoch before
	// waiting (briefly) for proxy.lock, so an epoch that moved between the
	// spawning parent's read and this child taking the lock dooms this start.
	// Abort before opening any listener or booting the backend: the stopper
	// then observes a free lock within milliseconds instead of after a full
	// doomed boot-and-teardown cycle.
	if changed, err := stopEpochChanged(p.rootDir, p.stopEpoch); err != nil {
		return fmt.Errorf("check proxy stop epoch after acquiring %s: %w", LockFileName, err)
	} else if changed {
		return fmt.Errorf("%w for %s: stop epoch advanced before startup", errStartInterrupted, p.rootDir)
	}

	logPath := filepath.Join(p.rootDir, LogFileName)
	// forkExecChild already rotated it for a spawned proxy; this covers
	// in-process callers and is a no-op on the fresh file otherwise.
	doltserver.MaybeRotateLogFile(logPath)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- logPath is derived from operator-supplied config, not untrusted request input
	if err != nil {
		return fmt.Errorf("open proxy log %q: %w", logPath, err)
	}
	p.logger = log.New(f, "[proxy] ", log.LstdFlags|log.Lmicroseconds)
	defer func() { _ = f.Close() }()

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Install signal handlers BEFORE Listen. Without this, Go's default
	// SIGTERM action terminates the process during the startup window
	// (Listen, pidfile write, backend Start, readiness wait), bypassing all
	// deferred cleanup including RemoveDatabaseProxyPidFile.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	var sigReceived atomic.Bool
	go func() {
		select {
		case <-ctx.Done():
		case <-sigCh:
			sigReceived.Store(true)
			p.stats.IncSignalReceived()
			cancel()
		}
	}()

	// Watch the stop epoch across the whole startup window (listen, backend
	// Start, readiness wait). A stop that begins mid-boot advances the epoch
	// first and then waits only shutdownConfirmDeadline for proxy.lock, which
	// this child holds throughout the boot; without a watcher the child would
	// notice the doomed start only at the pre-publish fence, potentially tens
	// of seconds later. Canceling ctx aborts the backend Start / ready wait
	// within about one poll interval. Transient epoch read errors are ignored
	// here; the pre-publish fence remains the authoritative check.
	epochWatchCtx, epochWatchCancel := context.WithCancel(context.Background())
	epochWatchDone := make(chan struct{})
	go func() {
		defer close(epochWatchDone)
		ticker := time.NewTicker(openPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-epochWatchCtx.Done():
				return
			case <-ticker.C:
				changed, err := stopEpochChanged(p.rootDir, p.stopEpoch)
				if err != nil {
					continue
				}
				if changed {
					cancel()
					return
				}
			}
		}
	}()
	stopEpochWatch := func() {
		epochWatchCancel()
		<-epochWatchDone
	}
	defer stopEpochWatch()

	// abortInterruptedStart tears down a doomed start whose stop epoch
	// advanced mid-boot. The interrupting stop is polling proxy.lock under a
	// budget (shutdownConfirmDeadline) far smaller than a backend stop can
	// take, and nothing has been published, so release the lock BEFORE the
	// backend teardown instead of starving the stopper into its timeout.
	abortInterruptedStart := func() error {
		p.stats.IncBackendStop()
		releaseLock()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("%w for %s: stop epoch advanced during startup", errStartInterrupted, p.rootDir)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", p.port)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}

	p.listener = ln
	defer func() { _ = ln.Close() }()
	p.stats.IncListenAndServe()
	dataPort, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("proxy: unexpected data listener address %T", ln.Addr())
	}

	secret, err := identity.WriteSecret(p.rootDir)
	if err != nil {
		return fmt.Errorf("write proxy secret: %w", err)
	}
	p.data = newDataAuth(secret, dataPort.Port)

	var identMu sync.RWMutex
	identReply := identity.IdentReply{
		Schema:   pidfile.SchemaV2,
		Role:     pidfile.KindProxy,
		DataPort: dataPort.Port,
	}
	control, err := startControl(p.rootDir, func() identity.IdentReply {
		identMu.RLock()
		defer identMu.RUnlock()
		return identReply
	})
	if err != nil {
		return fmt.Errorf("start control listener: %w", err)
	}
	defer func() { _ = control.Close() }()

	p.stats.IncBackendStart()
	if err := p.server.Start(ctx); err != nil {
		// Start failed with no backend left running (Start cleans up its own
		// failure), so there is no teardown to move off the lock; classifying
		// the epoch-watcher cancellation just keeps the child's exit reason
		// precise for the spawning parent.
		if changed, cerr := stopEpochChanged(p.rootDir, p.stopEpoch); cerr == nil && changed {
			return fmt.Errorf("%w for %s: stop epoch advanced during backend start (%v)", errStartInterrupted, p.rootDir, err)
		}
		return fmt.Errorf("start database server: %w", err)
	}

	if err := waitForServerReady(ctx, p.server, serverReadyTimeout); err != nil {
		if changed, cerr := stopEpochChanged(p.rootDir, p.stopEpoch); cerr == nil && changed {
			return abortInterruptedStart()
		}
		p.stats.IncBackendStop()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("database server not ready: %w", err)
	}
	birth, err := procid.Capture(os.Getpid())
	if err != nil {
		p.stats.IncBackendStop()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("capture proxy birth identity: %w", err)
	}
	p.selfPID, p.selfBirth = os.Getpid(), string(birth)
	rootID, err := identity.RootID(p.rootDir)
	if err != nil {
		p.stats.IncBackendStop()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("resolve proxy root identity: %w", err)
	}
	upstreamID := p.server.ID(ctx)
	identMu.Lock()
	identReply.RootID = rootID
	identReply.UpstreamID = upstreamID
	identReply.PID = os.Getpid()
	identReply.Birth = string(birth)
	identReply.ControlPort = control.Port()
	identMu.Unlock()

	// Last fence before publishing: the spawn marker was cleared when this
	// process took proxy.lock, so a `bd dolt stop` that began during a slow
	// backend start has no record of this attempt. It did advance the stop
	// epoch first, so re-check it here and abort instead of publishing a
	// running proxy after that stop returned. The startup epoch watcher is
	// stopped (synchronously) first: past this fence a stop finds the
	// published proxy.pid and stops the proxy through it, so a watcher
	// cancellation must not race the publish.
	stopEpochWatch()
	if changed, err := stopEpochChanged(p.rootDir, p.stopEpoch); err != nil {
		p.stats.IncBackendStop()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("re-check proxy stop epoch before publish: %w", err)
	} else if changed {
		return abortInterruptedStart()
	}

	if err := pidfile.Write(p.rootDir, PIDFileName, pidfile.PidFile{
		Pid:          os.Getpid(),
		Port:         dataPort.Port,
		UpstreamID:   upstreamID,
		Schema:       pidfile.SchemaV2,
		Kind:         pidfile.KindProxy,
		Birth:        string(birth),
		RootID:       rootID,
		ControlPort:  control.Port(),
		ControlProto: pidfile.ControlProtoIdentMAC,
	}); err != nil {
		p.stats.IncBackendStop()
		_ = stopBackendBounded(p.server)
		return fmt.Errorf("write pid file: %w", err)
	}
	defer func() { _ = pidfile.Remove(p.rootDir, PIDFileName) }()

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		<-gctx.Done()
		_ = pidfile.Remove(p.rootDir, PIDFileName)
		_ = p.listener.Close()
		_ = control.Close()
		return nil
	})
	g.Go(func() error { return p.idleWatcher(gctx) })
	g.Go(func() error { return p.logSizeWatcher(gctx) })
	g.Go(func() error {
		t := time.NewTicker(backendHealthInterval)
		defer t.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-t.C:
				if !p.server.Running(gctx) {
					return errors.New("database server exited")
				}
			}
		}
	})
	g.Go(func() error { return p.acceptLoop(gctx) })

	runErr := g.Wait()
	_ = p.conns.Wait()
	p.stats.IncBackendStop()
	stopErr := stopBackendBounded(p.server)
	if stopErr != nil {
		stopErr = fmt.Errorf("stop database server: %w", stopErr)
	}
	if errors.Is(runErr, errIdleTimeout) || sigReceived.Load() {
		runErr = nil
	}
	return errors.Join(runErr, stopErr)
}

func stopBackendBounded(s server.DatabaseServer) error {
	ctx, cancel := context.WithTimeout(context.Background(), backendStopTimeout)
	defer cancel()
	return s.Stop(ctx)
}

func (p *proxyServer) idleWatcher(ctx context.Context) error {
	if p.idleTimeout <= 0 {
		<-ctx.Done()
		return nil
	}
	interval := p.idleTimeout / 4
	if interval < idleWatcherMinInterval {
		interval = idleWatcherMinInterval
	}
	p.tracef("idleWatcher start (timeout=%s, tick=%s)", p.idleTimeout, interval)
	// The idle clock starts here, not at construction or backend start.
	p.markActivity()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	// Sampling activeConns alone misses a connection that starts and ends
	// between two ticks, so expiry is measured from the activity stamp.
	// armed and seen only drive the diagnostics: a tick that sees a live
	// connection or a new stamp clears armed, an unchanged stamp arms it.
	armed := false
	seen := p.lastActivity.Load()
	for {
		select {
		case <-ctx.Done():
			p.tracef("idleWatcher exit (ctx done)")
			return nil
		case <-tick.C:
			// A held proxy does not idle out while its owner lives
			// (gastownhall/beads#8985).
			if p.ownerHolds() {
				continue
			}
			// Load the count before the stamp: handleConn stamps before it
			// changes the count, so a zero count read here comes with the
			// stamp of the connection that brought it to zero.
			n := p.activeConns.Load()
			last := p.lastActivity.Load()
			if n > 0 || last != seen {
				if armed {
					p.tracef("idleWatcher cleared (active=%d)", n)
					armed = false
				}
				seen = last
				// A delayed tick can find new activity already a full
				// timeout old, so a new stamp alone does not defer expiry.
				if n > 0 || p.sinceActivity(last) < p.idleTimeout {
					continue
				}
			}
			if !armed {
				p.tracef("idleWatcher armed")
				armed = true
			}
			if p.sinceActivity(last) < p.idleTimeout {
				continue
			}
			// Best effort, not an admission lock: a connection that arrived
			// while this tick decided defers expiry to a later tick.
			if p.activeConns.Load() > 0 || p.lastActivity.Load() != last {
				continue
			}
			p.tracef("idleWatcher expired after %s, shutting down", p.idleTimeout)
			p.stats.IncIdleTimeout()
			return errIdleTimeout
		}
	}
}

// ownerHolds reports whether ProxyOpts.Owner still keeps this proxy up,
// whatever its idleness (gastownhall/beads#8985). The hold lasts while the
// owner verifies alive and the root still publishes this proxy. A proxy whose
// record another opener has quarantined and replaced can get no new client,
// so its owner no longer keeps it. Once released, the hold stays released.
//
// The owner's process identity is checked with procid.Verify, which the
// proxy records already use. "Gone" means exited or a recycled PID, and that
// releases the hold. Any other failure to check keeps it, as does a record
// that cannot be read: exiting early under a live owner would cost that owner
// its proxy, while holding on costs no more than a never-idle proxy did.
func (p *proxyServer) ownerHolds() bool {
	if p.owner.PID == 0 || p.ownerReleased {
		return false
	}
	if published, err := p.stillPublished(); err == nil && !published {
		p.ownerReleased = true
		p.tracef("idleWatcher: %s no longer names this proxy; owner pid %d no longer holds it, idle timeout %s applies",
			pidfile.Path(p.rootDir, PIDFileName), p.owner.PID, p.idleTimeout)
		return false
	}
	alive, err := verifyProcessIdentity(p.owner.PID, procid.Token(p.owner.Birth))
	switch {
	case err != nil:
		if !p.ownerCheckErrLogged {
			p.ownerCheckErrLogged = true
			p.tracef("idleWatcher: cannot verify owner pid %d (%v); still holding", p.owner.PID, err)
		}
		return true
	case !alive:
		p.ownerReleased = true
		p.tracef("idleWatcher: owner pid %d is gone; idle timeout %s applies", p.owner.PID, p.idleTimeout)
		return false
	}
	return true
}

// stillPublished reports whether this proxy's root still names this process
// in its record. A missing record names nothing; a record that cannot be read
// is an error, and ownerHolds keeps holding on one.
func (p *proxyServer) stillPublished() (bool, error) {
	pf, err := pidfile.Read(p.rootDir, PIDFileName)
	if err != nil {
		return false, err
	}
	return pf != nil && pf.Pid == p.selfPID && pf.Birth == p.selfBirth, nil
}

func (p *proxyServer) acceptLoop(ctx context.Context) error {
	p.tracef("acceptLoop start (addr=%s)", p.listener.Addr())
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				p.tracef("acceptLoop exit (ctx=%v)", ctx.Err())
				return nil
			}
			// Surface non-shutdown accept errors to the errgroup so the
			// proxy fails fast instead of busy-looping. Specific errors that
			// warrant retry (e.g. transient EMFILE under load) can be added
			// here as the need arises.
			p.tracef("acceptLoop error: %v", err)
			p.stats.IncAcceptError()
			return fmt.Errorf("accept: %w", err)
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(tcpKeepAlivePeriod)
		}
		p.connTracef("acceptLoop accepted (remote=%s)", conn.RemoteAddr())
		p.stats.IncAccept()
		p.conns.Go(func() error {
			return p.handleConn(ctx, conn)
		})
	}
}

func (p *proxyServer) handleConn(ctx context.Context, client net.Conn) error {
	addr := client.RemoteAddr()
	p.connTracef("handleConn(%s) start", addr)

	// Authenticate before counting the connection or dialing the backend:
	// an unauthenticated connection must neither hold the idle watcher off
	// nor cost the backend a session.
	if ok, err := p.data.accept(client); !ok || err != nil {
		p.connTracef("handleConn(%s) data authentication failed", addr)
		_ = client.Close()
		return err
	}

	// Stamp before counting, so the watcher never sees the count without
	// the stamp of the connection that changed it.
	p.markActivity()
	p.activeConns.Add(1)
	defer func() {
		// A connection's end restarts the idle clock: stamped before the
		// decrement, or a watcher reading zero could pair it with the start
		// stamp of a connection held longer than the timeout.
		p.markActivity()
		p.activeConns.Add(-1)
		p.connTracef("handleConn(%s) end (active=%d)", addr, p.activeConns.Load())
	}()

	p.stats.IncBackendDialAttempt()
	dialCtx, cancelDial := context.WithTimeout(ctx, backendDialTimeout)
	backend, err := p.server.Dial(dialCtx)
	cancelDial()
	if err != nil {
		p.tracef("handleConn(%s) backend dial error: %v", addr, err)
		p.stats.IncBackendDialError()
		if p.reportUpstreamOutage && isUpstreamUnreachableDialError(err) {
			p.writeUpstreamOutage(client, dialFailureMessage(err))
		}
		_ = client.Close()
		return err
	}
	// The dial reached whatever listens on the backend's address. If the
	// backend has exited since the last health tick, that is not its
	// listener but another process that took the port, and the client is
	// about to authenticate to it with the managed root password: refuse.
	if !p.server.Running(ctx) {
		p.tracef("handleConn(%s) backend no longer running after dial; closing", addr)
		p.stats.IncBackendDialError()
		_ = backend.Close()
		_ = client.Close()
		return errBackendGone
	}
	p.connTracef("handleConn(%s) backend dial ok", addr)
	p.stats.IncBackendDialSuccess()
	p.stats.IncHandledConn()

	done := make(chan struct{})
	var doneOnce sync.Once
	finish := func() { doneOnce.Do(func() { close(done) }) }

	var g errgroup.Group
	g.Go(func() error {
		select {
		case <-ctx.Done():
			p.tracef("handleConn(%s) ctx canceled, force-closing", addr)
			_ = client.Close()
			_ = backend.Close()
		case <-done:
		}
		return nil
	})
	g.Go(func() error {
		defer finish()
		defer func() { _ = backend.Close() }()
		defer func() { _ = client.Close() }()
		n, err := io.Copy(backend, client)
		p.stats.AddBytesClientToBackend(n)
		p.connTracef("handleConn(%s) client→backend done (n=%d, err=%v)", addr, n, err)
		return err
	})
	g.Go(func() error {
		defer finish()
		defer func() { _ = backend.Close() }()
		defer func() { _ = client.Close() }()
		n, err := io.Copy(client, backend)
		p.stats.AddBytesBackendToClient(n)
		p.connTracef("handleConn(%s) backend→client done (n=%d, err=%v)", addr, n, err)
		// A MySQL server speaks first, so a backend that reaches EOF having
		// sent nothing never served this connection: a front whose own
		// target is gone, or a server at its connection limit or shutting
		// down. That is not proof of an outage (see upstream_error.go), so
		// the client retries the report briefly rather than failing on it.
		// A client that hung up first closes backend, which makes this Copy
		// fail rather than return a clean EOF, so that case stays silent.
		if p.reportUpstreamOutage && n == 0 && err == nil {
			p.writeUpstreamOutage(client, closedBeforeGreetingMessage(backend))
		}
		return err
	})
	return g.Wait()
}

func waitForServerReady(ctx context.Context, s server.DatabaseServer, timeout time.Duration) error {
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = readyInitialBackoff
	bo.MaxInterval = readyMaxBackoff
	bo.MaxElapsedTime = timeout

	return backoff.Retry(func() error {
		if !s.Running(ctx) {
			return errors.New("database server not running")
		}
		dialCtx, cancel := context.WithTimeout(ctx, readyDialTimeout)
		defer cancel()
		conn, err := s.Dial(dialCtx)
		if err != nil {
			return err
		}
		_ = conn.Close()
		// The dial proves something answers on the backend's address, not
		// that the backend does. A local backend's Start has already proved
		// its own process owns the port (see server.DoltServer.waitReady),
		// and while it runs nobody else can bind it, so re-checking Running
		// after the dial closes the gap where the backend exited in between
		// and another process took the port.
		if !s.Running(ctx) {
			return errors.New("database server exited during readiness check")
		}
		return nil
	}, backoff.WithContext(bo, ctx))
}
