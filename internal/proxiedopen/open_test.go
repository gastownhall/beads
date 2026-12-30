package proxiedopen

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
)

// TestZeroOptionsAreTheSafePosture pins that a caller who fills in nothing
// gets the root-command posture: assert the workspace identity, refuse to
// create a store, print nothing.
func TestZeroOptionsAreTheSafePosture(t *testing.T) {
	var o Options
	if o.Identity != AssertWorkspaceIdentity {
		t.Errorf("zero Identity = %v, want AssertWorkspaceIdentity", o.Identity)
	}
	if o.FreshStore != RefuseFreshStore {
		t.Errorf("zero FreshStore = %v, want RefuseFreshStore", o.FreshStore)
	}
	if o.Advisory != nil {
		t.Errorf("zero Advisory = %v, want nil", o.Advisory)
	}
}

func TestOpenRequiresBeadsDir(t *testing.T) {
	_, err := Open(context.Background(), "", Options{})
	if err == nil || !strings.Contains(err.Error(), "beadsDir must be set") {
		t.Fatalf("Open(\"\") = %v, want a beadsDir error", err)
	}
}

// TestOpenRefusesAnEmptyManagedRootWithoutCreatingIt is GH#8323's
// precondition at this layer: a managed-local workspace whose root holds no
// database is refused, and the refusal creates nothing.
func TestOpenRefusesAnEmptyManagedRootWithoutCreatingIt(t *testing.T) {
	beadsDir := t.TempDir()
	_, err := Open(context.Background(), beadsDir, Options{})
	if err == nil || !strings.Contains(err.Error(), "refusing to start a proxied Dolt server") {
		t.Fatalf("Open = %v, want the fresh-store refusal", err)
	}
	if _, statErr := os.Stat(doltserver.DoltDirPath(beadsDir)); !os.IsNotExist(statErr) {
		t.Fatalf("the refusal created the root %s (stat err %v)", doltserver.DoltDirPath(beadsDir), statErr)
	}
}

// TestFreshStoreRefusalNamesBootstrapForASyncedWorkspace: a managed-local
// workspace that syncs with a Dolt remote joins it with bd bootstrap, which
// clones into the root the refusal names. A team-server database is
// provisioned by beads-team-server, so its refusal names no bd remedy.
func TestFreshStoreRefusalNamesBootstrapForASyncedWorkspace(t *testing.T) {
	const want = "bd bootstrap clones its database into that root"
	err := FreshStoreRefusal(t.TempDir(), Topology{Database: "beads"})
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "bd init --proxied-server") {
		t.Fatalf("managed-local refusal = %v, want it to name bd bootstrap and keep bd init --proxied-server", err)
	}
	err = FreshStoreRefusal(t.TempDir(), Topology{Database: "beads", TeamServer: true})
	if err == nil || strings.Contains(err.Error(), "bd bootstrap") {
		t.Fatalf("team-server refusal = %v, want one that names no bd remedy", err)
	}
}

func TestFreshStoreRefusalExemptsExternalTopology(t *testing.T) {
	ext := Topology{Database: "beads", External: &configfile.ExternalDoltConfig{Host: "db.invalid", Port: 3306}}
	if err := FreshStoreRefusal(t.TempDir(), ext); err != nil {
		t.Fatalf("external topology refused: %v", err)
	}
}

