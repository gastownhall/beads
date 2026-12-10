package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/issueops"
)

var migrateCmd = &cobra.Command{
	Use:     "migrate",
	GroupID: "maint",
	Short:   "Database migration commands",
	Long: `Database migration and data transformation commands.

Without subcommand, checks and updates database metadata to current version.

Subcommands:
  hooks                            Plan git hook migration to marker-managed format
  issues                           Move issues between repositories
  schema                           Apply pending schema migrations (idempotent)
  sync                             Set up sync.branch workflow for multi-clone setups
  from-server-to-proxied-server           [EXPERIMENTAL] Switch server mode to proxied-server mode
  from-proxied-server-to-server           [EXPERIMENTAL] Switch proxied-server mode to server mode
  from-shared-server-to-proxied-server    [EXPERIMENTAL] Switch shared-server mode to proxied-server mode
  from-proxied-server-to-shared-server    [EXPERIMENTAL] Switch proxied-server mode to shared-server mode

On a remote-backed database with pending schema migrations bd refuses to
migrate in place (#4259): migrating two clones independently forks the schema
so bd dolt pull can no longer merge — the break is silent and unrecoverable.
Use --force to confirm you are the single designated migrator, after which you
should publish the migrated schema with 'bd dolt push'. The env-var equivalent
BD_ALLOW_REMOTE_MIGRATE=1 remains supported for scripted/CI use.
`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("migrate is not supported in proxied-server mode")
		}
		evt := metrics.NewCommandEvent("migrate")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		autoYes, _ := cmd.Flags().GetBool("yes")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		updateRepoID, _ := cmd.Flags().GetBool("update-repo-id")
		inspect, _ := cmd.Flags().GetBool("inspect")

		if !dryRun && !inspect {
			CheckReadonly("migrate")
		}

		if updateRepoID {
			return handleUpdateRepoID(dryRun, autoYes)
		}

		if inspect {
			return handleInspect()
		}

		beadsDir := beads.FindBeadsDir()
		if beadsDir == "" {
			if jsonOutput {
				if jerr := outputJSON(map[string]interface{}{
					"error":   "no_beads_directory",
					"message": activeWorkspaceNotFoundMessage() + " " + diagHint() + ".",
				}); jerr != nil {
					return jerr
				}
				return SilentExit()
			}
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}

		cfg, err := loadOrCreateConfig(beadsDir)
		if err != nil {
			if jsonOutput {
				if jerr := outputJSON(map[string]interface{}{
					"error":   "config_load_failed",
					"message": err.Error(),
				}); jerr != nil {
					return jerr
				}
				return SilentExit()
			}
			return HandleError("failed to load config: %v", err)
		}

		return handleDoltMetadataUpdate(cfg, beadsDir, dryRun)
	},
}

