package fix

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/issueops"
)

// getDatabasePath returns the actual database directory path, respecting dolt_data_dir.
// When dolt_data_dir is configured (e.g. ext4 redirect for WSL), the database lives
// outside .beads/dolt/ — this function resolves the correct location.
//
// It reads the metadata with configfile.Load, which migrates a legacy
// config.json into metadata.json, so pass only the workspace doctor runs in,
// which command admission has checked. Read a .beads that admission never saw,
// such as a nested one the Classic Artifacts walk reaches, with
// configfile.LoadForDiscovery instead.
func getDatabasePath(beadsDir string) string {
	cfg, err := configfile.Load(beadsDir)
	if err != nil || cfg == nil {
		return filepath.Join(beadsDir, "dolt") // fallback to default
	}
	return cfg.DatabasePath(beadsDir)
}

// OrphanedDependencies removes dependencies pointing to non-existent issues.
// If verbose is true, prints each removed dependency; otherwise shows only summary.
func OrphanedDependencies(path string, verbose bool) error {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return err
	}

	db, cfg, err := openDoltDB(beadsDir)
	if err != nil {
		return skipFix(err)
	}
	defer db.Close()

	if skip, err := guardFixTarget("Orphaned dependencies fix", db, beadsDir, cfg); skip {
		return err
	}

	// Read the held prefixes before anything is deleted, and before the
	// candidate query opens its rows.
	issuePrefix, allowedPrefixes, err := LoadDepTargetPrefixes(context.Background(), db)
	if err != nil {
		return fmt.Errorf("failed to read issue prefixes: %w", err)
	}

	// Find orphaned dependencies (exclude external: cross-rig tracking refs,
	// #1593, and, in the scan loop, bare targets bd dep add stored unverified
	// under another repository's prefix: IsUnverifiableDepTarget)
	//nolint:gosec // G202: fixDependencyUnionSQL returns a fixed internal SELECT fragment.
	query := `
		SELECT d.dep_table, d.issue_id, d.depends_on_id
		FROM (` + fixDependencyUnionSQL() + `) d
		WHERE NOT EXISTS (SELECT 1 FROM issues i WHERE i.id = d.depends_on_id)
		  AND NOT EXISTS (SELECT 1 FROM wisps w WHERE w.id = d.depends_on_id)
		  AND d.depends_on_id NOT LIKE 'external:%'
	`
	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("failed to query orphaned dependencies: %w", err)
	}
	defer rows.Close()

	type orphan struct {
		depTable    string
		issueID     string
		dependsOnID string
	}
	var orphans []orphan

	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.depTable, &o.issueID, &o.dependsOnID); err == nil {
			if IsUnverifiableDepTarget(o.issueID, o.dependsOnID, issuePrefix, allowedPrefixes) {
				continue
			}
			orphans = append(orphans, o)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("row iteration error: %w", err)
	}

	if len(orphans) == 0 {
		fmt.Println("  No orphaned dependencies to fix")
		return nil
	}

	// Delete orphaned dependencies
	// Uses explicit transaction so writes persist when @@autocommit is OFF
	// (e.g. Dolt server started with --no-auto-commit).
	showIndividual := verbose || len(orphans) < 20
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	var removed int
	for _, o := range orphans {
		var err error
		switch o.depTable {
		case "dependencies":
			_, err = tx.Exec("DELETE FROM dependencies WHERE issue_id = ? AND "+fixDependencyTargetExpr+" = ?", o.issueID, o.dependsOnID)
		case "wisp_dependencies":
			_, err = tx.Exec("DELETE FROM wisp_dependencies WHERE issue_id = ? AND "+fixDependencyTargetExpr+" = ?", o.issueID, o.dependsOnID)
		default:
			fmt.Printf("  Warning: skipped orphaned dependency from unexpected table %s\n", o.depTable)
			continue
		}
		if err != nil {
			fmt.Printf("  Warning: failed to remove %s→%s: %v\n", o.issueID, o.dependsOnID, err)
		} else {
			removed++
			if showIndividual {
				fmt.Printf("  Removed orphaned dependency: %s→%s\n", o.issueID, o.dependsOnID)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit orphaned dependency removals: %w", err)
	}

	// Commit changes in Dolt
	_, _ = db.Exec("CALL DOLT_COMMIT('-Am', 'doctor: remove orphaned dependencies')") // Best effort: commit advisory; schema fix already applied in-memory

	fmt.Printf("  Fixed %d orphaned dependency reference(s)\n", removed)
	return nil
}

// OrphanedChildCounters removes child_counters/wisp_child_counters rows whose
// parent_id has no matching issues/wisps row. A single such row can fail Dolt
// constraint validation on subsequent writes, silently bricking every
// `bd create` (#4539, follow-up to #4534). Credit: check suggested by
// @eitsupi in #4534.
//
// The pinned engine defaults to repeatable-read with `FOR UPDATE` as a no-op,
// so the delete below re-checks parent absence at delete time via a NOT
// EXISTS predicate rather than keying off a pre-scanned list — a parent
// created between the scan and the delete keeps its (now valid) counter.
//
// Mirrors DoltStore.runDoltTransaction (internal/storage/dolt/transaction.go,
// GH#2455): the DML transaction, staging, and DOLT_COMMIT all run on one
// pinned *sql.Conn, since each pool connection has an independent working set
// in Dolt SQL server mode and mixing connections would let DOLT_COMMIT see
// stale or unrelated state. Only the tables actually touched are staged, so
// an unrelated dirty working set is not swept under this commit.
//
// If verbose is true, prints each removed row; otherwise shows only summary.
func OrphanedChildCounters(path string, verbose bool) error {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return err
	}

	db, cfg, err := openDoltDB(beadsDir)
	if err != nil {
		return skipFix(err)
	}
	defer db.Close()

	if skip, err := guardFixTarget("Orphaned child counters fix", db, beadsDir, cfg); skip {
		return err
	}

	ctx := context.Background()

	// Find child_counters rows dangling from issues and wisp_child_counters
	// rows dangling from wisps, for reporting only — the deletes below
	// re-check parent absence themselves rather than keying off this list.
	query := `
		SELECT 'child_counters' AS counter_table, cc.parent_id
		FROM child_counters cc
		LEFT JOIN issues i ON cc.parent_id = i.id
		WHERE i.id IS NULL
		UNION ALL
		SELECT 'wisp_child_counters' AS counter_table, wcc.parent_id
		FROM wisp_child_counters wcc
		LEFT JOIN wisps w ON wcc.parent_id = w.id
		WHERE w.id IS NULL
	`
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to query orphaned child counters: %w", err)
	}

	type orphan struct {
		counterTable string
		parentID     string
	}
	var orphans []orphan

	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.counterTable, &o.parentID); err == nil {
			orphans = append(orphans, o)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("row iteration error: %w", err)
	}
	_ = rows.Close()

	if len(orphans) == 0 {
		fmt.Println("  No orphaned child counters to fix")
		return nil
	}

	showIndividual := verbose || len(orphans) < 20
	if showIndividual {
		for _, o := range orphans {
			fmt.Printf("  Removing orphaned %s row: parent_id=%s\n", o.counterTable, o.parentID)
		}
	}

	// Pin a single connection for the whole sequence: the DML transaction,
	// staging, and DOLT_COMMIT (GH#2455).
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire connection: %w", err)
	}
	defer conn.Close()

	// Explicit transaction so writes persist when @@autocommit is OFF (e.g. a
	// Dolt server started with --no-auto-commit).
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}

	ccRes, err := tx.ExecContext(ctx,
		`DELETE FROM child_counters WHERE NOT EXISTS (SELECT 1 FROM issues i WHERE i.id = child_counters.parent_id)`)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to remove orphaned child_counters rows: %w", err)
	}
	wccRes, err := tx.ExecContext(ctx,
		`DELETE FROM wisp_child_counters WHERE NOT EXISTS (SELECT 1 FROM wisps w WHERE w.id = wisp_child_counters.parent_id)`)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to remove orphaned wisp_child_counters rows: %w", err)
	}

	ccRemoved, _ := ccRes.RowsAffected()
	wccRemoved, _ := wccRes.RowsAffected()
	removed := int(ccRemoved + wccRemoved)

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit orphaned child counter removals: %w", err)
	}

	// Stage only the tables actually touched (not a blanket `-Am`, which would
	// sweep up unrelated dirty state) and commit in Dolt, on the same pinned
	// connection so DOLT_COMMIT sees exactly what was just staged. Surface a
	// failed commit rather than swallowing it: reporting "Fixed" over a
	// commit that didn't land would leave the repair in the working set only,
	// silently undone by the next pull.
	if ccRemoved > 0 {
		if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD(?)", "child_counters"); err != nil {
			return fmt.Errorf("failed to stage child_counters repairs: %w", err)
		}
	}
	if wccRemoved > 0 {
		if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD(?)", "wisp_child_counters"); err != nil {
			return fmt.Errorf("failed to stage wisp_child_counters repairs: %w", err)
		}
	}
	if removed > 0 {
		if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-m', 'doctor: remove orphaned child counter rows')"); err != nil && !issueops.IsNothingToCommitError(err) {
			return fmt.Errorf("failed to commit orphaned child counter removals to Dolt: %w", err)
		}
	}

	if removed < len(orphans) {
		fmt.Printf("  Fixed %d orphaned child counter row(s) (%d no longer orphaned by delete time)\n", removed, len(orphans)-removed)
	} else {
		fmt.Printf("  Fixed %d orphaned child counter row(s)\n", removed)
	}
	return nil
}

