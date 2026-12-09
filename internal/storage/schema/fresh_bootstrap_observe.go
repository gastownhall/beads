package schema

import (
	"context"
	"database/sql"
	"fmt"
)

// ObserveUnclaimedBootstrapHealCapability issues fresh-bootstrap heal
// authority to an open that did NOT create the database but observes it as an
// abandoned, unclaimed bd bootstrap (gastownhall/beads#8681): the shape `bd
// init --server --external` finds when the operator pre-created the database
// and the init's first pass died under load mid-step.
//
// Unlike CaptureFreshBootstrapHealCapability, whose authority is winning the
// bare CREATE DATABASE, this authority is earned by proving the database
// holds nothing anyone would miss when the working set is reset:
//
//   - (u) unclaimed: no `_project_id` row in metadata, no `issue_prefix` row
//     in config, and zero rows in issues and wisps. A missing table counts as
//     absent, so a pristine database (cursor 0) qualifies. Init writes its
//     identity only after the open completes, so a database a finished init
//     has claimed never qualifies.
//   - (r) no dolt_remotes rows (the #4259 fork risk does not depend on row
//     counts).
//   - (w) migration work is pending.
//
// The returned capability re-proves (u) and (r) under the migration lock
// before every reset it authorizes (authorizeReset), so a concurrent claim or
// remote added between observation and reset still blocks it. The caller must
// be `bd init` itself — the dolt.Config.InitBootstrapAuthority flag — never a
// library, doctor or bootstrap open.
//
// A database that fails any condition yields (nil, nil): the open continues
// exactly as it would today. A probe error is returned, and the caller logs it
// and drops the capability rather than failing the open (fail closed to
// today's behavior).
func ObserveUnclaimedBootstrapHealCapability(
	ctx context.Context,
	conn *sql.Conn,
	endpoint string,
	expectedDatabase string,
) (*FreshBootstrapHealCapability, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: empty endpoint")
	}
	if expectedDatabase == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: empty database name")
	}

	// Claimed first: a database a finished init has used fails on the first
	// marker probe, so re-runs of a healthy init pay for little more than the
	// identity read.
	unclaimed, err := unclaimedBootstrapProbes(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !unclaimed {
		return nil, nil
	}
	needed, err := migrationWorkNeeded(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !needed {
		return nil, nil
	}

	var databaseName, serverUUID, initialHead string
	if err := conn.QueryRowContext(ctx,
		"SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')",
	).Scan(&databaseName, &serverUUID, &initialHead); err != nil {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: %w", err)
	}
	if databaseName != expectedDatabase {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: database is %q, want %q", databaseName, expectedDatabase)
	}
	if serverUUID == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: empty server UUID")
	}
	if initialHead == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: empty HEAD")
	}

	return &FreshBootstrapHealCapability{
		endpoint:     endpoint,
		serverUUID:   serverUUID,
		databaseName: databaseName,
		initialHead:  initialHead,
		observed:     true,
	}, nil
}

// unclaimedBootstrapProbes re-reads the (u) and (r) conditions of
// ObserveUnclaimedBootstrapHealCapability on the session it is given. It runs
// at observation time on the open's pool and again under the migration lock
// before every reset an observed capability authorizes. Existence is probed
// with the SHOW TABLES form before any row is read, because a SELECT against
// a table a pristine database does not have yet would pin the session's
// catalog to its pre-statement snapshot (be-bv7x).
func unclaimedBootstrapProbes(ctx context.Context, db DBConn) (bool, error) {
	claimedMarker := func(table, key string) (bool, error) {
		present, err := sentinelTableExists(ctx, db, table)
		if err != nil || !present {
			return false, err
		}
		var marked int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE `key` = ?", key,
		).Scan(&marked); err != nil {
			return false, err
		}
		return marked > 0, nil
	}
	emptyTable := func(table string) (bool, error) {
		present, err := sentinelTableExists(ctx, db, table)
		if err != nil || !present {
			return true, err
		}
		var rows int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&rows); err != nil {
			return false, err
		}
		return rows == 0, nil
	}
	// (u): identity markers absent and no issue or wisp rows.
	if claimed, err := claimedMarker("metadata", "_project_id"); err != nil || claimed {
		return false, err
	}
	if claimed, err := claimedMarker("config", "issue_prefix"); err != nil || claimed {
		return false, err
	}
	if empty, err := emptyTable("issues"); err != nil || !empty {
		return false, err
	}
	if empty, err := emptyTable("wisps"); err != nil || !empty {
		return false, err
	}
	// (r): no remotes. dolt_remotes is a system table and always exists on a
	// session with the database selected.
	var remotes int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_remotes").Scan(&remotes); err != nil {
		return false, err
	}
	return remotes == 0, nil
}
