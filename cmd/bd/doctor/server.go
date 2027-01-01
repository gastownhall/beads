package doctor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	// Import MySQL driver for server mode connections
	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/sqltap"
)

// ServerHealthResult holds the results of all server health checks
type ServerHealthResult struct {
	Checks    []DoctorCheck `json:"checks"`
	OverallOK bool          `json:"overall_ok"`
}

// RunServerHealthChecks runs all server-mode health checks and returns the result.
// This is called when `bd doctor --server` is used.
func RunServerHealthChecks(path string) ServerHealthResult {
	result := ServerHealthResult{
		OverallOK: true,
	}

	// Load config to check if server mode is configured
	_, beadsDir := getBackendAndBeadsDir(path)
	cfg, err := configfile.Load(beadsDir)
	if err != nil {
		result.Checks = append(result.Checks, DoctorCheck{
			Name:     "Server Config",
			Status:   StatusError,
			Message:  "Failed to load config",
			Detail:   err.Error(),
			Category: CategoryFederation,
		})
		result.OverallOK = false
		return result
	}

	if cfg == nil {
		result.Checks = append(result.Checks, DoctorCheck{
			Name:     "Server Config",
			Status:   StatusError,
			Message:  "No metadata.json found",
			Fix:      "Run 'bd init' to initialize beads",
			Category: CategoryFederation,
		})
		result.OverallOK = false
		return result
	}

	// Check if Dolt backend is configured
	if cfg.GetBackend() != configfile.BackendDolt {
		result.Checks = append(result.Checks, DoctorCheck{
			Name:     "Server Config",
			Status:   StatusWarning,
			Message:  fmt.Sprintf("Server checks require Dolt; configured backend is %q", cfg.GetBackend()),
			Detail:   "Dolt server health checks do not apply to this backend",
			Category: CategoryFederation,
		})
		result.OverallOK = false
		return result
	}

	// Check if server mode is configured
	if !cfg.IsDoltServerMode() {
		result.Checks = append(result.Checks, DoctorCheck{
			Name:     "Server Config",
			Status:   StatusOK,
			Message:  fmt.Sprintf("Dolt mode is '%s' (embedded is the default)", cfg.GetDoltMode()),
			Detail:   "Server health checks only apply when dolt_mode is explicitly set to 'server'",
			Category: CategoryFederation,
		})
		return result
	}

	// Server mode is configured - run health checks
	host := cfg.GetDoltServerHost()
	// Use doltserver.DialConfig for port resolution (env > port file >
	// config.yaml, plus the legacy BEADS_DOLT_PORT the store dials).
	// Port 0 means server not yet started — report that clearly.
	port := doltserver.DialConfig(beadsDir).Port
	if port == 0 {
		// No bd command starts, and so resolves a port for, a server bd does
		// not run, at the IPv6 loopback or on another machine: every store
		// open there refuses until the port is pinned, with this advice.
		if advice := doltserver.UnresolvedPortAdvice(host); advice != "" {
			result.Checks = append(result.Checks, DoctorCheck{
				Name:     "Server port",
				Status:   StatusError,
				Message:  "No Dolt server port configured",
				Fix:      advice,
				Category: CategoryFederation,
			})
			result.OverallOK = false
			return result
		}
		result.Checks = append(result.Checks, DoctorCheck{
			Name:     "Server port",
			Status:   StatusWarning,
			Message:  "No Dolt server port configured and no server running. Run any bd command to auto-start.",
			Category: CategoryFederation,
		})
		return result
	}

	// Check 1: Server reachability (TCP connect)
	reachCheck := checkServerReachable(host, port)
	result.Checks = append(result.Checks, reachCheck)
	if reachCheck.Status == StatusError {
		result.OverallOK = false
		// Can't continue without connectivity
		return result
	}

	// Check 2: Connect and verify it's Dolt (get version)
	versionCheck, db := checkDoltVersion(cfg, beadsDir)
	result.Checks = append(result.Checks, versionCheck)
	if versionCheck.Status == StatusError {
		result.OverallOK = false
		if db != nil {
			_ = db.Close() // Best effort cleanup
		}
		return result
	}
	defer func() {
		if db != nil {
			_ = db.Close() // Best effort cleanup
		}
	}()

	// Get database name from config (uses dolt_database field, default: "beads")
	database := cfg.GetDoltDatabase()

	// Check 3: Database exists and is queryable
	dbExistsCheck := checkDatabaseExists(db, database)
	result.Checks = append(result.Checks, dbExistsCheck)
	if dbExistsCheck.Status == StatusError {
		result.OverallOK = false
	}

	// Check 4: Schema compatible (can query beads tables)
	schemaCheck := checkSchemaCompatible(db, database)
	result.Checks = append(result.Checks, schemaCheck)
	if schemaCheck.Status == StatusError {
		result.OverallOK = false
	}

	// Check 5: Connection pool health
	poolCheck := checkConnectionPool(db)
	result.Checks = append(result.Checks, poolCheck)
	if poolCheck.Status == StatusError {
		result.OverallOK = false
	}

	// Check 6: Stale databases (test/polecat leftovers)
	staleCheck := checkStaleDatabases(db)
	result.Checks = append(result.Checks, staleCheck)
	if staleCheck.Status == StatusError {
		result.OverallOK = false
	}

	// Check 7: SQL file access confinement on a server bd manages (a warning
	// at most: the remedy is a restart)
	result.Checks = append(result.Checks, checkFileAccessConfinement(db, cfg, beadsDir, port))

	return result
}

