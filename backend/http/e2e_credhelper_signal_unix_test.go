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

func TestE2E_CredentialHelperBatchInterrupt(t *testing.T) {
	bin := buildBD(t)
	srv := helperServer(t)
	for _, verb := range []string{"login", "whoami", "logout"} {
		t.Run(verb, func(t *testing.T) {
			ws := t.TempDir()
			configs := map[string]map[string]string{}
			names := []string{"first", "second", "third"}
			for _, name := range names {
				configs[name] = map[string]string{"mode": "session", "dir": t.TempDir(), "token": "canary-reader"}
			}
			writeHelperCatalog(t, ws, srv.URL, configs)
			for _, name := range names {
				if runBD(t, bin, ws, nil, "remote", "add", name, srv.URL, "--protocol", "v0").code != 0 || runBD(t, bin, ws, nil, "remote", "login", name, "--provider", name).code != 0 {
					t.Fatal("setup failed")
				}
			}
			action := "get"
			if verb == "logout" {
				action = verb
			}
			second, third := configs["second"]["dir"], configs["third"]["dir"]
			if err := os.WriteFile(filepath.Join(second, "pause-"+action), nil, 0600); err != nil {
				t.Fatal(err)
			}
			before, last := helperCalls(t, second), helperCalls(t, third)
			cmd := exec.CommandContext(t.Context(), bin, "remote", verb, "first", "second", "third", "--json")
			cmd.Dir, cmd.Env = ws, minimalBDEnv(ws)
			var out strings.Builder
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer func() { _ = cmd.Process.Kill() }()
			deadline := time.Now().Add(15 * time.Second)
			for helperCalls(t, second) == before {
				if time.Now().After(deadline) {
					t.Fatal("second helper did not start")
				}
				time.Sleep(25 * time.Millisecond)
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("success on interrupt")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("did not exit on interrupt")
			}
			var rows []struct {
				Name  string
				Error *struct{ Code string }
			}
			if json.Unmarshal([]byte(out.String()), &rows) != nil || len(rows) != 3 {
				t.Fatalf("unexpected output %q", out.String())
			}
			for i, row := range rows {
				if row.Name != names[i] || i == 0 && row.Error != nil || i > 0 && (row.Error == nil || row.Error.Code != "cancelled") {
					t.Fatalf("wrong partial results %q", out.String())
				}
			}
			if helperCalls(t, third) != last || runBD(t, bin, ws, nil, "-R", "third", "show", "bd-123").code != 0 {
				t.Fatal("third account touched")
			}
		})
	}
}
