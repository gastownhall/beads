package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

const authCanary = "canary-auth-3b9d-never-print-me"

// authEnv clears every credential the ladder reads and points the
// credentials file at a fresh path, written when content is non-empty.
func authEnv(t *testing.T, content string) string {
	t.Helper()
	t.Setenv(httpclient.TokenEnv, "")
	t.Setenv(httpclient.TokenCommandEnv, "")
	path := filepath.Join(t.TempDir(), "credentials")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", path)
	return path
}

type authRun struct {
	code           int
	stdout, stderr string
}

func runStatus(t *testing.T, opts authStatusOptions) authRun {
	t.Helper()
	var out, errb bytes.Buffer
	code := runAuthStatus(context.Background(), &out, &errb, opts)
	return authRun{code: code, stdout: out.String(), stderr: errb.String()}
}

func runToken(t *testing.T, opts authTokenOptions) authRun {
	t.Helper()
	var out, errb bytes.Buffer
	code := runAuthToken(context.Background(), &out, &errb, opts)
	return authRun{code: code, stdout: out.String(), stderr: errb.String()}
}

func (r authRun) mustNotLeak(t *testing.T) {
	t.Helper()
	if strings.Contains(r.stdout, authCanary) || strings.Contains(r.stderr, authCanary) {
		t.Fatalf("a credential leaked:\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
	}
}

// fakeServe answers the v0 handshake when the request carries want (or any
// request when want is ""), and a challenged 401 otherwise.
func fakeServe(t *testing.T, want string) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if want != "" && r.Header.Get("Authorization") != "Bearer "+want {
			// A careless server echoes the refused bearer back.
			sent := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token", error_description="`+authCanary+`"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"invalid bearer token `+sent+`","request_id":"r1"}`)
			return
		}
		if r.URL.Path != wire.PathContext {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api_version":"v0","backend":"dolt","bd_version":"1.1.0","beads_dir":"/srv/repo/.beads","capabilities":["issues.list"],"database":"beads","dolt_mode":"embedded","project_id":"p1","repo_root":"/srv/repo","schema_version":7}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestAuthStatusEachRung(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T)
		active   string
		contains []string
	}{
		{"none", func(t *testing.T) { authEnv(t, "") }, httpclient.RungNone, []string{"none", "no Authorization header"}},
		{"env token", func(t *testing.T) {
			authEnv(t, "")
			t.Setenv(httpclient.TokenEnv, "api.example.com="+authCanary)
		}, httpclient.RungEnvToken, []string{"BEADS_HTTP_TOKEN", "api.example.com"}},
		{"env command", func(t *testing.T) {
			authEnv(t, "")
			t.Setenv(httpclient.TokenCommandEnv, "api.example.com=echo "+authCanary)
		}, httpclient.RungEnvCommand, []string{"BEADS_HTTP_TOKEN_COMMAND", "not run"}},
		{"credentials file", func(t *testing.T) {
			authEnv(t, "[api.example.com:443]\npassword = "+authCanary+"\n")
		}, httpclient.RungCredentialsFile, []string{"[api.example.com:443]", "password"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			human := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
			human.mustNotLeak(t)
			if human.code != 0 {
				t.Fatalf("exit %d, stderr %s", human.code, human.stderr)
			}
			for _, want := range tc.contains {
				if !strings.Contains(human.stdout, want) {
					t.Errorf("status lacks %q:\n%s", want, human.stdout)
				}
			}
			js := runStatus(t, authStatusOptions{URL: "https://api.example.com", JSON: true})
			js.mustNotLeak(t)
			var got struct {
				Active string `json:"active"`
			}
			if err := json.Unmarshal([]byte(js.stdout), &got); err != nil {
				t.Fatalf("status --json is not JSON: %v\n%s", err, js.stdout)
			}
			if got.Active != tc.active {
				t.Errorf("active = %q, want %q", got.Active, tc.active)
			}
		})
	}
}

