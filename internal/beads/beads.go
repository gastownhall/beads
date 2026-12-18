// Package beads provides a minimal public API for extending bd with custom orchestration.
//
// Most extensions should use direct SQL queries against bd's database.
// This package exports only the essential types and functions needed for
// Go-based extensions that want to use bd's storage layer programmatically.
//
// For a working extension example, see examples/bd-example-extension-go.
package beads

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/ceiling"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/gitenv"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/backends"
	"github.com/steveyegge/beads/internal/utils"
)

// CanonicalDatabaseName is the required database filename for all beads repositories
const CanonicalDatabaseName = "beads.db"

// RedirectFileName is the name of the file that redirects to another .beads directory
const RedirectFileName = "redirect"

// SourceDatabaseInfo contains the dolt_database name from a source .beads/metadata.json,
// preserved across a redirect so that the source directory's database identity is not
// lost when the redirect target has a different dolt_database.
//
// When a .beads/redirect points to a shared .beads directory that serves multiple
// databases, the source's metadata.json may specify a different dolt_database than
// the target's. This struct captures the source database name so callers can
// restore it after redirect resolution.
type SourceDatabaseInfo struct {
	// SourceDir is the original .beads directory (before redirect)
	SourceDir string
	// TargetDir is the resolved .beads directory (after redirect)
	TargetDir string
	// WasRedirected is true if a redirect was followed
	WasRedirected bool
	// SourceDatabase is dolt_database from the source metadata.json (raw field,
	// NOT the env-var-aware GetDoltDatabase()). Empty if no source metadata exists
	// or the source has no dolt_database configured.
	SourceDatabase string
}

// ResolveRedirect follows a .beads/redirect file and captures the source directory's
// dolt_database from metadata.json BEFORE following the redirect. This preserves
// the source database identity across redirects.
//
// The env var BEADS_DOLT_SERVER_DATABASE still takes highest priority (handled by
// GetDoltDatabase() in callers). This function only captures the raw config field
// so callers can use it as an override when the env var is not set.
//
// Returns SourceDatabaseInfo with WasRedirected=true if a redirect was followed,
// and SourceDatabase set to the source's dolt_database (if any).
func ResolveRedirect(beadsDir string) SourceDatabaseInfo {
	info := SourceDatabaseInfo{
		SourceDir: beadsDir,
		TargetDir: beadsDir,
	}

	// Read source metadata.json directly (NOT via configfile.Load which may trigger
	// Dolt connections or recursive FollowRedirect calls causing deadlocks).
	// We only need the raw dolt_database field.
	metadataPath := filepath.Join(beadsDir, "metadata.json")
	if data, err := os.ReadFile(metadataPath); err == nil {
		var raw struct {
			DoltDatabase string `json:"dolt_database"`
		}
		if json.Unmarshal(data, &raw) == nil {
			info.SourceDatabase = raw.DoltDatabase
		}
	}

	// Follow redirect
	resolved := FollowRedirect(beadsDir)
	if resolved != beadsDir {
		info.WasRedirected = true
		info.TargetDir = resolved
	}

	return info
}

// FollowRedirect checks if a .beads directory contains a redirect file and follows it.
// If a redirect file exists, it returns the target .beads directory path.
// If no redirect exists or there's an error, it returns the original path unchanged.
//
// The redirect file should contain a single path (relative or absolute) to the target
// .beads directory. Relative paths are resolved from the parent directory of the
// original .beads directory (i.e., the project root).
//
// Redirect chains are not followed - only one level of redirection is supported.
// This prevents infinite loops and keeps the behavior predictable.
func FollowRedirect(beadsDir string) string {
	redirectFile := filepath.Join(beadsDir, RedirectFileName)
	data, err := os.ReadFile(redirectFile)
	if err != nil {
		// No redirect file or can't read it - use original path
		return beadsDir
	}

	// Parse the redirect target (trim whitespace and handle comments)
	target := strings.TrimSpace(string(data))

	// Skip empty lines and comments to find the actual path
	lines := strings.Split(target, "\n")
	target = ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			target = line
			break
		}
	}

	if target == "" {
		return beadsDir
	}

	// Resolve relative paths from the parent of the .beads directory (project root)
	if !filepath.IsAbs(target) {
		projectRoot := filepath.Dir(beadsDir)
		target = filepath.Join(projectRoot, target)
	}

	// Canonicalize the target path and prefer a stable branch worktree when the
	// redirect points at a detached snapshot checkout.
	target = canonicalizeBeadsDirPath(target)

	// Verify the target exists and is a directory
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		// Invalid redirect target - fall back to original
		fmt.Fprintf(os.Stderr, "Warning: redirect target does not exist or is not a directory: %s\n", target)
		return beadsDir
	}

	// Defense-in-depth (gastownhall/beads#4692): a redirect can end up
	// pointing at a directory with no database at all, e.g. a stray
	// worktree-depth redirect written by the "graceful server-to-embedded
	// fallback" path (related to the "bd worktree create" write-site removed
	// in #3051). Following such a redirect silently lands bd on an empty,
	// unrelated location and `bd list`/`bd show` report no issues even
	// though the real data is untouched elsewhere. docs/reference/advanced.md
	// ("Database Redirects") already documents the contract: "The target
	// directory must exist and contain a valid database" -- enforce that
	// here instead of trusting any redirect file blindly.
	//
	// This intentionally does NOT look at the source directory's own mode:
	// a server-mode source rig redirecting to a shared Gas Town root (each
	// supplying its own dolt_database via ResolveRedirect/fb51196f7) is a
	// documented, supported topology, not a staleness signal.
	//
	// hasBeadsProjectFiles treats bare presence of metadata.json in the
	// target as sufficient, even if it later fails to parse: a
	// present-but-corrupt metadata.json is a config problem, not a
	// missing-database problem, and store_factory.go's
	// newDoltStoreFromConfig already hard-errors loudly on an unloadable
	// metadata.json rather than silently falling back to the embedded store.
	if !hasBeadsProjectFiles(target) {
		warnInvalidRedirectTargetOnce(beadsDir, target)
		return beadsDir
	}

	// Prevent redirect chains - don't follow if target also has a redirect
	targetRedirect := filepath.Join(target, RedirectFileName)
	if _, err := os.Stat(targetRedirect); err == nil {
		fmt.Fprintf(os.Stderr, "Warning: redirect chains not allowed, ignoring redirect in %s\n", target)
	}

	if os.Getenv("BD_DEBUG_ROUTING") != "" {
		fmt.Fprintf(os.Stderr, "[routing] Followed redirect from %s -> %s\n", beadsDir, target)
	}

	return target
}

// invalidRedirectTargetWarned tracks source beadsDir paths that have already
// received the "ignoring redirect: invalid target" warning in this process,
// so warnInvalidRedirectTargetOnce doesn't spam stderr. FollowRedirect is
// called many times per bd invocation (CWD walk, routing, worktree
// fallbacks), all for the same source directory.
var invalidRedirectTargetWarned sync.Map

// warnInvalidRedirectTargetOnce emits the invalid-redirect-target warning at
// most once per source beadsDir per process.
func warnInvalidRedirectTargetOnce(beadsDir, target string) {
	if _, alreadyWarned := invalidRedirectTargetWarned.LoadOrStore(beadsDir, struct{}{}); alreadyWarned {
		return
	}
	fmt.Fprintf(os.Stderr, "Warning: ignoring redirect from %s to %s because the target has no database or metadata.json; fix or delete the redirect file\n", beadsDir, target)
}

func canonicalizeBeadsDirPath(beadsDir string) string {
	canonical := utils.CanonicalizePath(beadsDir)
	if stable := preferStableBranchWorktreeBeadsDir(canonical); stable != "" {
		return stable
	}
	return canonical
}

type worktreeInfo struct {
	Path     string
	Head     string
	Branch   string
	Detached bool
	Bare     bool
}

func preferStableBranchWorktreeBeadsDir(beadsDir string) string {
	if filepath.Base(beadsDir) != ".beads" {
		return ""
	}

	repoRoot := filepath.Dir(beadsDir)
	if !isDetachedCommitWorktreePath(repoRoot) {
		return ""
	}

	branch, err := selectedBeadsGitOutput(repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch != "HEAD" {
		return ""
	}

	head, err := selectedBeadsGitOutput(repoRoot, "rev-parse", "HEAD")
	if err != nil || head == "" {
		return ""
	}

	worktrees, err := listWorktrees(repoRoot)
	if err != nil {
		return ""
	}

	var candidates []worktreeInfo
	for _, wt := range worktrees {
		if wt.Bare || wt.Detached || wt.Branch == "" {
			continue
		}
		if wt.Head != head || utils.PathsEqual(wt.Path, repoRoot) {
			continue
		}
		candidates = append(candidates, wt)
	}

	if len(candidates) == 0 {
		return ""
	}

	sort.Slice(candidates, func(i, j int) bool {
		iStable := !isDetachedCommitWorktreePath(candidates[i].Path)
		jStable := !isDetachedCommitWorktreePath(candidates[j].Path)
		if iStable != jStable {
			return iStable
		}
		return candidates[i].Path < candidates[j].Path
	})

	stableBeadsDir := filepath.Join(candidates[0].Path, ".beads")
	if info, err := os.Stat(stableBeadsDir); err == nil && info.IsDir() {
		return utils.CanonicalizePath(stableBeadsDir)
	}

	return ""
}

// isDetachedCommitWorktreePath checks if a path follows the megarepo convention
// of placing detached worktrees under refs/commits/<sha>.
func isDetachedCommitWorktreePath(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/refs/commits/")
}

func gitOutput(dir string, args ...string) (string, error) {
	return gitOutputEnv(nil, dir, args...)
}

// selectedBeadsGitOutput probes the repository of an already selected .beads path.
// The shared filter retains NOSYSTEM and null GLOBAL/SYSTEM suppression,
// while discarding custom config paths and inline config overrides.
func selectedBeadsGitOutput(dir string, args ...string) (string, error) {
	return gitOutputEnv(gitenv.ScrubRouting(os.Environ()), dir, args...)
}

func gitOutputEnv(env []string, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // args are internal, not user-supplied
	cmd.Env = env
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func listWorktrees(repoRoot string) ([]worktreeInfo, error) {
	output, err := selectedBeadsGitOutput(repoRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}

	var worktrees []worktreeInfo
	var current *worktreeInfo

	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			if current != nil {
				worktrees = append(worktrees, *current)
			}
			current = &worktreeInfo{
				Path: strings.TrimPrefix(line, "worktree "),
			}
		case current == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			current.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.Branch = strings.TrimPrefix(line, "branch refs/heads/")
		case line == "detached":
			current.Detached = true
		case line == "bare":
			current.Bare = true
		}
	}

	if current != nil {
		worktrees = append(worktrees, *current)
	}

	return worktrees, nil
}

