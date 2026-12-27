//go:build cgo

package embeddeddolt

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	doltembed "github.com/dolthub/driver/v2"
)

// GH#8819: when Dolt cannot load its global configuration (HOME missing, a
// file or read-only, DOLT_ROOT_PATH uncreatable, config_global.json
// malformed), the embedded engine logs a warning and opens with no databases,
// and bd used to report a healthy store as "Error 1049: database not found"
// (or panic on a fresh one). These tests pin the refusal that names the root
// instead, and that a fault in the data dir itself is never blamed on it.

const doltRootTestDB = "rootdb"

// doltRootCase builds one Dolt root under base and returns the HOME and
// DOLT_ROOT_PATH values to run with. wantSource/wantPath are empty for a
// usable root.
type doltRootCase struct {
	name       string
	usable     bool
	wantSource string
	skip       func() string
	setup      func(t *testing.T, base string) (home, doltRoot, wantPath string)
}

func requireEmbeddedDoltRootTest(t *testing.T) {
	t.Helper()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
}

// writeBlocker makes base/blocker a regular file, so any path under it fails
// with ENOTDIR on every OS and even as root.
func writeBlocker(t *testing.T, base string) string {
	t.Helper()
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return blocker
}

func skipReadOnlyDirUnsupported() string {
	if runtime.GOOS == "windows" {
		return "directory permission bits do not stop writes on Windows"
	}
	if os.Geteuid() == 0 {
		return "root can write a 0555 directory"
	}
	return ""
}

