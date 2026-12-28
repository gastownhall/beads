package main

import (
	"testing"

	"github.com/steveyegge/beads/internal/config"
)

// TestBDRemoteNeverOverridesAWorkspaceTheEnvironmentNames: a tool that runs
// bd for one workspace sets BEADS_DIR (or BEADS_DB, BD_DB) and passes the
// rest of its user's environment through; an exported BD_REMOTE must not send
// that workspace's reads and writes to the named service.
func TestBDRemoteNeverOverridesAWorkspaceTheEnvironmentNames(t *testing.T) {
	r := &config.PersonalRemotes{Remotes: map[string]config.NamedRemote{"work": {URL: "https://issues.example.org"}}}
	for _, key := range []string{"BEADS_DIR", "BEADS_DB", "BD_DB"} {
		t.Run(key, func(t *testing.T) {
			for _, k := range []string{"BEADS_DIR", "BEADS_DB", "BD_DB"} {
				t.Setenv(k, "")
			}
			t.Setenv("BD_REMOTE", "work")
			t.Setenv(key, t.TempDir())
			name, source, err := ambientRemote(r)
			if err != nil || name != "" || source != "" {
				t.Fatalf("ambientRemote = %q, %q, %v; want the workspace %s names", name, source, err, key)
			}
		})
	}
	for _, k := range []string{"BEADS_DIR", "BEADS_DB", "BD_DB"} {
		t.Setenv(k, "")
	}
	t.Setenv("BD_REMOTE", "work")
	if name, source, err := ambientRemote(r); err != nil || name != "work" || source != "BD_REMOTE" {
		t.Fatalf("ambientRemote with BD_REMOTE alone = %q, %q, %v; want work from BD_REMOTE", name, source, err)
	}
	t.Setenv("BD_REMOTE", "nope")
	if _, _, err := ambientRemote(r); err == nil {
		t.Fatal("an unknown BD_REMOTE was accepted")
	}
}
