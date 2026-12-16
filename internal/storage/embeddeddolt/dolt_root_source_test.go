//go:build cgo

package embeddeddolt

import (
	"os/user"
	"path/filepath"
	"testing"

	"github.com/dolthub/dolt/go/libraries/doltcore/env"
)

// TestDoltRootSourcePrecedence pins that a DoltRootError labels the root the
// way Dolt resolves it (env.GetCurrentUserHomeDir): a non-empty DOLT_ROOT_PATH
// wins, an empty one is ignored, then a non-empty HOME, then the account's
// home directory.
func TestDoltRootSourcePrecedence(t *testing.T) {
	droot := t.TempDir()
	home := t.TempDir()

	t.Run("dolt_root_path_wins", func(t *testing.T) {
		t.Setenv("DOLT_ROOT_PATH", droot)
		t.Setenv("HOME", home)
		assertDoltRootSource(t, DoltRootSourceDoltRootPath, droot)
	})
	t.Run("relative_dolt_root_path_is_absolute", func(t *testing.T) {
		t.Chdir(droot)
		t.Setenv("DOLT_ROOT_PATH", "sub")
		t.Setenv("HOME", home)
		source, path := doltRootSource()
		if source != DoltRootSourceDoltRootPath || path != filepath.Join(droot, "sub") {
			t.Fatalf("doltRootSource() = %q, %q; want DOLT_ROOT_PATH, %q", source, path, filepath.Join(droot, "sub"))
		}
	})
	t.Run("empty_dolt_root_path_ignored", func(t *testing.T) {
		t.Setenv("DOLT_ROOT_PATH", "")
		t.Setenv("HOME", home)
		assertDoltRootSource(t, DoltRootSourceHome, home)
	})
	t.Run("account_home_when_home_empty", func(t *testing.T) {
		u, err := user.Current()
		if err != nil || u.HomeDir == "" {
			t.Skipf("no account home directory: %v", err)
		}
		t.Setenv("DOLT_ROOT_PATH", "")
		t.Setenv("HOME", "")
		source, path := doltRootSource()
		if source != DoltRootSourceAccount || path != u.HomeDir {
			t.Fatalf("doltRootSource() = %q, %q; want account home %q", source, path, u.HomeDir)
		}
	})
}

func assertDoltRootSource(t *testing.T, wantSource, wantPath string) {
	t.Helper()
	source, path := doltRootSource()
	if source != wantSource || path != wantPath {
		t.Fatalf("doltRootSource() = %q, %q; want %q, %q", source, path, wantSource, wantPath)
	}
	doltPath, err := env.GetCurrentUserHomeDir()
	if err != nil {
		t.Fatalf("env.GetCurrentUserHomeDir: %v", err)
	}
	if doltPath != path {
		t.Fatalf("doltRootSource path %q differs from Dolt's own %q", path, doltPath)
	}
}
