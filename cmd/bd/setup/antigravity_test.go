package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallAntigravityProject(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	if err := InstallAntigravity(false); err != nil {
		t.Fatalf("InstallAntigravity(false): %v", err)
	}

	if !FileExists(antigravityRulesPath) {
		t.Fatalf("expected rules file at %s", antigravityRulesPath)
	}
	if !FileExists(agentSkillPath(".")) {
		t.Fatalf("expected skill file at %s", agentSkillPath("."))
	}
	if !FileExists(antigravityHooksPath) {
		t.Fatalf("expected hooks file at %s", antigravityHooksPath)
	}

	if err := CheckAntigravity(false); err != nil {
		t.Fatalf("CheckAntigravity(false) after install: %v", err)
	}
}

func TestInstallAntigravityHooksPreservesUserHooks(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	if err := os.MkdirAll(".agents", 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"my-linter":{"PostToolUse":[{"matcher":"run_command","hooks":[{"type":"command","command":"./lint.sh"}]}]}}`
	if err := os.WriteFile(antigravityHooksPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := InstallAntigravity(false); err != nil {
		t.Fatalf("InstallAntigravity(false): %v", err)
	}

	data, err := os.ReadFile(antigravityHooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse hooks.json: %v", err)
	}
	if _, ok := parsed["my-linter"]; !ok {
		t.Fatalf("expected user hook 'my-linter' preserved, got %#v", parsed)
	}
	if _, ok := parsed[antigravityHookName]; !ok {
		t.Fatalf("expected 'beads' hook present, got %#v", parsed)
	}

	if err := RemoveAntigravity(false); err != nil {
		t.Fatalf("RemoveAntigravity(false): %v", err)
	}

	dataAfter, err := os.ReadFile(antigravityHooksPath)
	if err != nil {
		t.Fatalf("expected hooks.json kept for user hook: %v", err)
	}
	if strings.Contains(string(dataAfter), "antigravity-hook") {
		t.Fatalf("expected beads hook removed, got %s", string(dataAfter))
	}
	if !strings.Contains(string(dataAfter), "my-linter") {
		t.Fatalf("expected user hook preserved after remove, got %s", string(dataAfter))
	}
}

func TestInstallAntigravityGlobalPlugin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if err := InstallAntigravity(true); err != nil {
		t.Fatalf("InstallAntigravity(true): %v", err)
	}

	pluginDir := filepath.Join(home, ".gemini", "config", "plugins", "beads")
	for _, rel := range []string{
		"plugin.json",
		"hooks.json",
		filepath.Join("rules", "AGENTS.md"),
		filepath.Join("skills", "beads", "SKILL.md"),
	} {
		p := filepath.Join(pluginDir, rel)
		if !FileExists(p) {
			t.Fatalf("expected global plugin file %s", p)
		}
	}

	if err := CheckAntigravity(true); err != nil {
		t.Fatalf("CheckAntigravity(true) after install: %v", err)
	}

	if err := RemoveAntigravity(true); err != nil {
		t.Fatalf("RemoveAntigravity(true): %v", err)
	}

	if FileExists(filepath.Join(pluginDir, "hooks.json")) || FileExists(filepath.Join(pluginDir, "plugin.json")) {
		t.Fatalf("expected global plugin removed from %s", pluginDir)
	}
}

func TestRemoveAntigravityProjectCleansUpWhenOnlyBeads(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	// Isolate HOME so host Codex global config doesn't affect test.
	t.Setenv("HOME", t.TempDir())

	if err := InstallAntigravity(false); err != nil {
		t.Fatalf("InstallAntigravity(false): %v", err)
	}
	if err := RemoveAntigravity(false); err != nil {
		t.Fatalf("RemoveAntigravity(false): %v", err)
	}

	for _, p := range []string{antigravityRulesPath, antigravityHooksPath, agentSkillPath(".")} {
		if FileExists(p) {
			t.Fatalf("expected %s removed", p)
		}
	}
}
