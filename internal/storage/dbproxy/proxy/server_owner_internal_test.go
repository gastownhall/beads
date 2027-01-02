package proxy

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/stretchr/testify/require"
)

// The owner hold (ProxyOpts.Owner, gastownhall/beads#8985) keeps a proxy up
// for the process that spawned it, whatever its idleness, and lets the usual
// idle timeout apply once that process is gone. These tests drive idleWatcher
// directly with a fake owner identity check; the timeout is one second, so the
// watcher ticks once a second (idleWatcherMinInterval).

const ownerTestIdle = time.Second

// lockedBuffer is a bytes.Buffer safe to read while idleWatcher writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// heldProxy is a proxyServer whose root publishes it, as ListenAndServe leaves
// one before idleWatcher starts.
func heldProxy(t *testing.T, idle time.Duration, owner ProxyOwner) (*proxyServer, *lockedBuffer) {
	t.Helper()
	root := t.TempDir()
	p := NewProxyServer(ProxyOpts{RootDir: root, IdleTimeout: idle, Owner: owner})
	logs := &lockedBuffer{}
	p.logger = log.New(logs, "", 0)
	p.selfPID, p.selfBirth = os.Getpid(), "self-birth"
	require.NoError(t, pidfile.Write(root, PIDFileName, pidfile.PidFile{Pid: p.selfPID, Birth: p.selfBirth}))
	return p, logs
}

// fakeOwnerCheck replaces the owner identity check for the test and counts its
// calls. check is consulted on every call, so a test can change the answer.
func fakeOwnerCheck(t *testing.T, check func(pid int, tok procid.Token) (bool, error)) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	previous := verifyProcessIdentity
	verifyProcessIdentity = func(pid int, tok procid.Token) (bool, error) {
		calls.Add(1)
		return check(pid, tok)
	}
	t.Cleanup(func() { verifyProcessIdentity = previous })
	return &calls
}

// watch runs idleWatcher until it returns or the test ends. done carries its
// result; the cleanup waits on finished, since a test may already have
// received from done.
func watch(t *testing.T, p *proxyServer) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		done <- p.idleWatcher(ctx)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	return done
}

func requireRunsFor(t *testing.T, done <-chan error, d time.Duration, why string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("idleWatcher returned %v before %s: %s", err, d, why)
	case <-time.After(d):
	}
}

func requireIdlesOutWithin(t *testing.T, done <-chan error, d time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		require.ErrorIs(t, err, errIdleTimeout)
	case <-time.After(d):
		t.Fatalf("idleWatcher did not idle out within %s", d)
	}
}

func TestIdleWatcherHoldsForALiveOwnerThenIdlesOut(t *testing.T) {
	var alive atomic.Bool
	alive.Store(true)
	owner := ProxyOwner{PID: 4242, Birth: "owner-birth"}
	calls := fakeOwnerCheck(t, func(pid int, tok procid.Token) (bool, error) {
		if pid != owner.PID || tok != procid.Token(owner.Birth) {
			t.Errorf("owner check for pid %d token %q, want pid %d token %q", pid, tok, owner.PID, owner.Birth)
		}
		return alive.Load(), nil
	})
	p, logs := heldProxy(t, ownerTestIdle, owner)
	done := watch(t, p)

	// Several timeouts with no connection at all: an unheld proxy would have
	// exited after the first.
	requireRunsFor(t, done, 4*ownerTestIdle, "the owner is alive")
	require.Positive(t, calls.Load(), "the owner was never checked")

	alive.Store(false)
	requireIdlesOutWithin(t, done, 4*ownerTestIdle)
	require.Contains(t, logs.String(), "owner pid 4242 is gone; idle timeout 1s applies")
}

// A gone owner releases the hold for good: a recycled PID that verifies again
// later cannot bring it back.
func TestIdleWatcherOwnerReleaseIsFinal(t *testing.T) {
	var answers atomic.Int64
	calls := fakeOwnerCheck(t, func(int, procid.Token) (bool, error) {
		return answers.Add(1) > 1, nil // gone once, then "alive" again
	})
	p, _ := heldProxy(t, ownerTestIdle, ProxyOwner{PID: 4242, Birth: "owner-birth"})
	requireIdlesOutWithin(t, watch(t, p), 4*ownerTestIdle)
	require.EqualValues(t, 1, calls.Load(), "the owner was checked again after it was gone")
}

