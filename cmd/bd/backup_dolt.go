package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// --- Dolt-native backup commands ---
//
// These wrap Dolt's built-in backup feature (CALL DOLT_BACKUP(...)) for standalone
// users who want their beads database backed up to a filesystem path, NAS, or DoltHub.
//
// Unlike issue JSONL exports, Dolt-native backups preserve full commit history
// and are faster for large databases.

const defaultDoltBackupName = "default"

var backupInitCmd = &cobra.Command{
	Use:     "init <path>",
	Aliases: []string{"add"},
	Short:   "Set up a Dolt backup destination",
	Long: `Configure a filesystem path or URL as a backup destination.

The path can be a local directory (external drive, NAS, Dropbox folder) or a
DoltHub remote URL. If the destination was previously configured, it is
updated to the new path.

Filesystem examples:
  bd backup add /mnt/usb/beads-backup
  bd backup add ~/Dropbox/beads-backup

DoltHub (recommended for cloud backup):
  bd backup add https://doltremoteapi.dolthub.com/myuser/beads-backup

After adding, run 'bd backup sync' to push your data.`,
	Args: cobra.ExactArgs(1),
	// As on `backup status`: the failures here are configuration and I/O
	// errors, not usage errors, and cobra's default prints the message, then
	// "Error: exit code 1", then the whole usage block — three things where one
	// was wanted, and on --json it lands after the JSON object.
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("backup init")

		evt := metrics.NewCommandEvent("backup-init")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		ctx := rootCtx
		rawPath := args[0]

		if usesProxiedServer() {
			return runBackupInitProxied(ctx, rawPath)
		}

		if store == nil {
			return fmt.Errorf("no store available")
		}

		// Resolve filesystem paths to absolute and add file:// prefix.
		// DoltHub URLs are passed through as-is.
		backupURL := resolveDoltBackupURL(rawPath)

		bs, ok := storage.UnwrapStore(store).(storage.BackupStore)
		if !ok {
			return fmt.Errorf("storage backend does not support backup operations")
		}

		// Register the backup with Dolt
		if err := bs.BackupAdd(ctx, defaultDoltBackupName, backupURL); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				// Same name, different URL — remove and re-add to update
				_ = bs.BackupRemove(ctx, defaultDoltBackupName)
				if err := bs.BackupAdd(ctx, defaultDoltBackupName, backupURL); err != nil {
					return fmt.Errorf("failed to update backup destination: %w", err)
				}
			} else if conflict := versioncontrolops.ExtractAddressConflictName(err); conflict != "" {
				// Different name (e.g. "backup_export") points at same URL — remove it, re-add as "default"
				_ = bs.BackupRemove(ctx, conflict)
				if err := bs.BackupAdd(ctx, defaultDoltBackupName, backupURL); err != nil {
					return fmt.Errorf("failed to add backup destination: %w", err)
				}
			} else {
				return fmt.Errorf("failed to add backup destination: %w", err)
			}
		}

		// Store the backup config in beads metadata for status display
		if err := saveDoltBackupConfig(backupURL); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: backup registered but failed to save config: %v\n", err)
		}

		commandDidWrite.Store(true)

		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"backup_url":  backupURL,
				"backup_name": defaultDoltBackupName,
				"initialized": true,
			})
		}

		fmt.Printf("Backup destination configured: %s\n", backupURL)
		fmt.Println("Run 'bd backup sync' to push your data.")
		return nil
	},
}

var backupSyncCmd = newBackupSyncCommand()

