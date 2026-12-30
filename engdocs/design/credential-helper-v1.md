# Credential helper protocol `beads.credential/v1`

Status: bd 1.5 implements `method = helper` (`internal/httpclient/credhelper`)
and the `login` and `logout` actions through `bd auth login` and
`bd auth logout`, and, for named remotes, through `bd remote login` and
`bd remote logout` (see [Named remotes](#named-remotes)). The
conformance fixtures in `internal/creds/testdata/credhelper/` and the test that
reads them (`internal/creds/credhelper_fixtures_test.go`) are the executable
part of the contract; where this page and the fixtures disagree, fix one of
them in the same change.

A credential helper is a separate program that hands bd an access token for one
server. It is the extension point for credential sources bd does not build in:
password managers, cloud SSO tools, corporate token services. Standard OAuth
servers do not need a helper; bd will talk to them directly.

The protocol formalises what `BEADS_HTTP_TOKEN_COMMAND` already does (run a
program, read a token from its stdout) and adds what that rung lacks: a
versioned request, interactive login and logout, a typed error, and a way to
tell the helper that the server refused the last token.

The words MUST, MUST NOT, SHOULD and MAY are used as in RFC 2119.

## Where a helper fits

bd's HTTP credential ladder is unchanged. It still tries, in order,
`BEADS_HTTP_TOKEN`, then `BEADS_HTTP_TOKEN_COMMAND`, then the user's
credentials file (`BEADS_CREDENTIALS_FILE`, else `~/.config/beads/credentials`,
`%APPDATA%\beads\credentials` on Windows), then no credential. A helper is
selected only by the user's own configuration: in the credentials file, by the
`[host:port]` section of the server being called, or, for a named remote, by
an explicit login (see [Named remotes](#named-remotes)):

```ini
# Runs bd-credential-example from PATH for api.example.com:443.
[api.example.com:443]
method         = helper
helper         = example
# Every helper.<key> goes to the helper in the request's config object.
helper.account = ci
helper.state   = /home/ci/.local/state/bd-credential-example
```

The credentials file treats `#` as the start of a comment anywhere on a line,
so no value, `helper.<key>` values included, can contain `#`. There is no
quoting or escaping.

**A `method = helper` section rejects unknown keys.** It may hold only
`method`, `helper`, `helper.<key>` entries and `password` (and, in a named
remote's `[remote "ID"]` section, `endpoint`). A `password` is
ignored by this bd and kept for older bd, which reads only `password`;
`bd auth status` warns about it. Any other key is a hard error naming the
file, the section and the key, never a value. This is the same policy as every
other credentials-file method. Key names are case-sensitive and must be lower
case, `helper.<key>` names included (`helper.account`, not `helper.Account`):
a key with an upper-case letter is refused, and so is a key set twice.

Rules that follow from that placement:

- **Only the matching section runs.** bd never runs a helper because a rung
  above was empty, and never runs one for a server whose section does not name
  it. For a named remote, only the provider its saved login names runs.
- **The environment rungs still win.** A `BEADS_HTTP_TOKEN` or
  `BEADS_HTTP_TOKEN_COMMAND` entry for the same host is used before the file is
  read, as today.
- **Nothing in a project selects a helper.** `.beads/.env`, `config.yaml`,
  `metadata.json` and `http_target.json` cannot name a helper, a helper path or
  a `helper.<key>` value. The credentials file is user-global.
- **A server cannot select a helper.** Nothing a server returns names an
  executable or changes a helper's configuration.

### Named remotes

`bd remote add NAME URL` registers a service URL under a personal name in
the user's own `config.yaml`; `-R NAME`, `BD_REMOTE` or `bd connect NAME`
selects it. With `BD_NO_PERSONAL_REMOTES` set in the caller's environment,
only `-R NAME` (or a qualified `//NAME/ID`) does, bd sends no saved login a
command did not select, and `bd remote login`, `logout` and `whoami` need a
NAME or a URL. A named remote's login can use a helper from
one of three local sources, each naming a provider ID:

- a `[remote "ID"]` section of the credentials file. Its `endpoint` key names
  the service URL it serves; its other keys are a method's, as in a
  `[host:port]` section, and a `method = helper` section also needs
  `helper.account`. The IDs `credentials` and `linked-bearer` are reserved.
- an entry of the personal provider catalog, `authn.json` in bd's user
  configuration directory, owner-only like the credentials file. An entry has
  `id`, `helper`, `resources` (the service URLs it serves) and `config`, which
  needs `account`; an entry with `"newLogin": true` has an absolute `helper`
  and no `resources` (see
  [New endpoint login](#new-endpoint-login-the-onboarding-extension)).
- the reserved ID `credentials`: the `[host:port]` section of the remote's
  URL.

Only `bd remote login NAME --provider ID` binds a helper to a name (later
logins of the name reuse it). bd never picks one because it is the only one
configured, and a project, a server, a default or a directory connection
cannot pick one. The login saves the binding (the provider ID, a digest of
its section or catalog entry and the resolved helper path) in the user's
login book, and later commands for that name use only that binding; one
whose section, entry or helper path changed stops working until the next
explicit login. For such a binding:

- `resource` is the remote's registered service URL and `origin` its scheme,
  host and port, rendered as for a section. Both come from the user's own
  registry, not from a project.
- `config` is the section's `helper.<key>` entries, or the catalog entry's
  `config` object.
- `login` runs for an account no other name has bound; an account another
  name already bound is checked with `get` alone. `bd remote logout NAME`
  runs `logout` and signs out every name bound to that account.
- bd attaches the token only to requests under the registered service URL:
  the same origin and the same path prefix.

On Windows, and on any other build that cannot check who owns a file, bd
ignores the provider catalog and the credentials file's `[remote "ID"]`
sections, and refuses `bd remote login NAME --provider ID` for every ID,
`credentials` included: nothing there can show that the user wrote them. A
named remote there signs in with a bearer (`--with-token` or `--token-env`).
The `[host:port]` sections still serve `bd auth` and directory connections
through the usual credential ladder.

## Resolving the executable

- `helper = <name>`: `<name>` MUST match `^[a-z0-9][a-z0-9-]{0,62}$`. bd looks
  up `bd-credential-<name>` with Go's `exec.LookPath`, which searches `PATH`
  and, on Windows, applies `PATHEXT`. bd refuses a result relative to the
  current directory (`exec.ErrDot`) and, in addition, any result for which
  `filepath.IsAbs` is false, so an empty or relative `PATH` entry can never
  resolve a helper from the working directory.
- `helper = /absolute/path/to/program`: used as given. On Windows, a drive or
  UNC absolute path.
- Anything else is refused with an error that names the file and section: a
  relative path, a name containing `/` or `\`, a name outside the character
  set.

Lookup by name trusts `PATH`. A directory earlier on `PATH` that someone else
can write can shadow the helper, exactly as it can shadow `git`, `ssh` or any
other program run by name. A user who wants the binding to one file configures
the absolute path.

## Invocation

argv is exactly `[<executable>, <action>]`. bd runs the program directly, never
through a shell, so nothing secret or user-controlled is on the command line.

| Action | Required | When bd runs it |
|---|---|---|
| `get` | yes | Whenever bd needs a token for the section's origin and has no cached one, and once more after a 401 (see [Caching and refresh](#caching-and-refresh)). |
| `login` | no | From `bd auth login <url>`, or `bd remote login NAME --provider ID` for an account not yet bound (see [Named remotes](#named-remotes)). |
| `logout` | no | From `bd auth logout <url>` or `bd remote logout NAME`. |

A helper answers `unsupported_action` (see [Errors](#errors)) for any action
it does not implement: `login` or `logout`, and any action a later v1
revision adds. It MUST NOT treat an action it does not know as `get`. bd then
reports that the helper does not support that action. New actions therefore
stay additive within v1.

### Request transport

The request is one JSON object in the environment variable
`BEADS_CREDENTIAL_REQUEST`. It is never secret. Using the environment leaves
stdin free for an interactive login. The encoded request is at most 8 KiB; bd
refuses to run a helper whose section would make it larger (in practice, too
many or too long `helper.<key>` values), with an error naming the section.

| Stream | `get` and `logout` | `login` |
|---|---|---|
| stdin | the null device | bd's own stdin (normally the user's terminal) |
| stdout | captured: the response | captured: the response |
| stderr | captured: the first 4 KiB kept, the rest read and discarded so the helper never blocks on a full pipe; control characters stripped; appended to bd's error on failure | bd's own stderr (normally the user's terminal) |

Routine commands never prompt. Only `login` may
interact with the user. A `get` that needs the user MUST answer
`interaction_required` rather than wait for input.

During `login`, stdout is still captured for the response, so anything a helper
prints there never reaches the user. Prompts, device codes and URLs MUST go to
stderr (or directly to the terminal device).

A helper MUST NOT pass the request, or any value from it, through a shell:
no `eval`, no `sh -c "… $BEADS_CREDENTIAL_REQUEST …"`, no unquoted
interpolation. `challenge` is server-controlled and `config` is free text.

### Environment

bd removes these variables from the environment it passes to the helper:

- every `BEADS_*` and `BD_*` variable;
- every variable a project `.beads/.env` is allowed to set
  (`creds.AllowedProjectEnvKey`): beyond `BEADS_*` and `BD_*`, the Dolt remote
  credential pair and the other non-prefixed keys that filter admits;
- every variable bd actually imported from a project `.beads/.env`;
- every variable named by a `client_secret_env` key anywhere in the
  credentials file, so a secret configured for one server never reaches a
  helper for another.

bd then sets `BEADS_CREDENTIAL_REQUEST` itself, last. Everything else passes
through unchanged. That includes the helper ecosystem's own settings, such as
a vault token or a cloud session or profile variable, which a helper may
legitimately need.

A helper MUST take its bd-facing configuration only from the request's
`config` object, and MUST NOT read any `BEADS_*` or `BD_*` variable other than
`BEADS_CREDENTIAL_REQUEST`.

### Running under an older bd

A v1 helper can also serve an older bd through the legacy
`BEADS_HTTP_TOKEN_COMMAND` rung, which reads its stdout with a looser parser
(see [Credential](#credential-from-get-exit-0)). That bd sets no request and
does not scrub the environment, and it may have imported a
`BEADS_CREDENTIAL_REQUEST` from a project's `.beads/.env`. So:

- A helper MUST ignore `BEADS_CREDENTIAL_REQUEST` whenever its argv has
  anything beyond the single action argument.
- The documented legacy recipe passes the helper's own flags, so the helper
  takes its configuration from them:

  ```sh
  BEADS_HTTP_TOKEN_COMMAND='api.example.com=bd-credential-example get --account ci'
  ```

- A helper run with exactly `[<executable>, <action>]` and no
  `BEADS_CREDENTIAL_REQUEST` answers `invalid_request`.
- **Never configure a helper in `BEADS_HTTP_TOKEN_COMMAND` as a bare
  `<executable> <action>`.** Under an older bd that form would make the helper
  read a `BEADS_CREDENTIAL_REQUEST` a project's `.beads/.env` may have
  planted. Always pass the helper's own flags.

bd refuses `BEADS_CREDENTIAL_*` keys in a project `.beads/.env`. That refusal
ships no later than the `method = helper` implementation.

### Limits

| Limit | Value |
|---|---|
| `get` and `logout` run time | 30 s. bd runs the helper in its own process group (a Job Object on Windows). On expiry, and also when bd itself is interrupted or terminated, bd kills that whole group, not only the helper, then waits at most 5 s more for the output pipes to close (`exec.Cmd.WaitDelay`) before giving up on them, so a grandchild holding a pipe cannot stall bd. |
| `login` run time | No bd timeout. The helper MUST bound its own flow (for example, the device code's `expires_in`). The helper stays in bd's foreground process group, so it can read the terminal and receives the user's Ctrl-C directly. |
| `login` interrupted | When bd is interrupted (or its context is cancelled) during `login`, it sends the helper an interrupt and kills it 0.5 s later; a second interrupt kills it at once; on Windows it is killed at once. Only the helper's own process is signalled. A terminal Ctrl-C can therefore reach the helper as two interrupts (the terminal's and bd's). bd saves its stdin's terminal state before the run and restores it afterwards, so a helper killed at a passphrase prompt cannot leave echo off. |
| Request (`BEADS_CREDENTIAL_REQUEST`) | 8 KiB encoded. |
| stdout | 64 KiB. Longer output is an error. |
| stderr kept (`get`, `logout`) | 4 KiB; the rest is drained and discarded. |
| `challenge` | See [The challenge](#the-challenge). |

## The request

```json
{
  "apiVersion": "beads.credential/v1",
  "kind": "CredentialRequest",
  "action": "get",
  "resource": "https://api.example.com/beads/api/v0/projects/p_123",
  "origin": "https://api.example.com:443",
  "interactive": false,
  "refresh": true,
  "refused_token_sha256": "94756f3d03f2cb23140adf777087f2357d7cc08bbab8c26b3986193b1ab5bb73",
  "challenge": {"scheme": "Bearer", "realm": "beads", "error": "invalid_token"},
  "config": {"account": "ci", "state": "/home/ci/.local/state/bd-credential-example"},
  "client": {"name": "bd", "version": "1.5.0"}
}
```

| Field | Presence | Meaning |
|---|---|---|
| `apiVersion` | always | The version bd is speaking. `beads.credential/v1` for this page. |
| `kind` | always | `CredentialRequest`. |
| `action` | always | `get`, `login` or `logout`, the same as argv. |
| `resource` | always | The workspace target: the server URL the workspace is connected to (for `bd auth login <url>` and `bd auth logout <url>`, that `<url>`), with no userinfo, query or fragment. It is the same for every request bd makes in that workspace, not the URL of each call. Its scheme, host and port are those of `origin`. **Project-controlled input:** the path comes from the workspace's `http_target.json`, which a cloned repository can supply; only its origin is bound by the user's credentials-file section. A helper MUST NOT treat the path as trusted (see the `access_denied` advice below). For a named remote it is instead the registered service URL from the user's own registry, which no project controls. |
| `origin` | always | The scheme, host and port the credentials-file section matched (for a named remote, those of its registered URL), normalised: lowercase, IDNA, the port always spelled out. |
| `interactive` | always | `true` exactly when `action` is `login`. |
| `refresh` | always | `true` only on the single `get` bd sends after the server refused a token. The helper MUST NOT answer from a cache entry holding that token. |
| `refused_token_sha256` | exactly when `refresh` is true | Lowercase hex SHA-256 of the refused `access_token`. A helper that keeps its own cache can compare it: if its current token is already a different one, it may return that without minting. |
| `challenge` | only with `refresh: true`, when the 401 carried a usable challenge | See [The challenge](#the-challenge). |
| `config` | when the section has `helper.<key>` entries, or a catalog entry has `config` | Every `helper.<key> = value` of the section, key without the `helper.` prefix, value verbatim, or the catalog entry's `config` object; all strings. These values are not treated as secret: the credentials file is readable configuration, and bd may show `config` in diagnostics. Never put a secret there. |
| `onboarding` | only for a new-endpoint login | The `onboarding` extension, `{"account": "bd-<hex>"}`, which every success reply acknowledges by echoing `resource` and the account. See [New endpoint login](#new-endpoint-login-the-onboarding-extension). bd never puts its own values in `config`. |
| `client` | always | `name` and `version` of the program sending the request. For display and diagnostics only. |

A helper MUST ignore request fields it does not know.

The helper SHOULD use `resource` to mint tokens bound to that server and
project, and SHOULD refuse (`access_denied`) a resource it does not serve.

### The challenge

`challenge` carries what the server's `WWW-Authenticate` said on the 401 that
triggered the refresh. **It is untrusted server input.**

- **Which challenge.** When the response carries several challenges, bd passes
  the first whose scheme is `Bearer` (case-insensitive). With no `Bearer`
  challenge, bd sends no `challenge` object.
- **Which parameters.** Only `scheme`, `realm`, `error`, `scope` and
  `resource_metadata`. Every other parameter is dropped.
- **Character set.** A value is passed only if every byte is printable ASCII
  (0x20 to 0x7E). A value with any other byte is dropped.
- **Length.** A value longer than 256 bytes is dropped, never truncated, so a
  helper never sees a cut-off scope or URL. After that, if the values' byte
  lengths sum to more than 1024, bd drops `resource_metadata`, then `scope`,
  then `realm`, until they fit. Because every value is printable ASCII, this
  bound holds whatever JSON encoder writes the request.
- **Scheme.** `scheme` is always present in a `challenge` object.

A helper that acts on `error` or `scope` MUST validate them, and MUST NOT treat
anything in the challenge as a URL to fetch, a program to run, or an
instruction to widen what it mints.

## Responses

Every response is one JSON object on stdout.

**Framing.**
- The output MUST be UTF-8 and MUST NOT start with a byte-order mark.
- Whitespace before and after the object is allowed (a trailing newline is
  normal). Anything else after the object is an error.
- Member names MUST be unique within each object; a duplicate name is an
  error.
- Member names are matched exactly, case included. `Access_Token` is not
  `access_token`. bd refuses a response in which an object has a member name
  that differs only in case from a name this page defines for that object
  (the envelope plus that kind's fields at the top level), because common JSON
  decoders (Go's among them) would otherwise match it silently. A name defined
  only for another object or kind is simply unknown, and ignored.

**Envelope.** Every response MUST carry `apiVersion` and `kind`. Except for an
`unsupported_version` error (see [Versioning](#versioning)), `apiVersion` MUST
be the version the request asked in. bd ignores members it does not know, so
later v1 revisions can add optional fields, with the reserved names below as
the exception.

**Reserved names.** `token` and `username`, in any letter case, are reserved in
every v1 response. The legacy command-rung parser reads `token` before
`access_token` and reads `username` as a credential username, so a response
carrying either would mean one thing to this protocol and another to an older
bd. A helper MUST NOT send them, and bd refuses a response that does.

### New endpoint login (the `onboarding` extension)

A user may explicitly trust a local helper for onboarding at registered
endpoints. This mode requires an absolute executable and the client
invocation `bd remote login NAME --provider ID` with exactly one name.
Defaults, directory connections, multi-name requests and service replies
cannot start it. It inherits no credentials from an existing profile.

It is an opt-in extension in the sense of [Versioning](#versioning): a
request field paired with a response acknowledgement.

- **Request.** bd adds the top-level member `onboarding`, an object with one
  string, `account`: `"bd-"` followed by the lowercase hexadecimal SHA-256
  digest of the UTF-8 local configuration ID, one NUL byte and the UTF-8
  request `resource`. bd adds nothing to `config`, which stays the user's.
- **Acknowledgement.** Every success reply to an `onboarding` request (the
  login `Status`, every `Credential`, refreshes and later reads included,
  and the logout `Status`) must include a top-level string `resource` equal
  to the request resource and a top-level object `onboarding` whose
  `account` equals the request's, both after JSON decoding and compared
  without further normalization. On mismatch or omission bd stops before
  using the response; a logout it cannot confirm fails and keeps the local
  binding. A helper that does not know `onboarding` ignores it and sends no
  account echo, so bd refuses it for this mode rather than use a token
  minted for an unchecked destination. The `resource` echo alone is not an
  acknowledgement: a helper may send one to any request.
- **Without `onboarding`**, bd ignores the `resource` and `onboarding`
  members of a response; ordinary profiles need no echo.

The helper must check the exact resource independently, refuse unsupported
destinations and keep sessions separate by resource and account. Never reuse
a credential from another destination. For an unbound account, require a
successful interactive `login` before `get`; an unsupported login fails. Only
save a binding after protected service acceptance. An existing binding may
use noninteractive verification without another interactive login.

### `Credential` (from `get`, exit 0)

```json
{
  "apiVersion": "beads.credential/v1",
  "kind": "Credential",
  "access_token": "…",
  "token_type": "Bearer",
  "expirationTimestamp": "2026-12-17T21:30:00Z",
  "scope": "beads:read beads:write",
  "provider": {"id": "com.example.sso", "name": "Example SSO"},
  "subject": "user@example.com"
}
```

| Field | Required | Rule |
|---|---|---|
| `access_token` | yes | Non-empty, no whitespace or control characters. Sent as `Authorization: Bearer <access_token>`. |
| `token_type` | no | Defaults to `Bearer`. Compared case-insensitively (RFC 6749 §5.1). Any other value is refused. `DPoP` is reserved; bd does not sign resource requests. |
| `expirationTimestamp` | no | An RFC 3339 `date-time` in exactly this form: `YYYY-MM-DDTHH:MM:SS`, an optional fraction of 1 to 9 digits, then `Z` or `±HH:MM`. Upper-case `T` and `Z` only. A value that does not match is an error; bd never silently substitutes a default. Helpers SHOULD send this rather than `expires_in`, because an absolute time is immune to process start-up latency. |
| `expires_in` | no | Seconds from now, a JSON integer (not a string) from 1 to 31536000 (one year). Read only when `expirationTimestamp` is absent. |
| `scope` | no | The token's space-separated scopes. Informational. |
| `provider` | no | Optional display metadata for a successful Credential or Status response. See below. |
| `resource`, `onboarding` | only to acknowledge `onboarding` | See [New endpoint login](#new-endpoint-login-the-onboarding-extension). Also allowed in a `Status`. |
| `subject` | no | Who the token is for, for display by `bd auth status`. bd never makes a decision on it. Before display bd removes control characters and Unicode format characters (category Cf, which includes bidirectional overrides and zero-width characters) and shows at most 256 characters. |

**Every v1 `Credential` is also a valid `BEADS_HTTP_TOKEN_COMMAND` output.**
The legacy parser reads `access_token` and `expirationTimestamp` (or
`expires_in`) and ignores the other fields, and the reserved names keep it
from reading anything else. The fixture test pins this promise.

### `Status` (from `login` and `logout`, exit 0)

```json
{"apiVersion": "beads.credential/v1", "kind": "Status",
 "subject": "user@example.com", "expirationTimestamp": "2026-12-18T05:00:00Z"}
```

Both fields are optional. `expirationTimestamp` (same format as above) is when
the helper's session, not an access token, ends. `subject` is sanitised for
display as in a `Credential`.

Both success replies can include `provider`, an object with `id` and `name`.
Use a short ASCII identifier such as `com.example.sso` (1–64 letters,
digits, periods, underscores or hyphens, starting with a letter or digit).
Clients sanitize the display name like `subject`. Missing or unusable
metadata leaves authentication unchanged. For display, use the executable
basename without a leading `bd-credential-` when no usable name is available.
Never include secrets in these fields. Discard subject or provider text
that contains the returned token, including after sanitization.

A client may cache these labels for the exact saved binding for offline
inspection. They are helper-reported hints only. They cannot establish
identity or trust, select an installation or determine account sharing.

**A `Status` never carries a token.** bd refuses a `Status` that has an
`access_token`, `token` or `username` member, in any letter case, so a token
printed by mistake is never accepted, logged or shown.

### Errors

A helper that fails exits non-zero. It MAY print a `CredentialError` on
stdout; without one, bd reports the exit status and the captured stderr.

```json
{"apiVersion": "beads.credential/v1", "kind": "CredentialError",
 "error": "interaction_required", "error_description": "session expired"}
```

| `error` | Meaning | What bd does |
|---|---|---|
| `interaction_required` | The helper needs the user (no session, session expired). | "not logged in to `<origin>`: run `bd auth login <origin>`"; for a named remote, it says to run `bd remote login NAME --provider ID`. |
| `access_denied` | The helper will not issue a token for this resource. | Shows `error_description`. |
| `invalid_request` | The request was malformed, missing, or `config` is wrong. | Shows `error_description`. |
| `temporarily_unavailable` | The helper's backend is down. | Shows `error_description`. Never retried automatically. |
| `unsupported_version` | The helper does not speak the requested `apiVersion`. MUST carry `supported`, the list of versions it speaks, which includes the error's own `apiVersion`. | See [Versioning](#versioning). |
| `unsupported_action` | The helper does not implement this action. | "helper `<name>` does not support `<action>`". |

`error_description` is optional. bd shows it on one line, at most 256
characters, with control and format characters removed. `supported` appears
only with `unsupported_version`. Any other `error` value is a protocol error.

bd never prints a helper's stdout verbatim, in any case.

### What bd refuses

On the `method = helper` path, bd refuses, with an error naming the helper and
the origin but never a value:

- output that breaks the [framing](#responses) rules: not UTF-8, a byte-order
  mark, not exactly one JSON object, a duplicate member name, a member name
  that differs only in case from one defined for that object;
- a missing `apiVersion` or `kind`, or an `apiVersion` other than the one asked
  (outside `unsupported_version`);
- a reserved member name (`token`, `username`) in any response, or a token
  member (`access_token`, in any case) in a `Status` or a `CredentialError`;
- a `kind` that does not fit the action (a `Credential` from `login`, a
  `Status` from `get`);
- a `Credential` without `access_token`, or with a `token_type` other than
  Bearer, an `expirationTimestamp` not in the format above, or an `expires_in`
  outside 1 to 31536000;
- a `CredentialError` with an unknown `error`, or on exit 0;
- an `unsupported_version` error whose `supported` list does not include the
  error's own `apiVersion`, or has an entry that is not a `beads.credential`
  version;
- a `supported` member on any other `error`, even `null`;
- an `error_description` that is not a string, `null` included.

The legacy command rung (`BEADS_HTTP_TOKEN_COMMAND`) is not this protocol and
keeps its looser rules: a bare token, or JSON without `apiVersion`.

## Versioning

- A helper MUST read `apiVersion` first, before interpreting any other request
  field. If it does not speak that version it answers `unsupported_version` at
  once, with `"supported": [...]`.
- That one error is the only response whose `apiVersion` may differ from the
  request's: it names a version the helper speaks. bd reads only `error` and
  `supported` from it.
- bd sends the highest version it speaks. On `unsupported_version` it retries
  once with the newest version both sides speak, or fails naming both lists.
  bd remembers the negotiated version per helper executable for the rest of
  the process, so it negotiates at most once per helper per process.
- Within v1, new optional request and response fields are additive: a helper
  ignores request fields it does not know, and bd ignores response fields it
  does not know (other than reserved names). A change that removes a field,
  changes a meaning or adds a required field is `beads.credential/v2`.
- A later v1 revision that defines a new member name also makes its case
  variants refused, as for every name this page defines. A helper MUST spell
  every member exactly and MUST NOT send case variants of any name.
- `config` belongs to the user: it holds only the section's `helper.<key>`
  entries (or a catalog entry's `config`), and bd never adds keys of its own
  there. Anything bd adds to a request is a new top-level field.
- A v1 revision may add an opt-in extension: a request field older helpers
  ignore, together with a response field a helper returns to acknowledge it
  honoured the field. bd fails closed when it sent the field and the
  acknowledgement is missing; a request without the field behaves exactly as
  before. Such a pair is additive, not a new required field.

## Caching and refresh

- bd caches a helper's token in process, per (helper executable, origin,
  resource, digest of `config` and of the `onboarding` account, if any),
  single-flight, until its expiry minus 10 s. Without an expiry it uses 60 s,
  as the command rung does. A token whose window has already ended when it
  arrives (one reported with less than about 15 s left) is still sent for 5 s
  rather than asked for again on every request, so it can go out after its
  reported expiry: a helper should hand out tokens with comfortably more than
  15 s left.
- A failed `get` is not cached: the next request runs the helper again. A
  short-lived bd stops at the first error; a long-lived client (an embedder's
  in-process ladder) runs a failing helper once per request.
- bd never writes a helper's token to disk. The helper owns persistence,
  refresh tokens and their rotation.
- When the server answers 401 with token T:
  - bd runs `get` with `refresh: true` only if its cache entry still holds T
    or is empty (for example, it expired meanwhile). If the entry already
    holds a different token, another request has refreshed, and bd retries
    with that token without calling the helper.
  - There is at most one refresh call per refused token. Concurrent 401s for
    T share it.
  - A refresh call never joins an in-flight non-refresh `get`, which could
    return T again; it starts its own call.
  - The request carries `refused_token_sha256` (the hash of T) and the
    challenge.
  - bd retries the original request once if the new token differs from T. A
    second 401 is final. A 403 never refreshes.
- A program that runs many short bd processes calls the helper about once per
  process. A helper with a slow backend SHOULD keep its own cache, and on
  `refresh` SHOULD use `refused_token_sha256` to avoid minting twice.

## Host scoping

- A section binds a helper to one exact `host:port`. bd looks the section up
  by the host as the workspace URL spells it, with the port spelled out (the
  default port filled in), so write the header that way; the request's
  `origin` is that origin rendered lowercase and IDNA.
- A token from a helper is attached only to requests to that origin. bd
  refuses every HTTP redirect, so a token never follows one to another host.
- A named remote's login binds a helper to the remote's registered service
  URL instead: bd attaches the token only to requests under that URL (see
  [Named remotes](#named-remotes)).
- bd refuses to send any credential over plain `http://` to a non-loopback
  host unless the user has explicitly accepted that risk with
  `BEADS_HTTP_ALLOW_INSECURE` (`=<host[:port]>` for one server, or `=1`) in
  their own environment. A project `.beads/.env` cannot set it, an
  `allow_plaintext` in the workspace's `http_target.json` grants nothing, and
  `bd connect --allow-plaintext` covers only connect's own handshake.

## Security requirements for helpers

A helper:

- MUST NOT write a token, secret, refresh token or password to stderr, or to
  stdout outside `access_token`;
- MUST NOT send the reserved names `token` or `username`;
- MUST NOT expect a secret on argv or in `config`, and MUST NOT ask users to
  put one in the credentials file;
- MUST take bd-facing configuration only from `config` (or, under an older bd,
  from its own flags), never from other `BEADS_*` or `BD_*` variables;
- MUST ignore `BEADS_CREDENTIAL_REQUEST` when argv has more than the action;
- MUST treat `challenge` as untrusted input, and MUST NOT pass the request or
  any part of it through a shell;
- MUST NOT prompt during `get` or `logout`, and MUST NOT write prompts to
  stdout during `login`;
- MUST, when interrupted during `login`, stop every process it started that
  is still running (a loopback redirect listener, a poller; not a browser
  window it asked the desktop to open) within 0.5 s (bd signals only the
  helper's own process, then kills it), and MUST NOT treat a second
  interrupt as different from the first;
- SHOULD refuse a `resource` it does not serve;
- SHOULD store anything persistent with owner-only permissions, under a path
  the user configured (`helper.state`) rather than one derived from `HOME`, so
  it still works under service managers that run bd with a different home
  directory.

## Conformance fixtures

`internal/creds/testdata/credhelper/valid/` holds one example of each request
action, each response kind and each error code. `invalid/` holds responses bd
must refuse and requests bd must never send, each listed in the test with the
reason. The test:

- applies the reader rules above to every fixture (framing, exact-case and
  unique member names, reserved names, envelope, per-kind rules);
- additionally decodes every valid fixture strictly into Go types that mirror
  this page, refusing unknown members, to catch typos in the fixtures (bd
  itself ignores unknown members);
- requires every invalid fixture to be refused for its listed reason;
- parses every valid `Credential` with the legacy command-rung parser and
  checks it yields the same token, no username, and the same expiry.

A third-party helper can check its own output against the same rules by
copying the fixtures.
