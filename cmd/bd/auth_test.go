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
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// The bearers of the saved-login tests: one per source, so what the server
// received names the source it came from.
const (
	authSavedBearer = "saved-login-bearer-1f4c"
	authEnvBearer   = "env-rung-bearer-77d0"
	authFileBearer  = "file-rung-bearer-03b9"
)

// authWireServe answers the v0 handshake (or, with refuse, a challenged 401)
// and records the Authorization header of every request it receives.
func authWireServe(t *testing.T, refuse bool) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		if refuse {
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","request_id":"r1"}`)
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
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// authSaveURLLogin writes, in a private user configuration, the login
// bd remote login <url> saves for rawURL: the URL's default login, whose
// bearer is read from variable on every request (--token-env), or kept in
// bd's file store when variable is "". It returns the login's scope.
func authSaveURLLogin(t *testing.T, rawURL, variable, token string) string {
	t.Helper()
	isolateUserConfigDirs(t, t.TempDir())
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := httpclient.LoginScope(u)
	if err != nil {
		t.Fatal(err)
	}
	file, err := loginFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	const handle = "ACCTAUTHSTATUSACCTAUTHSTAT"
	account := remoteAccount{Env: variable}
	if variable != "" {
		t.Setenv(variable, token)
	} else {
		files := fileStore{dir: remoteSecretDir}
		if err := files.Set(keyringService(scope), handle, token); err != nil {
			t.Fatal(err)
		}
		account.Store = inFileStore
		prev := remoteSecrets
		remoteSecrets = &layeredStore{keychain: failingStore{err: errNoSessionBus}, file: files, stderr: io.Discard}
		t.Cleanup(func() { remoteSecrets = prev })
	}
	book := loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: {Default: handle, Accounts: map[string]remoteAccount{handle: account}}}}
	if err := book.save(file); err != nil {
		t.Fatal(err)
	}
	return scope
}

// authStatusJSON is the part of bd auth status --json these tests read.
type authStatusJSON struct {
	Active string `json:"active"`
	Rungs  []struct {
		Rung     string `json:"rung"`
		Shadowed bool   `json:"shadowed"`
	} `json:"rungs"`
	SavedLogin *struct {
		Scope string `json:"scope"`
		State string `json:"state"`
		Error string `json:"error"`
	} `json:"saved_login"`
	Error string `json:"error"`
	Check *struct {
		Accepted bool   `json:"accepted"`
		Status   int    `json:"status"`
		Detail   string `json:"detail"`
	} `json:"check"`
}

func (r authRun) mustNotPrint(t *testing.T, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(r.stdout, s) || strings.Contains(r.stderr, s) {
			t.Fatalf("a bearer was printed:\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
		}
	}
}

