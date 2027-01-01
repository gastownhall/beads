package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/steveyegge/beads/internal/gitenv"
	"gopkg.in/yaml.v3"
)

func TestIsYamlOnlyKey(t *testing.T) {
	tests := []struct {
		key      string
		expected bool
	}{
		// Exact matches
		{"no-db", true},
		{"json", true},
		{"git.author", true},
		{"git.no-gpg-sign", true},

		// Prefix matches
		{"routing.mode", true},
		{"routing.custom-key", true},
		{"sync.require_confirmation_on_mass_delete", true},
		{"directory.labels", true},
		{"repos.primary", true},
		{"external_projects.beads", true},
		{"list.limit", true},

		// Hierarchy settings (GH#995)
		{"hierarchy.max-depth", true},
		{"hierarchy.custom_setting", true}, // prefix match

		// Backup settings (GH#2358)
		{"backup.enabled", true},
		{"backup.interval", true},
		{"backup.git-push", true},
		{"backup.git-repo", true},
		{"backup.future-key", true}, // prefix match

		// Import settings. import.* is exact-match, not a prefix namespace:
		// an unlisted import.* key must not be treated as yaml-only.
		{"import.auto", true},
		{"import.path", true},
		{"import.unlisted-key", false},

		// Secret keys (stored in yaml to avoid leaking via Dolt push)
		{"github.token", true},
		{"linear.api_key", true},
		{"notion.token", true}, // GH#6676

		// Non-yaml keys (should return false)
		{"jira.url", false},
		{"jira.project", false},
		{"github.org", false},
		{"custom.setting", false},
		{"status.custom", false},
		{"issue_prefix", false},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := IsYamlOnlyKey(tt.key)
			if got != tt.expected {
				t.Errorf("IsYamlOnlyKey(%q) = %v, want %v", tt.key, got, tt.expected)
			}
		})
	}
}

func TestMailDelegateUsesUserConfig(t *testing.T) {
	if !IsYamlOnlyKey("mail.delegate") || !IsUserGlobalKey("mail.delegate") {
		t.Fatal("mail.delegate must be routed to user YAML, not the database or project YAML")
	}
}

func TestUpdateYamlKey(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		key      string
		value    string
		expected string
	}{
		{
			name:     "update commented key",
			content:  "# no-db: false\nother: value",
			key:      "no-db",
			value:    "true",
			expected: "no-db: true\nother: value",
		},
		{
			name:     "update existing key",
			content:  "no-db: false\nother: value",
			key:      "no-db",
			value:    "true",
			expected: "no-db: true\nother: value",
		},
		{
			name:     "add new key",
			content:  "other: value",
			key:      "no-db",
			value:    "true",
			expected: "other: value\n\nno-db: true",
		},
		{
			name:     "preserve indentation",
			content:  "  # no-db: false\nother: value",
			key:      "no-db",
			value:    "true",
			expected: "  no-db: true\nother: value",
		},
		{
			name:     "handle string value",
			content:  "# actor: \"\"\nother: value",
			key:      "actor",
			value:    "steve",
			expected: "actor: \"steve\"\nother: value",
		},
		{
			name:     "handle string value",
			content:  "# actor: \"\"",
			key:      "actor",
			value:    "testuser",
			expected: `actor: "testuser"`,
		},
		{
			name:     "quote special characters",
			content:  "other: value",
			key:      "actor",
			value:    "user: name",
			expected: "other: value\n\nactor: \"user: name\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := updateYamlKey(tt.content, tt.key, tt.value)
			if err != nil {
				t.Fatalf("updateYamlKey() error = %v", err)
			}
			if got != tt.expected {
				t.Errorf("updateYamlKey() =\n%q\nwant:\n%q", got, tt.expected)
			}
		})
	}
}

func TestUpdateYamlKeyNested(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		key      string
		value    string
		wantBool *bool
		wantStr  string
	}{
		{
			name:     "update existing nested leaf",
			content:  "metrics:\n  disabled: false\n  endpoint: https://example.com\n",
			key:      "metrics.disabled",
			value:    "true",
			wantBool: boolPtr(true),
		},
		{
			name:    "update string leaf under existing block",
			content: "metrics:\n  disabled: false\n  endpoint: https://example.com\n",
			key:     "metrics.endpoint",
			value:   "https://updated.example.com",
			wantStr: "https://updated.example.com",
		},
		{
			name:     "create missing leaf under existing block",
			content:  "metrics:\n  endpoint: https://example.com\n",
			key:      "metrics.disabled",
			value:    "true",
			wantBool: boolPtr(true),
		},
		{
			name:     "create entire block when parent missing",
			content:  "other: value\n",
			key:      "metrics.disabled",
			value:    "true",
			wantBool: boolPtr(true),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := updateYamlKey(tt.content, tt.key, tt.value)
			if err != nil {
				t.Fatalf("updateYamlKey() error = %v", err)
			}

			var parsed map[string]interface{}
			if err := yaml.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("result is not valid YAML: %v\n%s", err, got)
			}

			parts := strings.Split(tt.key, ".")
			leaf := walkMap(parsed, parts)
			if leaf == nil {
				t.Fatalf("key %q not found after update\nresult:\n%s", tt.key, got)
			}
			if tt.wantBool != nil {
				b, ok := leaf.(bool)
				if !ok {
					t.Fatalf("leaf is not bool: %T %v\nresult:\n%s", leaf, leaf, got)
				}
				if b != *tt.wantBool {
					t.Errorf("leaf = %v, want %v\nresult:\n%s", b, *tt.wantBool, got)
				}
			}
			if tt.wantStr != "" {
				s, ok := leaf.(string)
				if !ok {
					t.Fatalf("leaf is not string: %T %v\nresult:\n%s", leaf, leaf, got)
				}
				if s != tt.wantStr {
					t.Errorf("leaf = %q, want %q\nresult:\n%s", s, tt.wantStr, got)
				}
			}

			if strings.Contains(got, tt.key+":") && !strings.Contains(tt.content, tt.key+":") {
				t.Errorf("result contains flat dotted key %q (should have updated nested form instead)\n%s",
					tt.key, got)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }

func walkMap(m map[string]interface{}, parts []string) interface{} {
	var cur interface{} = m
	for _, p := range parts {
		mm, ok := cur.(map[string]interface{})
		if !ok {
			return nil
		}
		cur, ok = mm[p]
		if !ok {
			return nil
		}
	}
	return cur
}

// A line of bufio.MaxScanTokenSize bytes or more stops the flat-key path's
// line scanner partway through the document. updateYamlKey used to return the
// lines read up to that point with a nil error, which setYamlConfigAtPath then
// wrote over config.yaml, dropping the long line and everything after it.
// A line one byte shorter still fits, and must get the same rewrite a short
// document gets rather than the refusal.
func TestUpdateYamlKeyRejectsOversizeLine(t *testing.T) {
	doc := func(line string) string { return "k1: v1\n" + line + "\nk2: v2" }
	atLimit := strings.Repeat("x", bufio.MaxScanTokenSize)
	underLimit := strings.Repeat("x", bufio.MaxScanTokenSize-1)

	tests := []struct {
		name    string
		content string
		key     string
		want    string
		wantErr bool
	}{
		{name: "line of MaxScanTokenSize bytes, key present", content: doc(atLimit), key: "k1", wantErr: true},
		{name: "line of MaxScanTokenSize bytes, key absent", content: doc(atLimit), key: "k3", wantErr: true},
		{
			name:    "line of MaxScanTokenSize-1 bytes, key present",
			content: doc(underLimit),
			key:     "k1",
			want:    "k1: \"zz\"\n" + underLimit + "\nk2: v2",
		},
		{
			name:    "line of MaxScanTokenSize-1 bytes, key absent",
			content: doc(underLimit),
			key:     "k3",
			want:    doc(underLimit) + "\n\nk3: \"zz\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := updateYamlKey(tt.content, tt.key, "zz")
			if tt.wantErr {
				if !errors.Is(err, bufio.ErrTooLong) {
					t.Errorf("updateYamlKey() error = %v, want %v", err, bufio.ErrTooLong)
				}
				if got != "" {
					t.Errorf("updateYamlKey() returned %d bytes of the %d-byte document, want none", len(got), len(tt.content))
				}
				return
			}
			if err != nil {
				t.Fatalf("updateYamlKey() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("updateYamlKey() returned %d bytes, want the %d-byte rewrite", len(got), len(tt.want))
			}
		})
	}
}

// setYamlConfigAtPath is the read, rewrite, write step behind bd config set for
// an undotted key. When updateYamlKey refuses a document with an oversize line,
// the error has to come back before the write, so config.yaml keeps every byte
// it had.
func TestSetYamlConfigAtPathOversizeLineLeavesFileUntouched(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	before := "no-db: false\n# " + strings.Repeat("x", bufio.MaxScanTokenSize) + "\njson: true\n"
	if err := os.WriteFile(configPath, []byte(before), 0o600); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}

	if err := setYamlConfigAtPath(configPath, "no-db", "true"); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("setYamlConfigAtPath() error = %v, want %v", err, bufio.ErrTooLong)
	}

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read config.yaml: %v", err)
	}
	if string(after) != before {
		t.Errorf("config.yaml is %d bytes after the refused set, want the original %d bytes unchanged", len(after), len(before))
	}
}

func TestFormatYamlValue(t *testing.T) {
	tests := []struct {
		value    string
		expected string
	}{
		{"true", "true"},
		{"false", "false"},
		{"TRUE", "true"},
		{"FALSE", "false"},
		{"123", "123"},
		{"3.14", "3.14"},
		{"30s", "30s"},
		{"5m", "5m"},
		{"simple", "\"simple\""},
		{"has space", "\"has space\""},
		{"has:colon", "\"has:colon\""},
		{"has#hash", "\"has#hash\""},
		{" leading", "\" leading\""},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got := formatYamlValue(tt.value)
			if got != tt.expected {
				t.Errorf("formatYamlValue(%q) = %q, want %q", tt.value, got, tt.expected)
			}
		})
	}
}

