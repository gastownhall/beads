//go:build darwin && cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/beads"
)

// TestBackupAutoSEC003Boundary_Darwin exercises real SEC-003 GetRepoContext
// rejections on macOS, where physical temp paths resolve under /private/...
// and shifting TMPDIR to a sibling temp directory deterministically places
// earlier temp workspaces outside the safe boundary with zero skips.
func TestBackupAutoSEC003Boundary_Darwin(t *testing.T) {
	t.Run("walk-found and cwd-owned SEC-003 workspace preserves GH#4927 remote detection", func(t *testing.T) {
		repoWithOrigin, beadsWithOrigin := newBackupWorkspaceRepoForTest(t, true)
		subDir := filepath.Join(repoWithOrigin, "nested")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("mkdir nested: %v", err)
		}
		repoNoOrigin, _ := newBackupWorkspaceRepoForTest(t, false)

		isolatedTmp := t.TempDir()
		t.Setenv("TMPDIR", isolatedTmp)

		for _, tc := range []struct {
			name     string
			cwd      string
			beadsDir string
			want     bool
		}{
			{name: "walk-found with origin at repo root", cwd: repoWithOrigin, beadsDir: "", want: true},
			{name: "walk-found with origin from subdirectory", cwd: subDir, beadsDir: "", want: true},
			{name: "explicit BEADS_DIR matching cwd workspace with origin", cwd: repoWithOrigin, beadsDir: beadsWithOrigin, want: true},
			{name: "walk-found without remote", cwd: repoNoOrigin, beadsDir: "", want: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prepareBackupAutoDefaultEnv(t, tc.cwd, tc.beadsDir)
				if _, ctxErr := beads.GetRepoContext(); ctxErr == nil || !strings.Contains(ctxErr.Error(), "unsafe location") {
					t.Fatalf("precondition: expected SEC-003 unsafe location error for %s, got %v", tc.cwd, ctxErr)
				}
				if got := backupHasGitRemote(); got != tc.want {
					t.Errorf("backupHasGitRemote() = %v, want %v", got, tc.want)
				}
				if got := isBackupAutoEnabled(); got != tc.want {
					t.Errorf("isBackupAutoEnabled() = %v, want %v", got, tc.want)
				}
			})
		}
	})

	t.Run("foreign explicit SEC-003 BEADS_DIR returns false without probing rejected repo or running fsmonitor", func(t *testing.T) {
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatalf("git not found: %v", err)
		}
		outsideRepo, outsideBeads := newBackupWorkspaceRepoForTest(t, true)
		marker := configureFsmonitorProbe(t, outsideRepo)
		callerRepo, _ := newBackupWorkspaceRepoForTest(t, true)

		isolatedTmp := t.TempDir()
		t.Setenv("TMPDIR", isolatedTmp)
		prepareBackupAutoDefaultEnv(t, callerRepo, outsideBeads)

		if _, ctxErr := beads.GetRepoContext(); ctxErr == nil || !strings.Contains(ctxErr.Error(), "unsafe location") {
			t.Fatalf("precondition: expected SEC-003 unsafe location error for %s, got %v", outsideRepo, ctxErr)
		}

		shimDir := filepath.Join(isolatedTmp, "shim")
		if err := os.MkdirAll(shimDir, 0o755); err != nil {
			t.Fatal(err)
		}
		gitLog := filepath.Join(shimDir, "git.log")
		shim := "#!/bin/sh\nprintf '%s|%s\\n' \"$PWD\" \"$*\" >> '" + gitLog + "'\nexec '" + realGit + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		resetRepoCaches()

		if backupHasGitRemote() {
			t.Error("backupHasGitRemote() = true for foreign SEC-003 rejected workspace, want false")
		}
		if isBackupAutoEnabled() {
			t.Error("isBackupAutoEnabled() = true for foreign SEC-003 rejected workspace, want false")
		}
		if data, err := os.ReadFile(gitLog); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if line != "" && strings.Contains(line, outsideRepo) {
					t.Errorf("foreign SEC-003 rejected workspace was touched by git: %s", line)
				}
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("foreign SEC-003 rejected repository's core.fsmonitor executed")
		}
	})
}