// TestAuthStatusReportsTheCredentialItSends: the credential bd auth status
// reports is the one --check puts on the wire. A login bd remote login saved
// for the server's URL is sent ahead of the ladder, as on every other
// command, so the report names it and marks the ladder's configured rungs as
// not reached; with BD_NO_PERSONAL_REMOTES set the login is not sent and the
// ladder's credential is reported and sent.
func TestAuthStatusReportsTheCredentialItSends(t *testing.T) {
	onWire := map[string]string{
		"saved_login":                  "Bearer " + authSavedBearer,
		httpclient.RungEnvToken:        "Bearer " + authEnvBearer,
		httpclient.RungCredentialsFile: "Bearer " + authFileBearer,
		httpclient.RungNone:            "",
	}
	fileSection := func(srv *httptest.Server) string {
		return "[127.0.0.1:" + srv.URL[strings.LastIndex(srv.URL, ":")+1:] + "]\npassword = " + authFileBearer + "\n"
	}
	cases := []struct {
		name string
		// setup configures the sources and returns the saved login's scope
		// ("" when none is saved).
		setup    func(t *testing.T, srv *httptest.Server) string
		active   string
		shadowed []string
	}{
		{"a saved login and BEADS_HTTP_TOKEN", func(t *testing.T, srv *httptest.Server) string {
			authEnv(t, "")
			t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authEnvBearer)
			return authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, "saved_login", []string{httpclient.RungEnvToken}},
		{"a saved login and the credentials file", func(t *testing.T, srv *httptest.Server) string {
			authEnv(t, fileSection(srv))
			return authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, "saved_login", []string{httpclient.RungCredentialsFile}},
		{"a saved login alone, kept in the file store", func(t *testing.T, srv *httptest.Server) string {
			authEnv(t, "")
			return authSaveURLLogin(t, srv.URL, "", authSavedBearer)
		}, "saved_login", nil},
		// A broken rung fails the ladder closed, but no request reaches it.
		{"a saved login and a broken BEADS_HTTP_TOKEN", func(t *testing.T, srv *httptest.Server) string {
			authEnv(t, "")
			t.Setenv(httpclient.TokenEnv, authEnvBearer) // unscoped: broken
			return authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, "saved_login", []string{httpclient.RungEnvToken}},
		{"BD_NO_PERSONAL_REMOTES: the ladder, not the saved login", func(t *testing.T, srv *httptest.Server) string {
			authEnv(t, "")
			t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authEnvBearer)
			authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
			t.Setenv(noPersonalRemotesEnv, "1")
			return ""
		}, httpclient.RungEnvToken, nil},
		{"the credentials file alone", func(t *testing.T, srv *httptest.Server) string {
			isolateUserConfigDirs(t, t.TempDir())
			authEnv(t, fileSection(srv))
			return ""
		}, httpclient.RungCredentialsFile, nil},
		{"none", func(t *testing.T, srv *httptest.Server) string {
			isolateUserConfigDirs(t, t.TempDir())
			authEnv(t, "")
			return ""
		}, httpclient.RungNone, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(noPersonalRemotesEnv, "")
			srv, seen := authWireServe(t, false)
			scope := tc.setup(t, srv)

			js := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
			js.mustNotPrint(t, authSavedBearer, authEnvBearer, authFileBearer)
			var got authStatusJSON
			if err := json.Unmarshal([]byte(js.stdout), &got); err != nil {
				t.Fatalf("--json: %v\n%s", err, js.stdout)
			}
			sent := seen()
			if len(sent) != 1 {
				t.Fatalf("--check sent %d requests, want 1", len(sent))
			}
			if want, ok := onWire[got.Active]; !ok || sent[0] != want {
				t.Fatalf("bd auth status reported %q, but the server received %q\n%s", got.Active, sent[0], js.stdout)
			}
			if got.Active != tc.active {
				t.Errorf("active = %q, want %q", got.Active, tc.active)
			}
			if js.code != 0 || got.Check == nil || !got.Check.Accepted {
				t.Errorf("exit %d, check %+v\n%s", js.code, got.Check, js.stdout)
			}
			switch {
			case scope == "" && got.SavedLogin != nil:
				t.Errorf("saved_login = %+v with no saved login sent", *got.SavedLogin)
			case scope != "" && (got.SavedLogin == nil || got.SavedLogin.Scope != scope || got.SavedLogin.State != httpclient.StateConfigured):
				t.Errorf("saved_login = %+v, want scope %q configured", got.SavedLogin, scope)
			}
			for _, r := range got.Rungs {
				if want := slices.Contains(tc.shadowed, r.Rung); r.Shadowed != want {
					t.Errorf("rung %s shadowed = %v, want %v", r.Rung, r.Shadowed, want)
				}
			}

			human := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
			human.mustNotPrint(t, authSavedBearer, authEnvBearer, authFileBearer)
			if sent := seen(); len(sent) != 2 || sent[1] != onWire[tc.active] {
				t.Errorf("the text run's --check sent %q, want %q", sent[1:], onWire[tc.active])
			}
			credential := map[string]string{
				"saved_login":                  "Credential:  the saved login for " + scope + " (bd remote login)\n",
				httpclient.RungEnvToken:        "Credential:  BEADS_HTTP_TOKEN (scoped to 127.0.0.1)\n",
				httpclient.RungCredentialsFile: "Credential:  the credentials file ",
				httpclient.RungNone:            "Credential:  none: no Authorization header is sent\n",
			}[tc.active]
			if human.code != 0 || !strings.Contains(human.stdout, credential) || !strings.Contains(human.stdout, "Check:       accepted") {
				t.Errorf("exit %d; text lacks %q:\n%s", human.code, credential, human.stdout)
			}
			if scope != "" && strings.Contains(human.stdout, "<- used") {
				t.Errorf("a ladder rung is marked as used under a saved login:\n%s", human.stdout)
			}
			if want := "\nLadder (not reached: the saved login is sent instead):\n"; (scope != "") != strings.Contains(human.stdout, want) {
				t.Errorf("text and %q disagree on whether the saved login is sent:\n%s", want, human.stdout)
			}
		})
	}
}

