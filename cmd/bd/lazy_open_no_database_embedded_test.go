//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// lazyOpenEntries lists dir by entry name, sorted, for a before-and-after
// comparison.
func lazyOpenEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

// lazyOpenRelink moves path to a directory of its own elsewhere and leaves a
// symbolic link to it in its place. It returns where path went.
func lazyOpenRelink(t *testing.T, path string) string {
	t.Helper()
	elsewhere := filepath.Join(t.TempDir(), filepath.Base(path))
	if err := os.Rename(path, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, path); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	return elsewhere
}

// lazyOpenBrokenStoreBanner is in what bd prime prints in place of the
// memories when the store fails to open (formatPrimeMemoryUnavailable). A
// workspace with no database has no memories and no broken store, so prime
// prints neither.
const lazyOpenBrokenStoreBanner = "beads storage unavailable"

// TestEmbeddedLazyOpenCreatesNoDatabase pins the store open of the commands
// the root pre-run opens nothing for. bd prime and bd config show open a
// store late, through ensureStoreActive, and only read from it, so the open
// must not create a database where the workspace holds none, and must not
// take a store it cannot read for one that holds none.
func TestEmbeddedLazyOpenCreatesNoDatabase(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	mode := explicitBeadsDirMode{env: bdEnv}
	initArgs := []string{"init", "--quiet", "--non-interactive", "--skip-agents", "--skip-hooks", "--prefix", "real"}
	lazyCommands := [][]string{{"prime"}, {"config", "show"}}
	// doctorCheck takes the same open. The root pre-run opens no store for
	// bd doctor, so unlike config show it reaches the lazy open in a
	// workspace that holds a database too.
	doctorCheck := []string{"doctor", "--check=conventions"}

	// BEADS_DIR names the project root of an initialized workspace instead
	// of its .beads (GH#7034). A config.yaml of the project's own makes
	// discovery route the root, so every command runs with the root as its
	// beads directory.
	t.Run("BEADS_DIR at the project root", func(t *testing.T) {
		home := t.TempDir()
		project := filepath.Join(t.TempDir(), "project")
		// 0755, as a project directory is: the permission warning fires
		// for any directory other users can read.
		if err := os.Mkdir(project, 0o755); err != nil {
			t.Fatal(err)
		}
		// Mkdir's mode is cut by the umask; Chmod's is not.
		if err := os.Chmod(project, 0o755); err != nil {
			t.Fatal(err)
		}
		initGitRepoAt(t, project)
		if stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", initArgs...); err != nil {
			t.Fatalf("bd init: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if err := os.WriteFile(filepath.Join(project, "config.yaml"), []byte("name: myapp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, slip := beads.ProjectRootNamedAsBeadsDir(project); !slip {
			t.Fatalf("fixture: %s is not reported as a project root named as BEADS_DIR", project)
		}
		if info, err := os.Stat(project); err != nil || info.Mode().Perm()&0o077 == 0 {
			t.Fatalf("fixture: %s must be readable by others for the permission warning to apply (info %v, err %v)", project, info, err)
		}
		before := lazyOpenEntries(t, project)

		for _, args := range lazyCommands {
			stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, project, args...)
			if err != nil {
				t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
			}
			if after := lazyOpenEntries(t, project); !slices.Equal(after, before) {
				t.Fatalf("bd %s changed the project root: entries %v, want %v", strings.Join(args, " "), after, before)
			}
			if strings.Contains(stdout, lazyOpenBrokenStoreBanner) {
				t.Errorf("bd %s reports a broken store where there is none:\n%s", strings.Join(args, " "), stdout)
			}
		}

		// bd doctor reports the refusal with the directory BEADS_DIR was
		// meant to name: bd bootstrap and bd init both refuse at a project
		// root, so it does not offer them.
		_, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, project, doctorCheck...)
		if err == nil || !strings.Contains(stderr, "no beads database found") || !strings.Contains(stderr, "BEADS_DIR names the .beads directory itself") {
			t.Errorf("bd %s does not refuse the project root with the BEADS_DIR note: %v\nstderr:\n%s", strings.Join(doctorCheck, " "), err, stderr)
		}
		if strings.Contains(stderr, "bd bootstrap") || strings.Contains(stderr, "bd init") {
			t.Errorf("bd %s offers a remedy that refuses at a project root:\n%s", strings.Join(doctorCheck, " "), stderr)
		}

		// The project root is no beads directory, so no command advises
		// closing it to other users. bd where selects the directory
		// twice; bd list is refused for want of a database.
		for _, args := range append([][]string{{"where"}, {"list"}}, lazyCommands...) {
			_, stderr, _ := runExplicitBeadsDirBD(t, bd, mode, home, project, project, args...)
			if strings.Contains(stderr, "chmod 700") || strings.Contains(stderr, "has permissions") {
				t.Errorf("bd %s advises chmod for the project root:\n%s", strings.Join(args, " "), stderr)
			}
		}
		if after := lazyOpenEntries(t, project); !slices.Equal(after, before) {
			t.Errorf("the project root changed: entries %v, want %v", after, before)
		}
	})

	// A clone that is not bootstrapped yet: .beads holds the tracked
	// config.yaml and no database. An empty database created here sits
	// where bd bootstrap puts the real one.
	t.Run("workspace with no database", func(t *testing.T) {
		home := t.TempDir()
		project := t.TempDir()
		initGitRepoAt(t, project)
		workspace := filepath.Join(project, ".beads")
		if err := os.Mkdir(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("issue-prefix: real\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := lazyOpenEntries(t, workspace)

		for _, args := range lazyCommands {
			stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", args...)
			if err != nil {
				t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
			}
			if after := lazyOpenEntries(t, workspace); !slices.Equal(after, before) {
				t.Fatalf("bd %s changed %s: entries %v, want %v", strings.Join(args, " "), workspace, after, before)
			}
			if strings.Contains(stdout, lazyOpenBrokenStoreBanner) {
				t.Errorf("bd %s reports a broken store where there is none:\n%s", strings.Join(args, " "), stdout)
			}
		}

		// bd doctor created the database too, read it and reported it clean
		// with exit 0. It refuses now, naming bd bootstrap.
		_, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", doctorCheck...)
		if err == nil || !strings.Contains(stderr, "no beads database found") || !strings.Contains(stderr, "run 'bd bootstrap'") {
			t.Errorf("bd %s does not refuse a workspace with no database: %v\nstderr:\n%s", strings.Join(doctorCheck, " "), err, stderr)
		}
		if after := lazyOpenEntries(t, workspace); !slices.Equal(after, before) {
			t.Errorf("bd %s changed %s: entries %v, want %v", strings.Join(doctorCheck, " "), workspace, after, before)
		}
	})

	// The same open still reads the database a workspace holds: prime
	// prints its memories and doctor checks it. That holds too when the
	// store is reached through a symbolic link the engine follows, at the
	// embeddeddolt directory or at a database's .dolt marker; the root
	// pre-run opens both for every other command. config show, which the
	// root pre-run opens a store for once a database is there, still lists
	// its database-stored keys.
	for _, layout := range []struct{ name, linked string }{
		{name: "workspace with a database"},
		{name: "workspace with a database behind a symbolic link", linked: "embeddeddolt"},
		{name: "workspace with a database whose .dolt is a symbolic link", linked: ".dolt"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			home := t.TempDir()
			project := t.TempDir()
			initGitRepoAt(t, project)
			if stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", initArgs...); err != nil {
				t.Fatalf("bd init: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			const memory = "the lazy open reads this"
			if stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", "remember", memory, "--key", "lazy-open-probe"); err != nil {
				t.Fatalf("bd remember: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			beadsDir := filepath.Join(project, ".beads")
			switch layout.linked {
			case "embeddeddolt":
				lazyOpenRelink(t, filepath.Join(beadsDir, "embeddeddolt"))
			case ".dolt":
				databases := embeddeddolt.Databases(beadsDir)
				if len(databases) != 1 {
					t.Fatalf("fixture: bd init left databases %v, want one", databases)
				}
				lazyOpenRelink(t, filepath.Join(beadsDir, "embeddeddolt", databases[0], ".dolt"))
			}
			stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", "prime")
			if err != nil || !strings.Contains(stdout, memory) {
				t.Errorf("bd prime does not print the workspace's memory: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			stdout, stderr, err = runExplicitBeadsDirBD(t, bd, mode, home, project, "", doctorCheck...)
			if err != nil {
				t.Errorf("bd %s fails on the workspace's database: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(doctorCheck, " "), err, stdout, stderr)
			}
			stdout, stderr, err = runExplicitBeadsDirBD(t, bd, mode, home, project, "", "config", "show")
			if err != nil || !strings.Contains(stdout, "(database)") {
				t.Errorf("bd config show lists no database-stored key: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
		})
	}

	// A store that is there but cannot be read is not a workspace with no
	// database: prime prints its storage unavailable banner for it (gh#5877),
	// and doctor reports the open that failed, not "holds no database" and
	// bd bootstrap. Both happen when a sudo run leaves the store root-owned
	// and when the disk the store, or a database's .dolt marker, is linked to
	// is not mounted.
	for _, layout := range []struct {
		name string
		// permissions marks a layout that needs permission bits to stop a
		// read, which they do not for root.
		permissions bool
		unreadable  func(t *testing.T, store string)
	}{
		{
			name:        "workspace whose store cannot be read",
			permissions: true,
			unreadable: func(t *testing.T, store string) {
				t.Helper()
				if err := os.Chmod(store, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(store, 0o700) })
			},
		},
		{
			name: "workspace whose store is a link to a directory that is gone",
			unreadable: func(t *testing.T, store string) {
				t.Helper()
				elsewhere := lazyOpenRelink(t, store)
				if err := os.Rename(elsewhere, elsewhere+"-unmounted"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "workspace whose database's .dolt is a link to a directory that is gone",
			unreadable: func(t *testing.T, store string) {
				t.Helper()
				databases := embeddeddolt.Databases(filepath.Dir(store))
				if len(databases) != 1 {
					t.Fatalf("fixture: bd init left databases %v, want one", databases)
				}
				elsewhere := lazyOpenRelink(t, filepath.Join(store, databases[0], ".dolt"))
				if err := os.Rename(elsewhere, elsewhere+"-unmounted"); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(layout.name, func(t *testing.T) {
			if layout.permissions && os.Geteuid() == 0 {
				t.Skip("root reads any directory")
			}
			home := t.TempDir()
			project := t.TempDir()
			initGitRepoAt(t, project)
			if stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", initArgs...); err != nil {
				t.Fatalf("bd init: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			if stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", "remember", "unread", "--key", "lazy-open-probe"); err != nil {
				t.Fatalf("bd remember: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			layout.unreadable(t, filepath.Join(project, ".beads", "embeddeddolt"))

			stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", "prime")
			if err != nil || !strings.Contains(stdout, lazyOpenBrokenStoreBanner) {
				t.Errorf("bd prime does not report the store it cannot read: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			_, stderr, err = runExplicitBeadsDirBD(t, bd, mode, home, project, "", doctorCheck...)
			if err == nil || !strings.Contains(stderr, "failed to open database") || strings.Contains(stderr, "holds no database") || strings.Contains(stderr, "bd bootstrap") {
				t.Errorf("bd %s does not report the store it cannot read as a failed open: %v\nstderr:\n%s", strings.Join(doctorCheck, " "), err, stderr)
			}
		})
	}
}
