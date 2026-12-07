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

	t.Run("the retry presents only declared-endpoint-scoped credentials", func(t *testing.T) {
		home := t.TempDir()
		credentials := filepath.Join(home, "credentials")
		content := fmt.Sprintf("[127.0.0.1:%d]\npassword=E-secret\n\n[127.0.0.1:%d]\npassword=D-secret\n",
			envFallbackEnvPort, envFallbackDeclaredPort)
		if err := os.WriteFile(credentials, []byte(content), 0o600); err != nil {
			t.Fatalf("write credentials file: %v", err)
		}
		t.Setenv("BEADS_CREDENTIALS_FILE", credentials)
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "127.0.0.1",
			DoltServerPort: envFallbackDeclaredPort,
			DoltServerUser: "declared-user",
		})
		cfg := envFallbackBaseCfg(beadsDir)
		// As if the session had supplied E's credentials: a user from the
		// environment, a password from BEADS_DOLT_PASSWORD or a credential
		// command. None of it may reach D.
		cfg.ServerUser = "env-user"
		cfg.ServerPassword = "env-secret"
		cfg.ServerTLS = true

		stores := storesFor(1)
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
			},
			func(c *Config) (*DoltStore, error) {
				if c.ServerUser != "declared-user" {
					return nil, fmt.Errorf("retry user = %q, want D's metadata dolt_server_user %q", c.ServerUser, "declared-user")
				}
				if c.ServerPassword != "D-secret" {
					return nil, fmt.Errorf("retry password = %q, want D's own credentials-file entry %q (E's and the environment's must not be forwarded)", c.ServerPassword, "D-secret")
				}
				if !c.ServerTLS || c.Database != "beads_project" {
					return nil, fmt.Errorf("retry changed selection it had no business changing: TLS=%v database=%q", c.ServerTLS, c.Database)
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
		if cfg.ServerUser != "declared-user" || cfg.ServerPassword != "D-secret" {
			t.Errorf("caller config credentials = %q/%q, want D's adopted", cfg.ServerUser, cfg.ServerPassword)
		}
	})

	t.Run("no declared-endpoint credentials means none are presented", func(t *testing.T) {
		home := t.TempDir()
		credentials := filepath.Join(home, "credentials")
		content := fmt.Sprintf("[127.0.0.1:%d]\npassword=E-secret\n", envFallbackEnvPort) // only E has an entry
		if err := os.WriteFile(credentials, []byte(content), 0o600); err != nil {
			t.Fatalf("write credentials file: %v", err)
		}
		t.Setenv("BEADS_CREDENTIALS_FILE", credentials)
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "127.0.0.1",
			DoltServerPort: envFallbackDeclaredPort,
		})
		cfg := envFallbackBaseCfg(beadsDir)
		cfg.ServerUser = "env-user"
		cfg.ServerPassword = "env-secret"

		stores := storesFor(1)
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
			},
			func(c *Config) (*DoltStore, error) {
				if c.ServerUser != configfile.DefaultDoltServerUser {
					return nil, fmt.Errorf("retry user = %q, want the default %q (no dolt_server_user declared)", c.ServerUser, configfile.DefaultDoltServerUser)
				}
				if c.ServerPassword != "" {
					return nil, fmt.Errorf("retry password = %q, want empty: D has no credentials-file entry, so nothing is presented", c.ServerPassword)
				}
				return stores[0], nil
			},
		}}

		if _, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open); err != nil {
			t.Fatalf("openWithEnvEndpointFallback: %v", err)
		}
	})

	t.Run("failed alternate attempt returns the original refusal unchanged", func(t *testing.T) {
		for name, retryErr := range map[string]error{
			"declared endpoint serves another project": mismatchFor("11111111-1111-1111-1111-111111111111", "33333333-3333-3333-3333-333333333333", "beads_project"),
			"declared endpoint unreachable":            fmt.Errorf("dial tcp 127.0.0.1:43211: connect: connection refused"),
			"declared database missing":                fmt.Errorf("database not found: beads_project"),
			"schema-like failure":                      fmt.Errorf("opening store: schema mismatch: store schema v31 is older than required v32; run 'bd migrate'"),
		} {
			t.Run(name, func(t *testing.T) {
				beadsDir := t.TempDir()
				saveMetadata(t, beadsDir, &configfile.Config{
					ProjectID:      "11111111-1111-1111-1111-111111111111",
					DoltServerHost: "127.0.0.1",
					DoltServerPort: envFallbackDeclaredPort,
				})
				cfg := envFallbackBaseCfg(beadsDir)

				first := mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
				opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
					func(*Config) (*DoltStore, error) { return nil, first },
					func(*Config) (*DoltStore, error) { return nil, retryErr },
				}}

				var got error
				stderr := captureStderr(t, func() {
					_, got = openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
				})

				if len(opener.calls) != 2 {
					t.Fatalf("opener called %d times, want 2 (env endpoint, then declared endpoint)", len(opener.calls))
				}
				if got != first {
					t.Fatalf("returned error is not the exact original refusal:\ngot:  %v\nwant: %v", got, first)
				}
				if strings.Contains(stderr, "Note:") {
					t.Errorf("a failed alternate attempt printed a success note:\n%s", stderr)
				}
				if cfg.ServerPort != envFallbackEnvPort {
					t.Errorf("caller config now names port %d; a failed attempt must not adopt the declared endpoint", cfg.ServerPort)
				}
			})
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

// saveMetadata writes beadsDir/metadata.json.
func saveMetadata(t *testing.T, beadsDir string, meta *configfile.Config) {
	t.Helper()
	if err := meta.Save(beadsDir); err != nil {
		t.Fatalf("save metadata: %v", err)
	}
}

// TestDeclaredEndpointRetryConfig pins how the fallback resolves the
// project's declared endpoint D (bd-wwnw0a AC-2): a valid config.yaml
// dolt.port wins over metadata.json's dolt_server_port; the host comes from
// metadata.json's dolt_server_host, else config.yaml's dolt.host, else
// loopback; a declared port must be 1..65535; and nothing the environment,
// user-wide config, the port file, or Dolt's own listener.port records is a
// declaration — none of them authorizes the fallback's dial.
func TestDeclaredEndpointRetryConfig(t *testing.T) {
	// runDeclared seeds nothing itself: it runs one eligible env mismatch
	// through the wrapper against whatever beadsDir already declares and
	// returns the endpoint the single retry dialed. ok=false means no retry
	// happened — the original refusal stood.
	runDeclared := func(t *testing.T, beadsDir string) (declaredEndpoint, bool) {
		t.Helper()
		cfg := envFallbackBaseCfg(beadsDir)
		stores := storesFor(1)
		var dialed declaredEndpoint
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("local", "foreign", "beads_project")
			},
			func(c *Config) (*DoltStore, error) {
				dialed = declaredEndpoint{host: c.ServerHost, port: c.ServerPort, portSource: c.ServerPortSource}
				return stores[0], nil
			},
		}}
		_, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
		if len(opener.calls) == 2 {
			if err != nil {
				t.Fatalf("openWithEnvEndpointFallback: %v", err)
			}
			return dialed, true
		}
		if len(opener.calls) != 1 {
			t.Fatalf("opener called %d times, want 1 or 2", len(opener.calls))
		}
		var mismatch *projectIdentityMismatch
		if !errors.As(err, &mismatch) {
			t.Fatalf("without a declaration the original mismatch refusal must stand, got: %v", err)
		}
		return declaredEndpoint{}, false
	}

	const metadataPort = 43212
	ownID := "11111111-1111-1111-1111-111111111111"

	t.Run("valid YAML port beats metadata port", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      ownID,
			DoltServerHost: "127.0.0.1",
			DoltServerPort: metadataPort,
		})
		dialed, ok := runDeclared(t, beadsDir)
		if !ok {
			t.Fatal("no retry despite a YAML dolt.port declaration")
		}
		if dialed.port != envFallbackDeclaredPort || dialed.portSource != doltserver.PortSourceConfigYaml {
			t.Errorf("dialed port %d (source %q), want the YAML port %d (%q)",
				dialed.port, dialed.portSource, envFallbackDeclaredPort, doltserver.PortSourceConfigYaml)
		}
	})

	t.Run("invalid YAML port falls to metadata", func(t *testing.T) {
		for name, yamlPort := range map[string]string{
			"malformed text": "not-a-port",
			"zero":           "0",
			"negative":       "-1",
			"above 65535":    "70000",
			"empty string":   `""`,
		} {
			t.Run(name, func(t *testing.T) {
				beadsDir := t.TempDir()
				writeProjectYAML(t, beadsDir, "port: "+yamlPort)
				saveMetadata(t, beadsDir, &configfile.Config{
					ProjectID:      ownID,
					DoltServerHost: "127.0.0.1",
					DoltServerPort: metadataPort,
				})
				dialed, ok := runDeclared(t, beadsDir)
				if !ok {
					t.Fatal("no retry despite a valid metadata dolt_server_port declaration")
				}
				if dialed.port != metadataPort || dialed.portSource != doltserver.PortSourceMetadataJSON {
					t.Errorf("dialed port %d (source %q), want the metadata port %d (%q)",
						dialed.port, dialed.portSource, metadataPort, doltserver.PortSourceMetadataJSON)
				}
			})
		}
	})

	t.Run("out-of-range metadata port is not a declaration", func(t *testing.T) {
		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      ownID,
			DoltServerHost: "127.0.0.1",
			DoltServerPort: 70000,
		})
		if _, ok := runDeclared(t, beadsDir); ok {
			t.Fatal("retried on an out-of-range metadata port, which is not a valid declaration")
		}
	})

	t.Run("metadata host beats YAML host beats loopback", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, "host: 10.0.0.6", fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		saveMetadata(t, beadsDir, &configfile.Config{ProjectID: ownID, DoltServerHost: "10.0.0.5"})
		dialed, ok := runDeclared(t, beadsDir)
		if !ok {
			t.Fatal("no retry despite declarations")
		}
		if dialed.host != "10.0.0.5" {
			t.Errorf("dialed host %q, want the metadata dolt_server_host 10.0.0.5", dialed.host)
		}
	})

	t.Run("YAML host when metadata declares none", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, "host: 10.0.0.6", fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		saveMetadata(t, beadsDir, &configfile.Config{ProjectID: ownID})
		dialed, ok := runDeclared(t, beadsDir)
		if !ok {
			t.Fatal("no retry despite declarations")
		}
		if dialed.host != "10.0.0.6" {
			t.Errorf("dialed host %q, want the YAML dolt.host 10.0.0.6", dialed.host)
		}
	})

	t.Run("dotted YAML keys declare host and port", func(t *testing.T) {
		beadsDir := t.TempDir()
		dotted := fmt.Sprintf("dolt.port: %d\ndolt.host: 10.0.0.7\n", envFallbackDeclaredPort)
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(dotted), 0o600); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}
		dialed, ok := runDeclared(t, beadsDir)
		if !ok {
			t.Fatal("no retry despite dotted YAML declarations")
		}
		if dialed.host != "10.0.0.7" || dialed.port != envFallbackDeclaredPort {
			t.Errorf("dialed %s:%d, want 10.0.0.7:%d", dialed.host, dialed.port, envFallbackDeclaredPort)
		}
	})

	t.Run("environment, user config, port file, listener.port are not declarations", func(t *testing.T) {
		beadsDir := t.TempDir()
		// bd's own bookkeeping: the port file records the endpoint a command
		// reached once; Dolt's config.yaml in the data directory holds
		// listener.port. Neither is a project declaration.
		if err := os.WriteFile(filepath.Join(beadsDir, doltserver.PortFileName), []byte(fmt.Sprintf("%d\n", envFallbackDeclaredPort)), 0o600); err != nil {
			t.Fatalf("write port file: %v", err)
		}
		doltDir := filepath.Join(beadsDir, "dolt")
		if err := os.MkdirAll(doltDir, 0o700); err != nil {
			t.Fatalf("mkdir dolt dir: %v", err)
		}
		listener := fmt.Sprintf("listener:\n  port: %d\n", envFallbackDeclaredPort)
		if err := os.WriteFile(filepath.Join(doltDir, "config.yaml"), []byte(listener), 0o600); err != nil {
			t.Fatalf("write dolt config.yaml: %v", err)
		}
		// A user-wide config.yaml naming an endpoint must not declare this
		// project's way out either.
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".beads"), 0o700); err != nil {
			t.Fatalf("mkdir user config dir: %v", err)
		}
		userCfg := fmt.Sprintf("dolt:\n  host: 10.0.0.9\n  port: %d\n", envFallbackDeclaredPort)
		if err := os.WriteFile(filepath.Join(home, ".beads", "config.yaml"), []byte(userCfg), 0o600); err != nil {
			t.Fatalf("write user config: %v", err)
		}
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("BEADS_DOLT_SERVER_HOST", "10.0.0.8")
		t.Setenv("BEADS_DOLT_PORT", "43213")

		if _, ok := runDeclared(t, beadsDir); ok {
			t.Fatal("retried on an environment / user-config / port-file / listener.port value, none of which is a declaration")
		}
	})
}

