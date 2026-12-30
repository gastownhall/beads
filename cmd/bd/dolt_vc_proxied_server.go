package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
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
	// author is the --author of the commits the routes make (the pre-push
	// and pre-pull commits, the post-pull recompute): proxiedCommitAuthor.
	author string
	// remoteUser is DOLT_REMOTE_USER, sent with --user to the default remote
	// only, as server mode does (DoltStore.credentialsForRemote). The
	// password never travels in the CALL: the server reads it from its own
	// environment.
	remoteUser string
	// beforeMerge is the pull's pre-merge hook, proxiedPullSchemaGuard.
	beforeMerge func(ctx context.Context, tx *sql.Tx, trackingRef string) error

	// lastPull records the remote and branch of the latest pull, for the
	// conflict route a failed pull prints.
	lastPullRemote, lastPullBranch string

	// database caches the provider's active database (SELECT DATABASE()).
	dbOnce   sync.Once
	database string
	dbErr    error
}

func newProxiedRemoteStore(provider uow.MaintenanceProvider, beadsDir string) *proxiedRemoteStore {
	return &proxiedRemoteStore{
		provider:    provider,
		beadsDir:    beadsDir,
		author:      proxiedCommitAuthor(),
		remoteUser:  os.Getenv("DOLT_REMOTE_USER"),
		beforeMerge: proxiedPullSchemaGuard,
	}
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

// userFor is the --user a transfer to remote sends: DOLT_REMOTE_USER for the
// default remote, nothing for any other, so one remote's user is never sent
// to another host.
func (s *proxiedRemoteStore) userFor(remote string) string {
	if remote == doltDefaultRemote {
		return s.remoteUser
	}
	return ""
}

// Push publishes the active branch to the default remote.
func (s *proxiedRemoteStore) Push(ctx context.Context) error {
	return s.push(ctx, doltDefaultRemote, false)
}

// ForcePush is Push with --force.
func (s *proxiedRemoteStore) ForcePush(ctx context.Context) error {
	return s.push(ctx, doltDefaultRemote, true)
}

// PushRemote publishes the active branch to a named remote.
func (s *proxiedRemoteStore) PushRemote(ctx context.Context, remote string, force bool) error {
	return s.push(ctx, remote, force)
}

// push commits what is pending and pushes the session's active branch to
// remote, on one connection.
//
// The commit is GH#5433's rule, the embedded path's: a push publishes only
// commits, so under dolt.auto-commit=batch or off a working set with pending
// rows would otherwise push nothing new and report success. On a shared
// server it also commits other clients' SQL-committed rows under this author,
// server mode's documented behavior.
//
// A failed DOLT_PUSH comes back as a *versioncontrolops.RemoteTransferError
// around versioncontrolops.Push's already-redacted error, so the
// server-environment note (proxiedTransferNote) can tell it from a failure
// before the transfer. Its text is the error's own, so the classifiers the
// command bodies run (isPushRaceErr, isDivergedHistoryErr, ...) see what they
// see on the direct routes.
func (s *proxiedRemoteStore) push(ctx context.Context, remote string, force bool) error {
	return s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := versioncontrolops.CommitPendingOnConn(ctx, conn, "bd: commit pending before push", s.author); err != nil {
			return fmt.Errorf("commit pending before push: %w", err)
		}
		branch, err := versioncontrolops.CurrentBranch(ctx, conn)
		if err != nil {
			return err
		}
		transfer := versioncontrolops.Push
		if force {
			transfer = versioncontrolops.ForcePush
		}
		if err := transfer(ctx, conn, remote, branch, s.userFor(remote)); err != nil {
			return &versioncontrolops.RemoteTransferError{Procedure: "DOLT_PUSH", Remote: remote, Err: err}
		}
		return nil
	})
}

// Pull merges the default remote into the active branch.
func (s *proxiedRemoteStore) Pull(ctx context.Context) error {
	return s.pull(ctx, doltDefaultRemote)
}