// handleDoltMetadataUpdate handles version metadata updates for Dolt backends.
// beadsDir is the resolved .beads directory (honoring -C); repo-derived metadata
// is computed from it rather than the process cwd so `bd -C <dir> migrate`
// fingerprints the target repo, not the caller's (GH#4361).
func handleDoltMetadataUpdate(cfg *configfile.Config, beadsDir string, dryRun bool) error {
	ctx := rootCtx
	store := getStore()
	if store == nil {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"status":  "no_databases",
				"message": "No Dolt database found in .beads/",
			})
		}
		fmt.Fprintf(os.Stderr, "No Dolt database found. Run 'bd init' to create a new database.\n")
		return nil
	}

	currentVersion, _ := store.GetLocalMetadata(ctx, "bd_version")
	currentRepoID, _ := store.GetMetadata(ctx, "repo_id")
	currentCloneID, _ := store.GetMetadata(ctx, "clone_id")

	needsVersionUpdate := currentVersion != Version
	needsRepoID := currentRepoID == ""
	needsCloneID := currentCloneID == ""

	if !needsVersionUpdate && !needsRepoID && !needsCloneID {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"status":  "current",
				"message": fmt.Sprintf("Dolt database already at version %s", Version),
			})
		}
		fmt.Printf("Dolt database version: %s\n", currentVersion)
		fmt.Printf("%s\n", ui.RenderPass("✓ Version matches"))
		fmt.Printf("%s\n", ui.RenderPass("✓ All metadata fields present"))
		return nil
	}

	if dryRun {
		dryRunResult := map[string]interface{}{
			"dry_run":              true,
			"needs_version_update": needsVersionUpdate,
			"needs_repo_id":        needsRepoID,
			"needs_clone_id":       needsCloneID,
		}
		if needsVersionUpdate {
			dryRunResult["current_version"] = currentVersion
			dryRunResult["target_version"] = Version
		}
		if jsonOutput {
			return outputJSON(dryRunResult)
		}
		fmt.Println("Dry run mode - no changes will be made")
		if needsVersionUpdate {
			fmt.Printf("Would update Dolt version: %s → %s\n", currentVersion, Version)
		}
		if needsRepoID {
			fmt.Println("Would set repo_id")
		}
		if needsCloneID {
			fmt.Println("Would set clone_id")
		}
		return nil
	}

	versionUpdated := false
	repoIDSet := false
	cloneIDSet := false

	// Update bd_version if needed
	if needsVersionUpdate {
		if !jsonOutput {
			fmt.Printf("Updating Dolt schema version: %s → %s\n", currentVersion, Version)
		}

		// Detect and set issue_prefix if missing
		prefix, err := store.GetConfig(ctx, "issue_prefix")
		if err != nil || prefix == "" {
			issues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
			if err == nil && len(issues) > 0 {
				detectedPrefix := utils.ExtractIssuePrefix(issues[0].ID)
				if detectedPrefix != "" {
					if err := store.SetConfig(ctx, "issue_prefix", detectedPrefix); err != nil {
						if !jsonOutput {
							fmt.Fprintf(os.Stderr, "Warning: failed to set issue prefix: %v\n", err)
						}
					} else if !jsonOutput {
						fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ Detected and set issue prefix: %s", detectedPrefix)))
					}
				}
			}
		}

		if err := store.SetLocalMetadata(ctx, "bd_version", Version); err != nil {
			if jsonOutput {
				if jerr := outputJSON(map[string]interface{}{
					"error":   "version_update_failed",
					"message": err.Error(),
				}); jerr != nil {
					return jerr
				}
				return SilentExit()
			}
			return HandleError("failed to update version: %v", err)
		}
		versionUpdated = true

		if !jsonOutput {
			fmt.Printf("%s\n", ui.RenderPass("✓ Version updated"))
		}
	}

	// Set repo_id if missing (non-fatal — may fail in non-git environments)
	if needsRepoID {
		computed, err := beads.ComputeRepoIDForPath(beadsDir)
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Warning: could not compute repo_id: %v\n", err)
			}
		} else {
			if err := store.SetMetadata(ctx, "repo_id", computed); err != nil {
				if !jsonOutput {
					fmt.Fprintf(os.Stderr, "Warning: failed to set repo_id: %v\n", err)
				}
			} else {
				repoIDSet = true
				if !jsonOutput {
					fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ Set repo_id: %s", truncateID(computed, 8))))
				}
			}
		}
	}

	// Set clone_id if missing (non-fatal — may fail in non-git environments)
	if needsCloneID {
		computed, err := beads.GetCloneIDForPath(beadsDir)
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Warning: could not compute clone_id: %v\n", err)
			}
		} else {
			if err := store.SetMetadata(ctx, "clone_id", computed); err != nil {
				if !jsonOutput {
					fmt.Fprintf(os.Stderr, "Warning: failed to set clone_id: %v\n", err)
				}
			} else {
				cloneIDSet = true
				if !jsonOutput {
					fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ Set clone_id: %s", truncateID(computed, 8))))
				}
			}
		}
	}

	if versionUpdated || repoIDSet || cloneIDSet {
		commandDidWrite.Store(true)
	}

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":           "success",
			"current_database": cfg.Database,
			"backend":          "dolt",
			"version":          Version,
			"version_updated":  versionUpdated,
			"repo_id_set":      repoIDSet,
			"clone_id_set":     cloneIDSet,
		})
	}
	fmt.Printf("\nDolt database: %s (version %s)\n", cfg.Database, Version)
	return nil
}

// truncateID safely truncates an ID string to maxLen characters.
func truncateID(id string, maxLen int) string {
	if len(id) <= maxLen {
		return id
	}
	return id[:maxLen]
}