func TestSetYamlConfig(t *testing.T) {
	oldBeadsDir := os.Getenv("BEADS_DIR")
	if err := os.Unsetenv("BEADS_DIR"); err != nil {
		t.Fatalf("Failed to unset BEADS_DIR: %v", err)
	}
	defer func() {
		if oldBeadsDir == "" {
			_ = os.Unsetenv("BEADS_DIR")
		} else {
			_ = os.Setenv("BEADS_DIR", oldBeadsDir)
		}
	}()

	// Create a temp directory with .beads/config.yaml
	tmpDir, err := os.MkdirTemp("", "beads-yaml-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("Failed to create .beads dir: %v", err)
	}

	configPath := filepath.Join(beadsDir, "config.yaml")
	initialConfig := `# Beads Config
# no-db: false
other-setting: value
`
	if err := os.WriteFile(configPath, []byte(initialConfig), 0644); err != nil {
		t.Fatalf("Failed to write config.yaml: %v", err)
	}

	// Change to temp directory for the test
	oldWd, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer os.Chdir(oldWd)

	// Test SetYamlConfig
	if err := SetYamlConfig("no-db", "true"); err != nil {
		t.Fatalf("SetYamlConfig() error = %v", err)
	}

	// Read back and verify
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read config.yaml: %v", err)
	}

	contentStr := string(content)
	if !strings.Contains(contentStr, "no-db: true") {
		t.Errorf("config.yaml should contain 'no-db: true', got:\n%s", contentStr)
	}
	if strings.Contains(contentStr, "# no-db") {
		t.Errorf("config.yaml should not have commented no-db, got:\n%s", contentStr)
	}
	if !strings.Contains(contentStr, "other-setting: value") {
		t.Errorf("config.yaml should preserve other settings, got:\n%s", contentStr)
	}
}

func TestSetYamlConfigInDir_WritesTargetConfigDespiteLocalStub(t *testing.T) {
	restore := envSnapshot(t)
	defer restore()

	previousV := v
	previousOverrides := overriddenKeys
	v = nil
	overriddenKeys = map[string]bool{}
	defer func() {
		v = previousV
		overriddenKeys = previousOverrides
	}()

	tmpDir := t.TempDir()
	targetBeadsDir := filepath.Join(tmpDir, "shared", ".beads")
	if err := os.MkdirAll(targetBeadsDir, 0o755); err != nil {
		t.Fatalf("failed to create target beads dir: %v", err)
	}
	targetConfigPath := filepath.Join(targetBeadsDir, "config.yaml")
	if err := os.WriteFile(targetConfigPath, []byte("json: false\n"), 0o644); err != nil {
		t.Fatalf("failed to write target config.yaml: %v", err)
	}

	worktreeDir := filepath.Join(tmpDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreeDir, ".beads"), 0o755); err != nil {
		t.Fatalf("failed to create worktree stub beads dir: %v", err)
	}

	oldWd, _ := os.Getwd()
	if err := os.Chdir(worktreeDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer os.Chdir(oldWd)

	const remoteURL = "git+ssh://git@example.com/acme/repo.git"
	if err := SetYamlConfigInDir(targetBeadsDir, "sync.remote", remoteURL); err != nil {
		t.Fatalf("SetYamlConfigInDir() error = %v", err)
	}

	targetContent, err := os.ReadFile(targetConfigPath)
	if err != nil {
		t.Fatalf("failed to read target config.yaml: %v", err)
	}
	if !strings.Contains(string(targetContent), remoteURL) {
		t.Fatalf("expected target config.yaml to contain %q, got:\n%s", remoteURL, string(targetContent))
	}

	if _, err := os.Stat(filepath.Join(worktreeDir, ".beads", "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected worktree stub to remain untouched, got err=%v", err)
	}
}

func TestWorkspaceYamlValueStrictDistinguishesMissingAndMalformed(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if value, present, err := WorkspaceYamlValueStrict(beadsDir, "dolt.shared-server"); err != nil || present || value != "" {
		t.Fatalf("missing config = (%q, %v, %v), want empty/false/nil", value, present, err)
	}
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("dolt: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WorkspaceYamlValueStrict(beadsDir, "dolt.shared-server"); err == nil {
		t.Fatal("malformed config should return an error")
	}
}

func TestWorkspaceYamlValueStrictReadsNestedScalar(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("dolt:\n  shared-server: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	value, present, err := WorkspaceYamlValueStrict(beadsDir, "dolt.shared-server")
	if err != nil || !present || value != "false" {
		t.Fatalf("nested scalar = (%q, %v, %v), want false/true/nil", value, present, err)
	}
}

// TestWorkspaceYamlValueStrictWithLocalMirrorsInitializeMergeOrder pins the one
// thing the layered reader exists for: it must answer the way the merged
// singleton does, and Initialize merges config.local.yaml LAST, so the
// local file wins. A workspace-scoped reader that saw only config.yaml would
// diverge from every config.GetBool consumer for the ordinary shape of a tracked
// config.yaml plus a machine-local override.
func TestWorkspaceYamlValueStrictWithLocalMirrorsInitializeMergeOrder(t *testing.T) {
	write := func(t *testing.T, beadsDir, name, body string) {
		t.Helper()
		if err := os.MkdirAll(beadsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("local overrides tracked", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  shared-server: true\n")
		write(t, beadsDir, LocalConfigFileName, "dolt:\n  shared-server: false\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || !present || value != "false" {
			t.Fatalf("= (%q, %v, %v), want the config.local.yaml answer \"false\"/true/nil", value, present, err)
		}
	})

	t.Run("local overrides tracked in the enabling direction", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  shared-server: false\n")
		write(t, beadsDir, LocalConfigFileName, "dolt:\n  shared-server: true\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || !present || value != "true" {
			t.Fatalf("= (%q, %v, %v), want the config.local.yaml answer \"true\"/true/nil", value, present, err)
		}
	})

	// MergeInConfig only overrides the keys the local file actually states, so a
	// local file that is silent about this key must fall through rather than
	// mask the tracked answer.
	t.Run("local silent on the key falls through", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  shared-server: true\n")
		write(t, beadsDir, LocalConfigFileName, "dolt:\n  auto-start: false\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || !present || value != "true" {
			t.Fatalf("= (%q, %v, %v), want the config.yaml answer \"true\"/true/nil", value, present, err)
		}
	})

	t.Run("no local file at all", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  shared-server: true\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || !present || value != "true" {
			t.Fatalf("= (%q, %v, %v), want the config.yaml answer \"true\"/true/nil", value, present, err)
		}
	})

	// The mirror of the case above, and the corner where being MORE permissive
	// than Initialize would reopen the divergence: Initialize hangs its local
	// merge off a project config.yaml it found, so a .beads holding only
	// config.local.yaml is never merged and config.GetBool answers from
	// defaults. This reader has to say "absent" too, or it becomes the one
	// resolver in the tree that honors that file.
	t.Run("local only, no tracked config.yaml", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, LocalConfigFileName, "dolt:\n  shared-server: true\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || present || value != "" {
			t.Fatalf("= (%q, %v, %v), want empty/false/nil: Initialize does not merge a config.local.yaml with no config.yaml beside it", value, present, err)
		}
	})

	t.Run("neither file states the key", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  auto-start: false\n")
		value, present, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server")
		if err != nil || present || value != "" {
			t.Fatalf("= (%q, %v, %v), want empty/false/nil", value, present, err)
		}
	})

	// Initialize fails outright on a config.local.yaml it cannot merge, so the
	// strict contract has to apply to the local layer too rather than skipping
	// it and quietly answering from the tracked file.
	t.Run("malformed local is an error, not a fallthrough", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		write(t, beadsDir, ProjectConfigFileName, "dolt:\n  shared-server: true\n")
		write(t, beadsDir, LocalConfigFileName, "dolt: [")
		if _, _, err := WorkspaceYamlValueStrictWithLocal(beadsDir, "dolt.shared-server"); err == nil {
			t.Fatal("malformed config.local.yaml should return an error")
		} else if !strings.Contains(err.Error(), LocalConfigFileName) {
			t.Fatalf("error should name the file that failed, got: %v", err)
		}
	})

	t.Run("empty beadsDir", func(t *testing.T) {
		if value, present, err := WorkspaceYamlValueStrictWithLocal("", "dolt.shared-server"); err != nil || present || value != "" {
			t.Fatalf("= (%q, %v, %v), want empty/false/nil", value, present, err)
		}
	})
}

