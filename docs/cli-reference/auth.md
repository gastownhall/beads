---
title: "bd auth"
description: "Inspect and manage the credential bd sends to an HTTP server"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc auth`.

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

## bd auth login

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
bd auth login [<url>] [flags]
```

## bd auth logout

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
bd auth logout [<url>] [flags]
```

## bd auth status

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

## bd auth token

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
  curl -H "Authorization: Bearer &#36;(bd auth token https://bd.example.com)" ...
  bd auth token --force                       # look at it, on a terminal

```
bd auth token [<url>] [flags]
```

**Flags:**

```
      --force   print the token even when stdout is a terminal
```