// loadOrCreateConfig loads metadata.json or creates default if not found
func loadOrCreateConfig(beadsDir string) (*configfile.Config, error) {
	cfg, err := configfile.Load(beadsDir)
	if err != nil {
		return nil, err
	}

	// Create default if no config exists
	if cfg == nil {
		cfg = configfile.DefaultConfig()
	}

	return cfg, nil
}

// pathHashRepoIDStampNotice returns the propagation warning for replacing an
// existing repository ID with a path-derived one, or "" when none applies
// (no stored id, no change, or a remote-derived new id).
func pathHashRepoIDStampNotice(oldRepoID, newRepoID string, source beads.RepoIDSource) string {
	if oldRepoID == "" || oldRepoID == newRepoID || source != beads.RepoIDSourcePath {
		return ""
	}
	return "Warning: stamping a path-hash repository ID (this checkout has no origin remote).\n" +
		"It is local to this host but will propagate to every clone on the next sync.\n" +
		"On a synced clone, keep the stored ID instead (see 'bd doctor').\n"
}

// unresolvedAliasRepoIDNotice says why the new repository ID must not replace
// a different stored one unasked (GH#5990): it hashes the remote's SSH host
// as written, though another session or machine may resolve it to a HostName
// (this session could not resolve the alias, or this machine maps a bare
// host to itself), and clones that resolve it, which a shared ledger
// converges on, compute another ID. It returns "" when none of that applies
// (no stored ID, no change, or an alias that resolved or was never looked
// up).
func unresolvedAliasRepoIDNotice(oldRepoID string, newFingerprint beads.RepoFingerprint) string {
	uncertainty := newFingerprint.AliasUncertainty()
	if oldRepoID == "" || oldRepoID == newFingerprint.ID || uncertainty == "" {
		return ""
	}
	return "the new repository ID " + uncertainty + "; " +
		"clones that resolve it to a HostName compute a different ID, so writing it would split them"
}

// repoIDUpdateFailure reports a failed repository-ID update: under --json as
// {"error": code, "message": message} on stdout, otherwise through text.
func repoIDUpdateFailure(code, message string, text func() error) error {
	if !jsonOutput {
		return text()
	}
	if jerr := outputJSON(map[string]interface{}{
		"error":   code,
		"message": message,
	}); jerr != nil {
		return jerr
	}
	return SilentExit()
}

// refuseUnresolvedAliasRepoID refuses a scripted update (--yes or --json)
// whose new ID hashes an SSH host another session or machine may resolve
// and would replace a different stored ID (GH#5990): that ID depends on
// where it was computed. The interactive prompt warns instead
// (confirmRepoIDUpdate).
func refuseUnresolvedAliasRepoID(oldRepoID string, newFingerprint beads.RepoFingerprint, autoYes bool) error {
	notice := unresolvedAliasRepoIDNotice(oldRepoID, newFingerprint)
	if notice == "" || (!autoYes && !jsonOutput) {
		return nil
	}
	const hint = "rerun where ssh -G resolves the alias and no GIT_SSH, GIT_SSH_COMMAND or core.sshCommand is set, or run without --yes and --json to confirm by hand"
	if jsonOutput {
		if jerr := outputJSON(map[string]interface{}{
			"error":   "unresolved_ssh_alias",
			"message": "not updating repo_id: " + notice,
			"hint":    hint,
		}); jerr != nil {
			return jerr
		}
		return SilentExit()
	}
	return HandleErrorWithHint("not updating repo_id: "+notice, hint)
}

