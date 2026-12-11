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
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/dolthub/dolt/go/store/nbs"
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
// The open waits for the database lock (.dolt/noms/LOCK) at most
// BEADS_LOCK_TIMEOUT (default 60s) and then fails with a *LockTimeoutError.
// Each handle locks every database under dir, whatever database it selects,
// so a second handle on dir in the same process waits for the first one's
// cleanup.
func OpenSQL(ctx context.Context, dir, database, branch string) (*sql.DB, func() error, error) {
	dsn := buildDSN(dir, database)

	cfg, err := doltembed.ParseDSN(dsn)
	if err != nil {
		return nil, nil, err
	}

	// The driver retries a locked database (nbs.ErrDatabaseLocked) until
	// this backoff stops or ctx is done. Every bd command context lacks a
	// deadline, so the backoff itself must stop: an unbounded wait here is
	// how one stuck command held every other caller off for hours (GH#8682).
	// The driver resets the backoff per open, so the bound applies to each
	// OpenSQL call; a shorter caller deadline still ends the wait first.
	// Never set MaxElapsedTime to 0: in this backoff that means "unlimited".
	// A zero bound is one attempt instead, through StopBackOff; BackOff must
	// stay non-nil either way, or the driver silently falls back to a
	// read-only open of a locked database instead of failing.
	limit := lockWaitFromEnv()
	if limit <= 0 {
		cfg.BackOff = &backoff.StopBackOff{}
	} else {
		bo := backoff.NewExponentialBackOff()
		bo.MaxElapsedTime = limit
		bo.MaxInterval = 5 * time.Second
		cfg.BackOff = bo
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

	// cleanup runs its body exactly once, however many times a caller
	// invokes it: a repeated or stale cleanup returns the first result and
	// never releases the handle's registry entry twice or re-closes a
	// connector whose second Close is benign only by the driver's accident.
	var (
		closeOnce sync.Once
		closeErr  error
		release   func() // set once the handle is registered
	)
	cleanup := func() error {
		closeOnce.Do(func() {
			if release != nil {
				release()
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
			closeErr = errors.Join(dbErr, connErr)
		})
		return closeErr
	}

	// The driver opens the engine, and so takes the LOCK, on first use.
	start := time.Now()
	dataDir := absDataDir(dir)
	if err := db.PingContext(ctx); err != nil {
		if errors.Is(err, nbs.ErrDatabaseLocked) {
			// Measure the wait before counting this process's handles, so a
			// handle that predates the wait is never younger than the wait
			// (LockTimeoutError.waitedOnSelf compares the two).
			waited := time.Since(start)
			selfHandles, selfOldest := openHandles.snapshot(dataDir)
			err = &LockTimeoutError{
				DataDir:  dataDir,
				LockPath: lockPathFor(dataDir, database, err),
				Waited:   waited,
				Limit:    limit,
				// The driver returns its last open error even when ctx
				// ended the wait, so check ctx here.
				Canceled:    ctx.Err() != nil,
				ctxErr:      ctx.Err(),
				Pid:         os.Getpid(),
				SelfHandles: selfHandles,
				SelfOldest:  selfOldest,
				Err:         err,
			}
		}
		return nil, nil, errors.Join(err, cleanup())
	}

	// The handle now holds the LOCK of every database under dataDir. Count it
	// until its cleanup runs (once, however often cleanup is called), so a
	// later open in this process that times out can say it waited on itself.
	release = openHandles.register(dataDir)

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

// handleRegistry counts the OpenSQL handles this process holds, per data
// directory, with each handle's open time. It is bd's own bookkeeping of
// handles bd opened: it takes no lock and reads no file or engine state, and
// it is read only to explain a LockTimeoutError.
type handleRegistry struct {
	mu     sync.Mutex
	nextID uint64
	byDir  map[string]map[uint64]time.Time
}

var openHandles = &handleRegistry{byDir: map[string]map[uint64]time.Time{}}

// register records a live handle on dataDir and returns its release, which
// removes it exactly once.
func (r *handleRegistry) register(dataDir string) func() {
	r.mu.Lock()
	r.nextID++
	id := r.nextID
	handles := r.byDir[dataDir]
	if handles == nil {
		handles = map[uint64]time.Time{}
		r.byDir[dataDir] = handles
	}
	handles[id] = time.Now()
	r.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.byDir[dataDir], id)
			if len(r.byDir[dataDir]) == 0 {
				delete(r.byDir, dataDir)
			}
		})
	}
}

// snapshot returns how many live handles this process holds on dataDir and
// the age of the oldest.
func (r *handleRegistry) snapshot(dataDir string) (count int, oldest time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, opened := range r.byDir[dataDir] {
		count++
		if age := now.Sub(opened); age > oldest {
			oldest = age
		}
	}
	return count, oldest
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
