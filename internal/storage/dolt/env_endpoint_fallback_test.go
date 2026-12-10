package dolt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// Ports of the fake servers: E is the endpoint the environment names, D the
// one the project declares. Neither is a production port.
const (
	fbEnvPort      = 43101
	fbDeclaredPort = 43102
	fbDatabase     = "fallback_proj"
)

// fakeServers stands in for newServerMode: each endpoint answers an open
// with its own func, and every open is recorded with the config it got.
type fakeServers struct {
	endpoints map[string]func(*Config) (*DoltStore, error)
	calls     []Config
}

func newFakeServers() *fakeServers {
	return &fakeServers{endpoints: map[string]func(*Config) (*DoltStore, error){}}
}

func (f *fakeServers) at(host string, port int, answer func(*Config) (*DoltStore, error)) {
	f.endpoints[doltutil.ServerAddr(configfile.UnbracketHost(host), port)] = answer
}

func (f *fakeServers) open(_ context.Context, cfg *Config) (*DoltStore, error) {
	f.calls = append(f.calls, *cfg)
	addr := doltutil.ServerAddr(configfile.UnbracketHost(cfg.ServerHost), cfg.ServerPort)
	if answer, ok := f.endpoints[addr]; ok {
		return answer(cfg)
	}
	return nil, fmt.Errorf("fake: nothing listens at %s", addr)
}

// foreignProject answers like a server whose database belongs to another
// project: the identity gate's typed refusal.
func foreignProject(*Config) (*DoltStore, error) {
	return nil, projectIdentityMismatchError("own-project", "foreign-project", fbDatabase, false)
}

// ownProject answers like a server holding this project's database.
func ownProject(cfg *Config) (*DoltStore, error) {
	return &DoltStore{database: cfg.Database, cfg: cfg}, nil
}

// isolateFallbackEnv clears every ambient endpoint, shared-server and
// credential setting the fallback could read, and points the credentials
// file and endpoint-trust pins at private temporary paths.
func isolateFallbackEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT", "BEADS_DOLT_SERVER_HOST",
		"BEADS_DOLT_SERVER_SOCKET", "BEADS_DOLT_SHARED_SERVER", "BEADS_DOLT_PASSWORD",
		"BEADS_DOLT_SERVER_USER", "BEADS_DOLT_CREDENTIAL_COMMAND", "BEADS_PRODUCTION_PORT",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BEADS_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
}

