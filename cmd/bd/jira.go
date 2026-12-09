package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/jira"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

var jiraCmd = &cobra.Command{
	Use:     "jira",
	GroupID: "advanced",
	Short:   "Jira integration commands",
	Long: `Synchronize issues between beads and Jira.

Configuration:
  bd config set jira.url "https://company.atlassian.net"
  bd config set jira.project "PROJ"
  bd config set jira.projects "PROJ1,PROJ2"   # Multiple projects
  bd config set jira.api_token "YOUR_TOKEN"
  bd config set jira.username "your_email@company.com"  # For Jira Cloud
  bd config set jira.push_prefix "hippo"       # Only push hippo-* issues to Jira
  bd config set jira.push_prefix "proj1,proj2" # Multiple prefixes (comma-separated)

Environment variables (alternative to config):
  JIRA_API_TOKEN  - Jira API token
  JIRA_USERNAME   - Jira username/email
  JIRA_PROJECTS   - Comma-separated project keys

Examples:
  bd jira sync --pull         # Import issues from Jira
  bd jira sync --push         # Export issues to Jira
  bd jira sync                # Bidirectional sync (pull then push)
  bd jira sync --dry-run      # Preview sync without changes
  bd jira status              # Show sync status`,
}

var jiraSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Synchronize issues with Jira",
	Long: `Synchronize issues between beads and Jira.

Modes:
  --pull         Import issues from Jira into beads
  --push         Export issues from beads to Jira
  (no flags)     Bidirectional sync: pull then push, with conflict resolution

Conflict Resolution:
  By default, newer timestamp wins. Override with:
  --prefer-local   Always prefer local beads version
  --prefer-jira    Always prefer Jira version

Examples:
  bd jira sync --pull                # Import from Jira
  bd jira sync --push --create-only  # Push new issues only
  bd jira sync --dry-run             # Preview without changes
  bd jira sync --prefer-local        # Bidirectional, local wins`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runJiraSync,
}

var jiraStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Jira sync status",
	Long: `Show the current Jira sync status, including:
  - Last sync timestamp
  - Configuration status
  - Number of issues with Jira links
  - Issues pending push (no external_ref)`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runJiraStatus,
}

func init() {
	jiraSyncCmd.Flags().Bool("pull", false, "Pull issues from Jira")
	jiraSyncCmd.Flags().Bool("push", false, "Push issues to Jira")
	jiraSyncCmd.Flags().Bool("dry-run", false, "Preview sync without making changes")
	jiraSyncCmd.Flags().Bool("prefer-local", false, "Prefer local version on conflicts")
	jiraSyncCmd.Flags().Bool("prefer-jira", false, "Prefer Jira version on conflicts")
	jiraSyncCmd.Flags().Bool("create-only", false, "Only create new issues, don't update existing")
	jiraSyncCmd.Flags().String("state", "all", "Issue state to sync: open, closed, all")
	jiraSyncCmd.Flags().StringSlice("project", nil, "Project key(s) to sync (overrides configured project/projects)")
	registerSelectiveSyncFlags(jiraSyncCmd)

	jiraCmd.AddCommand(jiraSyncCmd)
	jiraCmd.AddCommand(jiraStatusCmd)
	rootCmd.AddCommand(jiraCmd)
}

