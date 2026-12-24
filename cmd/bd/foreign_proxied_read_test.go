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
)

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
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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

// A remote server this workspace is itself a client of receives the password.
func TestCheckForeignExternalCredentialOwnEndpoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