// fallbackProject makes a .beads directory holding meta as metadata.json
// (none when nil) and yaml as config.yaml (none when empty).
func fallbackProject(t *testing.T, meta *configfile.Config, yaml string) string {
	t.Helper()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if meta != nil {
		if err := meta.Save(beadsDir); err != nil {
			t.Fatalf("save metadata.json: %v", err)
		}
	}
	if yaml != "" {
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return beadsDir
}

// envEndpointConfig is cfg as New resolves it for a session whose
// BEADS_DOLT_SERVER_PORT names E.
func envEndpointConfig(beadsDir string) *Config {
	return &Config{
		Path:             filepath.Join(beadsDir, "dolt"),
		BeadsDir:         beadsDir,
		Database:         fbDatabase,
		ServerHost:       "127.0.0.1",
		ServerPort:       fbEnvPort,
		ServerPortSource: doltserver.PortSourceEnv,
		ServerUser:       "root",
	}
}

func TestProjectIdentityMismatchTyped(t *testing.T) {
	for _, openedByInit := range []bool{false, true} {
		err := projectIdentityMismatchError("own", "foreign", fbDatabase, openedByInit)
		var mismatch *projectIdentityMismatch
		if !errors.As(err, &mismatch) {
			t.Fatalf("openedByInit=%v: refusal %T is not a *projectIdentityMismatch", openedByInit, err)
		}
		if !errors.As(fmt.Errorf("open: %w", err), &mismatch) {
			t.Fatalf("openedByInit=%v: a wrapped refusal is not classified", openedByInit)
		}
	}
	// The global database's refusal and text that merely quotes the phrase
	// are not the typed refusal.
	var mismatch *projectIdentityMismatch
	if errors.As(globalProjectIdentityMismatchError("a", "b"), &mismatch) {
		t.Fatal("GLOBAL PROJECT IDENTITY MISMATCH classified as the project refusal")
	}
	if errors.As(errors.New("PROJECT IDENTITY MISMATCH — refusing to connect"), &mismatch) {
		t.Fatal("an untyped error quoting the refusal classified as the refusal")
	}
}

// TestOpenWithEnvEndpointFallback_UsesDeclaredEndpoint is the regression for
// bd-wwnw0a: E serves another project's database, the project declares D,
// which serves its own. The open tries E, then D, and returns D's store.
func TestOpenWithEnvEndpointFallback_UsesDeclaredEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		meta     *configfile.Config
		yaml     string
		wantHost string
	}{
		{
			name:     "metadata.json host and port",
			meta:     &configfile.Config{ProjectID: "own-project", DoltMode: "server", DoltServerHost: "127.0.0.2", DoltServerPort: fbDeclaredPort},
			wantHost: "127.0.0.2",
		},
		{
			name:     "metadata.json bare port dials loopback",
			meta:     &configfile.Config{ProjectID: "own-project", DoltMode: "server", DoltServerPort: fbDeclaredPort},
			wantHost: "127.0.0.1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			beadsDir := fallbackProject(t, tc.meta, tc.yaml)
			servers := newFakeServers()
			servers.at("127.0.0.1", fbEnvPort, foreignProject)
			servers.at(tc.wantHost, fbDeclaredPort, ownProject)
			cfg := envEndpointConfig(beadsDir)
			var notes bytes.Buffer

			store, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &notes)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if len(servers.calls) != 2 {
				t.Fatalf("opens = %d, want 2 (E then D)", len(servers.calls))
			}
			if got := servers.calls[0].ServerPort; got != fbEnvPort {
				t.Errorf("first open port = %d, want E %d", got, fbEnvPort)
			}
			if store == nil || store.cfg == nil || store.cfg.ServerPort != fbDeclaredPort {
				t.Fatalf("returned store is not D's: %+v", store)
			}
			// bd serve builds its provider from this, not from a second
			// resolution that would put E first again.
			if conn, ok := store.DeclaredEndpointConnection(); !ok || conn.Host != tc.wantHost || conn.Port != fbDeclaredPort {
				t.Errorf("store's declared-endpoint connection = %s:%d (ok=%v), want D %s:%d", conn.Host, conn.Port, ok, tc.wantHost, fbDeclaredPort)
			}
			if cfg.ServerHost != tc.wantHost || cfg.ServerPort != fbDeclaredPort {
				t.Errorf("caller config endpoint = %s:%d, want D %s:%d", cfg.ServerHost, cfg.ServerPort, tc.wantHost, fbDeclaredPort)
			}
			if cfg.ServerPortSource == doltserver.PortSourceEnv {
				t.Errorf("caller config still records the env as the port source")
			}
			note := notes.String()
			for _, want := range []string{
				doltutil.ServerAddr("127.0.0.1", fbEnvPort),
				doltutil.ServerAddr(tc.wantHost, fbDeclaredPort),
			} {
				if !strings.Contains(note, want) {
					t.Errorf("note %q does not name %s", note, want)
				}
			}
			if strings.Count(note, "\n") != 1 {
				t.Errorf("note is not one line: %q", note)
			}
		})
	}
}

