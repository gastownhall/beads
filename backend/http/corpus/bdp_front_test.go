package corpus_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The BDP front (v0 bridge, test-only, opt-in). With BEADS_TEST_BDP_FRONT set
// to a bdp binary, every served side reaches the corpus server through
// `bdp --scope rust:v0:<reference proxy> serve`, and connects with
// `bd connect --protocol bdp`:
//
//	bd ──BDP call──▶ bdp serve (rust:v0) ──v0──▶ reference proxy ──▶ server
//
// The translator sits on the client side of the reference proxy, which only
// understands v0, so the handshake mask, the unpublished-operation 404s, the
// request pins and the transcripts all still apply to the v0 requests that
// reach bd's server. Unset, nothing changes: the v0 run is the control.

// bdpFrontEnv names the bdp binary that fronts the served side.
const bdpFrontEnv = "BEADS_TEST_BDP_FRONT"

// bdpTranslatorUserAgentPrefix is how the translator names itself to bd
// (donnabox/bdp-rs bdp-v0 USER_AGENT, "bdp-v0/<version>"). With the front on,
// its requests ARE the subject's: bd never reaches the proxy directly.
const bdpTranslatorUserAgentPrefix = "bdp-v0/"

func bdpFrontBinary() string { return os.Getenv(bdpFrontEnv) }

// bdpFrontOn reports whether served sides go through the BDP front.
func bdpFrontOn() bool { return bdpFrontBinary() != "" }

// clientAddr is the address a served side connects to: proxyAddr itself, or a
// BDP front over it.
func clientAddr(t *testing.T, proxyAddr string) string {
	t.Helper()
	if !bdpFrontOn() {
		return proxyAddr
	}
	return startBDPFront(t, bdpFrontBinary(), proxyAddr)
}

// startBDPFront runs `bdp --scope rust:v0:http://<upstream> serve` on a free
// loopback port and waits for that process, not merely the port, to listen.
// The translator authenticates to bd with the corpus token (BDP_V0_TOKEN).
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
	cmd.Env = append(os.Environ(), "BDP_V0_TOKEN="+corpusToken)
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

// frontConnectArgs adds the protocol choice to a connect command line when the
// front is on.
func frontConnectArgs(args []string) []string {
	if !bdpFrontOn() && !bdpInProcess() {
		return args
	}
	return append(args, "--protocol", "bdp")
}

// translatorUserAgent reports whether ua is the BDP front's translator.
func translatorUserAgent(ua string) bool {
	return bdpFrontOn() && strings.HasPrefix(ua, bdpTranslatorUserAgentPrefix)
}