func TestWorkspaceYamlValueStrictRejectsNullAndWrongParent(t *testing.T) {
	for _, body := range []string{"dolt:\n  shared-server: null\n", "dolt: false\n", "dolt: []\n"} {
		t.Run(strings.ReplaceAll(body, "\n", "_"), func(t *testing.T) {
			beadsDir := filepath.Join(t.TempDir(), ".beads")
			if err := os.MkdirAll(beadsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := WorkspaceYamlValueStrict(beadsDir, "dolt.shared-server"); err == nil {
				t.Fatalf("config %q should be rejected", body)
			}
		})
	}
}

// WorkspaceYamlSettingWithLocal reads a null at the key or at a parent of it
// (every child of a section commented out) as unset in that layer, as bd's
// merged reader does, and falls through to the next layer; every other shape
// error is still returned.
func TestWorkspaceYamlSettingWithLocalReadsNullAsUnset(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files       map[string]string
		wantValue   string
		wantPresent bool
		wantErr     bool
	}{
		{name: "commented-out section", files: map[string]string{"config.yaml": "dolt:\n  # mode: server\n"}},
		{name: "null value", files: map[string]string{"config.yaml": "dolt:\n  mode: null\n"}},
		{name: "null dotted value", files: map[string]string{"config.yaml": "dolt.mode: ~\n"}},
		{name: "null local section falls through", files: map[string]string{"config.yaml": "dolt:\n  mode: server\n", LocalConfigFileName: "dolt:\n"}, wantValue: "server", wantPresent: true},
		{name: "set value", files: map[string]string{"config.yaml": "dolt:\n  mode: server\n"}, wantValue: "server", wantPresent: true},
		{name: "scalar parent", files: map[string]string{"config.yaml": "dolt: false\n"}, wantErr: true},
		{name: "list value", files: map[string]string{"config.yaml": "dolt:\n  mode: []\n"}, wantErr: true},
		{name: "unparseable", files: map[string]string{"config.yaml": "dolt: [unterminated\n"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beadsDir := filepath.Join(t.TempDir(), ".beads")
			if err := os.MkdirAll(beadsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, body := range tc.files {
				if err := os.WriteFile(filepath.Join(beadsDir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			value, present, err := WorkspaceYamlSettingWithLocal(beadsDir, "dolt.mode")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if !tc.wantErr && (value != tc.wantValue || present != tc.wantPresent) {
				t.Fatalf("= (%q, %v), want (%q, %v)", value, present, tc.wantValue, tc.wantPresent)
			}
		})
	}
}

func TestSetYamlConfigInDir_ValidatesBeforeOpeningConfig(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")

	err := SetYamlConfigInDir(beadsDir, "hierarchy.max-depth", "0")
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "hierarchy.max-depth must be at least 1") {
		t.Fatalf("expected hierarchy validation error, got: %v", err)
	}
}

func TestSetYamlConfigInDir_MissingConfig(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("failed to create beads dir: %v", err)
	}

	err := SetYamlConfigInDir(beadsDir, "json", "true")
	if err == nil {
		t.Fatal("expected missing config error")
	}
	if !strings.Contains(err.Error(), "no config.yaml found in") {
		t.Fatalf("expected missing config.yaml error, got: %v", err)
	}
}

func TestFindProjectConfigYamlWithFinder_BEADS_DIRMissingConfig(t *testing.T) {
	restore := envSnapshot(t)
	defer restore()

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("failed to create beads dir: %v", err)
	}
	t.Setenv("BEADS_DIR", beadsDir)

	got, err := findProjectConfigYamlWithFinder(nil)
	if err == nil {
		t.Fatal("expected error when BEADS_DIR has no config.yaml")
	}
	if got != "" {
		t.Fatalf("findProjectConfigYamlWithFinder() = %q, want empty path on error", got)
	}
	if !strings.Contains(err.Error(), "no config.yaml found in BEADS_DIR") {
		t.Fatalf("expected BEADS_DIR-specific error, got: %v", err)
	}
}

func TestFindProjectConfigYamlWithFinder_UsesFinderResult(t *testing.T) {
	restore := envSnapshot(t)
	defer restore()

	previousV := v
	previousOverrides := overriddenKeys
	v = nil
	overriddenKeys = map[string]bool{}
	defer func() {
		v = previousV
		overriddenKeys = previousOverrides
	}()

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("failed to create beads dir: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: true\n"), 0o644); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}

	got, err := findProjectConfigYamlWithFinder(func() string { return beadsDir })
	if err != nil {
		t.Fatalf("findProjectConfigYamlWithFinder() error = %v", err)
	}
	if got != configPath {
		t.Fatalf("findProjectConfigYamlWithFinder() = %q, want %q", got, configPath)
	}
}

func TestFindProjectConfigYamlWithFinder_NoFinderNoConfig(t *testing.T) {
	restore := envSnapshot(t)
	defer restore()

	previousV := v
	v = nil
	defer func() {
		v = previousV
	}()

	got, err := findProjectConfigYamlWithFinder(nil)
	if err == nil {
		t.Fatal("expected missing config error")
	}
	if got != "" {
		t.Fatalf("findProjectConfigYamlWithFinder() = %q, want empty path on error", got)
	}
	if !strings.Contains(err.Error(), "no .beads/config.yaml found") {
		t.Fatalf("expected generic missing config error, got: %v", err)
	}
}

func TestProjectConfigPathFromLoadedState(t *testing.T) {
	previousV := v
	defer func() {
		v = previousV
	}()

	t.Run("rejects nil loaded state", func(t *testing.T) {
		v = nil
		if got := projectConfigPathFromLoadedState(); got != "" {
			t.Fatalf("projectConfigPathFromLoadedState() = %q, want empty for nil state", got)
		}
	})

	t.Run("rejects non config yaml", func(t *testing.T) {
		v = viper.New()
		v.SetConfigFile(filepath.Join(t.TempDir(), ".beads", "config.local.yaml"))
		if got := projectConfigPathFromLoadedState(); got != "" {
			t.Fatalf("projectConfigPathFromLoadedState() = %q, want empty for config.local.yaml", got)
		}
	})

	t.Run("rejects config outside beads dir", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(configPath, []byte("json: true\n"), 0o644); err != nil {
			t.Fatalf("failed to write config.yaml: %v", err)
		}

		v = viper.New()
		v.SetConfigFile(configPath)

		if got := projectConfigPathFromLoadedState(); got != "" {
			t.Fatalf("projectConfigPathFromLoadedState() = %q, want empty for non-.beads config", got)
		}
	})

	t.Run("rejects missing file", func(t *testing.T) {
		v = viper.New()
		v.SetConfigFile(filepath.Join(t.TempDir(), ".beads", "config.yaml"))
		if got := projectConfigPathFromLoadedState(); got != "" {
			t.Fatalf("projectConfigPathFromLoadedState() = %q, want empty for missing config", got)
		}
	})

	t.Run("accepts valid config yaml", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.MkdirAll(beadsDir, 0o755); err != nil {
			t.Fatalf("failed to create beads dir: %v", err)
		}
		configPath := filepath.Join(beadsDir, "config.yaml")
		if err := os.WriteFile(configPath, []byte("json: true\n"), 0o644); err != nil {
			t.Fatalf("failed to write config.yaml: %v", err)
		}

		v = viper.New()
		v.SetConfigFile(configPath)

		if got := projectConfigPathFromLoadedState(); got != configPath {
			t.Fatalf("projectConfigPathFromLoadedState() = %q, want %q", got, configPath)
		}
	})
}

func TestFindProjectBeadsDir_NonGitTreeWithoutConfig(t *testing.T) {
	restore := envSnapshot(t)
	defer restore()

	t.Chdir(t.TempDir())

	if got := findProjectBeadsDir(); got != "" {
		t.Fatalf("findProjectBeadsDir() = %q, want empty", got)
	}
}

// TestValidateYamlConfigValue_HierarchyMaxDepth tests validation of hierarchy.max-depth (GH#995)
func TestValidateYamlConfigValue_HierarchyMaxDepth(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		expectErr bool
		errMsg    string
	}{
		{"valid positive integer", "5", false, ""},
		{"valid minimum value", "1", false, ""},
		{"valid large value", "100", false, ""},
		{"invalid zero", "0", true, "hierarchy.max-depth must be at least 1, got 0"},
		{"invalid negative", "-1", true, "hierarchy.max-depth must be at least 1, got -1"},
		{"invalid non-integer", "abc", true, "hierarchy.max-depth must be a positive integer, got \"abc\""},
		{"invalid float", "3.5", true, "hierarchy.max-depth must be a positive integer, got \"3.5\""},
		{"invalid empty", "", true, "hierarchy.max-depth must be a positive integer, got \"\""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateYamlConfigValue("hierarchy.max-depth", tt.value)
			if tt.expectErr {
				if err == nil {
					t.Errorf("expected error for value %q, got nil", tt.value)
				} else if err.Error() != tt.errMsg {
					t.Errorf("expected error %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error for value %q: %v", tt.value, err)
				}
			}
		})
	}
}

// TestValidateYamlConfigValue_OtherKeys tests that other keys are not validated
func TestValidateYamlConfigValue_OtherKeys(t *testing.T) {
	// Other keys should pass validation regardless of value
	err := validateYamlConfigValue("no-db", "invalid")
	if err != nil {
		t.Errorf("unexpected error for no-db: %v", err)
	}

	err = validateYamlConfigValue("routing.mode", "anything")
	if err != nil {
		t.Errorf("unexpected error for routing.mode: %v", err)
	}
}

