package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// Dolt version control over the proxied-server provider: `bd dolt push`,
// `bd dolt pull`, `bd dolt remote add|list` and `bd sync` on a managed-local
// workspace (gastownhall/beads#7913).
//
// Like `bd backup` (backup_proxied_server.go) none of this needed proxy work.
// CALL DOLT_PUSH, DOLT_FETCH, DOLT_MERGE and DOLT_REMOTE are SQL procedures,
// and RunNonTx hands out a pinned connection with no read deadline whose
// activity keeps the proxy's idle reaper from arming, so a transfer that takes
// minutes is safe from both.
//
// What these routes do NOT do is re-implement the commands. The command bodies
// in dolt.go and sync.go (the no-remote exit-0 gate, the git-origin adoption
// consent, the guidance printers, runSyncLoop) take narrow interfaces, and
// proxiedRemoteStore implements them over the pinned connection. The routes
// differ from the direct ones only where the topology makes them: the pull
// runs fetch, merge and settle in one transaction (versioncontrolops.PullInTx)
// because the working set is shared with every library client of the server,
// it refuses a remote whose schema is newer than the local database
// (proxiedPullSchemaGuard), and a failed transfer says whose environment it
// ran in (proxiedTransferNote).
//
// The topology policy (honored on managed-local, refused by design elsewhere)
// lives in the capability registry, which the pre-provider gate enforces.
// requireHonoredProxiedPath repeats it at the route, as
// requireLocalProxiedBackup does, so a route that trusted the gate cannot be
// reached from RunE on a server bd does not own.

// requireHonoredProxiedPath re-checks the registry row for path on this
// workspace's proxied topology and returns the typed refusal the gate would
// have returned when it is not honored there.
func requireHonoredProxiedPath(path string) error {
	row, ok := LookupCapabilityRow(path, "")
	if !ok {
		// Unreachable: TestProxyCapabilityRegistryCoversCommandTree fails the
		// build for a command path with no row. Refuse rather than guess.
		return HandleErrorRespectJSON("%s has no proxied-server capability row", path)
	}
	rule := row.ruleFor(resolveProxiedTopology(beads.FindBeadsDir()))
	if rule.Outcome == ProxyOutcomeHonored {
		return nil
	}
	return HandleProxyCapabilityError(proxyCapabilityErrorFor(rule))
}

// proxiedMaintenanceProvider is the provider's non-transactional seam, or an
// already-reported error (see runProxiedNonTx).
func proxiedMaintenanceProvider() (uow.MaintenanceProvider, error) {
	if uowProvider == nil {
		return nil, HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	mp, ok := uowProvider.(uow.MaintenanceProvider)
	if !ok {
		// The %T is the whole diagnostic: every wrapper in the proxied chain
		// forwards RunNonTx with a compile-time assertion, so reaching this
		// means a new decorator dropped it, and its type names the culprit.
		return nil, HandleErrorRespectJSON("proxied-server provider %T does not support maintenance operations", uowProvider)
	}
	return mp, nil
}

// newProxiedRemoteStoreForCommand is the route's entry: the registry re-check
// for path, then the adapter over this command's provider. Its error is
// already reported.
func newProxiedRemoteStoreForCommand(path string) (*proxiedRemoteStore, error) {
	if err := requireHonoredProxiedPath(path); err != nil {
		return nil, err
	}
	mp, err := proxiedMaintenanceProvider()
	if err != nil {
		return nil, err
	}
	return newProxiedRemoteStore(mp, beads.FindBeadsDir()), nil
}

// proxiedRemoteStore is the store surface the version-control command bodies
// drive (remoteLister, gitOriginAdoptStore, doltRemoteAddStore, the HEAD-hash
// reader of the dangling-reference guidance), over a proxied-server provider's
// pinned maintenance connection. Each method runs on a connection of its own;
// a multi-step operation (a pull) runs all of its steps on one.
//
// It is built only for a managed-local workspace (the registry rows it serves
// are honored nowhere else), whose Dolt server is bd's own and serves the
// whole proxied root. That is what makes PersistedRemoteInfos' reading of
// <root>/<database>/.dolt/repo_state.json the server's own record, so the
// GH#2118 cold-start veto in hasConfiguredRemote and ensureDoltRemote applies
// here as it does in server mode.
type proxiedRemoteStore struct {
	provider uow.MaintenanceProvider
	// beadsDir locates the proxied root (resolveProxiedServerRootPath).
	beadsDir string

	// database caches the provider's active database (SELECT DATABASE()).
	dbOnce   sync.Once
	database string
	dbErr    error
}

func newProxiedRemoteStore(provider uow.MaintenanceProvider, beadsDir string) *proxiedRemoteStore {
	return &proxiedRemoteStore{provider: provider, beadsDir: beadsDir}
}

func (s *proxiedRemoteStore) run(ctx context.Context, fn func(ctx context.Context, conn *sql.Conn) error) error {
	return s.provider.RunNonTx(ctx, fn)
}

// ListRemotes lists the remotes the server has registered (dolt_remotes).
func (s *proxiedRemoteStore) ListRemotes(ctx context.Context) ([]storage.RemoteInfo, error) {
	var remotes []storage.RemoteInfo
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		remotes, err = versioncontrolops.ListRemotes(ctx, conn)
		return err
	})
	return remotes, err
}