// checkFileAccessConfinement reports whether the Dolt server bd manages for
// this workspace confines LOAD_FILE, LOAD DATA and SELECT ... INTO OUTFILE
// (secure_file_priv). Every server bd starts does; one an older bd started
// does not until it restarts, and bd keeps using it. A server bd does not
// manage is its operator's to configure, so it is not judged.
func checkFileAccessConfinement(db *sql.DB, cfg *configfile.Config, beadsDir string, port int) DoctorCheck {
	const name = "SQL File Access"
	serverDir := doltserver.ResolveServerDirForTarget(beadsDir)
	if cfg.GetDoltServerTLS() || cfg.GetDoltServerSocket() != "" ||
		!configfile.BdRunsServerAt(cfg.GetDoltServerHost()) ||
		!doltserver.ManagesLiveServerOnPort(serverDir, port) {
		return DoctorCheck{
			Name:     name,
			Status:   StatusOK,
			Message:  "Not checked: bd does not manage this server",
			Category: CategoryDolt,
		}
	}
	mode := doltsecure.ServerMode
	if doltserver.IsSharedServerModeForDir(beadsDir) {
		mode = doltsecure.SharedServerMode
	}
	return fileAccessConfinementCheck(db, mode)
}

// fileAccessConfinementCheck is the SQL File Access check of a server bd
// manages in mode, read through db.
func fileAccessConfinementCheck(db doltsecure.Querier, mode doltsecure.Mode) DoctorCheck {
	const name = "SQL File Access"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	confined, value, err := doltsecure.ServerConfined(ctx, db)
	switch {
	case err != nil:
		return DoctorCheck{
			Name:     name,
			Status:   StatusWarning,
			Message:  "Could not read the server's secure_file_priv",
			Detail:   err.Error(),
			Category: CategoryDolt,
		}
	case !confined:
		return DoctorCheck{
			Name:   name,
			Status: StatusWarning,
			Message: "The bd-managed Dolt server does not confine LOAD_FILE, LOAD DATA and " +
				"SELECT ... INTO OUTFILE (secure_file_priv is not set)",
			Detail:   "It was started without secure_file_priv, likely by an older bd; bd keeps using it until it restarts.",
			Fix:      mode.Fix(),
			Category: CategoryDolt,
		}
	}
	if why := doltsecure.WideValue(value); why != "" {
		return DoctorCheck{
			Name:     name,
			Status:   StatusWarning,
			Message:  "secure_file_priv is " + remedy.PrintedValue(value) + ", and " + why,
			Detail:   "SQL on this server can read and write files there.",
			Fix:      "Leave secure_file_priv out of the server's config so bd confines it to a private directory, then " + mode.Remedy(),
			Category: CategoryDolt,
		}
	}
	return DoctorCheck{
		Name:     name,
		Status:   StatusOK,
		Message:  "Confined to " + remedy.PrintedValue(value),
		Category: CategoryDolt,
	}
}