func runJiraSync(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("jira-sync")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	pull, _ := cmd.Flags().GetBool("pull")
	push, _ := cmd.Flags().GetBool("push")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	preferLocal, _ := cmd.Flags().GetBool("prefer-local")
	preferJira, _ := cmd.Flags().GetBool("prefer-jira")
	createOnly, _ := cmd.Flags().GetBool("create-only")
	state, _ := cmd.Flags().GetString("state")

	if !dryRun {
		CheckReadonly("jira sync")
	}

	if preferLocal && preferJira {
		return HandleErrorRespectJSON("cannot use both --prefer-local and --prefer-jira")
	}

	trackerStore, err := trackerStoreForCommand(rootCtx)
	if err != nil {
		return HandleErrorRespectJSON("database not available: %v", err)
	}

	if err := validateJiraConfigForStore(trackerStore); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	ctx := rootCtx

	jt := &jira.Tracker{}
	cliProjects, _ := cmd.Flags().GetStringSlice("project")
	if len(cliProjects) > 0 {
		jt.SetProjectKeys(tracker.DeduplicateStrings(cliProjects))
	}
	if err := jt.Init(ctx, trackerStore); err != nil {
		return HandleErrorRespectJSON("initializing Jira tracker: %v", err)
	}

	engine := tracker.NewEngine(jt, trackerStore, currentActor())
	engine.OnMessage = func(msg string) { fmt.Println("  " + msg) }
	engine.OnWarning = func(msg string) { fmt.Fprintf(os.Stderr, "Warning: %s\n", msg) }

	engine.PushHooks = buildJiraPushHooksForStore(ctx, trackerStore)

	opts := tracker.SyncOptions{
		Pull:       pull,
		Push:       push,
		DryRun:     dryRun,
		CreateOnly: createOnly,
		State:      state,
	}

	if err := applySelectiveSyncFlags(cmd, &opts, push); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	if preferLocal {
		opts.ConflictResolution = tracker.ConflictLocal
	} else if preferJira {
		opts.ConflictResolution = tracker.ConflictExternal
	} else {
		opts.ConflictResolution = tracker.ConflictTimestamp
	}

	result, err := engine.Sync(ctx, opts)
	if err != nil {
		if jsonOutput {
			if jerr := outputJSON(result); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleError("%v", err)
	}

	return finishJiraSync(result, dryRun)
}

// markJiraSyncFailure reports whether a completed Jira sync run dropped
// issues: the engine counts per-record failures in result.Stats.Errors and
// still returns a successful result, so the command layer decides what that
// count means for its exit status. It returns the failure message naming the
// operation and the dropped-issue count, and marks the result failed
// (success:false plus the error) so a --json consumer sees the same verdict
// the exit code carries.
func markJiraSyncFailure(op string, result *tracker.SyncResult) (msg string, failed bool) {
	if result == nil || result.Stats.Errors == 0 {
		return "", false
	}
	msg = fmt.Sprintf("Jira %s failed for %d issue(s)", op, result.Stats.Errors)
	result.Success = false
	if result.Error == "" {
		result.Error = msg
	}
	return msg, true
}

// finishJiraSync reports a completed `bd jira sync` run: the tail of
// runJiraSync, extracted so its output contract is unit-testable without a
// store or a tracker. A run that dropped issues (Stats.Errors > 0) no longer
// reports success (#8700): the count lines that are true stay, the success
// line is skipped, the warnings still name each dropped issue, and the
// command exits 1; with --json the one result document is still printed, now
// carrying success:false and the error. On a clean run the output is
// unchanged.
func finishJiraSync(result *tracker.SyncResult, dryRun bool) error {
	if jsonOutput {
		_, failed := markJiraSyncFailure("sync", result)
		if err := outputJSON(result); err != nil {
			return err
		}
		if failed {
			return SilentExit()
		}
		return nil
	}
	msg, failed := markJiraSyncFailure("sync", result)
	if dryRun {
		if !failed {
			fmt.Println("\n✓ Dry run complete (no changes made)")
			return nil
		}
	} else {
		if result.Stats.Pulled > 0 {
			fmt.Printf("✓ Pulled %d issues (%d created, %d updated)\n",
				result.Stats.Pulled, result.Stats.Created, result.Stats.Updated)
		}
		if result.Stats.Pushed > 0 {
			fmt.Printf("✓ Pushed %d issues\n", result.Stats.Pushed)
		}
		if result.Stats.Conflicts > 0 {
			fmt.Printf("→ Resolved %d conflicts\n", result.Stats.Conflicts)
		}
		if !failed {
			fmt.Println("\n✓ Jira sync complete")
		}
	}
	if len(result.Warnings) > 0 {
		fmt.Println("\nWarnings:")
		for _, w := range result.Warnings {
			fmt.Printf("  - %s\n", w)
		}
	}
	if failed {
		return HandleError("%s", msg)
	}
	return nil
}

// buildJiraPushHooks creates PushHooks for Jira-specific push behavior.
func buildJiraPushHooks(ctx context.Context) *tracker.PushHooks {
	return buildJiraPushHooksForStore(ctx, tracker.NewStore(store))
}

func buildJiraPushHooksForStore(ctx context.Context, st tracker.Store) *tracker.PushHooks {
	return &tracker.PushHooks{
		ShouldPush: func(issue *types.Issue) bool {
			pushPrefix, _ := st.GetConfig(ctx, "jira.push_prefix")
			if pushPrefix == "" {
				return true
			}
			for _, prefix := range strings.Split(pushPrefix, ",") {
				prefix = strings.TrimSpace(prefix)
				prefix = strings.TrimSuffix(prefix, "-")
				if prefix != "" && strings.HasPrefix(issue.ID, prefix+"-") {
					return true
				}
			}
			return false
		},
	}
}

func runJiraStatus(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("jira-status")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	ctx := rootCtx

	trackerStore, err := trackerStoreForCommand(rootCtx)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	jiraURL, _ := trackerStore.GetConfig(ctx, "jira.url")
	lastSync, _ := trackerStore.GetConfig(ctx, "jira.last_sync")

	pluralProjects, _ := trackerStore.GetConfig(ctx, "jira.projects")
	singularProject, _ := trackerStore.GetConfig(ctx, "jira.project")
	projectKeys := tracker.ResolveProjectIDs(nil, pluralProjects, singularProject)

	configured := jiraURL != "" && len(projectKeys) > 0

	// jira sync is a round-trip path — opt out of BEADS_MAX_ROWS
	// (designer §4.1) so a misconfigured env doesn't abort partway.
	allIssues, err := trackerStore.SearchIssues(ctx, "", types.IssueFilter{
		MaxRows:       0,
		MaxRowsSource: "",
	})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	withJiraRef := 0
	pendingPush := 0
	for _, issue := range allIssues {
		if issue.ExternalRef != nil && jira.IsJiraExternalRef(*issue.ExternalRef, jiraURL) {
			withJiraRef++
		} else if issue.ExternalRef == nil {
			pendingPush++
		}
	}

	if jsonOutput {
		primaryProject := ""
		if len(projectKeys) > 0 {
			primaryProject = projectKeys[0]
		}
		return outputJSON(map[string]interface{}{
			"configured":    configured,
			"jira_url":      jiraURL,
			"jira_project":  primaryProject,
			"jira_projects": projectKeys,
			"last_sync":     lastSync,
			"total_issues":  len(allIssues),
			"with_jira_ref": withJiraRef,
			"pending_push":  pendingPush,
		})
	}

	fmt.Println("Jira Sync Status")
	fmt.Println("================")
	fmt.Println()

	if !configured {
		fmt.Println("Status: Not configured")
		fmt.Println()
		fmt.Println("To configure Jira integration:")
		fmt.Println("  bd config set jira.url \"https://company.atlassian.net\"")
		fmt.Println("  bd config set jira.project \"PROJ\"")
		fmt.Println("  bd config set jira.projects \"PROJ1,PROJ2\"  # multiple projects")
		fmt.Println("  bd config set jira.api_token \"YOUR_TOKEN\"")
		fmt.Println("  bd config set jira.username \"your@email.com\"")
		return nil
	}

	fmt.Printf("Jira URL:     %s\n", jiraURL)
	if len(projectKeys) == 1 {
		fmt.Printf("Project:      %s\n", projectKeys[0])
	} else {
		fmt.Printf("Projects:     %s (%d projects)\n", strings.Join(projectKeys, ", "), len(projectKeys))
	}
	if lastSync != "" {
		fmt.Printf("Last Sync:    %s\n", lastSync)
	} else {
		fmt.Println("Last Sync:    Never")
	}
	fmt.Println()
	fmt.Printf("Total Issues: %d\n", len(allIssues))
	fmt.Printf("With Jira:    %d\n", withJiraRef)
	fmt.Printf("Local Only:   %d\n", pendingPush)

	if pendingPush > 0 {
		fmt.Println()
		fmt.Printf("Run 'bd jira sync --push' to push %d local issue(s) to Jira\n", pendingPush)
	}
	return nil
}

// validateJiraConfig checks that required Jira configuration is present.
func validateJiraConfig() error {
	return validateJiraConfigForStore(tracker.NewStore(store))
}

func validateJiraConfigForStore(st tracker.Store) error {
	ctx := rootCtx
	if st == nil {
		return fmt.Errorf("database not available")
	}
	jiraURL, _ := st.GetConfig(ctx, "jira.url")

	if jiraURL == "" {
		return fmt.Errorf("jira.url not configured\nRun: bd config set jira.url \"https://company.atlassian.net\"")
	}

	// Check for project configuration (singular or plural).
	pluralProjects, _ := st.GetConfig(ctx, "jira.projects")
	singularProject, _ := st.GetConfig(ctx, "jira.project")
	projectKeys := tracker.ResolveProjectIDs(nil, pluralProjects, singularProject)
	if len(projectKeys) == 0 {
		return fmt.Errorf("no Jira project configured\nRun: bd config set jira.project \"PROJ\"\nOr:  bd config set jira.projects \"PROJ1,PROJ2\"")
	}

	apiToken, _ := st.GetConfig(ctx, "jira.api_token")
	if apiToken == "" && os.Getenv("JIRA_API_TOKEN") == "" {
		return fmt.Errorf("Jira API token not configured\nRun: bd config set jira.api_token \"YOUR_TOKEN\"\nOr: export JIRA_API_TOKEN=YOUR_TOKEN")
	}

	return nil
}