// TestAuthStatusCheckNamesARefusedSavedLogin: when the server refuses the
// saved login, --check says the saved login was refused, not a ladder rung.
func TestAuthStatusCheckNamesARefusedSavedLogin(t *testing.T) {
	t.Setenv(noPersonalRemotesEnv, "")
	srv, seen := authWireServe(t, true)
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authEnvBearer)
	scope := authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
	r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
	r.mustNotPrint(t, authSavedBearer, authEnvBearer)
	if r.code != 2 {
		t.Fatalf("exit = %d, want 2\n%s%s", r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "Check:       refused: ") || !strings.Contains(r.stdout, "(credential from the saved login for "+scope+")") || strings.Contains(r.stdout, "(credential from BEADS_HTTP_TOKEN)") {
		t.Errorf("the refusal does not name the saved login:\n%s", r.stdout)
	}
	// One request: a saved login is not refreshed after a 401.
	if sent := seen(); len(sent) != 1 || sent[0] != "Bearer "+authSavedBearer {
		t.Errorf("--check sent %q", sent)
	}
	js := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
	var got authStatusJSON
	if err := json.Unmarshal([]byte(js.stdout), &got); err != nil {
		t.Fatalf("--json: %v\n%s", err, js.stdout)
	}
	if js.code != 2 || got.Active != "saved_login" || got.Check == nil || got.Check.Status != 401 || !strings.Contains(got.Check.Detail, "the saved login for "+scope) {
		t.Errorf("exit %d\n%s", js.code, js.stdout)
	}
}

