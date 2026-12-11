package dolt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// federationStagingBranchPrefix identifies temporary filtered-push branches.
// Each operation appends a UUID so concurrent pushes cannot collide.
const federationStagingBranchPrefix = "__federation_push_staging_"

// federationStagingCleanupTimeout bounds best-effort cleanup after the caller
// has canceled or its deadline has expired.
const federationStagingCleanupTimeout = 30 * time.Second

// FederatedStorage implementation for DoltStore
// These methods enable peer-to-peer synchronization between workspaces.

// PushTo pushes commits to a specific peer remote.
// If credentials are stored for this peer, they are used automatically.
// For git-protocol remotes, uses CLI `dolt push` to avoid MySQL connection timeouts.
func (s *DoltStore) PushTo(ctx context.Context, peer string) error {
	return s.pushRefToPeer(ctx, peer, s.branch)
}

// pushRefToPeer pushes a specific refspec to a peer remote. The refspec can be
// a simple branch name ("main") or a mapping ("staging:main").
func (s *DoltStore) pushRefToPeer(ctx context.Context, peer string, refspec string) error {
	if useCLI, err := s.prepareCLIRouteForPeerGitProtocol(ctx, peer); err != nil {
		return err
	} else if useCLI {
		return s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
			return s.pushRefToPeerOnRoute(ctx, peer, refspec, true, creds)
		})
	}
	return s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
		useCLI, err := s.prepareCLIRouteForPeerCredentials(ctx, peer, creds)
		if err != nil {
			return err
		}
		return s.pushRefToPeerOnRoute(ctx, peer, refspec, useCLI, creds)
	})
}

// pushRefToPeerOnRoute pushes refspec to peer through the dolt CLI or CALL
// DOLT_PUSH, as pushRefToPeer chose. First, as pushToRemote, it never
// publishes a merge of two unrelated histories (GH#8733): a "src:dst"
// refspec publishes src as the peer's dst, so the check fetches the peer's
// dst over the same route and checks the commits in src it lacks. A failed
// push gets the DOLT_PUSH server-environment note (withServerEnvNote); the
// check's fetch never fails the push, so it gets none.
func (s *DoltStore) pushRefToPeerOnRoute(ctx context.Context, peer, refspec string, useCLI bool, creds *remoteCredentials) error {
	// Snapshot bd's environment before withEnvCredentials sets the
	// credential pair process-wide (the check's fetch, then the push), so
	// the note names what bd holds.
	env := os.Environ()
	src, dst := refspec, refspec
	if i := strings.Index(refspec, ":"); i >= 0 {
		src, dst = refspec[:i], refspec[i+1:]
	}
	if err := versioncontrolops.CheckOutgoing(ctx, s.db, src, peer+"/"+dst, func() error {
		if useCLI {
			return s.doltCLIFetchRef(ctx, "fetch from peer "+peer, peer, dst, creds)
		}
		return withEnvCredentials(creds, func() error {
			return s.execWithLongTimeout(ctx, "CALL DOLT_FETCH(?, ?)", peer, dst)
		})
	}); err != nil {
		return err
	}
	if useCLI {
		return s.withServerEnvNote(ctx, "DOLT_PUSH", peer, creds, env, s.doltCLIPushRefToPeer(ctx, peer, refspec, creds))
	}
	return s.withServerEnvNote(ctx, "DOLT_PUSH", peer, nil, env, withEnvCredentials(creds, func() error {
		if err := s.execWithLongTimeout(ctx, "CALL DOLT_PUSH(?, ?)", peer, refspec); err != nil {
			return fmt.Errorf("failed to push to peer %s: %w", peer, err)
		}
		return nil
	}))
}

// PullFrom pulls changes from a specific peer remote.
// If credentials are stored for this peer, they are used automatically.
// For git-protocol remotes, uses CLI `dolt fetch` to avoid MySQL connection
// timeouts. Every route fetches and merges <peer>/<branch> (bd-e2q8zs).
// Returns any merge conflicts if present.
func (s *DoltStore) PullFrom(ctx context.Context, peer string) ([]storage.Conflict, error) {
	var conflicts []storage.Conflict
	err := s.withCircuitWrite(ctx, func(ctx context.Context) error {
		var err error
		conflicts, err = s.pullFromPeer(ctx, peer)
		return err
	})
	return conflicts, err
}