func TestValidateYamlConfigValue_SharedServer(t *testing.T) {
	if err := validateYamlConfigValue("dolt.shared-server", "true"); err != nil {
		t.Errorf("expected 'true' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.shared-server", "false"); err != nil {
		t.Errorf("expected 'false' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.shared-server", "TRUE"); err != nil {
		t.Errorf("expected 'TRUE' to be valid (case-insensitive): %v", err)
	}
	if err := validateYamlConfigValue("dolt.shared-server", "maybe"); err == nil {
		t.Error("expected 'maybe' to be invalid")
	}
	if err := validateYamlConfigValue("dolt.shared-server", "1"); err == nil {
		t.Error("expected '1' to be invalid (not a boolean string)")
	}
}

func TestValidateYamlConfigValue_DoltRemotesAPIPort(t *testing.T) {
	for _, value := range []string{"0", "1", "65535"} {
		if err := validateYamlConfigValue("dolt.remotesapi-port", value); err != nil {
			t.Errorf("expected %q to be valid: %v", value, err)
		}
	}
	for _, value := range []string{"-1", "banana", "65536"} {
		if err := validateYamlConfigValue("dolt.remotesapi-port", value); err == nil {
			t.Errorf("expected %q to be invalid", value)
		}
	}
}

func TestValidateYamlConfigValue_DoltDebug(t *testing.T) {
	if err := validateYamlConfigValue("dolt.debug", "true"); err != nil {
		t.Errorf("expected 'true' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.debug", "false"); err != nil {
		t.Errorf("expected 'false' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.debug", "TRUE"); err != nil {
		t.Errorf("expected 'TRUE' to be valid (case-insensitive): %v", err)
	}
	if err := validateYamlConfigValue("dolt.debug", "maybe"); err == nil {
		t.Error("expected 'maybe' to be invalid")
	}
	if err := validateYamlConfigValue("dolt.debug", "1"); err == nil {
		t.Error("expected '1' to be invalid (not a boolean string)")
	}
}

func TestValidateYamlConfigValue_DoltMode(t *testing.T) {
	if err := validateYamlConfigValue("dolt.mode", "server"); err != nil {
		t.Errorf("expected 'server' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.mode", "embedded"); err != nil {
		t.Errorf("expected 'embedded' to be valid: %v", err)
	}
	if err := validateYamlConfigValue("dolt.mode", "SERVER"); err != nil {
		t.Errorf("expected 'SERVER' to be valid (case-insensitive): %v", err)
	}
	if err := validateYamlConfigValue("dolt.mode", "Embedded"); err != nil {
		t.Errorf("expected 'Embedded' to be valid (case-insensitive): %v", err)
	}
	if err := validateYamlConfigValue("dolt.mode", "invalid"); err == nil {
		t.Error("expected 'invalid' to be invalid")
	}
	if err := validateYamlConfigValue("dolt.mode", ""); err == nil {
		t.Error("expected empty string to be invalid")
	}
	if err := validateYamlConfigValue("dolt.mode", "1"); err == nil {
		t.Error("expected '1' to be invalid")
	}
	if err := validateYamlConfigValue("dolt.mode", "local"); err == nil {
		t.Error("expected 'local' to be invalid")
	}
	if err := validateYamlConfigValue("dolt.mode", "remote"); err == nil {
		t.Error("expected 'remote' to be invalid")
	}
}

// TestValidateYamlConfigValue_PrimeMaxMemories tests validation of prime.max-memories
func TestValidateYamlConfigValue_PrimeMaxMemories(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		expectErr bool
		errMsg    string
	}{
		{"valid zero (unlimited)", "0", false, ""},
		{"valid positive", "10", false, ""},
		{"valid large value", "1000", false, ""},
		{"invalid negative", "-1", true, "prime.max-memories must be a non-negative integer (0 = unlimited), got \"-1\""},
		{"invalid non-integer", "abc", true, "prime.max-memories must be a non-negative integer (0 = unlimited), got \"abc\""},
		{"invalid float", "3.5", true, "prime.max-memories must be a non-negative integer (0 = unlimited), got \"3.5\""},
		{"invalid empty", "", true, "prime.max-memories must be a non-negative integer (0 = unlimited), got \"\""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateYamlConfigValue("prime.max-memories", tt.value)
			if tt.expectErr {
				if err == nil {
					t.Errorf("expected error for value %q, got nil", tt.value)
				} else if err.Error() != tt.errMsg {
					t.Errorf("expected error %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error for value %q: %v", tt.value, err)
				}
			}
		})
	}
}

// TestValidateYamlConfigValue_PrimeDisabled: prime.disabled takes exactly the
// strings viper's GetBool reads, so `bd config set` cannot store a value that
// bd prime would silently read as false.
func TestValidateYamlConfigValue_PrimeDisabled(t *testing.T) {
	if !IsYamlOnlyKey("prime.disabled") {
		t.Fatal("prime.disabled must be yaml-only: bd prime reads it through viper before any store is open")
	}
	for _, value := range []string{"true", "false", "TRUE", "False", "1", "0", "t", "f"} {
		if err := validateYamlConfigValue("prime.disabled", value); err != nil {
			t.Errorf("value %q: unexpected error %v", value, err)
		}
	}
	for _, value := range []string{"", "yes", "off", "tRuE", "2"} {
		err := validateYamlConfigValue("prime.disabled", value)
		want := fmt.Sprintf("prime.disabled must be true or false, got %q", value)
		if err == nil || err.Error() != want {
			t.Errorf("value %q: got error %v, want %q", value, err, want)
		}
	}
}

// TestValidateYamlConfigValue_PrimeMaxMemoryChars tests validation of prime.max-memory-chars
func TestValidateYamlConfigValue_PrimeMaxMemoryChars(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		expectErr bool
		errMsg    string
	}{
		{"valid zero (unlimited)", "0", false, ""},
		{"valid positive", "25000", false, ""},
		{"valid large value", "1000000", false, ""},
		{"invalid negative", "-1", true, "prime.max-memory-chars must be a non-negative integer (0 = unlimited), got \"-1\""},
		{"invalid non-integer", "abc", true, "prime.max-memory-chars must be a non-negative integer (0 = unlimited), got \"abc\""},
		{"invalid float", "3.5", true, "prime.max-memory-chars must be a non-negative integer (0 = unlimited), got \"3.5\""},
		{"invalid empty", "", true, "prime.max-memory-chars must be a non-negative integer (0 = unlimited), got \"\""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateYamlConfigValue("prime.max-memory-chars", tt.value)
			if tt.expectErr {
				if err == nil {
					t.Errorf("expected error for value %q, got nil", tt.value)
				} else if err.Error() != tt.errMsg {
					t.Errorf("expected error %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error for value %q: %v", tt.value, err)
				}
			}
		})
	}
}

// TestValidateYamlConfigValue_MemoriesBudgetChars tests validation of
// memories.budget-chars, the opt-in `bd remember` corpus ceiling. A negative
// value is rejected at SET time rather than silently clamped at read time, so
// an operator who types "-1" hears about it instead of getting a budget that
// is quietly off.
func TestValidateYamlConfigValue_MemoriesBudgetChars(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		expectErr bool
		errMsg    string
	}{
		{"valid zero (off)", "0", false, ""},
		{"valid positive", "250000", false, ""},
		{"invalid negative", "-1", true, "memories.budget-chars must be a non-negative integer (0 = off), got \"-1\""},
		{"invalid non-integer", "abc", true, "memories.budget-chars must be a non-negative integer (0 = off), got \"abc\""},
		{"invalid float", "3.5", true, "memories.budget-chars must be a non-negative integer (0 = off), got \"3.5\""},
		{"invalid empty", "", true, "memories.budget-chars must be a non-negative integer (0 = off), got \"\""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateYamlConfigValue("memories.budget-chars", tt.value)
			if tt.expectErr {
				if err == nil {
					t.Errorf("expected error for value %q, got nil", tt.value)
				} else if err.Error() != tt.errMsg {
					t.Errorf("expected error %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error for value %q: %v", tt.value, err)
				}
			}
		})
	}
}

// TestMemoriesBudgetCharsIsYamlOnly pins the routing: the key is read through
// viper (config.GetInt), so a DB-backed write would be accepted and then never
// read by `bd remember`. YamlOnlyKeys is what keeps `bd config set` honest.
func TestMemoriesBudgetCharsIsYamlOnly(t *testing.T) {
	if !IsYamlOnlyKey("memories.budget-chars") {
		t.Error("memories.budget-chars must be yaml-only: bd remember reads it through viper")
	}
}

func TestIsSecretKey(t *testing.T) {
	tests := []struct {
		key      string
		expected bool
	}{
		{"linear.api_key", true},
		{"github.token", true},
		{"some.password", true},
		{"some.secret", true},
		{"some.api-key", true},

		// Spellings the wire redaction has to cover. GET /v0/beads/config
		// publishes a value for any key this returns false for, and bd serve's
		// bearer — optional, and shared and surface-wide where it is
		// configured — cannot withhold one value from one caller, so each of
		// these is a credential in cleartext if it regresses. "apikey" in
		// particular is the spelling the published schema promises is covered.
		{"integrations.apikey", true},
		{"github.pat", true},
		{"github.auth", true},
		{"db.pwd", true},
		{"db.passwd", true},
		{"ssh.key", true},
		{"registry.bearer", true},
		{"aws.credentials", true},
		{"tls.cert", true},
		{"signing.private_key", true},

		{"no-db", false},
		{"json", false},
		{"routing.mode", false},
		{"sync.remote", false},
		{"linear.team_id", false},

		// The near misses that make the short spellings SEGMENT matches rather
		// than substring matches. Redacting these would be a bug in the other
		// direction: every one is an ordinary key that merely starts with a
		// sensitive word.
		{"issue.path", false},
		{"export.pattern", false},
		{"commit.author", false},
		{"sort.keyword", false},
		{"build.compat", false},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := IsSecretKey(tt.key)
			if got != tt.expected {
				t.Errorf("IsSecretKey(%q) = %v, want %v", tt.key, got, tt.expected)
			}
		})
	}
}

func TestSecretKeyEnvVarHint(t *testing.T) {
	tests := []struct {
		key      string
		expected string
	}{
		{"linear.api_key", "LINEAR_API_KEY"},
		{"github.token", "GITHUB_TOKEN"},
		{"notion.token", "NOTION_TOKEN"},
		{"ai.api_key", "ANTHROPIC_API_KEY"},
		{"custom.secret-token", "BD_CUSTOM_SECRET_TOKEN"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := secretKeyEnvVarHint(tt.key)
			if got != tt.expected {
				t.Errorf("secretKeyEnvVarHint(%q) = %q, want %q", tt.key, got, tt.expected)
			}
		})
	}
}

func TestCheckSecretKeyGitSafety_RefusesGitTrackedSecret(t *testing.T) {
	tmpDir := t.TempDir()

	// Initialize a git repo
	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmpDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}

	// Create .beads/config.yaml and git-add it
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads dir: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: false\n"), 0644); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}
	gitAdd := exec.Command("git", "add", configPath)
	gitAdd.Dir = tmpDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}

	// checkSecretGitTracked should refuse a secret key
	for key, envVar := range map[string]string{
		"linear.api_key": "LINEAR_API_KEY",
		"notion.token":   "NOTION_TOKEN", // GH#6676
	} {
		err := checkSecretGitTracked(configPath, key)
		if err == nil {
			t.Fatalf("expected error for secret key %q on git-tracked config, got nil", key)
		}
		if !strings.Contains(err.Error(), "refusing to write secret key") {
			t.Fatalf("expected 'refusing to write' error for %q, got: %v", key, err)
		}
		if !strings.Contains(err.Error(), envVar) {
			t.Fatalf("expected env var hint %s in error, got: %v", envVar, err)
		}
		if !strings.Contains(err.Error(), "--force-git-tracked") {
			t.Fatalf("expected --force-git-tracked hint in error, got: %v", err)
		}
	}
}