// staleDatabasePrefixes are prefixes that indicate test/polecat databases that
// should not exist on the production Dolt server. These accumulate from interrupted
// test runs and terminated polecats, wasting server memory and potentially
// contributing to performance degradation under concurrent load.
// - testdb_*: BEADS_TEST_MODE=1 FNV hash of temp paths
// - doctest_*: doctor test helpers
// - doctortest_*: doctor test helpers
// - beads_pt*: orchestrator patrol_helpers_test.go random prefixes
// - beads_vr*: orchestrator mail/router_test.go random prefixes
// - beads_t[0-9a-f]*: protocol test random prefixes (t + 8 hex chars)
var staleDatabasePrefixes = []string{
	"testdb_",
	"doctest_",
	"doctortest_",
	"beads_pt",
	"beads_vr",
	"beads_t",
}

// knownProductionDatabases are the databases that should exist on a production server.
// Everything else matching a stale prefix is a candidate for cleanup.
var knownProductionDatabases = map[string]bool{
	"information_schema": true,
	"mysql":              true,
}

// checkStaleDatabases identifies leftover test/polecat databases on the shared server.
// These waste memory and can degrade performance under concurrent load.
func checkStaleDatabases(db *sql.DB) DoctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return DoctorCheck{
			Name:     "Stale Databases",
			Status:   StatusError,
			Message:  "Failed to list databases",
			Detail:   err.Error(),
			Category: CategoryMaintenance,
		}
	}
	defer rows.Close()

	var stale []string
	var total int
	for rows.Next() {
		var dbName string
		if err := rows.Scan(&dbName); err != nil {
			continue
		}
		total++
		if knownProductionDatabases[dbName] {
			continue
		}
		for _, prefix := range staleDatabasePrefixes {
			if strings.HasPrefix(dbName, prefix) {
				stale = append(stale, dbName)
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return DoctorCheck{
			Name:     "Stale Databases",
			Status:   StatusWarning,
			Message:  "Row iteration error",
			Detail:   err.Error(),
			Category: CategoryMaintenance,
		}
	}

	if len(stale) == 0 {
		return DoctorCheck{
			Name:     "Stale Databases",
			Status:   StatusOK,
			Message:  fmt.Sprintf("%d databases, no stale test/polecat databases found", total),
			Category: CategoryMaintenance,
		}
	}

	// Build detail string showing first few stale databases
	detail := fmt.Sprintf("Found %d stale databases (of %d total):\n", len(stale), total)
	shown := len(stale)
	if shown > 10 {
		shown = 10
	}
	for _, name := range stale[:shown] {
		detail += fmt.Sprintf("  %s\n", name)
	}
	if len(stale) > 10 {
		detail += fmt.Sprintf("  ... and %d more\n", len(stale)-10)
	}

	return DoctorCheck{
		Name:     "Stale Databases",
		Status:   StatusWarning,
		Message:  fmt.Sprintf("%d stale test/polecat databases found", len(stale)),
		Detail:   strings.TrimSpace(detail),
		Fix:      "Run 'bd dolt clean-databases' to drop stale databases",
		Category: CategoryMaintenance,
	}
}

// checkServerReachable checks if the server is reachable via TCP
func checkServerReachable(host string, port int) DoctorCheck {
	addr := doltutil.ServerAddr(host, port)
	_, err := doltserver.ProbeSQLServer("tcp", addr, 5*time.Second)
	if err != nil {
		// The dial error repeats the host.
		return DoctorCheck{
			Name:     "Server Reachable",
			Status:   StatusError,
			Message:  fmt.Sprintf("Cannot connect to %s", remedy.PrintedValue(addr)),
			Detail:   remedy.PrintedError(err).Error(),
			Fix:      "Ensure dolt sql-server is running and accessible",
			Category: CategoryFederation,
		}
	}

	return DoctorCheck{
		Name:     "Server Reachable",
		Status:   StatusOK,
		Message:  fmt.Sprintf("Connected to %s", remedy.PrintedValue(addr)),
		Category: CategoryFederation,
	}
}

// checkDoltVersion connects to the server and checks if it's a Dolt server
// at or above doltversion.RequiredMin.
// Returns the DoctorCheck and an open database connection (caller must close)
func checkDoltVersion(cfg *configfile.Config, beadsDir string) (DoctorCheck, *sql.DB) {
	host := cfg.GetDoltServerHost()
	port := doltserver.DialConfig(beadsDir).Port
	user := cfg.GetDoltServerUser()

	// Resolve password the same way the CRUD path does: BEADS_DOLT_PASSWORD env
	// takes precedence (checked inside GetDoltServerPasswordForPort), with a
	// fallback to ~/.config/beads/credentials keyed by [host:port]. Using the
	// resolved runtime port is required because the port file may differ from
	// the metadata port (bd-h5k7).
	password := cfg.GetDoltServerPasswordForPort(port)
	if password != "" {
		// Refuse to send BEADS_DOLT_PASSWORD to a shared-config host the
		// workspace never pinned, as the store's open does (GH#7886).
		if err := doltserver.CheckEndpointTrust(beadsDir, cfg, host, port, cfg.GetDoltServerSocket()); err != nil {
			return DoctorCheck{
				Name:     "Dolt Version",
				Status:   StatusError,
				Message:  "Dolt server endpoint not trusted",
				Detail:   err.Error(),
				Fix:      "Confirm the endpoint via BEADS_DOLT_SERVER_HOST or ~/.config/bd/config.yaml",
				Category: CategoryFederation,
			}, nil
		}
	}

	// Build DSN without database (just to test server connectivity)
	connStr := doltutil.ServerDSN{
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
		TLS:      cfg.GetDoltServerTLS(),
	}.String()

	db, err := sql.Open(sqltap.MySQLDriverName, connStr)
	if err != nil {
		return DoctorCheck{
			Name:     "Dolt Version",
			Status:   StatusError,
			Message:  "Failed to open connection",
			Detail:   err.Error(),
			Fix:      "Check MySQL driver and connection settings",
			Category: CategoryFederation,
		}, nil
	}

	// Set connection pool limits
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(30 * time.Second)

	// Test connectivity
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close() // Best effort cleanup
		return DoctorCheck{
			Name:     "Dolt Version",
			Status:   StatusError,
			Message:  "Server not responding",
			Detail:   err.Error(),
			Fix:      "Ensure dolt sql-server is running",
			Category: CategoryFederation,
		}, nil
	}

	// Query Dolt version
	var version string
	err = db.QueryRowContext(ctx, "SELECT dolt_version()").Scan(&version)
	if err != nil {
		// If dolt_version() doesn't exist, it's not a Dolt server
		if strings.Contains(err.Error(), "Unknown") || strings.Contains(err.Error(), "doesn't exist") {
			_ = db.Close() // Best effort cleanup
			return DoctorCheck{
				Name:     "Dolt Version",
				Status:   StatusError,
				Message:  "Server is not Dolt",
				Detail:   "dolt_version() function not found - this may be a MySQL server, not Dolt",
				Fix:      "Ensure you're connecting to a Dolt sql-server, not vanilla MySQL",
				Category: CategoryFederation,
			}, nil
		}
		_ = db.Close() // Best effort cleanup
		return DoctorCheck{
			Name:     "Dolt Version",
			Status:   StatusError,
			Message:  "Failed to query version",
			Detail:   err.Error(),
			Category: CategoryFederation,
		}, nil
	}

	return doltVersionFloorCheck(version, "dolt sql-server at "+remedy.PrintedValue(doltutil.ServerAddr(host, port))), db
}