func (s *DoltStore) pullFromPeer(ctx context.Context, peer string) ([]storage.Conflict, error) {
	// GH#2474: Auto-commit pending changes before pull to prevent
	// "cannot merge with uncommitted changes" errors.
	if !s.readOnly {
		if err := s.commitBeforePull(ctx, "auto-commit before pull"); err != nil {
			if !isDoltNothingToCommit(err) {
				return nil, fmt.Errorf("failed to commit pending changes before pull: %w", err)
			}
		}
	}

	// bd-6dnrw.3: pre-pull HEAD for the post-merge is_blocked recompute; an
	// unreadable HEAD degrades to a full recompute.
	preHead := ""
	if !s.readOnly {
		if h, err := s.GetCurrentCommit(ctx); err == nil {
			preHead = h
		}
	}

	// bd-578h9.3: every peer-pull route funnels through the same settle
	// machinery as the default-remote pull (pullTransport): the CLI routes
	// through finishCLIPull, the SQL route through pullWithAutoResolve. A bare
	// peer pull used to leave non-convergent merges behind — an FK
	// delete-vs-insert divergence rolls the merge back with nothing in
	// dolt_conflicts, and mixed-vintage schema_migrations rows conflict on
	// every retry.
	var conflicts []storage.Conflict
	var err error
	if useCLI, routeErr := s.prepareCLIRouteForPeerGitProtocol(ctx, peer); routeErr != nil {
		return nil, routeErr
	} else if useCLI {
		err = s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
			pullErr := s.finishCLIPull(ctx, s.doltCLIPullFromPeer(ctx, peer, creds))
			return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, creds, os.Environ(), s.peerPullOutcome(ctx, peer, pullErr, &conflicts))
		})
		return s.finishPeerPull(ctx, conflicts, err, preHead)
	}
	err = s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
		// Credential CLI routing: mirrors git-protocol peer pull path.
		if useCLI, err := s.prepareCLIRouteForPeerCredentials(ctx, peer, creds); err != nil {
			return err
		} else if useCLI {
			pullErr := s.finishCLIPull(ctx, s.doltCLIPullFromPeer(ctx, peer, creds))
			return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, creds, os.Environ(), s.peerPullOutcome(ctx, peer, pullErr, &conflicts))
		}
		// Snapshot bd's environment before withEnvCredentials sets the
		// credential pair process-wide, so the note names what bd holds.
		env := os.Environ()
		return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, nil, env, withEnvCredentials(creds, func() error {
			pullErr := s.pullWithAutoResolve(ctx, peer, "")
			return s.peerPullOutcome(ctx, peer, pullErr, &conflicts)
		}))
	})
	return s.finishPeerPull(ctx, conflicts, err, preHead)
}

// peerPullOutcome converts a settled peer pull's result into PullFrom's
// contract: conflicts the settle machinery could not auto-resolve are returned
// as data for the caller, anything else stays an error. The SQL route rolls
// the conflicted merge back before returning, so its conflicts arrive only via
// MergeConflictsError, captured pre-rollback (bd-578h9.15); the CLI route's
// merge (mergeTrackingRefAfterCLIFetch) commits its conflicts to the working
// set, where GetConflicts still sees them.
func (s *DoltStore) peerPullOutcome(ctx context.Context, peer string, pullErr error, conflicts *[]storage.Conflict) error {
	if pullErr == nil {
		return nil
	}
	var mce *versioncontrolops.MergeConflictsError
	if errors.As(pullErr, &mce) {
		*conflicts = mce.Conflicts
		return nil
	}
	if c, conflictErr := s.GetConflicts(ctx); conflictErr == nil && len(c) > 0 {
		*conflicts = c
		return nil
	}
	return fmt.Errorf("failed to pull from peer %s: %w", peer, pullErr)
}

// finishPeerPull runs the post-merge is_blocked recompute (bd-6dnrw.3) after a
// successful, conflict-free peer pull and passes the pull result through
// otherwise. Conflicted pulls skip the recompute: the caller resolves the
// conflicts first, and the next sync picks the rows up.
func (s *DoltStore) finishPeerPull(ctx context.Context, conflicts []storage.Conflict, pullErr error, preHead string) ([]storage.Conflict, error) {
	if pullErr != nil || len(conflicts) > 0 || s.readOnly {
		return conflicts, pullErr
	}
	if err := s.recomputeBlockedAfterPull(ctx, preHead); err != nil {
		return conflicts, fmt.Errorf("pull succeeded but is_blocked recompute failed: %w", err)
	}
	return conflicts, nil
}

