package schema

import (
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/testutil"
)

// Migration 0076 (gastownhall/beads: journal the memory plane): the durable
// events journal recorded every bead mutation and no memory write, because a
// memory is a config-table row under kv.memory. and the config seam journals
// nothing. issueops.RecordMemoryEventInTx now records memory_remember and
// memory_forget rows, whose payload — the user key, the content after a
// remember, the value before a replace or a forget — needs a column of its
// own: memory_json, nullable like the three payload columns beside it. The
// shape is 0066's (a guarded prepared ADD COLUMN on the always-present journal
// table), so it carries 0066's three obligations: a CLI-bundle direct-DDL
// override (dolthub/dolt#11345), an ignored-series twin (ignored/0033, check D
// of scripts/check-migration-hygiene.sh), and this pin.
const migration0076Up = "0076_add_events_journal_memory.up.sql"
const migration0076Down = "0076_add_events_journal_memory.down.sql"

const migration0076MemoryGuard = "@needs_memory_json"

// TestLatestVersionIncludesMigration0076 pins the main slot the memory_json
// column claims, directly above the is_blocked repair marker's (0075).
func TestLatestVersionIncludesMigration0076(t *testing.T) {
	const want = 76
	if got := LatestVersion(); got != want {
		t.Fatalf("LatestVersion() = %d, want %d (bd_events_journal.memory_json)", got, want)
	}
}

// TestLatestIgnoredVersionIncludesMigration0033 pins the ignored slot of the
// clone-local twin, directly above the is_blocked repair's (ignored 0032).
func TestLatestIgnoredVersionIncludesMigration0033(t *testing.T) {
	const want = 33
	if got := LatestIgnoredVersion(); got != want {
		t.Fatalf("LatestIgnoredVersion() = %d, want %d (bd_events_journal.memory_json twin)", got, want)
	}
}

// TestMigration0076AddsEventsJournalMemoryJSON is the pure-Go, DB-independent
// half of the pin, mirroring TestMigration0069WidensChangeAtAndRemovedAtPrecision:
// the frozen migration bytes, the CLI-bundle override text and the ignored twin
// are checked directly, no `dolt` binary required.
func TestMigration0076AddsEventsJournalMemoryJSON(t *testing.T) {
	upSQL, err := MigrationSQL(migration0076Up)
	if err != nil {
		t.Fatalf("MigrationSQL(%s) error = %v, want the migration file to exist", migration0076Up, err)
	}
	for _, want := range []string{
		"ALTER TABLE bd_events_journal ADD COLUMN memory_json LONGTEXT",
		migration0076MemoryGuard,
		"COLUMN_NAME = 'memory_json'",
		"TABLE_NAME = 'bd_events_journal'",
	} {
		if !strings.Contains(upSQL, want) {
			t.Errorf("0076 up migration missing %q (bd_events_journal.memory_json)\nfull SQL:\n%s", want, upSQL)
		}
	}
	if !strings.Contains(strings.ToUpper(upSQL), "PREPARE STMT FROM @SQL") {
		t.Error("0076 up migration must keep its guarded PREPARE block -- it is what makes a raw .up.sql replay onto a store already carrying the column a no-op")
	}

	bundle := cliCompatibleMigrationSQL(migration0076Up, upSQL)
	if want := "ALTER TABLE bd_events_journal ADD COLUMN memory_json LONGTEXT;"; !strings.Contains(bundle, want) {
		t.Errorf("0076's CLI bundle substitute (cliMigration0076AddEventsJournalMemory) missing direct DDL %q -- without it a fresh CLI-built database has no memory_json while the runtime migration path adds it, and every `bd remember` on such a workspace journals a record with no memory payload", want)
	}
	if strings.Contains(bundle, migration0076MemoryGuard) {
		t.Errorf("0076's CLI bundle substitute still carries the prepared guard %q, which a pre-2.3 Dolt CLI silently no-ops", migration0076MemoryGuard)
	}
	if cliSubstituteAssumesWispTables(migration0076Up) {
		t.Error("0076's CLI substitute touches only bd_events_journal, which 0064 always creates — it must not be listed in cliSubstituteAssumesWispTables")
	}

	// The ignored-series twin carries the same column through the fresh-clone
	// door (ignored/0025 is the precedent, for actor). Its guard and DDL are
	// the up migration's, byte for byte, so the two doors converge.
	twin, err := IgnoredMigrationSQL("0033_add_events_journal_memory.up.sql")
	if err != nil {
		t.Fatalf("ignored twin of 0076: %v, want ignored/0033 to exist (check D of scripts/check-migration-hygiene.sh)", err)
	}
	for _, want := range []string{
		"ALTER TABLE bd_events_journal ADD COLUMN memory_json LONGTEXT",
		migration0076MemoryGuard,
		"TABLE_NAME = 'bd_events_journal'",
	} {
		if !strings.Contains(twin, want) {
			t.Errorf("ignored/0033 missing %q; a fresh clone would materialize the journal without memory_json", want)
		}
	}

	// down.sql files are not part of the embedded FS (only migrations/*.up.sql
	// is //go:embed'd -- see mainSource.files), so this reads straight from
	// disk by package-relative path, as 0069's down check does.
	downBytes, err := os.ReadFile("migrations/" + migration0076Down)
	if err != nil {
		t.Fatalf("read %s: %v, want the migration file to exist", migration0076Down, err)
	}
	downSQL := string(downBytes)
	for _, want := range []string{
		"ALTER TABLE bd_events_journal DROP COLUMN memory_json",
		"COLUMN_NAME = 'memory_json'",
	} {
		if !strings.Contains(downSQL, want) {
			t.Errorf("0076 down migration missing %q\nfull SQL:\n%s", want, downSQL)
		}
	}
	if !strings.Contains(strings.ToUpper(downSQL), "PREPARE STMT FROM @SQL") {
		t.Error("0076 down migration must guard its DROP the way the up migration guards its ADD, so a store that never took the column, or was already rolled back, rolls back safely")
	}
}

// TestMigration0076MemoryJSONLandsThroughDoltCLI is the live half: the CLI
// fresh bundle, run through a real `dolt` binary (skipped without one), leaves
// bd_events_journal with a nullable longtext memory_json — the shape the
// runtime migration path produces, which is what the override exists to match.
func TestMigration0076MemoryJSONLandsThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := t.TempDir()
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	requireDoltColumnShape(t, dir, "bd_events_journal", "memory_json", "longtext", "YES")
}
