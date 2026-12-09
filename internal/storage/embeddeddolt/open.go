//go:build cgo

package embeddeddolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	doltembed "github.com/dolthub/driver/v2"
	"github.com/dolthub/dolt/go/store/nbs"
)

// handleRegistryKey is the canonical name for a data dir — in the
// LockTimeoutError's paths and in the handle registry — so two spellings of
// one directory (a relative and an absolute) describe the same directory. A
// path that cannot be made absolute (no working directory) degrades to the
// cleaned spelling rather than failing the open.
func handleRegistryKey(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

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
func OpenSQL(ctx context.Context, dir, database, branch string) (*sql.DB, func() error, error) {
	dsn := buildDSN(dir, database)

	cfg, err := doltembed.ParseDSN(dsn)
	if err != nil {
		return nil, nil, err
	}

	// The lock wait is bounded (GH#8682): the driver retries a contended
	// exclusive .dolt/noms/LOCK every <=5s; with MaxElapsedTime=0 it retried
	// until ctx cancellation, and no bd command context has a deadline — the
	// 5h42m read-only show. lockWaitFromEnv is positive by construction, so
	// MaxElapsedTime never means its zero value ("unlimited").
	bound := lockWaitFromEnv()
	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = bound
	bo.MaxInterval = 5 * time.Second
	cfg.BackOff = bo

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

	waitStart := time.Now()
	if err := db.PingContext(ctx); err != nil {
		pingErr := err
		closeErr := cleanup()
		if errors.Is(pingErr, nbs.ErrDatabaseLocked) {
			// The driver returns its last retryable error verbatim; carry it
			// inside the typed error so the wait's whole story — lock, wait,
			// knob, holder — travels with the one failure every caller sees.
			key := handleRegistryKey(dir)
			pingErr = &LockTimeoutError{
				DataDir:  key,
				LockPath: lockPathFor(key, database),
				Waited:   time.Since(waitStart),
				Limit:    bound,
				Err:      pingErr,
			}
		}
		return nil, nil, errors.Join(pingErr, closeErr)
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
