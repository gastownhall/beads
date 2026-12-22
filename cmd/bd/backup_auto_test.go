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

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
)

func TestIsBackupAutoEnabled(t *testing.T) {
	// Cannot be parallel: modifies global backupHasGitRemote and env vars.

	tests := []struct {
		name         string
		envVal       string // "\x00" = not set, "" = set to empty, "true"/"false"/"0" = explicit
		hasRemote    bool
		sharedServer bool // BEADS_DOLT_SHARED_SERVER=1 → usesSQLServer() true
		wantResult   bool
	}{
		{
			name:       "default + git remote → enabled",
			envVal:     "\x00",
			hasRemote:  true,
			wantResult: true,
		},
		{
			name:       "default + no git remote → disabled",
			envVal:     "\x00",
			hasRemote:  false,
			wantResult: false,
		},
		{
			name:       "explicit true + no remote → enabled",
			envVal:     "true",
			hasRemote:  false,
			wantResult: true,
		},
		{
			name:       "explicit false + remote → disabled",
			envVal:     "false",
			hasRemote:  true,
			wantResult: false,
		},
		{
			name:       "explicit 0 + remote → disabled",
			envVal:     "0",
			hasRemote:  true,
			wantResult: false,
		},
		{
			name:       "empty string + remote → disabled (env set = explicit)",
			envVal:     "",
			hasRemote:  true,
			wantResult: false,
		},
		{
			// wy-zrmqr: unset default must NOT auto-enable in sql-server
			// mode even with a git remote — N clients racing one backup
			// name was the storm amplifier in the 2026-07 CPU-pin incident.
			name:         "default + git remote + sql-server mode → disabled",
			envVal:       "\x00",
			hasRemote:    true,
			sharedServer: true,
			wantResult:   false,
		},
		{
			// Explicit opt-in still honored in sql-server mode: operators
			// who coordinate destinations themselves may turn it on.
			name:         "explicit true + sql-server mode → enabled",
			envVal:       "true",
			hasRemote:    false,
			sharedServer: true,
			wantResult:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Isolate CWD and BEADS_DIR before config.Initialize() below.
			// Without this, a leaked BEADS_DIR (or cwd left inside the repo
			// tree by an earlier no-DB command in the same test binary) lets
			// Initialize() load a real ambient config.yaml with an explicit
			// backup.enabled value, which wins over the computed default
			// these cases assert on (be-yjp4z).
			t.Chdir(t.TempDir())
			t.Setenv("BEADS_DIR", "")
			t.Setenv("BEADS_TEST_IGNORE_REPO_CONFIG", "1")

			// Stub backupHasGitRemote
			orig := backupHasGitRemote
			backupHasGitRemote = func() bool { return tt.hasRemote }
			t.Cleanup(func() { backupHasGitRemote = orig })

			if tt.sharedServer {
				t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
			} else {
				os.Unsetenv("BEADS_DOLT_SHARED_SERVER")
				t.Cleanup(func() { os.Unsetenv("BEADS_DOLT_SHARED_SERVER") })
			}

			// Set env var: "\x00" = unset, anything else = set to that value
			if tt.envVal == "\x00" {
				os.Unsetenv("BD_BACKUP_ENABLED")
				t.Cleanup(func() { os.Unsetenv("BD_BACKUP_ENABLED") })
			} else {
				t.Setenv("BD_BACKUP_ENABLED", tt.envVal)
			}

			config.ResetForTesting()
			t.Cleanup(func() { config.ResetForTesting() })
			if err := config.Initialize(); err != nil {
				t.Fatalf("config.Initialize: %v", err)
			}

			got := isBackupAutoEnabled()
			if got != tt.wantResult {
				t.Errorf("isBackupAutoEnabled() = %v, want %v", got, tt.wantResult)
			}
		})
	}
}

