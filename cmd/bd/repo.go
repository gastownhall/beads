package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remotecache"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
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
			fmt.Fprintf(os.Stderr, "Adding remote repository: %s\n", repoPath)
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
			return HandleError("failed to add repository: repository already configured: %s", existing)
		}

		if err := config.AddRepo(configPath, repoPath); err != nil {
			return HandleError("failed to add repository: %v", err)
		}

		if jsonOutput {
			result := map[string]interface{}{
				"added": true,
				"path":  repoPath,
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Added repository: %s\n", repoPath)
		fmt.Printf("Run 'bd repo sync' to hydrate issues from this repository.\n")
		return nil
	},
}

var repoRemoveCmd = &cobra.Command{
	Use:   "remove <path>",
	Short: "Remove a repository from sync configuration",
	Long: `Remove a repository path from the repos.additional list in config.yaml.

The path is first matched against the configured entries exactly as typed.
A relative path that matches no entry is then resolved against the current
directory, the way 'bd repo add' stores it. A ~ entry is removed by its ~
spelling (if you added "~/foo", remove "~/foo", not "/home/user/foo").

This command also removes any previously-hydrated issues from the database
that came from the removed repository.`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("repo remove is not supported in proxied-server mode")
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
		repoPath, err := findConfiguredRepo(repos.Additional, args[0])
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
			return HandleError("failed to remove repository: %v", err)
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
				"path":           repoPath,
				"issues_deleted": deletedCount,
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Removed repository: %s\n", repoPath)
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
				"additional": repos.Additional,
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
				fmt.Printf("  - %s\n", path)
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
					fmt.Fprintf(os.Stderr, "Warning: failed to init cache for %s: %v\n", repoPath, err)
					continue
				}
				if _, err = cache.Ensure(ctx, repoPath); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to sync remote %s: %v\n", repoPath, err)
					continue
				}
				remoteStore, err := cache.OpenStore(ctx, repoPath, newDoltStoreFromConfig)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to open remote store %s: %v\n", repoPath, err)
					continue
				}

				issues, err := remoteStore.SearchIssues(ctx, "", types.IssueFilter{})
				_ = remoteStore.Close() // close eagerly — defer in a loop would leak connections
				if err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to read issues from %s: %v\n", repoPath, err)
					continue
				}

				for _, issue := range issues {
					issue.SourceRepo = repoPath
				}
				if len(issues) > 0 {
					if importErr := hydrateRepoIssues(ctx, repoPath, issues); importErr != nil {
						fmt.Fprintf(os.Stderr, "Warning: failed to import from %s: %v\n", repoPath, importErr)
						continue
					}
					totalImported += len(issues)
					if verbose {
						fmt.Fprintf(os.Stderr, "Imported %d issue(s) from remote %s\n", len(issues), repoPath)
					}
				}
				continue
			}

			// Local path: expand tilde
			expandedPath := expandRepoTilde(repoPath)

			// Resolve to absolute path for consistent mtime caching
			absPath, err := filepath.Abs(expandedPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to resolve path %s: %v\n", repoPath, err)
				continue
			}

			jsonlPath := filepath.Join(absPath, ".beads", "issues.jsonl")
			info, err := os.Stat(jsonlPath)
			if err != nil {
				if verbose {
					fmt.Fprintf(os.Stderr, "Skipping %s: no issues.jsonl found\n", repoPath)
				}
				continue
			}

			// Check mtime cache — skip if JSONL hasn't changed
			currentMtime := info.ModTime().UnixNano()
			cachedMtime, _ := store.GetRepoMtime(ctx, absPath)
			if cachedMtime == currentMtime {
				if verbose {
					fmt.Fprintf(os.Stderr, "Skipping %s: JSONL unchanged\n", repoPath)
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
					fmt.Fprintf(os.Stderr, "Skipping %s: no issues in JSONL\n", repoPath)
				}
				continue
			}

			// Set source_repo on all imported issues
			for _, issue := range issues {
				issue.SourceRepo = repoPath
			}

			if err := hydrateRepoIssues(ctx, repoPath, issues); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to import from %s: %v\n", repoPath, err)
				continue
			}

			// Update mtime cache
			if err := store.SetRepoMtime(ctx, absPath, jsonlPath, currentMtime); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to update mtime cache for %s: %v\n", repoPath, err)
			}

			totalImported += len(issues)
			if verbose {
				fmt.Fprintf(os.Stderr, "Imported %d issue(s) from %s\n", len(issues), repoPath)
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

// hydrateRepoIssues writes one configured repository's issues into the
// primary database in one batch, keeping their own prefixes. A dependency
// the batch refuses (a cycle, or a blocker in the issue's own hierarchy) is
// skipped and reported on stderr, as `bd import` does, rather than failing
// the whole repository. The repository's own database files an edge onto an
// issue it does not hold as an unverified external ID and never
// hierarchy-checks it, so its export can carry an edge that is invalid once
// both ends are here (GH#8299).
func hydrateRepoIssues(ctx context.Context, repoPath string, issues []*types.Issue) error {
	var skipped []string
	seen := make(map[string]bool)
	err := store.CreateIssuesWithFullOptions(ctx, issues, "repo-sync", storage.BatchCreateOptions{
		SkipPrefixValidation:           true,
		SkipDependencyValidationErrors: true,
		// The transaction may retry, so the same edge can be reported twice.
		OnSkippedDependency: func(issueID, dependsOnID, reason string) {
			edge := fmt.Sprintf("%s -> %s: %s", issueID, dependsOnID, reason)
			if !seen[edge] {
				seen[edge] = true
				skipped = append(skipped, edge)
			}
		},
	})
	if err != nil {
		return err
	}
	for _, edge := range skipped {
		fmt.Fprintf(os.Stderr, "Warning: %s: skipped dependency %s\n", repoPath, edge)
	}
	return nil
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

// findConfiguredRepo returns the repos.additional entry that a bd repo remove
// (or bd repo add) argument names: an entry equal to the argument, else one
// equal to the spelling bd repo add stores for it. Exact matches win so
// entries written verbatim by older versions, relative ones included, stay
// removable and are not added a second time.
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
	normalized, err := normalizeRepoPathForStorage(arg)
	if err != nil {
		return "", fmt.Errorf("failed to resolve repository path: %w", err)
	}
	for _, existing := range additional {
		if existing == normalized {
			return existing, nil
		}
	}
	return "", fmt.Errorf("repository not found: %s", arg)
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
