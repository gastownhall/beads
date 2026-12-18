---
title: Sync with Notion
description: Connect an existing Notion database or create one, then preview which issues will sync.
---

Beads can import issues from Notion and publish local issues back to it.
Sync runs both ways by default. Give your Notion integration access to
the target page or database.

Set `NOTION_TOKEN` in your shell using your secret manager. Keep the token
out of tracked files. If you use `bd config set notion.token` instead,
Beads writes the token to `.beads/config.yaml` and refuses by default if
Git tracks that file. `bd dolt push` does not send the token.

## Choose one target

- For an existing database or data source, run `bd notion connect --url "<url>"`.
- To create a Beads database on a page, run `bd notion init --parent <page-id>`.

If you already know the data source ID, you can set `notion.data_source_id` directly.

## Check and preview

```bash
bd notion status
bd notion sync --dry-run
```

Check the authentication source, target and schema status before applying
changes. Use `bd notion status --json` for scripts.

Run `bd notion sync` for both directions. To limit updates to one direction,
use `bd notion sync --pull` or `bd notion sync --push`. See
[all Notion commands](/cli-reference/notion).
