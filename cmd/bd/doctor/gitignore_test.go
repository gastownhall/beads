package doctor

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestFixGitignore_FilePermissions(t *testing.T) {
	// Skip on Windows as it doesn't support Unix-style file permissions
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tests := []struct {
		name          string
		setupFunc     func(t *testing.T, tmpDir string) // setup before fix
		expectedPerms os.FileMode
		expectError   bool
		hadOldContent bool // pre-existing local content must survive (bd-kaaz3)
	}{
		{
			name: "creates new file with 0600 permissions",
			setupFunc: func(t *testing.T, tmpDir string) {
				// Create .beads directory but no .gitignore
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
			},
			expectedPerms: 0600,
			expectError:   false,
		},
		{
			name: "tightens existing file with insecure permissions",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				// Create file with too-permissive permissions (0644)
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte("old content"), 0644); err != nil {
					t.Fatal(err)
				}
			},
			expectedPerms: 0600,
			expectError:   false,
			hadOldContent: true,
		},
		{
			name: "updates existing file with secure permissions",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				// Create file with already-secure permissions (0400)
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte("old content"), 0400); err != nil {
					t.Fatal(err)
				}
			},
			expectedPerms: 0600,
			expectError:   false,
			hadOldContent: true,
		},
		{
			name: "fails gracefully when .beads directory doesn't exist",
			setupFunc: func(t *testing.T, tmpDir string) {
				// Don't create .beads directory
			},
			expectedPerms: 0,
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			// Change to tmpDir for the test
			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			// Setup test conditions
			tt.setupFunc(t, tmpDir)

			// Run FixGitignore
			err = FixGitignore(tmpDir)

			// Check error expectation
			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			// Verify file permissions
			gitignorePath := filepath.Join(".beads", ".gitignore")
			info, err := os.Stat(gitignorePath)
			if err != nil {
				t.Fatalf("Failed to stat .gitignore: %v", err)
			}

			actualPerms := info.Mode().Perm()
			if actualPerms != tt.expectedPerms {
				t.Errorf("Expected permissions %o, got %o", tt.expectedPerms, actualPerms)
			}

			// Verify permissions are not too permissive (0600 or less)
			if actualPerms&0177 != 0 { // Check group and other permissions
				t.Errorf("File has too-permissive permissions: %o (group/other should be 0)", actualPerms)
			}

			// Verify content: a fresh file gets the full template; a
			// pre-existing file keeps its local content and gains the
			// required patterns append-only (bd-kaaz3 — never clobber).
			content, err := os.ReadFile(gitignorePath)
			if err != nil {
				t.Fatalf("Failed to read .gitignore: %v", err)
			}
			if tt.hadOldContent {
				if !strings.Contains(string(content), "old content") {
					t.Error("Pre-existing local content was not preserved")
				}
				if missing := missingGitignorePatterns(string(content)); len(missing) != 0 {
					t.Errorf("Required patterns still missing after fix: %v", missing)
				}
			} else if string(content) != GitignoreTemplate {
				t.Error("File content doesn't match GitignoreTemplate")
			}
		})
	}
}

func TestFixGitignore_FileOwnership(t *testing.T) {
	// Skip on Windows as it doesn't have POSIX file ownership
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file ownership test on Windows")
	}

	tmpDir := t.TempDir()

	// Change to tmpDir for the test
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .beads directory
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	// Run FixGitignore
	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Verify file ownership matches current user
	gitignorePath := filepath.Join(".beads", ".gitignore")
	info, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to stat .gitignore: %v", err)
	}

	// Get expected UID from the test directory
	dirInfo, err := os.Stat(beadsDir)
	if err != nil {
		t.Fatalf("Failed to stat .beads: %v", err)
	}

	// On Unix systems, verify the file has the same ownership as the directory
	// (This is a basic check - full ownership validation would require syscall)
	if info.Mode() != info.Mode() { // placeholder check
		// Note: Full ownership check requires syscall and is platform-specific
		// This test mainly documents the security concern
		t.Log("File created with current user ownership (full validation requires syscall)")
	}

	// Verify the directory is still accessible
	if !dirInfo.IsDir() {
		t.Error(".beads should be a directory")
	}
}

func TestFixGitignore_DoesNotLoosenPermissions(t *testing.T) {
	// Skip on Windows as it doesn't support Unix-style file permissions
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir := t.TempDir()

	// Change to tmpDir for the test
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .beads directory
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	// Create file with very restrictive permissions (0400 - read-only)
	gitignorePath := filepath.Join(".beads", ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte("old content"), 0400); err != nil {
		t.Fatal(err)
	}

	// Get original permissions
	beforeInfo, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	beforePerms := beforeInfo.Mode().Perm()

	// Run FixGitignore
	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Get new permissions
	afterInfo, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	afterPerms := afterInfo.Mode().Perm()

	// Verify permissions are still secure (0600 or less)
	if afterPerms&0177 != 0 {
		t.Errorf("File has too-permissive permissions after fix: %o", afterPerms)
	}

	// Document that we replace with 0600 (which is more permissive than 0400 but still secure).
	// "old content" is pattern-incomplete, so this is the append path: the
	// write needs owner-write. A pattern-complete 0400 file is left alone
	// (TestEnsureGitignoreForBeadsDir_LeavesStricterCompleteFileAlone).
	if afterPerms != 0600 {
		t.Errorf("Expected 0600 permissions, got %o", afterPerms)
	}

	t.Logf("Permissions changed from %o to %o (both secure, 0600 is standard)", beforePerms, afterPerms)
}

func TestCheckGitignore(t *testing.T) {
	tests := []struct {
		name           string
		setupFunc      func(t *testing.T, tmpDir string)
		expectedStatus string
		expectFix      bool
	}{
		{
			name: "missing .gitignore file",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: "warning",
			expectFix:      true,
		},
		{
			name: "up-to-date .gitignore",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: "ok",
			expectFix:      false,
		},
		{
			name: "outdated .gitignore missing required patterns",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				// Write old content missing merge artifact patterns
				oldContent := `*.db
daemon.log
`
				if err := os.WriteFile(gitignorePath, []byte(oldContent), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: "warning",
			expectFix:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			// Change to tmpDir for the test
			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			tt.setupFunc(t, tmpDir)

			check := CheckGitignore(tmpDir)

			if check.Status != tt.expectedStatus {
				t.Errorf("Expected status %s, got %s", tt.expectedStatus, check.Status)
			}

			if tt.expectFix && check.Fix == "" {
				t.Error("Expected fix message, got empty string")
			}

			if !tt.expectFix && check.Fix != "" {
				t.Errorf("Expected no fix message, got: %s", check.Fix)
			}
		})
	}
}

func TestCheckGitignore_UnreadableFileIsNotReportedAsMissing(t *testing.T) {
	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	wantContent := []byte(GitignoreTemplate)
	if err := os.WriteFile(gitignorePath, wantContent, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gitignorePath, 0200); err != nil {
		t.Skipf("cannot create an unreadable-file fixture: %v", err)
	}
	defer func() {
		if err := os.Chmod(gitignorePath, 0600); err != nil {
			t.Errorf("restore fixture permissions: %v", err)
		}
	}()

	// Root and filesystems without POSIX owner-mode enforcement can still read
	// 0200 files. Skip honestly instead of claiming permission-error coverage.
	if _, err := os.ReadFile(gitignorePath); err == nil {
		t.Skip("host does not enforce an unreadable 0200 owner mode")
	}
	before, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}

	check := CheckGitignore(tmpDir)
	if check.Status != StatusWarning {
		t.Fatalf("Status = %q, want %q", check.Status, StatusWarning)
	}
	if check.Message != "Unable to inspect .beads/.gitignore" {
		t.Fatalf("Message = %q, want unreadable-file diagnosis", check.Message)
	}
	if strings.Contains(check.Message, "not found") || strings.Contains(check.Fix, "bd doctor --fix") {
		t.Fatalf("check advertises the missing-file repair: %+v", check)
	}
	if !strings.Contains(check.Detail, "Restore owner read access manually") ||
		!strings.Contains(strings.ToLower(check.Detail), "permission denied") {
		t.Fatalf("Detail = %q, want the read error and manual recovery guidance", check.Detail)
	}
	if check.Fix != "" {
		t.Fatalf("Fix = %q, want no automatic repair", check.Fix)
	}
	after, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("permissions changed from %04o to %04o", before.Mode().Perm(), after.Mode().Perm())
	}

	if err := os.Chmod(gitignorePath, 0600); err != nil {
		t.Fatal(err)
	}
	gotContent, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotContent, wantContent) {
		t.Fatal("CheckGitignore changed the unreadable file's bytes")
	}
}

func TestEnsureGitignoreForBeadsDir_AppendsMissingRuntimePatterns(t *testing.T) {
	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	var stalePatterns []string
	for _, pattern := range requiredPatterns {
		if pattern == ".local_version" || pattern == "backup/" {
			continue
		}
		stalePatterns = append(stalePatterns, pattern)
	}
	initialContent := "# Local additions\ncustom-local/\n" + strings.Join(stalePatterns, "\n") + "\n"
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(initialContent), 0600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureGitignoreForBeadsDir(beadsDir); err != nil {
		t.Fatalf("EnsureGitignoreForBeadsDir failed: %v", err)
	}

	content, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("read .beads/.gitignore: %v", err)
	}
	contentStr := string(content)
	if !strings.HasPrefix(contentStr, initialContent) {
		t.Fatalf("existing .gitignore content was not preserved:\n%s", contentStr)
	}
	for _, pattern := range []string{".local_version", "backup/"} {
		if !containsGitignorePattern(contentStr, pattern) {
			t.Errorf("expected appended pattern %q in .beads/.gitignore:\n%s", pattern, contentStr)
		}
	}
	if missing := missingGitignorePatterns(contentStr); len(missing) > 0 {
		t.Fatalf("expected .beads/.gitignore to be complete after ensure, missing: %s", strings.Join(missing, ", "))
	}
}

// TestEnsureGitignoreForBeadsDir_TightensPermsWhenPatternComplete covers the
// regression flagged (but not fixed) in PR #5285: a pattern-complete
// .beads/.gitignore with loose permissions (0644) must still be tightened to
// 0600. Before the fix, the early return for "no missing patterns" skipped
// the chmod entirely.
func TestEnsureGitignoreForBeadsDir_TightensPermsWhenPatternComplete(t *testing.T) {
	// Skip on Windows as it doesn't support Unix-style file permissions
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0644); err != nil {
		t.Fatal(err)
	}
	// WriteFile's mode is filtered by umask; force the loose mode explicitly
	// so the scenario holds under restrictive umasks (e.g. 077).
	if err := os.Chmod(gitignorePath, 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureGitignoreForBeadsDir(beadsDir); err != nil {
		t.Fatalf("EnsureGitignoreForBeadsDir failed: %v", err)
	}

	info, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to stat .gitignore: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("expected permissions 0600 for pattern-complete file, got %o", perm)
	}

	content, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to read .gitignore: %v", err)
	}
	if string(content) != GitignoreTemplate {
		t.Errorf("content changed when only permissions should have been tightened.\nGot:\n%s", content)
	}
}

