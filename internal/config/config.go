package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
	"github.com/steveyegge/beads/internal/ceiling"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/gitenv"
	"gopkg.in/yaml.v3"
)

const (
	// ProjectConfigFileName is the tracked per-workspace config file, read from
	// a .beads directory.
	ProjectConfigFileName = "config.yaml"
	// LocalConfigFileName sits beside ProjectConfigFileName and is merged LAST
	// by Initialize, so it overrides the tracked file. It is the documented
	// place for machine-specific settings that must not be committed
	// (docs/reference/configuration.md). Named here so Initialize's own local
	// merge (in the file-loading block at the end of Initialize) and the
	// workspace-scoped reader in WorkspaceYamlValueStrictWithLocal cannot
	// drift onto different files. ProjectConfigFileName binds the two
	// workspace-scoped strict readers to each other; Initialize still spells
	// config.yaml literally in the several places it probes for one.
	LocalConfigFileName = "config.local.yaml"
)

var v *viper.Viper

// overriddenKeys tracks keys explicitly set via Set() at runtime, so
// GetValueSource can distinguish them from Viper defaults.
var overriddenKeys = map[string]bool{}
var projectConfigKeys = map[string]bool{}
var userConfigValues = map[string]string{}
var projectConfigPath string

var (
	dotenvMu          sync.RWMutex
	dotenvVars        = map[string]string{}
	workspaceBeadsDir string
)

var explicitEnvBindings = map[string][]string{
	"identity": {"BEADS_IDENTITY"},
	"node_id":  {"BEADS_NODE_ID", "BD_NODE_ID"},
}

// ignoredConfigKey normalizes a config path into the single form the
// BEADS_TEST_IGNORE_REPO_CONFIG ignore set is keyed by, so that membership does
// not depend on which alias of a directory the caller happened to hold.
//
// The set is built from os.Getwd(), which honors $PWD and therefore reports the
// path the process was given rather than the one the kernel resolved. The
// BEADS_DIR that is tested against it is written by the CLI's own dispatch from
// beads.FindBeadsDir, which runs utils.CanonicalizePath (filepath.EvalSymlinks).
// Comparing those two strings directly misses whenever the workspace is reached
// through a symlink, the ignore is not applied, and the repo config is merged
// after all — which is exactly what the flag exists to prevent.
//
// On macOS that is not an edge case, it is every temp workspace: $TMPDIR is
// /var/folders/... and /var is a symlink to /private/var, so every t.TempDir()
// has two names and the two sides pick different ones.
//
// Symlinks are resolved on the directory, not the file: callers pass candidate
// config paths that may not exist, and EvalSymlinks fails on a missing leaf.
// When the directory cannot be resolved either, fall back to a lexical clean —
// applied identically on both insert and lookup, so the two still agree.
func ignoredConfigKey(path string) string {
	if path == "" {
		return ""
	}
	dir, base := filepath.Split(filepath.Clean(path))
	resolvedDir, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(resolvedDir, base))
}

// Initialize sets up the viper configuration singleton
// Should be called once at application startup
func Initialize() error {
	return initialize(os.Getenv("BEADS_DIR"))
}

// WithBeadsDir runs fn with the configuration Initialize loads when BEADS_DIR
// is beadsDir, which is how the bd CLI loads it for every command in a
// workspace it found, and then puts the loaded configuration back. A command
// about to create beadsDir uses it to read what every later command there
// will read: beadsDir's own config.yaml over the user config files, with the
// BD_* variables on top, and never an enclosing workspace's config.yaml that
// the directory walk loaded at startup. The process environment is not
// changed.
//
// fn runs even when loading fails, with what did load, as a command runs
// after a failed Initialize; the error is returned. Like Initialize, it
// replaces the process-wide configuration while fn runs, so nothing may read
// configuration concurrently.
func WithBeadsDir(beadsDir string, fn func()) error {
	saved, savedOverrides := v, overriddenKeys
	savedProjectKeys, savedUserValues, savedProjectPath := projectConfigKeys, userConfigValues, projectConfigPath
	defer func() {
		v, overriddenKeys = saved, savedOverrides
		projectConfigKeys, userConfigValues, projectConfigPath = savedProjectKeys, savedUserValues, savedProjectPath
	}()
	overriddenKeys = map[string]bool{}
	err := initialize(beadsDir)
	fn()
	return err
}

