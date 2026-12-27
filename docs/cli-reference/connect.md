---
title: "bd connect"
description: "Attach this workspace to a remote bd serve over HTTP"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc connect`.

Attach this workspace to a remote bd serve over HTTP.

bd connect verifies the server first (a handshake: api_version, wire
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

Examples:
  bd connect http://127.0.0.1:8080                         # loopback, no TLS needed
  bd connect https://bd.example.com --expect-project-id p1 # pin workspace identity
  bd connect https://bd.example.com --ca-file ~/bd-ca.pem  # trust only this CA
  bd connect --clear                                       # forget the server, restoring the previous backend


```
bd connect [url] [flags]
```

**Flags:**

```
      --allow-plaintext            allow this connect's handshake over plain http to a non-loopback host; not recorded — later commands need BEADS_HTTP_ALLOW_INSECURE
      --ca-file string             trust ONLY this PEM file for this server (resolved and recorded as an absolute path)
      --clear                      remove this workspace's http activation sidecar and restore its previous backend selection in metadata.json
      --expect-project-id string   pin the workspace identity the server must present at every handshake
      --force                      allow switching a workspace that already selects a different backend
```