// TestDeclaredEndpointRetryConfig pins which declaration the fallback
// dials: a valid config.yaml dolt.port before metadata.json
// dolt_server_port; metadata.json dolt_server_host before config.yaml
// dolt.host before loopback; and no environment, port-file or Dolt
// listener.port value counts as a declaration.
func TestDeclaredEndpointRetryConfig(t *testing.T) {
	type want struct {
		ok     bool
		host   string
		port   int
		source doltserver.PortSource
	}
	none := want{}
	for _, tc := range []struct {
		name  string
		meta  *configfile.Config
		yaml  string
		setup func(t *testing.T, beadsDir string)
		want  want
	}{
		{
			name: "config.yaml host and port",
			yaml: "dolt.host: 127.0.0.3\ndolt.port: 43102\n",
			want: want{true, "127.0.0.3", 43102, doltserver.PortSourceConfigYaml},
		},
		{
			name: "config.yaml nested form",
			yaml: "dolt:\n  host: 127.0.0.3\n  port: 43102\n",
			want: want{true, "127.0.0.3", 43102, doltserver.PortSourceConfigYaml},
		},
		{
			name: "config.yaml bare port dials loopback",
			yaml: "dolt.port: 43102\n",
			want: want{true, "127.0.0.1", 43102, doltserver.PortSourceConfigYaml},
		},
		{
			name: "metadata.json only",
			meta: &configfile.Config{DoltServerHost: "127.0.0.4", DoltServerPort: 43103},
			want: want{true, "127.0.0.4", 43103, doltserver.PortSourceMetadataJSON},
		},
		{
			name: "config.yaml port outranks metadata.json port; metadata.json host outranks config.yaml host",
			meta: &configfile.Config{DoltServerHost: "127.0.0.4", DoltServerPort: 43103},
			yaml: "dolt.host: 127.0.0.3\ndolt.port: 43102\n",
			want: want{true, "127.0.0.4", 43102, doltserver.PortSourceConfigYaml},
		},
		{
			name: "config.yaml host with a metadata.json port",
			meta: &configfile.Config{DoltServerPort: 43103},
			yaml: "dolt.host: 127.0.0.3\n",
			want: want{true, "127.0.0.3", 43103, doltserver.PortSourceMetadataJSON},
		},
		{
			name: "bracketed IPv6 host is unbracketed",
			yaml: "dolt.host: '[::1]'\ndolt.port: 43102\n",
			want: want{true, "::1", 43102, doltserver.PortSourceConfigYaml},
		},
		{
			name: "malformed config.yaml port falls to metadata.json",
			meta: &configfile.Config{DoltServerPort: 43103},
			yaml: "dolt.port: not-a-port\n",
			want: want{true, "127.0.0.1", 43103, doltserver.PortSourceMetadataJSON},
		},
		{
			name: "out-of-range config.yaml port alone is no declaration",
			yaml: "dolt.port: 70000\n",
			want: none,
		},
		{
			name: "out-of-range metadata.json port is no declaration",
			meta: &configfile.Config{DoltServerPort: 70000},
			want: none,
		},
		{
			name: "host alone is no declaration",
			meta: &configfile.Config{DoltServerHost: "127.0.0.4"},
			yaml: "dolt.host: 127.0.0.3\n",
			want: none,
		},
		{
			name: "nothing declared",
			want: none,
		},
		{
			name: "environment endpoint is no declaration",
			setup: func(t *testing.T, _ string) {
				t.Setenv("BEADS_DOLT_SERVER_PORT", "43104")
				t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.9")
			},
			want: none,
		},
		{
			name: "environment host does not replace the declared host",
			meta: &configfile.Config{DoltServerPort: 43103},
			setup: func(t *testing.T, _ string) {
				t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.9")
			},
			want: want{true, "127.0.0.1", 43103, doltserver.PortSourceMetadataJSON},
		},
		{
			name: "port file is no declaration",
			setup: func(t *testing.T, beadsDir string) {
				if err := os.WriteFile(filepath.Join(beadsDir, doltserver.PortFileName), []byte("43105"), 0o600); err != nil {
					t.Fatal(err)
				}
				if p := doltserver.ReadPortFile(beadsDir); p != 43105 {
					t.Fatalf("fixture: port file reads %d, want 43105", p)
				}
			},
			want: none,
		},
		{
			name: "Dolt listener.port is no declaration",
			setup: func(t *testing.T, beadsDir string) {
				doltDir := filepath.Join(beadsDir, "dolt")
				if err := os.MkdirAll(doltDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(doltDir, "config.yaml"), []byte("listener:\n  port: 43106\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if p := doltserver.DoltConfigYamlPort(beadsDir); p != 43106 {
					t.Fatalf("fixture: listener.port reads %d, want 43106", p)
				}
			},
			want: none,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			beadsDir := fallbackProject(t, tc.meta, tc.yaml)
			if tc.setup != nil {
				tc.setup(t, beadsDir)
			}
			first := envEndpointConfig(beadsDir)
			retry, _, ok := declaredEndpointRetryConfig(first)
			if ok != tc.want.ok {
				t.Fatalf("declared endpoint found = %v, want %v (retry %+v)", ok, tc.want.ok, retry)
			}
			if !ok {
				return
			}
			if retry.ServerHost != tc.want.host || retry.ServerPort != tc.want.port || retry.ServerPortSource != tc.want.source {
				t.Errorf("retry endpoint = %s:%d (%s), want %s:%d (%s)",
					retry.ServerHost, retry.ServerPort, retry.ServerPortSource,
					tc.want.host, tc.want.port, tc.want.source)
			}
			if retry.BeadsDir != beadsDir {
				t.Errorf("retry BeadsDir = %q, want %q", retry.BeadsDir, beadsDir)
			}
		})
	}
}

