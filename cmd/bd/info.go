package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

var infoCmd = &cobra.Command{
	Use:     "info",
	GroupID: "setup",
	Short:   "Show database information",
	Long: `Display information about the current database.

This command helps debug issues where bd is using an unexpected database. It shows:
  - The absolute path to the database file
  - Database statistics (issue count)
  - Schema information (with --schema flag)
  - What's new in recent versions (with --whats-new flag)

Examples:
  bd info
  bd info --json
  bd info --schema --json
  bd info --whats-new
  bd info --whats-new --json
  bd info --thanks`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("info")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		schemaFlag, _ := cmd.Flags().GetBool("schema")
		whatsNewFlag, _ := cmd.Flags().GetBool("whats-new")
		thanksFlag, _ := cmd.Flags().GetBool("thanks")

		if thanksFlag {
			printThanksPage()
			return nil
		}

		if whatsNewFlag {
			return showWhatsNew()
		}

		if usesProxiedServer() {
			return runInfoProxiedServer(rootCtx, schemaFlag)
		}

		absDBPath := absoluteDBPath()

		info := map[string]interface{}{
			"database_path": absDBPath,
			"mode":          "direct",
		}

		suppressHookWarning := false

		if store != nil {
			ctx := rootCtx

			issues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
			if err == nil {
				info["issue_count"] = len(issues)
			}

			// THE SAME FILTER THE SETTINGS ROLE USES. `bd info --json` serves
			// this map whole, and the beads MCP server's get_schema_info tool
			// runs `bd info --schema --json` and returns the parsed dict —
			// config included — so every memory key AND VALUE landed in the
			// transcript of any agent that asked a SCHEMA question. `bd info`
			// is also the diagnostic people paste into bug reports.
			//
			// Unlike `bd config show`, which an operator asks for by name to
			// see provenance, nothing here says "show me my memories".
			configMap, err := store.GetAllConfig(ctx)
			if err == nil {
				if filtered := workapi.FilterSettingsEnumeration(configMap); len(filtered) > 0 {
					info["config"] = displayConfigMap(filtered)
				}
				// GH#6027: honor the same doctor.suppress.git-hooks bd doctor does.
				suppressHookWarning = doctor.SuppressedChecksFromConfig(configMap)[doctor.CheckNameToSlug("Git Hooks")]
			}

			if schemaFlag {
				schemaVersion, err := store.GetLocalMetadata(ctx, "bd_version")
				if err != nil {
					schemaVersion = "unknown"
				}
				prefix, _ := store.GetConfig(ctx, "issue_prefix") // Best effort: empty prefix is valid
				info["schema"] = buildInfoSchema(schemaVersion, prefix, issues)
			}
		}

		return renderInfo(info, schemaFlag, absDBPath, suppressHookWarning)
	},
}

func absoluteDBPath() string {
	absDBPath, err := filepath.Abs(dbPath)
	if err != nil {
		return dbPath
	}
	return absDBPath
}

func buildInfoSchema(schemaVersion, prefix string, issues []*types.Issue) map[string]interface{} {
	tables := []string{"issues", "dependencies", "labels", "config", "metadata"}

	configMap := make(map[string]string)
	if prefix != "" {
		configMap["issue_prefix"] = prefix
	}

	sampleIDs := []string{}
	detectedPrefix := ""
	if len(issues) > 0 {
		maxSamples := 3
		if len(issues) < maxSamples {
			maxSamples = len(issues)
		}
		for i := 0; i < maxSamples; i++ {
			sampleIDs = append(sampleIDs, issues[i].ID)
		}
		detectedPrefix = extractPrefix(issues[0].ID)
	}

	return map[string]interface{}{
		"tables":           tables,
		"schema_version":   schemaVersion,
		"config":           configMap,
		"sample_issue_ids": sampleIDs,
		"detected_prefix":  detectedPrefix,
	}
}

func renderInfo(info map[string]interface{}, schemaFlag bool, absDBPath string, suppressHookWarning bool) error {
	if jsonOutput {
		return outputJSON(info)
	}

	mode, _ := info["mode"].(string)

	fmt.Println("\nBeads Database Information")
	fmt.Println("===========================")
	fmt.Printf("Database: %s\n", absDBPath)
	fmt.Printf("Mode: %s\n", mode)

	if count, ok := info["issue_count"].(int); ok {
		fmt.Printf("\nIssue Count: %d\n", count)
	}

	if schemaFlag {
		if schemaInfo, ok := info["schema"].(map[string]interface{}); ok {
			fmt.Println("\nSchema Information:")
			fmt.Printf("  Tables: %v\n", schemaInfo["tables"])
			if version, ok := schemaInfo["schema_version"].(string); ok {
				fmt.Printf("  Schema Version: %s\n", version)
			}
			if prefix, ok := schemaInfo["detected_prefix"].(string); ok && prefix != "" {
				fmt.Printf("  Detected Prefix: %s\n", prefix)
			}
			if samples, ok := schemaInfo["sample_issue_ids"].([]string); ok && len(samples) > 0 {
				fmt.Printf("  Sample Issues: %v\n", samples)
			}
		}
	}

	// hooks.manage: false hides the warning as doctor.suppress.git-hooks does:
	// it would only ask for an install bd will not do.
	if !suppressHookWarning && config.HooksManaged("") {
		hookStatuses := CheckGitHooks()
		if warning := FormatHookWarnings(hookStatuses); warning != "" {
			fmt.Printf("\n%s\n", warning)
		}
	}

	fmt.Println()
	return nil
}

// extractPrefix extracts the prefix from an issue ID (e.g., "bd-123" -> "bd")
// Uses the last hyphen before a numeric suffix, so "beads-vscode-1" -> "beads-vscode"
func extractPrefix(issueID string) string {
	// Try last hyphen first (handles multi-part prefixes like "beads-vscode-1")
	lastIdx := strings.LastIndex(issueID, "-")
	if lastIdx <= 0 {
		return ""
	}

	suffix := issueID[lastIdx+1:]
	// Check if suffix is numeric
	if len(suffix) > 0 {
		numPart := suffix
		if dotIdx := strings.Index(suffix, "."); dotIdx > 0 {
			numPart = suffix[:dotIdx]
		}
		var num int
		if _, err := fmt.Sscanf(numPart, "%d", &num); err == nil {
			return issueID[:lastIdx]
		}
	}

	// Suffix is not numeric, fall back to first hyphen
	firstIdx := strings.Index(issueID, "-")
	if firstIdx <= 0 {
		return ""
	}
	return issueID[:firstIdx]
}

// VersionChange represents agent-relevant changes for a specific version
type VersionChange struct {
	Version string   `json:"version"`
	Date    string   `json:"date"`
	Changes []string `json:"changes"`
}

