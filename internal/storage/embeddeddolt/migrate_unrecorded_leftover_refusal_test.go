//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// refuseWithDirtyTablesError asserts the pass refused exactly the way today's
// guard does: a *schema.DirtyTablesError naming at least one table, and every
// table in wantTables (empty for the variants whose named set follows from
// the pending-68 migrations rather than the leftovers themselves).
func refuseWithDirtyTablesError(t *testing.T, err error, wantTables ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("MigrateUp = nil; the guard must refuse this dirty shape")
	}
	var dirty *schema.DirtyTablesError
	if !errors.As(err, &dirty) {
		t.Fatalf("MigrateUp err = %v (%T), want *schema.DirtyTablesError", err, err)
	}
	if len(dirty.Tables) == 0 {
		t.Error("*DirtyTablesError named no table")
	}
	for _, table := range wantTables {
		if !contains(dirty.Tables, table) {
			t.Errorf("*DirtyTablesError tables = %v, want to name %s", dirty.Tables, table)
		}
	}
}

// TestEmbeddedPassRefusesNonLeftoverDirtyShapes is AC-6 of
// gastownhall/beads#8818: the unrecorded-leftover discard keys on a provable
// shape, so altering the leftover store in exactly one way — a leftover
// holding a row, a modified table alongside the leftovers, a store old enough
// that 0067 is not the next pending step, or a cursor row findStrandedStep
// rejects — must discard nothing and return the same *DirtyTablesError the
// guard returns today. The first subtest is the positive control: only the
// exact leftover shape is discarded.
func TestEmbeddedPassRefusesNonLeftoverDirtyShapes(t *testing.T) {
	t.Run("positive control: the plain leftover shape is discarded", func(t *testing.T) {
		requireEmbedded(t)
		ctx := t.Context()
		dataDir := seedAtWithIgnoredPlane(t, ctx, 66)
		conn, closeConn := openPinnedConn(t, ctx, dataDir)
		defer closeConn()
		createUnrecordedLeftovers(t, ctx, conn)

		if _, err := schema.MigrateUp(ctx, conn); err != nil {
			var dirty *schema.DirtyTablesError
			if errors.As(err, &dirty) {
				t.Fatalf("MigrateUp refused the plain leftover shape (*DirtyTablesError %v); only the other shapes refuse", dirty.Tables)
			}
			t.Fatalf("MigrateUp over the plain leftovers: %v", err)
		}
		if v := currentMainVersion(t, ctx, conn); v != schema.LatestVersion() {
			t.Errorf("working-set schema version = %d, want latest %d", v, schema.LatestVersion())
		}
	})

	for _, tc := range []struct {
		name string
		seed func(t *testing.T, ctx context.Context, conn *sql.Conn)
		// seedVersion is the committed baseline the store is seeded at
		// (66, the fixture's default, or 65 for the next-step variant).
		seedVersion int
		// wantTables names the tables the guard must name; the discard must
		// not run (no log line, no convergence).
		wantTables []string
	}{
		{
			name: "a leftover holding a row is refused",
			seed: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				createUnrecordedLeftovers(t, ctx, conn)
				if _, err := conn.ExecContext(ctx,
					"INSERT INTO issue_versions (leftover_marker) VALUES (1)"); err != nil {
					t.Fatalf("insert into the leftover: %v", err)
				}
			},
			wantTables: []string{"issue_versions", "store_epoch"},
		},
		{
			name: "a modified table alongside the leftovers is refused",
			seed: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				createUnrecordedLeftovers(t, ctx, conn)
				if _, err := conn.ExecContext(ctx,
					"ALTER TABLE issues ADD COLUMN refusal_marker INT"); err != nil {
					t.Fatalf("modify issues: %v", err)
				}
			},
			wantTables: []string{"issue_versions", "store_epoch", "issues"},
		},
		{
			name: "a store at v65: the leftovers are not the next step's",
			seed: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				createUnrecordedLeftovers(t, ctx, conn)
			},
			seedVersion: 65,
			wantTables:  []string{"issue_versions", "store_epoch"},
		},
		{
			name: "a cursor row findStrandedStep rejects is refused",
			seed: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				createUnrecordedLeftovers(t, ctx, conn)
				// An uncommitted 67 cursor row whose hash is not the frozen
				// file's: findStrandedStep declines it, and a dirty cursor
				// vetoes the discard too. The row also makes the working-set
				// cursor claim 67, so the guard judges the leftovers against
				// the 68+ migrations — whichever tables those touch is what
				// today names too; the pin is the typed refusal, no discard,
				// and an unchanged HEAD.
				if _, err := conn.ExecContext(ctx,
					"INSERT INTO schema_migrations (version, content_hash) VALUES (67, ?)",
					strings.Repeat("0", 64)); err != nil {
					t.Fatalf("insert bogus cursor row: %v", err)
				}
			},
			wantTables: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireEmbedded(t)
			ctx := t.Context()
			seedVersion := 66
			if tc.seedVersion != 0 {
				seedVersion = tc.seedVersion
			}
			dataDir := seedAtWithIgnoredPlane(t, ctx, seedVersion)
			conn, closeConn := openPinnedConn(t, ctx, dataDir)
			defer closeConn()
			tc.seed(t, ctx, conn)
			logs := captureMigrationLogs(t)

			_, err := schema.MigrateUp(ctx, conn)
			refuseWithDirtyTablesError(t, err, tc.wantTables...)
			if strings.Contains(logs.String(), "discarding") {
				t.Errorf("a non-leftover shape was discarded; log:\n%s", logs.String())
			}
			if v := headMainVersion(t, ctx, conn); v != seedVersion {
				t.Errorf("HEAD schema version = %d, want the seed's %d (nothing may be committed)", v, seedVersion)
			}
		})
	}
}
