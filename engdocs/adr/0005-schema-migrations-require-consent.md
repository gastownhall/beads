# ADR 0005 — schema migrations require consent

## Status

Accepted — 2026-10-08, landed with
[#5764](https://github.com/gastownhall/beads/pull/5764) (merge commit
`70f9e2f8a32`). The PR followed Chris's 2026-08-14 direction for the Beads
1.2 remediation. It first shipped in v1.4.0-rc.1 (2026-11-12), and the first
stable release to carry it is v1.4.0 (2026-12-10). No 1.3.x release has it:
v1.3.4 (2026-11-04) was cut from a line that does not contain the commit.

Recorded on 2026-12-27, ahead of bd 1.5, whose migration 0075 is the first
upgrade of a 1.4.x database that goes through this gate.

## Context

bd 1.2.0 and 1.2.1 applied pending schema migrations the first time a new
binary opened an existing database, on any command, reads included. Users who
upgraded through a package manager had their databases migrated in place with
no prompt. Older binaries then refused the migrated database, because the
schema-skew guard (below) refuses a database ahead of the binary. The PR
reproduced this by creating a database with v1.1.2, running a newer `bd list`
against it, and watching it move from v53 to v65, after which v1.1.2 refused it.

The remote-migrate gate
([#4259](https://github.com/gastownhall/beads/issues/4259), made state-aware
by [#4516](https://github.com/gastownhall/beads/issues/4516)) already refused
a silent migration of a remote-backed database. Typical Homebrew and npm
installs have no Dolt remote, so it did not cover them.

Chris's direction was a roll-forward release whose default never touches an
existing database, with breaking schema changes behind an explicit opt-in.

## Decision

**bd never applies a pending schema migration to an existing database without
the operator's explicit consent.**

`MigrateUp` runs the consent check first, before any write, `dolt_ignore`
seeding included (`internal/storage/schema/schema.go`, `MigrateUp`;
`internal/storage/schema/migrate_consent.go`, `checkMigrateConsent`). An
unconsented database stays byte-identical, and the bd release that created it
can keep using it.

### What needs consent

An existing database (main-sequence cursor above 0) with at least one pending
main-sequence migration. The gate does not look at what a migration does: a
marker migration that changes no schema, such as 0075, needs consent like one
that runs DDL.

Exempt:

- **Fresh databases.** A database at version 0 is created at the latest
  schema; creating it is consent for its schema.
- **Fresh clones.** A workspace that `bd init --remote` or `bd bootstrap` just
  cloned into existence records the consent explicitly
  (`schema.SetLocalMigrateConsent(true)` in `cmd/bd/init.go` and
  `cmd/bd/bootstrap.go`). The remote-migrate gate still applies to them.
- **Databases already at the binary's latest version.** They need no
  consent.
- **The clone-local (ignored) series on its own.** It only maintains clone-local
  tables. While the main series is pending and unconsented,
  `MigrateUp` refuses before any write, ignored steps included.

One continuation commits tracked tables without fresh consent: the
`is_blocked` repair owed by main 0075 and performed by ignored 0032
([#7037](https://github.com/gastownhall/beads/issues/7037)). Once 0075 is
applied under consent and its owed-repair key is committed at HEAD, an
ordinary open finishes the repair. It completes an upgrade someone already
consented to and changes no schema. The key never waives consent for a later
migration.

### Consent surfaces

Consent is any of:

- `bd migrate schema`, the verb that names the migration. The root command
  records it before the store opens.
- `--force` on `bd migrate` or `bd migrate schema`. This is also the
  remote-migrate gate's designated-migrator override.
- `BD_ALLOW_MIGRATE=1`, the scripted and CI form. `BD_ALLOW_REMOTE_MIGRATE=1`
  is accepted as an alias, for continuity with the remote gate's variable.

Bare `bd migrate` is not consent. It reconciles version, repo-id and clone-id
metadata and applies no migration itself, and its `--update-repo-id` mode is
repo-fingerprint surgery. Treating the whole `bd migrate` tree as consent
would let a repo-ID update promote the schema as a side effect
(`cmd/bd/main.go`, `isSchemaMigrateVerb`).

The verb and `--force` consents are process-local, so they do not leak into
child processes such as git hooks.

### The refusal

The refusal is a typed `MigrateConsentError`. Its terminal message names the
versions, says bd no longer upgrades a database automatically, gives
`bd migrate schema` as the one-way upgrade, says to keep using the bd release
that created the database to keep its schema, and gives
`BD_ALLOW_MIGRATE=1 bd <command>` as the scripted form.

The JSON rendering (`cmd/bd/migrate_consent.go`) carries no runnable remedy
in `error` or `hint`. The hint is an operator-decision directive telling an
agent not to run the migration or set a consent variable itself. The migrate
command appears only inside `migrate_consent.options`, next to a `keep`
option, each with its precondition and risk. Whether an older bd still has to
open the database cannot be observed from the refusing process, so the
decision goes to the operator.

The working-set reconcile commands (`bd dolt commit`, `bd vc commit`) continue
past the refusal with a warning. They commit at the current schema without
migrating, and they are the documented recovery for the dirty-table guard
([#4566](https://github.com/gastownhall/beads/issues/4566)) that the refusal
precedes.

### Relation to the other migration gates

This gate sits below the store-specific gates and adds to them; it does not
replace them.

- The remote-migrate gate (#4259, #4516) still decides first-mover, adopt,
  pull-first and fork stops for a remote-backed database. Its own consent is
  `--force` or `BD_ALLOW_REMOTE_MIGRATE=1`.
- The shared-store gate
  ([#5920](https://github.com/gastownhall/beads/issues/5920), landed in
  [#6048](https://github.com/gastownhall/beads/pull/6048)) refuses a
  version-bump migration of a shared server database that has no remote
  unless the operator ran `bd migrate schema`, passed `--force` or set
  `BD_ALLOW_REMOTE_MIGRATE=1`.
- Proxied-server workspaces refuse bare `bd migrate schema` and accept
  `bd migrate schema --force`
  ([#8387](https://github.com/gastownhall/beads/pull/8387)).
- The two gates can disagree in one case
  ([#8837](https://github.com/gastownhall/beads/issues/8837)). On an embedded
  clone level with its remote, or on a write to a server-mode clone whose
  server bd started for that workspace alone, the smart gate decides the
  migration is a safe first-mover and prints that it is auto-applying it, and
  then this gate refuses it for lack of consent. Nothing is applied; the first
  line is wrong.

### Downgrade side: the schema-skew guard

The schema-skew guard (commit `7da4f7817d1`, 2026-05-24) is the counterpart
in the other direction. A binary refuses a database whose schema version is
ahead of the one it knows, with
`schema version mismatch: database is at vN, binary knows up to vM (K migration(s) ahead)`
(`internal/storage/schema/schema.go`, `SchemaSkewError`). The override is
`BD_IGNORE_SCHEMA_SKEW=1`, or `--ignore-schema-skew`, which sets it.

Together the two make a migration a deliberate, one-way step. A new binary
does not migrate a database on its own, and an old binary does not open a
database that moved past it unless the operator overrides the guard. The one
forward move a new binary makes unasked is the remote-migrate gate's lossless
fast-forward of a clone to a remote database that another clone already
migrated; that never runs on a shared store.

## Consequences

- **Upgrading the binary does not migrate the database.** Until the operator
  consents, the new binary refuses the old database. In embedded mode that
  includes read commands, so an upgrade with a pending migration is not
  finished until someone runs the consent command. (A clone can still move
  forward by the lossless fast-forward described above, to a database another
  clone migrated with consent.)
- **Every bd that shares a store moves together.** Once one operator consents,
  every older bd that opens the store refuses it through the skew guard. All
  machines, clones, long-running `bd serve` processes and orchestrators that
  embed or spawn bd have to be upgraded together, or bridged with the skew
  override where the migration makes that safe.
- **Orchestrators surface the consent command.** An orchestrator that runs bd
  for its users, such as Gas City, has to show the operator the consent
  command for each store it manages and leave the decision to them. Granting
  consent on the operator's behalf, for example by exporting
  `BD_ALLOW_MIGRATE=1` into the bd it spawns, bypasses the decision this ADR
  gives to the operator.
- **Release notes carry the consent step.** Every release that adds a
  main-sequence migration needs upgrade text that names `bd migrate schema`,
  including releases whose migration changes no schema.
- **The upgrade harnesses model the contract.** `scripts/upgrade-smoke-test.sh`
  and `scripts/migration-test/historical-dolt-upgrade-test.sh` run
  `bd migrate schema` as the upgrade step and assert that an unconsented open
  refuses with the consent guidance.

## Alternatives considered

- **Keep applying migrations at open, and rely on the skew guard.** This was
  the 1.2.x behaviour. The skew guard protects the old binary from a database
  it cannot read, but by then the database has already moved, and getting
  back means restoring a backup.
- **Extend only the remote-migrate gate.** It covers remote-backed databases,
  and most package-manager installs have no remote.

## References

- PR: [gastownhall/beads#5764](https://github.com/gastownhall/beads/pull/5764),
  merged 2026-10-08 as `70f9e2f8a32`.
- Gate: `internal/storage/schema/migrate_consent.go`; called from `MigrateUp`
  in `internal/storage/schema/schema.go`.
- Consent wiring: `cmd/bd/main.go` (`isSchemaMigrateVerb`,
  `isMigrateConsentCommand`, `isForcedMigrate`).
- JSON refusal: `cmd/bd/migrate_consent.go`.
- Other gates: `internal/storage/schema/remote_migrate_gate.go`,
  `internal/storage/schema/smart_remote_migrate_gate.go`; proxied refusal in
  `cmd/bd/capability_registry.go`.
- Skew guard: `internal/storage/schema/schema.go` (`SchemaSkewError`,
  `checkSchemaSkew`).
- Tests: `internal/storage/schema/migrate_consent_test.go`,
  `internal/storage/schema/schema_skew_test.go`,
  `internal/storage/schema/shared_store_migrate_gate_test.go`.
- User guide: [Upgrading](../../docs/getting-started/upgrading.md).
