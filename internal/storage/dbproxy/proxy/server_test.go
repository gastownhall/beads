package proxy_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/identity"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	listenWait   = 10 * time.Second
	shutdownWait = 5 * time.Second
	ioTimeout    = 2 * time.Second
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func proxyAddr(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

type proxyHandle struct {
	cancel   context.CancelFunc
	done     chan error    // buffered=1, holds Start's return value
	exited   chan struct{} // closed when Start returns
	exitedAt time.Time     // when Start returned; read it only after exited is closed
}

var proxyTestRoots sync.Map

func (h *proxyHandle) Cancel() { h.cancel() }

func (h *proxyHandle) waitErr(t *testing.T, timeout time.Duration) error {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-h.done:
		return err
	case <-timer.C:
		t.Fatalf("proxy.ListenAndServe did not return within %s", timeout)
		return nil
	}
}

func runProxy(t *testing.T, opts proxy.ProxyOpts) *proxyHandle {
	t.Helper()
	proxyTestRoots.Store(opts.Port, opts.RootDir)
	ctx, cancel := context.WithCancel(context.Background())
	h := &proxyHandle{
		cancel: cancel,
		done:   make(chan error, 1),
		exited: make(chan struct{}),
	}
	p := proxy.NewProxyServer(opts)
	go func() {
		defer close(h.exited)
		err := p.ListenAndServe(ctx)
		h.exitedAt = time.Now()
		h.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		timer := time.NewTimer(shutdownWait)
		defer timer.Stop()
		select {
		case <-h.exited:
		case <-timer.C:
			t.Errorf("proxy did not exit within %s of cancel", shutdownWait)
		}
	})
	return h
}

func waitListening(t *testing.T, root string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pf, err := pidfile.Read(root, proxy.PIDFileName)
		if err == nil && pf != nil {
			proxyTestRoots.Store(pf.Port, root)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("proxy pidfile not present within %s", timeout)
}

func assertNoPidFile(t *testing.T, root string) {
	t.Helper()
	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	assert.Nil(t, pf)
}

func dialProxy(t *testing.T, port int) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxyAddr(port), ioTimeout)
	require.NoError(t, err)
	require.NoError(t, c.SetDeadline(time.Now().Add(ioTimeout)))
	value, ok := proxyTestRoots.Load(port)
	require.True(t, ok, "proxy test root for port %d must be registered", port)
	root, ok := value.(string)
	require.True(t, ok)
	secret, err := identity.ReadSecret(root)
	require.NoError(t, err)
	// The BDPROXY1 exchange, spelled out here rather than borrowed from the
	// package so a change to its wire format shows up as a failure: the
	// client's token and nonce, then the proxy's proof for that nonce,
	// before any byte of the session.
	nonce := make([]byte, 16)
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	_, err = io.WriteString(c, "BDPROXY1 "+identity.DataAuthTokenForPort(secret, port)+" "+hex.EncodeToString(nonce)+"\n")
	require.NoError(t, err)
	want := "BDPROXY1 " + identity.DataServerProof(secret, port, nonce) + "\n"
	got := make([]byte, len(want))
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
	return c
}

func TestProxy_HappyPath_Echo(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: 0,
		Server:      ts,
		Stats:       stats,
	})
	waitListening(t, root, listenWait)

	conn := dialProxy(t, port)
	_, err := conn.Write([]byte("hello"))
	require.NoError(t, err)
	buf := make([]byte, 5)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(buf))

	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf)
	assert.Equal(t, os.Getpid(), pf.Pid)
	assert.Equal(t, port, pf.Port)

	require.NoError(t, conn.Close())

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.ListenAndServeCalls)
	assert.Equal(t, int64(1), s.BackendStartCalls)
	assert.Equal(t, int64(1), s.BackendStopCalls)
	assert.Equal(t, int64(1), s.AcceptCalls)
	assert.Equal(t, int64(1), s.BackendDialAttempts)
	assert.Equal(t, int64(1), s.BackendDialSuccess)
	assert.Equal(t, int64(0), s.BackendDialErrors)
	assert.Equal(t, int64(1), s.HandledConns)
	assert.Equal(t, int64(5), s.BytesClientToBackend)
	assert.Equal(t, int64(5), s.BytesBackendToClient)

	bs := ts.Snapshot()
	assert.Equal(t, int64(1), bs.StartCalls)
	// readiness Dial + client Dial both go through the backend
	assert.Equal(t, int64(2), bs.DialCalls)
	assert.Equal(t, int64(2), bs.AcceptedConns)
	assert.Equal(t, int64(5), bs.BytesIn)
	assert.Equal(t, int64(5), bs.BytesOut)
	assert.Equal(t, int64(1), bs.StopCalls)

	assertNoPidFile(t, root)
}

