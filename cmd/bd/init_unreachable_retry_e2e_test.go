//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInitUnreachableServerRetryDoesNotClaimExistingDatabase reproduces
// GH#8836: on a fresh clone with committed server-mode metadata (no
// project_id, no local dolt/), a first `bd init` against an unreachable server
// fails at the store open. A retry must not then report an existing database
// and point at --reinit-local: nothing was created, and the server was never
// reached.
func TestInitUnreachableServerRetryDoesNotClaimExistingDatabase(t *testing.T) {
	projectDir := t.TempDir()
	beadsDir := filepath.Join(projectDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":1,"dolt_database":"myproject"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}

	env := initGuardE2EEnv(t, 1)
	args := []string{"init", "--prefix", "demo", "--non-interactive", "--skip-hooks", "--skip-agents"}

	first, err := runExternalServerBD(t, projectDir, env, args...)
	if err == nil {
		t.Fatalf("precondition: first bd init against an unreachable server must fail, got success:\n%s", first)
	}
	if !strings.Contains(first, "unreachable") {
		t.Fatalf("precondition: first bd init must fail at the unreachable server, got:\n%s", first)
	}

	second, err := runExternalServerBD(t, projectDir, env, args...)
	if err == nil {
		t.Fatalf("second bd init against an unreachable server must still fail, got success:\n%s", second)
	}
	for _, bad := range []string{"Found existing Dolt database", "already initialized", "--reinit-local"} {
		if strings.Contains(second, bad) {
			t.Errorf("retry after a failed init claims prior initialization (%q) although no database exists and the server was never reached.\nfirst run:\n%s\nsecond run:\n%s", bad, first, second)
		}
	}
}