// TestAuthStatusReportsABrokenSavedLogin: a URL whose default login names an
// account the login book no longer holds fails every request, ladder or not.
// bd auth status says so and exits 1, and --check sends nothing, as for a
// broken rung.
func TestAuthStatusReportsABrokenSavedLogin(t *testing.T) {
	t.Setenv(noPersonalRemotesEnv, "")
	srv, seen := authWireServe(t, false)
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, "127.0.0.1="+authEnvBearer)
	scope := authSaveURLLogin(t, srv.URL, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
	file, err := loginFile()
	if err != nil {
		t.Fatal(err)
	}
	book, err := loadLoginBook(file)
	if err != nil {
		t.Fatal(err)
	}
	clear(book.Scopes[scope].Accounts)
	if err := book.save(file); err != nil {
		t.Fatal(err)
	}
	const why = "no login for account at this endpoint, run bd remote login again"
	r := runStatus(t, authStatusOptions{URL: srv.URL, Check: true})
	r.mustNotPrint(t, authSavedBearer, authEnvBearer)
	if r.code != 1 || !strings.Contains(r.stdout, "Credential:  error in the saved login for "+scope+" (bd remote login): "+why) || strings.Contains(r.stdout, "Check:") {
		t.Errorf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	// Nothing is sent, and the text says so: no "sent instead", and the
	// error line names the saved login.
	for _, want := range []string{
		"\nLadder (not reached: every request fails on the saved login first):\n",
		"\nError: bd fails every request to this server until the saved login is fixed.\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("text lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "sent instead") {
		t.Errorf("text says the broken login is sent:\n%s", r.stdout)
	}
	// Without --check too: the ladder's working rung does not hide it.
	if plain := runStatus(t, authStatusOptions{URL: srv.URL}); plain.code != 1 || !strings.Contains(plain.stdout, "until the saved login is fixed") {
		t.Errorf("without --check: exit %d\n%s%s", plain.code, plain.stdout, plain.stderr)
	}
	js := runStatus(t, authStatusOptions{URL: srv.URL, Check: true, JSON: true})
	var got authStatusJSON
	if err := json.Unmarshal([]byte(js.stdout), &got); err != nil {
		t.Fatalf("--json: %v\n%s", err, js.stdout)
	}
	if js.code != 1 || got.Active != "saved_login" || got.SavedLogin == nil || got.SavedLogin.State != httpclient.StateError || got.SavedLogin.Error != why || got.Error != why || got.Check != nil {
		t.Errorf("exit %d\n%s", js.code, js.stdout)
	}
	if sent := seen(); len(sent) != 0 {
		t.Errorf("--check sent %q for a login every request fails on", sent)
	}
}

// TestAuthSavedLoginFollowsPersonalBearer: bd auth status's account of the
// saved login (authSavedLoginFor) is personalBearer's choice, which is what
// every request's provider sends, in each state of the login book: no login
// is reported exactly when personalBearer leaves the request to the ladder, a
// broken login with the error personalBearer fails with, and a configured
// one when personalBearer yields its bearer.
func TestAuthSavedLoginFollowsPersonalBearer(t *testing.T) {
	const raw = "https://bd.example.com/team"
	base, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	book := func(t *testing.T, body string, mode os.FileMode) {
		t.Helper()
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T)
		base  *url.URL
		want  string // "" (none), configured or error
	}{
		{"no login book", func(t *testing.T) { isolateUserConfigDirs(t, t.TempDir()) }, base, ""},
		{"an empty login book", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `{"version":1,"scopes":{}}`, 0o600)
		}, base, ""},
		{"a login for another URL only", func(t *testing.T) {
			authSaveURLLogin(t, "https://other.example.com", "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, base, ""},
		{"a login without a URL default", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `{"version":1,"scopes":{"https://bd.example.com:443/team":{"accounts":{"ACCTNAMEDACCTNAMEDACCTNAME":{"token_env":"BD_TOKEN_AUTH_STATUS"}}}}}`, 0o600)
		}, base, ""},
		{"the URL default", func(t *testing.T) {
			authSaveURLLogin(t, raw, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, base, httpclient.StateConfigured},
		{"the URL default, with BD_NO_PERSONAL_REMOTES", func(t *testing.T) {
			authSaveURLLogin(t, raw, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
			t.Setenv(noPersonalRemotesEnv, "yes")
		}, base, ""},
		{"a URL default naming a removed account", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `{"version":1,"scopes":{"https://bd.example.com:443/team":{"default":"ACCTGONEACCTGONEACCTGONEAC","accounts":{}}}}`, 0o600)
		}, base, httpclient.StateError},
		{"an unreadable login book", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `not json`, 0o600)
		}, base, httpclient.StateError},
		{"a URL bd cannot scope a login to, beside a saved login", func(t *testing.T) {
			authSaveURLLogin(t, "https://other.example.com", "BD_TOKEN_AUTH_STATUS", authSavedBearer)
		}, &url.URL{Scheme: "https", Host: "bd.example.com", Path: "/team", RawQuery: "q=1"}, httpclient.StateError},
		// With no login saved anywhere, such a URL takes the ladder: the
		// login book is not asked for its scope.
		{"a URL bd cannot scope a login to, with no login book", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
		}, &url.URL{Scheme: "https", Host: "bd.example.com", Path: "/team", RawQuery: "q=1"}, ""},
		{"a URL bd cannot scope a login to, with an empty login book", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `{"version":1,"scopes":{}}`, 0o600)
		}, &url.URL{Scheme: "https", Host: "bd.example.com", Path: "/team", RawQuery: "q=1"}, ""},
	}
	if ownerChecked {
		cases = append(cases, struct {
			name  string
			setup func(t *testing.T)
			base  *url.URL
			want  string
		}{"a login book others can read", func(t *testing.T) {
			isolateUserConfigDirs(t, t.TempDir())
			book(t, `{"version":1,"scopes":{}}`, 0o644)
		}, base, httpclient.StateError})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(noPersonalRemotesEnv, "")
			tc.setup(t)
			got := authSavedLoginFor(tc.base)
			read := personalBearer(tc.base)
			if (got == nil) != (read == nil) {
				t.Fatalf("bd auth status reports %+v, but personalBearer returned a login: %v", got, read != nil)
			}
			state := ""
			if got != nil {
				state = got.State
			}
			if state != tc.want {
				t.Fatalf("state = %q, want %q (%+v)", state, tc.want, got)
			}
			if got == nil {
				return
			}
			value, err := read()
			switch got.State {
			case httpclient.StateError:
				if err == nil || err.Error() != got.Error {
					t.Errorf("reported error %q, personalBearer fails with %v", got.Error, err)
				}
			case httpclient.StateConfigured:
				if err != nil || value != authSavedBearer {
					t.Errorf("reported configured, personalBearer yields %v", err)
				}
			}
		})
	}
}

