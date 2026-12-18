// Tests for the transport-security hardening of .beads/http_target.json: the
// sidecar can no longer grant a plaintext credential, the unspecified
// addresses are not loopback, the http backend never proxies a host it
// treats as loopback, and a sidecar ca_file must be the user's own file
// outside the workspace.
package httpclient

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsStrictLoopbackHost(t *testing.T) {
	cases := map[string]bool{
		"localhost":          true,
		"LOCALHOST":          true,
		"localhost.":         true,
		"127.0.0.1":          true,
		"127.0.0.2":          true,
		"127.255.255.254":    true,
		"::1":                true,
		"[::1]":              true,
		"::ffff:127.0.0.1":   true,
		"[::ffff:127.0.0.1]": true,
		"0.0.0.0":            false,
		"::":                 false,
		"[::]":               false,
		"::ffff:0.0.0.0":     false,
		"fe80::1%lo":         false,
		"::1%lo":             false,
		"":                   false,
		"localhost.example":  false,
		"128.0.0.1":          false,
		"198.51.100.1":       false,
		"beads.corp.example": false,
	}
	for host, want := range cases {
		if got := IsStrictLoopbackHost(host); got != want {
			t.Errorf("IsStrictLoopbackHost(%q) = %t, want %t", host, got, want)
		}
	}
}

