//go:build cgo && unix

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// doltRootBlockerHome returns a HOME path whose parent is a regular file, so
// the directory does not exist and cannot be created: every mkdir under it
// fails with ENOTDIR, even as root and on every OS (a mode-0555 parent
// neither fails as root nor travels to Windows). This is the GH#8819
// environment.
func doltRootBlockerHome(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("regular file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(blocker, "home")
}

// doltRootBrokenHomeEnv builds a subprocess environment for the workspace at
// dir whose HOME is missingHome, with DOLT_ROOT_PATH unset (the variable the
// test environment exports — the #8764 trap — and the one remedy the refusal
// names) and XDG_CONFIG_HOME removed so no user config interferes. bdEnv
// already pins BD_DISABLE_METRICS=1 and BD_DISABLE_EVENT_FLUSH=1, so the
// metrics bootstrap cannot create HOME and hide the defect.
func doltRootBrokenHomeEnv(dir, missingHome string) []string {
	env := envWithout(envWithout(bdEnv(dir), "HOME"), "DOLT_ROOT_PATH")
	env = envWithout(env, "XDG_CONFIG_HOME")
	return append(env, "HOME="+missingHome)
}

// decodeFirstJSONObject unmarshals the first JSON object in out into dest,
// tolerating trailing non-JSON lines after it. It fails the test when out
// holds no JSON object at all.
func decodeFirstJSONObject(t *testing.T, out []byte, dest interface{}) {
	t.Helper()
	start := strings.Index(string(out), "{")
	if start < 0 {
		t.Fatalf("no JSON object in output:\n%s", out)
	}
	if err := json.NewDecoder(strings.NewReader(string(out[start:]))).Decode(dest); err != nil {
		t.Fatalf("output does not start with a JSON object: %v\n%s", err, out)
	}
}

// TestEmbeddedMissingUncreatableHomeOpensStore pins GH#8819: in embedded
// mode, a HOME that does not exist and cannot be created (its parent is a
// regular file) with DOLT_ROOT_PATH unset used to make every command on a
// healthy store fail with "Error 1049: database not found".
//
// The name is kept from the pipeline's triage repro so its recorded command
// keeps selecting this test. The approved design (bd-laboqa) answers the
// scenario fail-fast: bd refuses the open before the engine starts, naming
// HOME, the path and the remedy, instead of redirecting Dolt's root and
// making the store readable through it. The refusal, not the 1049, is the
// contract under test.
func TestEmbeddedMissingUncreatableHomeOpensStore(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "mh", "--skip-hooks", "--skip-agents")
	bdCreateSilent(t, bd, dir, "probe row", "--type", "task")

	missingHome := doltRootBlockerHome(t)
	list := exec.Command(bd, "list", "--json")
	list.Dir = dir
	list.Env = doltRootBrokenHomeEnv(dir, missingHome)
	out, err := list.CombinedOutput()
	if err == nil {
		t.Fatalf("bd list with HOME=%s (missing, uncreatable) must refuse instead of opening the store:\n%s", missingHome, out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("error = %v, want exit 1\n%s", err, out)
	}

	var payload struct {
		Error          string `json:"error"`
		Hint           string `json:"hint"`
		DoltRootSource string `json:"dolt_root_source"`
		DoltRoot       string `json:"dolt_root"`
	}
	decodeFirstJSONObject(t, out, &payload)
	if !strings.Contains(payload.Error, "HOME") || !strings.Contains(payload.Error, missingHome) {
		t.Errorf("error does not name HOME and the path (got %q):\n%s", payload.Error, out)
	}
	if !strings.Contains(payload.Hint, "DOLT_ROOT_PATH") {
		t.Errorf("hint does not name DOLT_ROOT_PATH (got %q):\n%s", payload.Hint, out)
	}
	if payload.DoltRootSource != "HOME" || payload.DoltRoot != missingHome {
		t.Errorf("dolt_root_source/dolt_root = %q/%q, want HOME/%q:\n%s", payload.DoltRootSource, payload.DoltRoot, missingHome, out)
	}
	for _, banned := range []string{"database not found", "1049"} {
		if strings.Contains(string(out), banned) {
			t.Errorf("output mentions %q, which sends the reader to a healthy store:\n%s", banned, out)
		}
	}
}
