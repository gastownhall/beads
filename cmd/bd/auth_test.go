package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token", error_description="`+authCanary+`"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"r1"}`)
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
		authEnv(t, "[api.example.com:443]\nmethod = client_credentials\nclient_id = svc\nclient_secret_file = /x/"+authCanary+"\n")
		r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
		r.mustNotLeak(t)
		if r.code != 1 {
			t.Errorf("exit = %d, want 1", r.code)
		}
		if !strings.Contains(r.stdout+r.stderr, `method "client_credentials" is not supported by this bd`) {
			t.Errorf("output does not name the unsupported method:\n%s%s", r.stdout, r.stderr)
		}
	})
	t.Run("unknown method with password warns and uses it", func(t *testing.T) {
		authEnv(t, "[api.example.com:443]\nmethod = helper\npassword = "+authCanary+"\n")
		r := runStatus(t, authStatusOptions{URL: "https://api.example.com"})
		r.mustNotLeak(t)
		if r.code != 0 {
			t.Errorf("exit = %d", r.code)
		}
		if !strings.Contains(r.stdout, `method "helper" is not supported by this bd`) || !strings.Contains(r.stdout, "Warning") {
			t.Errorf("no password-fallback warning:\n%s", r.stdout)
		}
	})
}

func TestAuthStatusJSONGolden(t *testing.T) {
	path := authEnv(t, "[api.example.com:443]\nmethod = helper\npassword = "+authCanary+"\n")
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
		for _, want := range []string{"refused", "BEADS_HTTP_TOKEN", `error="invalid_token"`} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("refusal lacks %q:\n%s", want, r.stdout)
			}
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