func TestProxy_PortZeroPublishesActualDialablePort(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	ts := server.New()
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root,
		Port:    0,
		Server:  ts,
	})
	waitListening(t, root, listenWait)

	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf)
	require.NotZero(t, pf.Port, "pidfile must publish the kernel-assigned port")

	conn := dialProxy(t, pf.Port)
	_, err = conn.Write([]byte("port-zero"))
	require.NoError(t, err)
	got := make([]byte, len("port-zero"))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	assert.Equal(t, "port-zero", string(got))
	require.NoError(t, conn.Close())

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
	assertNoPidFile(t, root)
}

func TestProxy_PidFile_WrittenAndRemoved(t *testing.T) {
	t.Parallel()

	ts := server.New()
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts,
	})
	waitListening(t, root, listenWait)

	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf)
	assert.Equal(t, os.Getpid(), pf.Pid)
	assert.Equal(t, port, pf.Port)

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	assertNoPidFile(t, root)
}

func TestProxy_PublishesVerifiableIdentity(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	ts := server.New()
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root,
		Port:    freeTCPPort(t),
		Server:  ts,
	})
	waitListening(t, root, listenWait)

	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf)
	require.NoError(t, pf.ValidateV2(pidfile.KindProxy))
	match, err := procid.Verify(pf.Pid, procid.Token(pf.Birth))
	require.NoError(t, err)
	assert.True(t, match)

	secret, err := identity.ReadSecret(root)
	require.NoError(t, err)
	got, err := identity.Identify("127.0.0.1", pf.ControlPort, secret, ioTimeout)
	require.NoError(t, err)
	rootID, err := identity.RootID(root)
	require.NoError(t, err)
	assert.Equal(t, pidfile.SchemaV2, got.Schema)
	assert.Equal(t, pidfile.KindProxy, got.Role)
	assert.Equal(t, pf.Pid, got.PID)
	assert.Equal(t, pf.Birth, got.Birth)
	assert.Equal(t, pf.Port, got.DataPort)
	assert.Equal(t, pf.RootID, got.RootID)
	assert.Equal(t, rootID, got.RootID)
	assert.Equal(t, pf.ControlPort, got.ControlPort)
	assert.Equal(t, int64(1), ts.Snapshot().IDCalls, "pidfile and control reply must share one captured upstream ID")

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
	_, err = net.DialTimeout("tcp", proxyAddr(pf.ControlPort), ioTimeout)
	assert.Error(t, err)
}

func TestProxy_ExplicitPortInUseFailsWithoutRepick(t *testing.T) {
	t.Parallel()

	hold, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer hold.Close()
	port := hold.Addr().(*net.TCPAddr).Port

	ts := server.New()
	stats := &proxy.Stats{}
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	err = h.waitErr(t, shutdownWait)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listen on")
	assert.Contains(t, err.Error(), strconv.Itoa(port))

	s := stats.Snapshot()
	assert.Equal(t, int64(0), s.ListenAndServeCalls)
	assert.Equal(t, int64(0), s.BackendStartCalls)
	assert.Equal(t, int64(0), ts.Snapshot().StartCalls)

	assertNoPidFile(t, root)
}

func TestProxy_BackendStartError(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.StartErr = errors.New("boom")
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	err := h.waitErr(t, shutdownWait)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start database server")
	assert.Contains(t, err.Error(), "boom")

	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.ListenAndServeCalls)
	assert.Equal(t, int64(1), s.BackendStartCalls)
	assert.Equal(t, int64(0), s.BackendStopCalls)

	assertNoPidFile(t, root)
}

func TestProxy_BackendNotReady_CtxCancel(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.DialErr = errors.New("not ready")
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	// The pidfile is written only after readiness succeeds, but DialErr
	// keeps readiness failing — so waitListening would hang. Wait until
	// the proxy is in the readiness loop (>=1 Dial attempt observed).
	require.Eventually(t, func() bool {
		return ts.Snapshot().DialCalls >= 1
	}, listenWait, 10*time.Millisecond)
	h.Cancel()
	err := h.waitErr(t, shutdownWait)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database server not ready")

	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.ListenAndServeCalls)
	assert.Equal(t, int64(1), s.BackendStartCalls)
	assert.Equal(t, int64(1), s.BackendStopCalls)

	bs := ts.Snapshot()
	assert.Equal(t, int64(1), bs.StartCalls)
	assert.GreaterOrEqual(t, bs.DialCalls, int64(1))
	assert.Equal(t, int64(1), bs.StopCalls)

	assertNoPidFile(t, root)
}

