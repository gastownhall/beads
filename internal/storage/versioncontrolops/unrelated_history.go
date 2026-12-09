package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file guards pull and push against unrelated-history merges (GH#8733).
//
// bd flatten, bd compact and the history-squash runbook all soft-reset onto
// the oldest commit — in practice the parentless "Initialize data repository"
// root or the "schema: seed dolt_ignore patterns" commit, neither of which
// holds an issues table — and commit the squashed tree on top of it. A stale
// clone still carrying the pre-squash chain therefore shares that schema-less
// base with the squashed remote, Dolt treats it as an ordinary merge base,
// and an unguarded CALL DOLT_MERGE pulls the old history back in cleanly; the
// next push or sync re-publishes it to everyone (every command exits 0).
//
// The guard refuses the merge instead:
//
//   - the two tips share no common base at all, or their best common base
//     holds no issues table (the squash signature), or
//   - the range being merged already contains a merge commit whose two
//     parents are themselves unrelated — a resurrecting merge made before
//     this fix or by an older bd.
//
// Everything here fails open: a query that cannot run, a ref that cannot be
// resolved or a hash that does not validate returns nil, so an odd server can
// never break working pulls and pushes. Refusals are made only on positive
// evidence.

// ErrUnrelatedHistory is the sentinel every UnrelatedHistoryError wraps, so
// callers can classify a refusal with errors.Is / errors.As without matching
// message text. The error message deliberately avoids transport wording
// (circuit.go's isConnectionError) and push-race wording (cmd/bd sync.go's
// pushRacePattern), so a refusal never trips the connection circuit breaker
// or a sync retry loop.
var ErrUnrelatedHistory = errors.New("unrelated history")

// CommitInfo is one commit of a history, for the refusal message: where each
// side's history starts, and which merge resurrected unrelated history.
type CommitInfo struct {
	Hash    string
	Author  string
	Message string
	Date    time.Time
}

// UnrelatedHistoryError is a pull or push refusal: the operation would merge
// (or publish) two histories that share no data history. Plain strings and
// times only, no driver types — same pattern as MergeConflictsError.
type UnrelatedHistoryError struct {
	Op           string // "pull" or "push"
	Ref          string // tracking ref, e.g. "origin/main"
	LocalHead    string
	RemoteHead   string
	MergeBase    string      // "" = no common base
	LocalStart   *CommitInfo // first commit after the base on the local side (base refusal only)
	RemoteStart  *CommitInfo // first commit after the base on the remote side (base refusal only)
	LocalCount   int         // commits on the local side after the base (base refusal only)
	Merge        *CommitInfo // the merge of unrelated histories that was found, when that is the finding
	MergeParents [2]string   // its two parents
}

func (e *UnrelatedHistoryError) Error() string {
	if e.Merge != nil {
		return fmt.Sprintf("%s %s refused: commit %s merges two unrelated histories", e.Op, e.Ref, e.Merge.Hash)
	}
	if e.MergeBase == "" {
		return fmt.Sprintf("%s %s refused: this clone and the remote share no data history (the remote was squashed or re-created after this clone was made)", e.Op, e.Ref)
	}
	return fmt.Sprintf("%s %s refused: the shared history base %s holds no issues table (the remote was squashed or re-created after this clone was made)", e.Op, e.Ref, e.MergeBase)
}

func (e *UnrelatedHistoryError) Unwrap() error { return ErrUnrelatedHistory }

// CheckIncoming refuses a pull that would merge unrelated history into
// branch: the branch and trackingRef share no base, their best common base
// predates the issues table (a squash signature), or the incoming range
// already carries a merge of two unrelated histories. It runs after
// DOLT_FETCH and before DOLT_MERGE on every pull route; a refusal leaves the
// working set untouched and the fetched tracking ref in place, for bd diff
// and the local-only listing. Fast-forward and up-to-date pulls (the tracking
// ref contained in the local branch) skip the base test; the merge scan still
// runs, because a fast-forward onto a resurrecting merge must also be
// refused. Fails open on any error.
func CheckIncoming(ctx context.Context, db DBConn, branch, trackingRef string) error {
	localHash := resolveLocalBranchHash(ctx, db, branch)
	if localHash == "" {
		return nil
	}
	remoteHash := resolveTrackingRefHash(ctx, db, trackingRef)
	if remoteHash == "" {
		return nil // no tracking ref: nothing fetched to merge
	}
	if !doltCommitHashRE.MatchString(localHash) || !doltCommitHashRE.MatchString(remoteHash) {
		return nil
	}
	mb, err := mergeBaseOf(ctx, db, localHash, remoteHash)
	if err != nil {
		return nil
	}
	if mb == remoteHash {
		return nil // tracking ref is contained in the local branch: nothing incoming
	}
	if mb != localHash {
		// mb == localHash is a fast-forward (local is contained in the
		// tracking ref): the base test does not apply, but the merge scan
		// below still runs.
		if mb == "" || !baseHasIssuesTable(ctx, db, mb) {
			return baseRefusal(ctx, db, "pull", trackingRef, localHash, remoteHash, mb)
		}
	}
	return mergeScanRefusal(ctx, db, "pull", trackingRef, localHash, remoteHash, localHash, remoteHash)
}

// CheckOutgoing refuses a non-force push from a branch whose history contains
// a merge of two unrelated histories the tracking ref does not have — a clone
// that cross-merged before this fix or under an older bd. With no tracking
// ref it returns nil (first push). It needs no base test of its own: Dolt
// already refuses a non-fast-forward push, so only the local side's merge
// commits can smuggle old history out. Fails open on any error.
func CheckOutgoing(ctx context.Context, db DBConn, branch, trackingRef string) error {
	localHash := resolveLocalBranchHash(ctx, db, branch)
	if localHash == "" {
		return nil
	}
	remoteHash := resolveTrackingRefHash(ctx, db, trackingRef)
	if remoteHash == "" {
		return nil // no tracking ref: first push
	}
	if !doltCommitHashRE.MatchString(localHash) || !doltCommitHashRE.MatchString(remoteHash) {
		return nil
	}
	return mergeScanRefusal(ctx, db, "push", trackingRef, localHash, remoteHash, remoteHash, localHash)
}

// baseRefusal builds the refusal for two tips whose common base is absent or
// schema-less, filling in where each side's history starts. Best effort: a
// start or count that cannot be read is left nil/zero and the refusal still
// returns.
func baseRefusal(ctx context.Context, db DBConn, op, ref, localHash, remoteHash, mb string) error {
	e := &UnrelatedHistoryError{
		Op:         op,
		Ref:        ref,
		LocalHead:  localHash,
		RemoteHead: remoteHash,
		MergeBase:  mb,
	}
	e.LocalStart = firstCommitAfterBase(ctx, db, localHash, mb)
	e.RemoteStart = firstCommitAfterBase(ctx, db, remoteHash, mb)
	e.LocalCount = countCommitsAfterBase(ctx, db, localHash, mb)
	return e
}

// mergeScanRefusal scans dolt_log('<from>..<to>') for a merge commit whose
// two parents share no data history, and returns a refusal naming the first
// one found. from/to and the merge parents are validated hashes.
func mergeScanRefusal(ctx context.Context, db DBConn, op, ref, localHash, remoteHash, from, to string) error {
	if !doltCommitHashRE.MatchString(from) || !doltCommitHashRE.MatchString(to) {
		return nil
	}
	//nolint:gosec // G201: from and to are validated against doltCommitHashRE above; the log table function takes literal revision args.
	rows, err := db.QueryContext(ctx, "SELECT commit_hash, committer, date, message, parents FROM dolt_log('"+from+".."+to+"', '--merges', '--parents')")
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var hash, committer, message, parents string
		var date time.Time
		if err := rows.Scan(&hash, &committer, &date, &message, &parents); err != nil {
			return nil
		}
		parts := strings.Split(parents, ", ")
		if len(parts) < 2 || !doltCommitHashRE.MatchString(parts[0]) || !doltCommitHashRE.MatchString(parts[1]) {
			continue
		}
		if related, ok := historiesRelated(ctx, db, parts[0], parts[1]); ok && !related {
			return &UnrelatedHistoryError{
				Op:           op,
				Ref:          ref,
				LocalHead:    localHash,
				RemoteHead:   remoteHash,
				Merge:        &CommitInfo{Hash: hash, Author: committer, Message: message, Date: date},
				MergeParents: [2]string{parts[0], parts[1]},
			}
		}
	}
	return nil
}