// TestOpenWithEnvEndpointFallback_FailedRetryKeepsOriginalRefusal pins the
// failure contract: whatever stops the retry on D, the open returns E's own
// refusal, the identical error with its message unchanged, prints no note
// and leaves the caller's config on E.
func TestOpenWithEnvEndpointFallback_FailedRetryKeepsOriginalRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared func(*Config) (*DoltStore, error)
	}{
		{"declared endpoint serves another project too", func(*Config) (*DoltStore, error) {
			return nil, projectIdentityMismatchError("own-project", "third-project", fbDatabase, false)
		}},
		{"declared endpoint unreachable", nil},
		{"declared endpoint lacks the database", func(*Config) (*DoltStore, error) {
			return nil, errors.New("database not found: " + fbDatabase)
		}},
		{"schema failure on the declared endpoint", func(*Config) (*DoltStore, error) {
			return nil, errors.New("failed to initialize schema: boom")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			beadsDir := fallbackProject(t, &configfile.Config{ProjectID: "own-project", DoltServerPort: fbDeclaredPort}, "")
			var original error
			servers := newFakeServers()
			servers.at("127.0.0.1", fbEnvPort, func(cfg *Config) (*DoltStore, error) {
				_, original = foreignProject(cfg)
				return nil, original
			})
			if tc.declared != nil {
				servers.at("127.0.0.1", fbDeclaredPort, tc.declared)
			}
			cfg := envEndpointConfig(beadsDir)
			var notes bytes.Buffer

			store, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &notes)
			if store != nil {
				t.Fatalf("open returned a store: %+v", store)
			}
			if len(servers.calls) != 2 {
				t.Fatalf("opens = %d, want 2 (E then D)", len(servers.calls))
			}
			if err != original { //nolint:errorlint // the identical error object is the contract
				t.Fatalf("open error = %v, want E's original refusal %v", err, original)
			}
			if err.Error() != projectIdentityMismatchError("own-project", "foreign-project", fbDatabase, false).Error() {
				t.Errorf("refusal text changed:\n%s", err)
			}
			if notes.Len() != 0 {
				t.Errorf("failed fallback printed %q", notes.String())
			}
			if cfg.ServerPort != fbEnvPort || cfg.ServerPortSource != doltserver.PortSourceEnv {
				t.Errorf("caller config moved to %s:%d (%s) on a failed fallback", cfg.ServerHost, cfg.ServerPort, cfg.ServerPortSource)
			}
		})
	}
}