func TestProxy_BackendDialError(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	// Wait for readiness Dial to succeed, then flip DialErr so subsequent
	// proxied connections fail.
	waitListening(t, root, listenWait)
	ts.SetDialErr(errors.New("refused"))

	for i := 0; i < 2; i++ {
		c := dialProxy(t, port)
		// Proxy accepts then closes us out after the dial error.
		_, err := c.Read(make([]byte, 1))
		assert.Error(t, err, "iteration %d: expected EOF/error from proxy", i)
		require.NoError(t, c.Close())
	}

	require.Eventually(t, func() bool {
		s := stats.Snapshot()
		return s.AcceptCalls >= 2 &&
			s.BackendDialAttempts >= 2 &&
			s.BackendDialErrors >= 2
	}, ioTimeout, 10*time.Millisecond, "stats did not reach 2 dial errors")

	s := stats.Snapshot()
	assert.Equal(t, int64(2), s.AcceptCalls)
	assert.Equal(t, int64(2), s.BackendDialAttempts)
	assert.Equal(t, int64(2), s.BackendDialErrors)
	assert.Equal(t, int64(0), s.BackendDialSuccess)
	assert.Equal(t, int64(0), s.HandledConns)

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
	assertNoPidFile(t, root)
}

func TestProxy_BackendDialFailureHasStableDiagnosticAndNoFallbackFiles(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	before, err := os.ReadDir(root)
	require.NoError(t, err)
	ts.SetDialErr(errors.New("upstream unavailable"))
	c := dialProxy(t, port)
	_, err = c.Read(make([]byte, 1))
	assert.Error(t, err)
	require.NoError(t, c.Close())
	require.Eventually(t, func() bool {
		return stats.Snapshot().BackendDialErrors >= 1
	}, ioTimeout, 10*time.Millisecond)

	logData, err := os.ReadFile(filepath.Join(root, proxy.LogFileName))
	require.NoError(t, err)
	assert.Contains(t, string(logData), "backend dial error:")
	assert.NotContains(t, string(logData), "fallback")
	after, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Equal(t, dirEntryNames(before), dirEntryNames(after), "dial failure must not create fallback files")
	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	assert.NotNil(t, pf, "proxy remains alive after one upstream dial failure")

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
	assertNoPidFile(t, root)
}

func dirEntryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestProxy_IdleTimeout_Fires(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: 2 * time.Second,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	// No client traffic — proxy should self-terminate on idle.
	require.NoError(t, h.waitErr(t, 6*time.Second))

	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.IdleTimeouts)
	assert.Equal(t, int64(1), s.BackendStopCalls)
	assert.Equal(t, int64(1), ts.Snapshot().StopCalls)

	assertNoPidFile(t, root)
}

func TestProxy_IdleTimeout_BlockedByActiveConn(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.Handler = server.DiscardHandler
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: 2 * time.Second,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	conn := dialProxy(t, port)
	defer conn.Close()

	// Wait past two full idle windows to confirm activeConns gates the watcher.
	time.Sleep(4 * time.Second)
	assert.Equal(t, int64(0), stats.Snapshot().IdleTimeouts)

	// Tear down cleanly.
	require.NoError(t, conn.Close())
	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	assertNoPidFile(t, root)
}

func TestProxy_IdleTimeout_Never(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: proxy.IdleTimeoutNever,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	// No client traffic and no timeout — proxy must stay up.
	time.Sleep(3 * time.Second)
	assert.Equal(t, int64(0), stats.Snapshot().IdleTimeouts)
	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf, "proxy should still be running")
	_ = dialProxy(t, port).Close()

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	assertNoPidFile(t, root)
}

// requireStaysUpFor fails the test if the proxy exited before d had passed
// since from. It judges by the time the proxy exited and not by the case the
// select takes: a goroutine that runs late finds both cases ready, and the
// runtime then picks one at random, whether the proxy expired on time or
// early.
func requireStaysUpFor(t *testing.T, h *proxyHandle, stats *proxy.Stats, from time.Time, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(time.Until(from.Add(d)))
	defer timer.Stop()
	select {
	case <-h.exited:
	case <-timer.C:
		select {
		case <-h.exited:
		default:
			return
		}
	}
	if up := h.exitedAt.Sub(from); up < d {
		t.Fatalf("proxy exited %s after the last activity, before its %s idle timeout (idle timeouts=%d)",
			up.Truncate(time.Millisecond), d, stats.Snapshot().IdleTimeouts)
	}
}