func TestResolveProxiedTopologyReadsTheSidecar(t *testing.T) {
	beadsDir := t.TempDir()
	t.Setenv(configfile.ExternalDoltPasswordEnvVar, "s3cret")
	if err := configfile.SaveProxiedServerClientInfo(beadsDir, &configfile.ProxiedServerClientInfo{
		External: &configfile.ExternalDoltConfig{Host: "db.invalid", Port: 3306},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveProxiedTopology(beadsDir, "override_db", AssertWorkspaceIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if got.Database != "override_db" {
		t.Errorf("Database = %q, want the override", got.Database)
	}
	if got.External == nil || got.External.Host != "db.invalid" || got.External.Port != 3306 {
		t.Errorf("External = %+v, want the sidecar's server", got.External)
	}
	if got.RootPassword != "s3cret" {
		t.Errorf("RootPassword = %q, want the env var's value", got.RootPassword)
	}
}

// TestEnsureConfigGeneratesALoopbackConfig pins that the generated config
// passes the managed trust boundary it is checked against.
func TestEnsureConfigGeneratesALoopbackConfig(t *testing.T) {
	orig := ListenerOwnershipProvable
	ListenerOwnershipProvable = func() bool { return true }
	t.Cleanup(func() { ListenerOwnershipProvable = orig })

	beadsDir := t.TempDir()
	rootParent := t.TempDir()
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", filepath.Join(rootParent, "root"))
	path, err := EnsureConfig(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !IsManagedConfig(body) {
		t.Fatalf("generated config lacks the managed marker:\n%s", body)
	}
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host() != ListenerHost {
		t.Errorf("listener.host = %q, want %q", cfg.Host(), ListenerHost)
	}
	if string(cfg.LogLevel()) != string(servercfg.LogLevel_Warning) {
		t.Errorf("log_level = %q, want warning where listener ownership is provable", cfg.LogLevel())
	}
	if port, _, ok := CutManagedPortRecord(body[len(ManagedConfigMarker):]); !ok || port != cfg.Port() {
		t.Errorf("port record = %d (ok %t), want listener.port %d", port, ok, cfg.Port())
	}
	// The generated config sets no secure_file_priv: the launch sets the
	// root's private directory, wherever the workspace is moved later.
	if got, ok := cfg.SystemVars()["secure_file_priv"]; ok {
		t.Errorf("system_variables.secure_file_priv = %v, want it unset in the generated config", got)
	}
	filesDir := filepath.Join(rootParent, doltserver.ServerFilesDirName)
	for _, dir := range []string{filesDir, filepath.Join(beadsDir, doltserver.ServerFilesDirName)} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("EnsureConfig created %s (stat error %v); Beads leaves it to the operator", dir, err)
		}
	}
}

// TestValidateConfigRefusesWhatTheLaunchCannotConfine: a config the proxy
// child could not launch a confined server from (server.ErrFileConfinement)
// is refused when it is validated, before any child is spawned, with the
// reason and the config's path. A config an earlier bd generated, which sets
// no secure_file_priv, is not refused: its launch adds the setting.
func TestValidateConfigRefusesWhatTheLaunchCannotConfine(t *testing.T) {
	t.Setenv("BD_TEST_SFP_KEY", "SECURE_FILE_PRIV")
	base, err := RenderLegacyConfig(54321)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ extra, want string }{
		"an anchored system_variables": {"system_variables: &sv {max_connections: 200}\n",
			"system_variables carries the YAML anchor &sv, which bd does not edit"},
		"a placeholder that adds a second spelling": {"system_variables:\n  ${BD_TEST_SFP_KEY}: ''\n",
			"more than once"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, append(append([]byte{}, base...), tc.extra...), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ValidateConfig(path)
			if !errors.Is(err, server.ErrFileConfinement) {
				t.Fatalf("ValidateConfig = %v, want server.ErrFileConfinement", err)
			}
			for _, want := range []string{tc.want, path} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("ValidateConfig = %v, want it to say %q", err, want)
				}
			}
		})
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, base, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfig(path); err != nil {
		t.Errorf("ValidateConfig of a config an earlier bd generated = %v, want nil", err)
	}
}

// TestRenderConfigDoublesADollarInTheDirectory pins that the path survives
// Dolt's reading of the file: Dolt expands ${VAR} and unescapes "$$" in a
// config, so a "$" written single would confine the server to another
// directory, or stop the config loading.
func TestRenderConfigDoublesADollarInTheDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a${BD_NO_SUCH_VARIABLE}b$c", doltserver.ServerFilesDirName)
	body, err := RenderConfig(40001, dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.SystemVars()["secure_file_priv"], strings.ReplaceAll(dir, "$", "$$"); got != want {
		t.Errorf("secure_file_priv as written = %v, want %s (each $ doubled)", got, want)
	}
}

// TestRenderConfigRefusesADirectoryThatIsNotAbsolute pins that RenderConfig
// cannot write a config that confines nothing: an empty secure_file_priv is
// Dolt's allow-everything default, and a relative one would resolve against
// the server's working directory.
func TestRenderConfigRefusesADirectoryThatIsNotAbsolute(t *testing.T) {
	for _, dir := range []string{"", "dolt-server-files"} {
		if body, err := RenderConfig(40001, dir); err == nil {
			t.Errorf("RenderConfig(40001, %q) rendered a config, want a refusal:\n%s", dir, body)
		}
	}
}