// TestOpenWithEnvEndpointFallback_OpensOnce pins when there is no retry: the
// first open's result is returned as is, after exactly one open, unless the
// open was refused as another project's database, on a port the environment
// named, in a plain server-mode open, with a different declared endpoint.
func TestOpenWithEnvEndpointFallback_OpensOnce(t *testing.T) {
	declares := &configfile.Config{ProjectID: "own-project", DoltServerPort: fbDeclaredPort}
	generic := errors.New("dial tcp 127.0.0.1:43101: connection refused")
	for _, tc := range []struct {
		name   string
		meta   *configfile.Config
		yaml   string
		setup  func(t *testing.T)
		edit   func(cfg *Config)
		answer func(*Config) (*DoltStore, error)
	}{
		{name: "successful open", meta: declares, answer: ownProject},
		{name: "unrelated failure", meta: declares, answer: func(*Config) (*DoltStore, error) { return nil, generic }},
		{name: "untyped error quoting the refusal", meta: declares, answer: func(*Config) (*DoltStore, error) {
			return nil, errors.New("PROJECT IDENTITY MISMATCH — refusing to connect")
		}},
		{name: "global identity refusal", meta: declares, answer: func(*Config) (*DoltStore, error) {
			return nil, globalProjectIdentityMismatchError("global-a", "global-b")
		}},
		{name: "caller-explicit port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceCallerExplicit }},
		{name: "port-file port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourcePortFile }},
		{name: "Dolt listener.port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceDoltConfigYaml }},
		{name: "config.yaml port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceConfigYaml }},
		{name: "metadata.json port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceMetadataJSON }},
		{name: "external-host default port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceExternalHostDefault }},
		{name: "shared-server default port", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceSharedServerDefault }},
		{name: "unset port source", meta: declares, edit: func(c *Config) { c.ServerPortSource = doltserver.PortSourceUnset }},
		{name: "env host with a non-env port", meta: declares,
			setup: func(t *testing.T) { t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.1") },
			edit:  func(c *Config) { c.ServerPortSource = doltserver.PortSourceCallerExplicit }},
		{name: "socket the first open cleared", meta: declares,
			edit: func(c *Config) { c.ServerSocket = "/nonexistent/dolt.sock" },
			answer: func(c *Config) (*DoltStore, error) {
				c.ServerSocket = "" // as newServerMode's TCP fallback does
				return foreignProject(c)
			}},
		{name: "gateway", meta: declares, edit: func(c *Config) { c.Gateway = true }},
		{name: "proxied server", meta: declares, edit: func(c *Config) { c.ProxiedServer = true }},
		{name: "bd init's open", meta: declares, answer: func(c *Config) (*DoltStore, error) {
			return nil, projectIdentityMismatchError("own-project", "foreign-project", fbDatabase, true)
		}, edit: func(c *Config) { c.OpenedByInit = true }},
		{name: "shared-server port", meta: declares, edit: func(c *Config) { c.ServerPortSharedServer = true }},
		{name: "shared-server mode from the environment", meta: declares,
			setup: func(t *testing.T) { t.Setenv("BEADS_DOLT_SHARED_SERVER", "1") }},
		{name: "shared-server mode from the project's config.yaml", meta: declares, yaml: "dolt.shared-server: true\n"},
		{name: "global database", meta: declares, edit: func(c *Config) { c.Database = doltserver.GlobalDatabaseName }},
		{name: "nothing declared", meta: &configfile.Config{ProjectID: "own-project"}},
		{name: "declared endpoint is the env's own", meta: &configfile.Config{ProjectID: "own-project", DoltServerPort: fbEnvPort}},
		{name: "declared endpoint is the env's own, bracketed",
			meta: &configfile.Config{ProjectID: "own-project", DoltServerHost: "[::1]", DoltServerPort: fbEnvPort},
			edit: func(c *Config) { c.ServerHost = "::1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			if tc.setup != nil {
				tc.setup(t)
			}
			beadsDir := fallbackProject(t, tc.meta, tc.yaml)
			cfg := envEndpointConfig(beadsDir)
			if tc.edit != nil {
				tc.edit(cfg)
			}
			answer := tc.answer
			if answer == nil {
				answer = foreignProject
			}
			var firstStore *DoltStore
			var firstErr error
			servers := newFakeServers()
			record := func(c *Config) (*DoltStore, error) {
				firstStore, firstErr = answer(c)
				return firstStore, firstErr
			}
			servers.at(cfg.ServerHost, cfg.ServerPort, record)
			servers.at("127.0.0.1", fbDeclaredPort, ownProject)
			var notes bytes.Buffer

			store, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &notes)
			if len(servers.calls) != 1 {
				t.Fatalf("opens = %d, want 1", len(servers.calls))
			}
			if store != firstStore || err != firstErr { //nolint:errorlint // the identical result is the contract
				t.Fatalf("open = (%p, %v), want the first open's (%p, %v)", store, err, firstStore, firstErr)
			}
			if notes.Len() != 0 {
				t.Errorf("printed %q", notes.String())
			}
			if _, ok := store.DeclaredEndpointConnection(); ok {
				t.Error("a store that did not fall back reports a declared-endpoint connection")
			}
		})
	}
}

// TestOpenWithEnvEndpointFallback_EligibleRefusals pins the opens that do
// retry: a port from BEADS_DOLT_SERVER_PORT or the legacy BEADS_DOLT_PORT,
// as New's port rule resolves it, and a typed refusal wrapped in context.
func TestOpenWithEnvEndpointFallback_EligibleRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		envVar  string
		wrapped bool
	}{
		{"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_SERVER_PORT", false},
		{"legacy BEADS_DOLT_PORT", "BEADS_DOLT_PORT", false},
		{"wrapped refusal", "BEADS_DOLT_SERVER_PORT", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			t.Setenv(tc.envVar, fmt.Sprint(fbEnvPort))
			beadsDir := fallbackProject(t, &configfile.Config{ProjectID: "own-project", DoltServerPort: fbDeclaredPort}, "")
			cfg := &Config{Path: filepath.Join(beadsDir, "dolt"), BeadsDir: beadsDir, Database: fbDatabase, ServerHost: "127.0.0.1"}
			ResolveServerPort(cfg)
			if cfg.ServerPort != fbEnvPort || cfg.ServerPortSource != doltserver.PortSourceEnv {
				t.Fatalf("fixture: port rule gave %d (%s), want %d (env)", cfg.ServerPort, cfg.ServerPortSource, fbEnvPort)
			}
			servers := newFakeServers()
			servers.at("127.0.0.1", fbEnvPort, func(c *Config) (*DoltStore, error) {
				_, err := foreignProject(c)
				if tc.wrapped {
					err = fmt.Errorf("open store: %w", err)
				}
				return nil, err
			})
			servers.at("127.0.0.1", fbDeclaredPort, ownProject)

			store, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &bytes.Buffer{})
			if err != nil || store == nil {
				t.Fatalf("open = (%v, %v), want D's store", store, err)
			}
			if len(servers.calls) != 2 {
				t.Fatalf("opens = %d, want 2", len(servers.calls))
			}
		})
	}
}

