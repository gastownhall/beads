//go:build cgo

package bdhttp_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestE2E_LocalAndConnectedReposStayApart is the negative case for "local or
// cloud is chosen per folder": one machine, one HOME, a side project with a
// local store and a project connected to a bd serve, side by side. Nothing
// either one does may reach the other.
//
//	root/            HOME for every command
//	  side/          git repo, `bd init --prefix side` (embedded Dolt)
//	    sub/deep/
//	  cloud/         git repo, `bd connect <proxy>` (http backend)
//	    sub/deep/
//	  plain/         git repo, no .beads
//
// Every request the connected repo makes goes through a counting proxy, so
// "the local repo never reaches the server" is an observation, not an
// inference from exit codes.
//
// Two known holes are deliberately not encoded here, because their behavior
// is not ruled yet: `bd init` in a connected folder switches it back to a
// local store without a word (the pending-ruling `init` case in
// testdata/connect_front_door.yaml), and `bd connect` from a subfolder of a
// local repo nests a second .beads there.
func TestE2E_LocalAndConnectedReposStayApart(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr, reference := startE2EServerWithStore(t, e2eProjectID, e2eDatabase)
	proxyAddr, counter := startCountingProxy(t, addr)

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	env := []string{"HOME=" + root}
	run := func(dir string, args ...string) bdResult {
		t.Helper()
		return runBD(t, bin, dir, env, args...)
	}
	mustRun := func(dir string, args ...string) bdResult {
		t.Helper()
		r := run(dir, args...)
		if r.code != 0 {
			t.Fatalf("bd %s in %s failed (exit %d): stdout=%s stderr=%s", strings.Join(args, " "), dir, r.code, r.stdout, r.stderr)
		}
		return r
	}
	create := func(dir, title string) string {
		t.Helper()
		id := firstJSONField(t, mustRun(dir, "create", title, "-t", "task", "--json").stdout, "id")
		if id == "" {
			t.Fatalf("bd create %q in %s produced no id", title, dir)
		}
		return id
	}
	gitRepo := func(name string) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v\n%s", dir, err, out)
		}
		return dir
	}

	side := gitRepo("side")
	cloud := gitRepo("cloud")
	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", plain, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v\n%s", plain, err, out)
	}
	sideDeep := filepath.Join(side, "sub", "deep")
	cloudDeep := filepath.Join(cloud, "sub", "deep")

	mustRun(side, "init", "--prefix", "side", "--quiet")
	mustRun(cloud, e2eConnect(proxyAddr, "--expect-project-id", e2eProjectID, "--json")...)

	// noLocalStore fails the test if dir/.beads holds any form of local
	// database: the embedded or server Dolt directories, or a SQLite file.
	noLocalStore := func(when, dir string) {
		t.Helper()
		beadsDir := filepath.Join(dir, ".beads")
		for _, name := range []string{"embeddeddolt", "dolt"} {
			if _, err := os.Stat(filepath.Join(beadsDir, name)); err == nil {
				t.Errorf("%s: %s/%s exists; a connected repo keeps no local store", when, beadsDir, name)
			}
		}
		dbs, _ := filepath.Glob(filepath.Join(beadsDir, "*.db"))
		if len(dbs) > 0 {
			t.Errorf("%s: %s holds a database file %v; a connected repo keeps no local store", when, beadsDir, dbs)
		}
	}

	t.Run("the connected repo keeps no local store", func(t *testing.T) {
		beadsDir := filepath.Join(cloud, ".beads")
		raw, err := os.ReadFile(filepath.Join(beadsDir, "metadata.json"))
		if err != nil {
			t.Fatalf("read the connected repo's metadata.json: %v", err)
		}
		var meta struct {
			Backend string `json:"backend"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil || meta.Backend != "http" {
			t.Errorf("cloud/.beads/metadata.json selects backend %q (%v), want http:\n%s", meta.Backend, err, raw)
		}
		for _, name := range []string{"http_target.json", ".gitignore"} {
			if _, err := os.Stat(filepath.Join(beadsDir, name)); err != nil {
				t.Errorf("cloud/.beads/%s: %v", name, err)
			}
		}
		if out, err := exec.Command("git", "-C", cloud, "check-ignore", "-q", ".beads/http_target.json").CombinedOutput(); err != nil {
			t.Errorf("cloud/.beads/http_target.json is not gitignored (git check-ignore: %v)\n%s", err, out)
		}
		noLocalStore("after bd connect", cloud)

		counter.reset()
		for _, dir := range []string{cloud, cloudDeep} {
			id := create(dir, "cloud work from "+filepath.Base(dir))
			mustRun(dir, "update", id, "--claim", "--json")
			mustRun(dir, "heartbeat", id, "--json")
			mustRun(dir, "close", id, "--reason", "done", "--json")
		}
		noLocalStore("after writes from the repo and its subfolder", cloud)
		// The workspace gate sits BESIDE .beads, in the project root, where
		// .beads/.gitignore cannot reach it (#6493): connect must leave it
		// ignored there, as bd init does, or `git status` shows it.
		if _, err := os.Stat(filepath.Join(cloud, ".beads.gate.lock")); err != nil {
			t.Errorf("cloud/.beads.gate.lock: %v; the writes above took no workspace gate", err)
		}
		if out, err := exec.Command("git", "-C", cloud, "check-ignore", "-q", ".beads.gate.lock").CombinedOutput(); err != nil {
			t.Errorf("cloud/.beads.gate.lock is not gitignored after bd connect (git check-ignore: %v)\n%s", err, out)
		}
		if len(counter.snapshot()) == 0 {
			t.Error("the connected repo's writes sent the server no request")
		}
		for _, dir := range []string{cloudDeep, filepath.Join(cloud, "sub")} {
			if _, err := os.Stat(filepath.Join(dir, ".beads")); err == nil {
				t.Errorf("%s/.beads exists: a write from a subfolder created a second workspace", dir)
			}
		}
	})

	t.Run("each folder resolves to its own repo", func(t *testing.T) {
		for _, tc := range []struct {
			dir, beadsDir, backend string
		}{
			{cloudDeep, filepath.Join(cloud, ".beads"), "http"},
			{sideDeep, filepath.Join(side, ".beads"), "dolt"},
		} {
			r := mustRun(tc.dir, "context", "--json")
			var ctx struct {
				Backend  string `json:"backend"`
				BeadsDir string `json:"beads_dir"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &ctx); err != nil {
				t.Fatalf("parse bd context --json in %s: %v\n%s", tc.dir, err, r.stdout)
			}
			if ctx.BeadsDir != tc.beadsDir || ctx.Backend != tc.backend {
				t.Errorf("bd context in %s = %s (backend %q), want %s (backend %q)", tc.dir, ctx.BeadsDir, ctx.Backend, tc.beadsDir, tc.backend)
			}
		}
	})

	t.Run("the local repo never reaches the server", func(t *testing.T) {
		counter.reset()
		var sideIDs []string
		for _, dir := range []string{side, sideDeep} {
			id := create(dir, "side work from "+filepath.Base(dir))
			blocker := create(dir, "side blocker from "+filepath.Base(dir))
			sideIDs = append(sideIDs, id, blocker)
			mustRun(dir, "update", id, "--claim", "--json")
			mustRun(dir, "dep", "add", id, blocker)
			mustRun(dir, "comments", "add", id, "a side note")
			mustRun(dir, "close", blocker, "--reason", "done", "--json")
			mustRun(dir, "list", "--json")
			mustRun(dir, "ready", "--json")
			mustRun(dir, "export")
		}
		if seen := counter.snapshot(); len(seen) != 0 {
			t.Errorf("the local repo's commands sent the server %d requests: %v", len(seen), seen)
		}
		for _, id := range sideIDs {
			if !strings.HasPrefix(id, "side-") {
				t.Errorf("the local repo minted %q, want a side- id", id)
			}
		}
		if _, err := os.Stat(filepath.Join(side, ".beads", "http_target.json")); err == nil {
			t.Error("side/.beads/http_target.json exists: the local repo was pointed at the server")
		}

		served, err := reference.SearchIssues(context.Background(), "", types.IssueFilter{})
		if err != nil {
			t.Fatalf("read the served store: %v", err)
		}
		if len(served) == 0 {
			t.Fatal("the served store holds no issue; the connected repo's writes did not land")
		}
		for _, issue := range served {
			if strings.HasPrefix(issue.ID, "side-") {
				t.Errorf("the served store holds %s (%q), a side- id", issue.ID, issue.Title)
			}
		}

		cloudList := jsonIDSet(t, mustRun(cloud, "list", "--json", "--all").stdout)
		sideList := jsonIDSet(t, mustRun(side, "list", "--json", "--all").stdout)
		if len(cloudList) == 0 || len(sideList) == 0 {
			t.Fatalf("bd list --all: cloud %d ids, side %d ids; want both non-empty", len(cloudList), len(sideList))
		}
		for id := range sideList {
			if cloudList[id] {
				t.Errorf("%s is listed by both repos", id)
			}
			if !strings.HasPrefix(id, "side-") {
				t.Errorf("the local repo lists %s, which it did not mint", id)
			}
		}
		for id := range cloudList {
			if strings.HasPrefix(id, "side-") {
				t.Errorf("the connected repo lists %s, a side- id", id)
			}
		}
	})

	t.Run("a sibling with no .beads finds nothing", func(t *testing.T) {
		counter.reset()
		if r := run(plain, "list"); r.code == 0 {
			t.Errorf("bd list in a folder with no .beads exited 0:\nstdout=%s\nstderr=%s", r.stdout, r.stderr)
		}
		r := run(plain, "where", "--json")
		if r.code == 0 {
			t.Errorf("bd where in a folder with no .beads exited 0:\n%s", r.stdout)
		}
		if got := firstJSONField(t, r.stdout, "error"); got != "no_beads_directory" {
			t.Errorf("bd where --json error = %q, want no_beads_directory:\nstdout=%s\nstderr=%s", got, r.stdout, r.stderr)
		}
		if _, err := os.Stat(filepath.Join(plain, ".beads")); err == nil {
			t.Error("plain/.beads exists: a read in a folder with no workspace created one")
		}
		if seen := counter.snapshot(); len(seen) != 0 {
			t.Errorf("commands in a folder with no workspace sent the server %d requests: %v", len(seen), seen)
		}
	})

	t.Run("bd connect refuses over the local store", func(t *testing.T) {
		metadata := filepath.Join(side, ".beads", "metadata.json")
		before, err := os.ReadFile(metadata)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := frontDoorLocalSnapshot(side)
		counter.reset()
		r := run(side, e2eConnect(proxyAddr, "--json")...)
		if r.code == 0 {
			t.Errorf("bd connect over a local store exited 0:\nstdout=%s\nstderr=%s", r.stdout, r.stderr)
		}
		if !strings.Contains(r.stdout+r.stderr, "already selects backend") {
			t.Errorf("bd connect over a local store does not say the workspace already selects a backend:\nstdout=%s\nstderr=%s", r.stdout, r.stderr)
		}
		if seen := counter.snapshot(); len(seen) != 0 {
			t.Errorf("the refused bd connect sent the server %d requests: %v", len(seen), seen)
		}
		after, err := os.ReadFile(metadata)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("the refused bd connect rewrote side/.beads/metadata.json:\nbefore: %s\nafter:  %s", before, after)
		}
		if diff := frontDoorSnapshotDiff(snapshot, frontDoorLocalSnapshot(side)); len(diff) != 0 {
			t.Errorf("the refused bd connect changed side/.beads: %v", diff)
		}
		mustRun(side, "list", "--json")
	})
}
