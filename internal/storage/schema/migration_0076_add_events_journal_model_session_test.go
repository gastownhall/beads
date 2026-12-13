package schema

import (
	"os"
	"strings"
	"testing"
)

// Migration 0076 (+ ignored/0033) adds model_id and session_id to
// bd_events_journal: the model and the harness session behind each journal
// row (issueops.WithJournalProvenance, issueops.insertEventRow).

const (
	migration0076Up        = "0076_add_events_journal_model_session.up.sql"
	migration0076Down      = "0076_add_events_journal_model_session.down.sql"
	ignoredMigration0033Up = "0033_add_events_journal_model_session.up.sql"
)

// TestLatestVersionIncludesMigration0076 pins the two slots the journal's
// provenance columns claim: main 0076, directly above the is_blocked repair
// marker (0075), and ignored 0033, directly above the repair itself (ignored
// 0032). A migration that takes the next slots moves this pin to its own
// test, as this one took it from 0075's.
func TestLatestVersionIncludesMigration0076(t *testing.T) {
	if got, want := LatestVersion(), 76; got != want {
		t.Fatalf("LatestVersion() = %d, want %d (events journal model_id and session_id)", got, want)
	}
	if got, want := LatestIgnoredVersion(), 33; got != want {
		t.Fatalf("LatestIgnoredVersion() = %d, want %d (events journal model_id and session_id)", got, want)
	}
}

// TestMigration0076AddsBothColumnsOnBothDoors checks the frozen bytes and the
// CLI-bundle substitute directly, no dolt binary required: each door adds
// each column in the one shape, each ALTER sits behind its own guard so a
// workspace that carries one column gains only the other, the bundle gets
// direct DDL in place of the prepared ALTERs a pre-2.3 Dolt CLI no-ops, and
// the down migration drops both.
func TestMigration0076AddsBothColumnsOnBothDoors(t *testing.T) {
	upSQL, err := MigrationSQL(migration0076Up)
	if err != nil {
		t.Fatalf("MigrationSQL(%s) = %v", migration0076Up, err)
	}
	ignoredSQL, err := IgnoredMigrationSQL(ignoredMigration0033Up)
	if err != nil {
		t.Fatalf("IgnoredMigrationSQL(%s) = %v", ignoredMigration0033Up, err)
	}
	columns := []string{"model_id", "session_id"}
	for door, sqlText := range map[string]string{"main 0076": upSQL, "ignored/0033": ignoredSQL} {
		for _, col := range columns {
			for _, want := range []string{
				// The prepared statement's text: '' is doubled inside the
				// quoted string the guard assigns to @sql.
				"'ALTER TABLE bd_events_journal ADD COLUMN " + col + " VARCHAR(255) NOT NULL DEFAULT '''''",
				"SET @needs_" + col + " = IF(",
				"AND COLUMN_NAME = '" + col + "') = 0",
				"SET @sql = IF(@needs_" + col + " = 1,",
			} {
				if !strings.Contains(sqlText, want) {
					t.Errorf("%s is missing %q", door, want)
				}
			}
		}
		// A COLUMNS count of 0 reads the same for "no column" and "no
		// table", so each guard asks for the table too: one probe a column.
		if got := strings.Count(sqlText, "FROM INFORMATION_SCHEMA.TABLES"); got != len(columns) {
			t.Errorf("%s probes for the table %d times, want once per column (%d)", door, got, len(columns))
		}
	}

	bundled := cliCompatibleMigrationSQL(migration0076Up, upSQL)
	for _, col := range columns {
		want := "ALTER TABLE bd_events_journal ADD COLUMN " + col + " VARCHAR(255) NOT NULL DEFAULT '';"
		if !strings.Contains(bundled, want) {
			t.Errorf("the CLI bundle's 0076 is missing the direct DDL %q", want)
		}
	}
	for _, forbidden := range []string{"PREPARE", "EXECUTE", "INFORMATION_SCHEMA"} {
		if strings.Contains(strings.ToUpper(bundled), forbidden) {
			t.Errorf("the CLI bundle's 0076 still carries %s: a pre-2.3 Dolt CLI no-ops a prepared ALTER, and the bundle would land the table without the columns", forbidden)
		}
	}

	downBytes, err := os.ReadFile("migrations/" + migration0076Down)
	if err != nil {
		t.Fatalf("read %s: %v", migration0076Down, err)
	}
	for _, col := range columns {
		if want := "'ALTER TABLE bd_events_journal DROP COLUMN " + col + "'"; !strings.Contains(string(downBytes), want) {
			t.Errorf("0076 down migration missing %q", want)
		}
	}
}
