# bd - Beads

Beads (`bd`) tracks work for coding agents and their teammates. Each issue is a
**bead**. Link two beads to say which one has to finish first. When a new
session starts, `bd ready` shows what can move forward, even if the previous
agent's conversation is gone.

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

[Documentation](https://beads.gascity.com/) · [Quick Start](https://beads.gascity.com/getting-started/quickstart) · [CLI reference](https://beads.gascity.com/cli-reference/index) · [Upgrading](https://beads.gascity.com/getting-started/upgrading)

> [!WARNING]
> **Upgrading from 1.3.x or earlier?** Back up outside `.beads/` with your
> current `bd` **before installing 1.4**. Even reads and exports can be
> refused until you migrate. Running `bd migrate schema` gives consent
> without a prompt. Only a backup can take you back.
> [Choose the right upgrade steps for your database](https://beads.gascity.com/getting-started/upgrading).

## ⚡ Quick Start

Install the CLI once. On macOS or Linux, run `brew install beads`.
For npm, run `npm install -g @beads/bd`. For Windows, FreeBSD or the install script, see
[Installation](https://beads.gascity.com/getting-started/installation).

Try this in a new Git repository using Bash or Zsh. If your team already
uses Beads, [join their project](https://beads.gascity.com/getting-started/sync-setup)
instead.

```bash
bd init
db=$(bd create "Set up database" -t task -p 1 --silent)
api=$(bd create "Create API" -t feature -p 2 --silent)
bd dep add "$api" "$db"    # The API depends on the database
bd ready                   # Only "Set up database" is ready
```

`--silent` returns just the new ID. Claim the database work, then close it
when you're done.

```bash
bd update "$db" --claim
bd close "$db" --reason "Database is ready"
bd ready                   # "Create API" is now ready
```

`bd init` creates a local [Dolt](https://github.com/dolthub/dolt) database,
installs Git hooks and sets up project instructions for agents. For a private
trial in a shared project, start with `bd init --stealth`. See
[Agent and IDE setup](https://beads.gascity.com/getting-started/ide-setup)
for `bd setup --list`, individual integrations and `bd onboard`.

## 🛠 Features

- [Track dependencies](https://beads.gascity.com/core-concepts/index) and share work across sessions.
- [Preview a label rename](https://beads.gascity.com/core-concepts/labels#renaming-labels)
  with `bd label rename authn auth --dry-run`.
- [Count issues by metadata](https://beads.gascity.com/core-concepts/metadata#count-issues-by-metadata)
  with `bd count --metadata-field team=identity`.
- [Reuse a workflow](https://beads.gascity.com/workflows/formulas) across projects.

## 📖 Essential Commands

| Command | When to use it |
| --- | --- |
| `bd prime` | Start a session with project memories and workflow guidance. |
| `bd ready --json` | Find ready work in a format an agent can parse. |
| `bd ready --explain` | See which issues are blocked and why. |
| `bd show <id> --comments-tail 3` | Read the latest three comments in text output. |
| `bd update <id> --claim` | Assign the issue to yourself and mark it in progress in one operation. |
| `bd dep add <blocked> <blocker>` | Make the first issue wait for the second. |
| `bd close <id> --reason "Fixed"` | Record the outcome and release dependents. |
| `bd remember "Run make check before pushing"` | Save a project fact for later sessions. |

<details>
<summary>Memory keys and date filters on main</summary>

`bd remember some-key` recalls an exact key, including long and dotted ones
like `api.v2`. A missing key fails without storing anything. Use `--key some-key`
to write single-word content and `bd recall` for keys with other characters.

Date flags such as `--defer`, `--due`, `bd defer --until` and `--created-after`
take compact durations from now (`+6h`, `-1d`), natural language (`tomorrow`,
`next monday`) or an absolute time: `YYYY-MM-DD`, `YYYY-MM-DD[T| ]HH:MM`,
`YYYY-MM-DD[T| ]HH:MM:SS[.fff]` (a space or a `T` before the time; optional
fractional seconds), or RFC3339 with `Z` or an offset (`2025-01-15T10:00:00Z`,
`2025-01-15T10:00:00-05:00`). Only the RFC3339 form takes a zone; times
without one are local. `bd query` date filters take the same forms, except
that a duration is unsigned and counts back from now (`updated>7d` means
updated in the last 7 days). Any other input that starts with a dashed date
(`2025-1-15`, `01-15-2025`, `2025-01-15 10:00 PM`) is rejected.

</details>

## 🔗 Hierarchy & Workflow

Beads supports hierarchical IDs for epics:

* `bd-a3f8` (Epic)
* `bd-a3f8.1` (Task)
* `bd-a3f8.1.1` (Sub-task)

Deferring a parent hides its direct children from `bd ready` too, whether it
was deferred to a date (`bd defer --until`) or indefinitely (plain `bd defer`).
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

[Install Beads](https://beads.gascity.com/getting-started/installation) on macOS,
Linux, Windows or FreeBSD. The install scripts verify release checksums.
For manual downloads, compare the archive with `checksums.txt` from the
[same release](https://github.com/gastownhall/beads/releases) before use.

### Security And Verification

<details>
<summary>Workspace settings, credentials and platform-specific verification</summary>

Command and credential-target settings must come from your shell environment or
user configuration, not `.beads/.env`. `.beads/.env` only admits non-command
`BEADS_*` and `BD_*` variables plus the two Dolt remote credential variables
(`DOLT_REMOTE_USER`, `DOLT_REMOTE_PASSWORD`); Beads ignores credential commands,
mail delegates, editor, pager, Dolt executable/host/credential-file/root-path
overrides, the rest of the dolt-owned `DOLT_*` namespace (such as
`DOLT_SSH_COMMAND` and `DOLT_PAGER`), and non-Beads process variables (such as
`GIT_*`, `SSH_*`, `LD_*`, and `DYLD_*`) in that file and prints a warning for
each. Any `BEADS_*` or `BD_*` key named as a command or executable (ending in
`_COMMAND`, `_BIN` or `_BINARY`) is ignored the same way, as are the http
backend's bearer token `BEADS_HTTP_TOKEN` and plaintext grant
`BEADS_HTTP_ALLOW_INSECURE`, the token file `bd serve` accepts bearers from
(`BEADS_SERVE_TOKEN_FILE`), and the files bd writes to: the heap profile and
MemStats summary (`BEADS_MEM_PROFILE`, `BEADS_MEM_STATS`) and the proxied Dolt
server's log (`BEADS_PROXIED_SERVER_LOG`). Values in `.beads/.env` are taken
literally: a value that uses `$VAR` or `${VAR}` is ignored with a warning
instead of being filled in from your environment, so a committed file cannot
copy a secret out of your environment into a setting the workspace sends
elsewhere. Write the value out, or set it in your shell.
`bd config set mail.delegate "gt mail"` writes to user-global YAML rather than
the replicated database; the workspace settings API rejects `mail.delegate`.
Mail delegation also ignores project `.beads/config.yaml`; only shell environment
variables and user-global YAML can select the delegate.

On macOS, `scripts/install.sh` preserves the downloaded signature by default. Local ad-hoc re-signing is explicit opt-in via `BEADS_INSTALL_RESIGN_MACOS=1`.

See [docs/reference/antivirus.md](docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

</details>

## 💾 Storage Modes

By default, `bd init` runs Dolt in-process and stores work in
`.beads/embeddeddolt/`. For concurrent writers, `bd init --server` connects
to a Dolt SQL server. The default local server data directory is `.beads/dolt/`.

Share work with `bd dolt push` and `bd dolt pull`. On a Git remote the
database travels under `refs/dolt/data`, separately from your code.
`.beads/issues.jsonl` is an export for viewers and interchange.
See [team sync](https://beads.gascity.com/getting-started/sync-setup)
and [storage and backups](https://beads.gascity.com/architecture/dolt).

### Schema Version Guard

If `bd` reports a schema mismatch, stop and check `bd version` on every
machine using that database, including CI and agent shells. Older clients
can still write to some migrated databases. Keep them stopped. Agents
should report the refusal to the operator and leave the schema and consent
settings alone. See the [upgrade guide](https://beads.gascity.com/getting-started/upgrading).

## 🔌 HTTP Backend (experimental)

A workspace can also talk to a remote `bd serve` over HTTP instead of opening
a local Dolt database — useful for a thin client against a shared server, or
for embedding beads in another program as a library.

```bash
bd connect https://bd.example.com --expect-project-id my-project
bd ready --json
bd connect --clear
```

See [`bd connect`](https://beads.gascity.com/cli-reference/connect)
for project identity, authentication and loopback examples.

<details>
<summary>HTTP compatibility, credentials, timeouts and SDK details on main</summary>

HTTP mode is not a byte-for-byte mirror of local mode, though: some
operations are knowingly refused (the wire has no way to express them) or
degrade to a different-but-not-misreadable behavior (for example, a few
unbounded listing shapes lose single-query snapshot isolation and instead
walk the server page by page). Every one of these is a deliberate, tested
row, never a silent gap — see
[`engdocs/design/http-divergence-ledger.md`](engdocs/design/http-divergence-ledger.md)
for the full, generated list of what differs and why before depending on an
HTTP-backed workspace for a workflow you haven't checked against it. One
refusal to know up front: `bd close --claim-next` needs a server that
advertises `issues.batchClose.claimNext` and applies the external-dependency
policy itself (`policy.external_dependencies`), as a current `bd serve` does.
Against any other server it closes nothing; close without it, then run
`bd ready --claim`. The token does not fix the claim's order: a current
`bd serve` claims in `priority` order, as local bd does, while bd-enterprise
builds without their claim-order fix, the hosted Beads Cloud among them until
its next upgrade, claim in `hybrid` order.

[Cross-repo dependencies](docs/core-concepts/dependencies.md#cross-repo-dependencies)
keep their policy over HTTP. The client resolves each `external:` reference
against its own `external_projects` configuration. `bd dep tree` shows the
reference as a leaf, and while it is unsatisfied the issue stays out of
`bd ready` and `bd ready --claim`, and `bd close` refuses it without
`--force`. A server that advertises enforcing that policy itself is trusted
to do so instead.

Three CLI-level differences are worth knowing up front:

- IDs resolve exactly: an abbreviated id is not expanded (the wire has no
  substring search), and a missing id is reported as not found after one
  lookup.
- `bd update -s closed` records `closed_by_session` (from `--session`,
  `CLAUDE_SESSION_ID` or `CLAUDE_CODE_SESSION_ID`) against a server that
  advertises `issues.update.closedBySession`. Older servers, and Beads Cloud
  today, cannot take it: there bd omits the session with a notice on stderr
  and the close itself happens as usual. `bd close` records the session
  everywhere. `bd reopen`'s history entry carries the server's own label.
- Contributor auto-routing (`routing.*` settings) is read from local
  `config.yaml` / environment only, never from the server's settings: its
  targets are local paths.

`bd connect` writes two things on success: `.beads/metadata.json` gets
`"backend": "http"`, and a per-user, never-git-tracked sidecar
(`.beads/http_target.json`) records the server URL and pinned project id. It
never writes a credential to disk. A bearer credential, if the server
requires one, comes from `BEADS_HTTP_TOKEN=host[:port]=<token>`, then
`BEADS_HTTP_TOKEN_COMMAND=host[:port]=<command>` (a helper that prints a
token), then the credentials file, then no credential at all. Both variables
must name the server they are for (a pattern without a port matches that
host on any port); a bare value is refused, because it would be sent to
whatever server the workspace's `http_target.json` names. Connecting to a
non-loopback server over plain `http://` is refused by default (a bearer
credential would cross the network unencrypted) — pass `--allow-plaintext` to
override, or use `https://`. Switching a workspace that already selects a
different backend needs `--force`.

Each read (a GET, or the POST batch get) gives its first attempt 15s, from
when the request is sent, to get the server's response headers
(`BEADS_HTTP_RESPONSE_HEADER_TIMEOUT`: a duration such as `30s`, a number of
seconds, or `off`). A read whose headers do not arrive in time, or whose
connection is reset, is retried once on another connection, and each retry
is logged to stderr with its count. The retry has no header timer, but it
runs on what is left of the 60s bound on the whole request, counted from
when the first attempt was sent: a slow but healthy read still finishes if
the retry's headers and body together fit in that remainder (about 45s after
a header timeout), and one that needs longer now fails at 60s. The header
timer never cuts off a body that is still streaming; the 60s bound still
does. The events:watch stream's connect gets neither the header timer nor
the retry. On Windows a reset connection is retried only when it surfaces as
an early EOF, because the check matches the Unix reset error (`ECONNRESET`),
which a Windows reset (`WSAECONNRESET`) is not. A write gets no
header timer (the server answers a write only after it commits, so a large
one can be slow and healthy) and is never retried; if the 60s bound expires
after it was sent but before its headers, it fails with an error naming the
server's host, because it may or may not have been applied. A batch apply of
more than 100 items (a large `bd create --graph` plan, say) gets 6 minutes
instead of 60s, because `bd serve` gives such a request its
`--large-apply-ceiling` (5 minutes by default) and finishes it even after the
client has given up. A server whose ceiling is raised past about 5m15s can
still outlast the client. A dial or TLS timeout stays a plain connection
error, since the server never saw the request, and a connect that fails says
so: it names the address that refused the connection (nothing listening) or
never answered (a filtered port or a down host, after the dialer's 30s), or
the host name that did not resolve. `off` turns off only the
header timer: a reset read is still retried, and a write's timeout is still
reported as above.

Whether the server applies bd's external-dependency policy itself (the
`policy.external_dependencies` capability) is remembered for 5 minutes per
server URL and pinned project, in `beads/http-policy/` under the user cache
directory, so `bd ready` does not fetch the server's context before every
listing just to learn it. `BEADS_HTTP_POLICY_CACHE_TTL` sets that window (a
duration such as `1m`, a number of seconds, or `off`); a server restarted
with a different composition is seen once it passes. Claims and closes never
use the cached answer: they ask the server, since a stale one could skip the
client-side refusal of externally blocked work. A workspace connected without
a project pin is not cached.

`bd search`, `bd show --current` and `bd recompute-blocked` work over HTTP
too, each in its own way. `bd search` asks the server's listing with its text (`q`, behind the `issues.list.search` capability) and
refuses before dialing against a server that does not advertise it. `bd list
--no-assignee`, `--title` and `--id` likewise ride the listing's
`no_assignee`, `title` and repeatable `id`, each behind its own capability
(`issues.list.noAssignee`, `issues.list.title`, `issues.list.ids`), and the
rest of `bd list`'s filters (`--updated-*`, `--closed-*`, `--defer-*`,
`--due-*`, `--priority*`, the text and external-ref matches, `--spec`,
`--label-pattern`/`--label-regex`, `--exclude-type`, `--no-parent`,
`--no-labels`, `--empty-description`, `--pinned`/`--no-pinned`,
`--deferred`, `--overdue`, `--mol-type`, `--wisp-type`) ride it behind one
capability, `issues.list.filters`. Time bounds are resolved on the client as
they are locally; `--overdue` compares against the server's clock. The
default `--parent` tree view does not carry those filters yet and refuses one
rather than drop it; `--flat` or `--json` applies them to the parent's direct
children (not its whole subtree).
`bd show --current` finds the actor's in-progress or hooked issue through the
server's boolean query. `bd recompute-blocked` is a no-op that exits 0: the
server maintains `is_blocked` on every write, and repairing a stale flag is
done in the server's own workspace (`--json` reports
`{"rows_corrected": 0, "rows_abstained": 0, "maintained_by": "server"}`).

An embedding program that links beads as a library rather than running
`cmd/bd` registers this backend itself through the public
[`backend/http`](backend/http) package (`bdhttp.Register`), and can open a
workspace with a credential scoped to one caller via
`beads.OpenBestAvailableWith` — see that package's doc comment for the
multi-tenant case. This surface is EXPERIMENTAL: pin an exact beads version.

</details>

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

<details>
<summary>How sync handles multiple repositories, renames and transfers</summary>

`bd github sync` (and `bd github pull`/`push`) syncs the one repository named
by `github.owner` and `github.repo`, but a database can hold beads from
several repositories. In releases after v1.3.2, sync matches, fetches and
updates only beads whose issue URL points at the configured repository, so
pulling issue 1313 from a second repository creates a new bead instead of
overwriting the bead linked to the first repository's issue 1313. A
`github:<number>` ref has no repository and is always read as the configured
one. A repository you renamed or transferred keeps syncing whichever of its
names the config holds: GitHub redirects a former name to the repository, and
sync asks GitHub which repository each other name your beads link under
belongs to now (one request per name), so beads linked under the old name and
under the new one stay matched to their issues, and a pull relinks them to the
current URL. If the old name now belongs to another repository, beads still
linked under it count as another repository's: relink them
(`bd update <id> --external-ref <new-url>`), or the next pull imports their
issues again as new beads. If GitHub gives no answer to one of these requests
(any failure but a 404: an outage, a dropped connection, a rate limit, a
refused token), the command stops with an error that names the repository,
instead of syncing without knowing which beads are the configured
repository's: a sync that skipped them would move its cursor past their edits,
and a later sync could overwrite those edits with no conflict. If the failure
is temporary, run the command again. If the error names another repository
your beads link to and GitHub refuses the token for it (a 403), give the token
read access to it. If the name is a former name of the configured repository,
relinking those beads to their issues' current URLs also ends the lookup. An
issue transferred to another repository counts as that repository's: pull,
push and conflict detection leave it and its bead alone, with a warning, as a
push does for any bead linked outside the configured repository. Telling it
from an issue of a renamed repository takes the repository's current name,
which sync reads from GitHub first. If GitHub answers that request with a 404,
push and conflict detection handle the issue as the configured repository's;
any other failure stops the command, as above.

</details>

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

id=$(bd create "Fix auth bug" -p 1 -t bug --silent)
bd ready --json
bd update "$id" --claim
bd prime
bd close "$id" --reason "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory,
bypassing git repo discovery. `--stealth` sets `no-git-ops: true` in
config, disabling bd's own git hook installation and git commands. It
does not stop Dolt network sync; set `dolt.local-only: true` for that.

This is useful for:
- **Non-git VCS** (Sapling, Jujutsu, Piper) — no `.git/` directory needed
- **Monorepos** — point `BEADS_DIR` at a specific subdirectory
- **CI/CD** — isolated task tracking without repo-level side effects
- **Evaluation/testing** — ephemeral databases in `/tmp`

## 📝 Documentation

* [Documentation site](https://beads.gascity.com/) | [Installing](docs/getting-started/installation.md) | [Sync Concepts](docs/core-concepts/sync-concepts.md) | [Agent Setup](docs/getting-started/ide-setup.md) | [Copilot CLI Setup](docs/integrations/copilot-cli.md) | [Copilot VS Code MCP](docs/integrations/github-copilot.md) | [Articles](ARTICLES.md) | [Sync Branch Mode](docs/reference/protected-branches.md) | [Troubleshooting](docs/reference/troubleshooting.md) | [FAQ](docs/reference/faq.md)
* Contributing: [CONTRIBUTING.md](CONTRIBUTING.md) (Bazel builds and tests beads: install [Bazelisk](https://github.com/bazelbuild/bazelisk), then `make test`) | [Roadmap](ROADMAP.md) | [Contributor agent instructions](AGENTS.md)
* [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/gastownhall/beads)
