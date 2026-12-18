//go:build cgo

package bdhttp_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// e2eRecordedPrefix matches the issue-prefix line `bd connect` writes into
// .beads/config.yaml for the e2e server's project (its prefix is "e2e").
var e2eRecordedPrefix = regexp.MustCompile(`(?m)^issue-prefix:\s*"?e2e"?\s*$`)

// TestE2E_ConnectRecordsTheProjectPrefix is gascity#10101's bd3: `bd connect`
// records the project's issue prefix in .beads/config.yaml, so a tool that
// reads the workspace's prefix from that file (gc's rig adoption) finds the
// server's. A local prefix that agrees is left alone, and one that disagrees
// refuses the connect before anything is written, never silently overwritten.
func TestE2E_ConnectRecordsTheProjectPrefix(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)

	t.Run("absent locally: recorded", func(t *testing.T) {
		workspace := t.TempDir()
		connect := runBD(t, bin, workspace, nil, "connect", "http://"+addr, "--json")
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}
		if got := firstJSONField(t, connect.stdout, "issue_prefix"); got != "e2e" {
			t.Errorf("bd connect --json issue_prefix = %q, want %q: %s", got, "e2e", connect.stdout)
		}
		cfg, err := os.ReadFile(filepath.Join(workspace, ".beads", "config.yaml"))
		if err != nil {
			t.Fatalf("bd connect wrote no .beads/config.yaml: %v", err)
		}
		if !e2eRecordedPrefix.Match(cfg) {
			t.Errorf(".beads/config.yaml does not record issue-prefix e2e:\n%s", cfg)
		}
		// The new config.yaml must not turn the workspace into a local store:
		// a create still lands on the server, under the server's prefix.
		create := runBD(t, bin, workspace, nil, "create", "after connect", "--json")
		if create.code != 0 {
			t.Fatalf("bd create after connect failed (exit %d): stdout=%s stderr=%s", create.code, create.stdout, create.stderr)
		}
		if id := firstJSONField(t, create.stdout, "id"); !strings.HasPrefix(id, "e2e-") {
			t.Errorf("bd create after connect made %q, want an e2e- id from the server", id)
		}
	})

	t.Run("equal locally: left alone", func(t *testing.T) {
		workspace := t.TempDir()
		beadsDir := filepath.Join(workspace, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		before := []byte("# kept verbatim\nissue-prefix: \"e2e\"\n")
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), before, 0o600); err != nil {
			t.Fatal(err)
		}
		connect := runBD(t, bin, workspace, nil, "connect", "http://"+addr, "--json")
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}
		after, err := os.ReadFile(filepath.Join(beadsDir, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("config.yaml changed though its prefix already agreed:\nbefore=%s\nafter=%s", before, after)
		}
	})

	t.Run("different locally: refused, nothing written", func(t *testing.T) {
		workspace := t.TempDir()
		beadsDir := filepath.Join(workspace, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		before := []byte("issue-prefix: \"mine\"\n")
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), before, 0o600); err != nil {
			t.Fatal(err)
		}
		connect := runBD(t, bin, workspace, nil, "connect", "http://"+addr)
		if connect.code == 0 {
			t.Fatalf("bd connect over a different local prefix succeeded; want a refusal: stdout=%s", connect.stdout)
		}
		if !strings.Contains(connect.stderr, `"mine"`) || !strings.Contains(connect.stderr, `"e2e"`) {
			t.Errorf("refusal does not name both prefixes: stderr=%s", connect.stderr)
		}
		after, err := os.ReadFile(filepath.Join(beadsDir, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("config.yaml changed by a REFUSED connect:\nbefore=%s\nafter=%s", before, after)
		}
		if _, err := os.Stat(filepath.Join(beadsDir, "http_target.json")); !os.IsNotExist(err) {
			t.Errorf("a refused connect wrote http_target.json (stat err=%v)", err)
		}
	})
}