// TestBackupAutoStatusNote pins the reason `bd backup status` prints beside
// the effective backup.enabled value against the reason isBackupAutoEnabled
// actually used — the two are computed in different files and drifted apart
// once already.
//
// The regression this locks down arrived with the proxied-parity S3 slice
// (PR #6584): honoring the backup family on managed-local made `bd backup
// status` reachable on a proxied server for the first time, where it rendered
// the embedded-mode footnote "(auto: no git remote)". On any sql-server shape
// the value is false because usesSQLServer() short-circuits, whether or not a
// remote exists, so that reason was simply untrue. Since the proxied post-run
// arm gained its auto-backup hook, an explicit opt-in on proxied is honored
// and needs no caveat.
//
// Cannot be parallel: mutates the proxiedServerMode global, backupHasGitRemote
// and env vars.
func TestBackupAutoStatusNote(t *testing.T) {
	tests := []struct {
		name         string
		envVal       string // "\x00" = not set, otherwise explicit backup.enabled
		hasRemote    bool
		sharedServer bool // BEADS_DOLT_SHARED_SERVER=1 → usesSQLServer() true
		proxied      bool // proxiedServerMode → usesProxiedServer() true
		wantEnabled  bool
		wantNote     string
	}{
		{
			name:        "embedded default + git remote → unchanged",
			envVal:      "\x00",
			hasRemote:   true,
			wantEnabled: true,
			wantNote:    "auto: git remote detected",
		},
		{
			name:        "embedded default + no git remote → unchanged",
			envVal:      "\x00",
			hasRemote:   false,
			wantEnabled: false,
			wantNote:    "auto: no git remote",
		},
		{
			name:        "embedded explicit → no note, the source explains it",
			envVal:      "true",
			hasRemote:   false,
			wantEnabled: true,
			wantNote:    "",
		},
		{
			// Pre-fix this case printed "auto: no git remote" even with a
			// remote configured: server mode, not the remote, is the reason.
			name:         "sql-server default + git remote → server mode, not the remote",
			envVal:       "\x00",
			hasRemote:    true,
			sharedServer: true,
			wantEnabled:  false,
			wantNote:     "auto: off in sql-server mode",
		},
		{
			// Non-proxied server mode keeps its post-run hook, so an explicit
			// opt-in really does work there and needs no caveat.
			name:         "sql-server explicit opt-in → no note",
			envVal:       "true",
			hasRemote:    false,
			sharedServer: true,
			wantEnabled:  true,
			wantNote:     "",
		},
		{
			// Proxied is server mode: the default is off whether or not a
			// remote exists, and the note names the opt-in that now works.
			name:        "proxied default → off, names the opt-in, not the remote",
			envVal:      "\x00",
			hasRemote:   true,
			proxied:     true,
			wantEnabled: false,
			wantNote:    "auto: off in proxied-server mode; set backup.enabled=true to opt in",
		},
		{
			// The proxied post-run arm runs auto-backup on managed-local (the
			// only proxied shape status renders on), so an explicit opt-in is
			// real there and needs no caveat.
			name:        "proxied explicit opt-in → honored, no note",
			envVal:      "true",
			hasRemote:   false,
			proxied:     true,
			wantEnabled: true,
			wantNote:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Same isolation as TestIsBackupAutoEnabled: a leaked BEADS_DIR or
			// a cwd inside the repo tree lets Initialize() load an ambient
			// config.yaml whose explicit backup.enabled wins over the computed
			// default these cases assert on (be-yjp4z).
			t.Chdir(t.TempDir())
			t.Setenv("BEADS_DIR", "")
			t.Setenv("BEADS_TEST_IGNORE_REPO_CONFIG", "1")

			orig := backupHasGitRemote
			backupHasGitRemote = func() bool { return tt.hasRemote }
			t.Cleanup(func() { backupHasGitRemote = orig })

			origProxied := proxiedServerMode
			proxiedServerMode = tt.proxied
			t.Cleanup(func() { proxiedServerMode = origProxied })

			if tt.sharedServer {
				t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
			} else {
				os.Unsetenv("BEADS_DOLT_SHARED_SERVER")
				t.Cleanup(func() { os.Unsetenv("BEADS_DOLT_SHARED_SERVER") })
			}

			if tt.envVal == "\x00" {
				os.Unsetenv("BD_BACKUP_ENABLED")
				t.Cleanup(func() { os.Unsetenv("BD_BACKUP_ENABLED") })
			} else {
				t.Setenv("BD_BACKUP_ENABLED", tt.envVal)
			}

			config.ResetForTesting()
			t.Cleanup(func() { config.ResetForTesting() })
			if err := config.Initialize(); err != nil {
				t.Fatalf("config.Initialize: %v", err)
			}

			// Take the value the way backup status does, so the note is pinned
			// against the number it is printed beside rather than a literal.
			enabled := isBackupAutoEnabled()
			if enabled != tt.wantEnabled {
				t.Fatalf("isBackupAutoEnabled() = %v, want %v", enabled, tt.wantEnabled)
			}
			if got := backupAutoStatusNote(enabled); got != tt.wantNote {
				t.Errorf("backupAutoStatusNote(%v) = %q, want %q", enabled, got, tt.wantNote)
			}
		})
	}
}

