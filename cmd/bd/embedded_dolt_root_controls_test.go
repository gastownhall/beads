//go:build cgo && unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedUnusableDoltRootControls pins that the GH#8819 refusal does
// not over-reach: the two environments the bug report shows working must
// keep working. These are controls, not regressions — both passed before the
// fix — and they fail if the new pre-open check ever refuses a root Dolt can
// load.
func TestEmbeddedUnusableDoltRootControls(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "dr6", "--skip-hooks", "--skip-agents")
	bdCreateSilent(t, bd, dir, "probe row", "--type", "task")
	missingHome := doltRootBlockerHome(t)

	baseEnv := func() []string {
		env := envWithout(envWithout(bdEnv(dir), "HOME"), "DOLT_ROOT_PATH")
		return envWithout(env, "XDG_CONFIG_HOME")
	}

	t.Run("dolt_root_path_rescues_broken_home", func(t *testing.T) {
		// The fifth command of the bug report: an existing writable
		// DOLT_ROOT_PATH is enough, with HOME still unusable.
		droot := filepath.Join(t.TempDir(), "droot")
		cmd := exec.Command(bd, "list", "--json")
		cmd.Dir = dir
		cmd.Env = append(baseEnv(), "HOME="+missingHome, "DOLT_ROOT_PATH="+droot)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd list with HOME unusable but DOLT_ROOT_PATH=%s failed: %v\n%s", droot, err, out)
		}
		if !strings.Contains(string(out), "probe row") {
			t.Fatalf("bd list did not return the stored row:\n%s", out)
		}
	})

	t.Run("writable_home_without_dolt", func(t *testing.T) {
		// The sixth command: HOME an existing writable directory with no
		// .dolt inside, DOLT_ROOT_PATH unset.
		home := t.TempDir()
		cmd := exec.Command(bd, "list", "--json")
		cmd.Dir = dir
		cmd.Env = append(baseEnv(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bd list with a writable DOLT_ROOT_PATH-less HOME failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "probe row") {
			t.Fatalf("bd list did not return the stored row:\n%s", out)
		}
	})
}
