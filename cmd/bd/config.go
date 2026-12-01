package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/ceiling"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/gitenv"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remotecache"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

var configCmd = &cobra.Command{
	Use:     "config",
	GroupID: "setup",
	Short:   "Manage configuration settings",
	Long: `Manage configuration settings for external integrations and preferences.

Configuration is stored per-project in the beads database and is version-control-friendly.

Common namespaces:
  - export.*          Auto-export settings (stored in config.yaml)
  - import.*          JSONL import settings (stored in config.yaml)
  - jira.*            Jira integration settings
  - linear.*          Linear integration settings
  - github.*          GitHub integration settings
  - gitlab.*          GitLab integration settings
  - ado.*             Azure DevOps integration settings
  - notion.*          Notion integration settings
  - custom.*          Custom integration settings
  - status.*          Issue status configuration
  - claim.*           Claim arbitration settings (pool-aware claiming)
  - doctor.suppress.* Suppress specific bd doctor warnings (GH#1095)
  - lint.*            Additional per-type lint sections (stored in config.yaml)

Auto-Export (config.yaml):
  Optional JSONL export to .beads/issues.jsonl after write commands (throttled).
  Useful for viewers (bv), interchange, and issue-level migration; not a backup.
  It is not cross-machine sync; use bd dolt push/pull with a Dolt remote.
  Disabled by default. Enable only for integrations that need fresh JSONL.
  Auto-staging is separate and disabled by default.

  Keys:
    export.auto       Enable/disable auto-export (default: false)
    export.path       Output filename relative to .beads/ (default: issues.jsonl)
    export.interval   Minimum time between exports (default: 60s)
    export.git-add    Auto-stage the export file (default: false)

Auto-Import (config.yaml):
  Reads .beads/issues.jsonl by default when a JSONL import path is implied.
  Use a relative filename/path so the import stays within the project .beads/
  directory and remains portable across machines.

  Keys:
    import.path       Input filename relative to .beads/ (default: issues.jsonl)

Custom Status States:
  You can define custom status states for multi-step pipelines using the
  status.custom config key. Statuses should be comma-separated.

  Example:
    bd config set status.custom "awaiting_review,awaiting_testing,awaiting_docs"

  This enables issues to use statuses like 'awaiting_review' in addition to
  the built-in statuses (open, in_progress, blocked, deferred, closed).

Claim Pools:
  A dispatcher can pre-assign issues to a pool pseudo-assignee (e.g.
  "fable-crew") and let any actor take them with --claim. List the pool
  aliases in the claim.pools config key, comma-separated:

    bd config set claim.pools "fable-crew,night-crew"

  Issues assigned to a real actor (or to an alias not in the list) keep
  their anti-steal protection. Pool takes carry the normal lease; note
  that if a taker's lease expires, bd reclaim returns the issue to the
  unassigned pool, not to the pool alias it was dispatched to.

  Default Initial Status:
    Set status.default to change the status a single-issue 'bd create' gives
    new issues when nothing else decides it. Precedence: an explicit --status
    flag, then a --defer-derived 'deferred', then status.default, then the
    built-in 'open'. The value must be a built-in status or a configured custom
    status; it is validated when 'bd create' needs it, so an invalid value never
    blocks a create that --status or --defer already decides.

    Scope: only single-issue 'bd create' in the workspace you run it from.
    Batch create (--file / --graph), cross-repo creates (--repo and
    contributor/maintainer auto-routing), and the sibling commands 'bd q',
    'bd create-form', 'bd batch create', and 'bd todo add' start issues in
    'open' and do not consult status.default.

    Example:
      bd config set status.default backlog

Suppressing Doctor Warnings:
  Suppress specific bd doctor warnings by check name slug:
    bd config set doctor.suppress.pending-migrations true
    bd config set doctor.suppress.git-hooks true
  Check names are converted to slugs: "Git Hooks" → "git-hooks".
  Only warnings are suppressed (errors and passing checks always show).
  To unsuppress: bd config unset doctor.suppress.<slug>

Examples:
  bd config set export.auto true                       # Enable auto-export for viewer integrations
  bd config set export.path "beads.jsonl"              # Custom export filename
  bd config set import.path "beads.jsonl"              # Custom import filename
  bd config set export.git-add true                    # Also stage the export file
  bd config set jira.url "https://company.atlassian.net"
  bd config set jira.project "PROJ"
  bd config set status.custom "awaiting_review,awaiting_testing"
  bd config set claim.pools "fable-crew,night-crew"    # Pool aliases claimable by any actor
  bd config set doctor.suppress.pending-migrations true
  bd config set dolt.debug true                        # Enable Dolt sql-server debug mode (loglevel=debug, --prof cpu)
  bd config set dolt.local-only true                   # Skip wiring a Dolt sync remote during bd init
  bd config set lint.sections.epic "Standards scorecard, Cost"   # Extra sections bd lint requires for epics
  bd config get export.auto
  bd config list
  bd config unset jira.url`,
}

var forceGitTracked bool

// newRoleConfigWriter captures fresh cwd and scrubbed routing once per write
// operation. The process-wide Git cache and Beads storage do not select it.
// Routing is scrubbed along with the suppression ScrubRouting deliberately
// keeps: beads.role is an authority value, and the reader it feeds treats a
// missing value as maintainer, so a suppressed config file would fail open.
func newRoleConfigWriter() (func(...string) error, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	env := gitenv.ScrubRoutingAndSuppression(os.Environ())
	probe := exec.Command("git", "rev-parse", "--git-common-dir")
	probe.Dir, probe.Env = dir, env
	out, err := probe.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("resolving common Git config: %w", err)
	}
	commonDir := git.NormalizePath(strings.TrimSpace(string(out)))
	if commonDir == "" {
		return nil, fmt.Errorf("Git returned an empty common directory")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	return func(args ...string) error {
		// Callers supply only the fixed role key, validated values and unset flag.
		cmd := exec.Command("git", append([]string{"--git-dir", commonDir, "config", "--local"}, args...)...) //nolint:gosec // private validated config operations
		cmd.Dir, cmd.Env = dir, env
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}, nil
}