// TestFallbackIdentityVerdict pins the identity gate's two modes: an
// ordinary open keeps every soft-skip, the declared-endpoint retry's strict
// check passes only on equal nonempty project IDs.
func TestFallbackIdentityVerdict(t *testing.T) {
	readErr := errors.New("table not found: metadata")
	for _, tc := range []struct {
		name              string
		localID, dbID     string
		dbErr             error
		normal, strictErr func(error) bool
	}{
		{"matching IDs", "own", "own", nil, isNil, isNil},
		{"foreign database", "own", "foreign", nil, isMismatch, isMismatch},
		{"no local project ID", "", "own", nil, isNil, isUnproven},
		{"empty database ID", "own", "", nil, isNil, isUnproven},
		{"database ID unreadable", "own", "", readErr, isNil, isUnproven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := projectIdentityVerdict(tc.localID, tc.dbID, tc.dbErr, false, fbDatabase, false); !tc.normal(err) {
				t.Errorf("ordinary open verdict = %v", err)
			}
			if err := projectIdentityVerdict(tc.localID, tc.dbID, tc.dbErr, true, fbDatabase, false); !tc.strictErr(err) {
				t.Errorf("strict verdict = %v", err)
			}
		})
	}
}

func isNil(err error) bool { return err == nil }

func isMismatch(err error) bool {
	var mismatch *projectIdentityMismatch
	return errors.As(err, &mismatch)
}

func isUnproven(err error) bool { return errors.Is(err, errProjectIdentityUnproven) }

// TestOpenWithEnvEndpointFallback_RetryNeverProvisions pins the retry's own
// flags: it requires a proven identity and may neither create the database
// nor start a server, whatever the first open allowed; none of that leaks
// into the caller's config.
func TestOpenWithEnvEndpointFallback_RetryNeverProvisions(t *testing.T) {
	isolateFallbackEnv(t)
	beadsDir := fallbackProject(t, &configfile.Config{ProjectID: "own-project", DoltServerPort: fbDeclaredPort}, "")
	servers := newFakeServers()
	servers.at("127.0.0.1", fbEnvPort, foreignProject)
	servers.at("127.0.0.1", fbDeclaredPort, ownProject)
	cfg := envEndpointConfig(beadsDir)
	cfg.CreateIfMissing = true
	cfg.AutoStart = true
	cfg.ServerTLS = true
	cfg.ReadOnly = true

	if _, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &bytes.Buffer{}); err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(servers.calls) != 2 {
		t.Fatalf("opens = %d, want 2", len(servers.calls))
	}
	retry := servers.calls[1]
	if retry.CreateIfMissing || retry.AutoStart || !retry.DisableAutoStart {
		t.Errorf("retry may provision: CreateIfMissing=%v AutoStart=%v DisableAutoStart=%v",
			retry.CreateIfMissing, retry.AutoStart, retry.DisableAutoStart)
	}
	if !retry.requireProvenProjectIdentity {
		t.Error("retry does not require a proven project identity")
	}
	if !retry.ServerTLS || !retry.ReadOnly || retry.Database != fbDatabase {
		t.Errorf("retry dropped unrelated settings: TLS=%v ReadOnly=%v Database=%q", retry.ServerTLS, retry.ReadOnly, retry.Database)
	}
	if servers.calls[0].requireProvenProjectIdentity {
		t.Error("first open required a proven identity")
	}
	if !cfg.CreateIfMissing || !cfg.AutoStart || cfg.DisableAutoStart || cfg.requireProvenProjectIdentity {
		t.Errorf("retry-only flags leaked into the caller's config: %+v", cfg)
	}
}

