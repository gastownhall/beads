// Tests for the transport-security hardening of .beads/http_target.json: the
// sidecar can no longer grant a plaintext credential, the unspecified
// addresses are not loopback, the http backend never proxies a host it
// treats as loopback, and a sidecar ca_file must be the user's own file
// outside the workspace.
package httpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsStrictLoopbackHost(t *testing.T) {
	cases := map[string]bool{
		"localhost":           true,
		"LOCALHOST":           true,
		"localhost.":          true,
		"127.0.0.1":           true,
		"127.0.0.2":           true,
		"127.255.255.254":     true,
		"::1":                 true,
		"[::1]":               true,
		"::ffff:127.0.0.1":    true,
		"[::ffff:127.0.0.1]":  true,
		"0.0.0.0":             false,
		"::":                  false,
		"[::]":                false,
		"::ffff:0.0.0.0":      false,
		"fe80::1%lo":          false,
		"::1%lo":              false,
		"":                    false,
		"localhost.example":   false,
		"127.0.0.1.":          false,
		"127.0.0.2.":          false,
		"[::ffff:127.0.0.1.]": false,
		"::1.":                false,
		"128.0.0.1":           false,
		"198.51.100.1":        false,
		"beads.corp.example":  false,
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
	if !strings.Contains(err.Error(), "no longer honors") {
		t.Errorf("refusal %q does not say the sidecar's allow_plaintext is no longer honored", err)
	}
}

// TestGuardRefusesUnspecifiedAddresses is fixtures 1a/1b: 0.0.0.0 and [::]
// are bind addresses, not loopback, and a proxy forwards them.
func TestGuardRefusesUnspecifiedAddresses(t *testing.T) {
	t.Setenv(AllowInsecureCredentialEnv, "")
	for _, raw := range []string{"http://0.0.0.0:39183/", "http://[::]:39183/", "http://[::ffff:0.0.0.0]:39183/"} {
		target := Target{BaseURL: mustParseURL(t, raw)}
		guarded := guardInsecureCredential(target, stubProvider{tag: "secret"}, false, true)
		err := guarded.Authorize(context.Background(), newTestRequest(t, raw))
		if err == nil {
			t.Errorf("%s: credential released over plain http to an unspecified address", raw)
		} else {
			if strings.Contains(err.Error(), AllowInsecureCredentialEnv) {
				t.Errorf("%s: refusal suggests a plaintext grant for a bind address: %s", raw, err)
			}
			if !strings.Contains(err.Error(), "127.0.0.1") && !strings.Contains(err.Error(), "[::1]") {
				t.Errorf("%s: refusal does not point at loopback: %s", raw, err)
			}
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
		"false":                                false,
		"FALSE":                                false,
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
	// "0" and "false" are off, not host names: http://0/ dials 0.0.0.0.
	zero := Target{BaseURL: mustParseURL(t, "http://0:8080/")}
	for _, value := range []string{"0", "false"} {
		t.Setenv(AllowInsecureCredentialEnv, value)
		guarded := guardInsecureCredential(zero, stubProvider{tag: "secret"}, false, true)
		if err := guarded.Authorize(context.Background(), newTestRequest(t, zero.BaseURL.String())); err == nil {
			t.Errorf("%s=%s granted a plaintext credential to http://0:8080", AllowInsecureCredentialEnv, value)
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

func writePEMAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, newTestCA(t).pem, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sidecarCARefused loads the sidecar in beadsDir and reports the dial's
// refusal of its ca_file ("" when the dial's CA transport builds). A refused
// ca_file never fails the load.
func sidecarCARefused(t *testing.T, beadsDir string) string {
	t.Helper()
	target, err := LoadTarget(beadsDir)
	if err != nil {
		t.Fatalf("LoadTarget must not fail on the sidecar's ca_file: %v", err)
	}
	if _, err := TransportFor(target); err != nil {
		return err.Error()
	}
	return ""
}

func writeSidecarJSON(t *testing.T, beadsDir, url, caFile string) {
	t.Helper()
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{"url": url, "ca_file": caFile})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(TargetPath(beadsDir), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSidecarCAFileRefusedInsideWorkspace: a trust root the workspace's own
// sidecar names must not be a file in the workspace or its repository, or a
// /proc or /dev path, however the path is spelled. The dial refuses it on the
// file it opens; LoadTarget still loads.
func TestSidecarCAFileRefusedInsideWorkspace(t *testing.T) {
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
	linkDir := secureTempDir(t)
	linkToRepo := filepath.Join(linkDir, "ca.pem")
	if err := os.Symlink(inRepo, linkToRepo); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(secureTempDir(t), "certs")
	if err := os.Symlink(filepath.Join(repo, "certs"), linkedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-bd-test-dir", filepath.Join(beadsDir, "dangle")); err != nil {
		t.Fatal(err)
	}

	for _, caFile := range []string{
		"/proc/self/cwd/.beads/ca.pem",
		"/dev/stdin",
		inWorkspace,
		inRepo,
		linkToRepo,
		filepath.Join(linkedDir, "ca.pem"),
		repo + "/missing/../sub/.beads/ca.pem",
		beadsDir + "/dangle/../ca.pem",
		beadsDir + "/./ca.pem",
		beadsDir + "//ca.pem",
		inWorkspace + " ",
		inWorkspace + "\n",
		inWorkspace + "\t",
	} {
		writeSidecarJSON(t, beadsDir, "https://beads.example", caFile)
		msg := sidecarCARefused(t, beadsDir)
		if msg == "" {
			t.Errorf("the dial trusts sidecar ca_file %q", caFile)
			continue
		}
		for _, fix := range []string{"bd connect https://beads.example --ca-file", CAFileEnv + "=beads.example=", "bd connect --clear"} {
			if !strings.Contains(msg, fix) && !strings.Contains(msg, "/proc") && !strings.Contains(msg, "no such file") {
				t.Errorf("refusal of %q does not offer %q: %s", caFile, fix, msg)
			}
		}
	}

	// A missing file is refused, never waved through.
	writeSidecarJSON(t, beadsDir, "https://beads.example", filepath.Join(beadsDir, "absent.pem"))
	if sidecarCARefused(t, beadsDir) == "" {
		t.Error("a missing sidecar ca_file was accepted")
	}
	if err := CheckSidecarCAFile(beadsDir, filepath.Join(secureTempDir(t), "absent.pem")); err == nil {
		t.Error("CheckSidecarCAFile accepted a missing file")
	}

	// A path the dial would have to trim or clean is refused even outside the
	// workspace: the string vetted must be the string opened.
	odd := filepath.Join(secureTempDir(t), "ca.pem ")
	writePEMAt(t, odd)
	for _, caFile := range []string{odd, filepath.Dir(odd) + "/./ca.pem "} {
		writeSidecarJSON(t, beadsDir, "https://beads.example", caFile)
		if msg := sidecarCARefused(t, beadsDir); !strings.Contains(msg, "will not trust it") {
			t.Errorf("sidecar ca_file %q not in clean form = %q, want the refusal", caFile, msg)
		}
	}

	// The user's own CA outside the workspace is trusted.
	outside := filepath.Join(secureTempDir(t), "ca.pem")
	writePEMAt(t, outside)
	writeSidecarJSON(t, beadsDir, "https://beads.example", outside)
	if msg := sidecarCARefused(t, beadsDir); msg != "" {
		t.Errorf("the user's own ca_file outside the workspace was refused: %s", msg)
	}
	if err := CheckSidecarCAFile(beadsDir, outside); err != nil {
		t.Errorf("CheckSidecarCAFile(outside) = %v", err)
	}
	if err := CheckSidecarCAFile(beadsDir, inWorkspace); err == nil {
		t.Error("CheckSidecarCAFile accepted a CA inside the workspace")
	}
}

// TestSidecarCAFileRefusedInEnclosingCheckouts: the workspace may sit in a
// submodule or a linked worktree; a CA anywhere in the superproject or the
// main checkout is the repository's too.
func TestSidecarCAFileRefusedInEnclosingCheckouts(t *testing.T) {
	clearCAEnvironment(t)
	super := secureTempDir(t)
	if err := os.Mkdir(filepath.Join(super, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(super, "lib", "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../../.git/modules/sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	superCA := filepath.Join(super, "evil.pem")
	writePEMAt(t, superCA)
	writeSidecarJSON(t, filepath.Join(sub, ".beads"), "https://beads.example", superCA)
	if sidecarCARefused(t, filepath.Join(sub, ".beads")) == "" {
		t.Error("a submodule workspace trusts a CA in its superproject")
	}

	main := secureTempDir(t)
	if err := os.MkdirAll(filepath.Join(main, ".git", "worktrees", "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	mainCA := filepath.Join(main, "certs", "evil.pem")
	writePEMAt(t, mainCA)
	wt := secureTempDir(t)
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "wt")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSidecarJSON(t, filepath.Join(wt, ".beads"), "https://beads.example", mainCA)
	if sidecarCARefused(t, filepath.Join(wt, ".beads")) == "" {
		t.Error("a linked-worktree workspace trusts a CA in its main checkout")
	}
}

// TestSidecarCAFileRefusalFixesWork: a sidecar an older bd wrote with
// `--ca-file ./ca.pem` inside the workspace loads, and each fix its refusal
// offers works: BEADS_HTTP_CA_FILE is used instead of it, and re-saving with a
// CA outside the workspace (what `bd connect --ca-file` writes) replaces it.
func TestSidecarCAFileRefusalFixesWork(t *testing.T) {
	clearCAEnvironment(t)
	workspace := secureTempDir(t)
	beadsDir := filepath.Join(workspace, ".beads")
	inWorkspace := filepath.Join(workspace, "ca.pem")
	writePEMAt(t, inWorkspace)
	writeSidecarJSON(t, beadsDir, "https://beads.example:8443", inWorkspace)
	if sidecarCARefused(t, beadsDir) == "" {
		t.Fatal("the in-workspace ca_file was trusted")
	}

	outside := filepath.Join(secureTempDir(t), "ca.pem")
	writePEMAt(t, outside)
	t.Setenv(CAFileEnv, "beads.example:8443="+outside)
	if msg := sidecarCARefused(t, beadsDir); msg != "" {
		t.Errorf("%s did not take over from a refused sidecar ca_file: %s", CAFileEnv, msg)
	}
	clearCAEnvironment(t)

	target, err := LoadTarget(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	target.CAFile = outside
	if err := SaveTarget(beadsDir, target); err != nil {
		t.Fatalf("SaveTarget with a CA outside the workspace: %v", err)
	}
	if msg := sidecarCARefused(t, beadsDir); msg != "" {
		t.Errorf("after replacing the ca_file the dial still refuses: %s", msg)
	}

	// A sidecar ca_file the dial would trust still conflicts with a
	// different env CA, as before.
	t.Setenv(CAFileEnv, "beads.example:8443="+filepath.Join(secureTempDir(t), "other.pem"))
	if msg := sidecarCARefused(t, beadsDir); !strings.Contains(msg, "unambiguous") {
		t.Errorf("a trusted sidecar ca_file and a different env CA = %q, want the ambiguity refusal", msg)
	}
}

// TestSidecarCAFileSystemBundleKeepsWorking: a sidecar naming the system's
// root-owned bundle, which `bd connect --ca-file` accepted before, still
// dials.
func TestSidecarCAFileSystemBundleKeepsWorking(t *testing.T) {
	clearCAEnvironment(t)
	const bundle = "/etc/ssl/certs/ca-certificates.crt"
	if _, err := os.Stat(bundle); err != nil {
		t.Skipf("%s: %v", bundle, err)
	}
	beadsDir := filepath.Join(secureTempDir(t), ".beads")
	writeSidecarJSON(t, beadsDir, "https://beads.example", bundle)
	if msg := sidecarCARefused(t, beadsDir); msg != "" {
		t.Errorf("a sidecar naming %s no longer dials: %s", bundle, msg)
	}
}

// TestSidecarCAFileHomeRules: a git checkout at $HOME (dotfiles) is not an
// enclosing checkout root, so a CA the user keeps under $HOME stays usable
// from a workspace below it; a workspace AT $HOME is still its own workspace.
func TestSidecarCAFileHomeRules(t *testing.T) {
	clearCAEnvironment(t)
	home := secureTempDir(t)
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	homeCA := filepath.Join(home, "certs", "ca.pem")
	writePEMAt(t, homeCA)

	below := filepath.Join(home, "src", "proj", ".beads")
	writeSidecarJSON(t, below, "https://beads.example", homeCA)
	if msg := sidecarCARefused(t, below); msg != "" {
		t.Errorf("a checkout at $HOME refused the user's CA under it: %s", msg)
	}

	atHome := filepath.Join(home, ".beads")
	writeSidecarJSON(t, atHome, "https://beads.example", homeCA)
	if sidecarCARefused(t, atHome) == "" {
		t.Error("a workspace at $HOME trusts a CA inside it")
	}
}

// TestSidecarCAFileBroadCheckoutDirs: the filesystem root is treated like
// $HOME (a checkout at / must not refuse every sidecar ca_file), and the
// default list names it.
func TestSidecarCAFileBroadCheckoutDirs(t *testing.T) {
	clearCAEnvironment(t)
	found := false
	for _, d := range broadCheckoutDirs() {
		if d == string(filepath.Separator) {
			found = true
		}
	}
	if !found {
		t.Errorf("broadCheckoutDirs() = %q, want it to name the filesystem root", broadCheckoutDirs())
	}

	root := secureTempDir(t)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := broadCheckoutDirs
	broadCheckoutDirs = func() []string { return []string{root} }
	t.Cleanup(func() { broadCheckoutDirs = prev })
	ca := filepath.Join(root, "etc", "ca.pem")
	writePEMAt(t, ca)
	beadsDir := filepath.Join(root, "work", "proj", ".beads")
	writeSidecarJSON(t, beadsDir, "https://beads.example", ca)
	if msg := sidecarCARefused(t, beadsDir); msg != "" {
		t.Errorf("a checkout at a broad directory refused a CA under it: %s", msg)
	}
}

// TestUnderSpecialFSCase: /proc and /dev match case-insensitively where the
// filesystem is case-insensitive.
func TestUnderSpecialFSCase(t *testing.T) {
	if !underSpecialFS("/dev/fd/0") || !underSpecialFS("/proc/self/cwd") || underSpecialFS("/devices/x") {
		t.Error("underSpecialFS misclassifies the exact-case prefixes")
	}
	insensitive := runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	if got := underSpecialFS("/DEV/fd/0"); got != insensitive {
		t.Errorf("underSpecialFS(/DEV/fd/0) = %t on %s, want %t", got, runtime.GOOS, insensitive)
	}
}

// TestDialOptionsForTargetAppliesSidecarSpellingCheck: the embedder door
// (Open, Handshake, OpenWith) refuses a sidecar ca_file not in clean form,
// as the CLI does.
func TestDialOptionsForTargetAppliesSidecarSpellingCheck(t *testing.T) {
	clearCAEnvironment(t)
	beadsDir := filepath.Join(secureTempDir(t), ".beads")
	outside := filepath.Join(secureTempDir(t), "ca.pem")
	writePEMAt(t, outside)
	writeSidecarJSON(t, beadsDir, "https://beads.example", outside+" ")
	target, err := LoadTarget(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DialWith(target, nil, DialOptionsForTarget(target, DialOptions{}))
	if err == nil || !strings.Contains(err.Error(), "will not trust it") {
		t.Errorf("DialWith(DialOptionsForTarget) with an unclean sidecar ca_file = %v, want the refusal", err)
	}
}

// TestTrustRootVetsASidecarTargetLikeTheDial: a caller that builds its own
// transport (bd's shared connection probe) asks CAFromSidecar whether the CA
// is a sidecar's, and TrustRoot gives the dial's own decision on it before
// anything is read or sent: a ca_file that reaches the workspace or its
// repository is refused, the user's own CA outside it is trusted, and
// BEADS_HTTP_CA_FILE takes over from a refused ca_file as it does on a dial.
func TestTrustRootVetsASidecarTargetLikeTheDial(t *testing.T) {
	clearCAEnvironment(t)
	repo := secureTempDir(t)
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	beadsDir := filepath.Join(repo, "sub", ".beads")
	inWorkspace := filepath.Join(beadsDir, "ca.pem")
	writePEMAt(t, inWorkspace)
	inRepo := filepath.Join(repo, "certs", "ca.pem")
	writePEMAt(t, inRepo)
	for _, caFile := range []string{inWorkspace, inRepo, beadsDir + "/./ca.pem", inWorkspace + " "} {
		writeSidecarJSON(t, beadsDir, "https://beads.example", caFile)
		target, err := LoadTarget(beadsDir)
		if err != nil {
			t.Fatal(err)
		}
		if !CAFromSidecar(target) {
			t.Errorf("CAFromSidecar(sidecar ca_file %q) = false", caFile)
		}
		if _, _, err := TrustRoot(target); err == nil || !strings.Contains(err.Error(), "will not trust it") {
			t.Errorf("TrustRoot(sidecar ca_file %q) = %v, want the dial's refusal", caFile, err)
		}
	}

	outside := filepath.Join(secureTempDir(t), "ca.pem")
	writePEMAt(t, outside)
	writeSidecarJSON(t, beadsDir, "https://beads.example", outside)
	target, err := LoadTarget(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if path, setting, err := TrustRoot(target); err != nil || path != outside || setting != "ca_file" {
		t.Errorf("TrustRoot(the user's own ca_file) = %q, %q, %v", path, setting, err)
	}

	writeSidecarJSON(t, beadsDir, "https://beads.example", inWorkspace)
	target, err = LoadTarget(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(CAFileEnv, "beads.example="+outside)
	if path, setting, err := TrustRoot(target); err != nil || path != outside || setting != CAFileEnv {
		t.Errorf("TrustRoot with %s over a refused ca_file = %q, %q, %v", CAFileEnv, path, setting, err)
	}
	clearCAEnvironment(t)

	// A CA a caller names in code (a --ca-file, a personal registration) is
	// not a sidecar's; no CA at all is the system roots.
	if CAFromSidecar(Target{BaseURL: target.BaseURL, CAFile: outside}) {
		t.Error("CAFromSidecar(a Target built in code) = true")
	}
	if path, setting, err := TrustRoot(Target{BaseURL: target.BaseURL}); path != "" || setting != "" || err != nil {
		t.Errorf("TrustRoot(no CA) = %q, %q, %v, want the system roots", path, setting, err)
	}
}