// Fetch fetches refs from a peer without merging.
// If credentials are stored for this peer, they are used automatically.
// For git-protocol remotes, uses CLI `dolt fetch` to avoid MySQL connection timeouts.
func (s *DoltStore) Fetch(ctx context.Context, peer string) error {
	if useCLI, err := s.prepareCLIRouteForPeerGitProtocol(ctx, peer); err != nil {
		return err
	} else if useCLI {
		return s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
			return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, creds, os.Environ(), s.doltCLIFetchFromPeer(ctx, peer, creds))
		})
	}
	return s.withPeerCredentials(ctx, peer, func(creds *remoteCredentials) error {
		// Credential CLI routing: route fetch through CLI subprocess.
		if useCLI, err := s.prepareCLIRouteForPeerCredentials(ctx, peer, creds); err != nil {
			return err
		} else if useCLI {
			return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, creds, os.Environ(), s.doltCLIFetchFromPeer(ctx, peer, creds))
		}
		// Snapshot bd's environment before withEnvCredentials sets the
		// credential pair process-wide, so the note names what bd holds.
		env := os.Environ()
		return s.withServerEnvNote(ctx, "DOLT_FETCH", peer, nil, env, withEnvCredentials(creds, func() error {
			if err := s.execWithLongTimeout(ctx, "CALL DOLT_FETCH(?)", peer); err != nil {
				return fmt.Errorf("failed to fetch from peer %s: %w", peer, err)
			}
			return nil
		}))
	})
}

// ListRemotes returns configured remote names and URLs.
func (s *DoltStore) ListRemotes(ctx context.Context) ([]storage.RemoteInfo, error) {
	return versioncontrolops.ListRemotes(ctx, s.db)
}

// hasPersistedCLIRemote reports whether a Dolt remote is persisted on disk in
// .dolt/repo_state.json — in the database CLI directory (CLIDir) or the dolt
// server root (Path, per GH#2118). A freshly (auto-)started sql-server can
// report an empty dolt_remotes table at store open even though remotes are
// persisted on disk. The #4259 remote-migrate gate therefore consults this
// directly so a cold-start open cannot miss the remote and migrate the shared
// database in place.
//
// Unlike HasPersistedRemote, it reads those directories whatever server the
// store dials: for this gate a remote recorded there is a reason for caution,
// not a claim about the server's remotes that a caller acts on.
//
// The probe reads repo_state.json itself (no dolt CLI subprocess), so a
// missing dolt binary can no longer disable the gate. A directory that is not
// a dolt repository is a definite "no remote here"; a read/parse failure still
// fails open (migration is not wedged on unrelated corruption) but is logged,
// never swallowed (bd-6dnrw.33).
func (s *DoltStore) hasPersistedCLIRemote() bool {
	_, remotes := s.persistedRemotesOnDisk()
	return len(remotes) > 0
}

// HasPersistedRemote is the exported on-disk probe for callers that must not
// trust an empty dolt_remotes table at cold start: the push/pull "no remote
// configured" exit-0 skip (bd-578h9.10). Like PersistedRemoteInfos, it counts
// only remotes recorded where the workspace's Dolt root is proven served by
// the server bd dials.
func (s *DoltStore) HasPersistedRemote() bool {
	return len(s.PersistedRemoteInfos()) > 0
}

