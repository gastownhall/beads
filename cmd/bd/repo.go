package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remotecache"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/utils"
)

var repoCmd = &cobra.Command{
	Use:     "repo",
	GroupID: "advanced",
	Short:   "Manage multiple repository configuration",
	Long: `Configure and manage multiple repository support for multi-repo hydration.

Multi-repo support allows hydrating issues from multiple beads repositories
into a single database for unified cross-repo issue tracking.

Configuration is stored in .beads/config.yaml under the 'repos' section:

  repos:
    primary: "."
    additional:
      - ~/beads-planning
      - ~/work-repo

Examples:
  bd repo add ~/beads-planning       # Add planning repo
  bd repo add ../other-repo          # Add relative path repo
  bd repo list                       # Show all configured repos
  bd repo remove ~/beads-planning    # Remove by path
  bd repo sync                       # Sync from all configured repos`,
}

var repoAddCmd = &cobra.Command{
	Use:   "add <path>",
	Short: "Add an additional repository to sync",
	Long: `Add a repository path to the repos.additional list in config.yaml.

The path should point to a directory containing a .beads folder.
A relative path is resolved against the current directory and stored as
an absolute path, so it names the same repository wherever bd later runs.
Absolute paths, remote URLs and ~/ paths are stored as typed; a ~/ entry
stays relative to each user's home directory.

This modifies .beads/config.yaml, which is version-controlled and
shared across all clones of this repository.`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("repo add is not supported in proxied-server mode")
		}
		if workspaceIsConnected() {
			return HandleErrorRespectJSON("repo add is not supported on a connected workspace (bd connect): multi-repo hydration needs a local database")
		}
		evt := metrics.NewCommandEvent("repo-add")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		// Later commands resolve the entry from their own cwd, so a relative
		// path is stored as the absolute path it names here.
		repoPath, err := normalizeRepoPathForStorage(args[0])
		if err != nil {
			return HandleError("failed to resolve repository path: %v", err)
		}

		if remotecache.IsRemoteURL(repoPath) {
			fmt.Fprintf(os.Stderr, "Adding remote repository: %s\n", redactRemoteURL(repoPath))
		} else {
			// Check the path that is stored, not the argument: from a cwd
			// entered through a symlink, the kernel resolves the argument's
			// ".." physically, while the stored path drops it lexically.
			expandedPath := expandRepoTilde(repoPath)

			beadsDir := filepath.Join(expandedPath, ".beads")
			if _, err := os.Stat(beadsDir); os.IsNotExist(err) {
				return HandleError("no beads workspace found at %s", expandedPath)
			}
		}

		configPath, err := config.FindConfigYAMLPath()
		if err != nil {
			return HandleError("failed to find config.yaml: %v", err)
		}

		// Refuse an argument bd repo remove would match: a relative entry an
		// older version stored as typed names this repository but differs
		// from repoPath, so AddRepo's own check would let a twin in.
		repos, err := config.ListRepos(configPath)
		if err != nil {
			return HandleError("failed to load config: %v", err)
		}
		if existing, err := findConfiguredRepo(repos.Additional, args[0]); err == nil {
			return HandleError("failed to add repository: repository already configured: %s", redactRemoteURL(existing))
		}

		if err := config.AddRepo(configPath, repoPath); err != nil {
			return HandleError("failed to add repository: %s", scrubURLCredentials(err.Error()))
		}

		if jsonOutput {
			result := map[string]interface{}{
				"added": true,
				"path":  redactRemoteURL(repoPath),
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Added repository: %s\n", redactRemoteURL(repoPath))
		fmt.Printf("Run 'bd repo sync' to hydrate issues from this repository.\n")
		return nil
	},
}

