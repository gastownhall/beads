//go:build cgo

package embeddeddolt

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	doltembed "github.com/dolthub/driver/v2"
)

// doltRootBrokenCase is one unusable Dolt global root (GH#8819): setEnv
// installs it, source and path are what the typed refusal must report, and
// skip says when the environment cannot produce the breakage.
type doltRootBrokenCase struct {
	name   string
	setEnv func(t *testing.T)
	source string
	path   func(t *testing.T) string
	skip   func(t *testing.T) string
}

// clearDoltRootPath neutralizes the DOLT_ROOT_PATH the test environment
// exports (tools/bazel/test_env.sh and scripts/ci/lib/test-env.sh — the
// #8764 trap): present-but-empty reads as unset to Dolt's env resolution,
// which checks non-empty values only.
func clearDoltRootPath(t *testing.T) {
	t.Helper()
	t.Setenv("DOLT_ROOT_PATH", "")
}

// doltRootBlocker returns the path of a regular file a broken root is placed
// under: a directory under it cannot be created, with ENOTDIR, even as root
// and on every OS (a mode-0555 parent does neither).
func doltRootBlocker(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("regular file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return blocker
}

// doltRootBrokenCases returns the broken roots of the GH#8819 test plan:
// a HOME that cannot be created, a HOME that is a regular file, a read-only
// HOME without .dolt, a DOLT_ROOT_PATH that cannot be created, and a missing
// HOME under a writable parent (which Dolt refuses too: it never mkdirs the
// home itself).
func doltRootBrokenCases(t *testing.T) []doltRootBrokenCase {
	blocker := doltRootBlocker(t)
	uncreatableHome := filepath.Join(blocker, "home")
	homeFile := filepath.Join(t.TempDir(), "homefile")
	if err := os.WriteFile(homeFile, []byte("regular file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roHome := filepath.Join(t.TempDir(), "rohome")
	if err := os.Mkdir(roHome, 0o555); err != nil {
		t.Fatal(err)
	}
	missingHome := filepath.Join(t.TempDir(), "missing")
	droot := filepath.Join(blocker, "droot")

	return []doltRootBrokenCase{
		{
			name: "home_uncreatable",
			setEnv: func(t *testing.T) {
				clearDoltRootPath(t)
				t.Setenv("HOME", uncreatableHome)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return uncreatableHome },
		},
		{
			name: "home_is_file",
			setEnv: func(t *testing.T) {
				clearDoltRootPath(t)
				t.Setenv("HOME", homeFile)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return homeFile },
		},
		{
			name: "home_read_only",
			setEnv: func(t *testing.T) {
				clearDoltRootPath(t)
				t.Setenv("HOME", roHome)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return roHome },
			skip: func(t *testing.T) string {
				if runtime.GOOS == "windows" {
					return "directory mode bits do not gate writes on Windows"
				}
				if os.Geteuid() == 0 {
					return "root writes into a mode-0555 directory"
				}
				return ""
			},
		},
		{
			name: "dolt_root_path_uncreatable",
			setEnv: func(t *testing.T) {
				t.Setenv("DOLT_ROOT_PATH", droot)
			},
			source: "DOLT_ROOT_PATH",
			path:   func(t *testing.T) string { return droot },
		},
		{
			name: "home_missing_writable_parent",
			setEnv: func(t *testing.T) {
				clearDoltRootPath(t)
				t.Setenv("HOME", missingHome)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return missingHome },
		},
	}
}

// assertDoltRootRefusalText checks the GH#8819 refusal's text: it names the
// variable and the path, and does not report the 1049 symptom that hides the
// cause.
func assertDoltRootRefusalText(t *testing.T, err error, source, path string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the open to refuse")
	}
	msg := err.Error()
	if !strings.Contains(msg, source) || !strings.Contains(msg, path) {
		t.Errorf("refusal does not name %s and %s:\n%s", source, path, msg)
	}
	if strings.Contains(msg, "database not found") || strings.Contains(msg, "1049") {
		t.Errorf("refusal reports the 1049 symptom instead of the root cause:\n%s", msg)
	}
}

// TestEmbeddedOpenUnusableDoltRootNamesIt is the storage tier of GH#8819:
// with DOLT_ROOT_PATH unset and HOME unusable, Open and OpenReadOnly return
// an error naming the variable and the path — not "Error 1049: database not
// found" against a healthy store. At the base commit both opens report 1049.
func TestEmbeddedOpenUnusableDoltRootNamesIt(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	clearDoltRootPath(t)
	goodHome := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(goodHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", goodHome)

	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), ".beads")
	store, err := Open(ctx, ws, "probe", "main")
	if err != nil {
		t.Fatalf("fixture: open a store under a usable home: %v", err)
	}

	for _, tc := range doltRootBrokenCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(t); reason != "" {
					t.Skip(reason)
				}
			}
			tc.setEnv(t)

			// A writable open on a fresh workspace: the refusal must
			// come before anything else.
			fresh := filepath.Join(t.TempDir(), ".beads")
			_, err := Open(ctx, fresh, "probe", "main")
			assertDoltRootRefusalText(t, err, tc.source, tc.path(t))

			// A read-only open of the existing store.
			_, err = OpenReadOnly(ctx, ws, "probe", "main")
			assertDoltRootRefusalText(t, err, tc.source, tc.path(t))
		})
	}

	// With HOME usable again the store is intact.
	t.Setenv("HOME", goodHome)
	if _, err := OpenReadOnly(ctx, ws, "probe", "main"); err != nil {
		t.Fatalf("store damaged by the refused opens: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}
}

// TestEmbeddedFreshOpenUnusableDoltRootDoesNotPanic covers the fresh-store
// half of GH#8819: Open on an empty beads directory with an unusable root
// used to reach Dolt's InitRepo with the nil config from the failed
// global-config load and panic. It must return an error instead, and leave
// no database directory under the data dir.
func TestEmbeddedFreshOpenUnusableDoltRootDoesNotPanic(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	blocker := doltRootBlocker(t)
	clearDoltRootPath(t)
	t.Setenv("HOME", filepath.Join(blocker, "home"))

	ws := filepath.Join(t.TempDir(), ".beads")
	_, err := Open(context.Background(), ws, "fresh", "main")
	assertDoltRootRefusalText(t, err, "HOME", filepath.Join(blocker, "home"))

	dataDir := filepath.Join(ws, "embeddeddolt")
	entries, statErr := os.ReadDir(dataDir)
	if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatalf("stat %s: %v", dataDir, statErr)
	}
	if len(entries) > 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("database directories exist under the data dir: %v", names)
	}
}