// initialize is Initialize for a process whose BEADS_DIR is beadsDirSetting.
func initialize(beadsDirSetting string) error {
	v = viper.New()
	projectConfigKeys = map[string]bool{}
	userConfigValues = map[string]string{}
	projectConfigPath = ""

	// Set config type to yaml (we only load config.yaml, not config.json)
	v.SetConfigType("yaml")

	// Collect config files from lowest to highest priority.
	// We load the lowest first with ReadInConfig, then MergeInConfig each
	// subsequent file so higher-priority values overwrite lower-priority ones.
	//
	// Precedence (highest to lowest):
	//   BEADS_DIR/config.yaml > project .beads/config.yaml > documented
	//   <home>/.config/bd/config.yaml > native UserConfigDir()/bd/config.yaml
	//   > legacy <home>/.beads/config.yaml
	//
	// Previously, only ONE config file was loaded (the highest-priority match),
	// which meant user-level config was silently ignored when project-level
	// config existed — e.g., the idle-monitor daemon with BEADS_DIR set (GH#2375).
	var configPaths []string     // ordered lowest priority first
	var primaryConfigPath string // project-level config (for config.local.yaml and SaveConfigValue)
	var localConfigPath string

	// User-level paths are built once through the same absolute-native-path
	// gate used by direct reads and writes. Invalid roots are silently skipped
	// here because Initialize is an implicit read path: absent user config is a
	// supported state, while a relative root must never reach os.Stat.
	userConfigPaths := currentUserConfigYamlCandidates()
	appendExistingUserConfig := func(path string) {
		if !userConfigPathExists(path) {
			return
		}
		for _, existing := range configPaths {
			if filepath.Clean(existing) == path {
				return
			}
		}
		configPaths = append(configPaths, path)
	}

	// Lowest to highest user-level precedence: legacy, native, documented.
	appendExistingUserConfig(userConfigPaths.legacy)
	appendExistingUserConfig(userConfigPaths.native)
	appendExistingUserConfig(userConfigPaths.documented)
	userConfigPathCount := len(configPaths)

	// 1. Project: walk up from CWD to find .beads/config.yaml
	beadsDirEnv := strings.TrimSpace(beadsDirSetting)
	beadsEnvConfigPath := ""
	if beadsDirEnv != "" {
		beadsEnvConfigPath = filepath.Clean(filepath.Join(beadsDirEnv, "config.yaml"))
	}
	// A beads checkout usually has its own `.beads/config.yaml` (untracked developer
	// state) that sets non-default values. In `go test` — especially for `cmd/bd` —
	// we want to avoid unintentionally picking up that repo-local config, while still
	// allowing tests to load config.yaml from temp repos.
	//
	// If BEADS_TEST_IGNORE_REPO_CONFIG is set, we ignore the config at
	// <module-root>/.beads/config.yaml (where module-root is the nearest parent
	// containing go.mod) and at the worktree fallback location.
	//
	// The ignore set applies to every source that can name those paths, including
	// BEADS_DIR below. BEADS_DIR used to bypass the flag, and because in-process CLI
	// dispatch sets BEADS_DIR at the checkout's own .beads via a raw os.Setenv with no
	// restore, that bypass re-imported the repo config into every later Initialize in
	// the same test binary (ga-e6h6i). A test that genuinely wants the repo config
	// unsets the flag.
	ignoreRepoConfig := os.Getenv("BEADS_TEST_IGNORE_REPO_CONFIG") != ""
	ignoredRepoConfigPaths := map[string]bool{}

	cwd, err := os.Getwd()
	if err == nil {
		// BEADS_CEILING_DIRECTORIES bounds both upward walks below.
		bound := ceiling.For(cwd)
		var moduleRoot string
		if ignoreRepoConfig {
			// Find module root by walking up to go.mod.
			for dir := cwd; dir != filepath.Dir(dir) && !bound.Excludes(dir); dir = filepath.Dir(dir) {
				if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
					moduleRoot = dir
					break
				}
			}
			if moduleRoot != "" {
				ignoredRepoConfigPaths[ignoredConfigKey(filepath.Join(moduleRoot, ".beads", "config.yaml"))] = true
			}
			if fallbackPath := worktreeFallbackConfigPath(cwd); fallbackPath != "" {
				ignoredRepoConfigPaths[ignoredConfigKey(fallbackPath)] = true
			}
		}

		tryProjectConfig := func(path string) bool {
			if path == "" {
				return false
			}
			if _, err := os.Stat(path); err != nil {
				return false
			}
			if ignoreRepoConfig && ignoredRepoConfigPaths[ignoredConfigKey(path)] {
				return false
			}
			configPaths = append(configPaths, path)
			primaryConfigPath = path
			return true
		}

		// Walk up parent directories to find .beads/config.yaml.
		for dir := cwd; dir != filepath.Dir(dir) && !bound.Excludes(dir); dir = filepath.Dir(dir) {
			p := filepath.Join(dir, ".beads", "config.yaml")
			if _, err := os.Stat(p); err == nil {
				// When BEADS_DIR points at a different runtime workspace, do not
				// merge the caller repo's config underneath it. That leaks caller
				// settings like readonly/json/actor into explicit-target commands.
				if beadsEnvConfigPath != "" && filepath.Clean(p) != beadsEnvConfigPath {
					break
				}
				if tryProjectConfig(p) {
					break
				}
			}
			if ignoreRepoConfig && moduleRoot != "" && dir == moduleRoot {
				// Don't walk above the test module root: anything further up is
				// outside this repo entirely (e.g. an outer orchestration
				// project's own unrelated .beads/config.yaml) and must never
				// leak into a beads-under-test process (be-yjp4z).
				break
			}
		}

		// Worktree/shared fallback: the active workspace may live outside the
		// worktree tree, so the parent walk above won't find it.
		if primaryConfigPath == "" && beadsEnvConfigPath == "" {
			p := worktreeFallbackConfigPath(cwd)
			_ = tryProjectConfig(p)
		}
	}

	// 0. BEADS_DIR: highest priority
	if beadsDir := beadsDirSetting; beadsDir != "" {
		p := filepath.Join(beadsDir, "config.yaml")
		// Honor the test ignore set here too, and skip primaryConfigPath along with
		// the merge so ConfigFileUsed does not name the ignored repo config. This
		// fences the read and merge path only: SaveConfigValue falls back to the
		// caller-supplied beadsDir when ConfigFileUsed is empty, so where a write
		// lands is still the caller's choice, not this flag's.
		ignored := ignoreRepoConfig && ignoredRepoConfigPaths[ignoredConfigKey(p)]
		if _, err := os.Stat(p); err == nil && !ignored {
			// Avoid duplicate if BEADS_DIR points to same config as CWD walk
			if primaryConfigPath == "" || filepath.Clean(p) != filepath.Clean(primaryConfigPath) {
				configPaths = append(configPaths, p)
			}
			primaryConfigPath = p
		}
	}

	// Automatic environment variable binding
	// Environment variables take precedence over config file
	// E.g., BD_JSON, BD_NO_DAEMON, BD_DB (BD_ACTOR deprecated in favor of BEADS_ACTOR)
	v.SetEnvPrefix("BD")

	// Replace hyphens and dots with underscores for env var mapping
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	// Set defaults for all flags
	v.SetDefault("json", false)
	v.SetDefault("events-export", false)
	// Durable events journal (bd_events_journal). OFF by default because it
	// costs a snapshot write on every mutation and exists only for a consumer
	// that is actually tailing it. Enable per workspace with
	// `bd config set events-journal true` or BD_EVENTS_JOURNAL=1; read it with
	// `bd events tail/export`.
	v.SetDefault("events-journal", false)
	// Retention floors. retain-days keeps rows younger than N days; retain-rows
	// always keeps the newest N rows. They bound every prune, whether an
	// operator asked for it (`bd events prune`) or maintenance applied it
	// (events-journal-auto-prune). Both default ON: a journal is only ever
	// enabled because something is consuming it, and with both floors at 0 a
	// single `bd events prune --before <large>` deletes the whole journal,
	// stranding a consumer whose checkpoint is now below the floor with no way
	// to recover the lost span. The defaults buy a consumer a week of downtime,
	// or 100k mutations of backlog, whichever is larger. Setting either to 0
	// explicitly disables that floor.
	// Env: BD_EVENTS_JOURNAL_RETAIN_DAYS / BD_EVENTS_JOURNAL_RETAIN_ROWS.
	v.SetDefault("events-journal-retain-days", 7)
	v.SetDefault("events-journal-retain-rows", 100000)
	// Automatic retention, ON by default: after a mutating command commits, and
	// on a timer inside `bd serve`, bd deletes the journal prefix the floors
	// above do not protect. Enabling the journal therefore yields a BOUNDED
	// feed, which is what makes it safe to turn on and forget. Turning both
	// floors to 0 is the deliberate way to keep every record forever; this key
	// is for a consumer that wants the floors respected on reads but wants to
	// own deletion itself. Env: BD_EVENTS_JOURNAL_AUTO_PRUNE.
	v.SetDefault("events-journal-auto-prune", true)
	v.SetDefault("audit.enabled", false)
	// versioned-history.enabled activates the dual-write issue-version history
	// (issue_versions, issues.current_revision) that migrations 0067+ provision.
	// Default OFF: with it off the writer short-circuits and a store is
	// byte-identical to one built without the feature, which is the contract
	// gastownhall/beads#6135 ships under. Env: BD_VERSIONED_HISTORY_ENABLED.
	//
	// The flag is single-writer-only until the version_id primary key lands
	// (design section 16.3 steps 1-5): issue_versions.revision and
	// issues.current_revision are per-store ordinals, so two disconnected
	// clones can both mint revision 8 for the same issue. Do not enable it on
	// a store that more than one writer mutates.
	v.SetDefault("versioned-history.enabled", false)
	v.SetDefault("no-db", false)
	v.SetDefault("no-hooks", false)
	// Per-repository opt-outs for bd's management of git hooks and of
	// .beads/.gitignore. Read them through HooksManaged and GitignoreManaged
	// (ResolveManageSetting), which read the files themselves, so they also
	// answer for a workspace this process did not load.
	v.SetDefault(HooksManageKey, true)
	v.SetDefault(GitignoreManageKey, true)
	v.SetDefault("db", "")
	v.SetDefault("actor", "")
	v.SetDefault("issue-prefix", "")
	// Additional environment variables (not prefixed with BD_)
	_ = v.BindEnv("identity", "BEADS_IDENTITY") // BindEnv only fails with zero args, which can't happen here
	v.SetDefault("identity", "")
	_ = v.BindEnv("node_id", "BEADS_NODE_ID", "BD_NODE_ID") // replica identity; see NodeID
	v.SetDefault("node_id", "")

	// Dolt configuration defaults
	// Controls whether beads should automatically create Dolt commits after write commands.
	// Values: off | on
	v.SetDefault("dolt.auto-commit", "on")

	// Routing configuration defaults
	v.SetDefault("routing.mode", "")
	v.SetDefault("routing.default", ".")
	v.SetDefault("routing.maintainer", ".")
	v.SetDefault("routing.contributor", "~/.beads-planning")

	// Sync configuration defaults (bd-4u8)
	v.SetDefault("sync.require_confirmation_on_mass_delete", false)

	v.SetDefault("metrics.disabled", false)
	v.SetDefault("metrics.endpoint", "https://gastownhall-eventsapi.com/mp/collect")

	// Federation configuration (optional Dolt remote)
	v.SetDefault("federation.remote", "")                          // e.g., dolthub://org/beads, gs://bucket/beads, s3://bucket/beads, az://account.blob.core.windows.net/container/beads
	v.SetDefault("federation.sovereignty", "")                     // T1 | T2 | T3 | T4 (empty = no restriction)
	v.SetDefault("federation.allowed-remote-patterns", []string{}) // glob patterns restricting allowed remote URLs (enterprise lockdown)
	v.SetDefault("federation.exclude_types", []string{"wisp"})     // issue types excluded from federation push (privacy filter)

	// Push configuration defaults
	v.SetDefault("no-push", false)

	// Agent profile configuration (gh#3423, follow-up to #4220)
	// Explicit runtime knob for the policy profile (git/commit authority)
	// documented in docs/getting-started/ide-setup.md. `bd prime` uses this to select its
	// close-protocol wording. Values: conservative | minimal | team-maintainer.
	// Invalid values fall back to "conservative" (see GetAgentProfile).
	v.SetDefault("agent.profile", string(ProfileConservative))

	// Create command defaults
	v.SetDefault("create.require-description", false)

	// Validation configuration defaults (bd-t7jq)
	// Values: "warn" | "error" | "none"
	// - "none": no validation (default, backwards compatible)
	// - "warn": validate and print warnings but proceed
	// - "error": validate and fail on missing sections
	v.SetDefault("validation.on-create", "none")
	v.SetDefault("validation.on-close", "none")
	v.SetDefault("validation.on-sync", "none")

	// Metadata schema validation (GH#1416 Phase 2)
	// - "none": no metadata schema validation (default)
	// - "warn": validate and print warnings but proceed
	// - "error": validate and reject invalid metadata
	v.SetDefault("validation.metadata.mode", "none")

	// Hierarchy configuration defaults (GH#995)
	// Maximum nesting depth for hierarchical IDs (e.g., bd-abc.1.2.3)
	// Default matches types.MaxHierarchyDepth constant
	v.SetDefault("hierarchy.max-depth", 3)

	// Git configuration defaults (GH#600)
	v.SetDefault("git.author", "")         // Override commit author (e.g., "beads-bot <beads@example.com>")
	v.SetDefault("git.no-gpg-sign", false) // Disable GPG signing for beads commits

	// Directory-aware label scoping (GH#541)
	// Maps directory patterns to labels for automatic filtering in monorepos
	v.SetDefault("directory.labels", map[string]string{})

	// Backup configuration defaults (JSONL export to .beads/backup/)
	v.SetDefault("backup.enabled", false)
	v.SetDefault("backup.interval", "15m")
	// size-cap-mb pauses auto-backup once the destination exceeds this size
	// (ga-y6gjv). BackupSync only ever transfers new chunks — it never
	// prunes ones that became unreachable on the source DB — and Dolt
	// exposes no way to GC a backup destination in place (it is a bare
	// chunk-store directory with no .dolt repo-root marker, so neither the
	// standalone dolt CLI nor CALL DOLT_GC can operate on it directly), so
	// without a hard cap the directory can only grow forever. Default
	// 2048MB; size-warn-interval throttles how often the pause is
	// re-announced once the cap is hit, so it doesn't spam every command.
	v.SetDefault("backup.size-cap-mb", 2048)
	v.SetDefault("backup.size-warn-interval", "24h")
	v.SetDefault("backup.git-push", false)
	v.SetDefault("backup.git-repo", "")

	// Auto-export: optional JSONL export after mutations for viewers,
	// interchange, and backup. It is not cross-machine sync; Dolt remotes are
	// the source of truth for sync. Viewer integrations can opt in explicitly.
	v.SetDefault("export.auto", false)
	v.SetDefault("export.interval", "60s")
	v.SetDefault("export.path", "issues.jsonl") // relative to .beads/; canonical name
	v.SetDefault("export.git-add", false)

	// Auto-import: legacy compatibility fallback for projects that have not
	// configured a Dolt remote yet. Hook code skips this path when sync.remote
	// is configured because JSONL import is upsert-only, not reconciliation.
	v.SetDefault("import.auto", true)
	v.SetDefault("import.path", "issues.jsonl") // relative to .beads/; canonical import name

	// AI configuration defaults
	v.SetDefault("ai.model", "claude-haiku-4-5-20251001")
	v.SetDefault("ai.base_url", "")

	// List command defaults
	v.SetDefault("list.limit", 50)

	// Output configuration (GH#1384)
	// Controls title display in command feedback messages.
	// 0 = hide title, N > 0 = truncate to N chars with "…"
	v.SetDefault("output.title-length", 255)

	// External projects for cross-project dependency resolution (bd-h807)
	// Maps project names to paths for resolving external: blocked_by references
	v.SetDefault("external_projects", map[string]string{})

	// Load config files: lowest priority first, each MergeInConfig overwrites
	if len(configPaths) > 0 {
		localConfigPath, err = mergeConfigFiles(v, configPaths, primaryConfigPath)
		if err != nil {
			return err
		}
	} else {
		// No config.yaml found - use defaults and environment variables
		debug.Logf("Debug: no config.yaml found; using defaults and environment variables\n")
	}

	projectConfigPath = primaryConfigPath
	projectPaths := append([]string{}, configPaths[userConfigPathCount:]...)
	// A workspace .beads directory can double as a user config location —
	// ~/.beads/config.yaml is the legacy user path — so the workspace's own
	// config.yaml can land in the user slice too. The project role wins:
	// committed configuration must never confirm itself as private.
	if primaryConfigPath != "" {
		projectPaths = append(projectPaths, primaryConfigPath)
	}
	if localConfigPath != "" {
		projectPaths = append(projectPaths, localConfigPath)
	}
	projectConfigKeys = configKeys(projectPaths...)
	userConfigValues = configStringValues(dropProjectPaths(configPaths[:userConfigPathCount], projectPaths)...)
	return nil
}

