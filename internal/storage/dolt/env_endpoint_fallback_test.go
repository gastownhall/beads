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
)

// envFallback ports for fake endpoints. Neither is a production port, so the
// BEADS_TEST_MODE guards New applies around every open let them through.
const (
	envFallbackEnvPort      = 39063
	envFallbackDeclaredPort = 43211
)

// fakeOpenCall is what openWithEnvEndpointFallback's injected opener saw: the
// config it was handed (copied, so later mutation does not rewrite history).
type fakeOpenCall struct {
	cfg Config
}

// fakeOpener scripts openWithEnvEndpointFallback's low-level open. Each call
// consumes one scripted result, in order; a call past the script fails the
// test by panicking with a clear message, which registers as the opener being
// called more often than the test expected.
type fakeOpener struct {
	t     *testing.T
	calls []fakeOpenCall
	// results are returned one per call.
	results []func(cfg *Config) (*DoltStore, error)
}

func (f *fakeOpener) open(_ context.Context, cfg *Config) (*DoltStore, error) {
	f.t.Helper()
	idx := len(f.calls)
	if idx >= len(f.results) {
		f.t.Fatalf("opener called %d times, but only %d results were scripted", idx+1, len(f.results))
	}
	f.calls = append(f.calls, fakeOpenCall{cfg: *cfg})
	return f.results[idx](cfg)
}

// storesFor returns distinguishable store pointers for scripted results.
func storesFor(n int) []*DoltStore {
	stores := make([]*DoltStore, n)
	for i := range stores {
		stores[i] = &DoltStore{}
	}
	return stores
}

// mismatchFor builds the typed project identity refusal the first open of an
// env endpoint serving a foreign project returns.
func mismatchFor(localID, dbID, database string) error {
	return projectIdentityMismatchError(localID, dbID, database, false)
}

// envFallbackBaseCfg is an eligible open of an env endpoint E: the port came
// from BEADS_DOLT_SERVER_PORT (PortSourceEnv), no socket, no excluded mode,
// and a project database.
func envFallbackBaseCfg(beadsDir string) *Config {
	return &Config{
		Path:             filepath.Join(beadsDir, "dolt"),
		BeadsDir:         beadsDir,
		Database:         "beads_project",
		ServerHost:       "127.0.0.1",
		ServerPort:       envFallbackEnvPort,
		ServerPortSource: doltserver.PortSourceEnv,
		CommitterName:    "test",
		CommitterEmail:   "test@test.com",
	}
}