// TestEmbeddedOpenUnusableDoltRootTyped checks the typed half of the refusal:
// every unusable root surfaces from Open and OpenReadOnly as a *DoltRootError
// carrying the variable and the path, matches the ErrDoltRootUnusable
// sentinel, and never reads as os.ErrNotExist — which isBootstrapPreviewErr
// above the open would misroute to "no store here".
func TestEmbeddedOpenUnusableDoltRootTyped(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	clearDoltRootPath(t)
	goodHome := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(goodHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", goodHome)

	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), ".beads")
	store, err := Open(ctx, ws, "probe", "main")
	if err != nil {
		t.Fatalf("fixture: open a store under a usable home: %v", err)
	}

	for _, tc := range doltRootBrokenCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(t); reason != "" {
					t.Skip(reason)
				}
			}
			tc.setEnv(t)
			wantPath := tc.path(t)

			assertTyped := func(err error, via string) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s: expected a refusal", via)
				}
				var rootErr *DoltRootError
				if !errors.As(err, &rootErr) {
					t.Fatalf("%s: refusal is not a *DoltRootError: %v", via, err)
				}
				if rootErr.Source != tc.source || rootErr.Path != wantPath {
					t.Errorf("%s: typed refusal reports source=%q path=%q, want %s %s",
						via, rootErr.Source, rootErr.Path, tc.source, wantPath)
				}
				if rootErr.Cause == nil {
					t.Errorf("%s: typed refusal carries no cause", via)
				}
				if !errors.Is(err, ErrDoltRootUnusable) {
					t.Errorf("%s: refusal does not match ErrDoltRootUnusable: %v", via, err)
				}
				if errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s: refusal reads as os.ErrNotExist; isBootstrapPreviewErr would misroute it", via)
				}
			}

			fresh := filepath.Join(t.TempDir(), ".beads")
			_, err := Open(ctx, fresh, "probe", "main")
			assertTyped(err, "Open")

			_, err = OpenReadOnly(ctx, ws, "probe", "main")
			assertTyped(err, "OpenReadOnly")

			// The refusal never rewrites the environment it named.
			if tc.source == "HOME" {
				if got := os.Getenv("HOME"); got != wantPath {
					t.Errorf("Open rewrote HOME to %q", got)
				}
			} else if got := os.Getenv("DOLT_ROOT_PATH"); got == "" {
				t.Error("Open cleared DOLT_ROOT_PATH")
			}
		})
	}

	t.Setenv("HOME", goodHome)
	if err := store.Close(); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}
}