// RedirectInfo contains information about a beads directory redirect.
type RedirectInfo struct {
	// IsRedirected is true if the local .beads has a redirect file
	IsRedirected bool
	// LocalDir is the local .beads directory (the one with the redirect file)
	LocalDir string
	// TargetDir is the actual .beads directory being used (after following redirect)
	TargetDir string
}

// GetRedirectInfo checks if the current beads directory is redirected.
// It searches for the local .beads/ directory and checks if it contains a redirect file.
// Returns RedirectInfo with IsRedirected=true if a redirect is active.
//
// bd-wayc3: This function now also checks the git repo's local .beads directory even when
// BEADS_DIR is set. This handles the case where BEADS_DIR is pre-set to the redirect target
// (e.g., by shell environment or tooling), but we still need to detect that a redirect exists.
func GetRedirectInfo() RedirectInfo {
	return redirectInfoFor(findLocalBdsDirInRepo(), findLocalBeadsDir)
}

// GetDiscoveredRedirectInfo is GetRedirectInfo without the BEADS_DIR override:
// it reports the redirect that discovery finds from the cwd, the one the cwd's
// own workspace holds. GetRedirectInfo cannot answer that once BEADS_DIR is
// set, because when the repo root's .beads holds no redirect it checks
// BEADS_DIR itself. A workspace redirect nested below the repo root or
// inherited by a git worktree is then masked, and a BEADS_DIR naming another
// workspace's redirected .beads reports that redirect as if the cwd held it.
func GetDiscoveredRedirectInfo() RedirectInfo {
	return redirectInfoFor(findLocalBdsDirInRepo(), findDiscoveredLocalBeadsDir)
}

// GetRedirectInfoFrom is GetRedirectInfo for the workspace at dir rather than
// the process cwd: the .beads directory at dir's git repository root is
// checked for a redirect first, then the nearest .beads walking up from dir.
// BEADS_DIR is not consulted, since a caller asking about dir has already
// resolved it (under `bd -C dir` it names the redirect target itself, which
// would mask the clone's redirect). Used by `bd -C dir prime` so the redirect
// notice describes the primed workspace (gastownhall/beads#5509).
//
// NOTE: the non-git fallback here is the walk-up probe alone, so relative to
// GetRedirectInfo this drops three cwd-specific tiers: BEADS_DIR (deliberate,
// see above), the worktree-local redirect / separate-DB probe, and
// GetWorktreeFallbackBeadsDir. Inside a git worktree those tiers can answer
// differently, so a caller that has not already resolved dir the way
// `bd -C dir` does wants GetRedirectInfo, not this.
func GetRedirectInfoFrom(dir string) RedirectInfo {
	// The repository root bounds this answer twice: the repo-local .beads
	// candidate below, and the ancestor walk's user-global skip
	// (skipsUserGlobalBeads) above.
	repoRoot := ""
	if out, err := gitOutput(dir, "rev-parse", "--show-toplevel"); err == nil {
		repoRoot = out
	}
	return redirectInfoFor(repoLocalBeadsDir(repoRoot), func() string { return findBeadsDirUpward(dir, repoRoot) })
}

// redirectInfoFor reports the redirect state given the repo-local .beads
// directory ("" outside a git repository) and a fallback locator for the
// non-git case.
func redirectInfoFor(repoLocalBeadsDir string, fallback func() string) RedirectInfo {
	// First, always check the git repo's local .beads directory for redirects
	// This handles the case where BEADS_DIR is pre-set to the redirect target
	if repoLocalBeadsDir != "" {
		if info := checkRedirectInDir(repoLocalBeadsDir); info.IsRedirected {
			return info
		}
	}

	// Fall back to original logic for non-git-repo cases
	if localBeadsDir := fallback(); localBeadsDir != "" {
		return checkRedirectInDir(localBeadsDir)
	}

	return RedirectInfo{}
}

// checkRedirectInDir checks if a beads directory has a redirect file and returns redirect info.
// Returns RedirectInfo with IsRedirected=true if a valid redirect exists.
func checkRedirectInDir(beadsDir string) RedirectInfo {
	info := RedirectInfo{LocalDir: beadsDir}

	// Check if this directory has a redirect file
	redirectFile := filepath.Join(beadsDir, RedirectFileName)
	if _, err := os.Stat(redirectFile); err != nil {
		// No redirect file
		return info
	}

	// There's a redirect - find the target
	targetDir := FollowRedirect(beadsDir)
	if targetDir == beadsDir {
		// Redirect file exists but failed to resolve (invalid target)
		return info
	}

	info.IsRedirected = true
	info.TargetDir = targetDir
	return info
}

// findLocalBdsDirInRepo finds the .beads directory relative to the git repo root.
// This ignores BEADS_DIR to find the "true local" .beads for redirect detection.
// bd-wayc3: Added to detect redirects even when BEADS_DIR is pre-set.
func findLocalBdsDirInRepo() string {
	return repoLocalBeadsDir(git.GetRepoRoot())
}

// repoLocalBeadsDir returns <repoRoot>/.beads when repoRoot is known and the
// directory exists, else "".
//
// repoRoot is canonicalized here so both locators share one form: the cwd
// variant receives it pre-canonicalized from git.GetRepoRoot(), while the From
// variant hands over raw `git rev-parse --show-toplevel` output, which on
// Windows is `C:/...` or msys `/c/...`. Left un-normalized, the os.Stat below
// misses and the repo-local tier falls through to the walk-up locator — the
// fallback bd-wayc3 exists to beat. Canonicalizing after the "" guard is
// deliberate: utils.CanonicalizePath("") resolves to the process cwd, which
// would leak the cwd's .beads into an answer about another directory.
func repoLocalBeadsDir(repoRoot string) string {
	if repoRoot == "" {
		return ""
	}

	beadsDir := filepath.Join(utils.CanonicalizePath(git.NormalizePath(repoRoot)), ".beads")
	if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
		return beadsDir
	}

	return ""
}

// findLocalBeadsDir finds the local .beads directory without following redirects.
// This is used to detect if a redirect is configured.
func findLocalBeadsDir() string {
	// Check BEADS_DIR environment variable first
	if beadsDir := os.Getenv("BEADS_DIR"); beadsDir != "" {
		return canonicalizeBeadsDirPath(beadsDir)
	}
	return findDiscoveredLocalBeadsDir()
}

// findDiscoveredLocalBeadsDir is findLocalBeadsDir without the BEADS_DIR
// override: the local .beads directory discovery finds from the cwd.
func findDiscoveredLocalBeadsDir() string {
	// For worktrees, check worktree-local redirect first (per-worktree override).
	// Returns the raw worktree .beads dir (not the resolved target) since
	// findLocalBeadsDir doesn't follow redirects — callers use FollowRedirect.
	if git.IsWorktree() {
		if root := git.GetRepoRoot(); root != "" {
			wt := filepath.Join(root, ".beads")
			// Check for redirect file first
			if _, err := os.Stat(filepath.Join(wt, "redirect")); err == nil {
				return wt
			}
			// Check for worktree's own .beads with project files (separate-DB mode)
			if info, err := os.Stat(wt); err == nil && info.IsDir() {
				if hasBeadsProjectFiles(wt) {
					return wt
				}
			}
		}
	}

	if beadsDir := GetWorktreeFallbackBeadsDir(); beadsDir != "" {
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			return beadsDir
		}
	}

	// Walk up directory tree
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return findBeadsDirUpward(cwd, git.GetRepoRoot())
}

// findBeadsDirUpward returns the nearest .beads directory at or above start,
// without following redirects, or "" when there is none. repoRoot is the
// repository root bounding the walk ("" for none); the walk passes over the
// user-global <home>/.beads unless repoRoot is the home directory
// (passOverUserGlobalBeads).
func findBeadsDirUpward(start, repoRoot string) string {
	walk := NewAncestorDirWalk(start, start).passOverUserGlobalBeads(repoRoot, false)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		beadsDir := filepath.Join(dir, ".beads")
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			return beadsDir
		}

	}

	return ""
}

// findDatabaseInBeadsDir searches for a database within a .beads directory.
// Checks metadata.json for the selected implementation's database path. For
// server mode, no local path needs to exist yet: authoritative
// metadata is enough to route the caller without falling through to Dolt.
// Embedded Dolt checks both embeddeddolt/ and the legacy dolt/ path. Returns
// empty string if no database is configured or found.
func findDatabaseInBeadsDir(beadsDir string, _ bool) string {
	// Check for metadata.json first (single source of truth). Discovery reads
	// it without migrating a legacy config.json: callers locate a workspace
	// here before admission has decided whether this build may touch it.
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil {
		// A present but unreadable/invalid metadata file is authoritative. Do
		// not bypass it by discovering a leftover local Dolt directory; callers
		// that need the detailed error should use OpenBestAvailable.
		return ""
	}
	if cfg != nil {
		if !configfile.IsSupportedBackend(cfg.Backend) {
			// Unknown and removed backend markers are not Dolt aliases. Let the
			// storage-selection layer report the metadata error without routing
			// through a leftover local Dolt directory.
			return ""
		}
		// A registered backend whose workspace is the .beads directory has no
		// separately discoverable local database; metadata.json plus its remote
		// store identify the workspace. Return the .beads dir itself so extension
		// callers discover it, mirroring the CLI's registered-workspace path in
		// cmd/bd/main.go instead of falling through to Dolt-only discovery.
		if backends.WorkspaceIsBeadsDir(cfg.GetBackend()) {
			return beadsDir
		}
		// For Dolt server mode, database is on the server - no local directory required
		if cfg.IsDoltServerMode() {
			return cfg.DatabasePath(beadsDir)
		}
		// For embedded Dolt, the engine stores data under .beads/embeddeddolt/,
		// not .beads/dolt/. Check the actual embedded data directory first.
		embeddedPath := filepath.Join(beadsDir, "embeddeddolt")
		if info, err := os.Stat(embeddedPath); err == nil && info.IsDir() {
			return embeddedPath
		}
		// Fall back to configured database path (e.g. .beads/dolt/ for
		// server-mode installs or legacy setups that pre-date embeddeddolt).
		doltPath := cfg.DatabasePath(beadsDir)
		if info, err := os.Stat(doltPath); err == nil && info.IsDir() {
			return doltPath
		}
	}

	// Fall back: check if embeddeddolt or dolt directory exists without metadata.json
	embeddedPath := filepath.Join(beadsDir, "embeddeddolt")
	if info, err := os.Stat(embeddedPath); err == nil && info.IsDir() {
		return embeddedPath
	}
	doltPath := filepath.Join(beadsDir, "dolt")
	if info, err := os.Stat(doltPath); err == nil && info.IsDir() {
		return doltPath
	}

	return ""
}