// mergeConfigFiles loads configPaths, ordered lowest priority first, into cv,
// then the config.local.yaml beside primaryConfigPath, if there is one. It
// returns that local file's path, whether or not the file exists, and "" when
// there is no primaryConfigPath.
func mergeConfigFiles(cv *viper.Viper, configPaths []string, primaryConfigPath string) (string, error) {
	cv.SetConfigFile(configPaths[0])
	if err := cv.ReadInConfig(); err != nil {
		return "", fmt.Errorf("error reading config file: %w", err)
	}
	debug.Logf("Debug: loaded config from %s\n", configPaths[0])

	for _, p := range configPaths[1:] {
		cv.SetConfigFile(p)
		if err := cv.MergeInConfig(); err != nil {
			return "", fmt.Errorf("error merging config file %s: %w", p, err)
		}
		debug.Logf("Debug: merged config from %s\n", p)
	}

	// Restore primary config path as ConfigFileUsed (used by SaveConfigValue,
	// ResolveExternalProjectPath, etc.)
	cv.SetConfigFile(primaryConfigPath)

	// Merge local config overrides if present (config.local.yaml)
	// This allows machine-specific settings without polluting tracked config
	if primaryConfigPath == "" {
		return "", nil
	}
	localConfigPath := filepath.Join(filepath.Dir(primaryConfigPath), LocalConfigFileName)
	if _, err := os.Stat(localConfigPath); err != nil {
		return localConfigPath, nil
	}
	cv.SetConfigFile(localConfigPath)
	if err := cv.MergeInConfig(); err != nil {
		return "", fmt.Errorf("error merging local config file: %w", err)
	}
	debug.Logf("Debug: merged local config from %s\n", localConfigPath)
	// Restore primary as ConfigFileUsed
	cv.SetConfigFile(primaryConfigPath)
	return localConfigPath, nil
}

// WorkspaceBool is GetBool(key) as bd run inside the workspace at beadsDir
// would answer it, without touching the loaded configuration. It reads the
// files workspaceConfig merges. envValue is the value of key's BD_ environment
// variable as bd there would see it, "" for none.
func WorkspaceBool(beadsDir, key, envValue string) (bool, error) {
	wv, err := workspaceConfig(beadsDir)
	if err != nil {
		return false, err
	}
	if envValue != "" {
		wv.Set(key, envValue)
	}
	return wv.GetBool(key), nil
}

// WorkspaceString is GetString(key) as the config files of the workspace at
// beadsDir answer it for bd run inside it: WorkspaceBool for a string, without
// the environment.
func WorkspaceString(beadsDir, key string) (string, error) {
	wv, err := workspaceConfig(beadsDir)
	if err != nil {
		return "", err
	}
	return wv.GetString(key), nil
}

