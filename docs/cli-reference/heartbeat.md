---
title: "bd heartbeat"
description: "Refresh the lease on an issue you hold in_progress"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc heartbeat`.

Refresh the lease on an issue you currently hold in_progress.

A claim carries a lease that expires after a TTL. A worker keeps its claim alive
by heartbeating faster than the TTL; once it stops (because it died), the lease
goes stale and 'bd reclaim' reverts the issue to ready so another worker can pick
it up. Heartbeat pushes lease_expires_at forward and stamps heartbeat_at = now.

Only the current owner may heartbeat. If the lease has already been reclaimed or
the issue closed, heartbeat fails so the worker learns to stop.

Leases live in an ephemeral, node-local table: a heartbeat that refreshes your
lease writes no Dolt commit and no history, so any cadence comfortably below
the TTL is fine. Only a re-arm (the first heartbeat of a claim that has no
lease, such as one set by a plain update) is recorded as a change to the issue
and committed, once. Leases are only enforceable on the node that granted them;
cross-machine claim visibility rides the issue's status and assignee, which do
commit.

A heartbeat sets the expiry to now plus the lease length it is given: --ttl, or
the default without it. The length is per call, so a worker that claimed with
--ttl 2h passes --ttl 2h on every heartbeat; a heartbeat without it cuts the
lease back to the default.

Examples:
  bd heartbeat bd-123
  bd hb bd-123
  bd heartbeat --ttl 2h bd-123

```
bd heartbeat <id> [flags]
```

**Aliases:** hb

**Flags:**

```
      --ttl duration   The refreshed lease expires this long from now (a Go duration such as 30m or 2h) instead of after the default lease length. The length is per call: a heartbeat without --ttl resets the expiry to now plus the default length, even on a claim armed with a longer --ttl, so pass it on every heartbeat. Refused on a remote bd serve backend
```