var repoRemoveCmd = &cobra.Command{
	Use:   "remove <path>",
	Short: "Remove a repository from sync configuration",
	Long: `Remove a repository path from the repos.additional list in config.yaml.

The path is first matched against the configured entries exactly as typed.
A path that matches no entry that way removes the entry naming the same
directory: a relative path is resolved against the current directory, the
way 'bd repo add' stores it, ~ is expanded and symbolic links are followed.
An entry an older version stored as a relative path is removed only by the
spelling it was stored under.

An entry whose URL holds credentials is also removed by the name 'bd repo
list' prints for it, which leaves the credentials out. An entry stored under
that name is removed first. When none is stored under it and two different
entries are listed under it, nothing is removed, and the entry to remove is
named by its URL as config.yaml holds it.

This command also removes any previously-hydrated issues from the database
that came from the removed repository.`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("repo remove is not supported in proxied-server mode")
		}
		if workspaceIsConnected() {
			return HandleErrorRespectJSON("repo remove is not supported on a connected workspace (bd connect): multi-repo hydration needs a local database")
		}
		evt := metrics.NewCommandEvent("repo-remove")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		if err := ensureDirectMode("repo remove requires direct database access"); err != nil {
			return HandleError("%v", err)
		}

		ctx := rootCtx

		// Find the configured entry before touching the database, and use its
		// stored spelling from here on: hydrated issues are keyed by it.
		configPath, err := config.FindConfigYAMLPath()
		if err != nil {
			return HandleError("failed to find config.yaml: %v", err)
		}
		repos, err := config.ListRepos(configPath)
		if err != nil {
			return HandleError("failed to load config: %v", err)
		}
		repoPath, err := findRepoToRemove(repos.Additional, args[0])
		if err != nil {
			return HandleError("%v", err)
		}

		deletedCount, err := store.DeleteIssuesBySourceRepo(ctx, repoPath)
		if err != nil {
			return HandleError("failed to delete issues from repo: %v", err)
		}

		if err := store.ClearRepoMtime(ctx, repoPath); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to clear mtime cache: %v\n", err)
		}

		if err := config.RemoveRepo(configPath, repoPath); err != nil {
			return HandleError("failed to remove repository: %s", scrubURLCredentials(err.Error()))
		}

		// Evict remote cache if applicable
		if remotecache.IsRemoteURL(repoPath) {
			if cache, err := remotecache.DefaultCache(); err == nil {
				_ = cache.Evict(repoPath)
			}
		}

		commandDidWrite.Store(true)

		if jsonOutput {
			result := map[string]interface{}{
				"removed":        true,
				"path":           redactRemoteURL(repoPath),
				"issues_deleted": deletedCount,
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Removed repository: %s\n", redactRemoteURL(repoPath))
		if deletedCount > 0 {
			fmt.Printf("Deleted %d issue(s) from the database\n", deletedCount)
		}
		return nil
	},
}

var repoListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all configured repositories",
	Long: `List all repositories configured in .beads/config.yaml.

Shows the primary repository (always ".") and any additional
repositories configured for hydration.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("repo list is not supported in proxied-server mode")
		}
		if workspaceIsConnected() {
			return HandleErrorRespectJSON("repo list is not supported on a connected workspace (bd connect): multi-repo hydration needs a local database")
		}
		evt := metrics.NewCommandEvent("repo-list")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		configPath, err := config.FindConfigYAMLPath()
		if err != nil {
			return HandleError("failed to find config.yaml: %v", err)
		}

		repos, err := config.ListRepos(configPath)
		if err != nil {
			return HandleError("failed to load config: %v", err)
		}

		if jsonOutput {
			primary := repos.Primary
			if primary == "" {
				primary = "."
			}
			result := map[string]interface{}{
				"primary":    primary,
				"additional": redactRemoteURLs(repos.Additional),
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		primary := repos.Primary
		if primary == "" {
			primary = "."
		}
		fmt.Printf("Primary repository: %s\n", primary)
		if len(repos.Additional) == 0 {
			fmt.Println("No additional repositories configured")
		} else {
			fmt.Println("\nAdditional repositories:")
			for _, path := range repos.Additional {
				fmt.Printf("  - %s\n", redactRemoteURL(path))
			}
		}
		return nil
	},
}

var repoSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Manually trigger multi-repo sync",
	Long: `Synchronize issues from all configured additional repositories.

