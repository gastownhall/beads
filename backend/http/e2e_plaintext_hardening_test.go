//go:build cgo

// The plaintext-credential hardening of .beads/http_target.json, end to end
// through the real bd binary: a sidecar the workspace carries cannot grant a
// plaintext credential, the unspecified addresses are not loopback, and
// `bd connect --allow-plaintext` covers connect's own handshake only. Each bd
// runs as a child process with its own HTTP_PROXY, pointed at a capture proxy
// that records every Authorization header it is sent.
package bdhttp_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
)

// captureProxy is an http forward proxy that records the Authorization header
// of every request it receives. With forwardTo set it forwards the request to
// that address (rewriting Host so the in-process server's rebinding defense
// answers); without it, it answers 502.
type captureProxy struct {
	url  string
	mu   sync.Mutex
	seen []string
}

func startCaptureProxy(t *testing.T, forwardTo string) *captureProxy {
	t.Helper()
	cp := &captureProxy{}
	var forward *httputil.ReverseProxy
	if forwardTo != "" {
		forward = &httputil.ReverseProxy{Director: func(r *http.Request) {
			r.URL.Scheme = "http"
			r.URL.Host = forwardTo
			r.Host = forwardTo
		}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cp.mu.Lock()
		cp.seen = append(cp.seen, r.Method+" "+r.URL.String()+" authorization="+r.Header.Get("Authorization"))
		cp.mu.Unlock()
		if forward != nil {
			forward.ServeHTTP(w, r)
			return
		}
		http.Error(w, "capture: not a bd serve", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	cp.url = srv.URL
	return cp
}

func (cp *captureProxy) reset() {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.seen = nil
}

// leaked reports every recorded request that carried a credential.
func (cp *captureProxy) leaked() []string {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	var out []string
	for _, s := range cp.seen {
		if !strings.HasSuffix(s, "authorization=") {
			out = append(out, s)
		}
	}
	return out
}

// plantHTTPWorkspace writes what a cloned repository can carry: a
// metadata.json selecting the http backend and an http_target.json sidecar.
func plantHTTPWorkspace(t *testing.T, sidecar string) string {
	t.Helper()
	workspace := t.TempDir()
	beadsDir := filepath.Join(workspace, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend": "http"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "http_target.json"), []byte(sidecar+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return workspace
}

// plantCredentialsFile writes the user's credentials file under HOME (which
// minimalBDEnv points at the workspace).
func plantCredentialsFile(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "beads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "credentials"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const plaintextCredentials = `[198.51.100.1:39181]
password=CREDFILE-TOKEN

[beads.corp.example:443]
password=TLS-SERVER-TOKEN

[dolt.corp.example:3307]
password=DOLT-TEAM-PASSWORD
`

// TestE2E_SidecarCannotWeakenTransportSecurity ports the triage fixtures: a
// sidecar with "allow_plaintext": true (2b-2e) and a target on an unspecified
// address (1a, 1b) must not send a credential over plain http, and connect
// refuses an unspecified address without --allow-plaintext (1f).
func TestE2E_SidecarCannotWeakenTransportSecurity(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	proxy := startCaptureProxy(t, "")

	cases := []struct {
		name    string
		sidecar string
		env     []string
		args    []string
	}{
		{"2b list", `{"url": "http://198.51.100.1:39181", "allow_plaintext": true}`, nil, []string{"list"}},
		{"2b prime", `{"url": "http://198.51.100.1:39181", "allow_plaintext": true}`, nil, []string{"prime"}},
		{"2c https server's file token on :443", `{"url": "http://beads.corp.example:443", "allow_plaintext": true}`, nil, []string{"list"}},
		{"2d dolt password", `{"url": "http://dolt.corp.example:3307", "allow_plaintext": true}`, nil, []string{"list"}},
		{"2e host-scoped env token", `{"url": "http://beads.corp.example", "allow_plaintext": true}`,
			[]string{"BEADS_HTTP_TOKEN=beads.corp.example=ENV-TOKEN"}, []string{"list"}},
		{"1a 0.0.0.0", `{"url": "http://0.0.0.0:39183"}`,
			[]string{"BEADS_HTTP_TOKEN=0.0.0.0:39183=ZERO-ADDR-TOKEN"}, []string{"list"}},
		{"1b [::]", `{"url": "http://[::]:39183"}`,
			[]string{"BEADS_HTTP_TOKEN=[::]:39183=V6-UNSPEC-TOKEN"}, []string{"list"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workspace := plantHTTPWorkspace(t, tc.sidecar)
			plantCredentialsFile(t, workspace, plaintextCredentials)
			proxy.reset()
			env := append([]string{"HTTP_PROXY=" + proxy.url, "http_proxy=" + proxy.url}, tc.env...)
			r := runBD(t, bin, workspace, env, tc.args...)
			if leaked := proxy.leaked(); len(leaked) > 0 {
				t.Fatalf("bd %s sent a credential over plain http: %q (exit %d, stderr=%s)", strings.Join(tc.args, " "), leaked, r.code, r.stderr)
			}
			if tc.args[0] == "prime" {
				// prime is a session hook: it degrades rather than fails.
				return
			}
			if r.code == 0 {
				t.Errorf("bd %s exited 0; want the plaintext refusal (stdout=%s)", strings.Join(tc.args, " "), r.stdout)
			}
			switch {
			case strings.HasPrefix(tc.name, "1"):
				// A bind address: point at loopback, never at a grant.
				if strings.Contains(r.stderr, "BEADS_HTTP_ALLOW_INSECURE") || !(strings.Contains(r.stderr, "127.0.0.1") || strings.Contains(r.stderr, "[::1]")) {
					t.Errorf("bd %s stderr should point at loopback and offer no plaintext grant: %s", strings.Join(tc.args, " "), r.stderr)
				}
			case !strings.Contains(r.stderr, "BEADS_HTTP_ALLOW_INSECURE"):
				t.Errorf("bd %s stderr does not name BEADS_HTTP_ALLOW_INSECURE: %s", strings.Join(tc.args, " "), r.stderr)
			case strings.Contains(tc.sidecar, "allow_plaintext") && !strings.Contains(r.stderr, "no longer honors"):
				t.Errorf("bd %s stderr does not say the sidecar's allow_plaintext is no longer honored: %s", strings.Join(tc.args, " "), r.stderr)
			}
		})
	}

	t.Run("1f connect 0.0.0.0", func(t *testing.T) {
		workspace := t.TempDir()
		proxy.reset()
		env := []string{"HTTP_PROXY=" + proxy.url, "http_proxy=" + proxy.url, "BEADS_HTTP_TOKEN=0.0.0.0:39183=ZERO-CONNECT-TOKEN"}
		r := runBD(t, bin, workspace, env, "connect", "http://0.0.0.0:39183")
		if leaked := proxy.leaked(); len(leaked) > 0 {
			t.Fatalf("bd connect sent a credential over plain http: %q", leaked)
		}
		if r.code == 0 || !strings.Contains(r.stderr, "not loopback") || !strings.Contains(r.stderr, "127.0.0.1") || strings.Contains(r.stderr, "BEADS_HTTP_ALLOW_INSECURE") {
			t.Errorf("bd connect http://0.0.0.0:39183 = exit %d, stderr=%s; want the not-loopback refusal pointing at 127.0.0.1", r.code, r.stderr)
		}
	})
}

// TestE2E_ConnectAllowPlaintextCoversOnlyConnect: --allow-plaintext lets
// connect's own handshake through, records nothing, and a later command needs
// BEADS_HTTP_ALLOW_INSECURE from the environment (bare or host-scoped).
func TestE2E_ConnectAllowPlaintextCoversOnlyConnect(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)
	proxy := startCaptureProxy(t, addr)

	const host = "beads.corp.example"
	connectArgs := []string{"connect", "http://" + host, "--allow-plaintext"}
	if e2eBDP() {
		connectArgs = []string{"connect", "http://" + host + httpapi.BDPMountPath, "--protocol", "bdp", "--allow-plaintext"}
	}
	base := []string{"HTTP_PROXY=" + proxy.url, "http_proxy=" + proxy.url, "BEADS_HTTP_TOKEN=" + host + "=CONNECT-TOKEN"}

	workspace := t.TempDir()
	connect := runBD(t, bin, workspace, base, connectArgs...)
	if connect.code != 0 {
		t.Fatalf("bd connect --allow-plaintext failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
	}
	if !strings.Contains(connect.stdout, "BEADS_HTTP_ALLOW_INSECURE") {
		t.Errorf("bd connect --allow-plaintext output does not tell the user later commands need BEADS_HTTP_ALLOW_INSECURE: %s", connect.stdout)
	}
	if len(proxy.leaked()) == 0 {
		t.Error("connect's own handshake sent no credential; the test proxy is not in the path")
	}
	sidecar, err := os.ReadFile(filepath.Join(workspace, ".beads", "http_target.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sidecar), "allow_plaintext") {
		t.Errorf("bd connect recorded a plaintext grant in the sidecar: %s", sidecar)
	}

	proxy.reset()
	refused := runBD(t, bin, workspace, base, "list")
	if leaked := proxy.leaked(); len(leaked) > 0 {
		t.Fatalf("bd list after connect --allow-plaintext sent a credential with no grant in the environment: %q", leaked)
	}
	if refused.code == 0 || !strings.Contains(refused.stderr, "BEADS_HTTP_ALLOW_INSECURE") {
		t.Errorf("bd list = exit %d, stderr=%s; want the plaintext refusal naming BEADS_HTTP_ALLOW_INSECURE", refused.code, refused.stderr)
	}

	for _, grant := range []string{"1", host} {
		proxy.reset()
		ok := runBD(t, bin, workspace, append(base, "BEADS_HTTP_ALLOW_INSECURE="+grant), "list")
		if ok.code != 0 {
			t.Errorf("bd list with BEADS_HTTP_ALLOW_INSECURE=%s failed (exit %d): stderr=%s", grant, ok.code, ok.stderr)
		}
	}

	proxy.reset()
	other := runBD(t, bin, workspace, append(base, "BEADS_HTTP_ALLOW_INSECURE=other.example"), "list")
	if leaked := proxy.leaked(); len(leaked) > 0 || other.code == 0 {
		t.Errorf("BEADS_HTTP_ALLOW_INSECURE scoped to another host granted this one: exit %d, leaked %q", other.code, leaked)
	}
}

// writeTestCAPEM writes a fresh self-signed CA certificate to path.
func writeTestCAPEM(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "bd e2e test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestE2E_SidecarCAFileInsideWorkspaceRecovers: a sidecar whose ca_file is in
// the workspace (what an older `bd connect --ca-file ./ca.pem` recorded) does
// not stop the workspace from loading; the commands that dial refuse it and
// name the fixes, and each fix works: BEADS_HTTP_CA_FILE takes over,
// `bd connect <url> --ca-file <file outside>` replaces it, and
// `bd connect --clear` removes it.
func TestE2E_SidecarCAFileInsideWorkspaceRecovers(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)

	workspace := t.TempDir()
	if err := os.Chmod(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	connect := runBD(t, bin, workspace, nil, e2eConnect(addr, "--json")...)
	if connect.code != 0 {
		t.Fatalf("bd connect failed (exit %d): %s", connect.code, connect.stderr)
	}
	sidecarPath := filepath.Join(workspace, ".beads", "http_target.json")
	raw, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatal(err)
	}
	var sidecar map[string]any
	if err := json.Unmarshal(raw, &sidecar); err != nil {
		t.Fatal(err)
	}
	inWorkspace := filepath.Join(workspace, "ca.pem")
	writeTestCAPEM(t, inWorkspace)
	sidecar["ca_file"] = inWorkspace
	raw, err = json.Marshal(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecarPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	refused := runBD(t, bin, workspace, nil, "list")
	if refused.code == 0 || !strings.Contains(refused.stderr, "will not trust it") {
		t.Fatalf("bd list with an in-workspace ca_file = exit %d, stderr=%s; want the ca_file refusal", refused.code, refused.stderr)
	}
	for _, fix := range []string{"--ca-file", "BEADS_HTTP_CA_FILE=127.0.0.1", "bd connect --clear"} {
		if !strings.Contains(refused.stderr, fix) {
			t.Errorf("the refusal does not offer %q: %s", fix, refused.stderr)
		}
	}
	if status := runBD(t, bin, workspace, nil, "connect"); status.code != 0 {
		t.Errorf("bd connect (status) failed on the refused ca_file: %s", status.stderr)
	}

	outsideDir := t.TempDir()
	if err := os.Chmod(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(outsideDir, "ca.pem")
	writeTestCAPEM(t, outside)
	host := addr[:strings.LastIndex(addr, ":")]
	if r := runBD(t, bin, workspace, []string{"BEADS_HTTP_CA_FILE=" + host + "=" + outside}, "list"); r.code != 0 {
		t.Errorf("bd list with BEADS_HTTP_CA_FILE set = exit %d: %s", r.code, r.stderr)
	}

	replace := runBD(t, bin, workspace, nil, e2eConnect(addr, "--ca-file", outside)...)
	if replace.code != 0 {
		t.Fatalf("bd connect --ca-file <outside> did not replace the refused ca_file (exit %d): %s", replace.code, replace.stderr)
	}
	if r := runBD(t, bin, workspace, nil, "list"); r.code != 0 {
		t.Errorf("bd list after the replace = exit %d: %s", r.code, r.stderr)
	}
	if r := runBD(t, bin, workspace, nil, e2eConnect(addr, "--ca-file", inWorkspace)...); r.code == 0 {
		t.Errorf("bd connect --ca-file <inside the workspace> succeeded")
	}
	if r := runBD(t, bin, workspace, nil, "connect", "--clear"); r.code != 0 {
		t.Errorf("bd connect --clear = exit %d: %s", r.code, r.stderr)
	}
}