// PullRemote merges a named remote into the active branch.
func (s *proxiedRemoteStore) PullRemote(ctx context.Context, remote string) error {
	return s.pull(ctx, remote)
}

// pull is server mode's pull (DoltStore.pullFromRemoteUnchecked) on one
// pinned connection:
//
//  1. commit what is pending ("auto-commit before pull", GH#2474): Dolt
//     refuses to merge over uncommitted changes to the tables it merges;
//  2. read the branch head (preHead) before the transport;
//  3. fetch, guard, merge and settle in ONE transaction
//     (versioncontrolops.PullInTx), never the embedded autocommit merge: the
//     working set is shared with every library client of the server, and a
//     conflicted merge visible to them would wedge their commits (GH#7839).
//     A conflict the resolver declines rolls back and comes back as a
//     *versioncontrolops.MergeConflictsError. The guard
//     (proxiedPullSchemaGuard) refuses a remote whose schema is newer than
//     this database before anything merges;
//  4. verify the merge landed on this branch (ga-ivaps), whose strict
//     ancestor case is the retryable ErrPullBehindFastForwardable bd sync
//     re-pulls on;
//  5. recompute is_blocked for what the merge changed (bd-6dnrw.3): the
//     column is maintained only by local writes, so a merge of one clone's
//     closed blocker with another's new dependency leaves it wrong.
//     Skipped after a failure in 3 or 4, as the other stores skip it.
func (s *proxiedRemoteStore) pull(ctx context.Context, remote string) error {
	return s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := versioncontrolops.CommitPendingOnConn(ctx, conn, "auto-commit before pull", s.author); err != nil {
			return fmt.Errorf("failed to commit pending changes before pull: %w", err)
		}
		branch, err := versioncontrolops.CurrentBranch(ctx, conn)
		if err != nil {
			return err
		}
		s.lastPullRemote, s.lastPullBranch = remote, branch
		// An unreadable head degrades to a full recompute and a verify
		// without the moved-head fast path.
		preHead, _ := versioncontrolops.BranchHash(ctx, conn, branch)
		user := s.userFor(remote)
		if _, err := versioncontrolops.PullInTx(ctx, conn, versioncontrolops.PullParams{
			Remote: remote, Branch: branch, User: user, BeforeMerge: s.beforeMerge,
		}); err != nil {
			return err
		}
		if err := versioncontrolops.VerifyPullLanded(ctx, conn, remote, branch, user, preHead); err != nil {
			return err
		}
		if err := versioncontrolops.RecomputeBlockedAfterPullOnConn(ctx, conn, preHead, s.author); err != nil {
			return fmt.Errorf("pull succeeded but is_blocked recompute failed: %w", err)
		}
		return nil
	})
}

// GetCurrentCommit is the HEAD commit, auto-push's change detection
// (autoPushTarget).
func (s *proxiedRemoteStore) GetCurrentCommit(ctx context.Context) (string, error) {
	var hash string
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		hash, err = versioncontrolops.CurrentCommit(ctx, conn)
		return err
	})
	return hash, err
}

// GetConflicts reads the live conflicts (dolt_conflicts), bd sync's positive
// conflict check.
func (s *proxiedRemoteStore) GetConflicts(ctx context.Context) ([]storage.Conflict, error) {
	var conflicts []storage.Conflict
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		conflicts, err = versioncontrolops.GetConflicts(ctx, conn)
		return err
	})
	return conflicts, err
}

// RecomputeAllBlocked is bd sync's unconditional is_blocked repair: the full
// guarded recompute `bd recompute-blocked` runs on this route
// (runRecomputeBlockedProxiedServer), returning the rows it corrected. Its
// dirty-graph refusal is issueops.ErrBlockedRecomputeDirtyGraph, which the
// loop retries.
func (s *proxiedRemoteStore) RecomputeAllBlocked(ctx context.Context) (int, error) {
	var corrected int
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		counts, err := versioncontrolops.RecomputeAllBlockedOnConn(ctx, conn, "")
		corrected = counts.Corrected
		return err
	})
	return corrected, err
}