func TestCheckSecretKeyGitSafety_AllowsDatabaseBackedSecretKey(t *testing.T) {
	tmpDir := t.TempDir()

	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmpDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads dir: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: false\n"), 0644); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}
	gitAdd := exec.Command("git", "add", configPath)
	gitAdd.Dir = tmpDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}

	// Secret-looking keys that are not YAML-backed do not write to config.yaml.
	err := checkSecretGitTracked(configPath, "custom.api_token")
	if err != nil {
		t.Fatalf("expected no error for database-backed secret key, got: %v", err)
	}
}

func TestCheckSecretKeyGitSafety_AllowsUntrackedConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// Initialize a git repo but do NOT add config.yaml
	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmpDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads dir: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: false\n"), 0644); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}

	// checkSecretGitTracked should allow untracked config
	err := checkSecretGitTracked(configPath, "linear.api_key")
	if err != nil {
		t.Fatalf("expected no error for untracked config, got: %v", err)
	}
}

func TestCheckSecretKeyGitSafety_AllowsNonSecretKeyOnTrackedConfig(t *testing.T) {
	tmpDir := t.TempDir()

	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmpDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("failed to create .beads dir: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: false\n"), 0644); err != nil {
		t.Fatalf("failed to write config.yaml: %v", err)
	}
	gitAdd := exec.Command("git", "add", configPath)
	gitAdd.Dir = tmpDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}

	// Non-secret keys should always be allowed, even on tracked files
	err := checkSecretGitTracked(configPath, "no-db")
	if err != nil {
		t.Fatalf("expected no error for non-secret key, got: %v", err)
	}
}

func TestCommentOutYamlKey(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		key      string
		expected string
	}{
		{
			name:     "comment out existing key",
			content:  "backup.enabled: false\nother: value",
			key:      "backup.enabled",
			expected: "# backup.enabled: false\nother: value",
		},
		{
			name:     "already commented - no change",
			content:  "# backup.enabled: false\nother: value",
			key:      "backup.enabled",
			expected: "# backup.enabled: false\nother: value",
		},
		{
			name:     "key not found - no change",
			content:  "other: value",
			key:      "backup.enabled",
			expected: "other: value",
		},
		{
			// The whole mapping is indented. With `other` at column 0 instead,
			// the first document would end above it, and commenting out its
			// only key would bring `other` into it, an edit commentOutYamlKey
			// refuses (TestUnsetRefusesShapesItCannotEdit).
			name:     "preserve indentation",
			content:  "  backup.enabled: true\n  other: value",
			key:      "backup.enabled",
			expected: "  # backup.enabled: true\n  other: value",
		},
		{
			// A flat key is a top-level key. A single-segment key must not
			// match the same name nested under some other section: that is a
			// different key, and the database-backed unset path would
			// otherwise comment out backup.enabled to unset `enabled`.
			name:     "single-segment key does not match a nested line",
			content:  "backup:\n  enabled: true\n",
			key:      "enabled",
			expected: "backup:\n  enabled: true\n",
		},
		{
			// Nor refuse on one: the nested `mode:` block is not this key's.
			// A dedent ends the value: `k:` has nothing beneath it, since the
			// next content line belongs to the parent's level, so it is
			// commented like any empty-valued key.
			name:     "empty nested key followed by a dedent is still commented",
			content:  "outer:\n  k:\nz: 1\n",
			key:      "outer.k",
			expected: "outer:\n  # k:\nz: 1\n",
		},
		{
			name:     "single-segment key ignores a nested block of the same name",
			content:  "dolt:\n  mode:\n    x: 1\n",
			key:      "mode",
			expected: "dolt:\n  mode:\n    x: 1\n",
		},
		{
			name:     "nested key preserves siblings and comments",
			content:  "# Backup settings\nbackup:\n  enabled: false\n  interval: 15m\n",
			key:      "backup.enabled",
			expected: "# Backup settings\nbackup:\n  # enabled: false\n  interval: 15m\n",
		},
		{
			name:     "nested key three levels deep",
			content:  "a:\n  b:\n    c: 1\n",
			key:      "a.b.c",
			expected: "a:\n  b:\n    # c: 1\n",
		},
		{
			name:     "key with an empty value and no block is still commented",
			content:  "actor:\nother: value",
			key:      "actor",
			expected: "# actor:\nother: value",
		},
		{
			name:     "key with an empty value at end of file is still commented",
			content:  "other: value\nactor:",
			key:      "actor",
			expected: "other: value\n# actor:",
		},
		{
			// A match must keep the file's trailing newline, and so must a
			// miss: UnsetYamlConfig reports a write by comparing content, so a
			// no-op that dropped the final newline would read as a change.
			name:     "flat key preserves the trailing newline",
			content:  "a: 1\n",
			key:      "a",
			expected: "# a: 1\n",
		},
		{
			name:     "no match preserves the trailing newline",
			content:  "other: value\n",
			key:      "backup.enabled",
			expected: "other: value\n",
		},
		{
			name:     "flat key without a trailing newline stays without one",
			content:  "a: 1",
			key:      "a",
			expected: "# a: 1",
		},
		{
			// bd's config loader cannot read a file that writes a section
			// twice, before the edit or after it, so the edit is not refused
			// for that: it is judged by the leaves alone.
			name:     "section written twice",
			content:  "sync:\n  remote: x\nsync:\n  branch: b\n",
			key:      "sync.remote",
			expected: "sync:\n  # remote: x\nsync:\n  branch: b\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := commentOutYamlKey(tt.content, tt.key)
			if err != nil {
				t.Fatalf("commentOutYamlKey() error = %v", err)
			}
			if got != tt.expected {
				t.Errorf("commentOutYamlKey() =\n%q\nwant:\n%q", got, tt.expected)
			}
		})
	}
}

func TestUnsetYamlConfig(t *testing.T) {
	oldBeadsDir := os.Getenv("BEADS_DIR")
	if err := os.Unsetenv("BEADS_DIR"); err != nil {
		t.Fatalf("Failed to unset BEADS_DIR: %v", err)
	}
	defer func() {
		if oldBeadsDir == "" {
			_ = os.Unsetenv("BEADS_DIR")
		} else {
			_ = os.Setenv("BEADS_DIR", oldBeadsDir)
		}
	}()

	// Create a temp directory with .beads/config.yaml
	tmpDir, err := os.MkdirTemp("", "beads-yaml-unset-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("Failed to create .beads dir: %v", err)
	}

	configPath := filepath.Join(beadsDir, "config.yaml")
	initialConfig := `# Beads Config
backup.enabled: false
other-setting: value
`
	if err := os.WriteFile(configPath, []byte(initialConfig), 0644); err != nil {
		t.Fatalf("Failed to write config.yaml: %v", err)
	}

	// Change to temp directory for the test
	oldWd, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer os.Chdir(oldWd)

	// Test UnsetYamlConfig
	changed, err := UnsetYamlConfig("backup.enabled")
	if err != nil {
		t.Fatalf("UnsetYamlConfig() error = %v", err)
	}
	if !changed {
		t.Error("UnsetYamlConfig() changed = false, want true for a key present in config.yaml")
	}

	// Read back and verify
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read config.yaml: %v", err)
	}

	contentStr := string(content)
	if !strings.Contains(contentStr, "# backup.enabled: false") {
		t.Errorf("config.yaml should contain commented-out backup.enabled, got:\n%s", contentStr)
	}
	if !strings.Contains(contentStr, "other-setting: value") {
		t.Errorf("config.yaml should preserve other settings, got:\n%s", contentStr)
	}
}

func TestFindProjectConfigYaml_UsesBEADS_DIRFirst(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "beads-yaml-beadsdir-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Runtime config pointed to by BEADS_DIR
	runtimeBeadsDir := filepath.Join(tmpDir, "runtime", ".beads")
	if err := os.MkdirAll(runtimeBeadsDir, 0755); err != nil {
		t.Fatalf("Failed to create runtime .beads dir: %v", err)
	}
	runtimeConfigPath := filepath.Join(runtimeBeadsDir, "config.yaml")
	if err := os.WriteFile(runtimeConfigPath, []byte("no-git-ops: false\n"), 0644); err != nil {
		t.Fatalf("Failed to write runtime config.yaml: %v", err)
	}

	// Also create a local .beads/config.yaml under CWD that should be ignored
	cwdRepoDir := filepath.Join(tmpDir, "cwd-repo")
	if err := os.MkdirAll(filepath.Join(cwdRepoDir, ".beads"), 0755); err != nil {
		t.Fatalf("Failed to create cwd repo .beads dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cwdRepoDir, ".beads", "config.yaml"), []byte("no-git-ops: true\n"), 0644); err != nil {
		t.Fatalf("Failed to write cwd config.yaml: %v", err)
	}

	oldWd, _ := os.Getwd()
	if err := os.Chdir(cwdRepoDir); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer os.Chdir(oldWd)

	oldBeadsDir := os.Getenv("BEADS_DIR")
	if err := os.Setenv("BEADS_DIR", runtimeBeadsDir); err != nil {
		t.Fatalf("Failed to set BEADS_DIR: %v", err)
	}
	defer func() {
		if oldBeadsDir == "" {
			_ = os.Unsetenv("BEADS_DIR")
		} else {
			_ = os.Setenv("BEADS_DIR", oldBeadsDir)
		}
	}()

	got, err := findProjectConfigYaml()
	if err != nil {
		t.Fatalf("findProjectConfigYaml() error = %v", err)
	}
	if got != runtimeConfigPath {
		t.Fatalf("findProjectConfigYaml() = %q, want %q", got, runtimeConfigPath)
	}
}

func TestSetAndUnsetYamlConfig_WithBEADS_DIR_FromOutsideRepo(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "beads-yaml-beadsdir-outside-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	runtimeBeadsDir := filepath.Join(tmpDir, "runtime", ".beads")
	if err := os.MkdirAll(runtimeBeadsDir, 0755); err != nil {
		t.Fatalf("Failed to create runtime .beads dir: %v", err)
	}
	configPath := filepath.Join(runtimeBeadsDir, "config.yaml")
	initialConfig := "no-git-ops: false\nother-setting: value\n"
	if err := os.WriteFile(configPath, []byte(initialConfig), 0644); err != nil {
		t.Fatalf("Failed to write runtime config.yaml: %v", err)
	}

	// CWD intentionally has no .beads/config.yaml
	outsideDir := filepath.Join(tmpDir, "outside")
	if err := os.MkdirAll(outsideDir, 0755); err != nil {
		t.Fatalf("Failed to create outside dir: %v", err)
	}

	oldWd, _ := os.Getwd()
	if err := os.Chdir(outsideDir); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer os.Chdir(oldWd)

	oldBeadsDir := os.Getenv("BEADS_DIR")
	if err := os.Setenv("BEADS_DIR", runtimeBeadsDir); err != nil {
		t.Fatalf("Failed to set BEADS_DIR: %v", err)
	}
	defer func() {
		if oldBeadsDir == "" {
			_ = os.Unsetenv("BEADS_DIR")
		} else {
			_ = os.Setenv("BEADS_DIR", oldBeadsDir)
		}
	}()

	if err := SetYamlConfig("no-git-ops", "true"); err != nil {
		t.Fatalf("SetYamlConfig() error = %v", err)
	}

	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read runtime config.yaml: %v", err)
	}
	contentStr := string(content)
	if !strings.Contains(contentStr, "no-git-ops: true") {
		t.Fatalf("expected runtime config to contain no-git-ops: true, got:\n%s", contentStr)
	}

	changed, err := UnsetYamlConfig("no-git-ops")
	if err != nil {
		t.Fatalf("UnsetYamlConfig() error = %v", err)
	}
	if !changed {
		t.Error("UnsetYamlConfig() changed = false, want true for a key present in config.yaml")
	}
	content, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read runtime config.yaml after unset: %v", err)
	}
	contentStr = string(content)
	if !strings.Contains(contentStr, "# no-git-ops: true") {
		t.Fatalf("expected runtime config to comment out no-git-ops, got:\n%s", contentStr)
	}
	if !strings.Contains(contentStr, "other-setting: value") {
		t.Fatalf("expected runtime config to preserve other settings, got:\n%s", contentStr)
	}
}