// PersistedRemoteInfos returns the remotes persisted on disk in
// .dolt/repo_state.json — names AND urls — searching the same directories in
// the same order as HasPersistedRemote: the database CLI directory first,
// then the dolt server root (GH#2118). The first directory that yields any
// remotes wins, mirroring HasPersistedRemote's first-hit semantics.
//
// Callers in the GH#2118 cold-start window use this to RECOVER the invisible
// remote rather than merely detect it: a freshly (auto-)started sql-server
// can report an empty dolt_remotes even though the remote is persisted on
// disk (wy-6k7f7). That listing, not the state file, is the set of remotes
// the server pushes and pulls with: the server reads the file only when it
// loads the database, so a remote recorded only there stays out of every
// SQL operation until a restart or a SQL add. `bd dolt remote add` makes
// that add for a recorded remote whose URL matches, with its recorded URL
// and git ref, unless the record carries parameters SQL cannot set
// (RemoteInfo.CLIOnlyParams), and still asks before replacing a differing
// one. Other callers, `bd config apply` among them, take the recorded
// remote as configured without registering it. Read/parse failures are
// logged and skipped, matching the old HasPersistedRemote behavior — callers
// only consult this after a SUCCESSFUL (empty) ListRemotes, so a read
// failure here never masquerades as evidence.
//
// Those are the server's remotes only where the workspace's Dolt root is
// proven served by the server bd dials (cliDirServesServer). Elsewhere, as
// for a server bd does not run or a copy no live server on the dialed port
// serves, a database there is at best a copy whose remotes say nothing about
// the server's, so none are returned: a copy that lists origin must not make
// `bd dolt remote add` or `bd config apply` take the remote as already
// configured on a server that lists none. LeftoverRemotes returns such a
// copy's remotes instead.
func (s *DoltStore) PersistedRemoteInfos() []storage.RemoteInfo {
	if !s.cliDirServesServer() {
		return nil
	}
	_, remotes := s.persistedRemotesOnDisk()
	return remotes
}

// LeftoverRemotes returns the remotes PersistedRemoteInfos leaves out, those
// recorded where the workspace's Dolt root is not proven served by the
// server bd dials (cliDirServesServer), and the directory that records them;
// none where it is. They are not the server's remotes, but they are the
// remotes the operator set up, such as the origin of the clone bd init
// --server --remote leaves for a gateway: a server that lists no remote
// beside them is not a workspace without one, so the push/pull no-remote
// decision (hasConfiguredRemote in cmd/bd) names them and the command that
// adds each on the server instead of reporting that no remote is configured.
func (s *DoltStore) LeftoverRemotes() (string, []storage.RemoteInfo) {
	if s.cliDirServesServer() {
		return "", nil
	}
	return s.persistedRemotesOnDisk()
}

// persistedRemotesOnDisk is PersistedRemoteInfos for any server: the remotes
// recorded in the database CLI directory, else in the dolt server root, and
// the directory that records them.
func (s *DoltStore) persistedRemotesOnDisk() (string, []storage.RemoteInfo) {
	cliDir := s.CLIDir()
	dirs := []string{cliDir}
	if s.dbPath != "" && s.dbPath != cliDir {
		dirs = append(dirs, s.dbPath)
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		remotes, err := doltutil.PersistedRemotes(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: remote-migrate gate could not inspect %s for persisted remotes (assuming none): %v\n",
				dir, err)
			continue
		}
		if len(remotes) > 0 {
			return dir, remotes
		}
	}
	return "", nil
}

// RemoveRemote removes a configured remote.
func (s *DoltStore) RemoveRemote(ctx context.Context, name string) error {
	return versioncontrolops.RemoveRemote(ctx, s.db, name)
}

// SyncStatus returns the sync status with a peer.
func (s *DoltStore) SyncStatus(ctx context.Context, peer string) (*storage.SyncStatus, error) {
	status := &storage.SyncStatus{
		Peer: peer,
	}

	// Get ahead/behind counts by comparing refs.
	// This requires the peer to have been fetched first.
	// Dolt's AS OF requires a literal ref: bind parameters (even inside CONCAT)
	// fail server-side with `unbound variable "v1" in query`, so validate the
	// ref and interpolate it (same pattern as embeddeddolt SyncStatus).
	remoteRef := peer + "/" + s.branch
	if err := issueops.ValidateRef(remoteRef); err != nil {
		status.LocalAhead = -1
		status.LocalBehind = -1
	} else {
		//nolint:gosec // G201: remoteRef is validated by issueops.ValidateRef above — AS OF requires a literal
		query := fmt.Sprintf(`
			SELECT
				(SELECT COUNT(*) FROM dolt_log WHERE commit_hash NOT IN
					(SELECT commit_hash FROM dolt_log AS OF '%s')) as ahead,
				(SELECT COUNT(*) FROM dolt_log AS OF '%s' WHERE commit_hash NOT IN
					(SELECT commit_hash FROM dolt_log)) as behind
		`, remoteRef, remoteRef)
		if err := s.db.QueryRowContext(ctx, query).
			Scan(&status.LocalAhead, &status.LocalBehind); err != nil {
			// If we can't get the status, return a partial result.
			// This happens when the remote branch doesn't exist locally yet.
			status.LocalAhead = -1
			status.LocalBehind = -1
		}
	}

	// Check for conflicts
	conflicts, err := s.GetConflicts(ctx)
	if err == nil && len(conflicts) > 0 {
		status.HasConflicts = true
	}

	// Get last sync time from metadata
	status.LastSync = s.getLastSyncTime(ctx, peer)

	return status, nil
}