// Storage provides the minimal interface for extension orchestration
type Storage = storage.Storage

// Transaction provides atomic multi-operation support within a database transaction.
// Use Storage.RunInTransaction() to obtain a Transaction instance.
type Transaction = storage.Transaction

// FindDatabasePath discovers the bd database path using bd's standard search order:
//  1. $BEADS_DIR environment variable (points to .beads directory)
//  2. $BEADS_DB environment variable (points directly to database file, deprecated)
//  3. .beads/*.db in current directory or ancestors
//
// Redirect files are supported: if a .beads/redirect file exists, its contents
// are used as the actual .beads directory path.
//
// Returns empty string if no database is found.
func FindDatabasePath() string {
	// 1. Check BEADS_DIR environment variable (preferred)
	if beadsDir := os.Getenv("BEADS_DIR"); beadsDir != "" {
		// Canonicalize the path to prevent nested .beads directories
		absBeadsDir := canonicalizeBeadsDirPath(beadsDir)

		// Follow redirect if present
		absBeadsDir = FollowRedirect(absBeadsDir)

		// Use helper to find database (no warnings for BEADS_DIR - user explicitly set it)
		if dbPath := findDatabaseInBeadsDir(absBeadsDir, false); dbPath != "" {
			return dbPath
		}

		// BEADS_DIR is set but no database found - this is OK for --no-db mode
		// Return empty string and let the caller handle it
		return ""
	}

	// 2. Check BEADS_DB environment variable (deprecated but still supported)
	if envDB := os.Getenv("BEADS_DB"); envDB != "" {
		absDB := utils.CanonicalizePath(envDB)
		// If BEADS_DB points to a directory rather than a file, treat it
		// like BEADS_DIR to avoid filepath.Dir() resolving one level too
		// high in the caller (cmd/bd/main.go). See GH#2548.
		if info, err := os.Stat(absDB); err == nil && info.IsDir() {
			if dbPath := findDatabaseInBeadsDir(absDB, false); dbPath != "" {
				return dbPath
			}
		}
		return absDB
	}

	// 3. Search for .beads/*.db in current directory and ancestors
	if foundDB := findDatabaseInTree(); foundDB != "" {
		return utils.CanonicalizePath(foundDB)
	}

	// No fallback to ~/.beads - return empty string
	return ""
}

// FindBeadsDirFrom finds the effective .beads/ directory as if discovery
// started from startDir, without changing the process working directory.
// Unlike FindBeadsDir, it does not consult BEADS_DIR: the caller named a
// directory, so path-based discovery (bd -C, hooks, rig tooling) resolves
// that directory's own workspace, and parity with cwd discovery is not
// universal (plain-repository walk-up and invalid redirects keep their
// path-based behavior). For a linked Git worktree, once the walk has
// processed the worktree's own root, a usable shared .beads (via
// git-common-dir) is preferred over ancestors outside the worktree's
// repository (GH#7782), matching FindBeadsDir's worktree fallback order.
func FindBeadsDirFrom(startDir string) string {
	if startDir == "" {
		return ""
	}

	info, err := os.Stat(startDir)
	if err != nil || !info.IsDir() {
		return ""
	}

	startDir = utils.CanonicalizePath(startDir)
	repoRoot := ""
	if out, err := selectedBeadsGitOutput(startDir, "rev-parse", "--show-toplevel"); err == nil {
		repoRoot = utils.CanonicalizePath(out)
	}

	jjSecondaryRoot := ""
	jjPrimaryBeadsDir := ""
	jjPrimaryHasDB := false
	if root, ok := git.JJSecondaryWorkspaceRootFrom(startDir); ok {
		jjSecondaryRoot = utils.CanonicalizePath(root)
		if primaryRoot, err := git.GetJJPrimaryWorkspaceRootFrom(startDir); err == nil && primaryRoot != "" {
			primaryBeadsDir := filepath.Join(primaryRoot, ".beads")
			if info, err := os.Stat(primaryBeadsDir); err == nil && info.IsDir() {
				resolved := FollowRedirect(primaryBeadsDir)
				if hasBeadsProjectFiles(resolved) {
					jjPrimaryBeadsDir = resolved
					jjPrimaryHasDB = hasBeadsDatabase(resolved)
				}
			}
		}
	}

	fallbackBeadsDir := ""
	fallbackResolved := ""
	fallbackHasDB := false
	sharedBeadsDir := ""
	if repoRoot != "" {
		fallbackBeadsDir = worktreeFallbackBeadsDirForRepo(repoRoot)
		if fallbackBeadsDir != "" {
			if fbInfo, err := os.Stat(fallbackBeadsDir); err == nil && fbInfo.IsDir() {
				fallbackResolved = FollowRedirect(fallbackBeadsDir)
				fallbackHasDB = hasBeadsDatabase(fallbackResolved)
				if hasBeadsProjectFiles(fallbackResolved) {
					sharedBeadsDir = fallbackResolved
				}
			}
		}
	}

	walk := NewAncestorDirWalk(startDir, startDir).passOverUserGlobalBeads(repoRoot, true)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		beadsDir := filepath.Join(dir, ".beads")
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			resolved := FollowRedirect(beadsDir)
			isWorktreeRoot := repoRoot != "" && utils.PathsEqual(dir, repoRoot)
			isJJSecondaryRoot := jjSecondaryRoot != "" && utils.PathsEqual(dir, jjSecondaryRoot)
			redirected := !utils.PathsEqual(resolved, beadsDir)
			if isWorktreeRoot && !redirected && fallbackHasDB && !hasBeadsDatabase(resolved) {
				// A worktree root can contain tracked .beads metadata without
				// owning the ignored database directory. Match FindBeadsDir by
				// preferring the shared worktree database in that case. A
				// redirect at the root still wins, as it does there.
			} else if isWorktreeRoot && yieldLocalStore(beadsDir, fallbackResolved) {
				// A metadata-less worktree store yields to the metadata-backed
				// shared workspace (GH#6552). Return that workspace, as
				// FindBeadsDir's 3c does: walking on would reach ancestors
				// outside the repository, such as an unrelated parent .beads.
				return fallbackResolved
			} else if isJJSecondaryRoot && jjPrimaryHasDB && !hasBeadsDatabase(resolved) {
				// A jj secondary workspace can likewise contain inherited
				// .beads metadata without the ignored database directory.
				// Match FindBeadsDir by preferring the primary workspace DB.
			} else if isJJSecondaryRoot && yieldLocalStore(beadsDir, jjPrimaryBeadsDir) {
				// A metadata-less secondary store yields to the metadata-backed
				// primary workspace (GH#6552); return it, as FindBeadsDir's
				// 3'c does.
				return jjPrimaryBeadsDir
			} else if hasBeadsProjectFiles(resolved) {
				return resolved
			}
		}

		// A linked worktree's shared store outranks any ancestor outside the
		// worktree, matching FindBeadsDir's walk bound at the worktree root
		// (GH#7782). Without a usable shared store, keep searching ancestors.
		if sharedBeadsDir != "" && utils.PathsEqual(dir, repoRoot) {
			return sharedBeadsDir
		}
	}

	if fallbackBeadsDir != "" {
		if info, err := os.Stat(fallbackBeadsDir); err == nil && info.IsDir() {
			resolved := FollowRedirect(fallbackBeadsDir)
			if hasBeadsProjectFiles(resolved) {
				return resolved
			}
		}
	}

	if jjPrimaryBeadsDir != "" {
		return jjPrimaryBeadsDir
	}

	return ""
}

// HasProjectFiles reports whether discovery treats beadsDir as a beads
// workspace (hasBeadsProjectFiles). bd run in a directory whose .beads it
// does not treat as one finds no workspace there ("no beads database
// found"), so a path that reaches such a .beads from another workspace
// treats it the same way rather than opening it.
func HasProjectFiles(beadsDir string) bool {
	return hasBeadsProjectFiles(beadsDir)
}

// hasBeadsProjectFiles checks if a .beads directory contains actual project files.
// Returns true if the directory contains any of:
// - metadata.json or config.yaml (project configuration)
// - Any *.db file (excluding backups and vc.db)
// - A dolt/ directory (Dolt database)
//
// Returns false for directories that only contain legacy registry files.
// This prevents FindBeadsDir from returning ~/.beads/ which only has registry.json.
func hasBeadsProjectFiles(beadsDir string) bool {
	// Check for project configuration files
	if _, err := os.Stat(filepath.Join(beadsDir, "metadata.json")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(beadsDir, "config.yaml")); err == nil {
		return true
	}

	// Check for Dolt database directory (server mode uses dolt/, embedded uses embeddeddolt/)
	if info, err := os.Stat(filepath.Join(beadsDir, "dolt")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(beadsDir, "embeddeddolt")); err == nil && info.IsDir() {
		return true
	}

	// Check for database files (excluding backups and vc.db)
	dbMatches, _ := filepath.Glob(filepath.Join(beadsDir, "*.db"))
	for _, match := range dbMatches {
		baseName := filepath.Base(match)
		if !strings.Contains(baseName, ".backup") && baseName != "vc.db" {
			return true
		}
	}

	return false
}

