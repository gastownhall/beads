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

	t.Run("a stealth workspace gets git exclude, not .gitignore", func(t *testing.T) {
		repo := t.TempDir()
		if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		beadsDir := filepath.Join(repo, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("no-git-ops: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			t.Fatalf("ensureConnectProjectGitignore: %v", err)
		}
		if _, err := os.Stat(filepath.Join(repo, ".gitignore")); !os.IsNotExist(err) {
			t.Errorf("a stealth workspace got a tracked .gitignore (stat: %v)", err)
		}
		exclude, err := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
		if err != nil {
			t.Fatalf(".git/info/exclude: %v", err)
		}
		if !strings.Contains(string(exclude), "*.gate.lock*") {
			t.Errorf(".git/info/exclude lacks *.gate.lock*:\n%s", exclude)
		}
		if err := os.WriteFile(filepath.Join(repo, ".beads.gate.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repo, "check-ignore", "-q", ".beads.gate.lock").CombinedOutput(); err != nil {
			t.Errorf(".beads.gate.lock is not ignored (git check-ignore: %v)\n%s", err, out)
		}
	})

	t.Run("an untracked home directory is left alone", func(t *testing.T) {
		repo := t.TempDir()
		if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		// HOME sits inside a work tree but is not its top level: bd init
		// treats that home as untracked and does not edit it (GH#4635).
		home := filepath.Join(repo, "home")
		beadsDir := filepath.Join(home, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stubHomeDir(t, home)
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			t.Fatalf("ensureConnectProjectGitignore: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, ".gitignore")); !os.IsNotExist(err) {
			t.Errorf("a .gitignore was written in an untracked home directory (stat: %v)", err)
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