// confirmRepoIDUpdate asks before an interactive update replaces a different
// stored repository ID, and reports whether to go on. --yes and --json never
// ask.
func confirmRepoIDUpdate(oldRepoID, oldDisplay string, newFingerprint beads.RepoFingerprint, autoYes bool) bool {
	if oldRepoID == "" || oldRepoID == newFingerprint.ID || autoYes || jsonOutput {
		return true
	}
	fmt.Printf("WARNING: Changing repository ID can break sync if other clones exist.\n")
	// bd-46vla: repo_id lives in the versioned metadata table, so the new
	// value propagates to every clone on the next sync. A path-fallback id
	// (no origin remote here) is host-local — stamping it into shared
	// state is almost never right on a synced clone.
	if newFingerprint.Source == beads.RepoIDSourcePath {
		fmt.Printf("The new ID is a path hash (this checkout has no origin remote); it is\n")
		fmt.Printf("local to this host but will propagate to every clone on the next sync.\n")
		fmt.Printf("On a synced clone, keep the stored ID instead (see 'bd doctor').\n")
	}
	if notice := unresolvedAliasRepoIDNotice(oldRepoID, newFingerprint); notice != "" {
		fmt.Printf("Warning: %s.\n", notice)
	}
	fmt.Printf("\n")
	fmt.Printf("Current repo ID: %s\n", oldDisplay)
	fmt.Printf("New repo ID:     %s\n\n", truncateID(newFingerprint.ID, 8))
	fmt.Printf("Continue? [y/N] ")
	var response string
	_, _ = fmt.Scanln(&response)
	return strings.ToLower(response) == "y" || strings.ToLower(response) == "yes"
}

func handleUpdateRepoID(dryRun bool, autoYes bool) error {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return repoIDUpdateFailure("no_database", "No beads database found. "+diagHint()+".", func() error {
			return HandleErrorWithHint("no beads database found", diagHint())
		})
	}

	// Compute new repo ID from the resolved .beads directory (honoring -C),
	// not the process cwd. Otherwise `bd -C <dir> migrate --update-repo-id`
	// stamps the target DB with the caller repo's fingerprint and the bad
	// value propagates to every clone on the next sync (GH#4361).
	newFingerprint, err := beads.ComputeRepoFingerprintForPath(beadsDir)
	if err != nil {
		return repoIDUpdateFailure("compute_failed", err.Error(), func() error {
			return HandleError("failed to compute repository ID: %v", err)
		})
	}
	newRepoID, newRepoIDSource := newFingerprint.ID, newFingerprint.Source

	store := getStore()
	if store == nil {
		return HandleError("no database — run 'bd init' first")
	}

	ctx := rootCtx
	oldRepoID, err := store.GetMetadata(ctx, "repo_id")
	if err != nil && err.Error() != "metadata key not found: repo_id" {
		return repoIDUpdateFailure("read_failed", err.Error(), func() error {
			return HandleError("failed to read repo_id: %v", err)
		})
	}

	oldDisplay := "none"
	if len(oldRepoID) >= 8 {
		oldDisplay = oldRepoID[:8]
	}

	if dryRun {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"dry_run":     true,
				"old_repo_id": oldDisplay,
				"new_repo_id": truncateID(newRepoID, 8),
			})
		}
		fmt.Println("Dry run mode - no changes will be made")
		fmt.Printf("Would update repository ID:\n")
		fmt.Printf("  Old: %s\n", oldDisplay)
		fmt.Printf("  New: %s\n", truncateID(newRepoID, 8))
		return nil
	}

	if err := refuseUnresolvedAliasRepoID(oldRepoID, newFingerprint, autoYes); err != nil {
		return err
	}
	if !confirmRepoIDUpdate(oldRepoID, oldDisplay, newFingerprint, autoYes) {
		fmt.Println("Canceled")
		return nil
	}

	// bd-ek28z: --yes and --json skip the confirm prompt above, so scripted
	// callers stamped a host-local path hash with no warning at all — the
	// GH#4361 recurrence hole. Print the notice (not the prompt) on those
	// paths too.
	pathHashNotice := pathHashRepoIDStampNotice(oldRepoID, newRepoID, newRepoIDSource)
	if pathHashNotice != "" && (autoYes || jsonOutput) {
		fmt.Fprint(os.Stderr, pathHashNotice)
	}

	if err := store.SetMetadata(ctx, "repo_id", newRepoID); err != nil {
		return repoIDUpdateFailure("update_failed", err.Error(), func() error {
			return HandleError("failed to update repo_id: %v", err)
		})
	}

	commandDidWrite.Store(true)

	if jsonOutput {
		payload := map[string]interface{}{
			"status":         "success",
			"old_repo_id":    oldDisplay,
			"new_repo_id":    truncateID(newRepoID, 8),
			"repo_id_source": string(newRepoIDSource),
		}
		if pathHashNotice != "" {
			payload["warning"] = "new repository ID is a path hash (no origin remote); it will propagate to every clone on the next sync"
		}
		return outputJSON(payload)
	}
	fmt.Printf("%s\n\n", ui.RenderPass("✓ Repository ID updated"))
	fmt.Printf("  Old: %s\n", oldDisplay)
	fmt.Printf("  New: %s\n", truncateID(newRepoID, 8))
	return nil
}

