---
title: "bd sql"
description: "Execute raw SQL against the beads database"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc sql`.

Execute a raw SQL query against the underlying database (Dolt).

Useful for debugging, maintenance, and working around bugs in higher-level commands.

Examples:
  bd sql 'SELECT COUNT(*) FROM issues'
  bd sql 'SELECT id, title FROM issues WHERE status = "open" LIMIT 5'
  bd sql 'DELETE FROM dirty_issues WHERE issue_id = "bd-abc123"'
  bd sql --csv 'SELECT id, title, status FROM issues'

The query is passed directly to the database. Reads (SELECT, WITH ... SELECT,
SHOW, EXPLAIN) return results as a table (or JSON/CSV with --json/--csv). Writes
(INSERT, UPDATE, DELETE, DDL) report the number of rows affected. Statements
that may both write and return rows, such as CALL, are committed and print any
rows they return (or "OK").

In proxied-server mode, multiple statements separated by ';' run as a single
committed batch and report "OK", and --database runs the query against a
different server database (equivalent to a session USE) without changing the
project's configured database. A --database that holds another beads project
is refused with PROJECT IDENTITY MISMATCH before any statement runs; a database
with no beads project identity (such as a non-beads database) is allowed. Set
BEADS_SKIP_IDENTITY_CHECK=1 to reach another beads project deliberately.
Team-server workspaces always check identity, and the variable does not relax
that check.

WARNING: Direct database access bypasses the storage layer. Use with caution.

```
bd sql <query> [flags]
```

**Flags:**

```
      --csv   Output results in CSV format
```
