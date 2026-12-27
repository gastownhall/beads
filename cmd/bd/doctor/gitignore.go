package doctor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/gitignore"
	"github.com/steveyegge/beads/internal/remedy"
)

// GitignoreTemplate is the canonical .beads/.gitignore content
const GitignoreTemplate = `# Dolt database (managed by Dolt, not git)
dolt/
embeddeddolt/
proxieddb/

# Root credential of the bd-managed proxied Dolt server, kept in the server's
# root directory (dolt/ by default; a proxied-server root may be any
# directory), and the temp files it is written through
*root_password*

# bd's one-time notice records in a proxied-server root (per user and machine:
# each is bound to this user's key and this directory), and the temp files
# they are written through
*.bd_*_noticed*

# Runtime files
bd.sock
bd.sock.startlock
sync-state.json
last-touched
.exclusive-lock

# Daemon runtime (lock, log, pid)
daemon.*

# Push state (runtime, per-machine)
push-state.json

# Lock files (various runtime locks)
*.lock

# Credential key (encryption key for federation peer auth — never commit)
.beads-credential-key

# Local version tracking (prevents upgrade notification spam after git ops)
.local_version

proxied_server_client_info.json

# HTTP backend activation sidecar and per-user local metadata (per-user state,
# never tracked — the server URL and any ca_file path are machine-specific,
# and the local metadata sidecar mirrors proxied_server_client_info.json's
# per-user precedent). Written by bd connect.
http_target.json
http_local_metadata.json

# Worktree redirect file (contains relative path to main repo's .beads/)
# Must not be committed as paths would be wrong in other clones
redirect

# Sync state (local-only, per-machine)
# These files are machine-specific and should not be shared across clones
.sync.lock

# Workspace operation gate (internal/workspacegate): physical-root gate
# files live beside the guarded root inside .beads (e.g. dolt.gate.lock)
*.gate.lock*
export-state/
export-state.json
last_pull

# Ephemeral store (SQLite - wisps/molecules, intentionally not versioned)
ephemeral.sqlite3
ephemeral.sqlite3-journal
ephemeral.sqlite3-wal
ephemeral.sqlite3-shm

# Dolt server management (auto-started by bd)
dolt-server.pid
dolt-server.log
dolt-server.lock
dolt-server.port
dolt-server.activity
dolt-server-config.yaml

# Debug-mode pprof artifacts (written when dolt.debug: true in config.yaml)
dolt-pprof/

# Corrupt backup directories (created by bd doctor --fix recovery)
*.corrupt.backup/

# Backup data (auto-exported JSONL, local-only)
backup/

# Dolt-native backup destination and last-sync state (bd backup init/sync).
# dolt-backup.json holds an absolute path for a filesystem destination.
dolt-backup.json
dolt-backup-state.json

# Audit log of bd dolt set changes (each line records the .beads path)
dolt-config.log

# JSONL auto-import stamp (size and mtime of the issues.jsonl last attempted)
.auto-import-issues.jsonl

# Resume journal of the bd migrate from-<mode>-to-<mode> switches (absolute
# paths; kept only while a migration is unfinished)
dolt-mode-migration.json

# Per-project environment file (Dolt connection config, GH#2520)
.env

# Legacy files (from pre-Dolt versions)
*.db
*.db?*
*.db-journal
*.db-wal
*.db-shm
db.sqlite
bd.db
# Machine-local config sidecar: overrides that describe THIS host (which Dolt
# to talk to, whether this host takes backups) rather than the project. bd
# routes those keys here precisely so the tracked config.yaml stops being
# rewritten underneath clean-tree guards.
config.local.yaml

# NOTE: Do NOT add negation patterns here.
# They would override fork protection in .git/info/exclude.
# Config files (metadata.json, config.yaml) are tracked by git by default
# since no pattern above ignores them.
`

// ProjectGitignorePatterns are patterns that should be in the project-root .gitignore
// to prevent accidentally committing Dolt database files and credential keys.
var ProjectGitignorePatterns = []string{
	".dolt/",
	"*.db",
	".beads-credential-key",
	".beads/proxieddb/",
	// Workspace-gate artifacts (internal/workspacegate): the workspace
	// gate file sits BESIDE .beads in the project root, so .beads/
	// patterns cannot cover it.
	"*.gate.lock*",
}