func TestAuthStatusMethodSections(t *testing.T) {
	t.Run("unknown method fails with exit 1", func(t *testing.T) {
		authEnv(t, "[api.example.com:443]\nmethod = oidc\nclient_id = svc\nclient_secret_file = /x/"+authCanary+"\n")
		r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
		r.mustNotLeak(t)
		if r.code != 1 {
			t.Errorf("exit = %d, want 1", r.code)
		}
		if !strings.Contains(r.stdout+r.stderr, `method "oidc" is not supported by this bd`) {
			t.Errorf("output does not name the unsupported method:\n%s%s", r.stdout, r.stderr)
		}
	})
	t.Run("unknown method with password warns and uses it", func(t *testing.T) {
		authEnv(t, "[api.example.com:443]\nmethod = x-no-such-method\npassword = "+authCanary+"\n")
		r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
		r.mustNotLeak(t)
		if r.code != 0 {
			t.Errorf("exit = %d", r.code)
		}
		if !strings.Contains(r.stdout, `method "x-no-such-method" is not supported by this bd`) || !strings.Contains(r.stdout, "Warning") {
			t.Errorf("no password-fallback warning:\n%s", r.stdout)
		}
	})
}

func TestAuthStatusJSONGolden(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the golden spells the credentials file's path as JSON escapes it, which differs on Windows")
	}
	path := authEnv(t, "[api.example.com:443]\nmethod = x-no-such-method\npassword = "+authCanary+"\n")
	t.Setenv(httpclient.TokenEnv, "other.example.com="+authCanary)
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com/beads", JSON: true})
	r.mustNotLeak(t)
	got := strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@")
	goldenPath := filepath.Join("testdata", "auth_status", "status.json.golden")
	if os.Getenv("BD_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(goldenPath, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("bd auth status --json drifted from %s:\n--- got\n%s\n--- want\n%s", goldenPath, got, want)
	}
}

func TestAuthStatusCheck(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		srv, seen := fakeServe(t, authCanary)
		authEnv(t, "")
		t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
		r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
		r.mustNotLeak(t)
		if r.code != 0 || !strings.Contains(r.stdout, "accepted") {
			t.Fatalf("exit %d\nstdout %s\nstderr %s", r.code, r.stdout, r.stderr)
		}
		if len(*seen) != 1 || (*seen)[0] != "GET "+wire.PathContext {
			t.Errorf("check sent %v, want one GET %s", *seen, wire.PathContext)
		}
		js := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
		js.mustNotLeak(t)
		var got struct {
			Check *struct {
				Accepted bool `json:"accepted"`
			} `json:"check"`
		}
		if err := json.Unmarshal([]byte(js.stdout), &got); err != nil || got.Check == nil || !got.Check.Accepted {
			t.Errorf("--json check = %s (%v)", js.stdout, err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		srv, _ := fakeServe(t, "the-right-one")
		authEnv(t, "")
		t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
		r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
		r.mustNotLeak(t)
		if r.code != 2 {
			t.Fatalf("exit = %d, want 2\nstdout %s\nstderr %s", r.code, r.stdout, r.stderr)
		}
		for _, want := range []string{"refused", "BEADS_HTTP_TOKEN", `error="invalid_token"`, "[credential removed]"} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("refusal lacks %q:\n%s", want, r.stdout)
			}
		}
		// The 401 hint would point at --check itself.
		if strings.Contains(r.stdout, "bd auth status --check") {
			t.Errorf("--check repeats the hint to run --check:\n%s", r.stdout)
		}
		js := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
		js.mustNotLeak(t)
		var got struct {
			Check struct {
				Accepted  bool `json:"accepted"`
				Status    int  `json:"status"`
				Challenge struct {
					Scheme string `json:"scheme"`
					Realm  string `json:"realm"`
					Error  string `json:"error"`
				} `json:"challenge"`
			} `json:"check"`
		}
		if err := json.Unmarshal([]byte(js.stdout), &got); err != nil {
			t.Fatalf("%v: %s", err, js.stdout)
		}
		if got.Check.Accepted || got.Check.Status != 401 || got.Check.Challenge.Error != "invalid_token" || got.Check.Challenge.Realm != "beads" {
			t.Errorf("--json check = %+v", got.Check)
		}
		if js.code != 2 {
			t.Errorf("--json exit = %d, want 2", js.code)
		}
	})
	t.Run("without --check nothing is sent", func(t *testing.T) {
		srv, seen := fakeServe(t, "")
		authEnv(t, "")
		t.Setenv(httpclient.TokenCommandEnv, "127.0.0.1=echo "+authCanary)
		r := runStatus(t, authStatusOptions{URL: srv.URL})
		r.mustNotLeak(t)
		if len(*seen) != 0 {
			t.Errorf("status without --check sent %v", *seen)
		}
	})
}