// TestClientServerShareFilesystem_GH3523 pins the gating logic that
// suppresses auto-backup's file:// register when the Dolt server
// runs on a different filesystem from the client. Pre-fix every
// command emitted "auto-backup failed: register backup remote: ...
// failed to create directory ..." for operators with an external
// (non-localhost) Dolt server.
func TestClientServerShareFilesystem_GH3523(t *testing.T) {
	tests := []struct {
		name      string
		envHost   string // "\x00" = unset
		yamlHost  string // "\x00" = unset
		wantShare bool
	}{
		{
			name:      "no env, no yaml → embedded/local, share=true",
			envHost:   "\x00",
			yamlHost:  "\x00",
			wantShare: true,
		},
		{
			name:      "env=localhost → local, share=true",
			envHost:   "localhost",
			yamlHost:  "\x00",
			wantShare: true,
		},
		{
			name:      "env=127.0.0.1 → local, share=true",
			envHost:   "127.0.0.1",
			yamlHost:  "\x00",
			wantShare: true,
		},
		{
			name:      "env=non-localhost IP → external, share=false",
			envHost:   "192.0.2.10",
			yamlHost:  "\x00",
			wantShare: false,
		},
		{
			name:      "env=non-localhost FQDN → external, share=false",
			envHost:   "dolt-primary.tailnet.example.com",
			yamlHost:  "\x00",
			wantShare: false,
		},
		{
			name:      "yaml dolt.host=non-localhost → external, share=false",
			envHost:   "\x00",
			yamlHost:  "10.0.0.5",
			wantShare: false,
		},
		{
			name:      "env=empty (set to empty), yaml=non-localhost → external, share=false",
			envHost:   "",
			yamlHost:  "10.0.0.5",
			wantShare: false,
		},
		{
			name:      "env=localhost overrides yaml=non-localhost → share=true",
			envHost:   "localhost",
			yamlHost:  "10.0.0.5",
			wantShare: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envHost == "\x00" {
				os.Unsetenv("BEADS_DOLT_SERVER_HOST")
			} else {
				t.Setenv("BEADS_DOLT_SERVER_HOST", tt.envHost)
			}

			// Construct a fresh config.yaml for the dolt.host case.
			configDir := t.TempDir()
			if tt.yamlHost != "\x00" {
				yamlPath := filepath.Join(configDir, "config.yaml")
				content := "dolt:\n  host: " + tt.yamlHost + "\n"
				if err := os.WriteFile(yamlPath, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("BEADS_DIR", configDir)
			config.ResetForTesting()
			t.Cleanup(config.ResetForTesting)
			if err := config.Initialize(); err != nil {
				t.Fatalf("config.Initialize: %v", err)
			}

			got := clientServerShareFilesystem()
			if got != tt.wantShare {
				t.Errorf("clientServerShareFilesystem() = %v, want %v", got, tt.wantShare)
			}
		})
	}
}

func isolateGitConfigForBackupTest(t *testing.T) {
	t.Helper()
	emptyGlobal := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(emptyGlobal, nil, 0o600); err != nil {
		t.Fatalf("write empty gitconfig: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", emptyGlobal)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func newBackupWorkspaceRepoForTest(t *testing.T, withOrigin bool) (repoDir, beadsDir string) {
	t.Helper()
	repoDir = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
		repoDir = resolved
	}
	initGitRepoAt(t, repoDir)
	if withOrigin {
		cmd := gitCommand("remote", "add", "origin", "https://example.invalid/workspace.git")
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

func prepareBackupAutoDefaultEnv(t *testing.T, cwd, beadsDir string) {
	t.Helper()
	isolateGitConfigForBackupTest(t)
	t.Chdir(cwd)
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BEADS_TEST_IGNORE_REPO_CONFIG", "1")
	os.Unsetenv("BD_BACKUP_ENABLED")
	t.Cleanup(func() { os.Unsetenv("BD_BACKUP_ENABLED") })
	os.Unsetenv("BEADS_DOLT_SHARED_SERVER")
	t.Cleanup(func() { os.Unsetenv("BEADS_DOLT_SHARED_SERVER") })
	os.Unsetenv("BD_GIT_HOOK")
	t.Cleanup(func() { os.Unsetenv("BD_GIT_HOOK") })

	oldChangeDir := changeDir
	oldProxied := proxiedServerMode
	oldServer := serverMode
	changeDir = ""
	proxiedServerMode = false
	serverMode = false
	resetCommandContext()
	resetRepoCaches()
	t.Cleanup(func() {
		changeDir = oldChangeDir
		proxiedServerMode = oldProxied
		serverMode = oldServer
		resetCommandContext()
		resetRepoCaches()
	})

	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
}

func TestBackupAutoWorkspaceGitRemote(t *testing.T) {
	t.Run("BEADS_DIR with origin while cwd is non-git enables auto-backup", func(t *testing.T) {
		_, beadsDir := newBackupWorkspaceRepoForTest(t, true)
		nonGitCWD := t.TempDir()
		prepareBackupAutoDefaultEnv(t, nonGitCWD, beadsDir)

		if !backupHasGitRemote() {
			t.Fatal("backupHasGitRemote() = false, want true for BEADS_DIR repo with origin")
		}
		if !isBackupAutoEnabled() {
			t.Fatal("isBackupAutoEnabled() = false, want true for BEADS_DIR repo with origin")
		}
		if got := backupAutoStatusNote(true); got != "auto: git remote detected" {
			t.Errorf("backupAutoStatusNote(true) = %q, want %q", got, "auto: git remote detected")
		}
		if primeHasGitRemote() {
			t.Error("primeHasGitRemote() = true in non-git cwd; prime's probe must stay scoped to the caller's cwd")
		}

		oldStore := store
		fake := &failingBackupStore{commit: "deadbeef"}
		store = fake
		t.Cleanup(func() { store = oldStore })

		maybeAutoBackup(context.Background())
		if fake.backupCalls != 1 {
			t.Fatalf("maybeAutoBackup BackupDatabase calls = %d, want 1", fake.backupCalls)
		}
		dir, err := backupDir()
		if err != nil {
			t.Fatalf("backupDir: %v", err)
		}
		st, err := loadBackupState(dir)
		if err != nil {
			t.Fatalf("loadBackupState: %v", err)
		}
		if st.LastDoltCommit != "deadbeef" {
			t.Errorf("backup_state last_dolt_commit = %q, want %q", st.LastDoltCommit, "deadbeef")
		}
	})

	t.Run("BEADS_DIR without remote while cwd is non-git disables auto-backup", func(t *testing.T) {
		_, beadsDir := newBackupWorkspaceRepoForTest(t, false)
		nonGitCWD := t.TempDir()
		prepareBackupAutoDefaultEnv(t, nonGitCWD, beadsDir)

		if backupHasGitRemote() {
			t.Fatal("backupHasGitRemote() = true, want false for BEADS_DIR repo without remote")
		}
		if isBackupAutoEnabled() {
			t.Fatal("isBackupAutoEnabled() = true, want false for BEADS_DIR repo without remote")
		}

		oldStore := store
		fake := &failingBackupStore{commit: "deadbeef"}
		store = fake
		t.Cleanup(func() { store = oldStore })

		maybeAutoBackup(context.Background())
		if fake.backupCalls != 0 {
			t.Fatalf("maybeAutoBackup BackupDatabase calls = %d, want 0", fake.backupCalls)
		}
	})

	t.Run("BEADS_DIR without remote does not fall back to cwd git remote", func(t *testing.T) {
		_, beadsDir := newBackupWorkspaceRepoForTest(t, false)
		cwdWithOrigin, _ := newBackupWorkspaceRepoForTest(t, true)
		prepareBackupAutoDefaultEnv(t, cwdWithOrigin, beadsDir)

		if backupHasGitRemote() {
			t.Fatal("backupHasGitRemote() = true, want false when resolved workspace RepoRoot has no remote")
		}
		if !primeHasGitRemote() {
			t.Fatal("precondition: primeHasGitRemote() should see origin in cwd repo")
		}
	})

	t.Run("-C flag honors target workspace remote from non-git cwd", func(t *testing.T) {
		withOriginDir, withOriginBeads := newBackupWorkspaceRepoForTest(t, true)
		noOriginDir, noOriginBeads := newBackupWorkspaceRepoForTest(t, false)
		nonGitCWD := t.TempDir()

		prepareBackupAutoDefaultEnv(t, nonGitCWD, withOriginBeads)
		changeDir = withOriginDir
		if !backupHasGitRemote() {
			t.Error("backupHasGitRemote() = false under -C pointing at repo with origin, want true")
		}

		prepareBackupAutoDefaultEnv(t, nonGitCWD, noOriginBeads)
		changeDir = noOriginDir
		if backupHasGitRemote() {
			t.Error("backupHasGitRemote() = true under -C pointing at repo without remote, want false")
		}
	})

	t.Run("unusable BEADS_DIR with empty RepoRoot falls back to primeHasGitRemote", func(t *testing.T) {
		cwdWithOrigin, _ := newBackupWorkspaceRepoForTest(t, true)
		missingBeads := filepath.Join(t.TempDir(), "does-not-exist", ".beads")
		prepareBackupAutoDefaultEnv(t, cwdWithOrigin, missingBeads)

		if !backupHasGitRemote() {
			t.Error("backupHasGitRemote() = false, want fallback to primeHasGitRemote() when RepoRoot cannot be resolved")
		}
	})
}

// TestBackupHasGitRemote_BareRepoLinkedWorktree covers a linked worktree of a
// bare repository, where RepoContext.RepoRoot is the directory holding the bare
// repository and is not itself a repository.
func TestBackupHasGitRemote_BareRepoLinkedWorktree(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withOrigin  bool
		beadsInBare bool
	}{
		{name: "origin, .beads in worktree", withOrigin: true},
		{name: "origin, .beads in bare repo", withOrigin: true, beadsInBare: true},
		{name: "no remote, .beads in worktree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			if resolved, err := filepath.EvalSymlinks(parent); err == nil {
				parent = resolved
			}
			seed, _ := newBackupWorkspaceRepoForTest(t, false)
			bareDir := filepath.Join(parent, "proj.git")
			worktreeDir := filepath.Join(parent, "wt")
			git := func(dir string, args ...string) {
				t.Helper()
				cmd := gitCommand(args...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git(seed, "commit", "--allow-empty", "-m", "seed")
			git(parent, "clone", "--bare", seed, bareDir)
			if !tc.withOrigin {
				git(bareDir, "remote", "remove", "origin")
			}
			git(bareDir, "worktree", "add", "-b", "wt", worktreeDir)

			beadsParent := worktreeDir
			if tc.beadsInBare {
				beadsParent = bareDir
			}
			beadsDir := filepath.Join(beadsParent, ".beads")
			if err := os.MkdirAll(filepath.Join(beadsDir, "embeddeddolt"), 0o700); err != nil {
				t.Fatalf("mkdir embeddeddolt: %v", err)
			}
			if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt"}`+"\n"), 0o600); err != nil {
				t.Fatalf("write metadata.json: %v", err)
			}
			prepareBackupAutoDefaultEnv(t, worktreeDir, "")

			rc, err := beads.GetRepoContext()
			if err != nil {
				t.Fatalf("GetRepoContext: %v", err)
			}
			if rc.BeadsDir != beadsDir || rc.RepoRoot != parent || rc.CWDRepoRoot != worktreeDir || rc.IsRedirected {
				t.Fatalf("precondition: unexpected RepoContext %+v", rc)
			}
			if got := backupHasGitRemote(); got != tc.withOrigin {
				t.Errorf("backupHasGitRemote() = %v, want %v", got, tc.withOrigin)
			}
			if got := isBackupAutoEnabled(); got != tc.withOrigin {
				t.Errorf("isBackupAutoEnabled() = %v, want %v", got, tc.withOrigin)
			}
		})
	}
}

func configureFsmonitorProbe(t *testing.T, repoDir string) string {
	t.Helper()
	scriptsDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(scriptsDir); err == nil {
		scriptsDir = resolved
	}
	marker := filepath.Join(scriptsDir, "fsmonitor-ran")
	hook := filepath.Join(scriptsDir, "fsmonitor.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatalf("write fsmonitor hook: %v", err)
	}
	cmd := gitCommand("config", "core.fsmonitor", hook)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config core.fsmonitor: %v\n%s", err, out)
	}
	return marker
}

func TestRefusedExternalRepo_BackupAutoNeverRunsFsmonitor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fsmonitor marker fixture uses a POSIX shell script")
	}

	t.Run("safe.directory refused external repo never runs fsmonitor and reports false", func(t *testing.T) {
		callerRepo, _ := newBackupWorkspaceRepoForTest(t, true)
		targetRepo, targetBeads := newBackupWorkspaceRepoForTest(t, true)
		marker := configureFsmonitorProbe(t, targetRepo)

		for _, tc := range []struct {
			name string
			cwd  string
		}{
			{name: "from caller git repo with origin", cwd: callerRepo},
			{name: "from plain non-git cwd", cwd: t.TempDir()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prepareBackupAutoDefaultEnv(t, tc.cwd, targetBeads)
				t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
				t.Setenv("GIT_CONFIG_COUNT", "1")
				t.Setenv("GIT_CONFIG_KEY_0", "safe.directory")
				t.Setenv("GIT_CONFIG_VALUE_0", callerRepo)
				resetRepoCaches()

				if out, err := exec.Command("git", "-C", targetRepo, "rev-parse", "--git-dir").CombinedOutput(); err == nil {
					t.Fatalf("precondition: git did not enforce safe.directory under GIT_TEST_ASSUME_DIFFERENT_OWNER: %s", out)
				}

				if backupHasGitRemote() {
					t.Error("backupHasGitRemote() = true for refused external repo, want false")
				}
				if isBackupAutoEnabled() {
					t.Error("isBackupAutoEnabled() = true for refused external repo, want false")
				}
				if _, err := os.Stat(marker); err == nil {
					t.Fatal("refused external repository's core.fsmonitor executed")
				}
			})
		}
	})

	t.Run("openable workspace repo with core.fsmonitor never runs fsmonitor during remote probe", func(t *testing.T) {
		targetRepo, targetBeads := newBackupWorkspaceRepoForTest(t, true)
		marker := configureFsmonitorProbe(t, targetRepo)
		prepareBackupAutoDefaultEnv(t, t.TempDir(), targetBeads)

		if !backupHasGitRemote() {
			t.Error("backupHasGitRemote() = false, want true for openable repo with origin")
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("core.fsmonitor executed during backupHasGitRemote probe")
		}
	})
}