// DirtyGraphFingerprint is the loop's stuck-vs-busy evidence
// (issueops.DirtyGraphFingerprint).
func (s *proxiedRemoteStore) DirtyGraphFingerprint(ctx context.Context) (string, error) {
	var fingerprint string
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		fingerprint, err = issueops.DirtyGraphFingerprint(ctx, conn)
		return err
	})
	return fingerprint, err
}

// GetMergeBlockers is the loop's positive constraint-violation probe
// (storage.MergeBlockerInspector).
func (s *proxiedRemoteStore) GetMergeBlockers(ctx context.Context) (storage.MergeBlockers, error) {
	var blockers storage.MergeBlockers
	err := s.run(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		blockers, err = versioncontrolops.GetMergeBlockers(ctx, conn)
		return err
	})
	return blockers, err
}

// proxiedSyncOps is bd sync's loop over the proxied provider: the same steps
// the direct route builds (newSyncOps), with the pull's conflicts coming back
// from PullInTx's MergeConflictsError through classifyPullError, the full
// recompute, and both evidence hooks always present. It takes the store, and
// through it the provider, explicitly, so the loop can be driven in-process
// against a provider a test opened.
func proxiedSyncOps(st *proxiedRemoteStore, remote string, noPush bool) syncOps {
	ops := newSyncOps(st, remote, noPush)
	ops.recompute = st.RecomputeAllBlocked
	ops.dirtyFingerprint = st.DirtyGraphFingerprint
	ops.mergeBlockers = st.GetMergeBlockers
	return ops
}

// reportTransferFailure is the push route's afterFailure: the
// server-environment note, when it applies.
func (s *proxiedRemoteStore) reportTransferFailure(err error) {
	printProxiedTransferNote(os.Stderr, err)
}

// reportPullFailure is the pull route's afterFailure: the managed-local
// conflict route for a conflict, else the server-environment note.
func (s *proxiedRemoteStore) reportPullFailure(err error) {
	var mce *versioncontrolops.MergeConflictsError
	if errors.As(err, &mce) {
		s.printConflictRoute(os.Stderr)
		return
	}
	printProxiedTransferNote(os.Stderr, err)
}

// proxiedPullStrategyRefusal answers `bd dolt pull --strategy` on a
// proxied-server workspace: honoring it would change the flag's usage string,
// which Gas City 1.6.0 compares exactly.
const proxiedPullStrategyRefusal = "bd dolt pull --strategy is not supported in proxied-server mode in this release. " +
	"Run 'bd dolt pull' without it: a conflict the auto-resolver declines rolls the pull back, " +
	"and its message names the route that resolves it on this workspace"

// printConflictRoute names the route that resolves a declined conflict on a
// managed-local workspace. `bd conflicts` and `bd dolt pull --strategy` are
// refused in proxied-server mode, and the pull rolled the merge back, so the
// conflict has to be taken by Dolt's own pull with the proxy stopped, in the
// database's directory.
func (s *proxiedRemoteStore) printConflictRoute(w io.Writer) {
	remote, branch := s.lastPullRemote, s.lastPullBranch
	if remote == "" {
		remote = doltDefaultRemote
	}
	if branch == "" {
		branch = "main"
	}
	dir := "the database's directory under the root `bd dolt status` prints (by default .beads/dolt/<database>)"
	if d, err := s.databaseDir(context.Background()); err == nil {
		dir = remedy.PrintedValue(d)
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "The pull was rolled back: nothing was merged and the working set is unchanged.")
	fmt.Fprintln(w, "'bd conflicts' and 'bd dolt pull --strategy' are not supported in proxied-server")
	fmt.Fprintln(w, "mode. To resolve the conflict on this workspace:")
	fmt.Fprintln(w, "  1. Stop every client of this workspace (anything that runs bd here, and the")
	fmt.Fprintln(w, "     library clients connected to its proxy), then run: bd dolt stop")
	fmt.Fprintf(w, "  2. In %s, run:\n", dir)                                                            //nolint:gosec // G705: stderr, not a browser context
	fmt.Fprintf(w, "       dolt pull %s %s\n", remedy.PrintedValue(remote), remedy.PrintedValue(branch)) //nolint:gosec // G705: stderr, not a browser context
	fmt.Fprintln(w, "       dolt conflicts resolve --ours <table>    (or --theirs <table>)")
	fmt.Fprintln(w, "       dolt commit -m \"Resolve merge conflicts\"")
	fmt.Fprintln(w, "  3. Run any bd command; it restarts the proxy.")
}