// workspaceConfig merges the files Initialize merges for bd run inside the
// workspace at beadsDir, the user config.yaml files and then the workspace's
// config.yaml with the config.local.yaml beside it, so keys match and values
// convert as they do there. Unlike Initialize it reads no other directory's
// project config, and a file that cannot be read or parsed is an error.
func workspaceConfig(beadsDir string) (*viper.Viper, error) {
	var configPaths []string
	for _, path := range UserConfigYamlSearchPaths() {
		if userConfigPathExists(path) {
			configPaths = append(configPaths, path)
		}
	}
	primary := filepath.Join(beadsDir, ProjectConfigFileName)
	switch _, err := os.Stat(primary); {
	case err == nil:
		configPaths = append(configPaths, primary)
	case os.IsNotExist(err):
		primary = ""
	default:
		return nil, fmt.Errorf("reading workspace config: %w", err)
	}

	wv := viper.New()
	wv.SetConfigType("yaml")
	if len(configPaths) > 0 {
		if _, err := mergeConfigFiles(wv, configPaths, primary); err != nil {
			return nil, fmt.Errorf("parsing workspace config: %w", err)
		}
	}
	return wv, nil
}

// dropProjectPaths returns userPaths minus any entry naming the same file as
// a project path, compared the way ignoredConfigKey normalizes paths.
func dropProjectPaths(userPaths, projectPaths []string) []string {
	project := map[string]bool{}
	for _, p := range projectPaths {
		if k := ignoredConfigKey(p); k != "" {
			project[k] = true
		}
	}
	var out []string
	for _, p := range userPaths {
		if !project[ignoredConfigKey(p)] {
			out = append(out, p)
		}
	}
	return out
}

// ResetForTesting clears the config state, allowing Initialize() to be called again.
// This is intended for tests that need to change config.yaml between test steps.
// WARNING: Not thread-safe. Only call from single-threaded test contexts.
func ResetForTesting() {
	v = nil
	overriddenKeys = map[string]bool{}
	projectConfigKeys = map[string]bool{}
	userConfigValues = map[string]string{}
	projectConfigPath = ""
	dotenvMu.Lock()
	dotenvVars = map[string]string{}
	workspaceBeadsDir = ""
	dotenvMu.Unlock()
}

func configKeys(paths ...string) map[string]bool {
	keys := map[string]bool{}
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		fileConfig := viper.New()
		fileConfig.SetConfigFile(path)
		if err := fileConfig.ReadInConfig(); err != nil {
			continue
		}
		for _, key := range fileConfig.AllKeys() {
			keys[strings.ToLower(key)] = true
		}
	}
	return keys
}

func configStringValues(paths ...string) map[string]string {
	values := map[string]string{}
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		fileConfig := viper.New()
		fileConfig.SetConfigFile(path)
		if err := fileConfig.ReadInConfig(); err != nil {
			continue
		}
		for _, key := range fileConfig.AllKeys() {
			k := strings.ToLower(key)
			if val := strings.TrimSpace(fileConfig.GetString(key)); val != "" {
				values[k] = val
			}
		}
	}
	return values
}

// MarkDotenvValue records that key was populated from a project .beads/.env file
// rather than the caller's process environment.
func MarkDotenvValue(key, value string) {
	if key == "" {
		return
	}
	dotenvMu.Lock()
	dotenvVars[strings.ToUpper(key)] = value
	dotenvMu.Unlock()
}

// IsDotenvKey reports whether key's current non-empty environment value was
// imported from a project .beads/.env file.
func IsDotenvKey(key string) bool {
	val := os.Getenv(key)
	if val == "" {
		return false
	}
	dotenvMu.RLock()
	dotenvVal, ok := dotenvVars[strings.ToUpper(key)]
	dotenvMu.RUnlock()
	return ok && val == dotenvVal
}

// GTRootFromProjectEnvMarker names the environment variable bd sets to the
// imported value when it takes GT_ROOT from a project .beads/.env file. It lives
// in the environment rather than in process memory so a bd started by this one
// (a hook, gt, a mail delegate) inherits the provenance instead of seeing an
// already-exported GT_ROOT and treating it as the caller's own.
const GTRootFromProjectEnvMarker = "BD_GT_ROOT_FROM_DOTENV"

// MarkGTRootFromProjectEnv records that GT_ROOT was set to value from a project
// .beads/.env file because the caller's environment did not set it.
func MarkGTRootFromProjectEnv(value string) {
	_ = os.Setenv(GTRootFromProjectEnvMarker, value)
}

// GTRootFromProjectEnv reports whether the current GT_ROOT value was imported
// from a project .beads/.env file (by this process or a bd that started it)
// rather than exported by the caller. A GT_ROOT the caller exports themselves,
// or changes after the import, is not reported.
func GTRootFromProjectEnv() bool {
	gtRoot := os.Getenv("GT_ROOT")
	return gtRoot != "" && os.Getenv(GTRootFromProjectEnvMarker) == gtRoot
}

// PrivateGetenv returns os.Getenv(key) only when the value came from the caller's
// process environment rather than a project .beads/.env file.
func PrivateGetenv(key string) string {
	val := os.Getenv(key)
	if val == "" || IsDotenvKey(key) {
		return ""
	}
	return val
}

// RecordWorkspaceBeadsDir records the workspace .beads directory bd discovered
// on its own. Callers skip it for a directory a .beads/.env BEADS_DIR line
// selected, so endpoint pins stay keyed to the workspace holding that file.
func RecordWorkspaceBeadsDir(beadsDir string) {
	if beadsDir == "" {
		return
	}
	dotenvMu.Lock()
	workspaceBeadsDir = beadsDir
	dotenvMu.Unlock()
}

// WorkspaceBeadsDir returns the recorded workspace .beads directory, or empty.
func WorkspaceBeadsDir() string {
	dotenvMu.RLock()
	defer dotenvMu.RUnlock()
	return workspaceBeadsDir
}

// ProjectConfigFileUsed returns the project-level config.yaml path loaded by
// Initialize, or empty when no project config.yaml was loaded (even if a
// user-level global config file was loaded).
func ProjectConfigFileUsed() string {
	return projectConfigPath
}

// PrivateConfigValue returns the value of key from a private source — a
// non-dotenv process environment variable or a user-level global config file —
// or empty string when no private source defines key.
func PrivateConfigValue(key string) string {
	key = strings.ToLower(key)
	envKey := "BD_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
	if value := PrivateGetenv(envKey); value != "" {
		return value
	}
	for _, boundKey := range explicitEnvBindings[key] {
		if value := PrivateGetenv(boundKey); value != "" {
			return value
		}
	}
	return userConfigValues[key]
}

// IsFromProjectConfig reports whether key is defined by project configuration
// (.beads/config.yaml, .beads/config.local.yaml, or .beads/.env) and has not
// been confirmed by a private environment variable or user-level global config.
func IsFromProjectConfig(key string) bool {
	key = strings.ToLower(key)
	envKey := "BD_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
	if value := PrivateGetenv(envKey); value != "" {
		return false
	}
	for _, boundKey := range explicitEnvBindings[key] {
		if value := PrivateGetenv(boundKey); value != "" {
			return false
		}
	}
	if IsDotenvKey(envKey) {
		return true
	}
	for _, boundKey := range explicitEnvBindings[key] {
		if IsDotenvKey(boundKey) {
			return true
		}
	}
	if !projectConfigKeys[key] {
		return false
	}
	if userVal := userConfigValues[key]; userVal != "" && userVal == strings.TrimSpace(GetString(key)) {
		return false
	}
	return true
}

func worktreeFallbackConfigPath(repoPath string) string {
	gitDir, commonDir, ok := gitDirsForRepo(repoPath)
	if !ok || samePath(gitDir, commonDir) {
		return ""
	}

	if filepath.Base(commonDir) == ".git" {
		return filepath.Join(filepath.Dir(commonDir), ".beads", "config.yaml")
	}

	return filepath.Join(commonDir, ".beads", "config.yaml")
}

func gitDirsForRepo(repoPath string) (gitDir, commonDir string, ok bool) {
	cmd := exec.Command("git", "-C", repoPath, "rev-parse", "--git-dir", "--git-common-dir")
	// repoPath is the authority for this probe. Inherited Git routing such as
	// GIT_DIR overrides -C and can make startup read another repository's
	// shared-worktree config before command dispatch has begun. Scrubbing also
	// drops an inherited GIT_CEILING_DIRECTORIES, which widens rather than
	// narrows discovery: -C repoPath fixes where the search starts, not where it
	// stops, so dropping discovery ceilings can select a containing parent
	// repository above repoPath. That is the intended trade, and it applies here
	// too -- repoPath is the process working directory, not a proven repository
	// root. An explicit BEADS_CEILING_DIRECTORIES is the exception: it is
	// reapplied as the git ceiling (a no-op when unset).
	cmd.Env = ceiling.GitEnv(gitenv.ScrubRouting(os.Environ()))
	output, err := cmd.Output()
	if err != nil {
		return "", "", false
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) < 2 {
		return "", "", false
	}

	gitDir = gitPathForRepo(repoPath, strings.TrimSpace(lines[0]))
	commonDir = gitPathForRepo(repoPath, strings.TrimSpace(lines[1]))
	if gitDir == "" || commonDir == "" {
		return "", "", false
	}

	return gitDir, commonDir, true
}

