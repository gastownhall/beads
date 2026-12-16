//go:build cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runStrictBD(t *testing.T, bd, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func enableStrictIdentity(t *testing.T, beadsDir string) {
	t.Helper()
	path := filepath.Join(beadsDir, "config.yaml")
	existing, _ := os.ReadFile(path)
	content := string(existing)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += "strict-identity: true\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write strict-identity config: %v", err)
	}
}

func TestEmbeddedStrictIdentityCreate(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	bd := buildEmbeddedBD(t)

	t.Run("strict_on_refuses_ownerless_then_escape_hatch_records_explicit_actor", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "si")
		enableStrictIdentity(t, beadsDir)

		// env has BEADS_ACTOR stripped by bdEnv, matching `env -u BEADS_ACTOR`.
		out, err := runStrictBD(t, bd, dir, "create", "probe", "-t", "task", "-p", "3")
		if err == nil {
			t.Fatalf("strict create without --assignee must fail, got success:\n%s", out)
		}
		for _, want := range []string{"--assignee", "--unassigned=i-know-the-fee"} {
			if !strings.Contains(out, want) {
				t.Errorf("refusal output does not name %q:\n%s", want, out)
			}
		}
		listOut, err := runStrictBD(t, bd, dir, "list", "--json")
		if err != nil {
			t.Fatalf("bd list failed: %v\n%s", err, listOut)
		}
		if strings.Contains(listOut, "probe") {
			t.Errorf("refused create still created a row:\n%s", listOut)
		}

		out, err = runStrictBD(t, bd, dir, "create", "probe", "-t", "task", "-p", "3",
			"--unassigned=i-know-the-fee", "--actor", "probe-bot", "--json")
		if err != nil {
			t.Fatalf("escape hatch + explicit actor should succeed: %v\n%s", err, out)
		}
		issue := parseIssueJSON(t, []byte(out))
		if issue.Assignee != "" {
			t.Errorf("escape hatch row assignee = %q, want empty", issue.Assignee)
		}
		if issue.CreatedBy != "probe-bot" {
			t.Errorf("created_by = %q, want explicit probe-bot (never unknown/$USER)", issue.CreatedBy)
		}

		hintOut, err := runStrictBD(t, bd, dir, "comment", issue.ID, "note", "--actor", "probe-bot")
		if err != nil {
			t.Fatalf("comment on unassigned row failed: %v\n%s", err, hintOut)
		}
		if !strings.Contains(hintOut, "bd update "+issue.ID+" --claim") {
			t.Errorf("comment output does not offer claim path:\n%s", hintOut)
		}
	})

	t.Run("strict_on_refuses_borrowed_actor_on_write", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "sa")
		enableStrictIdentity(t, beadsDir)

		// The git repo has user.name=Test, so only strict actor refusal can
		// turn this into a failure instead of borrowing "Test".
		out, err := runStrictBD(t, bd, dir, "create", "probe", "-t", "task", "-p", "3",
			"--assignee", "alice")
		if err == nil {
			t.Fatalf("strict create with no explicit actor must fail, got success:\n%s", out)
		}
		for _, want := range []string{"--actor", "BEADS_ACTOR"} {
			if !strings.Contains(out, want) {
				t.Errorf("actor refusal output does not name %q:\n%s", want, out)
			}
		}
		listOut, err := runStrictBD(t, bd, dir, "list", "--json")
		if err != nil {
			t.Fatalf("bd list failed: %v\n%s", err, listOut)
		}
		if strings.Contains(listOut, "probe") {
			t.Errorf("actor-refused create still created a row:\n%s", listOut)
		}
	})

	t.Run("strict_off_keeps_manual_ownerless_create", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "so")

		out, err := runStrictBD(t, bd, dir, "create", "probe", "-t", "task", "-p", "3", "--json")
		if err != nil {
			t.Fatalf("strict-off ownerless create must stay allowed: %v\n%s", err, out)
		}
		issue := parseIssueJSON(t, []byte(out))
		if issue.Assignee != "" {
			t.Errorf("assignee = %q, want empty", issue.Assignee)
		}
		if issue.CreatedBy == "" || issue.CreatedBy == "unknown" {
			t.Errorf("strict-off created_by = %q, want today's git user.name fallback", issue.CreatedBy)
		}
	})
}