// AddRemote registers name on the server (CALL DOLT_REMOTE('add', ...)). On
// managed-local the server is this workspace's alone, so its remotes are this
// workspace's.
func (s *proxiedRemoteStore) AddRemote(ctx context.Context, name, url string) error {
	return s.AddRemoteWithRef(ctx, name, url, "")
}

// AddRemoteWithRef is AddRemote for a git-backed remote whose Dolt data lives
// on the git ref ref; an empty ref is AddRemote.
func (s *proxiedRemoteStore) AddRemoteWithRef(ctx context.Context, name, url, ref string) error {
	return s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return versioncontrolops.AddRemote(ctx, conn, name, url, ref)
	})
}

// RemoveRemote removes name from the server's remotes.
func (s *proxiedRemoteStore) RemoveRemote(ctx context.Context, name string) error {
	return s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return versioncontrolops.RemoveRemote(ctx, conn, name)
	})
}

// GetHeadHashes implements storage.HeadHasher for the dangling-reference
// guidance (readHeadHashes).
func (s *proxiedRemoteStore) GetHeadHashes(ctx context.Context) (commit, root string, err error) {
	err = s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		commit, root, err = versioncontrolops.HeadHashes(ctx, conn)
		return err
	})
	return commit, root, err
}

// PersistedRemoteInfos returns the remotes recorded on disk for the served
// database, <proxied root>/<database>/.dolt/repo_state.json, for the GH#2118
// cold-start window (persistedRemoteInfosFor). nil when the directory cannot
// be resolved or read: callers consult it only after a successful, empty
// listing, so an unreadable record must not read as evidence either way.
func (s *proxiedRemoteStore) PersistedRemoteInfos() []storage.RemoteInfo {
	dir, err := s.databaseDir(context.Background())
	if err != nil {
		debug.Logf("proxied remotes: cannot locate the database directory: %v\n", err)
		return nil
	}
	remotes, err := doltutil.PersistedRemotes(dir)
	if err != nil {
		debug.Logf("proxied remotes: %v\n", err)
		return nil
	}
	return remotes
}

// HasPersistedRemote implements persistedRemoteProber over
// PersistedRemoteInfos, as DoltStore's does.
func (s *proxiedRemoteStore) HasPersistedRemote() bool {
	return len(s.PersistedRemoteInfos()) > 0
}

// activeDatabase is the database the provider opened, asked of the server as
// proxiedActiveDatabase does, and cached.
func (s *proxiedRemoteStore) activeDatabase(ctx context.Context) (string, error) {
	s.dbOnce.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		s.dbErr = s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
			var name sql.NullString
			if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&name); err != nil {
				return fmt.Errorf("resolve active database: %w", err)
			}
			if !name.Valid || name.String == "" {
				return fmt.Errorf("the proxied connection has no database selected")
			}
			s.database = name.String
			return nil
		})
	})
	return s.database, s.dbErr
}

// databaseDir is the served database's directory, <proxied root>/<database>.
func (s *proxiedRemoteStore) databaseDir(ctx context.Context) (string, error) {
	if s.beadsDir == "" {
		return "", fmt.Errorf("no active beads workspace")
	}
	root, err := resolveProxiedServerRootPath(s.beadsDir)
	if err != nil {
		return "", err
	}
	database, err := s.activeDatabase(ctx)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, database), nil
}

// The command bodies reach the adapter through these interfaces; the
// assertions keep a signature drift a compile error.
var (
	_ remoteLister          = (*proxiedRemoteStore)(nil)
	_ gitOriginAdoptStore   = (*proxiedRemoteStore)(nil)
	_ doltRemoteAddStore    = (*proxiedRemoteStore)(nil)
	_ persistedRemoteProber = (*proxiedRemoteStore)(nil)
	_ storage.HeadHasher    = (*proxiedRemoteStore)(nil)
)