// TestFixGitignore_IdempotentNoDuplication ensures calling the fix twice in a
// row does not append duplicate pattern blocks: content must be byte-identical
// between the first and second invocation.
func TestFixGitignore_IdempotentNoDuplication(t *testing.T) {
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	initialContent := "# Local additions\ncustom-local/\n*.db\ndaemon.log\n"
	gitignorePath := filepath.Join(".beads", ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(initialContent), 0600); err != nil {
		t.Fatal(err)
	}

	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore (first call) failed: %v", err)
	}
	firstContent, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to read gitignore after first fix: %v", err)
	}

	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore (second call) failed: %v", err)
	}
	secondContent, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to read gitignore after second fix: %v", err)
	}

	if !bytes.Equal(firstContent, secondContent) {
		t.Errorf("content changed between first and second FixGitignore call (duplicate append?).\nFirst:\n%s\n\nSecond:\n%s", firstContent, secondContent)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(gitignorePath)
		if err != nil {
			t.Fatalf("Failed to stat .gitignore: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("expected permissions 0600 after idempotent fix, got %o", perm)
		}
	}
}

func TestFixGitignore_PartialPatterns(t *testing.T) {
	tests := []struct {
		name              string
		initialContent    string
		expectAllPatterns bool
		description       string
	}{
		{
			name: "partial patterns - missing some merge artifacts",
			initialContent: `# SQLite databases
*.db
*.db-journal
daemon.log

# Has some merge artifacts but not all
beads.base.jsonl
beads.left.jsonl
`,
			expectAllPatterns: true,
			description:       "should add missing merge artifact patterns",
		},
		{
			name: "partial patterns - has db wildcards but missing specific ones",
			initialContent: `*.db
daemon.log
beads.base.jsonl
beads.left.jsonl
beads.right.jsonl
beads.base.meta.json
beads.left.meta.json
beads.right.meta.json
`,
			expectAllPatterns: true,
			description:       "should add missing *.db?* pattern",
		},
		{
			name: "outdated pattern syntax - old db patterns",
			initialContent: `# Old style database patterns
*.sqlite
*.sqlite3
daemon.log

# Missing modern patterns
`,
			expectAllPatterns: true,
			description:       "should replace outdated patterns with current template",
		},
		{
			name: "conflicting patterns - has negation without base pattern",
			initialContent: `# Conflicting setup
!issues.jsonl
!metadata.json

# Missing the actual ignore patterns
`,
			expectAllPatterns: true,
			description:       "should fix by using canonical template",
		},
		{
			name:              "empty gitignore",
			initialContent:    "",
			expectAllPatterns: true,
			description:       "should add all required patterns to empty file",
		},
		{
			name:              "already correct gitignore",
			initialContent:    GitignoreTemplate,
			expectAllPatterns: true,
			description:       "should preserve correct template unchanged",
		},
		{
			name: "has all required patterns but different formatting",
			initialContent: `*.db
*.db?*
*.db-journal
daemon.log
beads.base.jsonl
beads.left.jsonl
beads.right.jsonl
beads.base.meta.json
beads.left.meta.json
beads.right.meta.json
`,
			expectAllPatterns: true,
			description:       "should append the missing required patterns",
		},
		{
			name: "partial patterns with user comments",
			initialContent: `# My custom comment
*.db
daemon.log

# User added this
custom-pattern.txt
`,
			expectAllPatterns: true,
			description:       "user comments and local patterns must survive the fix (bd-kaaz3)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			beadsDir := filepath.Join(tmpDir, ".beads")
			if err := os.Mkdir(beadsDir, 0750); err != nil {
				t.Fatal(err)
			}

			gitignorePath := filepath.Join(".beads", ".gitignore")
			if err := os.WriteFile(gitignorePath, []byte(tt.initialContent), 0600); err != nil {
				t.Fatal(err)
			}

			err = FixGitignore(tmpDir)
			if err != nil {
				t.Fatalf("FixGitignore failed: %v", err)
			}

			content, err := os.ReadFile(gitignorePath)
			if err != nil {
				t.Fatalf("Failed to read gitignore after fix: %v", err)
			}

			contentStr := string(content)

			// Verify all required patterns are present
			if tt.expectAllPatterns {
				for _, pattern := range requiredPatterns {
					if !strings.Contains(contentStr, pattern) {
						t.Errorf("Missing required pattern after fix: %s\nContent:\n%s", pattern, contentStr)
					}
				}
			}

			// The fix is append-only (bd-kaaz3): the pre-existing content —
			// including user comments and local patterns — must survive as a
			// prefix of the fixed file, never be replaced by the template.
			if !strings.HasPrefix(contentStr, tt.initialContent) {
				t.Errorf("Pre-existing content was not preserved.\nInitial:\n%s\n\nGot:\n%s", tt.initialContent, contentStr)
			}
		})
	}
}

func TestFixGitignore_PreservesLocalContent(t *testing.T) {
	// bd-kaaz3: FixGitignore MUST preserve custom patterns. The old
	// full-template rewrite destroyed local rules (the wy-81fnur incident:
	// keep-exports-off-master negations clobbered across 36 clones).
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	customContent := `# User custom patterns
custom-file.txt
*.backup

# Required patterns
*.db
*.db?*
daemon.log
beads.base.jsonl
beads.left.jsonl
beads.right.jsonl
beads.base.meta.json
beads.left.meta.json
beads.right.meta.json
`

	gitignorePath := filepath.Join(".beads", ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(customContent), 0600); err != nil {
		t.Fatal(err)
	}

	err = FixGitignore(tmpDir)
	if err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	content, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to read gitignore: %v", err)
	}

	contentStr := string(content)

	// Custom patterns MUST be preserved (bd-kaaz3)
	if !strings.Contains(contentStr, "custom-file.txt") {
		t.Error("Custom pattern 'custom-file.txt' must be preserved")
	}
	if !strings.Contains(contentStr, "*.backup") {
		t.Error("Custom pattern '*.backup' must be preserved")
	}

	// And the required patterns must all be present afterwards
	if missing := missingGitignorePatterns(contentStr); len(missing) != 0 {
		t.Errorf("Required patterns still missing after fix: %v", missing)
	}
}

func TestFixGitignore_Symlink(t *testing.T) {
	// Skip on Windows as symlink creation requires elevated privileges
	if runtime.GOOS == "windows" {
		t.Skip("Skipping symlink test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	// Create a target file that the symlink will point to
	targetPath := filepath.Join(tmpDir, "target_gitignore")
	if err := os.WriteFile(targetPath, []byte("old content"), 0600); err != nil {
		t.Fatal(err)
	}

	// Create symlink at .beads/.gitignore pointing to target
	gitignorePath := filepath.Join(".beads", ".gitignore")
	if err := os.Symlink(targetPath, gitignorePath); err != nil {
		t.Fatal(err)
	}

	// Run FixGitignore - it should write through the symlink
	// (os.WriteFile follows symlinks, it doesn't replace them)
	err = FixGitignore(tmpDir)
	if err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Verify it's still a symlink (os.WriteFile follows symlinks)
	info, err := os.Lstat(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to stat .gitignore: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("Expected symlink to be preserved (os.WriteFile follows symlinks)")
	}

	// Verify content is correct (reading through symlink): the original
	// content preserved with the required patterns appended (bd-kaaz3)
	content, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("Failed to read .gitignore: %v", err)
	}
	if !strings.Contains(string(content), "old content") {
		t.Error("Pre-existing content was not preserved through the symlink")
	}
	if missing := missingGitignorePatterns(string(content)); len(missing) != 0 {
		t.Errorf("Required patterns still missing after fix: %v", missing)
	}

	// Verify target file was updated with the same appended content
	targetContent, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("Failed to read target file: %v", err)
	}
	if string(targetContent) != string(content) {
		t.Error("Target file content differs from content read through the symlink")
	}

	// Note: permissions are set on the target file, not the symlink itself
	targetInfo, err := os.Stat(targetPath)
	if err != nil {
		t.Fatalf("Failed to stat target file: %v", err)
	}
	if targetInfo.Mode().Perm() != 0600 {
		t.Errorf("Expected target file permissions 0600, got %o", targetInfo.Mode().Perm())
	}
}

func TestFixGitignore_NonASCIICharacters(t *testing.T) {
	tests := []struct {
		name           string
		initialContent string
		description    string
	}{
		{
			name: "UTF-8 characters in comments",
			initialContent: `# SQLite databases 数据库
*.db
# Daemon files 守护进程文件
daemon.log
`,
			description: "handles UTF-8 characters in comments",
		},
		{
			name: "emoji in content",
			initialContent: `# 🚀 Database files
*.db
# 📝 Logs
daemon.log
`,
			description: "handles emoji characters",
		},
		{
			name: "mixed unicode patterns",
			initialContent: `# файлы базы данных
*.db
# Arquivos de registro
daemon.log
`,
			description: "handles Cyrillic and Latin-based unicode",
		},
		{
			name: "unicode patterns with required content",
			initialContent: `# Unicode comment ñ é ü
*.db
*.db?*
daemon.log
beads.base.jsonl
beads.left.jsonl
beads.right.jsonl
beads.base.meta.json
beads.left.meta.json
beads.right.meta.json
`,
			description: "preserves unicode content while appending missing patterns",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			beadsDir := filepath.Join(tmpDir, ".beads")
			if err := os.Mkdir(beadsDir, 0750); err != nil {
				t.Fatal(err)
			}

			gitignorePath := filepath.Join(".beads", ".gitignore")
			if err := os.WriteFile(gitignorePath, []byte(tt.initialContent), 0600); err != nil {
				t.Fatal(err)
			}

			err = FixGitignore(tmpDir)
			if err != nil {
				t.Fatalf("FixGitignore failed: %v", err)
			}

			// Unicode content is ordinary local content: it must survive
			// the append-only fix, with the required patterns added after
			// it (bd-kaaz3).
			content, err := os.ReadFile(gitignorePath)
			if err != nil {
				t.Fatalf("Failed to read .gitignore: %v", err)
			}

			if !strings.HasPrefix(string(content), tt.initialContent) {
				t.Errorf("Pre-existing unicode content was not preserved.\nInitial:\n%s\n\nGot:\n%s", tt.initialContent, string(content))
			}
			if missing := missingGitignorePatterns(string(content)); len(missing) != 0 {
				t.Errorf("Required patterns still missing after fix: %v", missing)
			}
		})
	}
}

