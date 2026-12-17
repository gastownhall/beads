# Credential helper protocol `beads.credential/v1`

Status: proposed for bd 1.5. Nothing on this page is implemented yet. The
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
selected only inside the credentials file, by the `[host:port]` section of the
server being called:

```ini
[api.example.com:443]
method        = helper
helper        = vault                     ; runs bd-credential-vault from PATH
helper.account = ci                       ; every helper.<key> goes to the helper
helper.state  = /home/ci/.local/state/bd-credential-vault
```

Rules that follow from that placement:

- **Only the matching section runs.** bd never runs a helper because a rung
  above was empty, and never runs one for a server whose section does not name
  it.
- **The environment rungs still win.** A `BEADS_HTTP_TOKEN` or
  `BEADS_HTTP_TOKEN_COMMAND` entry for the same host is used before the file is
  read, as today.
- **Nothing in a project selects a helper.** `.beads/.env`, `config.yaml`,
  `metadata.json` and `http_target.json` cannot name a helper, a helper path or
  a `helper.<key>` value. The credentials file is user-global.
- **A server cannot select a helper.** Nothing a server returns names an
  executable or changes a helper's configuration.

## Resolving the executable

- `helper = <name>`: `<name>` MUST match `^[a-z0-9][a-z0-9-]{0,62}$`. bd looks
  up `bd-credential-<name>` with Go's `exec.LookPath`, which searches `PATH`
  and, on Windows, applies `PATHEXT`. A result relative to the current
  directory (`exec.ErrDot`) is refused, so a checked-out repository cannot
  plant a helper by putting `.` on `PATH`.
- `helper = /absolute/path/to/program`: used as given. On Windows, a drive or
  UNC absolute path.
- Anything else is refused with an error that names the file and section: a
  relative path, a name containing `/` or `\`, a name outside the character
  set.

## Invocation

argv is exactly `[<executable>, <action>]`. bd runs the program directly, never
through a shell, so nothing secret or user-controlled is on the command line.

| Action | Required | When bd runs it |
|---|---|---|
| `get` | yes | Whenever bd needs a token for the section's origin and has no cached one, and once more after a 401. |
| `login` | no | Only from `bd auth login <url>`. |
| `logout` | no | Only from `bd auth logout <url>`. |

A helper that does not implement `login` or `logout` answers
`unsupported_action` (see [Errors](#errors)). bd then reports that the helper
does not support that action.

### Request transport

The request is one JSON object in the environment variable
`BEADS_CREDENTIAL_REQUEST`. It is never secret. Using the environment leaves
stdin free for an interactive login.

| Stream | `get` and `logout` | `login` |
|---|---|---|
| stdin | the null device | the user's terminal |
| stdout | captured: the response | captured: the response |
| stderr | captured, at most 4 KiB kept, control characters stripped, appended to bd's error on failure | the user's terminal (prompts, device codes, URLs) |

Routine commands never prompt. Only `login`, run by `bd auth login`, may
interact with the user. A `get` that needs the user MUST answer
`interaction_required` rather than wait for input.

### Environment

The helper inherits bd's environment minus:

- every variable bd imported from a project `.beads/.env`, so a cloned
  repository cannot steer a helper;
- `BEADS_HTTP_TOKEN`, `BEADS_HTTP_TOKEN_COMMAND`, the other command-valued
  settings bd knows (`BEADS_DOLT_CREDENTIAL_COMMAND`, …) and every variable
  whose name ends in `_TOKEN`, `_PASSWORD` or `_COMMAND`, so a helper never
  sees credentials meant for other servers.

bd sets `BEADS_CREDENTIAL_REQUEST` last, so an inherited copy cannot shadow it.

A helper MUST take its configuration only from the request's `config` object.
Apart from `BEADS_CREDENTIAL_REQUEST`, it MUST NOT read `BEADS_*` or `BD_*`
environment variables to decide what to do. Variables a helper's own ecosystem defines (a vault address, a cloud
profile) are the helper's business.

### Limits

| Limit | Value |
|---|---|
| `get` and `logout` run time | 30 s, then the process is killed. |
| `login` run time | No bd timeout. The helper MUST bound its own flow (for example, the device code's `expires_in`). |
| stdout | 64 KiB. Longer output is an error. |
| stderr kept (`get`, `logout`) | 4 KiB. |
| `challenge` in the request | Each value at most 256 bytes, the encoded object at most 1 KiB. |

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
  "challenge": {"scheme": "Bearer", "realm": "beads", "error": "invalid_token"},
  "config": {"account": "ci", "state": "/home/ci/.local/state/bd-credential-vault"},
  "client": {"name": "bd", "version": "1.5.0"}
}
```

