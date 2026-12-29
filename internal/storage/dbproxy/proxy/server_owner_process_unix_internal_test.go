//go:build linux || darwin

package proxy

import (
	"os/exec"
	"testing"

	"github.com/steveyegge/beads/internal/procid"
	"github.com/stretchr/testify/require"
)

// TestIdleWatcherReleasesWhenARealOwnerIsKilled runs the owner hold against a
// real process and the real identity check (procid.Verify): the proxy holds
// while the owner runs, and idles out once the owner is SIGKILLed, which no
// signal handler can intercept (gastownhall/beads#8985).
func TestIdleWatcherReleasesWhenARealOwnerIsKilled(t *testing.T) {
	ownerCmd := exec.Command("sleep", "60")
	require.NoError(t, ownerCmd.Start())
	t.Cleanup(func() {
		_ = ownerCmd.Process.Kill()
		_ = ownerCmd.Wait()
	})
	birth, err := procid.Capture(ownerCmd.Process.Pid)
	require.NoError(t, err)

	p, logs := heldProxy(t, ownerTestIdle, ProxyOwner{PID: ownerCmd.Process.Pid, Birth: string(birth)})
	done := watch(t, p)
	requireRunsFor(t, done, 3*ownerTestIdle, "the owner process is running")

	require.NoError(t, ownerCmd.Process.Kill())
	_ = ownerCmd.Wait()
	requireIdlesOutWithin(t, done, 4*ownerTestIdle)
	require.Contains(t, logs.String(), "is gone; idle timeout 1s applies")
}