// getLastSyncTime retrieves the last sync time for a peer from metadata.
func (s *DoltStore) getLastSyncTime(ctx context.Context, peer string) time.Time {
	key := "last_sync_" + peer
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE `key` = ?", key).Scan(&value)
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

// setLastSyncTime records the last sync time for a peer in metadata.
func (s *DoltStore) setLastSyncTime(ctx context.Context, peer string) error {
	key := "last_sync_" + peer
	value := time.Now().Format(time.RFC3339)
	_, err := s.execContext(ctx,
		"REPLACE INTO metadata (`key`, value) VALUES (?, ?)", key, value)
	return wrapExecError("set last sync time", err)
}

// Sync performs a full bidirectional sync with a peer:
// 1. Fetch from peer
// 2. Merge peer's changes (handling conflicts per strategy)
// 3. Push local changes to peer
//
// Returns the sync result including any conflicts encountered.
func (s *DoltStore) Sync(ctx context.Context, peer string, strategy string) (*SyncResult, error) {
	result := &SyncResult{
		Peer:      peer,
		StartTime: time.Now(),
	}

	// GH#2474: match PullFrom — commit pending changes before the merge,
	// INCLUDING config (where kv.memory.* rows live). Plain Commit excludes
	// config (GH#2455), so federation metadata writes such as add-peer plus any
	// persistent memories would otherwise leave the working set dirty and wedge
	// DOLT_MERGE ("cannot merge with uncommitted changes").
	if !s.readOnly {
		if err := s.commitBeforePull(ctx, "auto-commit before sync"); err != nil {
			if !isDoltNothingToCommit(err) {
				result.Error = fmt.Errorf("failed to commit pending changes before sync: %w", err)
				return result, result.Error
			}
		}
	}

	// Step 1: Fetch from peer
	if err := s.Fetch(ctx, peer); err != nil {
		result.Error = fmt.Errorf("fetch failed: %w", err)
		return result, result.Error
	}
	result.Fetched = true

	// Step 2: Get status before merge
	beforeCommit, _ := s.GetCurrentCommit(ctx) // Best effort: empty commit hash means diff won't be logged

	// Step 3: Merge peer's branch
	remoteBranch := fmt.Sprintf("%s/%s", peer, s.branch)
	conflicts, err := s.mergeFetchedPeer(ctx, remoteBranch)
	if err != nil {
		result.Error = fmt.Errorf("merge failed: %w", err)
		return result, result.Error
	}

	// Step 4: Handle conflicts if any
	if len(conflicts) > 0 {
		result.Conflicts = conflicts

		if strategy == "" {
			// No strategy specified, leave conflicts for manual resolution
			result.Error = fmt.Errorf("merge conflicts require resolution (use --strategy ours|theirs)")
			return result, result.Error
		}

		// Auto-resolve using strategy
		for _, c := range conflicts {
			if err := s.ResolveConflicts(ctx, c.Field, strategy); err != nil {
				result.Error = fmt.Errorf("conflict resolution failed for %s: %w", c.Field, err)
				return result, result.Error
			}
		}
		result.ConflictsResolved = true

		// Commit the resolution INCLUDING config: the operator chose this
		// strategy, and plain Commit excludes config (GH#2455). A config-only
		// conflict — routine now that kv.memory.* memories sync through config —
		// would otherwise resolve but never commit, leaving the merge
		// unconcluded and re-wedging the next sync.
		if err := s.CommitMergeResolution(ctx, fmt.Sprintf("Resolve conflicts from %s using %s strategy", peer, strategy)); err != nil {
			result.Error = fmt.Errorf("failed to commit conflict resolution: %w", err)
			return result, result.Error
		}

		// bd-578h9.11: the conflicted merge skipped the automatic is_blocked
		// recompute (unresolved rows would have fed it garbage); now that the
		// resolution is committed, cover the whole merge+resolution window.
		if err := s.RecomputeBlockedAfterMerge(ctx, beforeCommit); err != nil {
			result.Error = fmt.Errorf("conflicts resolved but is_blocked recompute failed: %w", err)
			return result, result.Error
		}
	}
	result.Merged = true

	// Count pulled commits
	afterCommit, _ := s.GetCurrentCommit(ctx) // Best effort: empty commit hash means diff won't be logged
	if beforeCommit != afterCommit {
		result.PulledCommits = 1 // Simplified - could count actual commits
	}

	// Step 5: Push our changes to peer, filtering excluded types.
	excludeTypes := config.GetFederationConfig().ExcludeTypes
	if err := s.filteredPushToPeer(ctx, peer, excludeTypes); err != nil {
		// Push failure is not fatal - peer may not accept pushes
		result.PushError = err
	} else {
		result.Pushed = true
	}

	// Record last sync time
	_ = s.setLastSyncTime(ctx, peer) // Best effort: sync timestamp is advisory for scheduling

	result.EndTime = time.Now()
	return result, nil
}

// mergeFetchedPeer is Sync's merge of the fetched remoteBranch
// (<peer>/<branch>), behind the GH#8733 check every pull route runs: a peer
// whose history is unrelated to this clone's (a squashed remote seen from a
// stale clone, or the reverse) is refused before anything merges, with
// *versioncontrolops.UnrelatedHistoryError. Like Merge, the check runs on the
// pool, whose sessions sit on the branch the merge targets.
func (s *DoltStore) mergeFetchedPeer(ctx context.Context, remoteBranch string) ([]storage.Conflict, error) {
	if err := versioncontrolops.CheckIncoming(ctx, s.db, remoteBranch); err != nil {
		return nil, err
	}
	return s.Merge(ctx, remoteBranch)
}

// filteredPushToPeer pushes to a peer after filtering out excluded issue types.
// When excludeTypes is empty, delegates directly to PushTo (no filtering).
//
// For non-empty excludeTypes, the method creates a temporary staging branch,
// deletes matching issues, commits the filtered state, and pushes the staging
// branch to the peer using a refspec. The staging branch is always cleaned up.
//
// The special type "wisp" matches issues with ephemeral=true in the committed
// issues table. Wisps normally live in dolt_ignore'd tables and are not pushed,
// so this acts as a defense-in-depth safety net.
func (s *DoltStore) filteredPushToPeer(ctx context.Context, peer string, excludeTypes []string) (retErr error) {
	if len(excludeTypes) == 0 {
		return s.PushTo(ctx, peer)
	}
	sourceBranch := s.branch
	operationID, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("federation filter: generate staging branch: %w", err)
	}
	stagingBranch := federationStagingBranchPrefix + operationID.String()

	// Pin a single long-timeout connection for the session-scoped staging
	// operation. RecomputeAllIsBlockedInTx can exceed the shared pool's
	// 10-second I/O deadline, and branch state is connection-scoped.
	//
	// Audited for be-b0am's fresh-connection branch hazard: safe. Unlike
	// recomputeAllBlocked/recomputeBlockedTx, this never depends on the
	// fresh connection's default checkout — it explicitly creates
	// stagingBranch FROM sourceBranch (CALL DOLT_BRANCH(stagingBranch,
	// sourceBranch) in stageFilteredBranch) and checks that out by name, so
	// the source ref is named, not inherited.
	db, err := s.openLongTimeoutConn()
	if err != nil {
		return fmt.Errorf("federation filter: open long-timeout connection: %w", err)
	}
	defer db.Close()
	db.SetMaxIdleConns(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("federation filter: acquire long-timeout connection: %w", err)
	}
	defer conn.Close()

	// Arm cleanup before creating the branch: a lost create response can make
	// the branch exist even when the call fails, and canceling an in-flight
	// query makes go-sql-driver/mysql invalidate the operation connection, so
	// cleanup reopens a fresh one.
	defer func() {
		if cleanupErr := cleanupFilteredStaging(ctx, db, conn, sourceBranch, stagingBranch); cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("federation filter: cleanup: %w", cleanupErr))
		}
	}()

	if err := s.stageFilteredBranch(ctx, conn, sourceBranch, stagingBranch, excludeTypes); err != nil {
		return err
	}

	// Push staging branch to peer, mapped to the peer's expected branch name.
	refspec := stagingBranch + ":" + sourceBranch
	return s.pushRefToPeer(ctx, peer, refspec)
}

