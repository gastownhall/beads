//go:build cgo

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedGCDecayKeepsProtectedLabels drives the decay door's read of
// labels.protected end to end through the CLI on the direct route: with
// gt:merge-request named in the setting, `bd gc`'s decay keeps a closed bead
// carrying that label, says how many it kept in text and under --json
// (protected_label_skipped), and still decays the bead that carries no
// protected label (PR #8747).
func TestEmbeddedGCDecayKeepsProtectedLabels(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "plk")

	run := func(args ...string) (stdout, stderr string, exitCode int) {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		out, errOut, err := runCommandBuffers(t, cmd)
		var exit *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &exit):
			exitCode = exit.ExitCode()
		default:
			t.Fatalf("bd %s: %v", strings.Join(args, " "), err)
		}
		return out.String(), errOut.String(), exitCode
	}
	runJSON := func(args ...string) map[string]any {
		t.Helper()
		out, stderr, code := run(append(args, "--json")...)
		if code != 0 {
			t.Fatalf("bd %s --json exited %d:\n%s\n%s", strings.Join(args, " "), code, out, stderr)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &payload); err != nil {
			t.Fatalf("bd %s --json output is not JSON: %v\n%s", strings.Join(args, " "), err, out)
		}
		return payload
	}
	exists := func(id string) bool {
		t.Helper()
		_, _, code := run("show", id, "--json")
		return code == 0
	}

	if out, stderr, code := run("config", "set", "labels.protected", `["gt:merge-request"]`); code != 0 {
		t.Fatalf("bd config set labels.protected exited %d:\n%s\n%s", code, out, stderr)
	}
	labeled := bdCreate(t, bd, dir, "merge mirror", "--id", "plk-gc1", "--type", "task", "--labels", "gt:merge-request").ID
	other := bdCreate(t, bd, dir, "decays", "--id", "plk-gc2", "--type", "task").ID
	bdClose(t, bd, dir, labeled)
	bdClose(t, bd, dir, other)
	// --older-than 0 selects closed_at before now cut to the second, and a
	// close stamp is stored rounded half-up to the second, so a bead closed
	// in the last 1.5 s can still read as not closed before the cutoff.
	time.Sleep(2 * time.Second)

	out, stderr, code := run("gc", "--older-than", "0", "--force", "--skip-dolt")
	if code != 0 || !strings.Contains(out, "Skipping 1 closed issue(s) carrying a protected label (labels.protected)") {
		t.Errorf("bd gc exited %d:\n%s\n%s\nwant the protected-label line", code, out, stderr)
	}
	if !exists(labeled) {
		t.Fatalf("bd gc decayed %s, a bead carrying a protected label", labeled)
	}
	if exists(other) {
		t.Errorf("bd gc kept %s, which carries no protected label", other)
	}
	report := runJSON("gc", "--older-than", "0", "--force", "--skip-dolt")
	if report["protected_label_skipped"] != float64(1) {
		t.Errorf("bd gc --json = %v, want protected_label_skipped 1", report)
	}
}