// newBackupSyncCommand builds `bd backup sync`. A test that runs the command
// under a throwaway root builds its own: executing the registered command
// there would re-parent it and merge that root's persistent flags into its
// flag set, which the command-tree golden reads.
func newBackupSyncCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "sync",
		Short: "Push database to configured Dolt backup",
		Long: `Sync the current beads database to the configured Dolt backup destination.

This pushes the entire database state (all branches, full history) to the
backup location configured with 'bd backup init'.

The backup is atomic — if the sync fails, the previous backup state is preserved.

In server mode the sync runs in the Dolt server's process, which reads cloud
credentials (AWS_*, GOOGLE_*, ...) from its own environment, not bd's. Set them
where the server starts and restart it (for a bd-managed server, 'bd dolt stop'
then 'bd dolt start' from the shell that has them).

Run 'bd backup init <path>' first to configure a destination.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			CheckReadonly("backup sync")

			evt := metrics.NewCommandEvent("backup-sync")
			defer func() {
				if c := metrics.Global(); c != nil {
					c.CloseEventAndAdd(evt)
				}
			}()

			ctx := rootCtx
			if usesProxiedServer() {
				if err := requireLocalProxiedBackup("backup sync"); err != nil {
					return err
				}
			}
			release, err := acquireBackupLock(backupLockWait)
			if err != nil {
				if errors.Is(err, errBackupBusy) {
					return HandleErrorRespectJSON("%v; retry when it completes", err)
				}
				return HandleErrorRespectJSON("%v", err)
			}
			defer release()

			if usesProxiedServer() {
				return runBackupSyncProxied(ctx)
			}
			if store == nil {
				return fmt.Errorf("no store available")
			}

			bs, ok := storage.UnwrapStore(store).(storage.BackupStore)
			if !ok {
				return fmt.Errorf("storage backend does not support backup operations")
			}

			// First, commit any pending changes so they're included in the backup
			if err := store.Commit(ctx, "bd: pre-backup commit"); err != nil && !isDoltNothingToCommit(err) {
				fmt.Fprintf(os.Stderr, "Warning: failed to commit pending changes: %v\n", err)
			}
			commandDidExplicitDoltCommit = true

			start := time.Now()

			// Sync to the configured backup
			if err := bs.BackupSync(ctx, defaultDoltBackupName); err != nil {
				if strings.Contains(err.Error(), "no backup") ||
					strings.Contains(err.Error(), "not found") {
					return fmt.Errorf("no backup destination configured. Run 'bd backup init <path>' first")
				}
				return fmt.Errorf("backup sync failed: %w", err)
			}

			elapsed := time.Since(start)

			// Update backup state
			if err := updateDoltBackupState(elapsed); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: backup synced but failed to update state: %v\n", err)
			}

			if jsonOutput {
				return outputJSON(map[string]interface{}{
					"synced":   true,
					"duration": elapsed.String(),
				})
			}

			fmt.Printf("Backup synced in %s\n", elapsed.Round(time.Millisecond))
			return nil
		},
	}
}

// resolveDoltBackupURL converts a user-provided path or URL into a Dolt backup URL.
// Filesystem paths get resolved to absolute and turned into a file:// URL by
// versioncontrolops.PathToFileURL.
// URLs (https://, http://) are passed through as-is.
func resolveDoltBackupURL(raw string) string {
	// DoltHub or other remote URLs — pass through
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") ||
		strings.HasPrefix(raw, "file://") || strings.HasPrefix(raw, "aws://") ||
		strings.HasPrefix(raw, "gs://") {
		return raw
	}

	// Expand ~ to home directory
	if strings.HasPrefix(raw, "~/") {
		home, _ := os.UserHomeDir()
		raw = filepath.Join(home, raw[2:])
	}

	// Resolve to absolute path
	abs, err := filepath.Abs(raw)
	if err != nil {
		abs = raw
	}

	return versioncontrolops.PathToFileURL(abs)
}

// doltBackupConfig stores the backup destination info in .beads/dolt-backup.json
type doltBackupConfig struct {
	BackupURL  string    `json:"backup_url"`
	BackupName string    `json:"backup_name"`
	CreatedAt  time.Time `json:"created_at"`
}

// doltBackupState tracks the last successful Dolt backup sync.
type doltBackupState struct {
	LastSync time.Time `json:"last_sync"`
	Duration string    `json:"duration"`
}

func doltBackupConfigPath() (string, error) {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return "", fmt.Errorf("%s", activeWorkspaceNotFoundError())
	}
	return filepath.Join(beadsDir, "dolt-backup.json"), nil
}

func doltBackupStatePath() (string, error) {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return "", fmt.Errorf("%s", activeWorkspaceNotFoundError())
	}
	return filepath.Join(beadsDir, "dolt-backup-state.json"), nil
}

func saveDoltBackupConfig(backupURL string) error {
	path, err := doltBackupConfigPath()
	if err != nil {
		return err
	}
	cfg := doltBackupConfig{
		BackupURL:  backupURL,
		BackupName: defaultDoltBackupName,
		CreatedAt:  time.Now().UTC(),
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data)
}

func loadDoltBackupConfig() (*doltBackupConfig, error) {
	path, err := doltBackupConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is constructed internally
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg doltBackupConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func updateDoltBackupState(duration time.Duration) error {
	path, err := doltBackupStatePath()
	if err != nil {
		return err
	}
	state := doltBackupState{
		LastSync: time.Now().UTC(),
		Duration: duration.String(),
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data)
}

func loadDoltBackupState() (*doltBackupState, error) {
	path, err := doltBackupStatePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is constructed internally
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state doltBackupState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// showDoltBackupStatus prints Dolt backup info as part of bd backup status.
func showDoltBackupStatus() {
	cfg, err := loadDoltBackupConfig()
	if err != nil || cfg == nil {
		return
	}

	fmt.Println("\nDolt Backup:")
	fmt.Printf("  Destination: %s\n", cfg.BackupURL)
	fmt.Printf("  Configured:  %s\n", cfg.CreatedAt.Format(time.RFC3339))

	state, err := loadDoltBackupState()
	if err != nil || state == nil {
		fmt.Println("  Last sync:   never")
		return
	}

	fmt.Printf("  Last sync:   %s (%s ago, took %s)\n",
		state.LastSync.Format(time.RFC3339),
		time.Since(state.LastSync).Round(time.Second),
		state.Duration)
}

// showDoltBackupStatusJSON returns Dolt backup info for JSON output.
func showDoltBackupStatusJSON() map[string]interface{} {
	result := map[string]interface{}{
		"configured": false,
	}

	cfg, err := loadDoltBackupConfig()
	if err != nil || cfg == nil {
		return result
	}

	result["configured"] = true
	result["backup_url"] = cfg.BackupURL
	result["backup_name"] = cfg.BackupName
	result["created_at"] = cfg.CreatedAt.Format(time.RFC3339)

	state, err := loadDoltBackupState()
	if err == nil && state != nil {
		result["last_sync"] = state.LastSync.Format(time.RFC3339)
		result["sync_duration"] = state.Duration
	}

	return result
}

// doltBackupDestinations lists every Dolt backup destination registered on
// the active database, whatever its name, so status cannot report a live
// destination that `bd backup init` did not register as no backup (GH#5209).
// A backend that cannot list them leaves the field out, as size does.
func doltBackupDestinations(ctx context.Context) ([]storage.BackupDestination, bool, error) {
	if usesProxiedServer() {
		var destinations []storage.BackupDestination
		err := runProxiedNonTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
			var err error
			destinations, err = versioncontrolops.BackupList(ctx, conn)
			return err
		})
		return destinations, err == nil, err
	}
	if store == nil {
		return nil, false, nil
	}
	lister, ok := storage.UnwrapStore(store).(storage.BackupLister)
	if !ok {
		return nil, false, nil
	}
	destinations, err := lister.BackupList(ctx)
	return destinations, err == nil, err
}

// showBackupDestinations prints every registered Dolt backup destination as
// part of bd backup status.
func showBackupDestinations(destinations []storage.BackupDestination) {
	if len(destinations) == 0 {
		return
	}
	fmt.Println("\nDolt backup destinations:")
	for _, d := range destinations {
		fmt.Printf("  %s: %s\n", d.Name, d.URL)
	}
}

// showBackupDestinationsJSON returns the registered destinations for JSON
// output, as an empty list rather than null when there are none.
func showBackupDestinationsJSON(destinations []storage.BackupDestination) []storage.BackupDestination {
	if destinations == nil {
		return []storage.BackupDestination{}
	}
	return destinations
}

// doltBackupSize returns the active database size when the current store
// instance can measure its storage locally. Unsupported backends preserve the
// optional status-field contract instead of failing the command.
//
// Proxied mode has no store to ask — the provider owns the connection — so the
// fork lives here, where "which backend measures this database" is already the
// question being answered.
func doltBackupSize(ctx context.Context) (int64, bool, error) {
	if usesProxiedServer() {
		return doltBackupSizeProxied(ctx)
	}
	if store == nil {
		return 0, false, fmt.Errorf("no storage backend is open")
	}
	return doltBackupSizeForStore(ctx, store)
}

func doltBackupSizeForStore(ctx context.Context, candidate storage.DoltStorage) (int64, bool, error) {
	sizer, ok := storage.UnwrapStore(candidate).(storage.ActiveDatabaseSizer)
	if !ok {
		return 0, false, nil
	}
	return doltBackupSizeFromSizer(ctx, sizer)
}

func doltBackupSizeFromSizer(ctx context.Context, sizer storage.ActiveDatabaseSizer) (int64, bool, error) {
	size, err := sizer.ActiveDatabaseSize(ctx)
	if err != nil {
		var unsupported *storage.ErrUnsupported
		if errors.As(err, &unsupported) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return size, true, nil
}

// showDBSize prints the database size as part of status.
func showDBSize(size int64) {
	fmt.Printf("  Database size: %s\n", formatBytes(size))
}

// showDBSizeJSON returns database size for JSON output.
func showDBSizeJSON(size int64) map[string]interface{} {
	return map[string]interface{}{
		"bytes": size,
		"human": formatBytes(size),
	}
}

var backupRemoveCmd = &cobra.Command{
	Use:   "remove",
	Short: "Remove the configured backup destination",
	Long: `Remove the configured backup destination.