// TestMetricsConsentResolvesUserGlobalOnly is the regression guard for the
// metrics opt-out authority blocker on PR #4419: a user who runs `bd metrics
// off` (or pins their own endpoint) in the user-global config must not have
// that choice re-enabled or redirected by a repository's project/BEADS_DIR
// config, which has the highest viper precedence in the merged config.
func TestMetricsConsentResolvesUserGlobalOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	const userEndpoint = "https://user-global.example/collect"
	const projectEndpoint = "https://project-override.example/collect"

	// User opted out globally and pinned their own endpoint.
	userCfgDir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}
	userCfg := "metrics:\n  disabled: true\n  endpoint: " + userEndpoint + "\n"
	if err := os.WriteFile(filepath.Join(userCfgDir, "config.yaml"), []byte(userCfg), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	// A repository tries to re-enable metrics and redirect the endpoint through
	// the highest-precedence BEADS_DIR config.
	projectBeadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(projectBeadsDir, 0o755); err != nil {
		t.Fatalf("mkdir project .beads: %v", err)
	}
	projectCfg := "metrics.disabled: false\nmetrics.endpoint: " + projectEndpoint + "\n"
	if err := os.WriteFile(filepath.Join(projectBeadsDir, "config.yaml"), []byte(projectCfg), 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	t.Setenv("BEADS_DIR", projectBeadsDir)

	ResetForTesting()
	t.Cleanup(ResetForTesting)
	if err := Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// Precondition: the project override really is live in the merged config, so
	// the assertions below prove the consent readers bypass it rather than just
	// agreeing with an absent override.
	if GetBool("metrics.disabled") {
		t.Fatalf("precondition: merged metrics.disabled should be false (project override), got true")
	}
	if got := GetString("metrics.endpoint"); got != projectEndpoint {
		t.Fatalf("precondition: merged metrics.endpoint = %q, want project override %q", got, projectEndpoint)
	}

	// Contract: consent + endpoint honor the user-global config only.
	if !MetricsDisabledByUserConfig() {
		t.Errorf("MetricsDisabledByUserConfig() = false; project config must not re-enable a user who opted out")
	}
	if got := UserMetricsEndpoint(); got != userEndpoint {
		t.Errorf("UserMetricsEndpoint() = %q, want %q; project config must not redirect the endpoint", got, userEndpoint)
	}
}

// TestGetUserYamlConfigIgnoresProjectOverride is the regression guard for the
// `bd config get metrics.*` / effective-config-display finding on PR #4419: a
// read of a user-global key must report the user-global value that actually
// governs runtime metrics behavior, not the merged value a repository's
// project/BEADS_DIR config (highest viper precedence) can shadow.
// GetUserYamlConfig backs the config get / config show user-global path.
func TestGetUserYamlConfigIgnoresProjectOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	const userEndpoint = "https://user-global.example/collect"
	const projectEndpoint = "https://project-override.example/collect"

	userCfgDir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}
	userCfg := "metrics:\n  disabled: true\n  endpoint: " + userEndpoint + "\n"
	if err := os.WriteFile(filepath.Join(userCfgDir, "config.yaml"), []byte(userCfg), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	// A repository tries to flip metrics and redirect the endpoint through the
	// highest-precedence BEADS_DIR config.
	projectBeadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(projectBeadsDir, 0o755); err != nil {
		t.Fatalf("mkdir project .beads: %v", err)
	}
	projectCfg := "metrics.disabled: false\nmetrics.endpoint: " + projectEndpoint + "\n"
	if err := os.WriteFile(filepath.Join(projectBeadsDir, "config.yaml"), []byte(projectCfg), 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	t.Setenv("BEADS_DIR", projectBeadsDir)

	ResetForTesting()
	t.Cleanup(ResetForTesting)
	if err := Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// Precondition: the project override is live in the merged config, so the
	// assertions below prove GetUserYamlConfig bypasses it rather than just
	// agreeing with an absent override.
	if GetBool("metrics.disabled") {
		t.Fatalf("precondition: merged metrics.disabled should be false (project override), got true")
	}

	// Contract: a user-global key read reports the user-global value, matching
	// what `bd metrics` actually honors — not the project override.
	if got := GetUserYamlConfig("metrics.disabled"); got != "true" {
		t.Errorf("GetUserYamlConfig(metrics.disabled) = %q, want %q; project config must not shadow the user-global value", got, "true")
	}
	if got := GetUserYamlConfig("metrics.endpoint"); got != userEndpoint {
		t.Errorf("GetUserYamlConfig(metrics.endpoint) = %q, want %q; project config must not shadow the user-global value", got, userEndpoint)
	}
	// An unset user-global key reads as empty, never the project value.
	if got := GetUserYamlConfig("metrics.notice_shown"); got != "" {
		t.Errorf("GetUserYamlConfig(metrics.notice_shown) = %q, want empty (unset in user-global)", got)
	}
}

// TestMetricsNoticeShownResolvesUserGlobalOnly guards the first-run disclosure
// finding on PR #4419: metrics.notice_shown must be resolved from the user-global
// config only, so a repository cannot set it true to suppress the one-time
// disclosure for a user who has never seen it, and a repository setting it false
// cannot force the notice to re-appear once the user has dismissed it globally.
func TestMetricsNoticeShownResolvesUserGlobalOnly(t *testing.T) {
	writeUserNotice := func(t *testing.T, home string, body string) {
		t.Helper()
		userCfgDir := filepath.Join(home, ".config", "bd")
		if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
			t.Fatalf("mkdir user config dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(userCfgDir, "config.yaml"), []byte(body), 0o600); err != nil {
			t.Fatalf("write user config: %v", err)
		}
	}
	writeProjectNotice := func(t *testing.T, value string) {
		t.Helper()
		projectBeadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.MkdirAll(projectBeadsDir, 0o755); err != nil {
			t.Fatalf("mkdir project .beads: %v", err)
		}
		if err := os.WriteFile(filepath.Join(projectBeadsDir, "config.yaml"),
			[]byte("metrics.notice_shown: "+value+"\n"), 0o644); err != nil {
			t.Fatalf("write project config: %v", err)
		}
		t.Setenv("BEADS_DIR", projectBeadsDir)
	}

	t.Run("project true cannot suppress an unseen notice", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		// User-global has no notice marker; the repository tries to claim it was
		// already shown via the highest-precedence project config.
		writeProjectNotice(t, "true")

		ResetForTesting()
		t.Cleanup(ResetForTesting)
		if err := Initialize(); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if !GetBool("metrics.notice_shown") {
			t.Fatalf("precondition: merged metrics.notice_shown should be true (project override)")
		}
		if MetricsNoticeShownByUserConfig() {
			t.Errorf("MetricsNoticeShownByUserConfig() = true; a project must not suppress an unseen disclosure")
		}
	})

	t.Run("user-global true is authoritative over project false", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		writeUserNotice(t, home, "metrics:\n  notice_shown: true\n")
		writeProjectNotice(t, "false")

		ResetForTesting()
		t.Cleanup(ResetForTesting)
		if err := Initialize(); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if GetBool("metrics.notice_shown") {
			t.Fatalf("precondition: merged metrics.notice_shown should be false (project override)")
		}
		if !MetricsNoticeShownByUserConfig() {
			t.Errorf("MetricsNoticeShownByUserConfig() = false; user-global true must win over project false")
		}
	})
}