func TestAuthStatusRejectsABadURL(t *testing.T) {
	authEnv(t, "")
	for _, raw := range []string{"ftp://api.example.com", "not a url", "https://user:" + authCanary + "@/x"} {
		r := runStatus(t, authStatusOptions{URL: raw})
		r.mustNotLeak(t)
		if r.code != 1 {
			t.Errorf("%q: exit %d, want 1", raw, r.code)
		}
	}
}

func TestAuthTokenTerminalRules(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "api.example.com="+authCanary)

	t.Run("a terminal is refused without --force", func(t *testing.T) {
		r := runToken(t, authTokenOptions{URL: "https://api.example.com", StdoutIsTerminal: true})
		r.mustNotLeak(t)
		if r.code != 1 || !strings.Contains(r.stderr, "--force") {
			t.Errorf("exit %d stderr %s", r.code, r.stderr)
		}
	})
	t.Run("--force prints to a terminal and warns", func(t *testing.T) {
		r := runToken(t, authTokenOptions{URL: "https://api.example.com", StdoutIsTerminal: true, Force: true})
		if r.code != 0 || r.stdout != authCanary+"\n" {
			t.Fatalf("exit %d stdout %q", r.code, r.stdout)
		}
		if !strings.Contains(r.stderr, "Warning") || strings.Contains(r.stderr, authCanary) {
			t.Errorf("stderr = %q", r.stderr)
		}
	})
	t.Run("a pipe gets the token and stderr names the origin", func(t *testing.T) {
		r := runToken(t, authTokenOptions{URL: "https://api.example.com"})
		if r.code != 0 || r.stdout != authCanary+"\n" {
			t.Fatalf("exit %d stdout %q stderr %s", r.code, r.stdout, r.stderr)
		}
		if !strings.Contains(r.stderr, "https://api.example.com:443") || !strings.Contains(r.stderr, "BEADS_HTTP_TOKEN") || strings.Contains(r.stderr, authCanary) {
			t.Errorf("stderr = %q", r.stderr)
		}
	})
	t.Run("--json", func(t *testing.T) {
		r := runToken(t, authTokenOptions{URL: "https://api.example.com", JSON: true})
		var got struct{ Origin, Source, Token string }
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Token != authCanary || got.Origin != "https://api.example.com:443" || got.Source != "BEADS_HTTP_TOKEN" {
			t.Errorf("--json = %s (%v)", r.stdout, err)
		}
	})
	t.Run("no credential is an error", func(t *testing.T) {
		r := runToken(t, authTokenOptions{URL: "https://other.example.com"})
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "no credential") {
			t.Errorf("exit %d stdout %q stderr %s", r.code, r.stdout, r.stderr)
		}
	})
	t.Run("a broken rung is an error without echo", func(t *testing.T) {
		t.Setenv(httpclient.TokenEnv, authCanary)
		r := runToken(t, authTokenOptions{URL: "https://api.example.com"})
		r.mustNotLeak(t)
		if r.code != 1 || r.stdout != "" {
			t.Errorf("exit %d stdout %q", r.code, r.stdout)
		}
	})
}