// #7191: a steady stream of authenticated short-lived connections, each
// opened and closed between two watcher ticks, is activity. The proxy must
// not expire while it lasts, and must still expire once it stops.
func TestProxy_IdleTimeout_BlockedByShortLivedConns(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.Handler = server.DiscardHandler
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	const idle = 2 * time.Second
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: idle,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	// Dial and close every 200ms for 5s (> 2*idle): never an idle-long gap
	// without a connection, and no connection is open across a tick for long.
	var lastClose time.Time
	dials := 0
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-h.exited:
			t.Fatalf("proxy exited under short-lived connection traffic after %d dials (idle timeouts=%d)",
				dials, stats.Snapshot().IdleTimeouts)
		default:
		}
		conn := dialProxy(t, port)
		_, err := conn.Write([]byte("x"))
		require.NoError(t, err)
		lastClose = time.Now()
		require.NoError(t, conn.Close())
		dials++
		time.Sleep(200 * time.Millisecond)
	}
	assert.Equal(t, int64(0), stats.Snapshot().IdleTimeouts)
	pf, err := pidfile.Read(root, proxy.PIDFileName)
	require.NoError(t, err)
	require.NotNil(t, pf, "proxy.pid must stay published under traffic")

	// Traffic stopped: the proxy stays up a full timeout after the last
	// connection, then expires on its own, exactly once.
	requireStaysUpFor(t, h, stats, lastClose, idle)
	require.NoError(t, h.waitErr(t, 3*idle))
	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.IdleTimeouts)
	assert.Equal(t, int64(1), s.BackendStopCalls)
	assertNoPidFile(t, root)
}

// #7191: the end of an authenticated connection is activity too. A
// connection held open longer than the timeout must not leave the proxy to
// expire on the next tick after it closes.
func TestProxy_IdleTimeout_RestartsWhenLongConnCloses(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.Handler = server.DiscardHandler
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	const idle = 2 * time.Second
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: idle,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	conn := dialProxy(t, port)
	require.NoError(t, conn.SetDeadline(time.Time{}))
	select {
	case <-h.exited:
		t.Fatalf("proxy exited while a connection was held (idle timeouts=%d)", stats.Snapshot().IdleTimeouts)
	case <-time.After(idle + idle/2):
	}

	// The handler finishes after the client closes, so measuring from here
	// is conservative.
	closed := time.Now()
	require.NoError(t, conn.Close())
	requireStaysUpFor(t, h, stats, closed, idle)

	require.NoError(t, h.waitErr(t, 3*idle))
	s := stats.Snapshot()
	assert.Equal(t, int64(1), s.IdleTimeouts)
	assert.Equal(t, int64(1), s.BackendStopCalls)
	assertNoPidFile(t, root)
}

// #7191: only authenticated connections are activity. A stream of
// connections that never complete the BDPROXY1 exchange must neither hold
// idle exit off nor reach the backend.
func TestProxy_IdleTimeout_IgnoresUnauthenticatedConns(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	const idle = 2 * time.Second
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: idle,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	deadline := time.Now().Add(3 * idle)
dialing:
	for time.Now().Before(deadline) {
		select {
		case <-h.exited:
			break dialing
		default:
		}
		c, err := net.DialTimeout("tcp", proxyAddr(port), ioTimeout)
		if err != nil {
			// The proxy removes proxy.pid before it closes the listener, so
			// a refused dial is only acceptable once it is shutting down.
			assertNoPidFile(t, root)
			break
		}
		require.NoError(t, c.Close())
		time.Sleep(200 * time.Millisecond)
	}

	require.NoError(t, h.waitErr(t, max(time.Until(deadline), 0)+time.Second))
	s := stats.Snapshot()
	assert.Positive(t, s.AcceptCalls)
	assert.Equal(t, int64(1), s.IdleTimeouts)
	assert.Equal(t, int64(0), s.BackendDialAttempts)
	// The readiness dial is the only backend session the proxy ever makes.
	assert.Equal(t, int64(1), ts.Snapshot().AcceptedConns)
	assertNoPidFile(t, root)
}