// stageFilteredBranch creates the UUID staging branch from sourceBranch on the
// pinned connection, deletes the excluded issue types on it, recomputes and
// commits is_blocked when any rows were removed, and restores sourceBranch so
// the caller can push the staging ref. Branch state is session-scoped, so every
// step stays on conn.
func (s *DoltStore) stageFilteredBranch(ctx context.Context, conn *sql.Conn, sourceBranch, stagingBranch string, excludeTypes []string) error {
	// Create staging branch from the current branch. Cleanup is already armed:
	// a lost response can make this call fail after Dolt created the branch.
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH(?, ?)", stagingBranch, sourceBranch); err != nil {
		return fmt.Errorf("federation filter: create staging branch: %w", err)
	}

	// Checkout staging branch.
	if err := versioncontrolops.CheckoutBranch(ctx, conn, stagingBranch); err != nil {
		return fmt.Errorf("federation filter: checkout staging: %w", err)
	}

	if deleteExcludedIssues(ctx, conn, excludeTypes) {
		if err := s.commitFilteredStaging(ctx, conn); err != nil {
			return err
		}
	}

	// Restore original branch context before pushing.
	if err := versioncontrolops.CheckoutBranch(ctx, conn, sourceBranch); err != nil {
		return fmt.Errorf("federation filter: restore branch %s: %w", sourceBranch, err)
	}
	return nil
}