func handleInspect() error {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "no_beads_directory",
				"message": activeWorkspaceNotFoundMessage() + " " + diagHint() + ".",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	dbExists := getStore() != nil

	if !dbExists {
		result := map[string]interface{}{
			"registered_migrations": listMigrations(),
			"current_state": map[string]interface{}{
				"schema_version": "missing",
				"issue_count":    0,
				"config":         map[string]string{},
				"missing_config": []string{},
				"db_exists":      false,
			},
			"warnings":            []string{"Database does not exist - " + diagHint()},
			"invariants_to_check": []string{},
		}

		if jsonOutput {
			return outputJSON(result)
		}
		fmt.Println("\nMigration Inspection")
		fmt.Println("====================")
		fmt.Println("Database: missing")
		fmt.Println("\n⚠ Database does not exist - " + diagHint())
		return nil
	}

	store := getStore()
	if store == nil {
		return HandleError("no database — run 'bd init' first")
	}

	ctx := rootCtx

	// Get current schema version
	schemaVersion, err := store.GetLocalMetadata(ctx, "bd_version")
	if err != nil {
		schemaVersion = "unknown"
	}

	// Get issue count
	issueCount := 0
	if stats, err := store.GetStatistics(ctx); err == nil {
		issueCount = stats.TotalIssues
	}

	// Get config
	configMap := make(map[string]string)
	prefix, _ := store.GetConfig(ctx, "issue_prefix")
	if prefix != "" {
		configMap["issue_prefix"] = prefix
	}

	// Detect missing config
	missingConfig := []string{}
	if issueCount > 0 && prefix == "" {
		missingConfig = append(missingConfig, "issue_prefix")
	}

	// Get registered migrations
	registeredMigrations := listMigrations()

	// Generate warnings
	warnings := []string{}
	if issueCount > 0 && prefix == "" {
		detectedPrefix := ""
		if issues, err := store.SearchIssues(ctx, "", types.IssueFilter{}); err == nil && len(issues) > 0 {
			detectedPrefix = utils.ExtractIssuePrefix(issues[0].ID)
		}
		warnings = append(warnings, fmt.Sprintf("issue_prefix config not set - may break commands after migration (detected: %s)", detectedPrefix))
	}
	if schemaVersion != Version {
		warnings = append(warnings, fmt.Sprintf("schema version mismatch (current: %s, expected: %s)", schemaVersion, Version))
	}

	// Output result
	result := map[string]interface{}{
		"registered_migrations": registeredMigrations,
		"current_state": map[string]interface{}{
			"schema_version": schemaVersion,
			"issue_count":    issueCount,
			"config":         configMap,
			"missing_config": missingConfig,
			"db_exists":      true,
		},
		"warnings":            warnings,
		"invariants_to_check": []string{},
	}

	if jsonOutput {
		return outputJSON(result)
	}
	fmt.Println("\nMigration Inspection")
	fmt.Println("====================")
	fmt.Printf("Schema Version: %s\n", schemaVersion)
	fmt.Printf("Issue Count: %d\n", issueCount)
	fmt.Printf("Registered Migrations: %d\n", len(registeredMigrations))

	if len(warnings) > 0 {
		fmt.Println("\nWarnings:")
		for _, w := range warnings {
			fmt.Printf("  ⚠ %s\n", w)
		}
	}

	if len(missingConfig) > 0 {
		fmt.Println("\nMissing Config:")
		for _, k := range missingConfig {
			fmt.Printf("  - %s\n", k)
		}
	}
	fmt.Println()
	return nil
}

