# OAuth `client_credentials` in bd

Status: proposed for bd 1.5. Nothing on this page is implemented yet. It is
the spec the token-endpoint client, the `client_credentials` method and its
disk cache are built and reviewed against; a change to any of them that
departs from this page updates the page in the same PR.

bd will act as an OAuth 2.0 client using the client credentials grant
(RFC 6749 §4.4). A machine credential (a service account, an API key issued as
a client id and secret) is exchanged at the server's token endpoint for a
short-lived access token, and bd sends that token as a Bearer to the beads
server. Today the same thing takes a shell recipe in
`BEADS_HTTP_TOKEN_COMMAND` that runs `curl` against the token endpoint; this
method does it in process, with caching, a correct 401 retry and errors that
say what went wrong.

The words MUST, MUST NOT, SHOULD and MAY are used as in RFC 2119.

## Where it sits in the ladder

bd's HTTP credential ladder does not change order:

1. `BEADS_HTTP_TOKEN=host[:port]=token`
2. `BEADS_HTTP_TOKEN_COMMAND=host[:port]=command`
3. the user's credentials file (`BEADS_CREDENTIALS_FILE`, else
   `~/.config/beads/credentials`, `%APPDATA%\beads\credentials` on Windows),
   the `[host:port]` section of the server being called
4. nothing: no `Authorization` header

`client_credentials` lives in rung 3. A section selects it with
`method = client_credentials`; a section without `method` is today's static
`password =` bearer, byte for byte.

Rules for every credentials-file method, this one included:

- **R1: `method` selects.**
  - No `method` and a `password`: today's static bearer, unchanged.
  - A known `method`: that method runs. A `password` in the same section is
    ignored by this bd (and kept for older bd, which only reads `password`),
    and `bd auth status` warns about it. This lets one credentials file serve
    a mix of bd versions during an upgrade.
  - An unknown `method`: a hard error naming the file, the section and the
    method, unless the section also has a `password`, in which case bd uses
    the `password` and warns once.
  - When a host has two section spellings (IPv6) or a repeated header, the
    first spelling holding `method` or `password` wins; keys for one origin
    split across spellings or headers are an error.
  - Errors never echo a value.
- **R2: no probing.** bd never calls a token endpoint because a rung above was
  empty. Only the matching section's method runs.
- **R3: interactive only through a verb.** This method never prompts. Routine
  commands never open a browser or ask for input.
- **R4: no selection from the project.** Nothing in `.beads/` (`.env`,
  `config.yaml`, `metadata.json`, `http_target.json`) can select the method, a
  token endpoint, an issuer, a secret source or a cache path. A server cannot
  select any of them either.
- **R5: the environment rungs win.** A `BEADS_HTTP_TOKEN` or
  `BEADS_HTTP_TOKEN_COMMAND` entry for the host is used first, so a CI job or a
  supervisor can still override a user's file.
- **R6: secrets go only where configured.** The client secret goes only to the
  configured token endpoint. The access token goes only to the section's
  origin. Redirects are never followed by either request.

## Configuration

```ini
[api.example.com:443]
method                     = client_credentials
token_endpoint             = https://auth.example.com/oauth2/token
client_id                  = svc-ci-7
client_secret_file         = /home/ci/.config/beads/svc-ci-7.secret
scope                      = beads:read beads:write
; audience                 = beads
; resource                 = https://api.example.com/beads/api/v0
; token_endpoint_auth_method = client_secret_basic
; token_cache              = disk
```

