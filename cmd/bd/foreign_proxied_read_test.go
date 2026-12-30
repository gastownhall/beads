package main

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/endpointtrust"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/workspacegate"
)

// isolateForeignReads pins what the foreign proxied read takes from the process:
// endpointtrust's pin store (under APPDATA on Windows), the settings that
// redirect a read or name the caller's workspace, and the loaded config.
func isolateForeignReads(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	for _, key := range []string{
		"BEADS_DIR",
		"BEADS_PROXIED_SERVER_ROOT_PATH",
		"BEADS_PROXIED_SERVER_CONFIG",
		"BEADS_DOLT_DATA_DIR",
		"BEADS_DOLT_SHARED_SERVER",
		"BEADS_DOLT_SERVER_DATABASE",
		"BEADS_SKIP_IDENTITY_CHECK",
		"BEADS_SHARED_SERVER_DIR",
		"BD_DOLT_SHARED_SERVER",
		configfile.ExternalDoltPasswordEnvVar,
	} {
		t.Setenv(key, "")
	}
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
}

// proxiedDependencyProject writes a proxied-server project that nothing serves.
func proxiedDependencyProject(t *testing.T, database string, sidecar *configfile.ProxiedServerClientInfo) (root, beadsDir string) {
	t.Helper()
	root = t.TempDir()
	beadsDir = filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := configfile.DefaultConfig()
	cfg.DoltMode = configfile.DoltModeProxiedServer
	cfg.DoltDatabase = database
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}
	if sidecar != nil {
		if err := configfile.SaveProxiedServerClientInfo(beadsDir, sidecar); err != nil {
			t.Fatal(err)
		}
	}
	return root, beadsDir
}

func TestOpenExternalDependencyProjectProxiedRefusals(t *testing.T) {
	isolateForeignReads(t)

	refused := func(t *testing.T, root string) error {
		t.Helper()
		store, err := openExternalDependencyProject(context.Background(), root)
		if err == nil {
			_ = store.Close()
			t.Fatal("want a refusal")
		}
		return err
	}

	t.Run("no dolt_database", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_DATABASE", "launcher")
		root, _ := proxiedDependencyProject(t, "", nil)
		if err := refused(t, root); !strings.Contains(err.Error(), "names no dolt_database") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no database at the server root", func(t *testing.T) {
		root, beadsDir := proxiedDependencyProject(t, "iac", nil)
		if err := refused(t, root); !strings.Contains(err.Error(), "holds no Dolt database") {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Stat(filepath.Join(beadsDir, "dolt")); !os.IsNotExist(err) {
			t.Fatalf("the refused read created a server root: %v", err)
		}
	})

	t.Run("redirected server root and no project_id", func(t *testing.T) {
		t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", t.TempDir())
		root, _ := proxiedDependencyProject(t, "iac", nil)
		if err := refused(t, root); !strings.Contains(err.Error(), "has no project_id") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("password withheld from an endpoint only the project names", func(t *testing.T) {
		t.Setenv(configfile.ExternalDoltPasswordEnvVar, "launcher-secret")
		// TEST-NET-1: a dial would time out rather than be refused.
		root, beadsDir := proxiedDependencyProject(t, "iac", &configfile.ProxiedServerClientInfo{
			External: &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306},
		})
		var firstUse *endpointtrust.FirstUseError
		if err := refused(t, root); !errors.As(err, &firstUse) {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Stat(filepath.Join(beadsDir, "dolt")); !os.IsNotExist(err) {
			t.Fatalf("the refused read created a server root: %v", err)
		}
	})
}

// identityProvider answers only the stored project identity.
type identityProvider struct {
	uow.UnitOfWorkProvider
	stored string
	err    error
}

func (p identityProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return identityUOW{provider: p}, nil
}

type identityUOW struct {
	uow.UnitOfWork
	provider identityProvider
}

func (u identityUOW) Close(context.Context) {}

func (u identityUOW) ConfigUseCase() domain.ConfigUseCase {
	return identityConfig{provider: u.provider}
}

type identityConfig struct {
	domain.ConfigUseCase
	provider identityProvider
}

func (c identityConfig) GetMetadata(_ context.Context, key string) (string, error) {
	if key != "_project_id" {
		return "", errors.New("unexpected metadata key " + key)
	}
	return c.provider.stored, c.provider.err
}

// Only a stored identity equal to the project's passes: a database with no
// identity is not shown to be the project's.
func TestRequireForeignProjectID(t *testing.T) {
	noTable := errors.New("table not found: metadata")
	for _, tc := range []struct {
		name     string
		provider identityProvider
		refusal  string
	}{
		{name: "match", provider: identityProvider{stored: "want-id"}},
		{name: "no identity row or empty value", provider: identityProvider{}, refusal: "has no project identity"},
		{name: "another project", provider: identityProvider{stored: "other-id"}, refusal: "belongs to project other-id"},
		{name: "unreadable", provider: identityProvider{err: noTable}, refusal: "table not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := requireForeignProjectID(context.Background(), tc.provider, "iac", "want-id")
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("got %v, want %q", err, tc.refusal)
			}
		})
	}
}