Reads issues.jsonl from each additional repository and imports them into
the primary database with their original prefixes and source_repo set.
Uses mtime caching to skip repos whose JSONL hasn't changed.

Also triggers Dolt push/pull if a remote is configured.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("repo sync is not supported in proxied-server mode")
		}
		if workspaceIsConnected() {
			return HandleErrorRespectJSON("repo sync is not supported on a connected workspace (bd connect): multi-repo hydration needs a local database")
		}
		evt := metrics.NewCommandEvent("repo-sync")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		if err := ensureDirectMode("repo sync requires direct database access"); err != nil {
			return HandleError("%v", err)
		}

		ctx := rootCtx
		verbose, _ := cmd.Flags().GetBool("verbose")

		configPath, err := config.FindConfigYAMLPath()
		if err != nil {
			return HandleError("failed to find config.yaml: %v", err)
		}

		repos, err := config.ListRepos(configPath)
		if err != nil {
			return HandleError("failed to load repo config: %v", err)
		}

		totalImported := 0
		totalSkipped := 0

		// Hydrate issues from each additional repository
		for _, repoPath := range repos.Additional {
			// Remote URL: pull into cache, read issues from SQL store
			if remotecache.IsRemoteURL(repoPath) {
				cache, err := remotecache.DefaultCache()
				if err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to init cache for %s: %v\n", redactRemoteURL(repoPath), err)
					continue
				}
				if _, err = cache.Ensure(ctx, repoPath); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to sync remote %s: %v\n", redactRemoteURL(repoPath), err)
					continue
				}
				remoteStore, err := cache.OpenStore(ctx, repoPath, newDoltStoreFromConfig)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to open remote store %s: %v\n", redactRemoteURL(repoPath), err)
					continue
				}

				issues, err := remoteStore.SearchIssues(ctx, "", types.IssueFilter{})
				_ = remoteStore.Close() // close eagerly — defer in a loop would leak connections
				if err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to read issues from %s: %v\n", redactRemoteURL(repoPath), err)
					continue
				}

				for _, issue := range issues {
					issue.SourceRepo = repoPath
				}
				if len(issues) > 0 {
					if importErr := store.CreateIssuesWithFullOptions(ctx, issues, "repo-sync", storage.BatchCreateOptions{
						SkipPrefixValidation: true,
					}); importErr != nil {
						fmt.Fprintf(os.Stderr, "Warning: failed to import from %s: %v\n", redactRemoteURL(repoPath), importErr)
						continue
					}
					totalImported += len(issues)
					if verbose {
						fmt.Fprintf(os.Stderr, "Imported %d issue(s) from remote %s\n", len(issues), redactRemoteURL(repoPath))
					}
				}
				continue
			}

			// Local path: expand tilde
			expandedPath := expandRepoTilde(repoPath)

			// Resolve to absolute path for consistent mtime caching
			absPath, err := filepath.Abs(expandedPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to resolve path %s: %v\n", redactRemoteURL(repoPath), err)
				continue
			}

			jsonlPath := filepath.Join(absPath, ".beads", "issues.jsonl")
			info, err := os.Stat(jsonlPath)
			if err != nil {
				if verbose {
					fmt.Fprintf(os.Stderr, "Skipping %s: no issues.jsonl found\n", redactRemoteURL(repoPath))
				}
				continue
			}

			// Check mtime cache — skip if JSONL hasn't changed
			currentMtime := info.ModTime().UnixNano()
			cachedMtime, _ := store.GetRepoMtime(ctx, absPath)
			if cachedMtime == currentMtime {
				if verbose {
					fmt.Fprintf(os.Stderr, "Skipping %s: JSONL unchanged\n", redactRemoteURL(repoPath))
				}
				totalSkipped++
				continue
			}

			// Parse issues from JSONL
			issues, err := parseIssuesFromJSONL(jsonlPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to parse %s: %v\n", jsonlPath, err)
				continue
			}

			if len(issues) == 0 {
				if verbose {
					fmt.Fprintf(os.Stderr, "Skipping %s: no issues in JSONL\n", redactRemoteURL(repoPath))
				}
				continue
			}

			// Set source_repo on all imported issues
			for _, issue := range issues {
				issue.SourceRepo = repoPath
			}

			// Import with prefix validation skipped (cross-prefix hydration)
			if err := store.CreateIssuesWithFullOptions(ctx, issues, "repo-sync", storage.BatchCreateOptions{
				SkipPrefixValidation: true,
			}); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to import from %s: %v\n", redactRemoteURL(repoPath), err)
				continue
			}

			// Update mtime cache
			if err := store.SetRepoMtime(ctx, absPath, jsonlPath, currentMtime); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to update mtime cache for %s: %v\n", redactRemoteURL(repoPath), err)
			}

			totalImported += len(issues)
			if verbose {
				fmt.Fprintf(os.Stderr, "Imported %d issue(s) from %s\n", len(issues), redactRemoteURL(repoPath))
			}
		}

		// Push is handled by periodic sync, not per-operation.
		// Manual push available via: bd dolt push

		if totalImported > 0 {
			commandDidWrite.Store(true)
		}

		if jsonOutput {
			result := map[string]interface{}{
				"synced":          true,
				"repos_synced":    len(repos.Additional) - totalSkipped,
				"repos_skipped":   totalSkipped,
				"issues_imported": totalImported,
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		if totalImported > 0 {
			fmt.Printf("Multi-repo sync complete: imported %d issue(s) from %d repo(s)\n",
				totalImported, len(repos.Additional)-totalSkipped)
		} else if totalSkipped == len(repos.Additional) {
			fmt.Println("Multi-repo sync complete: all repos up to date")
		} else {
			fmt.Println("Multi-repo sync complete")
		}
		return nil
	},
}