// AncestorDirWalk yields canonical directories from startDir upward, up to and
// including the filesystem root.
//
// The OS temp root is an ancestor ceiling that *ends* the walk rather than
// skipping one directory: a walk that starts below the temp root stops there
// without yielding it, so the temp root's own ancestors are unreachable from
// below. That matters when TMPDIR points inside a project (TMPDIR=$REPO/tmp),
// where the project's own .beads sits above the ceiling and is not discovered
// from a path under $REPO/tmp. Terminating is the deliberate choice: resuming
// above the temp root would let a walk started below it adopt ambient state
// from the temp root's ancestors, which is the capture this ceiling exists to
// prevent. A caller whose actual discovery origin is the temp root may inspect
// that starting directory exactly once, which keeps a deliberately initialized
// /tmp workspace usable without letting ambient /tmp/.beads state capture
// projects below it. Both paths are canonicalized once so macOS
// /var -> /private/var aliases cannot bypass the ceiling.
//
// The filesystem root is yielded. The hand-rolled loops this type replaces were
// inconsistent about it — most stopped before "/" while findDatabaseInTree and
// FindAllDatabases inspected it — and the resolvers are easier to reason about
// when they agree on which ancestors exist. The ceiling is not extended to "/"
// because it guards against ambient state in a world-writable shared root,
// which the filesystem root is not.
//
// BEADS_CEILING_DIRECTORIES (package ceiling) also ends the walk: no directory
// at or above a ceiling containing the origin is yielded.
//
// A walk that discovers a workspace also passes over the account home
// directory, whose .beads is the user-global one, and usually ends there
// (passOverUserGlobalBeads).
type AncestorDirWalk struct {
	next     string
	origin   string
	tempRoot string
	bound    *ceiling.Bound
	done     bool
	home     *userGlobalPass
}

// NewAncestorDirWalk constructs an upward directory walk. originDir is the
// caller's actual discovery start even when startDir begins a later segment of
// a bounded walk.
func NewAncestorDirWalk(startDir, originDir string) *AncestorDirWalk {
	origin := canonicalizeAncestorWalkPath(originDir)
	return &AncestorDirWalk{
		next:     canonicalizeAncestorWalkPath(startDir),
		origin:   origin,
		tempRoot: canonicalizeAncestorWalkPath(os.TempDir()),
		bound:    ceiling.For(origin),
	}
}

// canonicalizeAncestorWalkPath resolves the longest existing ancestor and
// reattaches any missing tail. Discovery often starts from a not-yet-created
// project path; a bare EvalSymlinks would leave /var unresolved while the
// existing temp root resolves to /private/var, defeating the ceiling.
func canonicalizeAncestorWalkPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	cur := filepath.Clean(abs)
	remainder := ""
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			resolved = utils.CanonicalizePath(resolved)
			if remainder == "" {
				return resolved
			}
			return filepath.Join(resolved, remainder)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		remainder = filepath.Join(filepath.Base(cur), remainder)
		cur = parent
	}
}

// Next returns the next directory permitted by the temp-root and
// BEADS_CEILING_DIRECTORIES ceilings and, in a walk that passes over the
// account home directory, by that pass (passOverUserGlobalBeads).
func (w *AncestorDirWalk) Next() (string, bool) {
	dir, ok := w.step()
	if ok && w.home != nil {
		return w.home.visit(w, dir)
	}
	return dir, ok
}

// step returns the next directory permitted by the temp-root and
// BEADS_CEILING_DIRECTORIES ceilings.
func (w *AncestorDirWalk) step() (string, bool) {
	if w == nil || w.done || w.next == "" || w.next == "." {
		return "", false
	}
	dir := w.next
	if w.bound.Excludes(dir) {
		w.done = true
		return "", false
	}
	if w.tempRoot != "" && dir == w.tempRoot && dir != w.origin {
		w.done = true
		return "", false
	}

	parent := filepath.Dir(dir)
	if parent == dir || (w.tempRoot != "" && dir == w.tempRoot) {
		w.done = true
	} else {
		w.next = parent
	}
	return dir, true
}

// hasBeadsDatabase is the strict counterpart to hasBeadsProjectFiles: it
// returns true only when beadsDir contains an actual database — a dolt/
// directory, an embeddeddolt/ directory, or a non-backup *.db file. Mere
// presence of metadata.json / config.yaml / issues.jsonl does not count.
//
// Used by FindBeadsDir's worktree-separate-DB branch to distinguish a
// genuine separate-database worktree (which owns its own Dolt data) from
// a worktree that has inherited tracked .beads/ artifacts through a git
// checkout of the parent repo's working-tree snapshot. Without this strict
// check, the separate-DB branch would match on inherited metadata.json and
// return a broken directory, short-circuiting the shared-DB fallback.
func hasBeadsDatabase(beadsDir string) bool {
	if info, err := os.Stat(filepath.Join(beadsDir, "dolt")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(beadsDir, "embeddeddolt")); err == nil && info.IsDir() {
		return true
	}
	return len(beadsDatabaseFiles(beadsDir)) > 0
}

// beadsDatabaseFiles names, sorted, the *.db files in beadsDir that
// hasBeadsDatabase counts as a database: all but backups and vc.db.
func beadsDatabaseFiles(beadsDir string) []string {
	dbMatches, _ := filepath.Glob(filepath.Join(beadsDir, "*.db"))
	var files []string
	for _, match := range dbMatches {
		baseName := filepath.Base(match)
		if !strings.Contains(baseName, ".backup") && baseName != "vc.db" {
			files = append(files, baseName)
		}
	}
	return files
}

// localStoreYieldsToShared decides whether an implicitly selected worktree or
// jj-secondary .beads directory (local) gives way to the shared workspace
// (shared, already redirect-resolved) during automatic discovery (GH#6552).
//
// A database directory without workspace metadata is what an accidental
// embedded fallback leaves behind; once present it would otherwise outrank
// the shared workspace forever. It yields only when every condition holds:
//   - local owns a database (hasBeadsDatabase) but has neither metadata.json
//     nor config.json. Any local metadata, and any error reading it, keeps
//     the existing separate-database precedence.
//   - local holds no redirect file. A redirect is an explicit selection even
//     when its target is invalid: FindBeadsDir and findDatabaseInTree settle
//     a worktree's redirect (step 3a) before they reach this decision, and
//     refusing here gives FindBeadsDirFrom and the jj paths the same rule.
//   - shared is a different existing directory that discovery accepts as a
//     workspace (hasBeadsProjectFiles) and whose metadata reads cleanly.
//
// Database names and issue counts take no part: names are not identity
// (GetDoltDatabase defaults and env overrides collide) and emptiness would
// require opening the store. Neither directory is modified.
func localStoreYieldsToShared(local, shared string) bool {
	if local == "" || shared == "" || !hasBeadsDatabase(local) {
		return false
	}
	if _, err := os.Stat(filepath.Join(local, RedirectFileName)); err == nil {
		return false
	}
	if cfg, err := configfile.LoadForDiscovery(local); err != nil || cfg != nil {
		return false
	}
	info, err := os.Stat(shared)
	if err != nil || !info.IsDir() {
		return false
	}
	if utils.PathsEqual(utils.CanonicalizePath(local), utils.CanonicalizePath(shared)) {
		return false
	}
	if !hasBeadsProjectFiles(shared) {
		return false
	}
	cfg, err := configfile.LoadForDiscovery(shared)
	return err == nil && cfg != nil
}

// yieldLocalStore applies localStoreYieldsToShared at a discovery decision
// point and, when the local store yields, reports it once per process
// (warnYieldedLocalStoreOnce).
func yieldLocalStore(local, shared string) bool {
	if !localStoreYieldsToShared(local, shared) {
		return false
	}
	warnYieldedLocalStoreOnce(local, shared)
	return true
}

// yieldedLocalStoreWarned holds the canonical local .beads paths that have
// already received the yield warning in this process. Discovery resolves the
// workspace several times per bd invocation; one warning is enough.
var yieldedLocalStoreWarned sync.Map

// warnYieldedLocalStoreOnce tells the user, on stderr and at most once per
// canonical local path per process, that discovery skipped a metadata-less
// local store in favor of the shared workspace. It names what was found in
// the skipped directory (localStoreContents) and the database the shared
// metadata declares; neither proves the skipped store is empty.
//
// It gives no command to run against the skipped directory. Without metadata,
// bd pointed there by BEADS_DIR picks the default database name (creating
// that database when the store has another) or a Dolt server that the
// environment or config.yaml selects, so such a command could show real data
// as empty and add a database to the store. The warning asks for a backup and
// points at docs/reference/worktrees.md, which shows how to inspect a copy.
// Paths and names read from disk are printed through internal/remedy.
func warnYieldedLocalStoreOnce(local, shared string) {
	local = utils.CanonicalizePath(local)
	shared = utils.CanonicalizePath(shared)
	if _, alreadyWarned := yieldedLocalStoreWarned.LoadOrStore(local, struct{}{}); alreadyWarned {
		return
	}

	declared := "shared metadata declares no dolt_database"
	if cfg, err := configfile.LoadForDiscovery(shared); err == nil && cfg != nil && cfg.DoltDatabase != "" {
		declared = fmt.Sprintf("shared metadata declares dolt_database %q", cfg.DoltDatabase)
	}

	fmt.Fprintf(os.Stderr, "Warning: ignoring the beads database in %s because it has no metadata.json or config.json; using the shared workspace %s instead\n", remedy.PrintedValue(local), remedy.PrintedValue(shared))
	fmt.Fprintf(os.Stderr, "  (%s; %s)\n", localStoreContents(local), declared)
	fmt.Fprintln(os.Stderr, "  It may hold issues: back it up before you change or remove it. BEADS_DIR alone can open")
	fmt.Fprintln(os.Stderr, "  or create a different database; to inspect a copy, see")
	fmt.Fprintln(os.Stderr, "  docs/reference/worktrees.md#which-beads-a-worktree-uses")
}

// localStoreContents names, for the yield warning, each database marker
// hasBeadsDatabase counts in beadsDir: the embedded databases by name (or an
// embeddeddolt/ directory holding none), a dolt/ directory, and *.db files.
func localStoreContents(beadsDir string) string {
	var found []string
	if names := configfile.EmbeddedDoltDatabases(beadsDir); len(names) > 0 {
		found = append(found, "embedded databases observed: "+remedy.PrintedList(names, ", "))
	} else if info, err := os.Stat(filepath.Join(beadsDir, "embeddeddolt")); err == nil && info.IsDir() {
		found = append(found, "embeddeddolt/ with no databases observed")
	}
	if info, err := os.Stat(filepath.Join(beadsDir, "dolt")); err == nil && info.IsDir() {
		found = append(found, "a dolt/ directory observed")
	}
	if files := beadsDatabaseFiles(beadsDir); len(files) > 0 {
		found = append(found, "database files observed: "+remedy.PrintedList(files, ", "))
	}
	return strings.Join(found, "; ")
}

