//go:build cgo

package bdhttp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
)

// TestE2E_ConnectDetectsTheProtocol: with no --protocol, bd connect speaks
// v0 to a bd serve's own routes and detects bdp at a url that answers BDP
// discovery instead, records it in the sidecar, and says it detected it.
// An explicit --protocol v0 at the BDP url still refuses, with the hint.
func TestE2E_ConnectDetectsTheProtocol(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	// Serve BDP beside v0 (--protocol both), whatever the tier speaks.
	t.Setenv(e2eProtocolEnv, "bdp")
	bin := buildBD(t)
	addr := startE2EServer(t)

	connect := func(url string, more ...string) (map[string]any, bdResult, string) {
		t.Helper()
		ws := t.TempDir()
		res := runBD(t, bin, ws, nil, append([]string{"connect", url, "--json"}, more...)...)
		var out map[string]any
		if res.code == 0 {
			if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
				t.Fatalf("connect %s --json: %v\n%s", url, err, res.stdout)
			}
		}
		sidecar, _ := os.ReadFile(filepath.Join(ws, ".beads", "http_target.json"))
		return out, res, string(sidecar)
	}

	root, res, sidecar := connect("http://" + addr)
	if res.code != 0 || root["protocol"] != "v0" || root["protocol_detected"] != nil || strings.Contains(sidecar, `"protocol"`) {
		t.Errorf("root: exit %d, out %v, sidecar %s; want v0, not detected, no protocol recorded\nstderr %s", res.code, root, sidecar, res.stderr)
	}

	mount, res, sidecar := connect("http://" + addr + httpapi.BDPMountPath)
	if res.code != 0 || mount["protocol"] != "bdp" || mount["protocol_detected"] != true || mount["v0_operations"] != "offered" ||
		!strings.Contains(sidecar, `"protocol": "bdp"`) || mount["project_id"] != e2eProjectID {
		t.Errorf("/v-bdp: exit %d, out %v, sidecar %s; want bdp, detected, offered, pinned to %s\nstderr %s", res.code, mount, sidecar, e2eProjectID, res.stderr)
	}

	_, res, _ = connect("http://"+addr+httpapi.BDPMountPath, "--protocol", "v0")
	if res.code == 0 || !strings.Contains(res.stderr, "connect with --protocol bdp") {
		t.Errorf("/v-bdp --protocol v0: exit %d, stderr %s; want a refusal with the bdp hint", res.code, res.stderr)
	}
}

// The package tree comes from the service and uses the qualified member path,
// even if several operations advertise the same CLI name.
func TestE2E_ConnectPackage(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Setenv(e2eProtocolEnv, "bdp")
	bin := buildBD(t)
	addr := startE2EServer(t)
	ws := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		res := runBD(t, bin, ws, []string{"BEADS_ACTOR=package-test", "BD_EXPERIMENTAL_ASDESIRED=1"}, args...)
		if res.code != 0 {
			t.Fatalf("bd %v exit %d: %s", args, res.code, res.stderr)
		}
		return res.stdout
	}
	run("connect", "http://"+addr+httpapi.BDPMountPath)
	if help := run("package", "issue", "dep", "--help"); !strings.Contains(help, "add") || !strings.Contains(help, "remove") {
		t.Fatalf("missing nested operations: %s", help)
	}
	if help := run("package", "stdlib", "list", "--help"); !strings.Contains(help, "stdlib/list") || !strings.Contains(help, "--limit") {
		t.Fatalf("list: %s", help)
	}
	if out := run("package", "stdlib", "list", "--json"); !json.Valid([]byte(out)) {
		t.Fatalf("invalid list: %s", out)
	}

	// Exercise the qualified operations without the v0 data bridge. A fresh
	// CLI process reads each write back, including through native show.
	type row struct{ ID, Title string }
	const id = "e2e-whole"
	checkRow := func(raw, title string) {
		t.Helper()
		var got row
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got != (row{id, title}) {
			t.Fatalf("want %s titled %q, got %s (%v)", id, title, raw, err)
		}
	}
	checkList := func(title string) {
		t.Helper()
		raw := run("package", "stdlib", "list", "--json")
		var rows []row
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, r := range rows {
			if r.ID == id {
				count++
				if r.Title != title {
					t.Fatalf("unexpected list entry: %+v", r)
				}
			}
		}
		if (title == "" && count != 0) || (title != "" && count != 1) {
			t.Fatalf("list after title %q: %s", title, raw)
		}
	}
	checkRow(run("package", "issue", "createOne", "--title", "Created", "--id", `{"kind":"exact","value":"e2e-whole"}`, "--json"), "Created")
	checkRow(run("package", "issue", "show", id, "--json"), "Created")
	checkList("Created")
	checkUpdated := func(raw string) {
		t.Helper()
		var rows []row
		if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 1 || rows[0] != (row{id, "Updated"}) {
			t.Fatalf("expected updated issue %s, got %s (%v)", id, raw, err)
		}
	}
	checkUpdated(run("package", "issue", "updateOne", "--refs", id, "--changes", `{"title":"Updated"}`, "--json"))
	checkUpdated(run("show", id, "--json"))
	checkRow(run("package", "issue", "show", id, "--json"), "Updated")
	checkList("Updated")
	deleted := run("package", "issue", "deleteOne", "--refs", `[{"id":"e2e-whole"}]`, "--force=true", "--dryRun=false", "--json")
	var result struct {
		Deleted    int
		DeletedIDs []string
		DryRun     bool
	}
	if err := json.Unmarshal([]byte(deleted), &result); err != nil || result.DryRun || result.Deleted != 1 || len(result.DeletedIDs) != 1 || result.DeletedIDs[0] != id {
		t.Fatalf("unexpected delete report: %s (%v)", deleted, err)
	}
	checkList("")
}
