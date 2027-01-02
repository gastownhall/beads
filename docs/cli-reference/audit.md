---
title: "bd audit"
description: "Record and label agent interactions (append-only JSONL)"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc audit`.

Record explicit agent/tool interaction audit entries in .beads/interactions.jsonl.

This optional JSONL sidecar is disabled by default. Enable it with:

  bd config set audit.enabled true

Issue history is always recorded in the database and is visible with
bd history &lt;id&gt; --events. The JSONL sidecar is for explicit interaction capture:
- auditing ("why did the agent do that?")
- dataset generation (SFT/RL fine-tuning)

Entries are append-only. Labeling creates a new "label" entry that references a parent entry.

While enabled, some commands also append entries on their own:
- "field_change" (extra: field, old_value, new_value, optional reason): the
  status, assignee and priority changes bd update makes, including the status
  and assignee a --claim sets, and status changes from bd close and a few
  other lifecycle commands. The old value comes from a read taken just before
  the write, not from the write itself, so it is advisory under concurrency:
  it is not the mutation's transactional pre-image.
- "claimed" (extra: status, assignee): bd ready --claim and
  bd close --claim-next. Those claims return no prior state, so the entry
  records only the claimed issue's status and assignee after the claim. It
  says a claim was returned, not that this command changed the row: through
  an older bd serve, a claim of an issue the actor already holds is returned
  the same way.

Consumers should skip kinds they do not know, but a consumer that reads only
field_change will not see these claims until it handles claimed. These
entries are best-effort: a failed sidecar write never fails the command, and
many writes (bd create, bd comment, labels, dependencies and others) append
nothing, so the sidecar is not a replayable history. To replay every
committed mutation in order, enable the transactional events journal
(bd config set events-journal true) and read it with bd events tail;
bd events --help covers its retention and per-replica scope.

```
bd audit [command]
```

## bd audit label

Append a label entry referencing an existing interaction

```
bd audit label <entry-id> [flags]
```

**Flags:**

```
      --label string    Label value (e.g. "good" or "bad")
      --reason string   Reason for label
```

## bd audit record

Append an audit interaction entry

```
bd audit record [flags]
```

**Flags:**

```
      --error string       Error string (llm_call/tool_call)
      --exit-code int      Exit code (tool_call) (default -1)
      --issue-id string    Related issue id (bd-...)
      --kind string        Entry kind (e.g. llm_call, tool_call, label)
      --model string       Model name (llm_call)
      --prompt string      Prompt text (llm_call)
      --response string    Response text (llm_call)
      --stdin              Read a JSON object from stdin (must match audit.Entry schema)
      --tool-name string   Tool name (tool_call)
```