// userHomeDir is the home directory whose .beads the ancestor walks pass over
// (skipsUserGlobalBeads). A package var so tests can stub it
// (SetUserHomeDirForTesting).
var userHomeDir = defaultUserHomeDir

// defaultUserHomeDir returns the account's home directory: the OS account
// database's entry for the current user, else $HOME (os.UserHomeDir) when that
// lookup is unavailable (a CGO-free build whose user is not in /etc/passwd),
// or "" when neither names an absolute directory.
//
// The account database comes first, as it does for `bd init`'s home guard
// (cmd/bd resolveUserHomeDir) and for isPathInSafeBoundary, so the walks pass
// over the .beads of the home those guards protect:
//   - test harnesses and sandboxes point $HOME at a scratch directory and run
//     bd there. A .beads bd initialized in that directory is their workspace,
//     not the user's global one, so discovery keeps finding it;
//   - an empty or unset $HOME (env -u HOME, some sudo setups) does not turn
//     the skip off while a walk still climbs into the account's home.
func defaultUserHomeDir() string {
	home := ""
	if u, err := user.Current(); err == nil {
		home = u.HomeDir
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" || !filepath.IsAbs(home) {
		return ""
	}
	return home
}

// SetUserHomeDirForTesting points the user-global skip at home until restore
// runs, so a test in another package can run discovery under a fixture home
// directory. The skip reads the OS account database (defaultUserHomeDir),
// which a test cannot repoint the way it repoints $HOME. Like
// git.PinNoRepositoryUnderForTesting, it lives in production code only so
// that another package's tests can reach it: production code must never call
// it.
//
// WARNING: Not thread-safe. Call it only from a test that does not run in
// parallel.
func SetUserHomeDirForTesting(home string) (restore func()) {
	prev := userHomeDir
	userHomeDir = func() string { return home }
	return func() { userHomeDir = prev }
}

// IsAccountHomeDir reports whether dir is the account home directory
// (userHomeDir), the one whose .beads the ancestor walks pass over as the
// user-global directory. An ancestor walk outside this package that must not
// adopt that directory, such as bd bootstrap's parent-config walk, asks this.
func IsAccountHomeDir(dir string) bool {
	home := userHomeDir()
	return home != "" && utils.PathsEqual(dir, home)
}

// skipsUserGlobalBeads reports whether discovery must pass over dir's .beads
// candidate: dir is the user's home directory (userHomeDir) and repoRoot —
// the repository root bounding the walk, "" when there is none — is not the
// home directory itself. The ancestor walks apply it through
// passOverUserGlobalBeads, which also ends them there.
//
// GH#4402: the explicit ~/.beads fallback was removed on purpose
// (a971762b0e, FindDatabasePath: "No fallback to ~/.beads"), but outside a
// repository the ancestor walks had no boundary left above the home
// directory, and hasBeadsProjectFiles is a content guard, not a boundary
// guard: a legacy ~/.beads holding config.yaml or a database let the walk
// adopt the user-global directory as a workspace, so writes (bd remember,
// bd admin reset) landed in the global database with no warning. The skip is
// positional — only the walk's own <home>/.beads candidate is passed over,
// together with any redirect file inside it, while a project's
// .beads/redirect pointing at <home>/.beads remains an explicit on-disk
// choice, and BEADS_DIR, BEADS_DB and --db never reach discovery at all.
// When the bounding repository root IS the home directory (a dotfiles
// repository), ~/.beads is that repository's own beads directory and is not
// skipped.
func skipsUserGlobalBeads(dir, repoRoot string) bool {
	if !IsAccountHomeDir(dir) {
		return false
	}
	// Never canonicalize a "" repoRoot for comparison: it resolves to the
	// process cwd (see repoLocalBeadsDir for the same trap).
	if repoRoot != "" && utils.PathsEqual(repoRoot, dir) {
		return false
	}
	return true
}

// userGlobalPass is how an ancestor walk passes over the account home
// directory (passOverUserGlobalBeads).
type userGlobalPass struct {
	home   string // the account home directory, canonical
	root   string // the bounding repository root when it lies above home, else ""
	record bool   // record the pass for SkippedUserGlobalBeadsDir
	passed bool   // the walk is past the home directory
}

// passOverUserGlobalBeads makes w pass over the account home directory
// (userHomeDir), whose .beads is the user-global one (skipsUserGlobalBeads),
// unless repoRoot, the repository root bounding the walk ("" for none), is
// the home directory itself.
//
// The walk does not yield the home directory, and it ends there: nothing
// above the home directory is a workspace of a directory under it, so a .beads
// up there (/home/.beads, /.beads), which the user-global one used to shadow,
// is not adopted in its place. Only a repository root above the home
// directory takes the walk past it, up to that root and no further. bd
// bootstrap's parent-config walk (cmd/bd findParentConfig) ends at the home
// directory too, and never goes past it, even below such a root.
//
// With record set (the walks that select the workspace), the pass is
// recorded for SkippedUserGlobalBeadsDir where it can be why selection finds
// no workspace: no repository bounds the walk, or the walk starts in the home
// directory. A walk that meets the home directory on its way to another
// repository root, as a linked worktree's walk toward a main checkout that
// lies elsewhere does, records nothing: inside a repository the remedy is
// that repository's own .beads, not BEADS_DIR=~/.beads.
func (w *AncestorDirWalk) passOverUserGlobalBeads(repoRoot string, record bool) *AncestorDirWalk {
	home := userHomeDir()
	if home == "" {
		return w
	}
	pass := &userGlobalPass{home: canonicalizeAncestorWalkPath(home)}
	if repoRoot != "" {
		root := canonicalizeAncestorWalkPath(repoRoot)
		if root == pass.home {
			return w
		}
		if dirIsAbove(root, pass.home) {
			pass.root = root
		}
	}
	pass.record = record && (repoRoot == "" || w.origin == pass.home)
	w.home = pass
	return w
}

// visit is Next's answer for dir, the next directory the ceilings permit: at
// the home directory, it records the pass and ends the walk, or, below a
// repository root above the home directory, yields the directory above it in
// its place and ends the walk at that root.
func (p *userGlobalPass) visit(w *AncestorDirWalk, dir string) (string, bool) {
	if dir == p.home {
		if p.record {
			recordPassedOverUserGlobalBeads(filepath.Join(dir, ".beads"))
		}
		if p.root == "" {
			w.done = true
			return "", false
		}
		p.passed = true
		var ok bool
		if dir, ok = w.step(); !ok {
			return "", false
		}
	}
	if p.passed && dir == p.root {
		w.done = true
	}
	return dir, true
}