// TestFallbackGuards pins when the wrapper does NOT fall back (bd-wwnw0a
// AC-4): every guard case runs one scripted first open against a project
// that does declare a different endpoint, so the guard is the only thing
// that can block the retry. A successful first open, a non-typed failure,
// a non-env port source, an excluded mode (including effective shared
// server mode and a socket the first open cleared), or no different
// declared endpoint must leave exactly one opener call and the original
// result. A wrapped typed refusal is the one failure that still qualifies.
func TestFallbackGuards(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")

	// declaredDir returns a beadsDir declaring endpoint D (metadata form):
	// 127.0.0.1:envFallbackDeclaredPort with the project's own ID.
	declaredDir := func(t *testing.T) string {
		t.Helper()
		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "127.0.0.1",
			DoltServerPort: envFallbackDeclaredPort,
		})
		return beadsDir
	}

	// runGuarded runs one scripted first open through the wrapper and
	// returns how often the opener ran, what the wrapper returned, and the
	// store the scripted retry (if reached) handed back.
	runGuarded := func(t *testing.T, beadsDir string, mutate func(*Config), firstResult func(*Config) (*DoltStore, error)) (int, error, *DoltStore) {
		t.Helper()
		cfg := envFallbackBaseCfg(beadsDir)
		if mutate != nil {
			mutate(cfg)
		}
		if firstResult == nil {
			firstResult = func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
			}
		}
		retryStore := &DoltStore{}
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			firstResult,
			func(*Config) (*DoltStore, error) { return retryStore, nil },
		}}
		store, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
		return len(opener.calls), err, store
	}

	// wantSingleCall asserts the guard held: one open, the original refusal.
	wantSingleCall := func(t *testing.T, calls int, err error) {
		t.Helper()
		if calls != 1 {
			t.Fatalf("opener called %d times, want exactly 1 (no fallback)", calls)
		}
		var mismatch *projectIdentityMismatch
		if !errors.As(err, &mismatch) {
			t.Fatalf("want the original mismatch refusal preserved, got: %v", err)
		}
	}

	t.Run("successful first open needs no fallback", func(t *testing.T) {
		first := &DoltStore{}
		calls, err, got := runGuarded(t, declaredDir(t), nil, func(*Config) (*DoltStore, error) { return first, nil })
		if calls != 1 || err != nil || got != first {
			t.Fatalf("calls=%d err=%v store-mismatch=%v, want the first open's result untouched", calls, err, got != first)
		}
	})

	t.Run("generic first-open failure is preserved", func(t *testing.T) {
		generic := fmt.Errorf("dial tcp 127.0.0.1:39063: connection refused")
		calls, err, _ := runGuarded(t, declaredDir(t), nil, func(*Config) (*DoltStore, error) { return nil, generic })
		if calls != 1 || err != generic {
			t.Fatalf("calls=%d err=%v, want the original failure untouched", calls, err)
		}
	})

	t.Run("untyped error with the mismatch phrase", func(t *testing.T) {
		phrase := errors.New("open: PROJECT IDENTITY MISMATCH — refusing to connect\n\n  Local project ID (metadata.json):  a\n  Database project ID:               b")
		calls, err, _ := runGuarded(t, declaredDir(t), nil, func(*Config) (*DoltStore, error) { return nil, phrase })
		if calls != 1 || err != phrase {
			t.Fatalf("calls=%d err=%v, want the untyped phrase error preserved", calls, err)
		}
	})

	t.Run("global mismatch stays outside the fallback", func(t *testing.T) {
		global := globalProjectIdentityMismatchError("g-local", "g-db")
		calls, err, _ := runGuarded(t, declaredDir(t), nil, func(*Config) (*DoltStore, error) { return nil, global })
		if calls != 1 || err != global {
			t.Fatalf("calls=%d err=%v, want the global mismatch preserved", calls, err)
		}
	})

	t.Run("non-env port sources keep their refusal", func(t *testing.T) {
		for _, source := range []doltserver.PortSource{
			doltserver.PortSourceCallerExplicit,
			doltserver.PortSourceConfigYaml,
			doltserver.PortSourceMetadataJSON,
			doltserver.PortSourcePortFile,
			doltserver.PortSourceDoltConfigYaml,
			doltserver.PortSourceSharedServerDefault,
		} {
			t.Run(string(source), func(t *testing.T) {
				calls, err, _ := runGuarded(t, declaredDir(t), func(c *Config) { c.ServerPortSource = source }, nil)
				wantSingleCall(t, calls, err)
			})
		}
	})

	t.Run("env-named host does not make a non-env port eligible", func(t *testing.T) {
		calls, err, _ := runGuarded(t, declaredDir(t), func(c *Config) {
			c.ServerHost = "10.0.0.4" // as if BEADS_DOLT_SERVER_HOST named it
			c.ServerPortSource = doltserver.PortSourceConfigYaml
		}, nil)
		wantSingleCall(t, calls, err)
	})

	excludedModes := map[string]func(*Config){
		"a unix socket endpoint": func(c *Config) { c.ServerSocket = "/tmp/beads-dolt.sock" },
		"gateway mode":           func(c *Config) { c.Gateway = true },
		"proxied server":         func(c *Config) { c.ProxiedServer = true },
		"opened by init":         func(c *Config) { c.OpenedByInit = true },
		"shared-server port":     func(c *Config) { c.ServerPortSharedServer = true },
		"the global database":    func(c *Config) { c.Database = doltserver.GlobalDatabaseName },
	}
	for name, mutate := range excludedModes {
		t.Run("excluded mode: "+name, func(t *testing.T) {
			calls, err, _ := runGuarded(t, declaredDir(t), mutate, nil)
			wantSingleCall(t, calls, err)
		})
	}

	t.Run("excluded mode: shared-server mode from the environment", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
		calls, err, _ := runGuarded(t, declaredDir(t), nil, nil)
		wantSingleCall(t, calls, err)
	})

	t.Run("excluded mode: target workspace in shared-server mode", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeProjectYAML(t, beadsDir, "shared-server: true", fmt.Sprintf("port: %d", envFallbackDeclaredPort))
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "") // the target's own config decides
		calls, err, _ := runGuarded(t, beadsDir, nil, nil)
		wantSingleCall(t, calls, err)
	})

	t.Run("socket cleared by the first open stays excluded", func(t *testing.T) {
		calls, err, _ := runGuarded(t, declaredDir(t),
			func(c *Config) { c.ServerSocket = "/tmp/beads-dolt.sock" },
			func(c *Config) (*DoltStore, error) {
				c.ServerSocket = "" // the opener mutates the config it was handed
				return nil, mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project")
			})
		wantSingleCall(t, calls, err)
	})

	t.Run("test mode: declared production ports keep the refusal and dial nothing", func(t *testing.T) {
		productionDecls := map[string]struct {
			port  int
			setUp func(t *testing.T, beadsDir string)
		}{
			"the well-known 3307": {port: 3307},
			"BEADS_PRODUCTION_PORT": {port: 46000, setUp: func(t *testing.T, _ string) {
				t.Setenv("BEADS_PRODUCTION_PORT", "46000")
				t.Setenv("BEADS_TEST_SERVER", "")
			}},
			"the target's port file": {port: 46001, setUp: func(t *testing.T, beadsDir string) {
				t.Setenv("BEADS_TEST_SERVER", "")
				if err := os.WriteFile(filepath.Join(beadsDir, doltserver.PortFileName), []byte("46001\n"), 0o600); err != nil {
					t.Fatalf("write port file: %v", err)
				}
			}},
		}
		for name, decl := range productionDecls {
			t.Run(name, func(t *testing.T) {
				beadsDir := t.TempDir()
				saveMetadata(t, beadsDir, &configfile.Config{
					ProjectID:      "11111111-1111-1111-1111-111111111111",
					DoltServerHost: "127.0.0.1",
					DoltServerPort: decl.port,
				})
				if decl.setUp != nil {
					decl.setUp(t, beadsDir)
				}
				var panicked any
				var calls int
				var err error
				func() {
					defer func() { panicked = recover() }()
					calls, err, _ = runGuarded(t, beadsDir, nil, nil)
				}()
				if panicked != nil {
					t.Fatalf("the guarded open panicked on the declared production port instead of the fallback refusing before the dial: %v", panicked)
				}
				wantSingleCall(t, calls, err)
			})
		}
	})

	t.Run("test mode: the test-database firewall guards every attempt", func(t *testing.T) {
		t.Setenv("BEADS_TEST_SERVER", "")
		cfg := envFallbackBaseCfg(declaredDir(t))
		cfg.Database = "beads_test_fallback"
		opener := &fakeOpener{t: t, results: []func(*Config) (*DoltStore, error){
			func(*Config) (*DoltStore, error) {
				return nil, mismatchFor("a", "b", "beads_test_fallback")
			},
		}}
		_, err := openWithEnvEndpointFallback(context.Background(), cfg, opener.open)
		if len(opener.calls) != 0 {
			t.Fatalf("opener called %d times, want 0: the firewall must stop the dial before it", len(opener.calls))
		}
		if err == nil || !strings.Contains(err.Error(), "refusing to connect test database") {
			t.Fatalf("want the test-database firewall refusal, got: %v", err)
		}
	})

	t.Run("test mode: an allowed test endpoint stays eligible", func(t *testing.T) {
		calls, err, got := runGuarded(t, declaredDir(t), nil, nil)
		if calls != 2 || err != nil || got == nil {
			t.Fatalf("calls=%d err=%v, want the retry on the allowed declared endpoint", calls, err)
		}
	})

	t.Run("a wrapped typed refusal still qualifies", func(t *testing.T) {
		calls, err, got := runGuarded(t, declaredDir(t), nil, func(*Config) (*DoltStore, error) {
			return nil, fmt.Errorf("open: %w", mismatchFor("11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "beads_project"))
		})
		if calls != 2 || err != nil || got == nil {
			t.Fatalf("calls=%d err=%v store=%v, want the retry on the declared endpoint", calls, err, got)
		}
	})

	t.Run("a declaration naming the env endpoint is not a different endpoint", func(t *testing.T) {
		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "127.0.0.1",
			DoltServerPort: envFallbackEnvPort,
		})
		calls, err, _ := runGuarded(t, beadsDir, nil, nil)
		wantSingleCall(t, calls, err)
	})

	t.Run("bracketed IPv6 spells one endpoint", func(t *testing.T) {
		beadsDir := t.TempDir()
		saveMetadata(t, beadsDir, &configfile.Config{
			ProjectID:      "11111111-1111-1111-1111-111111111111",
			DoltServerHost: "::1",
			DoltServerPort: envFallbackEnvPort,
		})
		calls, err, _ := runGuarded(t, beadsDir, func(c *Config) { c.ServerHost = "[::1]" }, nil)
		wantSingleCall(t, calls, err)
	})

	t.Run("no declaration at all", func(t *testing.T) {
		calls, err, _ := runGuarded(t, t.TempDir(), nil, nil)
		wantSingleCall(t, calls, err)
	})
}

