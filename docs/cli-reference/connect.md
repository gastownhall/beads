---
title: "bd connect"
description: "Connect this directory to a named remote or a service URL"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc connect`.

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