// dirIsAbove reports whether dir is a proper ancestor of path; both are
// canonical (canonicalizeAncestorWalkPath).
func dirIsAbove(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// passedOverUserGlobalBeads is the <home>/.beads directory a
// workspace-selection walk passed over in this process (GH#4402), or "" until
// one does. SkippedUserGlobalBeadsDir reports it; ResetCaches clears it.
var passedOverUserGlobalBeads struct {
	sync.Mutex
	dir string
}

// recordPassedOverUserGlobalBeads records beadsDir as the user-global
// directory workspace selection passed over (SkippedUserGlobalBeadsDir).
func recordPassedOverUserGlobalBeads(beadsDir string) {
	passedOverUserGlobalBeads.Lock()
	passedOverUserGlobalBeads.dir = beadsDir
	passedOverUserGlobalBeads.Unlock()
}

// selectionSkipsUserGlobalBeads is skipsUserGlobalBeads for
// findDatabaseInTree's check of the working directory itself, which runs
// before its walk. A pass there is a walk starting in the home directory, so
// it is recorded (passOverUserGlobalBeads).
func selectionSkipsUserGlobalBeads(dir, repoRoot string) bool {
	if !skipsUserGlobalBeads(dir, repoRoot) {
		return false
	}
	recordPassedOverUserGlobalBeads(filepath.Join(dir, ".beads"))
	return true
}

// SkippedUserGlobalBeadsDir returns the user-global <home>/.beads directory
// that a workspace-selection walk in this process passed over, or "" when
// none did or the directory holds no workspace to name.
//
// It reports a skip that happened, not one a walk might make. Inside a git
// repository under the home directory, selection stops at the repository root
// before it reaches the home directory, and a walk that meets the home
// directory on its way to another repository root (a linked worktree whose
// main checkout lies elsewhere) does not record it (passOverUserGlobalBeads).
// An explicit BEADS_DIR or BEADS_DB runs no walk at all. None of them gets
// the directory named. The directory is named only when it holds a redirect
// file, metadata.json or a database (hasBeadsDatabase): a config.yaml-only
// <home>/.beads holds the user's configuration, not a workspace.
//
// cmd/bd uses this to name the skipped directory in its no-workspace
// refusals and in `bd where`.
func SkippedUserGlobalBeadsDir() string {
	passedOverUserGlobalBeads.Lock()
	beadsDir := passedOverUserGlobalBeads.dir
	passedOverUserGlobalBeads.Unlock()
	if beadsDir == "" {
		return ""
	}
	if info, err := os.Stat(beadsDir); err != nil || !info.IsDir() {
		return ""
	}
	if _, err := os.Stat(filepath.Join(beadsDir, RedirectFileName)); err == nil {
		return beadsDir
	}
	if _, err := os.Stat(filepath.Join(beadsDir, "metadata.json")); err == nil {
		return beadsDir
	}
	if hasBeadsDatabase(beadsDir) {
		return beadsDir
	}
	return ""
}

// SkipsUserGlobalBeadsAt reports whether implicit discovery from the current
// working directory passes over dir's .beads as the user-global directory:
// dir is the home directory, and the working directory's repository root is
// not (skipsUserGlobalBeads). bd import asks this about the working
// directory before it falls back to the working directory's own .beads, so
// a run from the home directory does not write into the global database.
func SkipsUserGlobalBeadsAt(dir string) bool {
	return skipsUserGlobalBeads(dir, findGitRoot())
}

// ExplicitBeadsDir returns the .beads directory named by the BEADS_DIR
// environment variable, canonicalized and with any redirect followed, or ""
// when BEADS_DIR is unset. Unlike FindBeadsDir it does not require the
// directory to exist or to hold project files, so commands that create a
// workspace can target the caller's explicit choice instead of CWD.
func ExplicitBeadsDir() string {
	beadsDir := os.Getenv("BEADS_DIR")
	if beadsDir == "" {
		return ""
	}
	return FollowRedirect(canonicalizeBeadsDirPath(beadsDir))
}

// ProjectRootNamedAsBeadsDir reports the mistake of pointing BEADS_DIR at a
// project root instead of at the .beads directory inside it: beadsDir is not
// a beads directory itself, and the .beads directory directly inside it holds
// a workspace (or redirects to one). It returns that .beads directory, the
// path the caller most likely meant.
//
// An explicit BEADS_DIR is authoritative, so discovery does not look inside
// or above the directory it names. That is right for every command that uses
// a workspace, which then reports that none was found. `bd init` creates
// one, so without this check it writes a second workspace into the project
// root, beside the real one (GH#7034).
//
// What makes beadsDir a beads directory of its own, and so never reported:
// it is named .beads, it holds a redirect, or it holds beads metadata
// (holdsBeadsMetadata). The looser test discovery uses (any config.yaml,
// metadata.json, *.db, dolt or embeddeddolt entry) is not used for it,
// because a project root often holds a config.yaml, a metadata.json, a
// config.json or a database file of its own, and an earlier bd command run
// with the same slip can leave an embeddeddolt directory there. None of
// those says the root was meant as the workspace while a real one sits in
// its .beads.
func ProjectRootNamedAsBeadsDir(beadsDir string) (string, bool) {
	if beadsDir == "" {
		return "", false
	}
	named := utils.CanonicalizePath(beadsDir)
	if filepath.Base(named) == ".beads" {
		return "", false
	}
	nested := filepath.Join(named, ".beads")
	if info, err := os.Stat(nested); err != nil || !info.IsDir() {
		return "", false
	}
	if !hasBeadsProjectFiles(FollowRedirect(nested)) {
		return "", false
	}
	if FollowRedirect(named) != named || holdsBeadsMetadata(named) {
		return "", false
	}
	return nested, true
}

// holdsBeadsMetadata reports whether dir holds a metadata.json (or the legacy
// config.json) that beads wrote. A project keeps files of those names for
// settings of its own, often under the keys beads uses ({"database":
// "postgres://localhost/app"}, {"backend": "http://localhost:3000"}), so a
// key alone does not count. Only what beads alone writes does: a Dolt mode or
// a Dolt database name; a backend this bd selects storage by (dolt, or one
// this build registers), which bd init records in every metadata.json it
// writes; or a database named as beads names it, "dolt", or "beads.db", the
// default of every bd before Dolt. The name of a removed backend (sqlite,
// postgres, mysql), a project_id, and a database named for a *.db file beside
// the metadata are not counted: other tools write those too, and a project's
// own config must not make ProjectRootNamedAsBeadsDir stand aside. It reads
// without migrating, so asking has no effect.
func holdsBeadsMetadata(dir string) bool {
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil || cfg == nil {
		return false
	}
	if cfg.DoltMode != "" || cfg.DoltDatabase != "" {
		return true
	}
	if cfg.Backend != "" && configfile.IsSupportedBackend(cfg.Backend) {
		return true
	}
	return cfg.Database == "dolt" || cfg.Database == CanonicalDatabaseName
}

// FindBeadsDir finds the .beads/ directory in the current directory tree.
// Returns empty string if not found.
//
// Resolution order:
//  1. BEADS_DIR environment variable (highest priority). An explicit
//     BEADS_DIR is authoritative: when it does not (yet) hold project files,
//     FindBeadsDir returns "" instead of discovering some other workspace.
//  2. Walk up from CWD toward repo root boundary, checking each directory
//     for .beads/ with valid project files. For worktrees, stops at the
//     worktree root; for non-worktrees, stops at the git root.
//  3. Worktree-specific fallback: per-worktree redirect, worktree's own
//     .beads (separate-DB mode), shared .beads via git-common-dir.
//  4. Extended walk from the boundary to the main repo root (worktrees)
//     or checks the git root itself (non-worktrees).
//
// Validates that directories contain actual project files (metadata.json,
// config.yaml, dolt/, embeddeddolt/, or *.db).
// Redirect files are supported: if a .beads/redirect file exists, its
// contents are used as the actual .beads directory path.
func FindBeadsDir() string {
	// 1. Check BEADS_DIR environment variable (preferred)
	if absBeadsDir := ExplicitBeadsDir(); absBeadsDir != "" {
		if info, err := os.Stat(absBeadsDir); err == nil && info.IsDir() {
			// Validate directory contains actual project files
			if hasBeadsProjectFiles(absBeadsDir) {
				return absBeadsDir
			}
		}

		// The caller named this directory explicitly. Walking up from CWD
		// here would bind an unrelated ancestor workspace (and PersistentPreRun
		// would then rewrite BEADS_DIR to it), so `bd init` and every other
		// command would act on the wrong store. Report "not found" instead,
		// matching FindDatabasePath.
		return ""
	}

	// 2. Walk up from CWD toward the repo root, checking each directory for .beads/.
	// This replaces the former step 1b (CWD-only check) with a proper ancestor walk,
	// fixing the case where CWD is a subdirectory within a rig (not the rig root itself).
	// For worktrees, the walk stops at the worktree root boundary to avoid finding
	// git-tracked .beads/ at the worktree root that has metadata but no database.
	// The worktree-specific fallback logic (step 3) handles worktree root resolution.
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}

	gitRoot := findGitRoot()

	// Determine the walk-up boundary: worktree root for worktrees, git root otherwise.
	// We stop BEFORE the boundary so worktree fallback logic can handle the root's .beads/.
	isWt := git.IsWorktree()
	// A jj secondary workspace is inside the primary's git tree but is not a git
	// worktree. git.GetRepoRoot() returns the PRIMARY workspace root in that case,
	// so without correction the walk would cross the secondary workspace boundary and
	// find the secondary's git-tracked .beads/ (which has config files but no DB).
	// Treat the jj secondary workspace root as the walk boundary, then step 3 below
	// handles the fallback to the primary's .beads/ exactly like git worktrees do.
	var jjSecondaryRoot string
	var isJJSecondary bool
	if !isWt {
		jjSecondaryRoot, isJJSecondary = git.JJSecondaryWorkspaceRoot()
	}
	walkBoundary := gitRoot
	if isWt {
		// For worktrees, stop the walk at the worktree root.
		// The worktree root's .beads/ may be git-tracked metadata without a real database;
		// the worktree fallback logic (step 3) handles this correctly.
		walkBoundary = git.GetRepoRoot()
	} else if isJJSecondary {
		walkBoundary = jjSecondaryRoot
	}

	// Canonicalize both walk start and walk boundary so the `dir == walkBoundary`
	// comparison below works even when the two come from different sources
	// (os.Getwd() often returns unresolved symlinks like /var/... on macOS
	// while git rev-parse returns the canonical /private/var/... form). Without
	// this, the boundary check silently never matches and the walk overshoots
	// the worktree root — finding an inherited .beads/ directory there and
	// short-circuiting the worktree-fallback logic in step 3.
	cwdCanonical := utils.CanonicalizePath(cwd)
	walkBoundaryCanonical := ""
	if walkBoundary != "" {
		walkBoundaryCanonical = utils.CanonicalizePath(walkBoundary)
	}
	walk := NewAncestorDirWalk(cwdCanonical, cwdCanonical).passOverUserGlobalBeads(walkBoundaryCanonical, true)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		// Stop at the walk boundary (exclusive — don't check this directory).
		// For worktrees: stops before worktree root so step 3 handles it.
		// For non-worktrees: stops before git root (which is checked below in the
		// post-worktree walk, step 4).
		if walkBoundaryCanonical != "" && dir == walkBoundaryCanonical {
			break
		}
		beadsDir := filepath.Join(dir, ".beads")
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			beadsDir = FollowRedirect(beadsDir)
			if hasBeadsProjectFiles(beadsDir) {
				return beadsDir
			}
		}

	}

	// 3. Worktree-specific fallback: redirect, own .beads, shared .beads.
	// This runs after the walk-up so that rig subdirectories win, but before
	// the extended walk (step 4) so worktree-aware logic is preferred.
	var mainRepoRoot string
	if isWt {
		// 3a. Per-worktree redirect override
		if target := worktreeRedirectTarget(); target != "" {
			if info, err := os.Stat(target); err == nil && info.IsDir() {
				if hasBeadsProjectFiles(target) {
					return target
				}
			}
		}

		// 3b. Worktree's own .beads (separate-DB mode, no redirect).
		//
		// Only accept the worktree-local .beads/ as separate-DB if it owns an
		// actual database (dolt/, embeddeddolt/, or a *.db file). A worktree
		// that only has metadata.json / config.yaml / issues.jsonl is almost
		// certainly carrying tracked artifacts from the parent repo's
		// working-tree snapshot — `git worktree add` checks them out, but the
		// dolt/ data directory is gitignored and therefore absent. Returning
		// such a directory short-circuits the shared-DB fallback (3c) and
		// causes bd to spawn a sidecar Dolt server against an empty data
		// directory, which cannot serve the project's database.
		//
		// If no fallback is available (non-worktree edge case, or the main
		// repo itself has no .beads/), fall back to hasBeadsProjectFiles so a
		// fresh `bd init` can still locate the nascent project directory.
		//
		// A database without metadata.json/config.json yields to a
		// metadata-backed shared workspace (localStoreYieldsToShared, GH#6552).
		if worktreeRoot := git.GetRepoRoot(); worktreeRoot != "" {
			worktreeBeadsDir := filepath.Join(worktreeRoot, ".beads")
			if info, err := os.Stat(worktreeBeadsDir); err == nil && info.IsDir() {
				yielded := false
				if hasBeadsDatabase(worktreeBeadsDir) {
					if !yieldLocalStore(worktreeBeadsDir, resolvedWorktreeFallbackBeadsDir()) {
						return worktreeBeadsDir
					}
					yielded = true
				}
				// Lenient acceptance only when there is no shared .beads with
				// a real database to fall back to, and never for a store that
				// just yielded: 3c returns the shared workspace it yielded to.
				// A shared or external server may have no local database
				// directory, so server metadata counts as a database here, as
				// it does in FindDatabasePath.
				fallback := GetWorktreeFallbackBeadsDir()
				fallbackHasDB := false
				if fallback != "" {
					if fbInfo, err := os.Stat(fallback); err == nil && fbInfo.IsDir() {
						resolved := FollowRedirect(fallback)
						fallbackHasDB = hasBeadsDatabase(resolved) || findDatabaseInBeadsDir(resolved, true) != ""
					}
				}
				if !yielded && !fallbackHasDB && hasBeadsProjectFiles(worktreeBeadsDir) {
					return worktreeBeadsDir
				}
			}
		}

		// 3c. Fall back to the canonical shared .beads for this worktree.
		if fallbackBeadsDir := GetWorktreeFallbackBeadsDir(); fallbackBeadsDir != "" {
			if info, err := os.Stat(fallbackBeadsDir); err == nil && info.IsDir() {
				fallbackBeadsDir = FollowRedirect(fallbackBeadsDir)
				if hasBeadsProjectFiles(fallbackBeadsDir) {
					return fallbackBeadsDir
				}
			}
		}

		var err error
		mainRepoRoot, err = git.GetMainRepoRoot()
		if err != nil {
			mainRepoRoot = ""
		}
	} else if isJJSecondary {
		// 3'. JJ secondary fallback: mirror of step 3 for git worktrees
		// (no 3'a — jj has no per-workspace redirect equivalent).
		jjPrimaryRoot, jjPrimaryErr := git.GetJJPrimaryWorkspaceRoot()

		// 3'b. Only accept the secondary's own .beads/ if it owns a real database.
		// Otherwise it's git-tracked config inherited from the primary; fall through.
		// A metadata-less database yields to a metadata-backed primary
		// workspace (localStoreYieldsToShared, GH#6552).
		if jjSecondaryRoot != "" {
			secondaryBeadsDir := filepath.Join(jjSecondaryRoot, ".beads")
			if info, err := os.Stat(secondaryBeadsDir); err == nil && info.IsDir() {
				yielded := false
				if hasBeadsDatabase(secondaryBeadsDir) {
					if !yieldLocalStore(secondaryBeadsDir, resolvedJJPrimaryBeadsDir(jjPrimaryRoot, jjPrimaryErr)) {
						return secondaryBeadsDir
					}
					yielded = true
				}
				// Lenient acceptance only when the primary has no DB to fall
				// back to, and never for a store that just yielded: 3'c
				// returns the primary workspace it yielded to.
				primaryFallbackHasDB := false
				if jjPrimaryErr == nil && jjPrimaryRoot != "" {
					primaryBeadsDir := filepath.Join(jjPrimaryRoot, ".beads")
					if pInfo, pErr := os.Stat(primaryBeadsDir); pErr == nil && pInfo.IsDir() {
						primaryFallbackHasDB = hasBeadsDatabase(FollowRedirect(primaryBeadsDir))
					}
				}
				if !yielded && !primaryFallbackHasDB && hasBeadsProjectFiles(secondaryBeadsDir) {
					return secondaryBeadsDir
				}
			}
		}

		// 3'c.
		if jjPrimaryErr == nil && jjPrimaryRoot != "" {
			primaryBeadsDir := filepath.Join(jjPrimaryRoot, ".beads")
			if info, err := os.Stat(primaryBeadsDir); err == nil && info.IsDir() {
				resolved := FollowRedirect(primaryBeadsDir)
				if hasBeadsProjectFiles(resolved) {
					return resolved
				}
			}
			mainRepoRoot = jjPrimaryRoot
		}
	}

	// 4. Extended walk: from walk boundary to git/main-repo root.
	// For non-worktrees, this checks the git root itself (the walk-up in step 2
	// stopped before it). For worktrees, this walks from worktree root to main
	// repo root, handling edge cases where .beads/ is between the two.
	// Skip if there was no walk boundary (step 2 already searched everything).
	if walkBoundary != "" {
		extendedRoot := gitRoot
		if (isWt || isJJSecondary) && mainRepoRoot != "" {
			extendedRoot = mainRepoRoot
		}
		// Canonicalize the extended-root so the `dir == extendedRoot` check
		// matches when extendedRoot came from a git helper (canonical) and
		// the starting `dir` came from walkBoundary (also canonicalized
		// above). Keeps the walk bounded on macOS-style /var → /private/var.
		extendedRootCanonical := ""
		if extendedRoot != "" {
			extendedRootCanonical = utils.CanonicalizePath(extendedRoot)
		}

		extendedWalk := NewAncestorDirWalk(walkBoundaryCanonical, cwdCanonical).passOverUserGlobalBeads(extendedRootCanonical, true)
		for dir, ok := extendedWalk.Next(); ok; dir, ok = extendedWalk.Next() {
			beadsDir := filepath.Join(dir, ".beads")
			if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
				beadsDir = FollowRedirect(beadsDir)
				if hasBeadsProjectFiles(beadsDir) {
					return beadsDir
				}
			}

			// Stop at the extended root
			if extendedRootCanonical != "" && dir == extendedRootCanonical {
				break
			}

		}
	}

	return ""
}

