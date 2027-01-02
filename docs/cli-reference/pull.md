---
title: "bd pull"
description: "Experimental: stream a channel's events from the connected BDP service (bd bdp pull)"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc pull`.

Experimental: read a channel of the BDP service this workspace is connected
to (bd connect &lt;url&gt; --protocol bdp) as a live stream, with BDP pull on
&lt;channel&gt;/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as it arrives, until the stream
ends or you interrupt bd.

  --after &lt;cursor&gt;  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Output (--output-mode): text (the default: one line per event, its
ordinal, time, kind and subject), raw (each event as one line of compact
JSON, as sent; --json is raw) or json (each event pretty). The
bdp.output-mode setting changes the default (see bd bdp --help).

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes

```
bd pull [channel] [flags]
```

**Flags:**

```
      --after string         resume after this cursor (exclusive)
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```