var configSetCmd = &cobra.Command{
	Use:           "set <key> <value>",
	Short:         "Set a configuration value",
	Args:          cobra.ExactArgs(2),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(_ *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-set")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		key := args[0]
		value := args[1]

		if msg, rejected := rejectProtectedConfigKey(key); rejected {
			fmt.Fprintln(os.Stderr, msg)
			return SilentExit()
		}

		if key == "dolt.debug" && !usesSQLServer() {
			fmt.Fprintln(os.Stderr, "Error: dolt.debug requires a sql-server-backed project (embedded mode has no managed server).")
			fmt.Fprintln(os.Stderr, "  To migrate: re-init with 'bd init --server' or 'bd init --shared-server'.")
			return SilentExit()
		}

		if strings.HasPrefix(key, "storage-class.") {
			if err := validateStorageClassConfig(key, value); err != nil {
				return HandleError("%v", err)
			}
		}

		if key == "status.default" {
			if err := validateStatusDefaultConfig(value, nil); err != nil {
				return HandleError("%v", err)
			}
		}

		if !isRecognizedConfigKey(key) {
			suggestion := suggestConfigKey(key)
			if suggestion != "" {
				fmt.Fprintf(os.Stderr, "Warning: %q is not a recognized config key. Did you mean %q?\n", key, suggestion)
			} else {
				fmt.Fprintf(os.Stderr, "Warning: %q is not a recognized config key. Use 'custom.*' for user-defined keys.\n", key)
			}
			fmt.Fprintf(os.Stderr, "Run 'bd config --help' for valid namespaces.\n")
		}

		if !forceGitTracked {
			if err := config.CheckSecretKeyGitSafety(key); err != nil {
				return HandleError("%v", err)
			}
		}

		if config.IsYamlOnlyKey(key) {
			var setErr error
			location := "config.yaml"
			if config.IsUserGlobalKey(key) {
				setErr = config.SetUserYamlConfig(key, value)
				location = config.UserConfigYamlDisplayPath()
			} else {
				setErr = config.SetYamlConfig(key, value)
			}
			if setErr != nil {
				return HandleError("setting config: %v", setErr)
			}

			if jsonOutput {
				if err := outputJSON(map[string]interface{}{
					"key":      key,
					"value":    value,
					"location": location,
				}); err != nil {
					return err
				}
			} else {
				fmt.Printf("Set %s = %s (in %s)\n", key, value, location)
			}
			printConfigSideEffects(checkConfigSetSideEffects(key, value))
			return nil
		}

		if key == "beads.role" {
			validRoles := map[string]bool{"maintainer": true, "contributor": true}
			if !validRoles[value] {
				return HandleError("invalid role %q (valid values: maintainer, contributor)", value)
			}
			// bd config get/set/unset/set-many beads.role ignore inherited Git
			// routing, including GIT_CONFIG_GLOBAL, so the value lands in the
			// repository this command selected. beads.role is an authority
			// value and the reader it feeds treats a missing value as
			// maintainer, so these planes also discard the explicit suppression
			// ScrubRouting deliberately keeps -- otherwise a blinded read fails
			// open instead of erroring. That boundary is uniform across
			// routing.DetectUserRole, `bd config show`, `bd doctor`,
			// `bd hooks uninstall` and beads.RepoContext.Role, which re-pins
			// GIT_DIR/GIT_WORK_TREE last-wins on top of it.
			write, err := newRoleConfigWriter()
			if err != nil {
				return HandleError("setting beads.role in git config: %v", err)
			}
			if err := write("beads.role", value); err != nil {
				return HandleError("setting beads.role in git config: %v", err)
			}
			if jsonOutput {
				if err := outputJSON(map[string]interface{}{
					"key":      key,
					"value":    value,
					"location": "git config",
				}); err != nil {
					return err
				}
			} else {
				fmt.Printf("Set %s = %s (in git config)\n", key, value)
			}
			return nil
		}

		// Everything above this line is FRONT-DOOR routing: which source owns
		// the key, and whether writing it to a file on this machine would leak
		// a secret into git. From here the key is known to belong to the
		// workspace database, and the write is the role's.
		settings, err := openWorkspaceConfig("config set requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		// Per-key validation that needs the store rather than the key alone: turning
		// versioned history on refuses, writing nothing, while any issue that
		// participates in history, or any template, holds a value a version could not
		// record. The store is open here, on whichever route this is.
		if err := guardVersionedHistorySwitch(rootCtx, key, value); err != nil {
			return HandleError("%v", err)
		}
		result, err := settings.SetSetting(rootCtx, issueops.SetSettingRequest{Key: key, Value: value})
		if err != nil {
			return HandleError("setting config: %v", err)
		}
		noteDirectConfigWrite()
		if err := commitConfigWrite(rootCtx, store, "config set"); err != nil {
			return HandleError("%v", err)
		}

		if jsonOutput {
			if err := outputJSON(map[string]string{
				"key":   result.Key,
				"value": result.Value,
			}); err != nil {
				return err
			}
		} else {
			fmt.Printf("Set %s = %s\n", result.Key, result.Value)
		}
		printConfigSideEffects(checkConfigSetSideEffects(result.Key, result.Value))
		return nil
	},
}

// openWorkspaceConfig hands back the workspace-settings role for whichever
// route this invocation is on, each through its OWN capability accessor — the
// store's for the direct route and the provider's for the proxied one.
//
// directRequirement is the message `ensureDirectMode` reports when a workspace
// is reachable by neither route. It is per-verb because the shipped text names
// the verb.
func openWorkspaceConfig(directRequirement string) (issueops.WorkspaceConfig, error) {
	if usesProxiedServer() {
		return proxiedWorkspaceConfig()
	}
	if err := ensureDirectMode(directRequirement); err != nil {
		return nil, err
	}
	return store.WorkspaceConfig()
}

// secretRowCleanup is what the best-effort database half of `bd config unset`
// achieved, kept apart from the config.yaml half because the two removals are
// independent. The YAML edit is the command's contract; the row is a credential
// the database replicated to every remote it was pushed to, so "I deleted it",
// "it is still there and I could not delete it" and "I could not look" are
// three different things to tell the user, and only the middle one is certain.
type secretRowCleanup struct {
	present bool // a row was there when we read it
	removed bool
	err     error
	// commitErr is a failed Dolt commit of a delete that did land. It is a
	// fourth thing to tell the user, not a failed removal: the row is gone from
	// the working set, but HEAD, which is what `bd dolt push` publishes, still
	// carries it until something commits the delete (GH#4078). After
	// storage.ErrCommitIndeterminate the commit may have landed after all, so
	// the report says the removal may not be committed rather than that it is
	// not (see commitIndeterminate).
	commitErr error
}

// commitIndeterminate reports whether commitErr leaves the delete's commit
// unknown rather than failed: the store marks an error whose outcome may be
// unknown, such as a connection lost during DOLT_COMMIT, with
// storage.ErrCommitIndeterminate. `bd dolt commit` is the remedy either way.
func (c secretRowCleanup) commitIndeterminate() bool {
	return errors.Is(c.commitErr, storage.ErrCommitIndeterminate)
}

// describe writes the database half of the report. It says nothing at all for
// the overwhelmingly common workspace that never leaked: `config unset` is
// otherwise a one-line command and this is a footnote about a key's history.
func (c secretRowCleanup) describe(key, location string) {
	switch {
	case c.removed:
		fmt.Printf("Also removed a stored %s row from the database, left by a bd that predates the key moving to %s.\n", key, location)
		fmt.Printf("⚠ Rotate this credential: the row was replicated to every Dolt remote this workspace pushed to, and deleting it here does not unpublish it.\n")
		switch {
		case c.commitIndeterminate():
			fmt.Fprintf(os.Stderr, "⚠ The removal may not be committed (%v): if it is not, HEAD still carries the row and `bd dolt push` keeps publishing it. Run `bd dolt commit` to be sure.\n", c.commitErr)
		case c.commitErr != nil:
			fmt.Fprintf(os.Stderr, "⚠ The removal is not committed (%v): HEAD still carries the row and `bd dolt push` keeps publishing it until `bd dolt commit` records the delete.\n", c.commitErr)
		}
	case c.err != nil && c.present:
		// The one case that is not a maybe: the read found the row and the
		// delete failed, so bd knows a live credential is still in the table.
		fmt.Fprintf(os.Stderr, "⚠ A stored %s row is still in the database: removing it failed (%v).\n", key, c.err)
		fmt.Fprintf(os.Stderr, "⚠ Rotate this credential: the row was replicated to every Dolt remote this workspace pushed to.\n")
	case c.err != nil:
		fmt.Fprintf(os.Stderr, "⚠ Could not check the database for a leaked %s row (%v). An older bd may have stored one there; re-run this command with the database reachable.\n", key, c.err)
	}
}

// jsonFields carries the same three-way distinction to machine consumers.
// database_row_removed is always present for a secret key so a script can tell
// "nothing leaked" from "the field is missing because bd is older".
// database_commit_indeterminate qualifies database_commit_failed rather than
// replacing it, so a script that checks only database_commit_failed never takes
// a delete that may be uncommitted, and a credential HEAD may still publish,
// for a committed one.
func (c secretRowCleanup) jsonFields(payload map[string]interface{}) {
	payload["database_row_removed"] = c.removed
	if c.commitErr != nil {
		payload["database_commit_failed"] = c.commitErr.Error()
		if c.commitIndeterminate() {
			payload["database_commit_indeterminate"] = true
		}
	}
	switch {
	case c.err != nil && c.present:
		payload["database_row_present"] = true
		payload["database_delete_failed"] = c.err.Error()
	case c.err != nil:
		payload["database_unreachable"] = c.err.Error()
	}
}

// rowNote is the database half folded into the error the YAML half returns, so
// a failed `config unset` still tells the user where the credential stands. It
// goes on stderr with that error rather than to stdout, which `--json` owns.
func (c secretRowCleanup) rowNote(key string) string {
	switch {
	case c.removed && c.commitIndeterminate():
		return fmt.Sprintf("\nA stored %s row WAS removed from the database, but the removal may not be committed (%v); run `bd dolt commit` to be sure, and rotate that credential — it was replicated to every Dolt remote this workspace pushed to.", key, c.commitErr)
	case c.removed && c.commitErr != nil:
		return fmt.Sprintf("\nA stored %s row WAS removed from the database, but the removal is not committed (%v); run `bd dolt commit`, and rotate that credential — it was replicated to every Dolt remote this workspace pushed to.", key, c.commitErr)
	case c.removed:
		return fmt.Sprintf("\nA stored %s row WAS removed from the database; rotate that credential — it was replicated to every Dolt remote this workspace pushed to.", key)
	case c.err != nil && c.present:
		return fmt.Sprintf("\nA stored %s row is still in the database: removing it failed (%v).", key, c.err)
	case c.err != nil:
		return fmt.Sprintf("\nThe database could not be checked for a leaked %s row (%v).", key, c.err)
	}
	return ""
}

// mayProvisionDatabase reports whether reaching the store from here could have
// to CREATE a database, which is the only thing unsetLeakedSecretRow's skip
// exists to avoid. Each arm that returns false is a route on which the database
// is already there, so consulting it provisions nothing:
//
//   - the proxied route opens no local storage at all — proxiedWorkspaceConfig
//     reaches an already-connected provider;
//   - a store that is already open and tracked is ensureStoreActive's own
//     no-op arm: it returns before newDoltStoreFromConfig ever runs. This is
//     the state PersistentPreRun leaves a connected server-mode workspace in,
//     and it is the only thing that tells the metadata-less server shape —
//     `dolt.mode: server` or BEADS_DOLT_SERVER_HOST with no local database
//     directory, routed deliberately at main.go, GH#3545 — apart from a
//     workspace that genuinely has no database. beads.FindDatabasePath answers
//     on metadata.json plus embeddeddolt/ and dolt/, so for that shape it
//     reports "" while the row itself sits on the shared server, replicated to
//     every remote the workspace ever pushed to. Skipping there would strand
//     the leaked credential in the population that holds the most copies of it.
//
// Only when neither of those holds does the on-disk answer decide, and there
// the open really is open-OR-CREATE.
func mayProvisionDatabase() bool {
	if usesProxiedServer() {
		return false
	}
	lockStore()
	active := isStoreActive() && getStore() != nil
	unlockStore()
	if active {
		return false
	}
	return beads.FindDatabasePath() == ""
}

// unsetLeakedSecretRow deletes a yaml-only SECRET key's leftover row from the
// config table, reporting what it found and what it removed.
//
// WHY THE YAML UNSET IS NOT THE WHOLE JOB. A key becomes yaml-only at some
// point in bd's history, not at the beginning: `notion.token` moved in GH#6676,
// and every workspace configured before the move still has the value in the
// config table — a table whose contents `bd dolt push` replicates to every
// remote. `config unset`'s yaml-only branch returns before the store, so
// without this the only bd-side remover of that row would be gone for embedded
// workspaces, which are exactly the population the move protects. The row would
// keep authenticating (ResolveAuth reads it as the upgrade path) while the user
// who just ran `bd config unset` believes they are clean.
//
// IT IS BEST EFFORT, AND ONLY FOR SECRETS. The caller has already removed the
// value from config.yaml, which is the command's contract; a workspace with no
// reachable store must not be told that succeeded work failed. Non-secret
// yaml-only keys are skipped rather than merely unreported, so the ordinary
// `bd config unset routing.mode` keeps costing no database open at all — this
// pays the store-open only where a leaked credential could be sitting.
//
// The predicates, not a list of key names: `IsYamlOnlyKey` matches whole
// prefixes (`ai.`, `sync.`, `federation.`, ...), so the affected set is
// open-ended and grows whenever a tracker adds a credential. Measured at the
// time of writing, YamlOnlyKeys alone contributes seven — ado.pat,
// github.token, gitlab.token, jira.api_token, linear.api_key,
// linear.oauth_client_secret, notion.token — plus whatever the prefixes cover.
//
// IT NEVER PROVISIONS ONE. `config unset <yaml-only key>` is deliberately
// classified as runnable with no store (configCommandCanRunWithoutStore in
// main.go, GH#536 / bd-934 / bd-3rw), and the direct open below is
// open-OR-CREATE (ensureDirectMode → ensureStoreActive →
// newDoltStoreFromConfig), so without a gate editing a YAML file would
// materialize a database in a workspace that never had one and flip it out of
// its db-less mode for every later command. mayProvisionDatabase is that gate,
// and it asks about the store before the disk: "no local database directory" is
// not the same question as "no database", and the workspaces where the two
// answers differ are the ones whose row traveled furthest.
func unsetLeakedSecretRow(key string) secretRowCleanup {
	// Gate BEFORE opening the store, not inside removeStoredSecretRow: this is
	// what keeps `bd config unset routing.mode` from paying a database open it
	// has no use for.
	if !config.IsSecretKey(key) {
		return secretRowCleanup{}
	}
	if mayProvisionDatabase() {
		return secretRowCleanup{}
	}
	settings, err := openWorkspaceConfig("config unset requires direct database access")
	if err != nil {
		return secretRowCleanup{err: err}
	}
	present, removed, err := removeStoredSecretRow(rootCtx, settings, key)
	cleanup := secretRowCleanup{present: present, removed: removed, err: err}
	if removed {
		noteDirectConfigWrite()
		// Commit the delete like any other config write (GH#4078): until it is
		// committed, HEAD still holds the credential and every `bd dolt push`
		// keeps publishing it. A failure is reported, not returned — the delete
		// itself landed, and the YAML unset is the command's contract.
		cleanup.commitErr = commitConfigWrite(rootCtx, store, "config unset")
	}
	return cleanup
}

// removeStoredSecretRow deletes key's row, reporting whether one was there and
// whether it is gone. Those are two bits, not one: a failed delete on a row the
// read found is the single outcome that means "a live credential is still in
// the table bd pushes", and collapsing it into the error alone renders it as an
// unreachable database — the one case that needs no hedging.
//
// It READS BEFORE DELETING because UnsetSetting deliberately has no "removed"
// flag and deleting an absent key is a success — so a blind delete could not
// tell the caller whether anything had leaked, and the overwhelmingly common
// case (a workspace that never stored the key) has to stay silent rather than
// announce a removal that did not happen.
func removeStoredSecretRow(ctx context.Context, settings issueops.WorkspaceConfig, key string) (present bool, removed bool, err error) {
	stored, err := settings.GetSetting(ctx, issueops.GetSettingRequest{Key: key})
	if err != nil {
		return false, false, err
	}
	if strings.TrimSpace(stored.Value) == "" {
		return false, false, nil
	}
	if _, err := settings.UnsetSetting(ctx, issueops.UnsetSettingRequest{Key: key}); err != nil {
		return true, false, err
	}
	return true, true, nil
}

// noteDirectConfigWrite marks the invocation as having written, which is what
// the auto-commit epilogue in main.go keys on.
//
// It is DIRECT-ROUTE ONLY: a proxied write already committed inside the role's
// own unit of work, so flagging it here would ask the epilogue to commit a
// second time on a route that has nothing outstanding.
func noteDirectConfigWrite() {
	if !usesProxiedServer() {
		commandDidWrite.Store(true)
	}
}

var configGetCmd = &cobra.Command{
	Use:           "get <key>",
	Short:         "Get a configuration value",
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-get")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		key := args[0]

		if key == "backup.enabled" {
			// backup.enabled has an auto-detected effective value that
			// differs from the stored value: when unset it auto-enables
			// in embedded mode with a git remote, and is forced OFF in
			// sql-server mode (see isBackupAutoEnabled). Reporting the raw
			// stored "false"/"not set" here misled operators during the
			// 2026-07 shared-dolt incident, so show the EFFECTIVE value
			// and its source.
			return runConfigGetBackupEnabled()
		}

		if config.IsYamlOnlyKey(key) {
			// User-global keys (e.g. metrics.*) must be read from the user-global
			// config.yaml only — the same source the runtime uses for metrics
			// consent and endpoint. Reading the merged value here would let a
			// project's .beads/config.yaml shadow the effective value and report the
			// opposite of what `bd metrics` actually honors.
			if config.IsUserGlobalKey(key) {
				value := config.GetUserYamlConfig(key)
				location := config.UserConfigYamlDisplayPath()
				if jsonOutput {
					return outputJSON(map[string]interface{}{
						"key":      key,
						"value":    value,
						"location": location,
					})
				}
				if value == "" {
					fmt.Printf("%s (not set in %s)\n", key, location)
				} else {
					fmt.Printf("%s\n", value)
				}
				return nil
			}

			value := config.GetYamlConfig(key)

			if jsonOutput {
				return outputJSON(map[string]interface{}{
					"key":      key,
					"value":    value,
					"location": "config.yaml",
				})
			}
			if value == "" {
				fmt.Printf("%s (not set in config.yaml)\n", key)
			} else {
				fmt.Printf("%s\n", value)
			}
			return nil
		}

		if key == "beads.role" {
			// Same role-authority boundary as `bd config set` above.
			cmd := exec.Command("git", "config", "--get", "beads.role")
			cmd.Env = gitenv.ScrubRoutingAndSuppression(os.Environ())
			output, err := cmd.Output()
			value := strings.TrimSpace(string(output))
			if err != nil {
				value = ""
			}
			if jsonOutput {
				return outputJSON(map[string]interface{}{
					"key":      key,
					"value":    value,
					"location": "git config",
				})
			}
			if value == "" {
				fmt.Printf("%s (not set in git config)\n", key)
			} else {
				fmt.Printf("%s\n", value)
			}
			return nil
		}

		settings, err := openWorkspaceConfig("config get requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		result, err := settings.GetSetting(rootCtx, issueops.GetSettingRequest{Key: key})
		if err != nil {
			return HandleError("getting config: %v", err)
		}

		if jsonOutput {
			return outputJSON(map[string]string{
				"key":   result.Key,
				"value": result.Value,
			})
		}
		// "(not set)" also prints for a key stored as the empty string: the
		// role answers "" for both, and issueops.SettingResult.Value says why.
		if result.Value == "" {
			fmt.Printf("%s (not set)\n", result.Key)
		} else {
			fmt.Printf("%s\n", result.Value)
		}
		return nil
	},
}

// runConfigGetBackupEnabled reports the EFFECTIVE value of
// backup.enabled together with its source, rather than the raw stored
// value. The stored value is misleading because isBackupAutoEnabled()
// derives the runtime value: unset → auto-enabled in embedded mode
// when a git remote exists, and forced OFF in sql-server mode.
func runConfigGetBackupEnabled() error {
	const key = "backup.enabled"
	source := config.GetValueSource(key)
	effective := isBackupAutoEnabled()

	var sourceDesc string
	switch source {
	case config.SourceEnvVar:
		sourceDesc = "env var"
	case config.SourceConfigFile:
		sourceDesc = "config.yaml"
	default: // SourceDefault — value came from auto-detection
		switch {
		case usesSQLServer():
			sourceDesc = "default (auto: off in sql-server mode)"
		case effective:
			sourceDesc = "default (auto: on — git remote detected)"
		default:
			sourceDesc = "default (auto: off — no git remote)"
		}
	}

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"key":       key,
			"value":     effective,
			"effective": effective,
			"source":    string(source),
		})
	}
	fmt.Printf("%t (%s)\n", effective, sourceDesc)
	return nil
}

