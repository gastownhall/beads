---
title: "bd repo"
description: "Manage multiple repository configuration"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc repo`.

Configure and manage multiple repository support for multi-repo hydration.

Multi-repo support allows hydrating issues from multiple beads repositories
into a single database for unified cross-repo issue tracking.

Configuration is stored in .beads/config.yaml under the 'repos' section:

  repos:
    primary: "."
    additional:
      - ~/beads-planning
      - ~/work-repo

Examples:
  bd repo add ~/beads-planning       # Add planning repo
  bd repo add ../other-repo          # Add relative path repo
  bd repo list                       # Show all configured repos
  bd repo remove ~/beads-planning    # Remove by path
  bd repo sync                       # Sync from all configured repos

```
bd repo [command]
```

## bd repo add

Add a repository path to the repos.additional list in config.yaml.

The path should point to a directory containing a .beads folder.
A relative path is resolved against the current directory and stored as
an absolute path, so it names the same repository wherever bd later runs.
Absolute paths, remote URLs and ~/ paths are stored as typed; a ~/ entry
stays relative to each user's home directory.

This modifies .beads/config.yaml, which is version-controlled and
shared across all clones of this repository.

```
bd repo add <path> [flags]
```

## bd repo list

List all repositories configured in .beads/config.yaml.

Shows the primary repository (always ".") and any additional
repositories configured for hydration.

```
bd repo list [flags]
```

## bd repo remove

Remove a repository path from the repos.additional list in config.yaml.

The path is first matched against the configured entries exactly as typed.
A path that matches no entry that way removes the entry naming the same
directory: a relative path is resolved against the current directory, the
way 'bd repo add' stores it, ~ is expanded and symbolic links are followed.
An entry an older version stored as a relative path is removed only by the
spelling it was stored under.

This command also removes any previously-hydrated issues from the database
that came from the removed repository.

```
bd repo remove <path> [flags]
```

## bd repo sync

Synchronize issues from all configured additional repositories.

Reads issues.jsonl from each additional repository and imports them into
the primary database with their original prefixes and source_repo set.
Uses mtime caching to skip repos whose JSONL hasn't changed.

Also triggers Dolt push/pull if a remote is configured.

```
bd repo sync [flags]
```

**Flags:**

```
      --verbose   Show detailed sync progress
```
