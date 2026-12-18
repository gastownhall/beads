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