// TestCheckSecretKeyGitSafety_RoutedCheckout covers the call site's two
// environment shapes. The guard is fail-open — a probe that cannot answer reads
// as "not tracked" reads as "allow the secret write" — so each shape has to be
// pinned separately: neither probe alone answers both, and the existing tests
// above are all in-tree-repo, which is the one shape that never needed either.
func TestCheckSecretKeyGitSafety_RoutedCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("routed checkout fixture requires Git")
	}
	for _, entry := range os.Environ() {
		key := gitenv.EntryKey(entry)
		if gitenv.IsRoutingKeyForOS(key, runtime.GOOS) {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	runGit := func(t *testing.T, dir string, env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %v: %v: %s", args, err, out)
		}
	}
	writeConfig := func(t *testing.T, workTree string) string {
		t.Helper()
		beadsDir := filepath.Join(workTree, ".beads")
		if err := os.MkdirAll(beadsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(beadsDir, "config.yaml")
		if err := os.WriteFile(configPath, []byte("json: false\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return configPath
	}

	// The routed layout the scrub-only probe cannot see: the repository lives
	// outside the work tree and is reachable only through GIT_DIR/GIT_WORK_TREE,
	// so there is no in-tree .git for a scrubbed probe to discover from.
	t.Run("legitimate routing refuses a tracked config", func(t *testing.T) {
		root := t.TempDir()
		gitDir, workTree := filepath.Join(root, "repo.git"), filepath.Join(root, "work")
		if err := os.MkdirAll(workTree, 0o755); err != nil {
			t.Fatal(err)
		}
		clean := gitenv.ScrubRoutingAndSuppression(os.Environ())
		runGit(t, root, clean, "init", "--quiet", "--bare", gitDir)
		configPath := writeConfig(t, workTree)
		routed := append(clean, "GIT_DIR="+gitDir, "GIT_WORK_TREE="+workTree)
		runGit(t, workTree, routed, "add", "--", ".beads/config.yaml")

		t.Setenv("GIT_DIR", gitDir)
		t.Setenv("GIT_WORK_TREE", workTree)
		err := checkSecretGitTracked(configPath, "linear.api_key")
		if err == nil {
			t.Fatal("secret write allowed into a tracked config: the guard lost its only view of the repository")
		}
		if !strings.Contains(err.Error(), "refusing to write secret key") {
			t.Fatalf("expected a refusal, got: %v", err)
		}
	})

	// The poisoned layout the inherited probe cannot see. Pinned alongside so
	// the fallback above cannot be widened into a way around the scrub.
	t.Run("poisoned routing still refuses a tracked config", func(t *testing.T) {
		root, decoy := t.TempDir(), t.TempDir()
		clean := gitenv.ScrubRoutingAndSuppression(os.Environ())
		runGit(t, root, clean, "init", "--quiet")
		runGit(t, decoy, clean, "init", "--quiet")
		configPath := writeConfig(t, root)
		runGit(t, root, clean, "add", "--", ".beads/config.yaml")

		t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
		t.Setenv("GIT_WORK_TREE", decoy)
		err := checkSecretGitTracked(configPath, "linear.api_key")
		if err == nil {
			t.Fatal("secret write allowed into a tracked config: an inherited GIT_DIR hid the file behind a decoy repository")
		}
		if !strings.Contains(err.Error(), "refusing to write secret key") {
			t.Fatalf("expected a refusal, got: %v", err)
		}
	})
}

func TestDoltRemotesAPIPortIsUserGlobal(t *testing.T) {
	if !IsUserGlobalKey("dolt.remotesapi-port") {
		t.Fatal("dolt.remotesapi-port must be machine-global; a project config cannot vary one shared server")
	}
}

// TestCheckSecretGitTracked_QuotesThePathInTheRemedy pins the
// remedy-printing invariant at the git-tracked secret refusal: its git rm and
// echo commands take the config path, and the .gitignore beside it, as one
// shell word each (quoted when the workspace path holds a space).
func TestCheckSecretGitTracked_QuotesThePathInTheRemedy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the want spells the POSIX quoting")
	}
	tmpDir := filepath.Join(t.TempDir(), "my project")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmpDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("json: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAdd := exec.Command("git", "add", configPath)
	gitAdd.Dir = tmpDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}
	err := checkSecretGitTracked(configPath, "linear.api_key")
	if err == nil {
		t.Fatal("expected the git-tracked secret refusal")
	}
	for _, want := range []string{
		"git rm --cached '" + configPath + "'\n",
		`echo "config.yaml" >> '` + filepath.Join(beadsDir, ".gitignore") + "'\n",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %q, want it to hold %q", err.Error(), want)
		}
	}
}