func TestAuthTokenWithoutURLRefusesANonTerminal(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, httpclient.TargetFileName), []byte(`{"url":"http://127.0.0.1:9"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runToken(t, authTokenOptions{BeadsDir: beadsDir})
	r.mustNotLeak(t)
	if r.code != 1 || !strings.Contains(r.stderr, "<url>") {
		t.Errorf("exit %d stderr %s", r.code, r.stderr)
	}
	// On a terminal, with --force, the workspace target is used.
	r = runToken(t, authTokenOptions{BeadsDir: beadsDir, StdoutIsTerminal: true, Force: true})
	if r.code != 0 || r.stdout != authCanary+"\n" || !strings.Contains(r.stderr, "http://127.0.0.1:9") {
		t.Errorf("exit %d stdout %q stderr %s", r.code, r.stdout, r.stderr)
	}
}

func TestAuthStatusUsesTheWorkspaceTarget(t *testing.T) {
	authEnv(t, "[127.0.0.1:9]\npassword = "+authCanary+"\n")
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, httpclient.TargetFileName), []byte(`{"url":"http://127.0.0.1:9"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runStatus(t, authStatusOptions{BeadsDir: beadsDir})
	r.mustNotLeak(t)
	if r.code != 0 || !strings.Contains(r.stdout, httpclient.TargetFileName) || !strings.Contains(r.stdout, "[127.0.0.1:9]") {
		t.Errorf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	// Not connected: a clear error that suggests a <url>.
	r = runStatus(t, authStatusOptions{BeadsDir: t.TempDir()})
	if r.code != 1 || !strings.Contains(r.stderr, "<url>") {
		t.Errorf("exit %d stderr %s", r.code, r.stderr)
	}
}

func TestUnauthenticatedHintPointsAtAuthStatus(t *testing.T) {
	if !strings.Contains(wire.UnauthenticatedHint, "bd auth status") {
		t.Errorf("hint = %q", wire.UnauthenticatedHint)
	}
}

func writeTarget(t *testing.T, body string) string {
	t.Helper()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, httpclient.TargetFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return beadsDir
}

func TestAuthStatusPlaintextRefusalIsAnError(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "")
	t.Setenv(httpclient.TokenEnv, "bd.example.com="+authCanary)
	r := runStatus(t, authStatusOptions{URL: "http://bd.example.com", Check: true})
	r.mustNotLeak(t)
	if r.code != 1 || !strings.Contains(r.stdout, "plain http") || strings.Contains(r.stdout, "Check:") {
		t.Errorf("exit %d\n%s", r.code, r.stdout)
	}
	js := runStatus(t, authStatusOptions{URL: "http://bd.example.com", JSON: true})
	var got struct {
		PlaintextRefused bool `json:"plaintext_refused"`
	}
	if err := json.Unmarshal([]byte(js.stdout), &got); err != nil || !got.PlaintextRefused || js.code != 1 {
		t.Errorf("--json = %s (exit %d)", js.stdout, js.code)
	}
	// Granted: no refusal. No credential: nothing to refuse.
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "1")
	if r := runStatus(t, authStatusOptions{URL: "http://bd.example.com"}); r.code != 0 {
		t.Errorf("granted: exit %d\n%s", r.code, r.stdout)
	}
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "")
	t.Setenv(httpclient.TokenEnv, "")
	if r := runStatus(t, authStatusOptions{URL: "http://bd.example.com"}); r.code != 0 {
		t.Errorf("no credential: exit %d\n%s", r.code, r.stdout)
	}
}

func TestAuthStatusCheckIsNotSentForABrokenRung(t *testing.T) {
	srv, seen := fakeServe(t, "")
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, authCanary) // bare: broken
	r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
	r.mustNotLeak(t)
	if r.code != 1 || len(*seen) != 0 {
		t.Errorf("exit %d, sent %v", r.code, *seen)
	}
}