var configListCmd = &cobra.Command{
	Use:           "list",
	Short:         "List all configuration",
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-list")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		settings, err := openWorkspaceConfig("config list requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		result, err := settings.ListSettings(rootCtx, issueops.ListSettingsRequest{})
		if err != nil {
			return HandleError("listing config: %v", err)
		}
		stored := result.Settings

		if jsonOutput {
			return outputJSON(stored)
		}

		if len(stored) == 0 {
			fmt.Println("No configuration set")
			return nil
		}

		keys := make([]string, 0, len(stored))
		for k := range stored {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		fmt.Println("\nConfiguration:")
		for _, k := range keys {
			fmt.Printf("  %s = %s\n", k, stored[k])
		}

		// The OTHER sources, reported beside the stored ones rather than merged
		// into them: the role answers for the database, and config.yaml and the
		// environment are files and variables of THIS process.
		showConfigYAMLOverrides(stored)
		return nil
	},
}

// showConfigYAMLOverrides warns when config.yaml or env vars override database settings.
// This addresses the confusion when `bd config list` shows one value but the effective
// value used by commands is different due to higher-priority config sources.
func showConfigYAMLOverrides(dbConfig map[string]string) {
	var envWarnings []string

	// Check each DB config key for env var overrides using config.EnvVarName
	// which handles both BD_* and legacy BEADS_* prefixes with LookupEnv.
	for key, dbValue := range dbConfig {
		if envName := config.EnvVarName(key); envName != "" {
			envValue := os.Getenv(envName)
			if envValue != dbValue {
				envWarnings = append(envWarnings, fmt.Sprintf("  %s: DB has %q, but env %s=%q takes precedence", key, dbValue, envName, envValue))
			}
		}
	}

	// Discover yaml-only keys dynamically via AllKeys() instead of a hardcoded list.
	// This stays in sync as new yaml-only keys are added to the config system.
	allKeys := config.AllKeys()
	sort.Strings(allKeys)

	var yamlOverrides []string
	for _, key := range allKeys {
		// Skip keys already shown in the DB config section
		if _, inDB := dbConfig[key]; inDB {
			continue
		}
		// Only show yaml-only keys that are explicitly set in config.yaml
		if !config.IsYamlOnlyKey(key) {
			continue
		}
		if config.GetValueSource(key) != config.SourceConfigFile {
			continue
		}
		val := config.GetString(key)
		if val != "" {
			yamlOverrides = append(yamlOverrides, fmt.Sprintf("  %s = %s", key, val))
		}
	}

	// Also check yaml-only keys for env var overrides
	for _, key := range allKeys {
		if _, inDB := dbConfig[key]; inDB {
			continue // already checked above
		}
		if envName := config.EnvVarName(key); envName != "" {
			src := config.GetValueSource(key)
			if src == config.SourceEnvVar {
				envWarnings = append(envWarnings, fmt.Sprintf("  %s: env %s=%q overrides config", key, envName, os.Getenv(envName)))
			}
		}
	}

	if len(yamlOverrides) > 0 {
		fmt.Println("\nAlso set in config.yaml (not shown above):")
		for _, line := range yamlOverrides {
			fmt.Println(line)
		}
	}

	if len(envWarnings) > 0 {
		sort.Strings(envWarnings)
		fmt.Println("\n⚠ Environment variable overrides detected:")
		for _, w := range envWarnings {
			fmt.Println(w)
		}
	}

	fmt.Println("\nTip: Run 'bd config show' for all effective config with provenance.")
}