func gitPathForRepo(repoPath, path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoPath, path)
	}

	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}

	return path
}

func samePath(left, right string) bool {
	if left == "" || right == "" {
		return left == right
	}
	return filepath.Clean(left) == filepath.Clean(right)
}

// ConfigSource represents where a configuration value came from
type ConfigSource string

const (
	SourceDefault    ConfigSource = "default"
	SourceConfigFile ConfigSource = "config_file"
	SourceEnvVar     ConfigSource = "env_var"
	SourceFlag       ConfigSource = "flag"
)

// ConfigOverride represents a detected configuration override
type ConfigOverride struct {
	Key            string
	EffectiveValue interface{}
	OverriddenBy   ConfigSource
	OriginalSource ConfigSource
	OriginalValue  interface{}
}

// GetValueSource returns the source of a configuration value.
// Priority (highest to lowest): env var > config file > default
// Note: Flag overrides are handled separately in main.go since viper doesn't know about cobra flags.
func GetValueSource(key string) ConfigSource {
	if v == nil {
		return SourceDefault
	}

	// Check if value is set from environment variable.
	// Use LookupEnv (not Getenv) so that explicitly-set-but-empty vars like
	// BD_BACKUP_ENABLED= are recognized as "set by the user" rather than
	// falling through to the default/auto-detect path.
	envKey := "BD_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
	if _, ok := os.LookupEnv(envKey); ok {
		return SourceEnvVar
	}

	// Check BEADS_ prefixed env vars for legacy compatibility
	beadsEnvKey := "BEADS_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
	if _, ok := os.LookupEnv(beadsEnvKey); ok {
		return SourceEnvVar
	}

	// Check if value is set in config file (as opposed to being a default)
	if v.InConfig(key) {
		return SourceConfigFile
	}

	// Check if value was explicitly set via Set() at runtime
	if overriddenKeys[key] {
		return SourceConfigFile
	}

	return SourceDefault
}

// EnvVarName returns the environment variable name that would override the given
// config key, if one is set. Returns the BD_ or BEADS_ prefixed name, or empty
// string if no env var is set for this key.
func EnvVarName(key string) string {
	envKey := "BD_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
	if _, ok := os.LookupEnv(envKey); ok {
		return envKey
	}
	beadsEnvKey := "BEADS_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
	if _, ok := os.LookupEnv(beadsEnvKey); ok {
		return beadsEnvKey
	}
	return ""
}

// CheckOverrides checks for configuration overrides and returns a list of detected overrides.
// This is useful for informing users when env vars or flags override config file values.
// flagOverrides is a map of key -> (flagValue, flagWasSet) for flags that were explicitly set.
func CheckOverrides(flagOverrides map[string]struct {
	Value  interface{}
	WasSet bool
}) []ConfigOverride {
	var overrides []ConfigOverride

	for key, flagInfo := range flagOverrides {
		if !flagInfo.WasSet {
			continue
		}

		source := GetValueSource(key)
		if source == SourceConfigFile || source == SourceEnvVar {
			// Flag is overriding a config file or env var value
			var originalValue interface{}
			switch v := flagInfo.Value.(type) {
			case bool:
				originalValue = GetBool(key)
			case string:
				originalValue = GetString(key)
			case int:
				originalValue = GetInt(key)
			default:
				originalValue = v
			}

			overrides = append(overrides, ConfigOverride{
				Key:            key,
				EffectiveValue: flagInfo.Value,
				OverriddenBy:   SourceFlag,
				OriginalSource: source,
				OriginalValue:  originalValue,
			})
		}
	}

	// Check for env var overriding config file
	if v != nil {
		for _, key := range v.AllKeys() {
			envSource := GetValueSource(key)
			if envSource == SourceEnvVar && v.InConfig(key) {
				// Env var is overriding config file value.
				// Use LookupEnv to detect presence — empty-string env vars
				// are still intentional overrides.
				envKey := "BD_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
				if _, ok := os.LookupEnv(envKey); !ok {
					envKey = "BEADS_" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
					if _, ok := os.LookupEnv(envKey); !ok {
						continue
					}
				}

				overrides = append(overrides, ConfigOverride{
					Key:            key,
					EffectiveValue: v.Get(key),
					OverriddenBy:   SourceEnvVar,
					OriginalSource: SourceConfigFile,
					OriginalValue:  nil, // We can't easily get the config file value separately
				})
			}
		}
	}

	return overrides
}

// LogOverride logs a message about a configuration override in verbose mode.
func LogOverride(override ConfigOverride) {
	var sourceDesc string
	switch override.OriginalSource {
	case SourceConfigFile:
		sourceDesc = "config file"
	case SourceEnvVar:
		sourceDesc = "environment variable"
	case SourceDefault:
		sourceDesc = "default"
	default:
		sourceDesc = string(override.OriginalSource)
	}

	var overrideDesc string
	switch override.OverriddenBy {
	case SourceFlag:
		overrideDesc = "command-line flag"
	case SourceEnvVar:
		overrideDesc = "environment variable"
	default:
		overrideDesc = string(override.OverriddenBy)
	}

	// Always emit to stderr when verbose mode is enabled (caller guards on verbose)
	fmt.Fprintf(os.Stderr, "Config: %s overridden by %s (was: %v from %s, now: %v)\n",
		override.Key, overrideDesc, override.OriginalValue, sourceDesc, override.EffectiveValue)
}

// SaveConfigValue sets a key-value pair and writes it to the config file.
// If no config file is currently loaded, it creates config.yaml in the given beadsDir.
// Only the specified key is modified; other file contents are preserved.
func SaveConfigValue(key string, value interface{}, beadsDir string) error {
	if v == nil {
		return fmt.Errorf("config not initialized")
	}
	v.Set(key, value)

	configPath := v.ConfigFileUsed()
	if configPath == "" {
		configPath = filepath.Join(beadsDir, "config.yaml")
		v.SetConfigFile(configPath)
	}

	// Read existing file contents to avoid dumping all merged viper state
	// (defaults, env vars, overrides) into the config file.
	existing := make(map[string]interface{})
	if data, err := os.ReadFile(filepath.Clean(configPath)); err == nil {
		_ = yaml.Unmarshal(data, &existing)
	}

	// Set the single key using dot-path splitting for nested keys (e.g. "routing.mode").
	setNestedKey(existing, key, value)

	out, err := yaml.Marshal(existing)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return os.WriteFile(configPath, out, 0o600)
}

// setNestedKey sets a value in a nested map using a dot-separated key path.
func setNestedKey(m map[string]interface{}, key string, value interface{}) {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) == 1 {
		m[key] = value
		return
	}
	sub, ok := m[parts[0]].(map[string]interface{})
	if !ok {
		sub = make(map[string]interface{})
		m[parts[0]] = sub
	}
	setNestedKey(sub, parts[1], value)
}

// GetString retrieves a string configuration value
func GetString(key string) string {
	if v == nil {
		return ""
	}
	return v.GetString(key)
}