// writeManageConfig writes a .beads directory holding config.yaml content and
// returns its path.
func writeManageConfig(t *testing.T, content string) string {
	t.Helper()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if content != "" {
		if err := os.WriteFile(filepath.Join(beadsDir, ProjectConfigFileName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return beadsDir
}

// clearManageEnv unsets the manage keys' environment overrides for one test.
func clearManageEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"BD_HOOKS_MANAGE", "BD_GITIGNORE_MANAGE"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
}

func TestManageKeysReadFromTheNamedWorkspace(t *testing.T) {
	clearManageEnv(t)

	unset := writeManageConfig(t, "issue-prefix: demo\n")
	if !HooksManaged(unset) || !GitignoreManaged(unset) {
		t.Fatalf("unset keys must default to managed: hooks=%v gitignore=%v", HooksManaged(unset), GitignoreManaged(unset))
	}
	noFile := writeManageConfig(t, "")
	if !HooksManaged(noFile) || !GitignoreManaged(noFile) {
		t.Fatal("a workspace with no config.yaml must default to managed")
	}

	nested := writeManageConfig(t, "hooks:\n  manage: false\n")
	if HooksManaged(nested) {
		t.Error("nested hooks.manage: false must read as not managed")
	}
	if !GitignoreManaged(nested) {
		t.Error("hooks.manage must not change gitignore.manage")
	}

	flat := writeManageConfig(t, "gitignore.manage: false\n")
	if GitignoreManaged(flat) {
		t.Error("flat gitignore.manage: false must read as not managed")
	}
	if !HooksManaged(flat) {
		t.Error("gitignore.manage must not change hooks.manage")
	}

	garbage := writeManageConfig(t, "hooks:\n  manage: nope\n")
	if !HooksManaged(garbage) {
		t.Error("a value ParseBool refuses must read as the default (managed)")
	}

	local := writeManageConfig(t, "hooks:\n  manage: false\n")
	if err := os.WriteFile(filepath.Join(local, LocalConfigFileName), []byte("hooks:\n  manage: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HooksManaged(local) {
		t.Error("config.local.yaml must override config.yaml, as Initialize merges it")
	}

	t.Setenv("BD_HOOKS_MANAGE", "true")
	if !HooksManaged(nested) {
		t.Error("BD_HOOKS_MANAGE must override the workspace file")
	}
	t.Setenv("BD_GITIGNORE_MANAGE", "false")
	if GitignoreManaged(unset) {
		t.Error("BD_GITIGNORE_MANAGE=false must turn management off")
	}
}

// isolateManageUserConfig points HOME and XDG_CONFIG_HOME at fresh
// directories, so no real user config answers, and returns the user-level
// config files bd merges, lowest priority first (legacy, native, documented).
func isolateManageUserConfig(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	paths := UserConfigYamlSearchPaths()
	if len(paths) != 3 {
		t.Skipf("want distinct legacy, native and documented user config paths, got %q", paths)
	}
	return paths
}

func writeManageUserConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestManageKeysReadFromTheLoadedConfig pins the empty-beadsDir form: it
// answers from the workspace Initialize loaded, through the same files and
// layers as naming that workspace.
func TestManageKeysReadFromTheLoadedConfig(t *testing.T) {
	clearManageEnv(t)
	isolateManageUserConfig(t)
	t.Cleanup(ResetForTesting)

	ResetForTesting()
	if !HooksManaged("") || !GitignoreManaged("") {
		t.Fatal("with no configuration loaded both keys must default to managed")
	}

	unset := writeManageConfig(t, "issue-prefix: demo\n")
	off := writeManageConfig(t, "hooks:\n  manage: false\ngitignore:\n  manage: false\n")
	local := writeManageConfig(t, "hooks:\n  manage: false\n")
	if err := os.WriteFile(filepath.Join(local, LocalConfigFileName), []byte("hooks:\n  manage: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                   string
		beadsDir               string
		wantHooks, wantIgnores bool
	}{
		{"keys unset", unset, true, true},
		{"both false", off, false, false},
		{"config.local.yaml overrides", local, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := WithBeadsDir(tc.beadsDir, func() {
				if got := HooksManaged(""); got != tc.wantHooks {
					t.Errorf("HooksManaged(\"\") = %v, want %v", got, tc.wantHooks)
				}
				if got := GitignoreManaged(""); got != tc.wantIgnores {
					t.Errorf("GitignoreManaged(\"\") = %v, want %v", got, tc.wantIgnores)
				}
				if HooksManaged("") != HooksManaged(tc.beadsDir) || GitignoreManaged("") != GitignoreManaged(tc.beadsDir) {
					t.Error("the loaded workspace and the same workspace named must resolve alike")
				}
			}); err != nil {
				t.Fatalf("WithBeadsDir: %v", err)
			}
		})
	}
}

// TestManageKeysMergeUserConfigsLikeInitialize pins the user layer: an opt-out
// in a lower-priority user file holds when a higher-priority one exists but
// does not set the key, as Initialize's merge reads it, for the loaded
// workspace and for a named one alike.
func TestManageKeysMergeUserConfigsLikeInitialize(t *testing.T) {
	clearManageEnv(t)
	t.Cleanup(ResetForTesting)

	for _, lower := range []int{0, 1} {
		t.Run(fmt.Sprintf("opt-out in user file %d of 3", lower+1), func(t *testing.T) {
			paths := isolateManageUserConfig(t)
			writeManageUserConfig(t, paths[lower], "hooks:\n  manage: false\ngitignore:\n  manage: false\n")
			// The documented file, which outranks both, sets an unrelated key.
			writeManageUserConfig(t, paths[2], "actor: someone\n")

			workspace := writeManageConfig(t, "issue-prefix: demo\n")
			if HooksManaged(workspace) || GitignoreManaged(workspace) {
				t.Errorf("named workspace: a lower-priority user opt-out was dropped: hooks=%v gitignore=%v",
					HooksManaged(workspace), GitignoreManaged(workspace))
			}
			if got := ResolveManageSetting(workspace, HooksManageKey); got.Layer != ManageUser || got.Source != paths[lower] {
				t.Errorf("answered by %v %q, want the user file %q", got.Layer, got.Source, paths[lower])
			}
			if err := WithBeadsDir(workspace, func() {
				// Initialize's merged value is the oracle.
				if GetBool(HooksManageKey) || GetBool(GitignoreManageKey) {
					t.Fatal("fixture: Initialize's merge does not read the opt-out")
				}
				if HooksManaged("") || GitignoreManaged("") {
					t.Error("loaded workspace: a lower-priority user opt-out was dropped")
				}
			}); err != nil {
				t.Fatalf("WithBeadsDir: %v", err)
			}

			// The workspace's own setting still outranks the user layer.
			own := writeManageConfig(t, "hooks:\n  manage: true\n")
			if !HooksManaged(own) {
				t.Error("the workspace's hooks.manage: true must outrank a user-level false")
			}
		})
	}
}

// TestManageKeysReadAnInvalidValueAsTheDefault pins that the highest layer
// that sets a key answers even with a value strconv.ParseBool refuses, so an
// invalid value reads as the default (managed) on both forms instead of
// uncovering a lower layer's false.
func TestManageKeysReadAnInvalidValueAsTheDefault(t *testing.T) {
	clearManageEnv(t)
	paths := isolateManageUserConfig(t)
	t.Cleanup(ResetForTesting)

	off := writeManageConfig(t, "hooks:\n  manage: false\n")
	t.Setenv("BD_HOOKS_MANAGE", "no")
	if !HooksManaged(off) {
		t.Error("named workspace: BD_HOOKS_MANAGE=no must read as the default, not uncover the file's false")
	}
	if err := WithBeadsDir(off, func() {
		if !HooksManaged("") {
			t.Error("loaded workspace: BD_HOOKS_MANAGE=no must read as the default")
		}
	}); err != nil {
		t.Fatalf("WithBeadsDir: %v", err)
	}
	if got := ResolveManageSetting(off, HooksManageKey); got.Layer != ManageEnv || got.Source != "BD_HOOKS_MANAGE" || got.Value != "no" {
		t.Errorf("got %+v, want the environment layer holding %q", got, "no")
	}
	clearManageEnv(t)

	writeManageUserConfig(t, paths[2], "hooks:\n  manage: false\n")
	for _, value := range []string{"nope", "{nested: true}"} {
		garbage := writeManageConfig(t, "hooks:\n  manage: "+value+"\n")
		if !HooksManaged(garbage) {
			t.Errorf("workspace hooks.manage: %s must read as the default, not uncover the user file's false", value)
		}
	}
}

// TestResolveManageSettingNamesTheAnsweringLayer pins the layer and source
// each answer reports, which the hooks.manage refusal names.
func TestResolveManageSettingNamesTheAnsweringLayer(t *testing.T) {
	clearManageEnv(t)
	paths := isolateManageUserConfig(t)

	unset := writeManageConfig(t, "issue-prefix: demo\n")
	if got := ResolveManageSetting(unset, HooksManageKey); got != (ManageSetting{Managed: true, Layer: ManageDefault}) {
		t.Errorf("unset: got %+v, want the default", got)
	}

	tracked := writeManageConfig(t, "hooks:\n  manage: false\n")
	want := ManageSetting{Layer: ManageWorkspace, Source: filepath.Join(tracked, ProjectConfigFileName), Value: "false"}
	if got := ResolveManageSetting(tracked, HooksManageKey); got != want {
		t.Errorf("config.yaml: got %+v, want %+v", got, want)
	}

	if err := os.WriteFile(filepath.Join(unset, LocalConfigFileName), []byte("hooks:\n  manage: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want = ManageSetting{Layer: ManageWorkspaceLocal, Source: filepath.Join(unset, LocalConfigFileName), Value: "false"}
	if got := ResolveManageSetting(unset, HooksManageKey); got != want {
		t.Errorf("config.local.yaml: got %+v, want %+v", got, want)
	}

	writeManageUserConfig(t, paths[2], "gitignore:\n  manage: false\n")
	want = ManageSetting{Layer: ManageUser, Source: paths[2], Value: "false"}
	if got := ResolveManageSetting(tracked, GitignoreManageKey); got != want {
		t.Errorf("user config: got %+v, want %+v", got, want)
	}

	t.Setenv("BD_GITIGNORE_MANAGE", "0")
	want = ManageSetting{Layer: ManageEnv, Source: "BD_GITIGNORE_MANAGE", Value: "0"}
	if got := ResolveManageSetting(tracked, GitignoreManageKey); got != want {
		t.Errorf("environment: got %+v, want %+v", got, want)
	}
}

func TestManageKeysAreYamlOnlyAndValidated(t *testing.T) {
	for _, key := range []string{HooksManageKey, GitignoreManageKey} {
		if !IsYamlOnlyKey(key) {
			t.Errorf("%s must be yaml-only so bd config set writes config.yaml", key)
		}
		if err := validateYamlConfigValue(key, "false"); err != nil {
			t.Errorf("%s=false refused: %v", key, err)
		}
		if err := validateYamlConfigValue(key, "nope"); err == nil {
			t.Errorf("%s=nope accepted; it would read as the default and do nothing", key)
		}
	}

	beadsDir := writeManageConfig(t, "issue-prefix: demo\n")
	clearManageEnv(t)
	if err := SetYamlConfigInDir(beadsDir, HooksManageKey, "false"); err != nil {
		t.Fatalf("SetYamlConfigInDir: %v", err)
	}
	if HooksManaged(beadsDir) {
		data, _ := os.ReadFile(filepath.Join(beadsDir, ProjectConfigFileName))
		t.Fatalf("hooks.manage written by SetYamlConfigInDir is not read back:\n%s", data)
	}
}

// TestValidateYamlConfigValue_MemoriesDeclinePattern: bd config set refuses a
// decline pattern that does not compile, because bd remember refuses every
// write while one is stored. The empty value is the off setting.
func TestValidateYamlConfigValue_MemoriesDeclinePattern(t *testing.T) {
	for _, value := range []string{"", "TODO", `\b(MUST|NEVER)\b`, "(?i)secret"} {
		if err := validateYamlConfigValue("memories.decline-pattern", value); err != nil {
			t.Errorf("validateYamlConfigValue(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"([", "a(?=b)", "*"} {
		err := validateYamlConfigValue("memories.decline-pattern", value)
		if err == nil {
			t.Errorf("validateYamlConfigValue(%q) = nil, want a refusal", value)
			continue
		}
		if want := fmt.Sprintf("memories.decline-pattern must be a Go regular expression (RE2 syntax), got %q: ", value); !strings.HasPrefix(err.Error(), want) {
			t.Errorf("validateYamlConfigValue(%q) = %q, want the prefix %q", value, err.Error(), want)
		}
	}
	// The reason is free text.
	if err := validateYamlConfigValue("memories.decline-reason", "Any sentence at all ([."); err != nil {
		t.Errorf("memories.decline-reason must take any text, got %v", err)
	}
}

// TestMemoriesDeclineKeysAreYamlOnly: both settings are read through viper,
// so a value stored in the database would be set and never read.
func TestMemoriesDeclineKeysAreYamlOnly(t *testing.T) {
	for _, key := range []string{"memories.decline-pattern", "memories.decline-reason"} {
		if !IsYamlOnlyKey(key) {
			t.Errorf("%s must be yaml-only: bd remember reads it through viper", key)
		}
	}
}

// TestSetYamlConfigInDir_DeclineKeysReadBackAsWritten: the decline pattern and
// reason are text, so every writer path stores them as YAML strings. Written
// plain, viper reads TRUE back as the bool true and 007 as the int 7, and bd
// remember would enforce a pattern nobody set. The starting documents reach
// each path: a comment-only file (the key is appended as text), an existing
// section (a node is added), the key already set (its node is replaced), and
// the flat dotted spelling some files carry (its line is rewritten). A numeric
// key on the same writer keeps its plain spelling.
func TestSetYamlConfigInDir_DeclineKeysReadBackAsWritten(t *testing.T) {
	starts := map[string]string{
		"comment_only":     "# workspace configuration\n",
		"existing_section": "memories:\n  budget-chars: 100\n",
		"already_set":      "memories:\n  decline-pattern: old\n  decline-reason: old\n",
		"flat_dotted_key":  "memories.decline-pattern: old\nmemories.decline-reason: old\n",
	}
	values := []string{
		"001", "007", "1.0", "1e3", "0x1F", ".inf", "TRUE", "False", "null", "~", "",
		`\b(MUST|NEVER)\b`, "Say it as a plain imperative: why, then what.",
	}
	for name, start := range starts {
		for _, key := range []string{"memories.decline-pattern", "memories.decline-reason"} {
			for _, value := range values {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.yaml")
				if err := os.WriteFile(path, []byte(start), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := SetYamlConfigInDir(dir, key, value); err != nil {
					t.Fatalf("%s: SetYamlConfigInDir(%s, %q): %v", name, key, value, err)
				}
				reader := viper.New()
				reader.SetConfigFile(path)
				if err := reader.ReadInConfig(); err != nil {
					data, _ := os.ReadFile(path)
					t.Fatalf("%s: %s=%q left a file viper cannot read: %v\n%s", name, key, value, err, data)
				}
				if got := reader.GetString(key); got != value {
					data, _ := os.ReadFile(path)
					t.Errorf("%s: %s=%q reads back as %q\n%s", name, key, value, got, data)
				}
			}
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(starts["comment_only"]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetYamlConfigInDir(dir, "memories.budget-chars", "250"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "budget-chars: 250\n") {
		t.Errorf("memories.budget-chars must keep its plain spelling, got:\n%s", data)
	}
}
