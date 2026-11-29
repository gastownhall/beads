//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// refReuseFormula is the formula from the GH#8656 report: a root and two
// steps whose titles take {{title}}.
const refReuseFormula = `formula = "demo"
type = "workflow"
[vars.title]
required = true
[[steps]]
id = "first"
title = "first {{title}}"
type = "task"
[[steps]]
id = "second"
title = "second {{title}}"
type = "task"
needs = ["first"]
`

// bdMolBondRefOutcome runs `bd mol bond demo <parent> --pour --ref <ref>` and
// returns stdout, stderr and whether it exited zero.
func bdMolBondRefOutcome(t *testing.T, bd, dir, parent, ref, title string) (stdout, stderr string, ok bool) {
	t.Helper()
	cmd := exec.Command(bd, "mol", "bond", "demo", parent, "--type", "parallel", "--pour", "--ref", ref, "--var", "title="+title, "--json")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, errOut, err := runCommandBuffers(t, cmd)
	if err != nil {
		if _, isExit := err.(*exec.ExitError); !isExit {
			t.Fatalf("bd mol bond --ref %s did not run: %v", ref, err)
		}
	}
	return out.String(), errOut.String(), err == nil
}

// showTitles reads each id's title through `bd show`.
func showTitles(t *testing.T, bd, dir string, ids []string) map[string]string {
	t.Helper()
	titles := make(map[string]string, len(ids))
	for _, id := range ids {
		titles[id] = bdShow(t, bd, dir, id).Title
	}
	return titles
}

// TestEmbeddedMolBondRefusesReusedRef is the GH#8656 reproduction end to end:
// a second bond whose --ref resolves to an existing ID exits non-zero, prints
// no id_mapping, names the taken ID and the ref, and leaves the first run as
// it was. A dotted ref that collides on a step, and a ref that collides with
// an ordinary `bd create --parent` child, refuse the same way.
func TestEmbeddedMolBondRefusesReusedRef(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}

	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "r")
	formulas := filepath.Join(beadsDir, "formulas")
	if err := os.MkdirAll(formulas, 0o755); err != nil {
		t.Fatalf("mkdir formulas: %v", err)
	}
	if err := os.WriteFile(filepath.Join(formulas, "demo.formula.toml"), []byte(refReuseFormula), 0o644); err != nil {
		t.Fatalf("write formula: %v", err)
	}

	t.Run("same ref refused, first run unchanged", func(t *testing.T) {
		epic := bdCreate(t, bd, dir, "Epic", "--type", "epic")
		stdout, stderr, ok := bdMolBondRefOutcome(t, bd, dir, epic.ID, "run", "A")
		if !ok {
			t.Fatalf("first bond failed:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		var first struct {
			IDMapping map[string]string `json:"id_mapping"`
		}
		if err := json.Unmarshal([]byte(stdout[strings.Index(stdout, "{"):]), &first); err != nil {
			t.Fatalf("parse first bond: %v\n%s", err, stdout)
		}
		runID := epic.ID + ".run"
		if first.IDMapping["demo"] != runID {
			t.Fatalf("first bond id_mapping = %v, want demo -> %s", first.IDMapping, runID)
		}

		runIDs := []string{runID, runID + ".first", runID + ".second"}
		before := showTitles(t, bd, dir, runIDs)
		if before[runID+".first"] != "first A" || before[runID+".second"] != "second A" {
			t.Fatalf("first run titles = %v, want the steps to read A", before)
		}

		for _, title := range []string{"B", "A"} {
			stdout, stderr, ok := bdMolBondRefOutcome(t, bd, dir, epic.ID, "run", title)
			if ok {
				t.Fatalf("re-bond with title=%s exited 0, want a refusal:\nstdout:\n%s", title, stdout)
			}
			if strings.Contains(stdout, "id_mapping") {
				t.Errorf("refused re-bond printed an id_mapping:\n%s", stdout)
			}
			combined := stdout + stderr
			for _, want := range []string{runID, `--ref \"run\"`, "already exist"} {
				if !strings.Contains(combined, want) && !strings.Contains(combined, strings.ReplaceAll(want, `\"`, `"`)) {
					t.Errorf("refusal does not name %q:\nstdout:\n%s\nstderr:\n%s", want, stdout, stderr)
				}
			}
			after := showTitles(t, bd, dir, runIDs)
			for _, id := range runIDs {
				if after[id] != before[id] {
					t.Errorf("%s title %q -> %q after a refused bond with title=%s", id, before[id], after[id], title)
				}
			}
		}
	})

	t.Run("dotted ref colliding on a step refused", func(t *testing.T) {
		epic := bdCreate(t, bd, dir, "Epic dotted", "--type", "epic")
		if stdout, stderr, ok := bdMolBondRefOutcome(t, bd, dir, epic.ID, "a.first", "A"); !ok {
			t.Fatalf("bond --ref a.first failed:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		before := showTitles(t, bd, dir, []string{epic.ID + ".a.first"})
		stdout, stderr, ok := bdMolBondRefOutcome(t, bd, dir, epic.ID, "a", "B")
		if ok {
			t.Fatalf("bond --ref a exited 0 although %s.a.first exists:\n%s", epic.ID, stdout)
		}
		if !strings.Contains(stdout+stderr, epic.ID+".a.first") {
			t.Errorf("refusal does not name %s.a.first:\nstdout:\n%s\nstderr:\n%s", epic.ID, stdout, stderr)
		}
		if out, code := bdRunFailCode(t, bd, dir, "show", epic.ID+".a"); code == 0 {
			t.Errorf("%s.a exists after a refused bond:\n%s", epic.ID, out)
		}
		if got := bdShow(t, bd, dir, epic.ID+".a.first"); got.Title != before[epic.ID+".a.first"] {
			t.Errorf("%s.a.first title %q -> %q after a refused bond", epic.ID, before[epic.ID+".a.first"], got.Title)
		}
	})

	t.Run("ref colliding with a create --parent child refused", func(t *testing.T) {
		epic := bdCreate(t, bd, dir, "Epic child", "--type", "epic")
		child := bdCreate(t, bd, dir, "Ordinary child", "--parent", epic.ID)
		if child.ID != epic.ID+".1" {
			t.Fatalf("child ID = %s, want %s.1", child.ID, epic.ID)
		}
		stdout, stderr, ok := bdMolBondRefOutcome(t, bd, dir, epic.ID, "1", "B")
		if ok {
			t.Fatalf("bond --ref 1 exited 0 although %s exists:\n%s", child.ID, stdout)
		}
		if !strings.Contains(stdout+stderr, child.ID) {
			t.Errorf("refusal does not name %s:\nstdout:\n%s\nstderr:\n%s", child.ID, stdout, stderr)
		}
		if got := bdShow(t, bd, dir, child.ID); got.Title != "Ordinary child" || got.IssueType != child.IssueType {
			t.Errorf("%s changed: title=%q type=%s", child.ID, got.Title, got.IssueType)
		}
	})
}