// historiesRelated reports whether two validated commit hashes share a data
// history: they have a common base and that base holds an issues table, or
// one contains the other (fast-forward/up-to-date). ok is false when the
// answer could not be determined — callers must treat that as related
// (fail open).
func historiesRelated(ctx context.Context, db DBConn, a, b string) (related, ok bool) {
	mb, err := mergeBaseOf(ctx, db, a, b)
	if err != nil {
		return true, false
	}
	if mb == "" {
		return false, true // no common base at all
	}
	if mb == a || mb == b {
		return true, true
	}
	has, err := baseHasIssuesTableErr(ctx, db, mb)
	if err != nil {
		return true, false
	}
	return has, true
}

// mergeBaseOf returns the hash of the best common base of two commits, or ""
// when they have none. An error is returned only for genuine query failures;
// Dolt's "no common ancestor" refusal is the empty string, not an error.
func mergeBaseOf(ctx context.Context, db DBConn, a, b string) (string, error) {
	var mb sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT DOLT_MERGE_BASE(?, ?)", a, b).Scan(&mb); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no common ancestor") {
			return "", nil
		}
		return "", fmt.Errorf("merge base of %s and %s: %w", a, b, err)
	}
	if !mb.Valid || mb.String == "" {
		return "", fmt.Errorf("merge base of %s and %s: engine returned no base", a, b)
	}
	return mb.String, nil
}