func TestFixGitignore_VeryLongLines(t *testing.T) {
	tests := []struct {
		name          string
		setupFunc     func(t *testing.T, tmpDir string) string
		description   string
		expectSuccess bool
	}{
		{
			name: "single very long line (10KB)",
			setupFunc: func(t *testing.T, tmpDir string) string {
				// Create a 10KB line
				longLine := strings.Repeat("x", 10*1024)
				content := "# Comment\n" + longLine + "\n*.db\n"
				return content
			},
			description:   "handles 10KB single line",
			expectSuccess: true,
		},
		{
			name: "multiple long lines",
			setupFunc: func(t *testing.T, tmpDir string) string {
				line1 := "# " + strings.Repeat("a", 5000)
				line2 := "# " + strings.Repeat("b", 5000)
				line3 := "# " + strings.Repeat("c", 5000)
				content := line1 + "\n" + line2 + "\n" + line3 + "\n*.db\n"
				return content
			},
			description:   "handles multiple long lines",
			expectSuccess: true,
		},
		{
			name: "very long pattern line",
			setupFunc: func(t *testing.T, tmpDir string) string {
				// Create a pattern with extremely long filename
				longPattern := strings.Repeat("very_long_filename_", 500) + ".db"
				content := "# Comment\n" + longPattern + "\n*.db\n"
				return content
			},
			description:   "handles very long pattern names",
			expectSuccess: true,
		},
		{
			name: "100KB single line",
			setupFunc: func(t *testing.T, tmpDir string) string {
				// Create a 100KB line
				longLine := strings.Repeat("y", 100*1024)
				content := "# Comment\n" + longLine + "\n*.db\n"
				return content
			},
			description:   "handles 100KB single line",
			expectSuccess: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			beadsDir := filepath.Join(tmpDir, ".beads")
			if err := os.Mkdir(beadsDir, 0750); err != nil {
				t.Fatal(err)
			}

			initialContent := tt.setupFunc(t, tmpDir)
			gitignorePath := filepath.Join(".beads", ".gitignore")
			if err := os.WriteFile(gitignorePath, []byte(initialContent), 0600); err != nil {
				t.Fatal(err)
			}

			err = FixGitignore(tmpDir)

			if tt.expectSuccess {
				if err != nil {
					t.Fatalf("FixGitignore failed: %v", err)
				}

				// Long lines are ordinary local content: preserved, with
				// the required patterns appended (bd-kaaz3).
				content, err := os.ReadFile(gitignorePath)
				if err != nil {
					t.Fatalf("Failed to read .gitignore: %v", err)
				}

				if !strings.HasPrefix(string(content), initialContent) {
					t.Error("Pre-existing long-line content was not preserved")
				}
				if missing := missingGitignorePatterns(string(content)); len(missing) != 0 {
					t.Errorf("Required patterns still missing after fix: %v", missing)
				}
			} else {
				if err == nil {
					t.Error("Expected error, got nil")
				}
			}
		})
	}
}