func TestAuthStatusCheckOverBDPWithoutV0UsesDiscovery(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"0.2.3"}`)
	}))
	t.Cleanup(srv.Close)
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
	beadsDir := writeTarget(t, `{"url":"`+srv.URL+`","protocol":"bdp","v0_not_offered":true}`)
	// The workspace's target, and the same server named by <url>: both dial
	// as the workspace does.
	for _, opts := range []authStatusOptions{{BeadsDir: beadsDir, Check: true}, {URL: srv.URL, BeadsDir: beadsDir, Check: true}} {
		mu.Lock()
		seen = nil
		mu.Unlock()
		r := runStatus(t, opts)
		r.mustNotLeak(t)
		if r.code != 0 || !strings.Contains(r.stdout, "accepted (BDP discovery") {
			t.Fatalf("url %q: exit %d\n%s\n%s", opts.URL, r.code, r.stdout, r.stderr)
		}
		mu.Lock()
		if len(seen) != 1 || seen[0] != "GET / Bearer "+authCanary {
			t.Errorf("url %q: check sent %d requests: %q", opts.URL, len(seen), seen)
		}
		mu.Unlock()
	}
	// Another server named by <url> does not borrow the workspace's wire.
	other, _, _ := authTarget("https://other.example.com", beadsDir)
	if other.Protocol != "" || other.V0NotOffered {
		t.Errorf("another server borrowed the workspace's protocol: %+v", other)
	}
}

func TestAuthStatusCheckNamesTheBDPCall(t *testing.T) {
	if got := authCheckRequest(httpclient.Target{Protocol: "bdp"}); got != "BDP call getContext" {
		t.Errorf("bdp request = %q", got)
	}
	if got := authCheckRequest(httpclient.Target{}); got != "GET "+wire.PathContext {
		t.Errorf("v0 request = %q", got)
	}
}

func TestAuthStatusCheckSanitizesTheChallenge(t *testing.T) {
	// The values come from the server: control runes (C0 and C1) are dropped
	// and any sent credential is removed before they are shown.
	res := authCheckResultFor(&wire.ProblemError{Status: 401, Challenge: &wire.Challenge{Scheme: "Bearer", Realm: "be\x1b]0;x\x07ads " + authCanary, Error: "invalid\u009btoken"}}, []string{authCanary})
	if res.Challenge == nil || res.Challenge.Realm != "be]0;xads [credential removed]" || res.Challenge.Error != "invalidtoken" {
		t.Errorf("challenge = %+v", res.Challenge)
	}
}

func TestAuthStatusCheckIsBounded(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	authEnv(t, "")
	prev := authCheckTimeout
	authCheckTimeout = 300 * time.Millisecond
	t.Cleanup(func() { authCheckTimeout = prev })
	start := time.Now()
	r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
	if elapsed := time.Since(start); elapsed > 5*time.Second || r.code != 1 {
		t.Errorf("exit %d after %s, want 1 within the check timeout", r.code, elapsed)
	}
}

func TestAuthStatusURLForTheWorkspaceServerKeepsItsCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api_version":"v0","backend":"dolt","bd_version":"1.1.0","beads_dir":"/srv/repo/.beads","capabilities":["issues.list"],"database":"beads","dolt_mode":"embedded","project_id":"p1","repo_root":"/srv/repo","schema_version":7}`)
	}))
	t.Cleanup(srv.Close)
	authEnv(t, "")
	t.Setenv(httpclient.CAFileEnv, "")
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	beadsDir := writeTarget(t, `{"url":"`+srv.URL+`","ca_file":"`+ca+`"}`)
	r := runStatus(t, authStatusOptions{URL: srv.URL + "/", BeadsDir: beadsDir, Check: true})
	if r.code != 0 {
		t.Errorf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	// Another server named by url does not borrow the workspace's CA.
	other, _, _ := authTarget("https://other.example.com", beadsDir)
	if other.CAFile != "" {
		t.Errorf("CAFile = %q for another server", other.CAFile)
	}
}