// expandRepoTilde expands a leading ~ in a repos.additional entry to the home
// directory. The entry is returned unchanged when the home directory is unknown.
func expandRepoTilde(repoPath string) string {
	if len(repoPath) > 0 && repoPath[0] == '~' {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, repoPath[1:])
		}
	}
	return repoPath
}

// normalizeRepoPathForStorage returns the repos.additional spelling for a
// repository argument. A relative local path becomes absolute against the
// current directory; remote URLs, ~ paths and absolute paths are returned
// verbatim (a ~ entry is already cwd-independent, and expanding it would put
// one user's home directory into the shared config.yaml).
func normalizeRepoPathForStorage(repoPath string) (string, error) {
	if remotecache.IsRemoteURL(repoPath) || strings.HasPrefix(repoPath, "~") || filepath.IsAbs(repoPath) {
		return repoPath, nil
	}
	return filepath.Abs(repoPath)
}

// repoMembershipKey is the form findConfiguredRepo compares repos.additional
// entries in: a remote URL as written, a local path tilde-expanded, made
// absolute and symlink-resolved, so two spellings of one directory share a
// key. It reports false for a relative local path, which names no directory
// without the working directory of the bd repo add that stored it. It is the
// same key bd doctor builds (hydrationMembershipKey in cmd/bd/doctor).
func repoMembershipKey(entry string) (string, bool) {
	if entry == "" {
		return "", false
	}
	if remotecache.IsRemoteURL(entry) {
		return entry, true
	}
	if !strings.HasPrefix(entry, "~") && !filepath.IsAbs(entry) {
		return "", false
	}
	return utils.CanonicalizePath(expandRepoTilde(entry)), true
}