// TestOpenWithEnvEndpointFallback_DeclaredEndpointCredentials pins the
// credentials the retry presents: the project's metadata.json user (else the
// default) and the credentials-file password for D's host:port, never the
// original open's user or password, BEADS_DOLT_PASSWORD,
// BEADS_DOLT_SERVER_USER or a credential command's output.
func TestOpenWithEnvEndpointFallback_DeclaredEndpointCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metaUser string
		creds    string
		wantUser string
		wantPass string
	}{
		{
			name:     "metadata user and D's credentials-file password",
			metaUser: "proj-user",
			creds:    "[127.0.0.1:43101]\npassword=e-file-pass\n\n[127.0.0.1:43102]\npassword=d-file-pass\n",
			wantUser: "proj-user",
			wantPass: "d-file-pass",
		},
		{
			name:     "default user and no password when D has no entry",
			creds:    "[127.0.0.1:43101]\npassword=e-file-pass\n",
			wantUser: configfile.DefaultDoltServerUser,
			wantPass: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			t.Setenv("BEADS_DOLT_PASSWORD", "env-pass")
			t.Setenv("BEADS_DOLT_SERVER_USER", "env-user")
			t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", "echo command-pass")
			if err := os.WriteFile(os.Getenv("BEADS_CREDENTIALS_FILE"), []byte(tc.creds), 0o600); err != nil {
				t.Fatal(err)
			}
			beadsDir := fallbackProject(t, &configfile.Config{
				ProjectID: "own-project", DoltMode: "server",
				DoltServerPort: fbDeclaredPort, DoltServerUser: tc.metaUser,
			}, "")
			servers := newFakeServers()
			servers.at("127.0.0.1", fbEnvPort, foreignProject)
			servers.at("127.0.0.1", fbDeclaredPort, ownProject)
			cfg := envEndpointConfig(beadsDir)
			cfg.ServerUser = "orig-user"
			cfg.ServerPassword = "orig-pass"
			cfg.ServerTLS = true

			store, err := openWithEnvEndpointFallback(t.Context(), cfg, servers.open, io.Discard)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if len(servers.calls) != 2 {
				t.Fatalf("opens = %d, want 2", len(servers.calls))
			}
			if first := servers.calls[0]; first.ServerUser != "orig-user" || first.ServerPassword != "orig-pass" {
				t.Errorf("first open credentials = %q/%q, want the original orig-user/orig-pass", first.ServerUser, first.ServerPassword)
			}
			retry := servers.calls[1]
			if retry.ServerUser != tc.wantUser || retry.ServerPassword != tc.wantPass {
				t.Errorf("retry credentials = %q/%q, want %q/%q", retry.ServerUser, retry.ServerPassword, tc.wantUser, tc.wantPass)
			}
			if !retry.ServerTLS || retry.Database != fbDatabase {
				t.Errorf("retry TLS/database = %v/%q, want unchanged true/%q", retry.ServerTLS, retry.Database, fbDatabase)
			}
			if cfg.ServerUser != tc.wantUser || cfg.ServerPassword != tc.wantPass {
				t.Errorf("caller config credentials = %q/%q, want D's %q/%q", cfg.ServerUser, cfg.ServerPassword, tc.wantUser, tc.wantPass)
			}
			// The connection the store reports is the one the retry made:
			// D's credentials, TLS as configured.
			conn, ok := store.DeclaredEndpointConnection()
			if !ok || conn.User != tc.wantUser || conn.Password != tc.wantPass || !conn.TLS {
				t.Errorf("store's declared-endpoint connection user/password/TLS = %q/%q/%v (ok=%v), want D's %q/%q/true",
					conn.User, conn.Password, conn.TLS, ok, tc.wantUser, tc.wantPass)
			}
		})
	}
}