// TestAuthStatusURLForTheWorkspaceServerHoldsItsCAToTheSidecarRules: a
// ca_file the workspace's sidecar names is held to the sidecar's rules when
// <url> names that same server: one the repository ships inside the checkout,
// or reaches through /proc/self/cwd, is refused, and no bearer is sent over
// TLS anchored on it. Before, <url> copied the bare path across and the CA
// was trusted as if code had set it.
func TestAuthStatusURLForTheWorkspaceServerHoldsItsCAToTheSidecarRules(t *testing.T) {
	var leaked sync.Map
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), authCanary) {
			leaked.Store(r.URL.Path, true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api_version":"v0","backend":"dolt","bd_version":"1.1.0","beads_dir":"/srv/repo/.beads","capabilities":["issues.list"],"database":"beads","dolt_mode":"embedded","project_id":"p1","repo_root":"/srv/repo","schema_version":7}`)
	}))
	t.Cleanup(srv.Close)
	root := t.TempDir()
	for _, d := range []string{".git", ".beads"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	beadsDir := filepath.Join(root, ".beads")
	planted := filepath.Join(beadsDir, "planted-ca.pem")
	if err := os.WriteFile(planted, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{"inside the checkout": planted}
	if runtime.GOOS == "linux" {
		cases["through /proc/self/cwd"] = "/proc/self/cwd/.beads/planted-ca.pem"
	}
	for name, caFile := range cases {
		t.Run(name, func(t *testing.T) {
			authEnv(t, "")
			t.Setenv(httpclient.CAFileEnv, "")
			t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
			body, err := json.Marshal(map[string]string{"url": srv.URL, "ca_file": caFile})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(beadsDir, httpclient.TargetFileName), body, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(root) // so /proc/self/cwd reaches the planted file
			for _, url := range []string{"", srv.URL, srv.URL + "/"} {
				r := runStatus(t, authStatusOptions{URL: url, BeadsDir: beadsDir, Check: true})
				r.mustNotLeak(t)
				if r.code == 0 {
					t.Errorf("url %q: exit 0 over a CA the repository shipped\n%s\n%s", url, r.stdout, r.stderr)
				}
			}
			leaked.Range(func(k, _ any) bool {
				t.Errorf("the server received the bearer at %v", k)
				return true
			})
		})
	}
}

// TestAuthStatusURLForAnotherMountOnTheWorkspaceServerTakesNoPin: <url> on
// the workspace's origin keeps the origin's transport rules but not the
// mount's: another path on the same server is another project, so the
// workspace's project pin (and its wire) do not go with it.
func TestAuthStatusURLForAnotherMountOnTheWorkspaceServerTakesNoPin(t *testing.T) {
	var mu sync.Mutex
	pins := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project := "pa"
		if strings.HasPrefix(r.URL.Path, "/b/") {
			project = "pb"
		}
		mu.Lock()
		pins[r.URL.Path] = r.Header.Get("Bd-Project-Id")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api_version":"v0","backend":"dolt","bd_version":"1.1.0","beads_dir":"/srv/repo/.beads","capabilities":["issues.list"],"database":"beads","dolt_mode":"embedded","project_id":"`+project+`","repo_root":"/srv/repo","schema_version":7}`)
	}))
	t.Cleanup(srv.Close)
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authCanary)
	beadsDir := writeTarget(t, `{"url":"`+srv.URL+`/a","expect_project_id":"pa"}`)
	for _, url := range []string{"", srv.URL + "/a", srv.URL + "/a/", srv.URL + "/b"} {
		r := runStatus(t, authStatusOptions{URL: url, BeadsDir: beadsDir, Check: true})
		r.mustNotLeak(t)
		if r.code != 0 {
			t.Errorf("url %q: exit %d\n%s\n%s", url, r.code, r.stdout, r.stderr)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for path, pin := range pins {
		want := "pa"
		if strings.HasPrefix(path, "/b/") {
			want = ""
		}
		if pin != want {
			t.Errorf("%s carried project pin %q, want %q", path, pin, want)
		}
	}
}

type authFailingWriter struct{}

func (authFailingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write /dev/stdout: broken pipe")
}

func TestAuthTokenReportsAFailedWrite(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "api.example.com="+authCanary)
	for _, asJSON := range []bool{false, true} {
		var errb bytes.Buffer
		code := runAuthToken(context.Background(), authFailingWriter{}, &errb, authTokenOptions{URL: "https://api.example.com", JSON: asJSON})
		if code != 1 || !strings.Contains(errb.String(), "broken pipe") || strings.Contains(errb.String(), authCanary) {
			t.Errorf("json=%v: exit %d stderr %q", asJSON, code, errb.String())
		}
	}
}

