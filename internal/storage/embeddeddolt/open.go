//go:build cgo

package embeddeddolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	doltembed "github.com/dolthub/driver/v2"
)

// validIdentifier matches safe SQL identifiers (letters, digits, underscores).
// Hyphens are excluded because database names are interpolated into system
// variable identifiers (@@<db>_head_ref) where hyphens are invalid.
var validIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

const (
	commitName  = "beads"
	commitEmail = "beads@local"
)

// OpenSQL opens an embedded Dolt database at dir. The returned cleanup
// function closes both the *sql.DB and the underlying connector.
//
// The open retries while another process holds the database's lock, until
// ctx is done: a store that can write must have the lock.
func OpenSQL(ctx context.Context, dir, database, branch string) (*sql.DB, func() error, error) {
	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = 0 // wait until ctx cancellation
	bo.MaxInterval = 5 * time.Second
	return openSQL(ctx, dir, database, branch, bo)
}

// openSQLReadOnly opens an embedded Dolt database for a store that never
// writes (OpenReadOnly, OpenForPreviewCommand). It installs no BackOff, so
// Dolt's own busy-lock handling stays on: when another process holds the
// database's lock, Dolt waits its lockFileTimeout (100 ms) and then opens the
// database read-only without the lock, instead of queueing behind the holder.
// An uncontended open still takes the lock as before. On Windows it opens
// exactly as OpenSQL does and waits for the lock (see lockFreeReadOnlyOpen).
func openSQLReadOnly(ctx context.Context, dir, database, branch string) (*sql.DB, func() error, error) {
	if !lockFreeReadOnlyOpen(runtime.GOOS) {
		return OpenSQL(ctx, dir, database, branch)
	}
	return openSQL(ctx, dir, database, branch, nil)
}

// openSQL is OpenSQL and openSQLReadOnly's shared body. bo is the driver's
// lock-retry BackOff. Any non-nil bo, including backoff.StopBackOff or one
// with no time budget, makes dolthub/driver set FailOnJournalLockTimeoutParam,
// which turns off Dolt's read-only fallback and makes a busy lock an error.
// So a store that can write always passes a non-nil bo, and only the
// read-only opener passes nil.
func openSQL(ctx context.Context, dir, database, branch string, bo backoff.BackOff) (*sql.DB, func() error, error) {
	dsn := buildDSN(dir, database)

	cfg, err := doltembed.ParseDSN(dsn)
	if err != nil {
		return nil, nil, err
	}
	if bo != nil {
		cfg.BackOff = bo
	}

	// GH#8819: refuse, naming HOME or DOLT_ROOT_PATH, before the engine
	// would silently open with no databases.
	if err := checkDoltRoot(dir); err != nil {
		return nil, nil, err
	}

	connector, err := doltembed.NewConnector(cfg)
	if err != nil {
		return nil, nil, err
	}

	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)

	cleanup := func() error {
		dbErr := db.Close()
		connErr := connector.Close()
		// connector.Close → engine.Close → BackgroundThreads.Shutdown
		// always returns context.Canceled because Shutdown cancels its
		// own parent context then returns parentCtx.Err().  This is
		// a spurious error from a clean shutdown; filter it from each
		// result individually so real close errors are still surfaced.
		if errors.Is(dbErr, context.Canceled) {
			dbErr = nil
		}
		if errors.Is(connErr, context.Canceled) {
			connErr = nil
		}
		return errors.Join(dbErr, connErr)
	}

	if err := db.PingContext(ctx); err != nil {
		return nil, nil, errors.Join(err, cleanup())
	}

	if strings.TrimSpace(database) != "" {
		if !validIdentifier.MatchString(database) {
			msg := fmt.Sprintf("invalid database name: %q", database)
			if strings.ContainsRune(database, '-') {
				msg += "; hyphens are not allowed in embedded mode — replace with underscores in .beads/metadata.json dolt_database field, or run 'bd doctor'"
			}
			return nil, nil, errors.Join(errors.New(msg), cleanup())
		}
		if _, err := db.ExecContext(ctx, "USE `"+database+"`"); err != nil {
			return nil, nil, errors.Join(err, cleanup())
		}
		if strings.TrimSpace(branch) != "" {
			if _, err := db.ExecContext(ctx, fmt.Sprintf("SET @@%s_head_ref = %s", database, sqlStringLiteral(branch))); err != nil {
				return nil, nil, errors.Join(err, cleanup())
			}
		}
	}

	return db, cleanup, nil
}

func buildDSN(dir, database string) string {
	v := url.Values{}
	v.Set(doltembed.CommitNameParam, commitName)
	v.Set(doltembed.CommitEmailParam, commitEmail)
	v.Set(doltembed.MultiStatementsParam, "true")
	if strings.TrimSpace(database) != "" {
		v.Set(doltembed.DatabaseParam, database)
	}
	// Build the DSN string manually instead of using url.URL.String(),
	// which percent-encodes the path (spaces → %20). The embedded Dolt
	// driver's ParseDataSource strips the "file://" prefix and uses the
	// remainder as a literal filesystem path, so encoding breaks paths
	// that contain spaces. See #2920.
	path := dir
	if os.PathSeparator == '\\' {
		path = strings.ReplaceAll(path, `\`, `/`)
	}
	return "file://" + path + "?" + v.Encode()
}

func sqlStringLiteral(s string) string {
	return "'" + strings.ReplaceAll(strings.TrimSpace(s), "'", "''") + "'"
}