func TestProxy_ConcurrentConnections(t *testing.T) {
	t.Parallel()

	ts := server.New() // default echo handler
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	const N = 5
	const payloadLen = 4

	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := dialProxy(t, port)
			defer c.Close()

			payload := []byte(fmt.Sprintf("p%03d", i))
			if _, err := c.Write(payload); err != nil {
				errs <- fmt.Errorf("write: %w", err)
				return
			}
			buf := make([]byte, payloadLen)
			if _, err := io.ReadFull(c, buf); err != nil {
				errs <- fmt.Errorf("read: %w", err)
				return
			}
			if !bytes.Equal(payload, buf) {
				errs <- fmt.Errorf("echo mismatch: got %q want %q", buf, payload)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	require.Eventually(t, func() bool {
		s := stats.Snapshot()
		return s.HandledConns == N &&
			s.BytesClientToBackend == int64(N*payloadLen) &&
			s.BytesBackendToClient == int64(N*payloadLen)
	}, ioTimeout, 10*time.Millisecond, "stats did not converge for N=%d clients", N)

	s := stats.Snapshot()
	assert.Equal(t, int64(N), s.AcceptCalls)
	assert.Equal(t, int64(N), s.BackendDialSuccess)
	assert.Equal(t, int64(0), s.BackendDialErrors)
	assert.Equal(t, int64(N), s.HandledConns)
	assert.Equal(t, int64(N*payloadLen), s.BytesClientToBackend)
	assert.Equal(t, int64(N*payloadLen), s.BytesBackendToClient)

	// readiness Dial counts as one extra AcceptedConn against the backend
	assert.Equal(t, int64(N+1), ts.Snapshot().AcceptedConns)

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
}

func TestProxy_BidirectionalCopy_AsymmetricBytes(t *testing.T) {
	t.Parallel()

	ts := server.New()
	const clientMsgLen = 3
	payload := []byte("backend-says-hi") // 15 bytes
	// Read the client's send first so direction-1's Write completes before
	// the backend side closes; then write the asymmetric payload back.
	ts.Handler = func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, clientMsgLen)
		_, _ = io.ReadFull(c, buf)
		_, _ = c.Write(payload)
	}

	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	conn := dialProxy(t, port)
	_, err := conn.Write([]byte("abc"))
	require.NoError(t, err)
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
	require.NoError(t, conn.Close())

	require.Eventually(t, func() bool {
		s := stats.Snapshot()
		return s.HandledConns == 1 &&
			s.BytesClientToBackend == clientMsgLen &&
			s.BytesBackendToClient == int64(len(payload))
	}, ioTimeout, 10*time.Millisecond, "asymmetric byte counters did not converge")

	bs := ts.Snapshot()
	assert.Equal(t, int64(clientMsgLen), bs.BytesIn)
	assert.Equal(t, int64(len(payload)), bs.BytesOut)

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
}

func TestProxy_Cancel_DrainsInFlightConn(t *testing.T) {
	t.Parallel()

	ts := server.New()
	ts.Handler = server.DiscardHandler // backend reads, never writes
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port, Server: ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	conn := dialProxy(t, port)
	defer conn.Close()
	_, err := conn.Write([]byte("x"))
	require.NoError(t, err)

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	// Proxy tore down our conn during shutdown.
	_, err = conn.Read(make([]byte, 1))
	assert.Error(t, err)

	assert.Equal(t, int64(1), stats.Snapshot().BackendStopCalls)
	assert.Equal(t, int64(1), ts.Snapshot().StopCalls)

	assertNoPidFile(t, root)
}