// TestFallbackGuards pins the test-mode guards on the retry: when D is a
// production port (3307, BEADS_PRODUCTION_PORT, or the port file in the
// project's .beads), the retry is not dialed and the original refusal
// stands, with no panic; a test-named database is refused by the firewall
// before any open. An allowed test endpoint remains eligible.
func TestFallbackGuards(t *testing.T) {
	for _, tc := range []struct {
		name         string
		declaredPort int
		database     string
		setup        func(t *testing.T, beadsDir string)
		wantOpens    int
		wantRetried  bool
	}{
		{
			name:         "D on the default production port",
			declaredPort: DefaultSQLPort,
			wantOpens:    1,
		},
		{
			name:         "D is BEADS_PRODUCTION_PORT",
			declaredPort: fbDeclaredPort,
			setup: func(t *testing.T, _ string) {
				t.Setenv("BEADS_TEST_SERVER", "")
				t.Setenv("BEADS_PRODUCTION_PORT", fmt.Sprint(fbDeclaredPort))
			},
			wantOpens: 1,
		},
		{
			name:         "D is the project's port file",
			declaredPort: fbDeclaredPort,
			setup: func(t *testing.T, beadsDir string) {
				t.Setenv("BEADS_TEST_SERVER", "")
				if err := os.WriteFile(filepath.Join(beadsDir, doltserver.PortFileName), []byte(fmt.Sprint(fbDeclaredPort)), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantOpens: 1,
		},
		{
			name:         "test database outside the test-server lane",
			declaredPort: fbDeclaredPort,
			database:     "testdb_fallback",
			setup: func(t *testing.T, _ string) {
				t.Setenv("BEADS_TEST_SERVER", "")
			},
			wantOpens: 0,
		},
		{
			name:         "allowed test endpoint",
			declaredPort: fbDeclaredPort,
			wantOpens:    2,
			wantRetried:  true,
		},
		{
			name:         "BEADS_PRODUCTION_PORT suppressed in the test-server lane",
			declaredPort: fbDeclaredPort,
			setup: func(t *testing.T, _ string) {
				t.Setenv("BEADS_TEST_SERVER", "1")
				t.Setenv("BEADS_PRODUCTION_PORT", fmt.Sprint(fbDeclaredPort))
			},
			wantOpens:   2,
			wantRetried: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFallbackEnv(t)
			t.Setenv("BEADS_TEST_MODE", "1")
			beadsDir := fallbackProject(t, &configfile.Config{
				ProjectID: "own-project", DoltMode: "server", DoltServerPort: tc.declaredPort,
			}, "")
			if tc.setup != nil {
				tc.setup(t, beadsDir)
			}
			servers := newFakeServers()
			servers.at("127.0.0.1", fbEnvPort, foreignProject)
			servers.at("127.0.0.1", tc.declaredPort, ownProject)
			cfg := envEndpointConfig(beadsDir)
			if tc.database != "" {
				cfg.Database = tc.database
			}
			var original error
			if tc.wantOpens > 0 {
				_, original = openGuarded(t.Context(), envEndpointConfig(beadsDir), func(_ context.Context, c *Config) (*DoltStore, error) { return foreignProject(c) })
			}
			var notes bytes.Buffer

			var store *DoltStore
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("fallback panicked: %v", r)
					}
				}()
				store, err = openWithEnvEndpointFallback(t.Context(), cfg, servers.open, &notes)
			}()
			if len(servers.calls) != tc.wantOpens {
				t.Fatalf("opens = %d, want %d", len(servers.calls), tc.wantOpens)
			}
			if tc.wantRetried {
				if err != nil || store == nil {
					t.Fatalf("open = %v, want D's store", err)
				}
				return
			}
			if err == nil {
				t.Fatal("open succeeded; want the original refusal")
			}
			if notes.Len() != 0 {
				t.Errorf("note printed on a refused open: %q", notes.String())
			}
			if tc.wantOpens == 0 {
				if !strings.Contains(err.Error(), "refusing to connect test database") {
					t.Errorf("open error = %v, want the test-database firewall refusal", err)
				}
				return
			}
			if err.Error() != original.Error() || !isMismatch(err) {
				t.Errorf("open error = %v, want the original refusal %v", err, original)
			}
		})
	}
}