// findConfiguredRepo returns the repos.additional entry that a bd repo remove
// (or bd repo add) argument names. An entry equal to the argument as typed
// wins, so entries written verbatim by older versions, relative ones
// included, stay removable by the spelling they were stored under and are not
// added a second time. Otherwise the entry is the one that names the same
// directory: the argument's and each entry's canonical key (repoMembershipKey)
// are compared, so a working directory reached through a symlink, or the
// spelling a path was added with, does not decide the match. A relative entry
// has no key and matches by exact spelling only. A remote URL is compared as
// written and never reaches the filesystem.
func findConfiguredRepo(additional []string, arg string) (string, error) {
	// Issues of the primary repository have an empty source_repo, so an empty
	// argument must never reach DeleteIssuesBySourceRepo.
	if arg == "" {
		return "", fmt.Errorf("repository path must not be empty")
	}
	for _, existing := range additional {
		if existing == arg {
			return existing, nil
		}
	}
	// A relative argument is made absolute the way bd repo add does, so an
	// unresolvable working directory is reported rather than guessed at.
	target, err := normalizeRepoPathForStorage(arg)
	if err != nil {
		return "", fmt.Errorf("failed to resolve repository path: %w", err)
	}
	targetKey, _ := repoMembershipKey(target)
	for _, existing := range additional {
		if key, ok := repoMembershipKey(existing); ok && key == targetKey {
			return existing, nil
		}
	}
	return "", fmt.Errorf("repository not found: %s", arg)
}

// findRepoToRemove returns the repos.additional entry a bd repo remove
// argument names. It is findConfiguredRepo's entry when there is one. When
// there is none, it is the entry bd repo list prints as the argument: the
// list leaves the credentials out of a URL (redactRemoteURL), so the name it
// prints for such an entry equals no stored entry, and without this the entry
// could be removed only by typing its credentials again. Only an entry the
// list prints differently from how it is stored is matched this way: any
// other is findConfiguredRepo's to find or to refuse, the empty argument
// among them, which must never name an entry. Two different entries under
// one listed name are refused, because the name does not say which of them
// to remove. The error never quotes a stored entry.
func findRepoToRemove(additional []string, arg string) (string, error) {
	entry, err := findConfiguredRepo(additional, arg)
	if err == nil {
		return entry, nil
	}
	var listed []string
	for _, existing := range additional {
		if name := redactRemoteURL(existing); name != existing && name == arg && !slices.Contains(listed, existing) {
			listed = append(listed, existing)
		}
	}
	switch len(listed) {
	case 0:
		return "", err
	case 1:
		return listed[0], nil
	default:
		return "", fmt.Errorf("%d configured repositories are listed as %s: name the one to remove by its URL as repos.additional in config.yaml holds it, credentials included", len(listed), arg)
	}
}

// parseIssuesFromJSONL reads and parses issues from a JSONL file.
func parseIssuesFromJSONL(path string) ([]*types.Issue, error) {
	// #nosec G304 -- path comes from user-configured repos.additional in config.yaml
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open JSONL: %w", err)
	}
	defer f.Close()

	var issues []*types.Issue
	scanner := bufio.NewScanner(f)
	// Allow up to 10MB per line (large issues with embedded content)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var issue types.Issue
		if err := json.Unmarshal(line, &issue); err != nil {
			return nil, fmt.Errorf("failed to parse issue at line %d: %w", lineNum, err)
		}
		if issue.ID == "" {
			continue // Skip malformed entries
		}
		issues = append(issues, &issue)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read JSONL: %w", err)
	}

	return issues, nil
}

func init() {
	repoCmd.AddCommand(repoAddCmd)
	repoCmd.AddCommand(repoRemoveCmd)
	repoCmd.AddCommand(repoListCmd)
	repoCmd.AddCommand(repoSyncCmd)

	repoSyncCmd.Flags().Bool("verbose", false, "Show detailed sync progress")

	rootCmd.AddCommand(repoCmd)
}