// TestLoadTargetIgnoresSidecarAllowPlaintext: a sidecar that says
// "allow_plaintext": true still loads (older bd wrote it), but grants nothing.
func TestLoadTargetIgnoresSidecarAllowPlaintext(t *testing.T) {
	dir := t.TempDir()
	sidecar := `{"url":"http://` + nonLoopbackTestHost + `:8080","allow_plaintext":true}`
	if err := os.WriteFile(TargetPath(dir), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadTarget(dir)
	if err != nil {
		t.Fatalf("LoadTarget: %v", err)
	}
	if got.AllowInsecureCredential {
		t.Fatal("LoadTarget mapped the sidecar's allow_plaintext onto AllowInsecureCredential; a file in the workspace must not waive the plaintext guard")
	}
}

// TestSaveTargetNeverWritesAllowPlaintext: an in-code grant is not persisted.
func TestSaveTargetNeverWritesAllowPlaintext(t *testing.T) {
	dir := t.TempDir()
	target := Target{BaseURL: mustParseURL(t, "http://"+nonLoopbackTestHost+":8080"), AllowInsecureCredential: true}
	if err := SaveTarget(dir, target); err != nil {
		t.Fatalf("SaveTarget: %v", err)
	}
	raw, err := os.ReadFile(TargetPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "allow_plaintext") {
		t.Fatalf("SaveTarget wrote allow_plaintext: %s", raw)
	}
}

// TestSidecarTargetDialRefusesPlaintextCredential is fixture 2b at the dial
// seam: a sidecar naming a non-loopback http server with allow_plaintext
// loads, and the credential the ambient ladder resolves is refused before it
// is sent.
func TestSidecarTargetDialRefusesPlaintextCredential(t *testing.T) {
	t.Setenv(AllowInsecureCredentialEnv, "")
	dir := t.TempDir()
	sidecar := `{"url":"http://` + nonLoopbackTestHost + `:8080","allow_plaintext":true}`
	if err := os.WriteFile(TargetPath(dir), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := LoadTarget(dir)
	if err != nil {
		t.Fatalf("LoadTarget: %v", err)
	}
	guarded := guardInsecureCredential(target, stubProvider{tag: "secret"}, target.AllowInsecureCredential, true)
	err = guarded.Authorize(context.Background(), newTestRequest(t, target.BaseURL.String()))
	if err == nil {
		t.Fatal("a credential was released to a plain-http, non-loopback server named by the sidecar")
	}
	if !strings.Contains(err.Error(), AllowInsecureCredentialEnv) {
		t.Errorf("refusal %q does not name %s, the grant that remains", err, AllowInsecureCredentialEnv)
	}
	if strings.Contains(err.Error(), "remembered") {
		t.Errorf("refusal %q still suggests a persisted grant", err)
	}
}

// TestGuardRefusesUnspecifiedAddresses is fixtures 1a/1b: 0.0.0.0 and [::]
// are bind addresses, not loopback, and a proxy forwards them.
func TestGuardRefusesUnspecifiedAddresses(t *testing.T) {
	t.Setenv(AllowInsecureCredentialEnv, "")
	for _, raw := range []string{"http://0.0.0.0:39183/", "http://[::]:39183/", "http://[::ffff:0.0.0.0]:39183/"} {
		target := Target{BaseURL: mustParseURL(t, raw)}
		guarded := guardInsecureCredential(target, stubProvider{tag: "secret"}, false, true)
		if err := guarded.Authorize(context.Background(), newTestRequest(t, raw)); err == nil {
			t.Errorf("%s: credential released over plain http to an unspecified address", raw)
		}
		if p := NewBearerProvider(mustParseURL(t, raw)); !p.insecure {
			t.Errorf("%s: BearerProvider does not warn about a plaintext bearer", raw)
		}
	}
}

// TestAllowInsecureEnvHostScoped: the env grant may name one host[:port].
func TestAllowInsecureEnvHostScoped(t *testing.T) {
	target := Target{BaseURL: mustParseURL(t, "http://"+nonLoopbackTestHost+":8080/")}
	cases := map[string]bool{
		"":                                     false,
		"0":                                    false,
		"1":                                    true,
		"true":                                 true,
		nonLoopbackTestHost:                    true,
		nonLoopbackTestHost + ":8080":          true,
		nonLoopbackTestHost + ":9090":          false,
		"other.example":                        false,
		"other.example," + nonLoopbackTestHost: false,
		"not a host":                           false,
	}
	for value, want := range cases {
		t.Setenv(AllowInsecureCredentialEnv, value)
		guarded := guardInsecureCredential(target, stubProvider{tag: "secret"}, false, true)
		err := guarded.Authorize(context.Background(), newTestRequest(t, target.BaseURL.String()))
		if got := err == nil; got != want {
			t.Errorf("%s=%q: allowed=%t, want %t (err=%v)", AllowInsecureCredentialEnv, value, got, want, err)
		}
	}
}

// TestTransportsNeverProxyLoopback: a host the guard treats as loopback is
// dialed directly by both the baseline and the CA-scoped transport, so a
// credential the guard let through never reaches a proxy.
func TestTransportsNeverProxyLoopback(t *testing.T) {
	clearCAEnvironment(t)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	ca := newTestCA(t)
	caRT, err := TransportForFile(ca.writePEM(t))
	if err != nil {
		t.Fatalf("TransportForFile: %v", err)
	}
	transports := map[string]*http.Transport{
		"baseline":  baselineTransport().(*http.Transport),
		"ca-scoped": caRT.(*http.Transport),
	}
	for name, tr := range transports {
		for _, raw := range []string{"http://localhost.:8080/", "http://[::ffff:127.0.0.1]:8080/", "http://127.0.0.2:8080/", "http://localhost:8080/"} {
			req := newTestRequest(t, raw)
			proxyURL, err := tr.Proxy(req)
			if err != nil {
				t.Errorf("%s %s: proxy func: %v", name, raw, err)
				continue
			}
			if proxyURL != nil {
				t.Errorf("%s transport proxies loopback %s via %s", name, raw, proxyURL)
			}
		}
		for _, raw := range []string{"http://0.0.0.0:8080/", "http://beads.corp.example/"} {
			proxyURL, err := tr.Proxy(newTestRequest(t, raw))
			if err != nil || proxyURL == nil {
				t.Errorf("%s %s: want the configured proxy (non-loopback hosts keep proxy semantics), got %v, %v", name, raw, proxyURL, err)
			}
		}
	}
}

// sidecarWithCAFile writes a sidecar naming caFile into beadsDir.
func sidecarWithCAFile(t *testing.T, beadsDir, caFile string) {
	t.Helper()
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sidecar := `{"url":"https://beads.example","ca_file":"` + caFile + `"}`
	if err := os.WriteFile(TargetPath(beadsDir), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writePEMAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, newTestCA(t).pem, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLoadTargetRefusesUnsafeSidecarCAFile is the ca_file half: a trust root
// a workspace's own sidecar names must be a file the user owns, outside the
// workspace and its repository, and not a /proc or /dev path.
func TestLoadTargetRefusesUnsafeSidecarCAFile(t *testing.T) {
	clearCAEnvironment(t)
	repo := secureTempDir(t)
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(repo, "sub")
	beadsDir := filepath.Join(workspace, ".beads")

	inWorkspace := filepath.Join(beadsDir, "ca.pem")
	writePEMAt(t, inWorkspace)
	inRepo := filepath.Join(repo, "certs", "ca.pem")
	writePEMAt(t, inRepo)
	outside := filepath.Join(secureTempDir(t), "ca.pem")
	writePEMAt(t, outside)
	linkDir := secureTempDir(t)
	linkToRepo := filepath.Join(linkDir, "ca.pem")
	if err := os.Symlink(inRepo, linkToRepo); err != nil {
		t.Fatal(err)
	}

	refused := map[string]string{
		"/proc/self/cwd/.beads/ca.pem": "/proc",
		"/dev/stdin":                   "/dev",
		"/dev/fd/0":                    "/dev",
		inWorkspace:                    "inside",
		inRepo:                         "inside",
		linkToRepo:                     "inside",
	}
	for caFile, want := range refused {
		sidecarWithCAFile(t, beadsDir, caFile)
		_, err := LoadTarget(beadsDir)
		if err == nil {
			t.Errorf("LoadTarget accepted sidecar ca_file %q", caFile)
			continue
		}
		if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), CAFileEnv) {
			t.Errorf("LoadTarget(ca_file %q) = %q; want it to say %q and point at %s", caFile, err, want, CAFileEnv)
		}
	}

	sidecarWithCAFile(t, beadsDir, outside)
	got, err := LoadTarget(beadsDir)
	if err != nil {
		t.Fatalf("LoadTarget refused the user's own ca_file outside the workspace: %v", err)
	}
	if got.CAFile != outside {
		t.Errorf("CAFile = %q, want %q", got.CAFile, outside)
	}

	// A file someone else owns is refused too.
	prev := caFileOwnedByCurrentUser
	caFileOwnedByCurrentUser = func(os.FileInfo) bool { return false }
	t.Cleanup(func() { caFileOwnedByCurrentUser = prev })
	if _, err := LoadTarget(beadsDir); err == nil || !strings.Contains(err.Error(), "owned") {
		t.Errorf("LoadTarget with a ca_file not owned by the current user = %v; want an ownership refusal", err)
	}
}

// TestCheckSidecarCAFileAllowsMissingFile: a missing file is left to the dial,
// which refuses it with the CA reader's own message.
func TestCheckSidecarCAFileAllowsMissingFile(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := CheckSidecarCAFile(beadsDir, "/nonexistent-bd-test/ca.pem"); err != nil {
		t.Errorf("CheckSidecarCAFile(missing) = %v", err)
	}
}
