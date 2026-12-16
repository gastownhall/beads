//go:build cgo && unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedMissingHomeMetricsOffRefusesAndDoesNotCreateHome covers the
// case the metrics bootstrap hides (GH#8819): with metrics disabled and HOME
// naming a missing directory under a writable parent, nothing creates HOME
// on the way to the store, so bd must refuse naming HOME — and still not
// create the directory as a side effect of refusing.
func TestEmbeddedMissingHomeMetricsOffRefusesAndDoesNotCreateHome(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "drm", "--skip-hooks", "--skip-agents")
	bdCreateSilent(t, bd, dir, "probe row", "--type", "task")

	missingHome := filepath.Join(t.TempDir(), "missing")
	env := doltRootBrokenHomeEnv(dir, missingHome)
	env = append(env, "DO_NOT_TRACK=1")

	list := exec.Command(bd, "list", "--json")
	list.Dir = dir
	list.Env = env
	out, err := list.CombinedOutput()
	if err == nil {
		t.Fatalf("bd list with metrics off and HOME=%s missing must refuse instead of creating it:\n%s", missingHome, out)
	}
	if !strings.Contains(string(out), "HOME") || !strings.Contains(string(out), missingHome) {
		t.Errorf("refusal does not name HOME and the path:\n%s", out)
	}
	if strings.Contains(string(out), "database not found") {
		t.Errorf("output still reports the 1049 symptom:\n%s", out)
	}
	if _, statErr := os.Stat(missingHome); !os.IsNotExist(statErr) {
		t.Fatalf("the refused run left HOME behind (stat err = %v):\n%s", statErr, out)
	}
}
