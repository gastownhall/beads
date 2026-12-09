//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// cursorRowFaultConn fails the cursor-row INSERT for one numbered main
// migration, the way a connection lost under load fails a statement in the
// middle of a step: the step's body has already run, its cursor row and
// per-step commit have not.
type cursorRowFaultConn struct {
	*sql.Conn
	version int
	fired   bool
}

func (c *cursorRowFaultConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if !c.fired && strings.HasPrefix(query, "INSERT IGNORE INTO schema_migrations ") &&
		len(args) > 0 && args[0] == c.version {
		c.fired = true
		return nil, errors.New("invalid connection (injected mid-step fault)")
	}
	return c.Conn.ExecContext(ctx, query, args...)
}

// TestEmbeddedFreshInitMidStepFaultRetryConverges_8681 is gastownhall/beads#8681:
// the first MigrateUp on a brand-new, empty database fails inside a numbered
// step (after its body, before its cursor row), as `bd init` does under load.
// Nothing else touched the database, so a plain retry of the same MigrateUp
// must converge to the latest schema with a clean working set instead of
// refusing the pass's own debris with the #4566 dirty-table guard.
func TestEmbeddedFreshInitMidStepFaultRetryConverges_8681(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()

	dataDir := filepath.Join(t.TempDir(), ".beads", "embeddeddolt")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	boot, bootCleanup, err := embeddeddolt.OpenSQL(ctx, dataDir, "", "")
	if err != nil {
		t.Fatalf("OpenSQL boot: %v", err)
	}
	if _, err := boot.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS testdb"); err != nil {
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	_ = bootCleanup()

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()

	const faultAt = 49
	faulty := &cursorRowFaultConn{Conn: conn, version: faultAt}
	if _, err := schema.MigrateUp(ctx, faulty); err == nil {
		t.Fatalf("first MigrateUp on the fresh database succeeded; the injected fault at %d never fired", faultAt)
	} else {
		t.Logf("first MigrateUp failed as injected: %v", err)
	}
	if !faulty.fired {
		t.Fatalf("injected fault at migration %d never fired", faultAt)
	}
	t.Logf("working set after the failed first pass: %v", dirtyTableNames(t, ctx, conn))

	// The retry: the same open on the same database, nothing else changed.
	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		var dirty *schema.DirtyTablesError
		if errors.As(err, &dirty) {
			t.Fatalf("retry MigrateUp on a fresh database refused its own first pass's debris with *DirtyTablesError %v: %v", dirty.Tables, err)
		}
		t.Fatalf("retry MigrateUp: %v", err)
	}
	if v := currentMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Fatalf("schema version after retry = %d, want latest %d", v, schema.LatestVersion())
	}
	if dirty := dirtyTableNames(t, ctx, conn); len(dirty) != 0 {
		t.Fatalf("working set after retry is dirty: %v, want clean", dirty)
	}
}