// ProjectGitignoreHeader is the section header added to the project .gitignore
const ProjectGitignoreHeader = "# Beads / Dolt files (added by bd init)"

// requiredPatterns are patterns that MUST be in .beads/.gitignore
var requiredPatterns = []string{
	"*.db?*",
	".env",
	// Machine-local config sidecar. Required rather than merely templated so
	// that repositories initialized before it existed pick it up from
	// `bd doctor --fix`; without that, an existing checkout gets the sidecar
	// written but not ignored, and trades one self-dirtying file for another.
	"config.local.yaml",
	"redirect",
	"last-touched",
	"bd.sock.startlock",
	".sync.lock",
	"*.gate.lock*",
	"export-state/",
	"export-state.json",
	"last_pull",
	"dolt/",
	"embeddeddolt/",
	"proxieddb/",
	"ephemeral.sqlite3",
	"dolt-server.pid",
	"dolt-server.log",
	"dolt-server.lock",
	"dolt-server.port",
	"dolt-server.activity",
	"dolt-server-config.yaml",
	"daemon.*",
	"*.lock",
	"*.corrupt.backup/",
	".beads-credential-key",
	"proxied_server_client_info.json",
	"http_target.json",
	"http_local_metadata.json",
	".local_version",
	"backup/",
	// GH#8318: machine-local files beside backup/, which only matches the directory.
	"dolt-backup.json",
	"dolt-backup-state.json",
	"dolt-config.log",
	".auto-import-issues.jsonl",
	"dolt-mode-migration.json",
}