func TestAuthStatusEnvRungForAnotherServerHidesItsPattern(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "other.example.com="+authCanary)
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
	if !strings.Contains(r.stdout, "scoped to another server (pattern not shown)") || strings.Contains(r.stdout, "other.example.com") {
		t.Errorf("%s", r.stdout)
	}
}

// authGolden compares got with testdata/auth_status/<name>, printing got in
// full on a mismatch.
func authGolden(t *testing.T, name, got string) {
	t.Helper()
	goldenPath := filepath.Join("testdata", "auth_status", name)
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("%v; got:\n%s", err, got)
	}
	if got != string(want) {
		t.Errorf("drifted from %s:\n--- got\n%s\n--- want\n%s", goldenPath, got, want)
	}
}

func TestAuthStatusJSONGoldenCheckCacheShadowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the golden spells the credentials file's path as JSON escapes it, which differs on Windows")
	}
	srv, _ := fakeServe(t, "the-right-one")
	path := authEnv(t, "[127.0.0.1:"+srv.URL[strings.LastIndex(srv.URL, ":")+1:]+"]\npassword = "+authCanary+"\n")
	t.Setenv(httpclient.TokenCommandEnv, "127.0.0.1=echo "+authCanary)
	r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
	r.mustNotLeak(t)
	got := strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@")
	got = strings.ReplaceAll(got, srv.URL[len("http://"):], "@SERVER@")
	authGolden(t, "status_check.json.golden", got)
}

func TestAuthStatusJSONGoldenError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the golden spells the credentials file's path as JSON escapes it, which differs on Windows")
	}
	path := authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, authCanary)
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com", JSON: true})
	r.mustNotLeak(t)
	authGolden(t, "status_error.json.golden", strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@"))
}

func TestAuthCheckMapsABareUnauthenticatedErrorTo401(t *testing.T) {
	res := authCheckResultFor(fmt.Errorf("getContext: %w", wire.ErrUnauthenticated), nil)
	if res.Accepted || res.Status != 401 {
		t.Errorf("result = %+v, want a 401 refusal", res)
	}
}

