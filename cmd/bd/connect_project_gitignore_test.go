package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureConnectProjectGitignore: bd connect ignores the workspace gate
// file, which lives beside .beads in the project root where .beads/.gitignore
// cannot reach it (#6493), and only inside a git work tree.
func TestEnsureConnectProjectGitignore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	t.Run("a git work tree gets the gate pattern", func(t *testing.T) {
		repo := t.TempDir()
		if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		beadsDir := filepath.Join(repo, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			t.Fatalf("ensureConnectProjectGitignore: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(repo, ".gitignore"))
		if err != nil {
			t.Fatalf("project .gitignore: %v", err)
		}
		if !strings.Contains(string(raw), "*.gate.lock*") {
			t.Errorf("project .gitignore lacks *.gate.lock*:\n%s", raw)
		}
		if err := os.WriteFile(filepath.Join(repo, ".beads.gate.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repo, "check-ignore", "-q", ".beads.gate.lock").CombinedOutput(); err != nil {
			t.Errorf(".beads.gate.lock is not ignored (git check-ignore: %v)\n%s", err, out)
		}
		// Idempotent: a second connect adds nothing.
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			t.Fatalf("second ensureConnectProjectGitignore: %v", err)
		}
		again, _ := os.ReadFile(filepath.Join(repo, ".gitignore"))
		if string(again) != string(raw) {
			t.Errorf("a second call changed .gitignore:\nbefore:\n%s\nafter:\n%s", raw, again)
		}
	})

	t.Run("outside a git work tree nothing is written", func(t *testing.T) {
		dir := t.TempDir()
		if exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run() == nil {
			t.Skip("the test temp directory is inside a git work tree")
		}
		beadsDir := filepath.Join(dir, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			t.Fatalf("ensureConnectProjectGitignore: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".gitignore")); !os.IsNotExist(err) {
			t.Errorf("a .gitignore was written outside a git work tree (stat: %v)", err)
		}
	})
}