// copyDir copies a database fixture to dst so each case opens its own
// engine on its own directory, never two engines on one directory.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// engineOpenMirroringOpenSQL opens the raw embedded engine on dir exactly
// the way OpenSQL does — same DSN, backoff, connector, ping and USE — minus
// the check under test. It returns the failure, if any, and a cleanup for a
// successful open.
func engineOpenMirroringOpenSQL(ctx context.Context, dir, database string) (error, func() error) {
	cfg, err := doltembed.ParseDSN(buildDSN(dir, database))
	if err != nil {
		return err, nil
	}
	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = 0 // wait until ctx cancellation
	bo.MaxInterval = 5 * time.Second
	cfg.BackOff = bo

	connector, err := doltembed.NewConnector(cfg)
	if err != nil {
		return err, nil
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	cleanup := func() error {
		dbErr := db.Close()
		connErr := connector.Close()
		if errors.Is(dbErr, context.Canceled) {
			dbErr = nil
		}
		if errors.Is(connErr, context.Canceled) {
			connErr = nil
		}
		return errors.Join(dbErr, connErr)
	}
	if err := db.PingContext(ctx); err != nil {
		return errors.Join(err, cleanup()), nil
	}
	if _, err := db.ExecContext(ctx, "USE `"+database+"`"); err != nil {
		return errors.Join(err, cleanup()), nil
	}
	return nil, cleanup
}

// TestEmbeddedDoltRootCheckAgreesWithEngine pins the refusal to the engine's
// own behavior: on a copy of a healthy fixture, checkDoltRoot fails exactly
// when the engine — opened the way OpenSQL opens it, without the check —
// reports the GH#8819 symptom ("database not found" / 1049), and passes on
// the controls (a usable home; a DOLT_ROOT_PATH rescue of a broken home).
// A Dolt bump that changes either side fails this test and retires the
// refusal or its wording.
func TestEmbeddedDoltRootCheckAgreesWithEngine(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	clearDoltRootPath(t)
	goodHome := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(goodHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", goodHome)

	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), ".beads")
	store, err := Open(ctx, ws, "probe", "main")
	if err != nil {
		t.Fatalf("fixture: open a store under a usable home: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}

	rescue := filepath.Join(t.TempDir(), "droot")
	dataDir := filepath.Join(ws, "embeddeddolt")
	cases := append(doltRootBrokenCases(t), []doltRootBrokenCase{
		{
			name: "control_usable_home",
			setEnv: func(t *testing.T) {
				clearDoltRootPath(t)
				t.Setenv("HOME", goodHome)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return goodHome },
		},
		{
			name: "control_dolt_root_path_rescues_home",
			setEnv: func(t *testing.T) {
				t.Setenv("HOME", filepath.Join(doltRootBlocker(t), "home"))
				t.Setenv("DOLT_ROOT_PATH", rescue)
			},
			source: "HOME",
			path:   func(t *testing.T) string { return rescue },
		},
	}...)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				if reason := tc.skip(t); reason != "" {
					t.Skip(reason)
				}
			}
			tc.setEnv(t)

			// A copy of the fixture's data dir: the engine's multi-repo
			// root, whose subdirectories are the databases.
			work := filepath.Join(t.TempDir(), "embeddeddolt")
			copyDir(t, dataDir, work)

			probeErr := checkDoltRoot(work)
			engineErr, cleanup := engineOpenMirroringOpenSQL(ctx, work, "probe")
			if cleanup != nil {
				if err := cleanup(); err != nil {
					t.Logf("engine cleanup: %v", err)
				}
			}
			symptom := engineErr != nil &&
				(strings.Contains(engineErr.Error(), "1049") || strings.Contains(engineErr.Error(), "database not found"))

			if probeErr == nil && symptom {
				t.Fatalf("check passed but the engine reports the 1049 symptom: %v", engineErr)
			}
			if probeErr != nil && !symptom {
				t.Fatalf("check refused (%v) but the engine did not report the 1049 symptom: %v", probeErr, engineErr)
			}
		})
	}
}