// DatabaseInfo contains information about a discovered beads database
type DatabaseInfo struct {
	Path       string // Full path to the .db file
	BeadsDir   string // Parent .beads directory
	IssueCount int    // Number of issues (-1 if unknown)
}

// findGitRoot returns the root directory of the current git repository,
// or empty string if not in a git repository. Used to limit directory
// tree walking to within the current git repo.
//
// This function delegates to git.GetRepoRoot() which is worktree-aware
// and handles Windows path normalization.
func findGitRoot() string {
	return git.GetRepoRoot()
}

// GetWorktreeFallbackBeadsDir returns the canonical shared .beads location for
// the current git worktree when no local redirect or worktree-local .beads is present.
func GetWorktreeFallbackBeadsDir() string {
	if !git.IsWorktree() {
		return ""
	}

	commonDir, err := git.GetGitCommonDir()
	if err != nil || commonDir == "" {
		return ""
	}

	commonDir = utils.CanonicalizePath(commonDir)
	if filepath.Base(commonDir) == ".git" {
		return filepath.Join(filepath.Dir(commonDir), ".beads")
	}

	return filepath.Join(commonDir, ".beads")
}

// resolvedWorktreeFallbackBeadsDir returns the redirect-resolved shared
// .beads directory for the current git worktree, or "" when there is none
// or it is not an existing directory.
func resolvedWorktreeFallbackBeadsDir() string {
	fallback := GetWorktreeFallbackBeadsDir()
	if fallback == "" {
		return ""
	}
	if info, err := os.Stat(fallback); err != nil || !info.IsDir() {
		return ""
	}
	return FollowRedirect(fallback)
}

// resolvedJJPrimaryBeadsDir returns the redirect-resolved .beads directory of
// the jj primary workspace, or "" when the primary is unknown or has none.
func resolvedJJPrimaryBeadsDir(primaryRoot string, primaryErr error) string {
	if primaryErr != nil || primaryRoot == "" {
		return ""
	}
	primaryBeadsDir := filepath.Join(primaryRoot, ".beads")
	if info, err := os.Stat(primaryBeadsDir); err != nil || !info.IsDir() {
		return ""
	}
	return FollowRedirect(primaryBeadsDir)
}

// ResolveBeadsDirForRepo returns the effective .beads directory for a repo path.
// It prefers a local .beads directory and otherwise falls back to the shared
// worktree location derived from git-common-dir.
//
// Unlike FindBeadsDir, this helper does not use BEADS_DIR and does not walk up
// from CWD. Callers that care about nested rig directories should resolve those
// before falling back to this repo-scoped helper.
func ResolveBeadsDirForRepo(repoPath string) string {
	repoPath = utils.CanonicalizePath(repoPath)
	localBeadsDir := filepath.Join(repoPath, ".beads")
	if info, err := os.Stat(localBeadsDir); err == nil && info.IsDir() {
		return FollowRedirect(localBeadsDir)
	}

	if fallback := worktreeFallbackBeadsDirForRepo(repoPath); fallback != "" {
		return FollowRedirect(fallback)
	}

	return FollowRedirect(localBeadsDir)
}

func worktreeFallbackBeadsDirForRepo(repoPath string) string {
	cmd := exec.Command("git", "-C", repoPath, "rev-parse", "--git-dir", "--git-common-dir")
	cmd.Env = gitenv.ScrubRouting(os.Environ())
	output, err := cmd.Output()
	if err != nil {
		return ""
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) < 2 {
		return ""
	}

	gitDir := gitPathForRepo(repoPath, strings.TrimSpace(lines[0]))
	commonDir := gitPathForRepo(repoPath, strings.TrimSpace(lines[1]))
	if gitDir == "" || commonDir == "" || utils.PathsEqual(gitDir, commonDir) {
		return ""
	}

	if filepath.Base(commonDir) == ".git" {
		return filepath.Join(filepath.Dir(commonDir), ".beads")
	}

	return filepath.Join(commonDir, ".beads")
}

func gitPathForRepo(repoPath, path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoPath, path)
	}
	return utils.CanonicalizePath(path)
}

// worktreeRedirectTarget returns the resolved redirect target for the current
// worktree's .beads/redirect file, or empty string if not in a worktree or no
// redirect exists. This centralizes the per-worktree redirect override logic
// used by findLocalBeadsDir, FindBeadsDir, and findDatabaseInTree.
func worktreeRedirectTarget() string {
	if !git.IsWorktree() {
		return ""
	}
	worktreeRoot := git.GetRepoRoot()
	if worktreeRoot == "" {
		return ""
	}
	worktreeBeadsDir := filepath.Join(worktreeRoot, ".beads")
	redirectFile := filepath.Join(worktreeBeadsDir, "redirect")
	if _, err := os.Stat(redirectFile); err != nil {
		return ""
	}
	target := FollowRedirect(worktreeBeadsDir)
	if target == worktreeBeadsDir {
		// Redirect file exists but FollowRedirect returned the original path
		// (empty/invalid content). Return the raw .beads dir so callers that
		// only need to know a redirect *exists* (findLocalBeadsDir) still work.
		return worktreeBeadsDir
	}
	return target
}

