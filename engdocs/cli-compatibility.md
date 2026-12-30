# CLI compatibility

These notes cover `main` unless a release is named. The HTTP and GitHub sync
sections distinguish Beads 1.4.0 and 1.4.1 from changes on `main`.
For a released binary, start with the [release notes](https://github.com/gastownhall/beads/releases)
and the [CLI reference](https://beads.gascity.com/cli-reference/index).

## Memory keys and date filters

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

Deferring a parent hides its direct children from `bd ready` too, whether it
was deferred to a date (`bd defer --until`) or indefinitely (plain `bd defer`).
`bd ready --include-deferred` lists those children again; the deferred parent
itself still stays out of the listing. Once a dated deferral's date passes, the
next `bd ready` returns the parent to open, and its children with it. A read
that cannot write that change, such as `bd --readonly ready`, keeps the
children hidden until a writable read has woken the parent.

## Schema version guard

Beads 1.4.0 and later check embedded and direct server connections,
proxied-server workspaces and `bd serve` startup. The proxied and `bd serve`
checks ([#8388](https://github.com/gastownhall/beads/pull/8388)) shipped in
1.4.0.

`bd` checks the database schema version at open time. If the database has been
migrated by a newer binary and an older binary tries to open it, `bd` exits
with an actionable error rather than issuing queries that fail with cryptic SQL
errors:

````
schema version mismatch: database is at v45, binary knows up to v42 (3 migrations ahead)

  Your bd binary is stale. Queries for dropped or renamed columns will fail
  with cryptic SQL errors (e.g. "column X could not be found in any table in scope").

  Rebuild from main:
    CGO_ENABLED=0 go build -tags gms_pure_go ./cmd/bd

  Or install the latest release:
    CGO_ENABLED=0 go install -tags gms_pure_go github.com/steveyegge/beads/cmd/bd@latest

  To proceed despite the risk (some read commands may still work):
    BD_IGNORE_SCHEMA_SKEW=1 bd <command>
    bd --ignore-schema-skew <command>
````

**When this fires:** only when the database schema is *ahead* of the binary
(a newer binary migrated the database; this binary doesn't know those
migrations). Upgrading an older schema requires consent in 1.4.0.
The check runs whenever a store opens: embedded, server mode,
a proxied-server workspace, and `bd serve` at startup. A `bd serve` that was
already running when a newer `bd` migrated the database keeps serving until it
is restarted, and proxied `--dry-run`/`--inspect` previews don't check, so
restart long-running servers after migrating with a newer `bd`.

**Escape hatch:** `BD_IGNORE_SCHEMA_SKEW=1` (or `--ignore-schema-skew`) bypasses
the guard with a warning on stderr. Use this only if you know the forward
migrations are additive and safe for your specific workload.

## Workspace settings, credentials and platform-specific verification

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
`BEADS_HTTP_ALLOW_INSECURE`, the credential helper protocol's own variables
(any key starting `BEADS_CREDENTIAL_`), any `BEADS_*` or `BD_*` key ending in
`_SECRET` (except the documented `BD_LINEAR_OAUTH_CLIENT_SECRET`; a cloned
repository must not supply a secret a credentials-file section might name),
a named remote's selection `BD_REMOTE` and bearer variables `BD_TOKEN_*`,
the token file `bd serve` accepts bearers from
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

See [docs/reference/antivirus.md](../docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

## HTTP compatibility, credentials, timeouts and SDK details

### Connect to a server in Beads 1.4.0

Run [`bd serve`](../docs/cli-reference/serve.md) in a workspace that uses
Dolt in server mode (`bd init --server` for a new workspace). Keep the client
and server on the same version. For a local trial, start the server on a
fixed port and leave it running.

```console
$ bd serve --addr 127.0.0.1:8080
bd serve: listening on http://127.0.0.1:8080
```

In a second terminal, change to a different project directory and connect
to the address the server printed. Use the full ID from `bd create` when
you close the issue. Your ID will differ.

```console
$ bd connect http://127.0.0.1:8080
Connected /path/to/client/.beads to http://127.0.0.1:8080
  project:        6a5e9056-3098-42f9-b8a3-5fb0dcf8aa3c
  bd serve:       1.4.0 (api v0, wire revision 2)
$ bd create "Fix auth bug" -p 1 -t bug
✓ Created issue: server-8m0 — Fix auth bug
  Priority: P1
  Status: open
$ bd ready
○ server-8m0 P1 [bug] Fix auth bug
...
$ bd close server-8m0 --reason "Fixed"
✓ Closed server-8m0 — Fix auth bug: Fixed
```

Run `bd connect --clear` in the client directory to restore its previous
backend. The issues stay on the server.

For remote access, put a TLS proxy in front of `bd serve` and enable
authentication. The server listens on loopback by default and has no built-in
TLS. To verify the project as well as the server, use
`bd connect https://bd.example.com --expect-project-id my-project` with the
expected project ID. A failed handshake leaves the workspace unchanged.

### Command differences in Beads 1.4.0

Create, show, list, update, close, dependencies (including `bd dep tree`),
comments, ready and count queries, and batch apply all work over HTTP.
Use `bd ready --json` for machine-readable results.

- Use full issue IDs. The server does one exact lookup and cannot expand
  abbreviated IDs.
- `bd close --claim-next` closes nothing over HTTP. Run `bd close <id>`,
  then `bd ready --claim`. The claim normally runs in one transaction.
  With an older server or any unsatisfied external reference, the client
  lists and claims in two steps.
- `bd update -s closed` closes the issue but omits `closed_by_session`.
  Use `bd close` to record the session from `--session` or `CLAUDE_SESSION_ID`.
- An unbounded listing may span multiple requests and lose snapshot isolation.
  See the [1.4.0 HTTP divergence ledger](https://github.com/gastownhall/beads/blob/v1.4.0/engdocs/design/http-divergence-ledger.md)
  for the full list of differences, including claim behavior in row L14.

### Changes in Beads 1.4.1 and on main

See the [current HTTP divergence ledger](design/http-divergence-ledger.md).
In 1.4.1 and on `main`, `bd close --claim-next` needs a server that
advertises `issues.batchClose.claimNext` and applies the external-dependency
policy itself (`policy.external_dependencies`), as a current `bd serve` does.
Against any other server it closes nothing; close without it, then run
`bd ready --claim`. The token does not fix the claim's order: a current
`bd serve` claims in `priority` order, as local bd does, while bd-enterprise
builds without their claim-order fix, the hosted Beads Cloud among them until
its next upgrade, claim in `hybrid` order.

In Beads 1.4.1 (not yet on `main`), `bd unclaim` releases through the server
(`issues.release`), which decides who holds the issue, and `bd duplicate` /
`bd supersede` add the edge and close the source in one `issues:batchApply`.
Against a server that does not advertise the token, the command refuses
before sending any write.

In 1.4.1 and on `main`, `bd update -s closed` records `closed_by_session` (from `--session`,
`CLAUDE_SESSION_ID` or `CLAUDE_CODE_SESSION_ID`) against a server that
advertises `issues.update.closedBySession`. Older servers, and Beads Cloud
today, cannot take it. There bd omits the session with a notice on stderr
and the close itself happens as usual. `bd close` records the session everywhere.

On `main`, `bd unclaim` releases through the server (`issues.release`),
which decides who holds the issue, and `bd duplicate` / `bd supersede` add
the edge and close the source in one `issues:batchApply`. Against a server
that does not advertise the token, the command refuses before sending any
write.

On `main`, `bd defer`, `bd undefer`, `bd note`, `bd priority` and `bd edit`
work over HTTP: each sends the server's `updateIssue`, as `bd update` does,
where Beads 1.4.0 refused them. Over HTTP a template is refused, as an update
of one is. `bd defer` and `bd undefer` exit 1 when any id fails, on every
workspace.

### Dependencies, routing and history in both versions

[Cross-repo dependencies](../docs/core-concepts/dependencies.md#cross-repo-dependencies)
keep their policy over HTTP. The client resolves each `external:` reference
against its own `external_projects` configuration. `bd dep tree` shows the
reference as a leaf, and while it is unsatisfied the issue stays out of
`bd ready` and `bd ready --claim`, and `bd close` refuses it without
`--force`. A server that advertises enforcing that policy itself is trusted
to do so instead.

Both versions require exact IDs. The history entry for `bd reopen` carries
the server's own label. Contributor auto-routing (`routing.*` settings)
reads only local `config.yaml` and environment variables because its
targets are local paths.

### Connecting a workspace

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
credential would cross the network unencrypted); use `https://`. Loopback
means `localhost`, `127.0.0.0/8` and `::1`: `0.0.0.0` and `[::]` are bind
addresses and count as non-loopback, and the http backend never sends a
loopback request through `HTTP_PROXY`. `--allow-plaintext` lets `bd connect`'s
own handshake through and is not recorded; every later command sends a
credential over plain http only with `BEADS_HTTP_ALLOW_INSECURE` set in your
shell environment, scoped to the server (`=host:port`, or `=host` for any
port) or `=1` for every server. Nothing in `http_target.json` can grant it:
the sidecar lives in the workspace, so a repository can ship one. For the same
reason bd trusts a `ca_file` in the sidecar (`bd connect --ca-file`) only
when the file it opens is outside the workspace and every git checkout
enclosing it, is not under `/proc` or `/dev`, and passes the usual CA file
ownership and permission checks; otherwise the command refuses with the fixes
(`bd connect <url> --ca-file <file>`, `BEADS_HTTP_CA_FILE` in the shell
environment, or `bd connect --clear`). Switching a workspace that already
selects a different backend needs `--force`.

In Beads 1.4.1 (not yet on `main`), `--allow-plaintext` lets only
`bd connect`'s own handshake through and is not recorded: every later command
sends a credential over plain http only with `BEADS_HTTP_ALLOW_INSECURE` set
in your shell environment, scoped to the server (`=host:port`, or `=host` for
any port) or `=1` for every server. Loopback means `localhost`,
`127.0.0.0/8` and `::1`; `0.0.0.0` and `[::]` are bind addresses and count as
non-loopback. Nothing in `http_target.json` can grant plain http, and 1.4.1
trusts a sidecar `ca_file` only when the file is outside the workspace and
every git checkout enclosing it and is not under `/proc` or `/dev`; otherwise
the command refuses with the fixes (`bd connect <url> --ca-file <file>`,
`BEADS_HTTP_CA_FILE` in the shell environment, or `bd connect --clear`).
On `main`, as in 1.4.0, `--allow-plaintext` is still recorded in the
sidecar for every later command against that server.

On `main`, a credentials-file section can also run a credential helper
instead of holding a token: `method = helper` with `helper = <name>` runs
`bd-credential-<name>` from `PATH` (an absolute `helper = /path` binds one
file), and every `helper.<key> = value` goes to the helper as configuration.
The helper speaks `beads.credential/v1`
([credential-helper-v1.md](design/credential-helper-v1.md)): bd passes the
request in `BEADS_CREDENTIAL_REQUEST`, strips `BEADS_*`, `BD_*`,
`.beads/.env` and `client_secret_env` variables from its environment, gives
it 30s, kills its process group on a timeout or Ctrl-C, reuses its token in
the process until it expires, and after a 401 asks it once for a new one.
Such a section may hold only `method`, `helper`, lower-case `helper.<key>`
keys and `password` (ignored, kept for older bd); any other key is an error.

On `main`, `bd auth status` shows which of those rungs would supply the
credential for the workspace's server (or a `<url>`), without printing it or
sending anything; `bd auth status --check` also asks the server whether it
accepts it. A login `bd remote login` saved for the server's URL is sent
ahead of the ladder, and `bd auth status` reports that login instead
(`active: "saved_login"` in `--json`, with a `saved_login` object).
`bd auth token <url>` prints the token for scripts.
`bd auth login [<url>]` runs the section's method's login step: a helper's
`login` action (interactive, in bd's foreground process group), or one
`client_credentials` mint to prove the client id and secret (the token is
kept for later commands only with the disk token cache; with
`token_cache = process` it ends with the command). An interrupted login
sends the helper SIGINT, kills it 0.5s later if it is still running, and
restores the terminal settings; since the helper shares bd's process group,
only the helper process is stopped, and a helper must stop anything it
started itself. `bd auth logout
[<url>]` runs a helper's `logout` action (in its own process group, killed if
bd is interrupted), or deletes bd's cached `client_credentials` tokens for the
section, including those a rotated secret left. Neither prints a token or a
secret, and logout deletes only files bd owns. A token from
`BEADS_HTTP_TOKEN` or `BEADS_HTTP_TOKEN_COMMAND`, or a static password, has
nothing to log in to or out of: both say how it is configured and exit 3;
a section such a variable hides keeps its cached tokens until the variable
is unset and `bd auth logout` is run again. A logout that cannot trust or
fully clear bd's token cache warns and exits 1.
With no section for the server, login exits 1 and shows one to add. Both
take `--json` (schema_version 1).

On `main`, a credentials-file `[host:port]` section with only `password =` is
still a static bearer. A section with `method = client_credentials` makes bd
mint the token itself with the OAuth 2.0 client credentials grant, which
replaces a `curl` recipe in `BEADS_HTTP_TOKEN_COMMAND`:

```ini
[api.example.com:443]
method             = client_credentials
token_endpoint     = https://auth.example.com/oauth2/token
client_id          = svc-ci-7
client_secret_file = /home/ci/.config/beads/svc-ci-7.secret
scope              = beads:read beads:write
```

The secret file must be owner-only (`chmod 600`); `client_secret_env =
NAME` reads it from a variable a project `.beads/.env` can never set
instead. The token goes only to that section's server, the secret only to
the token endpoint (https, or plain http to a loopback address), and a token
is reused until shortly before it expires. bd processes that use the same
credentials file share one token through an owner-only cache in `auth/cc/`
beside it, so many short bd processes mint about once per token lifetime;
`token_cache = process` keeps tokens in memory only. `bd auth status` shows
the section's configuration and the cache without reading the secret or
minting. See `engdocs/design/oauth-client-credentials.md`.

### Retries and timeouts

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
one can be slow and healthy) and is not retried after a stall or a reset; if
the 60s bound expires after it was sent but before its headers, it fails with
an error naming the server's host, because it may or may not have been
applied. A batch apply of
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

A read the server answers with a 503 (`busy`, `db_unavailable`) or a 429
(rate limited, as a gateway in front of the server answers) is sent again,
including the context read, and so is the idempotent lease heartbeat; a
write is not, with the one exception below. One read makes at most 3
attempts. Between them it waits the server's `Retry-After` (bounded at 30s),
or, when the server named none, a
backoff from 200ms doubling to at most 5s, plus up to half that again as
jitter, capped at 1s. The waits before jitter may add up to at most 10s: a
`Retry-After` that would carry them past it is not waited out, and the
command fails with the server's answer instead, so a single `Retry-After`
above 10s fails at once while two 5s ones are both waited.

Apart from the one resend after a refreshed credential (a 401), a write is
sent again after one answer only: a 503 whose problem has `code`
`unavailable` and `reason` `not_forwarded`. A hosted gateway (Beads Cloud's)
sends it when it turned the request away before sending it on to the
project's service, because every slot was in use, so nothing was applied.
Such a write is sent again unchanged, within the same bounds as a read: at
most 3 attempts, and the same waits and 10s cap. Every other refusal of a
write is reported as it came: the gateway's other 503s, `bd serve`'s own, a
429, and the gateway's 502 `outcome_unknown`, which means the write may have
been applied. Over BDP (`--protocol bdp`) the `not_forwarded` refusal is not
resent.

### External dependency policy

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

### Queries and repairs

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
done in the server's own workspace. In 1.4.0, `--json` reports
`{"rows_corrected": 0, "maintained_by": "server"}`. On `main`, it also
reports `"rows_abstained": 0`.

### Embedding the HTTP backend

An embedding program that links beads as a library rather than running
`cmd/bd` registers this backend itself through the public
[`backend/http`](../backend/http) package (`bdhttp.Register`), and can open a
workspace with a credential scoped to one caller via
`beads.OpenBestAvailableWith` — see that package's doc comment for the
multi-tenant case. This surface is EXPERIMENTAL: pin an exact beads version.

## How sync handles multiple repositories, renames and transfers

### Repository matching in Beads 1.4.0 and 1.4.1

`bd github sync` (and `bd github pull`/`push`) syncs the one repository named
by `github.owner` and `github.repo`, but a database can hold beads from
several repositories. Since v1.3.3, sync matches, fetches and
updates only beads whose issue URL points at the configured repository, so
pulling issue 1313 from a second repository creates a new bead instead of
overwriting the bead linked to the first repository's issue 1313. A
`github:<number>` ref has no repository and is always read as the configured
one.

A repository you renamed or transferred keeps syncing whichever of its
names the config holds: GitHub redirects a former name to the repository, and
sync asks GitHub which repository each other name your beads link under
belongs to now (one request per name), so beads linked under the old name and
under the new one stay matched to their issues, and a pull relinks them to the
current URL. If the old name now belongs to another repository, beads still
linked under it count as another repository's: relink them
(`bd update <id> --external-ref <new-url>`), or the next pull imports their
issues again as new beads.

If GitHub gives no answer to one of these requests
(any failure but a 404: an outage, a dropped connection, a rate limit, a
refused token), the command stops with an error that names the repository,
instead of syncing without knowing which beads are the configured
repository's: a sync that skipped them would move its cursor past their edits,
and a later sync could overwrite those edits with no conflict. If the failure
is temporary, run the command again. If the error names another repository
your beads link to and GitHub refuses the token for it (a 403), give the token
read access to it. If the name is a former name of the configured repository,
relinking those beads to their issues' current URLs also ends the lookup.

### Individual issue transfers on main

On `main`, an issue transferred to another repository counts as that repository's. Pull,
push and conflict detection leave it and its bead alone, with a warning, as a
push does for any bead linked outside the configured repository. Telling it
from an issue of a renamed repository takes the repository's current name,
which sync reads from GitHub first. If GitHub answers that request with a 404,
push and conflict detection handle the issue as the configured repository's;
any other failure stops the command, as above.

## macOS user configuration

On macOS, bd no longer reads `~/Library/Application Support/bd/config.yaml` or the global `~/Library/Application Support/beads/PRIME.md`: probing that folder can raise a macOS privacy prompt (GH#8113). The macOS user config directory is now `$XDG_CONFIG_HOME` when set, otherwise `~/.config`, for both `bd/config.yaml` and `beads/PRIME.md`.

Move any settings in the old file to `bd/config.yaml`, and PRIME.md to `beads/PRIME.md`, in that directory; `bd doctor` lists the settings that differ and prints the commands.

Apart from `bd doctor`, bd reads the old config only when the new one has no `metrics.disabled` (normally once, after upgrading). It then carries the metrics settings (`metrics.disabled`, `metrics.endpoint`, `metrics.notice_shown`) into the new config, keeping any value the new config already sets, and in the same write the per-machine settings `bd config set` writes there: `node_id` unless the new config sets it or `bd config unset` removed it, and `mail.delegate` and `dolt.remotesapi-port` only when bd creates the new config (bd read those two from `~/.config/bd/config.yaml` alone whenever it existed).

When bd never reads the old file (`BD_DISABLE_METRICS` or `DO_NOT_TRACK` turns metrics off, the new config already has `metrics.disabled`, or one of the cases below keeps bd out of the old folder), nothing is carried; without `node_id`, the guard that keeps `bd reclaim` from reverting leases another replica granted is off.

If the old file cannot be read or parsed, nothing is carried and metrics are left off. If the new config cannot be written, bd leaves the old folder alone and metrics stay off on macOS until the user config sets `metrics.disabled` or `BD_DISABLE_METRICS` is set (`BD_DISABLE_METRICS` set to `0`, `false` or empty turns metrics on).

Metrics on macOS also stay off, silently, when the user config has a commented-out `metrics` block, unparseable YAML, a top level that is not a mapping (for example a file holding only `---`), a `metrics` key that is not a section, a dangling symlink or a non-bool `metrics.disabled`; `bd metrics on` or `bd metrics off` settles it (first fix unparseable YAML, a non-mapping top level or a non-section `metrics` key, and create the target folder of a dangling symlink).

On macOS bd leaves a `.lock` file named after the user config (`config.yaml.lock`), or after its target when the config is a symlink to an existing file. Paths are unchanged on Linux and Windows.

## Workspace configuration on main

On main, Dolt stores all issues. Setting `no-db` now fails. Beads warns
and ignores `no-db: true` and `BD_NO_DB=true`. Use `bd config unset no-db`
for the workspace setting. Remove any user-level or `config.local.yaml`
entries by hand.

### Missing metadata on main

When `.beads/metadata.json` is missing, source builds can select the only
existing embedded database or refuse when several exist. In 1.4.0 and 1.4.1, opening
the workspace can create an empty database. Follow the
[release recovery steps](../docs/reference/configuration.md#missing-metadatajson).

### Export coverage on main

`bd doctor --check=export` is the missing-ID staleness detector. It warns
about missing IDs and names `bd export -o <resolved-path>` as the refresh
action. It checks ID coverage only. Matching IDs say nothing about edits
to descriptions or status. Bare `bd doctor` and `bd doctor --check=artifacts`
do not perform this coverage check. For 1.4.0 and 1.4.1, use the
[manual refresh](../docs/core-concepts/sync-concepts.md#export-lag).

### Blocked flag repair on main

Migration 0059 could leave incorrect blocked flags
([#7037](https://github.com/gastownhall/beads/issues/7037)). Builds with
migration 0075 repair them automatically. For 1.4.0 and 1.4.1, follow the
[manual repair](../docs/getting-started/upgrading.md#repair-blocked-flags-after-migrating).

The repair commit replicates to other clones. An interrupted repair
continues without a prompt or `BD_ALLOW_MIGRATE` on the next migrating
open. In embedded mode that means the next command, including a read.
The next write handles it on a server because in server mode a read does
not migrate. If a pass was killed during the recompute and left dirty
tables, review the changes and run `bd dolt commit` before retrying.

**Wisps are clone-local.** Each clone repairs its own wisps. Run
`bd recompute-blocked` for any remaining issues blocked by local wisps.
The automatic repair skips the mutation journal, so consumers must refresh
their readiness snapshot. The reported total counts flag flips, possibly
more than one per row. It is not a count of rows 0059 broke.

### Repositories that manage their own hooks or .gitignore

A repository that runs its own hook manager, or keeps its own `.beads/.gitignore`,
can disable automatic changes. Commit the settings in `.beads/config.yaml`
to share them across clones.

```bash
bd config set hooks.manage false
bd config set gitignore.manage false
```

```yaml
hooks:
  manage: false
gitignore:
  manage: false
```

With `hooks.manage: false`:

- `bd hooks install` and `bd migrate hooks --apply` refuse with an error that
  names where the key is set and how to undo it there, and exit non-zero.
  `bd migrate hooks` checks the repository whose hooks it would rewrite, from
  any of its subdirectories, as well as the workspace it runs in.
- `bd init` and `bd config apply` skip hook installation with one informational
  line; `bd config drift` reports the hooks check as skipped, not as drift.
- `bd doctor` reports the Git Hooks and Git Hooks Dolt Compatibility checks as
  "Not managed by bd (hooks.manage=false)" with status ok, reports no pending
  hook migration, and `bd doctor --fix` leaves the hooks alone, so a legacy
  inline bd hook the compatibility check would flag is yours to fix.
  `bd doctor --check-health` and `bd info` stop reporting hooks.
- `bd hooks uninstall` and `bd hooks run` are unchanged, and `bd doctor --fix`
  still clears a `core.hooksPath` left pointing at a missing bd hooks directory.

With `gitignore.manage: false`, `bd init`, `bd bootstrap`, `bd connect` and
`bd doctor --fix` leave `.beads/.gitignore` and the project `.gitignore`
byte-for-byte as they are (the `bd init --stealth` and `bd doctor --fix` removal
of bd's section from the project `.gitignore` included). Your own ignore rules
must then keep the database and the machine-local files under `.beads` out of
git: `bd init` commits only its own files there (`config.yaml`,
`metadata.json`, `README.md` and `hooks/`), and `bd doctor` warns, with no fix,
while `.beads/.gitignore` is missing or lacks a pattern bd requires. It reports
the Project Gitignore check as not managed. The key does not cover
`.git/info/exclude`, which `bd init --stealth` and fork protection still update,
or the `.gitignore` entry `bd worktree create` adds for the worktree it creates.

Unlike `doctor.suppress.*`, which only hides a `bd doctor` warning and lives in
the database, these keys stop the writes themselves. bd reads them in this
order: `BD_HOOKS_MANAGE` or `BD_GITIGNORE_MANAGE`, the workspace's
`config.local.yaml` and `config.yaml`, then your user-level `config.yaml`. A
user-level `false` applies to every repository you run bd in, including the one
a `bd init` creates. Any value other than `true` or `false` is refused by
`bd config set` and read as the default, `true`.
