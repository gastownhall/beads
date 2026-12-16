//go:build cgo && unix

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestEmbeddedUnusableDoltRootReadonlyAndDoctorExport covers the two read
// paths of GH#8819 that do not go through renderTypedOpenError's usual
// reach: `bd --readonly list --json` and `bd doctor --check=export --json`,
// which renders open failures itself. Each must exit non-zero with an error
// naming HOME and the path, and neither output may mention "database not
// found" or advise "bd init" — the store is healthy.
func TestEmbeddedUnusableDoltRootReadonlyAndDoctorExport(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "drx", "--skip-hooks", "--skip-agents")
	bdCreateSilent(t, bd, dir, "probe row", "--type", "task")

	missingHome := doltRootBlockerHome(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"readonly_list", []string{"--readonly", "list", "--json"}},
		{"doctor_export", []string{"doctor", "--check=export", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bd, tc.args...)
			cmd.Dir = dir
			cmd.Env = doltRootBrokenHomeEnv(dir, missingHome)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("bd %s with an unusable HOME must refuse:\n%s", strings.Join(tc.args, " "), out)
			}
			if !strings.Contains(string(out), "HOME") || !strings.Contains(string(out), missingHome) {
				t.Errorf("refusal does not name HOME and the path:\n%s", out)
			}
			for _, banned := range []string{"database not found", "bd init"} {
				if strings.Contains(string(out), banned) {
					t.Errorf("output mentions %q, wrong advice for a healthy store:\n%s", banned, out)
				}
			}
		})
	}
}