func TestBackupRepoContextErrorFallback(t *testing.T) {
	t.Run("missing BEADS_DIR falls back to cwd git remote (GH#4927)", func(t *testing.T) {
		cwdWithOrigin, _ := newBackupWorkspaceRepoForTest(t, true)
		missingBeads := filepath.Join(t.TempDir(), "does-not-exist", ".beads")
		prepareBackupAutoDefaultEnv(t, cwdWithOrigin, missingBeads)

		if _, err := beads.GetRepoContext(); err == nil || !strings.Contains(err.Error(), "no .beads directory found") {
			t.Fatalf("precondition: expected GetRepoContext failure for missing BEADS_DIR, got %v", err)
		}
		if !backupRepoContextErrorFallback() {
			t.Error("backupRepoContextErrorFallback() = false, want true when BEADS_DIR is missing and cwd repo has origin")
		}

		cwdNoOrigin, _ := newBackupWorkspaceRepoForTest(t, false)
		prepareBackupAutoDefaultEnv(t, cwdNoOrigin, missingBeads)
		if backupRepoContextErrorFallback() {
			t.Error("backupRepoContextErrorFallback() = true, want false when BEADS_DIR is missing and cwd repo has no remote")
		}
	})

	t.Run("walk-found and cwd-owned workspace falls back to cwd git remote (GH#4927)", func(t *testing.T) {
		repoWithOrigin, beadsWithOrigin := newBackupWorkspaceRepoForTest(t, true)
		subDir := filepath.Join(repoWithOrigin, "sub", "dir")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("mkdir subdir: %v", err)
		}

		for _, tc := range []struct {
			name     string
			cwd      string
			beadsDir string
		}{
			{name: "walk-found at repo root", cwd: repoWithOrigin, beadsDir: ""},
			{name: "walk-found from nested subdirectory", cwd: subDir, beadsDir: ""},
			{name: "explicit BEADS_DIR matching cwd workspace", cwd: repoWithOrigin, beadsDir: beadsWithOrigin},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prepareBackupAutoDefaultEnv(t, tc.cwd, tc.beadsDir)
				if !backupRepoContextErrorFallback() {
					t.Errorf("backupRepoContextErrorFallback() = false, want true for cwd-owned workspace with origin (%s)", tc.name)
				}
			})
		}

		repoNoOrigin, _ := newBackupWorkspaceRepoForTest(t, false)
		prepareBackupAutoDefaultEnv(t, repoNoOrigin, "")
		if backupRepoContextErrorFallback() {
			t.Error("backupRepoContextErrorFallback() = true, want false for cwd-owned workspace without remote")
		}
	})

	t.Run("explicit foreign BEADS_DIR does not inherit unrelated cwd git remote", func(t *testing.T) {
		_, foreignBeads := newBackupWorkspaceRepoForTest(t, false)
		callerWithBeads, _ := newBackupWorkspaceRepoForTest(t, true)

		callerWithoutBeads := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(callerWithoutBeads); err == nil {
			callerWithoutBeads = resolved
		}
		initGitRepoAt(t, callerWithoutBeads)
		cmd := gitCommand("remote", "add", "origin", "https://example.invalid/caller.git")
		cmd.Dir = callerWithoutBeads
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git remote add origin: %v\n%s", err, out)
		}

		for _, tc := range []struct {
			name string
			cwd  string
		}{
			{name: "caller git repo with its own .beads and origin", cwd: callerWithBeads},
			{name: "caller git repo without .beads and with origin", cwd: callerWithoutBeads},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prepareBackupAutoDefaultEnv(t, tc.cwd, foreignBeads)
				if !primeHasGitRemote() {
					t.Fatal("precondition: primeHasGitRemote() should detect origin in caller cwd")
				}
				if backupRepoContextErrorFallback() {
					t.Errorf("backupRepoContextErrorFallback() = true, want false for foreign BEADS_DIR (%s)", tc.name)
				}
			})
		}
	})
}