// An owner check that fails for any reason other than the owner being gone
// keeps the hold: exiting early under a live owner would cost it its proxy.
// That is how a platform whose check cannot answer degrades (Windows access
// denied, an unreadable boot ID): to the never-idle behavior it replaces.
func TestIdleWatcherOwnerCheckErrorKeepsHolding(t *testing.T) {
	fakeOwnerCheck(t, func(int, procid.Token) (bool, error) {
		return false, errors.New("access denied")
	})
	p, logs := heldProxy(t, ownerTestIdle, ProxyOwner{PID: 4242, Birth: "owner-birth"})
	requireRunsFor(t, watch(t, p), 4*ownerTestIdle, "the owner check failed without saying the owner is gone")
	require.Equal(t, 1, strings.Count(logs.String(), "cannot verify owner pid 4242 (access denied); still holding"),
		"the failed check should be logged once:\n%s", logs.String())
}

// The quarantine path: an opener that cannot verify a recorded proxy
// quarantines its record and publishes a fresh proxy, while the old process
// keeps running (quarantineForSpawn). No client can find the old proxy after
// that, so its owner no longer holds it and it idles out like any other.
func TestIdleWatcherReleasesAProxyItsRootNoLongerPublishes(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, root string){
		"record replaced by another proxy": func(t *testing.T, root string) {
			require.NoError(t, pidfile.Write(root, PIDFileName, pidfile.PidFile{Pid: os.Getpid() + 1, Birth: "fresh-proxy"}))
		},
		"record quarantined and not yet replaced": func(t *testing.T, root string) {
			_, err := quarantineRecord(root, PIDFileName, time.Now())
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeOwnerCheck(t, func(int, procid.Token) (bool, error) { return true, nil })
			p, logs := heldProxy(t, ownerTestIdle, ProxyOwner{PID: 4242, Birth: "owner-birth"})
			done := watch(t, p)
			requireRunsFor(t, done, 2*ownerTestIdle, "the root still publishes this proxy and its owner is alive")

			replace(t, p.rootDir)
			requireIdlesOutWithin(t, done, 4*ownerTestIdle)
			require.Contains(t, logs.String(), "no longer names this proxy; owner pid 4242 no longer holds it")
		})
	}
}

// A record that cannot be read says nothing about which proxy the root
// publishes, so a live owner keeps holding.
func TestIdleWatcherUnreadableRecordKeepsHolding(t *testing.T) {
	fakeOwnerCheck(t, func(int, procid.Token) (bool, error) { return true, nil })
	p, _ := heldProxy(t, ownerTestIdle, ProxyOwner{PID: 4242, Birth: "owner-birth"})
	require.NoError(t, os.WriteFile(pidfile.Path(p.rootDir, PIDFileName), []byte("{not json"), 0o600))
	requireRunsFor(t, watch(t, p), 4*ownerTestIdle, "an unreadable record must not release a live owner's hold")
}

// Without an owner nothing changes: the proxy idles out on its timeout, and no
// owner check runs. This is every proxied workspace's proxy.
func TestIdleWatcherWithoutOwnerIdlesOutAsBefore(t *testing.T) {
	calls := fakeOwnerCheck(t, func(int, procid.Token) (bool, error) { return true, nil })
	p, _ := heldProxy(t, ownerTestIdle, ProxyOwner{})
	requireIdlesOutWithin(t, watch(t, p), 4*ownerTestIdle)
	require.Zero(t, calls.Load(), "an unowned proxy checked an owner")
}

// A never-idle proxy (IdleTimeoutNever) has no idle timeout for the owner to
// suspend: it runs until stopped, as before, and checks nothing.
func TestIdleWatcherNeverIdleIgnoresOwner(t *testing.T) {
	calls := fakeOwnerCheck(t, func(int, procid.Token) (bool, error) { return false, nil })
	p, _ := heldProxy(t, IdleTimeoutNever, ProxyOwner{PID: 4242, Birth: "owner-birth"})
	requireRunsFor(t, watch(t, p), 2*time.Second, "a never-idle proxy must not idle out")
	require.Zero(t, calls.Load(), "a never-idle proxy checked an owner")
}