// TestFallbackIdentityVerdict pins the shared decision core of the identity
// gates (bd-wwnw0a AC-5): only matching nonempty IDs pass, present-and-
// unequal IDs mismatch, and every missing or unreadable input is a skip —
// which the normal gate tolerates and the strict fallback gate refuses.
func TestFallbackIdentityVerdict(t *testing.T) {
	const localID = "11111111-1111-1111-1111-111111111111"
	meta := &configfile.Config{ProjectID: localID}

	cases := []struct {
		name    string
		meta    *configfile.Config
		metaErr error
		dbID    string
		dbErr   error
		want    projectIdentityVerdict
	}{
		{name: "matching IDs pass", meta: meta, dbID: localID, want: identityPass},
		{name: "foreign database ID", meta: meta, dbID: "22222222-2222-2222-2222-222222222222", want: identityMismatch},
		{name: "no metadata.json", meta: nil, dbID: localID, want: identitySkip},
		{name: "metadata unreadable", meta: meta, metaErr: errors.New("read metadata.json: permission denied"), dbID: localID, want: identitySkip},
		{name: "empty local project ID", meta: &configfile.Config{}, dbID: localID, want: identitySkip},
		{name: "database read error", meta: meta, dbErr: errors.New("no such table"), want: identitySkip},
		{name: "empty database project ID", meta: meta, dbID: "", want: identitySkip},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := identityVerdict(tc.meta, tc.metaErr, tc.dbID, tc.dbErr); got != tc.want {
				t.Fatalf("identityVerdict = %v, want %v", got, tc.want)
			}
		})
	}

	// The soft gate tolerates every skip: an old setup keeps opening.
	for _, tc := range cases {
		if tc.want == identityMismatch {
			continue
		}
		if got := identityVerdict(tc.meta, tc.metaErr, tc.dbID, tc.dbErr); got == identityMismatch {
			t.Fatalf("case %q: a non-mismatch input must never mismatch", tc.name)
		}
	}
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