// GetStringFromDir reads a single string configuration value directly from
// <beadsDir>/config.yaml without using or modifying global viper state.
// This is intended for library consumers that call NewFromConfigWithOptions
// without first invoking config.Initialize().
//
// The key uses dotted notation (e.g. "dolt.auto-start"). YAML booleans and
// numbers are coerced to their string representations ("true", "false", etc.).
// Returns "" if the file is absent, the key is not found, or any error occurs.
func GetStringFromDir(beadsDir, key string) string {
	configPath := filepath.Join(beadsDir, "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	var root map[string]interface{}
	if err := yaml.Unmarshal(data, &root); err != nil {
		return ""
	}
	// Match Viper's precedence: an exact top-level key wins over dotted-path
	// descent when a file contains both spellings.
	if val, ok := root[key]; ok {
		return configValueString(val)
	}
	parts := strings.SplitN(key, ".", 2)
	node := root
	for len(parts) == 2 {
		val, ok := node[parts[0]]
		if !ok {
			return ""
		}
		m, ok := val.(map[string]interface{})
		if !ok {
			return ""
		}
		node = m
		parts = strings.SplitN(parts[1], ".", 2)
	}
	val, ok := node[parts[0]]
	if !ok {
		return ""
	}
	return configValueString(val)
}

func configValueString(val interface{}) string {
	switch s := val.(type) {
	case string:
		return s
	default:
		return fmt.Sprintf("%v", s)
	}
}

// GetBool retrieves a boolean configuration value
func GetBool(key string) bool {
	if v == nil {
		return false
	}
	return v.GetBool(key)
}

// HooksManageKey and GitignoreManageKey are the per-repository opt-outs a
// repository sets in its tracked .beads/config.yaml when it manages its own git
// hooks or its own .beads/.gitignore. Both default to true.
const (
	HooksManageKey     = "hooks.manage"
	GitignoreManageKey = "gitignore.manage"
)

// HooksManaged reports whether bd may install, reinstall, inject into or
// migrate git hooks. It is false only when hooks.manage is set to false.
//
// beadsDir names the .beads directory of the workspace being acted on, for a
// caller handed a workspace other than the one this process loaded its
// configuration from (bd doctor <path>, bd init's target). An empty beadsDir
// answers for the loaded workspace. See ResolveManageSetting for the layers.
func HooksManaged(beadsDir string) bool {
	return ResolveManageSetting(beadsDir, HooksManageKey).Managed
}

// GitignoreManaged reports whether bd may create, append to or rewrite
// .beads/.gitignore, and add its patterns to the project .gitignore. It is
// false only when gitignore.manage is set to false. beadsDir is read as for
// HooksManaged.
func GitignoreManaged(beadsDir string) bool {
	return ResolveManageSetting(beadsDir, GitignoreManageKey).Managed
}

// ManageLayer names the configuration layer a manage key was read from.
type ManageLayer int

const (
	// ManageDefault: no layer sets the key, so the default, true, applies.
	ManageDefault ManageLayer = iota
	// ManageEnv: the BD_ environment variable (BD_HOOKS_MANAGE,
	// BD_GITIGNORE_MANAGE).
	ManageEnv
	// ManageWorkspaceLocal: the workspace's machine-local config.local.yaml.
	ManageWorkspaceLocal
	// ManageWorkspace: the workspace's tracked config.yaml, the file
	// `bd config set` writes.
	ManageWorkspace
	// ManageUser: a user-level config.yaml, which applies in every workspace.
	ManageUser
)

// ManageSetting is a resolved hooks.manage or gitignore.manage value.
type ManageSetting struct {
	Managed bool
	Layer   ManageLayer
	// Source names what answered: the environment variable, or the path of
	// the config file. Value is the raw value it holds. Both are empty for
	// ManageDefault.
	Source string
	Value  string
}

// ResolveManageSetting resolves key (HooksManageKey or GitignoreManageKey) for
// the workspace whose .beads directory is beadsDir. An empty beadsDir means the
// workspace this process loaded its configuration from (the project config
// Initialize found, by walking up or through BEADS_DIR). Both forms read the
// same files the same way, so every caller in one process gets one answer for
// one workspace, and a command acting on another workspace (bd doctor <path>,
// bd init's target) never applies the launching workspace's choice to it.
//
// The layers, highest first, are the ones Initialize merges: the BD_
// environment variable, the workspace's config.local.yaml (read only beside a
// config.yaml, as Initialize merges it) and config.yaml, then the user-level
// config files from the documented one down to the legacy one
// (UserConfigYamlSearchPaths reversed). No layer setting the key leaves the
// default, true.
//
// The highest layer that sets the key answers, even with a value
// strconv.ParseBool does not accept: such a value reads as the default, never
// as a reason to fall through to a lower layer's false. The keys are opt-outs,
// so only an unambiguous false stops bd from writing; `bd config set` refuses
// any other value. A file that cannot be read or parsed sets nothing.
func ResolveManageSetting(beadsDir, key string) ManageSetting {
	envVar := manageEnvVar(key)
	if raw, ok := os.LookupEnv(envVar); ok && raw != "" {
		return newManageSetting(ManageEnv, envVar, raw)
	}
	if beadsDir == "" && projectConfigPath != "" {
		beadsDir = filepath.Dir(projectConfigPath)
	}
	for _, file := range manageLayerFiles(beadsDir) {
		raw, present, err := yamlValueAtPath(file.path, key, true)
		if !present {
			continue
		}
		if err != nil {
			// A map or a list at the key: set, but not to a bool.
			raw = ""
		}
		return newManageSetting(file.layer, file.path, raw)
	}
	return ManageSetting{Managed: true, Layer: ManageDefault}
}

func newManageSetting(layer ManageLayer, source, raw string) ManageSetting {
	managed, ok := ParseUserConfigBool(raw)
	return ManageSetting{Managed: managed || !ok, Layer: layer, Source: source, Value: raw}
}

type manageLayerFile struct {
	layer ManageLayer
	path  string
}

// manageLayerFiles lists the files a manage key is read from, highest priority
// first; see ResolveManageSetting.
func manageLayerFiles(beadsDir string) []manageLayerFile {
	var files []manageLayerFile
	if beadsDir != "" {
		project := filepath.Join(beadsDir, ProjectConfigFileName)
		if _, err := os.Stat(project); err == nil {
			files = append(files,
				manageLayerFile{ManageWorkspaceLocal, filepath.Join(beadsDir, LocalConfigFileName)},
				manageLayerFile{ManageWorkspace, project})
		}
	}
	userPaths := UserConfigYamlSearchPaths()
	for i := len(userPaths) - 1; i >= 0; i-- {
		files = append(files, manageLayerFile{ManageUser, userPaths[i]})
	}
	return files
}

// manageEnvVar is the variable viper's AutomaticEnv binds to key.
func manageEnvVar(key string) string {
	return "BD_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
}

// GetInt retrieves an integer configuration value
func GetInt(key string) int {
	if v == nil {
		return 0
	}
	return v.GetInt(key)
}

// GetDuration retrieves a duration configuration value
func GetDuration(key string) time.Duration {
	if v == nil {
		return 0
	}
	return v.GetDuration(key)
}

// Set sets a configuration value
func Set(key string, value interface{}) {
	if v != nil {
		v.Set(key, value)
		overriddenKeys[key] = true
	}
}

// BindPFlag is reserved for future use if we want to bind Cobra flags directly to Viper
// For now, we handle flag precedence manually in PersistentPreRun
// Uncomment and implement if needed:
//
// func BindPFlag(key string, flag *pflag.Flag) error {
// 	if v == nil {
// 		return fmt.Errorf("viper not initialized")
// 	}
// 	return v.BindPFlag(key, flag)
// }

// DefaultAIModel returns the configured AI model identifier.
// Override via: bd config set ai.model "model-name" or BD_AI_MODEL=model-name
func DefaultAIModel() string {
	return GetString("ai.model")
}

// DefaultAIModelFor returns the model for Anthropic-compatible AI calls,
// accounting for which provider the resolved key selects: an explicitly
// configured ai.model always wins; otherwise a MiniMax-selected key gets a
// MiniMax-served default (MINIMAX_MODEL env > MiniMaxDefaultModel), since
// MiniMax does not serve the Claude default model.
func DefaultAIModelFor(keySource AIAPIKeySource) string {
	if GetValueSource("ai.model") != SourceDefault {
		return GetString("ai.model")
	}
	if keySource == AIAPIKeySourceMiniMaxEnv {
		if m := os.Getenv("MINIMAX_MODEL"); m != "" {
			return m
		}
		return MiniMaxDefaultModel
	}
	return GetString("ai.model")
}

// AIAPIKeySource identifies where the active Anthropic-compatible API key came from.
type AIAPIKeySource string

const (
	AIAPIKeySourceNone         AIAPIKeySource = ""
	AIAPIKeySourceAnthropicEnv AIAPIKeySource = "ANTHROPIC_API_KEY" //nolint:gosec // Environment variable name, not a credential.
	AIAPIKeySourceMiniMaxEnv   AIAPIKeySource = "MINIMAX_API_KEY"   //nolint:gosec // Environment variable name, not a credential.
	AIAPIKeySourceConfig       AIAPIKeySource = "ai.api_key"
	AIAPIKeySourceExplicit     AIAPIKeySource = "explicit"

	MiniMaxDefaultBaseURL = "https://api.minimax.io/anthropic"

	// MiniMaxDefaultModel is used when MINIMAX_API_KEY selected the key and
	// the user did not configure ai.model: MiniMax's Anthropic-compatible
	// endpoint does not serve the Claude default model, so key-only setup
	// must route to a model MiniMax actually hosts. Override with
	// MINIMAX_MODEL or ai.model.
	MiniMaxDefaultModel = "MiniMax-M2"
)

// ResolveAIAPIKey returns the API key for Anthropic-compatible AI calls.
//
// Precedence: ANTHROPIC_API_KEY > MINIMAX_API_KEY > ai.api_key > explicit.
func ResolveAIAPIKey(explicit string) (string, AIAPIKeySource) {
	if envKey := os.Getenv("ANTHROPIC_API_KEY"); envKey != "" {
		return envKey, AIAPIKeySourceAnthropicEnv
	}
	if envKey := os.Getenv("MINIMAX_API_KEY"); envKey != "" {
		return envKey, AIAPIKeySourceMiniMaxEnv
	}
	if configKey := GetString("ai.api_key"); configKey != "" {
		return configKey, AIAPIKeySourceConfig
	}
	if explicit != "" {
		return explicit, AIAPIKeySourceExplicit
	}
	return "", AIAPIKeySourceNone
}

// DefaultAIBaseURL returns the configured base URL for Anthropic-compatible AI calls.
//
// Precedence: ai.base_url (or BD_AI_BASE_URL) > MINIMAX_BASE_URL > MiniMax default
// when MINIMAX_API_KEY selected the key. Empty means use the SDK's Anthropic default.
func DefaultAIBaseURL(keySource AIAPIKeySource) string {
	if baseURL := GetString("ai.base_url"); baseURL != "" {
		return baseURL
	}
	if keySource == AIAPIKeySourceMiniMaxEnv {
		if baseURL := os.Getenv("MINIMAX_BASE_URL"); baseURL != "" {
			return baseURL
		}
		return MiniMaxDefaultBaseURL
	}
	return ""
}

// AllSettings returns all configuration settings as a map
func AllSettings() map[string]interface{} {
	if v == nil {
		return map[string]interface{}{}
	}
	return v.AllSettings()
}

// AllKeys returns all keys in the viper registry (defaults + config file + env).
// Keys are returned in lowercase dot-notation (e.g., "federation.remote").
func AllKeys() []string {
	if v == nil {
		return nil
	}
	return v.AllKeys()
}

// ConfigFileUsed returns the path to the config file that was loaded.
// Returns empty string if no config file was found or viper is not initialized.
// This is useful for resolving relative paths from the config file's directory.
func ConfigFileUsed() string {
	if v == nil {
		return ""
	}
	return v.ConfigFileUsed()
}

// GetStringSlice retrieves a string slice configuration value
func GetStringSlice(key string) []string {
	if v == nil {
		return []string{}
	}
	return v.GetStringSlice(key)
}

// GetStringMapString retrieves a map[string]string configuration value
func GetStringMapString(key string) map[string]string {
	if v == nil {
		return map[string]string{}
	}
	return v.GetStringMapString(key)
}

// GetDirectoryLabels returns labels for the current working directory based on config.
// It checks directory.labels config for matching patterns.
// Returns nil if no labels are configured for the current directory.
func GetDirectoryLabels() []string {
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}

	dirLabels := GetStringMapString("directory.labels")
	if len(dirLabels) == 0 {
		return nil
	}

	// Check each configured directory pattern
	for pattern, label := range dirLabels {
		// Support both exact match and suffix match
		// e.g., "packages/maverick" matches "/path/to/repo/packages/maverick"
		if strings.HasSuffix(cwd, pattern) || strings.HasSuffix(cwd, filepath.Clean(pattern)) {
			return []string{label}
		}
		// Also try as a path prefix (user might be in a subdirectory)
		if strings.Contains(cwd, "/"+pattern+"/") || strings.Contains(cwd, "/"+pattern) {
			return []string{label}
		}
	}

	return nil
}

