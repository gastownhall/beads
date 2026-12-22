//go:build cgo

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestBackupStatusWorkspaceGitRemoteOutsideGitCWD pins GH#5742: `bd backup
// status` must determine auto-backup state from the beads workspace repo
// (BEADS_DIR) rather than the caller's non-git process cwd.
func TestBackupStatusWorkspaceGitRemoteOutsideGitCWD(t *testing.T) {
	setupRepo := func(t *testing.T, withOrigin bool) (repoDir, beadsDir string) {
		t.Helper()
		repoDir = t.TempDir()
		if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
			repoDir = resolved
		}
		initGitRepoAt(t, repoDir)
		if withOrigin {
			cmd := gitCommand("remote", "add", "origin", "https://example.invalid/status.git")
			cmd.Dir = repoDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git remote add origin: %v\n%s", err, out)
			}
		}
		beadsDir = filepath.Join(repoDir, ".beads")
		if err := os.MkdirAll(filepath.Join(beadsDir, "embeddeddolt"), 0o700); err != nil {
			t.Fatalf("mkdir embeddeddolt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt"}`+"\n"), 0o600); err != nil {
			t.Fatalf("write metadata.json: %v", err)
		}
		return repoDir, beadsDir
	}

	prepareEnv := func(t *testing.T, beadsDir string) {
		t.Helper()
		emptyGlobal := filepath.Join(t.TempDir(), "empty.gitconfig")
		if err := os.WriteFile(emptyGlobal, nil, 0o600); err != nil {
			t.Fatalf("write empty gitconfig: %v", err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", emptyGlobal)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Chdir(t.TempDir())
		t.Setenv("BEADS_DIR", beadsDir)
		t.Setenv("BD_JSON_ENVELOPE", "0")
		os.Unsetenv("BD_BACKUP_ENABLED")
		t.Cleanup(func() { os.Unsetenv("BD_BACKUP_ENABLED") })
		os.Unsetenv("BEADS_DOLT_SHARED_SERVER")
		t.Cleanup(func() { os.Unsetenv("BEADS_DOLT_SHARED_SERVER") })
		initConfigForTest(t)

		oldJSONOutput := jsonOutput
		oldProxiedServerMode := proxiedServerMode
		oldServerMode := serverMode
		oldChangeDir := changeDir
		jsonOutput = false
		proxiedServerMode = false
		serverMode = false
		changeDir = ""
		resetCommandContext()
		resetRepoCaches()
		t.Cleanup(func() {
			jsonOutput = oldJSONOutput
			proxiedServerMode = oldProxiedServerMode
			serverMode = oldServerMode
			changeDir = oldChangeDir
			resetCommandContext()
			resetRepoCaches()
		})

		dir, err := backupDir()
		if err != nil {
			t.Fatalf("backupDir: %v", err)
		}
		seeded := &backupState{Timestamp: time.Now().UTC().Add(-5 * time.Minute), LastDoltCommit: "deadbeef"}
		if err := saveBackupState(dir, seeded); err != nil {
			t.Fatalf("saveBackupState: %v", err)
		}
	}

	sizeDatabase := func(context.Context) (int64, bool, error) {
		return 2048, true, nil
	}

	t.Run("BEADS_DIR with origin reports auto-enabled from non-git cwd", func(t *testing.T) {
		_, beadsDir := setupRepo(t, true)
		prepareEnv(t, beadsDir)

		cmd := newBackupStatusTestRoot(sizeDatabase)
		cmd.SetArgs([]string{"backup", "status"})
		stdout, stderr, err := executeBackupStatusCommand(t, cmd)
		if err != nil {
			t.Fatalf("backup status: %v (stderr=%q)", err, stderr)
		}
		if !strings.Contains(stdout, "Last backup:") {
			t.Errorf("status missing Last backup section:\n%s", stdout)
		}
		if !strings.Contains(stdout, "Config: enabled=true (auto: git remote detected)") {
			t.Errorf("status = %q, want enabled=true (auto: git remote detected)", stdout)
		}
	})

	t.Run("BEADS_DIR without remote reports auto-disabled from non-git cwd", func(t *testing.T) {
		_, beadsDir := setupRepo(t, false)
		prepareEnv(t, beadsDir)

		cmd := newBackupStatusTestRoot(sizeDatabase)
		cmd.SetArgs([]string{"backup", "status"})
		stdout, stderr, err := executeBackupStatusCommand(t, cmd)
		if err != nil {
			t.Fatalf("backup status: %v (stderr=%q)", err, stderr)
		}
		if !strings.Contains(stdout, "Config: enabled=false (auto: no git remote)") {
			t.Errorf("status = %q, want enabled=false (auto: no git remote)", stdout)
		}
	})

	t.Run("refused external BEADS_DIR reports auto-disabled without running fsmonitor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fsmonitor marker fixture uses a POSIX shell script")
		}
		repoDir, beadsDir := setupRepo(t, true)
		scriptsDir := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(scriptsDir); err == nil {
			scriptsDir = resolved
		}
		marker := filepath.Join(scriptsDir, "status-fsmonitor-ran")
		hook := filepath.Join(scriptsDir, "fsmonitor.sh")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
			t.Fatalf("write fsmonitor hook: %v", err)
		}
		cfgCmd := gitCommand("config", "core.fsmonitor", hook)
		cfgCmd.Dir = repoDir
		if out, err := cfgCmd.CombinedOutput(); err != nil {
			t.Fatalf("git config core.fsmonitor: %v\n%s", err, out)
		}

		prepareEnv(t, beadsDir)
		t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
		resetRepoCaches()
		if out, err := exec.Command("git", "-C", repoDir, "rev-parse", "--git-dir").CombinedOutput(); err == nil {
			t.Fatalf("precondition: git did not enforce safe.directory under GIT_TEST_ASSUME_DIFFERENT_OWNER: %s", out)
		}

		cmd := newBackupStatusTestRoot(sizeDatabase)
		cmd.SetArgs([]string{"backup", "status"})
		stdout, stderr, err := executeBackupStatusCommand(t, cmd)
		if err != nil {
			t.Fatalf("backup status: %v (stderr=%q)", err, stderr)
		}
		if !strings.Contains(stdout, "Config: enabled=false (auto: no git remote)") {
			t.Errorf("status = %q, want enabled=false (auto: no git remote)", stdout)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("refused external repository's core.fsmonitor executed during backup status")
		}
	})
}
