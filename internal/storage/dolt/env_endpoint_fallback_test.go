package dolt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