// deleteExcludedIssues removes issues matching excludeTypes from the committed
// issues table on conn's current (staging) branch and reports whether any rows
// were deleted. The special type "wisp" matches ephemeral rows. A DELETE error
// is intentionally ignored (deleted stays false for that type), preserving the
// pre-existing best-effort filtering behavior; the caller only recomputes and
// commits when something was actually removed.
func deleteExcludedIssues(ctx context.Context, conn *sql.Conn, excludeTypes []string) bool {
	deleted := false
	for _, excludeType := range excludeTypes {
		var result interface{ RowsAffected() (int64, error) }
		var execErr error
		if excludeType == "wisp" {
			result, execErr = conn.ExecContext(ctx, "DELETE FROM issues WHERE ephemeral = 1")
		} else {
			result, execErr = conn.ExecContext(ctx, "DELETE FROM issues WHERE issue_type = ?", excludeType)
		}
		if execErr == nil {
			if n, _ := result.RowsAffected(); n > 0 {
				deleted = true
			}
		}
	}
	return deleted
}

// cleanupFilteredStaging discards the operation connection (an in-flight cancel
// invalidates it), then restores sourceBranch and deletes stagingBranch on a
// fresh, uncanceled, bounded connection. Errors are joined; a non-nil result is
// wrapped by the caller with the "federation filter: cleanup" context.
func cleanupFilteredStaging(ctx context.Context, db *sql.DB, conn *sql.Conn, sourceBranch, stagingBranch string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), federationStagingCleanupTimeout)
	defer cancel()
	var cleanupErr error
	if err := conn.Close(); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("discard operation connection: %w", err))
	}
	cleanupConn, err := db.Conn(cleanupCtx)
	if err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("acquire cleanup connection: %w", err))
	} else {
		defer cleanupConn.Close()
		if err := schema.DrainCall(cleanupCtx, cleanupConn, "CALL DOLT_CHECKOUT(?)", sourceBranch); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restore branch %s: %w", sourceBranch, err))
		}
		if err := deleteFederationStagingBranch(cleanupCtx, cleanupConn, stagingBranch); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("delete staging branch: %w", err))
		}
	}
	return cleanupErr
}

func deleteFederationStagingBranch(ctx context.Context, conn *sql.Conn, stagingBranch string) error {
	err := schema.DrainCall(ctx, conn, "CALL DOLT_BRANCH('-Df', ?)", stagingBranch)
	var mysqlErr *mysql.MySQLError
	// Dolt reports a missing branch as generic error 1105; match the message as
	// a case-insensitive substring (as RemoteRefUnavailableErr does) because
	// Dolt may append the branch/ref name to this class of error.
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1105 &&
		strings.Contains(strings.ToLower(mysqlErr.Message), "branch not found") {
		return nil
	}
	return err
}