// CheckGitignore checks if .beads/.gitignore is up to date.
// repoPath is the project root directory.
func CheckGitignore(repoPath string) DoctorCheck {
	beadsDir := ResolveBeadsDirForRepo(repoPath)
	if !config.GitignoreManaged(beadsDir) {
		return checkOwnedGitignore(beadsDir)
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")

	// Check if file exists
	content, err := os.ReadFile(gitignorePath) // #nosec G304 -- path is constructed from known parts
	if err != nil {
		return DoctorCheck{
			Name:    "Gitignore",
			Status:  "warning",
			Message: ".beads/.gitignore not found",
			Fix:     "Run: bd doctor --fix",
		}
	}

	// Check for required patterns
	contentStr := string(content)
	missing := missingGitignorePatterns(contentStr)
	if len(missing) > 0 {
		return DoctorCheck{
			Name:    "Gitignore",
			Status:  "warning",
			Message: "Outdated .beads/.gitignore (missing required patterns)",
			Detail:  "Missing: " + strings.Join(missing, ", "),
			Fix:     "Run: bd doctor --fix",
		}
	}

	// A pattern-complete file with loose permissions must still surface as a
	// warning: doctor --fix only schedules FixGitignore for non-ok checks, so
	// an ok here would leave the permission repair unreachable.
	if info, err := os.Stat(gitignorePath); err == nil && beadsGitignoreTooLoose(info) {
		return DoctorCheck{
			Name:    "Gitignore",
			Status:  "warning",
			Message: "Unexpected permissions on .beads/.gitignore",
			Detail:  fmt.Sprintf("Mode is %04o, want no group/other access (0600)", info.Mode().Perm()),
			Fix:     "Run: bd doctor --fix",
		}
	}

	return DoctorCheck{
		Name:    "Gitignore",
		Status:  "ok",
		Message: "Up to date",
	}
}

// checkOwnedGitignore is CheckGitignore for a workspace that sets
// gitignore.manage: false, whose .beads/.gitignore bd never writes. A file that
// ignores every required pattern is reported as not managed. A missing file, or
// one that lacks a required pattern, is still a warning, because whatever it
// misses (the database among it) goes into the next whole-directory git add, but
// a warning with no fix: bd doctor --fix does not write the file, and the
// repository adds the patterns itself.
func checkOwnedGitignore(beadsDir string) DoctorCheck {
	content, err := os.ReadFile(filepath.Join(beadsDir, ".gitignore")) // #nosec G304 -- path is constructed from known parts
	if err != nil {
		return DoctorCheck{
			Name:    "Gitignore",
			Status:  StatusWarning,
			Message: fmt.Sprintf(".beads/.gitignore not found, and bd does not write it (%s=false)", config.GitignoreManageKey),
			Detail:  "Nothing keeps the database and the machine-local files under .beads out of git. Add a .beads/.gitignore with the patterns bd requires, or set gitignore.manage to true and run bd doctor --fix.",
		}
	}
	if missing := missingGitignorePatterns(string(content)); len(missing) > 0 {
		return DoctorCheck{
			Name:    "Gitignore",
			Status:  StatusWarning,
			Message: fmt.Sprintf(".beads/.gitignore misses required patterns, and bd does not add them (%s=false)", config.GitignoreManageKey),
			Detail:  "Missing: " + strings.Join(missing, ", "),
		}
	}
	return notManagedCheck("Gitignore", config.GitignoreManageKey)
}

// beadsGitignoreTooLoose reports whether .beads/.gitignore grants any group or
// other access. Owner bits stricter than 0600 (e.g. 0400) are not loose, so the
// check never asks for, and the fix never makes, a change that adds access.
// Windows modes are synthetic and never loose.
func beadsGitignoreTooLoose(info os.FileInfo) bool {
	return runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0
}

// ErrGitignorePermissions marks an EnsureGitignoreForBeadsDir failure that left
// every required pattern in place and only failed to restrict the file's mode
// to 0600 (e.g. a file owned by another user, or a chmod-hostile mount).
// Callers may downgrade it to a warning; any other error means patterns may
// be missing.
var ErrGitignorePermissions = errors.New("could not restrict .beads/.gitignore to 0600")

// chmodBeadsGitignore is os.Chmod; tests replace it to make chmod fail without
// a chmod-hostile mount.
var chmodBeadsGitignore = os.Chmod

// EnsureGitignoreForBeadsDir writes the canonical .beads/.gitignore when it is
// missing or outdated. If the file does not exist, it writes the full template.
// If it exists but is outdated, it safely appends missing required patterns so
// local additions are preserved.
//
// Permissions: the file must grant no group or other access. A file bd creates
// or must modify ends at the canonical 0600; owner bits stricter than 0600
// (e.g. 0400) on a file bd does not write are preserved.
//
// A workspace that sets gitignore.manage: false owns the file: this returns nil
// without reading, creating, appending to or changing the mode of it. Every
// .beads/.gitignore write in cmd/bd (init, bootstrap, connect, doctor --fix)
// goes through here, and writeGitignoreTemplate has no other caller.
func EnsureGitignoreForBeadsDir(beadsDir string) error {
	if !config.GitignoreManaged(beadsDir) {
		return nil
	}
	gitignorePath := filepath.Join(beadsDir, ".gitignore")

	content, err := os.ReadFile(gitignorePath) // #nosec G304 -- caller supplies the active .beads dir
	if os.IsNotExist(err) {
		return writeGitignoreTemplate(gitignorePath)
	}
	if err != nil {
		return fmt.Errorf("read .beads/.gitignore: %w", err)
	}

	missing := missingGitignorePatterns(string(content))
	if len(missing) == 0 {
		// Tighten even when no append is needed, so a pattern-complete file
		// with loose perms (e.g. 0644) still gets locked down (post-#5285).
		return tightenBeadsGitignore(gitignorePath)
	}

	existingContent := string(content)
	newContent := existingContent
	if len(newContent) > 0 && !strings.HasSuffix(newContent, "\n") {
		newContent += "\n"
	}

	newContent += "\n# Added by bd (missing required patterns)\n"
	for _, pattern := range missing {
		newContent += pattern + "\n"
	}

	// The append needs owner-write; a read-only file (0400, or the Windows
	// read-only attribute) gets the canonical 0600 first.
	if info, err := os.Stat(gitignorePath); err == nil && info.Mode().Perm()&0200 == 0 {
		if err := chmodBeadsGitignore(gitignorePath, 0600); err != nil {
			return fmt.Errorf("chmod .beads/.gitignore: %w", err)
		}
	}

	if err := os.WriteFile(gitignorePath, []byte(newContent), 0600); err != nil {
		return fmt.Errorf("ensure .beads/.gitignore: %w", err)
	}

	return tightenBeadsGitignore(gitignorePath)
}

// tightenBeadsGitignore resets .beads/.gitignore to 0600 when it grants group
// or other access, and leaves stricter modes alone. Callers run it only once
// the required patterns are in place, so a chmod failure here is reported as
// ErrGitignorePermissions.
func tightenBeadsGitignore(gitignorePath string) error {
	info, err := os.Stat(gitignorePath)
	if err != nil || !beadsGitignoreTooLoose(info) {
		return nil
	}
	if err := chmodBeadsGitignore(gitignorePath, 0600); err != nil {
		return fmt.Errorf("%w: %w", ErrGitignorePermissions, err)
	}
	return nil
}

// FixGitignore brings .beads/.gitignore up to date: the full template when
// the file is missing, append-only for missing required patterns otherwise.
// It must never rewrite an existing file wholesale — local rules (e.g.
// keep-exports-off-master negations) live in this file too, and the old
// full-template rewrite destroyed them (bd-kaaz3).
// If a redirect exists, it writes to the redirect target's .gitignore instead.
// repoPath is the project root directory.
func FixGitignore(repoPath string) error {
	return EnsureGitignoreForBeadsDir(ResolveBeadsDirForRepo(repoPath))
}

func missingGitignorePatterns(content string) []string {
	var missing []string
	for _, pattern := range requiredPatterns {
		if !containsGitignorePattern(content, pattern) {
			missing = append(missing, pattern)
		}
	}
	return missing
}

func writeGitignoreTemplate(gitignorePath string) error {
	// If file exists and is read-only, fix permissions first
	if info, err := os.Stat(gitignorePath); err == nil {
		if info.Mode().Perm()&0200 == 0 { // No write permission for owner
			if err := chmodBeadsGitignore(gitignorePath, 0600); err != nil {
				return err
			}
		}
	}

	// Write canonical template with secure file permissions
	if err := os.WriteFile(gitignorePath, []byte(GitignoreTemplate), 0600); err != nil {
		return err
	}

	// WriteFile only applies 0600 when it creates the file; an existing file
	// keeps its old mode.
	return tightenBeadsGitignore(gitignorePath)
}

// CheckRedirectNotTracked verifies that .beads/redirect is NOT tracked by git.
// Redirect files contain relative paths that only work in the original worktree.
// If committed, they cause warnings in other clones where the path is invalid.
// repoPath is the project root directory.
func CheckRedirectNotTracked(repoPath string) DoctorCheck {
	redirectPath := filepath.Join(repoPath, ".beads", "redirect")

	// First check if the file exists
	if _, err := os.Stat(redirectPath); os.IsNotExist(err) {
		// File doesn't exist - nothing to check
		return DoctorCheck{
			Name:    "Redirect Tracking",
			Status:  StatusOK,
			Message: "No redirect file present",
		}
	}

	// Check if git considers this file tracked
	// git ls-files exits 0 and outputs the filename if tracked, empty if untracked
	cmd := exec.Command("git", "ls-files", redirectPath) // #nosec G204 - args are hardcoded paths
	output, err := cmd.Output()
	if err != nil {
		// Not in a git repo or git error - skip check
		return DoctorCheck{
			Name:    "Redirect Tracking",
			Status:  StatusOK,
			Message: "N/A (not a git repository)",
		}
	}

	trackedPath := strings.TrimSpace(string(output))
	if trackedPath == "" {
		// File exists but is not tracked - this is correct
		return DoctorCheck{
			Name:    "Redirect Tracking",
			Status:  StatusOK,
			Message: "redirect file not tracked (correct)",
		}
	}

	// File is tracked - this is a problem
	return DoctorCheck{
		Name:    "Redirect Tracking",
		Status:  StatusWarning,
		Message: "redirect file is tracked by git",
		Detail:  "The .beads/redirect file contains a relative path that only works in this worktree. When committed, it causes warnings in other clones.",
		Fix:     "Run 'bd doctor --fix' to untrack, or manually: git rm --cached .beads/redirect",
	}
}

// FixRedirectTracking untracks the .beads/redirect file from git.
// repoPath is the project root directory.
func FixRedirectTracking(repoPath string) error {
	redirectPath := filepath.Join(repoPath, ".beads", "redirect")

	// Check if file is actually tracked first
	cmd := exec.Command("git", "ls-files", redirectPath) // #nosec G204 - args are hardcoded paths
	output, err := cmd.Output()
	if err != nil {
		return nil // Not a git repo, nothing to do
	}

	trackedPath := strings.TrimSpace(string(output))
	if trackedPath == "" {
		return nil // Not tracked, nothing to do
	}

	// Untrack the file (keeps the local copy)
	cmd = exec.Command("git", "rm", "--cached", redirectPath) // #nosec G204 - args are hardcoded paths
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to untrack redirect file: %w", err)
	}

	return nil
}