// baseHasIssuesTable reports whether the issues table exists at commitHash.
// An error reading the answer counts as "has it": the refusal needs positive
// evidence that the base is schema-less.
func baseHasIssuesTable(ctx context.Context, db DBConn, commitHash string) bool {
	has, err := baseHasIssuesTableErr(ctx, db, commitHash)
	return has || err != nil
}

func baseHasIssuesTableErr(ctx context.Context, db DBConn, commitHash string) (bool, error) {
	//nolint:gosec // G201: commitHash is validated against doltCommitHashRE by every caller; AS OF requires a literal.
	rows, err := db.QueryContext(ctx, "SHOW TABLES AS OF '"+commitHash+"' LIKE 'issues'")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

// resolveLocalBranchHash returns the commit hash a local branch points at,
// "" when it cannot be read.
func resolveLocalBranchHash(ctx context.Context, db DBConn, branch string) string {
	var hash string
	if err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = ?", branch).Scan(&hash); err != nil {
		return ""
	}
	return hash
}

// resolveTrackingRefHash returns the commit hash a remote-tracking ref points
// at, "" when it cannot be read. Merge calls spell the ref "<remote>/<branch>"
// while dolt_remote_branches records "remotes/<remote>/<branch>", so both
// spellings are tried.
func resolveTrackingRefHash(ctx context.Context, db DBConn, trackingRef string) string {
	for _, name := range []string{"remotes/" + trackingRef, trackingRef} {
		var hash string
		if err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_remote_branches WHERE name = ?", name).Scan(&hash); err == nil && hash != "" {
			return hash
		}
	}
	return ""
}

// firstCommitAfterBase returns the oldest commit reachable from head but not
// from base ("", base): where that side's history starts. Nil when it cannot
// be read.
func firstCommitAfterBase(ctx context.Context, db DBConn, head, base string) *CommitInfo {
	//nolint:gosec // G201: head and base are validated against doltCommitHashRE by the caller; the log table function takes literal revision args.
	query := "SELECT commit_hash, committer, date, message FROM dolt_log('" + head + "')"
	if base != "" {
		query = "SELECT commit_hash, committer, date, message FROM dolt_log('" + base + ".." + head + "')"
	}
	var c CommitInfo
	err := db.QueryRowContext(ctx, query+" ORDER BY date ASC LIMIT 1").Scan(&c.Hash, &c.Author, &c.Date, &c.Message)
	if err != nil {
		return nil
	}
	return &c
}

// countCommitsAfterBase returns how many commits are reachable from head but
// not from base, 0 when it cannot be read.
func countCommitsAfterBase(ctx context.Context, db DBConn, head, base string) int {
	//nolint:gosec // G201: head and base are validated against doltCommitHashRE by the caller; the log table function takes literal revision args.
	query := "SELECT COUNT(*) FROM dolt_log('" + head + "')"
	if base != "" {
		query = "SELECT COUNT(*) FROM dolt_log('" + base + ".." + head + "')"
	}
	var n int
	if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0
	}
	return n
}