// TestProxy_ConcurrentInstantiation_OnlyOneWinsLock launches N proxy servers
// in parallel against the same rootdir. Exactly one wins the proxy.lock
// flock race, runs to completion, and accounts for a full ListenAndServe /
// BackendStart / BackendStop lifecycle. The losers return ErrLockHeld before
// reaching any side-effecting step.
//
// This documents the proxy package's contract: ListenAndServe serializes
// instantiation per-rootDir via proxy.lock. Same-rootDir contention always
// produces ErrLockHeld for losers — independent of whether they would have
// raced on Listen, pidfile, or backend start.
func TestProxy_ConcurrentInstantiation_OnlyOneWinsLock(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	port := freeTCPPort(t)

	const N = 5
	const settle = 500 * time.Millisecond

	type result struct {
		err   error
		stats *proxy.Stats
	}

	barrier := make(chan struct{})
	results := make(chan result, N)

	for i := 0; i < N; i++ {
		go func() {
			ts := server.New()
			stats := &proxy.Stats{}
			p := proxy.NewProxyServer(proxy.ProxyOpts{
				RootDir: root, Port: port,
				Server: ts, Stats: stats,
			})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			<-barrier
			go func() { done <- p.ListenAndServe(ctx) }()

			// After settle: losers have already returned (lock probe fails in
			// microseconds); the winner is blocked in the accept loop. Cancel
			// everyone uniformly and collect their final return value.
			time.Sleep(settle)
			cancel()
			results <- result{err: <-done, stats: stats}
		}()
	}

	close(barrier)

	var lockHeld, winners int
	for i := 0; i < N; i++ {
		r := <-results
		if r.err != nil {
			require.ErrorIs(t, r.err, proxy.ErrLockHeld)
			lockHeld++
			s := r.stats.Snapshot()
			// Lock acquisition fires before any IncListenAndServe / IncBackendStart.
			assert.Equal(t, int64(0), s.ListenAndServeCalls)
			assert.Equal(t, int64(0), s.BackendStartCalls)
			assert.Equal(t, int64(0), s.BackendStopCalls)
		} else {
			winners++
			s := r.stats.Snapshot()
			assert.Equal(t, int64(1), s.ListenAndServeCalls)
			assert.Equal(t, int64(1), s.BackendStartCalls)
			assert.Equal(t, int64(1), s.BackendStopCalls)
		}
	}

	assert.Equal(t, 1, winners, "expected exactly 1 lock winner")
	assert.Equal(t, N-1, lockHeld)

	// Winner's pidfile was cleaned up by its deferred Remove.
	assertNoPidFile(t, root)
}

func TestProxy_LockHeld_ReturnsSentinel(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	port := freeTCPPort(t)

	held, err := util.TryLock(filepath.Join(root, proxy.LockFileName))
	require.NoError(t, err)
	defer held.Unlock()

	ts := server.New()
	stats := &proxy.Stats{}
	p := proxy.NewProxyServer(proxy.ProxyOpts{
		RootDir: root, Port: port,
		Server: ts, Stats: stats,
	})
	err = p.ListenAndServe(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, proxy.ErrLockHeld)

	s := stats.Snapshot()
	assert.Equal(t, int64(0), s.ListenAndServeCalls)
	assert.Equal(t, int64(0), s.BackendStartCalls)
	assert.Equal(t, int64(0), s.BackendStopCalls)
	assert.Equal(t, int64(0), ts.Snapshot().StartCalls)

	assertNoPidFile(t, root)
}

// TraceConnections (what db-proxy-child sets under BD_DEBUG) adds the
// per-connection lines to the lifecycle lines.
func TestProxy_TraceLog_ConnectionEventsWhenTracing(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	const idle = 2 * time.Second
	const tickSlack = 1200 * time.Millisecond
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: idle,
		Server:      ts, Stats: stats,
		TraceConnections: true,
	})
	waitListening(t, root, listenWait)

	time.Sleep(tickSlack)

	conn := dialProxy(t, port)
	_, err := conn.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))

	time.Sleep(tickSlack)

	require.NoError(t, conn.Close())

	require.NoError(t, h.waitErr(t, 3*idle))

	body, err := os.ReadFile(filepath.Join(root, proxy.LogFileName))
	require.NoError(t, err)
	text := string(body)

	for _, want := range []string{
		"acceptLoop start",
		"acceptLoop accepted",
		"idleWatcher start",
		"idleWatcher armed",
		"idleWatcher cleared",
		"idleWatcher expired",
		"handleConn(",
		"backend dial ok",
		"client→backend done",
		"backend→client done",
		"acceptLoop exit",
	} {
		assert.Contains(t, text, want, "log missing %q", want)
	}
}