// TestRenderLegacyConfigSetsNoSecureFilePriv pins the other side: the legacy
// rendering reproduces configs written before the setting existed, and
// ManagedPortConflictPolicy compares it with them byte for byte.
func TestRenderLegacyConfigSetsNoSecureFilePriv(t *testing.T) {
	legacy, err := RenderLegacyConfig(40001)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), "secure_file_priv") || strings.Contains(string(legacy), "system_variables") {
		t.Errorf("the legacy rendering gained a system variable, so it no longer matches the configs it stands for:\n%s", legacy)
	}
}

// TestOptionsProxyExecutableReachesTheSpawnPath pins that
// Options.ProxyExecutable is what the proxy spawn consults: with no proxy
// running, a resolver reporting proxy.ErrNoProxyExecutable fails the open
// with that sentinel, so a library host never execs itself.
func TestOptionsProxyExecutableReachesTheSpawnPath(t *testing.T) {
	beadsDir := t.TempDir()
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", filepath.Join(t.TempDir(), "root"))
	called := false
	topology := Topology{
		Database: "beads",
		External: &configfile.ExternalDoltConfig{Host: "127.0.0.1", Port: 3306},
	}
	_, err := OpenTopology(context.Background(), beadsDir, topology, Options{
		ProxyExecutable: func() (string, error) {
			called = true
			return "", fmt.Errorf("no bd: %w", proxy.ErrNoProxyExecutable)
		},
	})
	if !errors.Is(err, proxy.ErrNoProxyExecutable) {
		t.Fatalf("OpenTopology err = %v, want proxy.ErrNoProxyExecutable", err)
	}
	if !called {
		t.Fatal("Options.ProxyExecutable was not consulted on the spawn path")
	}
}

// TestBDExecutableOnPathResolvesBDOrFailsTerminally pins the library spawn
// rule: bd on PATH is the proxy executable; with none, the error is both the
// public ErrProxyUnavailable and the proxy's terminal ErrNoProxyExecutable,
// so the open fails at once and never falls back to the host executable.
func TestBDExecutableOnPathResolvesBDOrFailsTerminally(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")

	t.Setenv("PATH", t.TempDir())
	_, err := BDExecutableOnPath(beadsDir)()
	if !errors.Is(err, ErrProxyUnavailable) || !errors.Is(err, proxy.ErrNoProxyExecutable) {
		t.Fatalf("no bd on PATH: err = %v, want ErrProxyUnavailable and proxy.ErrNoProxyExecutable", err)
	}
	if !strings.Contains(err.Error(), filepath.Dir(beadsDir)) {
		t.Errorf("err = %q, want it to name the workspace %s", err, filepath.Dir(beadsDir))
	}

	bin := t.TempDir()
	bd := filepath.Join(bin, "bd")
	if err := os.WriteFile(bd, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	got, err := BDExecutableOnPath(beadsDir)()
	if err != nil || got != bd {
		t.Fatalf("bd on PATH: got (%q, %v), want (%q, nil)", got, err, bd)
	}
}

// TestPreUpgradeProxyRefusalIsProxyUnavailable pins that a library host's
// refusal of a proxy started by a bd older than 1.4 (raised in package proxy,
// which cannot import this one) reaches the embedder as ErrProxyUnavailable
// too, still matching the proxy's own sentinel, while every other error
// passes through unchanged.
func TestPreUpgradeProxyRefusalIsProxyUnavailable(t *testing.T) {
	refusal := fmt.Errorf("uow: get proxy endpoint: %w", fmt.Errorf("%w: pid 42", proxy.ErrPreUpgradeProxyRunning))
	got := asProxyUnavailable(refusal)
	if !errors.Is(got, ErrProxyUnavailable) || !errors.Is(got, proxy.ErrPreUpgradeProxyRunning) {
		t.Fatalf("asProxyUnavailable(%v) = %v, want ErrProxyUnavailable and proxy.ErrPreUpgradeProxyRunning", refusal, got)
	}
	if again := asProxyUnavailable(got); again != got {
		t.Errorf("asProxyUnavailable wrapped an error that already matches ErrProxyUnavailable: %v", again)
	}
	other := errors.New("dial failed")
	if got := asProxyUnavailable(other); got != other {
		t.Errorf("asProxyUnavailable(%v) = %v, want it unchanged", other, got)
	}
	if got := asProxyUnavailable(nil); got != nil {
		t.Errorf("asProxyUnavailable(nil) = %v, want nil", got)
	}
}
