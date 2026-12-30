package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/stretchr/testify/require"
)

// newExternalHooksStorageRepo creates a repository and chdirs into it. Its Beads
// storage is inside the repository ("in_repository") or outside it, selected by
// BEADS_DIR or by a .beads/redirect file. It returns resolved paths.
func newExternalHooksStorageRepo(t *testing.T, selectBy string) (repo, storage string) {
	t.Helper()
	isolateBeadsDirForTest(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo = filepath.Join(root, "repo")
	storage = filepath.Join(root, "storage", ".beads")
	if selectBy == "in_repository" {
		storage = filepath.Join(repo, ".beads")
	}
	writeFileForWorktreeTest(t, filepath.Join(storage, "metadata.json"), []byte("{}\n"))
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGitForWorktreeTest(t, repo, "init", "-q")
	switch selectBy {
	case "BEADS_DIR":
		t.Setenv("BEADS_DIR", storage)
	case "redirect":
		writeFileForWorktreeTest(t, filepath.Join(repo, ".beads", "redirect"), []byte(storage+"\n"))
	}
	t.Chdir(repo)
	beads.ResetCaches()
	git.ResetCaches()
	t.Cleanup(beads.ResetCaches)
	t.Cleanup(git.ResetCaches)
	return repo, storage
}

func installHooksInModeForTest(t *testing.T, mode string) string {
	t.Helper()
	setStandaloneHookMode(t, mode)
	return captureStdout(t, func() error { return hooksInstallCmd.RunE(hooksInstallCmd, nil) })
}

func configuredHooksPathForTest(t *testing.T) string {
	t.Helper()
	out, err := gitCommand("config", "--local", "--get", "core.hooksPath").Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// TestSharedHooksInstallSkipsExternalStorageHooks pins GH#7023: hooks in the
// selected storage's hooks/ are not copied into the committed .beads-hooks/,
// just as hooks in an in-repository .beads/hooks/ are not.
func TestSharedHooksInstallSkipsExternalStorageHooks(t *testing.T) {
	const sentinel = "echo storage-user-hook-sentinel"
	for _, name := range []string{"in_repository", "BEADS_DIR", "redirect", "symlinked_hooks_path"} {
		t.Run(name, func(t *testing.T) {
			selectBy := name
			if name == "symlinked_hooks_path" {
				selectBy = "BEADS_DIR"
			}
			repo, storage := newExternalHooksStorageRepo(t, selectBy)
			storageHooks := filepath.Join(storage, "hooks")
			// pre-commit gains the bd section; commit-msg stays wholly user-owned.
			for _, hook := range []string{"pre-commit", "commit-msg"} {
				writeFileForWorktreeTest(t, filepath.Join(storageHooks, hook), []byte("#!/bin/sh\n"+sentinel+"\n"))
			}
			installHooksInModeForTest(t, "beads")
			storagePreCommit := readFileForWorktreeTest(t, filepath.Join(storageHooks, "pre-commit"))
			require.Contains(t, storagePreCommit, sentinel)
			require.Contains(t, storagePreCommit, hookSectionBeginPrefix)
			if name == "symlinked_hooks_path" {
				alias := filepath.Join(filepath.Dir(repo), "storage-alias")
				if err := os.Symlink(storage, alias); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				runGitForWorktreeTest(t, repo, "config", "--local", "core.hooksPath", filepath.Join(alias, "hooks"))
			}

			installHooksInModeForTest(t, "shared")

			shared := filepath.Join(repo, ".beads-hooks")
			require.NotContains(t, readFileForWorktreeTest(t, filepath.Join(shared, "pre-commit")), sentinel)
			require.Contains(t, readFileForWorktreeTest(t, filepath.Join(shared, "pre-commit")), hookSectionBeginPrefix)
			require.NoFileExists(t, filepath.Join(shared, "commit-msg"))
			require.Equal(t, storagePreCommit, readFileForWorktreeTest(t, filepath.Join(storageHooks, "pre-commit")))
			require.Equal(t, "#!/bin/sh\n"+sentinel+"\n", readFileForWorktreeTest(t, filepath.Join(storageHooks, "commit-msg")))
			require.Equal(t, shared, configuredHooksPathForTest(t))
		})
	}
}

// TestSharedHooksInstallKeepsThirdPartyHooksWithExternalStorage is the control:
// a hooks directory that is not the selected storage's is still preserved.
func TestSharedHooksInstallKeepsThirdPartyHooksWithExternalStorage(t *testing.T) {
	repo, _ := newExternalHooksStorageRepo(t, "BEADS_DIR")
	thirdParty := filepath.Join(filepath.Dir(repo), "third-party-hooks")
	const content = "#!/bin/sh\necho third-party\n"
	writeFileForWorktreeTest(t, filepath.Join(thirdParty, "commit-msg"), []byte(content))
	runGitForWorktreeTest(t, repo, "config", "--local", "core.hooksPath", thirdParty)

	installHooksInModeForTest(t, "shared")

	require.Equal(t, content, readFileForWorktreeTest(t, filepath.Join(repo, ".beads-hooks", "commit-msg")))
}

// TestSelectedInitHooksPreservationUsesCapturedStorage covers bd init, which
// installs into the storage it captured even when BEADS_DIR names another one.
// Hooks in that other storage were in effect for the selected project, so they
// are preserved. Hooks already in the captured storage are not copied again.
func TestSelectedInitHooksPreservationUsesCapturedStorage(t *testing.T) {
	const content = "#!/bin/sh\necho user-only-hook-sentinel\n"
	for _, current := range []string{"ambient_storage", "captured_storage"} {
		t.Run(current, func(t *testing.T) {
			selected, decoy, storage, common := newInitHooksFixture(t)
			ambient := filepath.Join(decoy, ".beads")
			writeFileForWorktreeTest(t, filepath.Join(ambient, "metadata.json"), []byte("{}\n"))
			beads.ResetCaches()
			t.Cleanup(beads.ResetCaches)

			destination := filepath.Join(storage, "hooks")
			source, configured := filepath.Join(ambient, "hooks"), filepath.Join(ambient, "hooks")
			if current == "captured_storage" {
				alias := filepath.Join(t.TempDir(), "storage-alias")
				if err := os.Symlink(storage, alias); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				source, configured = destination, filepath.Join(alias, "hooks")
			}
			// pre-commit gains the bd section; post-rewrite stays wholly user-owned.
			for _, hook := range []string{"pre-commit", "post-rewrite"} {
				writeFileForWorktreeTest(t, filepath.Join(source, hook), []byte(content))
				require.NoError(t, os.Chmod(filepath.Join(source, hook), 0o755))
			}
			initExcludeGit(t, selected, "config", "--local", "core.hooksPath", configured)
			require.True(t, utils.PathsEqual(filepath.Join(ambient, "hooks"), doctor.BeadsManagedStorageHooksDir()),
				"the ambient storage must differ from the captured storage")

			fs, _, err := withInitHooks(nil, selected, storage)
			require.NoError(t, err)
			require.NoError(t, fs.InstallGitHooks(t.Context(), domain.HooksInstallParams{HookNames: managedHookNames, BeadsHooks: true}))

			got := initExcludeGit(t, selected, "config", "--file", filepath.Join(common, "config"), "--get", "core.hooksPath")
			require.True(t, utils.PathsEqual(destination, got), "core.hooksPath = %q, want %q", got, destination)
			require.Equal(t, content, readFileForWorktreeTest(t, filepath.Join(destination, "post-rewrite")))
			preCommit := readFileForWorktreeTest(t, filepath.Join(destination, "pre-commit"))
			require.Contains(t, preCommit, "echo user-only-hook-sentinel")
			require.Equal(t, 1, strings.Count(preCommit, hookSectionBeginPrefix))
			if current == "ambient_storage" {
				for _, hook := range []string{"pre-commit", "post-rewrite"} {
					require.Equal(t, content, readFileForWorktreeTest(t, filepath.Join(source, hook)))
				}
			}
		})
	}
}

// TestBeadsHooksInstallReportsConfiguredPath pins the other half of GH#7023: the
// success message names the directory Git is configured to run hooks from.
func TestBeadsHooksInstallReportsConfiguredPath(t *testing.T) {
	for _, selectBy := range []string{"in_repository", "BEADS_DIR", "redirect"} {
		t.Run(selectBy, func(t *testing.T) {
			_, storage := newExternalHooksStorageRepo(t, selectBy)

			out := installHooksInModeForTest(t, "beads")

			configured := configuredHooksPathForTest(t)
			require.Equal(t, filepath.Join(storage, "hooks"), configured)
			require.Contains(t, out, "Hooks installed to: "+configured+"\n")
			require.Contains(t, out, "Git config set: core.hooksPath="+configured+"\n")
		})
	}
}