// writeProjectYAML writes beadsDir/config.yaml with the given dolt keys.
func writeProjectYAML(t *testing.T, beadsDir string, lines ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("dolt:\n")
	for _, line := range lines {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns what
// it printed.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = oldStderr }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	return buf.String()
}

// TestOpenWithEnvEndpointFallback is the central regression of bd-wwnw0a: an
// env-inherited endpoint E serving a foreign project refuses with the typed
// identity mismatch, and the one retry on the project's declared endpoint D
// returns D's store, reflects D in the caller's config, and says so on
// stderr. The opener is injected: no server is dialed here; the wiring
// through New is TestEnvInheritedServerYieldsToProjectDeclaredEndpoint.
func TestOpenWithEnvEndpointFallback(t *testing.T) {
	t.Run("env endpoint yields to a metadata-declared endpoint", func(t *testing.T) {
		beadsDir := t.TempDir()
		if err := (&configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "127.0.0.1",
			DoltServerPort: envFallbackDeclaredPort,
		}).Save(beadsDir); err != nil {
			t.Fatalf("save metadata: %v", err)
		}
		cfg := envFallbackBaseCfg(beadsDir)

		stores := storesFor(1)
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(c *Config) (*DoltStore, error) {
				if c.ServerPort != envFallbackEnvPort {
					return nil, fmt.Errorf("first open dialed port %d, want the env port %d", c.ServerPort, envFallbackEnvPort)
				}
				return nil, mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
			},
			func(c *Config) (*DoltStore, error) {
				if c.ServerPort != envFallbackDeclaredPort {
					return nil, fmt.Errorf("second open dialed port %d, want the declared port %d", c.ServerPort, envFallbackDeclaredPort)
				}
				return stores[0], nil
			},
		}}

		var got *DoltStore
		stderr := captureStderr(t, func() {
			var err error
			got, err = openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
			if err != nil {
				t.Fatalf("openWithEnvEndpointFallback: %v", err)
			}
		})

		if len(opener.calls) != 2 {
			t.Fatalf("opener called %d times, want 2 (env endpoint, then declared endpoint)", len(opener.calls))
		}
		if got != stores[0] {
			t.Fatalf("returned store is not the declared endpoint's store")
		}
		if cfg.ServerHost != "127.0.0.1" || cfg.ServerPort != envFallbackDeclaredPort {
			t.Errorf("caller config reflects %s:%d, want the declared endpoint 127.0.0.1:%d", cfg.ServerHost, cfg.ServerPort, envFallbackDeclaredPort)
		}
		if cfg.ServerPortSource != doltserver.PortSourceMetadataJSON {
			t.Errorf("caller config port source = %q, want %q", cfg.ServerPortSource, doltserver.PortSourceMetadataJSON)
		}
		if !strings.Contains(stderr, "39063") || !strings.Contains(stderr, "43211") {
			t.Errorf("fallback note does not name both endpoints:\n%s", stderr)
		}
		if strings.Contains(stderr, "password") {
			t.Errorf("fallback note mentions credentials:\n%s", stderr)
		}
	})

	t.Run("env endpoint yields to a config.yaml host:port", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, "host: 127.0.0.1", fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		cfg := envFallbackBaseCfg(beadsDir)

		stores := storesFor(1)
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("local-id", "foreign-id", "beads_project")
			},
			func(c *Config) (*DoltStore, error) {
				if c.ServerPort != envFallbackDeclaredPort || c.ServerHost != "127.0.0.1" {
					return nil, fmt.Errorf("second open dialed %s:%d, want 127.0.0.1:%d", c.ServerHost, c.ServerPort, envFallbackDeclaredPort)
				}
				return stores[0], nil
			},
		}}

		got, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
		if err != nil {
			t.Fatalf("openWithEnvEndpointFallback: %v", err)
		}
		if len(opener.calls) != 2 {
			t.Fatalf("opener called %d times, want 2", len(opener.calls))
		}
		if got != stores[0] {
			t.Fatalf("returned store is not the declared endpoint's store")
		}
		if cfg.ServerPort != envFallbackDeclaredPort || cfg.ServerPortSource != doltserver.PortSourceConfigYaml {
			t.Errorf("caller config = port %d (source %q), want %d (source %q)", cfg.ServerPort, cfg.ServerPortSource, envFallbackDeclaredPort, doltserver.PortSourceConfigYaml)
		}
	})

	t.Run("bare declared port uses the loopback host", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		cfg := envFallbackBaseCfg(beadsDir)

		stores := storesFor(1)
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) { return nil, mismatchFor("a", "b", "beads_project") },
			func(c *Config) (*DoltStore, error) {
				if c.ServerHost != configfile.DefaultDoltServerHost {
					return nil, fmt.Errorf("second open host = %q, want the default %q", c.ServerHost, configfile.DefaultDoltServerHost)
				}
				return stores[0], nil
			},
		}}

		if _, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open); err != nil {
			t.Fatalf("openWithEnvEndpointFallback: %v", err)
		}
		if len(opener.calls) != 2 {
			t.Fatalf("opener called %d times, want 2", len(opener.calls))
		}
	})
}

// TestProjectIdentityMismatchTyped pins the typed refusal the fallback
// classifies: errors.As matches it directly and through wrapping, the global
// mismatch stays untyped, and both advice variants keep their message.
func TestProjectIdentityMismatchTyped(t *testing.T) {
	direct := projectIdentityMismatchError("local-A", "db-B", "db", false)
	var mismatch *projectIdentityMismatch
	if !errors.As(direct, &mismatch) {
		t.Fatalf("errors.As does not match the plain refusal: %v", direct)
	}
	wrapped := fmt.Errorf("open failed: %w", direct)
	if !errors.As(wrapped, &mismatch) {
		t.Fatalf("errors.As does not match the wrapped refusal: %v", wrapped)
	}

	plain := errors.New("PROJECT IDENTITY MISMATCH — refusing to connect\n\n  Local project ID (metadata.json):  local-A\n  Database project ID:               db-B")
	if errors.As(plain, &mismatch) {
		t.Fatalf("errors.As matched an untyped error with the mismatch phrase")
	}
	if errors.As(globalProjectIdentityMismatchError("g1", "g2"), &mismatch) {
		t.Fatalf("errors.As matched the global mismatch, which must stay untyped")
	}

	initErr := projectIdentityMismatchError("local-A", "db-B", "db", true)
	if !errors.As(fmt.Errorf("wrapped: %w", initErr), &mismatch) {
		t.Fatalf("errors.As does not match the wrapped init refusal")
	}
	if !strings.Contains(initErr.Error(), "refusing to initialize") {
		t.Errorf("init refusal lost its advice:\n%s", initErr)
	}
}