// TestAuthStatusRefusesASavedLoginOverPlaintext: a saved login for a
// plain-http server that is not loopback is refused before it is sent, like
// any credential bd would send there. bd auth status reports that refusal
// and exits 1, with or without --check, and sends nothing; a dial's request
// is refused the same way. BEADS_HTTP_ALLOW_INSECURE for the server lifts
// it, as for a ladder rung.
func TestAuthStatusRefusesASavedLoginOverPlaintext(t *testing.T) {
	const raw = "http://bd.example.com"
	t.Setenv(noPersonalRemotesEnv, "")
	authEnv(t, "")
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "")
	// A login book edited by hand: bd remote login itself refuses plain
	// http outside loopback.
	scope := authSaveURLLogin(t, raw, "BD_TOKEN_AUTH_STATUS", authSavedBearer)
	for _, check := range []bool{false, true} {
		r := runStatus(t, authStatusOptions{URL: raw, Check: check})
		r.mustNotPrint(t, authSavedBearer)
		if r.code != 1 || !strings.Contains(r.stdout, "Credential:  the saved login for "+scope+" (bd remote login)\n") || !strings.Contains(r.stdout, "plain http and not loopback") || strings.Contains(r.stdout, "Check:") {
			t.Errorf("--check=%v: exit %d\n%s%s", check, r.code, r.stdout, r.stderr)
		}
	}
	js := runStatus(t, authStatusOptions{URL: raw, JSON: true})
	var got struct {
		Active           string `json:"active"`
		PlaintextRefused bool   `json:"plaintext_refused"`
		Error            string `json:"error"`
	}
	if err := json.Unmarshal([]byte(js.stdout), &got); err != nil || js.code != 1 || got.Active != "saved_login" || !got.PlaintextRefused || !strings.Contains(got.Error, "plain http") {
		t.Errorf("--json: exit %d, %v\n%s", js.code, err, js.stdout)
	}
	// What bd auth status reports is what a request meets: the saved login
	// is refused before it is sent.
	target, _, err := authTarget(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := httpclient.DialWith(target, httpclient.NewBearerProvider(target.BaseURL), httpclient.DialOptions{})
	if err == nil {
		_, err = conn.ServerContext(context.Background())
	}
	if err == nil || !strings.Contains(err.Error(), "refusing to send a credential") {
		t.Errorf("a request with the saved login over plain http = %v, want the plaintext refusal", err)
	}
	// Granted for this server: no refusal.
	t.Setenv(httpclient.AllowInsecureCredentialEnv, "bd.example.com")
	if r := runStatus(t, authStatusOptions{URL: raw}); r.code != 0 || strings.Contains(r.stdout, "plain http") {
		t.Errorf("granted: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}