// parseRedirectTarget extracts the first non-comment, non-empty redirect target.
// It also strips a UTF-8 BOM if present.
func parseRedirectTarget(data []byte) string {
	content := strings.TrimSpace(string(data))
	if content == "" {
		return ""
	}

	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "\ufeff")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line
	}

	return ""
}

// resolveRedirectTarget resolves a redirect target relative to the .beads parent.
// Absolute targets are cleaned and returned as-is.
func resolveRedirectTarget(beadsDir string, target string) string {
	if target == "" {
		return ""
	}

	resolvedTarget := target
	if !filepath.IsAbs(target) {
		projectRoot := filepath.Dir(beadsDir)
		resolvedTarget = filepath.Join(projectRoot, target)
	}
	resolvedTarget = filepath.Clean(resolvedTarget)
	if absPath, err := filepath.Abs(resolvedTarget); err == nil {
		resolvedTarget = absPath
	}

	return resolvedTarget
}

// CheckRedirectTargetValid verifies that the redirect target exists and has a valid beads database.
// This catches cases where the redirect points to a non-existent directory or one without a database.
// repoPath is the project root directory.
func CheckRedirectTargetValid(repoPath string) DoctorCheck {
	redirectPath := filepath.Join(repoPath, ".beads", "redirect")

	// Check if redirect file exists
	data, err := os.ReadFile(redirectPath) // #nosec G304 - path is hardcoded
	if os.IsNotExist(err) {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusOK,
			Message: "No redirect configured",
		}
	}
	if err != nil {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusWarning,
			Message: "Cannot read redirect file",
			Detail:  err.Error(),
		}
	}

	// Parse redirect target
	target := parseRedirectTarget(data)
	if target == "" {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusWarning,
			Message: "Redirect file is empty",
			Fix:     "Remove the empty redirect file or add a valid path",
		}
	}

	beadsDir := filepath.Dir(redirectPath)
	resolvedTarget := resolveRedirectTarget(beadsDir, target)

	// Check if target directory exists
	info, err := os.Stat(resolvedTarget)
	if os.IsNotExist(err) {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusError,
			Message: "Redirect target does not exist",
			Detail:  fmt.Sprintf("Target: %s", resolvedTarget),
			Fix:     "Fix the redirect path or create the target directory",
		}
	}
	if err != nil {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusWarning,
			Message: "Cannot access redirect target",
			Detail:  err.Error(),
		}
	}
	if !info.IsDir() {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusError,
			Message: "Redirect target is not a directory",
			Detail:  fmt.Sprintf("Target: %s", resolvedTarget),
		}
	}

	// Check for valid beads database in target
	// First check for Dolt backend via metadata.json — Dolt server mode has no local .db file
	metadataPath := filepath.Join(resolvedTarget, "metadata.json")
	metadataData, metaErr := os.ReadFile(metadataPath) // #nosec G304 -- constructed from known path
	if metaErr == nil && strings.Contains(string(metadataData), `"backend"`) &&
		strings.Contains(string(metadataData), `"dolt"`) {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusOK,
			Message: fmt.Sprintf("Redirect target valid (dolt backend): %s", resolvedTarget),
		}
	}

	// Legacy: check for Dolt database directory or SQLite .db file
	doltDir := filepath.Join(resolvedTarget, "dolt")
	if info, statErr := os.Stat(doltDir); statErr == nil && info.IsDir() {
		return DoctorCheck{
			Name:    "Redirect Target Valid",
			Status:  StatusOK,
			Message: fmt.Sprintf("Redirect target valid (dolt directory): %s", resolvedTarget),
		}
	}

	dbPath := filepath.Join(resolvedTarget, "beads.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		// Also check for any .db file (legacy SQLite)
		matches, _ := filepath.Glob(filepath.Join(resolvedTarget, "*.db"))
		if len(matches) == 0 {
			return DoctorCheck{
				Name:    "Redirect Target Valid",
				Status:  StatusWarning,
				Message: "Redirect target has no beads database",
				Detail:  fmt.Sprintf("Target: %s (no dolt directory or .db file found)", resolvedTarget),
				Fix:     "Run 'bd init' in the target directory or check redirect path",
			}
		}
	}

	return DoctorCheck{
		Name:    "Redirect Target Valid",
		Status:  StatusOK,
		Message: fmt.Sprintf("Redirect target valid (legacy): %s", resolvedTarget),
	}
}