// ChildParentDependencies removes child→parent blocking dependencies.
// These often indicate a modeling mistake (deadlock: child waits for parent, parent waits for children).
// Requires explicit opt-in via --fix-child-parent flag since some workflows may use these intentionally.
// If verbose is true, prints each removed dependency; otherwise shows only summary.
func ChildParentDependencies(path string, verbose bool) error {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return err
	}

	db, cfg, err := openDoltDB(beadsDir)
	if err != nil {
		return skipFix(err)
	}
	defer db.Close()

	if skip, err := guardFixTarget("Child-parent dependencies fix", db, beadsDir, cfg); skip {
		return err
	}

	// Find child→parent BLOCKING dependencies where issue_id starts with depends_on_id + "."
	// Only matches blocking types (blocks, conditional-blocks, waits-for) that cause deadlock.
	// Excludes 'parent-child' type which is a legitimate structural hierarchy relationship.
	// A parent's edge onto its own child (GH#4814) is not a target here: since
	// gastownhall/beads#6506 it is a close gate. Where the cascade still locks
	// the child out of ready work (a gate past its walk depth, or a child with
	// a second parent, bd-eoxqs0), that is the cascade's limit, not a reason
	// to drop the gate; see checkChildParentDependenciesDB in
	// cmd/bd/doctor/validation.go.
	//nolint:gosec // G202: fixDependencyUnionSQL returns a fixed internal SELECT fragment.
	query := `
		SELECT d.dep_table, d.issue_id, d.depends_on_id, d.type
		FROM (` + fixDependencyUnionSQL() + `) d
		WHERE d.issue_id LIKE CONCAT(d.depends_on_id, '.%')
		  AND d.type IN ('blocks', 'conditional-blocks', 'waits-for')
	`
	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("failed to query child-parent dependencies: %w", err)
	}
	defer rows.Close()

	type badDep struct {
		depTable    string
		issueID     string
		dependsOnID string
		depType     string
	}
	var badDeps []badDep

	for rows.Next() {
		var d badDep
		if err := rows.Scan(&d.depTable, &d.issueID, &d.dependsOnID, &d.depType); err == nil {
			badDeps = append(badDeps, d)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("row iteration error: %w", err)
	}

	if len(badDeps) == 0 {
		fmt.Println("  No child→parent dependencies to fix")
		return nil
	}

	// Delete child→parent blocking dependencies (preserving parent-child type)
	// Uses explicit transaction so writes persist when @@autocommit is OFF
	// (e.g. Dolt server started with --no-auto-commit).
	showIndividual := verbose || len(badDeps) < 20
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	var removed int
	for _, d := range badDeps {
		var err error
		switch d.depTable {
		case "dependencies":
			_, err = tx.Exec("DELETE FROM dependencies WHERE issue_id = ? AND "+fixDependencyTargetExpr+" = ? AND type = ?", d.issueID, d.dependsOnID, d.depType)
		case "wisp_dependencies":
			_, err = tx.Exec("DELETE FROM wisp_dependencies WHERE issue_id = ? AND "+fixDependencyTargetExpr+" = ? AND type = ?", d.issueID, d.dependsOnID, d.depType)
		default:
			fmt.Printf("  Warning: skipped child→parent dependency from unexpected table %s\n", d.depTable)
			continue
		}
		if err != nil {
			fmt.Printf("  Warning: failed to remove %s→%s: %v\n", d.issueID, d.dependsOnID, err)
		} else {
			removed++
			if showIndividual {
				fmt.Printf("  Removed child→parent dependency: %s→%s\n", d.issueID, d.dependsOnID)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit dependency removals: %w", err)
	}

	// Commit changes in Dolt
	_, _ = db.Exec("CALL DOLT_COMMIT('-Am', 'doctor: remove child-parent dependency anti-patterns')") // Best effort: commit advisory; schema fix already applied in-memory

	fmt.Printf("  Fixed %d child→parent dependency anti-pattern(s)\n", removed)
	return nil
}

// CrossTableDuplicates removes issues-table rows whose IDs also exist in the
// wisps table. The wisps copy is canonical (be-iabdi); stale issues rows are
// deleted along with their child rows (labels, events, dependencies, comments).
func CrossTableDuplicates(path string, verbose bool) error {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return err
	}

	db, cfg, err := openDoltDB(beadsDir)
	if err != nil {
		return skipFix(err)
	}
	defer db.Close()

	if skip, err := guardFixTarget("Cross-table duplicates fix", db, beadsDir, cfg); skip {
		return err
	}

	// Find IDs present in both tables — the wisp copy is canonical.
	rows, err := db.Query(`SELECT id FROM issues WHERE id IN (SELECT id FROM wisps)`)
	if err != nil {
		return fmt.Errorf("failed to query cross-table duplicates: %w", err)
	}
	var dupIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			dupIDs = append(dupIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("row iteration error: %w", err)
	}
	_ = rows.Close()

	if len(dupIDs) == 0 {
		fmt.Println("  No cross-table duplicates to fix")
		return nil
	}

	showIndividual := verbose || len(dupIDs) < 20
	tx, txErr := db.Begin()
	if txErr != nil {
		return fmt.Errorf("failed to begin transaction: %w", txErr)
	}

	var removed int
	for _, id := range dupIDs {
		// Delete child rows first (FK-safe order), then the issues row.
		for _, childTable := range []string{"labels", "events", "dependencies", "comments"} {
			//nolint:gosec // G202: childTable is from a hardcoded list above.
			if _, err := tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE issue_id = ?", childTable), id); err != nil {
				fmt.Printf("  Warning: failed to delete %s rows for %s: %v\n", childTable, id, err)
			}
		}
		if _, err := tx.Exec("DELETE FROM issues WHERE id = ?", id); err != nil {
			fmt.Printf("  Warning: failed to delete issues row for %s: %v\n", id, err)
		} else {
			removed++
			if showIndividual {
				fmt.Printf("  Removed stale issues-table copy of %s (canonical in wisps)\n", id)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit cross-table duplicate removals: %w", err)
	}

	_, _ = db.Exec("CALL DOLT_COMMIT('-Am', 'doctor: remove stale issues copies of wisps (be-iabdi)')") // Best effort

	fmt.Printf("  Fixed %d cross-table duplicate(s)\n", removed)
	return nil
}

// CountCrossTableDuplicates returns the number of IDs present in both the
// issues and wisps tables, on the server its fix writes (openScanDB).
// Returns 0 and an error if the database is unreachable. Used by
// CheckCrossTableDuplicates in the doctor package.
func CountCrossTableDuplicates(path string) (int, error) {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return 0, err
	}

	db, _, err := openDoltScanDB(beadsDir)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM issues WHERE id IN (SELECT id FROM wisps)`).Scan(&count); err != nil {
		return 0, fmt.Errorf("query cross-table duplicates: %w", err)
	}
	return count, nil
}

// openDoltDB opens a Dolt database connection via MySQL protocol.
// Delegates to openFixDB for DSN construction (timeout + password support).
// Also returns the loaded config so callers that need it afterward (e.g. to
// verify the connection's target identity) don't have to load it a second
// time and risk it disagreeing with what was actually dialed.
func openDoltDB(beadsDir string) (*sql.DB, *configfile.Config, error) {
	return openDoltDBWith(beadsDir, openFixDB)
}

// openDoltScanDB is openDoltDB for a read-only scan: it opens through
// openScanDB, which reads the server openFixDB writes and, where openFixDB
// refuses a server only a unix socket names, that socket.
func openDoltScanDB(beadsDir string) (*sql.DB, *configfile.Config, error) {
	return openDoltDBWith(beadsDir, openScanDB)
}

// OpenScanDB opens, for a read-only bd doctor check of the workspace at path,
// the server the check's bd doctor --fix repair writes (openDoltScanDB). The
// Orphaned Dependencies, Child-Parent Dependencies, Blocked State and
// Dependency Keys checks read through it, as CountCrossTableDuplicates and
// ScanSeveredCloneLocalFKs do. The caller closes it.
func OpenScanDB(path string) (*sql.DB, error) {
	beadsDir, err := resolvedWorkspaceBeadsDir(path)
	if err != nil {
		return nil, err
	}
	db, _, err := openDoltScanDB(beadsDir)
	return db, err
}

// openDoltDBWith is openDoltDB with open building the connection.
func openDoltDBWith(beadsDir string, open func(string, *configfile.Config) (*sql.DB, error)) (*sql.DB, *configfile.Config, error) {
	cfg, err := configfile.Load(beadsDir)
	if err != nil || cfg == nil {
		return nil, nil, fmt.Errorf("no database configuration found")
	}

	db, err := open(beadsDir, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dolt server connection failed: %w", err)
	}

	// Verify the connection actually works, within a deadline, as doctor's
	// own openDoltDB does: the DSN's timeout bounds only the dial, so a
	// server that accepts and never sends its greeting (a stopped or paused
	// sql-server on the socket the store dials) held a plain Ping, and bd
	// doctor with it, forever.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close() // Best effort cleanup
		return nil, nil, fmt.Errorf("dolt server not reachable: %w", err)
	}

	return db, cfg, nil
}