func handleSchemaMigrate() error {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "no_beads_directory",
				"message": activeWorkspaceNotFoundMessage() + " " + diagHint() + ".",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	store := getStore()
	if store == nil {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "no_database",
				"message": "No database found. Run 'bd init' to create a new database.",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint("no database", "Run 'bd init' to create a new database")
	}

	migrator, ok := storage.UnwrapStore(store).(storage.SchemaMigrator)
	if !ok {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "unsupported_backend",
				"message": "current storage backend does not support schema migration",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleError("current storage backend does not support schema migration")
	}

	applied, err := migrator.ApplySchemaMigrations(rootCtx)
	if err != nil {
		// The same refusal the store-open paths render, ahead of the generic
		// failure output so it is printed once.
		if renderSchemaEncodingDrift(err) {
			return SilentExit()
		}
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "schema_migration_failed",
				"message": err.Error(),
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		var dirtyErr *schema.DirtyTablesError
		if errors.As(err, &dirtyErr) {
			// The dirty guard's own remedy is `bd dolt commit`, which on a
			// shared server opens writably, hits the migrate gate, and is told
			// to run this command — the two messages point at each other and
			// the operator loops (gastownhall/beads#5920 review). Name the
			// sequence that actually terminates.
			return HandleErrorWithHint(
				fmt.Sprintf("schema migration failed: %v", err),
				"in server mode `bd dolt commit` is itself gated, so commit the working set on the server first "+
					"(`CALL DOLT_COMMIT('-Am', 'pre-migration working set')` over the sql-server, or "+
					schema.AllowRemoteMigrateEnv+"=1 bd dolt commit), then re-run this command")
		}
		return HandleError("schema migration failed: %v", err)
	}

	latest := schema.LatestVersion()
	status := "current"
	if applied > 0 {
		status = "applied"
		commandDidWrite.Store(true)
		// Stamp the version markers the refused version-bump reconciliation
		// could not (gastownhall/beads#5920 review). autoMigrateOnVersionBump
		// is the only automatic writer of bd_version, it was refused by the
		// gate this command just satisfied, and its one-shot .local_version
		// signal is already consumed — so without this, `bd doctor` and the
		// git-hook health check keep reporting a version mismatch after the
		// operator has done everything the refusal told them to.
		stampWorkspaceVersionAfterMigrate(store)
	}

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":         status,
			"applied":        applied,
			"latest_version": latest,
		})
	}

	if applied == 0 {
		fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ Schema already at v%d", latest)))
		return nil
	}
	fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ Applied %d schema migration(s); schema now at v%d", applied, latest)))
	return nil
}

// stampWorkspaceVersionAfterMigrate records this binary's version through the
// store's own reconciler, exactly as autoMigrateOnVersionBump would have.
//
// Best-effort by design, and deliberately not fatal: the migration itself has
// already succeeded and been reported, so a marker write that fails must not
// turn a successful migration into a failed command. A stale marker is a
// cosmetic doctor warning; a false "schema migration failed" is not.
func stampWorkspaceVersionAfterMigrate(store storage.DoltStorage) {
	reconciler, err := store.VersionReconciler()
	if err != nil {
		debug.Logf("migrate schema: version markers unavailable: %v", err)
		return
	}
	if _, err := reconciler.ReconcileVersion(rootCtx, issueops.VersionReconcileRequest{CLIVersion: Version}); err != nil {
		debug.Logf("migrate schema: failed to record workspace version: %v", err)
	}
}

// reportProxiedSchemaMigrate is `bd migrate schema`'s proxied-server arm. The
// provider open already reconciled the schema under this verb's consent, so
// there is nothing left to do but say so — and say it in the same shape the
// direct path uses, since a caller parsing --json should not have to branch on
// the workspace's storage mode.
//
// The open reports its own failures: a gate refusal or a failed migration
// aborts the command in root pre-run and never reaches RunE, so arriving here
// means the schema is reconciled. The applied count is not observable from
// here (it belongs to an open that has already returned), hence the "current"
// status rather than a count.
//
// No version stamping here, unlike the direct path: reconcileVersionProxiedServer
// already runs in the root pre-run after a successful provider open, so the
// marker the gate refusal held back is written as soon as the open succeeds.
func reportProxiedSchemaMigrate() error {
	latest := schema.LatestVersion()
	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":         "current",
			"latest_version": latest,
			"mode":           "proxied-server",
			"note":           "schema reconciled during provider open",
		})
	}
	fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf(
		"✓ Schema reconciled during provider open (proxied-server mode); schema now at v%d", latest)))
	return nil
}