// CheckRedirectTargetSyncWorktree verifies that the redirect target has a working beads-sync worktree.
// This is important for repos using sync-branch mode with redirects.
// repoPath is the project root directory.
func CheckRedirectTargetSyncWorktree(repoPath string) DoctorCheck {
	redirectPath := filepath.Join(repoPath, ".beads", "redirect")

	// Check if redirect file exists
	data, err := os.ReadFile(redirectPath) // #nosec G304 - path is hardcoded
	if os.IsNotExist(err) {
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusOK,
			Message: "No redirect configured",
		}
	}
	if err != nil {
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusOK, // Don't warn if we can't read - other check handles that
			Message: "N/A (cannot read redirect)",
		}
	}

	target := parseRedirectTarget(data)
	if target == "" {
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusOK,
			Message: "N/A (empty redirect)",
		}
	}

	// Resolve the target path
	beadsDir := filepath.Dir(redirectPath)
	resolvedTarget := resolveRedirectTarget(beadsDir, target)

	// Check if the target has a sync-branch configured in config.yaml
	configPath := filepath.Join(resolvedTarget, "config.yaml")
	configData, err := os.ReadFile(configPath) // #nosec G304 - constructed from known path
	if err != nil {
		// No config.yaml means no sync-branch, which is fine
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusOK,
			Message: "N/A (target not using sync-branch mode)",
		}
	}

	// Simple check for sync-branch in config
	if !strings.Contains(string(configData), "sync-branch:") {
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusOK,
			Message: "N/A (target not using sync-branch mode)",
		}
	}

	// Target uses sync-branch - check for beads-sync worktree in the repo containing the target
	// The target is inside a .beads dir, so the repo is the parent of .beads
	targetRepoRoot := filepath.Dir(resolvedTarget)

	// Check for beads-sync worktree
	worktreePath := filepath.Join(targetRepoRoot, ".beads-sync")
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		return DoctorCheck{
			Name:    "Redirect Target Sync",
			Status:  StatusWarning,
			Message: "Redirect target missing beads-sync worktree",
			Detail:  fmt.Sprintf("Expected worktree at: %s", worktreePath),
			Fix:     fmt.Sprintf("Run 'bd init' in %s to set up beads", targetRepoRoot),
		}
	}

	return DoctorCheck{
		Name:    "Redirect Target Sync",
		Status:  StatusOK,
		Message: "Redirect target has beads-sync worktree",
	}
}

