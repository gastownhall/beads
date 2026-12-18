package setup

import (
	"os"
	"path/filepath"
	"testing"
)

// writeWorkspaceBackend creates a .beads directory whose metadata.json selects
// backend, and points BEADS_DIR at it.
func writeWorkspaceBackend(t *testing.T, backend string) {
	t.Helper()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"backend":"` + backend + `"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
}

// bd setup in a connected (http) workspace renders the server wording
// (gascity#10101 bd4); a Dolt workspace keeps the Dolt wording.
func TestDetectRenderOptsMarksAConnectedWorkspace(t *testing.T) {
	writeWorkspaceBackend(t, "http")
	if !detectRenderOpts().Connected {
		t.Fatal("detectRenderOpts did not mark an http workspace as connected")
	}
	if !codexRenderOpts(false).Connected {
		t.Fatal("a project Codex section in an http workspace is not marked connected")
	}
	if codexRenderOpts(true).Connected {
		t.Fatal("a global Codex section applies to every repository and must not be marked connected")
	}
}

func TestDetectRenderOptsLeavesADoltWorkspaceUnconnected(t *testing.T) {
	writeWorkspaceBackend(t, "dolt")
	if detectRenderOpts().Connected {
		t.Fatal("detectRenderOpts marked a Dolt workspace as connected")
	}
}

// Detection only reads the workspace: a legacy config.json is neither
// migrated to metadata.json nor rewritten.
func TestDetectRenderOptsDoesNotMigrateALegacyConfig(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A .db file makes the directory a workspace for discovery without a
	// metadata.json; config.json is the legacy metadata file.
	if err := os.WriteFile(filepath.Join(beadsDir, "beads.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(beadsDir, "config.json")
	body := []byte(`{"database":"beads.db","backend":"http"}`)
	if err := os.WriteFile(legacy, body, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)

	_ = detectRenderOpts()

	if _, err := os.Stat(filepath.Join(beadsDir, "metadata.json")); !os.IsNotExist(err) {
		t.Fatalf("detection wrote metadata.json (stat err %v)", err)
	}
	got, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatalf("detection removed config.json: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("detection rewrote config.json: %s", got)
	}
}