func handleToSeparateBranch(branch string, dryRun bool) error {
	b := strings.TrimSpace(branch)
	if b == "" || strings.ContainsAny(b, " \t\n") {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "invalid_branch",
				"message": "Branch name cannot be empty or contain whitespace",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint(fmt.Sprintf("invalid branch name '%s'", branch), "branch name cannot be empty or contain whitespace")
	}

	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "no_beads_directory",
				"message": activeWorkspaceNotFoundMessage() + " " + diagHint() + ".",
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	store := getStore()
	if store == nil {
		return HandleError("no database — run 'bd init' first")
	}

	ctx := rootCtx
	current, _ := store.GetConfig(ctx, "sync.branch")

	if dryRun {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"dry_run":  true,
				"previous": current,
				"branch":   b,
				"changed":  current != b,
			})
		}
		fmt.Println("Dry run mode - no changes will be made")
		if current == b {
			fmt.Printf("sync.branch already set to '%s'\n", b)
		} else {
			fmt.Printf("Would set sync.branch: '%s' → '%s'\n", current, b)
		}
		return nil
	}

	if current == b {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"status":  "noop",
				"branch":  b,
				"message": "sync.branch already set to this value",
			})
		}
		fmt.Printf("%s\n", ui.RenderPass(fmt.Sprintf("✓ sync.branch already set to '%s'", b)))
		fmt.Println("No changes needed")
		return nil
	}

	if err := store.SetConfig(ctx, "sync.branch", b); err != nil {
		if jsonOutput {
			if jerr := outputJSON(map[string]interface{}{
				"error":   "config_update_failed",
				"message": err.Error(),
			}); jerr != nil {
				return jerr
			}
			return SilentExit()
		}
		return HandleError("failed to set sync.branch: %v", err)
	}

	commandDidWrite.Store(true)

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":   "success",
			"previous": current,
			"branch":   b,
			"message":  "Enabled separate branch workflow",
		})
	}
	fmt.Printf("%s\n\n", ui.RenderPass("✓ Enabled separate branch workflow"))
	fmt.Printf("Set sync.branch to '%s'\n\n", b)
	fmt.Println("Next steps:")
	fmt.Println("  1. No restart required. sync.branch is active immediately.")
	fmt.Printf("     bd dolt push\n\n")
	fmt.Println("  2. Your existing data is preserved - no changes to git history")
	fmt.Println("  3. Future issue updates are stored in Dolt directly")
	return nil
}

// listMigrations returns registered Dolt schema migrations. The compat runner
// was retired once all historical migrations had SQL equivalents; this is
// kept as a stable hook for `bd migrate --inspect` output.
func listMigrations() []string {
	return nil
}

// migrateSyncCmd is the "bd migrate sync <branch>" subcommand that
// configures the separate-branch workflow for multi-clone setups.
// Previously this was documented but never wired as an actual subcommand,
// so bd doctor's recommendation to run "bd migrate sync beads-sync" would fail.
var migrateSyncCmd = &cobra.Command{
	Use:   "sync <branch>",
	Short: "Set up sync.branch workflow for multi-clone setups",
	Long: `Configure separate branch workflow for multi-clone setups.

This sets the sync.branch config value so that issue data is committed
to a dedicated branch, keeping your main branch clean.

Example:
  bd migrate sync beads-sync`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if usesProxiedServer() {
			return HandleErrorRespectJSON("migrate sync is not supported in proxied-server mode")
		}
		evt := metrics.NewCommandEvent("migrate-sync")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		dryRun, _ := cmd.Flags().GetBool("dry-run")
		if !dryRun {
			CheckReadonly("migrate sync")
		}
		return handleToSeparateBranch(args[0], dryRun)
	},
}

