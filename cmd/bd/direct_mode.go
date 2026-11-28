package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/remedy"
)

// ErrNoBeadsDatabase reports that no beads workspace could be resolved at all,
// or that the one resolved holds no database, as distinct from a workspace
// whose storage failed to open. Callers that must
// tell "nothing here" apart from "the store is broken" — `bd prime`'s memory
// injection, for one — match on it with errors.Is rather than on the message.
var ErrNoBeadsDatabase = errors.New("no beads database found")

// missingEmbeddedDatabaseError is the refusal of
// newExistingDoltStoreFromConfig: the workspace selects the embedded store and
// holds no database. It is a type so that a caller can tell the refusal from
// a store that failed to open, and word it for its own case.
type missingEmbeddedDatabaseError struct{ msg string }

func (e *missingEmbeddedDatabaseError) Error() string { return e.msg }

// embeddedDatabaseBehindSymlink reports whether beadsDir holds an embedded
// database that is reached through a symbolic link: the embeddeddolt
// directory, a database directory under it, or its .dolt marker. It is asked
// only after embeddeddolt.HasRepository, which follows no link, found none.
// Like that probe it looks for a .dolt directory with at least one entry and
// reads nothing inside it.
func embeddedDatabaseBehindSymlink(beadsDir string) bool {
	root := filepath.Join(beadsDir, "embeddeddolt")
	databases, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, database := range databases {
		marker := filepath.Join(root, database.Name(), ".dolt")
		if info, err := os.Stat(marker); err != nil || !info.IsDir() {
			continue
		}
		if entries, err := os.ReadDir(marker); err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

// ensureDirectMode makes sure the CLI is operating in direct-storage mode.
func ensureDirectMode(_ string) error {
	return ensureStoreActive()
}

// ensureStoreActive guarantees that a storage backend is initialized and tracked.
// Uses the factory to respect metadata.json backend configuration.
func ensureStoreActive() error {
	return ensureStoreActiveWithContext(getRootContext())
}

func ensureStoreActiveWithContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	lockStore()
	active := isStoreActive() && getStore() != nil
	unlockStore()
	if active {
		return nil
	}

	// Find the .beads directory
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return fmt.Errorf("%w.\n"+
			"Hint: run 'bd init' to create a database in the current directory", ErrNoBeadsDatabase)
	}

	// Use the factory to open the appropriate backend based on metadata.json
	// configuration and build tags. It opens the database the workspace
	// holds and creates none where the workspace holds no database. The
	// commands that get here with no store active are the ones the root
	// pre-run opens nothing for: bd prime, bd config show, and bd doctor
	// --check=conventions and --check=pollution.
	// None of them is meant to create a workspace's database. One created
	// for them is an empty one: in a clone that is not bootstrapped yet it
	// sits where the real one belongs, and when BEADS_DIR names a project
	// root by mistake (GH#7034) it lands in the project root, where a later
	// command under the same mistake finds it as the workspace. Creating a
	// database is the job of bd init and bd bootstrap.
	store, err := newExistingDoltStoreFromConfig(ctx, beadsDir)
	var missing *missingEmbeddedDatabaseError
	if errors.As(err, &missing) && embeddedDatabaseBehindSymlink(beadsDir) {
		// The refusal's probe (embeddeddolt.HasRepository) does not follow
		// symbolic links, and the root pre-run does: a workspace whose
		// embeddeddolt directory is a link to another disk opens for every
		// other command. A database is there, so open it as before.
		store, err = newDoltStoreFromConfig(ctx, beadsDir)
	}
	if err != nil {
		if errors.As(err, &missing) {
			return fmt.Errorf("%w: %s holds no database (run 'bd bootstrap' to set one up).\nHint: %s",
				ErrNoBeadsDatabase, remedy.PrintedValue(beadsDir), diagHint())
		}
		return fmt.Errorf("%w\nHint: %s", openStoreError(backendNameForErrorFraming(beadsDir), err), diagHint())
	}

	// Update the database path for compatibility with code that expects it
	if dbPath := beads.FindDatabasePath(); dbPath != "" {
		setDBPath(dbPath)
	}

	lockStore()
	setStore(store)
	setStoreActive(true)
	unlockStore()

	return nil
}