// A remote server this workspace is itself a client of receives the password.
func TestCheckForeignExternalCredentialOwnEndpoint(t *testing.T) {
	isolateForeignReads(t)
	_, own := proxiedDependencyProject(t, "app", &configfile.ProxiedServerClientInfo{
		External: &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306},
	})
	t.Setenv("BEADS_DIR", own)

	check := func(port int) error {
		_, target := proxiedDependencyProject(t, "iac", nil)
		return checkForeignExternalCredential(target, proxiedopen.Topology{
			External:     &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: port},
			RootPassword: "launcher-secret",
		})
	}
	if err := check(3306); err != nil {
		t.Fatalf("own endpoint refused: %v", err)
	}
	var firstUse *endpointtrust.FirstUseError
	if err := check(3307); !errors.As(err, &firstUse) {
		t.Fatalf("another port on the same host: got %v", err)
	}
}

// An endpoint already pinned for the target receives the password whatever
// this workspace uses, and a changed endpoint does not.
func TestCheckForeignExternalCredentialPinnedEndpoint(t *testing.T) {
	isolateForeignReads(t)
	_, own := proxiedDependencyProject(t, "app", nil)
	t.Setenv("BEADS_DIR", own)
	_, target := proxiedDependencyProject(t, "iac", nil)
	if err := endpointtrust.Check(target, "dolt-server", "mysql://192.0.2.1:3306", true); err != nil {
		t.Fatal(err)
	}

	check := func(port int) error {
		return checkForeignExternalCredential(target, proxiedopen.Topology{
			External:     &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: port},
			RootPassword: "launcher-secret",
		})
	}
	if err := check(3306); err != nil {
		t.Fatalf("pinned endpoint refused: %v", err)
	}
	var changed *endpointtrust.MismatchError
	if err := check(3307); !errors.As(err, &changed) {
		t.Fatalf("changed endpoint: got %v", err)
	}
}