func unusableDoltRootCases() []doltRootCase {
	return []doltRootCase{
		{
			name:       "home_missing_uncreatable",
			wantSource: DoltRootSourceHome,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(writeBlocker(t, base), "home")
				return home, "", home
			},
		},
		{
			name:       "home_is_file",
			wantSource: DoltRootSourceHome,
			setup: func(t *testing.T, base string) (string, string, string) {
				return writeBlocker(t, base), "", filepath.Join(base, "blocker")
			},
		},
		{
			name:       "home_readonly_without_dolt",
			wantSource: DoltRootSourceHome,
			skip:       skipReadOnlyDirUnsupported,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(base, "rohome")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(home, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
				return home, "", home
			},
		},
		{
			name:       "home_missing_writable_parent",
			wantSource: DoltRootSourceHome,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(base, "missing-home")
				return home, "", home
			},
		},
		{
			name:       "dolt_root_path_uncreatable",
			wantSource: DoltRootSourceDoltRootPath,
			setup: func(t *testing.T, base string) (string, string, string) {
				droot := filepath.Join(writeBlocker(t, base), "droot")
				home := filepath.Join(base, "home")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatal(err)
				}
				return home, droot, droot
			},
		},
		{
			name:       "home_config_global_malformed",
			wantSource: DoltRootSourceHome,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(base, "home")
				doltDir := filepath.Join(home, ".dolt")
				if err := os.MkdirAll(doltDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(doltDir, "config_global.json"), []byte(`{"user.name": "x",}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return home, "", home
			},
		},
	}
}

func usableDoltRootCases() []doltRootCase {
	return []doltRootCase{
		{
			name:   "home_writable_without_dolt",
			usable: true,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(base, "home")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatal(err)
				}
				return home, "", ""
			},
		},
		{
			name:   "dolt_root_path_creatable_home_unusable",
			usable: true,
			setup: func(t *testing.T, base string) (string, string, string) {
				home := filepath.Join(writeBlocker(t, base), "home")
				return home, filepath.Join(base, "droot"), ""
			},
		},
	}
}

func setDoltRootEnv(t *testing.T, home, doltRoot string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("DOLT_ROOT_PATH", doltRoot)
}

// newDoltRootFixture creates an embedded store holding one issue under a
// usable HOME and returns its beads dir and the issue ID.
func newDoltRootFixture(t *testing.T) (beadsDir, issueID string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	goodHome := filepath.Join(root, "goodhome")
	if err := os.MkdirAll(goodHome, 0o755); err != nil {
		t.Fatal(err)
	}
	setDoltRootEnv(t, goodHome, "")
	beadsDir = filepath.Join(root, ".beads")
	store, err := Open(ctx, beadsDir, doltRootTestDB, "main")
	if err != nil {
		t.Fatalf("Open with a usable HOME: %v", err)
	}
	if err := store.SetConfig(ctx, "issue_prefix", "dr"); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	issueID = "dr-1"
	if err := store.CreateIssue(ctx, engineTestIssue(issueID), "tester"); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return beadsDir, issueID
}

type doltRootOpener struct {
	name string
	open func(ctx context.Context, beadsDir, database, branch string) (*EmbeddedDoltStore, error)
}

var doltRootOpeners = []doltRootOpener{
	{"Open", Open},
	{"OpenReadOnly", OpenReadOnly},
}

// TestEmbeddedOpenUnusableDoltRootNamesIt: every unusable Dolt root makes
// Open and OpenReadOnly fail with an error naming the variable and path, not
// "database not found", and the store is intact afterwards.
func TestEmbeddedOpenUnusableDoltRootNamesIt(t *testing.T) {
	requireEmbeddedDoltRootTest(t)
	ctx := context.Background()
	beadsDir, issueID := newDoltRootFixture(t)
	goodHome := os.Getenv("HOME")

	for _, tc := range unusableDoltRootCases() {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(); reason != "" {
					t.Skip(reason)
				}
			}
			home, droot, wantPath := tc.setup(t, t.TempDir())
			setDoltRootEnv(t, home, droot)
			for _, op := range doltRootOpeners {
				store, err := op.open(ctx, beadsDir, doltRootTestDB, "main")
				if err == nil {
					_ = store.Close()
					t.Fatalf("%s with %s=%s: nil error, want a refusal naming it", op.name, tc.wantSource, wantPath)
				}
				msg := err.Error()
				if !strings.Contains(msg, tc.wantSource) || !strings.Contains(msg, wantPath) {
					t.Errorf("%s error does not name %s and %s:\n%v", op.name, tc.wantSource, wantPath, err)
				}
				// "Error 1049", not the bare number: msg names a path under
				// t.TempDir(), whose random suffix can hold the digits 1049.
				if strings.Contains(msg, "database not found") || strings.Contains(msg, "Error 1049") {
					t.Errorf("%s error still reports a missing database:\n%v", op.name, err)
				}
			}
		})
	}

	setDoltRootEnv(t, goodHome, "")
	store, err := OpenReadOnly(ctx, beadsDir, doltRootTestDB, "main")
	if err != nil {
		t.Fatalf("OpenReadOnly after HOME is usable again: %v", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.GetIssue(ctx, issueID); err != nil {
		t.Fatalf("GetIssue(%s) after the refusals: %v", issueID, err)
	}
}

// TestEmbeddedOpenUnusableDoltRootTyped pins AC-5: the refusal is a
// *DoltRootError with the right Source and Path, matches ErrDoltRootUnusable
// but never os.ErrNotExist, and leaves HOME and DOLT_ROOT_PATH as they were.
func TestEmbeddedOpenUnusableDoltRootTyped(t *testing.T) {
	requireEmbeddedDoltRootTest(t)
	ctx := context.Background()
	beadsDir, _ := newDoltRootFixture(t)

	for _, tc := range unusableDoltRootCases() {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(); reason != "" {
					t.Skip(reason)
				}
			}
			home, droot, wantPath := tc.setup(t, t.TempDir())
			setDoltRootEnv(t, home, droot)
			for _, op := range doltRootOpeners {
				store, err := op.open(ctx, beadsDir, doltRootTestDB, "main")
				if err == nil {
					_ = store.Close()
					t.Fatalf("%s: nil error, want *DoltRootError", op.name)
				}
				var rootErr *DoltRootError
				if !errors.As(err, &rootErr) {
					t.Fatalf("%s error is not a *DoltRootError: %T %v", op.name, err, err)
				}
				if rootErr.Source != tc.wantSource {
					t.Errorf("%s Source = %q, want %q", op.name, rootErr.Source, tc.wantSource)
				}
				if rootErr.Path != wantPath {
					t.Errorf("%s Path = %q, want %q", op.name, rootErr.Path, wantPath)
				}
				if rootErr.Cause == nil {
					t.Errorf("%s Cause is nil", op.name)
				}
				if !errors.Is(err, ErrDoltRootUnusable) {
					t.Errorf("%s error does not match ErrDoltRootUnusable", op.name)
				}
				if errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s error matches os.ErrNotExist; a broken root must not read as a missing store", op.name)
				}
				if rootErr.Hint() == "" || !strings.Contains(rootErr.Error(), rootErr.Hint()) {
					t.Errorf("%s Error() does not carry Hint(): %q / %q", op.name, rootErr.Error(), rootErr.Hint())
				}
				if got := os.Getenv("HOME"); got != home {
					t.Errorf("%s changed HOME to %q, want %q", op.name, got, home)
				}
				if got := os.Getenv("DOLT_ROOT_PATH"); got != droot {
					t.Errorf("%s changed DOLT_ROOT_PATH to %q, want %q", op.name, got, droot)
				}
			}
		})
	}
}

// TestEmbeddedDoltRootCheckAgreesWithEngine: checkDoltRoot refuses exactly
// when a raw engine open of the existing database loses it (USE fails), for
// every unusable root and every usable control. Each side gets its own fresh
// root, since a successful load creates config_global.json. A Dolt bump that
// changes how the global config loads turns this red, and the check is then
// kept, adjusted or deleted.
func TestEmbeddedDoltRootCheckAgreesWithEngine(t *testing.T) {
	requireEmbeddedDoltRootTest(t)
	ctx := context.Background()
	beadsDir, _ := newDoltRootFixture(t)
	dataDir := filepath.Join(beadsDir, "embeddeddolt")

	cases := append(unusableDoltRootCases(), usableDoltRootCases()...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(); reason != "" {
					t.Skip(reason)
				}
			}
			home, droot, _ := tc.setup(t, t.TempDir())
			setDoltRootEnv(t, home, droot)
			engineErr := rawEngineUse(ctx, t, dataDir, doltRootTestDB)

			home, droot, _ = tc.setup(t, t.TempDir())
			setDoltRootEnv(t, home, droot)
			checkErr := checkDoltRoot(dataDir)

			if (engineErr != nil) != (checkErr != nil) {
				t.Fatalf("checkDoltRoot and the engine disagree: engine USE err = %v, check err = %v", engineErr, checkErr)
			}
			if (checkErr == nil) != tc.usable {
				t.Fatalf("usable = %v, but check err = %v (engine err = %v)", tc.usable, checkErr, engineErr)
			}
		})
	}
}

// TestEmbeddedDataDirFaultIsNotBlamedOnDoltRoot: a fault in the data dir
// itself is not a Dolt root problem, whichever of HOME or DOLT_ROOT_PATH
// names the root. A data dir this account cannot search (one another account
// created, as `sudo bd` in a fresh clone does) fails the open with the
// engine's own error naming the data dir, never a *DoltRootError, so the
// remedy cannot send anyone to change a working HOME. A malformed
// .dolt/config.json at the data dir, which the engine only warns about,
// leaves the store open.
func TestEmbeddedDataDirFaultIsNotBlamedOnDoltRoot(t *testing.T) {
	requireEmbeddedDoltRootTest(t)
	ctx := context.Background()
	beadsDir, issueID := newDoltRootFixture(t)
	goodHome := os.Getenv("HOME")
	dataDir := filepath.Join(beadsDir, "embeddeddolt")
	roots := []struct{ name, doltRoot string }{
		{"HOME", ""},
		{"DOLT_ROOT_PATH", t.TempDir()},
	}

	t.Run("data_dir_unsearchable", func(t *testing.T) {
		if reason := skipReadOnlyDirUnsupported(); reason != "" {
			t.Skip(reason)
		}
		info, err := os.Stat(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dataDir, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dataDir, info.Mode().Perm()) })

		for _, root := range roots {
			setDoltRootEnv(t, goodHome, root.doltRoot)
			if err := checkDoltRoot(dataDir); err != nil {
				t.Errorf("root from %s: checkDoltRoot blamed the root for an unsearchable data dir: %v", root.name, err)
			}
			for _, op := range doltRootOpeners {
				store, err := op.open(ctx, beadsDir, doltRootTestDB, "main")
				if err == nil {
					_ = store.Close()
					t.Fatalf("root from %s: %s opened an unsearchable data dir", root.name, op.name)
				}
				var rootErr *DoltRootError
				if errors.As(err, &rootErr) || errors.Is(err, ErrDoltRootUnusable) {
					t.Errorf("root from %s: %s blamed the Dolt root for an unsearchable data dir: %v", root.name, op.name, err)
				}
				if !strings.Contains(err.Error(), dataDir) {
					t.Errorf("root from %s: %s error does not name the data dir %s: %v", root.name, op.name, dataDir, err)
				}
			}
		}
	})

	t.Run("data_dir_config_malformed", func(t *testing.T) {
		doltDir := filepath.Join(dataDir, ".dolt")
		if err := os.MkdirAll(doltDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(doltDir) })
		if err := os.WriteFile(filepath.Join(doltDir, "config.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, root := range roots {
			setDoltRootEnv(t, goodHome, root.doltRoot)
			if err := checkDoltRoot(dataDir); err != nil {
				t.Errorf("root from %s: checkDoltRoot blamed the root for a malformed data-dir config: %v", root.name, err)
			}
			if err := rawEngineUse(ctx, t, dataDir, doltRootTestDB); err != nil {
				t.Fatalf("root from %s: the engine lost the database over a malformed data-dir config: %v", root.name, err)
			}
			store, err := OpenReadOnly(ctx, beadsDir, doltRootTestDB, "main")
			if err != nil {
				t.Fatalf("root from %s: OpenReadOnly with a malformed data-dir config: %v", root.name, err)
			}
			_, getErr := store.GetIssue(ctx, issueID)
			_ = store.Close()
			if getErr != nil {
				t.Fatalf("root from %s: GetIssue(%s): %v", root.name, issueID, getErr)
			}
		}
	})
}

// rawEngineUse opens the embedded engine at dataDir without bd's check and
// returns the error of USE database.
func rawEngineUse(ctx context.Context, t *testing.T, dataDir, database string) error {
	t.Helper()
	cfg, err := doltembed.ParseDSN(buildDSN(dataDir, ""))
	if err != nil {
		t.Fatal(err)
	}
	connector, err := doltembed.NewConnector(cfg)
	if err != nil {
		return err
	}
	db := sql.OpenDB(connector)
	defer func() {
		_ = db.Close()
		_ = connector.Close()
	}()
	if err := db.PingContext(ctx); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "USE `"+database+"`")
	return err
}