| Field | Presence | Meaning |
|---|---|---|
| `apiVersion` | always | The version bd is speaking. `beads.credential/v1` for this page. |
| `kind` | always | `CredentialRequest`. |
| `action` | always | `get`, `login` or `logout`, the same as argv. |
| `resource` | always | The URL bd is about to call, with no userinfo, query or fragment. Its scheme, host and port are those of `origin`. |
| `origin` | always | The scheme, host and port the credentials-file section matched, normalised: lowercase, IDNA, the port always spelled out. |
| `interactive` | always | `true` exactly when `action` is `login`. |
| `refresh` | always | `true` only on the single `get` bd sends after the server refused the previous token. The helper MUST NOT answer from its own cache. |
| `challenge` | only with `refresh: true` | The parsed `WWW-Authenticate` challenge of that 401, when it carried one. See below. |
| `config` | when the section has `helper.<key>` entries | Every `helper.<key> = value` of the section, key without the `helper.` prefix, value verbatim, all strings. Never secret: the credentials file is not a secret store. |
| `client` | always | `name` and `version` of the program sending the request. For display and diagnostics only. |

`challenge` holds only the known parameters `scheme`, `realm`, `error`,
`scope` and `resource_metadata`, each bounded as in [Limits](#limits). **It is
untrusted server input.** A helper that acts on `error` or `scope` MUST
validate them, and MUST NOT treat anything in the challenge as a URL to fetch,
a program to run, or an instruction to widen what it mints.

The helper SHOULD use `resource` to mint tokens bound to that server and
project, and SHOULD refuse (`access_denied`) a resource it does not serve.

## Responses

Every response is one JSON object on stdout. It MUST carry `apiVersion` (the
version it was asked in) and `kind`. bd reads only the fields this page defines
and ignores the rest, so later v1 revisions can add optional fields. Fields are
case-sensitive.

### `Credential` (from `get`, exit 0)

```json
{
  "apiVersion": "beads.credential/v1",
  "kind": "Credential",
  "access_token": "…",
  "token_type": "Bearer",
  "expirationTimestamp": "2026-12-17T21:30:00Z",
  "scope": "beads:read beads:write",
  "subject": "user@example.com"
}
```

| Field | Required | Rule |
|---|---|---|
| `access_token` | yes | Non-empty, no whitespace or control characters. Sent as `Authorization: Bearer <access_token>`. |
| `token_type` | no | Defaults to `Bearer`. Compared case-insensitively (RFC 6749 §5.1). Any other value is refused. `DPoP` is reserved; bd does not sign resource requests. |
| `expirationTimestamp` | no | RFC 3339 with a time zone. A value that does not parse is an error; bd never silently substitutes a default. Helpers SHOULD send this rather than `expires_in`, because an absolute time is immune to process start-up latency. |
| `expires_in` | no | Seconds from now, a positive JSON integer (not a string). Read only when `expirationTimestamp` is absent. |
| `scope` | no | The token's space-separated scopes. Informational. |
| `subject` | no | Who the token is for, for display by `bd auth status`. bd never makes a decision on it. |

**Every v1 `Credential` is also a valid `BEADS_HTTP_TOKEN_COMMAND` output.**
The legacy parser reads `access_token` and `expirationTimestamp` (or
`expires_in`) and ignores the other fields, so a v1 helper keeps working when
an older bd runs it through the command rung. (The command rung sets no
`BEADS_CREDENTIAL_REQUEST`; a helper that wants to support that use reads its
configuration from its own flags or files when the variable is absent.) The
fixture test pins this promise.

### `Status` (from `login` and `logout`, exit 0)

```json
{"apiVersion": "beads.credential/v1", "kind": "Status",
 "subject": "user@example.com", "expirationTimestamp": "2026-12-18T05:00:00Z"}
```

Both fields are optional. `expirationTimestamp` is when the helper's session
(not an access token) ends. A `Status` never carries a token.

### Errors

A helper that fails exits non-zero. It MAY print a `CredentialError` on
stdout; without one, bd reports the exit status and the captured stderr.

```json
{"apiVersion": "beads.credential/v1", "kind": "CredentialError",
 "error": "interaction_required", "error_description": "session expired"}
```

| `error` | Meaning | What bd does |
|---|---|---|
| `interaction_required` | The helper needs the user (no session, session expired). | "not logged in to `<origin>`: run `bd auth login <origin>`". |
| `access_denied` | The helper will not issue a token for this resource. | Shows `error_description`. |
| `invalid_request` | The request was malformed or `config` is wrong. | Shows `error_description`. |
| `temporarily_unavailable` | The helper's backend is down. | Shows `error_description`. Never retried automatically. |
| `unsupported_version` | The helper does not speak the requested `apiVersion`. MUST carry `supported`, a list of versions. | See [Versioning](#versioning). |
| `unsupported_action` | The helper does not implement this action. | "helper `<name>` does not support `<action>`". |

`error_description` is optional. bd shows it on one line, at most 256
characters, with control characters removed. `supported` appears only with
`unsupported_version`. Any other `error` value is a protocol error.

bd never prints a helper's stdout verbatim, in any case.

### What bd refuses

On the `method = helper` path, bd refuses, with an error naming the helper and
the origin but never a value:

- a response that is not one JSON object, or is followed by more output;
- a missing `apiVersion` or `kind`, or an `apiVersion` other than the one asked;
- a `kind` that does not fit the action (a `Credential` from `login`, a
  `Status` from `get`);
- a `Credential` without `access_token`, or with a `token_type` other than
  Bearer, or an `expirationTimestamp` that does not parse, or a non-positive
  `expires_in`;
- a `CredentialError` with an unknown `error`, or on exit 0.

The legacy command rung (`BEADS_HTTP_TOKEN_COMMAND`) is not this protocol and
keeps its looser rules: a bare token, or JSON without `apiVersion`.

## Versioning

- bd sends the highest version it speaks.
- A helper that cannot speak it answers `unsupported_version` with
  `"supported": [...]`. That one error may carry any version the helper
  speaks as its own `apiVersion`; bd reads only `error` and `supported` from
  it. bd then retries once with the newest version both sides speak, or fails
  naming both lists.
- Within v1, new optional request and response fields are additive. A helper
  MUST ignore request fields it does not know, and bd ignores response fields
  it does not know. A change that removes a field, changes a meaning or adds a
  required field is `beads.credential/v2`.

## Caching and refresh

- bd caches a helper's token in process, per (helper executable, origin,
  digest of `config`), single-flight, until its expiry minus 10 s. Without an
  expiry it uses 60 s, as the command rung does.
- bd never writes a helper's token to disk. The helper owns persistence,
  refresh tokens and their rotation.
- When the server answers 401, bd runs `get` once more with `refresh: true`
  and the parsed challenge, then retries the request once if the token
  changed. A second 401 is final. A 403 never refreshes.
- A program that runs many short bd processes calls the helper about once per
  process. A helper with a slow backend SHOULD keep its own cache, keyed by
  its own notion of identity, and bypass it when `refresh` is true.

## Host scoping

- A section binds a helper to one exact `host:port`, normalised as for the
  credentials file (lowercase, IDNA, default ports spelled out).
- A token from a helper is attached only to requests to that origin. bd
  refuses every HTTP redirect, so a token never follows one to another host.
- bd never sends a credential over plain `http://` to a non-loopback host,
  whatever its source.

## Security requirements for helpers

A helper:

- MUST NOT write a token, secret, refresh token or password to stderr, or to
  stdout outside `access_token`;
- MUST NOT expect a secret on argv or in `config`, and MUST NOT ask users to
  put one in the credentials file;
- MUST take configuration only from `config`, never from other `BEADS_*` or
  `BD_*` variables;
- MUST treat `challenge` as untrusted input;
- MUST NOT prompt during `get` or `logout`;
- SHOULD refuse a `resource` it does not serve;
- SHOULD store anything persistent with owner-only permissions, under a path
  the user configured (`helper.state`) rather than one derived from `HOME`, so
  it still works under service managers that run bd with a different home
  directory.

## Conformance fixtures

`internal/creds/testdata/credhelper/valid/` holds one example of each request
action and each response kind. `invalid/` holds envelopes bd must refuse, each
listed in the test with the reason. The test:

- decodes every valid fixture strictly into Go types that mirror this page
  (unknown fields are a failure there, to catch typos in the fixtures; bd
  itself ignores them) and applies the rules above;
- requires every invalid fixture to be refused for its listed reason;
- parses every valid `Credential` with the legacy command-rung parser and
  checks it yields the same token and expiry.

A third-party helper can run its own output through the same rules by copying
the fixtures.
