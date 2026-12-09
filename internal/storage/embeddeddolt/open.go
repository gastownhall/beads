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
	"sync"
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

// handleRegistry records when each live OpenSQL handle this process holds
// was opened, keyed by handleRegistryKey(dir). The data dir is the key — not
// the database — because it is the lock domain: every handle, whatever its
// database argument (including ""), loads and locks every database under the
// dir (the driver builds the engine over the whole directory), so a
// per-database key would miss a live database="" handle that really does
// hold the LOCK and would then blame another process for a self-wait.
//
// This is beads' bookkeeping of handles beads opened: no lock, no file, no
// engine read. It is consulted only when building a LockTimeoutError, to say
// whether this process is waiting on itself — a nested or leaked handle its
// own process can never out-wait, because the driver disables the singleton
// cache and every OpenSQL flocks the LOCK again.
var (
	handleMu    sync.Mutex
	handleOpens = make(map[string][]time.Time)
)

// registerOpenHandle records a live handle on dataDir.
func registerOpenHandle(dataDir string) {
	handleMu.Lock()
	defer handleMu.Unlock()
	handleOpens[dataDir] = append(handleOpens[dataDir], time.Now())
}

// deregisterOpenHandle forgets the oldest live handle on dataDir — handles
// serialize on the LOCK, so the one being closed is the oldest; with the
// empty (or missing) entry the key goes away entirely.
func deregisterOpenHandle(dataDir string) {
	handleMu.Lock()
	defer handleMu.Unlock()
	if handles := handleOpens[dataDir]; len(handles) > 1 {
		handleOpens[dataDir] = handles[1:]
	} else {
		delete(handleOpens, dataDir)
	}
}

// liveHandles reports how many live OpenSQL handles this process holds on
// dataDir, and for how long the oldest has been open.
func liveHandles(dataDir string) (count int, oldest time.Duration) {
	handleMu.Lock()
	defer handleMu.Unlock()
	handles := handleOpens[dataDir]
	if len(handles) == 0 {
		return 0, 0
	}
	return len(handles), time.Since(handles[0])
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
	// 5h42m read-only show. BEADS_LOCK_TIMEOUT=0 asks for one attempt with
	// no wait, passed as a StopBackOff: BackOff must stay non-nil (the
	// driver sets FailOnJournalLockTimeoutParam only when it is, and without
	// that flag Dolt degrades the open to read-only instead of failing), and
	// a zero MaxElapsedTime would mean "unlimited", the opposite of the ask.
	bound := lockWaitFromEnv()
	if bound > 0 {
		bo := backoff.NewExponentialBackOff()
		bo.MaxElapsedTime = bound
		bo.MaxInterval = 5 * time.Second
		cfg.BackOff = bo
	} else {
		cfg.BackOff = &backoff.StopBackOff{}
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

	registryKey := handleRegistryKey(dir)
	registered := false
	// closeOnce makes cleanup idempotent: the deregistration and the closes
	// run exactly once no matter how many times a caller invokes the
	// returned function, so a repeated cleanup can never double-deregister
	// a handle or re-close a connector whose second Close is only benign by
	// the driver's accident.
	var closeOnce sync.Once
	var cleanupErr error
	cleanup := func() error {
		closeOnce.Do(func() {
			if registered {
				deregisterOpenHandle(registryKey)
			}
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
			cleanupErr = errors.Join(dbErr, connErr)
		})
		return cleanupErr
	}

	waitStart := time.Now()
	if err := db.PingContext(ctx); err != nil {
		pingErr := err
		closeErr := cleanup()
		if errors.Is(pingErr, nbs.ErrDatabaseLocked) {
			// The driver returns its last retryable error verbatim; carry it
			// inside the typed error so the wait's whole story — lock, wait,
			// knob, holder — travels with the one failure every caller sees.
			// It also returns that error even when ctx cancellation ended
			// the wait, so check ctx here to tell deadline from bound.
			selfHandles, selfOldest := liveHandles(registryKey)
			cancelErr := ctx.Err()
			pingErr = &LockTimeoutError{
				DataDir:     registryKey,
				LockPath:    lockPathFor(registryKey, database),
				Waited:      time.Since(waitStart),
				Limit:       bound,
				Canceled:    cancelErr != nil,
				SelfHandles: selfHandles,
				SelfOldest:  selfOldest,
				Err:         pingErr,
				cancelErr:   cancelErr,
			}
		}
		return nil, nil, errors.Join(pingErr, closeErr)
	}
	// Only a handle that actually opened holds the lock; register after the
	// ping so a waiter still trying never counts itself as its own holder.
	// cleanup deregisters it — including on the post-ping USE/head-ref
	// failure paths below.
	registerOpenHandle(registryKey)
	registered = true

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
