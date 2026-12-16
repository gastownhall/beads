//go:build integration && !windows

package dolt

import (
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestMigrateWithoutAlterLaterFullRightsPassConverges is AC-3 of
// gastownhall/beads#8818: on the store the restricted account's failed pass
// left at v66, an account with full rights runs a consented pass and applies
// every pending main migration to the latest version, leaving a clean working
// set — no manual cleanup between the two.
func TestMigrateWithoutAlterLaterFullRightsPassConverges(t *testing.T) {
	store := startLeastPrivilegeV66Store(t)

	if err := store.migrateAsApp(t); err == nil {
		t.Fatal("pass by the account without ALTER = nil; the denied ALTER must stop the pass")
	}

	conn, err := store.admin.Conn(store.ctx)
	if err != nil {
		t.Fatalf("pin admin connection: %v", err)
	}
	applied, err := schema.MigrateUp(store.ctx, conn)
	conn.Close()
	if err != nil {
		t.Fatalf("full-rights MigrateUp after the failed pass: %v", err)
	}
	t.Logf("full-rights pass applied %d migrations", applied)

	if v := lenientOpenSchemaVersion(t, store.ctx, store.admin); v != schema.LatestVersion() {
		t.Errorf("working-set schema version = %d, want latest %d", v, schema.LatestVersion())
	}
	if v := store.headVersion(t); v != schema.LatestVersion() {
		t.Errorf("HEAD schema version = %d, want latest %d (per-step commits must land)", v, schema.LatestVersion())
	}
	if got := lenientOpenDirtyCount(t, store.ctx, store.admin); got != 0 {
		t.Errorf("dolt_status rows after the full-rights pass = %d, want 0", got)
	}
}
