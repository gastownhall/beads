package dolt

import (
	"testing"
)

// TestSettleMergeInTxTakesPeerDropOfIgnoredTable (GH#8689) reproduces the
// auto-resolve conclusion keeping a dolt_ignore'd table the merged-in side
// dropped. Both sides track an ignored table at the merge base; the peer
// untracks it (drop + DOLT_ADD -f) and makes an auto-resolvable metadata
// modify/modify edit that main also makes. The settled merge commit must
// match the peer and no longer track the table, or this clone's next push
// re-adds it to the remote.
func TestSettleMergeInTxTakesPeerDropOfIgnoredTable(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx, cancel := testContext(t)
	defer cancel()

	db := store.db

	var currentBranch string
	if err := db.QueryRowContext(ctx, "SELECT active_branch()").Scan(&currentBranch); err != nil {
		t.Fatalf("failed to get current branch: %v", err)
	}

	peerBranch := currentBranch + "_untrackpeer"
	t.Cleanup(func() {
		db.ExecContext(ctx, "CALL DOLT_CHECKOUT(?)", currentBranch)
		db.ExecContext(ctx, "CALL DOLT_BRANCH('-Df', ?)", peerBranch)
	})

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tracked := func(ref string) bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, "SHOW TABLES AS OF '"+ref+"'")
		if err != nil {
			t.Fatalf("show tables as of %s: %v", ref, err)
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan table name: %v", err)
			}
			if name == "repro_ignored_leases" {
				found = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate tables: %v", err)
		}
		return found
	}

	// Base: an ignored-but-tracked table (the state older releases left
	// behind, #4356) and a metadata row both sides will modify.
	exec("CREATE TABLE repro_ignored_leases (id INT PRIMARY KEY, holder VARCHAR(64))")
	exec("INSERT INTO repro_ignored_leases VALUES (1, 'a')")
	exec("INSERT INTO metadata (`key`, value) VALUES ('dolt_auto_push_commit', 'base')")
	exec("CALL DOLT_ADD('-f', 'repro_ignored_leases')")
	exec("CALL DOLT_COMMIT('-Am', 'seed tracked table + metadata')")
	exec("INSERT INTO dolt_ignore VALUES ('repro_ignored_leases', true)")
	exec("CALL DOLT_COMMIT('-Am', 'ignore repro_ignored_leases')")
	if !tracked("HEAD") {
		t.Fatal("setup: base HEAD does not track repro_ignored_leases")
	}
	exec("CALL DOLT_BRANCH(?, 'HEAD')", peerBranch)

	// Main (clone B): an edit that conflicts with the peer's.
	exec("UPDATE metadata SET value = 'aaa' WHERE `key` = 'dolt_auto_push_commit'")
	exec("CALL DOLT_COMMIT('-Am', 'main metadata aaa')")

	// Peer (clone A): untrack the ignored table and edit metadata.
	exec("CALL DOLT_CHECKOUT(?)", peerBranch)
	exec("DROP TABLE repro_ignored_leases")
	exec("CALL DOLT_ADD('-f', 'repro_ignored_leases')")
	exec("UPDATE metadata SET value = 'bbb' WHERE `key` = 'dolt_auto_push_commit'")
	exec("CALL DOLT_ADD('metadata')")
	exec("CALL DOLT_COMMIT('-m', 'peer untrack ignored table + metadata bbb')")
	if tracked("HEAD") {
		t.Fatal("setup: peer HEAD still tracks repro_ignored_leases after the untrack")
	}
	exec("CALL DOLT_CHECKOUT(?)", currentBranch)

	if err := settleForcedMerge(ctx, t, store, peerBranch); err != nil {
		t.Fatalf("settling merge: %v", err)
	}

	var parents int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('HEAD')").Scan(&parents); err != nil {
		t.Fatalf("count HEAD parents: %v", err)
	}
	if parents != 2 {
		t.Fatalf("HEAD has %d parent(s), want a two-parent auto-resolve merge commit", parents)
	}
	var value string
	if err := db.QueryRowContext(ctx,
		"SELECT value FROM metadata AS OF 'HEAD' WHERE `key` = 'dolt_auto_push_commit'").Scan(&value); err != nil {
		t.Fatalf("read resolved metadata: %v", err)
	}
	if value != "bbb" {
		t.Fatalf("metadata value = %q, want %q: the conflict was not auto-resolved", value, "bbb")
	}
	if tracked("HEAD") {
		t.Errorf("auto-resolve merge commit still tracks repro_ignored_leases, which the merged-in side dropped: the next push re-tracks it on the remote (GH#8689)")
	}
}
