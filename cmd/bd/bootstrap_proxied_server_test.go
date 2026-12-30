package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/testutil"
)

// proxiedBootstrapWorkspace writes a proxied-server workspace's metadata.json
// (and, when info is non-nil, its sidecar) under a fresh directory, and runs
// the test from there so no repository or workspace above it is consulted.
func proxiedBootstrapWorkspace(t *testing.T, teamServer bool, info *configfile.ProxiedServerClientInfo) (dir, beadsDir string, cfg *configfile.Config) {
	t.Helper()
	snapshotBootstrapEnv(t)
	dir = t.TempDir()
	beadsDir = filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg = configfile.DefaultConfig()
	cfg.Database = "dolt"
	cfg.DoltMode = configfile.DoltModeProxiedServer
	cfg.DoltDatabase = "proj"
	cfg.ProjectID = "proj-id-1"
	cfg.DoltTeamServer = teamServer
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}
	if info != nil {
		if err := configfile.SaveProxiedServerClientInfo(beadsDir, info); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	return dir, beadsDir, cfg
}

func mkDoltDB(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".dolt"), 0o750); err != nil {
		t.Fatal(err)
	}
}

func TestDetectBootstrapAction_ProxiedManagedLocalExistingDatabase(t *testing.T) {
	_, beadsDir, cfg := proxiedBootstrapWorkspace(t, false, nil)
	dbDir := filepath.Join(beadsDir, "dolt", "proj")
	mkDoltDB(t, dbDir)
	// A bd 1.5.0 bootstrap left a database here; it is reported, never used.
	leftover := filepath.Join(beadsDir, "embeddeddolt")
	mkDoltDB(t, filepath.Join(leftover, "proj"))

	var plan BootstrapPlan
	stderr := captureStderr(t, func() { plan = detectBootstrapAction(beadsDir, cfg) })
	if plan.Action != "none" || !plan.HasExisting || plan.Blocked {
		t.Fatalf("plan = %+v, want action none with HasExisting and not Blocked", plan)
	}
	if !strings.Contains(plan.Reason, dbDir) {
		t.Errorf("reason %q does not name the proxied database %s", plan.Reason, dbDir)
	}
	if !strings.Contains(stderr, leftover) || !strings.Contains(stderr, "never uses") {
		t.Errorf("no note about the leftover %s:\n%s", leftover, stderr)
	}
	if _, err := os.Stat(filepath.Join(leftover, "proj", ".dolt")); err != nil {
		t.Errorf("the leftover embedded database was touched: %v", err)
	}
}

// An embedded database alone never satisfies a proxied workspace: the plan
// keeps looking for a source, and with none it is not "none".
func TestDetectBootstrapAction_ProxiedIgnoresEmbeddedDatabase(t *testing.T) {
	_, beadsDir, cfg := proxiedBootstrapWorkspace(t, false, nil)
	mkDoltDB(t, filepath.Join(beadsDir, "embeddeddolt", "proj"))

	var plan BootstrapPlan
	_ = captureStderr(t, func() { plan = detectBootstrapAction(beadsDir, cfg) })
	if plan.Action == "none" || plan.HasExisting {
		t.Fatalf("plan = %+v: the embedded database settled a proxied workspace", plan)
	}
}

func TestDetectBootstrapAction_ProxiedSidecarRootAndSyncReason(t *testing.T) {
	customRoot := filepath.Join(t.TempDir(), "served-root")
	_, beadsDir, cfg := proxiedBootstrapWorkspace(t, false, &configfile.ProxiedServerClientInfo{RootPath: customRoot})
	// A database in the default root does not count: the sidecar names
	// another one.
	mkDoltDB(t, filepath.Join(beadsDir, "dolt", "proj"))
	config.ResetForTesting()
	defer config.ResetForTesting()
	seedSyncRemote(t, beadsDir, "http://myserver:7007/proj")
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BEADS_TEST_IGNORE_REPO_CONFIG", "1")
	if err := config.Initialize(); err != nil {
		t.Fatal(err)
	}

	plan := detectBootstrapAction(beadsDir, cfg)
	if plan.Action != "sync" {
		t.Fatalf("plan = %+v, want sync", plan)
	}
	if want := filepath.Join(customRoot, "proj"); !strings.Contains(plan.Reason, "into "+want) {
		t.Errorf("reason %q does not name the clone target %s", plan.Reason, want)
	}

	mkDoltDB(t, filepath.Join(customRoot, "proj"))
	if plan := detectBootstrapAction(beadsDir, cfg); plan.Action != "none" || !plan.HasExisting {
		t.Fatalf("with the database in the sidecar root, plan = %+v, want none", plan)
	}
}