// doltVersionFloorCheck judges the version a server's dolt_version()
// reported against doltversion.RequiredMin, the floor every server-mode
// open enforces. Below it is an error whose fix is the upgrade. A version
// that does not parse stays OK, as before: the open does not refuse one
// either (see doltversion.CheckServer), and the detail says it was not
// checked.
func doltVersionFloorCheck(version, subject string) DoctorCheck {
	v, err := doltversion.ParseVersion(version)
	if err != nil {
		// The server supplied this text, so it is printed escaped.
		return DoctorCheck{
			Name:     "Dolt Version",
			Status:   StatusOK,
			Message:  fmt.Sprintf("Dolt %s", remedy.PrintedValue(version)),
			Detail:   fmt.Sprintf("not a version bd recognizes; not checked against the required minimum %s", doltversion.RequiredMin),
			Category: CategoryFederation,
		}
	}
	if floorErr := doltversion.CheckRequired(v, subject, true); floorErr != nil {
		return DoctorCheck{
			Name:     "Dolt Version",
			Status:   StatusError,
			Message:  fmt.Sprintf("Dolt %s is below the required minimum %s", v, doltversion.RequiredMin),
			Detail:   floorErr.Error(),
			Fix:      fmt.Sprintf("Upgrade the dolt sql-server to %s or newer and restart it; bd refuses to open older servers", doltversion.RequiredMin),
			Category: CategoryFederation,
		}
	}
	return DoctorCheck{
		Name:     "Dolt Version",
		Status:   StatusOK,
		Message:  fmt.Sprintf("Dolt %s", v),
		Category: CategoryFederation,
	}
}

