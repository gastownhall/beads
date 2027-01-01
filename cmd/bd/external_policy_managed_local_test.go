//go:build cgo && unix

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// managedLocalReady runs `bd ready --json` in p with extraEnv and returns the
// ready IDs and what bd wrote to stderr.
func managedLocalReady(t *testing.T, bd string, p proxiedProject, extraEnv ...string) ([]string, string) {
	t.Helper()
	stdout, stderr := managedLocalRead(t, bd, p, extraEnv, "ready", "--json", "--limit", "0")
	var issues []*types.Issue
	if err := json.Unmarshal([]byte(stdout[strings.Index(stdout, "["):]), &issues); err != nil {
		t.Fatalf("parse ready JSON: %v\n%s", err, stdout)
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids, stderr
}

// managedLocalBlocked is managedLocalReady for `bd blocked --json`.
func managedLocalBlocked(t *testing.T, bd string, p proxiedProject, extraEnv ...string) []string {
	t.Helper()
	stdout, _ := managedLocalRead(t, bd, p, extraEnv, "blocked", "--json")
	var issues []*types.BlockedIssue
	if err := json.Unmarshal([]byte(stdout[strings.Index(stdout, "["):]), &issues); err != nil {
		t.Fatalf("parse blocked JSON: %v\n%s", err, stdout)
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func managedLocalRead(t *testing.T, bd string, p proxiedProject, extraEnv []string, args ...string) (string, string) {
	t.Helper()
	stdout, stderr, err := bdProxiedRunBuffersWithEnv(t, bd, p.dir, extraEnv, args...)
	if err != nil {
		t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	if !strings.Contains(stdout, "[") {
		t.Fatalf("bd %s: no JSON array\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), stdout, stderr)
	}
	return stdout, stderr
}

// managedLocalHead returns p's Dolt commit and dirty-table count, so a test can
// show that a read from another workspace wrote nothing to p's database.
func managedLocalHead(t *testing.T, p proxiedProject) (string, int) {
	t.Helper()
	db := openProxiedDB(t, p)
	var head string
	if err := db.QueryRow("SELECT HASHOF('HEAD')").Scan(&head); err != nil {
		t.Fatalf("read HEAD of %s: %v", p.database, err)
	}
	var dirty int
	if err := db.QueryRow("SELECT COUNT(*) FROM dolt_status").Scan(&dirty); err != nil {
		t.Fatalf("read dolt_status of %s: %v", p.database, err)
	}
	return head, dirty
}

// TestManagedLocalProxiedExternalDependency covers GH#8908: a proxied-server
// project named in external_projects was never read, so an
// external:<project>:<capability> dependency on it blocked forever.
func TestManagedLocalProxiedExternalDependency(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)

	app := bdManagedLocalInit(t, bd, "app", time.Minute)
	iac := bdManagedLocalInit(t, bd, "iac", time.Minute)

	// A project directory that says it is proxied but holds no database.
	hollow := t.TempDir()
	if err := os.MkdirAll(filepath.Join(hollow, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hollow, ".beads", "metadata.json"),
		[]byte(`{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"hollow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bdProxiedConfig(t, bd, app.dir, "set", "external_projects.iac", iac.dir)
	bdProxiedConfig(t, bd, app.dir, "set", "external_projects.hollow", hollow)

	waits := func(title, ref string) string {
		t.Helper()
		issue := bdProxiedCreate(t, bd, app.dir, title)
		bdProxiedDep(t, bd, app.dir, "add", issue.ID, ref)
		return issue.ID
	}
	ready := waits("waits for a capability", "external:iac:dbready")
	missing := waits("waits for a capability nothing provides", "external:iac:nothing")
	provider := bdProxiedCreate(t, bd, iac.dir, "provision db", "--labels", "provides:dbready")
	// The suffix names a capability, not an issue: a closed issue with no
	// provides: label satisfies nothing.
	plain := bdProxiedCreate(t, bd, iac.dir, "closed without a label")
	bdProxiedClose(t, bd, iac.dir, plain.ID)
	byID := waits("names a raw issue ID", "external:iac:"+plain.ID)

	// The consumer's own database provides this one; the provider does not.
	local := bdProxiedCreate(t, bd, app.dir, "local decoy", "--labels", "provides:localonly")
	bdProxiedClose(t, bd, app.dir, local.ID)
	decoy := waits("must read the provider's database", "external:iac:localonly")

	assertBlocked := func(t *testing.T, readyIDs, blockedIDs []string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if slices.Contains(readyIDs, id) || !slices.Contains(blockedIDs, id) {
				t.Errorf("%s: want blocked; ready=%v blocked=%v", id, readyIDs, blockedIDs)
			}
		}
	}

	t.Run("open provider blocks", func(t *testing.T) {
		readyIDs, stderr := managedLocalReady(t, bd, app)
		assertBlocked(t, readyIDs, managedLocalBlocked(t, bd, app), ready, missing, byID, decoy)
		if strings.Contains(stderr, `"iac" is unavailable`) {
			t.Errorf("the provider project was not read: %s", stderr)
		}
	})

	bdProxiedClose(t, bd, iac.dir, provider.ID)
	headBefore, dirtyBefore := managedLocalHead(t, iac)

	t.Run("closed provider unblocks", func(t *testing.T) {
		readyIDs, stderr := managedLocalReady(t, bd, app)
		blockedIDs := managedLocalBlocked(t, bd, app)
		if !slices.Contains(readyIDs, ready) || slices.Contains(blockedIDs, ready) {
			t.Errorf("%s: want ready; ready=%v blocked=%v\nstderr:\n%s", ready, readyIDs, blockedIDs, stderr)
		}
		assertBlocked(t, readyIDs, blockedIDs, missing, byID, decoy)
		if strings.Contains(stderr, `"iac" is unavailable`) {
			t.Errorf("the provider project was not read: %s", stderr)
		}
	})

	t.Run("launcher database override does not redirect the read", func(t *testing.T) {
		readyIDs, stderr := managedLocalReady(t, bd, app, "BEADS_DOLT_SERVER_DATABASE="+app.database)
		if !slices.Contains(readyIDs, ready) || slices.Contains(readyIDs, decoy) {
			t.Errorf("ready=%v, want %s and not %s\nstderr:\n%s", readyIDs, ready, decoy, stderr)
		}
	})

	t.Run("provider under maintenance stays blocked", func(t *testing.T) {
		held, err := exclusiveWorkspaceGates(t, filepath.Join(iac.dir, ".beads"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Release() }()
		readyIDs, stderr := managedLocalReady(t, bd, app)
		if slices.Contains(readyIDs, ready) || !strings.Contains(stderr, `"iac" is unavailable`) {
			t.Errorf("read a project under maintenance; ready=%v\nstderr:\n%s", readyIDs, stderr)
		}
	})

	t.Run("reads write nothing to the provider", func(t *testing.T) {
		if head, dirty := managedLocalHead(t, iac); head != headBefore || dirty != dirtyBefore {
			t.Errorf("provider changed: HEAD %s -> %s, dirty %d -> %d", headBefore, head, dirtyBefore, dirty)
		}
	})

	t.Run("project without a database fails closed and stays empty", func(t *testing.T) {
		stuck := waits("waits on a project with no database", "external:hollow:dbready")
		readyIDs, stderr := managedLocalReady(t, bd, app)
		assertBlocked(t, readyIDs, managedLocalBlocked(t, bd, app), stuck)
		if !strings.Contains(stderr, `"hollow" is unavailable`) {
			t.Errorf("want the unavailable warning for hollow, got: %s", stderr)
		}
		entries, err := os.ReadDir(filepath.Join(hollow, ".beads"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Errorf("the read created files in the hollow project: %v", entries)
		}
	})

	// Last: it rewrites the provider's own settings. The provider's database
	// still holds the closed capability, so reading it would release ready,
	// while bd run in the provider answers from live, where it is open.
	t.Run("provider routed to another workspace", func(t *testing.T) {
		live := bdManagedLocalInit(t, bd, "iac", time.Minute)
		open := bdProxiedCreate(t, bd, live.dir, "provision the live db", "--labels", "provides:dbready")
		iacBeads := filepath.Join(iac.dir, ".beads")
		configYAML, err := os.ReadFile(filepath.Join(iacBeads, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		liveDB := filepath.Join(live.beadsDir, "dolt")
		// A path inside the provider's .beads that is the live workspace's.
		alias := filepath.Join(iacBeads, "alias")
		if err := os.Symlink(live.beadsDir, alias); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name, file, content string
			routed              bool // bd run in the provider follows it
		}{
			{name: ".env BEADS_DIR", file: ".env", content: "BEADS_DIR=" + live.beadsDir + "\n", routed: true},
			{name: "redirect", file: "redirect", content: live.beadsDir + "\n", routed: true},
			{name: "config db", file: "config.yaml", content: string(configYAML) + "\ndb: " + liveDB + "\n", routed: true},
			{name: "config db through a symlink", file: "config.yaml", content: string(configYAML) + "\ndb: " + filepath.Join(alias, "dolt") + "\n", routed: true},
			{name: "config db in its own .beads", file: "config.yaml", content: string(configYAML) + "\ndb: " + filepath.Join(iacBeads, "dolt") + "\n"},
			{name: ".env BEADS_DB", file: ".env", content: "BEADS_DB=" + liveDB + "\n"},
			{name: ".env BD_DB", file: ".env", content: "BD_DB=" + liveDB + "\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(iacBeads, tc.file)
				before, readErr := os.ReadFile(path)
				if readErr != nil && !os.IsNotExist(readErr) {
					t.Fatal(readErr)
				}
				t.Cleanup(func() {
					var err error
					if readErr != nil {
						err = os.Remove(path)
					} else {
						err = os.WriteFile(path, before, 0o600)
					}
					if err != nil {
						t.Error(err)
					}
				})
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}

				listed, listErr := managedLocalRead(t, bd, iac, nil, "list", "--json", "--label", "provides:dbready")
				if strings.Contains(listed, open.ID) != tc.routed {
					t.Fatalf("bd list in the provider read the live workspace: %t, want %t\n%s\n%s",
						!tc.routed, tc.routed, listed, listErr)
				}

				readyIDs, stderr := managedLocalReady(t, bd, app)
				blockedIDs := managedLocalBlocked(t, bd, app)
				if tc.routed {
					assertBlocked(t, readyIDs, blockedIDs, ready)
					if !strings.Contains(stderr, `"iac" is unavailable`) {
						t.Errorf("want the provider refused:\n%s", stderr)
					}
				} else if !slices.Contains(readyIDs, ready) || slices.Contains(blockedIDs, ready) {
					t.Errorf("%s: want ready; ready=%v blocked=%v\nstderr:\n%s", ready, readyIDs, blockedIDs, stderr)
				}
			})
		}
	})
}

// TestManagedLocalProxiedExternalDependencyWrongRoot pins that a server root
// chosen by the launcher's environment is not read as the named project's: two
// workspaces can hold a database of the same name. Only a database carrying the
// project's identity is read there.
func TestManagedLocalProxiedExternalDependencyWrongRoot(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)

	app := bdManagedLocalInit(t, bd, "same", time.Minute)
	iac := bdManagedLocalInit(t, bd, "same", time.Minute)
	bdProxiedConfig(t, bd, app.dir, "set", "external_projects.iac", iac.dir)

	local := bdProxiedCreate(t, bd, app.dir, "local decoy", "--labels", "provides:dbready")
	bdProxiedClose(t, bd, app.dir, local.ID)
	stuck := bdProxiedCreate(t, bd, app.dir, "waits on the other project")
	bdProxiedDep(t, bd, app.dir, "add", stuck.ID, "external:iac:dbready")

	redirected := "BEADS_PROXIED_SERVER_ROOT_PATH=" + app.proxyRoot
	// The redirected root does hold this project's own database, so the same
	// settings still resolve a dependency on it.
	bdProxiedConfig(t, bd, app.dir, "set", "external_projects.self", app.dir)
	own := bdProxiedCreate(t, bd, app.dir, "waits on this project")
	bdProxiedDep(t, bd, app.dir, "add", own.ID, "external:self:dbready")

	refused := func(t *testing.T) {
		t.Helper()
		readyIDs, stderr := managedLocalReady(t, bd, app, redirected)
		if slices.Contains(readyIDs, stuck.ID) {
			t.Errorf("unblocked from the launcher's own database; ready=%v\nstderr:\n%s", readyIDs, stderr)
		}
		if !strings.Contains(stderr, `"iac" is unavailable`) {
			t.Errorf("want the unavailable warning for iac, got: %s", stderr)
		}
	}

	t.Run("matching identity is read", func(t *testing.T) {
		readyIDs, stderr := managedLocalReady(t, bd, app, redirected)
		if !slices.Contains(readyIDs, own.ID) {
			t.Errorf("%s: want ready; ready=%v\nstderr:\n%s", own.ID, readyIDs, stderr)
		}
	})
	t.Run("another identity", refused)

	db := openProxiedDB(t, app)
	exec := func(t *testing.T, statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	t.Run("empty identity", func(t *testing.T) {
		exec(t, "UPDATE metadata SET value = '' WHERE `key` = '_project_id'")
		refused(t)
	})
	t.Run("no identity row", func(t *testing.T) {
		exec(t, "DELETE FROM metadata WHERE `key` = '_project_id'")
		refused(t)
	})
}
