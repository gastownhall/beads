//go:build cgo

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
)

// The BDP front for the `bd serve` + `bd connect` parity tests (v0 bridge,
// test-only, opt-in; backend/http/corpus/bdp_front_test.go is its twin). With
// BEADS_TEST_BDP_FRONT set to a bdp binary, a connect to a test's `bd serve`
// goes through `bdp --scope rust:v0:<bd serve> serve` with
// `--protocol bdp`:
//
//	bd ──BDP call──▶ bdp serve (rust:v0) ──v0──▶ bd serve
//
// Unset, the connect goes straight to bd serve: the v0 run is the control.
const bdpFrontEnv = "BEADS_TEST_BDP_FRONT"

// testProtocolEnv selects the protocol these tests speak to bd serve (v0
// bridge, slice 3). With BEADS_TEST_PROTOCOL=bdp, a test's bd serve also
// serves BDP (--protocol both) and its connect goes to bd serve's own /v-bdp
// with --protocol bdp, so every operation runs as a BDP call answered inside
// bd serve. BEADS_TEST_BDP_FRONT, when set, still wins: it is the outside
// check through bdp-rs's rust:v0 front.
const testProtocolEnv = "BEADS_TEST_PROTOCOL"

// bdpInProcess reports whether the tests speak BDP to bd serve itself.
func bdpInProcess() bool { return os.Getenv(testProtocolEnv) == "bdp" }

// serveProtocolArgs is the --protocol a test's bd serve runs with.
func serveProtocolArgs() []string {
	if bdpInProcess() {
		return []string{"--protocol", "both"}
	}
	return nil
}

// connectArgsFor is `connect <url> [--protocol bdp]` for a test's bd serve at
// serveAddr, fronted by bdp when BEADS_TEST_BDP_FRONT is set. The caller
// appends its own flags (--json).
func connectArgsFor(t *testing.T, serveAddr string) []string {
	t.Helper()
	bin := os.Getenv(bdpFrontEnv)
	if bin == "" && bdpInProcess() {
		return []string{"connect", "http://" + serveAddr + httpapi.BDPMountPath, "--protocol", "bdp"}
	}
	if bin == "" {
		return []string{"connect", "http://" + serveAddr}
	}
	return []string{"connect", "http://" + startBDPFront(t, bin, serveAddr), "--protocol", "bdp"}
}

// startBDPFront runs `bdp --scope rust:v0:http://<upstream> serve` on a free
// loopback port and waits for that process, not merely the port, to listen.
func startBDPFront(t *testing.T, bin, upstream string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a port for the bdp front: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	logPath := filepath.Join(t.TempDir(), "bdp-serve.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create the bdp front's log: %v", err)
	}
	cmd := exec.Command(bin, "--scope", "rust:v0:http://"+upstream, "serve", "--bind", addr)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the bdp front (%s): %v", bin, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
		_ = logFile.Close()
	})

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			exited <- err
			log, _ := os.ReadFile(logPath)
			t.Fatalf("the bdp front exited before listening (%v):\n%s", err, log)
		default:
		}
		if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = c.Close()
			t.Logf("bdp front %s -> %s (%s)", addr, upstream, bin)
			return addr
		}
		time.Sleep(100 * time.Millisecond)
	}
	log, _ := os.ReadFile(logPath)
	t.Fatalf("the bdp front never listened on %s:\n%s", addr, log)
	return ""
}