// bd-pdwxc6 / #7527: by default proxy.log gets lifecycle lines only. The
// per-connection lines are written once per client connection, and every bd
// command opens connections through the proxy, so they grew proxy.log without
// bound. A backend dial failure still logs by default; see
// TestProxy_BackendDialFailureHasStableDiagnosticAndNoFallbackFiles.
func TestProxy_TraceLog_NoPerConnectionLinesByDefault(t *testing.T) {
	t.Parallel()

	ts := server.New()
	stats := &proxy.Stats{}
	port := freeTCPPort(t)
	root := t.TempDir()

	const idle = 2 * time.Second
	const tickSlack = 1200 * time.Millisecond
	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: port,
		IdleTimeout: idle,
		Server:      ts, Stats: stats,
	})
	waitListening(t, root, listenWait)

	time.Sleep(tickSlack)

	conn := dialProxy(t, port)
	_, err := conn.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))

	time.Sleep(tickSlack)

	require.NoError(t, conn.Close())

	require.NoError(t, h.waitErr(t, 3*idle))

	body, err := os.ReadFile(filepath.Join(root, proxy.LogFileName))
	require.NoError(t, err)
	text := string(body)

	for _, want := range []string{
		"acceptLoop start",
		"idleWatcher start",
		"idleWatcher armed",
		"idleWatcher cleared",
		"idleWatcher expired",
		"acceptLoop exit",
	} {
		assert.Contains(t, text, want, "log missing %q", want)
	}
	for _, unwanted := range []string{
		"acceptLoop accepted",
		"handleConn(",
		"backend dial ok",
		"client→backend done",
		"backend→client done",
	} {
		assert.NotContains(t, text, unwanted, "default proxy.log has per-connection line %q", unwanted)
	}
}

// bd-pdwxc6 / #7527: ListenAndServe rotates an oversized proxy.log to
// proxy.log.1 (overwriting an older .1) before opening it, so new lines go to
// a fresh primary.
func TestProxy_RotatesOversizedProxyLog(t *testing.T) {
	t.Setenv(doltserver.EnvMaxLogBytes, "1024")
	root := t.TempDir()
	logPath := filepath.Join(root, proxy.LogFileName)
	old := strings.Repeat("x", 4096) + "old-proxy-marker\n"
	require.NoError(t, os.WriteFile(logPath, []byte(old), 0o600))
	require.NoError(t, os.WriteFile(logPath+".1", []byte("older generation\n"), 0o600))

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: freeTCPPort(t),
		IdleTimeout: proxy.IdleTimeoutNever,
		Server:      server.New(), Stats: &proxy.Stats{},
	})
	waitListening(t, root, listenWait)
	waitForLogLine(t, logPath, "acceptLoop start")
	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))

	rotated, err := os.ReadFile(logPath + ".1")
	require.NoError(t, err)
	assert.Equal(t, old, string(rotated))
	body, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "old-proxy-marker")
	assert.Contains(t, string(body), "acceptLoop start")
}

// bd-pdwxc6 / #7527 (AC-4): a proxy.log at the ceiling is left in place, and
// a rotation whose rename fails does not stop the proxy from serving.
func TestProxy_ServesWhenProxyLogNotRotated(t *testing.T) {
	t.Setenv(doltserver.EnvMaxLogBytes, "1024")
	for _, tc := range []struct {
		name   string
		size   int
		failMv bool
	}{
		{name: "at threshold", size: 1024},
		{name: "rename fails", size: 4096, failMv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			logPath := filepath.Join(root, proxy.LogFileName)
			old := strings.Repeat("x", tc.size-len("old-proxy-marker\n")) + "old-proxy-marker\n"
			require.NoError(t, os.WriteFile(logPath, []byte(old), 0o600))
			if tc.failMv {
				// A non-empty directory at the .1 slot makes the rename fail.
				require.NoError(t, os.MkdirAll(filepath.Join(logPath+".1", "keep"), 0o700))
			}

			port := freeTCPPort(t)
			h := runProxy(t, proxy.ProxyOpts{
				RootDir: root, Port: port,
				IdleTimeout: proxy.IdleTimeoutNever,
				Server:      server.New(), Stats: &proxy.Stats{},
			})
			waitListening(t, root, listenWait)

			conn := dialProxy(t, port)
			_, err := conn.Write([]byte("ping"))
			require.NoError(t, err)
			buf := make([]byte, 4)
			_, err = io.ReadFull(conn, buf)
			require.NoError(t, err)
			require.Equal(t, "ping", string(buf))
			require.NoError(t, conn.Close())
			waitForLogLine(t, logPath, "acceptLoop start")
			h.Cancel()
			require.NoError(t, h.waitErr(t, shutdownWait))

			body, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(string(body), old), "proxy.log must keep its old contents and be appended to")
			if !tc.failMv {
				assert.NoFileExists(t, logPath+".1")
			}
		})
	}
}

func waitForLogLine(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(listenWait)
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never contained %q", path, want)
}

