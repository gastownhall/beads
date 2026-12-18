package beads

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/ceiling"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/gitenv"
	"github.com/steveyegge/beads/internal/utils"
)

func TestFindDatabasePathEnvVar(t *testing.T) {
	// Save original env vars
	originalDB := os.Getenv("BEADS_DB")
	originalDir := os.Getenv("BEADS_DIR")
	defer func() {
		if originalDB != "" {
			_ = os.Setenv("BEADS_DB", originalDB)
		} else {
			_ = os.Unsetenv("BEADS_DB")
		}
		if originalDir != "" {
			_ = os.Setenv("BEADS_DIR", originalDir)
		} else {
			_ = os.Unsetenv("BEADS_DIR")
		}
	}()

	// Clear BEADS_DIR to prevent it from interfering
	_ = os.Unsetenv("BEADS_DIR")

	// Set env var to a test path (platform-agnostic)
	testPath := filepath.Join("test", "path", "test.db")
	_ = os.Setenv("BEADS_DB", testPath)

	result := FindDatabasePath()
	// FindDatabasePath canonicalizes to absolute path
	expectedPath, _ := filepath.Abs(testPath)
	if result != expectedPath {
		t.Errorf("Expected '%s', got '%s'", expectedPath, result)
	}
}

func TestFindDatabasePathInTree(t *testing.T) {
	// Save original env vars
	originalDB := os.Getenv("BEADS_DB")
	originalDir := os.Getenv("BEADS_DIR")
	defer func() {
		if originalDB != "" {
			os.Setenv("BEADS_DB", originalDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
		if originalDir != "" {
			os.Setenv("BEADS_DIR", originalDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()

	// Clear env vars
	os.Unsetenv("BEADS_DB")

	// Create temporary directory structure
	tmpDir, err := os.MkdirTemp("", "beads-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Create .beads directory with a dolt database directory
	beadsDir := filepath.Join(tmpDir, ".beads")
	err = os.MkdirAll(beadsDir, 0o750)
	if err != nil {
		t.Fatalf("Failed to create .beads dir: %v", err)
	}

	doltDir := filepath.Join(beadsDir, "dolt")
	if err := os.MkdirAll(doltDir, 0o750); err != nil {
		t.Fatalf("Failed to create dolt dir: %v", err)
	}

	// Set BEADS_DIR to our test .beads directory to override git repo detection
	os.Setenv("BEADS_DIR", beadsDir)

	// Create a subdirectory and change to it
	subDir := filepath.Join(tmpDir, "sub", "nested")
	err = os.MkdirAll(subDir, 0o750)
	if err != nil {
		t.Fatalf("Failed to create subdirectory: %v", err)
	}

	t.Chdir(subDir)

	// Should find the database in the parent directory tree
	result := FindDatabasePath()

	// Resolve symlinks for both paths (macOS uses /private/var symlinked to /var)
	expectedPath, err := filepath.EvalSymlinks(doltDir)
	if err != nil {
		expectedPath = doltDir
	}
	resultPath, err := filepath.EvalSymlinks(result)
	if err != nil {
		resultPath = result
	}

	if resultPath != expectedPath {
		t.Errorf("Expected '%s', got '%s'", expectedPath, resultPath)
	}
}

func TestFindDatabasePathNotFound(t *testing.T) {
	// Save original env var
	originalEnv := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DB", originalEnv)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()

	// Clear env var
	os.Unsetenv("BEADS_DB")

	// Create temporary directory without .beads
	tmpDir, err := os.MkdirTemp("", "beads-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	t.Chdir(tmpDir)

	// Should return empty string (no database found)
	result := FindDatabasePath()
	// Result might be the home directory default if it exists, or empty string
	// Just verify it doesn't error
	_ = result
}

// TestFindDatabasePath_BEADS_DB_Directory tests that FindDatabasePath behaves
// correctly when BEADS_DB points to a directory (like .beads/) rather than a
// .db file. This is a regression test for a bug where main.go:476 does
// beadsDir := filepath.Dir(dbPath), which resolves one level too high when
// dbPath is a directory.
//
// With BEADS_DIR, FindDatabasePath returns .beads/dolt (a path inside .beads/),
// so filepath.Dir() correctly yields .beads/. But with BEADS_DB pointing to
// .beads/, it returns .beads/ itself, so filepath.Dir() yields the parent —
// causing stray dolt/ directories and broken server connections.
func TestFindDatabasePath_BEADS_DB_Directory(t *testing.T) {
	// Save original env vars
	originalDB := os.Getenv("BEADS_DB")
	originalDir := os.Getenv("BEADS_DIR")
	defer func() {
		if originalDB != "" {
			os.Setenv("BEADS_DB", originalDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
		if originalDir != "" {
			os.Setenv("BEADS_DIR", originalDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()

	// Create a .beads/ directory with dolt/ inside, mimicking a real project
	tmpDir, err := os.MkdirTemp("", "beads-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	beadsDir := filepath.Join(tmpDir, ".beads")
	doltDir := filepath.Join(beadsDir, "dolt")
	if err := os.MkdirAll(doltDir, 0o750); err != nil {
		t.Fatalf("Failed to create dolt dir: %v", err)
	}

	// Resolve symlinks for comparison (macOS /var → /private/var)
	beadsDirResolved, err := filepath.EvalSymlinks(beadsDir)
	if err != nil {
		beadsDirResolved = beadsDir
	}

	// Test with BEADS_DIR — this works correctly
	os.Unsetenv("BEADS_DB")
	os.Setenv("BEADS_DIR", beadsDir)
	resultDir := FindDatabasePath()
	resultDirResolved, _ := filepath.EvalSymlinks(resultDir)
	derivedFromDir := filepath.Dir(resultDirResolved)
	if derivedFromDir != beadsDirResolved {
		t.Errorf("BEADS_DIR: filepath.Dir(FindDatabasePath()) = %q, want %q",
			derivedFromDir, beadsDirResolved)
	}

	// Test with BEADS_DB pointing to the same directory — this is the bug.
	// FindDatabasePath returns .beads/ itself (not .beads/dolt), so
	// filepath.Dir() yields the parent directory instead of .beads/.
	os.Unsetenv("BEADS_DIR")
	os.Setenv("BEADS_DB", beadsDir)
	resultDB := FindDatabasePath()
	resultDBResolved, _ := filepath.EvalSymlinks(resultDB)
	derivedFromDB := filepath.Dir(resultDBResolved)
	if derivedFromDB != beadsDirResolved {
		t.Errorf("BEADS_DB (directory): filepath.Dir(FindDatabasePath()) = %q, want %q\n"+
			"FindDatabasePath returned %q — should return a path inside .beads/, not .beads/ itself",
			derivedFromDB, beadsDirResolved, resultDBResolved)
	}
}

// TestFindDatabasePath_BEADS_DB_DirectoryTrailingSlash verifies that a
// trailing slash on BEADS_DB doesn't change the outcome — path canonicalization
// strips it, so the same filepath.Dir() bug applies.
func TestFindDatabasePath_BEADS_DB_DirectoryTrailingSlash(t *testing.T) {
	originalDB := os.Getenv("BEADS_DB")
	originalDir := os.Getenv("BEADS_DIR")
	defer func() {
		if originalDB != "" {
			os.Setenv("BEADS_DB", originalDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
		if originalDir != "" {
			os.Setenv("BEADS_DIR", originalDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()

	tmpDir, err := os.MkdirTemp("", "beads-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	beadsDir := filepath.Join(tmpDir, ".beads")
	doltDir := filepath.Join(beadsDir, "dolt")
	if err := os.MkdirAll(doltDir, 0o750); err != nil {
		t.Fatalf("Failed to create dolt dir: %v", err)
	}

	beadsDirResolved, err := filepath.EvalSymlinks(beadsDir)
	if err != nil {
		beadsDirResolved = beadsDir
	}

	// Set BEADS_DB with trailing slash
	os.Unsetenv("BEADS_DIR")
	os.Setenv("BEADS_DB", beadsDir+string(filepath.Separator))

	result := FindDatabasePath()
	resultResolved, _ := filepath.EvalSymlinks(result)
	derived := filepath.Dir(resultResolved)
	if derived != beadsDirResolved {
		t.Errorf("BEADS_DB (trailing slash): filepath.Dir(FindDatabasePath()) = %q, want %q\n"+
			"FindDatabasePath returned %q",
			derived, beadsDirResolved, resultResolved)
	}
}

// TestHasBeadsProjectFiles verifies that hasBeadsProjectFiles correctly
// distinguishes between project directories and daemon-only directories (bd-420)
func TestHasBeadsProjectFiles(t *testing.T) {
	tests := []struct {
		name     string
		files    []string
		expected bool
	}{
		{
			name:     "empty directory",
			files:    []string{},
			expected: false,
		},
		{
			name:     "daemon registry only",
			files:    []string{"registry.json", "registry.lock"},
			expected: false,
		},
		{
			name:     "has database",
			files:    []string{"beads.db"},
			expected: true,
		},
		{
			name:     "has metadata.json",
			files:    []string{"metadata.json"},
			expected: true,
		},
		{
			name:     "has config.yaml",
			files:    []string{"config.yaml"},
			expected: true,
		},
		{
			name:     "ignores backup db",
			files:    []string{"beads.backup.db"},
			expected: false,
		},
		{
			name:     "ignores vc.db",
			files:    []string{"vc.db"},
			expected: false,
		},
		{
			name:     "real db with backup",
			files:    []string{"beads.db", "beads.backup.db"},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir, err := os.MkdirTemp("", "beads-project-test-*")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(tmpDir)

			// Create test files
			for _, file := range tt.files {
				path := filepath.Join(tmpDir, file)
				if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
					t.Fatal(err)
				}
			}

			result := hasBeadsProjectFiles(tmpDir)
			if result != tt.expected {
				t.Errorf("hasBeadsProjectFiles() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// TestFindBeadsDirSkipsDaemonRegistry verifies that FindBeadsDir skips
// directories containing only daemon registry files (bd-420)
func TestFindBeadsDirSkipsDaemonRegistry(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temp directory structure
	tmpDir, err := os.MkdirTemp("", "beads-daemon-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Create .beads with only daemon registry files (should be skipped)
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "registry.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	// Change to temp dir
	t.Chdir(tmpDir)

	// Should NOT find the daemon-only directory
	result := FindBeadsDir()
	if result != "" {
		// Resolve symlinks for comparison
		resultResolved, _ := filepath.EvalSymlinks(result)
		beadsDirResolved, _ := filepath.EvalSymlinks(beadsDir)
		if resultResolved == beadsDirResolved {
			t.Errorf("FindBeadsDir() should skip daemon-only directory, got %q", result)
		}
	}
}

func TestFindBeadsDirFromSkipsOSTempRoot(t *testing.T) {
	sandbox := t.TempDir()
	tempRoot := filepath.Join(sandbox, "private", "tmp")
	if err := os.MkdirAll(filepath.Join(tempRoot, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempRoot, ".beads", "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(tempRoot, "isolated", "project")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tempRoot)

	if got := FindBeadsDirFrom(child); got != "" {
		t.Fatalf("FindBeadsDirFrom() = %q, want no discovery from OS temp root", got)
	}
}

func TestFindBeadsDirFromSkipsAliasedOSTempRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinked temp-root alias is a Unix path regression")
	}

	sandbox := t.TempDir()
	realTempRoot := filepath.Join(sandbox, "private", "var", "tmp")
	aliasParent := filepath.Join(sandbox, "var")
	if err := os.MkdirAll(realTempRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(sandbox, "private", "var"), aliasParent); err != nil {
		t.Fatal(err)
	}
	aliasTempRoot := filepath.Join(aliasParent, "tmp")
	if err := os.MkdirAll(filepath.Join(realTempRoot, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTempRoot, ".beads", "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(realTempRoot, "isolated", "project")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", aliasTempRoot)

	if got := FindBeadsDirFrom(child); got != "" {
		t.Fatalf("FindBeadsDirFrom() = %q, want aliased OS temp root ignored", got)
	}
}

func TestFindBeadsDirFromPreservesNestedProjectUnderOSTempRoot(t *testing.T) {
	sandbox := t.TempDir()
	tempRoot := filepath.Join(sandbox, "tmp")
	project := filepath.Join(tempRoot, "project")
	want := filepath.Join(project, ".beads")
	if err := os.MkdirAll(want, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(want, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(project, "nested", "directory")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tempRoot)

	if got := FindBeadsDirFrom(child); !utils.PathsEqual(got, want) {
		t.Fatalf("FindBeadsDirFrom() = %q, want nested project %q", got, want)
	}
}

func TestDiscoveryResolversDoNotAdoptOSTempRootAncestor(t *testing.T) {
	tempRoot := filepath.Join(t.TempDir(), "tmp")
	rootBeadsDir := filepath.Join(tempRoot, ".beads")
	if err := os.MkdirAll(filepath.Join(rootBeadsDir, "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootBeadsDir, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(tempRoot, "fixture", "nested")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(child)
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("BEADS_DIR", "")
	t.Setenv("BEADS_DB", "")
	t.Setenv("BD_DB", "")

	if got := FindDatabasePath(); got != "" {
		t.Errorf("FindDatabasePath() = %q, want no temp-root ancestor", got)
	}
	if got := FindBeadsDir(); got != "" {
		t.Errorf("FindBeadsDir() = %q, want no temp-root ancestor", got)
	}
	if got := findLocalBeadsDir(); got != "" {
		t.Errorf("findLocalBeadsDir() = %q, want no temp-root ancestor", got)
	}
	if got := FindAllDatabases(); len(got) != 0 {
		t.Errorf("FindAllDatabases() = %+v, want no temp-root ancestor", got)
	}
}

func TestDiscoveryResolversHonorStoreAtOSTempRootStart(t *testing.T) {
	tempRoot := filepath.Join(t.TempDir(), "tmp")
	rootBeadsDir := filepath.Join(tempRoot, ".beads")
	if err := os.MkdirAll(filepath.Join(rootBeadsDir, "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootBeadsDir, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tempRoot)
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("BEADS_DIR", "")
	t.Setenv("BEADS_DB", "")
	t.Setenv("BD_DB", "")

	if got := FindDatabasePath(); got == "" {
		t.Error("FindDatabasePath() = empty, want temp-root start store")
	}
	if got := FindBeadsDir(); !utils.PathsEqual(got, rootBeadsDir) {
		t.Errorf("FindBeadsDir() = %q, want %q", got, rootBeadsDir)
	}
	if got := findLocalBeadsDir(); !utils.PathsEqual(got, rootBeadsDir) {
		t.Errorf("findLocalBeadsDir() = %q, want %q", got, rootBeadsDir)
	}
	if got := FindAllDatabases(); len(got) != 1 {
		t.Errorf("FindAllDatabases() = %+v, want temp-root start store", got)
	}
}

// TestFindAllDatabasesFindsAncestorStoreOutsideGitRepo pins the empty-gitRoot
// arm. findGitRoot returns "" outside a git repository, and canonicalizing that
// sentinel resolves it to the current working directory, which makes the
// git-root break fire on the walk's first iteration and stops discovery at the
// CWD instead of walking upward.
func TestFindAllDatabasesFindsAncestorStoreOutsideGitRepo(t *testing.T) {
	sandbox := t.TempDir()
	workspace := filepath.Join(sandbox, "workspace")
	wantBeadsDir := filepath.Join(workspace, ".beads")
	if err := os.MkdirAll(filepath.Join(wantBeadsDir, "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wantBeadsDir, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(workspace, "project", "nested")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(child)
	// The git context is cached per process from wherever it was first
	// resolved, so it has to be re-resolved from the sandbox for this test to
	// exercise the non-git arm at all.
	git.ResetCaches()
	t.Cleanup(git.ResetCaches)
	if root := findGitRoot(); root != "" {
		t.Skipf("sandbox %q resolves inside git repo %q; cannot exercise the non-git arm", child, root)
	}
	// Keep the temp-root ceiling clear of this walk; it is not what this pins.
	t.Setenv("TMPDIR", filepath.Join(sandbox, "tmp"))

	got := FindAllDatabases()
	if len(got) != 1 {
		t.Fatalf("FindAllDatabases() = %+v, want the ancestor store %q", got, wantBeadsDir)
	}
	if !utils.PathsEqual(got[0].BeadsDir, wantBeadsDir) {
		t.Errorf("FindAllDatabases()[0].BeadsDir = %q, want %q", got[0].BeadsDir, wantBeadsDir)
	}
}

// TestAncestorDirWalkEndsAtOSTempRoot pins that the ceiling terminates the walk
// rather than skipping the temp root and resuming above it.
func TestAncestorDirWalkEndsAtOSTempRoot(t *testing.T) {
	sandbox := t.TempDir()
	tempRoot := filepath.Join(sandbox, "tmp")
	project := filepath.Join(tempRoot, "project")
	start := filepath.Join(project, "nested")
	if err := os.MkdirAll(start, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tempRoot)

	var got []string
	walk := NewAncestorDirWalk(start, start)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		got = append(got, dir)
	}

	want := []string{
		canonicalizeAncestorWalkPath(start),
		canonicalizeAncestorWalkPath(project),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walk yielded %q, want %q — the temp-root ceiling must end the walk, not skip the temp root and continue above it", got, want)
	}
}

// TestAncestorDirWalkStopsBelowBeadsCeiling pins that BEADS_CEILING_DIRECTORIES
// ends every FindBeadsDir-style walk below the ceiling, so a .beads at or
// above it is never found.
func TestAncestorDirWalkStopsBelowBeadsCeiling(t *testing.T) {
	sandbox := t.TempDir()
	ceilingDir := filepath.Join(sandbox, "ceiling")
	start := filepath.Join(ceilingDir, "project", "nested")
	if err := os.MkdirAll(start, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(sandbox, "elsewhere"))
	t.Setenv(ceiling.EnvVar, ceilingDir)

	var got []string
	walk := NewAncestorDirWalk(start, start)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		got = append(got, dir)
	}
	want := []string{
		canonicalizeAncestorWalkPath(start),
		canonicalizeAncestorWalkPath(filepath.Join(ceilingDir, "project")),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walk yielded %q, want %q", got, want)
	}
}

// TestAncestorDirWalkYieldsFilesystemRoot pins the documented choice that the
// walk includes the filesystem root. Most of the hand-rolled loops this type
// replaced stopped before "/"; the unified walk does not, so the behavior is
// deliberate and must not flip silently.
func TestAncestorDirWalkYieldsFilesystemRoot(t *testing.T) {
	sandbox := t.TempDir()
	start := filepath.Join(sandbox, "project", "nested")
	if err := os.MkdirAll(start, 0o755); err != nil {
		t.Fatal(err)
	}
	// Point the ceiling somewhere off this walk so it can reach the root, and
	// lift any BEADS_CEILING_DIRECTORIES the test runner set.
	t.Setenv("TMPDIR", filepath.Join(sandbox, "tmp"))
	t.Setenv(ceiling.EnvVar, "")

	fsRoot := canonicalizeAncestorWalkPath(start)
	for {
		parent := filepath.Dir(fsRoot)
		if parent == fsRoot {
			break
		}
		fsRoot = parent
	}

	last := ""
	// The walk must terminate at the root; bound the loop so a regression
	// reports a failure instead of hanging until the package timeout.
	const maxDepth = 256
	steps := 0
	walk := NewAncestorDirWalk(start, start)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		last = dir
		if steps++; steps > maxDepth {
			t.Fatalf("walk did not terminate after %d directories, last %q", maxDepth, last)
		}
	}
	if last != fsRoot {
		t.Errorf("last yielded directory = %q, want the filesystem root %q", last, fsRoot)
	}
}

// TestFindBeadsDirValidatesBeadsDirEnv verifies that BEADS_DIR env var
// is validated for project files (bd-420)
func TestFindBeadsDirValidatesBeadsDirEnv(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()

	// Create temp directory with only daemon registry files
	tmpDir, err := os.MkdirTemp("", "beads-env-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	if err := os.WriteFile(filepath.Join(tmpDir, "registry.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	// Set BEADS_DIR to daemon-only directory
	os.Setenv("BEADS_DIR", tmpDir)

	// Should NOT return the daemon-only directory
	result := FindBeadsDir()
	if result != "" {
		resultResolved, _ := filepath.EvalSymlinks(result)
		tmpDirResolved, _ := filepath.EvalSymlinks(tmpDir)
		if resultResolved == tmpDirResolved {
			t.Errorf("FindBeadsDir() should skip BEADS_DIR with only daemon files, got %q", result)
		}
	}

	// Now add a project file
	if err := os.WriteFile(filepath.Join(tmpDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Should now return the directory
	result = FindBeadsDir()
	if result == "" {
		t.Error("FindBeadsDir() should return BEADS_DIR with project files")
	}
}

func TestFindBeadsDirPrefersBranchWorktreeForDetachedCommitBEADS_DIR(t *testing.T) {
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()

	detachedBeadsDir, mainBeadsDir, _ := setupDetachedCommitBeadsWorktree(t)
	os.Setenv("BEADS_DIR", detachedBeadsDir)

	result := FindBeadsDir()

	resultResolved, _ := filepath.EvalSymlinks(result)
	mainResolved, _ := filepath.EvalSymlinks(mainBeadsDir)

	if resultResolved != mainResolved {
		t.Errorf("FindBeadsDir() = %q, want stable branch worktree %q", result, mainBeadsDir)
	}
}

func TestFindDatabasePathPrefersBranchWorktreeForDetachedCommitBEADS_DIR(t *testing.T) {
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DB")

	detachedBeadsDir, _, mainDoltDir := setupDetachedCommitBeadsWorktree(t)
	os.Setenv("BEADS_DIR", detachedBeadsDir)

	result := FindDatabasePath()

	resultResolved, _ := filepath.EvalSymlinks(result)
	mainResolved, _ := filepath.EvalSymlinks(mainDoltDir)

	if resultResolved != mainResolved {
		t.Errorf("FindDatabasePath() = %q, want stable branch worktree db %q", result, mainDoltDir)
	}
}

func TestFindDatabasePathHomeDefault(t *testing.T) {
	// This test verifies that if no database is found, it falls back to home directory
	// We can't reliably test this without modifying the home directory, so we'll skip
	// creating the file and just verify the function doesn't crash

	originalEnv := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DB", originalEnv)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()

	os.Unsetenv("BEADS_DB")

	// Create an empty temp directory and cd to it
	tmpDir, err := os.MkdirTemp("", "beads-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	t.Chdir(tmpDir)

	// Call FindDatabasePath - it might return home dir default or empty string
	result := FindDatabasePath()

	// If result is not empty, verify it contains .beads
	if result != "" && !filepath.IsAbs(result) {
		t.Errorf("Expected absolute path or empty string, got '%s'", result)
	}
}

func setupDetachedCommitBeadsWorktree(t *testing.T) (string, string, string) {
	t.Helper()

	tmpDir := t.TempDir()
	storeDir := filepath.Join(tmpDir, "store")
	bareDir := filepath.Join(storeDir, ".bare")
	mainWorktreeDir := filepath.Join(storeDir, "refs", "heads", "main")

	if err := os.MkdirAll(filepath.Dir(mainWorktreeDir), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init", "--bare", bareDir)
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}
	// Ensure HEAD points to main regardless of init.defaultBranch setting.
	// Without this, worktree add -b main fails on systems where the default
	// branch is not "main". Fix inspired by PR #2565 (cwalv).
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "symbolic-ref", "HEAD", "refs/heads/main")

	// A bare repo starts with no commits, so HEAD is invalid. Create an
	// initial empty commit so "git worktree add -b main" can succeed.
	// We use plumbing commands since "git commit" requires a worktree.
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "config", "user.email", "test@example.com")
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "config", "user.name", "Test User")
	emptyTree := runGitInDir(t, tmpDir, "--git-dir", bareDir, "hash-object", "-t", "tree", "/dev/null")
	initCommit := runGitInDir(t, tmpDir, "--git-dir", bareDir, "commit-tree", "-m", "Initial commit", emptyTree)
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "update-ref", "HEAD", initCommit)

	runGitInDir(t, tmpDir, "--git-dir", bareDir, "worktree", "add", mainWorktreeDir, "main")

	mainBeadsDir := filepath.Join(mainWorktreeDir, ".beads")
	mainDoltDir := filepath.Join(mainBeadsDir, "dolt")
	if err := os.MkdirAll(mainDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	head := runGitInDir(t, mainWorktreeDir, "rev-parse", "HEAD")
	detachedWorktreeDir := filepath.Join(storeDir, "refs", "commits", head)
	if err := os.MkdirAll(filepath.Dir(detachedWorktreeDir), 0755); err != nil {
		t.Fatal(err)
	}

	runGitInDir(t, tmpDir, "--git-dir", bareDir, "worktree", "add", "--detach", detachedWorktreeDir, head)

	return filepath.Join(detachedWorktreeDir, ".beads"), mainBeadsDir, mainDoltDir
}

func setupRegularWorktreeRepo(t *testing.T) (string, string) {
	t.Helper()

	tmpDir := t.TempDir()
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	worktreeDir := filepath.Join(tmpDir, "worktree")

	if err := os.MkdirAll(mainRepoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runGitInDir(t, mainRepoDir, "init")
	runGitInDir(t, mainRepoDir, "config", "user.email", "test@example.com")
	runGitInDir(t, mainRepoDir, "config", "user.name", "Test User")

	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, mainRepoDir, "add", "README.md")
	runGitInDir(t, mainRepoDir, "commit", "-m", "Initial commit")
	runGitInDir(t, mainRepoDir, "worktree", "add", worktreeDir, "HEAD")

	return mainRepoDir, worktreeDir
}

// noAutoMaintenance keeps a fixture's git commit from starting the detached
// "git maintenance run --auto" (gc --auto on git before 2.29). Its worktree-prune
// task removes a worktree admin dir that has neither gitdir nor locked yet, which
// is exactly the window between "git worktree add"'s mkdir and its locked write,
// so a later "git worktree add" in the same repo can die with "could not open
// .git/worktrees/<name>/locked for writing". Seen on ubuntu-latest with git 2.55.0.
var noAutoMaintenance = []string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}

// gitCommand builds a git command for a fixture with noAutoMaintenance applied.
func gitCommand(args ...string) *exec.Cmd {
	return exec.Command("git", append(append([]string{}, noAutoMaintenance...), args...)...)
}

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := gitCommand(args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %v\n%s", args, dir, err, output)
	}

	return strings.TrimSpace(string(output))
}

func setupBareParentWorktree(t *testing.T) (string, string) {
	t.Helper()

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "repo.git")
	mainWorktreeDir := filepath.Join(tmpDir, "main")
	featureWorktreeDir := filepath.Join(tmpDir, "feature")

	runGitInDir(t, tmpDir, "init", "--bare", bareDir)
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "config", "user.email", "test@example.com")
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "config", "user.name", "Test User")
	emptyTree := runGitInDir(t, tmpDir, "--git-dir", bareDir, "hash-object", "-t", "tree", "/dev/null")
	initCommit := runGitInDir(t, tmpDir, "--git-dir", bareDir, "commit-tree", "-m", "Initial commit", emptyTree)
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "update-ref", "HEAD", initCommit)
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "worktree", "add", mainWorktreeDir, "main")
	runGitInDir(t, mainWorktreeDir, "branch", "feature")
	runGitInDir(t, tmpDir, "--git-dir", bareDir, "worktree", "add", featureWorktreeDir, "feature")

	return bareDir, featureWorktreeDir
}

// TestFollowRedirect tests the redirect file functionality
func TestFollowRedirect(t *testing.T) {
	tests := []struct {
		name           string
		setupFunc      func(t *testing.T, tmpDir string) (stubDir, targetDir string)
		expectRedirect bool
	}{
		{
			name: "no redirect file - returns original",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				beadsDir := filepath.Join(tmpDir, ".beads")
				if err := os.MkdirAll(beadsDir, 0755); err != nil {
					t.Fatal(err)
				}
				return beadsDir, ""
			},
			expectRedirect: false,
		},
		{
			name: "relative path redirect",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				// Create stub .beads with redirect
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Create target .beads directory
				targetDir := filepath.Join(tmpDir, "actual", ".beads")
				if err := os.MkdirAll(targetDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(targetDir, "beads.db"), []byte{}, 0644); err != nil {
					t.Fatal(err)
				}

				// Write redirect file with relative path
				redirectPath := filepath.Join(stubDir, "redirect")
				if err := os.WriteFile(redirectPath, []byte("../actual/.beads\n"), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, targetDir
			},
			expectRedirect: true,
		},
		{
			name: "absolute path redirect",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				// Create stub .beads with redirect
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Create target .beads directory
				targetDir := filepath.Join(tmpDir, "actual", ".beads")
				if err := os.MkdirAll(targetDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(targetDir, "beads.db"), []byte{}, 0644); err != nil {
					t.Fatal(err)
				}

				// Write redirect file with absolute path
				redirectPath := filepath.Join(stubDir, "redirect")
				if err := os.WriteFile(redirectPath, []byte(targetDir+"\n"), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, targetDir
			},
			expectRedirect: true,
		},
		{
			name: "redirect with comments",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				// Create stub .beads with redirect
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Create target .beads directory
				targetDir := filepath.Join(tmpDir, "actual", ".beads")
				if err := os.MkdirAll(targetDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(targetDir, "beads.db"), []byte{}, 0644); err != nil {
					t.Fatal(err)
				}

				// Write redirect file with comments
				redirectPath := filepath.Join(stubDir, "redirect")
				content := "# Redirect to actual beads location\n# This is a workspace redirect\n" + targetDir + "\n"
				if err := os.WriteFile(redirectPath, []byte(content), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, targetDir
			},
			expectRedirect: true,
		},
		{
			name: "redirect to non-existent directory - returns original",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Write redirect to non-existent path
				redirectPath := filepath.Join(stubDir, "redirect")
				if err := os.WriteFile(redirectPath, []byte("/nonexistent/path/.beads\n"), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, ""
			},
			expectRedirect: false, // Should fall back to original
		},
		{
			name: "empty redirect file - returns original",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Write empty redirect file
				redirectPath := filepath.Join(stubDir, "redirect")
				if err := os.WriteFile(redirectPath, []byte(""), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, ""
			},
			expectRedirect: false,
		},
		{
			name: "redirect file with only comments - returns original",
			setupFunc: func(t *testing.T, tmpDir string) (string, string) {
				stubDir := filepath.Join(tmpDir, "project", ".beads")
				if err := os.MkdirAll(stubDir, 0755); err != nil {
					t.Fatal(err)
				}

				// Write redirect file with only comments
				redirectPath := filepath.Join(stubDir, "redirect")
				if err := os.WriteFile(redirectPath, []byte("# Just a comment\n# Another comment\n"), 0644); err != nil {
					t.Fatal(err)
				}

				return stubDir, ""
			},
			expectRedirect: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir, err := os.MkdirTemp("", "beads-redirect-test-*")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(tmpDir)

			stubDir, targetDir := tt.setupFunc(t, tmpDir)

			result := FollowRedirect(stubDir)

			// Resolve symlinks for comparison (macOS uses /private/var)
			resultResolved, _ := filepath.EvalSymlinks(result)
			stubResolved, _ := filepath.EvalSymlinks(stubDir)

			if tt.expectRedirect {
				targetResolved, _ := filepath.EvalSymlinks(targetDir)
				if resultResolved != targetResolved {
					t.Errorf("FollowRedirect() = %q, want %q", result, targetDir)
				}
			} else {
				if resultResolved != stubResolved {
					t.Errorf("FollowRedirect() = %q, want original %q", result, stubDir)
				}
			}
		})
	}
}

// captureStderr redirects os.Stderr for the duration of fn and returns
// whatever was written to it.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("closing stderr pipe writer: %v", err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	return buf.String()
}

// TestFollowRedirect_IgnoresInvalidTarget is a regression test for
// gastownhall/beads#4692: a redirect whose target directory exists but has
// no metadata.json and no recognizable database is ignored (the source dir
// is returned unchanged) and a warning naming both paths is emitted once on
// stderr. docs/reference/advanced.md ("Database Redirects") documents this
// contract: "The target directory must exist and contain a valid database."
func TestFollowRedirect_IgnoresInvalidTarget(t *testing.T) {
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")

	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	sourceDir := filepath.Join(tmpDir, "worktree", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(tmpDir, "empty-target", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	// targetDir exists but has no metadata.json and no database.

	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var result string
	stderr := captureStderr(t, func() {
		result = FollowRedirect(sourceDir)
	})

	resultResolved, _ := filepath.EvalSymlinks(result)
	sourceResolved, _ := filepath.EvalSymlinks(sourceDir)
	if resultResolved != sourceResolved {
		t.Errorf("FollowRedirect() = %q, want source dir %q (invalid target should be ignored)", result, sourceDir)
	}
	if !strings.Contains(stderr, "no database or metadata.json") {
		t.Errorf("expected an invalid-target warning on stderr, got: %q", stderr)
	}
	if !strings.Contains(stderr, sourceDir) || !strings.Contains(stderr, targetDir) {
		t.Errorf("expected warning to name both source and target paths, got: %q", stderr)
	}
}

// TestFollowRedirect_FollowsWhenTargetHasDatabase documents that a redirect
// to a target with a recognizable database (no metadata.json) is followed as
// before -- the #4692 guard is about missing databases, not about source
// mode.
func TestFollowRedirect_FollowsWhenTargetHasDatabase(t *testing.T) {
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")

	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	sourceDir := filepath.Join(tmpDir, "worktree", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	// No metadata.json in source (the common worktree-redirect-to-rig-root
	// pattern).

	targetDir := filepath.Join(tmpDir, "rig", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	result := FollowRedirect(sourceDir)

	resultResolved, _ := filepath.EvalSymlinks(result)
	targetResolved, _ := filepath.EvalSymlinks(targetDir)
	if resultResolved != targetResolved {
		t.Errorf("FollowRedirect() = %q, want target dir %q", result, targetDir)
	}
}

// TestFollowRedirect_ServerModeSourceStillFollowsValidTarget is the
// regression test for the cross-vendor review finding on this fix: a
// server-mode source rig redirecting to a differently-configured, valid
// shared Gas Town root (the fb51196f7 / docs "Database Redirects" topology)
// must still be FOLLOWED. "Source is server-mode" must never, by itself,
// cause a redirect to be ignored -- only target validity does.
func TestFollowRedirect_ServerModeSourceStillFollowsValidTarget(t *testing.T) {
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")

	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	sourceDir := filepath.Join(tmpDir, "lola", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, sourceDir, &configfile.Config{
		DoltMode:     "server",
		DoltDatabase: "lola",
	})

	targetDir := filepath.Join(tmpDir, "town", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, targetDir, &configfile.Config{
		DoltMode:     "server",
		DoltDatabase: "hq",
	})

	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	result := FollowRedirect(sourceDir)

	resultResolved, _ := filepath.EvalSymlinks(result)
	targetResolved, _ := filepath.EvalSymlinks(targetDir)
	if resultResolved != targetResolved {
		t.Errorf("FollowRedirect() = %q, want target dir %q (server-mode source must still follow a valid redirect)", result, targetDir)
	}
}

// TestFindDatabasePathWithRedirect tests that FindDatabasePath follows redirects
func TestFindDatabasePathWithRedirect(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temp directory structure
	tmpDir, err := os.MkdirTemp("", "beads-redirect-finddb-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Create stub .beads with redirect
	stubDir := filepath.Join(tmpDir, "project", ".beads")
	if err := os.MkdirAll(stubDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create target .beads directory with actual dolt database
	targetDir := filepath.Join(tmpDir, "actual", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	targetDolt := filepath.Join(targetDir, "dolt")
	if err := os.MkdirAll(targetDolt, 0755); err != nil {
		t.Fatal(err)
	}

	// Write redirect file
	redirectPath := filepath.Join(stubDir, "redirect")
	if err := os.WriteFile(redirectPath, []byte("../actual/.beads\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Change to project directory
	projectDir := filepath.Join(tmpDir, "project")
	t.Chdir(projectDir)

	// FindDatabasePath should follow the redirect
	result := FindDatabasePath()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	targetDoltResolved, _ := filepath.EvalSymlinks(targetDolt)

	if resultResolved != targetDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want %q (via redirect)", result, targetDolt)
	}
}

// TestFindBeadsDirWithRedirect tests that FindBeadsDir follows redirects
func TestFindBeadsDirWithRedirect(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temp directory structure
	tmpDir, err := os.MkdirTemp("", "beads-redirect-finddir-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Create stub .beads with redirect
	stubDir := filepath.Join(tmpDir, "project", ".beads")
	if err := os.MkdirAll(stubDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create target .beads directory with project files
	targetDir := filepath.Join(tmpDir, "actual", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "metadata.json"), []byte(`{"database":"dolt"}`), 0644); err != nil {
		t.Fatal(err)
	}

	// Write redirect file
	redirectPath := filepath.Join(stubDir, "redirect")
	if err := os.WriteFile(redirectPath, []byte("../actual/.beads\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Change to project directory
	projectDir := filepath.Join(tmpDir, "project")
	t.Chdir(projectDir)

	// FindBeadsDir should follow the redirect
	result := FindBeadsDir()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	targetDirResolved, _ := filepath.EvalSymlinks(targetDir)

	if resultResolved != targetDirResolved {
		t.Errorf("FindBeadsDir() = %q, want %q (via redirect)", result, targetDir)
	}
}

// TestFindGitRoot_RegularRepo tests that findGitRoot returns the correct path
// in a regular git repository (not a worktree).
func TestFindGitRoot_RegularRepo(t *testing.T) {
	// Create temporary directory for our test repo
	tmpDir, err := os.MkdirTemp("", "beads-gitroot-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize a git repository
	repoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(repoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = repoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	// Configure git user for the test repo (required for commits)
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = repoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = repoDir
	_ = cmd.Run()

	// Create a subdirectory and change to it
	subDir := filepath.Join(repoDir, "sub", "nested")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(subDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// findGitRoot should return the repo root
	result := findGitRoot()

	// Resolve symlinks for comparison (macOS /var -> /private/var)
	resultResolved, _ := filepath.EvalSymlinks(result)
	repoDirResolved, _ := filepath.EvalSymlinks(repoDir)

	if resultResolved != repoDirResolved {
		t.Errorf("findGitRoot() = %q, want %q", result, repoDir)
	}
}

// TestFindGitRoot_Worktree tests that findGitRoot returns the worktree root
// (not the main repository root) when inside a git worktree. This is critical
// for bd-745 - ensuring database discovery works correctly in worktrees.
func TestFindGitRoot_Worktree(t *testing.T) {
	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-worktree-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize a git repository
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	// Configure git user for the test repo (required for commits)
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create an initial commit (required for worktree)
	dummyFile := filepath.Join(mainRepoDir, "README.md")
	if err := os.WriteFile(dummyFile, []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "README.md")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		// Clean up worktree
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Change to the worktree directory
	t.Chdir(worktreeDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// findGitRoot should return the WORKTREE root, not the main repo root
	result := findGitRoot()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	worktreeDirResolved, _ := filepath.EvalSymlinks(worktreeDir)
	mainRepoDirResolved, _ := filepath.EvalSymlinks(mainRepoDir)

	if resultResolved != worktreeDirResolved {
		t.Errorf("findGitRoot() = %q, want worktree %q (not main repo %q)", result, worktreeDir, mainRepoDir)
	}

	// Additional verification: ensure we're NOT returning the main repo
	if resultResolved == mainRepoDirResolved {
		t.Errorf("findGitRoot() returned main repo %q instead of worktree %q - worktree detection is broken!", mainRepoDir, worktreeDir)
	}
}

// TestFindGitRoot_NotGitRepo tests that findGitRoot returns an empty string
// when not inside a git repository.
func TestFindGitRoot_NotGitRepo(t *testing.T) {
	// Create temporary directory that is NOT a git repo
	tmpDir, err := os.MkdirTemp("", "beads-nogit-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	t.Chdir(tmpDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// findGitRoot should return empty string
	result := findGitRoot()

	if result != "" {
		t.Errorf("findGitRoot() = %q, want empty string (not in git repo)", result)
	}
}

// TestFindBeadsDir_Worktree tests that FindBeadsDir correctly finds the .beads
// directory within a git worktree, respecting the worktree boundary and not
// searching into the main repository. This is critical for bd-745.
func TestFindBeadsDir_Worktree(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-worktree-finddir-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repository
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	// Configure git user
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create .beads directory in main repo with a database
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(mainBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainBeadsDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Create initial commit
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Create .beads directory in worktree with its own database
	worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
	if err := os.MkdirAll(worktreeBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeBeadsDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Change to worktree
	t.Chdir(worktreeDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// FindBeadsDir should find the worktree's own .beads when it has project files (GH#2190)
	result := FindBeadsDir()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	worktreeBeadsDirResolved, _ := filepath.EvalSymlinks(worktreeBeadsDir)

	if resultResolved != worktreeBeadsDirResolved {
		t.Errorf("FindBeadsDir() = %q, want worktree .beads %q (separate-DB mode)", result, worktreeBeadsDir)
	}
}

// TestFindBeadsDir_WorktreeRedirectOverride tests that when a worktree has its
// own .beads/redirect, it takes priority over the main repo's .beads directory.
// This enables per-worktree topic selection via timvisher_EXP_bd_topics set.
func TestFindBeadsDir_WorktreeRedirectOverride(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-worktree-redirect-override-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repository with .beads containing project files
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create .beads in main repo with project files (would normally win)
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(mainBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainBeadsDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Create initial commit
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create an external topic .beads directory (the redirect target)
	topicBeadsDir := filepath.Join(tmpDir, "topics", "my-topic", ".beads")
	if err := os.MkdirAll(topicBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicBeadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_database":"beads_my_topic"}`), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Create .beads/redirect in the worktree pointing to the external topic
	worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
	if err := os.MkdirAll(worktreeBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Resolve symlinks for the redirect target (macOS /private/var)
	topicBeadsDirResolved, _ := filepath.EvalSymlinks(topicBeadsDir)
	if err := os.WriteFile(filepath.Join(worktreeBeadsDir, "redirect"), []byte(topicBeadsDirResolved+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Change to worktree
	t.Chdir(worktreeDir)
	git.ResetCaches()

	// FindBeadsDir should follow the worktree redirect, NOT use main repo's .beads
	result := FindBeadsDir()

	resultResolved, _ := filepath.EvalSymlinks(result)
	mainBeadsDirResolved, _ := filepath.EvalSymlinks(mainBeadsDir)

	if resultResolved == mainBeadsDirResolved {
		t.Errorf("FindBeadsDir() = main repo .beads %q, want topic .beads %q (worktree redirect should override)", result, topicBeadsDirResolved)
	}

	if resultResolved != topicBeadsDirResolved {
		t.Errorf("FindBeadsDir() = %q, want topic .beads %q (via worktree redirect)", result, topicBeadsDirResolved)
	}
}

// TestFindDatabasePath_WorktreeRedirectOverride tests that findDatabaseInTree
// follows a worktree's .beads/redirect before falling back to the main repo.
// This is the database-discovery counterpart of TestFindBeadsDir_WorktreeRedirectOverride.
func TestFindDatabasePath_WorktreeRedirectOverride(t *testing.T) {
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	tmpDir, err := os.MkdirTemp("", "beads-db-worktree-redirect-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repo with a .beads database
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Main repo has a dolt database (would normally win)
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	mainDoltDir := filepath.Join(mainBeadsDir, "dolt")
	if err := os.MkdirAll(mainDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create external topic .beads with its own dolt database
	topicBeadsDir := filepath.Join(tmpDir, "topics", "my-topic", ".beads")
	topicDoltDir := filepath.Join(topicBeadsDir, "dolt")
	if err := os.MkdirAll(topicDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Create .beads/redirect in the worktree pointing to the topic
	worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
	if err := os.MkdirAll(worktreeBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	topicBeadsDirResolved, _ := filepath.EvalSymlinks(topicBeadsDir)
	if err := os.WriteFile(filepath.Join(worktreeBeadsDir, "redirect"), []byte(topicBeadsDirResolved+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(worktreeDir)
	git.ResetCaches()

	result := FindDatabasePath()

	mainDoltResolved, _ := filepath.EvalSymlinks(mainDoltDir)
	topicDoltResolved, _ := filepath.EvalSymlinks(topicDoltDir)

	if result == "" {
		t.Fatal("FindDatabasePath() returned empty, want topic dolt path")
	}

	resultResolved, _ := filepath.EvalSymlinks(result)
	if resultResolved == mainDoltResolved {
		t.Errorf("FindDatabasePath() = main repo dolt %q, want topic dolt %q (worktree redirect should override)", result, topicDoltResolved)
	}
	if resultResolved != topicDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want topic dolt %q (via worktree redirect)", result, topicDoltResolved)
	}
}

// TestFindBeadsDir_SiblingWorktree tests that FindBeadsDir does not escape past
// the worktree boundary when the worktree is a sibling of the main repo (not a
// child). This is the regression test for GH#1653.
func TestFindBeadsDir_SiblingWorktree(t *testing.T) {
	// Save original state
	originalEnv := os.Getenv("BEADS_DIR")
	defer func() {
		if originalEnv != "" {
			os.Setenv("BEADS_DIR", originalEnv)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
	}()
	os.Unsetenv("BEADS_DIR")

	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-sibling-worktree-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Resolve symlinks (macOS /var -> /private/var)
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	// Structure: tmpDir/main-repo  (git repo with .beads/)
	//            tmpDir/sibling-wt (worktree, sibling of main-repo)
	//            tmpDir/.beads/    (UNRELATED beads dir that should NOT be found)

	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create .beads in main repo
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(mainBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainBeadsDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Initial commit
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create sibling worktree (NOT a child of main-repo)
	siblingDir := filepath.Join(tmpDir, "sibling-wt")
	cmd = exec.Command("git", "worktree", "add", siblingDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", siblingDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Remove worktree's .beads/ (came from checkout) so it must fall back to main repo
	// This simulates the real-world case where .beads is in .gitignore
	_ = os.RemoveAll(filepath.Join(siblingDir, ".beads"))

	// Create an UNRELATED .beads/ in the parent directory (tmpDir)
	// Before the fix, the walk would escape past worktreeRoot and find this
	unrelatedBeadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(unrelatedBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedBeadsDir, "beads.db"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	// Change to the sibling worktree
	t.Chdir(siblingDir)
	git.ResetCaches()

	result := FindBeadsDir()

	resultResolved, _ := filepath.EvalSymlinks(result)
	mainBeadsDirResolved, _ := filepath.EvalSymlinks(mainBeadsDir)
	unrelatedResolved, _ := filepath.EvalSymlinks(unrelatedBeadsDir)

	// Should find main repo's .beads (via the mainRepoRoot check in step 2)
	if resultResolved != mainBeadsDirResolved {
		t.Errorf("FindBeadsDir() = %q, want main repo .beads %q", result, mainBeadsDir)
	}

	// Must NOT find the unrelated parent .beads
	if resultResolved == unrelatedResolved {
		t.Errorf("FindBeadsDir() escaped worktree boundary and found unrelated %q", unrelatedBeadsDir)
	}
}

// TestFindDatabasePath_Worktree tests that FindDatabasePath correctly finds the
// shared database in the main repository when a worktree does NOT have its own
// .beads directory. This is the key test for bd-745 - worktrees should share
// the same .beads database when the worktree has no separate-DB init.
func TestFindDatabasePath_Worktree(t *testing.T) {
	// Save original state
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DIR")
	os.Unsetenv("BEADS_DB")

	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-worktree-finddb-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repository
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	// Configure git user
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create .beads directory in main repo with dolt database
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(mainBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	mainDoltDir := filepath.Join(mainBeadsDir, "dolt")
	if err := os.MkdirAll(mainDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create initial commit
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Remove worktree's .beads/ (came from checkout) so it falls back to main repo
	// This simulates the real-world case where .beads is in .gitignore
	_ = os.RemoveAll(filepath.Join(worktreeDir, ".beads"))

	// Change to worktree subdirectory
	worktreeSubDir := filepath.Join(worktreeDir, "sub", "nested")
	if err := os.MkdirAll(worktreeSubDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(worktreeSubDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// FindDatabasePath should find the main repo's shared database
	result := FindDatabasePath()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	mainDoltResolved, _ := filepath.EvalSymlinks(mainDoltDir)

	if resultResolved != mainDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want main repo shared db %q", result, mainDoltDir)
	}
}

// TestFindDatabasePath_WorktreeSeparateDB tests that FindDatabasePath correctly
// finds the worktree's own .beads database when the worktree has been bd-init'd
// with its own separate database (no redirect file). This is the fix for GH#2190.
func TestFindDatabasePath_WorktreeSeparateDB(t *testing.T) {
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DIR")
	os.Unsetenv("BEADS_DB")

	tmpDir, err := os.MkdirTemp("", "beads-worktree-separatedb-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repository with its own .beads
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Main repo .beads with dolt database
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(filepath.Join(mainBeadsDir, "dolt"), 0755); err != nil {
		t.Fatal(err)
	}

	// Create initial commit (don't commit .beads - it's normally in .gitignore)
	if err := os.WriteFile(filepath.Join(mainRepoDir, ".gitignore"), []byte(".beads/\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create a worktree
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Simulate "bd init" in the worktree: create .beads with its own dolt database
	worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
	worktreeDoltDir := filepath.Join(worktreeBeadsDir, "dolt")
	if err := os.MkdirAll(worktreeDoltDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeBeadsDir, "metadata.json"),
		[]byte(`{"backend":"dolt","dolt_database":"beads_worktree"}`), 0644); err != nil {
		t.Fatal(err)
	}

	// Change to worktree
	t.Chdir(worktreeDir)
	git.ResetCaches()

	// FindDatabasePath should find the worktree's own database, NOT the main repo's
	result := FindDatabasePath()

	resultResolved, _ := filepath.EvalSymlinks(result)
	worktreeDoltResolved, _ := filepath.EvalSymlinks(worktreeDoltDir)
	mainDoltResolved, _ := filepath.EvalSymlinks(filepath.Join(mainBeadsDir, "dolt"))

	if resultResolved == mainDoltResolved {
		t.Errorf("FindDatabasePath() = main repo db %q, want worktree db %q (separate-DB mode)", result, worktreeDoltDir)
	}

	if resultResolved != worktreeDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want worktree db %q (separate-DB mode)", result, worktreeDoltDir)
	}
}

// TestFindDatabasePath_WorktreeNoLocalDB tests that when a worktree does NOT have
// its own .beads directory, FindDatabasePath finds the shared database in the main
// repository. This tests the "shared database" behavior for worktrees.
func TestFindDatabasePath_WorktreeNoLocalDB(t *testing.T) {
	// Save original state
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DIR")
	os.Unsetenv("BEADS_DB")

	// Create temporary directory for our test
	tmpDir, err := os.MkdirTemp("", "beads-worktree-nodb-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize main git repository
	mainRepoDir := filepath.Join(tmpDir, "main-repo")
	if err := os.MkdirAll(mainRepoDir, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("git", "init")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Skipf("git not available: %v", err)
	}

	// Configure git user
	cmd = exec.Command("git", "config", "user.email", "test@example.com")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = exec.Command("git", "config", "user.name", "Test User")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()

	// Create .beads directory in main repo with dolt database
	mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
	if err := os.MkdirAll(mainBeadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	mainDoltDir := filepath.Join(mainBeadsDir, "dolt")
	if err := os.MkdirAll(mainDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create initial commit
	if err := os.WriteFile(filepath.Join(mainRepoDir, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = mainRepoDir
	_ = cmd.Run()
	cmd = gitCommand("commit", "-m", "Initial commit")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git commit failed: %v", err)
	}

	// Create a worktree WITHOUT a .beads directory
	worktreeDir := filepath.Join(tmpDir, "worktree")
	cmd = exec.Command("git", "worktree", "add", worktreeDir, "HEAD")
	cmd.Dir = mainRepoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git worktree add failed: %v", err)
	}
	defer func() {
		cmd := exec.Command("git", "worktree", "remove", worktreeDir)
		cmd.Dir = mainRepoDir
		_ = cmd.Run()
	}()

	// Note: We do NOT create .beads in the worktree
	// The worktree got .beads from the commit, so we need to remove it
	worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
	if err := os.RemoveAll(worktreeBeadsDir); err != nil {
		// May not exist, that's fine
	}

	// Change to worktree
	t.Chdir(worktreeDir)
	git.ResetCaches() // Reset after chdir for caching tests

	// FindDatabasePath should find the main repo's shared database
	result := FindDatabasePath()

	// Resolve symlinks for comparison
	resultResolved, _ := filepath.EvalSymlinks(result)
	mainDoltResolved, _ := filepath.EvalSymlinks(mainDoltDir)

	if resultResolved != mainDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want main repo shared db %q", result, mainDoltDir)
	}
}

// writeMetadataJSON writes a metadata.json file to the given .beads directory.
func writeMetadataJSON(t *testing.T, beadsDir string, cfg *configfile.Config) {
	t.Helper()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal metadata.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatalf("failed to write metadata.json: %v", err)
	}
}

// TestResolveRedirect_PreservesSourceDatabase tests that ResolveRedirect captures
// the source rig's dolt_database from metadata.json before following a redirect.
// When a source directory has a redirect to a shared directory with a different
// dolt_database, the source database name must be preserved.
func TestResolveRedirect_PreservesSourceDatabase(t *testing.T) {
	tmpDir := t.TempDir()
	// Resolve symlinks for macOS /private/var path consistency
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	// Create source .beads with dolt_database: "lola"
	sourceDir := filepath.Join(tmpDir, "lola", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, sourceDir, &configfile.Config{
		Database:     "beads.db",
		DoltMode:     "server",
		DoltDatabase: "lola",
	})

	// Create target (shared) .beads with dolt_database: "hq"
	targetDir := filepath.Join(tmpDir, "town", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, targetDir, &configfile.Config{
		Database:     "beads.db",
		DoltMode:     "server",
		DoltDatabase: "hq",
	})

	// Write redirect from source to target
	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	info := ResolveRedirect(sourceDir)

	// Verify redirect was followed
	if !info.WasRedirected {
		t.Error("expected WasRedirected=true")
	}

	// Verify source database is preserved
	if info.SourceDatabase != "lola" {
		t.Errorf("SourceDatabase = %q, want %q", info.SourceDatabase, "lola")
	}

	// Verify source and target dirs are correct
	sourceResolved, _ := filepath.EvalSymlinks(sourceDir)
	targetResolved, _ := filepath.EvalSymlinks(targetDir)
	infoSourceResolved, _ := filepath.EvalSymlinks(info.SourceDir)
	infoTargetResolved, _ := filepath.EvalSymlinks(info.TargetDir)

	if infoSourceResolved != sourceResolved {
		t.Errorf("SourceDir = %q, want %q", info.SourceDir, sourceDir)
	}
	if infoTargetResolved != targetResolved {
		t.Errorf("TargetDir = %q, want %q", info.TargetDir, targetDir)
	}
}

// TestResolveRedirect_NoRedirect tests that ResolveRedirect works correctly when
// there is no redirect file (source and target are the same).
func TestResolveRedirect_NoRedirect(t *testing.T) {
	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, beadsDir, &configfile.Config{
		Database:     "beads.db",
		DoltDatabase: "mydb",
	})

	info := ResolveRedirect(beadsDir)

	if info.WasRedirected {
		t.Error("expected WasRedirected=false when no redirect file exists")
	}
	if info.SourceDatabase != "mydb" {
		t.Errorf("SourceDatabase = %q, want %q", info.SourceDatabase, "mydb")
	}

	beadsDirResolved, _ := filepath.EvalSymlinks(beadsDir)
	infoSourceResolved, _ := filepath.EvalSymlinks(info.SourceDir)
	infoTargetResolved, _ := filepath.EvalSymlinks(info.TargetDir)

	if infoSourceResolved != beadsDirResolved {
		t.Errorf("SourceDir = %q, want %q", info.SourceDir, beadsDir)
	}
	if infoTargetResolved != beadsDirResolved {
		t.Errorf("TargetDir = %q, want same as source %q when no redirect", info.TargetDir, beadsDir)
	}
}

// TestResolveRedirect_NoSourceMetadata tests that ResolveRedirect handles a source
// directory with no metadata.json (SourceDatabase should be empty).
func TestResolveRedirect_NoSourceMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	sourceDir := filepath.Join(tmpDir, "rig", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	// No metadata.json in source

	targetDir := filepath.Join(tmpDir, "town", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, targetDir, &configfile.Config{
		Database:     "beads.db",
		DoltDatabase: "hq",
	})

	// Write redirect from source to target
	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	info := ResolveRedirect(sourceDir)

	if !info.WasRedirected {
		t.Error("expected WasRedirected=true")
	}
	if info.SourceDatabase != "" {
		t.Errorf("SourceDatabase = %q, want empty string when no source metadata", info.SourceDatabase)
	}
}

// TestResolveRedirect_SourceHasNoDoltDatabase tests that ResolveRedirect handles
// a source whose metadata.json exists but has no dolt_database field.
func TestResolveRedirect_SourceHasNoDoltDatabase(t *testing.T) {
	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	sourceDir := filepath.Join(tmpDir, "rig", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Source metadata has no dolt_database
	writeMetadataJSON(t, sourceDir, &configfile.Config{
		Database: "beads.db",
	})

	targetDir := filepath.Join(tmpDir, "town", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, targetDir, &configfile.Config{
		Database:     "beads.db",
		DoltDatabase: "hq",
	})

	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	info := ResolveRedirect(sourceDir)

	if !info.WasRedirected {
		t.Error("expected WasRedirected=true")
	}
	// No dolt_database in source => SourceDatabase should be empty
	// This means the target's dolt_database will be used (no override)
	if info.SourceDatabase != "" {
		t.Errorf("SourceDatabase = %q, want empty string when source has no dolt_database", info.SourceDatabase)
	}
}

// TestResolveRedirect_SourceDatabaseAvailableForRouting tests that ResolveRedirect
// captures the source database so callers (like routing code) can set the env var.
// The env var is NOT set by FollowRedirect itself (that caused hangs from circular
// configfile.Load calls). Instead, routing callers use ResolveRedirect and set
// BEADS_DOLT_SERVER_DATABASE explicitly.
func TestResolveRedirect_SourceDatabaseAvailableForRouting(t *testing.T) {
	tmpDir := t.TempDir()
	tmpDir, _ = filepath.EvalSymlinks(tmpDir)

	// Create source .beads with dolt_database: "lola"
	sourceDir := filepath.Join(tmpDir, "lola", ".beads")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, sourceDir, &configfile.Config{
		DoltDatabase: "lola",
	})

	// Create target (shared) .beads with dolt_database: "hq"
	targetDir := filepath.Join(tmpDir, "town", ".beads")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeMetadataJSON(t, targetDir, &configfile.Config{
		DoltDatabase: "hq",
	})

	// Write redirect
	if err := os.WriteFile(filepath.Join(sourceDir, "redirect"), []byte(targetDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	info := ResolveRedirect(sourceDir)

	// Source database should be available for routing callers to use
	if info.SourceDatabase != "lola" {
		t.Errorf("SourceDatabase = %q, want %q", info.SourceDatabase, "lola")
	}
	if !info.WasRedirected {
		t.Error("expected WasRedirected=true")
	}
}

func TestFindBeadsDir_BareParentWorktreeFallback(t *testing.T) {
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DIR")
	os.Unsetenv("BEADS_DB")

	bareDir, worktreeDir := setupBareParentWorktree(t)
	bareBeadsDir := filepath.Join(bareDir, ".beads")
	if err := os.MkdirAll(filepath.Join(bareBeadsDir, "dolt"), 0755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(worktreeDir)
	git.ResetCaches()

	result := FindBeadsDir()
	resultResolved, _ := filepath.EvalSymlinks(result)
	bareBeadsResolved, _ := filepath.EvalSymlinks(bareBeadsDir)
	if resultResolved != bareBeadsResolved {
		t.Errorf("FindBeadsDir() = %q, want bare parent .beads %q", result, bareBeadsDir)
	}
}

func TestFindDatabasePath_BareParentWorktreeFallback(t *testing.T) {
	originalEnvDir := os.Getenv("BEADS_DIR")
	originalEnvDB := os.Getenv("BEADS_DB")
	defer func() {
		if originalEnvDir != "" {
			os.Setenv("BEADS_DIR", originalEnvDir)
		} else {
			os.Unsetenv("BEADS_DIR")
		}
		if originalEnvDB != "" {
			os.Setenv("BEADS_DB", originalEnvDB)
		} else {
			os.Unsetenv("BEADS_DB")
		}
	}()
	os.Unsetenv("BEADS_DIR")
	os.Unsetenv("BEADS_DB")

	bareDir, worktreeDir := setupBareParentWorktree(t)
	bareDoltDir := filepath.Join(bareDir, ".beads", "dolt")
	if err := os.MkdirAll(bareDoltDir, 0755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(worktreeDir)
	git.ResetCaches()

	result := FindDatabasePath()
	resultResolved, _ := filepath.EvalSymlinks(result)
	bareDoltResolved, _ := filepath.EvalSymlinks(bareDoltDir)
	if resultResolved != bareDoltResolved {
		t.Errorf("FindDatabasePath() = %q, want bare parent db %q", result, bareDoltDir)
	}
}

func TestResolveBeadsDirForRepo(t *testing.T) {
	t.Run("local beads dir preferred for plain repo path", func(t *testing.T) {
		repoDir := t.TempDir()
		localBeadsDir := filepath.Join(repoDir, ".beads")
		if err := os.MkdirAll(localBeadsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		got := ResolveBeadsDirForRepo(repoDir)
		want := utils.CanonicalizePath(localBeadsDir)
		if got != want {
			t.Fatalf("ResolveBeadsDirForRepo() = %q, want %q", got, want)
		}
	})

	t.Run("regular worktree falls back to main repo beads dir", func(t *testing.T) {
		mainRepoDir, worktreeDir := setupRegularWorktreeRepo(t)
		mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
		if err := os.MkdirAll(mainBeadsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		got := ResolveBeadsDirForRepo(worktreeDir)
		want := utils.CanonicalizePath(mainBeadsDir)
		if got != want {
			t.Fatalf("ResolveBeadsDirForRepo() = %q, want %q", got, want)
		}
	})

	t.Run("worktree local beads dir overrides shared fallback", func(t *testing.T) {
		mainRepoDir, worktreeDir := setupRegularWorktreeRepo(t)
		mainBeadsDir := filepath.Join(mainRepoDir, ".beads")
		if err := os.MkdirAll(mainBeadsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		worktreeBeadsDir := filepath.Join(worktreeDir, ".beads")
		if err := os.MkdirAll(worktreeBeadsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		got := ResolveBeadsDirForRepo(worktreeDir)
		want := utils.CanonicalizePath(worktreeBeadsDir)
		if got != want {
			t.Fatalf("ResolveBeadsDirForRepo() = %q, want %q", got, want)
		}
	})

	t.Run("no beads anywhere falls back to local repo path", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, repoDir, "init")
		runGitInDir(t, repoDir, "config", "user.email", "test@example.com")
		runGitInDir(t, repoDir, "config", "user.name", "Test User")

		got := ResolveBeadsDirForRepo(repoDir)
		want := filepath.Join(utils.CanonicalizePath(repoDir), ".beads")
		if got != want {
			t.Fatalf("ResolveBeadsDirForRepo() = %q, want %q", got, want)
		}
	})
}

func TestWorktreeFallbackBeadsDirForRepo(t *testing.T) {
	t.Run("plain repo returns empty string", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, repoDir, "init")
		runGitInDir(t, repoDir, "config", "user.email", "test@example.com")
		runGitInDir(t, repoDir, "config", "user.name", "Test User")

		got := worktreeFallbackBeadsDirForRepo(repoDir)
		if got != "" {
			t.Fatalf("worktreeFallbackBeadsDirForRepo() = %q, want empty string", got)
		}
	})

	t.Run("regular worktree uses parent repo beads dir", func(t *testing.T) {
		mainRepoDir, worktreeDir := setupRegularWorktreeRepo(t)

		got := worktreeFallbackBeadsDirForRepo(worktreeDir)
		mainRepoResolved, err := filepath.EvalSymlinks(mainRepoDir)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(mainRepoResolved, ".beads")
		if got != want {
			t.Fatalf("worktreeFallbackBeadsDirForRepo() = %q, want %q", got, want)
		}
	})

	t.Run("bare-parent worktree uses common-dir beads dir", func(t *testing.T) {
		bareDir, worktreeDir := setupBareParentWorktree(t)

		got := worktreeFallbackBeadsDirForRepo(worktreeDir)
		bareDirResolved, err := filepath.EvalSymlinks(bareDir)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(bareDirResolved, ".beads")
		if got != want {
			t.Fatalf("worktreeFallbackBeadsDirForRepo() = %q, want %q", got, want)
		}
	})
}

func TestGitPathForRepo(t *testing.T) {
	repoDir := t.TempDir()

	t.Run("empty path returns empty", func(t *testing.T) {
		if got := gitPathForRepo(repoDir, ""); got != "" {
			t.Fatalf("gitPathForRepo() = %q, want empty string", got)
		}
	})

	t.Run("relative path is resolved under repo", func(t *testing.T) {
		got := gitPathForRepo(repoDir, ".git/worktrees/feature")
		want := utils.CanonicalizePath(filepath.Join(repoDir, ".git/worktrees/feature"))
		if got != want {
			t.Fatalf("gitPathForRepo() = %q, want %q", got, want)
		}
	})

	t.Run("absolute path is canonicalized unchanged", func(t *testing.T) {
		absPath := filepath.Join(repoDir, ".git")
		got := gitPathForRepo(repoDir, absPath)
		want := utils.CanonicalizePath(absPath)
		if got != want {
			t.Fatalf("gitPathForRepo() = %q, want %q", got, want)
		}
	})
}

func TestFindBeadsDirFromIgnoresInheritedRouting(t *testing.T) {
	for _, entry := range os.Environ() {
		key := gitenv.EntryKey(entry)
		if gitenv.IsRoutingKeyForOS(key, runtime.GOOS) {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	for _, layout := range []string{"regular", "bare"} {
		t.Run(layout, func(t *testing.T) {
			setup := setupRegularWorktreeRepo
			if layout == "bare" {
				setup = setupBareParentWorktree
			}
			main, target := setup(t)
			decoyMain, decoy := setup(t)
			for _, dir := range []string{main, decoyMain} {
				if err := os.MkdirAll(filepath.Join(dir, ".beads", "dolt"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			decoyGit := runGitInDir(t, decoy, "rev-parse", "--absolute-git-dir")
			start := filepath.Join(target, "sub dir")
			if err := os.Mkdir(start, 0755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(decoy)
			t.Setenv("BEADS_DIR", filepath.Join(decoyMain, ".beads"))
			for _, name := range []string{"ordinary", "decoy", "invalid", "work_tree_only"} {
				t.Run(name, func(t *testing.T) {
					if name != "ordinary" {
						t.Setenv("GIT_WORK_TREE", decoy)
						if name != "work_tree_only" {
							gitDir := decoyGit
							if name == "invalid" {
								gitDir = filepath.Join(home, "missing git dir")
							}
							t.Setenv("GIT_DIR", gitDir)
						}
						got, err := gitOutput(start, "rev-parse", "--show-toplevel")
						if (name == "invalid" && err == nil) || (name != "invalid" && (err != nil || !utils.PathsEqual(got, decoy))) {
							t.Fatalf("inherited probe precondition: %q (%v)", got, err)
						}
					}
					before := os.Environ()
					if got := FindBeadsDirFrom(start); !utils.PathsEqual(got, filepath.Join(main, ".beads")) {
						t.Errorf("explicit discovery = %q, want selected shared .beads", got)
					}
					cwd, err := os.Getwd()
					if err != nil || !utils.PathsEqual(cwd, decoy) || !reflect.DeepEqual(before, os.Environ()) {
						t.Errorf("explicit discovery changed process directory/environment: %q (%v)", cwd, err)
					}
				})
			}
		})
	}
}

func TestSelectedBeadsCanonicalizerIgnoresInheritedRouting(t *testing.T) {
	t.Chdir(t.TempDir())
	detached, stable, database := setupDetachedCommitBeadsWorktree(t)
	_, decoy, _ := setupDetachedCommitBeadsWorktree(t)
	decoyGitDir := runGitInDir(t, filepath.Dir(decoy), "rev-parse", "--absolute-git-dir")
	decoyCommonDir := runGitInDir(t, filepath.Dir(decoy), "rev-parse", "--path-format=absolute", "--git-common-dir")
	redirect := filepath.Join(t.TempDir(), ".beads")
	if err := os.Mkdir(redirect, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(redirect, RedirectFileName), []byte(detached), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		env   map[string]string
		query []string
	}{
		{"decoy", map[string]string{"GIT_DIR": decoyGitDir}, []string{"rev-parse", "--abbrev-ref", "HEAD"}},
		{"invalid", map[string]string{"GIT_DIR": filepath.Join(t.TempDir(), "missing git dir")}, []string{"rev-parse", "--abbrev-ref", "HEAD"}},
		{"work_tree_only", map[string]string{"GIT_WORK_TREE": filepath.Dir(decoy)}, []string{"rev-parse", "--show-toplevel"}},
		{"common_dir_only", map[string]string{"GIT_COMMON_DIR": decoyCommonDir}, []string{"rev-parse", "--git-common-dir"}},
		// Linked worktrees stay non-bare regardless of core.bare; observe the config itself.
		{"inline_config", map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.bare", "GIT_CONFIG_VALUE_0": "false"}, []string{"config", "--get", "core.bare"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			t.Setenv("BEADS_DIR", detached)
			t.Setenv("BEADS_DB", "")
			// Each vector changes the generic query; selected queries keep their own context.
			inherited, inheritedErr := gitOutput(filepath.Dir(detached), tc.query...)
			selected, err := selectedBeadsGitOutput(filepath.Dir(detached), tc.query...)
			if err != nil || (tc.name == "invalid" && inheritedErr == nil) ||
				(tc.name != "invalid" && (inheritedErr != nil || inherited == selected)) {
				t.Fatalf("routing precondition: inherited=%q (%v), selected=%q (%v)", inherited, inheritedErr, selected, err)
			}
			for _, check := range []struct{ name, got, want string }{
				{"FollowRedirect", FollowRedirect(redirect), stable},
				{"FindBeadsDir", FindBeadsDir(), stable},
				{"FindDatabasePath", FindDatabasePath(), database},
			} {
				if !utils.PathsEqual(check.got, check.want) {
					t.Errorf("%s = %q, want selected stable path %q", check.name, check.got, check.want)
				}
			}
		})
	}
}

func TestSelectedBeadsCanonicalizerFallbacks(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"stable_branch", "different_head", "missing_stable"} {
		t.Run(name, func(t *testing.T) {
			detached, stable, _ := setupDetachedCommitBeadsWorktree(t)
			want := detached
			switch name {
			case "stable_branch":
				want = stable
			case "different_head":
				runGitInDir(t, filepath.Dir(stable), "commit", "--allow-empty", "-m", "Different branch head")
			case "missing_stable":
				if err := os.Rename(stable, stable+".saved"); err != nil {
					t.Fatal(err)
				}
			}
			if got := canonicalizeBeadsDirPath(want); !utils.PathsEqual(got, want) {
				t.Errorf("canonical path = %q, want unchanged %q", got, want)
			}
		})
	}
}

func TestResolveBeadsDirForRepoIgnoresInheritedRouting(t *testing.T) {
	for _, entry := range os.Environ() {
		key := gitenv.EntryKey(entry)
		if gitenv.IsRoutingKeyForOS(key, runtime.GOOS) {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME"} {
		t.Setenv(key, t.TempDir())
	}
	// Production ScrubRouting retains this explicit system-config suppression.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	targetParent, target := setupRegularWorktreeRepo(t)
	decoyParent, decoy := setupRegularWorktreeRepo(t)
	want := utils.CanonicalizePath(filepath.Join(targetParent, ".beads"))
	for _, dir := range []string{want, filepath.Join(decoyParent, ".beads")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(target, ".beads")); !os.IsNotExist(err) {
		t.Fatalf("fixture must require common-parent fallback: %v", err)
	}
	decoyGitDir := runGitInDir(t, decoy, "rev-parse", "--absolute-git-dir")
	for _, name := range []string{"decoy", "invalid_git_dir"} {
		t.Run(name, func(t *testing.T) {
			gitDir := decoyGitDir
			if name == "invalid_git_dir" {
				gitDir = filepath.Join(t.TempDir(), "missing.git")
			}
			t.Setenv("GIT_DIR", gitDir)
			t.Setenv("GIT_WORK_TREE", decoy)
			t.Setenv("GIT_COMMON_DIR", filepath.Join(decoyParent, ".git"))
			before := strings.Join(os.Environ(), "\x00")
			if got := ResolveBeadsDirForRepo(target); !utils.PathsEqual(got, want) {
				t.Errorf("ResolveBeadsDirForRepo() = %q, want target %q", got, want)
			}
			if strings.Join(os.Environ(), "\x00") != before {
				t.Error("resolver changed inherited environment")
			}
		})
	}
}

// TestFindBeadsDirFromWorktreeDoesNotAdoptUnrelatedParentProject reproduces
// GH#7782: `bd -C <linked worktree>` must resolve the worktree's own project
// (the shared .beads via git-common-dir), not a .beads that an unrelated
// ancestor folder of the worktree happens to hold.
func TestFindBeadsDirFromWorktreeDoesNotAdoptUnrelatedParentProject(t *testing.T) {
	parent := t.TempDir()
	parentBeads := filepath.Join(parent, ".beads")
	if err := os.MkdirAll(filepath.Join(parentBeads, "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentBeads, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	project := filepath.Join(parent, "project")
	worktree := filepath.Join(parent, "project-wt")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, project, "init")
	runGitInDir(t, project, "config", "user.email", "test@example.com")
	runGitInDir(t, project, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(project, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, project, "add", "README.md")
	runGitInDir(t, project, "commit", "-m", "Initial commit")
	runGitInDir(t, project, "worktree", "add", worktree, "HEAD")

	projectBeads := filepath.Join(project, ".beads")
	if err := os.MkdirAll(filepath.Join(projectBeads, "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectBeads, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DIR", "")
	if err := os.Unsetenv("BEADS_DIR"); err != nil {
		t.Fatal(err)
	}

	want := utils.CanonicalizePath(projectBeads)
	if got := FindBeadsDirFrom(worktree); !utils.PathsEqual(got, want) {
		t.Errorf("FindBeadsDirFrom(worktree) = %q, want the worktree's own project %q (not parent %q)", got, want, parentBeads)
	}

	t.Cleanup(git.ResetCaches)
	t.Chdir(worktree)
	git.ResetCaches()
	if got := FindBeadsDir(); !utils.PathsEqual(got, want) {
		t.Errorf("FindBeadsDir() from worktree cwd = %q, want %q", got, want)
	}
}

// isolateWorktreeDiscovery clears inherited git routing, BEADS_DIR and user
// configuration so path-based and cwd discovery see only the test fixture.
func isolateWorktreeDiscovery(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key := gitenv.EntryKey(entry)
		if gitenv.IsRoutingKeyForOS(key, runtime.GOOS) || key == "BEADS_DIR" {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	git.ResetCaches()
	t.Cleanup(git.ResetCaches)
}

// linkedWorktreeUnderProject is a linked worktree whose common parent
// directory holds an unrelated beads project.
type linkedWorktreeUnderProject struct {
	root     string // linked worktree root
	shared   string // shared .beads the worktree's git-common-dir selects
	ancestor string // unrelated project in the common parent
}

func setupLinkedWorktreeUnderProject(t *testing.T, layout string, ancestorProject bool) linkedWorktreeUnderProject {
	t.Helper()
	setup := setupRegularWorktreeRepo
	if layout == "bare" {
		setup = setupBareParentWorktree
	}
	main, worktree := setup(t)
	f := linkedWorktreeUnderProject{
		root:     worktree,
		shared:   filepath.Join(main, ".beads"),
		ancestor: filepath.Join(filepath.Dir(worktree), ".beads"),
	}
	if ancestorProject {
		writeBeadsProject(t, f.ancestor, false)
	}
	return f
}

// writeBeadsProject creates a .beads project with metadata and, when withDB
// is set, a Dolt database directory.
func writeBeadsProject(t *testing.T, beadsDir string, withDB bool) {
	t.Helper()
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if withDB {
		if err := os.MkdirAll(filepath.Join(beadsDir, "dolt"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// assertWorktreeDiscovery checks that discovery from start selects want both
// through FindBeadsDirFrom and through cwd discovery with BEADS_DIR unset.
func assertWorktreeDiscovery(t *testing.T, start, want string) {
	t.Helper()
	if got := FindBeadsDirFrom(start); !sameDiscovery(got, want) {
		t.Errorf("FindBeadsDirFrom(%q) = %q, want %q", start, got, want)
	}
	t.Cleanup(git.ResetCaches)
	t.Chdir(start)
	git.ResetCaches()
	if got := FindBeadsDir(); !sameDiscovery(got, want) {
		t.Errorf("FindBeadsDir() from %q = %q, want %q", start, got, want)
	}
}

func sameDiscovery(got, want string) bool {
	if want == "" || got == "" {
		return got == want
	}
	return utils.PathsEqual(got, want)
}

// TestFindBeadsDirFromWorktreePrefersSharedStoreOverAncestor covers GH#7782:
// from a linked worktree with no usable root store, path-based discovery
// selects the worktree's shared store rather than an unrelated ancestor.
func TestFindBeadsDirFromWorktreePrefersSharedStoreOverAncestor(t *testing.T) {
	isolateWorktreeDiscovery(t)
	for _, layout := range []string{"regular", "bare"} {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, f linkedWorktreeUnderProject) (start, want string)
		}{
			{"no root store, shared database", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, true)
				return f.root, f.shared
			}},
			{"no root store, shared database, from subdirectory", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, true)
				sub := filepath.Join(f.root, "sub dir")
				if err := os.Mkdir(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				return sub, f.shared
			}},
			{"root metadata only, shared database", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, true)
				writeBeadsProject(t, filepath.Join(f.root, ".beads"), false)
				return f.root, f.shared
			}},
			{"no root store, shared metadata only", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, false)
				return f.root, f.shared
			}},
			{"root database wins", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, true)
				local := filepath.Join(f.root, ".beads")
				writeBeadsProject(t, local, true)
				return f.root, local
			}},
			{"root metadata only wins over shared metadata only", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, false)
				local := filepath.Join(f.root, ".beads")
				writeBeadsProject(t, local, false)
				return f.root, local
			}},
			{"root config.yaml only wins over shared metadata only", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, false)
				local := filepath.Join(f.root, ".beads")
				if err := os.MkdirAll(local, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(local, "config.yaml"), []byte("issue-prefix: wt\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return f.root, local
			}},
			{"nested project below root wins", func(t *testing.T, f linkedWorktreeUnderProject) (string, string) {
				writeBeadsProject(t, f.shared, true)
				nested := filepath.Join(f.root, "nested")
				writeBeadsProject(t, filepath.Join(nested, ".beads"), false)
				return nested, filepath.Join(nested, ".beads")
			}},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				f := setupLinkedWorktreeUnderProject(t, layout, true)
				start, want := tc.setup(t, f)
				assertWorktreeDiscovery(t, start, want)
			})
		}
	}
}

// TestFindBeadsDirFromWorktreeInvalidRootRedirectUsesSharedStore covers an
// invalid root redirect: it leaves the root store unusable, so the shared
// store still wins over the ancestor. Cwd parity is not asserted for invalid
// redirects.
func TestFindBeadsDirFromWorktreeInvalidRootRedirectUsesSharedStore(t *testing.T) {
	isolateWorktreeDiscovery(t)
	for _, layout := range []string{"regular", "bare"} {
		t.Run(layout, func(t *testing.T) {
			f := setupLinkedWorktreeUnderProject(t, layout, true)
			writeBeadsProject(t, f.shared, true)
			rootBeads := filepath.Join(f.root, ".beads")
			if err := os.MkdirAll(rootBeads, 0o755); err != nil {
				t.Fatal(err)
			}
			missing := filepath.Join(filepath.Dir(f.root), "missing-target", ".beads")
			if err := os.WriteFile(filepath.Join(rootBeads, RedirectFileName), []byte(missing+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := FindBeadsDirFrom(f.root); !sameDiscovery(got, f.shared) {
				t.Errorf("FindBeadsDirFrom(%q) = %q, want shared store %q", f.root, got, f.shared)
			}
		})
	}
}

// TestFindBeadsDirFromWorktreeRootRedirectWins checks that a valid redirect at
// a linked worktree's root outranks the shared store even when the redirect
// target has no local database, including a target that is the ancestor's
// project.
func TestFindBeadsDirFromWorktreeRootRedirectWins(t *testing.T) {
	isolateWorktreeDiscovery(t)
	for _, layout := range []string{"regular", "bare"} {
		for _, tc := range []struct {
			name   string
			target func(t *testing.T, f linkedWorktreeUnderProject) string
		}{
			{"independent metadata-only project", func(t *testing.T, f linkedWorktreeUnderProject) string {
				target := filepath.Join(t.TempDir(), ".beads")
				writeBeadsProject(t, target, false)
				return target
			}},
			{"ancestor metadata-only project", func(t *testing.T, f linkedWorktreeUnderProject) string {
				return f.ancestor
			}},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				f := setupLinkedWorktreeUnderProject(t, layout, true)
				writeBeadsProject(t, f.shared, true)
				target := tc.target(t, f)
				rootBeads := filepath.Join(f.root, ".beads")
				if err := os.MkdirAll(rootBeads, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(rootBeads, RedirectFileName), []byte(target+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				assertWorktreeDiscovery(t, f.root, target)
			})
		}
	}
}

// TestFindBeadsDirFromWorktreeFollowsSharedStoreRedirect covers a shared store
// that holds nothing but a redirect file, as a main checkout does when its
// data lives in another directory. The redirect is followed before the shared
// store is tested for project files, so its target is the worktree's project
// and outranks the ancestor (GH#7782). Testing the redirect's own directory
// for project files instead would find none and fall through to the ancestor.
func TestFindBeadsDirFromWorktreeFollowsSharedStoreRedirect(t *testing.T) {
	isolateWorktreeDiscovery(t)
	for _, layout := range []string{"regular", "bare"} {
		for _, tc := range []struct {
			name         string
			targetHasDB  bool
			rootMetadata bool
			fromSubdir   bool
		}{
			{name: "target database", targetHasDB: true},
			{name: "target metadata only"},
			{name: "target database, from subdirectory", targetHasDB: true, fromSubdir: true},
			{name: "root metadata only, target database", targetHasDB: true, rootMetadata: true},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				f := setupLinkedWorktreeUnderProject(t, layout, true)
				target := filepath.Join(t.TempDir(), ".beads")
				writeBeadsProject(t, target, tc.targetHasDB)
				if err := os.MkdirAll(f.shared, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(f.shared, RedirectFileName), []byte(target+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if tc.rootMetadata {
					writeBeadsProject(t, filepath.Join(f.root, ".beads"), false)
				}
				start := f.root
				if tc.fromSubdir {
					start = filepath.Join(f.root, "sub dir")
					if err := os.Mkdir(start, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				assertWorktreeDiscovery(t, start, target)
			})
		}
	}
}

// TestFindBeadsDirFromWorktreeWithoutSharedStoreKeepsAncestor checks that a
// sibling linked worktree with no usable root or shared store still finds a
// discoverable ancestor project, matching cwd discovery's extended walk.
func TestFindBeadsDirFromWorktreeWithoutSharedStoreKeepsAncestor(t *testing.T) {
	isolateWorktreeDiscovery(t)
	for _, layout := range []string{"regular", "bare"} {
		for _, tc := range []struct {
			name     string
			ancestor bool
			shared   func(t *testing.T, shared string)
		}{
			{"absent shared store", true, func(*testing.T, string) {}},
			{"empty shared store", true, func(t *testing.T, shared string) {
				if err := os.MkdirAll(shared, 0o755); err != nil {
					t.Fatal(err)
				}
			}},
			{"absent shared store, no ancestor", false, func(*testing.T, string) {}},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				f := setupLinkedWorktreeUnderProject(t, layout, tc.ancestor)
				tc.shared(t, f.shared)
				want := ""
				if tc.ancestor {
					want = f.ancestor
				}
				assertWorktreeDiscovery(t, f.root, want)
			})
		}
	}
}

// TestFindBeadsDirFromPlainRepoWalkUp checks that the linked-worktree bound
// leaves a plain repository's walk-up to a parent project unchanged.
func TestFindBeadsDirFromPlainRepoWalkUp(t *testing.T) {
	isolateWorktreeDiscovery(t)
	parent := t.TempDir()
	want := filepath.Join(parent, ".beads")
	writeBeadsProject(t, want, true)
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repo, "init")
	for _, start := range []string{repo, filepath.Join(repo, "sub")} {
		if got := FindBeadsDirFrom(start); !utils.PathsEqual(got, want) {
			t.Errorf("FindBeadsDirFrom(%q) = %q, want parent project %q", start, got, want)
		}
	}
}