// versionChanges contains agent-actionable changes for recent versions
var versionChanges = []VersionChange{
	{
		Version: "1.5.1",
		Date:    "2026-12-30",
		Changes: []string{
			"STABLE: 1.5.1, a patch release on 1.5.0 with one fix, the root-password race (#9063). Same code as 1.5.0 plus that fix; only proxied-server workspaces are affected, and no command, flag or help text changed. No schema migration (schema v75, ignored schema v32), so upgrading from 1.5.0 is a binary swap; from 1.4.x the 1.5.0 entry below applies. npm (@beads/bd), PyPI (beads-mcp) and the install scripts serve 1.5.1; Homebrew's beads formula follows once homebrew-core updates it.",
			"FIX: a proxied-server root that bd opens under two HOMEs at once keeps its root password. bd processes with different HOMEs re-bind root_password in turn, and two re-binds at once could write an empty password, after which every command failed with 'the server refuses root both with the password stored in root_password and with an empty one'. bd now re-binds or sets aside the file only under a lock beside it (root_password.lock). This affects proxied-server workspaces that bd 1.4.1 or newer created, or that 'bd dolt secure-root' secured; older passwordless roots are not affected.",
			"UPGRADE: every bd, and every program built with the beads library, that opens a shared store must be on 1.5.1: bd 1.4.1 through 1.5.0, and programs built with those beads versions (Gas City 1.6.0 builds in beads 1.5.0 and opens stores in process), do not take the new lock and can still replace the password while a 1.5.1 bd is using the store. Until every participant is on 1.5.1, give them all the same key: copy one participant's root-binding.key to every place that holds a key, as a copy owned by the same user (not a symlink) with mode 0600, in a directory of mode 0700; bd refuses a symlinked key and replaces a key with a looser mode by a new one, which undoes the workaround. The key is $HOME/.beads/private/root-binding.key, unless ~/.beads cannot be used (HOME unset or relative, ~/.beads not a directory you can write, or missing while HOME cannot be written) or is inside a git work tree; then it is <dir>/bd-<uid>/private/root-binding.key, where <dir> is XDG_RUNTIME_DIR if it is an absolute directory you own that no one else can write, else an absolute TMPDIR, else /tmp, shared by every such HOME of that user with the same XDG_RUNTIME_DIR and TMPDIR.",
			"UPGRADE: a workspace that is already locked out needs a manual recovery: with every client stopped (for Gas City, gc stop), run 'bd dolt stop', move .beads/dolt/.doltcfg/privileges.db aside, then run 'bd dolt secure-root' and one bd command, both under the same HOME. Without 'bd dolt secure-root', a first command under a HOME whose key does not bind root_password restarts the server with a root account that has no password, open to every local user until a bd whose key binds the file runs, or indefinitely if that HOME is gone ('bd dolt secure-root' closes it then too). Moving privileges.db aside also removes any other SQL users and grants on that server. Restart the clients only once every participant is on 1.5.1 or they all share one key; otherwise an old participant can lock the store out again.",
			"KNOWN: two HOMEs that open a brand-new workspace at the same time, before its server first starts, can still replace each other's password and lock it out the same way. Behavior there is unchanged from 1.5.0, and the window is only the first start: run the first bd command (or 'bd init') under one HOME before other HOMEs use the workspace, or share the key.",
		},
	},
	{
		Version: "1.5.0",
		Date:    "2026-12-30",
		Changes: []string{
			"STABLE: first stable 1.5.0 release, the first minor release since 1.4. Same code as 1.5.0-rc.3; only the version stamp, release notes and docs' version references changed. From any 1.5.0 release candidate it is a binary swap (no migration since rc.1). From 1.4.x it is a one-way upgrade: schema v74 -> v75 (ignored 31 -> 32) only with consent, and the 1.5.0-rc.3, rc.2 and rc.1 entries below all apply (rc.2 and rc.3 amend rc.1): read '### Upgrading from 1.4.x' under [1.5.0] in CHANGELOG.md first. npm (@beads/bd), PyPI (beads-mcp) and the install scripts serve 1.5.0; Homebrew's beads formula follows once homebrew-core updates it.",
			"UPGRADE: back up with your current bd, then consent once per database with 'bd migrate schema' (bare 'bd migrate' does not consent; on a proxied-server workspace stop the clients; if the database has a Dolt remote, run 'bd list' first and follow any stop it prints instead of forcing; then run 'bd migrate schema --force'). A database with a Dolt remote is migrated on ONE clone, the designated migrator, which then runs 'bd dolt push'; every other clone takes the migrated database with 'bd dolt pull' and does not migrate: with its 1.4.x bd before installing 1.5, or with 1.5 when it has no unpushed commits or uncommitted changes; a clone with work of its own pulls with the release it was upgraded from. Upgrade every client of a shared store together (bd 1.4.x refuses a v75 database); Dolt 2.6.0 or newer stays required outside embedded mode; an orchestrator sets BD_NO_PERSONAL_REMOTES=1 for the bd it starts; Gas City: upgrade to gc 1.6.0 first, then run the bd command it names for each scope.",
			"KNOWN: the 1.5.0-rc.3, rc.2 and rc.1 known issues still apply as amended there. Still open: #8983 ('bd dolt pull' on a shared server can exit 1 after it adopted a remote's migration when another client writes during the pull; the adoption succeeded and nothing is lost: run 'bd dolt commit', then 'bd dolt pull' again) and #8995 (with dolt.auto-push=true, 'BD_DOLT_LOCAL_ONLY=false bd dolt pull' also pushes in that run: leave dolt.auto-push off on a local-only clone, or push deliberately).",
		},
	},
	{
		Version: "1.5.0-rc.3",
		Date:    "2026-12-29",
		Changes: []string{
			"RC: third candidate for 1.5.0: rc.2 plus seven fixes, each merged on main first and cherry-picked onto release/1.5.0. No new migration: upgrading from 1.5.0-rc.2 is a binary swap; from 1.4.x the consented migration and every 1.5.0-rc.1 and rc.2 entry still apply, as amended here. No command, flag or help text changed since rc.2, so a bd inventory generated from 1.5.0-rc.2 still matches. Published as a GitHub prerelease only: Homebrew, npm, PyPI and the install scripts stay on 1.4.2.",
			"UPGRADE: every bd command except a long-running server keeps GOMAXPROCS at most 4 for its whole run, watch, follow and stream modes included; bd serve and the database proxy bd spawns (db-proxy-child) keep the runtime default. An explicit GOMAXPROCS that Go honors still wins, and the bound is not passed to the Dolt sql-server or database proxy bd spawns.",
			"UPGRADE: the remote-migrate stops name the pull that adopts or syncs instead of bd bootstrap: a clone with unpushed commits or uncommitted changes is told to run 'bd dolt pull' with the bd release it was upgraded from, which merges the migrated database with its own work (on the server host in proxied-server mode; with BD_DOLT_LOCAL_ONLY=false under dolt.local-only), and under dolt.local-only the stop for a clone behind its remote names 'BD_DOLT_LOCAL_ONLY=false bd dolt pull' (#8982, #8995). The adopt options in those stops' --json blocks now carry an empty commands list, because bd cannot name the older release: a tool that runs an option's commands must handle an empty list. In embedded mode, a pull refusal that skipped fetching a federation-peer origin names 'bd federation status --peer origin' with the release the database was last used with, then 'bd dolt pull'.",
			"CHANGE: 'bd auth status --json' reports active as saved_login, with a saved_login object, when a login that 'bd remote login' saved for the server's URL is what bd sends, and a saved login that every request would fail on is an error (exit 1) (#9004). bd prints the sync remote, Dolt and federation remotes, the git origin and upstream, and multi-repo remote URLs without their credentials everywhere it shows them, --json included; the stored URL is unchanged. When it records a URL that may contain credentials as sync.remote in a git-tracked .beads/config.yaml, it says so on stderr and suggests the environment or a git credential helper.",
			"FIX: a short command no longer starts a thread per CPU; the remote-migrate stops and their --json options no longer send a clone that has a database to bd bootstrap (#8982, #8995); a claim handed to another worker gets the missing lease, so bd reclaim can take it back (#8996); bd auth status reports the saved login it sends (#9004); bd remote logout leaves the URL signed out with a clear error, and a repeated logout succeeds (#9005).",
			"KNOWN: the 1.5.0-rc.2 known issues still apply, except #8982 (fixed: the stop names the pull with the release the clone was upgraded from). Still open: #8983 ('bd dolt pull' on a shared server can exit 1 after it adopted a remote's migration when another client writes during the pull; the adoption succeeded and nothing is lost: run 'bd dolt commit', then 'bd dolt pull' again). Newly listed: #8995 (with dolt.auto-push=true, 'BD_DOLT_LOCAL_ONLY=false bd dolt pull' also pushes in that run: leave dolt.auto-push off on a local-only clone, or push deliberately).",
		},
	},
	{
		Version: "1.5.0-rc.2",
		Date:    "2026-12-28",
		Changes: []string{
			"RC: second candidate for 1.5.0: rc.1 plus four fixes and named remotes, each merged on main first and cherry-picked onto release/1.5.0. No new migration: upgrading from 1.5.0-rc.1 is a binary swap; from 1.4.x the consented migration and every 1.5.0-rc.1 entry still apply, as amended here. Published as a GitHub prerelease only: Homebrew, npm, PyPI and the install scripts stay on 1.4.2.",
			"UPGRADE: a clone that already runs 1.5 now adopts a remote that another clone migrated with 'bd dolt pull' (#8974): in embedded and server mode the pull fetches before the remote-migrate gate and fast-forwards a clone with no unpushed commits or uncommitted changes, migrating nothing itself, so no consent is needed; on a shared server that promotes the schema for every client of the server, so upgrade them first. Under dolt.local-only run 'BD_DOLT_LOCAL_ONLY=false bd dolt pull'; for the global database, 'bd dolt pull --global'. Pulling with 1.4.x before installing 1.5 still works, and a clone with unpushed commits or uncommitted changes still needs it. Proxied-server workspaces still adopt only on their server host. bd's refusals and notices now name 'bd migrate schema --force' for the designated migrator and 'bd dolt pull' to adopt (#8975). After upgrading, stop the db-proxy-child processes an earlier 'bd serve' left running on server-mode workspaces, which this release does not stop: only a process whose --root is a server-mode workspace's .beads/dolt (or the shared server's dolt dir), that runs with --idle-timeout -1ns and has no --owner-pid; a proxied-server workspace's proxy is not one of them, and a proxy an rc.2 'bd serve' started never matches (stopping one that a still-running older serve uses only costs that serve a reconnect); see the #8985 CHANGELOG entry.",
			"UPGRADE: an orchestrator that runs bd for its own workspaces should set BD_NO_PERSONAL_REMOTES=1 for every bd it starts: otherwise BD_REMOTE or a directory's 'bd connect NAME' can send a command to a user's personal service (inside a workspace too, unless BEADS_DIR, BEADS_DB or BD_DB names it), the user's default remote stands in outside a workspace, and a login saved with 'bd remote login' for a 'bd connect URL' directory is sent to that service. A project .beads/.env cannot set BD_REMOTE, BD_NO_PERSONAL_REMOTES or any BD_TOKEN_* variable (a BD_TOKEN_* there is ignored with a warning). 'bd remote login' keeps a bearer in the OS keychain when the save and a read back finish within 3 seconds, and otherwise in an unencrypted owner-only file under ~/.config/bd/secrets; --token-env or --provider keeps it out of both. gc main and release/v1.6.0 need a bd inventory generated from 1.5.0-rc.2 (new: bd remote, bd disconnect, the global -R/--remote). New Go dependencies (go-keyring, wincred on Windows, godbus/dbus v5.2.4 on Linux) change default.nix's vendorHash, and release archives ship THIRD_PARTY_LICENSES.",
			"NEW: named remotes: 'bd remote add|list|show|remove|default|login|logout|whoami|status|providers' keep personal HTTP and BDP services under a name, with their own logins, in the user config.yaml; select one with -R NAME, BD_REMOTE or 'bd connect NAME' (per directory), read with 'bd show //NAME/ID', and write with 'bd update|close|delete //NAME/ID'. 'bd disconnect' disconnects a directory; 'bd call' and 'bd bdp call' take --named-arguments; 'bd connect --json' and 'bd context --json' report protocol_preference.",
			"CHANGE: 'bd connect' with --protocol auto (the default) tries BDP discovery only when v0 answers 404, 405, 406 or 415, no longer after an authentication failure or a server error: connect a BDP-only service with --protocol bdp. Over 'bd connect', a metadata-filtered claim ('bd ready --claim' with --metadata-field or --has-metadata-key, or a Go claim with a metadata filter) no longer sends the server's claim-next request: bd lists the ready front, re-checks each row, claims a matching row by id and releases it if its metadata changed, so a row can change between the listing and the claim, and under contention the claim fails with 'lost N races for ready work on bd serve at <url>; re-run to take the next one' instead of reporting an empty queue (#8991). A metadata-filtered count against a server that ignores the filter fails as unsupported instead of reporting a wrong number.",
			"FIX: 'bd dolt pull' adopts a migrated remote (#8974); migrate remedies name the forced verb every topology accepts (#8975); 'bd serve' on a server-mode workspace no longer leaves its db-proxy-child running after it exits (#8985); the http backend re-applies --metadata-field and --has-metadata-key filters that a server ignored, in listings, ready reads, counts and claims (#8991).",
			"KNOWN: the 1.5.0-rc.1 known issues still apply, except #8974 and #8975 (fixed above). Still open: #8982 (a clone with unpushed commits or uncommitted changes cannot adopt a migrated remote with 1.5 alone: its 'bd dolt pull' stops, and the 'bd bootstrap' the stop names fails on a shared server with Error 1007; pull once with 1.4.x, then use 1.5). New: #8983 ('bd dolt pull' can exit 1 right after it adopted when another client writes during the pull; the clone did adopt and nothing was lost: run 'bd dolt commit', then 'bd dolt pull' again). Proxied-server workspaces still adopt a migrated remote only on their server host.",
		},
	},
	{
		Version: "1.5.0-rc.1",
		Date:    "2026-12-27",
		Changes: []string{
			"RC: first candidate for 1.5.0, the first minor release since 1.4: main as of 2026-12-27 (release/1.5.0, cut at eaf5b2b835), which carries every 1.4.1 and 1.4.2 change. Coming from 1.4.x it is a one-way upgrade: schema v74 -> v75 (ignored 31 -> 32) only with explicit consent, plus some documented behavior changes; read '### Upgrade notes' under [1.5.0-rc.1] in CHANGELOG.md before installing. From 1.4.0 or 1.4.1 the 1.4.2 and 1.4.1 entries below also apply; from 1.3.x or older start with 1.4.0. The Dolt server floor (2.6.0), the embedded Dolt engine and the Go 1.27.5 build are unchanged. Published as a GitHub prerelease only: Homebrew, npm, PyPI and the install scripts stay on 1.4.2.",
			"UPGRADE: every 1.4.x database has migration 0075 pending, then the clone-local 0032. They change no table; together they recompute every is_blocked flag that migration 0059 left wrong on older Dolt engines (#7037), and bd refuses the database until you consent (in embedded mode, reads too). Back up first, then consent once per database with 'bd migrate schema'; bare 'bd migrate' does not consent. A database with a Dolt remote is migrated on ONE clone: run 'bd migrate schema' there first and follow any adopt, pull-first or forked-schema stop it prints; where the remote-migrate gate names --force (as on a shared server), run 'bd migrate schema --force'; then 'bd dolt push'. Every other clone runs 'bd dolt pull' with its 1.4.x bd (such as 1.4.2) after that push and then installs 1.5: nothing is pending there, so it needs no consent. Proxied-server (Gas City's default): stop the clients, run 'bd list' and follow any stop it prints, then 'bd migrate schema --force' (the bare verb is refused), then restart the clients; push and pull run on the server host, because the proxied workspace refuses them and no bd command adopts a migrated remote there. Team and gateway servers are migrated by their operator ('bts migrate'); a 'bd connect' workspace consents on the 'bd serve' host, and a 1.5 'bd serve' does not start with 0075 pending.",
			"UPGRADE: upgrade every bd that shares a database together and restart long-running 'bd serve': after the migration bd 1.4.x refuses the database ('schema version mismatch: database is at v75, binary knows up to v74'); BD_IGNORE_SCHEMA_SKEW=1 bridges a 1.4.x bd until it is upgraded, which is safe here because 0075 changes no schema. The recompute writes no mutation journal rows, so journal consumers must refresh their readiness snapshot. A clone already on 1.5 cannot 'bd dolt pull' while 0075 is pending: pull with 1.4.x, and never consent on a clone whose last fetch predates the migrator's push. Gas City: move a city to bd 1.5 only with a Gas City release that supports it (planned as gc 1.6.0); upgrade gc first, then run the bd command it names for each scope.",
			"SECURITY: BEADS_HTTP_TOKEN_COMMAND refuses a DPoP-bound token, and a project .beads/.env can no longer set BEADS_CREDENTIAL_* variables or BEADS_*/BD_* keys ending in _SECRET (BD_LINEAR_OAUTH_CLIENT_SECRET stays admitted): set them in the shell or the user config. With BEADS_DOLT_SECURE_FILE_PRIV=keep, a config's own secure_file_priv is judged where the server would write: a value with a '..' element is refused, symlinks (and Windows 8.3 names and junctions) are resolved, existing directories are compared by identity, and a value that holds, or is a leading part of the text of, the home directory, ~/.beads, bd's own directories or the workspace is refused. The one-time notice for a passwordless proxied-server root is recorded with a MAC bound to that root.",
			"NEW: credentials-file sections for 'bd connect' servers can set method = client_credentials (bd mints OAuth 2.0 access tokens with the client credentials grant and shares them across processes in a 0600 cache under auth/cc/ beside the credentials file; token_cache = process opts out) or method = helper (bd runs a bd-credential-<name> helper speaking beads.credential/v1). 'bd auth status [--check]', 'bd auth token', 'bd auth login' and 'bd auth logout' show, print, prove and forget the credential bd sends; 'bd auth token' prints the resolved token for scripts, and status, login and logout never print a token or a secret. bd 1.4.x reads only a section's password and otherwise sends no credential, so move every bd and tool that reads the file to 1.5 before adding a method section. A refused credential's error names the rung of the credential ladder it came from and the server's challenge.",
			"NEW: EXPERIMENTAL BDP (Beads Protocol 0.2.3): 'bd serve --protocol bdp|both', 'bd connect --protocol bdp', 'bd bdp ...', 'bd call', 'bd pull' and 'bd reflect'. Also 'bd show --head [--json]' (a short view of a long issue), '--ttl <duration>' on 'bd update --claim', 'bd ready --claim' and 'bd heartbeat' (refused over 'bd connect'), 'bd reclaim --dry-run', the hooks.manage and gitignore.manage opt-outs, 'bd list --include-all-types', 'bd dolt drop-database <name>', 'bd rename-prefix <new> --mint-only' and 'bd doctor --check=export'.",
			"CHANGE: 'bd init' asks before adopting the Dolt history of a remote it derived from git origin, and exits 1 when it cannot ask: pass --yes to adopt, or --no-adopt (or BD_NO_REMOTE_ADOPT=1) for a fresh database (#6099). bd now refuses formulas that set a step's on_complete, which it never ran: run 'bd mol bond' once per item instead (#3782). 'bd update <id> --claim' refuses an issue with a live local blocker (--force overrides; against an older 'bd serve', --claim --force fails before sending). 'bd ready' hides the children of a parent deferred without a date ('bd ready --include-deferred', or undefer the parent). 'bd defer' and 'bd undefer' exit 1 when any id fails, including undefer of an issue that is not deferred. A failed one-id 'bd update' prints one line. A bare 'bd remember <text>' shaped like a key reads that key (store such text with --key). A dashed date in an unsupported form is an error; YYYY-MM-DD HH:MM is accepted. 'bd config set no-db' is refused, and no-db: true only warns: remove it.",
			"CHANGE: proxied-server: bare 'bd migrate schema' exits 1 (proxy.migrate.unsupported; stop the clients and use --force), and --database or a name-form --db that selects another project's database fails with PROJECT IDENTITY MISMATCH (BEADS_SKIP_IDENTITY_CHECK=1 does it on purpose). An embedded workspace without metadata.json opens its only database, and refuses when it holds several (restore metadata.json). 'bd config unset' refuses an edit wider than the key; 'bd repo add' stores a relative path as absolute in the tracked config.yaml (add shared entries as ~/ paths) and 'bd repo remove' refuses an empty or unconfigured path before deleting anything; an empty --label-pattern, --label-regex or 'bd migrate issues --label' is refused (drop the flag); 'bd init' refuses a BEADS_DIR that names an initialized project root; 'bd linear sync' with the help's type-keyed state map stops until linear.outbound_state_map.open and .closed are set. Run 'bd hooks install' once per repository (a timed-out gate hook with a chained <hook>.old now refuses, and chained gates run without bd on PATH). On macOS the user config moves to ~/.config: run 'bd doctor' to list the settings to move. An event's old_value holds only the changed fields' pre-image, and 'bd recompute-blocked' leaves a flag that a wisp this clone lacks set (rows_abstained).",
			"CHANGE: http backend and Go API: upgrade 'bd serve' together with its clients (new capabilities for forced blocked claims, label prefix removal and reclaim dry runs). A write that a hosted gateway refused with 503 not_forwarded is resent within the read-retry bounds; a 501 is conditional_write_unsupported for an --if-revision write and *beads.ErrUnsupported for library callers. 'bd defer', 'undefer', 'note', 'priority' and 'edit' work over 'bd connect'. 'bd serve' 401s carry WWW-Authenticate: Bearer realm=\"beads\". GetEpicsEligibleForClosure also returns childless open epics (filter on EligibleForClose). An embedded store keeps one Dolt engine per burst of work, so library callers must not Close it inside a store callback and must close it before removing its directory.",
			"FIX: migration 0075 repairs the is_blocked flags 0059 left (#7037); whole-set label edits serialize and 'bd set-state' leaves one value per dimension (#5657); counter mode skips ids a live row holds (#8456); 'bd delete' and 'bd rename' (#7040) rewrite only whole ids; a tracker pull after 'bd compact' or 'bd flatten' keeps unpushed local edits (#7294); GitHub sync leaves transferred issues alone and stops GitHub Enterprise push duplicates (#7948); GitLab refs on its web address are recognized (gitlab.web_url); 'bd import' keeps stored comments and re-mints ids on a proxied replay; 'bd kv set' and 'bd kv clear' commit; 'bd epic status' lists every open epic; auto-export no longer skips writes (#6955); a pre-push fsck failure without findings is no longer reported as corruption (#4258); and some 60 more, listed under [1.5.0-rc.1] in CHANGELOG.md.",
			"KNOWN: the 1.4.0 known issues still apply, except #7037 and #5657 (fixed above); #4381 is narrowed (an embedded workspace without metadata.json opens its one database). New: #8837 (a plain command on a clone level with its remote can print a smart-gate 'auto-applying' line and then refuse with the consent message: nothing was applied); a clone already on 1.5 cannot take a remote another clone migrated (its 'bd dolt pull' stops at the gate, and the 'bd bootstrap' the gate suggests fails on a shared server with Error 1007: pull once with 1.4.x, then use 1.5; #8974); 'bd migrate schema --force' attributes its consent warning to 'bd migrate --force' (cosmetic; #8975); on a proxied-server workspace no bd command adopts a remote that another clone migrated (take it on the server host; the 1.4.0-rc.4 entry gives a manual route); BDP is EXPERIMENTAL and has known gaps (engdocs/design/bdp.md). Also open: #7634 (during a migration freeze, 'bd ready' and 'bd list --ready' in embedded and proxied-server mode still commit defer wakes: do not run them until you thaw).",
		},
	},
	{
		Version: "1.4.2",
		Date:    "2026-12-21",
		Changes: []string{
			"STABLE: 1.4.2, a patch release on 1.4.1 with three HTTP-transport fixes. Only bd connect (HTTP backend) workspaces are affected; embedded, server, shared-server and proxied-server workspaces behave as in 1.4.1. No schema migration (schema v74, ignored schema v31), so upgrading from 1.4.1 is a binary swap; from 1.4.0 or older the 1.4.1 entries below apply unchanged. npm (@beads/bd), PyPI (beads-mcp) and the install scripts serve 1.4.2; Homebrew's beads formula follows once homebrew-core updates it.",
			"CHANGE: on a bd connect workspace, a multi-id 'bd dep list' stops at a request-level failure (a 401 after the client's refresh and retry, a 403 or 407, a 429 or 5xx after any retry, an unreachable or stalled server, a failed BEADS_HTTP_TOKEN_COMMAND, an interrupt): it exits 1 and, with --json, prints an {\"error\": ...} object on stdout instead of the dependency array. 1.4.1 skipped each such id and printed a silently incomplete list with exit 0, so scripts that run a batch 'bd dep list' must check its exit code. An id that does not resolve (not found, ambiguous, a 400, 404 or 422 about the id) is still skipped with a warning. Reads (GET, the batch get, the context read) and the lease heartbeat are now retried after a 429 as after a 503 busy or db_unavailable: at most 3 attempts, whose Retry-After or backoff waits may total at most 10s (1.4.1 honored up to 30s for each of 2 retries); a Retry-After that would carry the total past 10s fails the command at once with the server's answer. Writes are never resent.",
			"FIX: with BEADS_HTTP_TOKEN_COMMAND, a 401 drops the refused token and runs the command again (1.4.1 re-resolved the same cached token and skipped the retry, so every request was refused until that token's cached expiry), and a long-running client re-runs it 10s before the expiry it reported (expirationTimestamp or expires_in), at most once every 5s; if that early run fails, the token is used until it expires. A command that reports no expiry, a static BEADS_HTTP_TOKEN and a credentials-file token are held for the life of the process, as before. An orchestrator whose long-running children must refresh should pass them BEADS_HTTP_TOKEN_COMMAND, not a token it resolved itself.",
			"UPGRADE: Gas City: Gas City already reads most refused batched 'bd dep list' runs as errors, but reads a refusal whose message contains 'not found' (for example a token command that is not installed) as no edges; the Gas City release that treats every refused batched dep list as an error is planned for gc 1.6. 1.4.2 changes no command, flag or help text, so gc main and release/v1.6.0, which compare bd's help tree exactly, keep matching a bd inventory generated from 1.4.1.",
		},
	},
	{
		Version: "1.4.1",
		Date:    "2026-12-21",
		Changes: []string{
			"STABLE: stable 1.4.1, a patch release on 1.4.0. Same code as 1.4.1-rc.3; only the version stamp and release notes changed. No schema migration (schema v74, ignored schema v31), so upgrading from 1.4.0 or any 1.4.1 release candidate is a binary swap; the 1.4.1-rc.3, rc.2 and rc.1 entries below all apply, as rc.3 amends rc.2. From 1.3.x or older, the 1.4.0 entries below apply unchanged (the migration to v74 is one-way and needs consent). npm (@beads/bd), PyPI (beads-mcp) and the install scripts now serve 1.4.1; Homebrew's beads formula follows once homebrew-core updates it. Release binaries are built with Go 1.27.5 (build from source with Go 1.27.5 or newer), and the linux_amd64 binary runs on baseline x86-64 CPUs again (#8779). The 1.4.0 KNOWN line still applies: 1.4.1 fixes none of those issues.",
			"SECURITY: every Dolt server bd manages (proxied, server mode, shared server) runs with secure_file_priv = ~/.beads/secure-file-priv/<id>/files, a private directory bd creates and checks at every start; a proxied server gets it through a private launch copy of its config, which is not edited. A new proxied-server workspace (bd init --proxied-server, or the first start on a server root no server has run on) gets a random Dolt root password in <server root>/root_password (mode 0600, .beads/dolt/root_password by default); do not commit it. An existing one keeps its passwordless root, prints a one-time notice, and opts in with 'bd dolt secure-root'. A project .beads/.env can no longer set BEADS_SHARED_SERVER_DIR, BEADS_PROXIED_SERVER_ROOT_PATH, BEADS_DOLT_DATA_DIR or BEADS_DOLT_SECURE_FILE_PRIV (ignored with a warning; set them in the shell). .beads/http_target.json can no longer weaken the http backend's transport security: its allow_plaintext is ignored, 0.0.0.0 and [::] are not loopback, and a sidecar ca_file inside the workspace or its git checkout is refused.",
			"UPGRADE: after upgrading, stop each Dolt server an older bd started, once, so it restarts with the private secure_file_priv ('bd dolt stop' for a proxied server, which the next command starts again; 'bd dolt stop && bd dolt start' in server and shared-server mode); until then bd warns once per command about a server started without the setting (one rc.1 started, with dolt-server-files, gets no warning). Run 'bd dolt secure-root' on an existing proxied-server workspace only once every bd that uses it, including the bd Gas City runs it with (Gas City 1.5.2 or later), is 1.4.1 or later: after it every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails there with Error 1045 (28000) (Access denied for user 'root'), and bd 1.3.x and earlier, which cannot use a 1.4.x proxy, first fail while one runs (bd 1.3.x with 'timeout waiting for proxy'). A workspace an rc.2 binary opened is already secured. Way back from a secured workspace: stop Gas City if it runs it ('gc stop'); with this bd run 'bd dolt stop', move aside the privileges file the server's config names (<server root>/.doltcfg/privileges.db by default; it also holds every other SQL account and grant on that server) and delete <server root>/root_password. A workspace connected with 'bd connect --allow-plaintext' to a non-loopback http:// server needs BEADS_HTTP_ALLOW_INSECURE=<host[:port]> (or =1) in the shell environment, or https://; re-connect an http://0.0.0.0 or http://[::] server as http://127.0.0.1 or http://[::1]; move a sidecar ca_file out of the workspace ('bd connect <url> --ca-file <file>', BEADS_HTTP_CA_FILE, or 'bd connect --clear'). Gas City: upgrade gc to 1.5.2 or later before bd moves to 1.4.x; its gates cannot get BEADS_HTTP_ALLOW_INSECURE and its supervisor passes it only when listed in GC_SUPERVISOR_ENV, so connect a city's workspaces over https:// or to 127.0.0.1; gc main and release/v1.6.0 compare bd's help tree exactly and need a bd inventory generated from 1.4.1 (gc v1.5.2/v1.5.3 do not compare it).",
			"CHANGE: names are labels: a bead assigned only by name (not in_progress or hooked) closes for any actor without --force; 1.4.0 refused everyone but the assignee. A live claim still guards: an in_progress or hooked bead refuses an unforced close by anyone but its holder. On a bd connect workspace, against a bd serve that advertises the tokens (1.4.1 does), bd unclaim, bd duplicate, bd supersede, bd close --claim-next (one atomic close-and-claim in priority order), bd update -s closed with closed_by_session, bd blocked --flags --raw, bd mol burn of a wisp molecule, and bd mol squash/distill work; bd setup's agent instructions describe the server; bd connect records the server's issue prefix in .beads/config.yaml (upgrade every bd sharing the workspace together) and adds the *.gate.lock* ignore pattern. Also: bd prune and issues:sweep keep a closed bead a live bead depends on, an interrupted migration step is finished instead of wedging the store, schema-encoding drift ends in a typed refusal, and bd version --json reports latest_schema_migration and latest_ignored_schema_migration.",
		},
	},
	{
		Version: "1.4.1-rc.3",
		Date:    "2026-12-20",
		Changes: []string{
			"RC: third candidate for 1.4.1, a patch release on 1.4.0. No schema migration (schema v74, ignored schema v31): upgrading from 1.4.0, 1.4.1-rc.1 or 1.4.1-rc.2 is a binary swap. It changes only when bd sets the proxied-server root password (see CHANGE); the rc.2 notes below still apply otherwise. Gas City: the new 'bd dolt secure-root' command changes bd's help tree, so gc main and release/v1.6.0 need a bd inventory generated from rc.3 or later (gc v1.5.2/v1.5.3 do not compare it).",
			"CHANGE: bd sets the root password of a proxied-server workspace's Dolt server (server root of its own) only on a server root it creates: 'bd init --proxied-server', or the first start on a root no server has run on yet (no privileges file, no database in its data directory). An existing workspace keeps its passwordless root across every start, open, adoption and 'bd migrate from-server-to-proxied-server': bd creates no root_password and does not edit the privileges file, so every older bd keeps working on it. The first command that shows notices (not --json or --quiet) prints a one-time notice for it, and each server start records a Note in the server log. 'bd dolt secure-root' opts an existing workspace in: it stops the workspace's server if it runs, creates <server root>/root_password, sets the password on every passwordless root account in the privileges file with the server stopped, and prints the way back; on a workspace it secured, running it again changes nothing and leaves the server running, except that a moved or copied root has its root_password re-bound, and a root_password or privileges file bd cannot use is refused; in those cases it stops a running server first. --json reports what it did. It refuses embedded, server and shared-server mode, an external Dolt server, and a proxied root that is the shared server's data directory. A workspace that already has the password (a new one, one secured with the command, or one rc.2 secured) keeps it; bd never takes it off by itself.",
			"UPGRADE: on an existing proxied-server workspace, run 'bd dolt secure-root' only after every bd that uses it, including the bd Gas City runs it with (Gas City 1.5.2 or later), is 1.4.1 or later: after it, every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails there with Error 1045 (28000) (Access denied for user 'root'), and bd 1.3.x and earlier, which cannot use a 1.4.x proxy, first fail while one runs (bd 1.3.x with 'timeout waiting for proxy'). Until then do nothing: the workspace keeps working with older bd. Way back from a secured workspace: stop Gas City if it runs it ('gc stop'); with this bd run 'bd dolt stop', move aside the privileges file the server's config names (<server root>/.doltcfg/privileges.db by default; it also holds every other SQL account and grant on that server) and delete <server root>/root_password; bd 1.4.1 then leaves the root passwordless until 'bd dolt secure-root' runs again. rc.2 testers: move to rc.3, since an rc.2 binary still sets the password on any existing proxied-server workspace it opens; a workspace rc.2 already secured stays secured and works with rc.3 unchanged.",
		},
	},
	{
		Version: "1.4.1-rc.2",
		Date:    "2026-12-19",
		Changes: []string{
			"RC: second candidate for 1.4.1, a patch release on 1.4.0. No schema migration (schema v74, ignored schema v31): upgrading from 1.4.0 or 1.4.1-rc.1 is a binary swap, except that a proxied-server workspace's new root password is one-way for older bd (see UPGRADE). Also: bd unclaim, bd duplicate and bd supersede work on a bd connect workspace; bd setup's agent instructions there describe the server; bd connect records the server's issue prefix in .beads/config.yaml and adds the *.gate.lock* ignore pattern; the linux_amd64 binary runs on baseline x86-64 CPUs again (#8779). Gas City: its gates cannot get BEADS_HTTP_ALLOW_INSECURE and its supervisor passes it only when listed in GC_SUPERVISOR_ENV, so connect over https:// or to 127.0.0.1; gc main and release/v1.6.0 compare bd's help tree exactly and need a bd inventory generated from rc.2 or later (gc v1.5.2/v1.5.3 do not).",
			"SECURITY: every Dolt server bd manages (proxied, server mode, shared server) now gets secure_file_priv = ~/.beads/secure-file-priv/<id>/files, a private directory bd creates and checks at every start, in place of rc.1's dolt-server-files beside the config. A proxied server gets it through a private launch copy of its config (proxy-child.launch-config.yaml); the config file is not edited (BEADS_DOLT_SECURE_FILE_PRIV=keep in the shell keeps the config's own value). The Dolt server bd manages for a proxied-server workspace with a server root of its own now has a random root password, kept in <server root>/root_password (mode 0600, .beads/dolt/root_password by default) and set on its first start or open; do not commit it. A root_password bd did not create in that directory (a clone's or a checkout's) is moved aside (root_password.unbound-<time>) and replaced, unless the server already has that password (a restored backup or a moved directory), in which case bd keeps it. A project .beads/.env can no longer set BEADS_SHARED_SERVER_DIR, BEADS_PROXIED_SERVER_ROOT_PATH or BEADS_DOLT_DATA_DIR (ignored with a warning).",
			"UPGRADE: every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails with Error 1045 (28000) (Access denied for user 'root') on a proxied-server workspace with a server root of its own once this bd has opened it, so upgrade Gas City to 1.5.2 or later before bd 1.4.x, and upgrade every bd that uses the workspace first. Move BEADS_SHARED_SERVER_DIR, BEADS_PROXIED_SERVER_ROOT_PATH and BEADS_DOLT_DATA_DIR from .beads/.env to the shell environment. A running Dolt server keeps the secure_file_priv it was started with until it restarts: after upgrading, stop each one an older bd started once ('bd dolt stop' for a proxied server, which the next command starts again; 'bd dolt stop && bd dolt start' in server and shared-server mode). bd warns once per command, and 'bd doctor --server' reports it in server and shared-server mode, only about a server with no secure_file_priv at all; one running with rc.1's dolt-server-files gets no warning. Way back to an older bd: stop Gas City if it runs the workspace ('gc stop'); with this bd still installed run 'bd dolt stop', move aside the server's privileges file (<server root>/.doltcfg/privileges.db by default; this also drops every other SQL account and grant on that server) and delete <server root>/root_password.",
			"SECURITY: settings in .beads/http_target.json can no longer weaken the http backend's transport security; the file lives in the workspace, where a repository can ship one (#8854). Its \"allow_plaintext\" is ignored and no longer written, and 'bd connect --allow-plaintext' covers that connect's handshake only. A sidecar ca_file is trusted only when the file the dial opens lies outside the workspace and every enclosing git checkout and not under /proc or /dev. 0.0.0.0 and [::] are no longer loopback for the plaintext guard, and the http backend never proxies a loopback host.",
			"UPGRADE: a workspace connected with 'bd connect --allow-plaintext' to a plain-http, non-loopback server now refuses to send its credential until BEADS_HTTP_ALLOW_INSECURE is set in the shell environment: =<host[:port]> for that server, or =1 for every server (0/false grant nothing). Tools that run bd for you (gates, supervisors) must pass the variable through. A server reached as http://0.0.0.0 or http://[::] should be re-connected as http://127.0.0.1 or http://[::1]. A sidecar ca_file inside the workspace or its repository (for example one recorded from 'bd connect --ca-file ./ca.pem') is refused by every command that dials, which names the fixes: 'bd connect <url> --ca-file <file outside the workspace>', BEADS_HTTP_CA_FILE=<host>=<file> in the shell environment, or 'bd connect --clear'. A ca_file outside the workspace, including a root-owned system bundle, keeps working.",
		},
	},
	{
		Version: "1.4.1-rc.1",
		Date:    "2026-12-18",
		Changes: []string{
			"RC: first candidate for 1.4.1, a patch release on 1.4.0. No schema migration (schema v74, ignored schema v31) and no on-disk format change: upgrading from 1.4.0 or a 1.4.0 release candidate is a binary swap; from 1.3.x the 1.4.0 entries below apply unchanged. Release binaries are built with Go 1.27.5 and golang.org/x/net v0.64.0.",
			"SECURITY: the Dolt server bd launches (managed and shared server) sets secure_file_priv to a dolt-server-files directory beside its generated config, which bd does not create, so LOAD_FILE, LOAD DATA INFILE and SELECT ... INTO OUTFILE are refused until you create it; a running server picks this up at its next restart ('bd dolt stop', then 'bd dolt start'). A proxied-server config that 'bd init --proxied-server' generates carries the same setting; bd never rewrites an existing proxied config (docs/architecture/dolt.md, Server config file, has the lines to add). See the CHANGELOG for what the setting does not cover.",
			"CHANGE: on bd connect / bd serve, new behavior tokens: issues.batchClose.claimNext (bd close --claim-next is one atomic close-and-claim in priority order), dependencies.blocking.isBlockedColumn (bd blocked --flags --raw against a serve that applies the external-dependency policy) and issues.update.closedBySession (bd update --status closed records the session, including CLAUDE_CODE_SESSION_ID). Against a serve without a token the client refuses, or for the session omits it with a stderr notice, as before. bd mol burn of a wisp molecule, and bd mol squash, distill and the pour/wisp --dry-run previews, work over HTTP.",
			"CHANGE: bd close's assignee fence guards a live claim only (in_progress or hooked): a bead assigned only by name closes for any actor without --force. On a bd connect workspace holder checks are left to the server. bd prune, and an issues:sweep whose body omits protect_live_dependents, keep a closed bead that a non-closed bead depends on through parent-child, tracks or blocks.",
			"FIX: a schema migration step left uncommitted by a killed process is finished and committed at the next migration pass (with its dolt_ignore row for 0062) instead of wedging the store behind the dirty-tables refusal, and a migration that stops on schema-encoding drift ends in a typed, runbook-linked refusal. bd version --json adds latest_schema_migration and latest_ignored_schema_migration.",
		},
	},
	{
		Version: "1.4.0",
		Date:    "2026-12-10",
		Changes: []string{
			"STABLE: first stable 1.4.0 release, the first minor release since 1.3. Same code as 1.4.0-rc.4; only the version stamp changed. No migration since 1.4.0-rc.1 and the embedded Dolt engine is unchanged, so upgrading from any 1.4.0 release candidate is a binary swap. From 1.3.x it is a one-way upgrade, and the 1.4.0-rc.4, rc.3, rc.2 and rc.1 entries below all apply (rc.2, rc.3 and rc.4 amend rc.1, and the rc.4 KNOWN line corrects rc.1 and rc.3): read the [1.4.0] section, the Upgrade notes under [1.4.0-rc.1] through [1.4.0-rc.4] and the Corrections to earlier notes under [1.4.0-rc.4] in CHANGELOG.md before migrating. From an older 1.3.x, the entries for each later 1.3.x release below also apply; from 1.2.x or older, start with 1.3.0 (1.4.0 migrates those stores only with consent too, from schema v53 on 1.2.2 or 1.1.x). npm (@beads/bd), PyPI (beads-mcp) and the install scripts now serve 1.4.0, and Homebrew's beads formula follows once homebrew-core updates it ('brew pin beads' before 'brew upgrade', and before installing or upgrading dolt or icu4c@79, keeps 1.3.4). Gas City: upgrade gc to 1.5.2 before bd moves to 1.4.0 and follow its upgrade guide (gc 1.5.2 supports bd 1.3.x and 1.4.x, refuses to start a city whose stores still need the migration, prints each store's command and never migrates for you); gc v1.5.1 and earlier do not support bd 1.4.0 (v1.5.1 pins bd 1.3.2 and has no upper bound on the bd it runs). With bd 1.4.0 such a gc cannot use existing cities or rigs, whose stores bd refuses until they are migrated (one-way: under it, do not migrate them, do not create cities or rigs with bd 1.4.0 on PATH, and do not set BD_ALLOW_MIGRATE or BD_ALLOW_REMOTE_MIGRATE where gc runs), and a migrated store, like the store of a city or rig created with bd 1.4.0, is at schema v74, which gc's linked 1.3.2 library cannot open. gc main and edge builds do not support bd 1.4.0 yet. Builds of gc main from 2026-10-07 (gascity#7265) to 2026-11-18 (gascity#9273) run 'bd migrate schema' at every gc start and reload, so with bd 1.4.0 they can migrate a city one-way without asking: replace such a build first. If bd 1.4.0 already reached a gc that does not support it, stop the city ('gc stop') before an agent runs the 'bd migrate schema' that the refusal names, migrate nothing, and upgrade gc to 1.5.2 or make bd 1.3.4 the bd that gc runs again (after 'bd dolt stop' with 1.4.0 in each proxied-server city or rig it opened). Homebrew's gascity formula (1.5.2) depends on beads with no version, so 'brew upgrade' can move bd to 1.4.0 and gc to 1.5.2 together: stop cities and back up every store first, or move to gascity 1.5.2 and pin beads as above to stay on 1.3.4; a pinned, outdated beads blocks installing or upgrading gascity until 'brew unpin beads', and on a machine without beads 'brew install gascity' installs the current beads with it.",
			"UPGRADE: from 1.3.x or older, before installing: back up with your current bd, since 1.4.0 refuses 'bd export' and 'bd backup' on an unmigrated store ('bd dolt push' on a remote-backed store first, then 'bd backup sync' to a destination outside .beads/ or a copy of .beads/ taken while nothing writes to it, and 'dolt backup' on the server for a shared or external server's databases; the automatic backup in .beads/backup is no rollback point, since from 'bd migrate schema' on a 1.4.0 command can replace it with the migrated database; 'bd export --all' keeps no events or Dolt history, #3884). Then upgrade every dolt sql-server bd talks to and the dolt CLI on PATH to 2.6.0 or newer (back each server up first and treat that upgrade as one-way; outside embedded mode bd refuses older ones, with no override), and restart each running server on the new Dolt before migrating, since bd does not (#6064; 'bd dolt stop && bd dolt start' for bd's own server; a proxied-server workspace refuses 'bd dolt start', so there run 'bd dolt stop', and the next bd command starts the proxy on the new Dolt). Upgrade every bd that shares a store or proxied workspace together ('which -a bd'). Installing migrates nothing, but bd refuses an unmigrated store, reads included, until the operator consents: 'bd migrate schema', --force on 'bd migrate' or 'bd migrate schema', or BD_ALLOW_MIGRATE=1 for scripts and CI (BD_ALLOW_REMOTE_MIGRATE=1 on a shared or external Dolt server or in a proxied-server workspace). BD_ALLOW_REMOTE_MIGRATE=1 is honored as an alias and also passes the shared-server and remote-migrate gates, so either one left set can make the first 1.4.0 command migrate without asking: unset both until every bd that uses the store is ready, and an agent must not run the migrate command or set either variable that a refusal prints. Shared or external Dolt servers and proxied-server workspaces: upgrade every client, then migrate once per database in one sitting, since until then an upgraded client can neither read nor write issues (every issue read needs arrival_seq, migration 0073). A store with a Dolt remote and several clones: one clone migrates and runs 'bd dolt push', and the others run 'bd dolt pull' with their old bd before installing 1.4.0; never use --force or BD_ALLOW_REMOTE_MIGRATE=1 to migrate a second clone past the remote-migrate gate (#4259). Proxied-server workspaces refuse 'bd dolt push' and 'bd dolt pull', in 1.3.x too: there the remote-migrate refusal names 'bd migrate schema --force' for the one clone that migrates, with the proxy's library clients stopped, and sends the push to a workspace with direct access to the database; no bd command adopts there (see KNOWN). Stop long-running 'bd serve' before migrating and start it with 1.4.0 afterwards (a 1.4.0 'bd serve' refuses an unmigrated store). Consent moves the store from schema v66 (v53 from 1.2.2 or 1.1.x) to v74, one-way: never use bd 1.3.x or older on it, and do not count on it refusing (in a proxied-server workspace bd 1.3.4 still reads and writes a migrated store), so to go back put the backup in its place before reinstalling the old bd (the .beads/ copy, or, in embedded mode or on bd's own server, 'bd backup restore --force <path>' run with 1.4.0).",
			"UPGRADE: after migrating, the recorded bd version can stay 1.3.x in every mode, though the schema is migrated (#7283): the first command after installing that opens the workspace uses up the one-time upgrade signal even when bd refuses it, and in embedded and server mode the run of 'bd migrate schema' that migrates prints 'Schema already at v74'. Server mode (always in shared-server mode and on an external server whose data is not in .beads/dolt; otherwise when another command ran first): 'bd doctor' warns 'Database: version 1.3.4 (CLI: 1.4.0)' and 'bd doctor --check-health' exits 1, so run 'bd migrate' (no subcommand) once per database. Embedded: always stale and unreported; a bare 'bd migrate' records it. Proxied-server: recorded only if 'bd migrate schema' was the first command after the upgrade that opens the workspace; bare 'bd migrate' and 'bd doctor' are refused and nothing acts on the marker; to record it, write the version you upgraded from (e.g. 1.3.4) into .beads/.local_version and run a command that opens the workspace, such as 'bd ready'. Then, once per workspace, run 'bd recompute-blocked' and 'bd hooks install', and redo the agent setup (and chmod 600 the settings files that earlier 'bd setup' runs left at 0644), persisted-proto re-cooks and secret rotation that the 1.4.0-rc.1 UPGRADE and SECURITY lines and the 1.4.0-rc.2 SECURITY line list.",
			"UPGRADE: from a 1.4.0 release candidate it is a binary swap. Only the first bd command after it notices the upgrade, even if bd refuses that command ('bd ready' prints the one-time notice, as does 'bd list --flat' outside proxied-server mode; the default 'bd list' does not). If that command opens the workspace, it records 1.4.0 over the candidate in the version marker in proxied-server mode and on a Dolt server whose data is in .beads/dolt; in shared-server mode and on other external servers nothing does, so server-mode 'bd doctor' shows 'Database: version 1.4.0-rc.N (CLI: 1.4.0)' until a bare 'bd migrate', once per database; embedded workspaces keep the version they recorded. Server-mode 'bd doctor' reports hooks a candidate installed as outdated, so run 'bd hooks install' once in any mode (--force is a no-op). From rc.1, rc.2 or rc.3, the entries below for the candidates after yours apply, through 1.4.0-rc.4; rc.1 and rc.2 never report 1.4.0 as newer (#6595), so install it by hand there.",
			"CHANGE: two 1.4.0 behaviors the candidate entries did not list. A clone whose clone-local wisp_id_tombstones table is missing while its ignored-migration cursor says it was created (above 29) reads the cursor as 29 and, at the next open that applies migrations (in embedded mode, almost any command), replays ignored migrations 0030 and 0031: 0030 re-creates the table EMPTY after a stderr warning ('WARNING: wisp_id_tombstones was missing and is being re-created EMPTY.'), printed even when stderr is not a terminal, and 0031 repeats the one-time #7039 events check, which adds only pre-upgrade events the events table is missing. The wisps-plane ids that --retain-ids sweeps retired on that clone can be created again, so treat it as a new scope for wisps-plane idempotency keys (#7931). In proxied-server mode, 'bd mol burn' of a persistent molecule deletes only its root and steps: its delete cascade now follows only parent-child edges (#8078), where 1.3.x's also deleted every issue that depended on the molecule through any other edge type, and their dependents; those issues now survive and lose their edges to it, as on the embedded and server routes.",
			"KNOWN: the 1.4.0-rc.1 known issues still apply, as rc.2 narrowed them and rc.4 corrected them: the merge-commit credential leak remains only for the cached clone of 'bd create --repo <remote-url>' and for other tools' pulls such as 'gc dolt pull' (#8434; #8089's other redaction gaps are unchanged; keep credentials out of remote URLs), the backup-restore gap only for a Dolt server in a container reached at localhost (a --force restore can still drop its database: mount the backup at the same path in both), and the stale version marker (#7283) applies in every mode (UPGRADE above). rc.2 added #8299 (a cross-prefix blocks edge onto a local issue does not block bd ready). Go programs: rc.4 fixed OpenBestAvailable on a proxied-server workspace (#8323), but Open, OpenFromConfig and OpenGated still go around its proxy (Open can create an empty beads database; with no proxy running the other two start a dolt sql-server that blocks bd until it is killed): use OpenBestAvailable. A program that forces server mode (BEADS_DOLT_SERVER_MODE=1 or BEADS_DOLT_SHARED_SERVER) and names a port in BEADS_DOLT_SERVER_PORT still dials that port as plain MySQL, OpenBestAvailable included, so it must be a plain Dolt server's, not a 1.4 proxy's data port; no dialer for that port is exported (#8412). bd's migration refusal ('older bd releases cannot read it') and 'bd migrate schema --help' overstate the lockout: in a proxied-server workspace bd 1.3.4 still reads and writes a migrated store, so never use an older bd on one. Also open: #8509 (with the console trace exporter on, the spans bd writes to stderr still carry hook.path, bd.prov.ref and a failed span's error text) and #8436 ('bd github' has no supported way past a linked repository GitHub refuses whatever the token; never clear its beads' links to get past it, since the next sync creates each unlinked bead as a new issue in the configured repository, and do not point them at the configured repository either). From 1.3.x, bd ready prints no upgrade notice, bd upgrade status says upgraded false and bd upgrade review says no previous version, even when 'bd migrate schema' runs first: read the CHANGELOG, or run 'bd info --whats-new' after migrating. Only bd's own code (the CLI and OpenBestAvailable) can use a proxied-server proxy data port: other clients, such as a gc release that reads a proxied rig directly, are closed after 5 s with nothing sent and nothing in proxy.log unless the proxy started under BD_DEBUG=1 (run SQL with 'bd sql'). On a proxied-server workspace no bd command adopts a remote another clone already migrated (the adopt and fork stops name bd bootstrap, which there creates a separate local database): check with the other clones before migrating one; the 1.4.0-rc.4 entry gives a manual route. Most likely to matter: #7283 and #6064 (above), #7037 (stores that crossed migration 0059 under 1.3.x can still hide ready work until 'bd recompute-blocked' runs), #8149 (an empty --description, --design or --acceptance value clears the field at exit 0: guard command substitutions) and #5152/#8202 (run 'bd mol wisp gc --dry-run' first).",
		},
	},
	{
		Version: "1.4.0-rc.4",
		Date:    "2026-11-20",
		Changes: []string{
			"RC: fourth candidate for 1.4.0: rc.3 plus the Go library's proxied-server open, a proxied remote-migrate refusal that names runnable commands, and refusals that no longer promise reads keep working before the migration. No new migration: upgrading from 1.4.0-rc.1, rc.2 or rc.3 is a binary swap; from 1.3.x the consented migration and every 1.4.0-rc.3, rc.2 and rc.1 entry below still apply, as corrected in the KNOWN entry. bd commands open proxied-server workspaces as in rc.3. Published as a GitHub prerelease only (Homebrew, npm and PyPI stay on 1.3.4); install 1.4.0 by hand when it ships, as the 1.4.0-rc.3 entry describes.",
			"UPGRADE: Go programs: beads.OpenBestAvailable and OpenBestAvailableWith (cgo and CGO_ENABLED=0) open a proxied-server workspace through its bd proxy: a running proxy is adopted, else one is started from 'bd' on PATH (never the host executable); with no bd on PATH, or with a proxy a bd older than 1.4 started (left running, not stopped; upgrade bd on PATH and run a bd command in the workspace, or wait for its idle exit; a workspace still at a 1.3.x schema then also needs bd migrate schema, or, if the database has a Dolt remote and that refuses without an adopt, fork or pull-first stop, bd migrate schema --force on one clone only; either is one-way), the open fails with the new beads.ErrProxyUnavailable and creates no embedded store. A bd older than 1.4 first on PATH can fail to start the proxy: the open then times out after about 15s with an untyped error. A managed-local workspace also needs dolt on PATH (or BEADS_DOLT_BIN), even to adopt a proxy. Project identity is checked only on team-server workspaces, as in bd; versioned history follows only the store's versioned-history.enabled setting, not BD_VERSIONED_HISTORY_ENABLED or config.yaml. Close leaves the proxy running. BEADS_DOLT_SERVER_MODE=1 or BEADS_DOLT_SHARED_SERVER plus a port in BEADS_DOLT_SERVER_PORT keeps the direct server arm at that port, which must be a plain Dolt server's (a 1.4 proxy's data port accepts only bd); forced server mode without a named port goes through the proxy (#8558).",
			"UPGRADE: Go programs: Open, OpenFromConfig and OpenGated are unchanged and still go around a proxied-server workspace's proxy (Open can create an empty beads database; OpenFromConfig and OpenGated break when the proxy idles out, and with no proxy running start a standalone dolt sql-server that blocks bd until it is killed; BEADS_DOLT_AUTO_START=0 makes them fail instead): use OpenBestAvailable there. New exported aliases: beads.SchemaSkewError, RemoteMigrateGateError, MigrateConsentError; MigrateConsentError needs BD_ALLOW_MIGRATE=1 (or BD_ALLOW_REMOTE_MIGRATE=1) or bd migrate schema, not just AllowSharedSchemaMigration (#8558).",
			"UPGRADE: the proxied-server store is not a DoltStore: it serves most issue, label, dependency, comment, config, local-metadata, ready-work, blocked, statistics and claim methods and RunInTransaction (callback runs at most once, never replayed); 38 Storage methods, among them GetDependencies, GetDependents, GetDependencyTree, GetIssuesByLabel, the *Checked variants, the event and provenance methods and every Iter* stream, return a typed beads.ErrUnsupported with backend proxied-server (list: internal/storage/uowstore/unsupported_gen.go); AsEventQuerier and AsDependentQuerier report false; Dolt commits carry no --author; UnderlyingDB()/DB() bypass hooks and the events journal; a flat create that fails empties the IDs it filled, which DoltStore in 1.4.0 does not. See engdocs/EMBEDDING_OVER_PROXIED_SERVER.md section 8 (#8558).",
			"FIX: OpenBestAvailable on a proxied-server workspace no longer returns no error while creating a new, empty embedded database at .beads/embeddeddolt (cgo) or failing with the embedded-requires-CGO error (CGO_ENABLED=0); an existing stray .beads/embeddeddolt is left on disk and no longer opened (#8323, #8558).",
			"FIX: on a proxied-server workspace whose database has a Dolt remote (bd init --proxied-server adds one from git origin by default), the remote-migrate refusal, its --json options and the forced-migration warning no longer offer bd migrate --force, BD_ALLOW_REMOTE_MIGRATE=1 bd migrate, bd dolt push, bd dolt pull or bd bootstrap, which are refused or create a separate local database there: they name bd migrate schema --force, run on one clone of that remote only with the proxy's library clients stopped, and send the push and any adopt to a workspace with direct access to the database; a read's schema-mismatch error there names the same forced verb unless an adopt, fork or pull-first stop applies. Server and embedded mode are unchanged (#8568).",
			"FIX: the shared-server refusal, its --json hint and the 'bd upgraded to …: N schema migration(s) pending' notice no longer say read commands keep working until bd migrate schema runs, and the BD_IGNORE_SCHEMA_SKEW=1 hint no longer says it lets you read anyway: coming from 1.3.x every issue read needs arrival_seq (migration 0073), so on a shared or external Dolt server and in proxied-server mode an upgraded client can neither read nor write issues until the migration; upgrade every client and migrate in one sitting (#8571).",
			"KNOWN: the 1.4.0-rc.2 and rc.1 known issues still apply. The 1.4.0-rc.2 entry that a Go program linking beads cannot open a proxied-server workspace (#8412, #8323) is fixed only for OpenBestAvailable and OpenBestAvailableWith: Open, OpenFromConfig and OpenGated still go around the proxy; see the 1.4.0-rc.4 CHANGELOG Known issues. On a proxied-server workspace no bd command adopts a remote that another clone already migrated: the default refusal sends the adopt to a workspace with direct access to the database, where no bd command does it either, and the adopt and fork stops still name bd bootstrap, which there creates a separate local database under .beads/embeddeddolt. Those stops show only when this clone's cached copy of the remote already has the newer schema, which bd dolt pull would refresh and proxied-server mode refuses, so check with the other clones before migrating. With nothing unpushed, a managed-local workspace adopts with bd dolt stop, then dolt pull origin main in the database's directory under the root bd dolt status prints (default .beads/dolt/<database>); on the fork stop a pull cannot merge. Corrections to earlier entries: from 1.3.x reads refuse before the migration in every mode, not only embedded (rc.1). After migrating, the recorded bd version can stay 1.3.x in every mode (#7283): server mode reports it, so run bare bd migrate once per database; embedded keeps it unreported (bare bd migrate records it); proxied-server records it only if bd migrate schema was the first command after the upgrade that opens the workspace, and refuses bare bd migrate and bd doctor: write the version you upgraded from into .beads/.local_version and run a command that opens the workspace, such as bd ready (rc.1). The first command after an upgrade sees it even if refused; bd ready prints the notice, as does bd list --flat outside proxied-server mode, not the default bd list. Moving from a candidate to 1.4.0 records 1.4.0 in the version marker only in proxied-server mode and on a server whose data is in .beads/dolt: in shared-server mode and on other external servers bd doctor shows 'Database: version 1.4.0-rc.N (CLI: 1.4.0)' until a bare bd migrate, once per database (rc.3). From 1.3.x bd ready prints no upgrade notice, bd upgrade status says upgraded false and bd upgrade review says no previous version: read the CHANGELOG, or run bd info --whats-new after bd migrate schema. Only bd can use a proxied-server proxy data port: other clients are closed after 5 s with nothing sent and nothing in proxy.log unless the proxy started under BD_DEBUG=1.",
		},
	},
	{
		Version: "1.4.0-rc.3",
		Date:    "2026-11-18",
		Changes: []string{
			"RC: third candidate for 1.4.0: rc.2 plus the telemetry content fix and release-candidate version ordering. No new migration: upgrading from 1.4.0-rc.1 or rc.2 is a binary swap; from 1.3.x the consented migration and every 1.4.0-rc.2 and rc.1 entry below still apply, as amended here. Published as a GitHub prerelease only (Homebrew, npm and PyPI stay on 1.3.4). From rc.3, server-mode 'bd doctor' run in a terminal reports when 1.4.0 is out (with --json or output that is not a terminal, as under an agent or a script, it skips the update check); rc.1 and rc.2 never will, and embedded and proxied-server workspaces have no 'bd doctor' version check, so reinstall 1.4.0 by hand there and wherever 'bd doctor' runs only under an agent or a script.",
			"UPGRADE: telemetry's command span attribute bd.args now holds the command path and the long names of the flags that were set, sorted, never an argument or a flag value ('bd create \"t\" -d \"x\" -q' records 'create --description --quiet'); the storage spans no longer carry bd.query, bd.label, bd.label.old, bd.label.new or db.commit_msg, and the hook.stdout/hook.stderr events carry only bytes; trace queries that read these values must change (#8508).",
			"UPGRADE: moving from a release candidate to its release counts as an upgrade, as moving to a newer release does (the first bd command after the move sees it: the one-time notice from 'bd ready' or 'bd list', or 'bd upgrade status'/'bd upgrade review' if run first) and, in server and proxied-server workspaces, records the release over the candidate in the version marker; moving back does not count. Server-mode 'bd doctor' reports hooks installed by a candidate as outdated under its release: run 'bd hooks install' after moving to 1.4.0, in any mode (--force is a no-op) (#6596, #8511).",
			"SECURITY: correction to the 1.4.0-rc.1 note that telemetry no longer exports the command line: with the console trace exporter on (BD_OTEL_ENABLED=true with OTEL_TRACES_EXPORTER=console, or BD_OTEL_STDOUT=true on its own), rc.1 and rc.2 still exported issue titles, descriptions, notes, labels, comments, close reasons and search text in bd.args, plus search text, label names, commit messages and hook output on other spans, to stderr only (no OTLP trace exporter; the rc.1 and rc.2 metrics did not carry it) (#8505, #8508). A failed span still records its error message (#8509).",
			"FIX: versions order by semver 2.0, so a release candidate sorts below its release (1.4.0-rc.3 used to read as 1.4.0.3) (#6595, #6596 by rjgeng); a server or proxied-server workspace's version marker records 1.4.0 over a 1.4.0-rc.N instead of keeping the candidate's, which 'bd doctor' showed as 'Database: version 1.4.0-rc.N (CLI: 1.4.0)' in server mode until a bare 'bd migrate' (#8511).",
			"KNOWN: the 1.4.0-rc.2 and rc.1 known issues still apply.",
		},
	},
	{
		Version: "1.4.0-rc.2",
		Date:    "2026-11-13",
		Changes: []string{
			"RC: second candidate for 1.4.0: rc.1 plus four fixes and a Go 1.27.4 rebuild. No new migration: upgrading from 1.4.0-rc.1 is a binary swap; from 1.3.x the consented migration and every 1.4.0-rc.1 entry still applies, as amended here. Published as a GitHub prerelease only (Homebrew, npm and PyPI stay on 1.3.4); 'bd doctor' ranks rc versions above 1.4.0 (#6595), so reinstall 1.4.0 by hand when it ships.",
			"UPGRADE: 'bd github sync', 'push' and 'pull' (--dry-run included) now stop, leaving github.last_sync and the beads untouched, when the lookup of the configured repository or of any other repository on that host a bead's issue URL names fails with anything but a 404 (#8399). Temporary failure (5xx, dropped connection, rate limit): rerun. A 403 for another repository (e.g. SAML): every run stops until the token can read it; only if that name is a former name of the configured repository, relink its beads to their issues' current URLs ('bd list --all --external-contains /<owner>/<repo>/issues/', then 'bd update <id> --external-ref <current-url>'). Never clear another repository's links or point them at the configured repository: the next sync (or a push naming them) creates each unlinked bead as a new issue there.",
			"UPGRADE: server-mode pulls fetch and merge the tracking ref, so a least-privilege SQL user needs EXECUTE on dolt_fetch and dolt_merge (plus dolt_checkout off the default branch) instead of dolt_pull, and when bd runs the transfer through the local dolt (git-protocol, credential and cloud-auth remotes) the merge runs as bd's SQL user (#8407). 'bd backup restore' refuses a Dolt server at any host but localhost/127.0.0.1/0.0.0.0/::1/::, --force or not: run it on the server's machine, in a workspace that reaches the server at localhost and names the same dolt_database (#8413). A checkout builds with Go 1.27.4 through go.mod's toolchain line (offline builders need it installed; go install, Nix and Homebrew use the installing Go) (#8431).",
			"SECURITY: server-mode 'bd dolt pull' and 'bd sync' (default remote, Hosted Dolt --user, git-protocol, credential and cloud-auth CLI routes) and the Go API's PullFrom (bd federation sync was never affected) no longer write the remote URL, token included, into merge commits: the message is now 'Merge branch 'origin/main' into main'; rotate tokens found by bd sql \"SELECT commit_hash, message FROM dolt_log WHERE message LIKE '%@%'\" (#8407). Binaries are built with Go 1.27.4 (GO-2026-6859 net/http, not known reachable in bd serve, and GO-2026-6848..6858 build-time advisories) (#8431).",
			"FIX: 'bd github sync' keeps local label edits again, a 1.4.0 regression from #8004 (#8409); a failed lookup of a renamed or transferred repository no longer makes 'bd github' skip beads and later overwrite their unpushed edits (#8399); 'bd backup restore --force' no longer drops a database that a server on another host would restore from its own filesystem (#8413).",
			"CHANGE: embedded 'bd dolt pull' with no remote prints 'No remote is configured — skipping.' and exits 0, as server mode already did; a failing pull from a configured remote still exits 1 (#8407).",
			"KNOWN: the 1.4.0-rc.1 known issues still apply, except: the merge-commit token leak remains only for 'bd create --repo <remote-url>' cached clones (#8434; check dolt_log in the target repository) and for pulls by other tools such as gc dolt pull; #8089's other redaction gaps are unchanged; the backup-restore gap remains only for a server in a container reached at localhost (mount the backup at the same path in both). New: a Go program linking beads cannot open a proxied-server workspace (#8412), and OpenBestAvailable there returns no error but opens a new empty embedded store whose writes bd never reads (#8323): use the bd CLI or the EXPERIMENTAL bd serve with bd connect/backend/http. A blocks edge onto a local issue with another prefix does not block bd ready (#8299).",
		},
	},
	{
		Version: "1.4.0-rc.1",
		Date:    "2026-11-12",
		Changes: []string{
			"RC: first candidate for 1.4.0, the first minor release since 1.3: main as of 2026-11-11 (release/1.4.0, cut at 9d4ebf42f0) plus the release-critical fixes cherry-picked since. Coming from 1.3.x it is a one-way upgrade: Dolt >= 2.6.0 on every server, schema v66 -> v74 (ignored 26 -> 31) only with explicit consent, and many documented behavior changes; read '### Upgrade notes' under [1.4.0-rc.1] in CHANGELOG.md before installing. From an older 1.3.x, the entries for each later 1.3.x release below also apply (from 1.2.x, start with 1.3.0). All four 1.3.3 known issues are fixed (#7886 credential endpoints, stale-copy push/pull, reset-data through a sql-server, #7039 empty events). Published as a GitHub prerelease only (Homebrew, npm and PyPI stay on 1.3.4); 'bd doctor' ranks rc versions above 1.4.0 (#6595), so reinstall 1.4.0 by hand when it ships.",
			"UPGRADE: before installing, upgrade every dolt sql-server bd talks to and the dolt CLI on PATH to 2.6.0 or newer (back up first; one-way). Outside embedded mode bd refuses older servers and binaries with no override ('bd doctor' is exempt). Dolt 2.6.0 merges criss-cross histories (e.g. federation peers that pull from each other) against a virtual base, so some merges conflict differently. Embedded mode links the 2.6.0 engine; Go programs that import github.com/steveyegge/beads need Go >= 1.27.3.",
			"UPGRADE: back up with your current bd, then upgrade every bd that shares a store or proxied workspace together and restart long-running 'bd serve' ('which -a bd'). A migrated database refuses older bd: migration 0074 locks pre-1.4 writers out (not processes already running: restart writers before any --retain-ids sweep), and a database 1.4 creates (embedded, or on a Dolt >= 2.3.3 server) cannot be opened by bd <= 1.3.x even with BD_IGNORE_SCHEMA_SKEW. The first 1.4 bd on a proxied workspace replaces the proxy and older bd then times out ('bd dolt stop' before downgrading). Proxied-server and 'bd serve' opens now refuse a schema ahead of the binary, like embedded and server mode (override BD_IGNORE_SCHEMA_SKEW=1 or --ignore-schema-skew; a running 'bd serve' keeps serving until restarted) (#8121). Older bd ignores types.retained and id tombstones and does not move bead gates on rename.",
			"UPGRADE: pending migrations need consent. Every 1.2.x/1.3.x store has migrations 0067-0074 (ignored 0027-0031) pending; a command that would apply them refuses and writes nothing (embedded reads included) until 'bd migrate schema', --force on 'bd migrate [schema]', or BD_ALLOW_MIGRATE=1 for scripts/CI. Shared or gateway servers: upgrade every client, then run 'bd migrate schema' once per database (through a gateway, ask its admin); until then read-only server/proxied commands and routed reads refuse with the schema-behind error. Except in proxied-server mode, the run of 'bd migrate schema' that migrates prints 'Schema already at v74' and can leave the recorded bd version at the old release; in server mode 'bd doctor' and 'bd doctor --check-health' then report a mismatch (always on shared/external servers; on bd's own server if another command ran first): run 'bd migrate' (no subcommand) once per database (#7283). Migrations 0067-0072 add the versioned-history schema everywhere though recording is off by default (single-writer: enable it on all writers of a store or none). The migrating open of a clone that adopted migration 0062 by pull or bootstrap restores its pre-upgrade events (#7039; every clone checks once: embedded, 15k events over 3k issues take ~8s to restore, mostly writes, and ~1.6s to check on the clone that ran 0062; a shared server holds its migration lock while it runs): let it finish before 'bd compact' or 'bd flatten'.",
			"UPGRADE: after upgrading, once per workspace: 'bd recompute-blocked' (clears is_blocked flags migration 0059 over-set under 1.3.x, #7037, plus stale bits that hid children of closed/pinned parents or self-blocking epics; 'bd doctor --fix' also clears them); 'bd hooks install' (BEADS_HOOK_TIMEOUT on the Perl backend, uutils timeout); re-run 'bd setup claude --global', 'bd setup gemini' and 'bd setup mux --global' if used (sections land in ~/.claude/CLAUDE.md, ~/.gemini/GEMINI.md, reworded ~/.mux/AGENTS.md; delete stale copies by hand) and chmod 600 settings files that earlier setups reset to 0644; 'bd cook --persist --force' for persisted protos with gate steps. Server mode: if only a leftover .beads/dolt records the remote, run 'bd dolt remote add origin <url>' once; for a server bd cannot own (another host or loopback address, ::1, a credential gateway, TLS, a socket, or a port named by BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT) or one that does not serve .beads/dolt, push/pull/fetch run inside that server, so DOLT_REMOTE_PASSWORD and cloud credentials must be in its environment (bd's own server, and one you run over .beads/dolt on a 127.0.0.1 port neither variable names, keep the dolt CLI route); restart a managed server that has dolt.remotesapi-port set ('bd dolt stop && bd dolt start').",
			"SECURITY: 'bd serve' PUT /v0/beads/config/{key} (and the dashboard) returns 400 for every config.yaml-only key (tracker secrets; routing.*, sync.*, git.*, dolt.*, backup.*, export.*, ai.*, federation.*, repos.*, directory.*, external_projects.*, validation.*, lint.*, hierarchy.*, metrics.*, list.*, audit.*, storage-class.*; startup keys such as actor, json, no-push, import.auto) without echoing the value, and the HTTP client refuses it before sending: set those keys with 'bd config set' (#7559). A tracker secret written that way became a config-table row that 'bd dolt push' replicated to every remote: remove it with 'bd config unset <key>' and rotate it. 'bd config set notion.token' now writes config.yaml (refused on a git-tracked one; use NOTION_TOKEN); rotate a notion.token an older bd stored and pushed (#6676). Also treat as exposed, and rotate, a token that sat in a remote URL when a transfer failed (older bd printed it to terminals, transcripts, the auto-push warning and trace spans; #8089) and credentials passed as flags while telemetry was on (exported as process.command_args).",
			"SECURITY: failed Dolt push/pull/fetch errors no longer print a remote URL's credentials (#8089). First-use endpoint pinning: bd withholds AI/tracker tokens and BEADS_DOLT_PASSWORD from an endpoint (ai.base_url, github/gitlab/ado/jira url, linear.api_endpoint, dolt_server_host) named only in shared config (.beads/config*.yaml, .beads/.env, metadata.json, the Dolt config table) until you confirm it once via a shell env var or ~/.config/bd/config.yaml (pins in ~/.config/beads/trusted-endpoints.json); a Dolt host or socket that is not a plain host, IP or socket path is refused (#7886, #7560).",
			"SECURITY: .beads/.env is read literally ($VAR/${VAR} values are ignored with a warning) and refuses BEADS_*/BD_* keys ending in _COMMAND/_BIN/_BINARY, BEADS_HTTP_TOKEN, BEADS_HTTP_ALLOW_INSECURE, BEADS_SERVE_TOKEN_FILE, BEADS_MEM_PROFILE, BEADS_MEM_STATS and BEADS_PROXIED_SERVER_LOG: set them in the shell, user config or credentials file. A GT_ROOT from .beads/.env makes $GT_ROOT/.beads/formulas read-only to 'bd formula convert' and 'bd mol distill' (export GT_ROOT to convert there). bd refuses git operations in a repository git will not open for you (add it to safe.directory if trusted); only bd can use a proxied workspace's proxy port; a group-writable BEADS_HTTP_CA_FILE is refused when another account shares its group (#7884). 'bd doctor --fix' refuses a data dir outside .beads (unless BEADS_DOLT_DATA_DIR selects it), 'bd hooks install' a symlinked hooks dir, 'bd setup' recipe paths that escape the directory.",
			"SECURITY: telemetry (BD_OTEL_ENABLED=true) no longer exports the command line or request labels. The OTel resource keeps only host.name, process.pid, process.executable.name and Go runtime attributes; bd.storage.operations, bd.storage.operation.duration and bd.storage.errors are labeled by db_operation only, so dashboards keyed on bd_actor, bd_query, db_commit_msg, bd_issue_id, bd_dep_*, bd_config_* or slot_* must be rewritten; console exporters (OTEL_*_EXPORTER=console, BD_OTEL_STDOUT=true) write to stderr.",
			"SECURITY: dependency update: github.com/klauspost/compress 1.20.2 (from 1.18.7; GO-2026-6865, GHSA-fpmh-frq8-7rj8): the zstd decoder could panic on a crafted two-block frame, reachable from bd per govulncheck (#8349).",
			"FIX: 'bd backup restore' refuses a local source with no Dolt backup (no regular top-level manifest) or whose absolute path holds % (or #, ? or \\ outside Windows) before touching the database; a --force restore from an empty or default .beads/backup dir dropped the live database (#7098, #5972). In plain server mode bd checks the source on its own machine, so the Dolt server must read the same directory at that path (see KNOWN #8413). 'bd flatten' soft-resets main, so clone-local FKs, pending writes and commits landing mid-flatten survive (in server mode 'bd doctor --fix' re-adds FKs an older flatten dropped). 'bd doctor --fix' no longer deletes cross-repository dependency edges as orphans (#4647).",
			"FIX: upgrades that stranded stores now finish: clones stuck at v52 whose wisps table lacks started_at/no_history (#6080), stores whose wisp tables are tracked in Dolt history with uncommitted rows (#5816; if a pending wisp migration would change dirty committable data, run 'bd dolt commit' and retry), migration 0059 on large wisp graphs (#6520), and aux-row re-key drift reported by the Dolt 2.6 engine (#8372). 'npm install @beads/bd' no longer races its own download (#7791).",
			"NEW: opt-in versioned history ('bd config set versioned-history.enabled true', 'bd versions <id>'; single-writer: on for every writer of a store or for none); 'bd prune|purge --retain-ids' retires the ids it deletes (a later create or rename onto one fails with idempotency_expired; 'bd import' skips it), and types.retained (a database setting: 'bd config set types.retained <types>') keeps closed beads of the listed types out of the other retention sweeps (plain prune/purge, 'bd gc' decay, 'bd admin cleanup', the stale-closed 'bd doctor --fix'; 'bd admin cleanup --cascade' is refused while it names a type); 'bd blocked --flags' prints, for each id read from stdin, the blocked flag 'bd ready' filters on (--raw: the stored is_blocked column); arrival_seq gives journaled wisp-plane creates their commit order; EXPERIMENTAL 'bd connect <url>' points a workspace at a 'bd serve' through the http backend (caveats in the http CHANGE line).",
			"CHANGE: 'bd update --notes' over different existing notes exits 1 (HTTP 409 notes_overwrite_refused): pass --force (force_notes_overwrite) or use --append-notes or 'bd note'. 'bd update --notes \"\"' exits 1: use --clear-notes (API patch.notes \"\" still clears); --description/--design/--acceptance \"\" still clear (KNOWN #8149). Outside a project bd no longer uses ~/.beads: run 'BEADS_DIR=~/.beads bd ...' per command or alias it, never export it (#4402). 'bd init' run exactly in $HOME exits 15 when $HOME is not a git repository and no BEADS_DIR is named; 'bd init' (plain, --force or --reinit-local) refuses to recreate a missing server-mode database without --recreate-missing.",
			"CHANGE: a bare hash two prefixes share (or an issue and a wisp) is refused as ambiguous (exit 13 under --if-revision); bare null/undefined ids are refused; 'bd comment' and 'bd comments add' need the full id; an abbreviated-id match prints a stderr note (--quiet or BD_NO_PARTIAL_ID_NOTICE=1). 'bd list': repeated --status/--state/--id union; a repeated --type/--assignee, '--status all' with another status, and --watch --format are refused; 'bd list'/'bd count' with an infra --type and --include-ephemeral also return that type's durable rows. 'bd search --type' validates (unknown type exits 1); 'bd version <arg>' errors (use 'bd versions <id>'). Now non-zero instead of 0: 'bd export' on a failed relation read (file untouched), 'bd import' on a dependency-check query error, 'bd gate check'/'bd gate discover' failures, 'bd show --as-of' that reads no issue, 'bd config drift' where beads does not own the hooks, a --metadata that is not a JSON object, 'bd setup factory|opencode|mux' with broken markers.",
			"CHANGE: 'bd delete --cascade' and 'bd admin cleanup --cascade' delete only parent-child descendants (other dependents lose their edges). 'bd dolt push|pull <name>' use the named remote (a name that differs from --remote, an empty name or a second positional is an error). 'bd create --file' ### Dependencies: depends-on:/blocked-by: now block, blocks:<id> is reversed, an unknown type refuses the file; 'bd create --graph' refuses plans over 1000 items. 'bd mol pour'/'bd mol wisp' refuse an unused --var; formulas fail validation for a waits_for gate without a needs[0] spawner, a kept step needing a step its condition drops, or a loop body naming its own loop; 'bd mol bond --ref --type conditional' is refused. 'bd close --continue' assigns the next step to you; 'bd update --claim' and direct 'bd close' refuse unsatisfied external capability deps. Strict --readonly refuses 'bd backup init|sync|remove|restore' and 'bd import'.",
			"CHANGE: output and history: 'bd dep tree --json' adds deduped '(shown above)' rows (counted by --max-rows); 'bd ready --explain --json' adds pinned_dependencies/open_dependencies; 'bd label add/remove --json' report 'unchanged' for a no-op; 'bd close --json' with a single refused id ends with the batch's JSON failure report on stderr (#7614); 'bd doctor --fix' reports SQL fixes it could not run as Skipped, and its dependency and blocked-state checks warn (failing --check=validate) when their server cannot be read; 'bd preflight' prints JSON under json: true and 'bd preflight --fix' no longer syncs versions (use scripts/update-versions.sh); 'bd link' commits 'bd: dep add <from> <to>'; gate create/add-waiter follow dolt.auto-commit with new messages; local 'bd promote' fires on_update twice and makes two commits; 'bd reclaim' takes at most 1000 --id, commits itself and fires on_update per row; a hand-doled claim's first heartbeat remints the revision once, so one write guarded by an earlier revision is refused; server-mode config set/unset/set-many and remember/forget commit under dolt.auto-commit=on. Config: 'bd config set' updates an existing flat dotted key in place; 'bd config unset' refuses flow-style, block-scalar and nested keys and also clears non-yaml-only keys from config.yaml; an undotted 'bd config set' fails, leaving the file intact, on a config.yaml line of 64 KiB or more, and on Windows config writes fail when another process holds the file open for over ~2s. Commands wait up to 30s behind init/backup restore/migrate/bootstrap (BEADS_GATE_WAIT_TIMEOUT=0 for fail-fast); 'bd init' waits up to 60s for the gate (BEADS_INIT_GATE_TIMEOUT).",
			"CHANGE: server setups: the legacy BEADS_DOLT_PORT no longer overrides a configured port for a remote server (use BEADS_DOLT_SERVER_PORT); an ambient BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT marks a workspace externally managed (no auto-start); only 127.0.0.1, in any spelling (localhost, 0.0.0.0, [127.0.0.1], ::ffff:127.0.0.1), is bd's own server host, and ::, [::], 0:0:0:0:0:0:0:1, [127.0.0.1] and ::ffff:127.0.0.1 no longer select server mode by themselves (IPv6 loopback and other hosts need a pinned port; no start/stop at [::1]). For a server bd cannot own (another host or loopback address, ::1, a credential gateway, TLS, a socket, or a port named by BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT) or one that does not serve .beads/dolt, push/pull/fetch run inside that server with its own credentials (the 1.3.3 move-the-copy workaround is obsolete; bd's own server keeps the dolt CLI route); reset-data through a server bd does not run exits non-zero with server_restart_required after resetting: restart that server, do not rerun. 'bd init --server --remote' and 'bd bootstrap' clone inside the server later commands use (it needs git and the remote's credentials) and refuse no-port cases with pin-the-port advice; a nested 'bd init --server' no longer joins the enclosing workspace's server, and a fresh rig no longer takes dolt.* settings from an enclosing workspace's config.yaml; in a server-mode workspace 'bd bootstrap' writes to the server and its restore action refuses (run the 'bd backup restore --force' it names); 'bd dolt remote add' refuses a disk-only remote recorded with aws-*/oss-* parameters (restart the server). Routed writes, 'bd create --repo' and 'bd migrate-personal' refuse legacy, JSONL-only, metadata-less or unbootstrapped targets: run 'bd init' there first; with overlapping routes (hq-, hq-cv-) hq-cv-* IDs take the hq-cv- route. Pool timeouts and BEADS_DOLT_MAX_CONNS apply to every server-mode command including import; auto-backup pauses at backup.size-cap-mb (default 2048, 0 = off), and under -C the target's git remote decides whether it runs; server-mode 'bd federation sync' without --peer also syncs remotes that have no stored credentials; proxied: an unreachable external upstream fails in ~1s, logs rotate past 50 MB (BEADS_DOLT_LOG_MAX_BYTES).",
			"CHANGE: trackers, agent setup and other new refusals: a GitHub pull replaces local plain labels with GitHub's (push label edits first), and the first 'bd github' push/sync closes GitHub issues an earlier build left open; after a GitLab project rename or transfer a pull can import locally created, pushed issues as new beads, GitLab push/sync link a dependency only inside the configured project, and a self-hosted gitlab.url must spell its host as web_url does (no :443). 'bd setup claude|gemini' refuse to write when settings.json cannot be read (fix its ownership, rerun) and 'bd setup claude --remove' fails instead of warning. A fenced or hosted wire client denied INSERT on dolt_ignore fails its first write-mode open until a privileged bd opens the store. -C/BEADS_DIR naming a project outside any git repository, run from inside one, treats it as external (git-backed operations fail with 'not a git repository'). 'bd sql --readonly' refuses dolt_ functions outside the read-only list and UNION/INTERSECT/EXCEPT statements ending in INTO. With dolt.auto-start false, 'bd dolt start' over a missing, empty or non-Dolt data dir needs --force; 'bd init --server --external' no longer starts a server. 'bd close --continue' skips a step another agent holds, a failed molecule-root auto-close fails the last step's close, 'bd mol show' lists only parent-child members, 'bd gate create'/'bd gate check' refuse a negative --timeout/--limit and 'bd gate add-waiter' refuses a template gate.",
			"CHANGE: EXPERIMENTAL http backend ('bd connect') and public package backend/http (bdhttp; embedders pin an exact beads version): BEADS_HTTP_TOKEN/BEADS_HTTP_TOKEN_COMMAND take only host[:port]=<value>; 'bd close --claim-next' is refused over http (close, then 'bd ready --claim'); routing.* and contributor.* come from local config; 'bd update -s closed' records no closed_by_session over http (use 'bd close') and an http export carries no wisp_plane markers. Upgrade 'bd serve' with its clients: new clients refuse capability-gated calls an older server lacks. 'bd serve': closes of pinned or another actor's beads need force (templates never close), template updates get 409 template_read_only unless allow_template, creates without priority store P2, batchApply takes up to 1000 items (stop grace >= --large-apply-ceiling + 5s), a dotted child's explicit edge to its own ancestor returns 400 invalid_argument (a 'bd batch' dep add that makes one rolls the batch back), and of concurrent guarded deletes of one issue one wins and the rest get 404. Go API: storage.Storage gains GetReadyWorkWithCountsAndTotal and SearchIssueSummaries; out-of-tree backends must honor DefaultPriority; issueops.Reader.List refuses PinnedFlag+NoPinnedFlag and ParentID+NoParent; gate fields are bounds-checked (*issueops.GateFieldError); an empty Issue.CreatedBy stores the request's actor; a server-mode open from a dolt.Config that sets only Path (beads.Open) runs the project-identity check; library opens refuse historical SQLite workspaces (beads.LegacyWorkspaceError) and beads.Open refuses removed or unknown backends.",
			"KNOWN: security, not fixed in 1.4.0-rc.1: a merging server-mode 'bd dolt pull' writes the stored remote URL, token included, into the merge commit message and the next push publishes it, and #8089 also leaves the URL unredacted in 'bd init --remote' success lines, some 'bd bootstrap' errors, some server-mode diagnostics and DOLT_CLONE errors, and misses a password with an unencoded '/': keep credentials out of remote URLs (git credential helper or DOLT_REMOTE_USER/DOLT_REMOTE_PASSWORD), find leaks with bd sql \"SELECT commit_hash, message FROM dolt_log WHERE message LIKE '%@%'\" and rotate them. #7888: a hostile checkout can make bd write or delete outside the workspace: do not run bd in untrusted checkouts (fix pending in #8067). #7890/#7873: a federation peer can redirect another peer's stored password, and server-mode exclude_types deletes the excluded issues locally on the next sync: federate only with trusted peers and list only wisp types in federation.exclude_types (fix pending in #8074). #6176: the opt-in remotesapi listener binds every interface; Dolt authenticates it with SQL users (CLONE_ADMIN to clone/fetch, SUPER to push): firewall it.",
			"KNOWN: data loss, not fixed in 1.4.0-rc.1: #8413 against a Dolt server with its own filesystem (another host, or a container even at localhost) 'bd backup restore' checks bd's filesystem, not the server's, so a --force restore from a path only bd's machine holds still drops the database (fix for another host pending in #8413): on another host, restore on that host from a workspace that reaches the server at localhost and names the same dolt_database; for a container, mount the backup at the same path in both. #5576 when metadata.json names no dolt_database, 'bd doctor --fix' can adopt another project's database on a shared server: set dolt_database by hand instead. #7289 a create that loses a commit conflict can overwrite the winner (mostly issue_id_mode=counter on a shared server): keep the default hash IDs for concurrent writers. #5991 an id in both issues and wisps takes edits in the wisp copy: 'bd doctor --check=validate --fix' drops the stale issues copy. #6113 'bd import' drops edges to issues not loaded yet and exits 0: re-run the import. #8149 'bd update --description/--design/--acceptance \"\"' clears and exits 0: guard substitutions (\"${VAR:?}\"). #5152/#8202 'bd mol wisp gc' deletes without --force in age mode and '--closed --force' deletes every closed wisp unrecoverably: run --dry-run first and protect wisps with the pinned flag or --exclude-type. #5657 concurrent label writers on one issue union or lose labels: serialize them. #5752 some server-mode writes commit inside the SQL transaction and can revert a concurrent writer's rows. #3884 JSONL export/rebuild drops events and Dolt history: recover from a Dolt backup or remote.",
			"KNOWN: operations, not fixed in 1.4.0-rc.1: #6089 server-mode 'bd init' refuses a database a legacy SDK left dirty: 'bd dolt commit', then 'bd init'. #6064 bd does not restart a running dolt sql-server after an upgrade: 'bd dolt stop && bd dolt start'. #6727 a store past migration 0062 cannot merge pre-0062 history from an unpulled clone: converge on the old binary and migrate every peer before merging. #7839 a declined conflict on a git-protocol pull leaves the shared server's merge open: 'bd conflicts resolve' (fix pending in #7849). #7989 a stalled git+ssh transfer holds the embedded lock: a second Ctrl-C or a kill ends it, then kill orphaned git/ssh children (fix pending in #8066). #5433 embedded mode can stop committing while push reports success ('bd dolt commit' finds nothing to commit; a push now commits merely pending changes first, #5795, which does not help here): check 'bd history <id>' or the remote ref after pushing. #4381 an embedded run that misses its config creates a sibling default database: give worktrees a .beads/redirect and check 'bd context'. #7037 stores that crossed 0059 under 1.3.x keep over-set is_blocked: 'bd recompute-blocked'. #7283 'bd migrate schema' can leave the recorded bd version stale (proxied-server mode excepted); in server mode 'bd doctor' and 'bd doctor --check-health' report a mismatch (the schema is migrated): run 'bd migrate' (no subcommand) once per database. #3494 with no issue_prefix row 'bd create' fails: on a server-backed store insert the row with 'bd sql', then 'bd dolt commit' (embedded mode, the default, has no 'bd sql' and no non-destructive workaround yet).",
		},
	},
	{
		Version: "1.3.4",
		Date:    "2026-11-04",
		Changes: []string{
			"STABLE: first stable 1.3.4 release. Same code as 1.3.4-rc.1; only the version stamp changed. No new migration file and the embedded Dolt engine is unchanged, so upgrading from 1.3.x or 1.3.4-rc.1 is a binary swap. The 1.3.4-rc.1 entry below applies (GT_ROOT from a rig's .beads/.env is imported again). Coming from 1.3.2 or earlier, also read the 1.3.3-rc.1 SECURITY, CHANGE and UPGRADE lines. Whichever release you come from, the known issues in the 1.3.3-rc.1 entry's last UPGRADE line are not fixed in 1.3.4: the #7039 restore (#8047) is not in 1.3.4, so do not run 'bd compact' or 'bd flatten' on a clone that adopted migration 0062 by pull or bootstrap, or was cloned after it. The 1.3.2 upgrade note still applies: run 'bd recompute-blocked' once per workspace whose store crossed migration 0059 under bd 1.3.0 or later, which includes any workspace first created by bd 1.2.x or earlier (#7037).",
		},
	},
	{
		Version: "1.3.4-rc.1",
		Date:    "2026-11-04",
		Changes: []string{
			"RC: first candidate for 1.3.4, 1.3.3 plus one fix (#8118). No new migration file and the embedded Dolt engine is unchanged, so upgrading from 1.3.x is a binary swap. The 1.3.3 entries below still apply, except the GT_ROOT issue fixed here.",
			"FIX: GT_ROOT in a rig's .beads/.env is imported again (exact key only; other GT_* keys stay refused). 1.3.3 dropped it with 'beads: ignoring GT_ROOT from .beads/.env' on stderr for every bd command in a Gas City rig. Released gc could then report a failed bd command there as that notice instead of bd's --json error, and bd run in a rig without GT_ROOT exported stopped searching $GT_ROOT/.beads/formulas and loading $GT_ROOT/.beads/molecules.jsonl (#8117).",
		},
	},
	{
		Version: "1.3.3",
		Date:    "2026-11-03",
		Changes: []string{
			"STABLE: first stable 1.3.3 release. Same code as 1.3.3-rc.1; only the version stamp changed. No new migration file and the embedded Dolt engine is unchanged, so upgrading from 1.3.x or 1.3.3-rc.1 is a binary swap. The 1.3.3-rc.1 entry below applies in full: read its SECURITY, CHANGE and UPGRADE lines, including the known issues, before upgrading from 1.3.2 or earlier. The 1.3.2 upgrade note still applies: run 'bd recompute-blocked' once per workspace whose store crossed migration 0059 under bd 1.3.0 or later, which includes any workspace first created by bd 1.2.x or earlier (#7037).",
		},
	},
	{
		Version: "1.3.3-rc.1",
		Date:    "2026-11-03",
		Changes: []string{
			"RC: first candidate for 1.3.3, 1.3.2 plus security, data-loss and dependency backports (#8083). No new migration file and the embedded Dolt engine is unchanged, so upgrading from 1.3.x is a binary swap; a store from an older release still runs its pending migrations, now without restamping updated_at. The 1.3.2 upgrade note still applies: run 'bd recompute-blocked' once per workspace whose store crossed migration 0059 under bd 1.3.0 or later, which includes any workspace first created by bd 1.2.x or earlier, whichever 1.3.x release it is on now; on an unaffected workspace it changes nothing (#7037).",
			"SECURITY: .beads/.env imports only an allowlist: BEADS_*/BD_* keys other than the command keys and the credential redirects BEADS_DOLT_SERVER_HOST, BEADS_CREDENTIALS_FILE, BEADS_CENTRAL_CONFIG and BEADS_HTTP_CA_FILE, plus DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD. Every other key (credential commands, mail delegates, EDITOR/VISUAL/PAGER/BD_PAGER, BEADS_DOLT_BIN, those redirects, GITHUB_TOKEN, LINEAR_API_KEY, other DOLT_*) is ignored with 'beads: ignoring <KEY> from .beads/.env' on every command; move them to the shell environment or ~/.config/bd/config.yaml (#7879, fixes #7878). The other BD_* keys still set config values, so the file can still name an endpoint that receives credentials (BD_AI_BASE_URL, BD_DOLT_HOST): see known issue (0) below.",
			"SECURITY: 'bd mail' reads mail.delegate only from BEADS_MAIL_DELEGATE/BD_MAIL_DELEGATE or ~/.config/bd/config.yaml; 'bd config set mail.delegate' writes there, a project config.yaml or database value is ignored (a database row prints a notice), and PUT /v0/beads/config/mail.delegate returns 400. Re-run 'bd config set mail.delegate <cmd>' on each machine that uses 'bd mail' (#7879).",
			"SECURITY: remote URLs that git or ssh would read as options (a leading '-', also after git+, or an ssh:// user or host starting with '-') are refused in sync.remote, sync.git-remote, routing.*, repos.additional and federation.remote. 'bd init' stops before writing; 'bd bootstrap' does not contact the remote. reset-data and the refs/dolt/data probe pass URLs to git after '--'; beads-mcp passes values as --flag=value and ids/text after '--' (#7881, fixes #7880).",
			"SECURITY: dependency updates: go-jose v4.1.6, x/net v0.62.0 and x/* by MVS (#7925), kin-openapi v0.149.0 (#7812); release workflow uv 0.13.6 and Python 3.14.10; beads-mcp opentelemetry-api 1.45.1 (#7813), fastmcp 3.4.11 + certifi 2026.10.23 (#7814, adapted), joserfc 1.7.7, mcp 1.30.0, pyjwt 2.15.1, urllib3 2.8.0 (#7466), authlib 1.9.1, dnspython 2.9.0 on Python >=3.11. govulncheck: 2 reachable advisories -> 0; one dnspython advisory remains on Python 3.10, with no fix.",
			"FIX: a managed-local proxied server whose Dolt port another process takes first no longer reports ready against that process's listener (#7184). Readiness waits for dolt's own ready line, a taken port fails with 'dolt sql-server listener port is already in use', and a Beads-chosen port moves to a free one (up to 5 ports in all) via .beads/dolt/proxy-child.runtime-config.yaml; config.yaml is never rewritten. A hand-set port is pinned and not moved: the command fails after ~15s, usually with 'timeout waiting for proxy to become ready', and the 'listener port is already in use' error with the port and remedy is in .beads/dolt/server.log. New generated configs record the chosen port on a '# beads-chosen-listener-port' line.",
			"FIX: 'bd doctor --fix' imports issues.jsonl only into a database its repair created or found with no issues, never over a server database's live rows (#7899).",
			"FIX: 'bd compact' replays recent commits in commit_order (#6644), refuses a history whose commit dates are out of order across the cutoff (--force does not override; --dry-run reports it), and aborts with main untouched if the replay differs from main as compact read it (#8050, fixes #6645).",
			"FIX: 'bd compact' keeps writes that reach main while it runs: main moves by soft reset, working-set changes stay pending, and a commit that landed meanwhile is kept in one follow-up commit 'compact: commit changes that reached main during compaction'. If that commit fails, run 'bd dolt commit' (#8046).",
			"FIX: 'bd dolt remote reset-data' refuses a file:// remote whose directory is a git repository (bare or a checkout) instead of clearing it; replace the remote with a fresh URL (#7902, partial).",
			"FIX: 'bd doctor' Classic Artifacts cleanup (--fix, --check=artifacts --clean) deletes only what one positive-ownership plan marks safe, and never database state (*.db, SQLite files, Dolt stores, backups, or links to them); everything else is reported for review (#7828).",
			"FIX: 'bd github' sync is scoped to the configured repository: a pulled issue no longer overwrites a bead linked to another repository's same-numbered issue, push/conflict detection skip beads linked elsewhere, and a renamed or transferred repository keeps syncing (#8068, fixes #7781).",
			"FIX: schema migrations 0035/0041/0046/0047/0053 and ignored 0003/0007/0011 no longer restamp issue and wisp updated_at, including rows they only join; the guard probes columns with SHOW COLUMNS, not INFORMATION_SCHEMA. Values an earlier upgrade already stamped are not repaired (#8053, #8080, refs #5981).",
			"CHANGE: 'bd rules compact' previews unless --force; add --force to scripts that apply merges with --auto or --group. Applying backs up each source to <name>.md.backup before deleting it. JSON groups gain 'sources' (file, backup, not_carried, backed_up, deleted) and 'error'; a refused group exits non-zero (#8051, fixes #5719).",
			"CHANGE: 'bd delete' requires exact ids on preview and --force: an abbreviation, or a deleted id that begins a surviving id, is refused with 'bd delete needs the full issue id', naming the matching ids. Pass the full id (#7375).",
			"CHANGE: 'bd github' makes one extra API request per command (GET /repos/{owner}/{repo}) plus one per other same-host repository a local bead's link names, to recognize a renamed or transferred repository's former names. Beads linked under a name that lookup does not tie to the repository (the request failed, or the old name now belongs to another repository) count as another repository's: relink them with 'bd update <id> --external-ref <new-url>', or the next pull imports their issues again as new beads (#8068).",
			"UPGRADE: after a Dolt port move, the Dolt child runs with --config <root>/proxy-child.runtime-config.yaml and <root>/proxy-child.pid (field 'port'; <root> is .beads/dolt by default) and the proxy DSN carry the effective port; tools that find bd's Dolt by a --config ending in config.yaml, or read its port from config.yaml, should also accept the runtime config and read the port from proxy-child.pid, not proxy.pid (#7184).",
			"UPGRADE: known issues not fixed in 1.3.3, with workarounds. (0) Credentials (tracker tokens, AI key, BEADS_DOLT_PASSWORD) go to whatever endpoint the workspace configures, including committed .beads/config.yaml, metadata.json, a BD_* key in .beads/.env, or the replicated config table (#7886); in a clone you do not trust, check its endpoints before running bd with credentials set, or unset them. Read the Dolt host from the files first, since in server mode any bd command that opens the database ('bd config list' included) sends BEADS_DOLT_PASSWORD to it: dolt_server_host in metadata.json, dolt.host in config.yaml/config.local.yaml, BD_DOLT_HOST in .beads/.env. Then check ai.base_url (BD_AI_BASE_URL in .beads/.env) and github.url, gitlab.url, ado.url, jira.url, linear.api_endpoint in 'bd config list'. Fixed on main by #7887. (1) Server mode where the Dolt server bd connects to does not serve .beads/dolt but .beads/dolt/<db> still holds a database: push/pull use that copy, and 'bd dolt push --force' or reset-data can replace the remote with it; move the copy out of .beads/dolt first. (2) 'bd dolt remote reset-data' through a sql-server can leave the remote empty: restart the Dolt server right before running it; if a reset already emptied the remote, restart and re-run 'bd dolt remote reset-data <name> --yes'; never delete refs/dolt/data by hand. (3) Clones that adopted migration 0062 by pull or bootstrap, or were cloned after it, start with an empty events table (#7039); the restore (#8047) is on main and NOT in 1.3.3, so do not run 'bd compact' or 'bd flatten' on such a clone until you run a release that includes #8047.",
		},
	},
	{
		Version: "1.3.2",
		Date:    "2026-10-23",
		Changes: []string{
			"STABLE: first stable 1.3.2 release. Same code as 1.3.2-rc.3; only the version stamp changed. No schema migration, so upgrading from 1.3.1 or any 1.3.2 RC is a binary swap. The 1.3.2-rc.3, rc.2 and rc.1 entries below all apply; after upgrading from bd <=1.3.0, run 'bd recompute-blocked' once per workspace (#7037).",
		},
	},
	{
		Version: "1.3.2-rc.3",
		Date:    "2026-10-23",
		Changes: []string{
			"RC: third candidate for 1.3.2, rc.2 plus three fixes and security bumps, with no schema migration, so upgrading from 1.3.1 or an earlier 1.3.2 RC is a binary swap. The rc.1 upgrade note still applies: after upgrading from bd <=1.3.0, run 'bd recompute-blocked' once per workspace (#7037).",
			"FIX: a least-privilege Dolt user (EXECUTE on dolt_add/dolt_commit only) can write again: the no-op DOLT_CHECKOUT on fresh connections is skipped when the session is already on the branch (#7322).",
			"FIX: bd export --all no longer stalls on workspaces with many wisps: bulk readers read at most 200 ids per IN list, and a repeated id is read once (#6444, #7785).",
			"FIX: bd purge --limit N without --force now suggests a --force command that keeps --limit, and a negative --older-than overflow is refused (#7540).",
			"SECURITY: builds with Go 1.26.10 (eMudhra CA distrust); x/net v0.60.0, x/crypto v0.57.0, grpc v1.83.2, thrift v0.24.0.",
		},
	},
	{
		Version: "1.3.2-rc.2",
		Date:    "2026-10-10",
		Changes: []string{
			"RC: second candidate for 1.3.2, rc.1 plus one fix, with no schema migration, so upgrading from 1.3.1 or 1.3.2-rc.1 is a binary swap. The rc.1 upgrade note still applies: after upgrading from bd <=1.3.0, run 'bd recompute-blocked' once per workspace (#7037).",
			"FIX: the post-commit blocked-state recheck publishes its Dolt commit after its own transaction commits (#7030, backport of #6876). Minted inside the transaction, DOLT_ADD staged issues from the BEGIN-time root and could write concurrently committed rows back to their old values while unblocking writes raced. A failed trailing commit now counts as post_tx_commit_dropped instead of a recheck failure.",
		},
	},
	{
		Version: "1.3.2-rc.1",
		Date:    "2026-10-05",
		Changes: []string{
			"RC: first candidate for 1.3.2, a patch on top of 1.3.1 with no schema migration, so upgrading from 1.3.1 is a binary swap.",
			"UPGRADE: after upgrading from bd <=1.3.0, run 'bd recompute-blocked' once per workspace (#7037). Migration 0059 (first shipped in 1.3.0) recomputes is_blocked with a recursive query whose parent-child filter is dropped by a Dolt query-planner bug on Dolt servers older than 2.4.0 and on the embedded engine (dolthub/dolt#11886). Blockedness then spreads across relates-to, discovered-from, tracks and other edges, and unblocked beads silently vanish from 'bd ready'. The flag is stored, so the damage persists until recomputed. This includes a workspace now on 1.3.1 that was first created by 1.2.x or earlier. The command is idempotent and reports rows_corrected.",
			"FIX: 'bd purge' keeps every closed bead in a chain above a live bead, not just the one a live bead points at directly (#7031). A closed root over a closed child over an open grandchild used to lose its root, orphaning the rest; --wisps-plane retention sweeps hit this.",
			"FIX: auto-backup records the Dolt commit read before the sync as its watermark (#7032). A commit landing during the sync used to be recorded as backed up although the snapshot lacked it, and auto-backup then reported 'no changes' until HEAD moved again.",
		},
	},
	{
		Version: "1.3.1",
		Date:    "2026-09-30",
		Changes: []string{
			"STABLE: first stable 1.3.1 release. Same code as 1.3.1-rc.2; only the version stamp changed. No schema migration, so upgrading from 1.3.0 or any 1.3.1 RC is a binary swap. Coming from 1.3.0, the 1.3.1-rc.2 and 1.3.1-rc.1 entries below both apply; read the [1.3.1-rc.2] upgrade notes in CHANGELOG.md.",
		},
	},
	{
		Version: "1.3.1-rc.2",
		Date:    "2026-09-29",
		Changes: []string{
			"RC: second candidate for the 1.3.1 patch line. Still no schema migration, so upgrading from 1.3.0 or 1.3.1-rc.1 is a binary swap. The 1.3.1-rc.1 entry below still applies.",
			"NEW: on a proxied-server workspace whose Dolt server bd runs (managed-local, the default), 'bd backup init/sync/status/restore/remove' now work, and 'backup.enabled=true' turns on auto-backup (default stays OFF). On an external or team-server proxied topology the family stays refused with 'proxy.backup.unsupported' and \"reason\": \"design\". Proxied refusals now carry a 'reason' field ('design' or 'unimplemented'). A per-workspace '.beads/backup.lock' serializes backups: 'bd backup sync' fails after 5s if another backup is running.",
			"NEW: 'bd purge --wisps-plane --older-than <age> --force [--limit N] --json' can replace a raw DELETE FROM wisps retention step. With --limit it purges oldest-closed first and reports 'remaining' and 'has_more'; loop while has_more is true.",
			"CHANGE: 'bd purge' ALWAYS keeps a closed bead that a not-done bead depends on through parent-child, tracks or blocks, and reports the count as 'live_dependent_skipped'. There is no flag to disable it.",
			"CHANGE: '--older-than' on 'bd purge' and 'bd prune' takes hour values exactly: '12h' no longer rounds up to a day and '36h' no longer floors to one, so 'bd prune --older-than 12h' now deletes rows closed 12-24 hours ago. Day values (7, 7d, 2w) are unchanged; a value too large to represent is refused.",
			"CHANGE: 'bd show --watch <id>' works under --proxied-server, and on both routes a watch whose id cannot be found exits 1 instead of 0.",
			"CHANGE: 'bd sql' classifies statements with the SQL parser. Proxied CTE queries ('WITH ... AS (...) SELECT') return their rows instead of 'OK, 0 rows affected', and CALL result sets are printed. In direct server mode a multi-statement write, or a write the parser cannot classify, prints 'OK' / {\"status\":\"ok\"} instead of 'OK, N rows affected' / {\"rows_affected\":N}. 'bd sql --readonly' refuses statements it cannot parse (e.g. PRAGMA).",
			"CHANGE: 'bd types' lists exactly what 'bd create --type' accepts, with a new 'System types' section and an additive 'system_types' JSON field. A failure to read custom types now fails 'bd types', 'bd create --graph' and 'bd config set storage-class.*' instead of meaning 'no custom types'.",
			"CHANGE: an explicit BEADS_DIR is authoritative. Point it at the .beads directory itself: a BEADS_DIR naming a project root, or a .beads that does not exist yet, now fails with 'no beads database found' instead of resolving to the nearest workspace above the current directory. 'bd init' initializes the named directory.",
			"CHANGE: 'bd close' with several ids exits non-zero when any id fails to close (the rest still close). With --json, a summary naming the failed ids goes to stderr.",
			"CHANGE: an unflagged piped 'bd query' is no longer capped at 50 rows; it follows the 'bd list' limit policy.",
			"CHANGE: on a proxied workspace, dolt.auto-commit=batch/off now defers Dolt history commits and 'bd dolt commit' is supported as the flush point. Explicit commit points ('bd batch', 'bd mol bond/pour/squash', 'bd mol wisp create') still commit. The default 'on' is unchanged.",
			"CHANGE: 'bd ready' and 'bd list --ready' include issues whose custom status is in the 'active' category; 'bd list --status <s> --ready' honors --status; bare 'bd list --wisp-type' is refused (use --include-ephemeral); 'bd doctor' warns about a missing .beads/dolt-server-config.yaml gitignore pattern until 'bd doctor --fix'.",
			"CHANGE: on a proxied-server workspace or under 'bd serve', opening a store against an unreachable Dolt server retries for up to ~40s before failing, instead of failing at once.",
			"FIX: two blockers of one dependent removed at the same time (parallel closes, a close racing 'bd dep remove' or a delete) no longer leave the dependent stuck blocked and hidden from 'bd ready' (#6716), on every store route including --proxied-server.",
			"FIX: a proxy whose Dolt backend exits cleanly now retires, so the next command starts a fresh one; 'bd dolt status' reports it as not serving.",
			"FIX: a server workspace with an empty .beads/dolt is no longer refused as a legacy workspace; 'bd init' writes the version marker.",
			"FIX: the smart migrate gate no longer auto-migrates a clone whose data is behind its remote. It stops with 'run bd dolt pull, then retry', and 'bd dolt pull' works from that state.",
			"FIX: deleting or purging a wisp no longer orphans wisp_dependencies, wisp_labels, wisp_events, wisp_comments or wisp_child_counters rows on stores without the wisp foreign keys (existing orphans are not cleaned). A clone missing its dolt-ignored events tables recreates them on open.",
		},
	},
	{
		Version: "1.3.1-rc.1",
		Date:    "2026-09-16",
		Changes: []string{
			"RC: first candidate for the 1.3.1 patch line, on top of 1.3.0. It carries fixes only — no schema migration, so upgrading from 1.3.0 is a binary swap. If you are coming from 1.2.2 or earlier, the [1.3.0] entry below still describes everything you meet, including the migration and backup notes; read it first.",
			"CHANGE: 'bd dolt start' on a PROXIED workspace is now a typed refusal with code 'proxy.dolt_start.conflict' instead of starting a second sql-server over the proxy's own data directory. It previously either stranded ordinary bd commands on 'invalid connection' or adopted the proxy's dolt child into bd's classic PID/port records, leaving two managers for one process. The proxy owns its backend's lifecycle: it starts on demand, and 'bd dolt stop' shuts it down. Direct-server and embedded workspaces are unaffected.",
			"CHANGE: 'bd dolt status --json' changes shape on a proxied workspace. It now reports the proxy and its dolt backend separately — {\"mode\": \"proxied-server\", \"running\": <proxy up>, \"proxy_pid\", \"proxy_port\", \"backend_managed\", \"backend_running\", \"backend_pid\", \"backend_port\", \"backend_endpoint\", \"idle_timeout\", \"root\"} — instead of the always-false {\"running\": false, \"pid\": 0, \"port\": 0} it emitted by reading a PID file proxied mode never writes. 'pid' and 'port' are gone, replaced by the proxy_*/backend_* pairs. 'running' now describes the proxy, the endpoint every bd command connects through, so it is usually true where it used to be always false; 'backend_managed' is false on external proxied topologies, where 'backend_endpoint' names the server bd does not manage. A script parsing the old payload changes behavior on upgrade.",
			"FIX: a dotted config key now round-trips — what 'bd config set' writes is what 'bd config get' and bd's own readers find. Setting a key like 'sync.remote' or 'dolt.host' into a config.yaml with no matching section used to append a top-level key whose NAME contained the dot, which Viper finds and the direct reader GetStringFromDir does not; 'bd init --remote' in a fresh workspace was the ordinary way in, recording a remote no reader could locate. Dotted keys are written nested now, an existing flat spelling is migrated, and 'bd config unset' removes the nested form (it only ever matched the flat one, so unsetting 'sync.remote' silently left the remote live).",
			"CHANGE: writing a dotted key nested has a consequence outside bd — 'bd config set <dotted.key>' DELETES a flat top-level key of the same literal name. Writing 'dolt.host' into a file that already carries a top-level 'dolt.host: \"10.0.0.1\"' removes that entry and re-emits the value under 'dolt:'; only the key being written is touched. .beads/config.yaml is not exclusively bd's, so an external tool that both writes AND reads flat dotted keys there stops seeing any value bd migrates this way. Realistic collisions are 'dolt.*', 'export.auto', and 'backup.enabled'. If that tool re-adds its flat key the file carries both spellings and bd's own readers disagree: Viper-backed reads ('bd config get', and the dolt.auto-start lookup on store open) return the FLAT value while GetStringFromDir returns the NESTED one, so a 'bd config set' can be shadowed by a stale flat entry. Tracked as #6594; until it lands, let the other tool own its keys, or check .beads/config.yaml for a duplicated key after running 'bd config set'.",
			"CHANGE: two config writes that used to exit 0 now exit 1, because both produced a value no reader could see — setting a dotted key under a parent that already holds a scalar ('sync: enabled', then 'bd config set sync.remote'), and setting one in a file whose top level is not a mapping.",
		},
	},
	{
		Version: "1.3.0",
		Date:    "2026-09-15",
		Changes: []string{
			"RELEASE: first tested release off main since the 1.1 line. v1.2.2 shipped the v1.1.2 tree, so a v1.2.2 user gets the 1.2.1 changes AND the 1.3.0 changes in one step; read the [1.3.0] AND [1.2.1] sections of CHANGELOG.md. 'bd upgrade review' prints exactly the entries between your previous version and this one — prefer it to 'bd info --whats-new', which dumps the whole release history.",
			"MIGRATION: on an embedded/local store the first invocation auto-migrates from schema v53 to v66 in place. That is ~28 migrations, not 13: the main series runs 0054->0066, then the clone-local series runs 0012->0026 through the same printer, so the counter VISIBLY RESTARTS partway through. That is not a loop — let it finish. Two passes rewrite rows, so the first command is noticeably slower; it is crash-resumable, do not interrupt it. Progress prints per step on stderr only when stderr is a terminal — a silent CI upgrade is not a stuck one.",
			"SHARED SERVER: a shared Dolt sql-server is NEVER auto-migrated (#5920, #6048) — migrating promotes the schema for every connected client at once, so it waits for explicit consent via 'bd migrate schema' (add --global for the shared global database). Upgrade every client of that server FIRST; between upgrade and consent, upgraded clients read normally and their writes are refused with guidance. If the shared server also has a Dolt remote, use 'bd migrate --force' from exactly one machine, then 'bd dolt push'.",
			"BACKUP: back up BEFORE installing, with your OLD binary. Under 1.3.0 'bd export' triggers the migration before exporting, so a snapshot taken afterwards cannot protect you against the migration going wrong. Old binary: 'bd dolt push' (remote-backed stores) then 'bd export --all -o .beads/backup/pre-1.3.0.jsonl'. For a Dolt-native snapshot use 'bd backup init <path>' then 'bd backup sync' — bare 'bd backup' is a command group that prints help and takes NO backup. Remote-backed stores stay gated after install; one designated clone migrates and pushes.",
			"UPGRADE: after migrating, older co-resident binaries REFUSE the store (forward schema-skew guard), so every client sharing a store must be upgraded together. Check with 'which -a bd' and restart any long-running 'bd serve'. Rollback is a schema-cursor rollback: https://beads.gascity.com/recovery/accidental-1-2-1-release",
			"BREAKING (highlights, not the full set — read the [1.2.1] CHANGELOG section too): 'bd update -s <done-status>' enforces close policy (override with --force); 'bd search' includes closed by default (narrow with --status open); the no-ID last-touched fallback on update/close is interactive-only; 'bd human list' hides done/frozen/pinned and validates --status; 'bd dolt push'/'bd sync' no longer adopt a git-origin-derived Dolt remote without consent; an explicitly configured Dolt port outranks BEADS_DOLT_PORT; and actor matching decodes an exact '--' run to '/'.",
			"BREAKING: 'bd --readonly serve' is now REFUSED instead of binding a writable server, so a scripted read-only server does not come back up after this upgrade — drop the flag. 'bd config list' and GET /v0/beads/config no longer enumerate the kv. plane where 'bd remember' memories live (use 'bd kv'/'bd remember'; scripts get empty output, not an error). The published backend package drops OrphanHandling and issueops.CheckOrphan, so a Go consumer naming them no longer compiles.",
			"BREAKING: the CPU profiling flag is now --cpu-profile; the old --profile spelling is gone with no alias and fails as an unknown flag.",
			"CHANGE: migration 0061 rekeys every events/comments/snapshot/compaction-snapshot row to a content-derived (UUIDv5-over-SHA-256) id, once per clone, on the first open after upgrade. Ids captured before the upgrade will not resolve afterwards.",
			"CHANGE: migration 0062 moves the events audit table to the clone-local plane — events keep full local durability and 'bd history <id> --events' still reads them, but they no longer replicate on push or pull.",
			"CHANGE: the interactions.jsonl audit sidecar is opt-in (audit.enabled defaults false, or BD_AUDIT_ENABLED=1); use 'bd history <id> --events' instead. Auto-backup now defaults OFF under a Dolt sql-server (embedded is unchanged); set backup.enabled explicitly to override.",
			"CHANGE: 'bd import' now ERRORS on a redirected stdin with no source argument instead of importing the default JSONL — use 'bd import -' or name the file. 'bd hooks install --chain/--force' are accepted no-ops; marker sections always preserve non-bd hook content.",
			"FIX: 'bd purge'/'bd prune' select candidates by tier (#5995), so typed wisps minted before the ephemeral column are reachable again — the first purge after upgrade may clear considerably more than usual.",
			"NEW: a two-level cooperative gate writes *.gate.lock files beside .beads and beside the Dolt physical root (e.g. .beads/embeddeddolt.gate.lock). They are flock names, never deleted; 'bd doctor --fix' adds the *.gate.lock* gitignore pattern.",
		},
	},
	{
		Version: "1.3.0-rc.2",
		Date:    "2026-09-05",
		Changes: []string{
			"RC: candidate for the 1.3.0 line, carrying three server-mode fixes reported against rc.1; the [1.3.0] entry below still describes everything a 1.2.2 user meets, including the migration and backup notes — read it first.",
			"FIX: an env-pointed Dolt sql-server (BEADS_DOLT_SERVER_PORT) is classified shared, not owned, so the #5920/#6048 shared-store consent gate runs instead of being bypassed. Before this, bd migrated the shared database in place and exited 0, and older co-resident clients were then hard-refused with a schema version mismatch (#6118).",
			"FIX: a config.yaml server-mode workspace (dolt.mode: server, no metadata.json) is no longer misread as a legacy workspace — the guard resolves mode through the IsDoltServerMode precedence chain, and a .local_version witness naming bd 1.0 or later vetoes the legacy verdict in every mode (#6119).",
			"FIX: a metadata-less server-mode workspace no longer opens a phantom .beads/embeddeddolt database that answered 'bd list' with a false-empty exit 0; substitution gates on IsDoltServerMode and honors BEADS_DOLT_SERVER_MODE (#6120).",
			"CHANGE: 'bd ready --claim' under --proxied-server now refuses a --max-rows/BEADS_MAX_ROWS cap instead of silently dropping it; --claim is no longer exempt. Agent rigs that set the cap globally must unset it for proxied 'bd ready --claim'. Direct mode is unchanged.",
		},
	},
	{
		// Keyed so an rc.1 tester upgrading to rc.2 gets the rc.2 digest
		// above instead of the whole release history: getVersionsSince
		// returns every entry when it cannot find the previous version.
		Version: "1.3.0-rc.1",
		Date:    "2026-08-31",
		Changes: []string{
			"RC: first candidate for the 1.3.0 line. Everything a 1.2.2 user meets on the way here — the in-place schema migration, the shared-server consent gate, the backup ordering, and the breaking changes — is described in the [1.3.0] entry below; read it first.",
		},
	},
	{
		Version: "1.2.2",
		Date:    "2026-08-15",
		Changes: []string{
			"RELEASE: v1.2.2 re-releases the tested 1.1 line (identical code to v1.1.2) to supersede the accidental, untested v1.2.0/v1.2.1; 1.2.x-only features (leases, events journal, sync federation, HTTP API server, provenance) are not included.",
			"RECOVERY: if v1.2.1 already migrated a database to schema v65, the v1.2.2 binary refuses with a schema version mismatch; see https://beads.gascity.com/recovery/accidental-1-2-1-release — recommended fix is rolling the schema_migrations cursor back to v53, stopgap is BD_IGNORE_SCHEMA_SKEW=1.",
			"GO: go.mod retracts v1.2.1/v1.2.0/v1.1.1 so 'go install ...@latest' resolves to v1.2.2.",
		},
	},
	{
		Version: "1.2.1",
		Date:    "2026-08-11",
		Changes: []string{
			"MIGRATION: first open with this binary runs migration 0062 (events -> dolt_ignored storage, bd-red8u): a one-time four-phase self-committing flip that removes per-event dolt commit churn. Expect one slower first invocation per clone; do not interrupt it.",
			"NEW: `bd sync` — the federation loop (export, commit, pull, import, push) as one verb.",
			"NEW: `--brief` on `bd list` / `bd ready --json` and the HTTP listings — omits free-form text fields (~93% smaller payloads on large stores); fields are omitted without a marker, so only the caller that passed the flag knows rows are partial.",
			"BEHAVIOR: expired dated defers now AUTO-WAKE on ready-front reads and claims (#5386) — a lapsed `--defer` no longer hides an issue forever; stale defers surface on the next `bd ready`.",
			"PERF: telemetry no longer costs startup time on every invocation (#5646), and the queued-events dir is bounded (7d TTL + drop-oldest caps, #5660) — a backlogged ~/.beads/eventsData self-prunes.",
		},
	},
	{
		Version: "1.1.2",
		Date:    "2026-07-26",
		Changes: []string{
			"FIX: the v53 aux row re-key no longer aborts the migration on dolt#11131 encoding drift ('invalid hash length' panic); drifted tables are skipped with a warning, recorded clone-locally, and retried on later passes instead of leaving the database unopenable (#4380).",
		},
	},
	{
		Version: "1.1.0",
		Date:    "2026-07-04",
		Changes: []string{
			"STABLE: first stable 1.1.x release; includes the rc.1 and rc.2 cross-clone migration-safety work plus post-rc.2 recovery fixes.",
			"UPGRADE: back up with bd export --all before migrating older or remote-backed databases; the upgrade docs now carry the stable 1.1.0 recipes.",
			"FIX: failed v53 migrations can self-heal on the next open, including wisp_dependencies split-column drift and dirty snapshot tables left by a half-applied pass (#4555, #4558).",
			"FIX: bd dolt commit and bd vc commit can commit a dirty embedded working set that is blocking a pending schema migration; after that, bd migrate can proceed (#4566, #4567).",
			"NEW: the state-aware remote-migrate gate is enabled by default; safe first-mover migrations proceed, while remote-ahead or content-skew cases still stop for adoption or human review (#4516).",
		},
	},
	{
		Version: "1.1.0-rc.2",
		Date:    "2026-07-02",
		Changes: []string{
			"RC: fixes the two upgrade-breaking migration regressions reported against rc.1 (#4502, #4534); back up with bd export --all before migrating a remote-backed database.",
			"FIX: the v53 migration no longer fails with Unknown column on databases whose issues table predates the rig/agent columns; the runner repairs the drift before applying (#4502).",
			"FIX: an orphaned child_counters row no longer bricks every bd create after the fk_counter_parent constraint returned; a clone-local cleanup migration heals affected databases automatically (#4534).",
			"FIX: old binaries fail fast on writable opens of a schema-newer database instead of proceeding blind (#4531).",
			"NEW: the remote-migrate gate is state-aware and agent-safe — provably safe migrations auto-resolve; risky states still require BD_ALLOW_REMOTE_MIGRATE=1 by the designated migrator (#4515, #4516).",
			"UPGRADE: the upgrade guide now carries a validated remote-backed / multi-clone recipe with a pre-migrate backup step (#4514).",
		},
	},
	{
		Version: "1.1.0-rc.1",
		Date:    "2026-06-23",
		Changes: []string{
			"RC: v1.0.5 was pulled from the default release path after #4259; this candidate carries the cross-clone data-safety fixes for validation before stable promotion.",
			"UPGRADE: For multiple clones sharing one Dolt remote, sync every clone before upgrading, designate one machine to migrate and push, then upgrade/pull the remaining clones before doing tracked work.",
			"NEW: bd refuses silent in-place schema migrations on existing remote-backed databases unless BD_ALLOW_REMOTE_MIGRATE=1 is set by the designated migrator.",
			"NEW: schema_migrations records per-migration content hashes, and bd doctor reports migration-content skew against the cached remote-tracking ref.",
			"FIX: dependencies and wisp_dependencies now use deterministic natural-key-derived IDs, with migration 0050 rekeying existing rows and same-edge pull conflicts auto-resolved when only audit columns differ.",
			"FIX: Dolt primary-key merge refusals are classified with recovery guidance instead of surfacing only a raw Error 1105.",
		},
	},
	{
		Version: "1.0.5",
		Date:    "2026-05-28",
		Changes: []string{
			"CHANGE: dependencies.depends_on_id is now a STORED generated column — writes must target exactly one of depends_on_issue_id/depends_on_wisp_id/depends_on_external (enforced by ck_dep_one_target); inserting into depends_on_id fails. Migrations 0041–0042 are intentionally irreversible (restore from a prior Dolt commit to roll back).",
			"CHANGE: JSONL auto-export and auto-staging are now opt-in — set export.auto=true and export.git-add=true to keep the old behavior. Dolt is the canonical store; use bd dolt push/pull for sync and bd backup for restorable backups.",
			"CHANGE: Foreign keys with ON DELETE/UPDATE CASCADE now span issue and wisp tables, so parent delete/rename cascades automatically.",
			"NEW: dolt.mode config key (server|embedded) with validation; bd init warns on ambiguous configs and hard-fails when dolt.host/dolt.port are set without server mode.",
			"NEW: forward schema-skew guard hard-fails when a binary opens a database migrated to a newer schema than it understands.",
			"NEW: bd list --skip-labels toggle; bd show --json count-only details with opt-in streamed payloads.",
			"FIX: bd close supports per-id reasons and idempotent re-close; bd create --defer <future> creates a deferred issue; bd create commits labels atomically.",
			"FIX: migrations run on a connection with no read timeout; duplicate migration version numbers hard-fail instead of silently under-applying.",
		},
	},
	{
		Version: "1.0.4",
		Date:    "2026-05-07",
		Changes: []string{
			"NEW: bd init-safety plus --reinit-local/--discard-remote make remote-history destructive init paths explicit, with stable refusal exit codes 10/11/12",
			"CHANGE: bd init --force is now local-only and deprecated in favor of --reinit-local; use --discard-remote only when intentionally replacing remote Dolt history",
			"CHANGE: beads.OpenBestAvailable now returns (Storage, error); SDK callers must drop the removed Unlocker return value",
			"FIX: bd close now uses routed ID resolution in contributor auto-routing workspaces, matching show/update behavior",
			"FIX: Dolt-in-git internal refs/dolt/data pushes skip git hooks to avoid hook recursion",
			"FIX: release workflow and packaging paths hardened for the v1.0.4 release attempt, including checked-in formula adoption and pure-Go test helper coverage",
		},
	},
	{
		Version: "1.0.3",
		Date:    "2026-04-24",
		Changes: []string{
			"FIX: go install @latest — new release tag removes the go.mod replace directives that made v1.0.1 and v1.0.2 uninstallable via go install",
			"FIX: npm macOS installs — release archives are flat so npm postinstall finds the bd binary at the archive root",
			"FIX: Windows install — make install removes stale extensionless bd before installing bd.exe so old binaries do not shadow the new executable",
			"FIX: Windows test portability and embedded pre-commit export cwd handling",
		},
	},
	{
		Version: "1.0.2",
		Date:    "2026-04-15",
		Changes: []string{
			"FIX: npm publish — updated npm-package/package.json URLs (repository, bugs, homepage) from steveyegge/beads to gastownhall/beads so sigstore provenance validation accepts the artifact (v1.0.0 and v1.0.1 npm publishes failed E422 on provenance verification)",
		},
	},
	{
		Version: "1.0.1",
		Date:    "2026-04-15",
		Changes: []string{
			"NEW: bd batch — atomic multi-operation transactions across create/update/close/dep",
			"NEW: bd config drift / bd config apply — detect and reconcile config drift across yaml, git, and database",
			"NEW: bd config show — unified provenance view for effective config values",
			"NEW: started_at timestamp on issues (recorded when first entering in_progress)",
			"NEW: Selective sync — --issues flag, push/pull subcommands, --parent port across trackers",
			"NEW: Pool metrics telemetry for shared-server connection pool diagnosis",
			"NEW: OpenBestAvailable public API for library consumers",
			"NEW: az:// (Azure Blob Storage) recognized as Dolt remote URL scheme",
			"NEW: BEADS_DOLT_READY_TIMEOUT env var to override 10s waitForReady timeout on slow hardware",
			"CHANGE: Auto-export enabled by default — export.path defaults to issues.jsonl, git-add on",
			"CHANGE: gms_pure_go by default — ICU linkage dropped from test/install helpers and release binaries",
			"FIX: Worktree-aware path resolution across hooks, doctor, config validate, bootstrap, reset, rename-prefix, formula search",
			"FIX: Schema migration conflict and wisp-tables-missing-after-bootstrap-clone",
			"FIX: bd mol bond now detects transitive dependency cycles",
			"FIX: bd dep add/remove allows cross-prefix dependency targets",
			"FIX: bd dolt pull nil-pointer panic in embedded mode",
			"FIX: bd list truncation hint shown in all output modes; --watch hierarchy ordering stable",
			"FIX: bd update --defer correctly sets status=deferred",
			"FIX: Remote URL validation hardened at config parse time (security)",
			"FIX: GitLab issue link dependencies now imported during sync pull",
			"FIX: SQLite-era JSONL migration preserves dependencies and labels",
			"FIX: MCP workspace discovery detects Dolt-backed projects",
			"FIX: go install on Windows (ICU header dependency removed)",
		},
	},
	{
		Version: "0.63.3",
		Date:    "2026-03-29",
		Changes: []string{
			"NEW: Embedded Dolt is now the default storage backend — no separate server needed",
			"NEW: bd create --graph for batch issue creation from dependency graphs",
			"NEW: Multi-project/team sync for Linear, Jira, and ADO",
			"NEW: Notion sync reimplemented on REST data sources",
			"NEW: GitLab group-level issue sync",
			"NEW: Top-level command aliases (comment, assign, tag, link, priority)",
			"NEW: Storage API expansion — ListWisps, MergeSlot, ReopenIssue, and more",
			"CHANGE: Backup system simplified — git-based backup removed, Dolt-native only",
			"CHANGE: Dolt writeRetryTx auto-retries on serialization errors",
			"FIX: Init git cache reset prevents stale embedded refs",
			"FIX: CWD .beads/ priority over git-worktree resolution",
			"FIX: Epic closure correctly includes wisp children",
			"FIX: Prefix routing for edit, reopen, and delete commands",
			"FIX: ADO/Jira custom type_map no longer silently ignored",
		},
	},
	{
		Version: "0.62.0",
		Date:    "2026-03-21",
		Changes: []string{
			"NEW: Custom status categories (active/wip/done/frozen) control bd ready and bd list behavior",
			"NEW: bd statuses command lists all statuses with icons and categories",
			"NEW: bd note command for quick note appending",
			"NEW: Audit logging of status changes to interactions.jsonl",
			"NEW: --exclude-type flag for bd ready and bd list",
			"NEW: Azure DevOps integration (bd ado sync/status/projects)",
			"NEW: Memories included in export/import round-trip",
			"CHANGE: BEADS_ACTOR replaces BD_ACTOR as primary env var",
			"CHANGE: ServerMode enum consolidates Dolt server ownership inference",
			"CHANGE: Internal GT-specific concepts removed — beads is now standalone",
			"FIX: Windows Dolt lifecycle — stale state files, false stop warnings",
			"FIX: Hook preservation — all hooks preserved on core.hooksPath override",
			"FIX: Shim timeout 30s→300s — chained hooks no longer killed prematurely",
			"FIX: GetNextChildIDTx broken SQL CAST for non-numeric IDs",
			"FIX: Credential key added to project-root .gitignore",
			"FIX: Concurrent initSchemaOnDB serialized with GET_LOCK",
			"FIX: External Dolt servers no longer killed by KillStaleServers",
		},
	},
	{
		Version: "0.61.0",
		Date:    "2026-03-15",
		Changes: []string{
			"NEW: --no-history flag separates Dolt commit skipping from GC eligibility",
			"NEW: --claim-next on close auto-claims next ready issue",
			"NEW: Auto-detect beads database on git origin during init/bootstrap",
			"NEW: Install checksum verification (SHA256)",
			"NEW: --exclude-type for wisp GC, --type filter for wisp list",
			"NEW: Jira pull_jql config for custom JQL filters",
			"CHANGE: Prime SSOT — versioned hash-based markers, profile support, staleness detection",
			"CHANGE: Formula extends merges child steps by ID instead of appending",
			"CHANGE: Circuit breaker keyed on host:port, not port only",
			"CHANGE: Backup export/restore scoped by project prefix",
			"FIX: Embedded Dolt CI — stale noms LOCK cleanup, test fixes",
			"FIX: Port-0 circuit breaker poisoning prevention",
			"FIX: KillStaleServers scoped to repo, port resolution chain fix",
			"FIX: Doctor fingerprint, auto-start, runtime detection fixes",
			"FIX: Credential key moved to .beads/ (no ghost directories)",
			"FIX: UUID primary keys for federation-safe events/comments",
		},
	},
	{
		Version: "0.60.0",
		Date:    "2026-03-12",
		Changes: []string{
			"NEW: bd bootstrap executes recovery actions directly (hands-free repair)",
			"NEW: bd context command for safe-first error guidance",
			"NEW: bd help --list and --doc for CLI doc generation",
			"NEW: bd done alias for bd close; bd done <id> <message> for inline close reason",
			"NEW: --design-file flag for reading design from files",
			"NEW: --destroy-token for safe non-interactive re-init (GH#2497)",
			"NEW: GitHub Issues tracker plugin integration (GH#2373)",
			"NEW: Global ~/.config/beads/PRIME.md fallback (GH#2330)",
			"NEW: Shared Dolt server mode for multi-repo/agent setups (GH#2416)",
			"NEW: Ephemeral port allocation replaces hash-derived Dolt ports (GH#2415)",
			"NEW: Epic close guards with merge re-parenting and progress display",
			"NEW: bd search searches external_ref field (GH#2494)",
			"NEW: JSON-aware error output with JSONL schema validation (GH#2499)",
			"NEW: ai.api_key config fallback for ANTHROPIC_API_KEY",
			"CHANGED: Dolt ports are now OS-assigned ephemeral (no more collisions)",
			"CHANGED: Auto-push state moved to local file (prevents metadata merge conflicts)",
			"CHANGED: Charm glamour v2 and huh v2 upgrades",
			"CHANGED: Final daemon and idle monitor infrastructure removal",
			"FIX: Dolt journal corruption — KillStaleServers inside flock (GH#2430)",
			"FIX: Dolt config corruption from stale working set (GH#2455)",
			"FIX: Auto-commit before pull prevents merge errors (GH#2474)",
			"FIX: DOLT_PULL wrapped in explicit transaction (GH#2501)",
			"FIX: bd dolt remote operates on correct directory (GH#2306)",
			"FIX: Metadata merge conflicts auto-resolved on pull (GH#2466)",
			"FIX: bd list --json no longer ignored when --tree defaults to true",
			"FIX: bd doctor --fix regenerates missing metadata.json (GH#2482)",
			"FIX: bd init blocked from creating DB on wrong server (GH#2336)",
			"FIX: Worktree hooks use absolute core.hooksPath (GH#2414)",
			"FIX: BEADS_DIR stabilized from detached worktrees",
			"PERF: Close-time template subgraph loading speed improvement (GH#2458)",
			"NEW: Config-driven metadata schema enforcement",
			"NEW: --metadata for bd create, --set-metadata/--unset-metadata for bd update",
			"NEW: PreToolUse hook blocks interactive cp/mv/rm prompts",
			"NEW: Self-managing Dolt server (port collision, idle monitor, crash watchdog)",
			"NEW: bd dolt remote add/list/remove commands",
			"NEW: Auto-push to Dolt remote with 5-minute debounce",
			"NEW: Per-worktree .beads/redirect override",
			"NEW: Counter mode (issue_id_mode=counter) for sequential IDs",
			"NEW: Auto-migrate SQLite to Dolt on first bd command",
			"NEW: Label inheritance — children inherit parent labels",
			"NEW: Jira V2 API support",
			"NEW: Linear Project sync support",
			"FIX: Shadow database prevention — no more silent CREATE DATABASE",
			"FIX: Reparented child no longer appears under old parent",
			"FIX: Dolt port resolution uses ephemeral port (not hardcoded 3307)",
			"FIX: Doctor checks respect dolt-data-dir config",
			"FIX: UUID primary keys replace AUTO_INCREMENT (federation-safe)",
			"FIX: Windows compatibility (Makefile, connectex, doltserver)",
			"FIX: Batch SQL IN-clause queries prevent query explosion",
			"FIX: Conditional-blocks deps evaluated in readiness checks",
			"FIX: Migration safety — verify DB target, deduplicate, spot-check data",
			"PERF: Test parallelization — storage 3.5x, protocol 3x faster",
			"PERF: Branch-per-test isolation — doctor tests 44s → 12s",
		},
	},
	{
		Version: "0.59.0",
		Date:    "2026-03-05",
		Changes: []string{
			"NEW: bd list --tree is now the default display mode",
			"NEW: bd doctor detects fresh clone state on Dolt server",
			"NEW: bd init distinguishes server-reachable from DB-exists",
			"NEW: bd setup includes OpenCode recipe",
			"NEW: bd doctor warning suppression via config",
			"CHANGED: Daemon infrastructure fully removed — bd is purely CLI-driven",
			"CHANGED: Backup git-push defaults to OFF (explicit opt-in required)",
			"FIX: bd doctor --fix repairs broken/orphaned hook markers (GH#2344)",
			"FIX: Legacy hook migration warns on user-modified hooks",
			"FIX: Dolt push/pull uses correct database subdirectory",
			"FIX: Contributor auto-routing fallback for show/update/close (GH#2345)",
			"FIX: Init port resolution uses DefaultConfig (GH#2372)",
			"FIX: Idle monitor single-instance lock and port isolation (GH#2367)",
			"FIX: Init prevents data destruction from misleading errors (GH#2363)",
			"FIX: Circuit breaker cooldown reduced to 5s with TCP probe",
			"FIX: Deterministic ordering with ID tiebreaker in all queries",
			"FIX: Batch IN-clause queries prevent full table scans",
		},
	},
	{
		Version: "0.58.0",
		Date:    "2026-03-02",
		Changes: []string{
			"NEW: bd purge — delete closed ephemeral beads to reclaim storage",
			"NEW: bd mol last-activity — show most recent molecule activity timestamp",
			"NEW: bd show --current — show active issue without specifying ID",
			"NEW: bd doctor validate — Dolt-native conflict detection",
			"NEW: bd init --backend — explicit backend selection with SQLite deprecation",
			"NEW: --stdin flag for bd create/update (alias for --body-file -)",
			"NEW: bd preflight --check aligned with CI checks",
			"NEW: JSONL-to-Dolt migration script for pre-0.50 users",
			"NEW: bd create-form --parent for sub-issue creation with label inheritance",
			"NEW: Persistent agent memory (bd remember/memories/recall/forget)",
			"FIX: Dolt CPU spikes — batch IN-clause queries in dependencies",
			"FIX: Dolt joinIter hangs in GetReadyWork blocker computation",
			"FIX: Stealth mode (no-git-ops) now correctly prevents backup git push",
			"FIX: Stale DB connection crash in bd edit",
			"FIX: OSC escape leaks from third-party hook runners (lefthook, husky)",
			"FIX: validateIssueIDPrefix now checks allowed_prefixes (unblocks convoys)",
			"FIX: Molecule steps now appear in bd ready",
			"FIX: Cross-prefix dependency routing and validation",
			"FIX: Wisps table recreation on schema fast-path",
			"FIX: bd search avoids LIKE %% full-table scans",
			"REMOVED: SQLite backend and go-sqlite3 dependency (Dolt only)",
			"REMOVED: Deprecated commands and legacy SQLite-era scripts",
		},
	},
	{
		Version: "0.57.0",
		Date:    "2026-03-01",
		Changes: []string{
			"NEW: bd doctor --agent mode for AI agent diagnostics",
			"NEW: SSH push/pull fallback with dual-surface remote management",
			"NEW: Hook migration system — census and migration planning",
			"NEW: Section markers for git hooks (safer hook updates)",
			"NEW: bd backup init/sync/restore for Dolt-native backups",
			"NEW: bd gc, bd compact, bd flatten for standalone lifecycle",
			"NEW: Circuit breaker for Dolt server connections",
		},
	},
	{
		Version: "0.56.1",
		Date:    "2026-02-23",
		Changes: []string{
			"FIX: Release CI — remove verify-cgo hook from CGO_ENABLED=0 builds (darwin, freebsd)",
		},
	},
	{
		Version: "0.56.0",
		Date:    "2026-02-23",
		Changes: []string{
			"REMOVED: Embedded Dolt mode — server-only; binary 168MB → 41MB",
			"REMOVED: SQLite ephemeral store — wisps now in Dolt-backed table",
			"REMOVED: JSONL sync pipeline — Dolt-native push/pull only",
			"NEW: OpenTelemetry opt-in instrumentation for hooks and storage",
			"NEW: Transaction infrastructure with isolation, retry, and batch wrapping",
			"NEW: Metadata query support in bd list, bd search, bd query",
			"FIX: Atomic bond/squash/cook operations (single transaction)",
			"FIX: Double JSON encoding in daemon-mode RPC calls",
			"FIX: bd ready parent filter and blocked status propagation",
			"PERF: Test isolation from production Dolt server",
		},
	},
	{
		Version: "0.55.4",
		Date:    "2026-02-20",
		Changes: []string{
			"FIX: Release CI FreeBSD — CGO_ENABLED=0 (zig sysroot lacks stdlib.h)",
			"FIX: Release CI macOS — CGO_ENABLED=0 for darwin (zig sysroot lacks frameworks)",
			"FIX: Release CI libresolv — strip -lresolv from zig wrappers (macOS uses netgo)",
		},
	},
	{
		Version: "0.55.1",
		Date:    "2026-02-20",
		Changes: []string{
			"FIX: Release workflow YAML broken by heredoc in zig wrapper step",
			"FIX: Version consistency (marketplace.json missed in v0.55.0 bump)",
			"FIX: Go formatting and lint issues in 9 files",
		},
	},
	{
		Version: "0.55.0",
		Date:    "2026-02-20",
		Changes: []string{
			"FIX: Release CI upgraded zig 0.13→0.14 fixing AccessDenied cross-compilation bug",
			"FIX: macOS libresolv resolution with zig 0.14 (-lresolv.9 workaround)",
			"FIX: 5 pre-existing test failures and Dolt panic resolved",
			"REMOVED: ~5K lines dead code from classic sync cleanup",
		},
	},
	{
		Version: "0.54.0",
		Date:    "2026-02-18",
		Changes: []string{
			"FIX: mol squash auto-closes wisp root to prevent Dolt lock errors",
			"FIX: Release CI zig cross-compilation cache race (--parallelism 1)",
			"FIX: Android ARM64 build uses CGO_ENABLED=0 (server mode only)",
			"NEW: Mux setup recipe with layered AGENTS and managed hooks",
			"CHORE: Remove daemon references from doctor system for post-daemon architecture",
			"CHORE: Remove ~5K lines of dead code from classic cleanup",
			"FIX: Upgrade zig 0.13.0 to 0.14.0 to fix AccessDenied bug in cross-compilation",
		},
	},
	{
		Version: "0.53.0",
		Date:    "2026-02-18",
		Changes: []string{
			"NEW: Dolt-in-Git sync — native Dolt push/pull via git remotes replaces JSONL pipeline",
			"NEW: bd dolt start/stop — explicit Dolt server management (#1813)",
			"NEW: bd dolt commit — desire-path ergonomics for Dolt data",
			"NEW: Server mode without CGO — OpenFromConfig exported (#1805)",
			"NEW: Hosted Dolt support — TLS, auth, explicit branch config",
			"NEW: bd mol wisp gc --closed for bulk purge of closed wisps",
			"NEW: Storage interface decouples from concrete DoltStore",
			"NEW: Lock health diagnostics in bd doctor",
			"FIX: Pre-commit deadlock on embedded Dolt (#1841)",
			"FIX: bd doctor --fix hang — run fixes in-process (#1850)",
			"FIX: Dolt lock errors surfaced with guidance (#1816)",
			"FIX: BEADS_DIR config loading (#1854)",
			"REMOVED: JSONL sync-branch pipeline (~11,000 lines deleted)",
			"REMOVED: Daemon infrastructure, 3-way merge remnants, dead stubs",
		},
	},
	{
		Version: "0.52.0",
		Date:    "2026-02-16",
		Changes: []string{
			"NEW: bd ready --include-ephemeral flag to include ephemeral issues in ready work",
			"FIX: Doctor redirect target resolution (#1803)",
			"FIX: Guard dolt directory creation with server-mode check (#1800)",
			"FIX: Tilde expansion in core.hooksPath on Windows (#1798)",
			"FIX: Worktree redirect path resolution from worktree root (#1791)",
			"FIX: Block rename-prefix in git worktrees (#1792)",
			"REMOVED: Dead git-portable sync functions (#1793)",
		},
	},
	{
		Version: "0.51.0",
		Date:    "2026-02-16",
		Changes: []string{
			"REMOVED: Dolt-native cleanup — removed SQLite backend, JSONL sync, 3-way merge, tombstones, storage factory, daemon stubs (8-phase refactor)",
			"CHANGED: bd sync is now a no-op — Dolt handles persistence directly",
			"FIX: Dolt config test corruption in worktree environments (t.Setenv fix)",
			"FIX: Batch DeleteIssues hang on large ID sets with correctness hardening",
			"FIX: bd mol current step readiness uses analyzeMoleculeParallel",
			"FIX: bd doctor AccessLock integration, --yes for repo fingerprint",
			"FIX: GetReadyWork excludes workflow/identity types",
			"PERF: CASCADE deletes cut deletion queries by 60%",
			"PERF: Schema init skip when already at current version",
			"DOCS: 10+ docs updated from SQLite to Dolt, deprecated docs removed",
		},
	},
	{
		Version: "0.50.3",
		Date:    "2026-02-15",
		Changes: []string{
			"REFACTOR: All tracker CLIs (Linear, GitLab, Jira) now use shared SyncEngine — eliminates ~800 lines of duplicated sync code",
			"NEW: SyncEngine PullHooks/PushHooks for tracker-specific behaviors (GenerateID, FormatDescription, ContentEqual, etc.)",
			"NEW: Jira native integration in internal/jira/ with REST API v3, ADF conversion, field mapping",
			"NEW: Tracker plugin registry with auto-discovery (tracker.Register + init())",
			"FIX: Jira State mapping bug — stale pointer assignment could cause incorrect status mapping",
			"FIX: CI Windows build — test helper file renamed to _test.go suffix",
			"PERF: Test suite — cached git template replaces ~60 subprocess calls",
		},
	},
	{
		Version: "0.50.1",
		Date:    "2026-02-14",
		Changes: []string{
			"CHANGED: Default backend is now Dolt for new bd init projects (existing SQLite projects unaffected)",
			"NEW: bd graph terminal-native DAG visualization, DOT export, interactive HTML export",
			"NEW: bd sql command for raw SQL access (table, JSON, CSV output)",
			"NEW: bd help --all for complete command reference dump",
			"NEW: decision built-in issue type",
			"NEW: Cross-database dependency resolution via prefix routes in bd show/graph/blocked",
			"NEW: bd doctor artifact cleanup (--check=artifacts --clean) and Dolt corruption recovery (--fix)",
			"NEW: bd doctor Claude Code integration checks and grouped category output",
			"REMOVED: Daemon/RPC subsystem and JSONL sync layer fully removed",
			"FIX: bd close enforces gate satisfaction (--force to bypass)",
			"FIX: bd show exits non-zero when issue not found",
			"FIX: Dolt joinIter panic prevented (replaced IN/EXISTS subqueries with Go-level filtering)",
			"FIX: Embedded Dolt self-deadlock in git hooks and bd migrate",
			"FIX: bd ready excludes children of deferred parents",
		},
	},
	{
		Version: "0.49.6",
		Date:    "2026-02-09",
		Changes: []string{
			"REVERT: Embedded Dolt mode restored (removal was only intended for Gas Town, not Beads)",
			"REMOVED: Daemon subsystem fully removed from bd CLI (Dolt replaces daemon-based sync)",
			"REMOVED: JSONL flush/sync machinery deleted (-7,634 lines); JSONL functions are now no-ops",
			"CLEANUP: Removed 171 dead daemonClient branches and 46 markDirtyAndScheduleFlush no-op calls",
		},
	},
	{
		Version: "0.49.5",
		Date:    "2026-02-08",
		Changes: []string{
			"NEW: bd search --has/--no flags for content and null-check filtering",
			"NEW: bd promote command for wisp-to-bead promotion",
			"NEW: bd todo command for lightweight task management",
			"NEW: bd find-duplicates for AI-powered duplicate detection",
			"NEW: bd validate integrated into bd doctor --check=validate",
			"NEW: Dolt fail-fast TCP check before MySQL protocol init",
			"SECURITY: SQL identifier validation prevents injection in dynamic table/db names",
			"SECURITY: Path traversal fix in export handler; command injection fix in import",
			"FIX: RPC mutation events now include issueID (was zero-value for label/dep ops)",
			"FIX: Daemon YAML config recognizes both hyphen and underscore variants",
			"FIX: Doctor role check falls back to database config",
			"FIX: SQLite Close() idempotent (WAL retry deadlock fix)",
			"FIX: SQLITE_BUSY retry for all BEGIN IMMEDIATE calls",
			"FIX: Dolt cross-rig contamination prevented with prefix-based db names",
			"FIX: bd list separates parent-child from blocks display",
			"FIX: Cross-prefix ID resolution in multi-repo scenarios",
			"CHANGE: Embedded Dolt mode fully removed (server-only connections)",
			"CHANGE: bd init defaults to chaining hooks (no prompt)",
			"CHANGE: brew upgrade command corrected to 'brew upgrade beads'",
		},
	},
	{
		Version: "0.49.4",
		Date:    "2026-02-05",
		Changes: []string{
			"NEW: --label-pattern and --label-regex flags for bd list and bd ready - glob and regex filtering on labels",
			"NEW: Simple query language for complex bd list filtering",
			"NEW: spec_id field for linking issues to specification documents",
			"NEW: Wisp type field for TTL-based compaction of ephemeral molecules",
			"NEW: Dolt schema migration runner and doctor validation checks",
			"NEW: --metadata flag for bd update (JSON metadata from CLI)",
			"NEW: config.local.yaml for local configuration overrides",
			"FIX: JSONL file locking prevents race conditions in concurrent writes",
			"FIX: Merge driver preserves all issue fields (spec_id, metadata, deps)",
			"FIX: Atomic bd claim with compare-and-swap semantics",
			"FIX: Dolt lock contention - advisory flock prevents zombie processes",
			"FIX: Windows Dolt build via pure-Go regex backend",
			"CHANGE: bd ready excludes in_progress issues (shows only claimable work)",
		},
	},
	{
		Version: "0.49.3",
		Date:    "2026-01-31",
		Changes: []string{
			"FIX: Dolt split-brain eliminated - DatabasePath() always resolves to .beads/dolt/ for dolt backend; JSONL auto-import blocked in dolt-native mode",
			"CHANGE: Embedded Dolt is now the default - server mode is opt-in via dolt_mode: server",
			"FIX: Dolt mergeJoinIter panic on type-filtered queries eliminated",
			"FIX: CGO/ICU build - Makefile and test.sh auto-detect Homebrew icu4c paths on macOS",
		},
	},
	{
		Version: "0.49.2",
		Date:    "2026-01-31",
		Changes: []string{
			"NEW: GitLab backend - Bidirectional issue sync with GitLab (bd gitlab sync/status/projects)",
			"NEW: Key-value store - bd kv get/set/delete/list for persistent key-value storage",
			"NEW: Per-issue JSON metadata field for custom structured data (SQLite + Dolt)",
			"NEW: Events JSONL export - Opt-in audit trail via events-export config",
			"NEW: Role configuration - Explicit roles via git, interactive contributor prompt",
			"NEW: bd backend and bd sync mode subcommands for storage inspection",
			"NEW: Dolt auto-detect server mode during bd init",
			"NEW: comment_count in JSON views, comment timestamps with --local-time",
			"CHANGE: Removed Gas Town-specific code from beads core (hooks, validation, role types)",
			"CHANGE: Storage layer refactored for backend-agnostic access",
			"FIX: Worktree support - GIT_DIR/GIT_WORK_TREE in sync operations",
			"FIX: Graceful Dolt server-to-embedded fallback",
			"FIX: Multiple sync fixes for dolt-native mode and sync-branch",
			"FIX: Formula handlebars, ephemeral sync exclusion, daemon idempotency",
		},
	},
	{
		Version: "0.49.1",
		Date:    "2026-01-25",
		Changes: []string{
			"NEW: Dolt backend fully supported - Extensively tested and ready for community evaluation",
			"NOTE: Dolt is not enabled by default - We encourage users to try it and report feedback!",
			"NEW: bd activity --details/-d - Full issue information in activity feed (#1317)",
			"NEW: bd export --id/--parent - Targeted exports with filters (#1292)",
			"NEW: bd update --append-notes - Append to existing notes (#1304)",
			"NEW: bd show --id - For IDs that look like flags",
			"NEW: bd doctor --server - Dolt server mode health checks",
			"NEW: Dolt server mode - Multi-client access for shared Dolt databases",
			"NEW: Dolt auto-commit on writes with explicit commit authors (#1267)",
			"FIX: Daemon stack overflow on empty database path (#1288, #1313)",
			"FIX: bd list --json optimization - Fetch only needed dependencies (#1316)",
			"FIX: Import custom issue types (#1322)",
			"FIX: SQLite transaction improvements (#1272, #1276)",
			"FIX: Multiple Dolt backend fixes for hooks, routing, and daemon compatibility",
			"DOCS: Comprehensive Dolt backend guide, now at docs/architecture/dolt.md (#1310)",
		},
	},
	{
		Version: "0.49.0",
		Date:    "2026-01-21",
		Changes: []string{
			"NEW: Dolt federation - Peer-to-peer issue sync with bd federation sync command",
			"NEW: SQLite to Dolt migration - bd migrate dolt converts existing repos",
			"NEW: bd children <id> - Display child issues for a parent",
			"NEW: bd rename <old> <new> - Rename issue IDs",
			"NEW: bd view - Alias for bd show command",
			"NEW: bd config validate - Validate sync configuration",
			"NEW: Jujutsu (jj) VCS support - Beads now works with jj repositories",
			"NEW: Per-field merge strategies for conflict resolution",
			"NEW: -m flag as alias for --description in bd create",
			"CHANGED: Auto-routing disabled by default - Enable with routing.mode: auto (#1177)",
			"CHANGED: Gas Town types removed from core - Use types.custom configuration",
			"FIX: Daemon zombie state after DB replacement (#1213)",
			"FIX: WSL2 Docker Desktop - Detect bind mounts and disable WAL mode (#1224)",
			"FIX: Daemon stack overflow in handleStaleLock (#1238)",
			"FIX: Molecule steps excluded from bd ready (#1246)",
			"FIX: Tree ordering stabilization for consistent --tree output (#1228)",
		},
	},
	{
		Version: "0.48.0",
		Date:    "2026-01-17",
		Changes: []string{
			"NEW: VersionedStorage interface - Abstract storage layer with history/diff/branch operations",
			"NEW: bd types command - List valid issue types with descriptions",
			"NEW: bd close -m flag - Alias for --reason (git commit convention)",
			"NEW: RepoContext API - Centralized git operations context",
			"WIP: Dolt backend improvements - Bootstrap from JSONL, hook infrastructure, bd compact --dolt",
			"FIX: Doctor sync branch check - Removed destructive --fix behavior (GH#1062)",
			"FIX: Duplicate merge target - Use combined weight for better selection (GH#1022)",
			"FIX: Worktree exclude paths - Correct --git-common-dir usage (GH#1053)",
			"FIX: Daemon git.author - Apply configured author to sync commits",
			"FIX: Windows CGO-free builds - Enable building without CGO (#1117)",
			"FIX: Git hooks in worktrees - Fix hook execution in linked worktrees (#1126)",
		},
	},
	{
		Version: "0.47.2",
		Date:    "2026-01-14",
		Changes: []string{
			"NEW: Dolt backend - version-controlled storage with bd init",
			"NEW: bd show --children flag - Display child issues inline with parent",
			"NEW: Comprehensive NixOS support - Improved flake and home-manager integration",
			"FIX: Redirect + sync-branch incompatibility - bd sync works in redirected repos (bd-wayc3)",
			"FIX: Doctor project-level settings - Detects plugins/hooks/MCP in .claude/settings.json",
			"FIX: Contributor routing - bd init --contributor correctly sets up routing (#1088)",
			"CHANGED: Release workflow modernized - bump-version.sh replaced with molecule pointer",
			"DOCS: EXTENDING.md deprecated - Custom SQLite tables approach deprecated for Dolt migration",
		},
	},
	{
		Version: "0.47.1",
		Date:    "2026-01-12",
		Changes: []string{
			"NEW: bd list --ready flag - Show only issues with no blockers (bd-ihu31)",
			"NEW: Markdown rendering in comments - Enhanced display for notes (#1019)",
			"FIX: Nil pointer in wisp create - Prevent panic in molecule creation",
			"FIX: Route prefix for rig issues - Use correct prefix when creating (#1028)",
			"FIX: Duplicate merge target - Prefer issues with children/deps (GH#1022)",
			"FIX: SQLite cache rebuild after rename-prefix (GH#1016)",
			"FIX: MCP custom types - Support non-built-in types/statuses (#1023)",
			"FIX: Hyphenated prefix validation - Support hyphens in prefixes (#1013)",
			"FIX: Git worktree initialization - Prevent bd init in worktrees (#1026)",
		},
	},
	{
		Version: "0.47.0",
		Date:    "2026-01-11",
		Changes: []string{
			"NEW: Pull-first sync with 3-way merge - Reconciles local/remote before push (#918)",
			"NEW: bd resolve-conflicts command - Mechanical JSONL conflict resolution (bd-7e7ddffa)",
			"NEW: bd create --dry-run - Preview issue creation without side effects (bd-0hi7)",
			"NEW: bd ready --gated - Find molecules waiting on gates (bd-lhalq)",
			"NEW: Gate auto-discovery - Auto-discover workflow run ID in bd gate check (bd-fbkd)",
			"NEW: Multi-repo custom types - bd doctor discovers types across repos (bd-62g22)",
			"NEW: Stale DB handling - Read-only commands auto-import on stale DB (#977, #982)",
			"NEW: Linear project filter - linear.project_id config for sync (#938)",
			"FIX: Windows infinite loop in findLocalBeadsDir (GH#996)",
			"FIX: bd init hangs on Windows when not in git repo (#991)",
			"FIX: Daemon socket for deep paths - Long workspace paths now work (GH#1001)",
			"FIX: Prevent closing issues with open blockers (GH#962)",
			"FIX: bd edit parses EDITOR with args (GH#987)",
			"FIX: Worktree/redirect handling - Skip restore when redirected (bd-lmqhe)",
			"CHANGE: Daemon CLI refactored to subcommands (#1006)",
		},
	},
	{
		Version: "0.46.0",
		Date:    "2026-01-06",
		Changes: []string{
			"NEW: Custom type support - Configure custom issue types in config.yaml (bd-649s)",
			"NEW: Gas Town types extraction - Core Gas Town types in beads package (bd-i54l)",
			"FIX: Gate workflow discovery - Better matching of GitHub Actions runs (bd-m8ew)",
		},
	},
	{
		Version: "0.45.0",
		Date:    "2026-01-06",
		Changes: []string{
			"NEW: Dynamic shell completions - Tab complete issue IDs in bash/zsh/fish (#935)",
			"NEW: Android/Termux support - Native ARM64 binaries (#887)",
			"NEW: Deep pre-commit integration - bd doctor checks pre-commit configs (bd-28r5)",
			"NEW: Rig identity bead type - New 'rig' type for Gas Town tracking (gt-zmznh)",
			"NEW: --filter-parent alias - Alternative to --parent in bd list (bd-3p4u)",
			"NEW: Unified auto-sync config - Simpler daemon config for agents (#904)",
			"NEW: BD_SOCKET env var - Test isolation for daemon socket paths (#914)",
			"FIX: Init branch persistence - --branch flag persists to config.yaml (#934)",
			"FIX: Worktree resolution - Resolve worktrees by name from git registry (#921)",
			"FIX: Sync with redirect - Handle .beads/redirect in git status and import",
			"FIX: Doctor improvements - skip-worktree flag, duplicate detection, metadata queries",
			"FIX: Update prefix routing - bd update routes like bd show (bd-618f)",
		},
	},
	{
		Version: "0.44.0",
		Date:    "2026-01-04",
		Changes: []string{
			"NEW: Recipe-based setup - bd init refactored to modular recipes (bd-i3ed)",
			"NEW: Gate evaluation phases 2-4 - Timer, GitHub, cross-rig gate support",
			"NEW: bd gate check/discover/add-waiter/show - Gate workflow commands",
			"NEW: --blocks flag for bd dep add - Natural dependency syntax (GH#884)",
			"NEW: --blocked-by/--depends-on aliases for bd dep add (bd-09kt)",
			"NEW: Multi-prefix support - allowed_prefixes config option (#881)",
			"NEW: Sync divergence detection - JSONL/SQLite/git consistency checks (GH#885)",
			"NEW: PRIME.md override - Custom prime output per project (GH#876)",
			"NEW: Compound visualization - bd mol show displays compound structure (bd-iw4z)",
			"NEW: /handoff skill - Session handoff slash command (bd-xwvo)",
			"FIX: bd ready now shows in_progress issues (#894)",
			"FIX: macOS case-insensitive path handling for worktrees/daemon (GH#880)",
			"FIX: Sync metadata timing - finalize after commit not push (GH#885)",
			"FIX: Sparse checkout isolation - prevent config leak to main repo (GH#886)",
			"FIX: close_reason preserved during merge/sync (GH#891)",
			"FIX: Hyphenated rig names supported in agent IDs (GH#854, GH#868)",
		},
	},
	{
		Version: "0.43.0",
		Date:    "2026-01-02",
		Changes: []string{
			"NEW: Step.Gate evaluation Phase 1 - Human gates for workflow control",
			"NEW: bd lint command - Template validation against schema",
			"NEW: bd ready --pretty - Formatted human-friendly output",
			"FIX: Cross-rig routing for bd close and bd update",
			"FIX: Agent ID validation accepts any rig prefix (GH#827)",
			"FIX: bd sync in bare repo worktrees - Exit 128 error (GH#827)",
			"FIX: bd --no-db dep tree shows complete tree (GH#836)",
		},
	},
	{
		Version: "0.42.0",
		Date:    "2025-12-30",
		Changes: []string{
			"NEW: llms.txt standard support - AI agent discoverability endpoint (#784)",
			"NEW: bd preflight command - PR readiness checks (Phase 1)",
			"NEW: --claim flag for bd update - Atomic work queue semantics",
			"NEW: bd state/set-state commands - Label-based state management",
			"NEW: bd activity --town - Cross-rig aggregated activity feed",
			"NEW: Convoy issue type - Reactive completion with 'tracks' relation",
			"NEW: prepare-commit-msg hook - Agent identity trailers in commits",
			"NEW: Daemon RPC endpoints - Config and mol stale queries",
			"NEW: Non-TTY auto-detection - Cleaner output in pipes",
			"FIX: Git hook chaining now works correctly (GH#816)",
			"FIX: .beads/redirect not committed - Prevents worktree conflicts (GH#814)",
			"FIX: bd sync with sync-branch - Worktree copy direction fixed (GH#810, #812)",
			"FIX: sync.branch validation - Rejects main/master as sync branch (GH#807)",
			"FIX: Read operations read-only - No DB writes on list/ready/show (GH#804)",
			"FIX: bd list defaults - Non-closed issues, 50 limit (GH#788)",
			"FIX: External direct-commit bypass when sync.branch configured (bd-n663)",
			"FIX: Migration 022 SQL syntax error on v0.30.3 upgrade",
			"FIX: MCP plugin follows .beads/redirect files",
			"FIX: Jira sync error message when Python script not found (GH#803)",
		},
	},
	{
		Version: "0.41.0",
		Date:    "2025-12-29",
		Changes: []string{
			"NEW: bd swarm commands - Create/status/validate for multi-agent batch coordination",
			"NEW: bd repair command - Detect and repair orphaned foreign key references",
			"NEW: bd init --from-jsonl - Preserve manual JSONL edits on reinit",
			"NEW: bd human command - Focused help menu for humans",
			"NEW: bd show --short - Compact output mode for scripting",
			"NEW: bd delete --reason - Audit trail for deletions",
			"NEW: 'hooked' status - Work actively claimed by a worker",
			"NEW: mol_type schema field - Molecule classification tracking",
			"FIX: --var flag allows commas in values (GH#786)",
			"FIX: bd sync in bare repo worktrees (GH#785)",
			"FIX: bd delete --cascade recursive deletion (GH#787)",
			"FIX: bd doctor pre-push hook detection (GH#799)",
			"FIX: Illumos/Solaris disk space check (GH#798)",
			"FIX: hq- prefix routing - Correctly finds town root for routes.jsonl",
			"FIX: Pre-migration orphan cleanup - Avoids chicken-and-egg failures",
			"CHANGED: CLI command consolidation - Reduced top-level surface area",
			"CHANGED: Code organization - Split large cmd/bd files to meet 800-line limit",
		},
	},
	{
		Version: "0.39.1",
		Date:    "2025-12-27",
		Changes: []string{
			"NEW: bd where command - Show active beads location after following redirects",
			"NEW: --parent flag for bd update - Reparent issues between epics",
			"NEW: Redirect info in bd prime - Shows when database is redirected",
			"FIX: bd doctor follows redirects - Multi-clone compatibility",
			"FIX: Remove 8-char prefix limit - bd rename-prefix allows longer prefixes",
			"CHANGED: Git context consolidation - Internal refactor for efficiency",
			"DOCS: Database Redirects section - ADVANCED.md documentation",
			"DOCS: Community Tools update - Added opencode-beads to README",
		},
	},
	{
		Version: "0.39.0",
		Date:    "2025-12-27",
		Changes: []string{
			"NEW: bd orphans command - Detect issues mentioned in commits but never closed",
			"NEW: bd admin parent command - Consolidated cleanup/compact/reset under bd admin",
			"NEW: --prefix flag for bd create - Create issues in other rigs from any directory",
			"CHANGED: bd mol catalog → bd formula list - Aligns with formula terminology",
			"CHANGED: bd info --thanks - Contributors list moved under bd info",
			"CHANGED: Removed unused bd pin/unpin/hook commands - Use gt mol commands",
			"CHANGED: bd doctor --check=pollution - Test pollution check integrated into doctor",
			"FIX: macOS codesigning in bump-version.sh --install - Prevents quarantine issues",
			"FIX: Lint errors and Nix vendorHash - Clean builds on all platforms",
			"DOCS: Issue Statuses section in CLI_REFERENCE.md - Comprehensive status docs",
			"DOCS: Consolidated duplicate UI_PHILOSOPHY files - Single source of truth",
			"DOCS: README and PLUGIN.md fixes - Corrected installation instructions",
		},
	},
	{
		Version: "0.38.0",
		Date:    "2025-12-27",
		Changes: []string{
			"NEW: Prefix-based routing - bd commands auto-route to correct rig via routes.jsonl",
			"NEW: Cross-rig ID auto-resolve - bd dep add auto-resolves IDs across rigs",
			"NEW: bd mol pour/wisp moved under bd mol subcommand - cleaner command hierarchy",
			"NEW: bd show displays comments - Comments now visible in issue details",
			"NEW: created_by field on issues - Track issue creator for audit trail",
			"NEW: Database corruption recovery in bd doctor --fix - Auto-repair corrupted databases",
			"NEW: JSONL integrity check in bd doctor - Detect and fix malformed JSONL",
			"NEW: Git hygiene checks in bd doctor - Detect stale branches and sync issues",
			"NEW: pre-commit config for local lint enforcement - Consistent code quality",
			"NEW: Chaos testing flag for release script - --run-chaos-tests for thorough validation",
			"CHANGED: Sync backoff and tips consolidation - Smarter daemon sync timing",
			"CHANGED: Wisp/Ephemeral name finalized as 'wisp' - bd mol wisp is the canonical command",
			"FIX: Comments display outside dependents block - Proper formatting",
			"FIX: no-db mode storeActive initialization - JSONL-only mode works correctly",
			"FIX: --resolution alias restored for bd close - Backwards compatibility",
			"FIX: bd graph works with daemon running - Graph generation no longer conflicts",
			"FIX: created_by field in RPC path - Daemon correctly propagates creator",
			"FIX: Migration 028 idempotency - Migration handles partial/re-runs",
			"FIX: Routed IDs bypass daemon in show command - Cross-rig show works correctly",
			"FIX: Storage connections closed per iteration - Prevents resource leaks",
			"FIX: Modern git init compatibility - Tests use --initial-branch=main",
			"FIX: golangci-lint errors resolved - Clean lint on all platforms",
			"IMPROVED: Test coverage - doctor, daemon, storage, RPC client paths covered",
		},
	},
	{
		Version: "0.37.0",
		Date:    "2025-12-26",
		Changes: []string{
			"BREAKING: Ephemeral API rename - Wisp→Ephemeral: JSON 'wisp'→'ephemeral', bd wisp→bd ephemeral",
			"NEW: bd gate create/show/list/close/wait - Async coordination primitives for agent workflows",
			"NEW: bd gate eval - Evaluate timer gates and GitHub gates (gh:run, gh:pr, mail)",
			"NEW: bd gate approve - Human gate approval command",
			"NEW: bd close --suggest-next - Show newly unblocked issues after close",
			"NEW: bd ready/blocked --parent - Scope by epic or parent bead",
			"NEW: TOML support for formulas - .formula.toml files alongside JSON",
			"NEW: Fork repo auto-detection - Offer to configure .git/info/exclude",
			"NEW: Control flow operators - loop and gate operators for formula composition",
			"NEW: Aspect composition - Cross-cutting concerns via aspects field in formulas",
			"NEW: on_complete/for-each formula fields - declared only; bd never ran them and now refuses formulas that set them (#3782)",
			"NEW: bd formula list/show - Discover and inspect available formulas",
			"NEW: bd mol stale - Detect molecules with all children closed but root still open",
			"NEW: Stale molecules check in bd doctor - Proactive detection",
			"NEW: Distinct ID prefixes - bd-proto-xxx, bd-mol-xxx, bd-wisp-xxx",
			"NEW: no-git-ops config - bd config set no-git-ops true for manual git control",
			"NEW: beads-release formula - 18-step molecular workflow for version releases",
			"CHANGED: Formula format YAML→JSON - Formulas now use .formula.json extension",
			"CHANGED: bd mol run removed - Orchestration moved to gt commands",
			"CHANGED: Wisp architecture simplified - Single DB with Wisp=true flag",
			"FIX: Gate await fields preserved during upsert - Multirepo sync fix",
			"FIX: closed_at timestamp preserved during soft deletes",
			"FIX: Git detection caching - Eliminates worktree slowness",
			"FIX: installed_plugins.json v2 format - bd doctor handles new Claude Code format",
			"FIX: git.IsWorktree() hang on Windows - bd init no longer hangs outside git repos",
			"FIX: Skill files deleted by bd sync - .claude/ files now preserved",
			"FIX: doctor false positives - Skips interactions.jsonl and molecules.jsonl",
			"FIX: bd sync commits non-.beads files - Now only commits .beads/ directory",
			"FIX: Aspect self-matching recursion - Prevents infinite loops",
			"FIX: Map expansion nested matching - Correctly matches child steps",
			"FIX: Content-level merge for divergence - Better conflict resolution",
			"FIX: Windows MCP graceful fallback - Daemon mode on Windows",
			"FIX: Windows npm postinstall file locking - Install reliability",
		},
	},
	{
		Version: "0.36.0",
		Date:    "2025-12-24",
		Changes: []string{
			"NEW: Formula system - bd cook <formula> for declarative workflow templates",
			"NEW: Gate issue type - bd gate create/open/close for async coordination",
			"NEW: bd list --pretty --watch - Built-in colorized viewer with live updates",
			"NEW: bd search --after/--before/--priority/--content - Enhanced search filters",
			"NEW: bd export --priority - Exact priority filter for exports",
			"NEW: --resolution alias for --reason on bd close",
			"NEW: Config-based close hooks - Custom scripts on issue close",
			"CHANGED: bd mol spawn removed - Use bd pour/bd wisp create only",
			"CHANGED: bd ready excludes workflow types by default",
			"FIX: Child→parent deps now blocked - Prevents LLM temporal reasoning trap",
			"FIX: Dots in prefix handling - my.project prefixes work correctly",
			"FIX: Child counter updates - Explicit child IDs update counters",
			"FIX: Comment timestamps preserved during import",
			"FIX: sync.remote config respected in daemon",
			"FIX: Multi-hyphen prefixes - my-project-name works correctly",
			"FIX: Stealth mode uses .git/info/exclude - Truly local",
			"FIX: MCP output_schema=None for Claude Code",
			"IMPROVED: Test coverage - daemon 72%, compact 82%, setup 54%",
		},
	},
	{
		Version: "0.35.0",
		Date:    "2025-12-23",
		Changes: []string{
			"NEW: bd activity command - Real-time state feed for molecule monitoring",
			"NEW: Dynamic molecule bonding - bd mol bond --ref <id> attaches protos at runtime",
			"NEW: waits-for dependency type - Fanout gates for parallel step coordination",
			"NEW: Parallel step detection - Molecules auto-detect parallelizable steps",
			"NEW: bd list --parent flag - Filter issues by parent",
			"NEW: Molecule navigation - bd mol next/prev/current for step traversal",
			"NEW: Entity tracking types - Creator and Validations fields for work attribution",
			"IMPROVED: bd doctor --fix replaces manual commands",
			"IMPROVED: bd dep tree shows external dependencies",
			"IMPROVED: Performance indexes for large databases",
			"FIX: Rich mutation events emitted for status changes",
			"FIX: External deps filtered from GetBlockedIssues",
			"FIX: bd create -f works with daemon mode",
			"FIX: Parallel execution migration race conditions",
		},
	},
	{
		Version: "0.34.0",
		Date:    "2025-12-22",
		Changes: []string{
			"NEW: Wisp commands - bd wisp create/list/gc for ephemeral molecule management",
			"NEW: Chemistry UX - bd pour, bd mol bond --wisp/--pour for phase control",
			"NEW: Cross-project deps - external:<repo>:<id> syntax, bd ship command",
			"BREAKING: bd repo add/remove now writes to .beads/config.yaml (not DB)",
			"FIX: Wisps use Wisp=true flag in main database (not exported to JSONL)",
		},
	},
	{
		Version: "0.33.2",
		Date:    "2025-12-21",
		Changes: []string{
			"FIX: P0 priority preserved - omitempty removed from Priority field",
			"FIX: nil pointer check in markdown parsing",
			"CHORE: Remove dead deprecated wrapper functions from deletion_tracking.go",
		},
	},
	{
		Version: "0.33.1",
		Date:    "2025-12-21",
		Changes: []string{
			"BREAKING: Ephemeral → Wisp rename - JSON field changed from 'ephemeral' to 'wisp'",
			"BREAKING: CLI flag changed from --ephemeral to --wisp (bd cleanup)",
			"NOTE: SQLite column remains 'ephemeral' (no migration needed)",
		},
	},
	{
		Version: "0.33.0",
		Date:    "2025-12-21",
		Changes: []string{
			"NEW: Wisp molecules - use 'bd wisp create' for ephemeral wisps",
			"NEW: Wisp issues live only in SQLite, never export to JSONL (prevents zombie resurrection)",
			"NEW: Use 'bd pour' for persistent mols, 'bd wisp create' for ephemeral wisps",
			"NEW: bd mol squash compresses wisp children into digest issue",
			"NEW: --summary flag on bd mol squash for agent-provided AI summaries",
			"FIX: DeleteIssue now cascades to comments table",
		},
	},
	{
		Version: "0.32.1",
		Date:    "2025-12-21",
		Changes: []string{
			"NEW: MCP output control params - brief, brief_deps, fields, max_description_length",
			"NEW: MCP filtering params - labels, labels_any, query, unassigned, sort_policy",
			"NEW: BriefIssue, BriefDep, OperationResult models for 97% context reduction",
			"FIX: Pin field not in allowed update fields - bd update --pinned now works",
		},
	},
	{
		Version: "0.32.0",
		Date:    "2025-12-20",
		Changes: []string{
			"REMOVED: bd mail commands (send, inbox, read, ack, reply) - Mail is orchestration, not data plane",
			"NOTE: Data model unchanged - type=message, Sender, Ephemeral, replies_to fields remain",
			"NOTE: Orchestration tools should implement mail UI on top of beads data model",
			"FIX: Symlink preservation in atomicWriteFile - bd setup no longer clobbers nix/home-manager configs",
			"FIX: Broken link to LABELS.md in examples",
		},
	},
	{
		Version: "0.31.0",
		Date:    "2025-12-20",
		Changes: []string{
			"NEW: bd defer/bd undefer commands - Deferred status for icebox issues",
			"NEW: Agent audit trail - .beads/interactions.jsonl with bd audit record/label",
			"NEW: Directory-aware label scoping for monorepos - Auto-filter by directory.labels config",
			"NEW: Molecules catalog - Templates in separate molecules.jsonl with hierarchical loading",
			"NEW: Git commit config - git.author and git.no-gpg-sign options",
			"NEW: create.require-description config option",
			"CHANGED: bd stats merged into bd status - stats is now alias, colorized output",
			"CHANGED: Thin hook shims - Hooks delegate to bd hooks run, no more version drift",
			"CHANGED: MCP context tool consolidation - set_context/where_am_i/init merged into single context tool",
			"FIX: relates-to excluded from cycle detection",
			"FIX: Doctor checks .local_version instead of deprecated LastBdVersion",
			"FIX: Read-only gitignore in stealth mode prints manual instructions",
		},
	},
	{
		Version: "0.30.7",
		Date:    "2025-12-19",
		Changes: []string{
			"FIX: bd graph no longer crashes with nil pointer on epics",
			"FIX: Windows npm installer no longer fails with file lock error",
			"NEW: Version Bump molecule template for repeatable release workflows",
		},
	},
	{
		Version: "0.30.6",
		Date:    "2025-12-18",
		Changes: []string{
			"bd graph command shows dependency counts using subgraph formatting",
			"types.StatusPinned for persistent beads that survive cleanup",
			"CRITICAL: Fixed dependency resurrection bug in 3-way merge - removals now win",
		},
	},
	{
		Version: "0.30.5",
		Date:    "2025-12-18",
		Changes: []string{
			"REMOVED: YAML simple template system - --from-template flag removed from bd create",
			"REMOVED: Embedded templates (bug.yaml, epic.yaml, feature.yaml) - Use Beads templates instead",
			"Templates are now purely Beads-based - Create epic with 'template' label, use bd template instantiate",
		},
	},
	{
		Version: "0.30.4",
		Date:    "2025-12-18",
		Changes: []string{
			"bd template instantiate - Create beads issues from Beads templates",
			"--assignee flag for template instantiate - Auto-assign during instantiation",
			"bd mail inbox --identity fix - Now properly filters by identity parameter",
			"Orphan detection fixes - No longer warns about closed issues",
			"EXPERIMENTAL: Graph link fields (relates_to, replies_to, duplicate_of, superseded_by) and mail commands are subject to breaking changes",
		},
	},
	{
		Version: "0.30.3",
		Date:    "2025-12-17",
		Changes: []string{
			"SECURITY: Data loss race condition fixed - Removed unsafe ClearDirtyIssues() method",
			"Stale database warning - Commands now warn when DB is out of sync with JSONL",
			"Staleness check error handling improved - Proper warnings on check failures",
		},
	},
	{
		Version: "0.30.2",
		Date:    "2025-12-16",
		Changes: []string{
			"bd setup droid - Factory.ai (Droid) IDE support",
			"Messaging schema fields - New 'message' issue type, sender/wisp/replies_to/relates_to/duplicate_of/superseded_by fields",
			"New dependency types: replies-to, relates-to, duplicates, supersedes",
			"Windows build fixes - gosec lint errors resolved",
			"Issue ID prefix extraction fix - Word-like suffixes now parse correctly",
			"Legacy deletions.jsonl code removed - Dolt handles delete propagation natively",
		},
	},
	{
		Version: "0.30.1",
		Date:    "2025-12-16",
		Changes: []string{
			"bd reset command - Complete beads removal from a repository",
			"bd update --type flag - Change issue type after creation",
			"bd q silent mode - Quick-capture without output for scripting",
			"bd show displays dependent issue status - Shows status for blocked-by/blocking issues",
			"claude.local.md support - Local-only documentation, gitignored by default",
			"Auto-disable daemon in git worktrees - Prevents database conflicts",
			"Enhanced Git Worktree Support - Shared .beads database across worktrees",
		},
	},
	{
		Version: "0.30.0",
		Date:    "2025-12-15",
		Changes: []string{
			"Git Worktree Support - Shared database across worktrees, worktree-aware hooks",
			"MCP Context Engineering - 80-90% context reduction for MCP responses",
			"bd thanks command - List contributors to your project",
			"BD_NO_INSTALL_HOOKS env var - Disable automatic git hook installation",
			"Claude Code skill marketplace - Install beads skill via marketplace",
			"Daemon delete auto-sync - Delete operations trigger auto-sync",
			"close_reason persistence - Close reasons now saved to database on close",
			"JSONL-only mode improvements - GetReadyWork/GetBlockedIssues for memory storage",
			"Lock file improvements - Fast fail on stale locks, 98% test coverage",
		},
	},
	{
		Version: "0.29.0",
		Date:    "2025-12-03",
		Changes: []string{
			"--estimate flag for bd create/update - Add time estimates to issues in minutes",
			"bd doctor improvements - SQLite integrity check, config validation, stale sync branch detection",
			"bd doctor --output flag - Export diagnostics to file for sharing/debugging",
			"bd doctor --dry-run flag - Preview fixes without applying them",
			"bd doctor per-fix confirmation mode - Approve each fix individually",
			"--readonly flag - Read-only mode for worker sandboxes",
			"bd sync safety improvements - Auto-push after merge, diverged history handling",
			"Auto-resolve merge conflicts deterministically - All field conflicts resolved without prompts",
			"3-char all-letter base36 hash support - Fixes prefix extraction edge case",
		},
	},
	{
		Version: "0.28.0",
		Date:    "2025-12-01",
		Changes: []string{
			"bd daemon --local flag - Run daemon without git operations for multi-repo/worktree setups",
			"bd daemon --foreground flag - Run in foreground for systemd/supervisord integration",
			"bd migrate-sync command - Migrate to sync.branch workflow for cleaner main branch",
			"Database migration: close_reason column - Fixes sync loops with close_reason",
			"Multi-repo prefix filtering - Issues filtered by prefix when flushing from non-primary repos",
			"Parent-child dependency UX - Fixed documentation and UI labels for dependencies",
			"sync.branch workflow fixes - Fixed .beads/ restoration and doctor detection",
			"Jira API migration - Updated from deprecated v2 to v3 API",
		},
	},
	{
		Version: "0.27.2",
		Date:    "2025-11-30",
		Changes: []string{
			"CRITICAL: Mass database deletion protection - Safety guard prevents purging entire DB on JSONL reset",
			"Fresh Clone Initialization - bd init auto-detects prefix from existing JSONL, works without --prefix flag",
			"3-Character Hash Support - ExtractIssuePrefix now handles base36 hashes 3+ chars",
			"Import Warnings - New warning when issues skipped due to deletions manifest",
		},
	},
	{
		Version: "0.27.0",
		Date:    "2025-11-29",
		Changes: []string{
			"Git hooks now sync.branch aware - pre-commit/pre-push skip .beads checks when sync.branch configured",
			"Custom Status States - Define project-specific statuses via config (testing, blocked, review)",
			"Contributor Fork Workflows - `bd init --contributor` auto-configures sync.remote=upstream",
			"Git Worktree Support - Full support for worktrees in hooks and detection",
			"CRITICAL: Sync corruption prevention - Hash-based staleness + reverse ZFC checks",
			"Out-of-Order Dependencies - JSONL import handles deps before targets exist",
			"--from-main defaults to noGitHistory=true - Prevents spurious deletions",
			"bd sync --squash - Batch multiple sync commits into one",
			"Fresh Clone Detection - bd doctor suggests 'bd init' when JSONL exists but no DB",
		},
	},
	{
		Version: "0.26.0",
		Date:    "2025-11-27",
		Changes: []string{
			"bd doctor --check-health - Lightweight health checks for startup hooks (exit 0 on success)",
			"--no-git-history flag - Prevent spurious deletions when git history is unreliable",
			"gh2jsonl --id-mode hash - Hash-based ID generation for GitHub imports",
			"MCP Protocol Fix - Subprocess stdin no longer breaks MCP JSON-RPC",
			"Git Worktree Staleness Fix - Staleness check works after writes in worktrees",
			"Multi-Part Prefix Support - Handles prefixes like 'my-app-123' correctly",
			"bd sync Commit Scope Fixed - Only commits .beads/ files, not other staged files",
		},
	},
	{
		Version: "0.25.1",
		Date:    "2025-11-25",
		Changes: []string{
			"Zombie Resurrection Prevention - Stale clones can no longer resurrect deleted issues",
			"bd sync commit scope fixed - Now commits entire .beads/ directory before pull",
			"bd prime ephemeral branch detection - Auto-detects ephemeral branches and adjusts workflow",
			"JSONL Canonicalization - Default JSONL filename is now issues.jsonl; legacy beads.jsonl still supported",
		},
	},
	{
		Version: "0.25.0",
		Date:    "2025-11-25",
		Changes: []string{
			"Deletion Propagation - Deletions now sync across clones via deletions manifest",
			"Stealth Mode - `bd init --stealth` for invisible beads usage",
			"Ephemeral Branch Sync - `bd sync --from-main` to sync from main without pushing",
		},
	},
	{
		Version: "0.24.4",
		Date:    "2025-11-25",
		Changes: []string{
			"Transaction API - Full transactional support for atomic multi-operation workflows",
			"Tip System Infrastructure - Smart contextual hints for users",
			"Sorting for bd list/search - New `--sort` and `--reverse` flags",
			"Claude Integration Verification - New bd doctor checks",
			"ARM Linux Support - GoReleaser now builds for linux/arm64",
			"Orphan Detection Migration - Identifies orphaned child issues",
		},
	},
	{
		Version: "0.24.3",
		Date:    "2025-11-24",
		Changes: []string{
			"BD_GUIDE.md Generation - Version-stamped documentation for AI agents",
			"Configurable Export Error Policies - Flexible error handling for export operations",
			"Command Set Standardization - Global verbosity, dry-run, and label flags",
			"Auto-Migration on Version Bump - Automatic database schema updates",
			"Monitor Web UI Enhancements - Interactive stats cards, multi-select priority",
		},
	},
	{
		Version: "0.24.1",
		Date:    "2025-11-22",
		Changes: []string{
			"bd search filters - Date and priority filters added",
			"bd count - New command for counting and grouping issues",
			"Test Infrastructure - Automatic skip list for tests",
		},
	},
	{
		Version: "0.24.0",
		Date:    "2025-11-20",
		Changes: []string{
			"bd doctor --fix - Automatic repair functionality",
			"bd clean - Remove temporary merge artifacts",
			".beads/README.md Generation - Auto-generated during bd init",
			"blocked_issues_cache Table - Performance optimization for GetReadyWork",
			"Commit Hash in Version Output - Enhanced version reporting",
		},
	},
	{
		Version: "0.23.0",
		Date:    "2025-11-08",
		Changes: []string{
			"Agent Mail integration - Python adapter library with 98.5% reduction in git traffic",
			"`bd info --whats-new` - Quick upgrade summaries for agents (shows last 3 versions)",
			"`bd hooks install` - Embedded git hooks command (replaces external script)",
			"`bd cleanup` - Bulk deletion for agent-driven compaction",
			"`bd new` alias added - Agents often tried this instead of `bd create`",
			"`bd list` now one-line-per-issue by default - Prevents agent miscounting (use --long for old format)",
			"3-way JSONL merge auto-invoked on conflicts - No manual intervention needed",
			"Daemon crash recovery - Panic handler with socket cleanup prevents orphaned processes",
			"Auto-import when database missing - `bd import` now auto-initializes",
			"Stale database export prevention - ID-based staleness detection",
		},
	},
}

func showWhatsNew() error {
	currentVersion := Version

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"current_version": currentVersion,
			"recent_changes":  versionChanges,
		})
	}

	// Human-readable output
	fmt.Printf("\n🆕 What's New in bd (Current: v%s)\n", currentVersion)
	fmt.Println("=" + strings.Repeat("=", 60))
	fmt.Println()

	for _, vc := range versionChanges {
		// Highlight if this is the current version
		versionMarker := ""
		if vc.Version == currentVersion {
			versionMarker = " ← current"
		}

		fmt.Printf("## v%s (%s)%s\n\n", vc.Version, vc.Date, versionMarker)

		for _, change := range vc.Changes {
			fmt.Printf("  • %s\n", change)
		}
		fmt.Println()
	}

	fmt.Println("💡 Tip: Use `bd info --whats-new --json` for machine-readable output")
	fmt.Println()
	return nil
}

func init() {
	infoCmd.Flags().Bool("schema", false, "Include schema information in output")
	infoCmd.Flags().Bool("whats-new", false, "Show agent-relevant changes from recent versions")
	infoCmd.Flags().Bool("thanks", false, "Show thank you page for contributors")
	rootCmd.AddCommand(infoCmd)
}