// checkDatabaseExists checks if the beads database exists
func checkDatabaseExists(db *sql.DB, database string) DoctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Validate database name
	if !isValidIdentifier(database) {
		// Check if it's just hyphens (legacy names from before GH#2142 fix)
		if strings.ContainsRune(database, '-') && isValidIdentifier(strings.ReplaceAll(database, "-", "_")) {
			// Hyphenated name — functional but not recommended.
			// Continue with the check but we'll add a warning after.
		} else {
			return DoctorCheck{
				Name:     "Database Exists",
				Status:   StatusError,
				Message:  fmt.Sprintf("Invalid database name '%s'", remedy.PrintedValue(database)),
				Detail:   "Database name must be alphanumeric with underscores only",
				Category: CategoryFederation,
			}
		}
	}

	// Use SHOW DATABASES instead of INFORMATION_SCHEMA.SCHEMATA to avoid
	// crashing on phantom catalog entries (R-006, GH#2051, GH#2091).
	rows, err := db.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return DoctorCheck{
			Name:     "Database Exists",
			Status:   StatusError,
			Message:  "Failed to query databases",
			Detail:   err.Error(),
			Category: CategoryFederation,
		}
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var dbName string
		if err := rows.Scan(&dbName); err != nil {
			continue
		}
		if dbName == database {
			found = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return DoctorCheck{
			Name:     "Database Exists",
			Status:   StatusWarning,
			Message:  "Row iteration error",
			Detail:   err.Error(),
			Category: CategoryFederation,
		}
	}

	if !found {
		// The name is metadata.json's dolt_database, which a cloned
		// repository commits.
		return DoctorCheck{
			Name:     "Database Exists",
			Status:   StatusError,
			Message:  fmt.Sprintf("Database '%s' not found", remedy.PrintedValue(database)),
			Fix:      fmt.Sprintf("Run 'bd bootstrap' to recover the existing '%s' database safely. Use 'bd init' only for brand-new projects.", remedy.PrintedValue(database)),
			Category: CategoryFederation,
		}
	}

	// Switch to the database
	// Note: USE cannot use parameterized queries, but we validated the identifier above.
	// Backtick-quote to support hyphenated legacy names (GH#2142).
	_, err = db.ExecContext(ctx, "USE `"+database+"`") // #nosec G201 - database validated by isValidIdentifier
	if err != nil {
		return DoctorCheck{
			Name:     "Database Exists",
			Status:   StatusError,
			Message:  fmt.Sprintf("Cannot access database '%s'", remedy.PrintedValue(database)),
			Detail:   err.Error(),
			Category: CategoryFederation,
		}
	}

	// Warn about hyphenated names — functional but new projects use underscores
	if strings.ContainsRune(database, '-') {
		return DoctorCheck{
			Name:     "Database Exists",
			Status:   StatusWarning,
			Message:  fmt.Sprintf("Database '%s' uses hyphens (legacy naming)", remedy.PrintedValue(database)),
			Detail:   "New projects use underscores. To migrate: export data, run 'bd init --force', re-import.",
			Category: CategoryFederation,
		}
	}

	return DoctorCheck{
		Name:     "Database Exists",
		Status:   StatusOK,
		Message:  fmt.Sprintf("Database '%s' accessible", remedy.PrintedValue(database)),
		Category: CategoryFederation,
	}
}

