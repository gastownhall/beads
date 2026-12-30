package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/steveyegge/beads/internal/doltremote"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// BranchHash returns the commit hash at the tip of a local branch, or "" when
// the branch has no row. It reads dolt_branches, which is global to the
// database, so the answer does not depend on which branch the session is on.
// It is DoltStore.branchHash on a caller's connection; a pull reads it before
// the transport runs (the preHead of VerifyPullLanded and of the post-pull
// is_blocked recompute).
func BranchHash(ctx context.Context, db DBConn, branch string) (string, error) {
	var hash string
	if err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = ?", branch).Scan(&hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return hash, nil
}

// VerifyPullLanded reports whether branch now contains the remote-tracking
// ref remotes/<remote>/<branch> a pull just fetched. It is the post-condition
// that tells a pull which merged nothing from one that had nothing to merge
// (ga-ivaps), and a port of DoltStore.verifyPullLanded onto a caller's
// connection for the proxied-server route. Its reasoning, condensed:
//
//   - The outcomes. Nothing to merge: the tracking ref equals the head, which
//     trivially contains it; nil, silently (a no-op pull must not become an
//     error). Merged: the head descends from the tracking ref; nil. Reported
//     success but merged nothing: the tracking ref moved and the branch did
//     not follow; an error naming both hashes.
//   - preHead is the head read before the transport ran. A head that MOVED is
//     itself proof the transport landed on this branch of this database, so
//     the refresh below, the only part that costs a network round trip, is
//     skipped. An empty preHead means it could not be read, and verifies.
//   - It re-fetches first. A transport that never reached this database
//     leaves the tracking ref stale, and a stale ref equals the head, so the
//     worst failure would look exactly like an honest no-op. Refreshing the
//     ref over this same connection makes the comparison read a ref this
//     database wrote. When the transport did land, the refresh is an
//     up-to-date no-op. A refresh failure is logged and the weaker stale-ref
//     comparison still runs.
//   - It fails OPEN on anything it cannot read: an unreachable remote,
//     dolt_remote_branches carrying no row for remote types that keep none, a
//     missing system table. "I cannot tell" must not fail working remotes.
//   - The divergence split. When the head is a strict ANCESTOR of the
//     refreshed ref (their merge base is the head), a peer merely pushed after
//     this pull's fetch and a re-pull fast-forwards it: the error wraps
//     ErrPullBehindFastForwardable so bd sync retries it like a push race.
//     Any other common ancestor is a genuine divergence no re-pull fixes, and
//     stays a hard error. The split fails safe: a true divergence's ancestor
//     is by definition neither tip.
//   - Known blind spot, about a second wide, on git-backed remotes: Dolt's
//     GitBlobstore skips its git fetch within defaultSyncForReadTTL (1s) of
//     the last sync, so a peer push inside that window is invisible here and
//     the pull is reported as success. The next pull outside it merges.
//
// The refresh is CALL DOLT_FETCH(remote, branch), with --user when user is
// non-empty. That is a deliberate difference from the server route's refresh,
// which sends no --user: there the refresh runs in a CLI-credentialed
// environment of its own, while here the only credential bd can hand the
// server is --user, so a refresh without it would auth-fail on exactly the
// Hosted Dolt remotes the pull authenticated to, and the check would fail open
// on them. DOLT_FETCH only advances remote-tracking refs, so it is safe on a
// shared server.
func VerifyPullLanded(ctx context.Context, db DBConn, remote, branch, user, preHead string) error {
	trackingRef := "remotes/" + remote + "/" + branch

	localHash, headErr := BranchHash(ctx, db, branch)
	if headErr == nil && preHead != "" && localHash != "" && localHash != preHead {
		return nil
	}

	// Best-effort by design: a refresh that cannot run leaves the weaker
	// stale-ref comparison, which is still worth making. Redacted: DOLT_FETCH
	// errors quote the stored URL, and this one is logged.
	query, args := fetchCall(user, remote, branch)
	if err := schema.DrainCall(ctx, db, query, args...); err != nil {
		log.Printf("warning: could not refresh %s to verify the pull landed: %v", trackingRef, doltremote.RedactError(err))
	}

	var remoteHash string
	if err := db.QueryRowContext(ctx,
		"SELECT hash FROM dolt_remote_branches WHERE name = ?", trackingRef).Scan(&remoteHash); err != nil {
		return nil
	}
	if remoteHash == "" {
		return nil
	}

	// DOLT_MERGE_BASE is the containment test: the base of (local, tracking)
	// is the tracking hash itself exactly when local already contains it,
	// whether equal to it (nothing to merge) or ahead of it (merged).
	var mergeBase sql.NullString
	if err := db.QueryRowContext(ctx,
		"SELECT DOLT_MERGE_BASE(?, ?)", branch, trackingRef).Scan(&mergeBase); err != nil {
		return nil
	}
	if !mergeBase.Valid || mergeBase.String == remoteHash {
		return nil
	}

	// Classified before the display fallback below rewrites an empty
	// localHash.
	behindFastForwardable := localHash != "" && mergeBase.String == localHash

	if localHash == "" {
		localHash = "unknown"
	}
	mergedNothing := fmt.Errorf("pull from %s/%s reported success but merged nothing into %s: %s is at %s while %s is at %s "+
		"(their common ancestor is %s), so the commits on the remote-tracking ref are not on the branch this "+
		"database reads. Most often another client pushed after this pull fetched and a re-run will merge it; "+
		"if the divergence survives repeated re-runs, the transport is not landing merges on this branch "+
		"(for example the dolt CLI directory and the sql-server are serving different databases or branches)",
		remote, branch, branch, branch, localHash, trackingRef, remoteHash, mergeBase.String)
	if behindFastForwardable {
		return fmt.Errorf("%w: %w", ErrPullBehindFastForwardable, mergedNothing)
	}
	return mergedNothing
}