// proxiedPullSchemaError is the pull's refusal to merge a remote whose schema
// is newer than this database's (proxiedPullSchemaGuard). Nothing was merged.
type proxiedPullSchemaError struct {
	TrackingRef   string
	RemoteVersion int
	LocalVersion  int
	LatestVersion int
}

func (e *proxiedPullSchemaError) Error() string {
	if e.RemoteVersion > e.LatestVersion {
		return fmt.Sprintf("pull refused, nothing was merged: the remote was migrated by a newer bd (v%d; this bd knows up to v%d): "+
			"upgrade bd, and every client of this workspace, first", e.RemoteVersion, e.LatestVersion)
	}
	return fmt.Sprintf("pull refused, nothing was merged: another clone migrated the remote to schema v%d and pushed "+
		"(this database is at v%d), and %s. To adopt the remote by hand, with nothing unpushed here: %s",
		e.RemoteVersion, e.LocalVersion, schema.ManagedLocalNoAdoptReason, schema.ManagedLocalAdoptRoute)
}

// proxiedPullSchemaGuard is the proxied pull's BeforeMerge: inside the pull's
// transaction, after the fetch, it compares the schema version the fetched
// tracking ref carries with this database's, and refuses the merge when the
// remote is ahead. Such a merge would change the schema underneath every
// library client of the server, which bd cannot see or stop (#6656), and a
// remote past this binary would leave the database at a schema this bd and
// every older client refuse (forward drift). The proxied open never adopts a
// migrated remote either (uow.WithRemoteSyncOpen), so a proxied pull takes no
// schema change at all.
//
// A remote at or behind the local version merges: that is the designated
// migrator's ordinary pull before push, and it changes no schema. So does a
// remote whose version cannot be read (no content-hash cursor at the ref,
// every pre-1.4 remote), as on the direct routes; refusing there would break
// them all. A query that fails outright refuses, which is safe: the
// transaction rolls back and nothing is merged.
//
// The version is read AS OF the fetched commit's HASH, not AS OF the
// tracking ref by name. Inside the pull's transaction an AS OF that names a
// ref (and dolt_remote_branches) resolves it from the transaction's starting
// snapshot, so it still sees the commit the ref named BEFORE this pull's
// fetch, while DOLT_HASHOF('<remote>/<branch>') and the merge see the fetched
// one (measured on dolt 2.6: after BEGIN and CALL DOLT_FETCH, AS OF
// 'remotes/origin/main' read the previous fetch's schema_migrations and AS OF
// its DOLT_HASHOF read the new one). Reading by name would let the first
// pull after another clone's migration through.
func proxiedPullSchemaGuard(ctx context.Context, tx *sql.Tx, trackingRef string) error {
	var fetched string
	if err := tx.QueryRowContext(ctx, "SELECT DOLT_HASHOF(?)", strings.TrimPrefix(trackingRef, "remotes/")).Scan(&fetched); err != nil {
		return fmt.Errorf("resolve the fetched commit of %s: %w", trackingRef, err)
	}
	remoteVersion, ok, err := schema.MigrationVersionAt(ctx, tx, fetched)
	if err != nil {
		return fmt.Errorf("read the schema version at %s (%s): %w", trackingRef, fetched, err)
	}
	if !ok {
		return nil
	}
	localVersion, err := schema.CurrentVersion(ctx, tx)
	if err != nil {
		return fmt.Errorf("read this database's schema version: %w", err)
	}
	return proxiedPullSchemaDecision(trackingRef, remoteVersion, localVersion, schema.LatestVersion())
}