func TestDetectBootstrapAction_ProxiedNotManagedLocalRefuses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		teamServer bool
		info       *configfile.ProxiedServerClientInfo
		corrupt    bool
		want       string
	}{
		{name: "external tcp", info: &configfile.ProxiedServerClientInfo{External: &configfile.ExternalDoltConfig{Host: "db.example", Port: 3306}}, want: "bd does not own"},
		{name: "external unix", info: &configfile.ProxiedServerClientInfo{External: &configfile.ExternalDoltConfig{Socket: "/tmp/dolt.sock"}}, want: "bd does not own"},
		{name: "team server", teamServer: true, want: "beads-team-server"},
		{name: "unknown", corrupt: true, want: "cannot tell where"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, beadsDir, cfg := proxiedBootstrapWorkspace(t, tc.teamServer, tc.info)
			if tc.corrupt {
				if err := os.WriteFile(configfile.ProxiedServerClientInfoPath(beadsDir), []byte("{not json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Even with a database where an embedded clone would land, and
			// one where a managed-local one would, nothing settles or clones.
			mkDoltDB(t, filepath.Join(beadsDir, "embeddeddolt", "proj"))
			plan := detectBootstrapAction(beadsDir, cfg)
			if plan.Action != "refuse" || !plan.Blocked {
				t.Fatalf("plan = %+v, want a blocked refusal", plan)
			}
			if !strings.Contains(plan.Reason, tc.want) {
				t.Errorf("reason %q, want it to contain %q", plan.Reason, tc.want)
			}
			if err := executeBootstrapPlan(plan, cfg, true); err == nil {
				t.Fatal("executeBootstrapPlan of the refusal succeeded")
			}
		})
	}
}

// The tracked-config rule: a joining clone's tracked metadata.json and
// config.yaml are left exactly as committed (git status stays clean), and
// sync.remote goes only into a config.yaml that is new or untracked.
func TestFinalizeSyncedBootstrap_ProxiedKeepsTrackedFiles(t *testing.T) {
	dir, beadsDir, cfg := proxiedBootstrapWorkspace(t, false, nil)
	t.Setenv("BEADS_DIR", beadsDir)
	if err := createConfigYaml(beadsDir); err != nil {
		t.Fatal(err)
	}
	if err := ensureBeadsGitignore(beadsDir); err != nil {
		t.Fatal(err)
	}
	initGitRepoAt(t, dir)
	runGitForBootstrapTest(t, dir, "add", "-A")
	runGitForBootstrapTest(t, dir, "commit", "-q", "-m", "team files")

	loaded, err := configfile.Load(beadsDir)
	if err != nil || loaded == nil {
		t.Fatalf("load metadata: %v", err)
	}
	const remote = "file:///tmp/team-remote.git"
	if err := finalizeSyncedBootstrap(beadsDir, remote, loaded, cfg.DoltDatabase); err != nil {
		t.Fatalf("finalizeSyncedBootstrap: %v", err)
	}
	status := exec.Command("git", "status", "--porcelain")
	status.Dir = dir
	status.Env = testutil.WithoutGitRepoLocationEnv(os.Environ())
	out, err := status.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("finalize changed tracked files:\n%s", out)
	}

	// A workspace whose config.yaml bootstrap creates records the remote.
	_, freshBeads, freshCfg := proxiedBootstrapWorkspace(t, false, nil)
	t.Setenv("BEADS_DIR", freshBeads)
	if err := finalizeSyncedBootstrap(freshBeads, remote, freshCfg, freshCfg.DoltDatabase); err != nil {
		t.Fatalf("finalizeSyncedBootstrap (new config.yaml): %v", err)
	}
	body, err := os.ReadFile(filepath.Join(freshBeads, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), remote) {
		t.Fatalf("new config.yaml lacks sync.remote:\n%s", body)
	}
}

