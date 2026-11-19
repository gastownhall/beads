# bd — Complete Command Reference

Reference for bd v1.5.1. Generated from `bd help --all`.

## Table of Contents

### Working With Issues:

- [bd assign](#bd-assign) — Assign an issue to someone
- [bd children](#bd-children) — List child beads of a parent
- [bd close](#bd-close) — Close one or more issues
- [bd comment](#bd-comment) — Add a comment to an issue
- [bd comments](#bd-comments) — View or manage comments on an issue
  - [bd comments add](#bd-comments-add) — Add a comment to an issue
  - [bd comments list](#bd-comments-list) — Invalid — use bd comments &lt;issue-id&gt; to list comments
- [bd create](#bd-create) — Create a new issue (or batch from markdown/graph JSON)
- [bd create-form](#bd-create-form) — Create a new issue using an interactive form
- [bd delete](#bd-delete) — Delete one or more issues and clean up references
- [bd edit](#bd-edit) — Edit an issue field in $EDITOR
- [bd gate](#bd-gate) — Manage async coordination gates
  - [bd gate add-waiter](#bd-gate-add-waiter) — Add a waiter to a gate
  - [bd gate check](#bd-gate-check) — Evaluate gates and close resolved ones
  - [bd gate create](#bd-gate-create) — Create a gate that blocks an issue
  - [bd gate discover](#bd-gate-discover) — Discover await_id for gh:run gates
  - [bd gate list](#bd-gate-list) — List gate issues
  - [bd gate resolve](#bd-gate-resolve) — Manually resolve (close) a gate
  - [bd gate show](#bd-gate-show) — Show a gate issue
- [bd heartbeat](#bd-heartbeat) — Refresh the lease on an issue you hold in_progress
- [bd label](#bd-label) — Manage issue labels
  - [bd label add](#bd-label-add) — Add one or more labels to one or more issues
  - [bd label list](#bd-label-list) — List labels for an issue
  - [bd label list-all](#bd-label-list-all) — List all unique labels in the database
  - [bd label propagate](#bd-label-propagate) — Propagate a label from a parent issue to all its children
  - [bd label remove](#bd-label-remove) — Remove one or more labels from one or more issues
  - [bd label rename](#bd-label-rename) — Rename a label across every issue and wisp that carries it
- [bd link](#bd-link) — Link two issues with a dependency
- [bd list](#bd-list) — List issues
- [bd merge-slot](#bd-merge-slot) — Manage merge-slot gates for serialized conflict resolution
  - [bd merge-slot acquire](#bd-merge-slot-acquire) — Acquire the merge slot
  - [bd merge-slot check](#bd-merge-slot-check) — Check merge slot availability
  - [bd merge-slot create](#bd-merge-slot-create) — Create a merge slot bead for the current rig
  - [bd merge-slot release](#bd-merge-slot-release) — Release the merge slot
- [bd note](#bd-note) — Append a note to an issue
- [bd priority](#bd-priority) — Set the priority of an issue
- [bd promote](#bd-promote) — Promote a wisp to a permanent bead
- [bd provenance](#bd-provenance) — Append-only provenance event log
  - [bd provenance by-ref](#bd-provenance-by-ref) — List provenance events bound to a ref
  - [bd provenance log](#bd-provenance-log) — List provenance events for an issue
  - [bd provenance record](#bd-provenance-record) — Record a provenance event (idempotent)
- [bd q](#bd-q) — Quick capture: create issue and output only ID
- [bd query](#bd-query) — Query issues using a simple query language
- [bd reclaim](#bd-reclaim) — Revert stale-lease in_progress issues back to ready (dead-worker recovery)
- [bd reopen](#bd-reopen) — Reopen one or more closed issues
- [bd search](#bd-search) — Search issues by text query
- [bd set-state](#bd-set-state) — Set operational state (creates event + updates label)
- [bd show](#bd-show) — Show issue details
- [bd state](#bd-state) — Query the current value of a state dimension
  - [bd state list](#bd-state-list) — List all state dimensions on an issue
- [bd tag](#bd-tag) — Add a label to an issue
- [bd todo](#bd-todo) — Manage TODO items (convenience wrapper for task issues)
  - [bd todo add](#bd-todo-add) — Add a new TODO item
  - [bd todo done](#bd-todo-done) — Mark TODO(s) as done
  - [bd todo list](#bd-todo-list) — List TODO items
- [bd unclaim](#bd-unclaim) — Release a claimed issue
- [bd update](#bd-update) — Update one or more issues

### Views & Reports:

- [bd count](#bd-count) — Count issues matching filters
- [bd diff](#bd-diff) — Show changes between two commits or branches
- [bd find-duplicates](#bd-find-duplicates) — Find semantically similar issues using text analysis or AI
- [bd history](#bd-history) — Show version history for an issue
- [bd lint](#bd-lint) — Check issues for missing template sections
- [bd stale](#bd-stale) — Show stale issues (not updated recently)
- [bd status](#bd-status) — Show issue database overview and statistics
- [bd statuses](#bd-statuses) — List valid issue statuses
- [bd types](#bd-types) — List valid issue types
- [bd versions](#bd-versions) — List the recorded versions of a bead

### Dependencies & Structure:

- [bd dep](#bd-dep) — Manage dependencies
  - [bd dep add](#bd-dep-add) — Add a dependency
  - [bd dep cycles](#bd-dep-cycles) — Detect dependency cycles
  - [bd dep list](#bd-dep-list) — List dependencies or dependents of one or more issues
  - [bd dep relate](#bd-dep-relate) — Create a bidirectional relates_to link between issues
  - [bd dep remove](#bd-dep-remove) — Remove a dependency
  - [bd dep tree](#bd-dep-tree) — Show dependency tree
  - [bd dep unrelate](#bd-dep-unrelate) — Remove a relates_to link between issues
- [bd duplicate](#bd-duplicate) — Mark an issue as a duplicate of another
- [bd duplicates](#bd-duplicates) — Find and optionally merge duplicate issues
- [bd epic](#bd-epic) — Epic management commands
  - [bd epic close-eligible](#bd-epic-close-eligible) — Close epics where all children are complete
  - [bd epic status](#bd-epic-status) — Show epic completion status
- [bd graph](#bd-graph) — Display issue dependency graph
  - [bd graph check](#bd-graph-check) — Check dependency graph integrity
- [bd supersede](#bd-supersede) — Mark an issue as superseded by a replacement issue
- [bd swarm](#bd-swarm) — Swarm management for structured epics
  - [bd swarm create](#bd-swarm-create) — Create a swarm molecule from an epic
  - [bd swarm list](#bd-swarm-list) — List all swarm molecules
  - [bd swarm status](#bd-swarm-status) — Show current swarm status
  - [bd swarm validate](#bd-swarm-validate) — Validate epic structure for swarming

### Sync & Data:

- [bd backup](#bd-backup) — Back up your beads database
  - [bd backup init](#bd-backup-init) — Set up a Dolt backup destination
  - [bd backup remove](#bd-backup-remove) — Remove the configured backup destination
  - [bd backup restore](#bd-backup-restore) — Restore database from a Dolt backup
  - [bd backup status](#bd-backup-status) — Show last backup status
  - [bd backup sync](#bd-backup-sync) — Push database to configured Dolt backup
- [bd branch](#bd-branch) — List or create branches
- [bd conflicts](#bd-conflicts) — Inspect and resolve live merge conflicts
  - [bd conflicts list](#bd-conflicts-list) — List tables and issues with live merge conflicts
  - [bd conflicts resolve](#bd-conflicts-resolve) — Resolve merge conflicts with --ours or --theirs
  - [bd conflicts show](#bd-conflicts-show) — Show conflicted rows field by field (base/ours/theirs)
- [bd export](#bd-export) — Export issues to JSONL format
- [bd federation](#bd-federation) — Manage peer-to-peer federation (requires CGO)
- [bd import](#bd-import) — Import issues from a JSONL file or stdin into the database
- [bd restore](#bd-restore) — Restore the pre-compaction content of a compacted issue
- [bd sync](#bd-sync) — Pull, check for conflicts, repair is_blocked, and push (the federation loop)
- [bd vc](#bd-vc) — Version control operations
  - [bd vc commit](#bd-vc-commit) — Create a commit with all staged changes
  - [bd vc merge](#bd-vc-merge) — Merge a branch into the current branch
  - [bd vc status](#bd-vc-status) — Show current branch and uncommitted changes

### Setup & Configuration:

- [bd auth](#bd-auth) — Inspect and manage the credential bd sends to an HTTP server
  - [bd auth login](#bd-auth-login) — Log in to a server with the credentials file's method
  - [bd auth logout](#bd-auth-logout) — Log out of a server: end the method's session or drop its cached tokens
  - [bd auth status](#bd-auth-status) — Show which credential bd would send to a server, without sending it
  - [bd auth token](#bd-auth-token) — Print the bearer token bd would send to a server
- [bd bootstrap](#bd-bootstrap) — Non-destructive database setup for fresh clones and recovery
- [bd config](#bd-config) — Manage configuration settings
  - [bd config apply](#bd-config-apply) — Reconcile system state to match configuration
  - [bd config drift](#bd-config-drift) — Detect config-vs-reality inconsistencies
  - [bd config get](#bd-config-get) — Get a configuration value
  - [bd config list](#bd-config-list) — List all configuration
  - [bd config set](#bd-config-set) — Set a configuration value
  - [bd config set-many](#bd-config-set-many) — Set multiple configuration values in one operation
  - [bd config show](#bd-config-show) — Show all effective configuration with provenance
  - [bd config unset](#bd-config-unset) — Delete a configuration value
  - [bd config validate](#bd-config-validate) — Validate sync-related configuration
- [bd connect](#bd-connect) — Connect this directory to a named remote or a service URL
- [bd context](#bd-context) — Show effective backend identity and repository context
- [bd disconnect](#bd-disconnect) — Disconnect this directory from a named remote or service URL
- [bd dolt](#bd-dolt) — Configure Dolt database settings
  - [bd dolt clean-databases](#bd-dolt-clean-databases) — Drop stale test databases from the Dolt server
  - [bd dolt commit](#bd-dolt-commit) — Create a Dolt commit from pending changes
  - [bd dolt drop-database](#bd-dolt-drop-database) — Drop one named database from the Dolt server (recoverable via DOLT_UNDROP)
  - [bd dolt killall](#bd-dolt-killall) — Kill all orphan Dolt server processes
  - [bd dolt pull](#bd-dolt-pull) — Pull commits from Dolt remote
  - [bd dolt push](#bd-dolt-push) — Push commits to Dolt remote
  - [bd dolt remote](#bd-dolt-remote) — Manage Dolt remotes
  - [bd dolt secure-root](#bd-dolt-secure-root) — Give an existing proxied-server workspace's Dolt root account a password
  - [bd dolt set](#bd-dolt-set) — Set a Dolt configuration value
  - [bd dolt show](#bd-dolt-show) — Show current Dolt configuration with connection status
  - [bd dolt start](#bd-dolt-start) — Start the Dolt SQL server for this project
  - [bd dolt status](#bd-dolt-status) — Show Dolt engine status
  - [bd dolt stop](#bd-dolt-stop) — Stop the Dolt SQL server for this project
  - [bd dolt test](#bd-dolt-test) — Test connection to Dolt server
- [bd forget](#bd-forget) — Remove a persistent memory
- [bd hooks](#bd-hooks) — Manage git hooks for beads integration
  - [bd hooks install](#bd-hooks-install) — Install bd git hooks
  - [bd hooks list](#bd-hooks-list) — List installed git hooks status
  - [bd hooks run](#bd-hooks-run) — Execute a git hook (called by thin shims)
  - [bd hooks uninstall](#bd-hooks-uninstall) — Uninstall bd git hooks
- [bd human](#bd-human) — Show essential commands for human users
  - [bd human dismiss](#bd-human-dismiss) — Dismiss a human-needed bead
  - [bd human list](#bd-human-list) — List human-needed beads
  - [bd human respond](#bd-human-respond) — Respond to a human-needed bead
  - [bd human stats](#bd-human-stats) — Show summary statistics for human-needed beads
- [bd info](#bd-info) — Show database information
- [bd init](#bd-init) — Initialize bd in the current directory
- [bd kv](#bd-kv) — Key-value store commands
  - [bd kv clear](#bd-kv-clear) — Delete a key-value pair
  - [bd kv get](#bd-kv-get) — Get a value by key
  - [bd kv list](#bd-kv-list) — List all key-value pairs
  - [bd kv set](#bd-kv-set) — Set a key-value pair
- [bd memories](#bd-memories) — List or search persistent memories
- [bd migrate-personal](#bd-migrate-personal) — Move personal planning issues from the project database to your planning repo
- [bd onboard](#bd-onboard) — Display minimal snippet for agent instructions file
- [bd prime](#bd-prime) — Output AI-optimized workflow context
- [bd quickstart](#bd-quickstart) — Quick start guide for bd
- [bd recall](#bd-recall) — Retrieve a specific memory
- [bd remember](#bd-remember) — Store a persistent memory
- [bd remote](#bd-remote) — Manage personal HTTP and BDP services
  - [bd remote add](#bd-remote-add) — Register a personal service without contacting it
  - [bd remote default](#bd-remote-default) — Inspect, select or clear the user fallback
  - [bd remote list](#bd-remote-list) — List personal services
  - [bd remote login](#bd-remote-login) — Verify and save a login for a remote service
  - [bd remote logout](#bd-remote-logout) — Forget saved logins without removing remote registrations
  - [bd remote providers](#bd-remote-providers) — List available authentication providers
  - [bd remote remove](#bd-remote-remove) — Forget a personal service
  - [bd remote show](#bd-remote-show) — Inspect a personal service
  - [bd remote status](#bd-remote-status) — Inspect a login or verify protected access
  - [bd remote whoami](#bd-remote-whoami) — Inspect saved logins (opaque bearer identity is unknown)
- [bd setup](#bd-setup) — Setup integration with AI editors
- [bd where](#bd-where) — Show active beads location

### Maintenance:

- [bd batch](#bd-batch) — Run multiple write operations in a single database transaction
- [bd compact](#bd-compact) — Squash old Dolt commits to reduce history size
- [bd doctor](#bd-doctor) — Check and fix beads installation health (start here)
- [bd events](#bd-events) — Read and manage the durable events journal
  - [bd events export](#bd-events-export) — Print the entire journal from the beginning (JSON lines)
  - [bd events prune](#bd-events-prune) — Delete journal records below a sequence number (retention)
  - [bd events tail](#bd-events-tail) — Print journal records after a sequence number (JSON lines)
- [bd flatten](#bd-flatten) — Squash all Dolt history into a single commit
- [bd gc](#bd-gc) — Garbage collect: decay old issues, compact Dolt commits, run Dolt GC
- [bd migrate](#bd-migrate) — Database migration commands
  - [bd migrate from-proxied-server-to-server](#bd-migrate-from-proxied-server-to-server) — [EXPERIMENTAL] Switch a proxied-server repo to server mode
  - [bd migrate from-proxied-server-to-shared-server](#bd-migrate-from-proxied-server-to-shared-server) — [EXPERIMENTAL] Switch a proxied-server repo back to shared-server mode
  - [bd migrate from-server-to-proxied-server](#bd-migrate-from-server-to-proxied-server) — [EXPERIMENTAL] Switch a server-mode repo to proxied-server mode
  - [bd migrate from-shared-server-to-proxied-server](#bd-migrate-from-shared-server-to-proxied-server) — [EXPERIMENTAL] Switch a shared-server repo to proxied-server mode
  - [bd migrate hooks](#bd-migrate-hooks) — Plan or apply git hook migration to marker-managed format
  - [bd migrate issues](#bd-migrate-issues) — Move issues between repositories
  - [bd migrate legacy-sqlite](#bd-migrate-legacy-sqlite) — Read an authenticated legacy SQLite database as JSONL
  - [bd migrate schema](#bd-migrate-schema) — Apply pending schema migrations (idempotent)
  - [bd migrate sync](#bd-migrate-sync) — Set up sync.branch workflow for multi-clone setups
- [bd ping](#bd-ping) — Check database connectivity
- [bd preflight](#bd-preflight) — Show PR readiness checklist
- [bd prune](#bd-prune) — Delete old closed beads to reclaim space and shrink exports
- [bd purge](#bd-purge) — Delete closed ephemeral beads to reclaim space
- [bd recompute-blocked](#bd-recompute-blocked) — Recompute is_blocked for all issues (repairs stale flags after a pull)
- [bd rename-prefix](#bd-rename-prefix) — Rename the issue prefix for all issues in the database
- [bd rules](#bd-rules) — Audit and compact Claude rules
  - [bd rules audit](#bd-rules-audit) — Scan rules for contradictions and merge opportunities
  - [bd rules compact](#bd-rules-compact) — Merge related rules into composites
- [bd sql](#bd-sql) — Execute raw SQL against the beads database
- [bd upgrade](#bd-upgrade) — Check and manage bd version upgrades
  - [bd upgrade ack](#bd-upgrade-ack) — Acknowledge the current bd version
  - [bd upgrade review](#bd-upgrade-review) — Review changes since last bd version
  - [bd upgrade status](#bd-upgrade-status) — Check if bd version has changed
- [bd worktree](#bd-worktree) — Manage git worktrees for parallel development
  - [bd worktree create](#bd-worktree-create) — Create a worktree
  - [bd worktree info](#bd-worktree-info) — Show worktree info for current directory
  - [bd worktree list](#bd-worktree-list) — List all git worktrees
  - [bd worktree remove](#bd-worktree-remove) — Remove a worktree with safety checks

### Integrations & Advanced:

- [bd admin](#bd-admin) — Administrative commands for database maintenance
  - [bd admin cleanup](#bd-admin-cleanup) — Delete closed issues to reduce database size
  - [bd admin compact](#bd-admin-compact) — Compact old closed issues to save space
  - [bd admin reset](#bd-admin-reset) — Remove all beads data and configuration
- [bd asbuilt](#bd-asbuilt) — Experimental: bd's as-built v0 operations, as commands built from the service's reflection
- [bd bdp](#bd-bdp) — Experimental: the BDP primitives, one command each, against any BDP service
  - [bd bdp call](#bd-bdp-call) — call: any operation of the BDP service, by its operation path
  - [bd bdp create](#bd-bdp-create) — create: a new resource (POST /-/create)
  - [bd bdp delete](#bd-bdp-delete) — delete: retire a resource (DELETE /&#123;id&#125;)
  - [bd bdp get](#bd-bdp-get) — get: one resource, by its path id
  - [bd bdp list](#bd-bdp-list) — list: the scope's current resources, one page at a time
  - [bd bdp pull](#bd-bdp-pull) — pull: stream a channel's events (default sys/changes)
  - [bd bdp put](#bd-bdp-put) — put: create or wholly replace the resource at an id (PUT /&#123;id&#125;)
  - [bd bdp revisions](#bd-bdp-revisions) — revisions: one resource's history, one page at a time
  - [bd bdp update](#bd-bdp-update) — update: change part of a resource (PATCH /&#123;id&#125;)
- [bd call](#bd-call) — Call any operation of the BDP service this workspace is connected to (bd bdp call)
- [bd jira](#bd-jira) — Jira integration commands
  - [bd jira pull](#bd-jira-pull) — Pull specific items from Jira
  - [bd jira push](#bd-jira-push) — Push specific beads to Jira
  - [bd jira status](#bd-jira-status) — Show Jira sync status
  - [bd jira sync](#bd-jira-sync) — Synchronize issues with Jira
- [bd linear](#bd-linear) — Linear integration commands
  - [bd linear pull](#bd-linear-pull) — Pull specific items from Linear
  - [bd linear push](#bd-linear-push) — Push specific beads to Linear
  - [bd linear status](#bd-linear-status) — Show Linear sync status
  - [bd linear sync](#bd-linear-sync) — Synchronize issues with Linear
  - [bd linear teams](#bd-linear-teams) — List available Linear teams
- [bd pull](#bd-pull) — Experimental: stream a channel's events from the connected BDP service (bd bdp pull)
- [bd reflect](#bd-reflect) — Experimental: list the package members the connected BDP service offers
- [bd repo](#bd-repo) — Manage multiple repository configuration
  - [bd repo add](#bd-repo-add) — Add an additional repository to sync
  - [bd repo list](#bd-repo-list) — List all configured repositories
  - [bd repo remove](#bd-repo-remove) — Remove a repository from sync configuration
  - [bd repo sync](#bd-repo-sync) — Manually trigger multi-repo sync
- [bd stdlib](#bd-stdlib) — Experimental: the BDP standard library's operations, as commands built from the service's reflection

### Other Commands:

- [bd ado](#bd-ado) — Azure DevOps integration commands
  - [bd ado projects](#bd-ado-projects) — List accessible Azure DevOps projects
  - [bd ado pull](#bd-ado-pull) — Pull specific items from Azure DevOps
  - [bd ado push](#bd-ado-push) — Push specific beads to Azure DevOps
  - [bd ado status](#bd-ado-status) — Show Azure DevOps sync status
  - [bd ado sync](#bd-ado-sync) — Sync issues with Azure DevOps
- [bd audit](#bd-audit) — Record and label agent interactions (append-only JSONL)
  - [bd audit label](#bd-audit-label) — Append a label entry referencing an existing interaction
  - [bd audit record](#bd-audit-record) — Append an audit interaction entry
- [bd blocked](#bd-blocked) — Show blocked issues
- [bd completion](#bd-completion) — Generate the autocompletion script for the specified shell
  - [bd completion bash](#bd-completion-bash) — Generate the autocompletion script for bash
  - [bd completion fish](#bd-completion-fish) — Generate the autocompletion script for fish
  - [bd completion powershell](#bd-completion-powershell) — Generate the autocompletion script for powershell
  - [bd completion zsh](#bd-completion-zsh) — Generate the autocompletion script for zsh
- [bd cook](#bd-cook) — Compile a formula into a proto (ephemeral by default)
- [bd defer](#bd-defer) — Defer one or more issues for later
- [bd formula](#bd-formula) — Manage workflow formulas
  - [bd formula convert](#bd-formula-convert) — Convert formula from JSON to TOML
  - [bd formula list](#bd-formula-list) — List available formulas
  - [bd formula schema](#bd-formula-schema) — Show the formula schema index (every exported struct in types.go)
  - [bd formula show](#bd-formula-show) — Show formula details
- [bd github](#bd-github) — GitHub integration commands
  - [bd github pull](#bd-github-pull) — Pull specific items from GitHub
  - [bd github push](#bd-github-push) — Push specific beads to GitHub
  - [bd github repos](#bd-github-repos) — List accessible GitHub repositories
  - [bd github status](#bd-github-status) — Show GitHub sync status
  - [bd github sync](#bd-github-sync) — Sync issues with GitHub
- [bd gitlab](#bd-gitlab) — GitLab integration commands
  - [bd gitlab projects](#bd-gitlab-projects) — List accessible GitLab projects
  - [bd gitlab pull](#bd-gitlab-pull) — Pull specific items from GitLab
  - [bd gitlab push](#bd-gitlab-push) — Push specific beads to GitLab
  - [bd gitlab status](#bd-gitlab-status) — Show GitLab sync status
  - [bd gitlab sync](#bd-gitlab-sync) — Sync issues with GitLab
- [bd help](#bd-help) — Help about any command
- [bd init-safety](#bd-init-safety) — Explain bd init flag semantics and the destroy-token format
- [bd mail](#bd-mail) — Delegate to mail provider (e.g., gt mail)
- [bd metrics](#bd-metrics) — Show or change anonymous usage-metrics settings
  - [bd metrics example](#bd-metrics-example) — Show real examples of the anonymous metrics bd sends
  - [bd metrics off](#bd-metrics-off) — Turn anonymous usage metrics off
  - [bd metrics on](#bd-metrics-on) — Turn anonymous usage metrics on
- [bd mol](#bd-mol) — Molecule commands (work templates)
  - [bd mol bond](#bd-mol-bond) — Bond two protos or molecules together
  - [bd mol burn](#bd-mol-burn) — Delete a molecule without creating a digest
  - [bd mol current](#bd-mol-current) — Show current position in molecule workflow
  - [bd mol distill](#bd-mol-distill) — Extract a formula from an existing epic
  - [bd mol last-activity](#bd-mol-last-activity) — Show last activity timestamp for a molecule
  - [bd mol pour](#bd-mol-pour) — Instantiate a proto as a persistent mol (solid -&gt; liquid)
  - [bd mol progress](#bd-mol-progress) — Show molecule progress summary
  - [bd mol ready](#bd-mol-ready) — Find molecules ready for gate-resume dispatch
  - [bd mol seed](#bd-mol-seed) — Verify formula accessibility
  - [bd mol show](#bd-mol-show) — Show molecule details
  - [bd mol squash](#bd-mol-squash) — Compress molecule execution into a digest
  - [bd mol stale](#bd-mol-stale) — Detect molecules with all children closed but root still open
  - [bd mol wisp](#bd-mol-wisp) — Create or manage wisps (ephemeral molecules)
- [bd notion](#bd-notion) — Notion integration commands
  - [bd notion connect](#bd-notion-connect) — Connect bd to an existing Notion database or data source
  - [bd notion init](#bd-notion-init) — Create a dedicated Beads database in Notion
  - [bd notion pull](#bd-notion-pull) — Pull specific items from Notion
  - [bd notion push](#bd-notion-push) — Push specific beads to Notion
  - [bd notion status](#bd-notion-status) — Show Notion sync status
  - [bd notion sync](#bd-notion-sync) — Sync issues with Notion
- [bd orphans](#bd-orphans) — Identify orphaned issues (referenced in commits but still open)
- [bd ready](#bd-ready) — Show ready work (open, no active blockers)
- [bd rename](#bd-rename) — Rename an issue ID
- [bd schema](#bd-schema) — Print the JSON Schema for bd's --json / export output
- [bd serve](#bd-serve) — Serve the beads HTTP API over loopback
- [bd ship](#bd-ship) — Publish a capability for cross-project dependencies
- [bd undefer](#bd-undefer) — Undefer one or more issues (restore to open)
- [bd version](#bd-version) — Print version information

---

## Global Flags

These flags apply to all commands:

```
      --actor string              Actor name for audit trail (default: $BEADS_ACTOR, git user.name, $USER)
      --cpu-profile               Generate CPU profile for performance analysis
      --database string           Run against a different server database for this invocation, without changing the project's configured database (proxied-server mode only). Refused when it holds another beads project; a database with no beads project identity is allowed; set BEADS_SKIP_IDENTITY_CHECK=1 to override. Team-server workspaces always check identity
      --db string                 Database path (default: auto-discover .beads/*.db). In proxied-server mode, a value that isn't an existing path is treated as a database name override (see --database)
  -C, --directory string          Change to this directory before running the command (like git -C)
      --dolt-auto-commit string   Dolt auto-commit policy (off|on|batch). 'on': commit after each write. 'batch': defer commits to bd dolt commit; uncommitted changes persist in the working set until then (a live batch-mode bd process also flushes on SIGTERM/SIGHUP, except in proxied-server mode, where bd dolt commit is the only flush point). In proxied-server mode the deferral covers the writes the CLI makes on that route, including config and version metadata; explicit commit points (bd batch, bd mol bond/pour/squash, bd mol wisp create, and the wisp half of bd mol burn) still commit, and a bd serve process on the same database is unaffected. Default: on. Override via config key dolt.auto-commit
      --global                    Use the global shared-server database (beads_global)
      --ignore-schema-skew        Proceed despite forward schema drift (some queries may fail)
      --json                      Output in JSON format
      --mem-profile string        Write heap profile to FILE on exit (also respects BEADS_MEM_PROFILE)
      --no-color                  Disable color output (also: NO_COLOR=1 or CLICOLOR=0)
  -q, --quiet                     Suppress non-essential output (errors only)
      --readonly                  Read-only mode: block write operations (for worker sandboxes)
  -R, --remote string             Use a named service for this command
      --sandbox                   Sandbox mode: disables Dolt auto-push
  -v, --verbose                   Enable verbose/debug output
```

---

## Working With Issues:

### bd assign

Assign an issue to someone.

Shorthand for 'bd update &lt;id&gt; --assignee &lt;name&gt;'.

Refuses to overwrite another actor's live in_progress claim without --force
(bd-98s5c); issues assigned to a claim.pools alias are exempt, matching
--claim. For a holder-aware transfer prefer
'bd update &lt;id&gt; --if-assignee &lt;holder&gt; -a &lt;new&gt;'.

Examples:
  bd assign bd-123 alice
  bd assign bd-123 ""      # unassign ("-" or whitespace-only text also unassigns)

```
bd assign <id> <name> [flags]
```

**Flags:**

```
      --force                        Allow overwriting another actor's live in_progress claim (use only for abandoned claims — crashed agent, expired lease; prefer bd reclaim)
      --if-revision bd show --json   Apply the write only if the issue's current revision equals this value (the decimal int64 from bd show --json's "revision" field). One id only: refused before any write when combined with more than one issue id. A mismatch writes nothing and exits 13 (vs 1 for other failures).
```

### bd children

List all beads that are children of the specified parent bead.

This is a convenience alias for 'bd list --parent &lt;id&gt; --status all'.
Unlike plain 'bd list', children includes closed issues by default,
since the primary use case is inspecting all work under a parent.

Examples:
  bd children hq-abc123        # List all children of hq-abc123
  bd children hq-abc123 --json # List children in JSON format
  bd children hq-abc123 --pretty # Show children in tree format

```
bd children <parent-id> [flags]
```

**Flags:**

```
      --pretty   Show children in tree format
```

### bd close

Close one or more issues.

If no issue ID is provided, closes the last touched issue (from most recent
create, update, show, or close operation). This fallback only applies in
interactive sessions (stdin is a terminal); in scripts and agent sessions a
missing ID is an error, so a command built from an empty variable cannot
silently close an unrelated issue. Set BD_LAST_TOUCHED_FALLBACK=1 to allow
the fallback anywhere, or =0 to disable it entirely.

When closing multiple issues, provide one --reason for all IDs or repeat
--reason once per ID. Reasons map positionally: the first --reason applies
to the first ID, the second --reason to the second ID, regardless of where
the flags appear in the command line.

Closing a molecule's last open step also closes the molecule's root, with
the reason "all steps complete", when the root is a poured molecule, a wisp,
or an epic labeled "template"; any other epic stays open as close-eligible
work. A root that would refuse its own close (an open blocker, a pin, another
actor's claim) stays open with a warning, and the step's close stands. Under
--json, the step's entry names the closed root (auto_closed_molecule) or the
refusal (molecule_auto_close_refusal). --continue claims the next ready step
in the molecule for you; add --no-auto to only show it.

```
bd close [id...] [flags]
```

**Aliases:** done

**Flags:**

```
      --claim-next                   Automatically claim the next highest priority available issue
      --continue                     Auto-advance to next step in molecule
  -f, --force                        Force close pinned issues or unsatisfied gates
      --if-revision bd show --json   Apply the write only if the issue's current revision equals this value (the decimal int64 from bd show --json's "revision" field). One id only: refused before any write when combined with more than one issue id. A mismatch writes nothing and exits 13 (vs 1 for other failures).
      --no-auto                      With --continue, show next step but don't claim it
  -r, --reason string                Reason for closing
      --reason-file string           Read close reason from file (use - for stdin)
      --session string               Claude Code session ID (or set CLAUDE_SESSION_ID or CLAUDE_CODE_SESSION_ID env var)
      --suggest-next                 Show newly unblocked issues after closing
```

### bd comment

Add a comment to an issue.

Shorthand for 'bd comments add &lt;id&gt; "text"'.

Examples:
  bd comment bd-123 "Working on this now"
  bd comment bd-123 Working on this now
  echo "comment from pipe" | bd comment bd-123 --stdin
  bd comment bd-123 --file notes.txt

Note: "comment" (singular) only adds a comment — it has no "list" subcommand.
To list comments on an issue, use the plural form: bd comments &lt;id&gt;

```
bd comment <id> [text...] [flags]
```

**Flags:**

```
      --file string   Read comment text from file
      --stdin         Read comment text from stdin
```

### bd comments

View or manage comments on an issue.

Examples:
  # List all comments on an issue (issue id is required — there is no "comments list")
  bd comments bd-123

  # List comments in JSON format
  bd comments bd-123 --json

  # Add a comment
  bd comments add bd-123 "This is a comment"

  # Add a comment from a file
  bd comments add bd-123 -f notes.txt

```
bd comments [issue-id] [flags]
bd comments [command]
```

**Flags:**

```
      --local-time   Show timestamps in local time instead of UTC
```

#### bd comments add

Add a comment to an issue.

Examples:
  # Add a comment
  bd comments add bd-123 "Working on this now"

  # Add a comment from a file
  bd comments add bd-123 -f notes.txt

```
bd comments add [issue-id] [text...] [flags]
```

**Flags:**

```
  -a, --author string   Add author to comment
  -f, --file string     Read comment text from file
```

#### bd comments list

Invalid — use bd comments &lt;issue-id&gt; to list comments

```
bd comments list
```

### bd create

Create a new issue (or batch from markdown/graph JSON)

```
bd create [title] [flags]
```

**Aliases:** new

**Flags:**

```
      --acceptance string         Acceptance criteria
      --allow-empty-description   Allow empty description input from stdin or file
      --append-notes string       Append to existing notes (with newline separator)
  -a, --assignee string           Assignee
      --body-file string          Read description from file (use - for stdin)
      --context string            Additional context for the issue
      --defer string              Defer until date (issue hidden from bd ready until then). Same formats as --due
      --deps strings              Dependencies as 'type:id' or bare 'id'. Bare 'id', 'depends-on:id', and 'blocked-by:id' all make THIS issue depend on id; 'blocks:id' reverses direction (id depends on this issue). E.g. 'blocked-by:bd-20,discovered-from:bd-15'
  -d, --description string        Issue description
      --design string             Design notes
      --design-file string        Read design from file (use - for stdin)
      --dry-run                   Preview what would be created without actually creating
      --due string                Due date/time. Formats: +6h, +1d, +2w, tomorrow, next monday, 2025-01-15
      --ephemeral                 Create as ephemeral (short-lived, subject to TTL compaction)
  -e, --estimate int              Time estimate in minutes (e.g., 60 for 1 hour)
      --event-actor string        Entity URI who caused this event (requires --type=event)
      --event-category string     Event category (e.g., patrol.muted, agent.started) (requires --type=event)
      --event-payload string      Event-specific JSON data (requires --type=event)
      --event-target string       Entity URI or bead ID affected (requires --type=event)
      --external-ref string       External reference (e.g., 'gh-9', 'jira-ABC', Linear URL)
  -f, --file string               Create one issue per ## heading (### fields attach to that issue); for title plus description-from-file, use --body-file
      --force                     Force creation even if prefix doesn't match database prefix
      --graph string              Create a graph of issues with dependencies from JSON plan file
      --id string                 Explicit issue ID (e.g., 'bd-42' for partitioning)
  -l, --labels strings            Labels (comma-separated)
      --metadata string           Set custom metadata (JSON object, or @file.json to read from file)
      --mol-type string           Molecule type: swarm (multi-agent), patrol (recurring ops), work (default)
      --no-history                Skip Dolt commit history without making GC-eligible (for permanent agent beads)
      --no-inherit-labels         Don't inherit labels from parent issue
      --notes string              Notes
      --parent string             Parent issue ID for hierarchical child (e.g., 'bd-a3f8e9')
  -p, --priority string           Priority (0-4 or P0-P4, 0=highest) (default "2")
      --repo string               Target repository for issue (overrides auto-routing)
      --silent                    Output only the issue ID (for scripting)
      --skills string             Required skills for this issue
      --spec-id string            Link to specification document
  -s, --status string             Initial status
      --stdin                     Read description from stdin (alias for --body-file -)
      --storage-class string      Storage class: versioned, unversioned, or ephemeral (default: storage-class.<type> config, else versioned)
      --title string              Issue title (alternative to positional argument)
  -t, --type string               Issue type (bug|feature|task|epic|chore|decision|spike|story|milestone); custom types require types.custom config; aliases: enhancement/feat→feature, dec/adr→decision (default "task")
      --validate                  Validate description contains required sections for issue type
      --waits-for string          Spawner issue ID to wait for (creates waits-for dependency for fanout gate)
      --waits-for-gate string     Gate type: all-children (wait for all) or any-children (wait for first) (default "all-children")
      --wisp-type string          Wisp type for TTL-based compaction: heartbeat, ping, patrol, gc_report, recovery, error, escalation
```

**Graph plan schema (`--graph`):**

`bd create --graph plan.json` creates a whole issue graph atomically from a
JSON plan. Node field names follow the issue model's JSON tags (the same
names `bd show --json` emits), and every field single-issue `bd create` can
set is addressable from a plan — plus an initial `status` and `pinned`,
which `bd create` has no flags for:

```json
{
  "commit_message": "optional Dolt commit message",
  "nodes": [
    {
      "key": "api",
      "title": "Design the API",
      "type": "task",
      "description": "…", "design": "…", "acceptance_criteria": "…", "notes": "…",
      "status": "in_progress",
      "priority": 1,
      "assignee": "alice", "assign_after_create": false,
      "owner": "alice@example.com",
      "labels": ["backend"],
      "estimated_minutes": 45,
      "due_at": "2030-01-02T15:04:05Z",
      "defer_until": "2030-01-01T00:00:00Z",
      "spec_id": "bd-spec1", "external_ref": "gh-42",
      "metadata": {"any": "json", "count": 3},
      "metadata_refs": {"tracker": "impl"},
      "id": "bd-a1b2c3",
      "ephemeral": false, "no_history": false,
      "wisp_type": "heartbeat", "mol_type": "swarm",
      "pinned": false
    },
    { "key": "impl", "title": "Implement it", "parent_key": "api" },
    { "key": "gate", "title": "Fanout gate" },
    { "key": "launch", "title": "Launch announced", "type": "event",
      "event_kind": "agent.started", "actor": "agent://a", "target": "bead://b", "payload": "{}" }
  ],
  "edges": [
    { "from_key": "gate", "to_key": "api", "type": "blocks" },
    { "from_key": "gate", "to_key": "impl", "type": "waits-for",
      "gate": "any-children", "spawner_key": "impl" }
  ]
}
```

Node notes:

- `key` is a plan-local symbolic name; the result maps each key to the minted
  issue ID. `id` optionally pins an explicit issue ID instead (must match the
  database prefix, like `bd create --id`, and must not already exist — a plan
  never overwrites an existing issue).
- `parent_key` (a plan node key) or `parent_id` (an existing issue ID) adds a
  `parent-child` dependency on the created node.
- `parent` and `estimate` are accepted aliases for `parent_key` and
  `estimated_minutes`; the canonical field wins when both spellings are set.
- `status` sets the initial status (default `open`, or `deferred` when
  `defer_until` is in the future). Nodes created `closed` get `closed_at`
  auto-filled. Timestamps are RFC3339; relative forms like `+6h` are not
  accepted in plans.
- `ephemeral` / `no_history` override the plan-wide `--ephemeral` /
  `--no-history` flags per node (mutually exclusive per node; in
  proxied-server mode the effective storage class must be uniform across the
  plan).
- `event_kind`, `actor`, `target`, and `payload` require `"type": "event"`.
- `metadata` accepts arbitrary JSON values; `metadata_refs` values name other
  node keys and are replaced with their minted IDs after creation.
- Unlike `bd create --parent`, graph children do not inherit parent labels
  and receive flat (non-hierarchical) IDs; plans are explicit artifacts.

Edge notes:

- `type` defaults to `blocks`. `parent_key`/`parent_id` on nodes already
  create `parent-child` edges; don't repeat them in `edges`.
- `gate` (`all-children` | `any-children`) and `spawner_key`/`spawner_id`
  attach fanout-gate metadata to `waits-for` edges, mirroring
  `--waits-for`/`--waits-for-gate`. The `to` endpoint of a `waits-for` edge
  *is* the spawner (gate evaluation watches its children), so `spawner_key`
  must match `to_key` and `spawner_id` must match `to_id`; they exist to make
  plans self-documenting. Since an explicit `to_id` overrides `to_key` as the
  target, `spawner_key` cannot be combined with `to_id` — use `spawner_id`.
- Edges with ready-work-affecting types (`blocks`, `waits-for`, …) may not
  duplicate or reverse a `parent_key`/`parent_id` relationship, and a parent
  may not be connected to its own child through them.
- `thread_id` threads conversation edges (e.g. `replies-to`).

Comments cannot be created from a plan; use `bd comments add` after creation.
Model fields without `bd create` flags (`sender`, `work_type`, `is_template`,
`await_*`, `bonded_from`, `source_*`) are likewise not settable from plans.

### bd create-form

Create a new issue using an interactive terminal form.

This command provides a user-friendly form interface for creating issues,
with fields for title, description, type, priority, labels, and more.

Use --parent to create a sub-issue under an existing parent issue.
The child will get an auto-generated hierarchical ID (e.g., parent-id.1).

The form uses keyboard navigation:
  - Tab/Shift+Tab: Move between fields
  - Enter: Submit the form (on the last field or submit button)
  - Ctrl+C: Cancel and exit
  - Arrow keys: Navigate within select fields

```
bd create-form [flags]
```

**Flags:**

```
      --parent string   Parent issue ID for creating a hierarchical child (e.g., 'bd-a3f8e9')
```

### bd delete

Delete one or more issues and clean up all references to them.
This command will:
1. Remove all dependency links (any type, both directions) involving the issues
2. Update text references to "[deleted:ID]" in directly connected issues
3. Permanently delete the issues from the database

This is a destructive operation that cannot be undone. Use with caution.

BATCH DELETION:
Delete multiple issues at once:
  bd delete bd-1 bd-2 bd-3 --force

Delete from file (one ID per line):
  bd delete --from-file deletions.txt --force

Preview before deleting:
  bd delete --from-file deletions.txt --dry-run

DEPENDENCY HANDLING (the same on a local database and against a team server):
Default: Fails if any issue has dependents not in deletion set
  bd delete bd-1 bd-2

Cascade: Also delete parent-child descendants; other dependents survive
(orphaned, as with --force). Preview first: --dry-run lists every id it deletes.
  bd delete bd-1 --cascade --force

Force: Delete and orphan dependents
  bd delete bd-1 --force

```
bd delete <issue-id> [issue-id...] [flags]
```

**Flags:**

```
      --cascade                      Also delete parent-child descendants; other dependents survive
      --dry-run                      Preview what would be deleted without making changes
  -f, --force                        Actually delete (without this flag, shows preview)
      --from-file string             Read issue IDs from file (one per line)
      --if-revision bd show --json   Apply the write only if the issue's current revision equals this value (the decimal int64 from bd show --json's "revision" field). One id only: refused before any write when combined with more than one issue id. A mismatch writes nothing and exits 13 (vs 1 for other failures).
```

### bd edit

Edit an issue field using your configured $EDITOR.

By default, edits the description. Use flags to edit other fields.

Examples:
  bd edit bd-42                    # Edit description
  bd edit bd-42 --title            # Edit title
  bd edit bd-42 --design           # Edit design notes
  bd edit bd-42 --notes            # Edit notes
  bd edit bd-42 --acceptance       # Edit acceptance criteria

```
bd edit [id] [flags]
```

**Flags:**

```
      --acceptance    Edit the acceptance criteria
      --description   Edit the description (default)
      --design        Edit the design notes
      --notes         Edit the notes
      --title         Edit the title
```

### bd gate

Gates are async wait conditions that block workflow steps.

Gates are created automatically when a formula step has a gate field.
They must be closed (manually or via watchers) for the blocked step to proceed.

Gate types:
  human   - Requires manual bd close (Phase 1)
  timer   - Expires after timeout (Phase 2)
  gh:run  - Waits for GitHub workflow (Phase 3)
  gh:pr   - Waits for PR merge (Phase 3)
  bead    - Waits for another bead to close (Phase 4)

For bead gates, await_id may be a bead ID in this rig's database (e.g.,
"bd-abc123") or the historical cross-rig form &lt;rig&gt;:&lt;bead-id&gt;. Cross-rig
targets resolve through the bead ID's prefix route in routes.jsonl.

Examples:
  bd gate list           # Show all open gates
  bd gate list --all     # Show all gates including closed
  bd gate check          # Evaluate all open gates
  bd gate check --type=bead  # Evaluate only bead gates
  bd gate resolve &lt;id&gt;   # Close a gate manually

```
bd gate [command]
```

#### bd gate add-waiter

Register an agent as a waiter on a gate bead.

When the gate closes, the waiter will receive a wake notification via 'bd gate wake'.
The waiter is typically the worker's address (e.g., "my-project/workers/agent-1").

This is used by 'bd done --phase-complete' to register for gate wake notifications.

```
bd gate add-waiter <gate-id> <waiter>
```

#### bd gate check

Evaluate gate conditions and automatically close resolved gates.

By default, checks all open gates. Use --type to filter by gate type.

Gate types:
  gh       - Check all GitHub gates (gh:run and gh:pr)
  gh:run   - Check GitHub Actions workflow runs
  gh:pr    - Check pull request merge status
  timer    - Check timer gates (auto-expire based on timeout)
  bead     - Check bead gates
  all      - Check all gate types

GitHub gates use the 'gh' CLI to query status:
  - gh:run checks 'gh run view &lt;id&gt; --json status,conclusion'
  - gh:pr checks 'gh pr view &lt;id&gt; --json state,title'

A gate is resolved when:
  - gh:run: status=completed AND conclusion=success
  - gh:pr: state=MERGED
  - timer: current time &gt; created_at + timeout
  - bead: target bead status=closed, or a bead an earlier check saw in
    this rig no longer exists

A gate is escalated when:
  - gh:run: status=completed AND conclusion in (failure, canceled)
  - gh:pr: state=CLOSED

Examples:
  bd gate check              # Check all gates
  bd gate check --type=gh    # Check only GitHub gates
  bd gate check --type=gh:run # Check only workflow run gates
  bd gate check --type=timer # Check only timer gates
  bd gate check --type=bead  # Check only bead gates
  bd gate check --dry-run    # Show what would happen without changes
  bd gate check --escalate   # Escalate expired/failed gates

```
bd gate check [flags]
```

**Flags:**

```
      --dry-run       Show what would happen without making changes
  -e, --escalate      Escalate failed/expired gates
  -l, --limit int     Limit results (default 100) (default 100)
  -t, --type string   Gate type to check (gh, gh:run, gh:pr, timer, bead, all)
```

#### bd gate create

Create an ad-hoc gate issue that blocks another issue until resolved.

The blocked issue will not appear in 'bd ready' until the gate is resolved
via 'bd gate resolve'.

Gate types:
  human   - Requires manual 'bd gate resolve' (default)
  timer   - Auto-resolves after --timeout duration
  gh:run  - Waits for GitHub Actions workflow
  gh:pr   - Waits for PR merge

gh:run and gh:pr gates are checked in the current Git repository unless
--repo names another, or the blocked issue carries a metadata.repo value.

Examples:
  bd gate create --blocks bd-abc
  bd gate create --type=human --blocks bd-abc --reason="Need design review"
  bd gate create --type=timer --blocks bd-abc --timeout=2h
  bd gate create --type=gh:pr --blocks bd-abc --await-id=42
  bd gate create --type=gh:pr --blocks bd-abc --await-id=42 --repo=owner/other-repo
  bd gate create --blocks bd-abc --title="Gate: awaiting owner sign-off"

```
bd gate create [flags]
```

**Flags:**

```
      --await-id string   Condition identifier (run ID, PR number, etc.)
      --blocks string     Issue ID to block (required)
  -r, --reason string     Reason for the gate
      --repo string       GitHub repository the gh:run/gh:pr condition is checked in (OWNER/REPO or HOST/OWNER/REPO); default: the blocked issue's metadata.repo, else the current repository
      --timeout string    Timeout duration (e.g., 2h, 30m)
      --title string      Custom gate title (default: "Gate: <type>")
  -t, --type string       Gate type (human, timer, gh:run, gh:pr) (default "human")
```

#### bd gate discover

Discovers GitHub workflow run IDs for gates awaiting CI/CD completion.

This command finds open gates with await_type="gh:run" that don't have an await_id,
queries recent GitHub workflow runs, and matches them using heuristics:
  - Branch name matching
  - Commit SHA matching
  - Time proximity (runs within 5 minutes of gate creation)

Once matched, the gate's await_id is updated with the GitHub run ID, enabling
subsequent polling to check the run's status.

A gate whose metadata.repo targets another repository is only matched
against runs queried from that repository, never against the current
repository's runs of a same-named workflow.

Examples:
  bd gate discover           # Auto-discover run IDs for all matching gates
  bd gate discover --dry-run # Preview what would be matched (no updates)
  bd gate discover --branch main --limit 10  # Only match runs on 'main' branch

```
bd gate discover [flags]
```

**Flags:**

```
  -b, --branch string      Filter runs by branch (default: current branch)
  -n, --dry-run            Preview mode: show matches without updating
  -l, --limit int          Max runs to query from GitHub (default 10)
  -a, --max-age duration   Max age for gate/run matching (default 30m0s)
```

#### bd gate list

List gate issues.

With no argument, lists all gate issues in the current beads database.
With an [issue-id] argument, lists ONLY the gates that block that issue
(its own dependency gates) — not every gate in the database.

By default, shows only open gates. Use --all to include closed gates.

```
bd gate list [issue-id] [flags]
```

**Flags:**

```
  -a, --all         Show all gates including closed
  -n, --limit int   Limit results (default 50) (default 50)
```

#### bd gate resolve

Close a gate issue to unblock the step waiting on it.

This is equivalent to 'bd close &lt;gate-id&gt;' but with a more explicit name.
Use --reason to provide context for why the gate was resolved.

```
bd gate resolve <gate-id> [flags]
```

**Flags:**

```
  -r, --reason string   Reason for resolving the gate
```

#### bd gate show

Display details of a gate issue including its waiters.

This is similar to 'bd show' but validates that the issue is a gate.

```
bd gate show <gate-id>
```

### bd heartbeat

Refresh the lease on an issue you currently hold in_progress.

A claim carries a lease that expires after a TTL. A worker keeps its claim alive
by heartbeating faster than the TTL; once it stops (because it died), the lease
goes stale and 'bd reclaim' reverts the issue to ready so another worker can pick
it up. Heartbeat pushes lease_expires_at forward and stamps heartbeat_at = now.

Only the current owner may heartbeat. If the lease has already been reclaimed or
the issue closed, heartbeat fails so the worker learns to stop.

Leases live in an ephemeral, node-local table: a heartbeat that refreshes your
lease writes no Dolt commit and no history, so any cadence comfortably below
the TTL is fine. Only a re-arm (the first heartbeat of a claim that has no
lease, such as one set by a plain update) is recorded as a change to the issue
and committed, once. Leases are only enforceable on the node that granted them;
cross-machine claim visibility rides the issue's status and assignee, which do
commit.

A heartbeat sets the expiry to now plus the lease length it is given: --ttl, or
the default without it. The length is per call, so a worker that claimed with
--ttl 2h passes --ttl 2h on every heartbeat; a heartbeat without it cuts the
lease back to the default.

Examples:
  bd heartbeat bd-123
  bd hb bd-123
  bd heartbeat --ttl 2h bd-123

```
bd heartbeat <id> [flags]
```

**Aliases:** hb

**Flags:**

```
      --ttl duration   The refreshed lease expires this long from now (a Go duration such as 30m or 2h) instead of after the default lease length. The length is per call: a heartbeat without --ttl resets the expiry to now plus the default length, even on a claim armed with a longer --ttl, so pass it on every heartbeat. Refused on a remote bd serve backend
```

### bd label

Manage issue labels

```
bd label [command]
```

#### bd label add

Add labels to issues. Issue IDs come first; the final argument is the label. Pass multiple labels comma-separated: bd label add bd-123 label1,label2

```
bd label add [issue-id...] [label[,label...]]
```

#### bd label list

List labels for an issue

```
bd label list [issue-id]
```

#### bd label list-all

List all unique labels in the database

```
bd label list-all
```

#### bd label propagate

Push a label from a parent down to all direct children that don't already have it. Useful for applying branch: labels across an epic's subtasks.

```
bd label propagate [parent-id] [label]
```

#### bd label remove

Remove labels from issues. Issue IDs come first; the final argument is the label. Pass multiple labels comma-separated: bd label remove bd-123 label1,label2

With --prefix, no label argument is needed: every label on the given issue(s) starting with the prefix is removed, e.g. bd label remove bd-123 --prefix pool:refused:

```
bd label remove [issue-id...] [label[,label...]] [flags]
```

**Flags:**

```
      --prefix bd label list <issue-id>   Remove every label matching this prefix instead of an exact label (e.g., 'pool:refused:' removes all pool:refused:* labels). No label positional argument is needed when set. CAUTION: a short prefix removes every match on an issue in a single edit, including labels you may not have meant to touch (e.g. --prefix t removes both 'tier:opus' and 'test-needed') — check bd label list <issue-id> first if unsure. State-dimension labels (e.g. 'launch:', 'scalegate:') should move via `bd set-state` instead, which this flag bypasses without its event-bead audit trail.
```

#### bd label rename

Rename a label everywhere it appears. An issue that already carries the new label keeps it and drops the old one instead of erroring - a merge, reported honestly (the write path measures merged from what the insert actually affected, never from a snapshot check, so its count is correct under concurrent writes). Pass --dry-run to preview the blast radius (a count and the first issues) without writing anything; the preview's merged count is a plain snapshot intersection of two separate reads, so treat it as an estimate, not the number the rename itself will report.

```
bd label rename <old-label> <new-label> [flags]
```

**Flags:**

```
      --dry-run   Preview the blast radius without renaming anything (merged count is a snapshot intersection, not authoritative - see --help)
```

### bd link

Link two issues with a dependency.

Shorthand for 'bd dep add &lt;id1&gt; &lt;id2&gt;'. By default creates a "blocks"
dependency (id2 blocks id1). Use --type to specify a different relationship.

Examples:
  bd link bd-123 bd-456                    # bd-456 blocks bd-123
  bd link bd-123 bd-456 --type related     # bd-123 related to bd-456
  bd link bd-123 bd-456 --type parent-child

```
bd link <id1> <id2> [flags]
```

**Flags:**

```
  -t, --type string   Dependency type (blocks|tracks|related|parent-child|discovered-from) (default "blocks")
```

### bd list

List issues

```
bd list [flags]
```

**Flags:**

```
      --all                          Lift default status and pinned exclusions and the default limit (type and plane suppressions still apply; see --include-all-types)
  -a, --assignee string              Filter by assignee
      --brief                        Omit the free-form text (description, design, acceptance criteria, notes, payload, waiters) from each row. Filters that read those fields, such as --desc-contains, still select on them. An omitted field is indistinguishable from an empty one in --json; fetch a whole issue with bd show.
      --closed-after string          Filter issues closed after date (YYYY-MM-DD or RFC3339)
      --closed-before string         Filter issues closed before date (YYYY-MM-DD or RFC3339)
      --created-after string         Filter issues created after date (YYYY-MM-DD or RFC3339)
      --created-before string        Filter issues created before date (YYYY-MM-DD or RFC3339)
      --defer-after string           Filter issues deferred after date (supports relative: +6h, tomorrow)
      --defer-before string          Filter issues deferred before date (supports relative: +6h, tomorrow)
      --deferred                     Show only issues with defer_until set
      --deps string[="scheduling"]   Annotate tree with dependency edges and order siblings by them: 'scheduling' (bare --deps) or 'all'
      --desc-contains string         Filter by description substring (case-insensitive)
      --due-after string             Filter issues due after date (supports relative: +6h, tomorrow)
      --due-before string            Filter issues due before date (supports relative: +6h, tomorrow)
      --empty-description            Filter issues with empty or missing description
      --exclude-label strings        Exclude issues that have ANY of these labels
      --exclude-type strings         Exclude issue types from results (comma-separated or repeatable, e.g., --exclude-type=convoy,epic)
      --external-contains string     Filter by external ref substring (case-insensitive)
      --external-ref string          Filter by exact external_ref value
      --flat                         Disable tree format and use legacy flat list output
      --format string                Export the dependency graph of the listed issues: 'digraph' (edge list for golang.org/x/tools/cmd/digraph), 'dot' (Graphviz), or a Go template rendered once per edge over .IssueID, .DependsOnID, .Type, .Issue, .Dependency. 'json' is the exception and does not export the graph: it is equivalent to --json, which also wins when both flags are given. 'digraph' and templates print nothing when no listed issue depends on another; 'dot' still prints the nodes
      --has-metadata-key string      Filter issues that have this metadata key set
      --id string                    Filter by specific issue IDs (comma-separated or repeated, e.g., bd-1,bd-5,bd-10)
      --include-all-types            Include all issue types and the ephemeral wisp plane (default status and pinned exclusions still apply; see --all)
      --include-comments             Populate each row's comments field with full comment bodies in JSON output (--json only; costs one query per row that has comments). Without it, a row with comments carries comments_omitted=true, so an absent comments field is never mistaken for having none. Text output is unaffected either way.
      --include-ephemeral            Include ephemeral wisp-plane rows in output (normally hidden)
      --include-gates                Include gate issues in output (normally hidden)
      --include-infra                Include infrastructure beads (agent/role/message) in output
      --include-templates            Include template molecules in output
  -l, --label strings                Filter by labels (AND: must have ALL). Can combine with --label-any
      --label-any strings            Filter by labels (OR: must have AT LEAST ONE). Can combine with --label
      --label-pattern string         Filter by label glob pattern (e.g., 'tech-*' matches tech-debt, tech-legacy)
      --label-regex string           Filter by label regex pattern (e.g., 'tech-(debt|legacy)')
  -n, --limit int                    Limit results (an explicit --limit always wins, 0 meaning unlimited; otherwise --all is unlimited; otherwise a configured list.limit applies; otherwise unlimited when piped, else 20 in agent mode at a terminal, else 50) (default 50)
      --long                         Show detailed multi-line output for each issue
      --max-rows int                 Hard upper bound on rows returned. Returns a non-zero exit (code 2) and an error to stderr if exceeded. 0 disables (the default). Overrides BEADS_MAX_ROWS for this invocation. Useful in CI/agent rigs that want a circuit breaker against pathological queries. Honored on both the direct and the --proxied-server route.
      --metadata-field stringArray   Filter by metadata field (key=value, repeatable)
      --mol-type string              Filter by molecule type: swarm, patrol, or work
      --no-assignee                  Filter issues with no assignee
      --no-labels                    Filter issues with no labels
      --no-pager                     Disable pager output
      --no-parent                    Exclude child issues (show only top-level issues)
      --no-pinned                    Exclude pinned issues
      --notes-contains string        Filter by notes substring (case-insensitive)
      --offset int                   Skip the first N matching results (0-based). Only supported under --proxied-server.
      --overdue                      Show only issues with due_at in the past (not closed)
      --parent string                Filter by parent issue ID (shows children of specified issue)
      --pinned                       Show only pinned issues
      --pretty                       Display issues in a tree format with status/priority symbols
  -p, --priority string              Priority (0-4 or P0-P4, 0=highest)
      --priority-max string          Filter by maximum priority (inclusive, 0-4 or P0-P4)
      --priority-min string          Filter by minimum priority (inclusive, 0-4 or P0-P4)
      --ready                        Show only ready issues (no active blockers, same semantics as bd ready)
  -r, --reverse                      Invert the sort field's default direction (created/updated/closed default to newest-first, so --sort updated --reverse is oldest-first)
      --skip-labels                  Skip label hydration. The labels field in output will be empty regardless of actual labels. Use only when the caller does not depend on label data. Cannot combine with --label, --label-any, --label-pattern, --label-regex, --exclude-label, or --no-labels.
      --sort string                  Sort by field: priority, created, updated, closed, status, id, title, type, assignee
      --spec string                  Filter by spec_id prefix
  -s, --status string                Filter by stored status (open, in_progress, blocked, deferred, closed). Comma-separated or repeated for multiple: --status open,in_progress
      --title string                 Filter by title text (case-insensitive substring match)
      --title-contains string        Filter by title substring (case-insensitive)
      --tree                         Hierarchical tree format (default: true; use --flat to disable) (default true)
  -t, --type string                  Filter by type (bug, feature, task, epic, chore, decision, merge-request, molecule, gate, convoy). Aliases: mr→merge-request, feat→feature, mol→molecule, dec/adr→decision
      --updated-after string         Filter issues updated after date (YYYY-MM-DD or RFC3339)
      --updated-before string        Filter issues updated before date (YYYY-MM-DD or RFC3339)
  -w, --watch                        Watch for changes and auto-update display (implies --pretty)
      --wisp-type string             Filter by wisp type: heartbeat, ping, patrol, gc_report, recovery, error, escalation
```

### bd merge-slot

Merge-slot gates serialize conflict resolution in the merge queue.

A merge slot is an exclusive access primitive: only one agent can hold it at a time.
This prevents "monkey knife fights" where multiple polecats race to resolve conflicts
and create cascading conflicts.

Each rig has one merge slot bead: &lt;prefix&gt;-merge-slot (labeled gt:slot).
The slot uses:
  - status=open: slot is available
  - status=in_progress: slot is held
  - metadata.holder: who currently holds the slot
  - metadata.waiters: priority-ordered queue of waiters

Examples:
  bd merge-slot create              # Create merge slot for current rig
  bd merge-slot check               # Check if slot is available
  bd merge-slot acquire             # Try to acquire the slot
  bd merge-slot release             # Release the slot

```
bd merge-slot [command]
```

#### bd merge-slot acquire

Attempt to acquire the merge slot for exclusive access.

If the slot is available (status=open), it will be acquired:
  - status set to in_progress
  - holder set to the requester

If the slot is held (status=in_progress), the command fails unless
--wait is passed, which adds the requester to the waiters queue.

Use --holder to specify who is acquiring (default: BEADS_ACTOR env var).

```
bd merge-slot acquire [flags]
```

**Flags:**

```
      --holder string   Who is acquiring the slot (default: BEADS_ACTOR)
      --wait            Add to waiters list if slot is held
```

#### bd merge-slot check

Check if the merge slot is available or held.

Returns:
  - available: slot can be acquired
  - held by &lt;holder&gt;: slot is currently held
  - not found: no merge slot exists for this rig

```
bd merge-slot check
```

#### bd merge-slot create

Create a merge slot bead for serialized conflict resolution.

The slot ID is automatically generated based on the beads prefix (e.g., gt-merge-slot).
The slot is created with status=open (available).

```
bd merge-slot create
```

#### bd merge-slot release

Release the merge slot after conflict resolution is complete.

Sets status back to open and clears the holder field.
If there are waiters, the highest-priority waiter should then acquire.

```
bd merge-slot release [flags]
```

**Flags:**

```
      --holder string   Who is releasing the slot (for verification)
```

### bd note

Append a note to an issue's notes field.

Shorthand for 'bd update &lt;id&gt; --append-notes "text"'.

Examples:
  bd note gt-abc "Fixed the flaky test"
  bd note gt-abc Fixed the flaky test
  echo "note from pipe" | bd note gt-abc --stdin
  bd note gt-abc --file notes.txt

Note: "note" has NO subcommands — it only appends.
To read notes on an issue, use: bd show &lt;id&gt;

```
bd note <id> [text...] [flags]
```

**Flags:**

```
      --file string   Read note text from file
      --stdin         Read note text from stdin
```

### bd priority

Set the priority of an issue.

Shorthand for 'bd update &lt;id&gt; --priority &lt;n&gt;'.

Priority levels:
  0 - Critical (security, data loss, broken builds)
  1 - High (major features, important bugs)
  2 - Medium (default)
  3 - Low (polish, optimization)
  4 - Backlog (future ideas)

Examples:
  bd priority bd-123 0    # Critical
  bd priority bd-123 2    # Medium

```
bd priority <id> <n>
```

### bd promote

Promote a wisp (ephemeral issue) to a permanent bead.

This copies the issue from the wisps table (dolt_ignored) to the permanent
issues table (Dolt-versioned), preserving labels, dependencies, events, and
comments. The original ID is preserved so all links keep working.

A comment is added recording the promotion and optional reason.

For a no-history bead that is not ephemeral (for example, one created with
--no-history), use bd update &lt;id&gt; --persistent to make it durable. bd promote
refuses that bead even though it may be stored in the wisps table.

Examples:
  bd promote bd-wisp-abc123
  bd promote bd-wisp-abc123 --reason "Worth tracking long-term"

```
bd promote <wisp-id> [flags]
```

**Flags:**

```
  -r, --reason string   Reason for promotion
```

### bd provenance

Record and read provenance events: typed bindings from an issue to an
opaque external artifact (a git SHA, PR, work-id, transcript, or branch).

The log is append-only — there is no update or delete. bd never interprets the
actor or ref; only kind and ref-kind are structurally validated. Recording is
idempotent on a deterministic id, so a producer firing twice is harmless.

```
bd provenance [command]
```

#### bd provenance by-ref

List provenance events bound to a ref

```
bd provenance by-ref <ref>
```

#### bd provenance log

List provenance events for an issue

```
bd provenance log <issue-id> [flags]
```

**Flags:**

```
      --kind string   filter by kind (optional)
```

#### bd provenance record

Record a provenance event. The event is appended idempotently: a
deterministic id is computed from source:issue:kind:(ref or --at), so re-running
the same record is a no-op.

An event recorded without --ref requires --at so the id is caller-owned.

```
bd provenance record --issue <id> --kind <k> --source <s> [flags]
```

**Flags:**

```
      --actor string      opaque actor identifier (optional)
      --at string         event-time as RFC3339 (required for ref-less kinds)
      --issue string      issue id (required)
      --kind string       event kind: cut|claim|suspend|resume|handoff|commit|land|used (required)
      --payload string    opaque payload, e.g. JSON (optional)
      --ref string        opaque external reference, e.g. a SHA or PR url (optional)
      --ref-kind string   ref kind: git-sha|pr|work-id|transcript|branch (optional)
      --source string     producer of the event, e.g. git-hook, orchestrator (required)
```

### bd q

Quick capture creates an issue and outputs only the issue ID.
Designed for scripting and AI agent integration.

Example:
  bd q "Fix login bug"           # Outputs: bd-a1b2
  ISSUE=$(bd q "New feature")    # Capture ID in variable
  bd q "Task" | xargs bd show    # Pipe to other commands
  bd q "Subtask" --parent=bd-a1b2  # Hierarchical child (outputs: bd-a1b2.1)

```
bd q [title] [flags]
```

**Flags:**

```
  -l, --labels strings    Labels
      --parent string     Parent issue ID for hierarchical child (e.g., 'bd-a3f8e9')
  -p, --priority string   Priority (0-4 or P0-P4) (default "2")
  -t, --type string       Issue type (default "task")
```

### bd query

Query issues using a simple query language that supports compound filters,
boolean operators, and date-relative expressions.

The query language enables complex filtering that would otherwise require
multiple flags or piping through jq.

Syntax:
  field=value       Equality comparison
  field!=value      Inequality comparison
  field&gt;value       Greater than
  field&gt;=value      Greater than or equal
  field&lt;value       Less than
  field&lt;=value      Less than or equal

Boolean operators (case-insensitive):
  expr AND expr     Both conditions must match
  expr OR expr      Either condition can match
  NOT expr          Negates the condition
  (expr)            Grouping with parentheses

Supported fields:
  status            Stored status (open, in_progress, blocked, deferred, closed). Note: dependency-blocked issues stay "open"; use 'bd blocked' to find them
  priority          Priority level (0-4)
  type              Issue type (bug, feature, task, epic, chore, decision)
  assignee          Assigned user (use "none" for unassigned)
  owner             Issue owner
  label             Issue label (use "none" for unlabeled)
  title             Search in title (contains)
  description       Search in description (contains, "none" for empty)
  notes             Search in notes (contains)
  created           Creation date/time
  updated           Last update date/time
  started           Date/time issue first transitioned to in_progress
  closed            Close date/time
  id                Issue ID (supports wildcards: bd-*)
  spec              Spec ID (supports wildcards)
  pinned            Boolean (true/false)
  ephemeral         Boolean (true/false)
  template          Boolean (true/false)
  parent            Parent issue ID
  mol_type          Molecule type (swarm, patrol, work)

Date values:
  Relative durations: 30min (30 minutes ago), 24h (24 hours ago),
                      7d (7 days ago), 2w (2 weeks ago),
                      6m (6 months ago), 1y (1 year ago)
  Absolute dates: 2025-01-15, 2025-01-15T10:00:00Z
  Natural language: tomorrow, "next monday", "in 3 days"

Examples:
  bd query "status=open AND priority&gt;1"
  bd query "status=open AND priority&lt;=2 AND updated&gt;7d"
  bd query "(status=open OR status=blocked) AND priority&lt;2"
  bd query "type=bug AND label=urgent"
  bd query "NOT status=closed"
  bd query "assignee=none AND type=task"
  bd query "created&gt;30d AND status!=closed"
  bd query "label=frontend OR label=backend"
  bd query "title=authentication AND priority=0"

```
bd query [expression] [flags]
```

**Flags:**

```
  -a, --all           Include closed issues (default: exclude closed)
  -n, --limit int     Limit results (default: 50, 0 = unlimited) (default 50)
      --long          Show detailed multi-line output for each issue
      --offset int    Skip the first N matching results (0-based). Only supported under --proxied-server.
      --parse-only    Only parse the query and show the AST (for debugging)
  -r, --reverse       Invert the sort field's default direction (created/updated/closed default to newest-first, so --sort updated --reverse is oldest-first)
      --sort string   Sort by field: priority, created, updated, closed, status, id, title, type, assignee
```

### bd reclaim

Revert in_progress issues whose lease has gone stale back to ready.

When a worker claims an issue it takes a lease that expires after a TTL, kept
alive by 'bd heartbeat'. A worker that dies stops heartbeating, so its lease
expires and its issue would otherwise stay in_progress forever. reclaim is the
reaper: it finds in_progress issues whose lease expired more than --older-than
ago, clears the assignee, and sets them back to open so another worker can
claim them. The previous owner's stale lease is recorded as a recovery event.

--older-than is a grace window past lease expiry: only leases that expired at
least this long ago are reclaimed, so a worker briefly paused (GC, clock skew)
is not robbed of live work. Run it from a supervisor on a timer with a window
of roughly 2× the claim TTL.

--dry-run lists the leases a sweep would revert and changes nothing: it applies
the same grace window, scope filters and replica guard to the same snapshot, so
the list is what a real run with the same flags would revert at that moment.
Nothing is written, recorded or committed, and no hook fires.

By default reclaim covers every stale lease THIS replica granted. The scope
filters below narrow it further, using the same label surface claiming is
scoped by (--label / --label-any / --exclude-label), plus --assignee and --id.
Filters AND-combine and never widen the set: a reclaimed lease must still be
stale.

Replicas and leases (federated deployments)
-------------------------------------------
A lease is only meaningful on the replica that granted it. Every other
replica's view of the holder's liveness is stale by up to one sync interval,
so a reaper elsewhere can revert a unit that is very much alive over there.
reclaim therefore records the granting replica on each lease and SKIPS a lease
another replica granted, summarizing what it declined on stderr (one line per
run; 'bd -v' expands it to the first 20 leases individually). Reap it where it
was granted; use --any-replica only when that replica is permanently gone (or
when this node was renamed and its own old leases now look foreign — an
ordinary heartbeat keeps a lease alive but does not re-home it to the node
heartbeating it). Prefer the narrow form '--any-replica --id &lt;id&gt;': bare
--any-replica reverts EVERY foreign stale lease, live peers included.

Two invariants the guard cannot enforce for you:

  grace window &gt; sync interval, and lease TTL &gt; sync interval.

A TTL or grace shorter than the cadence at which replicas exchange state is
meaningless across the bridge — the remote view is a full interval old by
construction. Raise the TTL/grace above the sync interval, never the reverse.
The guard is opt-in: set BEADS_NODE_ID, or run 'bd config set node_id &lt;name&gt;'
(which writes the per-machine ~/.config/bd/config.yaml — never commit a node_id
to the git-tracked .beads/config.yaml, or every clone reads the same name and
the guard goes armed-but-inert). One id per STORE, not per host: machines that
are clients of the same dolt sql-server are ONE replica and must share one value
or leave it unset. There is no hostname fallback — the hostname names the client
process's machine, not the store — so an unnamed deployment keeps the old,
unguarded behavior instead of stranding its own work.

Examples:
  bd reclaim                       # default grace window (2× the lease TTL)
  bd reclaim --older-than 10m      # reclaim leases expired &gt;10m ago
  bd reclaim --older-than 0s       # reclaim every currently-expired lease
  bd reclaim --dry-run             # list what a sweep would revert, change nothing
  bd reclaim --label lane-a        # only this machine's claim partition
  bd reclaim --label-any lane-a,lane-b --exclude-label pinned
  bd reclaim --assignee zelda --assignee epona   # only these workers' leases
  bd reclaim --id wy-abc --id wy-def             # exactly these issues
  bd reclaim --any-replica         # also reap leases granted by a departed replica

```
bd reclaim [flags]
```

**Flags:**

```
      --any-replica             Also reclaim leases granted by ANOTHER replica (unsafe unless that replica is gone; see 'Replicas and leases')
  -a, --assignee strings        Only reclaim leases held by these assignees (repeatable)
      --dry-run                 List the leases a sweep would revert and change nothing
      --exclude-label strings   Never reclaim issues carrying ANY of these labels
      --id strings              Only reclaim these issue IDs (repeatable)
  -l, --label strings           Only reclaim issues with ALL these labels (AND). Can combine with --label-any
      --label-any strings       Only reclaim issues with AT LEAST ONE of these labels (OR). Can combine with --label
      --older-than duration     Only reclaim leases that expired at least this long ago (grace window) (default 10m0s)
```

### bd reopen

Reopen closed issues by setting status to 'open' and clearing the closed_at timestamp.
This is more explicit than 'bd update --status open' and emits a Reopened event.

Exit codes: 1 for general failures; 13 when the failure is a stale
--if-revision guard (the precondition no longer held, nothing was written —
another actor won the race, so retrying the same guard is pointless).

```
bd reopen [id...] [flags]
```

**Flags:**

```
      --if-revision bd show --json   Apply the write only if the issue's current revision equals this value (the decimal int64 from bd show --json's "revision" field). One id only: refused before any write when combined with more than one issue id. A mismatch writes nothing and exits 13 (vs 1 for other failures).
  -r, --reason string                Reason for reopening
```

### bd search

Search issues across title and ID (all statuses, including closed).

ID-like queries (e.g., "bd-123", "hq-319") use fast exact/prefix matching.
Text queries search titles. Use --desc-contains for description search.
Use --status open (etc.) to narrow; closed issues are included by default
so "was this already filed/fixed?" cannot silently answer no. Matches
beyond --limit are dropped status-blind, so when hunting live work in a
large DB, narrow with --status open or raise --limit.

Examples:
  bd search "authentication bug"
  bd search "login" --status open
  bd search "database" --label backend --limit 10
  bd search --query "performance" --assignee alice
  bd search "bd-5q" # Search by partial ID (fast prefix match)
  bd search "security" --priority-min 0 --priority-max 2
  bd search "bug" --created-after 2025-01-01
  bd search "refactor" --status open  # Only open issues
  bd search "bug" --sort priority
  bd search "task" --sort created --reverse
  bd search "api" --desc-contains "endpoint"
  bd search "cleanup" --no-assignee --no-labels

```
bd search [query] [flags]
```

**Flags:**

```
  -a, --assignee string              Filter by assignee
      --closed-after string          Filter issues closed after date (YYYY-MM-DD or RFC3339)
      --closed-before string         Filter issues closed before date (YYYY-MM-DD or RFC3339)
      --created-after string         Filter issues created after date (YYYY-MM-DD or RFC3339)
      --created-before string        Filter issues created before date (YYYY-MM-DD or RFC3339)
      --desc-contains string         Filter by description substring (case-insensitive)
      --empty-description            Filter issues with empty or missing description
      --external-contains string     Filter by external ref substring (case-insensitive)
      --has-metadata-key string      Filter issues that have this metadata key set
  -l, --label strings                Filter by labels (AND: must have ALL)
      --label-any strings            Filter by labels (OR: must have AT LEAST ONE)
  -n, --limit int                    Limit results (default: 50) (default 50)
      --long                         Show detailed multi-line output for each issue
      --metadata-field stringArray   Filter by metadata field (key=value, repeatable)
      --no-assignee                  Filter issues with no assignee
      --no-labels                    Filter issues with no labels
      --notes-contains string        Filter by notes substring (case-insensitive)
      --priority-max string          Filter by maximum priority (inclusive, 0-4 or P0-P4)
      --priority-min string          Filter by minimum priority (inclusive, 0-4 or P0-P4)
      --query string                 Search query (alternative to positional argument)
  -r, --reverse                      Invert the sort field's default direction (created/updated/closed default to newest-first, so --sort updated --reverse is oldest-first)
      --sort string                  Sort by field: priority, created, updated, closed, status, id, title, type, assignee
  -s, --status string                Filter by stored status (comma-separated for OR; open, in_progress, blocked, deferred, closed, all). Default searches all statuses including closed. Note: dependency-blocked issues use 'bd blocked'
  -t, --type string                  Filter by type (bug, feature, task, epic, chore, decision, message, molecule, gate, spike, story, milestone); custom types require types.custom config, and an unknown type is an error. Aliases: feat/enhancement→feature, mol→molecule, dec/adr→decision, mr→merge-request
      --updated-after string         Filter issues updated after date (YYYY-MM-DD or RFC3339)
      --updated-before string        Filter issues updated before date (YYYY-MM-DD or RFC3339)
```

### bd set-state

Atomically set operational state on an issue.

This command:
1. Creates an event bead recording the state change (source of truth)
2. Removes every label of the dimension (each label starting with &lt;dimension&gt;:)
3. Adds the new dimension:value label (fast lookup cache)

State labels follow the convention &lt;dimension&gt;:&lt;value&gt;, for example:
  patrol:active, patrol:muted
  mode:normal, mode:degraded
  health:healthy, health:failing

Examples:
  bd set-state agent-abc patrol=muted --reason "Investigating stuck worker"
  bd set-state agent-abc mode=degraded --reason "High error rate detected"
  bd set-state agent-abc health=healthy

The --reason flag provides context for the event bead (recommended).

```
bd set-state <issue-id> <dimension>=<value> [flags]
```

**Flags:**

```
      --reason string   Reason for the state change (recorded in event)
```

### bd show

Show issue details

```
bd show [id...] [--id=<id>...] [--current] [flags]
```

**Aliases:** view

**Flags:**

```
      --as-of string         Show issue as it existed at a specific commit hash or branch (requires Dolt; commit hashes must be the full 32-character hash from 'bd history', not a prefix)
      --brief-deps           Reduce each dependency to its identity fields in JSON output (--json only; drops description, design, notes and acceptance criteria)
      --children             Show only the children of this issue
      --comments-tail int    Render only the last N comments in text output, preceded by one elision line naming how many older ones were hidden (text output only, except that with --head it also sets how many comments --json carries; 0 renders every comment unchanged and is the default without --head; N must be >= 0)
      --current              Show the currently active issue (in-progress, hooked, or last touched)
      --head                 Show a short view of a long issue: the last 1 KB of the notes in place of the description, design, notes and acceptance criteria, and the last 3 comments (--comments-tail N changes the count), followed by one line naming what was withheld; the header, labels, metadata and dependency lists print as usual, and a comment is never cut. With --json the same subset is one object per issue: description, design and acceptance_criteria are absent, notes is the last 1 KB, comments holds the newest bodies, each dependency is reduced as by --brief-deps, and a withheld object counts what was left out (cannot be combined with --short, --long, --refs, --children, --thread, --as-of, --watch or --include-comments)
      --id stringArray       Issue ID (use for IDs that look like flags, e.g., --id=gt--xyz)
      --include-comments     Stream full comment bodies in JSON output (--json only; may be slow on issues with many comments). Without it the comments field is absent entirely, not truncated: an issue with comments carries comment_count and comments_omitted=true, so check those before reading an absent comments field as none.
      --include-dependents   Stream full dependent issues in JSON output (--json only; may be slow on hub beads)
      --local-time           Show timestamps in local time instead of UTC (date-only fields are always local)
      --long                 Show all available fields (extended metadata, agent identity, gate fields, etc.)
      --refs                 Show issues that reference this issue (reverse lookup)
      --short                Show compact one-line output per issue
      --thread               Show full conversation thread (for messages)
  -w, --watch                Watch for changes and auto-refresh display
```

### bd state

Query the current value of a state dimension from an issue's labels.

State labels follow the convention &lt;dimension&gt;:&lt;value&gt;, for example:
  patrol:active
  mode:degraded
  health:healthy

This command extracts the value for a given dimension.

Examples:
  bd state witness-abc patrol     # Output: active
  bd state witness-abc mode       # Output: normal
  bd state witness-abc health     # Output: healthy

```
bd state <issue-id> <dimension>
bd state [command]
```

#### bd state list

List all state labels (dimension:value format) on an issue.

This filters labels to only show those following the state convention.

Example:
  bd state list witness-abc
  # Output:
  #   patrol: active
  #   mode: normal
  #   health: healthy

```
bd state list <issue-id>
```

### bd tag

Add a label to an issue.

Shorthand for 'bd update &lt;id&gt; --add-label &lt;label&gt;'.

Examples:
  bd tag bd-123 bug
  bd tag bd-123 needs-review

```
bd tag <id> <label>
```

### bd todo

Manage TODO items as lightweight task issues.

TODOs are regular task-type issues with convenient shortcuts:
  bd todo add "Title"    -&gt; bd create "Title" -t task -p 2
  bd todo                -&gt; bd list --type task --status open
  bd todo done &lt;id&gt;      -&gt; bd close &lt;id&gt;

TODOs can be promoted to full issues by changing type or priority:
  bd update todo-123 --type bug --priority 0

```
bd todo
bd todo [command]
```

#### bd todo add

Add a new TODO item

```
bd todo add <title> [flags]
```

**Flags:**

```
  -d, --description string   Description
  -p, --priority int         Priority (0-4, default 2) (default 2)
```

#### bd todo done

Mark TODO(s) as done

```
bd todo done <id> [<id>...] [flags]
```

**Flags:**

```
      --reason string   Reason for closing (default: Completed)
```

#### bd todo list

List TODO items

```
bd todo list [flags]
```

**Flags:**

```
      --all   Show all TODOs including completed
```

### bd unclaim

Release a claimed issue by clearing the assignee and resetting status to 'open'.

Use this when an agent crashes mid-work or you need to abandon a claimed task.
The issue becomes available for re-claiming by other agents.

Only the current assignee can release its own claim. Releasing another
actor's claim requires --force and should be coordinated with the holder
first — their claim may be live even if the issue looks idle. Prefer
letting lease expiry reclaim genuinely abandoned work.

With --if-assignee, the release is an atomic compare-and-swap (the inverse of
claim): the issue is released only while it is still assigned to the given
assignee. If the holder differs — e.g. the claim was already reclaimed and
re-taken by another worker — nothing is changed and bd exits nonzero with an
error naming the current holder. Use this from supervisors that must return a
specific worker's issue without ever clobbering someone else's live claim.
--if-assignee requires a non-empty assignee and cannot be combined with --force
(they encode contradictory intent).

Exit status: 0 when every issue was released; 1 when any release failed
(including an --if-assignee mismatch).

Examples:
  bd unclaim bd-123
  bd unclaim bd-123 --reason "Agent crashed"
  bd unclaim bd-123 bd-456
  bd unclaim bd-123 --if-assignee worker-7   # only if still held by worker-7

```
bd unclaim [id...] [flags]
```

**Flags:**

```
      --force                Release the claim even if held by a different actor (admin/reaper use)
      --if-assignee string   Only release if still assigned to this assignee (atomic compare-and-swap; exits nonzero without changing the issue when the holder differs)
  -r, --reason string        Reason for unclaiming
```

### bd update

Update one or more issues.

If no issue ID is provided, updates the last touched issue (from most recent
create, update, show, or close operation). This fallback only applies in
interactive sessions (stdin is a terminal); in scripts and agent sessions a
missing ID is an error, so a command built from an empty variable cannot
silently mutate an unrelated issue. Set BD_LAST_TOUCHED_FALLBACK=1 to allow
the fallback anywhere, or =0 to disable it entirely.

Updates are applied per issue ID, not atomically across IDs: when some IDs
fail, the remaining issues are still updated, every failed ID is reported on
stderr, and the command exits nonzero.

Exit codes: 1 for general failures; 13 when every failure is a stale
--if-assignee/--if-status guard (the precondition no longer held, nothing was
written — another actor won the race, so retrying the same guard is
pointless).

```
bd update [id...] [flags]
```

**Flags:**

```
      --acceptance string            Acceptance criteria
  -l, --add-label strings            Add labels (repeatable); -l matches bd create -l
      --allow-empty-description      Allow empty description replacement when reading from stdin or file
      --append-notes string          Append to existing notes (with newline separator)
  -a, --assignee string              Assignee ('', '-' or whitespace-only text unassigns)
      --await-id string              Set gate await_id (e.g., GitHub run ID for gh:run gates)
      --body-file string             Read description from file (use - for stdin)
      --claim                        Atomically claim the issue (sets assignee to you, status to in_progress; idempotent if already claimed by you; issues assigned to a pool alias listed in the claim.pools config are claimable too; refused while the issue has an open local blocker unless --force)
      --clear-notes                  Clear the notes field (--notes "" is refused: an empty value is usually a dead command substitution)
      --defer string                 Defer until date (empty to clear). Issue hidden from bd ready until then, then auto-wakes to open
  -d, --description string           Issue description
      --design string                Design notes
      --design-file string           Read design from file (use - for stdin)
      --due string                   Due date/time (empty to clear). Formats: +6h, +1d, +2w, tomorrow, next monday, 2025-01-15
      --ephemeral                    Mark issue as ephemeral (wisp) - not exported to JSONL
  -e, --estimate int                 Time estimate in minutes (e.g., 60 for 1 hour)
      --external-ref string          External reference (e.g., 'gh-9', 'jira-ABC', Linear URL)
      --force                        Override refusals: let -a/--assignee overwrite another actor's live in_progress claim (use only for abandoned claims — crashed agent, expired lease; prefer bd reclaim), let -s/--status move the issue into closed (or a configured done status) despite open children or a live blocker (same as bd close --force), let --notes overwrite existing non-empty notes (use --append-notes to preserve history instead), and let --claim take an issue that still has an open local blocker (an unresolved external dependency still refuses the claim)
      --history                      Clear no-history flag (re-enable Dolt commit history)
      --if-assignee string           Apply the update only if the current assignee equals this value (--if-assignee '' requires unassigned); a mismatch writes nothing and exits 13 (vs 1 for other failures). Requires a field update; cannot combine with --claim
      --if-revision bd show --json   Apply the write only if the issue's current revision equals this value (the decimal int64 from bd show --json's "revision" field). One id only: refused before any write when combined with more than one issue id. A mismatch writes nothing and exits 13 (vs 1 for other failures). Composes with --if-assignee/--if-status: all guards present must hold.
      --if-status string             Apply the update only if the current status equals this value; a mismatch writes nothing and exits 13 (vs 1 for other failures). Requires a field update; cannot combine with --claim
      --metadata string              Set custom metadata (JSON object, or @file.json to read from file)
      --no-history                   Mark issue as no-history (skip Dolt commits, not GC-eligible)
      --notes string                 Replace the notes field (requires --force over existing non-empty notes; --clear-notes clears; --append-notes appends instead)
      --parent string                New parent issue ID (reparents the issue, use empty string to remove parent)
      --persistent                   Mark issue as persistent (promote wisp to regular issue)
  -p, --priority string              Priority (0-4 or P0-P4, 0=highest)
      --remove-label strings         Remove labels (repeatable)
      --session string               Claude Code session ID for status=closed (or set CLAUDE_SESSION_ID or CLAUDE_CODE_SESSION_ID env var)
      --set-labels strings           Set labels, replacing all existing (repeatable)
      --set-metadata stringArray     Set metadata key=value (repeatable, e.g., --set-metadata team=platform)
      --spec-id string               Link to specification document
  -s, --status string                New status
      --stdin                        Read description from stdin (alias for --body-file -)
      --title string                 New title
      --ttl duration                 With --claim: the claim's lease expires this long from now (a Go duration such as 30m or 2h) instead of after the default lease length. Each bd heartbeat resets the expiry to now plus its own --ttl, or the default length without one, so pass the same --ttl on every heartbeat. A re-claim of an issue you already hold leaves its lease unchanged, and a wisp has no lease. Refused on a remote bd serve backend
  -t, --type string                  New type (bug|feature|task|epic|chore|decision|spike|story|milestone); custom types require types.custom config; aliases: enhancement/feat→feature, dec/adr→decision
      --unset-metadata stringArray   Remove metadata key (repeatable, e.g., --unset-metadata team)
```

## Views & Reports:

### bd count

Count issues matching the specified filters.

By default, returns the total count of issues matching the filters.
Use --by-* flags to group counts by different attributes.

Examples:
  bd count                          # Count all issues
  bd count --status open            # Count open issues
  bd count --by-status              # Group count by status
  bd count --by-priority            # Group count by priority
  bd count --by-type                # Group count by issue type
  bd count --by-assignee            # Group count by assignee
  bd count --by-label               # Group count by label
  bd count --assignee alice --by-status  # Count alice's issues by status
  bd count --include-infra          # Count issues + wisps tier (matches 'bd list --include-infra --all' cardinality)
  bd count --type task --include-ephemeral  # Count tasks in the durable AND wisps tiers


```
bd count [flags]
```

**Flags:**

```
  -a, --assignee string              Filter by assignee
      --by-assignee                  Group count by assignee
      --by-label                     Group count by label
      --by-priority                  Group count by priority
      --by-status                    Group count by status
      --by-type                      Group count by issue type
      --closed-after string          Filter issues closed after date (YYYY-MM-DD or RFC3339)
      --closed-before string         Filter issues closed before date (YYYY-MM-DD or RFC3339)
      --created-after string         Filter issues created after date (YYYY-MM-DD or RFC3339)
      --created-before string        Filter issues created before date (YYYY-MM-DD or RFC3339)
      --desc-contains string         Filter by description substring
      --empty-description            Filter issues with empty description
      --exclude-status strings       Exclude statuses from the count (comma-separated or repeatable)
      --exclude-type strings         Exclude issue types from the count (comma-separated or repeatable)
      --has-metadata-key string      Filter issues that have this metadata key set
      --id string                    Filter by specific issue IDs (comma-separated)
      --include-ephemeral            Include ephemeral wisp-plane rows in the count (normally hidden), without lifting type exclusions
      --include-infra                Include infrastructure beads and the wisps tier (matches 'bd list --include-infra --all' cardinality)
  -l, --label strings                Filter by labels (AND: must have ALL)
      --label-any strings            Filter by labels (OR: must have AT LEAST ONE)
      --metadata-field stringArray   Filter by metadata field (key=value, repeatable)
      --no-assignee                  Filter issues with no assignee
      --no-labels                    Filter issues with no labels
      --no-parent                    Count only top-level issues (exclude child issues)
      --notes-contains string        Filter by notes substring
      --parent string                Filter by parent issue ID (count children of specified issue)
  -p, --priority int                 Filter by priority (0-4: 0=critical, 1=high, 2=medium, 3=low, 4=backlog)
      --priority-max int             Filter by maximum priority (inclusive)
      --priority-min int             Filter by minimum priority (inclusive)
  -s, --status string                Filter by stored status (open, in_progress, blocked, deferred, closed). Note: dependency-blocked issues use 'bd blocked'
      --title string                 Filter by title text (case-insensitive substring match)
      --title-contains string        Filter by title substring
  -t, --type string                  Filter by type (bug, feature, task, epic, chore, decision, merge-request, molecule, gate)
      --updated-after string         Filter issues updated after date (YYYY-MM-DD or RFC3339)
      --updated-before string        Filter issues updated before date (YYYY-MM-DD or RFC3339)
```

### bd diff

Show the differences in issues between two commits or branches.

The refs can be:
- Commit hashes (e.g., abc123def)
- Branch names (e.g., main, feature-branch)
- Special refs like HEAD, HEAD~1

Examples:
  bd diff main feature-branch   # Compare main to feature branch
  bd diff HEAD~5 HEAD           # Show changes in last 5 commits
  bd diff abc123 def456         # Compare two specific commits

```
bd diff <from-ref> <to-ref>
```

### bd find-duplicates

Find issues that are semantically similar but not exact duplicates.

Unlike 'bd duplicates' which finds exact content matches, find-duplicates
uses text similarity or AI to find issues that discuss the same topic
with different wording.

Approaches:
  mechanical  Token-based text similarity (default, no API key needed)
  ai          LLM-based semantic comparison (requires ANTHROPIC_API_KEY, MINIMAX_API_KEY, or ai.api_key)

The mechanical approach tokenizes titles and descriptions, then computes
Jaccard similarity between all issue pairs. It's fast and free but may
miss semantically similar issues with very different wording.

The AI approach sends candidate pairs to an Anthropic-compatible model for semantic comparison.
It first uses mechanical pre-filtering to reduce the number of API calls,
then asks the LLM to judge whether the remaining pairs are true duplicates.

Examples:
  bd find-duplicates                       # Mechanical similarity (default)
  bd find-duplicates --threshold 0.4       # Lower threshold = more results
  bd find-duplicates --method ai           # Use AI for semantic comparison
  bd find-duplicates --status open         # Only check open issues
  bd find-duplicates --limit 20            # Show top 20 pairs
  bd find-duplicates --json                # JSON output

```
bd find-duplicates [flags]
```

**Aliases:** find-dups

**Flags:**

```
  -n, --limit int         Maximum number of pairs to show (default 50)
      --max-rows int      Hard upper bound on rows fetched from storage. Returns a non-zero exit (code 2) and an error to stderr if exceeded. 0 disables (the default). Overrides BEADS_MAX_ROWS for this invocation. Useful in CI/agent rigs that want a circuit breaker against pathological queries. Not supported under --proxied-server: an explicit --max-rows or BEADS_MAX_ROWS cap errors out rather than silently going unenforced.
      --method string     Detection method: mechanical, ai (default "mechanical")
      --model string      AI model to use (only with --method ai; default from config ai.model)
  -s, --status string     Filter by status (default: non-closed)
      --threshold float   Similarity threshold (0.0-1.0, lower = more results) (default 0.5)
```

### bd history

Show the complete version history of an issue, including all commits
where the issue was modified.

Examples:
  bd history bd-123           # Show all history for issue bd-123
  bd history bd-123 --limit 5 # Show last 5 changes
  bd history bd-123 --events  # Show database audit events

```
bd history <id> [flags]
```

**Flags:**

```
      --events      Show database audit events instead of commit snapshots
      --limit int   Limit number of history entries (0 = all)
```

### bd lint

Check issues for missing recommended sections based on issue type.

By default, lints all open issues. Specify issue IDs to lint specific issues.

Section requirements by type:
  bug:      Steps to Reproduce, Acceptance Criteria
  task:     Acceptance Criteria
  feature:  Acceptance Criteria
  epic:     Success Criteria (or Acceptance Criteria)
  chore:    (none)

Additional per-type sections can be required via config; they are ADDITIVE
to the built-ins above (built-in requirements are never relaxed):

  bd config set lint.sections.epic "Standards scorecard, Cost"

Examples:
  bd lint                    # Lint all open issues
  bd lint bd-abc             # Lint specific issue
  bd lint bd-abc bd-def      # Lint multiple issues
  bd lint --type bug         # Lint only bugs
  bd lint --status all       # Lint all issues (including closed)


```
bd lint [issue-id...] [flags]
```

**Flags:**

```
  -s, --status string   Filter by status (default: open, use 'all' for all)
  -t, --type string     Filter by issue type (bug, task, feature, epic, decision, spike, story, chore, milestone)
```

### bd stale

Show issues that haven't been updated recently and may need attention.
This helps identify:
- In-progress issues with no recent activity (may be abandoned)
- Open issues that have been forgotten
- Issues that might be outdated or no longer relevant

```
bd stale [flags]
```

**Flags:**

```
  -d, --days int                Issues not updated in this many days (default 30)
      --exclude-label strings   Exclude issues that have ANY of these labels
  -l, --label strings           Filter by labels (AND: must have ALL). Can combine with --label-any
      --label-any strings       Filter by labels (OR: must have AT LEAST ONE). Can combine with --label
  -n, --limit int               Maximum issues to show (default 50)
  -s, --status string           Filter by status (open|in_progress|blocked|deferred)
```

### bd status

Show a quick snapshot of the issue database state and statistics.

This command provides a summary of issue counts by state (open, in_progress,
blocked, closed), ready work, extended statistics (pinned issues,
average lead time), and recent activity over the last 24 hours from git history.

Similar to how 'git status' shows working tree state, 'bd status' gives you
a quick overview of your issue database without needing multiple queries.

Use cases:
  - Quick project health check
  - Onboarding for new contributors
  - Integration with shell prompts or CI/CD
  - Daily standup reference
  - Fast CI status checks that don't need blocked-count accuracy

Examples:
  bd status                    # Show summary with activity
  bd status --no-activity      # Skip git activity (faster)
  bd status --no-blocked       # Skip slow blocked-count scan (faster)
  bd stats --no-blocked --json # JSON output without blocked count
  bd status --json             # JSON format output
  bd status --assigned         # Show issues assigned to current user
  bd stats                     # Alias for bd status

```
bd status [flags]
```

**Aliases:** stats

**Flags:**

```
      --all           Show all issues (default behavior)
      --assigned      Show issues assigned to current user
      --no-activity   Skip git activity summary (faster)
      --no-blocked    Skip blocked-count computation (faster on large rigs; not supported in proxied-server mode)
```

### bd statuses

List all valid issue statuses and their categories.

Built-in statuses (open, in_progress, blocked, etc.) are always valid.
Additional statuses can be configured via status.custom:

  bd config set status.custom "in_review:active,qa_testing:wip,on_hold:frozen"

Categories control behavior:
  active  — appears in 'bd ready' and default 'bd list'
  wip     — excluded from 'bd ready', visible in default 'bd list'
  done    — excluded from 'bd ready' and default 'bd list'
  frozen  — excluded from 'bd ready' and default 'bd list'

Statuses without a category (legacy format) are valid but excluded from 'bd ready'.

Examples:
  bd statuses            # List all statuses with icons and categories
  bd statuses --json     # Output as JSON


```
bd statuses
```

### bd types

List all valid issue types that can be used with bd create --type.

Core work types (bug, task, feature, chore, epic, decision, spike, story, milestone)
and system types (message, molecule, gate, event) are always valid.
Custom types are registered with 'bd config set types.custom' or declared under
types.custom in .beads/config.yaml; the list shown is exactly the set that
bd create --type accepts.

Examples:
  bd types              # List all types with descriptions
  bd types --sections   # List required sections for each type
  bd types --json       # Output as JSON


```
bd types [flags]
```

**Flags:**

```
      --sections   Show required sections for each issue type
```

### bd versions

List the versions recorded for a bead by versioned history.

Recording is off by default. Turn it on with:

  bd config set versioned-history.enabled true

That writes the setting into the store, so every client of that store agrees
about whether a write is recorded, and it is the setting this command reports.
BD_VERSIONED_HISTORY_ENABLED=1 (or a value in config.yaml) also turns recording
on for the writes a process makes, but it says nothing about the store, and
this command only reads, so it does not consult them.

Either source turning it on is enough for a writer; neither can switch the
other off. The consequence worth knowing: once the store setting says on,
BD_VERSIONED_HISTORY_ENABLED=0 will not turn recording off for one run. Turn
it off where it was turned on:

  bd config set versioned-history.enabled false

Only beads created while recording is on, or that enter the issues plane
while it is on (a wisp promoted or made persistent), are versioned. A bead
already on the issues plane when recording was turned on is legacy: editing
it records nothing (the write fence, design §16.2b), and nothing is
backfilled.

Turning recording off does not hide what was already recorded — this command
still lists it, and says that recording is currently off.

A caution while the feature is young: keep recording ON for every writer of a
shared store, or leave it off for all of them. A write from a client with
recording off advances nothing, and the next recorded write mints a version
that absorbs that unrecorded change under its own actor — the revisions stay
contiguous and the listing looks gapless when it is not.

Examples:
  bd versions bd-123
  bd versions bd-123 --json

```
bd versions <id>
```

## Dependencies & Structure:

### bd dep

Manage dependencies between issues.

When called with an issue ID and --blocks flag, creates a blocking dependency:
  bd dep &lt;blocker-id&gt; --blocks &lt;blocked-id&gt;

This is equivalent to:
  bd dep add &lt;blocked-id&gt; &lt;blocker-id&gt;

Examples:
  bd dep bd-xyz --blocks bd-abc    # bd-xyz blocks bd-abc
  bd dep add bd-abc bd-xyz         # Same as above (bd-abc depends on bd-xyz)

```
bd dep [issue-id] [flags]
bd dep [command]
```

**Flags:**

```
  -b, --blocks string    Issue ID that this issue blocks (shorthand for: bd dep add <blocked> <blocker>)
      --no-cycle-check   Skip the post-add cycle warning (the per-edge cycle check still runs)
```

#### bd dep add

Add a dependency between two issues.

The depends-on-id can be provided as:
  - A positional argument: bd dep add issue-123 issue-456
  - A flag: bd dep add issue-123 --blocked-by issue-456
  - A flag: bd dep add issue-123 --depends-on issue-456

The --blocked-by and --depends-on flags are aliases and both mean "issue-123
depends on (is blocked by) the specified issue."

The depends-on-id can be:
  - A local issue ID (e.g., bd-xyz)
  - An external reference: external:&lt;project&gt;:&lt;capability&gt;

For bulk wiring, pass newline-delimited JSON with --file. Each line must be an
object with "from" and "to" fields, and may include "type". The aliases
"issue_id" and "depends_on_id" are also accepted. Use --file - to read stdin.

External references are stored as-is and resolved at query time using
the external_projects config. They block the issue until the capability
is "shipped" in the target project.

With no -t/--type the edge is created as type=blocks, which excludes the
dependent from bd ready. When stderr is an interactive terminal, an advisory
note says so once per command; it is silent for scripted and agent callers
(non-TTY stderr) and can be turned off with --quiet or BD_NO_DEP_TYPE_WARNING=1.

Examples:
  bd dep add bd-42 bd-41                              # Positional args
  bd dep add bd-42 --blocked-by bd-41                 # Flag syntax (same effect)
  bd dep add bd-42 --depends-on bd-41                 # Alias (same effect)
  bd dep add gt-xyz external:beads:mol-run-assignee   # Cross-project dependency
  bd dep add bd-42 bd-41 --no-cycle-check             # Skip the post-add cycle warning
  bd dep add --file deps.jsonl                        # Bulk JSONL: &#123;"from":"bd-42","to":"bd-41"&#125;

```
bd dep add [issue-id] [depends-on-id] [flags]
```

**Flags:**

```
      --blocked-by string   Issue ID that blocks the first issue (alternative to positional arg)
      --depends-on string   Issue ID that the first issue depends on (alias for --blocked-by)
      --file string         Read dependency edges from JSONL file, or '-' for stdin
      --no-cycle-check      On bulk --file adds, skip per-edge cycle checks and the post-add cycle warning (one final whole-graph check still runs before commit); on a single-edge add, skip only the post-add cycle warning
  -t, --type string         Dependency type (blocks|tracks|related|parent-child|discovered-from|until|caused-by|validates|relates-to|supersedes); 'blocked-by' and 'depends-on' are accepted as aliases for 'blocks' (default "blocks")
```

#### bd dep cycles

Detect dependency cycles

```
bd dep cycles [flags]
```

**Flags:**

```
      --include-tracks   Also walk 'tracks' edges: reports every cycle the default walk finds plus cycles that close through a tracks edge, never a loop made only of tracks edges (diagnostic for molecule-root deadlocks hidden by tracks-only propagation)
      --limit int        Maximum cycles to print (0 = no limit); the reported total is always the whole count, and --json is never truncated (default 50)
```

#### bd dep list

List dependencies or dependents of one or more issues with optional type filtering.

By default shows dependencies (what issues depend on). Use --direction to control:
  - down: Show dependencies (what this issue depends on) - default
  - up:   Show dependents (what depends on this issue)

Multiple IDs can be provided for batch dep listing. With --json, the output
is a flat array of dependency records across all requested issues.

Use --type to filter by dependency type (e.g., tracks, blocks, parent-child).

Examples:
  bd dep list gt-abc                     # Show what gt-abc depends on
  bd dep list gt-abc gt-def              # Batch: deps for both issues
  bd dep list gt-abc --direction=up      # Show what depends on gt-abc
  bd dep list gt-abc --direction=up -t tracks  # Show what tracks gt-abc (convoy tracking)

```
bd dep list [issue-id...] [flags]
```

**Flags:**

```
      --direction string   Direction: 'down' (dependencies), 'up' (dependents) (default "down")
  -t, --type string        Filter by dependency type (e.g., tracks, blocks, parent-child)
```

#### bd dep relate

Create a loose 'see also' relationship between two issues.

The relates_to link is bidirectional - both issues will reference each other.
This enables knowledge graph connections without blocking or hierarchy.

Examples:
  bd relate bd-abc bd-xyz    # Link two related issues
  bd relate bd-123 bd-456    # Create see-also connection

```
bd dep relate <id1> <id2>
```

#### bd dep remove

Remove a dependency

```
bd dep remove [issue-id] [depends-on-id]
```

**Aliases:** rm

#### bd dep tree

Show dependency tree rooted at the given issue.

By default, shows dependencies (what blocks this issue). Use --direction to control:
  - down: Show dependencies (what blocks this issue) - default
  - up:   Show dependents (what this issue blocks)
  - both: Show full graph in both directions

Examples:
  bd dep tree gt-0iqq                    # Show what blocks gt-0iqq
  bd dep tree gt-0iqq --direction=up     # Show what gt-0iqq blocks
  bd dep tree gt-0iqq --status=open      # Only show open issues
  bd dep tree gt-0iqq --depth=3          # Limit to 3 levels deep

A node reached by two paths is expanded once, under the first path that got
there; later paths list it as "(shown above)" (in --json, a row with
"deduped": true). A cycle simply ends the descent. --show-all-paths is a
deprecated no-op; use 'bd dep cycles' to find circular dependencies.

--max-rows / BEADS_MAX_ROWS caveat: the tree walk has no query filter to
thread the cap through, so the full tree is always built first and the
node count is checked afterward (post-hoc), not during the walk. The cap is
honored on the --proxied-server route too, which it was not before.

```
bd dep tree [issue-id] [flags]
```

**Flags:**

```
      --direction string   Tree direction: 'down' (dependencies), 'up' (dependents), or 'both'
      --format string      Output format: 'mermaid' for Mermaid.js flowchart
  -d, --max-depth int      Maximum tree depth to display (safety limit) (default 50)
      --max-rows int       Hard upper bound on rows returned. Returns a non-zero exit (code 2) and an error to stderr if exceeded. 0 disables (the default). Overrides BEADS_MAX_ROWS for this invocation. Useful in CI/agent rigs that want a circuit breaker against pathological queries. Honored on both the direct and the --proxied-server route.
      --reverse            Show dependent tree (deprecated: use --direction=up)
      --show-all-paths     Deprecated no-op: accepted and ignored. A node reached by two paths is expanded once, under the first; later paths list it as (shown above).
      --status string      Filter to only show issues with this status (open, in_progress, blocked, deferred, closed)
```

#### bd dep unrelate

Remove a relates_to relationship between two issues.

Removes the link in both directions.

Example:
  bd unrelate bd-abc bd-xyz

```
bd dep unrelate <id1> <id2>
```

### bd duplicate

Mark an issue as a duplicate of a canonical issue.

The duplicate issue is automatically closed with a reference to the canonical.
This is essential for large issue databases with many similar reports.

Examples:
  bd duplicate bd-abc --of bd-xyz    # Mark bd-abc as duplicate of bd-xyz

```
bd duplicate <id> --of <canonical> [flags]
```

**Flags:**

```
      --of string   Canonical issue ID (required)
```

### bd duplicates

Find issues with identical content (title, description, design, acceptance criteria).
Groups issues by content hash and reports duplicates with suggested merge targets.
The merge target is chosen by:
1. Reference count (most referenced issue wins)
2. Lexicographically smallest ID if reference counts are equal
Only groups issues with matching status (open with open, closed with closed).
Example:
  bd duplicates                    # Show all duplicate groups
  bd duplicates --auto-merge       # Automatically merge all duplicates
  bd duplicates --dry-run          # Show what would be merged

```
bd duplicates [flags]
```

**Flags:**

```
      --auto-merge   Automatically merge all duplicates
      --dry-run      Show what would be merged without making changes
```

### bd epic

Epic management commands

```
bd epic [command]
```

#### bd epic close-eligible

Close epics where all children are complete

```
bd epic close-eligible [flags]
```

**Flags:**

```
      --dry-run         Preview what would be closed without making changes
  -r, --reason string   Close reason applied to every epic closed (default "All children completed")
```

#### bd epic status

Show completion progress for every epic that is not closed.

Each such epic is listed once, whatever its status, including epics with no
children. Counts come from parent-child dependencies only: an issue is a
child of an epic when a parent-child dependency links it to the epic
('bd create --parent &lt;epic&gt;' or 'bd dep add &lt;child&gt; &lt;epic&gt; --type parent-child').
An issue whose ID merely extends the epic's ID (e.g. &lt;epic&gt;.1 created with
'bd create --id') has no such link, so it is not counted here, although
'bd children &lt;epic&gt;' lists it by its ID.

An epic with no linked children shows "0/0 children closed (0%)" and is never
eligible for closure. An epic is eligible for closure when it has at least one
linked child and every child is closed with a completing reason (not
duplicate, wontfix or superseded); 'bd epic close-eligible' closes exactly
those epics, and --eligible-only lists only them.

```
bd epic status [flags]
```

**Flags:**

```
      --eligible-only   Show only epics eligible for closure
```

### bd graph

Display a visualization of an issue's dependency graph.

For epics, shows all children and their dependencies.
For regular issues, shows the issue and its direct dependencies.

With --all, shows all open issues grouped by connected component.
With --open, filters to only open/actionable issues (compact layer format).

Display formats:
  (default)        DAG with columns and box-drawing edges (terminal-native)
  --box            ASCII boxes showing layers, more detailed
  --compact        Tree format, one line per issue, more scannable
  --dot            Graphviz DOT format (pipe to dot -Tsvg &gt; graph.svg)
  --html           Self-contained interactive HTML with D3.js visualization
  --open           Open issues only, compact layers (LLM-friendly)

The graph shows execution order:
- Layer 0 / leftmost = no dependencies (can start immediately)
- Higher layers depend on lower layers
- Nodes in the same layer can run in parallel

Status icons: ○ open  ◐ in_progress  ● blocked  ✓ closed  ❄ deferred

Examples:
  bd graph issue-id              # Terminal DAG visualization (default)
  bd graph --box issue-id        # ASCII boxes with layer grouping
  bd graph --dot issue-id | dot -Tsvg &gt; graph.svg  # SVG via Graphviz
  bd graph --dot issue-id | dot -Tpng &gt; graph.png  # PNG via Graphviz
  bd graph --html issue-id &gt; graph.html  # Interactive browser view
  bd graph --all --html &gt; all.html       # All issues, interactive
  bd graph --open issue-id       # Open issues only, layered by blocking order
  bd graph --all --open          # All open issues, compact layers

--max-rows / BEADS_MAX_ROWS caveat: the cap is checked differently per mode.
Single-issue graphs (no --all) check the connected-component node count
after the BFS traversal completes — the whole subgraph is always walked
first, then rejected if it's over cap. --all checks each status
(open/in_progress/blocked) independently, so up to 3x the cap can be loaded
in total before any individual status trips it.

```
bd graph [issue-id] [flags]
bd graph [command]
```

**Flags:**

```
      --all            Show graph for all open issues
      --box            ASCII boxes showing layers
      --compact        Tree format, one line per issue, more scannable
      --dot            Output Graphviz DOT format (pipe to: dot -Tsvg > graph.svg)
      --html           Output self-contained interactive HTML (redirect to file)
      --max-rows int   Hard upper bound on rows fetched from storage. Returns a non-zero exit (code 2) and an error to stderr if exceeded. 0 disables (the default). Overrides BEADS_MAX_ROWS for this invocation. Useful in CI/agent rigs that want a circuit breaker against pathological queries. Not supported under --proxied-server: an explicit --max-rows or BEADS_MAX_ROWS cap errors out rather than silently going unenforced.
      --open           Show only open issues (filters out closed/deferred), forces compact layer format
```

#### bd graph check

Check the dependency graph for cycles, orphans, and other integrity issues.

Returns exit code 0 if the graph is clean, 1 if issues are found.

```
bd graph check
```

### bd supersede

Mark an issue as superseded by a different (replacement) issue.

The superseded issue is automatically closed with a reference to the replacement.
Useful for design docs, specs, and evolving artifacts.

Examples:
  bd supersede bd-old --with bd-new    # Mark bd-old as superseded by bd-new

```
bd supersede <id> --with <new> [flags]
```

**Flags:**

```
      --with string   Replacement issue ID (required)
```

### bd swarm

Swarm management commands for coordinating parallel work on epics.

A swarm is a structured body of work defined by an epic and its children,
with dependencies forming a DAG (directed acyclic graph) of work.

```
bd swarm [command]
```

#### bd swarm create

Create a swarm molecule to orchestrate parallel work on an epic.

The swarm molecule:
- Links to the epic it orchestrates
- Has mol_type=swarm for discovery
- Specifies a coordinator (optional)
- Can be picked up by any coordinator agent

If given a single issue (not an epic), it will be auto-wrapped:
- Creates an epic with that issue as its only child
- Then creates the swarm molecule for that epic

Examples:
  bd swarm create bd-epic-123                          # Create swarm for epic
  bd swarm create bd-epic-123 --coordinator=observer/   # With specific coordinator
  bd swarm create bd-task-456                          # Auto-wrap single issue

```
bd swarm create [epic-id] [flags]
```

**Flags:**

```
      --coordinator string   Coordinator address (e.g., my-project/witness)
      --force                Create new swarm even if one already exists
```

#### bd swarm list

List all swarm molecules with their status.

Shows each swarm molecule with:
- Progress (completed/total issues)
- Active workers
- Epic ID and title

Examples:
  bd swarm list         # List all swarms
  bd swarm list --json  # Machine-readable output

```
bd swarm list
```

#### bd swarm status

Show the current status of a swarm, computed from beads.

Accepts either:
- An epic ID (shows status for that epic's children)
- A swarm molecule ID (follows the link to find the epic)

Displays issues grouped by state:
- Completed: Closed issues
- Active: Issues currently in_progress (with assignee)
- Ready: Open issues with all dependencies satisfied
- Blocked: Open issues waiting on dependencies

The status is COMPUTED from beads, not stored separately.
If beads changes, status changes.

Examples:
  bd swarm status gt-epic-123       # Show swarm status by epic
  bd swarm status gt-swarm-456      # Show status via swarm molecule
  bd swarm status gt-epic-123 --json  # Machine-readable output

```
bd swarm status [epic-or-swarm-id]
```

#### bd swarm validate

Validate an epic's structure to ensure it's ready for swarm execution.

Checks for:
- Correct dependency direction (requirement-based, not temporal)
- Orphaned issues (roots with no dependents)
- Missing dependencies (leaves that should depend on something)
- Cycles (impossible to resolve)
- Disconnected subgraphs

Reports:
- Ready fronts (waves of parallel work)
- Estimated worker-sessions
- Maximum parallelism
- Warnings for potential issues

Examples:
  bd swarm validate gt-epic-123           # Validate epic structure
  bd swarm validate gt-epic-123 --verbose # Include detailed issue graph

```
bd swarm validate [epic-id] [flags]
```

**Flags:**

```
      --verbose   Include detailed issue graph in output
```

## Sync & Data:

### bd backup

Back up your beads database for off-machine recovery.

This is a Dolt-native database backup. It preserves the database state,
including tables, branches, commit history, and working-set data. This is
different from 'bd export', which writes issue records to JSONL for migration
and interoperability.

Commands:
  bd backup init &lt;path&gt;    Set up a backup destination (filesystem or DoltHub)
  bd backup sync           Push to configured backup destination
  bd backup restore [path] Restore from a backup directory
  bd backup remove         Remove backup destination
  bd backup status         Show backup status

DoltHub is recommended for cloud backup:
  bd backup init https://doltremoteapi.dolthub.com/&lt;user&gt;/&lt;repo&gt;
  Set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD for authentication.

Auto-backup default:
  When backup.enabled is unset, auto-backup turns ON in embedded mode if a
  git remote exists, and stays OFF in sql-server / shared-server mode. In
  server mode many bd clients share one Dolt server, and each would register
  a server-side backup remote under the same name pointing at its own local
  dir and full-sync the whole database — a self-amplifying storm. To back up
  a shared server, run 'bd backup' explicitly (or set backup.enabled=true and
  coordinate destinations). 'bd config get backup.enabled' shows the effective
  value and its source.

  A proxied-server workspace is server mode too: auto-backup is OFF by
  default and backup.enabled=true opts in. Both the opt-in and the five
  backup verbs above are honored only on a managed-local proxied server —
  one bd started itself; on a Dolt server bd does not own they are refused.

```
bd backup [command]
```

#### bd backup init

Configure a filesystem path or URL as a backup destination.

The path can be a local directory (external drive, NAS, Dropbox folder) or a
DoltHub remote URL. If the destination was previously configured, it is
updated to the new path.

Filesystem examples:
  bd backup add /mnt/usb/beads-backup
  bd backup add ~/Dropbox/beads-backup

DoltHub (recommended for cloud backup):
  bd backup add https://doltremoteapi.dolthub.com/myuser/beads-backup

After adding, run 'bd backup sync' to push your data.

```
bd backup init <path>
```

**Aliases:** add

#### bd backup remove

Remove the configured backup destination.

This unregisters the backup remote from Dolt and removes the local
backup configuration. The backup data at the destination is not deleted.

```
bd backup remove
```

**Aliases:** rm

#### bd backup restore

Restore the beads database from a Dolt-native backup.

By default, reads from .beads/backup/ (or the configured backup directory).
Optionally specify a path to a directory containing a Dolt backup.

This restores a full database backup created by 'bd backup sync' or an
equivalent Dolt backup. JSONL files produced by 'bd export' are issue exports,
not restore targets for this command.

Use --force to overwrite an existing database with the backup contents.

The database must already be initialized (run 'bd init' first if needed).
To initialize and restore in one step, use: bd init &amp;&amp; bd backup restore

```
bd backup restore [path] [flags]
```

**Flags:**

```
      --force   Overwrite existing database with backup contents
```

#### bd backup status

Show last backup status

```
bd backup status
```

#### bd backup sync

Sync the current beads database to the configured Dolt backup destination.

This pushes the entire database state (all branches, full history) to the
backup location configured with 'bd backup init'.

The backup is atomic — if the sync fails, the previous backup state is preserved.

In server mode the sync runs in the Dolt server's process, which reads cloud
credentials (AWS_*, GOOGLE_*, ...) from its own environment, not bd's. Set them
where the server starts and restart it (for a bd-managed server, 'bd dolt stop'
then 'bd dolt start' from the shell that has them).

Run 'bd backup init &lt;path&gt;' first to configure a destination.

```
bd backup sync
```

### bd branch

List all branches or create a new branch.

This command requires the Dolt storage backend. Without arguments,
it lists all branches. With an argument, it creates a new branch.

Examples:
  bd branch                    # List all branches
  bd branch feature-xyz        # Create a new branch named feature-xyz

```
bd branch [name]
```

### bd conflicts

Inspect and resolve the merge conflicts sitting in the working set.

Conflicts appear when a pull or merge brought in changes that collide with
local ones and could not be settled automatically. These commands present them
per issue and per field, and resolve them without the raw dolt CLI.

Examples:
  bd conflicts list                          # which tables and issues are conflicted
  bd conflicts show                          # every conflicted row, field by field
  bd conflicts show bd-1234                  # one issue
  bd conflicts resolve bd-1234 --ours        # keep our side of one issue
  bd conflicts resolve --all --theirs        # take their side of everything

```
bd conflicts [command]
```

#### bd conflicts list

List tables and issues with live merge conflicts

```
bd conflicts list
```

#### bd conflicts resolve

Resolve live merge conflicts, then conclude the merge with a commit.

Named issue IDs are resolved row by row, leaving every other conflicted row
alone. --all resolves whole tables at once (dolt's own table-level
resolution). The merge is committed only once NO conflicts remain, so a
partial resolution leaves the merge open for the next pass.

Row-by-row resolution requires the row to exist on both sides: when one side
deleted it, resolve that table wholesale or edit the row directly.

Examples:
  bd conflicts resolve bd-1234 --ours              # keep our side of one issue
  bd conflicts resolve bd-1234 bd-5678 --theirs    # take their side of two
  bd conflicts resolve --all --ours                # every conflicted table
  bd conflicts resolve --all --table config --theirs
  bd conflicts resolve --conclude                  # commit an already-resolved merge

```
bd conflicts resolve [<issue-id>...] [flags]
```

**Flags:**

```
      --all               Resolve whole tables instead of named issues
      --conclude          Commit a merge whose conflicts are already resolved
      --no-commit         Resolve without committing the merge
      --ours              Keep our side
      --strategy string   Resolution strategy: ours|theirs
      --table string      Table to resolve (default: issues)
      --theirs            Take their side
```

#### bd conflicts show

Show each conflicted row with its fields side by side.

Only fields where our side and their side disagree are shown; --all-fields
shows every column. Without an issue ID, every conflicted row of every
conflicted table is shown.

```
bd conflicts show [<issue-id>] [flags]
```

**Flags:**

```
      --all-fields     Show every column, not just the fields that diverged
      --table string   Restrict to one conflicted table (default: all)
```

### bd export

Export all issues to JSONL (newline-delimited JSON) format.

Each line is a complete JSON object representing one issue, including its
labels, dependencies, and comments.

This command is for issue export, migration, and interoperability. It exports
records from the issues table; it is not a full database backup and does not
capture Dolt branches, commit history, working-set state, or non-issue tables.
For supported full backup/restore flows, use 'bd backup init', 'bd backup sync',
and 'bd backup restore'.

By default, exports only regular issues (excluding infrastructure beads
like agents, roles, and messages). Use --all to include everything.

Memories (from 'bd remember') are excluded by default because they may
contain sensitive agent context. Use --include-memories or --all to
include them.

EXAMPLES:
  bd export                              # Export issues to stdout
  bd export -o issues.jsonl              # Export issues to file
  bd export --include-memories           # Export issues + memories
  bd export --all -o full.jsonl          # Include infra + templates + gates + memories
  bd export --scrub -o clean.jsonl       # Exclude test/pollution records

```
bd export [flags]
```

**Flags:**

```
      --all                         Include all records (infra, templates, gates, memories)
      --exclude-owner stringArray   Exclude issues created by this identity (repeatable; also reads export.exclude_owners config)
      --include-infra               Include infrastructure beads (agents, roles, messages)
      --include-memories            Include persistent memories (from 'bd remember') in the export
  -o, --output string               Output file path (default: stdout)
      --scrub                       Exclude test/pollution records
      --verbose                     Print filtered issue count when owners are excluded
```

### bd federation

Federation commands require CGO and the Dolt storage backend.

This binary was built without CGO support. To use federation features:
  1. Use pre-built binaries from GitHub releases, or
  2. Build from source with CGO enabled

Federation enables synchronized issue tracking across multiple workspaces,
each maintaining their own Dolt database while sharing updates via remotes.

```
bd federation
```

### bd import

Import issues from a JSONL file (newline-delimited JSON) into the database.

If no file is specified, imports from the configured import.path under .beads/
(default: issues.jsonl). Use "-" to read from stdin; redirecting stdin without
"-" or a file argument is an error, so a typo'd 'bd import &lt; file' cannot
silently import the default file instead. This is the incremental counterpart to
'bd export': new issues are created and existing issues are updated (upsert
semantics).

Memory records (lines with "_type":"memory") are automatically detected and
imported as persistent memories (equivalent to 'bd remember'). This makes
'bd export | bd import' a full round-trip for both issues and memories.

Each JSONL line should map to an issue. The importer accepts every field
'bd export' emits — see 'bd export' output for the canonical schema. Only
"title" is required; everything else is optional.

Common fields:
  title                  Required. Short summary.
  description            Long-form body.
  design, notes,         Additional content sections.
    acceptance_criteria
  issue_type             bug | feature | task | epic | chore | ...
  priority               0-4 (0 = critical). 0 is preserved (no omitempty).
  status                 open | in_progress | blocked | closed | ...
                         (rows with status "tombstone" are skipped)
  assignee, owner,       Ownership metadata.
    created_by
  labels                 Array of strings.
  dependencies           Array of &#123;issue_id, depends_on_id, type, ...&#125;.
  comments               Array of comment objects.
  external_ref,          Cross-system identifiers (e.g. "gh-9").
    source_system
  due_at, defer_until    RFC3339 timestamps for scheduling.
  metadata               Arbitrary JSON object preserved verbatim.

Timestamps (created_at, updated_at, started_at, closed_at) are preserved
when present in the JSONL and otherwise filled in by the importer. The
legacy "wisp" boolean is accepted as an alias for "ephemeral".

By default a row only rewrites an existing local issue when its
updated_at is strictly newer. Older rows are skipped (reported as
stale_skipped_ids) and rows with the same updated_at keep every local
column — updated_at has second granularity, so a timestamp tie can be
two distinct same-second updates, and the local row wins the tie
(reported as tie_kept_local_ids; the row's labels/comments/dependencies
still merge). The guard is also enforced inside the upsert itself, so a
local update that lands while the import is running is preserved rather
than overwritten. Existing issues that the import did rewrite are listed
with a field-level summary (updated_issues), so local state changed by
an import is visible. To deliberately restore an older snapshot, pass
--allow-stale, which imports every row even when it overwrites newer
local state.

The staleness guard is import's ONLY overwrite guard: the per-field
fences that bd update enforces (notes overwrite, live-claim reassign,
close policy) do not apply to imported rows. Import replaces rows
wholesale by design — a restore must not fail field-by-field — so
--allow-stale is the single deliberate-overwrite opt-in, and
updated_issues is where to look for what an import rewrote.

Comments merge additively. A comment whose id is already stored on the
same issue keeps its stored text, author and time, also under
--allow-stale; a comment id stored on a different issue fails the
`import with an error naming the comment and both issues.`

Large imports are written in bounded transactions (a few hundred issues
each, with a short pause between commits) with progress on stderr, so
concurrent bd commands keep working while the import runs instead of
stalling on one batch-wide write lock. Rows land in dependency order
with their blocking edges in the same transaction, so a half-finished
`import never shows a blocked issue as ready. If an import fails partway,`
the already-committed chunks are durable and the command exits nonzero;
re-running the same import is safe and converges (rows upsert,
labels/comments/dependencies deduplicate).

EXAMPLES:
  bd import                        # Import from configured import.path
  bd import backup.jsonl           # Import from a specific file
  bd import -i backup.jsonl        # Legacy alias for a specific file
  bd import -                      # Read JSONL from stdin
  cat issues.jsonl | bd import -   # Pipe JSONL from another tool
  bd import --dry-run              # Show what would be imported
  bd import --dedup                # Skip issues with duplicate titles
  bd import --allow-stale old.jsonl # Restore an older snapshot (overwrites newer local rows)
  bd import --json                 # Structured output with created and skipped IDs

```
bd import [file|-] [flags]
```

**Flags:**

```
      --allow-stale    Import rows even when older than the local issue (required to restore an older snapshot)
      --dedup          Skip lines whose title matches an existing open issue
      --dry-run        Show what would be imported without importing
  -i, --input string   Read JSONL from a specific file
```

### bd restore

Restore the pre-compaction content of a compacted issue.

When an issue is compacted, its description/design/notes/acceptance criteria
are summarized and the originals are archived to a compaction snapshot. This
command recovers that original content.

By default it is read-only: it displays the archived content without modifying
the database. Pass --apply to write the original content back into the issue
and step its compaction level back down.

If no archived snapshot exists (e.g. the issue was compacted by an older bd
before snapshot archiving), restore falls back to a best-effort reconstruction
from Dolt version history, which can only be displayed, not applied.

```
bd restore <issue-id> [flags]
```

**Flags:**

```
      --apply   Write the restored content back into the issue (default: display only)
```

### bd sync

Run one full synchronization cycle against the Dolt remote.

This is the loop every multi-machine beads deployment otherwise hand-rolls in
shell:

  1. pull from the remote
  2. check for merge conflicts POSITIVELY, from the merge's own conflict rows
     and from Dolt's conflict tables — never inferred from the pull's exit
     status, which is not a trustworthy conflict signal in either direction
  3. recompute the denormalized is_blocked flag, so dependency edges merged in
     from another replica do not leave 'bd ready' stale
  4. push, retrying a bounded number of times when another replica wins the
     push race

The repair in step 3 refuses to run while another writer has uncommitted changes
to issues/dependencies. That is transient and not this sync's doing, so it is
retried on the same budget as a push race rather than failing the run. A working
set that is NOT transient exits 4 instead, because no amount of retrying will
ever publish and only an operator can clear it. Two kinds of evidence say so:
constraint violations on the dirty tables are detected positively and escalate
on the very attempt that finds them; an abandoned uncommitted edit has no such
positive signal, so it is only inferred once the same pending graph edits have
blocked every attempt of several consecutive runs.

Conflicts sync cannot resolve safely are NEVER auto-resolved: it halts before
recomputing or pushing and exits 2, and repeated runs keep halting the same way
until an operator resolves the divergence. (The pull underneath does auto-settle
the conflict classes it can settle convergently — machine-local metadata,
audit-only dependency rows, and last-write-wins on issue cells. Anything beyond
those halts here.) The pull aborts a merge it cannot settle and restores the
working set; conflict rows already live in the working set come from a merge
left open there, and the halt message reports which applies.

Exit codes (a sync timer can branch on these without parsing output):

  0  synced, or nothing to do
  1  error (transport, auth, storage)
  2  merge conflict — halted, nothing pushed, resolve it by hand
  3  retries exhausted (push race, or a concurrent writer's dirty working set)
     — transient, nothing pushed, retry on the next tick
  4  the dirty working set is stuck, not busy: identical pending graph edits
     blocked every attempt of several consecutive runs — nothing pushed, and no
     later tick will publish until an operator clears it

On the default-remote path, a rig with no Dolt remote yet but a git origin
configured adopts that origin as its Dolt remote first, exactly as 'bd dolt push'
does — so 'bd sync' works as a first-time federation bring-up step instead of
reporting 'no remote' and doing nothing. Passing --remote never adopts anything.

This is not 'bd federation sync', which syncs with named peer towns and takes a
--strategy ours|theirs to resolve whatever conflicts it meets. 'bd sync' targets
the configured remote and has no such switch: what it cannot settle, it halts on.

Examples:
  bd sync                        # sync with the default remote
  bd sync --remote mini          # sync with a specific remote
  bd sync --attempts 5           # allow more push-race retries
  bd sync --json                 # machine-parseable outcome

```
bd sync [flags]
```

**Flags:**

```
      --attempts int    Maximum pull/push attempts before reporting a transient retry exhaustion (exit 3) (default 3)
      --no-adopt        Never derive a Dolt remote from git origin (also BD_NO_REMOTE_ADOPT=1)
      --remote string   Sync with a specific named remote instead of the default
  -y, --yes             Consent to adopting a Dolt remote derived from git origin when none is configured
```

### bd vc

Version control operations for the beads database.

These commands provide git-like version control for your issue data, including branching, merging, and
viewing history.

Note: 'bd history', 'bd diff', and 'bd branch' also work for quick access.
This subcommand provides additional operations like merge and commit.

```
bd vc [command]
```

#### bd vc commit

Create a new Dolt commit with all current changes.

Examples:
  bd vc commit -m "Added new feature issues"
  bd vc commit --message "Fixed priority on several issues"
  echo "Multi-line message" | bd vc commit --stdin

```
bd vc commit [flags]
```

**Flags:**

```
  -m, --message string   Commit message
      --stdin            Read commit message from stdin
```

#### bd vc merge

Merge the specified branch into the current branch.

If there are merge conflicts, they will be reported. You can resolve
conflicts with --strategy.

Examples:
  bd vc merge feature-xyz                    # Merge feature-xyz into current branch
  bd vc merge feature-xyz --strategy ours    # Merge, preferring our changes on conflict
  bd vc merge feature-xyz --strategy theirs  # Merge, preferring their changes on conflict

```
bd vc merge <branch> [flags]
```

**Flags:**

```
      --strategy string   Conflict resolution strategy: 'ours' or 'theirs'
```

#### bd vc status

Show the current branch, commit hash, and any uncommitted changes.

Examples:
  bd vc status

```
bd vc status
```

## Setup & Configuration:

### bd auth

Inspect and manage the credential bd sends to an HTTP server (bd serve, or a
hosted beads service).

Every http request takes its bearer from one ladder, highest rung first,
and the first rung that is configured for the server wins:

  1. BEADS_HTTP_TOKEN=host[:port]=&lt;token&gt;
  2. BEADS_HTTP_TOKEN_COMMAND=host[:port]=&lt;command that prints a token&gt;
  3. the credentials file's [host:port] section (BEADS_CREDENTIALS_FILE,
     else ~/.config/beads/credentials): a password key, or a method key
  4. nothing: no Authorization header is sent

bd auth status shows which rung would be used, and why the others are not.
bd auth token prints the token itself, for scripts and debugging.
bd auth login and bd auth logout run the credentials-file method's login
and logout (a credential helper's, or a client_credentials mint and cache).

All four act on the server this workspace is connected to (.beads/http_target.json,
written by bd connect), or on the &lt;url&gt; given.

```
bd auth [command]
```

#### bd auth login

Log in to a server with the method its credentials-file section selects.

bd auth login resolves the server (the workspace's .beads/http_target.json,
or &lt;url&gt;) and finds the rung of the credential ladder that would supply its
credential (see bd auth --help). For the credentials file's section:

  method = helper              runs the helper's login action. The helper
                               runs in bd's foreground process group with
                               your terminal, so it can prompt (a device
                               code, a browser) and receives Ctrl-C itself.
                               bd has no timeout for it. An interrupted bd
                               sends it SIGINT, kills it 0.5s later if it
                               is still running, and restores the terminal
                               settings it had before the helper started.
                               Because it shares bd's process group, bd
                               stops only the helper process, not what the
                               helper started (a browser, a poller): a
                               helper must stop its own children.
  method = client_credentials  mints one access token, whatever is cached,
                               to prove the client id and secret work now.
                               The token is kept for the next bd command
                               only when the disk token cache is in use
                               (token_cache = disk, the default, and a
                               cache directory bd can trust); with
                               token_cache = process it ends with this
                               command. It is not interactive.

A token in BEADS_HTTP_TOKEN or BEADS_HTTP_TOKEN_COMMAND, or a static password
in the section, has nothing to log in to: bd says how the credential is
configured and exits 3. With no section for the server, bd shows one to add
and exits 1.

bd never prints a token or a secret, and never takes one on its command line.

--json prints one object with a stable schema (schema_version 1): action,
url, origin, target_source, target_file, rung, variable, file, section,
method, outcome (logged_in, logged_out, nothing_to_do or error), helper,
subject, expires, removed, detail, snippet and error. It never holds a token
or a secret.

Exit status:
  0  done
  1  the server could not be resolved, the environment variable in use does
     not parse (bd refuses every request until it is fixed), the
     credentials file has no section for it (the error shows one to add),
     the section is broken or names a method this bd does not support, the
     method failed, or (logout) bd's token cache could not be fully cleared
  3  nothing to do: the credential in use comes from BEADS_HTTP_TOKEN,
     BEADS_HTTP_TOKEN_COMMAND or a static password, which bd cannot log in
     to or out of (the output says how it is configured), or the helper
     does not support the action

Examples:
  bd auth login                               # the workspace's server
  bd auth login https://bd.example.com        # any server
  bd auth login --json

```
bd auth login [<url>]
```

#### bd auth logout

Log out of a server with the method its credentials-file section selects.

bd auth logout resolves the server (the workspace's .beads/http_target.json,
or &lt;url&gt;) like bd auth login. For the credentials file's section:

  method = helper              runs the helper's logout action, in a process
                               group of its own with no terminal, killed
                               after 30s or when bd is interrupted. What it
                               ends is up to the helper.
  method = client_credentials  drops this process's token and deletes every
                               entry of bd's token cache (auth/cc/ beside the
                               credentials file) made with the section's
                               configuration, including entries a secret
                               that has since been rotated left behind. It
                               reads no secret and contacts no server. If
                               bd cannot trust the cache directory or an
                               entry in it, it removes nothing it cannot
                               check, warns, and exits 1.

bd deletes only files it owns: never the credentials file, a client secret
file or anything a helper stores. A token in BEADS_HTTP_TOKEN or
BEADS_HTTP_TOKEN_COMMAND, or a static password, cannot be logged out of:
unset or edit it (bd says which, and exits 3). While such a variable hides
a credentials-file section, bd auth logout does not touch that section:
its cached tokens stay until the variable is unset and bd auth logout is
run again.

--json prints one object with a stable schema (schema_version 1): action,
url, origin, target_source, target_file, rung, variable, file, section,
method, outcome (logged_in, logged_out, nothing_to_do or error), helper,
subject, expires, removed, detail, snippet and error. It never holds a token
or a secret.

Exit status:
  0  done
  1  the server could not be resolved, the environment variable in use does
     not parse (bd refuses every request until it is fixed), the
     credentials file has no section for it (the error shows one to add),
     the section is broken or names a method this bd does not support, the
     method failed, or (logout) bd's token cache could not be fully cleared
  3  nothing to do: the credential in use comes from BEADS_HTTP_TOKEN,
     BEADS_HTTP_TOKEN_COMMAND or a static password, which bd cannot log in
     to or out of (the output says how it is configured), or the helper
     does not support the action

Examples:
  bd auth logout                              # the workspace's server
  bd auth logout https://bd.example.com       # any server

```
bd auth logout [<url>]
```

#### bd auth status

Show which credential bd would send to a server, without sending it.

bd auth status resolves the server (the workspace's .beads/http_target.json,
or &lt;url&gt;) and walks the credential ladder: BEADS_HTTP_TOKEN, then
BEADS_HTTP_TOKEN_COMMAND, then the credentials file's [host:port] section. It
reports the rung that would be used, and for every rung whether it is unset,
scoped to another server, configured, or broken. For the credentials file it
names the file, the section spelling that matched, and the method (a
password, or a method key); a password that a method makes this bd ignore,
or an unsupported method, is reported as a warning. What is known about a
cached token is shown too.

It never prints a token or a secret, never runs BEADS_HTTP_TOKEN_COMMAND or a
method, and sends nothing, unless --check is given. A bearer bound for a
plain-http server that is not loopback, which bd refuses to send unless
BEADS_HTTP_ALLOW_INSECURE (=&lt;host[:port]&gt; or =1) is set in your shell
environment, is reported as an error.

--check makes one authenticated request with the credential the ladder
resolves (running the token command or method if that is the rung in use),
retried at most once after a 401 if the ladder then yields a different
credential (a read whose response headers stall is also replayed once, as on
every command), and reports whether the server accepted it or, if it refused
it, which credential was refused and the server's challenge. The request is
the workspace's handshake: GET /v0/beads/context over v0; over bdp, the
getContext call, or BDP discovery (GET of the service url) for a BDP
service that offers no v0 operations. Text the server sends back is shown
with any credential bd sent removed.

--json prints one object with a stable schema (schema_version 1): url,
origin, target_source, target_file, active, rungs[] (rung, state, shadowed,
variable, host_pattern, file, cache, error, warnings), plaintext_refused,
error, and with --check a check object (request, accepted, status, detail,
challenge). An env rung scoped to another server does not show its pattern.

Exit status:
  0  the ladder resolves (a credential, or none), and with --check the server
     accepted the request
  1  the server could not be resolved, a configured rung is broken or the
     credential would be refused as plaintext (bd would fail every
     request), --check could not complete, or the server accepted the
     credential but refused the request (403)
  2  --check: the server refused the credential (401)

Examples:
  bd auth status                              # the workspace's server
  bd auth status https://bd.example.com       # any server
  bd auth status --check                      # and ask the server
  bd auth status --json

```
bd auth status [<url>] [flags]
```

**Flags:**

```
      --check   make one authenticated request and report whether the server accepts the credential
```

#### bd auth token

Print the bearer token bd would send to a server, for scripts and debugging.

bd auth token walks the same credential ladder every http request does
(see bd auth --help), running BEADS_HTTP_TOKEN_COMMAND or a method if that
is the rung in use, and prints the token on stdout followed by a newline. It
always names the resolved server and the rung on stderr, never the token.
bd never logs the token.

Safety rules:
  - stdout is a terminal: refused unless --force, which prints it with a
    warning (a token on screen ends up in scrollback and screen shares).
  - no &lt;url&gt;: the server comes from the workspace's .beads/http_target.json,
    which a cloned repository can supply, so a script could be handed the
    token for a server it did not choose. Without &lt;url&gt; the token is printed
    only to a terminal (and so only with --force); scripts name the server.

--json prints &#123;"origin", "source", "token"&#125; instead.

Exit status: 0 on success; 1 when the server cannot be resolved, no
credential is configured for it, a rung fails, or a safety rule refuses.

Examples:
  curl -H "Authorization: Bearer $(bd auth token https://bd.example.com)" ...
  bd auth token --force                       # look at it, on a terminal

```
bd auth token [<url>] [flags]
```

**Flags:**

```
      --force   print the token even when stdout is a terminal
```

### bd bootstrap

Bootstrap sets up the beads database without destroying existing data.
Unlike 'bd init --force', bootstrap will never delete existing issues.

Bootstrap auto-detects the right action:
  • If sync.remote is configured: clones from the remote
  • If git origin has Dolt data (refs/dolt/data): clones from git and wires origin for future push/pull
  • If .beads/backup/*.jsonl exists: restores from backup
  • If .beads/issues.jsonl exists: imports from git-tracked JSONL
  • If no database exists: creates a fresh one — unless the workspace was already
    initialized (metadata.json has a project_id) and its server-mode database is
    missing, in which case bootstrap refuses rather than strand the existing data
  • If database already exists: validates and reports status

If sync.remote points at a git repository, bootstrap verifies refs/dolt/data
before cloning. Bootstrap exits non-zero when it cannot set up a database.

Values starting with - in sync.remote or sync.git-remote are refused as invalid
remote URLs: bd init returns an error naming the key; bd bootstrap restores a
local backup or issues.jsonl when available, otherwise reports a blocked plan
without contacting the remote.

This is the recommended command for:
  • Setting up beads on a fresh clone
  • Recovering after moving to a new machine
  • Repairing a broken database configuration

Non-interactive mode (--non-interactive, --yes/-y, or BD_NON_INTERACTIVE=1):
  Skips the confirmation prompt before executing the bootstrap plan.
  Also auto-detected when stdin is not a terminal or CI=true is set.

Examples:
  bd bootstrap              # Auto-detect and set up
  bd bootstrap --dry-run    # Show what would be done
  bd bootstrap --json       # Output plan as JSON
  bd bootstrap --yes        # Skip confirmation prompt


```
bd bootstrap [flags]
```

**Flags:**

```
      --dry-run           Show what would be done without doing it
      --non-interactive   Alias for --yes
  -y, --yes               Skip confirmation prompts (for CI/automation)
```

### bd config

Manage configuration settings for external integrations and preferences.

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

Suppressing Doctor Warnings:
  Suppress specific bd doctor warnings by check name slug:
    bd config set doctor.suppress.pending-migrations true
    bd config set doctor.suppress.git-hooks true
  Check names are converted to slugs: "Git Hooks" → "git-hooks".
  Only warnings are suppressed (errors and passing checks always show).
  To unsuppress: bd config unset doctor.suppress.&lt;slug&gt;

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
  bd config unset jira.url

```
bd config [command]
```

#### bd config apply

Reconcile actual system state to match declared configuration.

Runs drift detection and then fixes any mismatches it finds:

  - hooks     Reinstall git hooks if missing or outdated
  - remote    Add/update Dolt origin remote to match federation.remote
  - server    Start Dolt server if dolt.shared-server is enabled

This command is idempotent — safe to run multiple times. Use --dry-run
to preview what would change without making modifications.

Examples:
  bd config apply
  bd config apply --dry-run
  bd config apply --json

```
bd config apply [flags]
```

**Flags:**

```
      --dry-run   Show what would change without making modifications
```

#### bd config drift

Detect drift between declared configuration and actual system state.

This is a read-only diagnostic that answers "is my environment consistent
with my config?" — no mutations are performed.

Checks:
  - hooks     Git hooks installed and up-to-date
  - remote    Dolt remote matches federation.remote config
  - server    Server state matches dolt.shared-server config

Exit codes:
  0  No drift detected (all checks ok/info/skipped)
  1  Drift detected (at least one check has status "drift")

Examples:
  bd config drift
  bd config drift --json

```
bd config drift
```

#### bd config get

Get a configuration value

```
bd config get <key>
```

#### bd config list

List all configuration

```
bd config list
```

#### bd config set

Set a configuration value

```
bd config set <key> <value> [flags]
```

**Flags:**

```
      --force-git-tracked   Allow writing secret keys to git-tracked config files (use with caution)
```

#### bd config set-many

Set multiple configuration values at once with a single auto-commit and auto-push.

Each argument must be in key=value format. All values are validated before
any writes occur. This is faster and less noisy than separate 'bd config set'
calls, especially in CI.

Examples:
  bd config set-many ado.state_map.open=New ado.state_map.closed=Closed
  bd config set-many jira.url=https://example.atlassian.net jira.project=PROJ

```
bd config set-many <key=value>... [flags]
```

**Flags:**

```
      --force-git-tracked   Allow writing secret keys to git-tracked config files (use with caution)
```

#### bd config show

Display a unified view of all effective configuration across all sources
with annotations showing where each value comes from.

Sources (by precedence for Viper-managed keys):
  - env          Environment variable (BD_* or BEADS_*)
  - config.yaml  Project config file (.beads/config.yaml)
  - default      Built-in default value

Additional sources:
  - metadata     Connection settings from .beads/metadata.json
  - database     Integration config stored in the Dolt database
  - git          Git config (e.g., beads.role)

Examples:
  bd config show
  bd config show --json
  bd config show --source config.yaml

```
bd config show [flags]
```

**Flags:**

```
      --source string   Filter by source (e.g., config.yaml, env, default, metadata, database, git)
```

#### bd config unset

Delete a configuration value

```
bd config unset <key>
```

#### bd config validate

Validate sync-related configuration settings.

Checks:
  - federation.sovereignty is valid (T1, T2, T3, T4, or empty)
  - federation.remote is set for Dolt sync
  - Remote URL format is valid (dolthub://, gs://, s3://, az://, file://)
  - routing.mode is valid (auto, maintainer, contributor, explicit)

	Examples:
	  bd config validate
	  bd config validate --json

```
bd config validate
```

### bd connect

Connect this directory to a named remote or a service URL.

A name selects an existing registration and its login for this directory.
No workspace is created. Use bd disconnect before switching between a
named connection and a URL. With no argument, inspect the connection.

For a URL, bd connect verifies the server first (a handshake: api_version, wire
revision, and — when --expect-project-id is given — workspace identity) and
writes nothing until that succeeds. On success it writes the per-user
activation sidecar (.beads/http_target.json, never git-tracked) and sets this
workspace's metadata.json to backend "http".

A credential, if the server requires one, is never read from a flag or
recorded on disk by this command. It comes from the same ladder every http
request does: the BEADS_HTTP_TOKEN environment variable, then
BEADS_HTTP_TOKEN_COMMAND (a helper that prints a token), then the credentials
file's [host:port] section, then no credential at all — which the tip OSS
server's loopback-trust posture answers legitimately, not as a failure. Both
variables name the server they are for, host[:port]=value (for example
BEADS_HTTP_TOKEN=bd.example.com=&lt;token&gt;); a bare value is refused, since it
would be sent to whatever server the workspace's http_target.json names.

--allow-plaintext lets THIS command's handshake send a credential to a
non-loopback server over plain http. It is not recorded: the sidecar lives in
the workspace, where a repository can ship one, so nothing in it can waive
transport security. Every later command against that server needs
BEADS_HTTP_ALLOW_INSECURE from your shell environment, either scoped to the
server (BEADS_HTTP_ALLOW_INSECURE=bd.example.com:8080, or a bare host for any
port) or =1 for every server. Loopback means localhost, 127.0.0.0/8 and ::1;
0.0.0.0 and [::] are bind addresses, not loopback.

--ca-file must name a file you own outside this workspace and its
repository (and not under /proc or /dev); a CA that cannot meet that is
configured with BEADS_HTTP_CA_FILE instead.

With no argument and no named connection, bd connect changes nothing and reports what this workspace is
connected to: the url, the protocol, and for bdp the BDP version and spec
revision the service's discovery document names (or why it could not be
fetched, or why bd cannot speak that version). A
workspace with no sidecar is reported as not connected, with the local
backend it selects.

--protocol picks the wire, and is recorded in the sidecar: v0 dials bd
serve's own HTTP routes; bdp sends every operation as a BDP call to a BDP
service. With --protocol auto or no flag, bd tries v0 first. When the
url is not a bd serve but answers BDP discovery, it connects over bdp and
says it detected it. Over bdp the handshake is BDP discovery, which follows a
307 to the same host (a canonical url redirecting to its version's url)
and refuses a service whose BDP major.minor is not the 0.2 bd speaks (any
0.2 patch, pre-release or build is accepted). Connect succeeds
whenever discovery answers: a native BDP server that offers none of bd's v0
operations is connected to with no project pin, reported as "v0 operations:
not offered", and bd's issue commands refuse against it. Changing the
protocol on the same url keeps the project pin. --bdp and --v0 are short for
--protocol bdp and --protocol v0.

Examples:
  bd connect work                                          # use a registered service here
  bd disconnect                                            # undo the directory connection
  bd connect http://127.0.0.1:8080                         # loopback, no TLS needed
  bd connect https://bd.example.com --expect-project-id p1 # pin workspace identity
  bd connect https://bd.example.com --ca-file ~/bd-ca.pem  # trust only this CA
  bd connect https://bdp.example.com                       # a BDP service: bdp is detected
  bd connect http://127.0.0.1:12345 --protocol bdp          # speak BDP call to a bdp serve
  bd connect                                               # show what this workspace is connected to
  bd connect --clear                                       # forget the server, restoring the previous backend


```
bd connect [NAME|URL] [flags]
```

**Flags:**

```
      --allow-plaintext            allow this connect's handshake over plain http to a non-loopback host; not recorded — later commands need BEADS_HTTP_ALLOW_INSECURE
      --bdp                        same as --protocol bdp
      --ca-file string             trust ONLY this PEM file for this server (resolved and recorded as an absolute path)
      --clear                      disconnect this directory (same as bd disconnect)
      --expect-project-id string   pin the workspace identity the server must present at every handshake
      --force                      allow switching a workspace that already selects a different backend
      --protocol string            Select auto (default, v0 first), bdp or v0
      --v0                         same as --protocol v0
```

### bd context

Show the effective backend identity information including repository paths,
backend configuration, and sync settings.

This command reads directly from config files and does not require the
database to be open, making it useful for diagnostics in degraded states.

Examples:
  bd context           # Show context information
  bd context --json    # Output in JSON format


```
bd context
```

### bd disconnect

Disconnect this directory from a named remote or service URL

```
bd disconnect
```

### bd dolt

Configure and manage Dolt database settings and server lifecycle.

Beads runs Dolt embedded (in-process) by default: there is no sql-server and
nothing is auto-started. A database only uses a dolt sql-server when it is
configured for one: shared-server mode, an explicit server mode, or a
non-localhost dolt_server_host. The server-only commands below fail with
"not supported in embedded mode (no Dolt server)" on an embedded database.

Server lifecycle (server mode only):
  bd dolt start        Start the Dolt server for this project
  bd dolt stop         Stop the Dolt server for this project

Diagnostics (both modes):
  bd dolt status       Show Dolt engine status (embedded: in-process, data dir)
  bd dolt show         Show current Dolt configuration with connection test

Configuration (server mode only):
  bd dolt set &lt;k&gt; &lt;v&gt;  Set a configuration value
  bd dolt test         Test server connection

Version control:
  bd dolt commit       Commit pending changes
  bd dolt push         Push commits to Dolt remote
  bd dolt pull         Pull commits from Dolt remote

Remote management:
  bd dolt remote add &lt;name&gt; &lt;url&gt;   Add a Dolt remote
  bd dolt remote list                List configured remotes
  bd dolt remote remove &lt;name&gt;       Remove a Dolt remote

Configuration keys for 'bd dolt set':
  database  Database name (default: issue prefix or "beads")
  host      Server host (default: 127.0.0.1)
  port      Server port (auto-detected; override with bd dolt set port &lt;N&gt;)
  user      MySQL user (default: root)
  data-dir  Custom dolt data directory (absolute path; default: .beads/dolt)

Remote server authentication (password + TLS) is NOT stored via 'bd dolt set'
(keeps secrets out of metadata.json). Configure them with:

  BEADS_DOLT_PASSWORD       Server password (highest priority)
  BEADS_DOLT_SERVER_TLS     Enable TLS (set to "1" or "true")
  BEADS_DOLT_SERVER_USER    MySQL user override (else use 'bd dolt set user')
  BEADS_CREDENTIALS_FILE    Optional path to credentials file

  Default credentials file: ~/.config/beads/credentials (Linux/macOS)
                            %APPDATA%\beads\credentials (Windows)
  Format (INI, section = host:port of the resolved connection):
    [127.0.0.1:3307]
    password = secret

  Password resolution: BEADS_DOLT_PASSWORD → credentials [host:port] → empty.
  Full reference: docs/architecture/dolt.md (Environment Variables / Credentials).

Flags for 'bd dolt set':
  --update-config  Also write to config.yaml for team-wide defaults

Examples:
  bd dolt set database myproject
  bd dolt set host 192.168.1.100 --update-config
  bd dolt set data-dir /home/user/.beads-dolt/myproject
  `export BEADS_DOLT_PASSWORD=... BEADS_DOLT_SERVER_TLS=1`
  bd dolt test

```
bd dolt [command]
```

#### bd dolt clean-databases

Identify and drop leftover test and agent databases that accumulate
on the shared Dolt server from interrupted test runs and terminated agents.

Stale database prefixes: testdb_*, beads_test*, beads_pt*, beads_vr*, doctest_*, doctortest_*, benchdb_*

These waste server memory and can degrade performance under concurrent load.
Use --dry-run to see what would be dropped without actually dropping.

DROP DATABASE only marks a database as dropped; Dolt keeps its directory
under .dolt_dropped_databases/ so it can be restored with
CALL DOLT_UNDROP(name) until an explicit purge — disk is not reclaimed
until then. Pass --purge-dropped to run CALL DOLT_PURGE_DROPPED_DATABASES()
after cleanup.

--purge-dropped is SERVER-GLOBAL and IRREVERSIBLE. Dolt has no way to scope
the purge to only the databases this run dropped: it permanently deletes
every dropped-but-not-yet-purged database on the server, including ones
dropped by something else entirely (e.g. an operator's accidental
DROP DATABASE on an unrelated database that was still recoverable via
DOLT_UNDROP). It also purges pre-existing residue from earlier
clean-databases runs even if this run finds no stale databases to drop.
Only pass it when nothing else on the server may be relying on DOLT_UNDROP
recovery.

```
bd dolt clean-databases [flags]
```

**Flags:**

```
      --dry-run         Show what would be dropped without dropping
      --purge-dropped   After dropping, also run CALL DOLT_PURGE_DROPPED_DATABASES() — server-global and irreversible, see --help
```

#### bd dolt commit

Create a Dolt commit from any uncommitted changes in the working set.

This is the primary commit point for batch mode. When auto-commit is set to
"batch", changes accumulate in the working set across multiple bd commands and
are committed together here with a descriptive summary message.

Also useful before push operations that require a clean working set, or when
auto-commit was off or changes were made externally.

For more options (--stdin, custom messages), see: bd vc commit

```
bd dolt commit [flags]
```

**Flags:**

```
  -m, --message string   Commit message (default: auto-generated)
```

#### bd dolt drop-database

Drop one named database from the Dolt server this workspace uses.

Deleting a workspace's .beads directory does not drop its database on a
shared Dolt server; this command does, for one database you name.

DROP DATABASE only marks the database as dropped: it stays recoverable with
CALL DOLT_UNDROP('&lt;name&gt;') until the server's dropped databases are purged.
This command never purges. 'bd dolt clean-databases --purge-dropped' reclaims
the disk, for every dropped database on the server at once.

Asks for confirmation; pass --yes in scripts and agents.

Examples:
  bd dolt drop-database old_project          # prompts for confirmation
  bd dolt drop-database old_project --yes    # no prompt

```
bd dolt drop-database <name> [flags]
```

**Flags:**

```
  -y, --yes   Skip the confirmation prompt (required in non-interactive use)
```

#### bd dolt killall

Find and kill orphan dolt sql-server processes not tracked by the
canonical PID file for the current repo's Dolt data directory.

Under an orchestrator, the canonical server lives at $GT_ROOT/.beads/. Any other
dolt sql-server processes using that shared data directory are considered
orphans and will be killed.

In standalone mode, only dolt sql-server processes using the current
project's Dolt data directory are eligible for cleanup. Other projects'
servers are preserved.

```
bd dolt killall
```

#### bd dolt pull

Pull commits from the configured Dolt remote into the local database.

Requires a Dolt remote to be configured in the database directory.
For Hosted Dolt, set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD environment
variables for authentication. In server mode the pull runs in the Dolt server's
process, which reads DOLT_REMOTE_PASSWORD and cloud credentials (AWS_*,
GOOGLE_*, ...) from its own environment, not bd's: set them where the server
starts and restart it.

Name a remote to pull from it instead of the default: 'bd dolt pull &lt;remote&gt;'
or 'bd dolt pull --remote &lt;remote&gt;'. The remote must already exist (see
'bd dolt remote add').

Use --strategy ours|theirs to resolve conflicts the auto-resolver declines
(e.g. both sides edited the same issue since the last sync) instead of
aborting the pull for manual resolution. Embedded storage only (#4992); on
server-mode/sql-server storage use 'bd conflicts resolve' after a pull that
reports conflicts.

```
bd dolt pull [remote] [flags]
```

**Flags:**

```
      --remote string     Pull from a specific named remote instead of the default
      --strategy string   Conflict resolution strategy for conflicts the auto-resolver declines: 'ours' or 'theirs' (embedded storage only, #4992)
```

#### bd dolt push

Push local Dolt commits to the configured remote.

Requires a Dolt remote to be configured in the database directory. With no
remote configured, bd can adopt one derived from git origin — only with
consent: interactively, or via --yes; --no-adopt or BD_NO_REMOTE_ADOPT=1
disables adoption entirely.
For Hosted Dolt, set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD environment
variables for authentication. In server mode the push runs in the Dolt server's
process, which reads DOLT_REMOTE_PASSWORD and cloud credentials (AWS_*,
GOOGLE_*, ...) from its own environment, not bd's: set them where the server
starts and restart it.

Use --force to overwrite remote changes (e.g., when the remote has
uncommitted changes in its working set).

Name a remote to push to it instead of the default: 'bd dolt push &lt;remote&gt;'
or 'bd dolt push --remote &lt;remote&gt;'. The remote must already exist (see
'bd dolt remote add').

```
bd dolt push [remote] [flags]
```

**Flags:**

```
      --force           Force push (overwrite remote changes)
      --no-adopt        Never derive a Dolt remote from git origin (also BD_NO_REMOTE_ADOPT=1)
      --remote string   Push to a specific named remote instead of the default
  -y, --yes             Consent to adopting a Dolt remote derived from git origin when none is configured
```

#### bd dolt remote

Manage Dolt remotes for push/pull replication.

Subcommands:
  add &lt;name&gt; &lt;url&gt;     Add a new remote
  list                 List all configured remotes
  remove &lt;name&gt;        Remove a remote
  reset-data &lt;name&gt;    Replace a remote's data plane after a history squash

```
bd dolt remote [command]
```

##### bd dolt remote add

Add a Dolt remote

```
bd dolt remote add <name> <url> [flags]
```

**Flags:**

```
      --allow-git-origin   Allow adding a Dolt remote whose URL matches the git origin (proceed with a warning instead of aborting)
```

##### bd dolt remote list

List configured Dolt remotes

```
bd dolt remote list
```

##### bd dolt remote remove

Remove a Dolt remote

```
bd dolt remote remove <name>
```

##### bd dolt remote reset-data

Replace a Dolt remote's stored data with a fresh copy of local HEAD.

After a history squash (see the History Bloat recovery runbook), a plain
'bd dolt push --force' re-points the remote's refs but deletes nothing:
Dolt remotes accumulate chunks monotonically, so the remote keeps the full
pre-squash store. This command rebuilds the remote's data plane so it holds
only live chunks:

  - Git-backed remotes (issue data riding a git remote under refs/dolt/data):
    rebuilds a fresh store from local HEAD and replaces the remote's Dolt
    data refs with it (through a Dolt sql-server it pushes the fresh store
    to a temporary ref first, so the remote keeps its data until the new
    store is complete, then restarts bd's own server, the shared server in
    shared-server mode, so that it rereads the remote; like bd dolt stop,
    the restart commits any uncommitted changes in every database that
    server serves, and it briefly interrupts them. Any other server must be
    restarted after the reset, before its next push or pull of the remote,
    and so must bd's own while auto-start is off or, outside shared-server
    mode, BEADS_DOLT_SERVER_MODE=1 or dolt_server_port declares it
    externally managed: bd does not stop such a server, and exits non-zero
    once the reset is done, so that nothing pushes or pulls through it
    first). Code branches are untouched.
  - Native file remotes (file:// paths): clears the store directory, then
    force-pushes to rebuild it. Refused for a git repository, bare or a
    checkout, where Dolt keeps the store among the repository's own files:
    replace that remote as below.
  - Cloud/hosted remotes (aws://, gs://, dolthub://, ...): bd cannot clear
    the stored data safely — replace the remote with a fresh URL or prefix:
      bd dolt remote remove &lt;name&gt;
      bd dolt remote add &lt;name&gt; &lt;fresh-url&gt;
      bd dolt push --force

This rewrites the remote's data plane. Every other clone must re-clone from
the reset remote (that is already true after the squash itself). Refuses to
run with uncommitted working-set changes: the rebuilt remote holds exactly
HEAD, and anything uncommitted would not be part of it.

Examples:
  bd dolt remote reset-data origin          # prompts for confirmation
  bd dolt remote reset-data origin --yes    # no prompt (scripts, agents)

```
bd dolt remote reset-data <name> [flags]
```

**Flags:**

```
  -y, --yes   Skip the confirmation prompt (required in non-interactive use)
```

#### bd dolt secure-root

Give the Dolt root account of an existing proxied-server workspace a password.

bd sets a root password on the Dolt server of a proxied-server workspace it
creates. A workspace an older bd created keeps its passwordless root account,
so older bd keeps working on it: any local user who can reach the server's
loopback port can connect to it as root. This command opts such a workspace
in. It stops the workspace's server if it is running, creates a random
password in root_password in the server root (mode 0600), and sets it on the
root account in the server's privileges file, with the server stopped. The
next bd command starts the server again. Running it again changes nothing.

Run it only once every bd that uses the workspace, and Gas City if it runs
it, is 1.4.1 or later (Gas City 1.5.2 or later): older bd cannot open the
workspace after that. The way back is printed when it finishes.

It applies to proxied-server workspaces whose server bd runs, with a server
root of their own. It refuses embedded, server and shared-server mode, a
proxied workspace with an external Dolt server, and a proxied workspace whose
root is the shared server's data directory.

```
bd dolt secure-root
```

#### bd dolt set

Set a Dolt configuration value in metadata.json.

Keys:
  database  Database name (default: issue prefix or "beads")
  host      Server host (default: 127.0.0.1)
  port      Server port (auto-detected; override with bd dolt set port &lt;N&gt;)
  user      MySQL user (default: root)
  data-dir  Custom dolt data directory (absolute path; default: .beads/dolt)

There is no 'password' or 'tls' key here on purpose — secrets and TLS must
not land in metadata.json. Use environment variables or the credentials file:

  BEADS_DOLT_PASSWORD     Server password (highest priority)
  BEADS_DOLT_SERVER_TLS   Enable TLS ("1" or "true")
  BEADS_CREDENTIALS_FILE  Optional override path for credentials

  Default credentials file: ~/.config/beads/credentials
  Format:
    [host:port]
    password = secret

  See: bd dolt --help and docs/architecture/dolt.md

Use --update-config to also write to config.yaml for team-wide defaults.

Examples:
  bd dolt set database myproject
  bd dolt set host 192.168.1.100
  bd dolt set port 3307 --update-config
  bd dolt set data-dir /home/user/.beads-dolt/myproject
  `export BEADS_DOLT_PASSWORD=... BEADS_DOLT_SERVER_TLS=1`

```
bd dolt set <key> <value> [flags]
```

**Flags:**

```
      --update-config   Also write to config.yaml for team-wide defaults
```

#### bd dolt show

Show current Dolt configuration with connection status

```
bd dolt show
```

#### bd dolt start

Start a dolt sql-server for the current beads project.

The server runs in the background; PID and logs are stored in .beads/. With
no port configured, it listens on a free port the OS assigns and records it in
.beads/dolt-server.port. 'bd dolt stop' removes that file, so the next start
can get a different port (shared-server mode defaults to port 3308 instead).
To keep one port across restarts, set dolt.port in .beads/config.yaml, or in
.beads/config.local.yaml for a machine-local value; 'bd dolt show' lists the
port sources in priority order.

The server auto-starts transparently when needed, so manual start is rarely
required. Use this command for explicit control or diagnostics.

Not available in proxied-server mode: there the proxy owns its dolt backend's
lifecycle and starts it on demand, so a server started here would be a second,
unsupervised one over the same data directory. Use 'bd dolt status' to see what
is running and 'bd dolt stop' to shut it down.

With dolt.auto-start: false the server is expected to be managed outside bd, so
a start that would create a new, empty Dolt database (the data directory is
missing, empty, or holds no database) is refused before anything is written:
it would publish its port and shadow the managed server's database. Starting
over existing data, or adopting a server bd already tracks, is unaffected. Use
--force to create the new database anyway.

```
bd dolt start [flags]
```

**Flags:**

```
      --force   Start even when dolt.auto-start is off and this would create a new, empty Dolt database
```

#### bd dolt status

Show the status of the Dolt engine for the current project.

In embedded mode, reports that the Dolt engine runs in-process and shows
the on-disk data directory. For beads-managed (local) servers, displays
PID, port, and data directory from the local PID file. For externally-
managed servers — a shared server (dolt.shared-server: true), a remote
dolt_server_host, a server at the IPv6 loopback (::1, where bd's own
server never listens), or a local server managed outside bd
(dolt.auto-start: false, e.g. an orchestrator-shared sql-server) — pings
the configured endpoint via SQL and reports reachability, server version,
and database. While no server of bd's own is running, it does the same for
a local server bd does not start: one on a unix socket or behind a
credential command, or one that BEADS_DOLT_SERVER_PORT, BEADS_DOLT_PORT,
dolt_server_port or BEADS_DOLT_SERVER_MODE=1 declares externally managed.
The probe logs in as the configured user; it does not present a credential
command's token.

In proxied-server mode, reports the proxy (the endpoint every bd command
connects through) and the dolt backend behind it separately, read from the
proxy's own process records. Reporting starts nothing: a quiesced workspace
is shown as not running, and the next bd command launches it.

```
bd dolt status
```

#### bd dolt stop

Stop the dolt sql-server managed by beads for the current project.

This sends a graceful shutdown signal. The server will restart automatically
on the next bd command unless auto-start is disabled.

For a managed proxied server, --force can recover unverifiable or legacy
process records (both the proxy and its backend) only after each live process
executable is matched to bd or dolt and its command line ties it to this
workspace. In that recovery path, force still refuses to signal a process
whose executable identity cannot be matched to bd or dolt, or whose workspace
scope cannot be established.

```
bd dolt stop [flags]
```

**Flags:**

```
      --force   Force stop (proxied recovery still requires a bd/dolt executable match)
```

#### bd dolt test

Test the connection to the configured Dolt server.

This verifies that:
  1. The server is reachable at the configured host:port
  2. The connection can be established

Use this before switching to server mode to ensure the server is running.

```
bd dolt test
```

### bd forget

Remove a memory by its key.

Use 'bd memories' to see available keys.

Examples:
  bd forget dolt-phantoms
  bd forget auth-jwt

```
bd forget <key>
```

### bd hooks

Install, uninstall, or list git hooks for beads integration.

The hooks provide:
- pre-commit: Run chained hooks before commit
- post-merge: Run chained hooks after pull/merge
- pre-push: Run chained hooks before push
- post-checkout: Run chained hooks after branch checkout
- prepare-commit-msg: Add agent identity trailers for forensics

```
bd hooks [command]
```

#### bd hooks install

Install git hooks for beads integration.

By default, hooks are installed to .git/hooks/ in the current repository.
Use --beads to install to .beads/hooks/ (recommended for Dolt backend).
Use --shared to install to a versioned directory (.beads-hooks/) that can be
committed to git and shared with team members.

Hooks use section markers to coexist with existing hooks — any user content
outside the markers is preserved across installs and upgrades.

Installed hooks:
  - pre-commit: Run chained hooks before commit
  - post-merge: Run chained hooks after pull/merge
  - pre-push: Run chained hooks before push
  - post-checkout: Run chained hooks after branch checkout
  - prepare-commit-msg: Add agent identity trailers (for orchestrator agents)

```
bd hooks install [flags]
```

**Flags:**

```
      --beads    Install hooks to .beads/hooks/ (recommended for Dolt backend)
      --chain    No-op, kept for compatibility (existing hook content always runs alongside the bd section)
      --force    No-op, kept for compatibility (section markers always preserve non-bd content)
      --shared   Install hooks to .beads-hooks/ (versioned) instead of .git/hooks/
```

#### bd hooks list

Show the status of bd git hooks (installed, outdated, missing).

```
bd hooks list
```

#### bd hooks run

Execute the logic for a git hook. This command is typically called by
thin shim scripts installed in .git/hooks/.

Supported hooks:
  - pre-commit: Run chained hooks before commit
  - post-merge: Run chained hooks after pull/merge
  - pre-push: Run chained hooks before push
  - post-checkout: Run chained hooks after branch checkout
  - prepare-commit-msg: Add agent identity trailers for forensics

The thin shim keeps delegated hook logic in sync with the installed bd
version. Upgrading bd updates that delegated behavior. To adopt changes to the
shim's generated shell policy, refresh it with 'bd hooks install'.

```
bd hooks run <hook-name> [args...]
```

#### bd hooks uninstall

Remove bd git hooks from .git/hooks/ directory.

```
bd hooks uninstall
```

### bd human

Display a focused help menu showing only the most common commands.

bd has 70+ commands - many for AI agents, integrations, and advanced workflows.
This command shows the ~15 essential commands that human users need most often.

For the full command list, run: bd --help

SUBCOMMANDS:
  human list              List human-needed beads (issues with 'human' label; hides closed by default)
  human respond &lt;id&gt;      Respond to a human-needed bead (adds comment and closes)
  human dismiss &lt;id&gt;      Dismiss a human-needed bead permanently
  human stats             Show summary statistics for human-needed beads

```
bd human
bd human [command]
```

#### bd human dismiss

Dismiss a human-needed bead permanently without responding.

The issue is closed with a "Dismissed" reason and optional note.
The reason can be given as positional arguments or --reason.

Examples:
  bd human dismiss bd-123
  bd human dismiss bd-123 "No longer applicable"
  bd human dismiss bd-123 --reason "No longer applicable"

```
bd human dismiss <issue-id> [reason...] [flags]
```

**Flags:**

```
      --reason string   Reason for dismissal (optional)
```

#### bd human list

List issues labeled with 'human' tag.

These are issues that require human intervention or input. Every
human-labeled bead shows regardless of type (including gates and wisps).
By default closed, pinned, and other done/frozen beads are hidden; use
--status to select specific statuses, or --status=all to include every
status.

Examples:
  bd human list
  bd human list --status=closed
  bd human list --status=all
  bd human list --json

```
bd human list [flags]
```

**Flags:**

```
  -s, --status string   Filter by status (open, closed, etc.; comma-separated for multiple, 'all' for every status)
```

#### bd human respond

Respond to a human-needed bead by adding a comment and closing it.

The response is added as a comment and the issue is closed with reason "Responded".
The response text can be given as positional arguments, --response, --file, or --stdin.

Examples:
  bd human respond bd-123 "Use OAuth2 for authentication"
  bd human respond bd-123 -r "Approved, proceed with implementation"
  bd human respond bd-123 --file response.md
  echo "Approved" | bd human respond bd-123 --stdin

```
bd human respond <issue-id> [response...] [flags]
```

**Flags:**

```
      --file string       Read response text from file
  -r, --response string   Response text
      --stdin             Read response text from stdin
```

#### bd human stats

Display summary statistics for human-needed beads.

Shows counts for total, pending (open), responded (closed without dismiss),
and dismissed beads.

Example:
  bd human stats

```
bd human stats
```

### bd info

Display information about the current database.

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
  bd info --thanks

```
bd info [flags]
```

**Flags:**

```
      --schema      Include schema information in output
      --thanks      Show thank you page for contributors
      --whats-new   Show agent-relevant changes from recent versions
```

### bd init

Initialize bd in the current directory by creating a .beads/ directory
and its storage (a Dolt database by default). Optionally specify a custom issue prefix.

Dolt is the default and only supported storage backend, with full version
control (history, branching, sync).

Use --database to specify an existing server database name, overriding the
default prefix-based naming. This is useful when an external tool (e.g. an orchestrator)
has already created the database.

With --stealth: configures per-repository git settings for invisible beads usage:
  • .git/info/exclude to prevent beads files from being committed
  Perfect for personal use without affecting repo collaborators.
  To set up a specific AI tool, run: bd setup &lt;claude|cursor|aider|...&gt; --stealth

By default, beads uses an embedded Dolt engine (no external server needed).
Pass --server to use an external dolt sql-server instead. In server mode,
set connection details with --server-host, --server-port, and --server-user.
Password should be set via BEADS_DOLT_PASSWORD environment variable.

Auto-export is optional. When enabled, bd exports issues to
.beads/issues.jsonl after write commands (throttled to once per 60s). This is
for viewers (bv), interchange, and issue-level migration; not backup.
Cross-machine sync and backups use Dolt remotes/backups, not JSONL import/export.
To enable: bd config set export.auto true

Git origin with Dolt history: when no --remote or sync.remote is set and git
origin has Dolt history (refs/dolt/data), adopting it imports that remote's
issue history and identity. bd init asks once before adopting it; --yes
consents ahead of time. Without --yes, non-interactive and --json runs refuse.
--no-adopt (or BD_NO_REMOTE_ADOPT=1) never derives a remote from git origin.

Non-interactive mode (--non-interactive or BD_NON_INTERACTIVE=1):
  Skips all interactive prompts, using sensible defaults:
  • Role defaults to "maintainer" (override with --role)
  • Fork exclude auto-configured when fork detected
  • Auto-export left at default (disabled)
  • --contributor and --team flags are rejected (wizards require interaction)
  • Never consents to adopting git origin's Dolt history (pass --yes)
  Also auto-detected when stdin is not a terminal or CI=true is set.

```
bd init [flags]
```

**Flags:**

```
      --agents-file string                                Custom filename for agent instructions (default: AGENTS.md)
      --agents-profile string                             AGENTS.md profile: 'minimal' (default, pointer to bd prime) or 'full' (complete command reference)
      --agents-template string                            Path to custom AGENTS.md template (overrides embedded default)
      --backend string                                    Storage backend: dolt (default). Removed backends (postgres, mysql, sqlite) print migration guidance.
      --contributor                                       Run OSS contributor setup wizard
      --debug                                             Run the managed Dolt sql-server with --loglevel=debug and CPU profiling (--prof cpu). Persisted to config.yaml as dolt.debug. No effect on externally-managed servers.
      --destroy-token string                              Explicit confirmation token for destructive re-init in non-interactive mode (format: 'DESTROY-<prefix>')
      --discard-remote                                    Authorize discarding the configured remote's Dolt history when re-initializing. Requires --destroy-token in non-interactive mode; see 'bd help init-safety'.
      --external                                          Server is externally managed (skip server startup); use with --shared-server or --server
      --force                                             Deprecated alias for --reinit-local. Bypasses only the LOCAL data-safety guard; does NOT authorize remote divergence or recreating a missing server-mode database (see 'bd help init-safety').
      --from-jsonl                                        Import issues from configured import.path; refuses remote history unless --discard-remote authorizes replacement
      --init-if-missing                                   If the workspace is already initialized, skip init and exit 0 instead of failing (idempotent init for scaffolds)
      --no-adopt                                          Never derive a Dolt remote from git origin: no probe, no clone, no remote wiring (also BD_NO_REMOTE_ADOPT=1)
      --non-interactive                                   Skip all interactive prompts (auto-detected in CI or non-TTY environments)
  -p, --prefix string                                     Issue prefix (default: current directory name)
      --proxied-server                                    [EXPERIMENTAL] Use a per-workspace proxied dolt sql-server (proxy + child dolt) rooted at .beads/dolt
      --proxied-server-config-path string                 [EXPERIMENTAL] Absolute path to an existing dolt sql-server YAML config (proxied-server mode only). When set, bd uses this file instead of auto-generating one. Relative paths are rejected. Managed mode requires listener.host to be a numeric loopback IP (hostnames including localhost, non-loopback addresses, listener.socket, remotesapi, and cluster config are rejected); the same policy applies to BEADS_PROXIED_SERVER_CONFIG.
      --proxied-server-external-host string               [EXPERIMENTAL] Hostname or IP of an externally-managed dolt sql-server the proxy should front (proxied-server mode only). Mutually exclusive with --proxied-server-external-socket-path.
      --proxied-server-external-keep-alive duration       [EXPERIMENTAL] TCP keepalive period for the proxy→external connection. Zero uses the package default (30s).
      --proxied-server-external-port int                  [EXPERIMENTAL] TCP port of the externally-managed dolt sql-server (proxied-server mode only). Required when --proxied-server-external-host is set.
      --proxied-server-external-socket-path string        [EXPERIMENTAL] Absolute unix socket path of the externally-managed dolt sql-server (proxied-server mode only). Mutually exclusive with --proxied-server-external-host. Relative paths are rejected.
      --proxied-server-external-tls                       [EXPERIMENTAL] Require TLS when connecting to the externally-managed dolt sql-server (proxied-server mode only).
      --proxied-server-external-tls-ca-cert-path string   [EXPERIMENTAL] Absolute path to a CA certificate (PEM) used to verify the externally-managed dolt sql-server. Empty uses the system trust store. Relative paths are rejected.
      --proxied-server-external-tls-cert-path string      [EXPERIMENTAL] Absolute path to a client TLS certificate (for mTLS to the externally-managed dolt sql-server). Must be paired with --proxied-server-external-tls-key-path. Relative paths are rejected.
      --proxied-server-external-tls-key-path string       [EXPERIMENTAL] Absolute path to the client TLS private key (for mTLS to the externally-managed dolt sql-server). Must be paired with --proxied-server-external-tls-cert-path. Relative paths are rejected.
      --proxied-server-external-tls-server-name string    [EXPERIMENTAL] Server name to verify in the external dolt sql-server's TLS certificate. Defaults to the external host. Required with a unix socket unless --proxied-server-external-tls-skip-verify is set.
      --proxied-server-external-tls-skip-verify           [EXPERIMENTAL] Skip TLS certificate verification for the external dolt sql-server. Insecure; testing only.
      --proxied-server-external-user string               [EXPERIMENTAL] MySQL user for the externally-managed dolt sql-server (proxied-server mode only). Defaults to "root" when empty. Password is read at runtime from $BEADS_PROXIED_SERVER_EXTERNAL_PASSWORD and is never persisted to disk.
      --proxied-server-idle-timeout duration              [EXPERIMENTAL] Idle duration after which the proxy shuts down its loopback listener and backend (proxied-server mode only). Omit for the built-in default (30s); 0 keeps the proxy and backend alive indefinitely; a positive value sets the window.
      --proxied-server-log-path string                    [EXPERIMENTAL] Absolute path to the proxied dolt sql-server log file (proxied-server mode only). Default: <beadsDir>/dolt/server.log. Relative paths are rejected.
      --proxied-server-port int                           [EXPERIMENTAL] Fixed TCP port for the proxy's loopback listener (proxied-server mode only). Default 0 = an OS-assigned free port. Startup fails if the port is already in use.
      --proxied-server-root-path string                   [EXPERIMENTAL] Absolute directory holding the proxied dolt sql-server's lockfiles, pidfiles, and child .dolt repository (proxied-server mode only). Default: <beadsDir>/dolt. May not exist yet — bd will create it. Relative paths are rejected.
  -q, --quiet                                             Suppress output (quiet mode)
      --recreate-missing                                  Explicitly authorize creating a fresh, empty database when this project's configured server-mode database is missing or unreachable. Opt-in per invocation only; never implied by --force, config, or env (see 'bd help init-safety').
      --reinit-local                                      Re-initialize local .beads/ over existing local data. Does NOT authorize remote divergence (see --discard-remote) or recreating a missing server-mode database (see --recreate-missing).
      --remote string                                     Dolt remote URL to clone from and persist as sync.remote
      --role string                                       Set beads role without prompting: "maintainer" or "contributor"
      --server                                            Use external dolt sql-server instead of embedded engine
      --server-host string                                Dolt server host (default: 127.0.0.1)
      --server-port int                                   Dolt server port (default: 3307)
      --server-socket string                              Unix domain socket path (overrides host/port; pass '' to ignore an ambient BEADS_DOLT_SERVER_SOCKET and use TCP)
      --server-tls                                        Require TLS for the init-time Dolt server connection (overrides BEADS_DOLT_SERVER_TLS for this run; not persisted - set the env var or credentials file for later commands)
      --server-user string                                Dolt server MySQL user (default: root)
      --setup-exclude                                     Configure .git/info/exclude to keep beads files local (for forks)
      --shared-server                                     Enable shared Dolt server mode (all projects share one server at ~/.beads/shared-server/)
      --skip-agents                                       Skip AGENTS.md and Claude/Codex/Cursor setup generation
      --skip-hooks                                        Skip git hooks installation
      --stealth                                           Enable stealth mode: keep beads files out of git via .git/info/exclude (sets no-git-ops)
      --team                                              Run team workflow setup wizard
      --team-server                                       [EXPERIMENTAL] The shared database's schema is managed by beads-team-server (bts): bd never creates the database or runs schema migrations, only verifies the schema version (proxied-server mode only). Not related to --team.
  -y, --yes                                               Consent to adopting the Dolt history of a remote derived from git origin (never implied by --non-interactive or --json)
```

### bd kv

Commands for working with the beads key-value store.

The key-value store is useful for storing flags, environment variables,
or other user-defined data that persists across sessions.

Examples:
  bd kv set mykey myvalue    # Set a value
  bd kv get mykey            # Get a value
  bd kv clear mykey          # Delete a key
  bd kv list                 # List all key-value pairs

```
bd kv [command]
```

#### bd kv clear

Delete a key from the beads key-value store.

Examples:
  bd kv clear feature_flag
  bd kv clear api_endpoint

```
bd kv clear <key>
```

#### bd kv get

Get a value from the beads key-value store.

Examples:
  bd kv get feature_flag
  bd kv get api_endpoint

```
bd kv get <key>
```

#### bd kv list

List all key-value pairs in the beads key-value store.

With --prefix, list only the keys starting with that prefix. The filter is
pushed into SQL on stores that support it, so a scoped read of a large kv
store does not serialize the whole table.

Examples:
  bd kv list
  bd kv list --json
  bd kv list --prefix mail.dog. --json

```
bd kv list [flags]
```

**Flags:**

```
      --prefix string   list only keys starting with this prefix (filtered in SQL where supported)
```

#### bd kv set

Set a key-value pair in the beads key-value store.

This is useful for storing flags, environment variables, or other
user-defined data that persists across sessions.

Examples:
  bd kv set feature_flag true
  bd kv set api_endpoint https://api.example.com
  bd kv set max_retries 3

```
bd kv set <key> <value>
```

### bd memories

List all memories, or search by keyword.

Examples:
  bd memories              # list all memories
  bd memories dolt         # search for memories about dolt
  bd memories "race flag"  # search for a phrase

```
bd memories [search]
```

### bd migrate-personal

Identify issues you created in the project database and move them to your
personal planning repository (~/.beads-planning by default).

This is a one-time migration for contributors who created personal planning
issues before contributor routing was configured.

The command:
  1. Finds all issues in the project database created by your git identity
  2. Shows you the list and asks for confirmation
  3. Moves them to the planning repo configured in routing.contributor

EXAMPLES:
  bd migrate-personal        # Interactive: show list and prompt
  bd migrate-personal -y     # Non-interactive: skip confirmation

```
bd migrate-personal [flags]
```

**Flags:**

```
  -y, --yes   Skip confirmation prompt
```

### bd onboard

Display a minimal snippet to add to your agent instructions file for bd integration.

By default, the agent instructions file is AGENTS.md. Use 'bd init --agents-file'
to configure a different filename (e.g. BEADS.md).

This outputs a small (~10 line) snippet that points to 'bd prime' for full
workflow context. This is the same minimal profile that 'bd init' generates
by default. This approach:

  • Keeps your agent file lean (doesn't bloat with instructions)
  • bd prime provides dynamic, always-current workflow details
  • Hooks auto-inject bd prime at session start

For agents or environments that do not auto-inject hook output, use
'bd init --agents-profile=full' to embed the complete command reference.

```
bd onboard
```

### bd prime

Output essential Beads workflow context in AI-optimized markdown format.

Automatically detects if MCP server is active and adapts output:
- MCP mode: Brief workflow reminders (~50 tokens)
- CLI mode: Full command reference (~1-2k tokens)

Designed for Claude Code, Gemini CLI, and Codex SessionStart hooks to prevent
agents from forgetting bd workflow after context compaction.

Config options:
- no-git-ops: When true, outputs stealth mode (no git commands in session close protocol).
  Set via: bd config set no-git-ops true
  Useful when you want to control when commits happen manually.
- agent.profile: Explicit policy profile for git/commit authority wording
  (conservative | minimal | team-maintainer; default conservative).
  Set via: bd config set agent.profile team-maintainer
  Or per-session: BD_AGENT_PROFILE=team-maintainer (env var takes precedence).
  See docs/getting-started/ide-setup.md#policy-profiles for what each profile means.
- prime.disabled: When true, bd prime prints nothing, as it does outside a
  workspace (an empty envelope under --hook-json), whatever its other flags.
  For sessions whose host briefs the agent itself but that inherit a
  project's bd prime hook, such as an orchestrator's agent sessions.
  Set per-session: BD_PRIME_DISABLED=true. Or: bd config set prime.disabled true

	Workflow customization:
	- Place a PRIME.md file to override the default workflow text. Checked in this
	  order, once bd resolves a workspace (outside one, prime emits no content):
	  (1) .beads/PRIME.md relative to the current directory (the -C target
	      when -C is set);
	  (2) PRIME.md in the .beads directory bd resolves for this workspace
	      (honors $BEADS_DIR, which -C overrides; a redirected .beads is
	      followed);
	  (3) the global PRIME.md in bd's user config dir:
	      ~/.config/beads/ on Linux and macOS ($XDG_CONFIG_HOME/beads/ if set),
	      %AppData%\beads\ on Windows.
	- Persistent memories (from bd remember) are still appended so memory
	  injection keeps working under a custom template.
	- Use --export to dump the default content for customization.
	- Use --memories-only for hook contexts that should inject only persistent memories; this returns only the memories section even when a custom PRIME.md is present.
	- Use --no-memories to omit the persistent memories section (useful when the memories section is large and would dominate a context budget). --memories-only takes precedence if both are set.

Memory injection caps:
	Large memory sets can exceed what a session-start hook host will ingest,
	and hosts truncate silently. Cap what prime injects with --max-memories N
	and/or --max-memory-chars N (or the prime.max-memories /
	prime.max-memory-chars config keys; an explicit flag wins, and an explicit
	0 forces unlimited). Caps apply at whole-memory boundaries, at least one
	memory is always emitted, and a banner ahead of the entries reports how
	many were elided and how to browse the rest with bd memories.
	--max-memory-chars caps the total bytes of the injected memory entries;
	the section header and elision banner are excluded from the budget.

```
bd prime [flags]
```

**Flags:**

```
      --export                 Output default content (ignores PRIME.md override)
      --full                   Force full CLI output (ignore MCP detection)
      --hook-json              Wrap output in the SessionStart hook JSON envelope (Claude Code, Gemini CLI, Codex)
      --max-memories int       Cap injected persistent memories to N entries (0 = unlimited; falls back to the prime.max-memories config key)
      --max-memory-chars int   Cap the total bytes of injected memory entries, at whole-memory boundaries; section header and banner are not counted (0 = unlimited; falls back to the prime.max-memory-chars config key)
      --mcp                    Force MCP mode (minimal output)
      --memories-only          Output only persistent memories for compact hook contexts
      --no-memories            Omit the persistent memories section (ignored when --memories-only is set, which wins)
      --stealth                Stealth mode (no git operations, flush only)
```

### bd quickstart

Display a quick start guide showing common bd workflows and patterns.

```
bd quickstart
```

### bd recall

Retrieve the full content of a memory by its key.

Examples:
  bd recall dolt-phantoms
  bd recall auth-jwt

```
bd recall <key>
```

### bd remember

Store a memory that persists across sessions and account rotations.

Memories are injected at prime time (bd prime) so you have them
in every session without manual loading.

The positional arg is the memory CONTENT (the key is auto-generated from it
unless --key is given). As a convenience, if the arg is a bare key naming an
existing memory, it is RECALLED instead of stored (same as 'bd recall');
a bare key naming nothing is refused. Use --key to store slug-like content.

Corpus budget (opt-in, off by default): set the memories.budget-chars config
key to a byte ceiling for the whole memory corpus (sum of len(key)+len(content)).
A write that would cross it is refused, and --force overrides; a write that
lands at or above 80% of the budget warns. With the key unset nothing changes.
bd prime's --max-memory-chars also counts bytes, but of each memory as
injected, formatting included, so a budget equal to that cap does not
guarantee prime injects every memory; set the budget below it for that.

Examples:
  bd remember "always run tests with -race flag"
  bd remember "Dolt phantom DBs hide in three places" --key dolt-phantoms
  bd remember "auth module uses JWT not sessions" --key auth-jwt
  bd remember dolt-phantoms        # bare existing key: reads it (= bd recall)

```
bd remember "<insight>" [flags]
```

**Flags:**

```
      --force        Store even when the write would cross the memories.budget-chars corpus budget (no effect when the budget is unset)
      --key string   Explicit key for the memory (auto-generated from content if not set). If a memory with this key already exists, it will be updated in place
```

### bd remote

Manage personal HTTP and BDP services

```
bd remote [command]
```

#### bd remote add

Register a personal service without contacting it

```
bd remote add NAME URL [flags]
```

**Flags:**

```
      --protocol string   Select auto (default, v0 first), bdp or v0 on first use
```

#### bd remote default

Inspect, select or clear the user fallback

```
bd remote default [NAME] [flags]
```

**Flags:**

```
      --clear   Clear the selected default
```

#### bd remote list

List personal services

```
bd remote list
```

#### bd remote login

Verify and save a login for a remote service

```
bd remote login [NAME... | URL] [flags]
```

**Flags:**

```
      --all                 Select all registered remotes instead of the current destination
      --browser             Reserved, configure browser login in the helper
      --device              Reserved, configure device login in the helper
      --provider string     Authentication provider (see bd remote providers) (default "bearer")
      --token-env string    Read a BD_TOKEN_ variable on every request
      --token-file string   Read a private token file and save it in the OS keychain (or, without one, bd's private file store)
      --with-token          Read a token from stdin and save it in the OS keychain (or, without one, bd's private file store)
```

#### bd remote logout

Forget saved logins without removing remote registrations

```
bd remote logout [NAME... | URL] [flags]
```

**Flags:**

```
      --all      Select all registered remotes instead of the current destination
      --revoke   Request issuer revocation as well as local logout (unsupported by bearer)
```

#### bd remote providers

List available authentication providers

```
bd remote providers [NAME]
```

#### bd remote remove

Forget a personal service

```
bd remote remove NAME [flags]
```

**Flags:**

```
      --force   Clear all user and directory defaults naming this remote
```

#### bd remote show

Inspect a personal service

```
bd remote show NAME
```

#### bd remote status

Inspect a login or verify protected access

```
bd remote status [NAME] [flags]
```

**Flags:**

```
      --check   Verify protected access without prompting
```

#### bd remote whoami

Inspect saved logins (opaque bearer identity is unknown)

```
bd remote whoami [NAME... | URL] [flags]
```

**Flags:**

```
      --all   Select all registered remotes instead of the current destination
```

### bd setup

Setup integration files for AI editors and coding assistants.

Recipes define where beads workflow instructions are written. Built-in recipes
include cursor, claude, copilot, gemini, aider, factory, codex, mux, opencode, junie, kiro, windsurf, cody, and kilocode.

Examples:
  bd setup cursor          # Install Cursor IDE integration (rules + agent hooks)
  bd setup cursor --global # Install global Cursor hooks (~/.cursor/hooks.json)
  bd setup kiro            # Install Kiro steering guidance
  bd setup codex           # Install Codex skill + AGENTS.md guidance + native hooks
  bd setup codex --global  # Install global Codex skill + guidance + native hooks
  bd setup copilot         # Install Copilot CLI plugin + repository instructions
  bd setup mux --project   # Install Mux workspace layer (.mux/AGENTS.md)
  bd setup mux --global    # Install Mux global layer (~/.mux/AGENTS.md)
  bd setup mux --project --global  # Install both Mux layers
  bd setup --list          # Show all available recipes
  bd setup --print         # Print the template to stdout
  bd setup -o rules.md     # Write template to custom path
  bd setup --add myeditor .myeditor/rules.md  # Add custom recipe

Use 'bd setup &lt;recipe&gt; --check' to verify installation status.
Use 'bd setup &lt;recipe&gt; --remove' to uninstall.

```
bd setup [recipe] [flags]
```

**Flags:**

```
      --add string      Add a custom recipe with given name
      --check           Check if integration is installed
      --global          Install globally (claude/codex/cursor/mux; writes to ~/.claude/settings.json and ~/.claude/CLAUDE.md, $CODEX_HOME/AGENTS.md or ~/.codex/AGENTS.md, ~/.cursor/hooks.json, or ~/.mux/AGENTS.md)
      --list            List all available recipes
  -o, --output string   Write template to custom path
      --print           Print the template to stdout
      --project         Install for this project only (gemini/mux)
      --remove          Remove the integration
      --stealth         Use stealth mode (claude/gemini)
```

### bd where

Show the active beads database location, including redirect information.

	This command is useful for debugging when using redirects, to understand
	which beads workspace is actually being used.

Examples:
  bd where           # Show active beads location
  bd where --json    # Output in JSON format


```
bd where
```

## Maintenance:

### bd batch

Run multiple write operations in a single database transaction.

Commands are read from stdin (one per line) or from a file via -f/--file.
All operations execute inside a single dolt transaction: on any error the
whole batch is rolled back, otherwise it is committed with one DOLT_COMMIT.

This is intended for shell scripts that currently invoke 'bd' many times in
a loop, which causes severe write amplification on a dolt sql-server backed
by btrfs+compression. Batching collapses N invocations into one transaction
and one dolt commit.

Grammar (one command per line):
  close &lt;id&gt; [reason...]
  update &lt;id&gt; &lt;key&gt;=&lt;value&gt; [&lt;key&gt;=&lt;value&gt; ...]
  create &lt;type&gt; &lt;priority&gt; &lt;title...&gt;
  dep add &lt;from-id&gt; &lt;to-id&gt; [type]
  dep remove &lt;from-id&gt; &lt;to-id&gt;
  #comment  (blank lines and '# ...' comments are ignored)

Supported 'update' keys: status, priority, title, assignee, force
'assignee=', 'assignee=-' and a whitespace-only assignee clear the assignee.
Supported dependency types: see 'bd dep add --help' (default: blocks)

'force' is not a field. An update whose status moves the issue into closed
(or a configured done status) is refused when it still has open children or
a live blocker, the same as 'bd close'; 'force=true' overrides that refusal.
Because the batch is one transaction, an unforced refusal rolls back EVERY
operation in the batch, not just the offending line. Note the asymmetry with
'close &lt;id&gt;', which does not apply that policy at all.

Tokens are whitespace-separated. Double-quoted strings ("like this") may
contain spaces; use \" to embed a quote and \\ for a backslash.

Examples:
  # From a pipe
  bd list --status stale -q | awk '&#123;print "close",$1," stale"&#125;' | bd batch

  # From a file
  bd batch -f operations.txt

  # Inline
  printf 'close bd-1 done\nupdate bd-2 status=in_progress\n' | bd batch

On success, exits 0 and prints a summary (or JSON with --json). On any error,
rolls back the entire transaction and exits non-zero with the failing line.

NOTE: This is a narrow subset. Commands like 'show', 'list', 'ready', 'sync',
complex create flows, or any flag not listed above are NOT accepted. Use
normal 'bd' subcommands for interactive/read operations.

```
bd batch [flags]
```

**Flags:**

```
      --dry-run          Parse input and echo commands without executing
  -f, --file string      Read commands from file instead of stdin
  -m, --message string   DOLT_COMMIT message (default: 'bd: batch N ops by <actor>')
```

### bd compact

Squash Dolt commits older than N days into a single commit.

Recent commits (within the retention window) are preserved via cherry-pick.
This reduces Dolt storage overhead from auto-commit history while keeping
recent change tracking intact.

For semantic issue compaction (summarizing closed issues), use 'bd admin compact'.
For full history squash, use 'bd flatten'.

How it works:
  1. Identifies commits older than --days threshold
  2. Creates a squashed base commit from all old history, dated as the
     newest squashed commit
  3. Cherry-picks recent commits on top, keeping their original authors,
     committers and dates, so AS OF reads and dolt_history views at or
     after the newest squashed commit stay valid (an earlier time resolves
     to the initial commit)
  4. Swaps main branch to the compacted version
  5. Prunes remote-tracking refs (they would keep the old history alive;
     the next push or fetch re-creates them at the new tip)
  6. Runs a full Dolt GC (all storage generations) to reclaim the old history

Compact refuses, and changes nothing, when commit dates are out of history
order across the cutoff: a recent commit that comes at or before an old commit
in history is already part of the squashed base, and replaying it again could
change data. The error names both commits; --force does not override it, and
--dry-run reports the refusal. Before swapping main, compact also checks that
the replayed history holds the same committed data main held when compact read
its history, and aborts without resetting main if it does not. A write that
reaches main while compact runs is kept, not counted as a difference:
uncommitted changes stay pending, and a commit that lands meanwhile is kept in
one follow-up commit.

The GC pass is a full collection: Dolt storage is generational, and a default
GC never revisits data an earlier GC moved to the old generation. On any store
that has been GC'd before (bd gc, or a previous flatten or compact), only a
full collection reclaims the squashed history. A full GC can take minutes on
multi-gigabyte stores.

Examples:
  bd compact --dry-run               # Preview: show commit breakdown
  bd compact --force                 # Squash commits older than 30 days
  bd compact --days 7 --force        # Keep only last 7 days of history
  bd compact --days 90 --force       # Conservative: squash 90+ day old commits

```
bd compact [flags]
```

**Flags:**

```
      --days int   Keep commits newer than N days (default 30)
      --dry-run    Preview without making changes
  -f, --force      Confirm commit squash
```

### bd doctor

Sanity check the beads installation for the current directory or specified path.

This command checks:
  - If .beads/ directory exists
  - Database version and migration status
  - Schema compatibility (all required tables and columns present)
  - Whether using hash-based vs sequential IDs
  - If CLI version is current (checks GitHub releases)
  - If Claude plugin is current (when running in Claude Code)
  - File permissions
  - Circular dependencies
  - Git hooks (pre-commit, post-merge, pre-push)
  - .beads/.gitignore up to date
  - Metadata.json version tracking (LastBdVersion field)

Storage Availability:
  Full diagnostics, --perf, --deep, --server, --migration, and
  --check=validate currently require Dolt server mode. Embedded Dolt
  supports --check=artifacts, --check=conventions,
  --check=export, and --check=pollution. --check-health has a limited
  hook-health fallback.
  Unsupported combinations return a notice without changing storage.

Performance Mode (--perf):
  Run performance diagnostics on your database:
  - Times key operations (bd ready, bd list, bd show, etc.)
  - Collects system info (OS, arch, database stats)
  - Generates CPU profile for analysis
  - Outputs shareable report for bug reports

Export Mode (--output):
  Save diagnostics to a JSON file for historical analysis and bug reporting.
  Includes timestamp and platform info for tracking intermittent issues.

Specific Check Mode (--check):
  Run a specific check in detail. Available checks:
  - artifacts: Detect and optionally clean beads classic artifacts
    (SQLite files, cruft .beads dirs). Use with --clean. Does not
    check export coverage - see the export check.
  - conventions: Check for convention drift (lint warnings, stale
    issues, orphaned issues). Advisory only - warns, never blocks.
  - export: Compare in-scope store issue IDs against the passive export
    file's IDs (coverage only, not content equality). Reports missing
    IDs as a warning; read-only even with --fix/--clean. Refresh
    manually with: bd export -o &lt;resolved-path&gt;
  - pollution: Detect and optionally clean test issues from database
  - validate: Run focused data-integrity checks (duplicates, orphaned
    deps, test pollution, git conflicts). Use with --fix to auto-repair.

Deep Validation Mode (--deep):
  Validate full graph integrity. May be slow on large databases.
  Additional checks:
  - Parent consistency: All parent-child deps point to existing issues
  - Dependency integrity: All deps reference valid issues
  - Epic completeness: Find epics ready to close (all children closed as
    completed work; duplicate/wontfix/superseded closes do not count)
  - Agent bead integrity: Agent beads have valid state values
  - Mail thread integrity: Thread IDs reference existing issues
  - Molecule integrity: Molecules have valid parent-child structures

Server Mode (--server):
  Run health checks for Dolt server mode connections (bd-dolt.2.3):
  - Server reachable: Can connect to configured host:port?
  - Dolt version: Is it a Dolt server (not vanilla MySQL) at 2.6.0 or newer?
  - Database exists: Does the 'beads' database exist?
  - Schema compatible: Can query beads tables?
  - Connection pool: Pool health metrics

Legacy Dolt Migration Validation Mode (--migration):
  Retained for older SQLite-to-Dolt migration workflows and available only in
  Dolt server mode. It is not the migration path for removed backends
  (PostgreSQL, MySQL, SQLite); those fail closed with export/import guidance.
  Combine
  with --json for machine-parseable diagnostic output.

Agent Mode (--agent):
  Output diagnostics designed for AI agent consumption. Instead of terse
  pass/fail messages, each issue includes:
  - Observed state: what the system actually looks like
  - Expected state: what it should look like
  - Explanation: full prose context about the issue and why it matters
  - Commands: exact remediation commands to run
  - Source files: where in the codebase to investigate further
  - Severity: blocking (prevents operation), degraded (partial function),
    or advisory (informational only)
  ZFC-compliant: Go observes and reports, the agent decides and acts.
  Combine with --json for structured agent-facing output.

Suppressing Warnings:
  Suppress specific warnings by setting doctor.suppress.&lt;check-slug&gt; config:
    bd config set doctor.suppress.pending-migrations true
    bd config set doctor.suppress.git-hooks true
  Check names are converted to slugs: "Git Hooks" → "git-hooks".
  Only warnings are suppressed; errors and passing checks always show.
  To unsuppress: bd config unset doctor.suppress.&lt;slug&gt;

Examples:
  bd doctor              # Check current directory
  bd doctor /path/to/repo # Check specific repository
  bd doctor --json       # Machine-readable output
  bd doctor --agent      # Agent-facing diagnostic output
  bd doctor --agent --json  # Structured agent diagnostics (JSON)
  bd doctor --fix        # Automatically fix issues (with confirmation)
  bd doctor --fix --yes  # Automatically fix issues (no confirmation)
  bd doctor --fix -i     # Confirm each fix individually
  bd doctor --fix --fix-child-parent  # Also fix child→parent deps (opt-in)
  bd doctor --dry-run    # Preview what --fix would do without making changes
  bd doctor --perf       # Performance diagnostics
  bd doctor --output diagnostics.json  # Export diagnostics to file
  bd doctor --check=artifacts           # Show classic artifacts (JSONL, SQLite, cruft dirs)
  bd doctor --check=artifacts --clean  # Delete safe-to-delete artifacts (with confirmation)
  bd doctor --check=conventions        # Convention drift check (lint, stale, orphans)
  bd doctor --check=export             # Warn when the export file is missing store IDs
  bd doctor --check=pollution          # Show potential test issues
  bd doctor --check=pollution --clean  # Delete test issues (with confirmation)
  bd doctor --check=validate         # Data-integrity checks only
  bd doctor --check=validate --fix   # Auto-fix data-integrity issues
  bd doctor --deep             # Full graph integrity validation
  bd doctor --server           # Dolt server mode health checks
  bd doctor --migration=pre    # Legacy Dolt-server migration diagnostic
  bd doctor --migration=post   # Legacy Dolt-server completion diagnostic
  bd doctor --migration=pre --json  # Machine-parseable legacy diagnostic

```
bd doctor [path] [flags]
```

**Flags:**

```
      --agent                                   Agent-facing diagnostic mode: rich context for AI agents (ZFC-compliant)
      --check string                            Run specific check in detail (e.g., 'pollution')
      --check-health                            Quick health check for git hooks (silent on success)
      --clean                                   For pollution check: delete detected test issues
      --deep                                    Validate full graph integrity
      --dry-run                                 Preview fixes without making changes
      --fix                                     Automatically fix issues where possible
      --fix-child-parent                        Remove child→parent dependencies (opt-in)
  -i, --interactive                             Confirm each fix individually
      --migration string                        Run legacy Dolt-server migration diagnostics: 'pre' or 'post'
      --orchestrator                            Running in orchestrator multi-workspace mode (routes.jsonl is expected, higher duplicate tolerance)
      --orchestrator-duplicates-threshold int   Duplicate tolerance threshold for orchestrator mode (wisps are ephemeral) (default 1000)
  -o, --output string                           Export diagnostics to JSON file
      --perf                                    Run performance diagnostics and generate CPU profile
      --server                                  Run Dolt server mode health checks (connectivity, version, schema)
  -v, --verbose                                 Show all checks (default shows only warnings/errors)
  -y, --yes                                     Skip confirmation prompt (for non-interactive use)
```

### bd events

Read and manage the durable events journal (bd_events_journal).

The journal records every committed issue mutation as an ordered, replayable
row. Enable it with 'bd config set events-journal true' (or
BD_EVENTS_JOURNAL=1). Records are emitted only while it is enabled.

Retention is automatic: an enabled journal is bounded to the retention floors
(events-journal-retain-days / -rows, 7 days / 100k rows by default) without
anyone running a command. Disable both floors for an unbounded ledger, or
events-journal-auto-prune for manual control; 'bd events prune' remains for an
earlier, on-demand cut below the floors.

Coverage and scope:
  - Every mutation through bd's normal write paths (create, update, close,
    reopen, delete, claim, dependency add/remove, label add/remove, comment) is
    journaled in the same transaction as the change. Raw DML run through
    'bd sql' bypasses those paths and is NOT journaled — a known non-coverage.
  - The journal is per-branch working-set state (dolt_ignored): it records the
    mutations committed on the writer's active branch. Rows arrive by direct
    write, not by merge, so a consumer must read the journal on the same branch
    the writer commits to; a branch checkout or merge does not carry journal
    rows across branches.
  - For the same reason the journal is per REPLICA. 'bd dolt pull' and the
    changes a merge settles into this clone are not journaled: those rows
    arrived as data, not as local mutations, and nothing on this clone wrote
    them through the mutation seam. A consumer that mirrors a synced workspace
    must re-baseline (a fresh export or a full re-read) after a sync, because
    the journal describes only what THIS clone mutated.
    Each replica also has its OWN seq space, counted from its own first
    mutation. A checkpoint taken against one replica is meaningless against
    another — the same seq names a different record, and a seq above the other
    replica's head reads as "caught up" and stalls forever. Track a checkpoint
    per replica, and re-baseline rather than carry one across.
  - A few writes that happen while a store is being OPENED are unjournaled by
    design: schema migrations and the version reconciliation that runs before
    the workspace's configuration has been applied to the store. They touch
    schema and clone-local metadata, never a bead, so a replaying consumer has
    nothing to apply them to.
  - Dependency records are not symmetric, in two ways.
    Count: a dep_add is emitted for every accepted add, INCLUDING an idempotent
    same-type re-add that only refreshes the edge's metadata. The audit 'events'
    table deduplicates that case and writes nothing; the journal does not. Treat
    dep_add as an upsert of the edge, not as proof the edge is new. A dep_remove
    naming an edge that is already gone emits nothing at all.
    Payload: dep.metadata differs in provenance between the two ops. On dep_add
    it is the value being written, as the caller supplied it; on dep_remove it is
    the raw stored column read back just before the delete. The two can differ
    byte for byte while meaning the same thing, so compare parsed values.

Structural dependency edits — the ones bd wires up itself rather than a 'bd dep'
verb — write no audit event but DO journal, by design: a replaying consumer
needs the edge either way.

```
bd events [command]
```

#### bd events export

Print every events journal record from seq 1, in order, as JSON lines.

Equivalent to 'bd events tail --since 0'. Like tail, it FAILS rather than
present a pruned journal's surviving suffix as a complete history.

```
bd events export [flags]
```

**Flags:**

```
      --limit int   maximum number of records to return (0 = no limit)
```

#### bd events prune

Delete events journal records with seq less than --before.

Retention is already enforced automatically: after a mutating command commits,
and on a timer in 'bd serve', bd deletes everything the floors below do not
protect. This command is for an EARLIER, on-demand cut BELOW the floors — after
a consumer has durably processed a span you do not want to wait out. It cannot
cut deeper than the floors: shrinking the retained window itself means lowering
them. The journal is clone-local operational state, so pruning never affects
issue data.

Two retention floors compose onto --before and can only reduce what a prune
removes. They bound the automatic prune and this one identically:
  events-journal-retain-days   keep every row younger than N days (default 7)
  events-journal-retain-rows   always keep the newest N rows (default 100000)

Set BOTH floors to 0 for an unbounded ledger: automatic pruning then does
nothing, and this command becomes the only thing that deletes a record. To keep
the floors but own deletion yourself, set events-journal-auto-prune false.

Note the floors are time-based and count-based — they are NOT a consumer
watermark. They protect only the recent window; a consumer that has fallen
further behind than both floors allow will be pruned past and lose records.
Consumers are responsible for tracking their own watermark (the highest seq they
have durably processed) and for sizing the floors to the longest outage they
intend to survive. Pruned history cannot be recovered from the workspace — the
journal is the only local copy. Pruning frees rows, not disk: pair it with
'dolt gc' to reclaim the space, since the table is working-set (dolt_ignored)
state that ordinary Dolt commits never garbage-collect.

```
bd events prune [flags]
```

**Flags:**

```
      --before int   delete records with seq less than this value
```

#### bd events tail

Print events journal records with seq greater than --since, in order.

Each line is a JSON record:
  &#123;"seq":N,"ts":"...","op":"create|update|close|delete|dep_add|dep_remove|comment",
   "issue_id":"...","actor":"...","issue":&#123;...|null&#125;,"dep":&#123;"kind":..,"target":..,"metadata":..&#125;,"comment":&#123;...&#125;&#125;

Record contract (stable for external consumers):
  seq       int64   counter-assigned inside the mutation's transaction; gapless,
                    strictly increasing in commit order, never reused or reset
  ts        string  UTC insert time, stamped inside the committing transaction
  op        string  one of the seven ops above
  issue_id  string  the mutated issue's id
  actor     string  the acting identity that performed the mutation, as resolved
                    for the audit-events table (on a comment row: the comment's
                    author). A delete — and the dep_remove rows a cascading
                    delete produces — carries the identity that REQUESTED it;
                    a derived is_blocked update carries the actor of the
                    request that caused it. Empty (omitted) when no actor is
                    behind the row: no request at all (system maintenance:
                    pull, recompute-blocked, doctor --fix; system cleanup), a
                    request that named none (a served delete or sweep sent
                    without one), a delete through a storage call that takes
                    no actor (a local mol burn or mol squash, cook's proto
                    delete) and the rows it causes, a post-commit blocked
                    recheck settling writes by different actors, and rows
                    older than the column. Never user attribution when empty.
  issue     object  full issue state AFTER the mutation; null on delete
  dep       object  &#123;"kind","target","metadata"&#125; for dep_add / dep_remove; omitted otherwise
  comment   object  &#123;"id","author","text","created_at","source"&#125; for comment; omitted otherwise

Poll with the highest seq seen to consume new mutations incrementally, or pass
--follow to keep printing new records as they are committed (Ctrl-C to stop).

Retention boundary: if --since is below the oldest retained record — the prefix
you asked for was pruned — the read FAILS instead of silently skipping ahead or
returning an empty success. With --json the failure carries
&#123;"code":"events_journal_truncated","since":N,"floor":F,"head":H&#125;: floor is the
oldest seq still retained, head the highest ever assigned. Resume from floor-1
to continue with a known gap, or rebuild from a full export.

```
bd events tail [flags]
```

**Flags:**

```
      --exit-on-stdin-eof   with --follow, exit when stdin closes (for parent-process lifecycle tracking)
      --follow              keep printing new records as they are committed (Ctrl-C to stop)
      --limit int           maximum number of records to return (0 = no limit)
      --since int           return records with seq greater than this value
```

### bd flatten

Nuclear option: squash ALL Dolt commit history into a single commit.

This uses the Tim Sehn recipe:
  1. Create a new branch from the current state
  2. Soft-reset to the initial commit (preserving all data)
  3. Commit everything as a single snapshot
  4. Swap main branch to the new flattened branch
  5. Prune remote-tracking refs (they would keep the old history alive;
     the next push or fetch re-creates them at the new tip)
  6. Run a full Dolt GC (all storage generations) to reclaim the old history

The GC pass is a full collection: Dolt storage is generational, and a default
GC never revisits data an earlier GC moved to the old generation. On any store
that has been GC'd before (bd gc, or a previous flatten or compact), only a
full collection reclaims the squashed history. A full GC can take minutes on
multi-gigabyte stores.

Changes on main that are only in the working set stay pending. Staged
changes, and the rows of a commit that reaches main mid-flatten, are kept in
one preservation commit on the flattened history; the landed commit's own
hash and message are not.

If a run fails, bd flatten tries to return to main and delete its temporary
branch within 30 seconds; if that cleanup fails, the error names the branch
left behind. A failure after main has moved is not rolled back: main keeps
the flattened history and bd flatten stops before pruning and GC. Inspect
dolt_status, then commit what is staged with bd dolt commit when ready.

This is irreversible — all commit history is lost. The resulting history is
the initial commit plus one snapshot commit containing all current data, and
a preservation commit when changes reached main mid-flatten.

Use this when:
  - Your active database has grown very large
  - You don't need commit-level history (time travel)
  - You want to start fresh with minimal storage

Examples:
  bd flatten --dry-run               # Preview: show commit count and disk usage
  bd flatten --force                 # Actually squash all history
  bd flatten --force --json          # JSON output

```
bd flatten [flags]
```

**Flags:**

```
      --dry-run   Preview without making changes
  -f, --force     Confirm irreversible history squash
```

### bd gc

Full lifecycle garbage collection for standalone Beads databases.

Runs three phases in sequence:
  1. DECAY   — Delete closed issues older than N days (default 90), except
               those of a type the workspace's types.retained setting names
               (only bd prune/purge --retain-ids deletes those)
  2. COMPACT — Squash old Dolt commits into fewer commits (bd compact)
  3. GC      — Run Dolt garbage collection to reclaim disk space

Each phase can be skipped individually. Use --dry-run to preview all phases
without making changes.

Phase 3 runs Dolt's default, generational GC: it only examines data written
since the last GC. Data that survived an earlier GC lives in the old generation
and is never revisited, so on a long-lived store the space freed by decay may
not be reclaimed. Use --full to collect all generations (slower on large
stores).

Examples:
  bd gc                              # Full GC with defaults (90 day decay)
  bd gc --dry-run                    # Preview what would happen
  bd gc --older-than 30              # Decay issues closed 30+ days ago
  bd gc --skip-decay                 # Skip issue deletion, just compact+GC
  bd gc --skip-dolt                  # Skip Dolt GC, just decay+compact
  bd gc --full                       # Collect all storage generations
  bd gc --force                      # Skip confirmation prompt

```
bd gc [flags]
```

**Flags:**

```
      --dry-run          Preview without making changes
  -f, --force            Skip confirmation prompts
      --full             Run a full Dolt GC (all generations; slower, reclaims space default passes cannot)
      --older-than int   Delete closed issues older than N days (default 90)
      --skip-decay       Skip issue deletion phase
      --skip-dolt        Skip Dolt garbage collection phase
```

### bd migrate

Database migration and data transformation commands.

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


```
bd migrate [flags]
bd migrate [command]
```

**Flags:**

```
      --dry-run          Show what would be done without making changes
      --force            Bypass the remote-migrate gate as the single designated migrator (equivalent to BD_ALLOW_REMOTE_MIGRATE=1)
      --inspect          Show migration plan and database state for AI agent analysis
      --update-repo-id   Update repository ID (use after changing git remote)
      --yes              Auto-confirm prompts
```

#### bd migrate from-proxied-server-to-server

Switch a repo from proxied-server mode to server mode (bd init --server).

Both modes root their dolt sql-server at the same .beads/dolt directory, so this
only rewrites .beads/metadata.json (dolt_mode) and removes the proxied-server
sidecar — no Dolt data is copied or moved. Stop the running proxy first with
'bd dolt stop'.

Note: dolt_mode lives in the committed metadata.json, so this change propagates
to clones on the next push.

```
bd migrate from-proxied-server-to-server [flags]
```

**Flags:**

```
      --dry-run   Show what would be done without making changes
```

#### bd migrate from-proxied-server-to-shared-server

Switch a repo from proxied-server mode back to shared-server mode.

Only applies to a proxied-server repo rooted at the shared dolt directory
(~/.beads/shared-server/dolt) — the reverse of from-shared-server-to-proxied-server.
This rewrites .beads/metadata.json (dolt_mode), re-enables dolt.shared-server, and
removes the proxied-server sidecar; no Dolt data is copied or moved. Stop the
running proxy first with 'bd dolt stop'.

```
bd migrate from-proxied-server-to-shared-server [flags]
```

**Flags:**

```
      --dry-run   Show what would be done without making changes
```

#### bd migrate from-server-to-proxied-server

Switch a repo from server mode (bd init --server) to proxied-server mode.

Both modes root their dolt sql-server at the same .beads/dolt directory, so this
only rewrites .beads/metadata.json (dolt_mode) and writes the proxied-server
sidecar — no Dolt data is copied or moved. Stop the running server first with
'bd dolt stop'.

Note: dolt_mode lives in the committed metadata.json, so this change propagates
to clones on the next push.

```
bd migrate from-server-to-proxied-server [flags]
```

**Flags:**

```
      --dry-run                 Show what would be done without making changes
      --idle-timeout duration   Proxy idle timeout; omit for the 30s default, 0 for indefinite uptime
```

#### bd migrate from-shared-server-to-proxied-server

Switch a repo from shared-server mode to proxied-server mode.

The proxied server is rooted at the shared dolt directory
(~/.beads/shared-server/dolt), so no Dolt data is copied or moved; this rewrites
.beads/metadata.json (dolt_mode), turns off dolt.shared-server for this repo, and
writes the proxied-server sidecar. Stop the running shared server first with
'bd dolt stop' — note that stops it for every project sharing it.

```
bd migrate from-shared-server-to-proxied-server [flags]
```

**Flags:**

```
      --dry-run                 Show what would be done without making changes
      --idle-timeout duration   Proxy idle timeout; omit for the 30s default, 0 for indefinite uptime
```

#### bd migrate hooks

Analyze git hook files and sidecar artifacts for migration to marker-managed format.

Modes:
  --dry-run  Preview migration operations without changing files
  --apply    Apply migration operations

Examples:
  bd migrate hooks --dry-run
  bd migrate hooks --apply
  bd migrate hooks --apply --yes
  bd migrate hooks --dry-run --json

```
bd migrate hooks [path] [flags]
```

**Flags:**

```
      --apply     Apply planned hook migration changes
      --dry-run   Show what would be done without making changes
      --yes       Skip confirmation prompt for --apply
```

#### bd migrate issues

Move issues from one source repository to another with filtering and dependency preservation.

This command updates the source_repo field for selected issues, allowing you to:
- Move contributor planning issues to upstream repository
- Reorganize issues across multi-phase repositories
- Consolidate issues from multiple repos

Examples:
  # Preview migration from planning repo to current repo
  bd migrate-issues --from ~/.beads-planning --to . --dry-run

  # Move all open P1 bugs
  bd migrate-issues --from ~/repo1 --to ~/repo2 --priority 1 --type bug --status open

  # Move specific issues with their dependencies
  bd migrate-issues --from . --to ~/archive --id bd-abc --id bd-xyz --include closure

  # Move issues with label filter
  bd migrate-issues --from . --to ~/feature-work --label frontend --label urgent

```
bd migrate issues [flags]
```

**Flags:**

```
      --dry-run            Show plan without making changes
      --from string        Source repository (required)
      --id strings         Specific issue IDs to migrate (can specify multiple)
      --ids-file string    File containing issue IDs (one per line)
      --include string     Include dependencies: none/upstream/downstream/closure (default "none")
      --label strings      Filter by labels (can specify multiple)
      --priority int       Filter by priority (0-4) (default -1)
      --status string      Filter by status (open/closed/all)
      --strict             Fail on orphaned dependencies or missing repos
      --to string          Destination repository (required)
      --type string        Filter by issue type (bug/feature/task/epic/chore/decision)
      --within-from-only   Only include dependencies from source repo (default true)
      --yes                Skip confirmation prompt
```

#### bd migrate legacy-sqlite

Read an authenticated legacy SQLite database as JSONL

```
bd migrate legacy-sqlite --source-db PATH --output PATH|- [flags]
```

**Flags:**

```
      --output string      JSONL output path, or - for stdout
      --source-db string   Legacy SQLite database (read-only)
```

#### bd migrate schema

Apply pending schema migrations idempotently.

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
  bd migrate schema --json

```
bd migrate schema [flags]
```

**Flags:**

```
      --force   Bypass the remote-migrate gate as the single designated migrator, as BD_ALLOW_REMOTE_MIGRATE=1 does; in proxied-server mode, also the opt-in past this command's refusal, which BD_ALLOW_REMOTE_MIGRATE=1 does not give
```

#### bd migrate sync

Configure separate branch workflow for multi-clone setups.

This sets the sync.branch config value so that issue data is committed
to a dedicated branch, keeping your main branch clean.

Example:
  bd migrate sync beads-sync

```
bd migrate sync <branch> [flags]
```

**Flags:**

```
      --dry-run   Show what would be done without making changes
```

### bd ping

Lightweight health check that confirms bd can reach its database.

Steps:
  1. Resolve the .beads workspace
  2. Open the store (embedded or server)
  3. Run a trivial query (one issue row; a remote backend reads its
     authenticated server context instead)
  4. Report timing

Exit 0 on success, exit 1 on failure.

Examples:
  bd ping              # Quick connectivity check
  bd ping --json       # Structured output for automation

```
bd ping
```

### bd preflight

Display a checklist of common pre-PR checks for contributors.

This command helps catch common issues before pushing to CI:
- Tests not run locally
- Lint errors
- Unformatted Go files
- .beads/issues.jsonl pollution
- Stale nix vendorHash
- Version mismatches

Examples:
  bd preflight              # Show checklist
  bd preflight --check      # Run checks automatically
  bd preflight --check --json  # JSON output for programmatic use
  bd preflight --check --skip-lint  # Explicitly skip lint check


```
bd preflight [flags]
```

**Flags:**

```
      --check       Run checks automatically
      --fix         Auto-fix issues where possible (vendorHash)
      --skip-lint   Skip lint check explicitly
```

### bd prune

Permanently delete closed non-ephemeral beads and their associated data.

Use this to trim closed regular beads (tasks, features, bugs, chores, etc.)
that are no longer useful. The common case is a long-lived repo where
closed work has piled up and is bloating auto-export or slowing queries.

Requires --older-than or --pattern. The flag is a safety gate — without
it, a muscle-memory `--force` could wipe every closed bead in the repo.
Use `--pattern '*'` if you really do want to sweep everything closed.

Deletes: issues, dependencies, labels, events, and comments for matching beads.
Skips: pinned beads (protected), open/in-progress beads, and ephemeral beads.

Also skips closed beads whose ID appears in the description, notes, or
comments of any open / in-progress bead. This protects ADR / decision /
verification trails that downstream beads still cite. Use
--ignore-references to override (e.g., when bulk-decommissioning a
retired label across the rig).

Also skips closed beads a live bead still depends on through a parent-child,
tracks or blocks edge: a closed epic whose child is still open, a closed bead
a live convoy tracks, a closed blocker of a live bead. Live means any status
that is not done. When any are held back, --json reports the count as
live_dependent_skipped. --ignore-references does not turn this off; to remove
such a bead on purpose use `bd delete`.

To delete closed ephemeral beads (wisps, transient molecules) use
`bd purge` instead.

--retain-ids retires every id the sweep deletes: a permanent tombstone (the id
and its closed_at) is written in the same transaction, and from then on a
create naming that id is refused (code idempotency_expired) and an import
skips it. Use it when ids are idempotency keys that must never run twice.
Tombstones are permanent.

Without --retain-ids, closed beads whose type the workspace's types.retained
setting names are skipped and reported (retention_required under --json):
their ids are idempotency keys, so only a retaining sweep may delete them.

For full Dolt storage reclaim after deleting many rows, follow with `bd flatten`
so history can be collapsed and old chunks can be garbage-collected.

EXAMPLES:
  bd prune --older-than 30d              # Preview closed beads &gt;30d old
  bd prune --older-than 30d --force      # Delete them
  bd prune --older-than 90d --dry-run    # Detailed preview with stats
  bd prune --pattern "*" --force         # Delete all closed regular beads
  bd prune --pattern "gm-temp-*" --force # Scope to a pattern

```
bd prune [flags]
```

**Flags:**

```
      --dry-run             Preview what would be pruned with stats
  -f, --force               Actually prune (without this, shows preview)
      --ignore-references   Delete closed beads even when referenced by open beads (use with care; see --help for details)
      --older-than string   Only prune beads closed more than N ago (e.g., 30d, 2w, 60, 36h)
      --pattern string      Only prune beads matching ID glob pattern (e.g., 'gm-old-*')
      --retain-ids          Retire every pruned id with a permanent tombstone so it can never be created again (see --help)
```

### bd purge

Permanently delete closed ephemeral beads and their associated data.

Closed ephemeral beads (wisps, transient molecules) accumulate rapidly and
have no value once closed. This command removes them to reclaim storage.

Deletes: issues, dependencies, labels, events, and comments for matching beads.
Skips: pinned beads, and closed beads a live bead still depends on through a
parent-child, tracks or blocks edge (a closed molecule root whose step is open,
a closed bead a live convoy tracks). Live means any status that is not done.
Without --retain-ids it also skips beads whose type the workspace's
types.retained setting names (their ids are idempotency keys); --json reports
them as retention_required.

--wisps-plane selects by storage plane instead: every closed row stored in the
wisps table, including --no-history beads, which the default ephemeral
selection leaves to `bd prune`. It reaches durable-tier rows, so it requires
--older-than or --pattern, like `bd prune`.

--limit N caps one run at N beads, oldest-closed first, so a large backlog can
be drained in bounded transactions; --json then reports "remaining" and
"has_more". Loop while has_more is true.

--older-than takes days (7, 7d), weeks (2w) or a duration with hour precision
(36h, 168h, 90m).

--retain-ids retires every id the sweep deletes: a permanent tombstone (the id
and its closed_at) is written in the same transaction, and from then on a
create naming that id is refused (code idempotency_expired) and an import
skips it. Use it when ids are idempotency keys that must never run twice.
Tombstones are permanent.

To delete closed non-ephemeral beads (regular tasks, features, bugs, etc.)
use `bd prune` instead.

For full Dolt storage reclaim after deleting many rows, follow with `bd flatten`
so history can be collapsed and old chunks can be garbage-collected.

EXAMPLES:
  bd purge                           # Preview what would be purged
  bd purge --force                   # Delete all closed ephemeral beads
  bd purge --older-than 7d --force   # Only purge items closed 7+ days ago
  bd purge --pattern "*-wisp-*"      # Only purge matching ID pattern
  bd purge --older-than 36h --force  # Hour precision: closed 36+ hours ago
  bd purge --wisps-plane --older-than 168h --force
                                     # Every closed wisps-table row, incl. no-history
  bd purge --dry-run                 # Detailed preview with stats

```
bd purge [flags]
```

**Flags:**

```
      --dry-run             Preview what would be purged with stats
  -f, --force               Actually purge (without this, shows preview)
      --limit int           Purge at most N beads this run, oldest-closed first (0 = no limit); --json reports remaining/has_more
      --older-than string   Only purge beads closed more than N ago (e.g., 7d, 2w, 30, 36h)
      --pattern string      Only purge beads matching ID glob pattern (e.g., *-wisp-*)
      --retain-ids          Retire every purged id with a permanent tombstone so it can never be created again (see --help)
      --wisps-plane         Select every closed row in the wisps table, including --no-history beads (requires --older-than or --pattern)
```

### bd recompute-blocked

Recompute the denormalized is_blocked flag for every issue and wisp.

is_blocked is derived from the dependency graph and maintained automatically by
local writes and by a post-pull recompute scoped to what the merge changed. If
that scoped recompute is skipped — a recompute that failed after its merge
committed, or a conflicted pull resolved by hand — the flag can go stale, and a
later pull that merges nothing will not refresh it (bd-6dnrw.37). 'bd ready'
trusts the flag, so stale values silently hide ready work or surface blocked
work.

This command runs the full recompute unconditionally and commits the result.
It is idempotent: on a consistent database it changes nothing. Works in every
storage mode — embedded, server, and proxied-server (unlike 'bd doctor', which
is server-mode only).

A row that depends on a wisp this database has no row for, and has no blocker
it can see, keeps the flag it has: wisps are not synced, so a clone cannot
tell whether that wisp is still open where it lives. The command reports how
many rows it left that way (rows_abstained); they are not corrections and not
errors.

On a workspace connected to a bd serve backend ('bd connect') it is a no-op
that exits 0: the server maintains is_blocked on every write, and the column
lives in the server's database, so the repair is run there, by the server's
operator. --json then reports
&#123;"rows_corrected": 0, "rows_abstained": 0, "maintained_by": "server"&#125;.

Examples:
  bd recompute-blocked          # Repair stale is_blocked flags
  bd recompute-blocked --json   # Machine-parseable &#123;"rows_corrected": N, "rows_abstained": M&#125;

```
bd recompute-blocked
```

### bd rename-prefix

Rename the issue prefix for all issues in the database.
This will update all issue IDs and all text references across all fields.

USE CASES:
- Shortening long prefixes (e.g., 'knowledge-work-' → 'kw-')
- Rebranding project naming conventions
- Consolidating multiple prefixes after database corruption
- Migrating to team naming standards

Prefix validation rules:
- Allowed characters: lowercase letters, numbers, hyphens
- Must start with a letter
- Must end with a hyphen (e.g., 'kw-', 'work-')
- Cannot be empty or just a hyphen

Multiple prefix detection and repair:
If issues have multiple prefixes (corrupted database), use --repair to consolidate them.
The --repair flag will rename all issues with incorrect prefixes to the new prefix,
preserving issues that already have the correct prefix. Each renamed issue keeps
its suffix (taxdb-u6ch -&gt; mtg-u6ch, cre-db-c2a.3 -&gt; mtg-c2a.3); source IDs are
split by issue_prefix, allowed_prefixes and the prefixes found on the rows. When
a family's root is already live, claimed by another family or retired, the whole
family moves to one new hash root (mtg-&lt;8 hex&gt;) and the move is reported.
Text references are rewritten only inside the renamed issues. Dependencies
follow the renames. An edge between two prefixes is re-pointed by removing
and re-adding it, so it records the repair's actor and time; one that storage
refuses to re-add is left as it was and reported.

Changing the prefix for new issues only:
--mint-only makes new issues use the new prefix and leaves every existing ID
and text reference as it is. The old prefix is added to allowed_prefixes, so
explicit --id values and children of existing issues keep working. A
dependency between an old-prefix and a new-prefix issue does not block: it is
stored as a reference to another repository, which bd ready ignores. A later
--repair consolidates the prefixes and re-points those dependencies.

EXAMPLES:
  bd rename-prefix kw-                # Rename from 'knowledge-work-' to 'kw-'
  bd rename-prefix mtg- --repair      # Consolidate multiple prefixes into 'mtg-'
  bd rename-prefix team- --dry-run    # Preview changes without applying
  bd rename-prefix kb- --mint-only    # New issues get 'kb-'; existing IDs stay

NOTE: This is a rare operation. Most users never need this command.

```
bd rename-prefix <new-prefix> [flags]
```

**Flags:**

```
      --dry-run     Preview changes without applying them
      --mint-only   Mint new issues under the new prefix; keep existing IDs and accept the old prefix
      --repair      Repair database with multiple prefixes by consolidating them
```

### bd rules

Audit and compact Claude rules

```
bd rules [command]
```

#### bd rules audit

Scan rules for contradictions and merge opportunities

```
bd rules audit [flags]
```

**Flags:**

```
      --path string       Path to rules directory (default ".claude/rules/")
      --threshold float   Jaccard similarity threshold (default 0.6)
```

#### bd rules compact

Merge related rules into composites.

A composite keeps only the **Do:** and **Don't:** lines of its sources, plus a
"Source rules:" line naming them. Any other prose is not carried over: the
preview lists every dropped line by source. A rule with no **Do:** or **Don't:**
lines is skipped by --auto and refused by --group.

Without --force, compact only previews: it prints the composite, the dropped
lines, and the files it would back up and delete, and writes nothing. --force
is the consent to apply. It writes the composite, copies each source to
&lt;name&gt;.md.backup, and only then deletes the sources. Backups are not rules,
so audit ignores them.

Compact refuses a group whose composite or any backup path already exists,
including one of its own sources; nothing is written for that group. If a
backup or delete fails, the error names what was written, backed up and
deleted, and every backup is kept.

To undo a merge, delete the composite, then rename each &lt;name&gt;.md.backup back
to &lt;name&gt;.md (a source that was not deleted still has its original name).

Examples:
  bd rules compact --auto                    # Preview the audit's suggested merges
  bd rules compact --auto --force            # Apply them
  bd rules compact --group alpha,beta --force

```
bd rules compact [flags]
```

**Flags:**

```
      --auto            Use audit suggestions to select merge groups
      --dry-run         Preview without applying (the default without --force)
      --force           Write the composite and delete the source files (without this flag, shows preview)
      --group strings   Rule names to merge
      --path string     Path to rules directory (default ".claude/rules/")
```

### bd sql

Execute a raw SQL query against the underlying database (Dolt).

Useful for debugging, maintenance, and working around bugs in higher-level commands.

Examples:
  bd sql 'SELECT COUNT(*) FROM issues'
  bd sql 'SELECT id, title FROM issues WHERE status = "open" LIMIT 5'
  bd sql 'DELETE FROM dirty_issues WHERE issue_id = "bd-abc123"'
  bd sql --csv 'SELECT id, title, status FROM issues'

The query is passed directly to the database. Reads (SELECT, WITH ... SELECT,
SHOW, EXPLAIN) return results as a table (or JSON/CSV with --json/--csv). Writes
(INSERT, UPDATE, DELETE, DDL) report the number of rows affected. Statements
that may both write and return rows, such as CALL, are committed and print any
rows they return (or "OK").

In proxied-server mode, multiple statements separated by ';' run as a single
committed batch and report "OK", and --database runs the query against a
different server database (equivalent to a session USE) without changing the
project's configured database. A --database that holds another beads project
is refused with PROJECT IDENTITY MISMATCH before any statement runs; a database
with no beads project identity (such as a non-beads database) is allowed. Set
BEADS_SKIP_IDENTITY_CHECK=1 to reach another beads project deliberately.
Team-server workspaces always check identity, and the variable does not relax
that check.

WARNING: Direct database access bypasses the storage layer. Use with caution.

```
bd sql <query> [flags]
```

**Flags:**

```
      --csv   Output results in CSV format
```

### bd upgrade

Commands for checking bd version upgrades and reviewing changes.

The upgrade command helps you stay aware of bd version changes:
  - bd upgrade status: Check if bd version changed since last use
  - bd upgrade review: Show what's new since your last version
  - bd upgrade ack: Acknowledge the current version

Version tracking is automatic - bd updates metadata.json on every run.

```
bd upgrade [command]
```

#### bd upgrade ack

Mark the current bd version as acknowledged.

This updates metadata.json to record that you've seen the current
version. Mainly useful after reviewing upgrade changes to suppress
future upgrade notifications.

Note: Version tracking happens automatically, so you don't need to
run this command unless you want to explicitly mark acknowledgement.

Examples:
  bd upgrade ack
  bd upgrade ack --json

```
bd upgrade ack
```

#### bd upgrade review

Show what's new in bd since the last version you used.

Unlike 'bd info --whats-new' which shows the last 3 versions,
this command shows ALL changes since your specific last version.

If you're upgrading from an old version, you'll see the complete
changelog of everything that changed since then.

Examples:
  bd upgrade review
  bd upgrade review --json

```
bd upgrade review
```

#### bd upgrade status

Check if bd has been upgraded since you last used it.

This command uses the version tracking that happens automatically
at startup to detect if bd was upgraded.

Examples:
  bd upgrade status
  bd upgrade status --json

```
bd upgrade status
```

### bd worktree

Manage git worktrees with proper beads configuration.

Worktrees allow multiple working directories sharing the same git repository,
enabling parallel development (e.g., multiple agents or features).

Worktrees automatically share the same beads database as the main repository
via git common directory discovery — no manual redirect configuration needed.

Examples:
  bd worktree create feature-auth           # Create worktree
  bd worktree create bugfix --branch fix-1  # Create with specific branch name
  bd worktree list                          # List all worktrees
  bd worktree remove feature-auth           # Remove worktree (with safety checks)
  bd worktree info                          # Show info about current worktree

```
bd worktree [command]
```

#### bd worktree create

Create a git worktree for parallel development.

This command:
1. Creates a git worktree at ./&lt;name&gt; (or specified path)
2. Adds the worktree path to .gitignore (if inside repo root)

The worktree automatically shares the same beads database as the main
repository via git common directory discovery — no redirect file needed.

Examples:
  bd worktree create feature-auth           # Create at ./feature-auth
  bd worktree create bugfix --branch fix-1  # Create with branch name
  bd worktree create ../agents/worker-1     # Create at relative path

```
bd worktree create <name> [--branch=<branch>] [flags]
```

**Flags:**

```
      --branch string   Branch name for the worktree (default: same as name)
```

#### bd worktree info

Show information about the current worktree.

If the current directory is in a git worktree, shows:
- Worktree path and name
- Branch
- Beads configuration (redirect or main)
- Main repository location

Examples:
  bd worktree info          # Show current worktree info
  bd worktree info --json   # JSON output

```
bd worktree info
```

#### bd worktree list

List all git worktrees and their beads configuration state.

Shows each worktree with:
- Name (directory name)
- Path (full path)
- Branch
- Beads state: "redirect" (uses shared db), "shared" (is main), "none" (no beads)

Examples:
  bd worktree list          # List all worktrees
  bd worktree list --json   # JSON output

```
bd worktree list
```

#### bd worktree remove

Remove a registered git worktree with fail-closed safety checks.

Without --force, the target must be clean and its pinned HEAD must be contained
in either the configured upstream or the single comparator selected by
--merged-into. Comparators may be full refs, unambiguous short ref names, or
full commit object IDs. Revision expressions and worktree-local pseudorefs such
as HEAD and ORIG_HEAD are rejected.

--force skips cleanliness and containment requirements, but it does not skip
registered-identity and concurrent-change checks. --force and --merged-into
are mutually exclusive, and each flag may be specified at most once.

Worktree removal and .gitignore cleanup are not atomic. If removal succeeds but
cleanup fails, this command returns an error that explicitly reports the
worktree as removed; it does not claim or attempt a rollback.

Examples:
  bd worktree remove feature-auth                    # Check the configured upstream
  bd worktree remove feature-auth --merged-into main # Check containment in main
  bd worktree remove feature-auth --force            # Skip clean/containment checks

```
bd worktree remove <name> [flags]
```

**Flags:**

```
      --force                Skip cleanliness and containment checks
      --merged-into string   Require worktree HEAD to be contained in this ref
```

## Integrations & Advanced:

### bd admin

Administrative commands for beads database maintenance.

These commands are for advanced users and should be used carefully:
  cleanup   Delete closed issues (issue lifecycle)
  compact   Compact old closed issues to save space (storage optimization)
  reset     Remove all beads data and configuration (full reset)

For routine maintenance, prefer 'bd doctor --fix' which handles common repairs
automatically. Use these admin commands for targeted database operations.

```
bd admin [command]
```

#### bd admin cleanup

Delete closed issues to reduce database size.

This command permanently removes closed issues from the database.

NOTE: This command only manages issue lifecycle (closed -&gt; deleted). For general
health checks and automatic repairs, use 'bd doctor --fix' instead.

By default, deletes ALL closed issues. Use --older-than to only delete
issues closed before a certain date.

EXAMPLES:
  bd admin cleanup --force                          # Delete all closed issues
  bd admin cleanup --older-than 30 --force          # Only issues closed 30+ days ago
  bd admin cleanup --ephemeral --force              # Only closed wisps (transient molecules)
  bd admin cleanup --dry-run                        # Preview what would be deleted

SAFETY:
- Requires --force flag to actually delete (unless --dry-run)
- Skips pinned issues, and issues of a type the workspace's types.retained
  setting names (their ids are idempotency keys; only bd prune/purge
  --retain-ids deletes them); --json reports the latter as retention_required
- Supports --cascade, which also deletes
  parent-child descendants; other dependents survive (refused while
  types.retained names a type, since a cascade could reach a retained issue)
- Shows preview of what will be deleted
- Use --json for programmatic output

SEE ALSO:
  bd doctor --fix    Automatic health checks and repairs (recommended for routine maintenance)
  bd admin compact   Compact old closed issues to save space

```
bd admin cleanup [flags]
```

**Flags:**

```
      --cascade          Also delete parent-child descendants; other dependents survive
      --dry-run          Preview what would be deleted without making changes
      --ephemeral        Only delete closed wisps (transient molecules)
  -f, --force            Actually delete (without this flag, shows error)
      --older-than int   Only delete issues closed more than N days ago (0 = all closed issues)
```

#### bd admin compact

Compact old closed issues using semantic summarization.

Compaction reduces database size by summarizing closed issues that are no longer
actively referenced. This is permanent graceful decay - original content is discarded.

Modes:
  - Analyze: Export candidates for agent review (no API key needed)
  - Apply: Accept agent-provided summary (no API key needed)
  - Auto: AI-powered compaction (requires ANTHROPIC_API_KEY, MINIMAX_API_KEY, or ai.api_key)
  - Dolt: Run Dolt garbage collection (for Dolt-backend repositories)

Tiers:
  - Tier 1: Semantic compression (30 days closed, 70% reduction)
  - Tier 2: Ultra compression (90 days closed) - planned, not yet implemented

Dolt Garbage Collection:
  With auto-commit per mutation, Dolt commit history grows over time. Use
  --dolt to run Dolt garbage collection and reclaim disk space.

  --dolt: Run Dolt GC on the active database to free disk space.
          This removes unreachable commits and compacts storage.

Examples:
  # Dolt garbage collection
  bd compact --dolt                        # Run Dolt GC
  bd compact --dolt --dry-run              # Preview without running GC

  # Agent-driven workflow (recommended)
  bd compact --analyze --json              # Get candidates with full content
  bd compact --apply --id bd-42 --summary summary.txt
  bd compact --apply --id bd-42 --summary - &lt; summary.txt

  # AI-powered workflow
  bd compact --auto --dry-run              # Preview candidates
  bd compact --auto --all                  # Compact all eligible issues
  bd compact --auto --id bd-42             # Compact specific issue
  MINIMAX_API_KEY=... bd compact --auto --all

  # Statistics
  bd compact --stats                       # Show statistics


```
bd admin compact [flags]
```

**Flags:**

```
      --actor string     Actor name for audit trail (default "agent")
      --all              Process all candidates
      --analyze          Analyze mode: export candidates for agent review
      --apply            Apply mode: accept agent-provided summary
      --auto             Auto mode: AI-powered compaction
      --batch-size int   Issues per batch (default 10)
      --dolt             Dolt mode: run Dolt garbage collection on the active database
      --dry-run          Preview without compacting
      --force            Force compact (bypass checks, requires --id)
      --id string        Compact specific issue
      --limit int        Limit number of candidates (0 = no limit)
      --stats            Show compaction statistics
      --summary string   Path to summary file (use '-' for stdin)
      --tier int         Compaction tier (only tier 1 is implemented) (default 1)
      --workers int      Parallel workers (default 5)
```

#### bd admin reset

Reset beads to an uninitialized state, removing all local data.

This command removes:
  - The .beads directory (database, JSONL, config)
  - Git hooks installed by bd
  - Sync branch worktrees

By default, shows what would be deleted (dry-run mode).
Use --force to actually perform the reset.

Examples:
  bd reset              # Show what would be deleted
  bd reset --force      # Actually delete everything

```
bd admin reset [flags]
```

**Flags:**

```
      --force   Actually perform the reset (required)
```

### bd asbuilt

Experimental: bd's as-built v0 operations on the BDP service this workspace
is connected to (bd connect &lt;url&gt; --protocol bdp), as a command tree built
from the service's own reflection (sys/packages/stdlib/reflect), with no
other metadata.

asbuilt is a binding: a client-side name for the package authority of bd's
v0 operations. Each member's name is a command under it, and running one
calls sys/packages/asbuilt/&lt;memberName&gt;: bd asbuilt getIssue calls
sys/packages/asbuilt/getIssue. A member name with "/" in it nests a
command per segment. Command names match in any case (getissue, getIssue);
help lists them as the service spells them.

Each parameter is a flag, --&lt;name&gt; &lt;value&gt;, sent as a string; an array
parameter is a repeatable flag, sent as an array of strings.
A required parameter can also be given positionally, in declaration order.
Running an operation is bd call &lt;operation&gt; with those arguments: the same
output and the same exit status.

The tree is read from the service every time; nothing is cached. A service
that takes no calls or has no reflection has no tree, and bd asbuilt exits 3.
bd stdlib reflect prints the reflection itself.

Examples:
  bd asbuilt --help
  bd asbuilt getissue bd-a1b


```
bd asbuilt [<operation>...] [args] [--<parameter> <value>...]
```

### bd bdp

Experimental: the BDP primitives, one command each, as the BDP CLI specifies
them (bdp-cli.md in gastownhall/bdp). Each command sends only its primitive
to the BDP service and prints the service's answer, so it works against any
BDP scope, not only bd serve.

The target is --scope &lt;url&gt; when given, otherwise the BDP service this
workspace is connected to (bd connect &lt;url&gt; --protocol bdp).

Reads: get (alias show), list, revisions. Writes: create, put, update (alias patch),
delete. Operations and channels: call and pull, which bd call and bd pull
are the top-level aliases of.

Output (--output-mode): text (the default: a table for a list, a property
view for one resource), json (pretty) or raw (compact JSON). --json is raw.
Change the default with the bdp.output-mode setting: for every workspace,
'output-mode: json' under 'bdp:' in ~/.config/bd/config.yaml; for one
workspace that has a config.yaml, 'bd config set bdp.output-mode json'; or
the BD_BDP_OUTPUT_MODE environment variable.

Exit status: 0 ok; 3 the service does not offer the primitive; 4 the service
refused the request (a 4xx); 5 anything else, including a request bd refused
before sending. call and pull keep bd call's and bd pull's: 1, not 5, for a
request bd could not make.

```
bd bdp [command]
```

**Flags:**

```
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
      --scope string         the BDP scope, by URL (default: the BDP service this workspace is connected to)
```

#### bd bdp call

Call one operation of the BDP service this workspace is connected to
(bd connect &lt;url&gt; --protocol bdp), by its operation path, and print the
outcome.

The operation path may be given with or without a leading "/":
sys/packages/stdlib/reflect and /sys/packages/stdlib/reflect are the same
operation. bd knows nothing about the operation; it sends the arguments you
give and prints what the service answers.

Arguments:
  --arguments '&lt;json object&gt;'  each member becomes one argument, its value
                               sent as the JSON it is
  --arg name=value             one argument whose value is the string after
                               the first "="; repeatable

Both can be given; an --arg replaces an --arguments member of the same name.

The outcome is printed as BDP Core encodes it: &#123;"kind": "success", "value":
...&#125;, &#123;"kind": "failure", "error": ...&#125;, &#123;"kind": "fault", "problem": ...&#125; or
&#123;"kind": "canceled", "reason": ...&#125;. A call the service refused before running
it (bad arguments, no credential, no such operation) has no outcome: bd prints
&#123;"problem": ...&#125; and names the problem on stderr.

Output (--output-mode): text (the default: the success value as a table or
property view, a refusal's problem as a property view), json (the outcome,
pretty) or raw (the outcome, compact; --json is raw). The bdp.output-mode
setting changes the default (see bd bdp --help).

Exit status: 0 success; 4 any other outcome, or a refusal; 3 the service has
no such operation or does not take calls; 1 bd could not make the call.

Examples:
  bd call sys/packages/stdlib/reflect --arguments '&#123;"memberType":"operation"&#125;'
  bd call sys/packages/asbuilt/getIssue --arguments '&#123;"id":"bd-a1b"&#125;'
  bd call /sys/packages/asbuilt/getIssue --arg id=bd-a1b


```
bd bdp call <operation> [--arguments '<json object>'] [--arg name=value ...] [flags]
```

**Flags:**

```
      --arg stringArray    one argument as name=value, its value a string (repeatable; wins over an --arguments member of the same name)
      --arguments string   a JSON object whose members are the call's arguments
      --named-arguments    send arguments as a named JSON object in one attempt
```

#### bd bdp create

create: a new resource (BDP create, POST /-/create). The service picks
the id unless --id (exact) or --id-prefix (a fresh id under the prefix) asks
for one, and answers with the new resource's pinned ref.

The body is built from --properties and --set-property, the metadata from
--metadata and --set-metadata; a key set twice is refused.

Examples:
  bd bdp create --type note --set-property title=Hello --set-property pinned=true
  bd bdp create --type issue/task --id issues/demo/t-1 --properties '&#123;"title":"Try BDP","priority":2&#125;'

```
bd bdp create --type <type> [--properties <json>] [--set-property K=V ...] [flags]
```

**Flags:**

```
      --authority string           the package the type belongs to, as a bare ref such as pkg/issue
      --id string                  ask for this exact path id
      --id-prefix string           ask for a fresh id under this prefix
      --idempotency-key string     a key that makes a repeat of this create return the first one's answer
      --metadata string            a JSON object whose keys are set in the metadata
      --properties string          a JSON object whose keys are set in the body
      --set-metadata stringArray   set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray   set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --type string                the resource's type path, such as issue/task (required)
```

#### bd bdp delete

delete: retire a resource (BDP delete, DELETE /&#123;id&#125;), minting its
tombstone revision. It needs --force, unless --dry-run asks only what a delete
would do. --cascade also retires the resources that structurally depend on it.

Examples:
  bd bdp delete notes/hello --dry-run
  bd bdp delete notes/hello --force --if-revision r4

```
bd bdp delete <id> --force [flags]
```

**Flags:**

```
      --cascade               also retire the resources that structurally depend on it
      --dry-run               report what a delete would do, and do nothing
      --force                 retire the resource
      --if-revision string    write only if the resource is at this revision (If-Match)
      --precondition string   write only if the resource matches this filter, a JSON array of conditions
```

#### bd bdp get

get: one resource (BDP get, GET /&#123;id&#125;), by its path id, such as
collections/article/ask-the-wonk. ID@REV reads that revision, and bd checks
that the service answered it.

--include, --omit and --expand project the resource (a selector). When the
service advertises a selector on get, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp get collections/article/ask-the-wonk
  bd bdp get issues/team-a/bd-42@r3 --output-mode json
  bd bdp get collections/article/ask-the-wonk --include /body/title

```
bd bdp get <id>[@<rev>] [flags]
```

**Aliases:** show

**Flags:**

```
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree, a JSON Pointer (repeatable); id and type stay
      --omit stringArray      drop this subtree, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
```

#### bd bdp list

list: the scope's current resources (BDP list, GET /-/list), one page at a
time. The answer is a page, &#123;items, cursor, head&#125;: items are the resources,
and cursor, when present, resumes after this page (--cursor). Without
--limit the service bounds the page by its own maxLimit.

--where is a Filter, the flat conjunction of conditions list takes, as JSON.
--include, --omit and --expand project each item (a selector). When the
service advertises a selector on list, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp list
  bd bdp list -n 20 --output-mode text
  bd bdp list --where '[&#123;"kind":"isType","type":"issue"&#125;]'
  bd bdp list --include /body/title
  bd bdp list --scope https://example.com/bdp --cursor &lt;cursor&gt;

```
bd bdp list [flags]
```

**Flags:**

```
      --cursor string         resume after this cursor, the one a previous page printed
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree of each item, a JSON Pointer (repeatable); id and type stay
  -n, --limit int             cap the page at this many resources
      --omit stringArray      drop this subtree of each item, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
      --where string          a Filter as JSON: a list of conditions, all of which must hold
```

#### bd bdp pull

Experimental: read a channel of the BDP service this workspace is connected
to (bd connect &lt;url&gt; --protocol bdp) as a live stream, with BDP pull on
&lt;channel&gt;/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as it arrives, until the stream
ends or you interrupt bd.

  --after &lt;cursor&gt;  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Output (--output-mode): text (the default: one line per event, its
ordinal, time, kind and subject), raw (each event as one line of compact
JSON, as sent; --json is raw) or json (each event pretty). The
bdp.output-mode setting changes the default (see bd bdp --help).

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes

```
bd bdp pull [channel] [flags]
```

**Flags:**

```
      --after string   resume after this cursor (exclusive)
```

#### bd bdp put

put: create or wholly replace the resource at a path id (BDP put,
PUT /&#123;id&#125;). put is a full-state write, not a merge: the body is exactly what
--properties and --set-property build, and a key left out is gone. To change
some keys and keep the rest, use update.

--if-revision writes only over that revision; --if-absent writes only if
nothing is there (create-if-absent); --precondition writes only if the
resource matches a filter.

Examples:
  bd bdp put notes/hello --type note --set-property title=Hello
  bd bdp put notes/hello --type note --properties '&#123;"title":"Hi"&#125;' --if-revision r3

```
bd bdp put <id> --type <type> [--properties <json>] [--set-property K=V ...] [flags]
```

**Flags:**

```
      --authority string           the package the type belongs to, as a bare ref such as pkg/issue
      --if-absent                  write only if nothing is at the id (If-None-Match: *)
      --if-revision string         write only if the resource is at this revision (If-Match)
      --metadata string            a JSON object whose keys are set in the metadata
      --precondition string        write only if the resource matches this filter, a JSON array of conditions
      --properties string          a JSON object whose keys are set in the body
      --set-metadata stringArray   set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray   set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --type string                the resource's type path, such as issue/task (required)
```

#### bd bdp revisions

revisions: one resource's history (BDP revisions,
GET /&#123;id&#125;/-/revisions), by its path id, one page at a time. The answer is a
page, &#123;items, cursor, head&#125;, as list answers: items are the revisions, a
deleted resource's last one a tombstone (retired, no body), and cursor, when
present, resumes after this page (--cursor). The id names the resource, not
a revision, so ID@REV is refused; read one revision with bd bdp get ID@REV.

Only a scope that keeps revisions (revisionModel versioned) offers
revisions; any other refuses it capability-not-supported (exit 3).

--include, --omit and --expand project each revision (a selector). When the
service advertises a selector on revisions, bd sends it; otherwise bd
applies --include and --omit to the answer itself, and refuses --expand,
which only the service can do.

Examples:
  bd bdp revisions notes/hi
  bd bdp revisions notes/hi -n 5 --output-mode json
  bd bdp revisions notes/hi --include /body/title
  bd bdp revisions notes/hi --cursor &lt;cursor&gt;

```
bd bdp revisions <id> [flags]
```

**Flags:**

```
      --cursor string         resume after this cursor, the one a previous page printed
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree of each revision, a JSON Pointer (repeatable); id and type stay
  -n, --limit int             cap the page at this many revisions
      --omit stringArray      drop this subtree of each revision, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
```

#### bd bdp update

update: change part of a resource (BDP patch, PATCH /&#123;id&#125;). Every
modifier lowers to one root-addressed JSON Patch:

  --properties J          --metadata J           set each of the object's keys
  --replace-properties J  --replace-metadata J   replace the whole sub-tree
  --set-property K=V      --set-metadata K=V     set one key (repeatable)
  --unset-property K      --unset-metadata K     remove one key (repeatable)
  --patch-properties A    --patch-metadata A     an RFC 6902 patch, its paths
                                                 rebased under /body or /metadata

Key modifiers compose, but a key touched twice is refused; --replace-* and
--patch-* are each exclusive with every other modifier on their sub-tree.
--patch is a raw, root-addressed patch (/body/..., /metadata/..., /type,
/authority), exclusive with all of them.

Guards: --if-revision (If-Match), --precondition (a filter), and
--expect-property K=V / --expect-metadata K=V, each a JSON Patch test
prepended to the patch, so the write is refused if the value differs.

Examples:
  bd bdp update notes/hello --set-property title=Hi --unset-property draft
  bd bdp update notes/hello --set-property status=closed --expect-property status=open
  bd bdp update notes/hello --patch '[&#123;"op":"replace","path":"/type","value":"note/archived"&#125;]'

```
bd bdp update <id> [modifiers] [flags]
```

**Aliases:** patch

**Flags:**

```
      --expect-metadata stringArray   refuse the write unless metadata key K is V, K=V (repeatable)
      --expect-property stringArray   refuse the write unless body key K is V, K=V (repeatable)
      --if-revision string            write only if the resource is at this revision (If-Match)
      --metadata string               set each key of this JSON object in the metadata
      --patch string                  a raw root-addressed RFC 6902 patch; exclusive with the other modifiers
      --patch-metadata string         an RFC 6902 patch whose paths are under /metadata
      --patch-properties string       an RFC 6902 patch whose paths are under /body
      --precondition string           write only if the resource matches this filter, a JSON array of conditions
      --properties string             set each key of this JSON object in the body
      --replace-metadata string       replace the whole metadata with this JSON object
      --replace-properties string     replace the whole body with this JSON object
      --set-metadata stringArray      set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray      set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --unset-metadata stringArray    remove one metadata key (repeatable)
      --unset-property stringArray    remove one body key (repeatable)
```

### bd call

Call one operation of the BDP service this workspace is connected to
(bd connect &lt;url&gt; --protocol bdp), by its operation path, and print the
outcome.

The operation path may be given with or without a leading "/":
sys/packages/stdlib/reflect and /sys/packages/stdlib/reflect are the same
operation. bd knows nothing about the operation; it sends the arguments you
give and prints what the service answers.

Arguments:
  --arguments '&lt;json object&gt;'  each member becomes one argument, its value
                               sent as the JSON it is
  --arg name=value             one argument whose value is the string after
                               the first "="; repeatable

Both can be given; an --arg replaces an --arguments member of the same name.

The outcome is printed as BDP Core encodes it: &#123;"kind": "success", "value":
...&#125;, &#123;"kind": "failure", "error": ...&#125;, &#123;"kind": "fault", "problem": ...&#125; or
&#123;"kind": "canceled", "reason": ...&#125;. A call the service refused before running
it (bad arguments, no credential, no such operation) has no outcome: bd prints
&#123;"problem": ...&#125; and names the problem on stderr.

Output (--output-mode): text (the default: the success value as a table or
property view, a refusal's problem as a property view), json (the outcome,
pretty) or raw (the outcome, compact; --json is raw). The bdp.output-mode
setting changes the default (see bd bdp --help).

Exit status: 0 success; 4 any other outcome, or a refusal; 3 the service has
no such operation or does not take calls; 1 bd could not make the call.

Examples:
  bd call sys/packages/stdlib/reflect --arguments '&#123;"memberType":"operation"&#125;'
  bd call sys/packages/asbuilt/getIssue --arguments '&#123;"id":"bd-a1b"&#125;'
  bd call /sys/packages/asbuilt/getIssue --arg id=bd-a1b


```
bd call <operation> [--arguments '<json object>'] [--arg name=value ...] [flags]
```

**Flags:**

```
      --arg stringArray      one argument as name=value, its value a string (repeatable; wins over an --arguments member of the same name)
      --arguments string     a JSON object whose members are the call's arguments
      --named-arguments      send arguments as a named JSON object in one attempt
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```

### bd jira

Synchronize issues between beads and Jira.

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
  bd jira status              # Show sync status

```
bd jira [command]
```

#### bd jira pull

Pull one or more items from Jira.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd jira sync --pull --issues &lt;refs&gt;

```
bd jira pull [refs...] [flags]
```

**Flags:**

```
      --dry-run   Preview pull without making changes
```

#### bd jira push

Push one or more beads issues to Jira.

Accepts bead IDs as positional arguments.
Equivalent to: bd jira sync --push --issues &lt;ids&gt;

```
bd jira push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd jira status

Show the current Jira sync status, including:
  - Last sync timestamp
  - Configuration status
  - Number of issues with Jira links
  - Issues pending push (no external_ref)

```
bd jira status
```

#### bd jira sync

Synchronize issues between beads and Jira.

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
  bd jira sync --prefer-local        # Bidirectional, local wins

```
bd jira sync [flags]
```

**Flags:**

```
      --create-only       Only create new issues, don't update existing
      --dry-run           Preview sync without making changes
      --issues string     Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --parent string     Limit push to this bead and its descendants (push only). Mutually exclusive with --issues.
      --prefer-jira       Prefer Jira version on conflicts
      --prefer-local      Prefer local version on conflicts
      --project strings   Project key(s) to sync (overrides configured project/projects)
      --pull              Pull issues from Jira
      --push              Push issues to Jira
      --state string      Issue state to sync: open, closed, all (default "all")
```

### bd linear

Synchronize issues between beads and Linear.

Configuration:
  bd config set linear.api_key "YOUR_API_KEY"
  bd config set linear.team_id "TEAM_ID"
  bd config set linear.team_ids "TEAM_ID1,TEAM_ID2"  # Multiple teams (comma-separated)
  bd config set linear.project_id "PROJECT_ID"  # Optional: sync only this project

Environment variables (alternative to config):
  LINEAR_API_KEY  - Linear API key (for individual developers)
  LINEAR_TEAM_ID  - Linear team ID (UUID, singular)
  LINEAR_TEAM_IDS - Linear team IDs (comma-separated UUIDs)

OAuth (for CI workers / automated sync):
  LINEAR_OAUTH_CLIENT_ID     - OAuth app client ID
  LINEAR_OAUTH_CLIENT_SECRET - OAuth app client secret

  When both OAuth env vars are set, OAuth client_credentials flow is used
  instead of the API key. This allows CI workers to authenticate as an
  application (actor=application) rather than impersonating a user.
  Precedence: OAuth &gt; LINEAR_API_KEY &gt; config file.

Data Mapping (optional, sensible defaults provided):
  Priority mapping (Linear 0-4 to Beads 0-4):
    bd config set linear.priority_map.0 4    # No priority -&gt; Backlog
    bd config set linear.priority_map.1 0    # Urgent -&gt; Critical
    bd config set linear.priority_map.2 1    # High -&gt; High
    bd config set linear.priority_map.3 2    # Medium -&gt; Medium
    bd config set linear.priority_map.4 3    # Low -&gt; Low

  State mapping (Linear state type to Beads status):
    bd config set linear.state_map.backlog open
    bd config set linear.state_map.unstarted open
    bd config set linear.state_map.started in_progress
    bd config set linear.state_map.completed closed
    bd config set linear.state_map.canceled closed
    bd config set linear.state_map.my_custom_state in_progress  # Custom state names

  Push target, for a status that several Linear states map to (exact state name):
    bd config set linear.outbound_state_map.open Todo
    bd config set linear.outbound_state_map.closed Done

  Label to issue type mapping:
    bd config set linear.label_type_map.bug bug
    bd config set linear.label_type_map.feature feature
    bd config set linear.label_type_map.epic epic

  Relation type mapping (Linear relations to Beads dependencies):
    bd config set linear.relation_map.blocks blocks
    bd config set linear.relation_map.blockedBy blocks
    bd config set linear.relation_map.duplicate duplicates
    bd config set linear.relation_map.related related

  ID generation (optional, hash IDs to match bd/Jira hash mode):
    bd config set linear.id_mode "hash"      # hash (default)
    bd config set linear.hash_length "6"     # hash length 3-8 (default: 6)

Examples:
  bd linear sync --pull         # Import issues from Linear
  bd linear sync --push         # Export issues to Linear
  bd linear sync                # Bidirectional sync (pull then push)
  bd linear sync --dry-run      # Preview sync without changes
  bd create "Fix login" --external-ref https://linear.app/team/issue/TEAM-123
                              # Link a local issue to an existing Linear issue
  bd linear status              # Show sync status

```
bd linear [command]
```

#### bd linear pull

Pull one or more items from Linear.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd linear sync --pull --issues &lt;refs&gt;

```
bd linear pull [refs...] [flags]
```

**Flags:**

```
      --dry-run     Preview pull without making changes
      --relations   Import Linear relations as bd dependencies when pulling
```

#### bd linear push

Push one or more beads issues to Linear.

Accepts bead IDs as positional arguments.
Equivalent to: bd linear sync --push --issues &lt;ids&gt;

```
bd linear push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd linear status

Show the current Linear sync status, including:
  - Last sync timestamp
  - Configuration status
  - Number of issues with Linear links
  - Issues pending push (no external_ref)

```
bd linear status
```

#### bd linear sync

Synchronize issues between beads and Linear.

Modes:
  --pull              Import issues from Linear into beads
  --push              Export issues from beads to Linear
  --pull-if-stale     Pull only if data is stale (skip if fresh)
  (no flags)          Bidirectional sync: pull then push, with conflict resolution

Staleness (--pull-if-stale):
  --threshold 20m     How old data must be before pulling (default 20m)
  A 5-minute debounce prevents agent loops: if a pull completed within 5 minutes,
  data is always treated as fresh regardless of the threshold.

Team Selection:
  --team ID1,ID2  Override configured team IDs for this sync
  Multiple teams can be configured via linear.team_ids (comma-separated).
  Falls back to linear.team_id for backward compatibility.
  Push requires explicit --team when multiple teams are configured.

Pull Options:
  --milestones       Reconstruct Linear project milestones as local epic parents

Type Filtering (--push only):
  --type task,feature       Only sync issues of these types
  --exclude-type wisp       Exclude issues of these types
  --include-ephemeral       Include ephemeral issues (wisps, etc.); default is to exclude
  --parent TICKET           Only push this ticket and its descendants
  --relations               Import Linear relations as bd dependencies on pull

Persistent push-direction ID filters (workflow artifacts, sandbox beads, etc.):
  bd config set linear.exclude_id_prefix "hw-mol-"
  bd config set linear.exclude_id_patterns "-wisp-,sandbox-,scratch-"

  exclude_id_prefix is a single case-sensitive prefix on the bead ID.
  exclude_id_patterns is a comma-separated list of case-sensitive substrings
  (matched anywhere in the ID). Both are combined as a union: a bead
  matching either rule is skipped from push (no create, no update). Beads
  with an existing external_ref that NOW match are silently skipped on
  future syncs; the Linear-side issue persists — archive/delete it manually
  if desired.

Conflict Resolution:
  By default, newer timestamp wins. Override with:
  --prefer-local    Always prefer local beads version
  --prefer-linear   Always prefer Linear version

Examples:
  bd linear sync --pull                         # Import from Linear
  bd linear sync --pull-if-stale                # Pull only if data is stale
  bd linear sync --pull-if-stale --threshold 5m # Pull if older than 5 minutes
  bd linear sync --pull --relations             # Import Linear blocking relations as bd deps
  bd linear sync --push --create-only           # Push new issues only
  bd linear sync --push --type=task,feature     # Push only tasks and features
  bd linear sync --push --exclude-type=wisp     # Push all except wisps
  bd linear sync --push --parent=bd-abc123      # Push one ticket tree
  bd linear sync --dry-run                      # Preview without changes
  bd linear sync --prefer-local                 # Bidirectional, local wins

```
bd linear sync [flags]
```

**Flags:**

```
      --create-only            Only create new issues, don't update existing
      --dry-run                Preview sync without making changes
      --exclude-type strings   Exclude issues of these types (can be repeated)
      --include-ephemeral      Include ephemeral issues (wisps, etc.) when pushing to Linear
      --issues string          Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --milestones             Reconstruct Linear project milestones as local epic parents when pulling
      --no-wait                Fail immediately if another sync is running instead of waiting
      --parent string          Limit push to this beads ticket and its descendants
      --prefer-linear          Prefer Linear version on conflicts
      --prefer-local           Prefer local version on conflicts
      --pull                   Pull issues from Linear
      --pull-if-stale          Pull only if Linear data is stale (skip if fresh)
      --push                   Push issues to Linear
      --relations              Import Linear relations as bd dependencies when pulling
      --state string           Issue state to sync: open, closed, all (default "all")
      --team strings           Team ID(s) to sync (overrides configured team_id/team_ids)
      --threshold duration     Staleness threshold for --pull-if-stale (default 20m) (default 20m0s)
      --type strings           Only sync issues of these types (can be repeated)
      --update-refs            Update external_ref after creating Linear issues (default true)
```

#### bd linear teams

List all teams accessible with your Linear API key.

Use this to find the team ID (UUID) needed for configuration.

Example:
  bd linear teams
  bd config set linear.team_id "12345678-1234-1234-1234-123456789abc"

```
bd linear teams
```

### bd pull

Experimental: read a channel of the BDP service this workspace is connected
to (bd connect &lt;url&gt; --protocol bdp) as a live stream, with BDP pull on
&lt;channel&gt;/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as it arrives, until the stream
ends or you interrupt bd.

  --after &lt;cursor&gt;  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Output (--output-mode): text (the default: one line per event, its
ordinal, time, kind and subject), raw (each event as one line of compact
JSON, as sent; --json is raw) or json (each event pretty). The
bdp.output-mode setting changes the default (see bd bdp --help).

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes

```
bd pull [channel] [flags]
```

**Flags:**

```
      --after string         resume after this cursor (exclusive)
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```

### bd reflect

Experimental: list the package members (operations, types and channels)
the BDP service this workspace is connected to offers (bd connect &lt;url&gt;
--protocol bdp). It calls the standard library's reflect,
sys/packages/stdlib/reflect: the same call as bd stdlib reflect and
bd call sys/packages/stdlib/reflect, with the same output (text by default,
a table of the members; --output-mode json or raw for the outcome) and exit
status.

  --memberType  only members of this kind: operation, type or channel
  --authority   only members of the package this authority URL names

Exit status: 0 success; 4 any other outcome, or a refusal; 3 the service has
no reflect or does not take calls; 1 bd could not make the call.

Examples:
  bd reflect
  bd reflect --memberType operation
  bd reflect --memberType operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml

```
bd reflect [--memberType operation|type|channel] [--authority <url>] [flags]
```

**Flags:**

```
      --authority string     only members of the package this authority URL names
      --memberType string    only members of this kind: operation, type or channel
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```

### bd repo

Configure and manage multiple repository support for multi-repo hydration.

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
  bd repo sync                       # Sync from all configured repos

```
bd repo [command]
```

#### bd repo add

Add a repository path to the repos.additional list in config.yaml.

The path should point to a directory containing a .beads folder.
A relative path is resolved against the current directory and stored as
an absolute path, so it names the same repository wherever bd later runs.
Absolute paths, remote URLs and ~/ paths are stored as typed; a ~/ entry
stays relative to each user's home directory.

This modifies .beads/config.yaml, which is version-controlled and
shared across all clones of this repository.

```
bd repo add <path>
```

#### bd repo list

List all repositories configured in .beads/config.yaml.

Shows the primary repository (always ".") and any additional
repositories configured for hydration.

```
bd repo list
```

#### bd repo remove

Remove a repository path from the repos.additional list in config.yaml.

The path is first matched against the configured entries exactly as typed.
A path that matches no entry that way removes the entry naming the same
directory: a relative path is resolved against the current directory, the
way 'bd repo add' stores it, ~ is expanded and symbolic links are followed.
An entry an older version stored as a relative path is removed only by the
spelling it was stored under.

This command also removes any previously-hydrated issues from the database
that came from the removed repository.

```
bd repo remove <path>
```

#### bd repo sync

Synchronize issues from all configured additional repositories.

Reads issues.jsonl from each additional repository and imports them into
the primary database with their original prefixes and source_repo set.
Uses mtime caching to skip repos whose JSONL hasn't changed.

Also triggers Dolt push/pull if a remote is configured.

```
bd repo sync [flags]
```

**Flags:**

```
      --verbose   Show detailed sync progress
```

### bd stdlib

Experimental: the BDP standard library's operations on the BDP service this
workspace is connected to (bd connect &lt;url&gt; --protocol bdp), as a command
tree built from the service's own reflection (sys/packages/stdlib/reflect),
with no other metadata.

stdlib is a binding: a client-side name for the standard library's package
authority. Each member's name is a command under it, and running one calls
sys/packages/stdlib/&lt;memberName&gt;: bd stdlib reflect calls
sys/packages/stdlib/reflect. Parameters, positionals, case matching and
exit status are as for bd asbuilt.

reflect lists a service's package members:
  --memberType  only members of this kind: operation, type or channel
  --authority   only members of the package this authority URL names

Examples:
  bd stdlib --help
  bd stdlib reflect --memberType operation
  bd stdlib reflect --memberType operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml


```
bd stdlib [<operation>...] [args] [--<parameter> <value>...]
```

## Other Commands:

### bd ado

Commands for syncing issues between beads and Azure DevOps.

Configuration can be set via 'bd config' or environment variables:
  ado.org / AZURE_DEVOPS_ORG              - Organization name
  ado.project / AZURE_DEVOPS_PROJECT      - Project name (single)
  ado.projects / AZURE_DEVOPS_PROJECTS    - Project names (comma-separated)
  ado.pat / AZURE_DEVOPS_PAT              - Personal access token
  ado.url / AZURE_DEVOPS_URL              - Custom base URL (on-prem)

```
bd ado [command]
```

#### bd ado projects

List Azure DevOps projects that the configured token has access to.

```
bd ado projects
```

#### bd ado pull

Pull one or more items from Azure DevOps.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd ado sync --pull-only --issues &lt;refs&gt;

```
bd ado pull [refs...] [flags]
```

**Flags:**

```
      --dry-run   Preview pull without making changes
```

#### bd ado push

Push one or more beads issues to Azure DevOps.

Accepts bead IDs as positional arguments.
Equivalent to: bd ado sync --push-only --issues &lt;ids&gt;

```
bd ado push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd ado status

Display current Azure DevOps configuration and sync status.

```
bd ado status
```

#### bd ado sync

Synchronize issues between beads and Azure DevOps.

By default, performs bidirectional sync:
- Pulls new/updated work items from Azure DevOps to beads
- Pushes local beads issues to Azure DevOps

Use --pull-only or --push-only to limit direction.

Filters (--area-path, --iteration-path, --types, --states) restrict
which work items are synced. On pull, they limit the WIQL query. On push,
--types and --states filter local beads before pushing to ADO. Use
--no-create with push to skip creating new ADO work items (only update
existing linked items). Filters can also be persisted via config:
  ado.filter.area_path, ado.filter.iteration_path,
  ado.filter.types, ado.filter.states
CLI flags override config values when both are set.

```
bd ado sync [flags]
```

**Flags:**

```
      --area-path string        Filter to ADO area path (e.g., "Project\Team")
      --bootstrap-match         Enable heuristic matching for first sync
      --dry-run                 Show what would be synced without making changes
      --issues string           Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --iteration-path string   Filter to ADO iteration path (e.g., "Project\Sprint 1")
      --no-create               Never create new items in either direction (pull or push)
      --parent string           Limit push to this bead and its descendants (push only). Mutually exclusive with --issues.
      --prefer-ado              On conflict, use Azure DevOps version
      --prefer-local            On conflict, keep local beads version
      --prefer-newer            On conflict, use most recent version (default)
      --project strings         Project name(s) to sync (overrides configured project/projects)
      --pull-only               Only pull issues from Azure DevOps
      --push-only               Only push issues to Azure DevOps
      --reconcile               Force reconciliation scan for deleted items
      --states string           Filter to ADO states, comma-separated (e.g., "New,Active,Resolved")
      --types string            Filter to work item types, comma-separated (e.g., "Bug,Task,User Story")
```

### bd audit

Record explicit agent/tool interaction audit entries in .beads/interactions.jsonl.

This optional JSONL sidecar is disabled by default. Enable it with:

  bd config set audit.enabled true

Issue history is always recorded in the database and is visible with
bd history &lt;id&gt; --events. The JSONL sidecar is for explicit interaction capture:
- auditing ("why did the agent do that?")
- dataset generation (SFT/RL fine-tuning)

Entries are append-only. Labeling creates a new "label" entry that references a parent entry.

While enabled, some commands also append entries on their own:
- "field_change" (extra: field, old_value, new_value, optional reason): the
  status, assignee and priority changes bd update makes, including the status
  and assignee a --claim sets, and status changes from bd close and a few
  other lifecycle commands. The old value comes from a read taken just before
  the write, not from the write itself, so it is advisory under concurrency:
  it is not the mutation's transactional pre-image.
- "claimed" (extra: status, assignee): bd ready --claim and
  bd close --claim-next. Those claims return no prior state, so the entry
  records only the claimed issue's status and assignee after the claim. It
  says a claim was returned, not that this command changed the row: through
  an older bd serve, a claim of an issue the actor already holds is returned
  the same way.

Consumers should skip kinds they do not know, but a consumer that reads only
field_change will not see these claims until it handles claimed. These
entries are best-effort: a failed sidecar write never fails the command, and
many writes (bd create, bd comment, labels, dependencies and others) append
nothing, so the sidecar is not a replayable history. To replay every
committed mutation in order, enable the transactional events journal
(bd config set events-journal true) and read it with bd events tail;
bd events --help covers its retention and per-replica scope.

```
bd audit [command]
```

#### bd audit label

Append a label entry referencing an existing interaction

```
bd audit label <entry-id> [flags]
```

**Flags:**

```
      --label string    Label value (e.g. "good" or "bad")
      --reason string   Reason for label
```

#### bd audit record

Append an audit interaction entry

```
bd audit record [flags]
```

**Flags:**

```
      --error string       Error string (llm_call/tool_call)
      --exit-code int      Exit code (tool_call) (default -1)
      --issue-id string    Related issue id (bd-...)
      --kind string        Entry kind (e.g. llm_call, tool_call, label)
      --model string       Model name (llm_call)
      --prompt string      Prompt text (llm_call)
      --response string    Response text (llm_call)
      --stdin              Read a JSON object from stdin (must match audit.Entry schema)
      --tool-name string   Tool name (tool_call)
```

### bd blocked

Show blocked issues

```
bd blocked [flags]
```

**Flags:**

```
      --exclude-label strings   Exclude issues that have ANY of these labels
      --flags                   Print the blocked flag for each id read from stdin (one per line) instead of the listing; with --json, [{"id","is_blocked"}]
  -l, --label strings           Filter by labels (AND: must have ALL). Can combine with --label-any
      --label-any strings       Filter by labels (OR: must have AT LEAST ONE). Can combine with --label
      --parent string           Filter to descendants of this bead/epic
      --raw                     With --flags: the stored blocked column itself, without the external-dependency policy (an unsatisfied external: blocker does not set it)
```

### bd completion

Generate the autocompletion script for bd for the specified shell.
See each sub-command's help for details on how to use the generated script.


```
bd completion [command]
```

#### bd completion bash

Generate the autocompletion script for the bash shell.

This script depends on the 'bash-completion' package.
If it is not installed already, you can install it via your OS's package manager.

To load completions in your current shell session:

	source &lt;(bd completion bash)

To load completions for every new session, execute once:

#### Linux:

	bd completion bash &gt; /etc/bash_completion.d/bd

#### macOS:

	bd completion bash &gt; $(brew --prefix)/etc/bash_completion.d/bd

You will need to start a new shell for this setup to take effect.


```
bd completion bash
```

**Flags:**

```
      --no-descriptions   disable completion descriptions
```

#### bd completion fish

Generate the autocompletion script for the fish shell.

To load completions in your current shell session:

	bd completion fish | source

To load completions for every new session, execute once:

	bd completion fish &gt; ~/.config/fish/completions/bd.fish

You will need to start a new shell for this setup to take effect.


```
bd completion fish [flags]
```

**Flags:**

```
      --no-descriptions   disable completion descriptions
```

#### bd completion powershell

Generate the autocompletion script for powershell.

To load completions in your current shell session:

	bd completion powershell | Out-String | Invoke-Expression

To load completions for every new session, add the output of the above command
to your powershell profile.


```
bd completion powershell [flags]
```

**Flags:**

```
      --no-descriptions   disable completion descriptions
```

#### bd completion zsh

Generate the autocompletion script for the zsh shell.

If shell completion is not already enabled in your environment you will need
to enable it.  You can execute the following once:

	echo "autoload -U compinit; compinit" &gt;&gt; ~/.zshrc

To load completions in your current shell session:

	source &lt;(bd completion zsh)

To load completions for every new session, execute once:

#### Linux:

	bd completion zsh &gt; "$&#123;fpath[1]&#125;/_bd"

#### macOS:

	bd completion zsh &gt; $(brew --prefix)/share/zsh/site-functions/_bd

You will need to start a new shell for this setup to take effect.


```
bd completion zsh [flags]
```

**Flags:**

```
      --no-descriptions   disable completion descriptions
```

### bd cook

Cook transforms a .formula.json file into a proto.

By default, cook outputs the resolved formula as JSON to stdout for
ephemeral use. The output can be inspected, piped, or saved to a file.

Two cooking modes are available:

  COMPILE-TIME (default, --mode=compile):
    Produces a proto with &#123;&#123;variable&#125;&#125; placeholders intact.
    Use for: modeling, estimation, contractor handoff, planning.
    Variables are NOT substituted - the output shows the template structure.

  RUNTIME (--mode=runtime or when --var flags provided):
    Produces a fully-resolved proto with variables substituted.
    Use for: final validation before pour, seeing exact output.
    Requires all variables to have values (via --var or defaults).

Formulas are high-level workflow templates that support:
  - Variable definitions with defaults and validation
  - Step definitions that become issue hierarchies
  - Composition rules for bonding formulas together
  - Inheritance via extends

The --persist flag enables the legacy behavior of writing the proto
to the database. This is useful when you want to reuse the same
proto multiple times without re-cooking.

For most workflows, prefer ephemeral protos: pour and wisp commands
accept formula names directly and cook inline.

Examples:
  bd cook mol-feature.formula.json                    # Compile-time: keep &#123;&#123;vars&#125;&#125;
  bd cook mol-feature --var name=auth                 # Runtime: substitute vars
  bd cook mol-feature --mode=runtime --var name=auth  # Explicit runtime mode
  bd cook mol-feature --dry-run                       # Preview steps
  bd cook mol-release.formula.json --persist          # Write to database
  bd cook mol-release.formula.json --persist --force  # Replace existing

Output (default):
  JSON representation of the resolved formula with all steps.

Output (--persist):
  Creates a proto bead in the database with:
  - ID matching the formula name (e.g., mol-feature)
  - The "template" label for proto identification
  - Child issues for each step
  - Dependencies matching depends_on relationships

```
bd cook <formula-file> [flags]
```

**Flags:**

```
      --dry-run               Preview what would be created
      --force                 Replace existing proto if it exists (requires --persist)
      --mode string           Cooking mode: compile (keep placeholders) or runtime (substitute vars)
      --persist               Persist proto to database (legacy behavior)
      --prefix string         Prefix to prepend to proto ID (e.g., 'gt-' creates 'gt-mol-feature')
      --search-path strings   Additional paths to search for formula inheritance
      --var stringArray       Variable substitution (key=value), enables runtime mode
```

### bd defer

Defer issues to put them on ice for later.

Deferred issues are deliberately set aside - not blocked by anything specific,
just postponed for future consideration. Unlike blocked issues, there's no
dependency keeping them from being worked. Unlike closed issues, they will
be revisited.

Deferred issues don't show in 'bd ready' but remain visible in 'bd list'.

A defer WITH a date is a snooze: once --until passes, the next ready-front
read returns the issue to open automatically (same shape as 'bd undefer').
A defer WITHOUT a date is the indefinite icebox: it stays deferred until
someone runs 'bd undefer'.

Examples:
  bd defer bd-abc                  # Icebox indefinitely (until bd undefer)
  bd defer bd-abc --until=tomorrow # Snooze: auto-wakes once the date passes
  bd defer bd-abc --reason="waiting on API access"
  bd defer bd-abc bd-def           # Defer multiple issues

```
bd defer [id...] [flags]
```

**Flags:**

```
      --reason string   Record why this issue is being deferred (appended to notes)
      --until string    Defer until specific time (e.g., +1h, tomorrow, next monday)
```

### bd formula

Manage workflow formulas - the source layer for molecule templates.

Formulas are TOML/JSON files that define workflows with composition rules.
Define formulas, cook them into protos, then pour or wisp them into work.

Search paths (in order):
  1. &lt;resolved-beads-dir&gt;/formulas/ (active project)
  2. &lt;checkout-root&gt;/.beads/formulas/ (repo-local formulas)
  3. ~/.beads/formulas/ (user)
  4. $GT_ROOT/.beads/formulas/ (shared workspace root, if GT_ROOT set)

Commands:
  list    List available formulas from all search paths
  show    Show formula details, steps, and composition rules
  schema  Show the formula schema index (alias: primitives)

Discovering primitives:
  bd formula schema                 # list every declared formula struct
  bd formula schema loop            # show LoopSpec fields, types, and tags
  bd formula primitives gate        # alias; same handler as 'schema'
  examples/formulas/primitives/     # curated, smoke-tested wired fixtures
  docs/workflows/formulas.md          # narrative reference

```
bd formula [command]
```

#### bd formula convert

Convert formula files from JSON to TOML format.

TOML format provides better ergonomics:
  - Multi-line strings without \n escaping
  - Human-readable diffs
  - Comments allowed

The convert command reads a .formula.json file and outputs .formula.toml.
The original JSON file is preserved (use --delete to remove it).

Examples:
  bd formula convert shiny              # Convert shiny.formula.json to .toml
  bd formula convert ./my.formula.json  # Convert specific file
  bd formula convert --all              # Convert all JSON formulas
  bd formula convert shiny --delete     # Convert and remove JSON file
  bd formula convert shiny --stdout     # Print TOML to stdout

```
bd formula convert <formula-name|path> [--all] [flags]
```

**Flags:**

```
      --all      Convert all JSON formulas
      --delete   Delete JSON file after conversion
      --stdout   Print TOML to stdout instead of file
```

#### bd formula list

List all formulas from search paths.

Search paths (in order of priority):
  1. &lt;resolved-beads-dir&gt;/formulas/ (active project - highest priority)
  2. &lt;checkout-root&gt;/.beads/formulas/ (repo-local formulas)
  3. ~/.beads/formulas/ (user)
  4. $GT_ROOT/.beads/formulas/ (shared workspace root, if GT_ROOT set)

Formulas in earlier paths shadow those with the same name in later paths.

To list the declared formula schema structs an agent can write inside a .formula.toml,
use 'bd formula schema' (alias: 'bd formula primitives').

Examples:
  bd formula list
  bd formula list --json
  bd formula list --type workflow
  bd formula list --type convoy

```
bd formula list [flags]
```

**Flags:**

```
      --type string   Filter by type (workflow, expansion, aspect, convoy)
```

#### bd formula schema

Show the formula schema index: every exported struct declared
in a .formula.toml/.formula.json, with field names, types, and tags.

The index is generated from internal/formula/types.go via go:generate; the
struct definitions are the source of truth, so this list cannot drift. It is
structural reference, not proof that every declared runtime behavior is wired.

Examples:
  bd formula schema                 # list every declared schema struct
  bd formula schema loop            # show LoopSpec fields
  bd formula primitives gate        # alias; shows Gate fields
  bd formula schema --json          # machine-readable index

Curated smoke-tested fixtures for wired primitives live in
examples/formulas/primitives/ (with a smoke harness that proves they work).

```
bd formula schema [primitive]
```

**Aliases:** primitives

#### bd formula show

Show detailed information about a formula.

Displays:
  - Formula metadata (name, type, description)
  - Variables with defaults and constraints
  - Steps with dependencies
  - Composition rules (extends, aspects, expansions)
  - Bond points for external composition

To inspect the structure of an individual primitive (e.g. LoopSpec, Gate)
rather than a user-authored formula, use 'bd formula schema &lt;primitive&gt;'.

Examples:
  bd formula show shiny
  bd formula show rule-of-five
  bd formula show security-audit --json

```
bd formula show <formula-name>
```

### bd github

Commands for syncing issues between beads and GitHub.

Configuration can be set via 'bd config' or environment variables:
  github.token / GITHUB_TOKEN           - Personal access token
  github.owner / GITHUB_OWNER           - Repository owner
  github.repo / GITHUB_REPO             - Repository name
  github.repository / GITHUB_REPOSITORY - Combined "owner/repo" format
  github.url / GITHUB_API_URL           - Custom API URL (GitHub Enterprise)

```
bd github [command]
```

#### bd github pull

Pull one or more items from GitHub.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd github sync --pull-only --issues &lt;refs&gt;

```
bd github pull [refs...] [flags]
```

**Flags:**

```
      --dry-run   Preview pull without making changes
```

#### bd github push

Push one or more beads issues to GitHub.

Accepts bead IDs as positional arguments.
Equivalent to: bd github sync --push-only --issues &lt;ids&gt;

```
bd github push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd github repos

List GitHub repositories that the configured token has access to.

```
bd github repos
```

#### bd github status

Display current GitHub configuration and sync status.

```
bd github status
```

#### bd github sync

Synchronize issues between beads and GitHub.

By default, performs bidirectional sync:
- Pulls new/updated issues from GitHub to beads
- Pushes local beads issues to GitHub

Use --pull-only or --push-only to limit direction.

```
bd github sync [flags]
```

**Flags:**

```
      --dry-run         Show what would be synced without making changes
      --issues string   Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --parent string   Limit push to this bead and its descendants (push only). Mutually exclusive with --issues.
      --prefer-github   On conflict, use GitHub version
      --prefer-local    On conflict, keep local beads version
      --prefer-newer    On conflict, use most recent version (default)
      --pull-only       Only pull issues from GitHub
      --push-only       Only push issues to GitHub
```

### bd gitlab

Commands for syncing issues between beads and GitLab.

Configuration can be set via 'bd config' or environment variables:
  gitlab.url / GITLAB_URL                         - GitLab instance URL
  gitlab.web_url / GITLAB_WEB_URL                 - Address in GitLab's issue links, when it is not gitlab.url
  gitlab.token / GITLAB_TOKEN                     - Personal access token
  gitlab.project_id / GITLAB_PROJECT_ID           - Project ID or path
  gitlab.group_id / GITLAB_GROUP_ID               - Group ID for group-level sync
  gitlab.default_project_id / GITLAB_DEFAULT_PROJECT_ID - Project for creating issues in group mode

```
bd gitlab [command]
```

#### bd gitlab projects

List GitLab projects that the configured token has access to.

```
bd gitlab projects
```

#### bd gitlab pull

Pull one or more items from GitLab.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd gitlab sync --pull-only --issues &lt;refs&gt;

```
bd gitlab pull [refs...] [flags]
```

**Flags:**

```
      --dry-run   Preview pull without making changes
```

#### bd gitlab push

Push one or more beads issues to GitLab.

Accepts bead IDs as positional arguments.
Equivalent to: bd gitlab sync --push-only --issues &lt;ids&gt;

```
bd gitlab push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd gitlab status

Display current GitLab configuration and sync status.

```
bd gitlab status
```

#### bd gitlab sync

Synchronize issues between beads and GitLab.

By default, performs bidirectional sync:
- Pulls new/updated issues from GitLab to beads
- Pushes local beads issues to GitLab

Use --pull-only or --push-only to limit direction.

```
bd gitlab sync [flags]
```

**Flags:**

```
      --assignee string       Filter by assignee username
      --dry-run               Show what would be synced without making changes
      --exclude-type string   Exclude these issue types from sync (comma-separated)
      --issues string         Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --label string          Filter by labels (comma-separated, AND logic)
      --milestone string      Filter by milestone title
      --no-ephemeral          Exclude ephemeral/wisp issues from push (default: true) (default true)
      --parent string         Limit push to this bead and its descendants (push only). Mutually exclusive with --issues.
      --prefer-gitlab         On conflict, use GitLab version
      --prefer-local          On conflict, keep local beads version
      --prefer-newer          On conflict, use most recent version (default)
      --project string        Filter to issues from this project ID (group mode)
      --pull-only             Only pull issues from GitLab
      --push-only             Only push issues to GitLab
      --type string           Only sync these issue types (comma-separated, e.g. 'epic,feature,task')
```

### bd help

Help provides help for any command in the application.
Simply type bd help [path to command] for full details.

```
bd help [command] [flags]
```

**Flags:**

```
      --all                Show help for all commands in a single document
      --doc string         Generate markdown docs for a single command
      --docs-root string   Generate repository CLI docs under this root
  -h, --help               help for help
      --list               List all available commands
```

### bd init-safety

bd init flag safety contract.

Every bd init invocation resolves project_id from exactly one explicitly
named source (local reinit, remote adoption, or a fresh mint). When the
source is ambiguous, bd init refuses.

FLAG SURFACE

  bd init                       Mint a new identity. Bootstraps from
                                --remote or sync.remote if it has
                                refs/dolt/data. A remote derived from git
                                origin with refs/dolt/data is adopted only
                                with consent: bd init asks once, and
                                refuses (exit 1) when it cannot ask.

  bd init --yes                 Consent to adopting git origin's Dolt
                                history. --non-interactive and --json are
                                never consent.

  bd init --no-adopt            Never derive a remote from git origin: no
                                probe, no clone, no remote wiring. Also
                                BD_NO_REMOTE_ADOPT=1. Wins over --yes.

  bd init --reinit-local        Re-initialize local .beads/ over existing
                                local data. Does NOT authorize discarding
                                remote history. If origin has Dolt data
                                this will refuse — pair with
                                --discard-remote to override. Nor does it
                                authorize recreating a missing server-mode
                                database; that takes --recreate-missing.

  bd init --reinit-local \      Discard the remote's Dolt history and
      --discard-remote          replace it with the local reinit. First
                                bd dolt push after this will be a
                                history-replacing force-push.

  bd init --force               Deprecated alias for --reinit-local, with
                                the same limits. Kept working for ≥2
                                releases.

  bd init --recreate-missing    Authorize creating a fresh, empty database
                                when this project's configured server-mode
                                database is missing or unreachable. Opt-in
                                per invocation only: never implied by
                                --force/--reinit-local, config, or env.
                                Without it, bd init REFUSES rather than
                                silently recreating a lost database as
                                empty (be-5up5). First rule out a stopped
                                server or a wrong port or data dir, and
                                restore if you can; the playbook is
                                init-missing-server-db in
                                docs/recovery/init-safety.md. Only when
                                nothing is recoverable:

                                  bd init --recreate-missing --prefix &lt;prefix&gt;

  bd init --reinit-local \      Repoint the workspace to another
      --database &lt;name&gt;         database (or --server-host/--server-port
                                naming another server). The destroy
                                confirmation counts the issues in the
                                database the workspace is configured for:
                                its recorded name, not the target or an
                                exported BEADS_DOLT_SERVER_DATABASE, at
                                the endpoint its commands dial. A
                                configured database that exists but
                                cannot be read refuses the repoint
                                outright. See init-repoint in
                                docs/recovery/init-safety.md.

  bd init --from-jsonl          Import from configured import.path. If
                                origin has Dolt data, this refuses unless
                                --discard-remote authorizes replacing that
                                remote history.

ADOPTING A REMOTE

  If you want to use the remote's existing history, use:

      bd bootstrap

  or, for git origin, bd init --yes. bd init will automatically suggest
  these when a remote is detected.

DESTROY-TOKEN (non-interactive only)

  When running with no TTY (CI, agents, piped input), a destructive
  re-init requires an explicit --destroy-token value. That covers both
  --discard-remote and --reinit-local over existing issues. The token
  format is:

      DESTROY-&lt;issue-prefix&gt;

  For example, if your issue prefix is "bd", the token is "DESTROY-bd":

      bd init --reinit-local --discard-remote --destroy-token=DESTROY-bd

  In interactive (TTY) mode you confirm via a typed prompt instead. The
  token is not echoed by bd's runtime error messages — this is a
  deliberate guard against pattern-matched one-liners (see
  engdocs/adr/0002-init-safety-invariants.md).

EXIT CODES

  1     refused: git origin has Dolt history and adoption was declined,
        or not consented to with --yes where bd init cannot ask
  10    refused: remote has Dolt history and you selected local history
        without --discard-remote
  11    refused: existing local data and you declined the destroy confirm
        (interactive mode only)
  12    refused: destructive re-init (--discard-remote, or --reinit-local
        over existing issues) without a valid --destroy-token
        (non-interactive mode); also returned when the interactive
        --discard-remote typed-token confirmation is declined
  15    refused: run directly in your home directory, which is not itself
        a git repository, with no BEADS_DIR named by the caller

RECOVERY

  If you hit a refusal, see docs/recovery/init-safety.md for step-by-step recovery
  playbooks for each exit code.

RE-CLONE GOTCHAS

  Setting a damaged or superseded database directory aside by hand, or
  relying on a fresh clone right away? Two gotchas from live recovery:

  Crash-loop: a set-aside store left INSIDE data_dir makes the sql-server
  treat it as a database and crash-loop with "root hash doesn't exist:
  &lt;hash&gt;". Move it OUTSIDE data_dir instead.

  Missing tables: a fresh clone lacks clone-local tables (leases, wisps,
  events, ...) until you run "bd migrate schema" (no --force). You'll see
  "table not found: leases" until then; "Schema already at v&lt;N&gt;" after
  running it is expected, not an error.

  See docs/recovery/init-safety.md#re-clone-gotchas for full detail.


```
bd init-safety
```

### bd mail

Delegates mail operations to an external mail provider.

Agents often type 'bd mail' when working with beads, but mail functionality
is typically provided by the orchestrator. This command bridges that gap
by delegating to the configured mail provider.

Configuration (checked in order):
  1. BEADS_MAIL_DELEGATE or BD_MAIL_DELEGATE environment variable
  2. 'mail.delegate' in user-global config (~/.config/bd/config.yaml;
     project .beads/config.yaml and workspace database settings are ignored)

Examples:
  # Configure delegation (one-time setup in ~/.config/bd/config.yaml)
  `export BEADS_MAIL_DELEGATE="gt mail"`
  # or
  bd config set mail.delegate "gt mail"

  # Then use bd mail as if it were gt mail
  bd mail inbox                    # Lists inbox
  bd mail send mayor/ -s "Hi"      # Sends mail
  bd mail read msg-123             # Reads a message

```
bd mail [subcommand] [args...]
```

### bd metrics

Show whether anonymous usage metrics are on, see exactly what is sent, and
turn them on or off.

bd shares anonymous usage metrics to learn how people actually use it — just
which commands get run, plus the bd version and OS platform. That's how we decide
what to polish next. We never collect your issues, paths, remotes, identity, or
any user-supplied text.

  bd metrics            show the current status and what is collected
  bd metrics on         turn metrics on
  bd metrics off        turn metrics off
  bd metrics example    show real examples of the events bd sends

```
bd metrics
bd metrics [command]
```

#### bd metrics example

Show real examples of the anonymous metrics bd sends

```
bd metrics example
```

#### bd metrics off

Turn anonymous usage metrics off

```
bd metrics off
```

#### bd metrics on

Turn anonymous usage metrics on

```
bd metrics on
```

### bd mol

Manage molecules - work templates for agent workflows.

Protos are template epics with the "template" label. They define a DAG of work
that can be spawned to create real issues (molecules).

The molecule metaphor:
  - A proto is an uninstantiated template (reusable work pattern)
  - Spawning creates a molecule (real issues) from the proto
  - Variables (&#123;&#123;key&#125;&#125;) are substituted during spawning
  - Bonding combines protos or molecules into compounds
  - Distilling extracts a proto from an ad-hoc epic

Commands:
  show       Show proto/molecule structure and variables
  pour       Instantiate proto as persistent mol (liquid phase)
  wisp       Instantiate proto as ephemeral wisp (vapor phase)
  bond       Polymorphic combine: proto+proto, proto+mol, mol+mol
  squash     Condense molecule to digest
  burn       Discard wisp
  distill    Extract proto from ad-hoc epic

Use "bd formula list" to list available formulas.

```
bd mol [command]
```

**Aliases:** protomolecule

#### bd mol bond

Bond two protos or molecules to create a compound.

The bond command is polymorphic - it handles different operand types:

  formula + formula → cook both, compound proto
  formula + proto   → cook formula, compound proto
  formula + mol     → cook formula, spawn and attach
  proto + proto     → compound proto (reusable template)
  proto + mol       → spawn proto, attach to molecule
  mol + proto       → spawn proto, attach to molecule
  mol + mol         → join into compound molecule

Formula names (e.g., mol-polecat-arm) are cooked inline as ephemeral protos.
This avoids needing pre-cooked proto beads in the database.

Bond types:
  sequential (default) - B runs after A completes
  parallel            - B runs alongside A
  conditional         - B runs only if A fails

  With --ref, the spawned proto arm is nested inside the molecule operand
  rather than ordered against it - whichever side of the bond that is - so a
  sequential --ref arm carries no ordering: it is ready as soon as it is
  spawned. Ordering a nested arm against its own container is unsatisfiable
  in both directions (the arm waits for the molecule to close; the molecule
  cannot close while it holds an open arm). --ref is refused with --type
  conditional, which has no safe degradation - omit --ref to bond a
  conditional arm as a sibling.

Phase control:
  By default, spawned protos follow the target's phase:
  - Attaching to mol (Ephemeral=false) → spawns as persistent (Ephemeral=false)
  - Attaching to ephemeral issue (Ephemeral=true) → spawns as ephemeral (Ephemeral=true)

  Override with:
  --pour  Force spawn as liquid (persistent, Ephemeral=false)
  --ephemeral  Force spawn as vapor (ephemeral, Ephemeral=true, excluded from Dolt sync via dolt_ignore)

Dynamic bonding (Christmas Ornament pattern):
  Use --ref to specify a custom child reference with variable substitution.
  This creates IDs like "parent.child-ref" instead of random hashes.

  Example:
    bd mol bond mol-worker-arm bd-patrol --ref arm-&#123;&#123;worker_name&#125;&#125; --var worker_name=ace
    # Creates: bd-patrol.arm-ace (and children like bd-patrol.arm-ace.capture)

Use cases:
  - Found important bug during patrol? Use --pour to persist it
  - Need ephemeral diagnostic on persistent feature? Use --ephemeral
  - Spawning per-worker arms on a patrol? Use --ref for readable IDs

Examples:
  bd mol bond mol-feature mol-deploy                    # Compound proto
  bd mol bond mol-feature mol-deploy --type parallel    # Run in parallel
  bd mol bond mol-feature bd-abc123                     # Attach proto to molecule
  bd mol bond bd-abc123 bd-def456                       # Join two molecules
  bd mol bond mol-critical-bug wisp-patrol --pour       # Persist found bug
  bd mol bond mol-temp-check bd-feature --ephemeral          # Ephemeral diagnostic
  bd mol bond mol-arm bd-patrol --ref arm-&#123;&#123;name&#125;&#125; --var name=ace  # Dynamic child ID

```
bd mol bond <A> <B> [flags]
```

**Aliases:** fart

**Flags:**

```
      --as string         Custom title for compound proto (proto+proto only)
      --dry-run           Preview what would be created
      --ephemeral         Force spawn as vapor (ephemeral, Ephemeral=true)
      --pour              Force spawn as liquid (persistent, Ephemeral=false)
      --ref string        Custom child reference with {{var}} substitution (e.g., arm-{{polecat_name}})
      --type string       Bond type: sequential, parallel, or conditional (default "sequential")
      --var stringArray   Variable substitution for spawned protos (key=value)
```

#### bd mol burn

Burn a molecule, deleting it without creating a digest.

Unlike squash (which creates a permanent digest before deletion), burn
completely removes the molecule with no trace. Use this for:
  - Abandoned patrol cycles
  - Crashed or failed workflows
  - Test/debug molecules you don't want to preserve

The burn operation differs based on molecule phase:
  - Wisp (ephemeral): Direct delete
  - Mol (persistent): Cascade delete (syncs to remotes)

CAUTION: This is a destructive operation. The molecule's data will be
permanently lost. If you want to preserve a summary, use 'bd mol squash'.

Example:
  bd mol burn bd-abc123              # Delete molecule with no trace
  bd mol burn bd-abc123 --dry-run    # Preview what would be deleted
  bd mol burn bd-abc123 --force      # Skip confirmation
  bd mol burn bd-a1 bd-b2 bd-c3      # Batch delete multiple wisps

```
bd mol burn <molecule-id> [molecule-id...] [flags]
```

**Flags:**

```
      --dry-run   Preview what would be deleted
      --force     Skip confirmation prompt
```

#### bd mol current

Show where you are in a molecule workflow.

If molecule-id is given, show status for that molecule.
If not given, infer from in_progress issues assigned to current agent.

The output shows all steps with status indicators:
  [done]     - Step is complete (closed)
  [current]  - Step is in_progress (you are here)
  [ready]    - Step is ready to start (unblocked)
  [blocked]  - Step is blocked by dependencies
  [pending]  - Step is waiting

For large molecules (&gt;100 steps), a summary is shown instead.
Use --limit or --range to view specific steps:
  bd mol current &lt;id&gt; --limit 50       # Show first 50 steps
  bd mol current &lt;id&gt; --range 100-150  # Show steps 100-150

```
bd mol current [molecule-id] [flags]
```

**Flags:**

```
      --for string     Show molecules for a specific agent/assignee
      --limit int      Maximum number of steps to display (0 = auto, use 'all' threshold)
      --range string   Display specific step range (e.g., '1-50', '100-150')
```

#### bd mol distill

Distill a molecule by extracting a reusable formula from an existing epic.

This is the reverse of pour: instead of formula → molecule, it's molecule → formula.

The distill command:
  1. Loads the existing epic and all its children
  2. Converts the structure to a .formula.json file
  3. Replaces concrete values with &#123;&#123;variable&#125;&#125; placeholders (via --var flags)

Use cases:
  - Team develops good workflow organically, wants to reuse it
  - Capture tribal knowledge as executable templates
  - Create starting point for similar future work

Variable syntax (both work - we detect which side is the concrete value):
  --var branch=feature-auth    Spawn-style: variable=value (recommended)
  --var feature-auth=branch    Substitution-style: value=variable

Output locations (first writable wins):
  1. &lt;resolved-beads-dir&gt;/formulas/ (project-level, default)
  2. &lt;checkout-root&gt;/.beads/formulas/ (repo-local formulas)
  3. ~/.beads/formulas/     (user-level, if project not writable)

Examples:
  bd mol distill bd-o5xe my-workflow
  bd mol distill bd-abc release-workflow --var feature_name=auth-refactor

```
bd mol distill <epic-id> [formula-name] [flags]
```

**Flags:**

```
      --dry-run           Preview what would be created
      --output string     Output directory for formula file
      --var stringArray   Replace value with {{variable}} placeholder (variable=value)
```

#### bd mol last-activity

Show the most recent activity timestamp for a molecule.

Returns the timestamp of the most recent change to any step in the molecule,
making it easy to detect stale or stuck molecules.

Activity sources:
  step_closed      - A step was closed
  step_updated     - A step was updated (claimed, edited, etc.)
  molecule_updated - The molecule root itself was updated

Examples:
  bd mol last-activity hq-wisp-0laki
  bd mol last-activity hq-wisp-0laki --json

```
bd mol last-activity <molecule-id>
```

#### bd mol pour

Pour a proto into a persistent mol - like pouring molten metal into a mold.

This is the chemistry-inspired command for creating PERSISTENT work from templates.
The resulting mol is stored as persistent beads in the issue database and
syncs like any other bead (bd dolt push / pull).

Phase transition: Proto (solid) -&gt; pour -&gt; Mol (liquid)

WHEN TO USE POUR vs WISP:
  pour (liquid): Persistent work that needs audit trail
    - Feature implementations spanning multiple sessions
    - Work you may need to reference later
    - Anything worth preserving in git history

  wisp (vapor): Ephemeral work that auto-cleans up
    - Release workflows (one-time execution)
    - Operational loops and recurring cycles
    - Health checks and diagnostics
    - Any operational workflow without audit value

TIP: Formulas can specify phase:"vapor" to recommend wisp usage.
     If you pour a vapor-phase formula, you'll get a warning.

Examples:
  bd mol pour mol-feature --var name=auth    # Persistent feature work
  bd mol pour mol-review --var pr=123        # Persistent code review

```
bd mol pour <proto-id> [flags]
```

**Flags:**

```
      --assignee string      Assign the root issue to this agent/user
      --attach strings       Proto to attach after spawning (repeatable)
      --attach-type string   Bond type for attachments: sequential, parallel, or conditional (default "sequential")
      --dry-run              Preview what would be created
      --var stringArray      Variable substitution (key=value); a name the proto cannot consume is an error
```

#### bd mol progress

Show efficient progress summary for a molecule.

This command uses indexed queries to count progress without loading all steps,
making it suitable for very large molecules (millions of steps).

If no molecule-id is given, shows progress for any molecule you're working on.

Output includes:
  - Progress: completed / total (percentage)
  - Current step: the in-progress step (if any)
  - Rate: steps/hour based on closure times
  - ETA: estimated time to completion

Example:
  bd mol progress bd-hanoi-xyz

```
bd mol progress [molecule-id]
```

#### bd mol ready

Find molecules where a gate has closed and the workflow is ready to resume.

This command discovers molecules waiting at a gate step where:
1. The molecule has a gate bead that blocks a step
2. The gate bead is now closed (condition satisfied)
3. The blocked step is now ready to proceed
4. No agent currently has this molecule hooked

This enables discovery-based resume without explicit waiter tracking.
The patrol system uses this to find and dispatch gate-ready molecules.

For a formula step declared type = "gate" with a [steps.gate] block, the
gate bead is an exit-gate that the step's own task blocks, so the ready
step is the one that follows the gate, not that task.

Examples:
  bd mol ready --gated           # Find all gate-ready molecules
  bd mol ready --gated --json    # JSON output for automation

```
bd mol ready --gated [flags]
```

**Flags:**

```
      --gated   Find molecules ready for gate-resume dispatch (always on for this subcommand)
```

#### bd mol seed

Verify that a formula is accessible and can be cooked.

The seed command checks formula search paths to ensure a formula exists
and can be loaded. This is useful for verifying system health before
attempting to spawn work from a formula.

Formula search paths (checked in order):
  1. &lt;resolved-beads-dir&gt;/formulas/ (active project)
  2. &lt;checkout-root&gt;/.beads/formulas/ (repo-local formulas)
  3. ~/.beads/formulas/ (user level)
  4. $GT_ROOT/.beads/formulas/ (shared workspace root, if GT_ROOT set)

Examples:
  bd mol seed mol-feature                 # Verify specific formula
  bd mol seed mol-review --var name=test  # Verify with variable substitution

```
bd mol seed <formula-name> [flags]
```

**Flags:**

```
      --var stringArray   Variable substitution for condition filtering (key=value)
```

#### bd mol show

Show molecule structure and details.

A molecule's steps are the issues linked to its root by parent-child
dependencies (bd create --parent, bd mol pour); an id that merely looks
hierarchical, like bd-xyz.4, does not make an issue a step.

The --parallel flag highlights parallelizable steps:
  - Steps with no blocking dependencies can run in parallel
  - Shows which steps are ready to start now
  - Identifies parallel groups (steps that can run concurrently)

Example:
  bd mol show bd-patrol --parallel

```
bd mol show <molecule-id> [flags]
```

**Flags:**

```
  -p, --parallel   Show parallel step analysis
```

#### bd mol squash

Squash a molecule's ephemeral children into a single digest issue.

This command collects all ephemeral child issues of a molecule (Ephemeral=true),
generates a summary digest, and promotes the wisps to persistent by
clearing their Wisp flag (or optionally deletes them).

The squash operation:
  1. Loads the molecule and all its children
  2. Filters to only wisps (ephemeral issues with Ephemeral=true)
  3. Generates a digest (summary of work done)
  4. Creates a permanent digest issue (Ephemeral=false)
  5. Clears Wisp flag on children (promotes to persistent)
     OR keeps them with --keep-children (default: delete)

AGENT INTEGRATION:
Use --summary to provide an AI-generated summary. This keeps bd as a pure
tool - the calling agent (orchestrator worker, Claude Code, etc.) is responsible
for generating intelligent summaries. Without --summary, a basic concatenation
of child issue content is used.

This is part of the wisp workflow: spawn creates wisps,
execution happens, squash compresses the trace into an outcome (digest).

Example:
  bd mol squash bd-abc123                    # Squash and promote children
  bd mol squash bd-abc123 --dry-run          # Preview what would be squashed
  bd mol squash bd-abc123 --keep-children    # Keep wisps after digest
  bd mol squash bd-abc123 --summary "Agent-generated summary of work done"

```
bd mol squash <molecule-id> [flags]
```

**Flags:**

```
      --dry-run          Preview what would be squashed
      --keep-children    Don't delete ephemeral children after squash
      --summary string   Agent-provided summary (bypasses auto-generation)
```

#### bd mol stale

Detect molecules (epics with children) whose children are all closed
with completing reasons, but the root is still open.

A molecule is considered stale if:
  1. Every child is closed with a completing reason (not duplicate/wontfix/superseded)
  2. Root issue is still open
  3. Not assigned to anyone (optional, use --unassigned)
  4. Is blocking other work (optional, use --blocking)

Review whether epic scope is actually finished before closing — child
closure alone does not prove the epic's stated work is done (GH#5026).

Examples:
  bd mol stale              # List all stale molecules
  bd mol stale --json       # Machine-readable output
  bd mol stale --blocking   # Only show those blocking other work
  bd mol stale --unassigned # Only show unassigned molecules
  bd mol stale --all        # Include molecules with 0 children

```
bd mol stale [flags]
```

**Flags:**

```
      --all          Include molecules with 0 children
      --blocking     Only show molecules blocking other work
      --unassigned   Only show unassigned molecules
```

#### bd mol wisp

Create or manage wisps - EPHEMERAL molecules for operational workflows.

When called with a proto-id argument, creates a wisp from that proto.
When called with a subcommand (list, gc), manages existing wisps.

Wisps are issues with Ephemeral=true in the main database. They're stored
locally but NOT synced via git.

WHEN TO USE WISP vs POUR:
  wisp (vapor): Ephemeral work that auto-cleans up
    - Release workflows (one-time execution)
    - Operational loops and recurring cycles
    - Health checks and diagnostics
    - Any operational workflow without audit value

  pour (liquid): Persistent work that needs audit trail
    - Feature implementations spanning multiple sessions
    - Work you may need to reference later
    - Anything worth preserving in git history

TIP: Formulas can specify phase:"vapor" to recommend wisp usage.
     If you use pour on a vapor-phase formula, you'll get a warning.

The wisp lifecycle:
  1. Create: bd mol wisp &lt;proto&gt; or bd create --ephemeral
  2. Execute: Normal bd operations work on wisp issues
  3. Squash: bd mol squash &lt;id&gt; (clears Ephemeral flag, promotes to persistent)
  4. Or burn: bd mol burn &lt;id&gt; (deletes without creating digest)

Examples:
  bd mol wisp beads-release --var version=1.0  # Release workflow
  bd mol wisp mol-my-workflow                  # Ephemeral operational cycle
  bd mol wisp list                             # List all wisps
  bd mol wisp gc                               # Garbage collect old wisps

Subcommands:
  list  List all wisps in current context
  gc    Garbage collect orphaned wisps

```
bd mol wisp [proto-id] [flags]
bd mol wisp [command]
```

**Flags:**

```
      --dry-run           Preview what would be created
      --root-only         Create only the root issue (no child step issues)
      --var stringArray   Variable substitution (key=value); a name the proto cannot consume is an error
```

##### bd mol wisp create

Create a wisp from a proto - sublimation from solid to vapor.

This is the chemistry-inspired command for creating ephemeral work from templates.
The resulting wisp is stored in the main database with Ephemeral=true and NOT synced via git.

Phase transition: Proto (solid) -&gt; Wisp (vapor)

Use wisp for:
  - Operational loops and recurring cycles
  - Health checks and monitoring
  - One-shot orchestration runs
  - Routine operations with no audit value

The wisp will:
  - Be stored in main database with Ephemeral=true flag
  - NOT be synced via git
  - Either evaporate (burn) or condense to digest (squash)

Examples:
  bd mol wisp create mol-patrol                    # Ephemeral patrol cycle
  bd mol wisp create mol-health-check              # One-time health check
  bd mol wisp create mol-diagnostics --var target=db  # Diagnostic run

```
bd mol wisp create <proto-id> [flags]
```

**Flags:**

```
      --dry-run           Preview what would be created
      --root-only         Create only the root issue (no child step issues)
      --var stringArray   Variable substitution (key=value); a name the proto cannot consume is an error
```

##### bd mol wisp gc

Garbage collect old or abandoned wisps from the database.

A wisp is considered abandoned if:
  - It hasn't been updated in --age duration and is not closed
  - AND it is not live work: blocked steps (waiting on a dependency), pinned
    beads, and any step whose status category is wip (in_progress, blocked,
    hooked) or frozen (deferred, pinned) are never reclaimed by age, no matter
    how long they have been waiting (GH#4394). Custom statuses count by their
    configured category, so only plain open (active) and closed (done) steps
    are age-reclaimable. If the blocked set or the custom-status list cannot be
    read, the GC aborts rather than risk reclaiming live steps.

Wisps that depend on an abandoned wisp are deleted with it, closed ones
included even without --all, but only if they too haven't been updated in
--age duration and are not live work. A dependent that is too young is
spared and loses its edge to the deleted wisp: an open one is collected once
it ages out, a closed one only by --all, --closed or 'bd purge'.

Abandoned wisps are deleted without creating a digest. Use 'bd mol squash'
if you want to preserve a summary before garbage collection.

Use --closed to purge ALL closed wisps (regardless of age). This is the
fastest way to reclaim space from accumulated wisp bloat. Safe by default:
requires --force to actually delete.

--closed --force deletes in batches of 200 wisps, each committed on its own,
so a failure keeps the batches already committed. The summary then reports
only the deletions that committed, plus remaining_count, error and hint in
--json output, and the command exits nonzero; rerun it to delete the rest.
A scan reads at most 5000 closed wisps: when it reaches that limit the output
says more may remain (candidates_capped in --json), even if every wisp it
read was excluded.

Note: This uses time-based cleanup, appropriate for ephemeral wisps.
For graph-pressure staleness detection (blocking other work), see 'bd mol stale'.

Examples:
  bd mol wisp gc                                    # Clean abandoned wisps (default: 1h threshold)
  bd mol wisp gc --dry-run                          # Preview what would be cleaned
  bd mol wisp gc --age 24h                          # Custom age threshold
  bd mol wisp gc --all                              # Also clean closed wisps older than threshold
  bd mol wisp gc --closed                           # Preview closed wisp deletion
  bd mol wisp gc --closed --force                   # Delete all closed wisps
  bd mol wisp gc --closed --dry-run                 # Explicit dry-run (same as no --force)
  bd mol wisp gc --exclude-type agent,rig           # Protect agent and rig wisps from GC
  bd mol wisp gc --closed --force --exclude-type mol # Delete closed wisps except mol type

```
bd mol wisp gc [flags]
```

**Flags:**

```
      --age string             Age threshold for abandoned wisp detection (default "1h")
      --all                    Also clean closed wisps older than threshold
      --closed                 Delete all closed wisps (ignores --age threshold)
      --dry-run                Preview what would be cleaned
      --exclude-type strings   Exclude wisps of these types from GC (comma-separated, e.g., agent,rig)
  -f, --force                  Actually delete (default: preview only)
```

##### bd mol wisp list

List all wisps (ephemeral molecules) in the current context.

Wisps are issues with Ephemeral=true in the main database. They are stored
locally but not synced via git.

The list shows:
  - ID: Issue ID of the wisp
  - Title: Wisp title
  - Status: Current status (open, in_progress, closed)
  - Started: When the wisp was created
  - Updated: Last modification time

Old wisp detection:
  - Old wisps haven't been updated in 24+ hours
  - Use 'bd mol wisp gc' to clean up old/abandoned wisps

Examples:
  bd mol wisp list              # List all wisps
  bd mol wisp list --json       # JSON output for programmatic use
  bd mol wisp list --all        # Include closed wisps

```
bd mol wisp list [flags]
```

**Flags:**

```
      --all           Include closed wisps
      --type string   Filter by issue type (e.g., agent, task, patrol)
```

### bd notion

Commands for syncing issues between beads and Notion.

```
bd notion [command]
```

#### bd notion connect

Connect bd to an existing Notion database or data source

```
bd notion connect [flags]
```

**Flags:**

```
      --url string   Existing Notion database or data source URL
```

#### bd notion init

Create a dedicated Beads database in Notion

```
bd notion init [flags]
```

**Flags:**

```
      --parent string   Parent page ID
      --title string    Database title (default "Beads Issues")
```

#### bd notion pull

Pull one or more items from Notion.

Accepts bead IDs or external references as positional arguments.
Equivalent to: bd notion sync --pull --issues &lt;refs&gt;

```
bd notion pull [refs...] [flags]
```

**Flags:**

```
      --dry-run   Preview pull without making changes
```

#### bd notion push

Push one or more beads issues to Notion.

Accepts bead IDs as positional arguments.
Equivalent to: bd notion sync --push --issues &lt;ids&gt;

```
bd notion push [bead-ids...] [flags]
```

**Flags:**

```
      --dry-run   Preview push without making changes
```

#### bd notion status

Show Notion sync status

```
bd notion status
```

#### bd notion sync

Synchronize issues between beads and Notion.

By default this performs bidirectional sync. Use --pull or --push to limit direction.

```
bd notion sync [flags]
```

**Flags:**

```
      --create-only     Only create missing remote pages, do not update existing ones
      --dry-run         Preview changes without making mutations
      --issues string   Comma-separated bead IDs to sync selectively (e.g., bd-abc,bd-def). Mutually exclusive with --parent.
      --parent string   Limit push to this bead and its descendants (push only). Mutually exclusive with --issues.
      --prefer-local    On conflict, keep the local beads version
      --prefer-notion   On conflict, use the Notion version
      --pull            Only pull issues from Notion
      --push            Only push issues to Notion
      --state string    Issue state to sync: open, closed, or all (default "all")
```

### bd orphans

Identify orphaned issues - issues that are referenced in commit messages but remain open or in_progress in the database.

This helps identify work that has been implemented but not formally closed.

Examples:
  bd orphans              # Show orphaned issues
  bd orphans --json       # Machine-readable output
  bd orphans --details    # Show full commit information
  bd orphans --fix        # Close orphaned issues with confirmation
  bd orphans --label theme:personal             # Only orphans with this label
  bd orphans --label-any theme:personal,theme:ventures  # Orphans with either label

```
bd orphans [flags]
```

**Flags:**

```
      --details             Show full commit information
  -f, --fix                 Close orphaned issues with confirmation
  -l, --label strings       Filter by labels (AND: must have ALL). Can combine with --label-any
      --label-any strings   Filter by labels (OR: must have AT LEAST ONE). Can combine with --label
```

### bd ready

Show ready work (open issues with no active blockers).

Excludes in_progress, blocked, deferred, and hooked issues. This uses the
GetReadyWork API which applies blocker-aware semantics to find truly claimable work.

Note: 'bd list --ready' uses the same blocker-aware ready-work semantics.

Use --mol to filter to a specific molecule's steps:
  bd ready --mol bd-patrol   # Show ready steps within molecule

Use --gated to find molecules ready for gate-resume dispatch:
  bd ready --gated           # Find molecules where a gate closed

Use --claim to atomically claim the first ready issue matching the filters:
  bd ready --claim --json

This is useful for agents executing molecules to see which steps can run next.

```
bd ready [flags]
```

**Flags:**

```
  -a, --assignee string              Filter by assignee
      --brief                        Omit the free-form text (description, design, acceptance criteria, notes, payload, waiters) from each row. Filters that read those fields still select on them. An omitted field is indistinguishable from an empty one; fetch a whole issue with bd show. Requires --json, and cannot be combined with --claim, --gated, --mol or --explain.
      --claim                        Atomically claim the first ready issue matching the filters
      --exclude-label strings        Exclude issues that have ANY of these labels
      --exclude-type strings         Exclude issue types from results (comma-separated or repeatable, e.g., --exclude-type=convoy,epic)
      --explain                      Show dependency-aware reasoning for why issues are ready or blocked
      --flat                         Alias for --plain, spelled the way bd list spells it
      --gated                        Find molecules ready for gate-resume dispatch
      --has-metadata-key string      Filter issues that have this metadata key set
      --include-deferred             Include issues with future defer_until timestamps
      --include-ephemeral            Include ephemeral issues (wisps) in results
  -l, --label strings                Filter by labels (AND: must have ALL). Can combine with --label-any
      --label-any strings            Filter by labels (OR: must have AT LEAST ONE). Can combine with --label
      --label-pattern string         Filter by label glob pattern (e.g., 'tech-*' matches tech-debt, tech-legacy)
      --label-regex string           Filter by label regex pattern (e.g., 'tech-(debt|legacy)')
  -n, --limit int                    Maximum issues to show (use 0 for unlimited) (default 100)
      --max-rows int                 Hard upper bound on rows fetched from storage. Returns a non-zero exit (code 2) and an error to stderr if exceeded. 0 disables (the default). Overrides BEADS_MAX_ROWS for this invocation. Useful in CI/agent rigs that want a circuit breaker against pathological queries. Not supported under --proxied-server: an explicit --max-rows or BEADS_MAX_ROWS cap errors out rather than silently going unenforced.
      --metadata-field stringArray   Filter by metadata field (key=value, repeatable)
      --mol string                   Filter to steps within a specific molecule
      --mol-type string              Filter by molecule type: swarm, patrol, or work
      --offset int                   Skip the first N matching results (0-based). Only supported under --proxied-server.
      --parent string                Filter to descendants of this bead/epic
      --plain                        Display issues as a plain numbered list
      --pretty                       Display issues in a tree format with status/priority symbols (default true)
  -p, --priority int                 Filter by priority
  -s, --sort string                  Sort policy: priority (default), hybrid, oldest (default "priority")
      --ttl duration                 With --claim: the claim's lease expires this long from now (a Go duration such as 30m or 2h) instead of after the default lease length. Each bd heartbeat resets the expiry to now plus its own --ttl, or the default length without one, so pass the same --ttl on every heartbeat. A re-claim of an issue you already hold leaves its lease unchanged, and a wisp has no lease. Refused on a remote bd serve backend
  -t, --type string                  Filter by issue type (task, bug, feature, epic, decision, merge-request). Aliases: mr→merge-request, feat→feature, mol→molecule, dec/adr→decision
  -u, --unassigned                   Show only unassigned issues
```

### bd rename

Rename an issue from one ID to another.

This updates:
- The issue's primary ID
- Dependencies pointing to/from this issue
- Labels, comments, and events, which move to the new ID
- Mentions of the old ID in the title, description, design, notes,
  acceptance criteria and close reason of every issue, the renamed one
  included

A mention is the old ID on its own. A longer ID that starts or ends with the
old ID, such as a child &lt;old-id&gt;.1, is a different issue and is left alone.

Comment text is not rewritten, and neither is a possible short form of a
child ID, such as 12x.39 for abc-12x.39: either may mean another issue.
After the rename, bd rename lists each issue and field it rewrote, each
comment or field it left naming the old ID or a possible short form of it,
an update that failed (it may still have landed), and anything it could not
check. A failed reference update does not undo the rename.

Examples:
  bd rename bd-w382l bd-dolt     # Rename to memorable ID
  bd rename gt-abc123 gt-auth    # Use descriptive ID

Note: The new ID must use a valid prefix for this database.

```
bd rename <old-id> <new-id>
```

### bd schema

Print the JSON Schema for bd's canonical output record types.

The schema is reflected from the same Go structs bd serializes, so it stays in
lockstep with the actual --json / export output. Use it to generate typed
consumer models (datamodel-code-generator, quicktype, ...) rather than
hand-maintaining them.

  bd schema | jq '.types.issue'        # the issue record schema
  bd schema | jq '.types.dependency'   # the dependency record schema

```
bd schema
```

### bd serve

Serve the beads HTTP API — the same work surface the CLI answers, for
automation clients that would otherwise fork a bd subprocess per call.

The wire contract is described by an OpenAPI document (/v0); GET
/v0/beads/context reports which operations this build actually implements.

DEPLOYMENT

  Pass an explicit port. The default 127.0.0.1:0 takes an ephemeral one, which
  is right for ad-hoc and test use — where the bound address printed on stdout
  is read immediately — but carries no mutual exclusion: two serves against one
  workspace then run side by side on different ports with no way to enumerate
  them. On a fixed port the second one fails to bind, which is the intended
  behavior. Concurrent serves are data-safe either way; claims are arbitrated
  in the SQL server.

  Run it under a supervisor. bd shuts down gracefully on SIGHUP as well as
  SIGINT and SIGTERM, so closing the terminal of a foreground bd serve stops it.

PROBES

  GET /healthz is LIVENESS only: it answers from the process and never touches
  the database, so it stays green while the database is unreachable. For
  readiness use GET /v0/beads/ready?limit=1 — a real query, where 200 means
  ready and 503 means live but not ready.

AUTHENTICATION

  Optional, and off by default on loopback — where the trust model is the
  loopback boundary itself, the same one the database behind it already relies
  on. --auth-token-file turns it on: every operation except GET /healthz then
  requires an "Authorization: Bearer &lt;token&gt;" header, GET /v0/beads/context
  included, because it reports the repo root, beads directory and database name.

  The file holds ONE TOKEN PER LINE and every line is accepted. That is the
  rotation mechanism: write the new token alongside the old, roll the clients
  over, then delete the old line. The file is re-read while the server runs, so
  both the addition and the removal take effect within about a second and
  neither needs a restart. Write it atomically (a temp file plus rename; a
  Kubernetes secret mount already does this).

  There is deliberately no --auth-token flag. A credential passed as an
  argument is readable by every local user in the process listing.

  --allow-non-loopback REQUIRES a token file. Beyond loopback, reaching the
  address would otherwise be the whole authorization: any peer could read every
  issue and claim work as any actor. --insecure-no-auth is the explicit,
  auditable way to say you meant that anyway.

  The Host allowlist is what a service deployment usually trips over first. The
  DNS-rebinding check answers only to loopback spellings and the bind address,
  so a client dialing a service name gets 400 on every request; enumerate the
  names it dials with --allowed-host (repeatable). Matching is exact — no
  wildcards — and the startup log line prints the effective allowlist.

WHAT THIS DOES NOT DO

  No TLS. Even with a token, the credential and every issue body travel in
  plaintext, so a deployment beyond loopback has to supply confidentiality
  itself — a service mesh, or a network boundary you already trust.

  Hooks do not fire. A hook is a user-controlled subprocess per mutation: in a
  concurrent server that is an unbounded latency multiplier and an orphaned
  child at shutdown, and its working-directory-derived hook lookup is
  meaningless in a server process. A CLI claim runs on_update; an HTTP claim
  does not.

  The per-command auto-commit machinery does not run. Durability is per request:
  a successful claim commits inside its own transaction, exactly as a proxied
  CLI claim does today.

  An actor on an HTTP request is caller-asserted provenance for the audit trail,
  not authenticated identity — the same thing it has always been on the CLI,
  where any local process can pass any --actor.

  It does not run under --readonly, and refuses to start rather than binding.
  Every server it binds publishes the issue-claim operation, and the capability
  set it advertises is a property of the build rather than of the flags on the
  process that started it — so a read-only server would advertise a write it
  could never land.

DESTRUCTIVE OPERATIONS

  POST /v0/beads/issues:sweep deletes closed beads in bulk — the operation
  behind bd purge and bd prune — and nothing it deletes comes back. It shares
  the library surface those commands call, so it inherits their guards: pinned
  beads are never swept, and a durable sweep with neither a cutoff nor an id
  pattern is refused rather than clearing every closed bead in the workspace.
  Combined with the trust model above, that means anyone who can reach this
  address can erase closed work; bind it accordingly.

```
bd serve [flags]
```

**Flags:**

```
      --addr string                    Address to bind as IP:PORT; the host must be a numeric IP literal, and port 0 takes an ephemeral port (default "127.0.0.1:0")
      --allow-non-loopback             Permit a bind beyond loopback. Requires --auth-token-file, since reaching the address would otherwise be the whole authorization
      --allowed-host stringArray       Additional Host header value to answer to, e.g. a service DNS name. Repeatable; matched exactly, with no wildcards
      --auth-token-file string         Require an Authorization: Bearer token from this file, one token per line, all accepted. Re-read while running, so rewriting it rotates tokens without a restart (env BEADS_SERVE_TOKEN_FILE)
      --insecure-no-auth               Serve a non-loopback bind with NO authentication. Every peer that can reach the address gets full read and claim access
      --large-apply-ceiling duration   Whole-run budget for a POST issues:batchApply request over 100 items (a ceiling, not a target; requests at or under 100 items are unaffected). Must be positive. The orchestrator's stop grace must be at least this long plus 5s, or an external SIGKILL can cut off an in-flight large apply a graceful drain would otherwise have waited out; see engdocs/SERVE_RUNBOOK.md (default 5m0s)
      --protocol string                Wire protocol to serve: v0, bdp or both. [EXPERIMENTAL] bdp serves BDP 0.2.3 at /v-bdp (engdocs/design/bdp.md); both serves it beside /v0 (default "v0")
```

### bd ship

Ship a capability to satisfy cross-project dependencies.

This command:
  1. Finds issue with export:&lt;capability&gt; label
  2. Validates issue is closed (or --force to override)
  3. Adds provides:&lt;capability&gt; label

External projects can depend on this capability using:
  bd dep add &lt;issue&gt; external:&lt;project&gt;:&lt;capability&gt;

The capability is resolved when the external project has a closed issue
with the provides:&lt;capability&gt; label.

Examples:
  bd ship mol-run-assignee              # Ship the mol-run-assignee capability
  bd ship mol-run-assignee --force      # Ship even if issue is not closed
  bd ship mol-run-assignee --dry-run    # Preview without making changes

```
bd ship <capability> [flags]
```

**Flags:**

```
      --dry-run   Preview without making changes
      --force     Ship even if issue is not closed
```

### bd undefer

Undefer issues to restore them to open status.

This brings issues back from the icebox so they can be worked on again.
Issues will appear in 'bd ready' if they have no blockers.

If an issue carries a defer_until timestamp but its status isn't
"deferred" (e.g. after an explicit --status change), undefer clears
the stray timestamp without touching status.

Examples:
  bd undefer bd-abc        # Undefer a single issue
  bd undefer bd-abc bd-def # Undefer multiple issues

```
bd undefer [id...]
```

### bd version

Print version information

```
bd version
```
