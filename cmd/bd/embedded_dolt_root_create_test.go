//go:build cgo && unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestEmbeddedUnusableDoltRootCreateRefusesNamingHome covers the write side
// of GH#8819: `bd create` under the unusable-HOME environment must refuse
// naming HOME and the path — not "could not verify workspace identity", not
// "database not found" — and write nothing. Once HOME is usable again the
// store still holds only the original issue.
func TestEmbeddedUnusableDoltRootCreateRefusesNamingHome(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "drc", "--skip-hooks", "--skip-agents")
	bdCreateSilent(t, bd, dir, "probe row", "--type", "task")

	missingHome := doltRootBlockerHome(t)
	create := exec.Command(bd, "create", "second row")
	create.Dir = dir
	create.Env = doltRootBrokenHomeEnv(dir, missingHome)
	out, err := create.CombinedOutput()
	if err == nil {
		t.Fatalf("bd create with an unusable HOME must refuse:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("error = %v, want exit 1\n%s", err, out)
	}
	if !strings.Contains(string(out), "HOME") || !strings.Contains(string(out), missingHome) {
		t.Errorf("refusal does not name HOME and the path:\n%s", out)
	}
	for _, banned := range []string{"database not found", "could not verify workspace identity"} {
		if strings.Contains(string(out), banned) {
			t.Errorf("refusal mentions %q:\n%s", banned, out)
		}
	}

	// The store is unchanged: with HOME usable again, only the original
	// issue is there.
	list := exec.Command(bd, "list", "--json")
	list.Dir = dir
	list.Env = bdEnv(dir)
	listOut, listErr := list.CombinedOutput()
	if listErr != nil {
		t.Fatalf("bd list after HOME recovered failed: %v\n%s", listErr, listOut)
	}
	if !strings.Contains(string(listOut), "probe row") {
		t.Errorf("original issue missing after the refused create:\n%s", listOut)
	}
	if strings.Contains(string(listOut), "second row") {
		t.Errorf("the refused create wrote its issue anyway:\n%s", listOut)
	}
}