// isValidIdentifier checks if a string is a valid SQL identifier
// (alphanumeric and underscore only, doesn't start with a number)
func isValidIdentifier(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i, c := range s {
		if i == 0 && c >= '0' && c <= '9' {
			return false // Can't start with a number
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// checkSchemaCompatible checks if the beads tables are queryable
func checkSchemaCompatible(db *sql.DB, database string) DoctorCheck {
	// Note: database parameter reserved for future use (e.g., multi-database support)
	_ = database
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Try to query the issues table
	var count int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issues").Scan(&count)
	if err != nil {
		if strings.Contains(err.Error(), "doesn't exist") || strings.Contains(err.Error(), "Unknown table") {
			return DoctorCheck{
				Name:     "Schema Compatible",
				Status:   StatusError,
				Message:  "Issues table not found",
				Fix:      "Run 'bd init' to create schema",
				Category: CategoryFederation,
			}
		}
		return DoctorCheck{
			Name:     "Schema Compatible",
			Status:   StatusError,
			Message:  "Cannot query issues table",
			Detail:   err.Error(),
			Category: CategoryFederation,
		}
	}

	// Query metadata table for bd_version
	var bdVersion string
	err = db.QueryRowContext(ctx, "SELECT value FROM local_metadata WHERE `key` = 'bd_version'").Scan(&bdVersion)
	if err != nil && err != sql.ErrNoRows {
		if strings.Contains(err.Error(), "doesn't exist") || strings.Contains(err.Error(), "Unknown table") {
			return DoctorCheck{
				Name:     "Schema Compatible",
				Status:   StatusWarning,
				Message:  fmt.Sprintf("%d issues found (no metadata table)", count),
				Fix:      "Run 'bd migrate' to update schema",
				Category: CategoryFederation,
			}
		}
	}

	detail := fmt.Sprintf("%d issues", count)
	if bdVersion != "" {
		detail = fmt.Sprintf("%d issues (bd %s)", count, bdVersion)
	}

	return DoctorCheck{
		Name:     "Schema Compatible",
		Status:   StatusOK,
		Message:  detail,
		Category: CategoryFederation,
	}
}

// checkConnectionPool checks the connection pool health
func checkConnectionPool(db *sql.DB) DoctorCheck {
	stats := db.Stats()

	// Report pool statistics
	detail := fmt.Sprintf("open: %d, in_use: %d, idle: %d",
		stats.OpenConnections,
		stats.InUse,
		stats.Idle,
	)

	// Check for connection errors
	if stats.MaxIdleClosed > 0 || stats.MaxLifetimeClosed > 0 {
		detail += fmt.Sprintf("\nclosed: idle=%d, lifetime=%d",
			stats.MaxIdleClosed,
			stats.MaxLifetimeClosed,
		)
	}

	return DoctorCheck{
		Name:     "Connection Pool",
		Status:   StatusOK,
		Message:  "Pool healthy",
		Detail:   detail,
		Category: CategoryFederation,
	}
}