// MultiRepoConfig contains configuration for multi-repo support
type MultiRepoConfig struct {
	Primary    string   // Primary repo path (where canonical issues live)
	Additional []string // Additional repos to hydrate from
}

// GetMultiRepoConfig retrieves multi-repo configuration
// Returns nil if multi-repo is not configured (single-repo mode)
func GetMultiRepoConfig() *MultiRepoConfig {
	if v == nil {
		return nil
	}

	// Check if repos.primary is set (indicates multi-repo mode)
	primary := v.GetString("repos.primary")
	if primary == "" {
		return nil // Single-repo mode
	}

	return &MultiRepoConfig{
		Primary:    primary,
		Additional: v.GetStringSlice("repos.additional"),
	}
}

// GetExternalProjects returns the external_projects configuration.
// Maps project names to paths for cross-project dependency resolution.
// Example config.yaml:
//
//	external_projects:
//	  beads: ../beads
//	  other-project: /absolute/path/to/other-project
func GetExternalProjects() map[string]string {
	return GetStringMapString("external_projects")
}

// ResolveExternalProjectPath resolves a project name to its absolute path.
// Returns empty string if project not configured or path doesn't exist.
func ResolveExternalProjectPath(projectName string) string {
	projects := GetExternalProjects()
	path, ok := projects[projectName]
	if !ok {
		return ""
	}

	// Resolve relative paths from repo root (parent of .beads/), NOT CWD.
	// This ensures paths like "../beads" in config resolve correctly
	// when running from different directories.
	if !filepath.IsAbs(path) {
		// Config is at .beads/config.yaml, so go up twice to get repo root
		configFile := ConfigFileUsed()
		if configFile != "" {
			repoRoot := filepath.Dir(filepath.Dir(configFile)) // .beads/config.yaml -> repo/
			path = filepath.Join(repoRoot, path)
		} else {
			// Fallback: resolve from CWD (legacy behavior)
			cwd, err := os.Getwd()
			if err != nil {
				return ""
			}
			path = filepath.Join(cwd, path)
		}
	}

	// Verify path exists
	if _, err := os.Stat(path); err != nil {
		return ""
	}

	return path
}

// GetIdentity resolves the user's identity for messaging.
// Priority chain:
//  1. flagValue (if non-empty, from --identity flag)
//  2. BEADS_IDENTITY env var / config.yaml identity field (via viper)
//  3. git config user.name
//  4. hostname
//
// The Git lookup discards custom GIT_CONFIG_GLOBAL paths and other routing
// overrides, while retaining explicit config suppression. Set user.name in
// the default global config location when global config is enabled.
func GetIdentity(flagValue string) string {
	// 1. Command-line flag takes precedence
	if flagValue != "" {
		return flagValue
	}

	// 2. BEADS_IDENTITY env var or config.yaml identity (viper handles both)
	if identity := GetString("identity"); identity != "" {
		return identity
	}

	// 3. git config user.name
	cmd := exec.Command("git", "config", "user.name")
	cmd.Env = gitenv.ScrubRouting(os.Environ())
	if output, err := cmd.Output(); err == nil {
		if gitUser := strings.TrimSpace(string(output)); gitUser != "" {
			return gitUser
		}
	}

	// 4. hostname
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		return hostname
	}

	return "unknown"
}

// NodeID returns the identity of THIS replica: the beads STORE that grants
// and enforces leases here. A lease is enforceable exactly as far as that
// store reaches, and the replica-aware reclaim guard
// (issueops.ReclaimExpiredLeasesInTx) refuses to revert a lease some OTHER
// node granted.
//
// It is read from BEADS_NODE_ID / BD_NODE_ID, or node_id in config.yaml, and
// from nowhere else. It deliberately does NOT fall back to os.Hostname(),
// because the hostname answers the wrong question — it names the client
// PROCESS's machine, not the store:
//
//   - With a shared or remote dolt sql-server (BEADS_DOLT_SERVER_HOST, or any
//     ServerModeExternal deployment — systemd, Docker, Hosted Dolt, a VPS),
//     many hosts are clients of ONE store. There is no sync interval between
//     them and no stale liveness view to defend against, but per-hostname
//     identity would make a supervisor unable to reap any worker's lease —
//     reclaim would return 0 forever and every dead worker's unit would sit
//     in_progress permanently.
//   - In a container the hostname is the container ID, regenerated on every
//     run, so a replaced worker's own single-machine leases would look
//     foreign to its successor.
//   - On macOS/DHCP the transient hostname changes with the network.
//
// Each of those is a fail-CLOSED regression on a deployment that has no
// federation at all, which is a far worse failure than the cross-replica
// reclaim this guard exists to prevent. So the guard is armed only where an
// operator has said, explicitly, that this store is one replica among
// several. "" means "this deployment does not name its replicas" and is the
// default: every consumer degrades to the pre-replica-aware behavior rather
// than fail closed.
func NodeID() string {
	return strings.TrimSpace(GetString("node_id"))
}