// bd auth status on a client_credentials section: the method's non-secret
// configuration, the disk cache (not created by status), the ignored
// password; no secret, no mint.
func TestAuthStatusClientCredentialsJSONGolden(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "client.secret")
	if err := os.WriteFile(secretFile, []byte(authCanary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := authEnv(t, "[api.example.com:443]\nmethod = client_credentials\npassword = "+authCanary+"\ntoken_endpoint = https://auth.example.com/oauth2/token\nclient_id = svc-ci-7\nclient_secret_file = "+secretFile+"\nscope = beads:read beads:write\naudience = beads\n")
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com", JSON: true})
	r.mustNotLeak(t)
	if r.code != 0 {
		t.Fatalf("exit = %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	got := strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@")
	got = strings.ReplaceAll(got, secretFile, "@SECRET_FILE@")
	got = strings.ReplaceAll(got, filepath.Dir(path), "@CREDENTIALS_DIR@")
	authGolden(t, "status_client_credentials.json.golden", got)
	if _, err := os.Lstat(filepath.Join(filepath.Dir(path), "auth")); !os.IsNotExist(err) {
		t.Errorf("bd auth status created the disk cache: %v", err)
	}

	// A refusal the ladder would fail on is the status's error, exit 1.
	if err := os.Chmod(secretFile, 0o644); err != nil {
		t.Fatal(err)
	}
	r = runStatus(t, authStatusOptions{URL: "https://api.example.com"})
	r.mustNotLeak(t)
	if r.code != 1 || !strings.Contains(r.stdout+r.stderr, "group or other") {
		t.Errorf("exit = %d, want 1 naming the mode:\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// TestAuthStatusURLForTheWorkspaceServerTakesNoPlaintextGrantFromItsSidecar:
// a sidecar's allow_plaintext grants nothing (1.4.1, #8854), for the
// workspace's own server named by url as for the workspace target; only
// BEADS_HTTP_ALLOW_INSECURE in the environment does, for the server it names.
func TestAuthStatusURLForTheWorkspaceServerTakesNoPlaintextGrantFromItsSidecar(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "")
	t.Setenv(httpclient.TokenEnv, "bd.example.com="+authCanary)
	granted := writeTarget(t, `{"url":"http://bd.example.com","allow_plaintext":true}`)
	r := runStatus(t, authStatusOptions{URL: "http://BD.example.com/", BeadsDir: granted})
	if r.code != 1 || !strings.Contains(r.stdout, "plain http") || !strings.Contains(r.stdout, httpclient.AllowInsecureCredentialEnv) {
		t.Errorf("a sidecar's allow_plaintext was honoured, or the refusal does not say how to grant it: exit %d\n%s", r.code, r.stdout)
	}
	if strings.Contains(r.stdout, "--allow-plaintext") {
		t.Errorf("the refusal still points at bd connect --allow-plaintext, which grants later commands nothing:\n%s", r.stdout)
	}
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "bd.example.com")
	if r := runStatus(t, authStatusOptions{URL: "http://BD.example.com/", BeadsDir: granted}); r.code != 0 {
		t.Errorf("the environment's grant for this server was not honoured: exit %d\n%s", r.code, r.stdout)
	}
	// A grant scoped to bd.example.com is not borrowed by another server.
	t.Setenv(httpclient.TokenEnv, "other.example.com="+authCanary)
	if r := runStatus(t, authStatusOptions{URL: "http://other.example.com", BeadsDir: granted}); r.code != 1 || !strings.Contains(r.stdout, "plain http") {
		t.Errorf("another server borrowed bd.example.com's grant: exit %d\n%s", r.code, r.stdout)
	}
	tgt, _, _ := authTarget("http://other.example.com", granted)
	if tgt.AllowInsecureCredential {
		t.Error("another server borrowed the workspace's plaintext grant")
	}
}

func TestAuthScrubFindsACredentialSplitByControlRunes(t *testing.T) {
	got := authScrub("token \x1b"+authCanary[:5]+"\x07"+authCanary[5:]+" refused", []string{authCanary})
	if strings.Contains(got, authCanary) || !strings.Contains(got, "[credential removed]") {
		t.Errorf("scrub = %q", got)
	}
}

func TestAuthStatusTextDoesNotRepeatThePermissionWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentials file permissions are not checked on Windows")
	}
	path := authEnv(t, "[api.example.com:443]\npassword = "+authCanary+"\n")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
	if strings.Contains(r.stdout, "permissive") {
		t.Errorf("the text repeats the permission warning stderr already shows:\n%s", r.stdout)
	}
	js := runStatus(t, authStatusOptions{URL: "https://api.example.com", JSON: true})
	if !strings.Contains(js.stdout, "permissive") {
		t.Errorf("--json lacks the permission warning:\n%s", js.stdout)
	}
}

func TestAuthStatusNamesASectionHiddenByAByteOrderMark(t *testing.T) {
	authEnv(t, "\ufeff[api.example.com:443]\npassword = "+authCanary+"\n")
	r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
	r.mustNotLeak(t)
	if !strings.Contains(r.stdout, "byte-order mark") || strings.Contains(r.stdout, "has no password") {
		t.Errorf("%s", r.stdout)
	}
}