var migrateSchemaCmd = &cobra.Command{
	Use:   "schema",
	Short: "Apply pending schema migrations (idempotent)",
	Long: `Apply pending schema migrations idempotently.

bd does not apply pending schema migrations to an existing database without
the operator's consent, and running this command is that consent
(BD_ALLOW_MIGRATE=1 is the scripted form). On a remote-backed database the
remote-migrate gate still applies: --force confirms you are the single
designated migrator. Migrating is one-way: bd releases built for an older
schema refuse the migrated database.

On a proxied-server workspace it is refused unless you pass --force:
there, opening the store applies the migration, which changes the schema
underneath every library client connected to the proxy's backend, and the
proxy does not track those clients. Stop them, run
"bd migrate schema --force", then restart them. BD_ALLOW_REMOTE_MIGRATE=1
does not get past that refusal. If the database has a Dolt remote, that
--force is also the designated-migrator confirmation above, so the gate's
adopt and pull-first stops do not run: run a read command such as "bd list"
first, and if it prints one of those stops, follow it instead of forcing.
On a team-server workspace the team server owns the schema, so even --force
only verifies it.

Outside proxied-server mode, on an up-to-date database this is a no-op, so
it is safe to run in CI, release gates, and recovery scenarios. In
proxied-server mode the bare command is refused, so it is not a CI check.

Example:
  bd migrate schema
  bd migrate schema --json`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if usesProxiedServer() {
			// Proxied mode has no store-level SchemaMigrator to call: the
			// provider open IS the migration, and by the time RunE runs it has
			// already happened — with this verb's consent, which the root
			// pre-run set before the open (schema.SetSharedMigrateConsent).
			// Only a --force invocation gets this far: without it the
			// capability registry refuses the path before the provider is
			// built (gastownhall/beads#6656). So report, rather than refuse a
			// verb that just did its job.
			return reportProxiedSchemaMigrate()
		}
		CheckReadonly("migrate schema")

		evt := metrics.NewCommandEvent("migrate-schema")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		return handleSchemaMigrate()
	},
}

func init() {
	migrateCmd.Flags().Bool("yes", false, "Auto-confirm prompts")
	migrateCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateCmd.Flags().Bool("update-repo-id", false, "Update repository ID (use after changing git remote)")
	migrateCmd.Flags().Bool("inspect", false, "Show migration plan and database state for AI agent analysis")
	// --force bypasses the remote-migrate gate (#4259) as the single designated
	// migrator. No -f shorthand: deliberate typing for a fork-risk bypass.
	migrateCmd.Flags().Bool("force", false, "Bypass the remote-migrate gate as the single designated migrator (equivalent to BD_ALLOW_REMOTE_MIGRATE=1)")

	migrateSyncCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateCmd.AddCommand(migrateSyncCmd)

	migrateHooksCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateHooksCmd.Flags().Bool("apply", false, "Apply planned hook migration changes")
	migrateHooksCmd.Flags().Bool("yes", false, "Skip confirmation prompt for --apply")
	migrateCmd.AddCommand(migrateHooksCmd)

	// --force on migrate schema mirrors the parent command's flag; both trip the
	// same isForcedMigrate check in main.go's PersistentPreRunE. On a
	// proxied-server workspace it is also the capability registry's force
	// opt-in past this command's refusal (gastownhall/beads#6656), which the
	// environment variable deliberately is not, so its usage says so.
	migrateSchemaCmd.Flags().Bool("force", false, "Bypass the remote-migrate gate as the single designated migrator, as BD_ALLOW_REMOTE_MIGRATE=1 does; in proxied-server mode, also the opt-in past this command's refusal, which BD_ALLOW_REMOTE_MIGRATE=1 does not give")
	migrateCmd.AddCommand(migrateSchemaCmd)

	migrateToProxiedServerCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateToProxiedServerCmd.Flags().Duration("idle-timeout", 0, "Proxy idle timeout; omit for the 30s default, 0 for indefinite uptime")
	migrateCmd.AddCommand(migrateToProxiedServerCmd)

	migrateSharedToProxiedServerCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateSharedToProxiedServerCmd.Flags().Duration("idle-timeout", 0, "Proxy idle timeout; omit for the 30s default, 0 for indefinite uptime")
	migrateCmd.AddCommand(migrateSharedToProxiedServerCmd)

	migrateToServerCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateCmd.AddCommand(migrateToServerCmd)

	migrateToSharedServerCmd.Flags().Bool("dry-run", false, "Show what would be done without making changes")
	migrateCmd.AddCommand(migrateToSharedServerCmd)

	rootCmd.AddCommand(migrateCmd)
}