// runConfigUnsetYamlOnly removes a yaml-only key from config.yaml and, for a
// secret key, the row a bd that predates the key's move to YAML may have left
// in the config table.
//
// THE TWO REMOVALS ARE INDEPENDENT, AND SO IS THEIR REPORTING. Running the row
// cleanup only after a successful YAML edit would skip it for exactly the
// workspaces the cleanup exists for: one whose config.yaml is missing, or whose
// notion.token sits in a shape the unset refuses, gets an error about
// config.yaml and keeps the credential in the table `bd dolt push` replicates —
// while `bd notion status` names this very command as the remover. So the
// cleanup runs either way, and a failed YAML unset carries the row's fate in
// its error rather than dropping it.
func runConfigUnsetYamlOnly(key string) error {
	file := "config.yaml"
	var changed bool
	var unsetErr error
	if config.IsUserGlobalKey(key) {
		changed, unsetErr = config.UnsetUserYamlConfig(key)
		file = config.UserConfigYamlDisplayPath()
	} else {
		changed, unsetErr = config.UnsetYamlConfig(key)
	}

	cleanup := unsetLeakedSecretRow(key)

	if unsetErr != nil {
		return HandleError("unsetting config: %v%s", unsetErr, cleanup.rowNote(key))
	}

	// The location is a report of the write, not a guess made before it: an
	// absent file or a key that was never written there is a no-op, and saying
	// "Unset <key> (in config.yaml)" over a file that never held it is the
	// untrustworthy message this command's fix set out to remove.
	location := ""
	if changed {
		location = file
	}

	if jsonOutput {
		payload := map[string]interface{}{
			"key":      key,
			"location": location,
			// The human branch gets an explicit "was not set" sentence; without
			// this the machine branch cannot tell that no-op apart from an
			// unpopulated field, since both render location as "".
			"changed": changed,
		}
		if config.IsSecretKey(key) {
			cleanup.jsonFields(payload)
		}
		if err := outputJSON(payload); err != nil {
			return err
		}
	} else if changed {
		fmt.Printf("Unset %s (in %s)\n", key, location)
		cleanup.describe(key, location)
	} else {
		fmt.Printf("%s was not set in %s\n", key, file)
		cleanup.describe(key, file)
	}
	// Gate the hint on the write, uniformly across all three arms above. Every
	// key in checkConfigUnsetSideEffects is phrased in the completed past tense
	// ("Backup config removed...") and three of the four hand the operator a
	// follow-up command, so on the no-op branch the command contradicted the
	// line it had just printed. This covers the jsonOutput arm too: the hint
	// goes to stderr, so --json never suppressed it.
	if changed {
		printConfigSideEffects(checkConfigUnsetSideEffects(key))
	}
	return nil
}