func TestProxiedBootstrapWritesSyncRemote(t *testing.T) {
	repo := t.TempDir()
	initGitRepoAt(t, repo)
	beadsDir := filepath.Join(repo, ".beads")
	if err := os.MkdirAll(beadsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if proxiedBootstrapWritesSyncRemote(beadsDir, true) {
		t.Error("an existing config.yaml git tracks got sync.remote")
	}
	if !proxiedBootstrapWritesSyncRemote(beadsDir, false) {
		t.Error("a config.yaml bootstrap creates did not get sync.remote")
	}
	if err := os.WriteFile(filepath.Join(beadsDir, ".gitignore"), []byte("config.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !proxiedBootstrapWritesSyncRemote(beadsDir, true) {
		t.Error("an existing config.yaml git ignores did not get sync.remote")
	}
	if !proxiedBootstrapWritesSyncRemote(t.TempDir(), true) {
		t.Error("a config.yaml outside any repository did not get sync.remote")
	}
}

func TestProxiedCloneIdentityMismatch(t *testing.T) {
	_, beadsDir, _ := proxiedBootstrapWorkspace(t, false, nil)
	for _, ok := range [][2]string{{"a", "a"}, {"", "b"}, {"a", ""}} {
		if err := proxiedCloneIdentityMismatch(beadsDir, ok[0], ok[1]); err != nil {
			t.Errorf("mismatch(%q, %q) = %v, want nil", ok[0], ok[1], err)
		}
	}
	err := proxiedCloneIdentityMismatch(beadsDir, "want-id", "got-id")
	if err == nil {
		t.Fatal("a different project id was accepted")
	}
	for _, want := range []string{"want-id", "got-id", "bd dolt stop", filepath.Join(beadsDir, "dolt", "proj")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q lacks %q", err, want)
		}
	}
}

// TestDetectBootstrapAction_ProxiedLocalActionsRefuse: with no database and
// nothing to clone, a managed-local proxied workspace's restore,
// jsonl-import and fresh-init plans refuse at plan time and name the
// commands that work there, instead of running a store open that has no
// proxied-server route.
func TestDetectBootstrapAction_ProxiedLocalActionsRefuse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, beadsDir string) string // returns the path the remedy names
		want  []string
	}{
		{name: "init", want: []string{"bd init --proxied-server"}},
		{name: "restore", setup: func(t *testing.T, beadsDir string) string {
			dir := filepath.Join(beadsDir, "backup")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "issues.jsonl"), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}, want: []string{"bd init --proxied-server, then bd backup restore --force "}},
		{name: "jsonl-import", setup: func(t *testing.T, beadsDir string) string {
			file := filepath.Join(beadsDir, "issues.jsonl")
			if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return file
		}, want: []string{"bd init --proxied-server, then bd import "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, beadsDir, cfg := proxiedBootstrapWorkspace(t, false, nil)
			want := tc.want
			if tc.setup != nil {
				want = append(want, tc.setup(t, beadsDir))
			}
			plan := detectBootstrapAction(beadsDir, cfg)
			if plan.Action != "refuse" || !plan.Blocked || plan.HasExisting {
				t.Fatalf("plan = %+v, want a blocked refusal", plan)
			}
			for _, w := range append(want, filepath.Join(beadsDir, "dolt", "proj")) {
				if !strings.Contains(plan.Reason, w) {
					t.Errorf("reason %q lacks %q", plan.Reason, w)
				}
			}
			if err := executeBootstrapPlan(plan, cfg, true); err == nil {
				t.Fatal("executeBootstrapPlan of the refusal succeeded")
			}
			if _, err := os.Stat(filepath.Join(beadsDir, "embeddeddolt")); !os.IsNotExist(err) {
				t.Fatalf("the refusal created .beads/embeddeddolt (stat err=%v)", err)
			}
		})
	}
}
