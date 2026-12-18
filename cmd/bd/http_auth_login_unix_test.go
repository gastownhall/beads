//go:build cgo && unix

package main

// End to end on the real bd binary: bd auth login keeps the helper in bd's
// process group (the terminal's foreground group), bd auth logout gives it a
// group of its own, and an interrupted bd kills either helper.

import (
	"bytes"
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

type authHelperRecord struct {
	PID     int `json:"pid"`
	PGID    int `json:"pgid"`
	Request struct {
		Action string `json:"action"`
	} `json:"request"`
}

func authHelperRecords(t *testing.T, dir string) []authHelperRecord {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	var out []authHelperRecord
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var r authHelperRecord
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// authBDCmd is bd auth <verb> in a process group of its own (its pgid is its
// pid), with a credentials file running the fake helper.
func authBDCmd(t *testing.T, bd, verb, credFile string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(bd, "auth", verb, "https://api.example.com", "--json")
	cmd.Dir = dir
	cmd.Env = append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+credFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	return cmd, &out
}

func authHelperCredFile(t *testing.T, calls, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials")
	body := "[api.example.com:443]\nmethod = helper\nhelper = " + authFakeHelper(t) + "\nhelper.dir = " + calls + "\nhelper.mode = login\n" + extra
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAuthLoginLogoutHelperProcessGroupsEndToEnd(t *testing.T) {
	bd := buildEmbeddedBD(t)
	for _, verb := range []string{"login", "logout"} {
		calls := t.TempDir()
		cmd, out := authBDCmd(t, bd, verb, authHelperCredFile(t, calls, ""))
		if err := cmd.Run(); err != nil {
			t.Fatalf("bd auth %s: %v\n%s", verb, err, out)
		}
		recs := authHelperRecords(t, calls)
		if len(recs) != 1 || recs[0].Request.Action != verb {
			t.Fatalf("%s: helper calls %+v", verb, recs)
		}
		bdGroup := cmd.Process.Pid
		switch verb {
		case "login":
			if recs[0].PGID != bdGroup {
				t.Errorf("login helper ran in group %d, want bd's %d", recs[0].PGID, bdGroup)
			}
		case "logout":
			if recs[0].PGID != recs[0].PID || recs[0].PGID == bdGroup {
				t.Errorf("logout helper ran in group %d (pid %d, bd's group %d), want its own", recs[0].PGID, recs[0].PID, bdGroup)
			}
		}
		if !strings.Contains(out.String(), `"subject": "user@example.com"`) {
			t.Errorf("%s output:\n%s", verb, out)
		}
	}
}

// SIGINT to bd (not to the helper) kills a running login or logout helper,
// and bd exits promptly.
func TestAuthLoginLogoutInterruptKillsTheHelperEndToEnd(t *testing.T) {
	bd := buildEmbeddedBD(t)
	for _, verb := range []string{"login", "logout"} {
		calls := t.TempDir()
		cmd, out := authBDCmd(t, bd, verb, authHelperCredFile(t, calls, "helper.sleep_ms = 120000\n"))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var rec authHelperRecord
		deadline := time.Now().Add(30 * time.Second)
		for {
			if recs := authHelperRecords(t, calls); len(recs) == 1 {
				rec = recs[0]
				break
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatalf("%s: the helper never started\n%s", verb, out)
			}
			time.Sleep(20 * time.Millisecond)
		}
		start := time.Now()
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: an interrupted bd exited 0\n%s", verb, out)
			}
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("%s: bd did not exit within 20s of SIGINT\n%s", verb, out)
		}
		// The helper is gone (reaped by bd, so signal 0 fails).
		gone := false
		for time.Since(start) < 10*time.Second {
			if err := syscall.Kill(rec.PID, 0); err != nil {
				gone = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !gone {
			_ = syscall.Kill(rec.PID, syscall.SIGKILL)
			t.Errorf("%s: helper pid %s outlived the interrupted bd", verb, strconv.Itoa(rec.PID))
		}
	}
}