// CheckNoVestigialSyncWorktrees detects beads-sync worktrees in redirected repos that are unused.
// When a repo uses .beads/redirect, it doesn't need its own beads-sync worktree since
// sync operations happen in the redirect target. These vestigial worktrees waste space.
// repoPath is the project root directory.
func CheckNoVestigialSyncWorktrees(repoPath string) DoctorCheck {
	redirectPath := filepath.Join(repoPath, ".beads", "redirect")

	// Check if redirect file exists
	if _, err := os.Stat(redirectPath); os.IsNotExist(err) {
		// No redirect - this check doesn't apply
		return DoctorCheck{
			Name:    "Vestigial Sync Worktrees",
			Status:  StatusOK,
			Message: "N/A (no redirect configured)",
		}
	}

	// Use repoPath to find git root instead of walking up from cwd
	gitRoot := repoPath
	for {
		if _, err := os.Stat(filepath.Join(gitRoot, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(gitRoot)
		if parent == gitRoot {
			// Reached filesystem root, not in a git repo
			return DoctorCheck{
				Name:    "Vestigial Sync Worktrees",
				Status:  StatusOK,
				Message: "N/A (not in git repository)",
			}
		}
		gitRoot = parent
	}

	// Check for .beads-sync worktree
	syncWorktreePath := filepath.Join(gitRoot, ".beads-sync")
	if _, err := os.Stat(syncWorktreePath); os.IsNotExist(err) {
		// No local worktree - good
		return DoctorCheck{
			Name:    "Vestigial Sync Worktrees",
			Status:  StatusOK,
			Message: "No vestigial sync worktrees found",
		}
	}

	// Found a local .beads-sync but we have a redirect - this is vestigial.
	// The path goes into the rm -rf command as one shell word: unquoted, a
	// checkout path with a space in it would delete two other paths.
	arg, note := remedy.CommandArg(runtime.GOOS, syncWorktreePath, "<path>")
	return DoctorCheck{
		Name:    "Vestigial Sync Worktrees",
		Status:  StatusWarning,
		Message: "Vestigial .beads-sync worktree found",
		Detail:  fmt.Sprintf("This repo uses redirect but has unused worktree at: %s", remedy.PrintedValue(syncWorktreePath)),
		Fix:     fmt.Sprintf("Remove with: rm -rf %s%s", arg, note),
	}
}

// CheckLastTouchedNotTracked verifies that .beads/last-touched is NOT tracked by git.
// The last-touched file is local runtime state that should never be committed.
// If committed, it causes spurious diffs in other clones.
// repoPath is the project root directory.
func CheckLastTouchedNotTracked(repoPath string) DoctorCheck {
	lastTouchedPath := filepath.Join(repoPath, ".beads", "last-touched")

	// First check if the file exists
	if _, err := os.Stat(lastTouchedPath); os.IsNotExist(err) {
		// File doesn't exist - nothing to check
		return DoctorCheck{
			Name:    "Last-Touched Tracking",
			Status:  StatusOK,
			Message: "No last-touched file present",
		}
	}

	// Check if git considers this file tracked
	// git ls-files exits 0 and outputs the filename if tracked, empty if untracked
	cmd := exec.Command("git", "ls-files", lastTouchedPath) // #nosec G204 - args are hardcoded paths
	output, err := cmd.Output()
	if err != nil {
		// Not in a git repo or git error - skip check
		return DoctorCheck{
			Name:    "Last-Touched Tracking",
			Status:  StatusOK,
			Message: "N/A (not a git repository)",
		}
	}

	trackedPath := strings.TrimSpace(string(output))
	if trackedPath == "" {
		// File exists but is not tracked - this is correct
		return DoctorCheck{
			Name:    "Last-Touched Tracking",
			Status:  StatusOK,
			Message: "last-touched file not tracked (correct)",
		}
	}

	// File is tracked - this is a problem
	return DoctorCheck{
		Name:    "Last-Touched Tracking",
		Status:  StatusWarning,
		Message: "last-touched file is tracked by git",
		Detail:  "The .beads/last-touched file is local runtime state that should never be committed.",
		Fix:     "Run 'bd doctor --fix' to untrack, or manually: git rm --cached .beads/last-touched",
	}
}

// FixLastTouchedTracking untracks the .beads/last-touched file from git.
// repoPath is the project root directory.
func FixLastTouchedTracking(repoPath string) error {
	lastTouchedPath := filepath.Join(repoPath, ".beads", "last-touched")

	// Check if file is actually tracked first
	cmd := exec.Command("git", "ls-files", lastTouchedPath) // #nosec G204 - args are hardcoded paths
	output, err := cmd.Output()
	if err != nil {
		return nil // Not a git repo, nothing to do
	}

	trackedPath := strings.TrimSpace(string(output))
	if trackedPath == "" {
		return nil // Not tracked, nothing to do
	}

	// Untrack the file (keeps the local copy)
	cmd = exec.Command("git", "rm", "--cached", lastTouchedPath) // #nosec G204 - args are hardcoded paths
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to untrack last-touched file: %w", err)
	}

	return nil
}

// CheckProjectGitignore checks if the project-root .gitignore contains patterns
// to prevent accidentally committing Dolt database files and credential keys.
// repoPath is the project root directory.
func CheckProjectGitignore(repoPath string) DoctorCheck {
	if !config.GitignoreManaged(ResolveBeadsDirForRepo(repoPath)) {
		return notManagedCheck("Project Gitignore", config.GitignoreManageKey)
	}
	gitignorePath := filepath.Join(repoPath, ".gitignore")

	content, err := os.ReadFile(gitignorePath) // #nosec G304 -- path is hardcoded
	if err != nil {
		if os.IsNotExist(err) {
			return DoctorCheck{
				Name:    "Project Gitignore",
				Status:  StatusWarning,
				Message: "No project .gitignore found — Dolt/credential files may be committed accidentally",
				Fix:     "Run: bd doctor --fix",
			}
		}
		return DoctorCheck{
			Name:    "Project Gitignore",
			Status:  StatusWarning,
			Message: fmt.Sprintf("Cannot read project .gitignore: %v", err),
		}
	}

	contentStr := string(content)
	var missing []string
	for _, pattern := range ProjectGitignorePatterns {
		if !containsGitignorePattern(contentStr, pattern) {
			missing = append(missing, pattern)
		}
	}

	if len(missing) > 0 {
		return DoctorCheck{
			Name:    "Project Gitignore",
			Status:  StatusWarning,
			Message: "Project .gitignore missing required exclusion patterns",
			Detail:  "Missing: " + strings.Join(missing, ", "),
			Fix:     "Run: bd doctor --fix",
		}
	}

	return DoctorCheck{
		Name:    "Project Gitignore",
		Status:  StatusOK,
		Message: "Dolt and credential files excluded",
	}
}

// EnsureProjectGitignore adds .dolt/, *.db, and .beads-credential-key patterns
// to the project-root .gitignore if they are not already present. Creates the
// file if it doesn't exist. Empty or missing files start with the header;
// nonempty files retain their bytes and receive a blank separator before it.
// This prevents users from accidentally committing
// Dolt database files or the credential encryption key.
// repoPath is the project root directory. Under gitignore.manage: false for
// the workspace at repoPath it returns nil and writes nothing.
func EnsureProjectGitignore(repoPath string) error {
	if !config.GitignoreManaged(ResolveBeadsDirForRepo(repoPath)) {
		return nil
	}
	gitignorePath := filepath.Join(repoPath, ".gitignore")

	// #nosec G304 -- path is hardcoded
	content, err := os.ReadFile(gitignorePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read .gitignore: %w", err)
	}
	existingContent := string(content)

	var toAdd []string
	for _, pattern := range ProjectGitignorePatterns {
		if !containsGitignorePattern(existingContent, pattern) {
			toAdd = append(toAdd, pattern)
		}
	}

	if len(toAdd) == 0 {
		return nil // All patterns already present
	}

	// A fresh .gitignore must not start with a blank line; the separator only
	// belongs between existing content and the appended block.
	lines := make([]string, 0, len(toAdd)+2)
	if len(content) > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, ProjectGitignoreHeader)
	lines = append(lines, toAdd...)
	newContent := gitignore.AppendLines(content, lines)

	// #nosec G306 -- gitignore needs to be readable by git and collaborators
	if err := os.WriteFile(gitignorePath, newContent, 0644); err != nil {
		return fmt.Errorf("failed to write .gitignore: %w", err)
	}

	return nil
}

// FixProjectGitignore is an alias for EnsureProjectGitignore, used by bd doctor --fix.
// repoPath is the project root directory.
func FixProjectGitignore(repoPath string) error {
	return EnsureProjectGitignore(repoPath)
}

// containsGitignorePattern checks if a gitignore file content contains the given pattern.
// It checks for the pattern as a standalone line (ignoring leading/trailing whitespace).
func containsGitignorePattern(content, pattern string) bool {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == pattern {
			return true
		}
	}
	return false
}