// ga-t18xx8.11 / follow-up to #7527: a proxy can run for weeks, so the
// startup rotation alone does not bound its logs. While it runs, the proxy
// copy-truncates proxy.log and the server log it owns (ServerLogPath) once
// either passes BEADS_DOLT_LOG_MAX_BYTES. The writers hold those files open
// with O_APPEND (dolt's output, the proxy child's stdout, the proxy logger),
// so the primary must be emptied in place: a writer opened before the
// rotation keeps writing to the primary, from its start.
func TestProxy_BoundsLogsWhileRunning(t *testing.T) {
	t.Setenv(doltserver.EnvMaxLogBytes, "1024")
	root := t.TempDir()
	proxyLog := filepath.Join(root, proxy.LogFileName)
	serverLog := filepath.Join(root, "server.log")

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: freeTCPPort(t),
		IdleTimeout:          proxy.IdleTimeoutNever,
		Server:               server.New(),
		Stats:                &proxy.Stats{},
		ServerLogPath:        serverLog,
		LogSizeCheckInterval: 20 * time.Millisecond,
	})
	waitListening(t, root, listenWait)
	waitForLogLine(t, proxyLog, "acceptLoop start")

	// Stand-ins for the long-lived writers: dolt's output and the proxy
	// logger both append to their file through a descriptor opened once.
	serverW, err := os.OpenFile(serverLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverW.Close() })
	proxyW, err := os.OpenFile(proxyLog, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxyW.Close() })

	oldServer := strings.Repeat("s", 4096) + "old-server-marker\n"
	oldProxy := strings.Repeat("p", 4096) + "old-proxy-marker\n"
	_, err = serverW.WriteString(oldServer)
	require.NoError(t, err)
	_, err = proxyW.WriteString(oldProxy)
	require.NoError(t, err)

	waitForRotation(t, serverLog, "old-server-marker")
	waitForRotation(t, proxyLog, "old-proxy-marker")

	_, err = serverW.WriteString("new-server-line\n")
	require.NoError(t, err)
	body, err := os.ReadFile(serverLog)
	require.NoError(t, err)
	assert.Equal(t, "new-server-line\n", string(body), "an open O_APPEND writer must keep writing to the emptied primary")
	rotated, err := os.ReadFile(serverLog + ".1")
	require.NoError(t, err)
	assert.Equal(t, oldServer, string(rotated))

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
}

// A server log the proxy was not given (an operator's log path, which
// db-proxy-child does not pass on) is never rotated while the proxy runs.
func TestProxy_LeavesUnownedServerLogWhileRunning(t *testing.T) {
	t.Setenv(doltserver.EnvMaxLogBytes, "1024")
	root := t.TempDir()
	proxyLog := filepath.Join(root, proxy.LogFileName)
	operatorLog := filepath.Join(t.TempDir(), "operator.log")
	old := strings.Repeat("o", 4096) + "\n"
	require.NoError(t, os.WriteFile(operatorLog, []byte(old), 0o600))

	h := runProxy(t, proxy.ProxyOpts{
		RootDir: root, Port: freeTCPPort(t),
		IdleTimeout:          proxy.IdleTimeoutNever,
		Server:               server.New(),
		Stats:                &proxy.Stats{},
		LogSizeCheckInterval: 20 * time.Millisecond,
	})
	waitListening(t, root, listenWait)
	waitForLogLine(t, proxyLog, "acceptLoop start")

	// Drive one proxy.log rotation so the watcher has provably ticked.
	proxyW, err := os.OpenFile(proxyLog, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = proxyW.WriteString(strings.Repeat("p", 4096) + "old-proxy-marker\n")
	require.NoError(t, err)
	require.NoError(t, proxyW.Close())
	waitForRotation(t, proxyLog, "old-proxy-marker")

	h.Cancel()
	require.NoError(t, h.waitErr(t, shutdownWait))
	body, err := os.ReadFile(operatorLog)
	require.NoError(t, err)
	assert.Equal(t, old, string(body))
	assert.NoFileExists(t, operatorLog+".1")
}

// waitForRotation waits until path's .1 generation holds marker and path
// itself no longer does.
func waitForRotation(t *testing.T, path, marker string) {
	t.Helper()
	deadline := time.Now().Add(listenWait)
	for time.Now().Before(deadline) {
		rotated, rerr := os.ReadFile(path + ".1")
		body, berr := os.ReadFile(path)
		if rerr == nil && berr == nil && strings.Contains(string(rotated), marker) && !strings.Contains(string(body), marker) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not rotated to %s.1 while the proxy ran", path, path)
}
