//go:build integration && !windows

package dolt

import (
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestMigrateWithoutAlterFailedPassLeavesTheStoreAtV66Clean is AC-2 of
// gastownhall/beads#8818: after the restricted account's failed passes, the
// store is exactly as the v66 baseline left it — no dolt_status rows, the
// cursor at 66 in both the working set and HEAD, and none of 0067's tables.
func TestMigrateWithoutAlterFailedPassLeavesTheStoreAtV66Clean(t *testing.T) {
	store := startLeastPrivilegeV66Store(t)

	if err := store.migrateAsApp(t); err == nil {
		t.Fatal("pass by the account without ALTER = nil; the denied ALTER must stop the pass")
	}

	if got := lenientOpenDirtyCount(t, store.ctx, store.admin); got != 0 {
		t.Errorf("dolt_status rows after the failed pass = %d, want 0 (the step's tables must not survive it)", got)
	}
	if v := lenientOpenSchemaVersion(t, store.ctx, store.admin); v != 66 {
		t.Errorf("working-set schema version = %d, want 66", v)
	}
	if v := store.headVersion(t); v != 66 {
		t.Errorf("HEAD schema version = %d, want 66 (nothing may be committed)", v)
	}
	for _, table := range []string{"issue_versions", "store_epoch"} {
		if store.tableExists(t, table) {
			t.Errorf("%s exists after the failed pass; the revert must delete what the step created", table)
		}
	}
	if v := schema.LatestVersion(); v <= 66 {
		t.Fatalf("test build's LatestVersion() = %d, want > 66 (the fixture's baseline)", v)
	}
}
