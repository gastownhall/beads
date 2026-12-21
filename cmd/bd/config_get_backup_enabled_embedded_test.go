//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestConfigGetBackupEnabled_EffectiveValue_Embedded(t *testing.T) {
	runConfigGetBackupEnabledEffectiveValueCases(t, []backupEnabledEffectiveValueCase{
		{
			name:         "unset + no remote → off (no git remote)",
			envVal:       "\x00",
			hasRemote:    false,
			wantPrefix:   "false ",
			wantContains: "no git remote",
		},
		{
			name:         "unset + remote → on (git remote)",
			envVal:       "\x00",
			hasRemote:    true,
			wantPrefix:   "true ",
			wantContains: "git remote detected",
		},
	})
}

func TestConfigGetBackupEnabled_WorkspaceGitRemoteOutsideGitCWD(t *testing.T) {
	runGet := func(t *testing.T, asJSON bool) string {
		t.Helper()
		savePersistentPreRunState(t)
		oldJSON := jsonOutput
		jsonOutput = asJSON
		t.Cleanup(func() { jsonOutput = oldJSON })

		if err := rootCmd.PersistentPreRunE(configGetCmd, []string{"backup.enabled"}); err != nil {
			t.Fatalf("PersistentPreRunE(config get backup.enabled): %v", err)
		}
		jsonOutput = asJSON
		return captureStdout(t, runConfigGetBackupEnabled)
	}

	t.Run("BEADS_DIR with origin from non-git cwd reports true", func(t *testing.T) {
		_, beadsDir := newBackupWorkspaceRepoForTest(t, true)
		prepareBackupAutoDefaultEnv(t, t.TempDir(), beadsDir)

		out := runGet(t, false)
		if !strings.HasPrefix(out, "true ") || !strings.Contains(out, "git remote detected") {
			t.Errorf("human output = %q, want true with git remote detected", out)
		}

		jsonOut := runGet(t, true)
		var payload struct {
			Key       string `json:"key"`
			Value     bool   `json:"value"`
			Effective bool   `json:"effective"`
			Source    string `json:"source"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
			t.Fatalf("unmarshal json output: %v\nraw: %s", err, jsonOut)
		}
		if payload.Key != "backup.enabled" || !payload.Value || !payload.Effective || payload.Source != "default" {
			t.Errorf("json output = %+v, want effective=true value=true source=default", payload)
		}
	})

	t.Run("BEADS_DIR without remote from non-git cwd reports false", func(t *testing.T) {
		_, beadsDir := newBackupWorkspaceRepoForTest(t, false)
		prepareBackupAutoDefaultEnv(t, t.TempDir(), beadsDir)

		out := runGet(t, false)
		if !strings.HasPrefix(out, "false ") || !strings.Contains(out, "no git remote") {
			t.Errorf("human output = %q, want false with no git remote", out)
		}
	})

	t.Run("-C flag pointing at repo with origin from non-git cwd reports true", func(t *testing.T) {
		repoDir, _ := newBackupWorkspaceRepoForTest(t, true)
		prepareBackupAutoDefaultEnv(t, t.TempDir(), "")
		changeDir = repoDir

		out := runGet(t, false)
		if !strings.HasPrefix(out, "true ") || !strings.Contains(out, "git remote detected") {
			t.Errorf("human output = %q, want true with git remote detected", out)
		}
	})

	t.Run("refused external BEADS_DIR reports false without running fsmonitor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fsmonitor marker fixture uses a POSIX shell script")
		}
		repoDir, beadsDir := newBackupWorkspaceRepoForTest(t, true)
		marker := configureFsmonitorProbe(t, repoDir)
		prepareBackupAutoDefaultEnv(t, t.TempDir(), beadsDir)
		t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
		resetRepoCaches()
		if out, err := exec.Command("git", "-C", repoDir, "rev-parse", "--git-dir").CombinedOutput(); err == nil {
			t.Fatalf("precondition: git did not enforce safe.directory under GIT_TEST_ASSUME_DIFFERENT_OWNER: %s", out)
		}

		out := runGet(t, false)
		if !strings.HasPrefix(out, "false ") || !strings.Contains(out, "no git remote") {
			t.Errorf("human output = %q, want false with no git remote", out)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("refused external repository's core.fsmonitor executed during config get backup.enabled")
		}
	})
}
