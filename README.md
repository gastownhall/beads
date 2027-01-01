# bd - Beads

**Distributed graph issue tracker for AI agents, powered by [Dolt](https://github.com/dolthub/dolt).**

**Platforms:** macOS, Linux, Windows, FreeBSD

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

> <img src="docs/images/favicon.png" alt="" width="48" height="48" align="left">
>
> Beads is managed by Gas City, Inc. along with an amazing community. If you're interested in a hosted version of Beads to share with your team, check out [Beads Cloud](https://gascity.com).

This README and the [documentation](https://beads.gascity.com/) cover [Beads 1.5.1](https://github.com/gastownhall/beads/releases/tag/v1.5.1), the latest stable release.

Beads provides a persistent, structured memory for coding agents. It replaces messy markdown plans with a dependency-aware graph, allowing agents to handle long-horizon tasks without losing context.

```mermaid
flowchart LR
    create["bd create<br/>new bead"] --> depgraph["dependency<br/>graph"]
    depgraph --> ready["bd ready<br/>claimable work"]
    ready --> claim["bd update --claim<br/>agent takes it"]
    claim --> close["bd close<br/>work done"]
    close -->|blockers released| ready
    depgraph <-->|"bd dolt push / pull"| remote[("other machines<br/>and agents")]
```

## ⚡ Quick Start

```bash
# Install beads CLI (system-wide - don't clone this repo into your project)
brew install beads

# Initialize in YOUR project
cd your-project
bd init

# Optional: refresh or install richer instructions for your agent
bd setup codex    # Codex CLI - installs skill, AGENTS.md guidance, and hooks
bd setup claude   # Claude Code - installs hooks/settings
bd setup factory  # Factory.ai Droid - creates/updates AGENTS.md
```

**Note:** Beads is a CLI tool you install once and use everywhere. You don't need to clone this repository into your project.

`bd init` creates or updates `AGENTS.md` by default so agents can discover the beads workflow, and also installs the project Claude Code, Codex, and Cursor integrations unless you pass `--skip-agents` or `--stealth`. Use `bd setup --list` to see supported integrations, including `bd setup codex`, `bd setup factory`, `bd setup claude`, `bd setup mux`, `bd setup cursor`, and more. See [Agent and IDE setup](docs/getting-started/ide-setup.md).

Manual copy-paste is only for unsupported agents, existing projects where you cannot rerun `bd init`/`bd setup`, or custom instruction files. In those cases, run `bd onboard` and paste the printed snippet into the file your agent reads.

If your agent is not covered by `bd setup`, add this minimal `AGENTS.md` section:

```markdown
This project uses bd (beads) for issue tracking.

- Run `bd prime` for workflow context and command guidance.
- Use `bd ready`, `bd show <id>`, `bd update <id> --claim`, and `bd close <id>`.
- Use `bd remember "a project insight"` for durable project facts; keep per-operator preferences in your harness's own memory.
- Do not use markdown TODO lists for task tracking.
```

## 🛠 Features

* **[Dolt](https://github.com/dolthub/dolt)-Powered:** Version-controlled SQL database with cell-level merge, native branching, and built-in sync via Dolt remotes.
* **Agent-Optimized:** JSON output, dependency tracking, and auto-ready task detection.
* **Zero Conflict:** Hash-based IDs (`bd-a1b2`) prevent merge collisions in multi-agent/multi-branch workflows.
* **Compaction:** Semantic "memory decay" summarizes old closed tasks to save context window.
* **Messaging:** Message issue type with threading (`--thread`), ephemeral lifecycle, and mail delegation.
* **Graph Links:** `relates-to`, `duplicates`, `supersedes`, and `replies-to` for knowledge graphs.

## 📖 Essential Commands

| Command | Action |
| --- | --- |
| `bd ready` | List tasks with no open blockers. |
| `bd create "Title" -p 0` | Create a P0 task. |
| `bd update <id> --claim` | Atomically claim a task (sets assignee + in_progress). |
| `bd dep add <blocked> <blocker>` | Make the first task wait for the second. |
| `bd show <id>` | View task details. Use `bd history <id> --events` for the audit trail. |
| `bd prime` | Print agent workflow context and persistent memories. |
| `bd remember "a project insight"` | Store project memory that `bd prime` injects later. |
| `bd recall a-project-insight` | Recall the memory using the key printed by `bd remember`. |

Date flags such as `--due` and `--defer` accept `+6h`, `tomorrow` or `2027-11-07`.
If you include a time, **include seconds** (`2027-11-07 08:30:00`).
Without seconds, Beads can save the wrong date. See [date formats and filters](docs/core-concepts/issues.md#creating-issues).

## 🔗 Hierarchy & Workflow

Beads supports hierarchical IDs for epics:

* `bd-a3f8` (Epic)
* `bd-a3f8.1` (Task)
* `bd-a3f8.1.1` (Sub-task)

In 1.4.0 and 1.4.1, plain `bd defer` leaves a parent's children visible.
Deferring a parent to a date (`bd defer --until`) hides its direct children from `bd ready` too.
`bd ready --include-deferred` lists those children again; the deferred parent
itself still stays out of the listing. Once a dated deferral's date passes, the
next `bd ready` returns the parent to open, and its children with it. A read
that cannot write that change, such as `bd --readonly ready`, keeps the
children hidden until a writable read has woken the parent.

**Stealth Mode:** Run `bd init --stealth` to use Beads locally without committing files to the main repo. Perfect for personal use on shared projects. See [Git-Free Usage](#-git-free-usage) below.

**Contributor vs Maintainer:** When working on open-source projects:

* **Contributors** (forked repos): Run `bd init --contributor` to route planning issues to a separate repo (e.g., `~/.beads-planning`). Keeps experimental work out of PRs.
* **Maintainers** (write access): Beads auto-detects maintainer role via SSH URLs or HTTPS with credentials. Only need `git config beads.role maintainer` if using GitHub HTTPS without credentials but you have write access.

## 📦 Installation

Choose one method.

```bash
brew install beads           # macOS / Linux (recommended)
npm install -g @beads/bd     # Node.js users
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

**Other methods:** [go install](docs/getting-started/installation.md#go-install-and-build-dependencies) | [from source](docs/getting-started/installation.md#build-dependencies-contributors-only) | [Windows](docs/getting-started/installation.md#windows-11) | [Arch AUR](docs/getting-started/installation.md#linux)

**Requirements:** macOS, Linux, Windows, or FreeBSD. See [docs/getting-started/installation.md](docs/getting-started/installation.md) for complete installation guide.

**Upgrading?** Back up the database with your current `bd` before installing
1.5.1. An issue export cannot restore it. Running `bd migrate schema` grants
consent to a one-way migration. For a shared remote, only one clone migrates
and pushes. See the full
[upgrade guide](https://beads.gascity.com/getting-started/upgrading)
or [docs/getting-started/installation.md](docs/getting-started/installation.md#updating-bd).

### Security And Verification

Command and credential-target settings must come from your shell environment or
user configuration, not `.beads/.env`. See [where secrets live](docs/reference/configuration.md#security-where-secrets-live).

Before trusting any downloaded binary, verify its checksum against the release `checksums.txt`.

The install scripts verify release checksums before install. For manual installs, do this verification yourself before first run.

On macOS, `scripts/install.sh` preserves the downloaded signature by default. Local ad-hoc re-signing is explicit opt-in via `BEADS_INSTALL_RESIGN_MACOS=1`.

See [docs/reference/antivirus.md](docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

## 💾 Storage Modes

Beads uses [Dolt](https://github.com/dolthub/dolt) as its database. Two modes:

- **Embedded (default)** — `bd init`. Dolt runs in-process, data lives in
  `.beads/embeddeddolt/`, single writer. Recommended for most users.
- **Server** — `bd init --server`. Connects to an external `dolt sql-server`
  for multiple concurrent writers; data lives in `.beads/dolt/`.

Cross-machine sync uses `bd dolt push` / `bd dolt pull` against
`refs/dolt/data` on your git remote; `.beads/issues.jsonl` is an export for
viewers and interchange, not the source of truth or a backup. Back up and
migrate between modes with `bd backup`; reclaim space with `bd prune` /
`bd purge`.

Full detail — connection flags, sockets, maintenance, backup, and migration —
in the [Dolt backend guide](docs/architecture/dolt.md).

### Schema Version Guard

`bd` refuses to open a newer schema: in embedded mode, over a direct Dolt
connection, in a proxied-server workspace and at `bd serve` startup. bd 1.3.x
does not check a proxied-server workspace and can still write to a migrated
database there, except in a workspace with a server root of its own whose
Dolt root account has a password: one bd 1.4.1 created, one a 1.4.1-rc.2
binary opened, or one secured with `bd dolt secure-root`. There every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and
earlier) fails with `Error 1045 (28000)`, and bd 1.3.x first with `timeout waiting for proxy`
while a 1.4.x proxy runs (see the [1.4.1 CHANGELOG](https://github.com/gastownhall/beads/blob/v1.4.1/CHANGELOG.md)). bd 1.4.1 leaves
an existing workspace's passwordless root as it is.

Before migrating, stop all clients and `bd serve`, then back up with your
current version of `bd`. Upgrade all clients and servers before resuming work.
See [Upgrading](docs/getting-started/upgrading.md#shared-servers).

## 🔌 HTTP Backend (experimental)

In Beads 1.5.1, you can work with issues on another machine without running
Dolt locally. The host runs [`bd serve`](docs/cli-reference/serve.md) with
Dolt in server mode. Use HTTPS for remote connections.

Run [`bd connect <url>`](docs/cli-reference/connect.md) in your workspace,
then `bd ready` to see the server's queue. `bd connect --clear` switches back.
`bd auth status` shows which credential bd would send the server;
`bd auth login` and `bd auth logout` run the login and logout of a
credentials-file method (a credential helper, or OAuth client credentials).

See [HTTP setup, credentials and command limitations](engdocs/cli-compatibility.md#http-compatibility-credentials-timeouts-and-sdk-details).

### Personal remotes

Register a service with a case-sensitive name, then select it with `-R NAME`
or `BD_REMOTE`. Use `bd connect NAME` to select it for the current directory
and its subdirectories. This uses the registration and its current login
without creating a workspace. A nested workspace or Git repository stops
inheritance. Run `bd connect` to see which directory owns an inherited
connection. Disconnect it from that directory. The user fallback applies
outside workspaces.

Selection order: `-R NAME` first; then a local selector (`-C DIR`, `--db`,
`--database`, `--global` or `--scope`), which `-R` cannot be combined with;
then a workspace the environment names (`BEADS_DIR`, `BEADS_DB` or
`BD_DB`), so an exported `BD_REMOTE` never redirects a tool that runs bd for
one workspace; then `BD_REMOTE`; then a `bd connect NAME` directory
connection or the workspace found from the current directory; then the user
fallback. A project `.beads/.env` cannot set `BD_REMOTE` or a `BD_TOKEN_*`
variable.

`BD_NO_PERSONAL_REMOTES` set to `1`, `true` or `yes` (in any case; empty
means unset) turns off every implicit use of your personal registry and
login book:
- bd ignores `BD_REMOTE`, `bd connect NAME` directory connections and the
  user default, so outside a workspace it fails as it would with no personal
  remotes. Only `-R NAME` or a qualified `//NAME/ID` selects a named remote.
- bd stops sending the login `bd remote login` saved for a `bd connect URL`
  directory, so requests use the ordinary credential ladder.
- `bd remote login`, `logout` and `whoami` with no NAME refuse instead of
  acting on that login; give a NAME, or the connection's URL
  (`bd remote whoami URL`).

Only the caller's environment sets it; a project `.beads/.env` cannot. An
orchestrator that runs bd for its own workspaces sets it, so a user's
personal registry and logins cannot redirect its agents' bd or speak for
them. Explicit commands still use the personal registry and login book: a
`bd remote login URL` run under it saves the login every directory
connected to that URL then uses. For full isolation, give the agents their
own `HOME` and `XDG_CONFIG_HOME`. `bd remote list` still shows the defaults,
with a note that they select nothing.

Where a named login is kept:

- `--provider bearer`, `--with-token` and `--token-file` save the bearer in
  the OS keychain (macOS Keychain, the freedesktop Secret Service over D-Bus,
  or the Windows Credential Manager), under service `bd.http.<SHA-256 of the
  login scope>` and an opaque account handle. The login scope is the
  service URL as `scheme://host:port/path`, with the host lowercased (IDNA)
  and the port explicit. `--token-file` forgets the path after the import.
- bd keeps the bearer in its private file store instead when no keychain
  answers within 3 seconds (headless Linux without a Secret Service, CI,
  containers, an SSH session that cannot reach an unlocked keychain, a
  locked or non-interactive macOS keychain, a Windows session without the
  Credential Manager), when the keychain did not confirm the save (a
  dismissed prompt, or a read back that failed), or when the token is too
  large for the keychain (on macOS, over 2955 bytes; on Windows, over 2560
  bytes). The FreeBSD release has no keychain support and always uses the
  file store. Saving or removing a login there prints a one-line note
  naming the directory.
- The login book records where each bearer was saved. A login kept in the
  file store is read without asking the keychain.
- Asking a locked desktop keychain can open its unlock dialog. bd waits at
  most 3 seconds for each keychain operation: a read, or a save or removal
  together with the read that confirms it. After one fails, bd does not ask
  the keychain again for the rest of the command. The dialog,
  or a macOS `security` process waiting on it, can stay open after bd moves
  on. If the keychain then completes a save bd gave up on, the keychain
  holds a copy the login book does not point to. A logout removes that copy
  only if the keychain answers then; otherwise remove it with the
  keychain's own tool (its service name starts with `bd.http.`).
- The file store is `secrets/` beside your user `config.yaml`:
  `~/.config/bd/secrets`, or `$XDG_CONFIG_HOME/bd/secrets` when your
  `config.yaml` is there and not in `~/.config/bd`. On Windows it is
  `%USERPROFILE%\.config\bd\secrets` (or `%APPDATA%\bd\secrets` under the
  same rule). Each login is one file named by a hash. On Linux, macOS and
  other Unix systems the files are `0600` in a `0700` directory you own, and
  bd refuses any other; on Windows they inherit your user profile's ACL, and
  bd sets no mode bits.
- The file store holds the bearer unencrypted, and so do backups of it.
  Only the file permissions (on Windows, your profile's ACL) and disk
  encryption protect it.
- No keychain keeps the bearer from your other processes. On macOS bd saves
  it through `/usr/bin/security`, which the item then trusts, so any process
  that runs `security` can read it while the keychain is unlocked. The
  Secret Service gives an unlocked collection's secrets to any client on
  your session bus (go-keyring uses its unencrypted `plain` session). Any
  process of yours can read a Windows generic credential. A keychain
  protects the bearer on disk and while it is locked.
- `--token-env NAME` stores nothing: bd reads the variable when it uses the
  login.
- A helper (`--provider ID`) keeps its own credentials; bd stores none. A
  `client_credentials` section (`--provider ID`) caches the access tokens it
  mints on disk, in an owner-only `auth/cc/` beside the credentials file,
  unless it sets `token_cache = process`.
- `bd remote logout` removes the saved bearer from the keychain and the file
  store. If the keychain cannot be reached and the file store holds no copy,
  it refuses rather than report a removal it could not make.
- No bearer is ever written to a log, an error message or the login book.
- The registry (`remotes:` in your user `config.yaml`), the login book
  (`auth.json`), `secrets/` and the provider catalog (`authn.json`) all live
  in the user configuration directory that `HOME` and `XDG_CONFIG_HOME`
  (`USERPROFILE` and `APPDATA` on Windows) name, so a process with a
  different `HOME` sees none of them. On macOS that holds for keychain logins
  too: security(1) finds the user's keychain search list and default
  keychain through `HOME`. `BEADS_CREDENTIALS_FILE` moves only the
  credentials file.

```sh
bd remote add work https://example.org/issues --protocol v0
bd remote add docs https://example.org/docs --protocol bdp
bd remote login work
bd remote login docs --token-env BD_TOKEN_DOCS

bd connect docs
bd context
bd list
bd -R work show bd-123
bd disconnect

bd remote default work
bd remote default
bd remote default --clear
```

`bd connect URL` still attaches a service directly to a workspace. Run
`bd disconnect` (or `bd connect --clear`) before switching between a name
and a URL. Disconnecting leaves the registration and login intact.

`bd remote login` without a NAME logs in to that `bd connect URL`
connection. Its `.beads/http_target.json` can come with a repository, so
login first prints the URL and what TLS trusts there, and token input
(`--with-token`, `--token-env`, `--token-file`) must name the connection's
URL: `bd remote login https://example.org/issues --with-token`.

That login belongs to the URL, not to the directory: bd sends it to that URL
from every directory connected to it, including a cloned repository whose
`.beads/http_target.json` names the URL. `bd auth status` reports it as the
credential bd sends there, ahead of the credential ladder (in `--json`,
`active` is `saved_login`, with a `saved_login` object). Such a file cannot
send the token anywhere else or weaken TLS for it (a `ca_file` it names must
lie outside the workspace and its repository), as with the credentials
file's `[host:port]` sections. `bd remote whoami URL` and `bd remote logout URL`
show and remove it from any directory, connected or not. `bd remote logout
URL` also removes every login at that URL that no registered name uses,
such as one `bd remote remove` had to keep, and reports how many
(`alsoRemoved` in JSON); `bd remote whoami URL` counts them
(`unboundLogins`). A logout with no NAME in a `bd connect URL` directory
removes only the connection's own login. Once the URL's own login is logged
out, requests to the URL send no credential and fail with an error that names
`bd remote login URL`, which then works from any directory, until a new login
is saved; logging out again succeeds.

For a BDP service that requires named Call arguments, use
`bd -R docs bdp call sys/packages/stdlib/reflect --named-arguments --arguments '{}'`.
This sends one object and never retries the Call. The default array
encoding remains available without the flag.

Use `bd show //work/bd-42 //docs/notes/a@r2` to read named destinations
in order. Relative IDs use the selected service. A qualified write such
as `bd update //work/bd-42 --title "New title"` must have one destination.
Use `bd bdp get //docs/notes/a@r2` for a specific revision. A missing
revision fails without retrying current. Qualified reads reject replies
with a different ID or requested revision before printing any results.
In reflected `ref<T>` arguments
the same notation supplies the public endpoint URI, ID and revision.
The operation stays on its selected service. Plain strings stay literal.

`bd delete //work/bd-42` previews issue deletion where the service offers
the Beads delete operation. Use `--force` to confirm. Pass qualified IDs
positionally, without `--from-file`. To retire a BDP resource instead,
preview with `bd bdp delete //docs/notes/a --dry-run` and use `--force`
to request deletion. Services may support only one of these operations.

A named remote must use HTTPS outside loopback; nothing grants it plain
http. To trust a private CA for one, add `ca-file: /absolute/path/ca.pem`
under its entry in `remotes:` in your user `config.yaml` (no command writes
it yet): bd then trusts only that CA for the remote.

Registration works offline. Both `bd remote add NAME URL` and `bd connect URL`
accept `--protocol auto` (the default), `--protocol bdp` or `--protocol v0`.
Auto tries v0 first for Beads compatibility. It can try BDP if the v0 route,
method or representation is unsupported. Authentication and TLS failures
stop detection. An explicit wire selection stays on that wire.

`bd remote list` shows NAME, AUTH, DEFAULT, PROTOCOL and ENDPOINT.
`bd remote show NAME` distinguishes a pending choice from a verified protocol.
JSON includes `protocolPreference` when known and only reports `protocol`
after verification. Older verified entries may lack the original preference.
The client pins the verified protocol,
the Beads project ID and the BDP scope URI when the service supplies them.
A changed pin blocks use. Check the destination before removing and
registering it again. `bd remote providers NAME` checks local bearer
eligibility offline. It makes no claim about live service support.

With `--json`, a failed preflight returns an `error` object with a code and
message. A referenced removal includes `userDefault` and `directories`.
After preflight, login, logout and whoami return results in selection
order. Cancellation preserves completed results and marks unprocessed
rows `cancelled`. Any failed row gives a nonzero exit status.

A rejected login leaves the previous selection in place. For BDP, a
401 or 403 on the capabilities read stops login even if discovery is
public. A legacy service can confirm login through its existing context
operation if capabilities are otherwise unavailable. Public discovery
alone cannot confirm a credential. A successful login does not guarantee
permission for every operation.

Login prompts for a bearer token and saves it as described above, in the OS
keychain or bd's private file store. Use `--with-token` for standard input.
On Linux, macOS and other Unix systems,
`bd remote login docs --token-file PATH` imports one token from a private
regular file you own (mode 0600 or 0400, no symlinks). The token may be up
to 65536 bytes plus one optional LF or CRLF. bd saves the imported token
the same way, forgets the path and leaves your file unchanged. Windows
refuses `--token-file`, as bd cannot check who owns the file there.
Use `--token-env BD_TOKEN_DOCS` to save only the variable name. A newly registered name starts anonymous, even
if another name or a direct URL connection already has a login at the same
address. Sign in to each name separately. Replacing one login leaves other
names on their existing credentials. `whoami` shows the remote, provider
and any helper-reported subject. It cannot verify the principal. Logout forgets the local credential without revoking it on the server.
`bd remote remove NAME` always removes the name. It also removes the login
the name was bound to, unless another name or a URL's own login still uses
it (`--json` reports `loginRemoved`). If that login's saved bearer cannot be
removed (the keychain holding it does not answer or confirm the removal),
bd keeps the login, prints a note with the reason, and `--json` reports it
in `loginKeptReason`; `bd remote logout URL` removes it later. A helper's or
a credentials-file section's own session is left to it: run
`bd remote logout NAME` first to end that too. Use
`bd remote remove NAME --force` to clear all defaults pointing to that name.

### Named logins from the credentials file

Keep `~/.config/beads/credentials` private (mode 0600); on Windows,
`bd remote` ignores the sections below (see the next section). To select the
existing `[host:port]` section for one registered URL, use
`bd remote login docs --provider credentials`. This reserved ID requires
explicit selection on first use. A named login never falls back to a
host password or an environment token.

You can configure additional accounts in the same file. The provider ID
in a section header is independent of the remote name. For example, these
two providers can both serve a remote registered at `https://example.org/team`.

```ini
[remote "personal"]
endpoint = https://example.org/team
method = helper
helper = /opt/company/bin/bd-credential-work
helper.account = personal

[remote "builder"]
endpoint = https://example.org/team
method = client_credentials
token_endpoint = https://issuer.example.org/token
client_id = build-agent
client_secret_file = /absolute/private/path/to/secret
resource = https://audience.example.org/
```

`endpoint` pins the service mount. `resource` is the independent OAuth
parameter. For a static bearer, use only `password` alongside `endpoint`.
After rotating the password, sign in explicitly to verify it. If the
provider changed or disappeared, logout clears the local selection and
warns when it could not clean up a session or grant. Keep secret files private. Machine grants use the configured cache policy
and separate entries per service mount. Logout clears shared bindings
and matching grants while preserving the configured credentials.

```sh
bd remote login docs --provider builder
bd remote status docs --json
bd remote status docs --check --json
```

Status shows the method, credential source and available cache diagnostics
offline. A cache hit describes local state. Use `--check` to verify that
the service accepts the selected credential for protected access.
Use `bd remote whoami docs` for identity information. The existing
`bd auth` commands continue to use their usual credential ladder.

### Local authentication providers

The linked bearer provider works without installation. For an external
provider on macOS, Linux or another Unix system, install a trusted executable
implementing
[beads.credential/v1](engdocs/design/credential-helper-v1.md).
See the [remote contract](https://github.com/gastownhall/bdp/blob/86ebaeced7f174bc170c5b1416a1ddc9ce4e54f8/extensions/packages/remote/v0.1.0/src/remote.lumen.md).
Configure an owner-only file (mode 0600) in `$XDG_CONFIG_HOME/bd/authn.json`
or `~/.config/bd/authn.json`. Use only one location.

On Windows bd cannot check who owns `authn.json`, the credentials file or a
token file, so `bd remote` ignores the catalog and the credentials file's
`[remote "ID"]` sections (it says so once per command when they exist),
refuses `--provider` for any external provider and refuses `--token-file`.
Bearer logins with `--with-token` or `--token-env` work.

```json
[
  {
    "id": "work",
    "helper": "/opt/company/bin/bd-credential-work",
    "resources": ["https://example.org:443/team"],
    "config": {"account": "alice"}
  }
]
```

```sh
bd remote add docs https://example.org/team
bd remote providers docs
bd remote login docs --provider work
bd remote whoami docs
bd remote logout docs
```

Use an absolute executable path or a trusted short name resolved as
`bd-credential-NAME` on PATH. List exact resource URLs including the
mount path. The helper receives a lowercase scheme and host. Its `origin`
always includes the port. Its `resource` omits default ports and preserves
the exact mount, including a trailing slash. Configuration values are
nonsecret strings. The helper runs as you and can read your files.
Protect the executable, dependencies and state directory. The client
pins the local mapping, not executable contents. Older child-provider
catalogs must be replaced. No service or project can install a helper.

To trust a helper to onboard a new endpoint, add a separate entry to
the personal catalog. The helper must implement
[new endpoint login](engdocs/design/credential-helper-v1.md#new-endpoint-login-the-onboarding-extension).

```json
{"id":"sso","helper":"/opt/company/bin/bd-credential-sso","newLogin":true,"config":{"state":"/private/sso"}}
```

Run `bd remote providers docs` to check applicability, then
`bd remote login docs --provider sso`. This requires one explicit
registration. The helper must independently allow that endpoint and
isolate each account. Omit `resources` and `config.account` from this
entry: bd derives a separate account for each provider ID and endpoint and
sends it to the helper in the request's `onboarding` member, never in
`config`. Existing endpoint-specific profiles retain their restrictions.

Choose an eligible ID with `--provider` when several are available. Later
logins use the saved selection. Token input selects the linked provider.
For endpoint-specific entries, use separate `config.account` values for
separate identities. The helper must isolate sessions by resource and
account.

To share a session, log in another name at the same endpoint with the same
helper and account. The client checks access with noninteractive `get`.
It refuses conflicting helper settings. If the helper needs interaction,
run `bd remote logout NAME` first. **Logout signs out all aliases of that
account.** A second logout reports that no login is available.

To replace a working login, select another account. A rejected replacement
leaves the old binding intact. Clean up unused sessions with the helper.
Only explicit logout requests helper logout.

Login can prompt through the helper. Configure its interaction method
there. If an endpoint-specific helper does not support login, the client
verifies the binding with the required `get` action alone; a new-login
helper must support login. Unsupported logout removes only the local
binding. Neither action proves issuer revocation.
A subject shown by `whoami` comes from the helper. The service principal
remains unknown in JSON. Helper tokens are cached in memory only.


## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates; `bd rules compact` merges related rules into one composite.

```bash
bd rules compact --auto           # Preview: composite, dropped lines, backups, deletes
bd rules compact --auto --force   # Apply
```

Compact only previews unless you pass `--force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources; it refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

Beads 1.5.1 syncs one GitHub repository at a time. **Sync runs both ways by
default**, so it can publish local issues to GitHub.

[Configure the repository and token](docs/reference/configuration.md#github),
then preview changes with `bd github sync --dry-run`. Run `bd github sync`
to apply them, or `bd github sync --pull-only` to import without publishing.

See [sync options](docs/cli-reference/github.md#bd-github-sync) and
[how sync handles multiple repositories, renames and transfers](engdocs/cli-compatibility.md#how-sync-handles-multiple-repositories-renames-and-transfers).

## 🌐 Community Tools

See [docs/community-tools.md](docs/community-tools.md) for a curated list of community-built UIs, extensions, and integrations—including terminal interfaces, web UIs, editor extensions, and native apps.

See [docs/related-projects.md](docs/related-projects.md) for adjacent or complementary projects that solve different problems in the same neighborhood.

## 🚀 Git-Free Usage

Beads works without git. The Dolt database is the storage backend — git
integration (hooks, repo discovery, identity) is optional.

```bash
# Initialize without git
export BEADS_DIR=/path/to/your/project/.beads
bd init --quiet --stealth

# All core commands work without a Git repository
bd create "Fix auth bug" -p 1 -t bug
bd ready --json
bd update bd-a1b2 --claim
bd prime
bd close bd-a1b2 --reason "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory.
`--stealth` skips Git hook installation and sets `no-git-ops: true` so
`bd prime` omits Git steps from its session-close instructions. bd may
still call Git to check for a repository or user identity. To stop Dolt
network sync, set `dolt.local-only: true`.

This is useful for:
- **Non-git VCS** (Sapling, Jujutsu, Piper) — no `.git/` directory needed
- **Monorepos** — point `BEADS_DIR` at a specific subdirectory
- **CI/CD** — isolated task tracking without repo-level side effects
- **Evaluation/testing** — ephemeral databases in `/tmp`

## 🧩 Agent skills marketplace

[`.agents/plugins/marketplace.json`](.agents/plugins/marketplace.json) is the Codex/ChatGPT agent-plugins catalog (same schema Codex reads for repo marketplaces). It points at the single [`plugins/beads/`](plugins/beads/) package — the same package Claude Code installs via `.claude-plugin/marketplace.json` and that `bd setup` uses. That package includes the core `beads` skill (hooks + `bd prime`), plus `bd-workflow`, `bd-sync`, and `bd-contribute` for decision guidance; `bd setup` writes only the `beads` skill, and the three additional skills arrive via a plugin install. Prefer CLI + `bd setup` over MCP when a shell is available.

## 📝 Documentation

* [Documentation site](https://beads.gascity.com/) | [Installing](docs/getting-started/installation.md) | [Sync Concepts](docs/core-concepts/sync-concepts.md) | [Agent Setup](docs/getting-started/ide-setup.md) | [Copilot CLI Setup](docs/integrations/copilot-cli.md) | [Copilot VS Code MCP](docs/integrations/github-copilot.md) | [Articles](ARTICLES.md) | [Sync Branch Mode](docs/reference/protected-branches.md) | [Troubleshooting](docs/reference/troubleshooting.md) | [FAQ](docs/reference/faq.md)
* Contributing: [CONTRIBUTING.md](CONTRIBUTING.md) (Bazel builds and tests beads: install [Bazelisk](https://github.com/bazelbuild/bazelisk), then `make test`) | [Roadmap](ROADMAP.md) | [Contributor agent instructions](AGENTS.md)
* [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/gastownhall/beads)