var configUnsetCmd = &cobra.Command{
	Use:           "unset <key>",
	Short:         "Delete a configuration value",
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-unset")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		key := args[0]

		if config.IsYamlOnlyKey(key) {
			return runConfigUnsetYamlOnly(key)
		}

		if key == "beads.role" {
			// Same role-authority boundary as `bd config set`/`get` above: every
			// spelling of a beads.role mutation resolves the repository the same
			// way, so the next reader has one boundary to reason about.
			write, err := newRoleConfigWriter()
			if err != nil {
				return HandleError("unsetting beads.role in git config: %v", err)
			}
			if err := write("--unset", "beads.role"); err != nil {
				return HandleError("unsetting beads.role in git config: %v", err)
			}
			if jsonOutput {
				if err := outputJSON(map[string]interface{}{
					"key":      key,
					"location": "git config",
				}); err != nil {
					return err
				}
			} else {
				fmt.Printf("Unset %s (in git config)\n", key)
			}
			return nil
		}

		settings, err := openWorkspaceConfig("config unset requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		result, err := settings.UnsetSetting(rootCtx, issueops.UnsetSettingRequest{Key: key})
		if err != nil {
			return HandleError("deleting config: %v", err)
		}
		noteDirectConfigWrite()
		if err := commitConfigWrite(rootCtx, store, "config unset"); err != nil {
			return HandleError("%v", err)
		}

		// Clear the config.yaml layer unconditionally and report what the
		// write actually did. Pre-checking with GetYamlConfig would read
		// viper's *merged* value - SetDefault values and AutomaticEnv
		// included - so a key with a non-empty default (no-hooks, json,
		// events-journal-retain-days, ...) looked present in config.yaml even
		// in a workspace with no config.yaml at all. That produced a more
		// specific false claim than the message this fix removed, and, with no
		// project config.yaml, failed the command after the database row was
		// already gone.
		//
		// A config.yaml the unset refuses to edit (a flow-style mapping, a
		// block value) is reported as exactly that: any database row is
		// already gone, but the key is still effective from the file, so this
		// still fails. "Any": UnsetSettingResult cannot say whether a row
		// existed, since the storage seam discards the affected-row count.
		location := "database"
		yamlCleared, err := config.UnsetYamlConfig(result.Key)
		// A workspace with no project config.yaml has no YAML layer to clear, so
		// the database write above is the whole unset and this succeeds - that is
		// the case that used to fail the command after the row was already gone.
		// A config.yaml that exists and refused the edit is the opposite: the key
		// is still effective from the file, so that still fails.
		if err != nil && !errors.Is(err, config.ErrNoProjectConfigYaml) {
			return HandleError("%s is still set in config.yaml (any database row was removed): %v", result.Key, err)
		}
		if yamlCleared {
			location = "database, config.yaml"
		}

		if jsonOutput {
			if err := outputJSON(map[string]string{
				"key":      result.Key,
				"location": location,
			}); err != nil {
				return err
			}
		} else {
			fmt.Printf("Unset %s (in %s)\n", result.Key, location)
		}
		printConfigSideEffects(checkConfigUnsetSideEffects(result.Key))
		return nil
	},
}

var configValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate sync-related configuration",
	Long: `Validate sync-related configuration settings.

Checks:
  - federation.sovereignty is valid (T1, T2, T3, T4, or empty)
  - federation.remote is set for Dolt sync
  - Remote URL format is valid (dolthub://, gs://, s3://, az://, file://)
  - routing.mode is valid (auto, maintainer, contributor, explicit)

	Examples:
	  bd config validate
	  bd config validate --json`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-validate")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		repoPath, err := resolvedConfigRepoRoot()
		if err != nil {
			return HandleErrorWithHintRespectJSON(activeWorkspaceNotFoundError(), diagHint())
		}

		doctorCheck := doctor.CheckConfigValues(repoPath)

		syncIssues := validateSyncConfig(repoPath)

		allIssues := []string{}
		if doctorCheck.Detail != "" {
			allIssues = append(allIssues, strings.Split(doctorCheck.Detail, "\n")...)
		}
		allIssues = append(allIssues, syncIssues...)

		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"valid":  len(allIssues) == 0,
				"issues": allIssues,
			})
		}

		if len(allIssues) == 0 {
			fmt.Println("✓ All sync-related configuration is valid")
			return nil
		}

		fmt.Println("Configuration validation found issues:")
		for _, issue := range allIssues {
			if issue != "" {
				fmt.Printf("  • %s\n", issue)
			}
		}
		fmt.Println("\nRun 'bd config set <key> <value>' to fix configuration issues.")
		return SilentExit()
	},
}

// validateSyncConfig performs additional sync-related config validation
// beyond what doctor.CheckConfigValues covers.
func validateSyncConfig(repoPath string) []string {
	var issues []string

	// Load config.yaml from the resolved workspace so shared worktrees validate
	// the same config file they actually run with.
	configPath := filepath.Join(doctor.ResolveBeadsDirForRepo(repoPath), "config.yaml")
	v := viper.New()
	v.SetConfigType("yaml")
	v.SetConfigFile(configPath)

	// Try to read config, but don't error if it doesn't exist
	if err := v.ReadInConfig(); err != nil {
		// Config file doesn't exist or is unreadable - nothing to validate
		return issues
	}

	// Get config from yaml
	federationSov := v.GetString("federation.sovereignty")
	federationRemote := v.GetString("federation.remote")

	// Validate federation.sovereignty
	if federationSov != "" && !config.IsValidSovereignty(federationSov) {
		issues = append(issues, fmt.Sprintf("federation.sovereignty: %q is invalid (valid values: %s, or empty for no restriction)", federationSov, strings.Join(config.ValidSovereigntyTiers(), ", ")))
	}

	// Validate federation.remote is set (required for Dolt sync)
	if federationRemote == "" {
		issues = append(issues, "federation.remote: required for Dolt sync")
	}

	// Strict security validation of remote URL
	if federationRemote != "" {
		if err := remotecache.ValidateRemoteURL(federationRemote); err != nil {
			issues = append(issues, fmt.Sprintf("federation.remote: %s", err))
		}
	}

	// Validate against allowed-remote-patterns if configured
	if federationRemote != "" {
		patterns := v.GetStringSlice("federation.allowed-remote-patterns")
		if len(patterns) > 0 {
			if err := remotecache.ValidateRemoteURLWithPatterns(federationRemote, patterns); err != nil {
				issues = append(issues, fmt.Sprintf("federation.remote: %s", err))
			}
		}
	}

	return issues
}

// isValidRemoteURL validates remote URL formats for sync configuration.
// Uses strict security validation that checks structural correctness,
// rejects control characters, and validates per-scheme requirements.
func isValidRemoteURL(rawURL string) bool {
	return remotecache.ValidateRemoteURL(rawURL) == nil
}

// findBeadsRepoRoot walks up from the given path to find the repo root (containing .beads)
func findBeadsRepoRoot(startPath string) string {
	path := startPath
	bound := ceiling.For(startPath)
	for !bound.Excludes(path) {
		beadsDir := filepath.Join(path, ".beads")
		if info, err := os.Stat(beadsDir); err == nil && info.IsDir() {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}

	if isGitRepo() && git.IsWorktree() {
		if fallbackDir := beads.GetWorktreeFallbackBeadsDir(); fallbackDir != "" {
			return filepath.Dir(fallbackDir)
		}
	}

	return ""
}

// resolvedConfigRepoRoot returns the repository root for the active beads
// workspace. It follows FindBeadsDir semantics, including BEADS_DIR and
// worktree/shared fallback resolution.
func resolvedConfigRepoRoot() (string, error) {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return "", fmt.Errorf("%s", activeWorkspaceNotFoundError())
	}
	return filepath.Dir(beadsDir), nil
}

