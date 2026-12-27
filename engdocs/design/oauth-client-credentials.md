# OAuth `client_credentials` in bd

Status: bd 1.5 implements `method = client_credentials` (#8851) and its
shared disk cache (#8861); issuer discovery comes later. This page is the
spec the token-endpoint client, the `client_credentials` method and its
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
# Machine credential for api.example.com.
[api.example.com:443]
method             = client_credentials
token_endpoint     = https://auth.example.com/oauth2/token
client_id          = svc-ci-7
client_secret_file = /home/ci/.config/beads/svc-ci-7.secret
scope              = beads:read beads:write
# Optional:
# audience                   = beads
# resource                   = https://api.example.com/beads/api/v0
# token_endpoint_auth_method = client_secret_basic
# token_cache                = disk
```

The credentials file treats `#` as the start of a comment anywhere on a line,
so no value can contain `#`. There is no quoting or escaping.

**A section with a `method` rejects unknown keys.** Every key must be one this
method defines, or `password` (tolerated for older bd, see the table); anything
else (`scopes =`, a misspelt `client_secret_file`) is
a hard error naming the file, the section and the key. A section without
`method` keeps today's behaviour, where only `password` is read and other keys
are ignored. Validation errors never echo a value. Key names are
case-sensitive and must be lower case; a key with an upper-case letter is
refused, and so is a key set twice.

| Key | Required | Rule |
|---|---|---|
| `method` | yes | `client_credentials`. |
| `password` | no | Ignored; read by older bd; `bd auth status` warns. Tolerated so one credentials file can serve a mix of bd versions (R1). |
| `token_endpoint` | exactly one of `token_endpoint` and `issuer` | An absolute `https` URL, or `http` only when the host is loopback. No userinfo, no fragment. A query in the configured URL is kept verbatim; bd adds none. |
| `issuer` | exactly one of `token_endpoint` and `issuer` | Not supported by bd 1.5, which refuses it with "issuer discovery is not supported by this bd; set token_endpoint instead". When discovery ships: an absolute `https` URL with no userinfo, query or fragment; `http` only when the issuer's own host is loopback. See [Issuer discovery](#issuer-discovery). |
| `client_id` | yes | Opaque, non-empty, no control characters. For an API key, this is the key's public identifier where the server issues one. Shown by `bd auth status`; not a secret. |
| `client_secret_file` | exactly one of `client_secret_file` and `client_secret_env` | An absolute path. See [The client secret](#the-client-secret). |
| `client_secret_env` | exactly one of `client_secret_file` and `client_secret_env` | The *name* of an environment variable. See [The client secret](#the-client-secret). |
| `client_secret` | never | An inline secret is refused, with a pointer to the two forms above. The credentials file holds configuration, not secrets. |
| `scope` | no | Space-separated scopes, sent verbatim. Many servers require it. |
| `audience` | no | Sent as the `audience` form parameter. Not part of RFC 6749, but defined by RFC 8693 and accepted by many authorization servers for this grant. |
| `resource` | no | An absolute URI with no fragment, sent as `resource` (RFC 8707). |
| `token_endpoint_auth_method` | no | `client_secret_basic` (default) or `client_secret_post`. `private_key_jwt` (RFC 7523) and `tls_client_auth` (RFC 8705) are reserved names and are refused with "not supported by this bd". |
| `token_cache` | no | `disk` (default) or `process`. See [Caching](#caching). |
| `dpop` | no | Reserved. The first release accepts only `never`. A later release may add `required`, for token endpoints that require RFC 9449 proofs. There is no `auto`: support advertised in metadata is never treated as a requirement. |

### The client secret

**From a file (`client_secret_file`).**
- The path MUST be absolute.
- bd opens the file and then checks the opened file (`fstat` on the
  descriptor), so the file checked is the file read. It MUST be a regular file
  owned by the user bd runs as, and its mode MUST grant nothing to group or
  other (`mode & 0o077 == 0`). Otherwise bd refuses it. Windows has no such
  mode bits and bd has no ACL check yet: a file inside the user's profile
  (`%USERPROFILE%`), whose ACL keeps it private, is read without a warning,
  and one outside it draws one warning per process.
- One trailing line ending (`LF` or `CRLF`) is removed.
- The content rules below apply.

**From the environment (`client_secret_env`).**
- The value is a variable *name* matching `[A-Za-z_][A-Za-z0-9_]*`.
- The name MUST be one a project `.beads/.env` can never set. bd refuses, at
  configuration time, a name that the `.env` filter would admit (for example
  any `BEADS_*` or `BD_*` name that does not end in `_SECRET`,
  `DOLT_REMOTE_PASSWORD`, or `BD_LINEAR_OAUTH_CLIENT_SECRET`, an existing
  `_SECRET` key the filter keeps admitting). A name outside `BEADS_*`/`BD_*`,
  like `CI_BEADS_CLIENT_SECRET`, qualifies. `BEADS_CLIENT_SECRET` qualifies
  only once bd refuses `BEADS_*`/`BD_*` names ending in `_SECRET` in
  `.beads/.env`, which ships before or with this method; until then the
  `.env` filter would admit it, so bd refuses it as a `client_secret_env`
  name.
- The variable MUST be set and non-empty, and MUST NOT have been imported from
  a project `.beads/.env` (a second, provenance check).
- One trailing line ending is removed, and the content rules below apply.

**Content rules (both sources).** Empty content, or content with internal
whitespace or control characters, is refused, and so is content that starts
with a UTF-8 byte-order mark. Content starting `Authorization:` is refused
with a targeted hint: that is a curl header file, and the source must hold
only the bare secret.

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
`application/x-www-form-urlencoded` (RFC 6749 Appendix B) **before** they are
joined with `:` and base64-encoded. Many clients skip that step, which works
until an id or a secret contains `:`, `%`, `+`, a space or a non-ASCII
character. bd applies it. Appendix B's own example is the test vector: the
six characters space, `%`, `&`, `+`, `£`, `€` encode to
`+%25%26%2B%C2%A3%E2%82%AC`. A server that compares the raw value instead will
refuse such a secret; that is a server bug.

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

- The method is `POST` to the configured or discovered `token_endpoint`,
  including any query it was configured with; bd adds no query parameters.
- The body holds `grant_type=client_credentials` and only the parameters the
  section configures (`scope`, `audience`, `resource`), plus `client_id` and
  `client_secret` for `client_secret_post`. Nothing else is sent: some token
  endpoints answer 400 to an unknown form field.
- A 3xx response is an error naming the endpoint. It is never followed.
- Each attempt has a 30 s timeout.
- The request uses the same transport rules as the data plane:
  `BEADS_HTTP_CA_FILE` applies when it names the token endpoint's host, and
  proxy settings come from the environment. Plain `http` is allowed only to a
  loopback host; the data plane's plaintext opt-in does not apply to token
  endpoints.

### Issuer discovery

With `issuer =` instead of `token_endpoint =`:

- bd fetches RFC 8414 metadata from
  `<issuer origin>/.well-known/oauth-authorization-server<issuer path>`, then
  falls back to `<issuer>/.well-known/openid-configuration`.
- Every fetch is `https`. Plain `http` is allowed only when the configured
  issuer itself is loopback; a non-loopback issuer can never lead bd to a
  loopback or plain-http URL.
- The document's `issuer` MUST equal the configured value exactly
  (RFC 8414 §3.3).
- Its `token_endpoint` MUST be `https` (or `http` only when the issuer is
  loopback), with no userinfo or fragment.
- No redirects, a 64 KiB cap, cached for the life of the process.

## The response

### Success (RFC 6749 §5.1)

- `access_token` is required and non-empty.
- `token_type` is required and MUST be `Bearer`, compared
  case-insensitively. `DPoP` is refused with "this token endpoint issues
  DPoP-bound tokens; this bd cannot use them". Any other type is refused.
- `expires_in`, when present, MUST be an integer from 1 to 31536000 (one
  year). A JSON number is expected; a string of digits is tolerated for
  interoperability. A value outside that range is refused; both the
  token-endpoint client and the method enforce the range 1 to 31536000. When
  it is absent, bd assumes 60 s, never "does not expire".
- `scope`: when absent, the granted scope is the requested one (RFC 6749
  §5.1). When present and lacking scopes that were requested, bd warns once
  per process, naming the missing scopes. It still uses the token.
- Unknown fields are ignored. A `refresh_token` is ignored too: RFC 6749
  §4.4.3 says this grant should not issue one, and bd simply mints again.

### Errors (RFC 6749 §5.2)

| Condition | What bd reports |
|---|---|
| `invalid_client` | "client authentication failed at `<endpoint>` for client_id `<id>`". |
| `invalid_scope`, `unauthorized_client`, `invalid_request`, `invalid_grant`, `unsupported_grant_type` | The code, the endpoint and the client id. |
| `error_description` present | Shown on one line, at most 256 characters, control and Unicode format characters removed. |
| 400, 401 or 403 | Final. Not retried. |
| 429, or 503, with `Retry-After` of 5 s or less | Retried once, after that delay (RFC 9110 §10.2.3; seconds or an HTTP-date). |
| 429 or 503 otherwise | Fails at once: "rate limited by `<endpoint>`", with "; retry after `<n>`s" when the response carried a `Retry-After`. bd never spends a rate budget retrying in a loop. |
| Any other 5xx | Final, with the endpoint and the status. |
| Transport error or timeout | Final, with the endpoint and the error. |
| Body that is not JSON, or over 64 KiB | The endpoint and the HTTP status only. |

A final failure also answers for the configuration's next mint in the same
process: for 5 s, or for the response's longer `Retry-After` up to 5 minutes.
A long-lived process re-resolves a lapsed token on its next request, so
without this it would ask a failing or rate-limited endpoint once per
request. A mint the caller cancelled is not held.

The request body, the secret and any token are never part of an error, a log
line or `String()` output.

## Caching

A token is minted about once per lifetime per configuration, across
processes by default (a lock timeout or a 401 can add a mint).

### The cache key

- (issuer if configured, token endpoint, client_id, secret HMAC, scope,
  audience, resource). The secret itself is never part of a key or an entry.
- **The secret HMAC** is HMAC-SHA256 over the secret, keyed with a random
  32-byte key bd generates once per private dir and keeps in
  `<private dir>/auth/cc/hmac.key` (`0600`, same checks as the entries). bd
  publishes it whole: it writes the key to an `O_EXCL` temporary file and
  hard-links it into place (plain `O_CREAT|O_EXCL` only where hard links are
  unsupported), so `hmac.key` never exists short, and a process that loses
  the race reads the winner's key instead of writing its own. With
  `token_cache = process` the key is per process and nothing is written. Its
  purpose is **rotation detection**: a new secret gives a new key, so a token
  minted with the old secret is never reused with the new one. It is not a
  protection for a low-entropy secret: anyone who can read the cache directory
  can also read the HMAC key and test guesses offline, which is why the
  directory is owner-only and why client secrets must be high-entropy.

### The reuse window

- A token is reused until its expiry minus a margin. The margin is
  `max(10 s, 10% of the lifetime)`, capped at 60 s and at half the lifetime. A
  90 s token is reused for about 80 s, a one-hour token for 59 minutes, and a
  4 s token for 2 s, so a short-lived token never means a mint per request.
- However long a token claims to live, bd reuses it for at most 24 hours and
  then mints again.

### In process

One cache per process, single-flight, so concurrent requests that find no
valid token share one mint. A request that starts inside the margin mints
first. There are no background goroutines and no timers.

### On disk (`token_cache = disk`, the default)

- **Location:** `<private dir>/auth/cc/<sha256 of the cache key>.json`. The
  private dir is the directory of the credentials file in use, so it follows
  an absolute `BEADS_CREDENTIALS_FILE`, and works for processes run by a
  service manager with a different `HOME`. A relative
  `BEADS_CREDENTIALS_FILE` turns the disk cache off (process cache only, one
  warning). Whenever `auth/.gitignore` is missing bd writes it, containing
  `*`, so a private dir kept in a dotfiles repository never commits tokens.
- **Entry:** `access_token`, `issued_at`, `expires_in` (the lifetime as
  received, or the 60 s default), `expires_at`, `issuer`, `token_endpoint`,
  `client_id`, `scope`, `audience`, `resource` and `secret_hmac`. bd uses an
  entry only if every key field matches the current configuration; otherwise
  it is a miss.
- **Creation:** bd creates `auth/` and `auth/cc/` as `0700` and entries as
  `0600`, writing atomically (temporary file in the same directory, then
  rename). A temporary file a crash left behind is deleted once it is an
  hour old.
- **Read-side trust.** bd checks that `auth/`, `auth/cc/`, `hmac.key` and
  each entry are owned by the user bd runs as and grant nothing to group or
  other. `auth/` and `auth/cc/` are checked once per process, when the cache
  is first opened; `hmac.key` and each entry on every read. It opens each
  with `O_NOFOLLOW` and checks the opened descriptor, so a symlink or a
  swapped file is never read. If any check fails, bd warns once per process
  and uses the in-process cache only. It never fails the command, and never
  changes the mode or owner of something it does not own.
- **Windows.** These mode bits do not exist there, and bd has no ACL check
  yet. bd uses the disk cache only when the private dir is the user's
  profile directory (`%USERPROFILE%`) or inside it, whose default ACL is
  per-user. Otherwise it uses the in-process cache only, and `bd auth status`
  shows why. In place of `O_NOFOLLOW`, bd checks each path with `Lstat`
  before opening it and refuses a symbolic link, a junction or any other
  reparse point.
- **Read-only or unwritable directory.** If the credentials file sits in a
  directory where `auth/` cannot be created or written (a read-only mount, a
  file provisioned by an administrator), bd warns once per process and uses
  the in-process cache only. It never fails the command for it.
- **Mint lock.** On a miss, bd:
  1. takes an advisory lock on `auth/cc/<key>.lock`,
  2. re-reads the entry, and uses it if another process wrote a valid one
     meanwhile,
  3. otherwise mints, writes the entry,
  4. and releases the lock.

  The wait for the lock is bounded at one full mint, 65 s (two 30 s attempts
  and the 5 s `Retry-After` allowance between them), so a holder that is
  still minting normally finishes first. A holder that crashed does not hold
  anything up: the operating system releases its advisory lock when the
  process dies. On timeout, which only a hung holder causes, bd mints without
  the lock rather than stall, at the cost of one extra mint. Many short bd
  processes started together therefore mint about once, not once each.
- **Expired entries.** While writing an entry, bd also deletes entries in
  `auth/cc/` that it owns and whose expiry passed more than an hour ago. It
  deletes another key's entry only while holding that entry's own lock
  (skipping it if the lock is busy), and never deletes `.lock` files: a lock
  file removed while another process holds or waits on it would let two
  processes lock different files for the same key.
- **Why on by default:** many short bd processes against one machine
  credential would otherwise each mint a token, and token endpoints commonly
  budget mints per client. The cached artifact is a short-lived access token,
  stored beside a long-lived secret that is already on disk.
- `token_cache = process` keeps tokens in memory only.

**Never cached:** the client secret, in any form other than its HMAC.

## The 401 retry

- When the beads server answers 401, the wire layer hands the provider the
  exact `Authorization` value it refused. The method drops that token from the
  caches **only if the cached token is still the refused one** (compare and
  invalidate), mints again, and the request is retried once if the token
  changed. A second 401 is final.
- On disk the compare-and-invalidate runs under the entry's lock, then the
  mint follows the [mint lock](#on-disk-token_cache--disk-the-default)
  sequence, so concurrent processes that saw the same 401 mint once. The wait
  for that lock ends with the request: a request that gives up leaves the
  entry for the lock's holder to settle. The process marks the refused token
  stale before it waits, and never loads it from disk again, also when the
  entry could not be deleted.
- Comparing against the refused value, not against "the current token", makes
  a burst of concurrent 401s for one token mint once: the first refresh
  replaces the cached token, and every later compare is a no-op.
- A 403 never refreshes. It means the token is valid and not allowed.
- The token endpoint's own errors are final; bd does not loop between the
  two servers.

## Host scoping

- The section is looked up literally, by the host as the workspace URL
  spells it with the port spelled out (the default port filled in), as the
  credentials file has always been. The access token is then attached only
  to requests to the section's origin, compared lowercase and IDNA with
  default ports.
- The client secret is sent only to the token endpoint, which may be on
  another host, as is normal for OAuth.
- The token endpoint comes only from the user's credentials file, or from the
  metadata of the issuer configured there. A beads server, a `WWW-Authenticate`
  challenge or a project file can never supply or change it.
- bd refuses every redirect on both requests, so neither credential follows one
  to another host.
- Token-endpoint requests are `https`, or plain `http` only to a loopback
  host, with no opt-out. For the beads server itself, bd refuses to send the
  access token over plain `http://` to a non-loopback host unless the user
  has explicitly accepted that risk with `BEADS_HTTP_ALLOW_INSECURE`
  (`=<host[:port]>` for one server, or `=1`) in their own environment. A
  project `.beads/.env` cannot set it, an `allow_plaintext` in the
  workspace's `http_target.json` grants nothing, and `bd connect
  --allow-plaintext` covers only connect's own handshake.

## `bd auth` verbs for this method

| Verb | Behaviour |
|---|---|
| `bd auth status [<url>] [--check] [--json]` | Shows that the section uses `client_credentials`, the token endpoint (and issuer, if configured), the client id, the secret source (the file path or the variable name, never the value), the cache mode (and, if the disk cache was refused, why), and, as `expires`, the end of the reuse window of the freshest cached token for the section's configuration. It never reads the secret, so it matches entries on the configuration, not on the secret's HMAC. Warns about an ignored `password`. `--check` mints if needed and makes one authenticated request, then reports accepted or refused with the server's parsed challenge. Never prints a token or a secret. |
| `bd auth token [<url>] [--json]` | Prints a valid access token for the origin on stdout, minting if needed, and the resolved origin on stderr. A terminal stdout is refused unless `--force` is given (a token on screen ends up in scrollback). Without `<url>` it uses the workspace's server, which a project file can influence, so that form prints only to a terminal, and therefore only with `--force`. |
| `bd auth login [<url>]` | Non-interactive. Mints once to prove the configuration works and prints the expiry. With no matching section, prints a section to add. |
| `bd auth logout [<url>]` | Drops the in-process token and deletes every disk-cache entry for the section: every entry whose issuer, token endpoint, client id, scope, audience and resource match, whatever its secret HMAC, so entries minted with a secret that has since been rotated go too. It does not touch the secret, and does not call the token endpoint (there is nothing to revoke for this grant). |

bd never takes a client secret on its command line and never writes one into
the credentials file.

## Out of scope

- Refresh tokens for this grant. bd mints a new access token instead.
- `private_key_jwt` and `tls_client_auth` client authentication. The names are
  reserved.
- DPoP proofs at the token endpoint (`dpop = required`) and DPoP-bound access
  tokens at the beads server.
- Reading secrets from an OS keychain.