// proxiedPullSchemaDecision is the guard's verdict on readable versions: merge
// (nil) unless the remote is ahead of this database.
func proxiedPullSchemaDecision(trackingRef string, remoteVersion, localVersion, latestVersion int) error {
	if remoteVersion <= localVersion {
		return nil
	}
	return &proxiedPullSchemaError{
		TrackingRef:   trackingRef,
		RemoteVersion: remoteVersion,
		LocalVersion:  localVersion,
		LatestVersion: latestVersion,
	}
}

// proxiedTransferNoteText is the server-environment note. On a proxied-server
// workspace the transfer runs in the Dolt server's process, whose environment
// is that of the bd command that started the proxy, not of this one; bd can
// send it only --user. No config key or env var changes that (Gas City's bd
// 1.5.x release contract allows no new store or remote selectors), so the
// note says where to look.
const proxiedTransferNoteText = "" +
	"Note: the transfer ran in this workspace's Dolt server process, which reads remote\n" +
	"credentials (DOLT_REMOTE_PASSWORD, cloud and git credentials) from the environment of\n" +
	"the bd command that started it, not from this one. If this is a credentials problem,\n" +
	"run 'bd dolt stop', then re-run this command from a shell that has them: the next bd\n" +
	"command starts the server with its environment. Under Gas City, bd processes do not\n" +
	"receive *TOKEN*, *SECRET*, *PASSWORD* or *CREDENTIAL* variables: use agent- or\n" +
	"file-based credentials (ssh-agent, ~/.aws profiles, git credential helpers).\n"

// proxiedTransferNote returns the server-environment note for err, or "".
// It applies only to a failure of the transfer itself (a
// *versioncontrolops.RemoteTransferError from DOLT_PUSH or DOLT_FETCH), and
// only when no specific classifier explains it: a push race, diverged
// histories, a primary-key fork, a dangling reference, a missing remote or a
// merge conflict each have guidance of their own that a credentials hint
// would only blur.
func proxiedTransferNote(err error) string {
	var transfer *versioncontrolops.RemoteTransferError
	if !errors.As(err, &transfer) {
		return ""
	}
	var mce *versioncontrolops.MergeConflictsError
	switch {
	case errors.As(err, &mce),
		isPushRaceErr(err),
		isDivergedHistoryErr(err),
		isAncestorPKMismatchErr(err),
		isRemoteDanglingReferenceErr(err),
		isNoRemoteConfiguredErr(err):
		return ""
	}
	return proxiedTransferNoteText
}

// printProxiedTransferNote prints proxiedTransferNote(err), when there is one,
// after a blank line.
func printProxiedTransferNote(w io.Writer, err error) {
	if note := proxiedTransferNote(err); note != "" {
		fmt.Fprint(w, "\n"+note)
	}
}

// The command bodies reach the adapter through these interfaces; the
// assertions keep a signature drift a compile error.
var (
	_ doltPushStore         = (*proxiedRemoteStore)(nil)
	_ doltPullStore         = (*proxiedRemoteStore)(nil)
	_ syncStore             = (*proxiedRemoteStore)(nil)
	_ autoPushTarget        = (*proxiedRemoteStore)(nil)
	_ remoteLister          = (*proxiedRemoteStore)(nil)
	_ gitOriginAdoptStore   = (*proxiedRemoteStore)(nil)
	_ doltRemoteAddStore    = (*proxiedRemoteStore)(nil)
	_ persistedRemoteProber = (*proxiedRemoteStore)(nil)
	_ storage.HeadHasher    = (*proxiedRemoteStore)(nil)
)