// A sidecar may spell an IPv6 literal with or without brackets.
func TestCheckForeignExternalCredentialBracketedIPv6(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ownHost      string
		targetHost   string
		wantFirstUse bool
	}{
		{name: "bracketed loopback", targetHost: "[::1]"},
		{name: "bracketed own, bare target", ownHost: "[2001:db8::1]", targetHost: "2001:db8::1"},
		{name: "bare own, bracketed target", ownHost: "2001:db8::1", targetHost: "[2001:db8::1]"},
		{name: "another bracketed host", ownHost: "[2001:db8::1]", targetHost: "[2001:db8::2]", wantFirstUse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateForeignReads(t)
			var sidecar *configfile.ProxiedServerClientInfo
			if tc.ownHost != "" {
				sidecar = &configfile.ProxiedServerClientInfo{
					External: &configfile.ExternalDoltConfig{Host: tc.ownHost, Port: 3306},
				}
			}
			_, own := proxiedDependencyProject(t, "app", sidecar)
			t.Setenv("BEADS_DIR", own)
			_, target := proxiedDependencyProject(t, "iac", nil)
			err := checkForeignExternalCredential(target, proxiedopen.Topology{
				External:     &configfile.ExternalDoltConfig{Host: tc.targetHost, Port: 3306},
				RootPassword: "launcher-secret",
			})
			var firstUse *endpointtrust.FirstUseError
			switch {
			case tc.wantFirstUse && !errors.As(err, &firstUse):
				t.Fatalf("got %v, want a first-use refusal", err)
			case !tc.wantFirstUse && err != nil:
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// Only the caller's own proxied-server workspace vouches for an endpoint. A
// sidecar in the working directory, in a directory a committed .beads/.env
// names, or left in a workspace of another mode vouches for nothing.
func TestCheckForeignExternalCredentialUntrustedCaller(t *testing.T) {
	sidecar := &configfile.ProxiedServerClientInfo{
		External: &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306},
	}
	refused := func(t *testing.T) {
		t.Helper()
		_, target := proxiedDependencyProject(t, "iac", nil)
		err := checkForeignExternalCredential(target, proxiedopen.Topology{
			External:     &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306},
			RootPassword: "launcher-secret",
		})
		var firstUse *endpointtrust.FirstUseError
		if !errors.As(err, &firstUse) {
			t.Fatalf("got %v, want a first-use refusal", err)
		}
	}

	t.Run("no workspace, sidecar in the working directory", func(t *testing.T) {
		isolateForeignReads(t)
		t.Chdir(t.TempDir())
		if err := configfile.SaveProxiedServerClientInfo(".", sidecar); err != nil {
			t.Fatal(err)
		}
		if key := endpointtrust.WorkspaceKey(); key != "" {
			t.Fatalf("fixture has a workspace: %s", key)
		}
		refused(t)
	})

	t.Run("BEADS_DIR from .beads/.env", func(t *testing.T) {
		isolateForeignReads(t)
		_, planted := proxiedDependencyProject(t, "app", sidecar)
		t.Setenv("BEADS_DIR", planted)
		config.MarkDotenvValue("BEADS_DIR", planted)
		t.Cleanup(config.ResetForTesting)
		refused(t)
	})

	t.Run("recorded workspace wins over BEADS_DIR from .beads/.env", func(t *testing.T) {
		isolateForeignReads(t)
		_, own := proxiedDependencyProject(t, "app", nil)
		_, planted := proxiedDependencyProject(t, "app", sidecar)
		config.RecordWorkspaceBeadsDir(own)
		t.Setenv("BEADS_DIR", planted)
		config.MarkDotenvValue("BEADS_DIR", planted)
		refused(t)
	})

	t.Run("caller workspace is not proxied", func(t *testing.T) {
		isolateForeignReads(t)
		_, own := proxiedDependencyProject(t, "app", sidecar)
		cfg := configfile.DefaultConfig()
		cfg.DoltMode = configfile.DoltModeEmbedded
		if err := cfg.Save(own); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BEADS_DIR", own)
		refused(t)
	})
}

// The identity requirement follows the precedence of the server root: the
// launcher's settings count only where they can change what is read.
func TestLauncherRedirectsProxiedRead(t *testing.T) {
	external := proxiedopen.Topology{External: &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306}}
	rooted := &configfile.ProxiedServerClientInfo{RootPath: "own-root"}
	for _, tc := range []struct {
		name     string
		env      string
		sidecar  *configfile.ProxiedServerClientInfo
		topology proxiedopen.Topology
		want     bool
	}{
		{name: "nothing set"},
		{name: "root path", env: "BEADS_PROXIED_SERVER_ROOT_PATH", want: true},
		{name: "root path over sidecar root", env: "BEADS_PROXIED_SERVER_ROOT_PATH", sidecar: rooted, want: true},
		{name: "server config over sidecar root", env: "BEADS_PROXIED_SERVER_CONFIG", sidecar: rooted, want: true},
		{name: "data dir", env: "BEADS_DOLT_DATA_DIR", want: true},
		{name: "data dir under sidecar root", env: "BEADS_DOLT_DATA_DIR", sidecar: rooted},
		{name: "shared server", env: "BEADS_DOLT_SHARED_SERVER", want: true},
		{name: "shared server under sidecar root", env: "BEADS_DOLT_SHARED_SERVER", sidecar: rooted},
		{name: "external, root path", env: "BEADS_PROXIED_SERVER_ROOT_PATH", topology: external},
		{name: "external, shared server", env: "BEADS_DOLT_SHARED_SERVER", topology: external},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateForeignReads(t)
			_, beadsDir := proxiedDependencyProject(t, "iac", tc.sidecar)
			if tc.env != "" {
				t.Setenv(tc.env, "1")
			}
			got, err := launcherRedirectsProxiedRead(beadsDir, tc.topology)
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// exclusiveWorkspaceGates takes beadsDir's gates as maintenance does, without
// waiting.
func exclusiveWorkspaceGates(t *testing.T, beadsDir string) (*workspacegate.MultiHandle, error) {
	t.Helper()
	gates, err := buildWorkspaceGateSet(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	return workspacegate.AcquireAll(context.Background(), workspacegate.Exclusive, workspacegate.Options{}, gates...)
}

// A project under maintenance is not read, a refused read keeps no gate, and a
// project that was never gated gets no gate file from a read.
func TestOpenExternalDependencyProjectProxiedGates(t *testing.T) {
	isolateForeignReads(t)
	root, beadsDir := proxiedDependencyProject(t, "iac", nil)

	open := func(t *testing.T) error {
		t.Helper()
		store, err := openExternalDependencyProject(context.Background(), root)
		if err == nil {
			_ = store.Close()
			t.Fatal("want a refusal")
		}
		return err
	}
	gateFiles := func(t *testing.T) []string {
		t.Helper()
		var found []string
		for _, pattern := range []string{filepath.Join(root, "*.gate.lock*"), filepath.Join(beadsDir, "*.gate.lock*")} {
			matches, err := filepath.Glob(pattern)
			if err != nil {
				t.Fatal(err)
			}
			found = append(found, matches...)
		}
		return found
	}

	if err := open(t); !strings.Contains(err.Error(), "holds no Dolt database") {
		t.Fatalf("got %v", err)
	}
	if found := gateFiles(t); len(found) != 0 {
		t.Fatalf("the read created gate files: %v", found)
	}

	held, err := exclusiveWorkspaceGates(t, beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	if err := open(t); !errors.Is(err, workspacegate.ErrBusy) {
		t.Fatalf("read under maintenance: got %v", err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	if err := open(t); !strings.Contains(err.Error(), "holds no Dolt database") {
		t.Fatalf("got %v", err)
	}
	again, err := exclusiveWorkspaceGates(t, beadsDir)
	if err != nil {
		t.Fatalf("the refused read kept a gate: %v", err)
	}
	_ = again.Release()
}

// closingProvider only closes.
type closingProvider struct{ uow.UnitOfWorkProvider }

func (closingProvider) Close(context.Context) error { return nil }

// The store holds the project's gates until it closes.
func TestProxiedProjectStoreHoldsGates(t *testing.T) {
	isolateForeignReads(t)
	_, beadsDir := proxiedDependencyProject(t, "iac", nil)
	// A read holds nothing until something has created the gate files.
	created, err := exclusiveWorkspaceGates(t, beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Release(); err != nil {
		t.Fatal(err)
	}

	gates, err := holdForeignWorkspaceGates(context.Background(), beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	store := proxiedProjectStore{provider: closingProvider{}, gates: gates}
	if held, err := exclusiveWorkspaceGates(t, beadsDir); !errors.Is(err, workspacegate.ErrBusy) {
		_ = held.Release()
		t.Fatalf("maintenance ran over an open read: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := exclusiveWorkspaceGates(t, beadsDir)
	if err != nil {
		t.Fatalf("closing kept a gate: %v", err)
	}
	_ = after.Release()
}

// writeProjectFile writes content to the file at elem, creating its directory.
func writeProjectFile(t *testing.T, content string, elem ...string) {
	t.Helper()
	path := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// foreignProjectFiles maps every file under root to its content.
func foreignProjectFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			files[path] = "-> " + target
			return err
		}
		content, err := os.ReadFile(path)
		files[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A managed project is not read from a server root its own settings leave
// behind: a database left there carries the project's identity, so only the
// settings tell it from the live one. Each project here holds such a leftover
// at its per-project root, and dolt is named but missing, so a read that gets
// as far as starting a server fails on that instead of spawning one.
func TestOpenExternalDependencyProjectProxiedServerRoot(t *testing.T) {
	const sharedOn = "dolt:\n  shared-server: true\n"
	const sharedOff = "dolt:\n  shared-server: false\n"
	type fixture struct{ root, beadsDir, shared string }

	// A setting bd run inside the project reads from its .beads/.env reaches
	// it only when this process has not set the variable at all.
	projectEnv := func(t *testing.T, f fixture, key, value string) {
		t.Helper()
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		writeProjectFile(t, key+"="+value+"\n", f.beadsDir, ".env")
	}
	projectConfig := func(content string) func(*testing.T, fixture) {
		return func(t *testing.T, f fixture) {
			writeProjectFile(t, content, f.beadsDir, "config.yaml")
		}
	}
	// nestedDB writes a workspace at dir, relative to the project root, and
	// sets the project's db key to path.
	nestedDB := func(dir, path string) func(*testing.T, fixture) {
		return func(t *testing.T, f fixture) {
			writeProjectFile(t, `{"dolt_database":"iac"}`, f.root, dir, "metadata.json")
			projectConfig("db: "+path+"\n")(t, f)
		}
	}
	// otherWorkspace is a second workspace a setting can send bd to.
	otherWorkspace := func(t *testing.T) string {
		t.Helper()
		_, beadsDir := proxiedDependencyProject(t, "iac", nil)
		return beadsDir
	}
	// callerConfig loads the config of a workspace bd runs in.
	callerConfig := func(t *testing.T, content string) {
		t.Helper()
		caller := filepath.Join(t.TempDir(), ".beads")
		writeProjectFile(t, content, caller, "config.yaml")
		t.Setenv("BEADS_DIR", caller)
		if err := config.Initialize(); err != nil {
			t.Fatal(err)
		}
	}
	userConfig := func(t *testing.T, content string) {
		t.Helper()
		writeProjectFile(t, content, os.Getenv("HOME"), ".config", "bd", "config.yaml")
	}
	userLocalConfig := func(t *testing.T, content string) {
		t.Helper()
		writeProjectFile(t, content, os.Getenv("HOME"), ".config", "bd", "config.local.yaml")
	}

	for _, tc := range []struct {
		name    string
		sidecar *configfile.ProxiedServerClientInfo
		setup   func(*testing.T, fixture)
		refusal string // empty: the read goes on to start the server
	}{
		{name: "nothing set"},
		{name: "project turns shared-server off", setup: projectConfig(sharedOff)},
		{name: "project config turns shared-server on", setup: projectConfig(sharedOn), refusal: "dolt.shared-server"},
		{name: "project local config turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, f fixture) {
				projectConfig(sharedOff)(t, f)
				writeProjectFile(t, sharedOn, f.beadsDir, "config.local.yaml")
			}},
		{name: "project local config turns shared-server off",
			setup: func(t *testing.T, f fixture) {
				projectConfig(sharedOn)(t, f)
				writeProjectFile(t, sharedOff, f.beadsDir, "config.local.yaml")
			}},
		{name: "project .env turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DOLT_SHARED_SERVER", "1") }},
		{name: "project .env turns BD_ shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BD_DOLT_SHARED_SERVER", "true") }},
		{name: "user config on, caller workspace off", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, sharedOn)
				callerConfig(t, sharedOff)
			}},
		{name: "user config on, caller's .env off", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, sharedOn)
				t.Setenv("BD_DOLT_SHARED_SERVER", "0")
				config.MarkDotenvValue("BD_DOLT_SHARED_SERVER", "0")
				callerConfig(t, "actor: caller\n")
			}},
		// bd merges no config.local.yaml beside a user config.yaml.
		{name: "local file beside the user config cannot turn shared-server off", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, sharedOn)
				userLocalConfig(t, sharedOff)
				callerConfig(t, sharedOff)
			}},
		{name: "local file beside the user config cannot turn shared-server on",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, sharedOff)
				userLocalConfig(t, sharedOn)
				callerConfig(t, sharedOff)
			}},
		{name: "user config with a commented-out section",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, "dolt:\n  # shared-server: true\n")
				callerConfig(t, "actor: caller\n")
			}},
		{name: "user config on for both",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, sharedOn)
				callerConfig(t, "actor: caller\n")
			}},
		{name: "only the caller workspace is shared", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) { callerConfig(t, sharedOn) }},
		{name: "only the caller's .env turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
				config.MarkDotenvValue("BEADS_DOLT_SHARED_SERVER", "1")
			}},
		{name: "shared-server exported for both",
			setup: func(t *testing.T, _ fixture) { t.Setenv("BEADS_DOLT_SHARED_SERVER", "1") }},
		{name: "project config cannot be parsed", setup: projectConfig("dolt: [\n"), refusal: "parsing workspace"},
		{name: "user config cannot be parsed", refusal: "parsing workspace",
			setup: func(t *testing.T, _ fixture) { userConfig(t, "dolt: [\n") }},
		{name: "sidecar root wins over shared-server",
			sidecar: &configfile.ProxiedServerClientInfo{RootPath: "dolt"}, setup: projectConfig(sharedOn)},
		{name: "exported root path wins over shared-server",
			setup: func(t *testing.T, f fixture) {
				projectConfig(sharedOn)(t, f)
				t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", filepath.Join(f.beadsDir, "dolt"))
			}},
		{name: "project .env names a root path", refusal: "BEADS_PROXIED_SERVER_ROOT_PATH",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_PROXIED_SERVER_ROOT_PATH", f.shared) }},
		{name: "project .env names a server config", refusal: "BEADS_PROXIED_SERVER_CONFIG",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_PROXIED_SERVER_CONFIG", "server.yaml") }},
		{name: "project .env names a data dir", refusal: "BEADS_DOLT_DATA_DIR",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DOLT_DATA_DIR", f.shared) }},
		{name: "exported data dir wins over project .env",
			setup: func(t *testing.T, f fixture) {
				writeProjectFile(t, "BEADS_DOLT_DATA_DIR="+f.shared+"\n", f.beadsDir, ".env")
				t.Setenv("BEADS_DOLT_DATA_DIR", filepath.Join(f.beadsDir, "dolt"))
			}},
		{name: "project .env names another shared dir", refusal: "BEADS_SHARED_SERVER_DIR",
			setup: func(t *testing.T, f fixture) {
				t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
				projectEnv(t, f, "BEADS_SHARED_SERVER_DIR", t.TempDir())
				// Left in the default shared directory, which this process uses.
				writeProjectFile(t, "", os.Getenv("HOME"), ".beads", "shared-server", "dolt", "iac", ".dolt", "leftover")
			}},
		{name: "project .env names another database", refusal: "BEADS_DOLT_SERVER_DATABASE",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "other") }},
		{name: "project .env repeats its own database",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "iac") }},

		// The read uses metadata.json's database whatever this process holds,
		// so a value held here must not hide the project's own.
		{name: "project .env names another database, caller exports its own", refusal: "BEADS_DOLT_SERVER_DATABASE",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "other")
				t.Setenv("BEADS_DOLT_SERVER_DATABASE", "app")
			}},
		{name: "project .env names another database, caller exports the same", refusal: "BEADS_DOLT_SERVER_DATABASE",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "other")
				t.Setenv("BEADS_DOLT_SERVER_DATABASE", "other")
			}},
		{name: "project .env names another database, caller's .env the same", refusal: "BEADS_DOLT_SERVER_DATABASE",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "other")
				t.Setenv("BEADS_DOLT_SERVER_DATABASE", "other")
				config.MarkDotenvValue("BEADS_DOLT_SERVER_DATABASE", "other")
			}},
		{name: "project .env repeats its own database, caller exports another",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "iac")
				t.Setenv("BEADS_DOLT_SERVER_DATABASE", "app")
			}},
		{name: "only the caller holds a database name",
			setup: func(t *testing.T, _ fixture) { t.Setenv("BEADS_DOLT_SERVER_DATABASE", "app") }},
		// bd imports no value that needs expansion.
		{name: "project .env database needs expansion",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "$HOME") }},
		// bd imports the spellings in sorted order and keeps the first.
		{name: "project .env spells the database twice", refusal: "BEADS_DOLT_SERVER_DATABASE",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DOLT_SERVER_DATABASE", "other\nbeads_dolt_server_database=iac")
			}},

		// bd reads its config files through Viper: keys match in any case, a
		// dotted key wins over the nested spelling whichever file holds it, and
		// values convert as config.GetBool converts them.
		{name: "project config in mixed case turns shared-server on", refusal: "dolt.shared-server",
			setup: projectConfig("Dolt:\n  Shared-Server: true\n")},
		{name: "project config mixed-case dotted key turns shared-server on", refusal: "dolt.shared-server",
			setup: projectConfig("Dolt.Shared-Server: true\n")},
		{name: "project local config in mixed case turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, f fixture) {
				projectConfig(sharedOff)(t, f)
				writeProjectFile(t, "DOLT:\n  SHARED-SERVER: true\n", f.beadsDir, "config.local.yaml")
			}},
		{name: "user config in mixed case turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, "Dolt:\n  Shared-Server: true\n")
				callerConfig(t, sharedOff)
			}},
		{name: "user config mixed-case dotted key turns shared-server on", refusal: "dolt.shared-server",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, "Dolt.Shared-Server: true\n")
				callerConfig(t, "dolt.shared-server: false\n")
			}},
		{name: "user dotted key wins over the project's nested one", refusal: "dolt.shared-server",
			setup: func(t *testing.T, f fixture) {
				userConfig(t, "dolt.shared-server: true\n")
				projectConfig(sharedOff)(t, f)
				callerConfig(t, "dolt.shared-server: false\n")
			}},
		{name: "project config non-zero number turns shared-server on", refusal: "dolt.shared-server",
			setup: projectConfig("dolt:\n  shared-server: 2\n")},
		{name: "mixed-case project config agrees with a shared caller",
			setup: func(t *testing.T, f fixture) {
				projectConfig("Dolt:\n  Shared-Server: true\n")(t, f)
				callerConfig(t, sharedOn)
			}},
		{name: "mixed-case project config turns a user's shared-server off",
			setup: func(t *testing.T, f fixture) {
				userConfig(t, sharedOn)
				projectConfig("Dolt:\n  Shared-Server: false\n")(t, f)
				callerConfig(t, sharedOff)
			}},

		// bd run inside the project can select another workspace altogether, and
		// a database left behind here would answer for it.
		{name: "project .env routes to another workspace", refusal: "BEADS_DIR",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DIR", otherWorkspace(t)) }},
		{name: "project .env routes elsewhere, caller exports its own BEADS_DIR", refusal: "BEADS_DIR",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DIR", otherWorkspace(t))
				t.Setenv("BEADS_DIR", otherWorkspace(t))
			}},
		{name: "project .env routes to a missing workspace", refusal: "BEADS_DIR",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DIR", "gone/.beads") }},
		{name: "project .env names its own workspace",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DIR", f.beadsDir) }},
		{name: "project .env names its own workspace relatively",
			setup: func(t *testing.T, f fixture) { projectEnv(t, f, "BEADS_DIR", ".beads") }},
		{name: "only the caller holds a BEADS_DIR",
			setup: func(t *testing.T, _ fixture) { t.Setenv("BEADS_DIR", otherWorkspace(t)) }},
		{name: "project redirects to another workspace", refusal: "redirects",
			setup: func(t *testing.T, f fixture) {
				writeProjectFile(t, otherWorkspace(t)+"\n", f.beadsDir, "redirect")
			}},
		// bd ignores a redirect whose target holds no workspace.
		{name: "project redirect to nothing",
			setup: func(t *testing.T, f fixture) {
				writeProjectFile(t, filepath.Join(t.TempDir(), ".beads")+"\n", f.beadsDir, "redirect")
			}},
		{name: "project redirect to itself",
			setup: func(t *testing.T, f fixture) { writeProjectFile(t, ".beads\n", f.beadsDir, "redirect") }},
		{name: "project config names another database path", refusal: "sets db",
			setup: func(t *testing.T, f fixture) {
				projectConfig("db: "+filepath.Join(otherWorkspace(t), "dolt")+"\n")(t, f)
			}},
		{name: "project local config names another database path", refusal: "sets db",
			setup: func(t *testing.T, f fixture) {
				projectConfig(sharedOff)(t, f)
				writeProjectFile(t, "DB: ../elsewhere/.beads/dolt\n", f.beadsDir, "config.local.yaml")
			}},
		// bd merges a config.local.yaml only beside a config.yaml.
		{name: "local file with no project config beside it",
			setup: func(t *testing.T, f fixture) {
				writeProjectFile(t, "db: ../elsewhere/.beads/dolt\n", f.beadsDir, "config.local.yaml")
			}},
		{name: "user config names another database path", refusal: "sets db",
			setup: func(t *testing.T, _ fixture) {
				userConfig(t, "db: "+filepath.Join(otherWorkspace(t), "dolt")+"\n")
			}},
		{name: "project config names its own database path",
			setup: projectConfig("db: .beads/dolt\n")},
		{name: "project config names its own database path absolutely",
			setup: func(t *testing.T, f fixture) {
				projectConfig("db: "+filepath.Join(f.beadsDir, "dolt")+"\n")(t, f)
			}},
		{name: "project config names its own .beads",
			setup: projectConfig("db: .beads\n")},
		{name: "project config names a database file in its .beads",
			setup: projectConfig("db: .beads/beads.db\n")},
		{name: "project config names its own database path, caller holds a BEADS_DIR",
			setup: func(t *testing.T, f fixture) {
				projectConfig("db: .beads/dolt\n")(t, f)
				t.Setenv("BEADS_DIR", otherWorkspace(t))
			}},
		// Lying inside the project's .beads does not settle whose db is.
		{name: "project config names a nested workspace's database", refusal: "sets db",
			setup: nestedDB(".beads/nested/.beads", ".beads/nested/.beads/dolt")},
		{name: "project config names a nested workspace", refusal: "sets db",
			setup: nestedDB(".beads/nested/.beads", ".beads/nested/.beads")},
		{name: "project config names a database in a nested workspace not named .beads", refusal: "sets db",
			setup: nestedDB(".beads/sub", ".beads/sub/dolt")},
		// bd takes the parent of this path before cleaning it.
		{name: "project config path steps back out of a nested .beads", refusal: "sets db",
			setup: nestedDB(".beads/nested/.beads", ".beads/nested/.beads/..")},
		{name: "project config names a database in an empty nested .beads", refusal: "sets db",
			setup: projectConfig("db: .beads/nested/.beads/dolt\n")},
		{name: "project config names a path below the data directory", refusal: "sets db",
			setup: projectConfig("db: .beads/dolt/iac\n")},
		{name: "project config names a symlink into another workspace", refusal: "sets db",
			setup: func(t *testing.T, f fixture) {
				other := otherWorkspace(t)
				writeProjectFile(t, "", other, "dolt", "iac", ".dolt", "live")
				if err := os.Symlink(other, filepath.Join(f.beadsDir, "alias")); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				projectConfig("db: .beads/alias/dolt\n")(t, f)
			}},
		// Data commands bd runs in an initialized project do not follow these.
		{name: "project .env names BEADS_DB elsewhere",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BEADS_DB", filepath.Join(otherWorkspace(t), "dolt"))
			}},
		{name: "project .env names BD_DB elsewhere",
			setup: func(t *testing.T, f fixture) {
				projectEnv(t, f, "BD_DB", filepath.Join(otherWorkspace(t), "dolt"))
			}},
		{name: "only the caller holds database paths",
			setup: func(t *testing.T, _ fixture) {
				t.Setenv("BEADS_DB", filepath.Join(otherWorkspace(t), "dolt"))
				t.Setenv("BD_DB", filepath.Join(otherWorkspace(t), "dolt"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateForeignReads(t)
			missingDolt := filepath.Join(t.TempDir(), "missing-dolt")
			t.Setenv("BEADS_DOLT_BIN", missingDolt)
			root, beadsDir := proxiedDependencyProject(t, "iac", tc.sidecar)
			cfg, err := configfile.Load(beadsDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.ProjectID = "iac-id"
			if err := cfg.Save(beadsDir); err != nil {
				t.Fatal(err)
			}
			writeProjectFile(t, "", beadsDir, "dolt", "iac", ".dolt", "leftover")
			shared := t.TempDir()
			t.Setenv("BEADS_SHARED_SERVER_DIR", shared)
			writeProjectFile(t, "", shared, "dolt", "iac", ".dolt", "live")
			if tc.setup != nil {
				tc.setup(t, fixture{root: root, beadsDir: beadsDir, shared: shared})
			}
			before := foreignProjectFiles(t, root)

			store, err := openExternalDependencyProject(context.Background(), root)
			if err == nil {
				_ = store.Close()
				t.Fatal("opened a project with no dolt binary")
			}
			started := strings.Contains(err.Error(), missingDolt)
			switch {
			case tc.refusal == "" && !started:
				t.Fatalf("refused: %v", err)
			case tc.refusal != "" && (started || !strings.Contains(err.Error(), tc.refusal)):
				t.Fatalf("got %v, want a refusal naming %s", err, tc.refusal)
			}
			if tc.refusal != "" && !maps.Equal(before, foreignProjectFiles(t, root)) {
				t.Fatal("the refused read changed the project")
			}
		})
	}

	// Called directly: an open of an external server dials it.
	t.Run("external server", func(t *testing.T) {
		isolateForeignReads(t)
		_, beadsDir := proxiedDependencyProject(t, "iac", nil)
		cfg, err := configfile.Load(beadsDir)
		if err != nil {
			t.Fatal(err)
		}
		external := proxiedopen.Topology{External: &configfile.ExternalDoltConfig{Host: "192.0.2.1", Port: 3306}}
		writeProjectFile(t, sharedOn, beadsDir, "config.yaml")
		if err := checkForeignServerRoot(beadsDir, cfg, external); err != nil {
			t.Fatalf("shared-server mode does not choose an external database: %v", err)
		}
		projectEnv(t, fixture{beadsDir: beadsDir}, "BEADS_DOLT_SERVER_DATABASE", "other")
		if err := checkForeignServerRoot(beadsDir, cfg, external); err == nil || !strings.Contains(err.Error(), "BEADS_DOLT_SERVER_DATABASE") {
			t.Fatalf("got %v, want a refusal naming the database override", err)
		}
		t.Setenv("BEADS_DOLT_SERVER_DATABASE", "app")
		if err := checkForeignServerRoot(beadsDir, cfg, external); err == nil || !strings.Contains(err.Error(), "BEADS_DOLT_SERVER_DATABASE") {
			t.Fatalf("got %v, want a refusal whatever this process exports", err)
		}
	})
}