// FederationConfig holds the federation (Dolt remote) configuration.
type FederationConfig struct {
	Remote       string      // dolthub://org/beads, gs://bucket/beads, s3://bucket/beads
	Sovereignty  Sovereignty // T1, T2, T3, T4
	ExcludeTypes []string    // issue types excluded from federation push (e.g. ["wisp"])
}

// GetFederationConfig returns the current federation configuration.
func GetFederationConfig() FederationConfig {
	return FederationConfig{
		Remote:       GetString("federation.remote"),
		Sovereignty:  GetSovereignty(),
		ExcludeTypes: GetStringSlice("federation.exclude_types"),
	}
}

// GetCustomTypesFromYAML retrieves custom issue types from config.yaml.
// This is used as a fallback when the database doesn't have types.custom set yet
// (e.g., during bd init auto-import before the database is fully configured).
// Returns nil if no custom types are configured in config.yaml.
func GetCustomTypesFromYAML() []string {
	return getConfigList("types.custom")
}

// GetInfraTypesFromYAML retrieves infrastructure type names from config.yaml.
// Infrastructure types are routed to the wisps table instead of the versioned issues table.
// Returns nil if no infra types are configured in config.yaml (caller should use defaults).
func GetInfraTypesFromYAML() []string {
	return getConfigList("types.infra")
}

// GetRetainedTypesFromYAML reports a types.retained key in config.yaml (or
// BD_TYPES_RETAINED). The setting is read from the workspace database ONLY —
// a sweep never consults this layer, because the rule must be the same for
// every client of a shared workspace — so the one use of this value is to warn
// that it is ignored. Returns nil if the key is absent.
func GetRetainedTypesFromYAML() []string {
	return getConfigList("types.retained")
}

// RetainedTypesYAMLWarning is the warning for a types.retained key in
// config.yaml (or BD_TYPES_RETAINED), or "" when there is none. Every command
// that honors the setting prints it before it selects: the key here would
// otherwise look like protection while protecting nothing.
func RetainedTypesYAMLWarning() string {
	names := GetRetainedTypesFromYAML()
	if len(names) == 0 {
		return ""
	}
	list := strings.Join(names, ",")
	return fmt.Sprintf("types.retained in config.yaml (%s) is ignored: it is read from the workspace database only; set it with `bd config set types.retained %s`", list, list)
}

// NoDBObsoleteWarning is the warning for an effective no-db=true (any config
// file Initialize merges, or BD_NO_DB), or "" when it is off. The JSONL-only
// mode the key selected is gone and nothing reads it any more, so every
// command still opens the Dolt database; the warning says so instead of
// letting the key look like it took effect (GH#7387). Its remedy names every
// file the key can come from: `bd config unset no-db` edits only the
// workspace config.yaml, so a user-level or config.local.yaml entry would
// survive it and keep the warning printing.
func NoDBObsoleteWarning() string {
	if !GetBool("no-db") {
		return ""
	}
	return "no-db is obsolete and ignored: issues live in the Dolt database and .beads/issues.jsonl is only an export; remove it from the config.yaml or config.local.yaml that sets it (`bd config unset no-db` edits the workspace config.yaml), or unset BD_NO_DB"
}

// GetCustomStatusesFromYAML retrieves custom statuses from config.yaml.
// This is used as a fallback when the database doesn't have status.custom set yet
// or when the database connection is temporarily unavailable.
// Returns nil if no custom statuses are configured in config.yaml.
func GetCustomStatusesFromYAML() []string {
	return getConfigList("status.custom")
}

// MetadataValidationMode returns the metadata schema validation mode.
// Returns "none" if config is not initialized or mode is empty/unknown.
func MetadataValidationMode() string {
	if v == nil {
		return "none"
	}
	mode := v.GetString("validation.metadata.mode")
	switch mode {
	case "warn", "error":
		return mode
	default:
		return "none"
	}
}

// MetadataSchemaFields returns the raw field definitions from config.
// Returns nil if config is not initialized or no fields are defined.
// Each entry maps field name → map of properties (type, values, required, min, max).
func MetadataSchemaFields() map[string]interface{} {
	if v == nil {
		return nil
	}
	raw := v.Get("validation.metadata.fields")
	if raw == nil {
		return nil
	}
	// Viper returns map[string]interface{} for nested YAML maps
	if m, ok := raw.(map[string]interface{}); ok {
		return m
	}
	return nil
}

// DefaultAgentsFile is the default filename for agent instructions.
const DefaultAgentsFile = "AGENTS.md"

// AgentsFile returns the configured agents instruction filename.
// Returns DefaultAgentsFile ("AGENTS.md") if no custom value is set.
// Note: Use SafeAgentsFile() when the value will be used for file I/O,
// as config.yaml may be manually edited with invalid values.
func AgentsFile() string {
	if name := GetString("agents.file"); name != "" {
		return name
	}
	return DefaultAgentsFile
}

// SafeAgentsFile returns the configured agents filename after validation.
// If the stored config value is invalid (e.g. manually edited with traversal
// paths), it falls back to DefaultAgentsFile and logs a warning.
func SafeAgentsFile() string {
	name := AgentsFile()
	if err := ValidateAgentsFile(name); err != nil {
		debug.Logf("config: agents.file %q failed validation (%v), using default", name, err)
		return DefaultAgentsFile
	}
	return name
}

// ValidateAgentsFile checks that filename is safe to use as an agents file path.
// It rejects absolute paths, path separators, names longer than 255 characters,
// and non-markdown extensions. This is a pure string validation function — I/O
// checks (e.g. symlink detection) are deferred to the file write layer.
func ValidateAgentsFile(filename string) error {
	if filename == "" {
		return fmt.Errorf("agents file name must not be empty")
	}
	if len(filename) > 255 {
		return fmt.Errorf("agents file name exceeds 255 characters")
	}
	if strings.ContainsAny(filename, "/\\") {
		return fmt.Errorf("agents file must be a simple filename without path separators, got %q", filename)
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != ".md" {
		return fmt.Errorf("agents file must have .md extension, got %q", ext)
	}
	return nil
}

// getConfigList retrieves a list-typed configuration value from config.yaml,
// accepting either the YAML list form (e.g. `types: { custom: [step, wisp] }`)
// or the legacy comma-separated string form (e.g.
// `types.custom = "step,wisp"`). Entries are trimmed; empty entries are
// dropped. The dual-form support is required for project-extension
// types/statuses declared in .beads/config.yaml — see gastownhall/beads#4024.
func getConfigList(key string) []string {
	if v == nil {
		debug.Logf("config: viper not initialized, returning nil for key %q", key)
		return nil
	}

	// Try the YAML-list form first. Viper's GetStringSlice returns:
	//   * []string for a YAML sequence value,
	//   * []string{value} when the underlying value is a single string,
	//   * nil/empty when the key is unset.
	// Re-splitting each entry on comma covers the case where the entry is
	// itself a comma-separated string (legacy form bound via GetStringSlice).
	if slice := v.GetStringSlice(key); len(slice) > 0 {
		result := make([]string, 0, len(slice))
		for _, entry := range slice {
			for _, p := range strings.Split(entry, ",") {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					result = append(result, trimmed)
				}
			}
		}
		if len(result) > 0 {
			return result
		}
	}

	// Fallback to direct string retrieval for the comma-separated form when
	// GetStringSlice didn't surface a value (e.g. some viper builds short-
	// circuit GetStringSlice for pure-string values).
	value := v.GetString(key)
	if value == "" {
		return nil
	}

	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}