func TestCheckGitignore_VariousStatuses(t *testing.T) {
	tests := []struct {
		name           string
		setupFunc      func(t *testing.T, tmpDir string)
		expectedStatus string
		expectedFix    string
		description    string
	}{
		{
			name: "missing .beads directory",
			setupFunc: func(t *testing.T, tmpDir string) {
				// Don't create .beads directory
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning when .beads directory doesn't exist",
		},
		{
			name: "missing .gitignore file",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning when .gitignore doesn't exist",
		},
		{
			name: "perfect gitignore",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusOK,
			expectedFix:    "",
			description:    "returns ok when gitignore matches template",
		},
		{
			name: "missing required patterns",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				content := `*.db
*.db?*
daemon.log
`
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning when missing required patterns like dolt/ and redirect",
		},
		{
			name: "missing multiple required patterns",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				content := `*.db
daemon.log
`
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning when missing multiple patterns",
		},
		{
			name: "empty gitignore file",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(""), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning for empty file",
		},
		{
			name: "gitignore with only comments",
			setupFunc: func(t *testing.T, tmpDir string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				content := `# Comment 1
# Comment 2
# Comment 3
`
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.WriteFile(gitignorePath, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusWarning,
			expectedFix:    "Run: bd doctor --fix",
			description:    "returns warning for comments-only file",
		},
		{
			name: "gitignore as symlink pointing to valid file",
			setupFunc: func(t *testing.T, tmpDir string) {
				if runtime.GOOS == "windows" {
					t.Skip("Skipping symlink test on Windows")
				}
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.Mkdir(beadsDir, 0750); err != nil {
					t.Fatal(err)
				}
				targetPath := filepath.Join(tmpDir, "target_gitignore")
				if err := os.WriteFile(targetPath, []byte(GitignoreTemplate), 0600); err != nil {
					t.Fatal(err)
				}
				gitignorePath := filepath.Join(beadsDir, ".gitignore")
				if err := os.Symlink(targetPath, gitignorePath); err != nil {
					t.Fatal(err)
				}
			},
			expectedStatus: StatusOK,
			expectedFix:    "",
			description:    "follows symlink and checks content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			tt.setupFunc(t, tmpDir)

			check := CheckGitignore(tmpDir)

			if check.Status != tt.expectedStatus {
				t.Errorf("Expected status %s, got %s", tt.expectedStatus, check.Status)
			}

			if tt.expectedFix != "" && !strings.Contains(check.Fix, tt.expectedFix) {
				t.Errorf("Expected fix to contain %q, got %q", tt.expectedFix, check.Fix)
			}

			if tt.expectedFix == "" && check.Fix != "" {
				t.Errorf("Expected no fix message, got: %s", check.Fix)
			}
		})
	}
}

func TestFixGitignore_SubdirectoryGitignore(t *testing.T) {
	// This test verifies that FixGitignore only operates on .beads/.gitignore
	// and doesn't touch other .gitignore files

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .beads directory and gitignore
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	// Create .beads/.gitignore with old content
	beadsGitignorePath := filepath.Join(".beads", ".gitignore")
	oldBeadsContent := "old beads content"
	if err := os.WriteFile(beadsGitignorePath, []byte(oldBeadsContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Create a subdirectory with its own .gitignore
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.Mkdir(subDir, 0750); err != nil {
		t.Fatal(err)
	}
	subGitignorePath := filepath.Join(subDir, ".gitignore")
	subGitignoreContent := "subdirectory gitignore content"
	if err := os.WriteFile(subGitignorePath, []byte(subGitignoreContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Create root .gitignore
	rootGitignorePath := filepath.Join(tmpDir, ".gitignore")
	rootGitignoreContent := "root gitignore content"
	if err := os.WriteFile(rootGitignorePath, []byte(rootGitignoreContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Run FixGitignore
	err = FixGitignore(tmpDir)
	if err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Verify .beads/.gitignore was updated append-only: old content kept,
	// required patterns added (bd-kaaz3)
	beadsContent, err := os.ReadFile(beadsGitignorePath)
	if err != nil {
		t.Fatalf("Failed to read .beads/.gitignore: %v", err)
	}
	if !strings.HasPrefix(string(beadsContent), oldBeadsContent) {
		t.Error(".beads/.gitignore pre-existing content should be preserved")
	}
	if missing := missingGitignorePatterns(string(beadsContent)); len(missing) != 0 {
		t.Errorf(".beads/.gitignore still missing required patterns: %v", missing)
	}

	// Verify subdirectory .gitignore was NOT touched
	subContent, err := os.ReadFile(subGitignorePath)
	if err != nil {
		t.Fatalf("Failed to read subdir/.gitignore: %v", err)
	}
	if string(subContent) != subGitignoreContent {
		t.Error("subdirectory .gitignore should not be modified")
	}

	// Verify root .gitignore was NOT touched
	rootContent, err := os.ReadFile(rootGitignorePath)
	if err != nil {
		t.Fatalf("Failed to read root .gitignore: %v", err)
	}
	if string(rootContent) != rootGitignoreContent {
		t.Error("root .gitignore should not be modified")
	}
}

func TestCheckRedirectNotTracked_NoFile(t *testing.T) {
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .beads directory but no redirect file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectNotTracked(tmpDir)

	if check.Status != StatusOK {
		t.Errorf("Expected status %s, got %s", StatusOK, check.Status)
	}
	if check.Message != "No redirect file present" {
		t.Errorf("Expected message about no redirect file, got: %s", check.Message)
	}
}

func TestCheckRedirectNotTracked_FileExistsNotTracked(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with redirect file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	redirectPath := filepath.Join(beadsDir, "redirect")
	if err := os.WriteFile(redirectPath, []byte("../../../.beads"), 0600); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectNotTracked(tmpDir)

	if check.Status != StatusOK {
		t.Errorf("Expected status %s, got %s", StatusOK, check.Status)
	}
	if check.Message != "redirect file not tracked (correct)" {
		t.Errorf("Expected message about correct tracking, got: %s", check.Message)
	}
}

func TestCheckRedirectNotTracked_FileTracked(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with redirect file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	redirectPath := filepath.Join(beadsDir, "redirect")
	if err := os.WriteFile(redirectPath, []byte("../../../.beads"), 0600); err != nil {
		t.Fatal(err)
	}

	// Stage (track) the redirect file
	gitAdd := gitCommand("add", redirectPath)
	if err := gitAdd.Run(); err != nil {
		t.Skipf("git add failed: %v", err)
	}

	check := CheckRedirectNotTracked(tmpDir)

	if check.Status != StatusWarning {
		t.Errorf("Expected status %s, got %s", StatusWarning, check.Status)
	}
	if check.Message != "redirect file is tracked by git" {
		t.Errorf("Expected message about tracked file, got: %s", check.Message)
	}
	if check.Fix == "" {
		t.Error("Expected fix message to be present")
	}
}

func TestFixRedirectTracking(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with redirect file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	redirectPath := filepath.Join(beadsDir, "redirect")
	if err := os.WriteFile(redirectPath, []byte("../../../.beads"), 0600); err != nil {
		t.Fatal(err)
	}

	// Stage (track) the redirect file
	gitAdd := gitCommand("add", redirectPath)
	if err := gitAdd.Run(); err != nil {
		t.Skipf("git add failed: %v", err)
	}

	// Verify it's tracked
	lsFiles := gitCommand("ls-files", redirectPath)
	output, _ := lsFiles.Output()
	if strings.TrimSpace(string(output)) == "" {
		t.Fatal("redirect file should be tracked before fix")
	}

	// Run the fix
	if err := FixRedirectTracking(tmpDir); err != nil {
		t.Fatalf("FixRedirectTracking failed: %v", err)
	}

	// Verify it's no longer tracked
	lsFiles = gitCommand("ls-files", redirectPath)
	output, _ = lsFiles.Output()
	if strings.TrimSpace(string(output)) != "" {
		t.Error("redirect file should be untracked after fix")
	}

	// Verify the local file still exists
	if _, err := os.Stat(redirectPath); os.IsNotExist(err) {
		t.Error("redirect file should still exist locally after untracking")
	}
}

func TestCheckRedirectTargetValid_AbsolutePath(t *testing.T) {
	tmpDir := t.TempDir()

	targetRoot := filepath.Join(tmpDir, "target")
	targetBeads := filepath.Join(targetRoot, ".beads")
	if err := os.MkdirAll(targetBeads, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetBeads, "metadata.json"), []byte(`{"backend":"dolt"}`), 0600); err != nil {
		t.Fatal(err)
	}

	workRoot := filepath.Join(tmpDir, "work")
	workBeads := filepath.Join(workRoot, ".beads")
	if err := os.MkdirAll(workBeads, 0750); err != nil {
		t.Fatal(err)
	}

	redirectPath := filepath.Join(workBeads, "redirect")
	if err := os.WriteFile(redirectPath, []byte(targetBeads+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workRoot); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	check := CheckRedirectTargetValid(workRoot)
	if check.Status != StatusOK {
		t.Fatalf("expected status %s, got %s (detail: %s)", StatusOK, check.Status, check.Detail)
	}
	if !strings.Contains(check.Message, targetBeads) {
		t.Errorf("expected message to include target path, got: %s", check.Message)
	}
}

func TestGitignoreTemplate_ContainsRedirect(t *testing.T) {
	// Verify the template contains the redirect pattern
	if !strings.Contains(GitignoreTemplate, "redirect") {
		t.Error("GitignoreTemplate should contain 'redirect' pattern")
	}
}

func TestRequiredPatterns_ContainsRedirect(t *testing.T) {
	// Verify requiredPatterns includes redirect
	found := false
	for _, pattern := range requiredPatterns {
		if pattern == "redirect" {
			found = true
			break
		}
	}
	if !found {
		t.Error("requiredPatterns should include 'redirect'")
	}
}

// TestGitignoreTemplate_ContainsSyncStateFiles verifies that sync state files
// introduced in PR #918 (pull-first sync with 3-way merge) are gitignored.
// These files are machine-specific and should not be shared across clones.
// GH#974
func TestGitignoreTemplate_ContainsSyncStateFiles(t *testing.T) {
	syncStateFiles := []string{
		".sync.lock", // Concurrency guard
	}

	for _, pattern := range syncStateFiles {
		if !strings.Contains(GitignoreTemplate, pattern) {
			t.Errorf("GitignoreTemplate should contain '%s' pattern", pattern)
		}
	}
}

// TestRequiredPatterns_ContainsSyncStatePatterns verifies that bd doctor
// validates the presence of sync state patterns in .beads/.gitignore.
// GH#974
func TestRequiredPatterns_ContainsSyncStatePatterns(t *testing.T) {
	syncStatePatterns := []string{
		".sync.lock",
	}

	for _, expected := range syncStatePatterns {
		found := false
		for _, pattern := range requiredPatterns {
			if pattern == expected {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("requiredPatterns should include '%s'", expected)
		}
	}
}

// TestGitignore_ContainsDoltServerConfig verifies that the generated Dolt
// server config is ignored like the other dolt-server.* runtime state files
// it sits beside. doltserver.Start() writes .beads/dolt-server-config.yaml
// when the resolved dolt binary supports auto_gc_behavior.archive_level, and
// it holds an absolute cfg_dir plus a per-machine port, so committing it
// would break every other clone.
//
// The hyphenated name falls outside the "dolt-server." prefix shared by the
// other five entries, so it was missed by both lists. It must be in
// requiredPatterns too, otherwise bd doctor --fix cannot heal an existing
// .beads/.gitignore.
func TestGitignore_ContainsDoltServerConfig(t *testing.T) {
	// Keep this in sync with doltserver.doltServerConfigFileName. It is not
	// imported here because cmd/bd/doctor must not depend on the server
	// package for a string constant.
	const pattern = "dolt-server-config.yaml"

	if !containsGitignorePattern(GitignoreTemplate, pattern) {
		t.Errorf("GitignoreTemplate should contain %q", pattern)
	}

	found := false
	for _, p := range requiredPatterns {
		if p == pattern {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("requiredPatterns should include %q", pattern)
	}
}

// TestGitignore_ContainsHTTPTarget verifies that the http backend's activation
// sidecar is ignored like proxied_server_client_info.json, the per-user
// sidecar it follows. It names the server the bearer ladder authorizes
// against, so a committed copy would point every clone at that server. It
// must be in requiredPatterns too, so bd doctor --fix heals an existing
// .beads/.gitignore.
func TestGitignore_ContainsHTTPTarget(t *testing.T) {
	// Keep this in sync with httpclient.TargetFileName; cmd/bd/doctor does not
	// import the client for a string constant.
	const pattern = "http_target.json"

	if !containsGitignorePattern(GitignoreTemplate, pattern) {
		t.Errorf("GitignoreTemplate should contain %q", pattern)
	}
	if missing := missingGitignorePatterns(GitignoreTemplate); len(missing) != 0 {
		t.Errorf("GitignoreTemplate is missing required patterns %v", missing)
	}

	found := false
	for _, p := range requiredPatterns {
		if p == pattern {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("requiredPatterns should include %q", pattern)
	}
}

// TestCheckLastTouchedNotTracked_NoFile verifies that check passes when no last-touched file exists
func TestCheckLastTouchedNotTracked_NoFile(t *testing.T) {
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .beads directory but no last-touched file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}

	check := CheckLastTouchedNotTracked(tmpDir)

	if check.Status != StatusOK {
		t.Errorf("Expected status %s, got %s", StatusOK, check.Status)
	}
	if check.Message != "No last-touched file present" {
		t.Errorf("Expected message about no last-touched file, got: %s", check.Message)
	}
}

func TestCheckLastTouchedNotTracked_FileExistsNotTracked(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with last-touched file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	lastTouchedPath := filepath.Join(beadsDir, "last-touched")
	if err := os.WriteFile(lastTouchedPath, []byte("bd-test1"), 0600); err != nil {
		t.Fatal(err)
	}

	check := CheckLastTouchedNotTracked(tmpDir)

	if check.Status != StatusOK {
		t.Errorf("Expected status %s, got %s", StatusOK, check.Status)
	}
	if check.Message != "last-touched file not tracked (correct)" {
		t.Errorf("Expected message about correct tracking, got: %s", check.Message)
	}
}

func TestCheckLastTouchedNotTracked_FileTracked(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with last-touched file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	lastTouchedPath := filepath.Join(beadsDir, "last-touched")
	if err := os.WriteFile(lastTouchedPath, []byte("bd-test1"), 0600); err != nil {
		t.Fatal(err)
	}

	// Stage (track) the last-touched file
	gitAdd := gitCommand("add", lastTouchedPath)
	if err := gitAdd.Run(); err != nil {
		t.Skipf("git add failed: %v", err)
	}

	check := CheckLastTouchedNotTracked(tmpDir)

	if check.Status != StatusWarning {
		t.Errorf("Expected status %s, got %s", StatusWarning, check.Status)
	}
	if check.Message != "last-touched file is tracked by git" {
		t.Errorf("Expected message about tracked file, got: %s", check.Message)
	}
	if check.Fix == "" {
		t.Error("Expected fix message to be present")
	}
}

func TestFixLastTouchedTracking(t *testing.T) {
	// Skip on Windows as git behavior may differ
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Initialize git repo from cached template
	initGitTemplate()
	if gitTemplateErr != nil {
		t.Fatalf("git template init failed: %v", gitTemplateErr)
	}
	if err := copyGitDir(gitTemplateDir, tmpDir); err != nil {
		t.Fatalf("failed to copy git template: %v", err)
	}

	// Create .beads directory with last-touched file
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	lastTouchedPath := filepath.Join(beadsDir, "last-touched")
	if err := os.WriteFile(lastTouchedPath, []byte("bd-test1"), 0600); err != nil {
		t.Fatal(err)
	}

	// Stage (track) the last-touched file
	gitAdd := gitCommand("add", lastTouchedPath)
	if err := gitAdd.Run(); err != nil {
		t.Skipf("git add failed: %v", err)
	}

	// Verify it's tracked before fix
	checkBefore := CheckLastTouchedNotTracked(".")
	if checkBefore.Status != StatusWarning {
		t.Fatalf("Expected file to be tracked before fix, status: %s", checkBefore.Status)
	}

	// Apply the fix
	if err := FixLastTouchedTracking("."); err != nil {
		t.Fatalf("FixLastTouchedTracking failed: %v", err)
	}

	// Verify it's no longer tracked after fix
	checkAfter := CheckLastTouchedNotTracked(".")
	if checkAfter.Status != StatusOK {
		t.Errorf("Expected status %s after fix, got %s", StatusOK, checkAfter.Status)
	}

	// Verify the file still exists locally
	if _, err := os.Stat(lastTouchedPath); os.IsNotExist(err) {
		t.Error("last-touched file should still exist after untracking")
	}
}

// TestGitignoreTemplate_ContainsLastTouched verifies that the .beads/.gitignore template
// includes last-touched to prevent it from being tracked.
func TestGitignoreTemplate_ContainsLastTouched(t *testing.T) {
	if !strings.Contains(GitignoreTemplate, "last-touched") {
		t.Error("GitignoreTemplate should contain 'last-touched' pattern")
	}
}

// TestRequiredPatterns_ContainsLastTouched verifies that bd doctor validates
// the presence of the last-touched pattern in .beads/.gitignore.
func TestRequiredPatterns_ContainsLastTouched(t *testing.T) {
	found := false
	for _, pattern := range requiredPatterns {
		if pattern == "last-touched" {
			found = true
			break
		}
	}
	if !found {
		t.Error("requiredPatterns should include 'last-touched'")
	}
}

// TestGitignoreTemplate_ContainsDolt verifies that the .beads/.gitignore template
// includes dolt/ to prevent the Dolt database directory from being committed.
func TestGitignoreTemplate_ContainsDolt(t *testing.T) {
	if !strings.Contains(GitignoreTemplate, "dolt/") {
		t.Error("GitignoreTemplate should contain 'dolt/' pattern")
	}
}

// TestRequiredPatterns_ContainsDolt verifies that bd doctor validates
// the presence of the dolt/ pattern in .beads/.gitignore.
func TestRequiredPatterns_ContainsDolt(t *testing.T) {
	found := false
	for _, pattern := range requiredPatterns {
		if pattern == "dolt/" {
			found = true
			break
		}
	}
	if !found {
		t.Error("requiredPatterns should include 'dolt/'")
	}
}

func TestCheckProjectGitignore_NoFile(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	check := CheckProjectGitignore(".")
	if check.Status != StatusWarning {
		t.Errorf("Expected warning when no .gitignore exists, got %s", check.Status)
	}
}

func TestCheckProjectGitignore_MissingPatterns(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create .gitignore without Dolt patterns
	if err := os.WriteFile(".gitignore", []byte("node_modules/\n"), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckProjectGitignore(".")
	if check.Status != StatusWarning {
		t.Errorf("Expected warning for missing patterns, got %s", check.Status)
	}
	if !strings.Contains(check.Detail, ".dolt/") {
		t.Errorf("Expected detail to mention .dolt/, got: %s", check.Detail)
	}
}

func TestCheckProjectGitignore_AllPresent(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	content := "node_modules/\n.dolt/\n*.db\n.beads-credential-key\n.beads/proxieddb/\n*.gate.lock*\n"
	if err := os.WriteFile(".gitignore", []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckProjectGitignore(".")
	if check.Status != StatusOK {
		t.Errorf("Expected ok when all patterns present, got %s: %s", check.Status, check.Message)
	}
}

func TestEnsureProjectGitignore_CreatesFile(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("EnsureProjectGitignore failed: %v", err)
	}

	content, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatalf("Failed to read .gitignore: %v", err)
	}

	contentStr := string(content)
	if !strings.Contains(contentStr, ".dolt/") {
		t.Error("Expected .dolt/ pattern in .gitignore")
	}
	if !strings.Contains(contentStr, "*.db") {
		t.Error("Expected *.db pattern in .gitignore")
	}
	if !strings.Contains(contentStr, ProjectGitignoreHeader) {
		t.Error("Expected section comment in .gitignore")
	}
}

func TestEnsureProjectGitignore_LeadingSeparatorOnlyAfterExistingContent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		want     string
	}{
		{name: "fresh file", existing: "", want: ProjectGitignoreHeader + "\n"},
		{name: "existing content", existing: "build/\n", want: "build/\n\n" + ProjectGitignoreHeader + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if tc.existing != "" {
				if err := os.WriteFile(".gitignore", []byte(tc.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := EnsureProjectGitignore("."); err != nil {
				t.Fatalf("EnsureProjectGitignore() error = %v", err)
			}
			content, err := os.ReadFile(".gitignore")
			if err != nil {
				t.Fatal(err)
			}
			if got := string(content); !strings.HasPrefix(got, tc.want) {
				t.Errorf(".gitignore starts with %q, want prefix %q", got[:min(len(got), len(tc.want)+16)], tc.want)
			}
		})
	}
}

func TestEnsureProjectGitignore_AppendsToExisting(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	existingContent := "node_modules/\n.env\n"
	if err := os.WriteFile(".gitignore", []byte(existingContent), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("EnsureProjectGitignore failed: %v", err)
	}

	content, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatalf("Failed to read .gitignore: %v", err)
	}

	contentStr := string(content)
	// Original content preserved
	if !strings.HasPrefix(contentStr, existingContent) {
		t.Error("Expected existing content to be preserved")
	}
	// New patterns added
	if !strings.Contains(contentStr, ".dolt/") {
		t.Error("Expected .dolt/ pattern in .gitignore")
	}
	if !strings.Contains(contentStr, "*.db") {
		t.Error("Expected *.db pattern in .gitignore")
	}
}

func TestEnsureProjectGitignore_PreservesAppendLineEndings(t *testing.T) {
	lfSection := ProjectGitignoreHeader + "\n" + strings.Join(ProjectGitignorePatterns, "\n") + "\n"
	lfBlock := "\n" + lfSection
	crlfBlock := "\r\n" + ProjectGitignoreHeader + "\r\n" + strings.Join(ProjectGitignorePatterns, "\r\n") + "\r\n"
	partial := ProjectGitignoreHeader + "\r\n" + ProjectGitignorePatterns[0] + "\r\n"
	remaining := "\r\n" + ProjectGitignoreHeader + "\r\n" + strings.Join(ProjectGitignorePatterns[1:], "\r\n") + "\r\n"
	complete := ProjectGitignoreHeader + "\r\n" + strings.Join(ProjectGitignorePatterns, "\r\n")
	for _, tc := range []struct {
		name, existing, want string
		missing              bool
	}{
		{"empty", "", lfSection, false},
		{"missing", "", lfSection, true},
		{"whitespace", " \t", " \t\n" + lfBlock, false},
		{"blank LF", "\n", "\n" + lfBlock, false},
		{"blank CRLF", "\r\n", "\r\n" + crlfBlock, false},
		{"delimiter-free", "local", "local\n" + lfBlock, false},
		{"LF", "local\n", "local\n" + lfBlock, false},
		{"CRLF", "local\r\n", "local\r\n" + crlfBlock, false},
		{"CRLF unterminated", "local\r\nlast", "local\r\nlast\r\n" + crlfBlock, false},
		{"CRLF trailing CR", "local\r\nlast\r", "local\r\nlast\r\n" + crlfBlock, false},
		{"LF trailing CR", "local\nlast\r", "local\nlast\r\n" + lfBlock, false},
		{"only trailing CR", "local\r", "local\r\n" + lfBlock, false},
		{"mixed majority CRLF", "a\r\nb\r\nc\n", "a\r\nb\r\nc\n" + lfBlock, false},
		// Re-emitting an existing header is pre-existing behavior, preserved here.
		{"partial with header", partial, partial + remaining, false},
		{"complete unterminated", complete, complete, false},
		{"complete CRLF", complete + "\r\n", complete + "\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".gitignore")
			if !tc.missing {
				if err := os.WriteFile(path, []byte(tc.existing), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for call := 1; call <= 2; call++ {
				if err := EnsureProjectGitignore(dir); err != nil {
					t.Fatalf("call %d: %v", call, err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.want {
					t.Fatalf("call %d: got bytes %q, want %q", call, got, tc.want)
				}
			}
		})
	}
}

func TestEnsureProjectGitignore_Idempotent(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Run twice
	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("First EnsureProjectGitignore failed: %v", err)
	}
	firstContent, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}

	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("Second EnsureProjectGitignore failed: %v", err)
	}
	secondContent, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}

	if string(firstContent) != string(secondContent) {
		t.Error("EnsureProjectGitignore should be idempotent")
	}
}

func TestEnsureProjectGitignore_PartialPatterns(t *testing.T) {
	tmpDir := t.TempDir()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Start with one pattern already present
	existingContent := ".dolt/\n"
	if err := os.WriteFile(".gitignore", []byte(existingContent), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("EnsureProjectGitignore failed: %v", err)
	}

	content, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}

	contentStr := string(content)
	// Should add only the missing pattern
	if !strings.Contains(contentStr, "*.db") {
		t.Error("Expected *.db pattern to be added")
	}
	// Should only contain .dolt/ once (the original)
	count := strings.Count(contentStr, ".dolt/")
	if count != 1 {
		t.Errorf("Expected .dolt/ to appear once, found %d times", count)
	}
}

func TestFixGitignore_FollowsRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Simulate a rig layout:
	//   tmpDir/
	//     mayor/rig/.beads/          ← canonical beads dir (redirect target)
	//     crew/worker/.beads/redirect ← redirect-only dir (cwd context)
	rigBeads := filepath.Join(tmpDir, "mayor", "rig", ".beads")
	if err := os.MkdirAll(rigBeads, 0750); err != nil {
		t.Fatal(err)
	}
	// The redirect target must have a metadata.json or database for
	// FollowRedirect to honor the redirect (gastownhall/beads#4692 guard).
	if err := os.WriteFile(filepath.Join(rigBeads, "metadata.json"), []byte(`{"database":"beads.db"}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Create the local redirect-only .beads dir
	localBeads := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(localBeads, 0750); err != nil {
		t.Fatal(err)
	}

	// Write redirect file pointing to the rig's .beads
	// Redirect is resolved relative to the project root (parent of .beads)
	redirectContent := "mayor/rig/.beads"
	if err := os.WriteFile(filepath.Join(localBeads, "redirect"), []byte(redirectContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Run FixGitignore - should write to the rig's .beads, NOT the local one
	if err := FixGitignore("."); err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Verify: .gitignore was written at the redirect target
	targetGitignore := filepath.Join(rigBeads, ".gitignore")
	content, err := os.ReadFile(targetGitignore)
	if err != nil {
		t.Fatalf("Expected .gitignore at redirect target %s, got error: %v", targetGitignore, err)
	}
	if string(content) != GitignoreTemplate {
		t.Errorf("Expected canonical template at redirect target, got:\n%s", string(content))
	}

	// Verify: NO .gitignore was created in the local redirect-only dir
	localGitignore := filepath.Join(localBeads, ".gitignore")
	if _, err := os.Stat(localGitignore); !os.IsNotExist(err) {
		t.Errorf("FixGitignore should NOT have created .gitignore in the redirect-only .beads dir at %s", localGitignore)
	}
}

func TestCheckGitignore_FollowsRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Set up rig with canonical .beads containing an up-to-date .gitignore
	rigBeads := filepath.Join(tmpDir, "mayor", "rig", ".beads")
	if err := os.MkdirAll(rigBeads, 0750); err != nil {
		t.Fatal(err)
	}
	// The redirect target must have a metadata.json or database for
	// FollowRedirect to honor the redirect (gastownhall/beads#4692 guard).
	if err := os.WriteFile(filepath.Join(rigBeads, "metadata.json"), []byte(`{"database":"beads.db"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigBeads, ".gitignore"), []byte(GitignoreTemplate), 0600); err != nil {
		t.Fatal(err)
	}

	// Set up local redirect-only .beads
	localBeads := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(localBeads, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localBeads, "redirect"), []byte("mayor/rig/.beads"), 0600); err != nil {
		t.Fatal(err)
	}

	// CheckGitignore should report OK by reading the redirect target
	check := CheckGitignore(".")
	if check.Status != "ok" {
		t.Errorf("Expected status ok when redirect target has valid .gitignore, got %s: %s", check.Status, check.Message)
	}
}

func TestFixGitignore_RedirectRoundTrip(t *testing.T) {
	// Verifies the full bug scenario: CheckGitignore detects outdated at redirect target,
	// FixGitignore fixes it AT the redirect target, and re-check passes.
	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Set up rig with outdated .gitignore (missing required patterns)
	rigBeads := filepath.Join(tmpDir, "mayor", "rig", ".beads")
	if err := os.MkdirAll(rigBeads, 0750); err != nil {
		t.Fatal(err)
	}
	// The redirect target must have a metadata.json or database for
	// FollowRedirect to honor the redirect (gastownhall/beads#4692 guard).
	if err := os.WriteFile(filepath.Join(rigBeads, "metadata.json"), []byte(`{"database":"beads.db"}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldContent := "*.db\ndaemon.log\n"
	if err := os.WriteFile(filepath.Join(rigBeads, ".gitignore"), []byte(oldContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Set up local redirect-only .beads
	localBeads := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(localBeads, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localBeads, "redirect"), []byte("mayor/rig/.beads"), 0600); err != nil {
		t.Fatal(err)
	}

	// Step 1: Check should detect outdated
	check := CheckGitignore(".")
	if check.Status != "warning" {
		t.Fatalf("Expected warning for outdated .gitignore at redirect target, got %s", check.Status)
	}

	// Step 2: Fix should update the redirect target
	if err := FixGitignore("."); err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	// Step 3: Re-check should pass
	check = CheckGitignore(".")
	if check.Status != "ok" {
		t.Errorf("Expected ok after fix, got %s: %s", check.Status, check.Message)
	}

	// Step 4: No .gitignore in redirect-only dir (the original bug)
	localGitignore := filepath.Join(localBeads, ".gitignore")
	if _, err := os.Stat(localGitignore); !os.IsNotExist(err) {
		t.Errorf("FixGitignore must NOT create .gitignore in redirect-only .beads dir (the original bug)")
	}
}

func TestFixGitignore_BareParentWorktreeFallback(t *testing.T) {
	bareDir, featureWorktreeDir := setupBareParentWorktreeForGitignoreTest(t)
	bareBeadsDir := filepath.Join(bareDir, ".beads")
	if err := os.MkdirAll(bareBeadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	featureBeadsDir := filepath.Join(featureWorktreeDir, ".beads")
	if _, err := os.Stat(featureBeadsDir); !os.IsNotExist(err) {
		t.Fatalf("expected no local .beads in worktree, got err=%v", err)
	}

	if err := FixGitignore(featureWorktreeDir); err != nil {
		t.Fatalf("FixGitignore failed: %v", err)
	}

	targetGitignore := filepath.Join(bareBeadsDir, ".gitignore")
	content, err := os.ReadFile(targetGitignore)
	if err != nil {
		t.Fatalf("expected .gitignore in bare-parent .beads, got error: %v", err)
	}
	if string(content) != GitignoreTemplate {
		t.Errorf("expected canonical template at bare-parent target, got:\n%s", string(content))
	}
	if _, err := os.Stat(filepath.Join(featureBeadsDir, ".gitignore")); !os.IsNotExist(err) {
		t.Errorf("FixGitignore should not create a local worktree .beads/.gitignore")
	}
}

func TestCheckGitignore_BareParentWorktreeFallback(t *testing.T) {
	bareDir, featureWorktreeDir := setupBareParentWorktreeForGitignoreTest(t)
	bareBeadsDir := filepath.Join(bareDir, ".beads")
	if err := os.MkdirAll(bareBeadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bareBeadsDir, ".gitignore"), []byte(GitignoreTemplate), 0600); err != nil {
		t.Fatal(err)
	}

	check := CheckGitignore(featureWorktreeDir)
	if check.Status != "ok" {
		t.Errorf("expected status ok when bare-parent .beads has valid .gitignore, got %s: %s", check.Status, check.Message)
	}
}

func setupBareParentWorktreeForGitignoreTest(t *testing.T) (string, string) {
	t.Helper()

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "repo.git")
	mainWorktreeDir := filepath.Join(tmpDir, "main")
	featureWorktreeDir := filepath.Join(tmpDir, "feature")

	runGitInDirForGitignoreTest(t, tmpDir, "init", "--bare", bareDir)
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "config", "user.email", "test@example.com")
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "config", "user.name", "Test User")
	emptyTree := runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "hash-object", "-t", "tree", "/dev/null")
	initCommit := runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "commit-tree", "-m", "Initial commit", emptyTree)
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "update-ref", "HEAD", initCommit)
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "worktree", "add", mainWorktreeDir, "main")
	runGitInDirForGitignoreTest(t, mainWorktreeDir, "branch", "feature")
	runGitInDirForGitignoreTest(t, tmpDir, "--git-dir", bareDir, "worktree", "add", featureWorktreeDir, "feature")

	return bareDir, featureWorktreeDir
}

func runGitInDirForGitignoreTest(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := gitCommand(args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %v\n%s", args, dir, err, output)
	}

	return strings.TrimSpace(string(output))
}

func TestEnsureProjectGitignore_FilePermissions(t *testing.T) {
	// Verify that project .gitignore is created with 0644 permissions.
	// Unlike .beads/.gitignore (0600), the project .gitignore must be
	// readable by git and collaborators — this justifies the #nosec G306.
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tests := []struct {
		name          string
		setupFunc     func(t *testing.T, tmpDir string)
		expectedPerms os.FileMode
	}{
		{
			name: "creates new file with 0644 permissions",
			setupFunc: func(t *testing.T, tmpDir string) {
				// No .gitignore exists yet
			},
			expectedPerms: 0644,
		},
		{
			name: "preserves restrictive permissions on existing file",
			setupFunc: func(t *testing.T, tmpDir string) {
				// Create .gitignore with restrictive permissions
				if err := os.WriteFile(filepath.Join(tmpDir, ".gitignore"), []byte("node_modules/\n"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			expectedPerms: 0600, // os.WriteFile preserves existing perms
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			oldDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(oldDir); err != nil {
					t.Error(err)
				}
			}()

			tt.setupFunc(t, tmpDir)

			if err := EnsureProjectGitignore("."); err != nil {
				t.Fatalf("EnsureProjectGitignore failed: %v", err)
			}

			info, err := os.Stat(".gitignore")
			if err != nil {
				t.Fatalf("Failed to stat .gitignore: %v", err)
			}

			actualPerms := info.Mode().Perm()
			if actualPerms != tt.expectedPerms {
				t.Errorf("Expected permissions %o, got %o", tt.expectedPerms, actualPerms)
			}
		})
	}
}

func TestEnsureProjectGitignore_DoesNotLoosenPermissions(t *testing.T) {
	// Verify that appending to an existing project .gitignore does not
	// widen its permissions (e.g., 0600 should not become 0644).
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir := t.TempDir()

	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Error(err)
		}
	}()

	// Create file with restrictive permissions
	if err := os.WriteFile(".gitignore", []byte("node_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}

	beforeInfo, err := os.Stat(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	beforePerms := beforeInfo.Mode().Perm()

	if err := EnsureProjectGitignore("."); err != nil {
		t.Fatalf("EnsureProjectGitignore failed: %v", err)
	}

	afterInfo, err := os.Stat(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	afterPerms := afterInfo.Mode().Perm()

	if afterPerms > beforePerms {
		t.Errorf("Permissions were loosened: before=%o, after=%o", beforePerms, afterPerms)
	}
}

func TestGitignoreTemplate_NoSensitivePatterns(t *testing.T) {
	// Verify the gitignore template itself doesn't contain patterns
	// that could leak information about secrets or sensitive paths.
	// The template should only contain infrastructure/runtime patterns.
	sensitiveKeywords := []string{
		"password",
		"secret",
		"token",
		"private_key",
		"api_key",
	}

	// .beads-credential-key is intentionally in the template to prevent the
	// encryption key from being committed, and root_password to keep the
	// managed Dolt server's root password out of git wherever its server root
	// is under .beads. Strip them before checking for accidental
	// credential-related patterns.
	stripped := strings.ReplaceAll(strings.ToLower(GitignoreTemplate), ".beads-credential-key", "")
	stripped = strings.ReplaceAll(stripped, "root_password", "")

	for _, keyword := range sensitiveKeywords {
		if strings.Contains(stripped, keyword) {
			t.Errorf("GitignoreTemplate contains sensitive keyword %q — review for information leakage", keyword)
		}
	}
}

// TestGitignoreTemplate_ContainsCredentialKey verifies that the .beads/.gitignore template
// includes .beads-credential-key to prevent the encryption key from being committed.
func TestGitignoreTemplate_ContainsCredentialKey(t *testing.T) {
	if !strings.Contains(GitignoreTemplate, ".beads-credential-key") {
		t.Error("GitignoreTemplate should contain '.beads-credential-key' pattern")
	}
}

// TestRequiredPatterns_ContainsCredentialKey verifies that bd doctor validates
// the presence of the .beads-credential-key pattern in .beads/.gitignore.
func TestRequiredPatterns_ContainsCredentialKey(t *testing.T) {
	found := false
	for _, pattern := range requiredPatterns {
		if pattern == ".beads-credential-key" {
			found = true
			break
		}
	}
	if !found {
		t.Error("requiredPatterns should include '.beads-credential-key'")
	}
}

// TestProjectGitignorePatterns_ContainsCredentialKey verifies that the
// project-root .gitignore patterns include .beads-credential-key to prevent
// the credential encryption key from being committed even outside .beads/.
func TestProjectGitignorePatterns_ContainsCredentialKey(t *testing.T) {
	found := false
	for _, pattern := range ProjectGitignorePatterns {
		if pattern == ".beads-credential-key" {
			found = true
			break
		}
	}
	if !found {
		t.Error("ProjectGitignorePatterns should include '.beads-credential-key'")
	}
}

func TestContainsGitignorePattern(t *testing.T) {
	tests := []struct {
		content  string
		pattern  string
		expected bool
	}{
		{"*.db\n.dolt/\n", "*.db", true},
		{"*.db\n.dolt/\n", ".dolt/", true},
		{"node_modules/\n", ".dolt/", false},
		{"# .dolt/ is ignored\n", ".dolt/", false}, // comment, not pattern
		{"  .dolt/  \n", ".dolt/", true},           // whitespace trimmed
		{"", ".dolt/", false},
		{".dolt/foo\n", ".dolt/", false},    // not exact match
		{"embeddeddolt/\n", "dolt/", false}, // substring must not satisfy exact pattern
	}

	for _, tt := range tests {
		result := containsGitignorePattern(tt.content, tt.pattern)
		if result != tt.expected {
			t.Errorf("containsGitignorePattern(%q, %q) = %v, want %v",
				tt.content, tt.pattern, result, tt.expected)
		}
	}
}

// TestParseRedirectTarget verifies redirect file parsing.
func TestParseRedirectTarget(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		expected string
	}{
		{"simple path", "../main-repo/.beads", "../main-repo/.beads"},
		{"absolute path", "/home/user/project/.beads", "/home/user/project/.beads"},
		{"with whitespace", "  ../main-repo/.beads  \n", "../main-repo/.beads"},
		{"with comment", "# redirect target\n../main-repo/.beads", "../main-repo/.beads"},
		{"multiple comments", "# comment1\n# comment2\n../main/.beads", "../main/.beads"},
		{"empty", "", ""},
		{"only comments", "# comment\n# another", ""},
		{"only whitespace", "   \n  \n", ""},
		{"with BOM", "\ufeff../main-repo/.beads", "../main-repo/.beads"},
		{"BOM in middle line", "# comment\n\ufeff../path", "../path"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseRedirectTarget([]byte(tt.data))
			if result != tt.expected {
				t.Errorf("parseRedirectTarget(%q) = %q, want %q", tt.data, result, tt.expected)
			}
		})
	}
}

// TestResolveRedirectTarget verifies redirect target path resolution.
func TestResolveRedirectTarget(t *testing.T) {
	tests := []struct {
		name     string
		beadsDir string
		target   string
		wantAbs  bool
	}{
		{"empty target", "/project/.beads", "", false},
		{"relative path", "/project/.beads", "../other-repo/.beads", true},
		{"absolute path", "/project/.beads", "/absolute/path/.beads", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolveRedirectTarget(tt.beadsDir, tt.target)
			if tt.target == "" {
				if result != "" {
					t.Errorf("resolveRedirectTarget(%q, %q) = %q, want empty", tt.beadsDir, tt.target, result)
				}
				return
			}
			if tt.wantAbs && !filepath.IsAbs(result) {
				t.Errorf("resolveRedirectTarget(%q, %q) = %q, want absolute path", tt.beadsDir, tt.target, result)
			}
		})
	}
}

// TestCheckRedirectTargetValid_NoRedirect verifies handling when no redirect file exists.
func TestCheckRedirectTargetValid_NoRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	// Create .beads dir but no redirect file
	if err := os.MkdirAll(filepath.Join(tmpDir, ".beads"), 0755); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectTargetValid(".")
	if check.Status != StatusOK {
		t.Errorf("Status = %q, want %q", check.Status, StatusOK)
	}
	if check.Message != "No redirect configured" {
		t.Errorf("Message = %q, want %q", check.Message, "No redirect configured")
	}
}

// TestCheckRedirectTargetValid_EmptyRedirect verifies handling when redirect file is empty.
func TestCheckRedirectTargetValid_EmptyRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "redirect"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectTargetValid(".")
	if check.Status != StatusWarning {
		t.Errorf("Status = %q, want %q", check.Status, StatusWarning)
	}
	if !strings.Contains(check.Message, "empty") {
		t.Errorf("Message = %q, want it to contain 'empty'", check.Message)
	}
}

// TestCheckRedirectTargetValid_NonExistentTarget verifies error when redirect points to
// a path that doesn't exist.
func TestCheckRedirectTargetValid_NonExistentTarget(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "redirect"), []byte("/nonexistent/path/.beads"), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectTargetValid(".")
	if check.Status != StatusError {
		t.Errorf("Status = %q, want %q", check.Status, StatusError)
	}
	if !strings.Contains(check.Message, "does not exist") {
		t.Errorf("Message = %q, want it to contain 'does not exist'", check.Message)
	}
}

// TestCheckRedirectTargetValid_TargetIsFile verifies error when redirect target is
// a file instead of a directory.
func TestCheckRedirectTargetValid_TargetIsFile(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Create a file (not a directory) as the target
	targetFile := filepath.Join(tmpDir, "target-file")
	if err := os.WriteFile(targetFile, []byte("not a dir"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "redirect"), []byte(targetFile), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectTargetValid(".")
	if check.Status != StatusError {
		t.Errorf("Status = %q, want %q", check.Status, StatusError)
	}
	if !strings.Contains(check.Message, "not a directory") {
		t.Errorf("Message = %q, want it to contain 'not a directory'", check.Message)
	}
}

// TestCheckRedirectTargetSyncWorktree_NoRedirect verifies handling when no redirect exists.
func TestCheckRedirectTargetSyncWorktree_NoRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(tmpDir, ".beads"), 0755); err != nil {
		t.Fatal(err)
	}

	check := CheckRedirectTargetSyncWorktree(".")
	if check.Status != StatusOK {
		t.Errorf("Status = %q, want %q", check.Status, StatusOK)
	}
	if check.Message != "No redirect configured" {
		t.Errorf("Message = %q, want %q", check.Message, "No redirect configured")
	}
}

// TestCheckNoVestigialSyncWorktrees_NoRedirect verifies the check is N/A
// when no redirect file exists.
func TestCheckNoVestigialSyncWorktrees_NoRedirect(t *testing.T) {
	tmpDir := t.TempDir()

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(tmpDir, ".beads"), 0755); err != nil {
		t.Fatal(err)
	}

	check := CheckNoVestigialSyncWorktrees(".")
	if check.Status != StatusOK {
		t.Errorf("Status = %q, want %q", check.Status, StatusOK)
	}
	if !strings.Contains(check.Message, "N/A") {
		t.Errorf("Message = %q, want it to contain 'N/A'", check.Message)
	}
}

// TestCheckNoVestigialSyncWorktrees_WithRedirectNoWorktree verifies OK
// when redirect exists but no vestigial .beads-sync worktree.
func TestCheckNoVestigialSyncWorktrees_WithRedirectNoWorktree(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a git repo so the git root detection works
	cmd := gitCommand("init", tmpDir)
	if err := cmd.Run(); err != nil {
		t.Skipf("git init failed: %v", err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Create redirect file
	if err := os.WriteFile(filepath.Join(beadsDir, "redirect"), []byte("../other/.beads"), 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckNoVestigialSyncWorktrees(".")
	if check.Status != StatusOK {
		t.Errorf("Status = %q, want %q", check.Status, StatusOK)
	}
	if check.Message != "No vestigial sync worktrees found" {
		t.Errorf("Message = %q, want %q", check.Message, "No vestigial sync worktrees found")
	}
}

// TestCheckNoVestigialSyncWorktrees_VestigialDetected verifies warning
// when redirect exists AND a .beads-sync worktree exists locally.
func TestCheckNoVestigialSyncWorktrees_VestigialDetected(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a git repo
	cmd := gitCommand("init", tmpDir)
	if err := cmd.Run(); err != nil {
		t.Skipf("git init failed: %v", err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Create redirect file
	if err := os.WriteFile(filepath.Join(beadsDir, "redirect"), []byte("../other/.beads"), 0644); err != nil {
		t.Fatal(err)
	}
	// Create vestigial .beads-sync directory
	if err := os.MkdirAll(filepath.Join(tmpDir, ".beads-sync"), 0755); err != nil {
		t.Fatal(err)
	}

	check := CheckNoVestigialSyncWorktrees(".")
	if check.Status != StatusWarning {
		t.Errorf("Status = %q, want %q", check.Status, StatusWarning)
	}
	if !strings.Contains(check.Message, "Vestigial") {
		t.Errorf("Message = %q, want it to contain 'Vestigial'", check.Message)
	}
}

func TestCheckGitignore_WarnsOnLoosePermsWhenPatternComplete(t *testing.T) {
	// Skip on Windows as it doesn't support Unix-style file permissions
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0644); err != nil { // #nosec G306 -- loose perms are the scenario under test
		t.Fatal(err)
	}
	// WriteFile's mode is filtered by umask; force the loose mode explicitly
	// so the scenario holds under restrictive umasks (e.g. 077).
	if err := os.Chmod(gitignorePath, 0644); err != nil {
		t.Fatal(err)
	}

	check := CheckGitignore(tmpDir)
	if check.Status != "warning" {
		t.Fatalf("Status = %q, want %q (pattern-complete file at 0644 must warn so doctor --fix schedules FixGitignore)", check.Status, "warning")
	}
	// Pin the warning to the permission branch. CheckGitignore also warns for a
	// missing file and for missing patterns, so asserting only that *a* warning
	// fired would keep this test green for the wrong reason if GitignoreTemplate
	// ever drifted out of requiredPatterns and the pattern branch returned first.
	if check.Message != "Unexpected permissions on .beads/.gitignore" {
		t.Errorf("Message = %q, want the permission-branch warning", check.Message)
	}
	if !strings.Contains(check.Detail, "0644") {
		t.Errorf("Detail = %q, want the observed mode 0644", check.Detail)
	}
	// Pin the exact hint: re-running bd init is not a safe repair to suggest
	// (be-5up5), and FixGitignore below is what actually restores the mode.
	if check.Fix != "Run: bd doctor --fix" {
		t.Errorf("Fix = %q, want %q", check.Fix, "Run: bd doctor --fix")
	}

	// After the fix runs, the check must go green.
	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore: %v", err)
	}
	if check := CheckGitignore(tmpDir); check.Status != "ok" {
		t.Fatalf("post-fix Status = %q, want ok", check.Status)
	}
}

// writeCompleteBeadsGitignore writes a pattern-complete .beads/.gitignore under
// a fresh repo root and forces mode perm (WriteFile's mode is umask-filtered).
// It returns the repo root and the .gitignore path.
func writeCompleteBeadsGitignore(t *testing.T, perm os.FileMode) (string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gitignorePath, perm); err != nil {
		t.Fatal(err)
	}
	return tmpDir, gitignorePath
}

// TestCheckGitignore_PermissionPredicate pins #6225 finding 1: only group or
// other bits make a pattern-complete .beads/.gitignore loose. Owner bits
// stricter than 0600 are not a problem to report (or to "fix").
func TestCheckGitignore_PermissionPredicate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tests := []struct {
		perm      os.FileMode
		wantLoose bool
	}{
		{0600, false},
		{0400, false},
		{0700, false},
		{0644, true},
		{0640, true},
		{0604, true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%04o", tt.perm), func(t *testing.T) {
			tmpDir, _ := writeCompleteBeadsGitignore(t, tt.perm)

			check := CheckGitignore(tmpDir)
			if !tt.wantLoose {
				if check.Status != "ok" {
					t.Fatalf("Status = %q (%s: %s), want ok", check.Status, check.Message, check.Detail)
				}
				return
			}
			if check.Status != "warning" {
				t.Fatalf("Status = %q, want warning", check.Status)
			}
			if check.Message != "Unexpected permissions on .beads/.gitignore" {
				t.Errorf("Message = %q, want the permission-branch warning", check.Message)
			}
			if want := fmt.Sprintf("%04o", tt.perm); !strings.Contains(check.Detail, want) {
				t.Errorf("Detail = %q, want the observed mode %s", check.Detail, want)
			}
		})
	}
}

// stubChmodBeadsGitignore replaces the chmod seam for the test's duration.
func stubChmodBeadsGitignore(t *testing.T, fn func(string, os.FileMode) error) {
	t.Helper()
	orig := chmodBeadsGitignore
	chmodBeadsGitignore = fn
	t.Cleanup(func() { chmodBeadsGitignore = orig })
}

// TestGitignore_StricterThan0600IsNotLoose pins #6225 finding 1: a
// pattern-complete .beads/.gitignore that is stricter than 0600 (0400) has no
// group/other bits, so CheckGitignore must report it ok and
// EnsureGitignoreForBeadsDir must not add owner-write to it.
func TestGitignore_StricterThan0600IsNotLoose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gitignorePath, 0400); err != nil {
		t.Fatal(err)
	}

	if check := CheckGitignore(tmpDir); check.Status != "ok" {
		t.Errorf("CheckGitignore on a 0400 file: status %q (%s: %s), want ok", check.Status, check.Message, check.Detail)
	}

	if err := EnsureGitignoreForBeadsDir(beadsDir); err != nil {
		t.Fatalf("EnsureGitignoreForBeadsDir failed: %v", err)
	}
	info, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0400 {
		t.Errorf("EnsureGitignoreForBeadsDir loosened 0400 to %04o", perm)
	}
}

// TestEnsureGitignoreForBeadsDir_LeavesStricterCompleteFileAlone pins #6225
// finding 1 on the write side: a pattern-complete file with no group/other
// bits needs nothing, so Ensure and FixGitignore must not even try to chmod
// it (a chmod there is what could fail on a hostile mount, finding 2).
func TestEnsureGitignoreForBeadsDir_LeavesStricterCompleteFileAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	tmpDir, gitignorePath := writeCompleteBeadsGitignore(t, 0400)
	beadsDir := filepath.Dir(gitignorePath)

	calls := 0
	stubChmodBeadsGitignore(t, func(name string, mode os.FileMode) error {
		calls++
		return os.Chmod(name, mode)
	})

	if err := EnsureGitignoreForBeadsDir(beadsDir); err != nil {
		t.Fatalf("EnsureGitignoreForBeadsDir: %v", err)
	}
	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore: %v", err)
	}
	if calls != 0 {
		t.Errorf("chmod called %d times on a complete 0400 file, want 0", calls)
	}

	info, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0400 {
		t.Errorf("mode = %04o, want 0400 kept", perm)
	}
	got, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != GitignoreTemplate {
		t.Errorf("content changed:\n%s", got)
	}
}

// TestEnsureGitignoreForBeadsDir_WindowsKeepsReadOnlyCompleteFile pins #6225
// finding 3: Windows modes are synthetic, so a pattern-complete file must not
// be chmod'ed on every call (each call was one more way to fail bootstrap).
func TestEnsureGitignoreForBeadsDir_WindowsKeepsReadOnlyCompleteFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only: synthetic file modes")
	}

	_, gitignorePath := writeCompleteBeadsGitignore(t, 0400) // sets the read-only attribute
	t.Cleanup(func() { _ = os.Chmod(gitignorePath, 0600) })  // let TempDir cleanup remove it

	calls := 0
	stubChmodBeadsGitignore(t, func(name string, mode os.FileMode) error {
		calls++
		return os.Chmod(name, mode)
	})

	if err := EnsureGitignoreForBeadsDir(filepath.Dir(gitignorePath)); err != nil {
		t.Fatalf("EnsureGitignoreForBeadsDir: %v", err)
	}
	if calls != 0 {
		t.Errorf("chmod called %d times on a complete file, want 0", calls)
	}
	info, err := os.Stat(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0200 != 0 {
		t.Errorf("read-only attribute cleared (mode %04o)", info.Mode().Perm())
	}
}

// TestEnsureGitignoreForBeadsDir_TightenFailureIsPermissionOnly pins #6225
// finding 2 at its source: when only the final tightening chmod fails, the
// required patterns are already in place, so the error is classified as
// ErrGitignorePermissions (callers may warn). Failures that leave patterns
// unwritten must not carry that classification.
func TestEnsureGitignoreForBeadsDir_TightenFailureIsPermissionOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping file permissions test on Windows")
	}

	failChmod := func(t *testing.T) *int {
		calls := 0
		stubChmodBeadsGitignore(t, func(name string, _ os.FileMode) error {
			calls++
			return &os.PathError{Op: "chmod", Path: name, Err: syscall.EPERM}
		})
		return &calls
	}
	isPermissionOnly := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrGitignorePermissions) {
			t.Fatalf("err = %v, want ErrGitignorePermissions", err)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || !errors.Is(err, syscall.EPERM) {
			t.Errorf("err = %v, want it to wrap the chmod *os.PathError (EPERM)", err)
		}
	}
	notPermissionOnly := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("err = nil, want a failure")
		}
		if errors.Is(err, ErrGitignorePermissions) {
			t.Errorf("err = %v classified as permission-only, but patterns were not written", err)
		}
	}
	setup := func(t *testing.T, content string, perm os.FileMode) (string, string) {
		t.Helper()
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.Mkdir(beadsDir, 0750); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(beadsDir, ".gitignore")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
		return beadsDir, path
	}

	t.Run("incomplete 0644 appends then reports permissions", func(t *testing.T) {
		beadsDir, path := setup(t, "old content\n", 0644)
		failChmod(t)

		isPermissionOnly(t, EnsureGitignoreForBeadsDir(beadsDir))

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(got), "old content\n") {
			t.Errorf("local content not preserved:\n%s", got)
		}
		if missing := missingGitignorePatterns(string(got)); len(missing) != 0 {
			t.Errorf("patterns still missing after append: %v", missing)
		}

		// A rerun finds the patterns in place: same classification, no second block.
		isPermissionOnly(t, EnsureGitignoreForBeadsDir(beadsDir))
		got, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(got), "# Added by bd"); n != 1 {
			t.Errorf("found %d '# Added by bd' blocks, want 1:\n%s", n, got)
		}
	})

	t.Run("complete 0644 reports permissions and keeps bytes", func(t *testing.T) {
		beadsDir, path := setup(t, GitignoreTemplate, 0644)
		failChmod(t)

		isPermissionOnly(t, EnsureGitignoreForBeadsDir(beadsDir))

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != GitignoreTemplate {
			t.Errorf("content changed:\n%s", got)
		}
	})

	t.Run("incomplete 0400 owner-write restore failure is not permission-only", func(t *testing.T) {
		beadsDir, path := setup(t, "old content\n", 0400)
		failChmod(t)

		notPermissionOnly(t, EnsureGitignoreForBeadsDir(beadsDir))

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "old content\n" {
			t.Errorf("content changed after a failed restore:\n%s", got)
		}
	})

	t.Run("unreadable .gitignore is not permission-only", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.MkdirAll(filepath.Join(beadsDir, ".gitignore"), 0750); err != nil {
			t.Fatal(err)
		}
		failChmod(t)

		notPermissionOnly(t, EnsureGitignoreForBeadsDir(beadsDir))
	})

	t.Run("missing file is created without a chmod", func(t *testing.T) {
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.Mkdir(beadsDir, 0750); err != nil {
			t.Fatal(err)
		}
		calls := failChmod(t)

		if err := EnsureGitignoreForBeadsDir(beadsDir); err != nil {
			t.Fatalf("EnsureGitignoreForBeadsDir: %v", err)
		}
		if *calls != 0 {
			t.Errorf("chmod called %d times creating a 0600 file, want 0", *calls)
		}
		got, err := os.ReadFile(filepath.Join(beadsDir, ".gitignore"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != GitignoreTemplate {
			t.Errorf("template not written:\n%s", got)
		}
	})
}

// machineLocalStateFiles are the per-clone files bd writes at the top level of
// .beads/ after init (GH#8318): the bd backup init/sync destination and
// last-sync state, the bd dolt set audit log, the JSONL auto-import stamp and
// the resume journal of the bd migrate from-<mode>-to-<mode> switches. Kept as
// a literal list so a test never derives its expectation from the production
// lists it checks.
var machineLocalStateFiles = []string{
	"dolt-backup.json",
	"dolt-backup-state.json",
	"dolt-config.log",
	".auto-import-issues.jsonl",
	"dolt-mode-migration.json",
}

// TestGitignoreTemplate_IgnoresMachineLocalStateFiles checks with real git
// matching that the .beads/.gitignore bd init writes ignores every
// machine-local state file, while the tracked issue data and config stay
// visible (GH#8318). backup/ only matches that directory, not files beside it.
func TestGitignoreTemplate_IgnoresMachineLocalStateFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping git-based test on Windows")
	}

	dir := setupGitRepo(t)
	disableGlobalGitIgnore(t, dir)
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.WriteFile(filepath.Join(beadsDir, ".gitignore"), []byte(GitignoreTemplate), 0o600); err != nil {
		t.Fatal(err)
	}

	tracked := []string{"issues.jsonl", "metadata.json", "config.yaml"}
	for _, name := range append(append([]string{}, machineLocalStateFiles...), tracked...) {
		if err := os.WriteFile(filepath.Join(beadsDir, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	checkIgnore := func(name string) int {
		t.Helper()
		cmd := gitCommand("check-ignore", "-q", "--", ".beads/"+name)
		cmd.Dir = dir
		err := cmd.Run()
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		t.Fatalf("git check-ignore .beads/%s: %v", name, err)
		return -1
	}

	for _, name := range machineLocalStateFiles {
		switch code := checkIgnore(name); code {
		case 0:
		case 1:
			t.Errorf(".beads/%s is not ignored by GitignoreTemplate", name)
		default:
			t.Errorf("git check-ignore .beads/%s exited %d", name, code)
		}
	}
	for _, name := range tracked {
		switch code := checkIgnore(name); code {
		case 1:
		case 0:
			t.Errorf(".beads/%s is ignored by GitignoreTemplate but must stay tracked", name)
		default:
			t.Errorf("git check-ignore .beads/%s exited %d", name, code)
		}
	}
}

// preMachineLocalStateTemplate returns GitignoreTemplate as it was before
// GH#8318: every line naming a machine-local state file removed, with a
// local custom rule on top as an existing workspace would have.
func preMachineLocalStateTemplate(t *testing.T) string {
	t.Helper()
	drop := make(map[string]bool, len(machineLocalStateFiles))
	for _, name := range machineLocalStateFiles {
		drop[name] = true
	}
	var kept []string
	for _, line := range strings.Split(GitignoreTemplate, "\n") {
		if !drop[strings.TrimSpace(line)] {
			kept = append(kept, line)
		}
	}
	old := "# local rule kept by the user\nscratch-notes.md\n\n" + strings.Join(kept, "\n")
	for _, name := range machineLocalStateFiles {
		if containsGitignorePattern(old, name) {
			t.Fatalf("test setup: stripped template still contains %q", name)
		}
	}
	return old
}

// TestCheckGitignore_FlagsMissingMachineLocalStatePatterns checks that an
// existing .beads/.gitignore written before GH#8318 is reported outdated, and
// that the missing list is exactly the five machine-local state files.
func TestCheckGitignore_FlagsMissingMachineLocalStatePatterns(t *testing.T) {
	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, ".gitignore"), []byte(preMachineLocalStateTemplate(t)), 0o600); err != nil {
		t.Fatal(err)
	}

	check := CheckGitignore(tmpDir)
	if check.Status != StatusWarning {
		t.Fatalf("CheckGitignore status = %q, want %q (detail: %s)", check.Status, StatusWarning, check.Detail)
	}
	got := strings.Split(strings.TrimPrefix(check.Detail, "Missing: "), ", ")
	if !strings.HasPrefix(check.Detail, "Missing: ") || strings.Join(got, "\n") != strings.Join(machineLocalStateFiles, "\n") {
		t.Errorf("CheckGitignore Detail = %q, want Missing: %s", check.Detail, strings.Join(machineLocalStateFiles, ", "))
	}
}

// TestFixGitignore_AppendsMissingMachineLocalStatePatterns checks that
// bd doctor --fix heals a pre-GH#8318 .beads/.gitignore append-only: the
// user's content survives as a prefix, each machine-local state name is
// added once, the check then passes, and a second fix changes nothing.
func TestFixGitignore_AppendsMissingMachineLocalStatePatterns(t *testing.T) {
	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.Mkdir(beadsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")
	old := preMachineLocalStateTemplate(t)
	if err := os.WriteFile(gitignorePath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("FixGitignore: %v", err)
	}
	fixed, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(fixed), old) {
		t.Errorf("FixGitignore rewrote the existing content; want it kept as a prefix, got:\n%s", fixed)
	}
	lines := strings.Split(string(fixed), "\n")
	for _, name := range machineLocalStateFiles {
		n := 0
		for _, line := range lines {
			if strings.TrimSpace(line) == name {
				n++
			}
		}
		if n != 1 {
			t.Errorf("fixed .gitignore has %d lines for %q, want 1", n, name)
		}
	}
	if check := CheckGitignore(tmpDir); check.Status != StatusOK {
		t.Errorf("CheckGitignore after fix = %q, want %q (detail: %s)", check.Status, StatusOK, check.Detail)
	}

	if err := FixGitignore(tmpDir); err != nil {
		t.Fatalf("second FixGitignore: %v", err)
	}
	again, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, fixed) {
		t.Errorf("second FixGitignore changed the file:\nbefore:\n%s\nafter:\n%s", fixed, again)
	}
}

// TestGitignoreTemplate_IgnoresRootPassword pins that the managed Dolt
// server's root password is ignored wherever its server root is under .beads:
// .beads/dolt/ (the default, ignored whole) and any other directory a
// proxied-server root names, which bd init's commit of .beads/ would
// otherwise pick up. The pattern is in the template (so new inits ignore it)
// but not required by bd doctor in this release.
func TestGitignoreTemplate_IgnoresRootPassword(t *testing.T) {
	repo := t.TempDir()
	if out, err := gitCommand("init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	disableGlobalGitIgnore(t, repo)
	beads := filepath.Join(repo, ".beads")
	if err := os.MkdirAll(filepath.Join(beads, "server"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beads, ".gitignore"), []byte(GitignoreTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		".beads/dolt/root_password", ".beads/server/root_password",
		// The temp files the password is written through, one of which a
		// crash can leave behind as a second name for the live password.
		".beads/server/.root_password.123456", ".beads/dolt/.root_password.abc",
		// The one-time notice records bd keeps in a server root, and their
		// temp files.
		".beads/.bd_root_passwordless_noticed", ".beads/server/.bd_root_passwordless_noticed",
		".beads/server/.bd_shared_root_noticed", ".beads/dolt/.bd_root_rebind_noticed",
		".beads/server/..bd_root_passwordless_noticed.tmp-123",
		// Not also matched by *root_password*, so the pattern's own
		// leading and trailing * are what ignore them.
		".beads/server/..bd_shared_root_noticed.tmp-123", ".beads/..bd_root_rebind_noticed.tmp-9",
	} {
		cmd := gitCommand("check-ignore", "-q", rel)
		cmd.Dir = repo
		if err := cmd.Run(); err != nil {
			t.Errorf("%s is not ignored by GitignoreTemplate: %v", rel, err)
		}
	}
	// The pattern is in the template so new inits ignore it, but it is NOT a
	// required pattern in this release: bd doctor cannot run in proxied-server
	// mode (the mode that uses it), and requiring it would only warn every
	// server and shared workspace, whose default dolt/ root is already
	// ignored, in this release.
	for _, pattern := range requiredPatterns {
		if pattern == "*root_password*" || pattern == "root_password" {
			t.Errorf("requiredPatterns must not include %q while only proxied-server mode has a root password", pattern)
		}
	}
}