| Key | Required | Rule |
|---|---|---|
| `method` | yes | `client_credentials`. |
| `token_endpoint` | one of `token_endpoint` and `issuer` | An absolute `https` URL, or `http` only when the host is loopback. No userinfo, no fragment. |
| `issuer` | one of `token_endpoint` and `issuer` | Optional in the first release. bd fetches RFC 8414 metadata from `<origin>/.well-known/oauth-authorization-server<path>`, then falls back to `<issuer>/.well-known/openid-configuration`. The document's `issuer` MUST equal the configured value exactly (RFC 8414 §3.3), and its `token_endpoint` MUST be `https` (or `http` on loopback). No redirects, 64 KiB cap, cached for the process. |
| `client_id` | yes | Opaque, non-empty, no control characters. For an API key, this is the key's public identifier where the server issues one. Shown by `bd auth status`; not a secret. |
| `client_secret_file` | one of `client_secret_file` and `client_secret_env` | An absolute path. The file MUST be owned by the user bd runs as, and its mode MUST grant nothing to group or other (`mode & 0o077 == 0`). On Windows this is a warning until an ACL check exists. One trailing newline is trimmed. Empty content, or content with internal whitespace or control characters, is refused. Content starting `Authorization:` is refused with a targeted hint: that is a curl header file, and the file must hold only the bare secret. |
| `client_secret_env` | one of `client_secret_file` and `client_secret_env` | The *name* of an environment variable, matching `[A-Za-z_][A-Za-z0-9_]*`. It MUST be set and non-empty, and MUST NOT have been imported from a project `.beads/.env`. |
| `client_secret` | never | An inline secret is refused, with a pointer to the two forms above. The credentials file is not a secret store. |
| `scope` | no | Space-separated scopes, sent verbatim. Many servers require it. |
| `audience` | no | Sent as the `audience` form parameter. Not part of RFC 6749, but defined by RFC 8693 and accepted by many authorization servers for this grant. |
| `resource` | no | An absolute URI, sent as `resource` (RFC 8707). |
| `token_endpoint_auth_method` | no | `client_secret_basic` (default) or `client_secret_post`. `private_key_jwt` (RFC 7523) and `tls_client_auth` (RFC 8705) are reserved names and are refused with "not supported by this bd". |
| `token_cache` | no | `disk` (default) or `process`. See [Caching](#caching). |
| `dpop` | no | Reserved. The first release accepts only `never`. A later release may add `required`, for token endpoints that require RFC 9449 proofs. There is no `auto`: support advertised in metadata is never treated as a requirement. |

Validation errors name the file, the section and the key, never a value.

## The token request

### `client_secret_basic` (default)

```
POST /oauth2/token HTTP/1.1
Host: auth.example.com
Authorization: Basic <base64( form-urlencode(client_id) ":" form-urlencode(secret) )>
Content-Type: application/x-www-form-urlencoded
Accept: application/json

grant_type=client_credentials&scope=beads%3Aread+beads%3Awrite
```

RFC 6749 §2.3.1 requires the client id and the secret to be encoded with
`application/x-www-form-urlencoded` **before** they are joined with `:` and
base64-encoded. Many clients skip that step, which works until an id or a
secret contains `:`, `%`, `+`, a space or a non-ASCII character. bd applies
it. A server that compares the raw value instead will refuse such a secret;
that is a server bug.

### `client_secret_post`

```
POST /oauth2/token HTTP/1.1
Host: auth.example.com
Content-Type: application/x-www-form-urlencoded
Accept: application/json

grant_type=client_credentials&scope=beads%3Aread+beads%3Awrite&client_id=svc-ci-7&client_secret=...
```

No `Authorization` header is sent.

### Rules for both

- The method is `POST`, the URL is the configured or discovered
  `token_endpoint` with no query string added.
- The body holds `grant_type=client_credentials` and only the parameters the
  section configures (`scope`, `audience`, `resource`), plus `client_id` and
  `client_secret` for `client_secret_post`. Nothing else is sent: some token
  endpoints answer 400 to an unknown form field.
- A 3xx response is an error naming the endpoint. It is never followed.
- Each attempt has a 30 s timeout.
- The request uses the same transport rules as the data plane:
  `BEADS_HTTP_CA_FILE` applies when it names the token endpoint's host, proxy
  settings come from the environment, and plain `http` is allowed only to a
  loopback host.

## The response

### Success (RFC 6749 §5.1)

- `access_token` is required and non-empty.
- `token_type` is required and MUST be `Bearer`, compared
  case-insensitively. `DPoP` is refused with "this token endpoint issues
  DPoP-bound tokens; this bd cannot use them". Any other type is refused.
- `expires_in`, when present, MUST be a positive integer. A JSON number is
  expected; a string of digits is tolerated for interoperability. When it is
  absent, bd assumes 60 s, never "does not expire".
- When the returned `scope` lacks scopes that were requested, bd warns once
  per process, naming the missing scopes. It still uses the token.
- Unknown fields are ignored. A `refresh_token` is ignored too: RFC 6749
  §4.4.3 says this grant should not issue one, and bd simply mints again.

### Errors (RFC 6749 §5.2)

| Condition | What bd reports |
|---|---|
| `invalid_client` | "client authentication failed at `<endpoint>` for client_id `<id>`". |
| `invalid_scope`, `unauthorized_client`, `invalid_request`, `invalid_grant`, `unsupported_grant_type` | The code, the endpoint and the client id. |
| `error_description` present | Shown on one line, at most 256 characters, control characters removed. |
| 400 or 401 | Final. Not retried. |
| 429 or 503 with `Retry-After` of 5 s or less | Retried once, after that delay (RFC 9110 §10.2.3; seconds or an HTTP-date). |
| 429 or 503 otherwise | Fails at once: "rate limited by `<endpoint>`; retry after `<n>`s". bd never spends a rate budget retrying in a loop. |
| Body that is not JSON, or over 64 KiB | The endpoint and the HTTP status only. |
| Transport error or timeout | The endpoint and the error. |

The request body, the secret and any token are never part of an error, a log
line or `String()` output.

## Caching

A token is minted at most once per lifetime per configuration, across
processes by default.

- **Cache key:** (token endpoint, client_id, HMAC-SHA256 of the secret, scope,
  audience, resource). The secret itself is never part of a key or an entry.
  Rotating the secret changes the key, so the old token is never used with the
  new secret.
- **Reuse window:** a token is reused until its expiry minus
  `max(10 s, 10% of its lifetime)`, with that margin capped at 60 s. A 90 s
  token is reused for about 80 s; a one-hour token for 59 minutes.
- **In process:** one cache per process, single-flight, so concurrent requests
  that find no valid token share one mint. A request that starts inside the
  margin mints first. There are no background goroutines and no timers.
- **On disk (`token_cache = disk`, the default):**
  - Location: `<private dir>/auth/cc/<sha256 of the cache key>.json`. The
    private dir is the directory of the credentials file in use, so it follows
    an absolute `BEADS_CREDENTIALS_FILE`, and works for processes run by a
    service manager with a different `HOME`.
  - The `auth/` directory and its children are `0700`; entries are `0600`.
    Writes are atomic (temporary file and rename) under an advisory lock.
  - An entry holds `access_token`, `expires_at`, `token_endpoint`,
    `client_id`, `scope`, `audience`, `resource` and `secret_hmac`. bd uses an
    entry only if every field matches the current configuration; otherwise it
    is a miss.
  - Why on by default: many short bd processes against one machine credential
    would otherwise each mint a token, and token endpoints commonly budget
    mints per client. The cached artifact is a short-lived access token,
    stored beside a long-lived secret that is already on disk.
  - `token_cache = process` keeps tokens in memory only.
- **Never cached:** the client secret, in any form other than its HMAC.

## The 401 retry

- When the beads server answers 401, the wire layer hands the provider the
  exact `Authorization` value it refused. The method drops that token from the
  memory and disk caches **only if the cached token is still the refused one**
  (compare and invalidate), mints again, and the request is retried once if the
  token changed. A second 401 is final.
- Comparing against the refused value, not against "the current token", makes
  a burst of concurrent 401s for one token mint once: the first refresh
  replaces the cached token, and every later compare is a no-op.
- A 403 never refreshes. It means the token is valid and not allowed.
- The token endpoint's own 400 or 401 is final; bd does not loop between the
  two servers.

## Host scoping

- The access token is attached only to requests to the section's origin,
  matched as the credentials file already matches (IDNA, lowercase, default
  ports).
- The client secret is sent only to the token endpoint, which may be on
  another host, as is normal for OAuth.
- The token endpoint comes only from the user's credentials file, or from the
  metadata of the issuer configured there. A beads server, a `WWW-Authenticate`
  challenge or a project file can never supply or change it.
- bd refuses every redirect on both requests, so neither credential follows one
  to another host.
- bd never sends a credential over plain `http://` to a non-loopback host.

## `bd auth` verbs for this method

| Verb | Behaviour |
|---|---|
| `bd auth status [<url>] [--check] [--json]` | Shows that the section uses `client_credentials`, the token endpoint (and issuer, if configured), the client id, the secret source (the file path or the variable name, never the value), the cache mode, and the expiry of a cached token if there is one. Warns about an ignored `password`. `--check` mints if needed and makes one authenticated request, then reports accepted or refused with the server's parsed challenge. Never prints a token or a secret. |
| `bd auth token [<url>] [--json]` | Prints a valid access token for the origin on stdout, minting if needed, and the resolved origin on stderr. Without `<url>` it uses the workspace's server, which a project file can influence, so that form works only when stdout is a terminal. |
| `bd auth login [<url>]` | Non-interactive. Mints once to prove the configuration works and prints the expiry. With no matching section, prints a section to add. |
| `bd auth logout [<url>]` | Deletes this section's disk-cache entries and drops the in-process token. It does not touch the secret, and does not call the token endpoint (there is nothing to revoke for this grant). |

bd never takes a client secret on its command line and never writes one into
the credentials file.

## Out of scope

- Refresh tokens for this grant. bd mints a new access token instead.
- `private_key_jwt` and `tls_client_auth` client authentication. The names are
  reserved.
- DPoP proofs at the token endpoint (`dpop = required`) and DPoP-bound access
  tokens at the beads server.
- Reading secrets from an OS keychain.