// commitFilteredStaging repairs and commits the filtered graph on the staging
// branch selected by conn. Dolt branch state is session-scoped, so every step
// stays on that pinned connection.
func (s *DoltStore) commitFilteredStaging(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("federation filter: begin staged is_blocked recompute: %w", err)
	}
	if _, err := issueops.RecomputeAllIsBlockedInTx(ctx, tx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("federation filter: recompute staged is_blocked: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("federation filter: commit staged is_blocked recompute: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', ?)",
		"federation: exclude private issue types"); err != nil {
		return fmt.Errorf("federation filter: commit filtered state: %w", err)
	}
	return nil
}

// prepareCLIRouteForPeerGitProtocol reports whether the SQL-visible peer
// remote uses git wire protocol and prepares the matching local CLI remote
// before routing.
func (s *DoltStore) prepareCLIRouteForPeerGitProtocol(ctx context.Context, peer string) (bool, error) {
	if s.CLIDir() == "" {
		return false, nil
	}
	if !s.hasCLIDatabase() {
		return false, nil
	}
	remotes, err := s.ListRemotes(ctx)
	if err != nil {
		return false, fmt.Errorf("list Dolt remotes before git-protocol routing for peer %q: %w", peer, err)
	}
	for _, r := range remotes {
		if r.Name == peer {
			if !doltutil.IsGitProtocolURL(r.URL) {
				return false, nil
			}
			if err := s.ensureMatchingCLIRemote(peer, r.URL, r.Ref); err != nil {
				return false, fmt.Errorf("peer remote %q uses git protocol and requires CLI routing: %w", peer, err)
			}
			return true, nil
		}
	}
	return false, nil
}

func (s *DoltStore) shouldUseCLIForPeerGitProtocol(ctx context.Context, peer string) (bool, error) {
	return s.prepareCLIRouteForPeerGitProtocol(ctx, peer)
}

// doltCLIPushRefToPeer shells out to `dolt push` with a specific refspec.
// The refspec can be a branch name or a "local:remote" mapping.
func (s *DoltStore) doltCLIPushRefToPeer(ctx context.Context, peer string, refspec string, creds *remoteCredentials) error {
	if err := requireCLIDoltBinary(); err != nil {
		return fmt.Errorf("dolt push: %w", err)
	}
	if err := s.prePushFSCK(ctx); err != nil {
		return err
	}
	cmd, transferCtx, cancel, err := s.prepareDoltCLITransfer(ctx, peer, creds, "push", peer, refspec)
	if err != nil {
		return err
	}
	defer cancel()
	applyNoGitHooksToCmd(cmd) // GH#3724
	out, err := cmd.CombinedOutput()
	if err != nil {
		return cliTransferError(fmt.Sprintf("push to peer %s", peer), peer, transferCtx, out, err)
	}
	return nil
}

// doltCLIPullFromPeer pulls a specific peer remote on the CLI route:
// doltCLIFetchBranch runs `dolt fetch <peer> <branch>`, then
// mergeTrackingRefAfterCLIFetch merges <peer>/<branch> over SQL. Used for
// git-protocol remotes where a transfer through the SQL connection times out.
// Credentials are set on the subprocess environment only via cmd.Env. Never
// `dolt pull`, whose merge message copies the stored peer URL, credentials
// included (bd-e2q8zs).
func (s *DoltStore) doltCLIPullFromPeer(ctx context.Context, peer string, creds *remoteCredentials) error {
	if err := s.doltCLIFetchBranch(ctx, "fetch from peer "+peer, peer, creds); err != nil {
		return err
	}
	return s.mergeTrackingRefAfterCLIFetch(ctx, peer+"/"+s.branch)
}

// doltCLIFetchFromPeer shells out to `dolt fetch` for a specific peer remote.
// Used for git-protocol remotes where CALL DOLT_FETCH times out through the SQL connection.
// Credentials are set on the subprocess environment only via cmd.Env.
func (s *DoltStore) doltCLIFetchFromPeer(ctx context.Context, peer string, creds *remoteCredentials) error {
	cmd, transferCtx, cancel, err := s.prepareDoltCLITransfer(ctx, peer, creds, "fetch", peer)
	if err != nil {
		return err
	}
	defer cancel()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return cliTransferError(fmt.Sprintf("fetch from peer %s", peer), peer, transferCtx, out, err)
	}
	return nil
}

// SyncResult is an alias for storage.SyncResult.
type SyncResult = storage.SyncResult