var configSetManyCmd = &cobra.Command{
	Use:   "set-many <key=value>...",
	Short: "Set multiple configuration values in one operation",
	Long: `Set multiple configuration values at once with a single auto-commit and auto-push.

Each argument must be in key=value format. All values are validated before
any writes occur. This is faster and less noisy than separate 'bd config set'
calls, especially in CI.

Examples:
  bd config set-many ado.state_map.open=New ado.state_map.closed=Closed
  bd config set-many jira.url=https://example.atlassian.net jira.project=PROJ`,
	Args:          cobra.MinimumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(_ *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("config-set-many")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		type kvPair struct {
			key, value string
		}
		pairs := make([]kvPair, 0, len(args))
		for _, arg := range args {
			idx := strings.Index(arg, "=")
			if idx <= 0 {
				return HandleError("invalid argument %q (expected key=value format)", arg)
			}
			pairs = append(pairs, kvPair{key: arg[:idx], value: arg[idx+1:]})
		}

		for _, p := range pairs {
			// The same refusal `bd config set` makes, and it was MISSING here:
			// `bd config set-many issue_prefix=x` re-prefixed the workspace
			// behind the guard the single-key verb enforces. This verb does not
			// go through issueops.WorkspaceConfig (see the write below), so it
			// makes the refusal itself, before any pair is written.
			if msg, rejected := rejectProtectedConfigKey(p.key); rejected {
				fmt.Fprintln(os.Stderr, msg)
				return SilentExit()
			}
			if p.key == "beads.role" {
				validRoles := map[string]bool{"maintainer": true, "contributor": true}
				if !validRoles[p.value] {
					return HandleError("invalid role %q (valid values: maintainer, contributor)", p.value)
				}
			}
			if strings.HasPrefix(p.key, "storage-class.") {
				if err := validateStorageClassConfig(p.key, p.value); err != nil {
					return HandleError("%v", err)
				}
			}
			if p.key == "status.default" {
				// A status.custom in the same batch is the vocabulary the
				// default will be read against, so check against it.
				var batchCustom *string
				for _, other := range pairs {
					if other.key == "status.custom" {
						v := other.value
						batchCustom = &v
					}
				}
				if err := validateStatusDefaultConfig(p.value, batchCustom); err != nil {
					return HandleError("%v", err)
				}
			}
			// The pre-enable check `bd config set` makes: turning versioned history
			// on refuses while any issue that participates in history, or any
			// template, holds a value a version could not record.
			// This verb writes the same setting through a loop of its own, so it
			// makes the check itself, here and before any pair is written: a refusal
			// stores nothing from the batch.
			if err := guardVersionedHistorySwitch(rootCtx, p.key, p.value); err != nil {
				return HandleError("%v", err)
			}
		}

		var yamlPairs, gitPairs, dbPairs []kvPair
		for _, p := range pairs {
			if config.IsYamlOnlyKey(p.key) {
				yamlPairs = append(yamlPairs, p)
			} else if p.key == "beads.role" {
				gitPairs = append(gitPairs, p)
			} else {
				dbPairs = append(dbPairs, p)
			}
		}

		// Every database-bound pair passes the settings plane's write
		// validation before ANY pair is written, on both routes, so the batch
		// refuses what `bd config set` refuses (a malformed types.retained, an
		// unprojectable status.custom) and a refusal leaves nothing half-set.
		for _, p := range dbPairs {
			if _, err := workapi.ValidateSettingWrite(p.key, p.value); err != nil {
				return HandleError("%v", err)
			}
		}

		if !forceGitTracked {
			for _, p := range yamlPairs {
				if err := config.CheckSecretKeyGitSafety(p.key); err != nil {
					return HandleError("%v", err)
				}
			}
		}

		for _, p := range yamlPairs {
			var setErr error
			if config.IsUserGlobalKey(p.key) {
				setErr = config.SetUserYamlConfig(p.key, p.value)
			} else {
				setErr = config.SetYamlConfig(p.key, p.value)
			}
			if setErr != nil {
				return HandleError("setting config %s: %v", p.key, setErr)
			}
		}

		if len(gitPairs) > 0 {
			// set-many is the batch alias for `bd config set`, so it runs on the
			// same role-authority boundary that verb does.
			write, err := newRoleConfigWriter()
			if err != nil {
				return HandleError("setting beads.role in git config: %v", err)
			}
			for _, p := range gitPairs {
				if err := write("beads.role", p.value); err != nil {
					return HandleError("setting %s in git config: %v", p.key, err)
				}
			}
		}

		// SET-MANY IS NOT ON issueops.WorkspaceConfig, and the reason is the
		// property TestProxiedServerConfigSetMany pins: the whole batch is ONE
		// Dolt commit, which is the entire point of the verb ("faster and less
		// noisy than separate calls, especially in CI"). The role writes one
		// setting per call and commits each, so routing this through it would
		// turn a three-key batch into three commits.
		if len(dbPairs) > 0 {
			if usesProxiedServer() {
				keys := make([]string, len(dbPairs))
				values := make([]string, len(dbPairs))
				for i, p := range dbPairs {
					keys[i] = p.key
					values[i] = p.value
				}
				if err := runConfigSetManyProxiedServer(rootCtx, keys, values); err != nil {
					return err
				}
			} else {
				if err := ensureDirectMode("config set-many requires direct database access"); err != nil {
					return HandleError("%v", err)
				}
				for _, p := range dbPairs {
					if err := store.SetConfig(rootCtx, p.key, p.value); err != nil {
						return HandleError("setting config %s: %v", p.key, err)
					}
				}
				commandDidWrite.Store(true)
				// One scoped commit for the whole batch, not one per key.
				if err := commitConfigWrite(rootCtx, store, "config set-many"); err != nil {
					return HandleError("%v", err)
				}
			}
		}

		if jsonOutput {
			results := make([]map[string]string, 0, len(pairs))
			for _, p := range pairs {
				location := "database"
				if config.IsUserGlobalKey(p.key) {
					location = config.UserConfigYamlDisplayPath()
				} else if config.IsYamlOnlyKey(p.key) {
					location = "config.yaml"
				} else if p.key == "beads.role" {
					location = "git config"
				}
				results = append(results, map[string]string{
					"key":      p.key,
					"value":    p.value,
					"location": location,
				})
			}
			if err := outputJSON(results); err != nil {
				return err
			}
		} else {
			for _, p := range pairs {
				location := ""
				if config.IsUserGlobalKey(p.key) {
					location = fmt.Sprintf(" (in %s)", config.UserConfigYamlDisplayPath())
				} else if config.IsYamlOnlyKey(p.key) {
					location = " (in config.yaml)"
				} else if p.key == "beads.role" {
					location = " (in git config)"
				}
				fmt.Printf("Set %s = %s%s\n", p.key, p.value, location)
			}
		}
		return nil
	},
}

// recognizedConfigPrefixes lists valid top-level config namespaces.
// Keys under custom.* are always accepted (user-extensible).
//
// Tracker namespaces (jira., linear., github., ado., ...) are NOT listed here:
// they are derived from the tracker registry at runtime via
// allRecognizedConfigPrefixes, so the recognizer cannot drift out of sync when
// a new tracker is added (GH#4427).
var recognizedConfigPrefixes = []string{
	"export.", "import.", "dolt.", "custom.",
	"status.", "types.", "doctor.suppress.", "routing.", "sync.", "git.",
	"directory.", "repos.", "external_projects.", "validation.",
	"lint.", "hierarchy.", "ai.", "backup.", "federation.", "metrics.",
	"agent.", "claim.", "storage-class.", "versioned-history.",
}

// validateStorageClassConfig validates a storage-class.<type> per-type
// default at config-set time (Protocol v0.1 C-OQ1: values are validated when
// set, not discovered broken at create time). The key suffix must name an
// issue type and the value must be a storage class.
func validateStorageClassConfig(key, value string) error {
	suffix := strings.TrimPrefix(key, "storage-class.")
	if suffix == "" || strings.Contains(suffix, ".") {
		return fmt.Errorf("invalid key %q: expected storage-class.<issue-type> (e.g. storage-class.event)", key)
	}
	// The key suffix must be a canonical, known issue type: create-time lookup
	// keys on the Normalize()d type (resolveStorageClass), so an alias like
	// storage-class.feat or a typo like storage-class.taks would pass set-time
	// validation and then silently never match — the C-OQ1 failure mode this
	// validator exists to prevent.
	issueType := types.IssueType(suffix)
	if canonical := issueType.Normalize(); canonical != issueType {
		return fmt.Errorf("invalid key %q: %q is an alias of %q, and create-time lookup uses the canonical type; set storage-class.%s instead", key, suffix, canonical, canonical)
	}
	customTypes, err := resolveWorkspaceCustomTypes(rootCtx)
	if err != nil {
		return err
	}
	if !issueType.IsValidWithCustom(customTypes) {
		return fmt.Errorf("invalid key %q: unknown issue type %q (use a built-in type, or add it to types.custom first)", key, suffix)
	}
	if _, err := types.ParseStorageClass(value); err != nil {
		return err
	}
	return nil
}

