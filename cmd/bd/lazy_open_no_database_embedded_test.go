//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/beads"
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

// lazyOpenBrokenStoreBanner is in what bd prime prints in place of the
// memories when the store fails to open (formatPrimeMemoryUnavailable). A
// workspace with no database has no memories and no broken store, so prime
// prints neither.
const lazyOpenBrokenStoreBanner = "beads storage unavailable"

// TestEmbeddedLazyOpenCreatesNoDatabase pins the store open of the commands
// the root pre-run opens nothing for. bd prime and bd config show open a
// store late, through ensureStoreActive, and only read from it, so the open
// must not create a database where the workspace holds none.
func TestEmbeddedLazyOpenCreatesNoDatabase(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	mode := explicitBeadsDirMode{env: bdEnv}
	initArgs := []string{"init", "--quiet", "--non-interactive", "--skip-agents", "--skip-hooks", "--prefix", "real"}
	lazyCommands := [][]string{{"prime"}, {"config", "show"}}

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
	})

	// The same open still reads the database a workspace holds: prime
	// prints its memories and config show its database-stored keys. That
	// holds too when the embeddeddolt directory is a symbolic link to a
	// directory elsewhere, which the root pre-run opens for every other
	// command and the refusal's own probe does not follow.
	for _, linked := range []bool{false, true} {
		name := "workspace with a database"
		if linked {
			name = "workspace with a database behind a symbolic link"
		}
		t.Run(name, func(t *testing.T) {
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
			if linked {
				data := filepath.Join(project, ".beads", "embeddeddolt")
				elsewhere := filepath.Join(t.TempDir(), "embeddeddolt-data")
				if err := os.Rename(data, elsewhere); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, data); err != nil {
					t.Skipf("no symbolic links here: %v", err)
				}
			}
			stdout, stderr, err := runExplicitBeadsDirBD(t, bd, mode, home, project, "", "prime")
			if err != nil || !strings.Contains(stdout, memory) {
				t.Errorf("bd prime does not print the workspace's memory: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			stdout, stderr, err = runExplicitBeadsDirBD(t, bd, mode, home, project, "", "config", "show")
			if err != nil || !strings.Contains(stdout, "(database)") {
				t.Errorf("bd config show lists no database-stored key: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
		})
	}
}
