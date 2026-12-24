package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/endpointtrust"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
)

// isolateEndpointPins points endpointtrust's pin store at a scratch directory.
// On Windows the store lives under APPDATA.
func isolateEndpointPins(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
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
	isolateEndpointPins(t)
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "")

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
		t.Setenv("BEADS_SKIP_IDENTITY_CHECK", "")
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
	isolateEndpointPins(t)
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
	isolateEndpointPins(t)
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
			isolateEndpointPins(t)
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
