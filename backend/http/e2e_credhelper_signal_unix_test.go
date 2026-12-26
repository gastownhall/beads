//go:build unix

package bdhttp_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestE2E_InterruptKillsTheCredentialHelper: Ctrl-C on a bd that is waiting
// on a credential helper kills the helper's whole process group (spec
// Limits table), for a single interrupt of bd connect and for a double
// interrupt of bd auth status --check, whose second signal exits at once.
func TestE2E_InterruptKillsTheCredentialHelper(t *testing.T) {
	bin := buildBD(t)
	for _, tc := range []struct {
		name    string
		args    []string
		signals int
	}{
		{"connect, one SIGINT", []string{"connect", "http://127.0.0.1:1"}, 1},
		{"auth status --check, two SIGINTs", []string{"auth", "status", "http://127.0.0.1:1", "--check"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			calls := t.TempDir()
			credFile := filepath.Join(t.TempDir(), "credentials")
			writeHelperCredentials(t, credFile, "127.0.0.1:1", map[string]string{
				"dir": calls, "sleep_ms": "60000", "grandchild": "1",
			})
			cmd := exec.Command(bin, tc.args...)
			cmd.Dir = ws
			cmd.Env = minimalBDEnv(ws, "BEADS_CREDENTIALS_FILE="+credFile)
			var out strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })

			helper, grandchild := waitForHelper(t, calls)
			t.Cleanup(func() {
				for _, pid := range []int{helper, grandchild} {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			start := time.Now()
			for i := 0; i < tc.signals; i++ {
				if i > 0 {
					time.Sleep(200 * time.Millisecond)
				}
				_ = cmd.Process.Signal(syscall.SIGINT)
			}
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatalf("bd %s did not exit after SIGINT:\n%s", tc.args[0], out.String())
			}
			if d := time.Since(start); d > 15*time.Second {
				t.Fatalf("bd took %s to exit after SIGINT", d)
			}
			deadline := time.Now().Add(10 * time.Second)
			for liveProcess(helper) || liveProcess(grandchild) {
				if time.Now().After(deadline) {
					t.Fatalf("after bd exited: helper alive=%v grandchild alive=%v", liveProcess(helper), liveProcess(grandchild))
				}
				time.Sleep(50 * time.Millisecond)
			}
			if strings.Contains(out.String(), "canary-") {
				t.Fatalf("output carries a token:\n%s", out.String())
			}
		})
	}
}

// waitForHelper returns the pids of the running fake helper and the
// grandchild it started.
func waitForHelper(t *testing.T, dir string) (helper, grandchild int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(filepath.Join(dir, "grandchild.pid"))
		m, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
		if err == nil && len(m) == 1 {
			grandchild, _ = strconv.Atoi(string(b))
			raw, err := os.ReadFile(m[0])
			if err != nil {
				t.Fatal(err)
			}
			var rec struct {
				Pid int `json:"pid"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Pid > 0 && grandchild > 0 {
				return rec.Pid, grandchild
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the helper never started")
	return 0, 0
}

// liveProcess reports a process that exists and is not a zombie.
func liveProcess(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}