This unregisters the backup remote from Dolt and removes the local
backup configuration. The backup data at the destination is not deleted.`,
	Aliases:       []string{"rm"},
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("backup remove")

		evt := metrics.NewCommandEvent("backup-remove")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		ctx := rootCtx
		if usesProxiedServer() {
			return runBackupRemoveProxied(ctx)
		}
		if store == nil {
			return fmt.Errorf("no store available")
		}

		bs, ok := storage.UnwrapStore(store).(storage.BackupStore)
		if !ok {
			return fmt.Errorf("storage backend does not support backup operations")
		}

		if err := bs.BackupRemove(ctx, defaultDoltBackupName); err != nil {
			if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "no backup") {
				return fmt.Errorf("no backup destination configured")
			}
			return fmt.Errorf("failed to remove backup: %w", err)
		}

		// Also remove backup_export if it exists (auto-export may have created it at same URL)
		_ = bs.BackupRemove(ctx, versioncontrolops.ExportBackupName)

		// Remove local config
		if path, err := doltBackupConfigPath(); err == nil {
			_ = os.Remove(path)
		}
		if path, err := doltBackupStatePath(); err == nil {
			_ = os.Remove(path)
		}

		if jsonOutput {
			return outputJSON(map[string]interface{}{"removed": true})
		}

		fmt.Println("Backup destination removed.")
		return nil
	},
}

func init() {
	backupCmd.AddCommand(backupInitCmd)
	backupCmd.AddCommand(backupSyncCmd)
	backupCmd.AddCommand(backupRemoveCmd)
}
