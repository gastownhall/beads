package versioncontrolops

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/doltremote"
	"github.com/steveyegge/beads/internal/storage"
)

// ListRemotes returns all configured Dolt remotes: name, URL, and the git ref
// a git-backed remote keeps its data on when one was set. The ref is the
// git_ref key of the dolt_remotes params column, a JSON object of the
// remote's parameters; a remote without the key lists an empty Ref.
func ListRemotes(ctx context.Context, db DBConn) ([]storage.RemoteInfo, error) {
	rows, err := db.QueryContext(ctx, "SELECT name, url, params FROM dolt_remotes")
	if err != nil {
		return nil, fmt.Errorf("list remotes: %w", err)
	}
	defer rows.Close()

	var remotes []storage.RemoteInfo
	for rows.Next() {
		var r storage.RemoteInfo
		var params sql.NullString
		if err := rows.Scan(&r.Name, &r.URL, &params); err != nil {
			return nil, fmt.Errorf("scan remote: %w", err)
		}
		if params.Valid {
			ref, err := storage.GitRefFromParamsJSON(params.String)
			if err != nil {
				return nil, fmt.Errorf("remote %s: %w", r.Name, err)
			}
			r.Ref = ref
		}
		remotes = append(remotes, r)
	}
	return remotes, rows.Err()
}

// AddRemote adds a Dolt remote. A non-empty ref is passed as DOLT_REMOTE's
// --ref option, which Dolt records as the remote's git_ref parameter and
// accepts for git-backed remotes only; for any other scheme Dolt's own
// refusal is returned unchanged.
func AddRemote(ctx context.Context, db DBConn, name, url, ref string) error {
	if ref = strings.TrimSpace(ref); ref == "" {
		_, err := db.ExecContext(ctx, "CALL DOLT_REMOTE('add', ?, ?)", name, url)
		return err
	}
	_, err := db.ExecContext(ctx, "CALL DOLT_REMOTE('add', '--ref', ?, ?, ?)", ref, name, url)
	return err
}

// RemoveRemote removes a configured Dolt remote.
func RemoveRemote(ctx context.Context, db DBConn, name string) error {
	if _, err := db.ExecContext(ctx, "CALL DOLT_REMOTE('remove', ?)", name); err != nil {
		return fmt.Errorf("remove remote %s: %w", name, err)
	}
	return nil
}

// Fetch fetches refs from a remote without merging.
//
// If user is non-empty, authenticates with that user — DOLT_REMOTE_PASSWORD
// must be set in the in-process Dolt server's environment.
//
// A failed DOLT_FETCH can leave orphaned tmp_pack_* files in the
// git-remote-cache; the embedded store's connection teardown sweeps those
// (cleanGitRemoteCacheGarbage). Do NOT run DOLT_GC here: dolt_gc invalidates
// every other open session on the same engine, so a failed fetch would break
// concurrent in-flight connections (bd-6dnrw.10).
//
// Dolt's error quotes the remote's stored URL, credentials included (a
// git+https://x-access-token:<token>@... remote that cannot be reached is
// named whole), so it is returned redacted (doltremote.RedactError), as
// Push, ForcePush and PullWithStrategy return theirs.
func Fetch(ctx context.Context, db DBConn, peer, user string) error {
	err := withRemoteEnvGuards(func() error {
		if user != "" {
			_, err := db.ExecContext(ctx, "CALL DOLT_FETCH('--user', ?, ?)", user, peer)
			return err
		}
		_, err := db.ExecContext(ctx, "CALL DOLT_FETCH(?)", peer)
		return err
	})
	if err != nil {
		return fmt.Errorf("fetch from %s: %w", peer, doltremote.RedactError(err))
	}
	return nil
}