// validateStatusDefaultConfig refuses a status.default that no create could
// use: a value that is not a built-in status or a status.custom status. The
// create role checks again, because status.custom can change after the set;
// this check catches a typo such as "Draft" where it is made. An empty value
// unsets the default. If customOverride is not nil, it is a status.custom
// value set in the same batch and replaces the stored one.
func validateStatusDefaultConfig(value string, customOverride *string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	var customStatuses []string
	if customOverride != nil {
		parsed, err := types.ParseCustomStatusConfig(*customOverride)
		if err != nil {
			return fmt.Errorf("invalid status.custom: %w", err)
		}
		customStatuses = types.CustomStatusNames(parsed)
	} else {
		var err error
		if customStatuses, err = resolveWorkspaceCustomStatuses(rootCtx); err != nil {
			return err
		}
	}
	if !types.Status(value).IsValidWithCustom(customStatuses) {
		return fmt.Errorf("invalid status.default %q (built-in: open, in_progress, blocked, deferred, closed, pinned, hooked; or a status configured via 'bd config set status.custom')", value)
	}
	return nil
}

// resolveWorkspaceCustomStatuses returns the workspace's custom status names
// in either storage mode, from the store only, as single-issue create reads
// them.
func resolveWorkspaceCustomStatuses(ctx context.Context) ([]string, error) {
	if usesProxiedServer() {
		uw, err := openProxiedListUOW(ctx)
		if err != nil {
			return nil, err
		}
		defer uw.Close(ctx)
		detailed, err := uw.ConfigUseCase().GetCustomStatuses(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading custom statuses: %w", err)
		}
		return types.CustomStatusNames(detailed), nil
	}
	if store == nil {
		return nil, nil
	}
	customStatuses, err := store.GetCustomStatuses(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading custom statuses: %w", err)
	}
	return customStatuses, nil
}

// allRecognizedConfigPrefixes returns the static namespaces plus the prefix of
// every registered tracker ("ado.", "jira.", ...). Deriving tracker prefixes
// from the registry keeps config-key recognition in sync with the set of
// trackers compiled into bd instead of a hand-maintained allowlist (GH#4427).
func allRecognizedConfigPrefixes() []string {
	names := tracker.List()
	prefixes := make([]string, 0, len(recognizedConfigPrefixes)+len(names))
	prefixes = append(prefixes, recognizedConfigPrefixes...)
	for _, name := range names {
		prefixes = append(prefixes, name+".")
	}
	return prefixes
}

// recognizedConfigKeys lists valid non-namespaced config keys.
var recognizedConfigKeys = map[string]bool{
	"json": true, "db": true, "actor": true,
	"identity": true, "no-push": true, "no-git-ops": true,
	"node_id":                    true, // replica identity for the lease guard (read from yaml/env, never the DB)
	"create.require-description": true, "beads.role": true,
	"auto_compact_enabled": true, "schema_version": true,
	"output.title-length": true,
	"prime.max-memories":  true, "prime.max-memory-chars": true,
	"prime.disabled": true,
	// Per-repository opt-outs for git hook and .gitignore management (yaml-only).
	config.HooksManageKey: true, config.GitignoreManageKey: true,
	// Opt-in ceiling on the persistent-memory corpus, enforced by `bd
	// remember` (0 = off). Yaml-only for the same reason the prime caps are:
	// it is read through viper, so a DB-backed write would never be seen.
	"memories.budget-chars": true,
	// The events-journal family. All four are startup settings that land in
	// config.yaml (config.YamlOnlyKeys), and every one of them is documented as
	// a `bd config set` invocation — including the auto-prune opt-out, where an
	// unrecognized-key warning next to a command that DID take effect reads as
	// "that did not work" on the one setting whose whole purpose is to stop bd
	// deleting records.
	"events-journal": true, "events-journal-auto-prune": true,
	"events-journal-retain-days": true, "events-journal-retain-rows": true,
}

func isRecognizedConfigKey(key string) bool {
	if recognizedConfigKeys[key] {
		return true
	}
	for _, prefix := range allRecognizedConfigPrefixes() {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// rejectProtectedConfigKey rejects keys that are owned by a dedicated
// lifecycle command (init/rename) rather than 'bd config set'. The canonical
// example is issue_prefix: 'bd create' reads YAML "issue-prefix"
// then DB "issue_prefix", while 'bd config set' would land in DB
// "issue-prefix" — a third key no reader consults. Accepting either the
// dash or underscore form silently produces a write that looks like it
// succeeded but is never visible to 'bd create'. Reject both and point the
// user at the right command.
//
// no-db is refused for a different reason: the JSONL-only mode it selected
// is gone, so any value would be a setting nothing reads (GH#7387). 'bd config
// unset no-db' still clears an old entry.
func rejectProtectedConfigKey(key string) (string, bool) {
	switch key {
	case "issue_prefix", "issue-prefix":
		return "Error: issue_prefix cannot be set via 'bd config set'.\n" +
			"  - New project:       bd init --prefix <prefix>\n" +
			"  - Fresh clone:       bd bootstrap\n" +
			"  - Rename existing:   bd rename-prefix <new-prefix>\n" +
			"  - New IDs only:      bd rename-prefix <new-prefix> --mint-only", true
	case "no-db":
		return "Error: no-db is obsolete and cannot be set.\n" +
			"  bd keeps issues in its Dolt database; .beads/issues.jsonl is only an export of them.\n" +
			"  - Remove an old entry:   bd config unset no-db", true
	}
	return "", false
}

// suggestConfigKey tries to find a close match for a mistyped key by checking
// if the key's prefix is a known prefix with a typo. Returns empty string if
// no suggestion can be made.
func suggestConfigKey(key string) string {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) < 2 {
		return ""
	}
	prefix := parts[0] + "."

	bestMatch := ""
	bestDist := 3 // max edit distance to suggest
	for _, known := range allRecognizedConfigPrefixes() {
		knownPrefix := strings.TrimSuffix(known, ".")
		d := levenshteinDistance(parts[0], knownPrefix)
		if d > 0 && d < bestDist {
			bestDist = d
			bestMatch = known + parts[1]
		}
	}
	_ = prefix
	return bestMatch
}

func levenshteinDistance(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(curr[j-1]+1, min(prev[j]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func init() {
	configSetCmd.Flags().BoolVar(&forceGitTracked, "force-git-tracked", false, "Allow writing secret keys to git-tracked config files (use with caution)")
	configSetManyCmd.Flags().BoolVar(&forceGitTracked, "force-git-tracked", false, "Allow writing secret keys to git-tracked config files (use with caution)")

	configCmd.AddCommand(configSetCmd)
	configCmd.AddCommand(configSetManyCmd)
	configCmd.AddCommand(configGetCmd)
	configCmd.AddCommand(configListCmd)
	configCmd.AddCommand(configUnsetCmd)
	configCmd.AddCommand(configValidateCmd)
	rootCmd.AddCommand(configCmd)
}