// findDatabaseInTree walks up the directory tree looking for .beads/*.db
// Stops at the git repository root to avoid finding unrelated databases.
// For worktrees, searches the main repository root first, then falls back to worktree.
// Prefers config.json, falls back to beads.db, and warns if multiple .db files exist.
// Redirect files are supported: if a .beads/redirect file exists, its contents
// are used as the actual .beads directory path.
func findDatabaseInTree() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}

	// Canonicalize the starting directory so the gitRoot boundary comparison
	// below matches. utils.CanonicalizePath resolves symlinks AND normalizes
	// case on macOS/Windows — the same form git helpers return — so the
	// eventual `dir == gitRoot` check doesn't silently overshoot on
	// /var → /private/var or case-insensitive filesystems. Matches the
	// canonicalization strategy in FindBeadsDir.
	dir = utils.CanonicalizePath(dir)

	// The repository root bounds the user-global skip below (and the walk's
	// break boundary further down). Computed here so the cwd check participates
	// in the skip too: standing in the home directory itself must not adopt
	// <home>/.beads unless the home directory is the repository root.
	gitRoot := findGitRoot()

	isWt := git.IsWorktree()
	var jjSecondaryRoot string
	var isJJSecondary bool
	if !isWt {
		jjSecondaryRoot, isJJSecondary = git.JJSecondaryWorkspaceRoot()
	}

	// Check cwd first — a rig subdirectory with its own .beads/ takes
	// priority over the git root's .beads/ (same fix as FindBeadsDir step 1b).
	//
	// Skip the CWD check at the worktree root (git worktree) or jj secondary
	// workspace root: those directories may contain git-tracked metadata
	// (metadata.json, config.yaml) without a real database. In server mode,
	// findDatabaseInBeadsDir returns a path regardless of whether the data
	// directory exists, so without this skip bd would open an empty DB.
	{
		skipCwdCheck := selectionSkipsUserGlobalBeads(dir, gitRoot) ||
			(isWt && dir == utils.CanonicalizePath(git.GetRepoRoot())) ||
			(isJJSecondary && dir == utils.CanonicalizePath(jjSecondaryRoot))
		if !skipCwdCheck {
			cwdBeadsDir := filepath.Join(dir, ".beads")
			if info, err := os.Stat(cwdBeadsDir); err == nil && info.IsDir() {
				cwdBeadsDir = FollowRedirect(cwdBeadsDir)
				if dbPath := findDatabaseInBeadsDir(cwdBeadsDir, true); dbPath != "" {
					return dbPath
				}
			}
		}
	}

	// Check if we're in a git worktree or jj secondary workspace.
	var mainRepoRoot string
	// yieldedBeadsDir is the canonical local .beads whose metadata-less store
	// yielded to the shared workspace (GH#6552). The trailing ancestor walk
	// must not select it again when the shared workspace has no local data
	// (e.g. embedded metadata without an embeddeddolt/ directory).
	yieldedBeadsDir := ""
	if isWt {
		// Per-worktree redirect override
		if target := worktreeRedirectTarget(); target != "" {
			if dbPath := findDatabaseInBeadsDir(target, true); dbPath != "" {
				return dbPath
			}
		}

		// Worktree's own .beads (separate-DB mode, no redirect).
		// Only use it if the worktree has an actual database (dolt/, embeddeddolt/,
		// or *.db). A worktree that only has git-tracked metadata (metadata.json
		// with dolt_mode=server, config.yaml, etc.) should fall through to the
		// shared fallback below. This mirrors FindBeadsDir step 3b's
		// hasBeadsDatabase guard and prevents duplicate server spawns. A
		// metadata-less store yields to a metadata-backed shared workspace
		// (localStoreYieldsToShared, GH#6552).
		if worktreeRoot := git.GetRepoRoot(); worktreeRoot != "" {
			worktreeBeadsDir := filepath.Join(worktreeRoot, ".beads")
			if info, err := os.Stat(worktreeBeadsDir); err == nil && info.IsDir() {
				if hasBeadsDatabase(worktreeBeadsDir) {
					if yieldLocalStore(worktreeBeadsDir, resolvedWorktreeFallbackBeadsDir()) {
						yieldedBeadsDir = utils.CanonicalizePath(worktreeBeadsDir)
					} else if dbPath := findDatabaseInBeadsDir(worktreeBeadsDir, true); dbPath != "" {
						return dbPath
					}
				}
			}
		}

		// Fall back: search the canonical shared .beads for this worktree.
		if fallbackBeadsDir := GetWorktreeFallbackBeadsDir(); fallbackBeadsDir != "" {
			if info, err := os.Stat(fallbackBeadsDir); err == nil && info.IsDir() {
				fallbackBeadsDir = FollowRedirect(fallbackBeadsDir)
				if dbPath := findDatabaseInBeadsDir(fallbackBeadsDir, true); dbPath != "" {
					return dbPath
				}
			}
		}
		var err error
		mainRepoRoot, err = git.GetMainRepoRoot()
		if err != nil {
			mainRepoRoot = ""
		}
		// If not found in main repo, fall back to worktree search below
	} else if isJJSecondary {
		jjPrimaryRoot, jjPrimaryErr := git.GetJJPrimaryWorkspaceRoot()

		// Separate-DB mode: only honor secondary's .beads/ if it owns a real DB;
		// otherwise it's inherited git-tracked config and we want the primary.
		// A metadata-less database yields to a metadata-backed primary
		// workspace (localStoreYieldsToShared, GH#6552).
		if jjSecondaryRoot != "" {
			secondaryBeadsDir := filepath.Join(jjSecondaryRoot, ".beads")
			if info, err := os.Stat(secondaryBeadsDir); err == nil && info.IsDir() {
				if hasBeadsDatabase(secondaryBeadsDir) {
					if yieldLocalStore(secondaryBeadsDir, resolvedJJPrimaryBeadsDir(jjPrimaryRoot, jjPrimaryErr)) {
						yieldedBeadsDir = utils.CanonicalizePath(secondaryBeadsDir)
					} else if dbPath := findDatabaseInBeadsDir(secondaryBeadsDir, true); dbPath != "" {
						return dbPath
					}
				}
			}
		}

		if jjPrimaryErr == nil && jjPrimaryRoot != "" {
			primaryBeadsDir := filepath.Join(jjPrimaryRoot, ".beads")
			if info, err := os.Stat(primaryBeadsDir); err == nil && info.IsDir() {
				primaryBeadsDir = FollowRedirect(primaryBeadsDir)
				if dbPath := findDatabaseInBeadsDir(primaryBeadsDir, true); dbPath != "" {
					return dbPath
				}
			}
			mainRepoRoot = jjPrimaryRoot
		}
	}

	// Limit the search to the repository root: the main repo root for
	// worktrees and jj secondaries, the cwd's own root otherwise (hoisted
	// above the cwd check for the user-global skip).
	if (isWt || isJJSecondary) && mainRepoRoot != "" {
		gitRoot = mainRepoRoot
	}
	// Canonicalize the boundary so the `dir == gitRoot` comparison is robust
	// against symlink or case-form mismatches between git helpers and os.Getwd.
	gitRootCanonical := ""
	if gitRoot != "" {
		gitRootCanonical = utils.CanonicalizePath(gitRoot)
	}

	// Walk up directory tree (regular repository or worktree fallback)
	walk := NewAncestorDirWalk(dir, dir).passOverUserGlobalBeads(gitRootCanonical, true)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		beadsDir := filepath.Join(dir, ".beads")
		yielded := yieldedBeadsDir != "" && utils.PathsEqual(beadsDir, yieldedBeadsDir)
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() && !yielded {
			// Follow redirect if present
			beadsDir = FollowRedirect(beadsDir)

			// Use helper to find database (with warnings for auto-discovery)
			if dbPath := findDatabaseInBeadsDir(beadsDir, true); dbPath != "" {
				return dbPath
			}
		}

		// Stop at git root to avoid finding unrelated databases
		if gitRootCanonical != "" && dir == gitRootCanonical {
			break
		}
	}

	return ""
}

// FindAllDatabases scans the directory hierarchy for the closest .beads directory.
// Returns a slice with at most one DatabaseInfo - the closest database to CWD.
// Stops searching upward as soon as a .beads directory is found,
// because in multi-workspace setups, nested .beads directories
// are intentional and separate - parent directories are out of scope.
// Redirect files are supported: if a .beads/redirect file exists, its contents
// are used as the actual .beads directory path.
func FindAllDatabases() []DatabaseInfo {
	databases := []DatabaseInfo{} // Initialize to empty slice, never return nil
	seen := make(map[string]bool) // Track canonical paths to avoid duplicates

	dir, err := os.Getwd()
	if err != nil {
		return databases
	}

	// Find git root to limit the search. Canonicalize the boundary so the
	// `dir == gitRoot` comparison below is robust against symlink or case-form
	// mismatches, but only when there is a boundary: outside a git repository
	// findGitRoot returns "" and CanonicalizePath("") resolves to the current
	// working directory, which would fire the break on the walk's first
	// iteration and stop discovery at the CWD. Mirrors findDatabaseInTree.
	gitRoot := findGitRoot()
	if gitRoot != "" {
		gitRoot = utils.CanonicalizePath(gitRoot)
	}

	// Walk up directory tree
	walk := NewAncestorDirWalk(dir, dir).passOverUserGlobalBeads(gitRoot, false)
	for dir, ok := walk.Next(); ok; dir, ok = walk.Next() {
		beadsDir := filepath.Join(dir, ".beads")
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			// Follow redirect if present
			beadsDir = FollowRedirect(beadsDir)

			// Look for database: dolt directory first, then legacy *.db files
			dbPath := ""
			doltDir := filepath.Join(beadsDir, "dolt")
			if dInfo, dErr := os.Stat(doltDir); dErr == nil && dInfo.IsDir() {
				dbPath = doltDir
			} else {
				// Legacy: check for *.db files (pre-migration)
				matches, err := filepath.Glob(filepath.Join(beadsDir, "*.db"))
				if err == nil && len(matches) > 0 {
					dbPath = matches[0]
				}
			}

			if dbPath != "" {
				// Resolve symlinks to get canonical path for deduplication
				canonicalPath := dbPath
				if resolved, err := filepath.EvalSymlinks(dbPath); err == nil {
					canonicalPath = resolved
				}

				// Skip if we've already seen this database (via symlink or other path)
				if seen[canonicalPath] {
					continue
				}
				seen[canonicalPath] = true

				databases = append(databases, DatabaseInfo{
					Path:       dbPath,
					BeadsDir:   beadsDir,
					IssueCount: -1,
				})

				// Stop searching upward - the closest .beads is the one to use
				break
			}
		}

		// Stop at git root to avoid finding unrelated databases
		if gitRoot != "" && dir == gitRoot {
			break
		}
	}

	return databases
}