// Push pushes the given branch to the named remote.
// If user is non-empty, authenticates with that user — DOLT_REMOTE_PASSWORD
// must be set in the in-process Dolt server's environment. Required when
// pushing to a remotesapi server that enforces CLONE_ADMIN authentication.
func Push(ctx context.Context, db DBConn, remote, branch, user string) error {
	// GH#8733: never publish a merge of two unrelated histories, checked
	// against the remote's branch as a fetch finds it now, not as this clone
	// last saw it. ForcePush is unguarded: it is how a squash is published.
	if err := CheckOutgoing(ctx, db, branch, remote+"/"+branch, func() error {
		return fetchBranch(ctx, db, remote, branch, user)
	}); err != nil {
		return err
	}
	err := withRemoteEnvGuards(func() error {
		if user != "" {
			_, err := db.ExecContext(ctx, "CALL DOLT_PUSH('--user', ?, ?, ?)", user, remote, branch)
			return err
		}
		_, err := db.ExecContext(ctx, "CALL DOLT_PUSH(?, ?)", remote, branch)
		return err
	})
	if err != nil {
		return fmt.Errorf("push to %s/%s: %w", remote, branch, doltremote.RedactError(err))
	}
	return nil
}

// ForcePush force-pushes the given branch to the named remote.
// See Push for the user/auth contract.
func ForcePush(ctx context.Context, db DBConn, remote, branch, user string) error {
	err := withRemoteEnvGuards(func() error {
		if user != "" {
			_, err := db.ExecContext(ctx, "CALL DOLT_PUSH('--force', '--user', ?, ?, ?)", user, remote, branch)
			return err
		}
		_, err := db.ExecContext(ctx, "CALL DOLT_PUSH('--force', ?, ?)", remote, branch)
		return err
	})
	if err != nil {
		return fmt.Errorf("force push to %s/%s: %w", remote, branch, doltremote.RedactError(err))
	}
	return nil
}

// Pull pulls changes from the named remote by fetching the branch and merging
// the remote tracking ref. This is equivalent to DOLT_PULL(remote, branch) but
// avoids a nil-pointer panic in embedded Dolt when upstream branch tracking is
// not configured in repo_state.json (GH#3144). The merge runs through
// MergeAndSettle (bd-6dnrw.40), so safe conflict classes are auto-resolved and
// FK cascade violations repaired, matching server-mode pulls.
//
// db must be a single session (see MergeAndSettle). See Push for the
// user/auth contract; only the fetch step authenticates, since the merge step
// is local.
func Pull(ctx context.Context, db DBConn, remote, branch, user string) error {
	return PullWithStrategy(ctx, db, remote, branch, user, "")
}

// PullWithStrategy is Pull with the #4992 part 2 operator escape hatch:
// conflicts TryAutoResolveMergeConflicts declines are, when strategy is
// non-empty, resolved with strategy ("ours" or "theirs") instead of aborting
// the pull for the operator to resolve out-of-band. strategy == "" is exactly
// Pull's behavior. See MergeAndSettleWithStrategy/SettleMerge for the
// resolution logic.
func PullWithStrategy(ctx context.Context, db DBConn, remote, branch, user, strategy string) error {
	if err := fetchBranch(ctx, db, remote, branch, user); err != nil {
		return err
	}
	trackingRef := remote + "/" + branch
	// GH#8733: refuse to merge a history unrelated to this one (a squashed
	// or re-created remote seen from a stale clone, or the reverse) before
	// the merge starts, so --strategy never reaches it either.
	if err := CheckIncoming(ctx, db, trackingRef); err != nil {
		return err
	}
	if err := MergeAndSettleWithStrategy(ctx, db, trackingRef, strategy); err != nil {
		return fmt.Errorf("merge %s: %w", trackingRef, err)
	}
	return nil
}

// fetchBranch fetches remote's branch into the tracking ref <remote>/<branch>:
// the transfer of a pull, and the refresh before a push's GH#8733 check. See
// Push for the user/auth contract. Its error is redacted, as Fetch's is.
func fetchBranch(ctx context.Context, db DBConn, remote, branch, user string) error {
	if err := withRemoteEnvGuards(func() error {
		if user != "" {
			_, err := db.ExecContext(ctx, "CALL DOLT_FETCH('--user', ?, ?, ?)", user, remote, branch)
			return err
		}
		_, err := db.ExecContext(ctx, "CALL DOLT_FETCH(?, ?)", remote, branch)
		return err
	}); err != nil {
		return fmt.Errorf("fetch from %s/%s: %w", remote, branch, doltremote.RedactError(err))
	}
	return nil
}
