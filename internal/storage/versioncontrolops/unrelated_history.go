package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrUnrelatedHistory marks a pull or push bd refused because the two
// histories it would join are unrelated: they share no commit that holds the
// beads schema (GH#8733). It is what a clone that still carries the history a
// `bd flatten` / `bd compact` + `bd dolt remote reset-data` replaced looks
// like from either side, and merging the two would resurrect the squashed
// history on the remote with the next push.
//
// Match it with errors.Is; errors.As with *UnrelatedHistoryError gives the
// details the CLI prints.
var ErrUnrelatedHistory = errors.New("unrelated history")

// CommitInfo is the part of a Dolt commit the unrelated-history refusal
// reports. Plain strings and a time, so no driver type leaves the package.
type CommitInfo struct {
	Hash    string
	Author  string
	Message string
	Date    time.Time
}

// UnrelatedHistoryError is the refusal CheckIncoming and CheckOutgoing
// return. By the time a caller sees it nothing was merged or pushed: the
// fetched tracking ref is left in place, so the caller can still diff it.
type UnrelatedHistoryError struct {
	// Op is "pull" or "push".
	Op string
	// Ref is the remote-tracking ref, e.g. "origin/main".
	Ref string
	// LocalHead and RemoteHead are the two tips that were compared.
	LocalHead  string
	RemoteHead string
	// MergeBase is the only commit the two tips share, "" when they share
	// none. It never holds the beads schema.
	MergeBase string
	// LocalStart and RemoteStart are the first commit after MergeBase on
	// each side: where each history begins. Set for a tip-to-tip finding.
	LocalStart  *CommitInfo
	RemoteStart *CommitInfo
	// LocalCount is the number of commits local holds that the remote
	// tracking ref does not (0 when unknown).
	LocalCount int
	// Merge, when set, is an existing commit that already merged two
	// unrelated histories; MergeParents are its two parents.
	Merge        *CommitInfo
	MergeParents [2]string
}

// Error deliberately avoids transport words ("connection", "timeout", ...):
// the server store's circuit breaker classifies errors by message and must
// never count this refusal as the server being unreachable.
func (e *UnrelatedHistoryError) Error() string {
	if e.Merge != nil {
		where := "the remote-tracking ref " + e.Ref
		if e.Op == "push" {
			where = "the local branch"
		}
		return fmt.Sprintf("refusing to %s %s: %s carries commit %s, a merge of two unrelated histories (parents %s and %s); "+
			"publishing it would bring back history the remote replaced",
			e.Op, e.Ref, where, shortHash(e.Merge.Hash), shortHash(e.MergeParents[0]), shortHash(e.MergeParents[1]))
	}
	base := "they share no commit"
	if e.MergeBase != "" {
		base = fmt.Sprintf("their only shared commit, %s, predates the beads schema", shortHash(e.MergeBase))
	}
	return fmt.Sprintf("refusing to %s %s: the local history (at %s) and the remote's (at %s) are unrelated (%s); "+
		"the remote was squashed or re-created, or this clone was",
		e.Op, e.Ref, shortHash(e.LocalHead), shortHash(e.RemoteHead), base)
}

// Unwrap lets errors.Is(err, ErrUnrelatedHistory) match.
func (e *UnrelatedHistoryError) Unwrap() error { return ErrUnrelatedHistory }

// RemoteNewer reports whether the remote side's history starts after the
// local side's: the local clone holds the older history (a stale clone of a
// squashed remote). False when either start is unknown.
func (e *UnrelatedHistoryError) RemoteNewer() bool {
	return e.LocalStart != nil && e.RemoteStart != nil && e.RemoteStart.Date.After(e.LocalStart.Date)
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// CheckIncoming runs after a fetch and before the merge of trackingRef (e.g.
// "origin/main") into the session's current branch, the branch CALL
// DOLT_MERGE merges into. It returns *UnrelatedHistoryError when the merge
// would join unrelated histories, and nil otherwise, including when the
// tracking ref is already contained in the branch (nothing to merge).
//
// The check fails open: a query error (HEAD that cannot be resolved, a
// merge-base lookup that fails for any reason other than "no common
// ancestor", an unreadable AS OF tree or merge scan, as on a shallow clone)
// returns nil, so the pull goes ahead exactly as before the guard. Only
// positive evidence refuses, and *UnrelatedHistoryError is the only error
// this returns.
func CheckIncoming(ctx context.Context, db DBConn, trackingRef string) error {
	remoteHead, ok := trackingRefHash(ctx, db, trackingRef)
	if !ok {
		return nil
	}
	var localHead string
	if err := db.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&localHead); err != nil {
		return nil // fail open
	}
	if !isSafeHash(localHead) {
		return nil // fail open
	}
	if localHead == remoteHead {
		return nil
	}
	rel, err := relate(ctx, db, localHead, remoteHead)
	if err != nil {
		return nil // fail open
	}
	if rel.mergeBase == remoteHead {
		// The tracking ref is already in local: nothing to merge.
		return nil
	}
	if rel.unrelated {
		return unrelatedTipsError(ctx, db, "pull", trackingRef, localHead, remoteHead, rel.mergeBase)
	}
	// The tips are related, but the incoming commits may already carry a
	// merge of two unrelated histories: a stale clone that merged and pushed
	// before this guard existed (or under an older bd). Fast-forwarding onto
	// it would resurrect the squashed history here too.
	merge, parents, err := findUnrelatedMerge(ctx, db, localHead, remoteHead)
	if err != nil {
		return nil // fail open
	}
	if merge != nil {
		return &UnrelatedHistoryError{
			Op: "pull", Ref: trackingRef, LocalHead: localHead, RemoteHead: remoteHead,
			Merge: merge, MergeParents: parents,
		}
	}
	return nil
}

// CheckOutgoing runs before a non-force push of branch, whose remote-tracking
// ref is trackingRef (e.g. "origin/main"). It returns *UnrelatedHistoryError
// when a commit the push would publish (one in branch that trackingRef lacks)
// is a merge of two unrelated histories, the commit that re-publishes a
// squashed remote's old history (GH#8733).
//
// Tip-to-tip relatedness is not checked here: a push whose tip does not
// descend from the remote's is not a fast-forward, and Dolt refuses it on its
// own. With no tracking ref (a first push) there is nothing to compare against
// and the push goes ahead. Force pushes are never checked: that is how a
// squash is published.
//
// Like CheckIncoming it fails open: any query error returns nil and the push
// goes ahead as before the guard; *UnrelatedHistoryError is the only error
// this returns.
func CheckOutgoing(ctx context.Context, db DBConn, branch, trackingRef string) error {
	remoteHead, ok := trackingRefHash(ctx, db, trackingRef)
	if !ok {
		return nil
	}
	var localHead sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT HASHOF(?)", branch).Scan(&localHead); err != nil {
		return nil // fail open
	}
	if !localHead.Valid || !isSafeHash(localHead.String) {
		return nil // fail open
	}
	if localHead.String == remoteHead {
		return nil
	}
	merge, parents, err := findUnrelatedMerge(ctx, db, remoteHead, localHead.String)
	if err != nil {
		return nil // fail open
	}
	if merge != nil {
		return &UnrelatedHistoryError{
			Op: "push", Ref: trackingRef, LocalHead: localHead.String, RemoteHead: remoteHead,
			Merge: merge, MergeParents: parents,
		}
	}
	return nil
}

// findUnrelatedMerge scans the merge commits reachable from to but not from
// (dolt_log('from..to')) and returns the first whose two parents are
// unrelated histories, or nil.
func findUnrelatedMerge(ctx context.Context, db DBConn, from, to string) (*CommitInfo, [2]string, error) {
	var none [2]string
	if !isSafeHash(from) || !isSafeHash(to) {
		return nil, none, fmt.Errorf("unrelated-history check: unexpected commit hashes %q, %q", from, to)
	}
	// dolt_log takes its revision as a literal; both are validated hashes.
	rows, err := db.QueryContext(ctx,
		"SELECT commit_hash, committer, message, CAST(date AS CHAR), parents FROM dolt_log('"+from+".."+to+"', '--merges', '--parents')")
	if err != nil {
		return nil, none, fmt.Errorf("unrelated-history check: list merges %s..%s: %w", shortHash(from), shortHash(to), err)
	}
	type mergeRow struct {
		info    CommitInfo
		parents []string
	}
	var merges []mergeRow
	for rows.Next() {
		var m mergeRow
		var date string
		var parents sql.NullString
		if err := rows.Scan(&m.info.Hash, &m.info.Author, &m.info.Message, &date, &parents); err != nil {
			_ = rows.Close()
			return nil, none, fmt.Errorf("unrelated-history check: scan merges: %w", err)
		}
		m.info.Date = parseDoltDate(date)
		for _, p := range strings.Split(parents.String, ",") {
			if p = strings.TrimSpace(p); p != "" {
				m.parents = append(m.parents, p)
			}
		}
		merges = append(merges, m)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, none, fmt.Errorf("unrelated-history check: list merges: %w", err)
	}
	_ = rows.Close()
	// Relate the parents after the rows are closed: db may be one session.
	for _, m := range merges {
		if len(m.parents) < 2 {
			continue
		}
		rel, err := relate(ctx, db, m.parents[0], m.parents[1])
		if err != nil {
			return nil, none, err
		}
		if rel.unrelated {
			info := m.info
			return &info, [2]string{m.parents[0], m.parents[1]}, nil
		}
	}
	return nil, none, nil
}

// relation is what relate learned about two commits.
type relation struct {
	unrelated bool
	mergeBase string // "" when they share no commit
}

// relate decides whether a and b are unrelated histories: they share no
// commit, or the commit they share (other than one of them) holds no beads
// schema. bd init writes the parentless root and the dolt_ignore seed commit
// before the first migration, and flatten, compact and the runbook's manual
// squash all rebuild history on the oldest of those, so a stale clone and a
// squashed remote share exactly such a commit. Two healthy clones never do:
// every clone is bootstrapped from a remote that already holds the schema.
//
// The test is "the base has no issues table", not "the base is parentless",
// so a future flatten that writes one parentless, populated commit keeps
// clones re-bootstrapped from it merging normally.
func relate(ctx context.Context, db DBConn, a, b string) (relation, error) {
	var mb sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT DOLT_MERGE_BASE(?, ?)", a, b).Scan(&mb); err != nil {
		if isNoCommonAncestor(err) {
			return relation{unrelated: true}, nil
		}
		return relation{}, fmt.Errorf("unrelated-history check: merge base of %s and %s: %w", shortHash(a), shortHash(b), err)
	}
	if !mb.Valid || mb.String == "" {
		return relation{unrelated: true}, nil
	}
	base := mb.String
	if base == a || base == b {
		return relation{mergeBase: base}, nil
	}
	has, err := commitHasIssuesTable(ctx, db, base)
	if err != nil {
		return relation{}, err
	}
	return relation{unrelated: !has, mergeBase: base}, nil
}

func isNoCommonAncestor(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no common ancestor") ||
		strings.Contains(msg, "can't find common ancestor") ||
		strings.Contains(msg, "cannot find common ancestor")
}

// commitHasIssuesTable reports whether commit's tree holds the beads issues
// table.
func commitHasIssuesTable(ctx context.Context, db DBConn, commit string) (bool, error) {
	if !isSafeHash(commit) {
		return false, fmt.Errorf("unrelated-history check: unexpected commit hash %q", commit)
	}
	// AS OF takes no bind parameter; commit is a validated hash.
	rows, err := db.QueryContext(ctx, "SHOW TABLES AS OF '"+commit+"'")
	if err != nil {
		return false, fmt.Errorf("unrelated-history check: tables as of %s: %w", shortHash(commit), err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, fmt.Errorf("unrelated-history check: scan tables as of %s: %w", shortHash(commit), err)
		}
		if strings.EqualFold(name, "issues") {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("unrelated-history check: tables as of %s: %w", shortHash(commit), err)
	}
	return found, nil
}

// trackingRefHash returns the hash of trackingRef ("origin/main"), and false
// when there is no such ref or it cannot be read.
func trackingRefHash(ctx context.Context, db DBConn, trackingRef string) (string, bool) {
	// QueryContext, not QueryRowContext: a connection that cannot read rows
	// reports an error here, so the check fails open instead of panicking.
	rows, err := db.QueryContext(ctx,
		"SELECT hash FROM dolt_remote_branches WHERE name = ?", "remotes/"+trackingRef)
	if err != nil || rows == nil {
		return "", false
	}
	defer rows.Close()
	var hash sql.NullString
	if !rows.Next() {
		return "", false
	}
	if err := rows.Scan(&hash); err != nil {
		return "", false
	}
	if !hash.Valid || !isSafeHash(hash.String) {
		return "", false
	}
	return hash.String, true
}

// unrelatedTipsError builds the refusal for two unrelated tips, with where
// each history starts. Only reached on the refusal path, so the extra log
// reads cost nothing on an ordinary pull.
func unrelatedTipsError(ctx context.Context, db DBConn, op, trackingRef, localHead, remoteHead, mergeBase string) error {
	e := &UnrelatedHistoryError{
		Op:         op,
		Ref:        trackingRef,
		LocalHead:  localHead,
		RemoteHead: remoteHead,
		MergeBase:  mergeBase,
	}
	e.LocalStart = firstCommitAfter(ctx, db, mergeBase, localHead)
	e.RemoteStart = firstCommitAfter(ctx, db, mergeBase, remoteHead)
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_log('"+remoteHead+".."+localHead+"')").Scan(&n); err == nil {
		e.LocalCount = n
	}
	return e
}

// firstCommitAfter returns the oldest commit on tip's side of base (the
// whole history of tip when base is ""), or nil when it cannot be read.
// Best effort: it only colors the refusal message.
func firstCommitAfter(ctx context.Context, db DBConn, base, tip string) *CommitInfo {
	if !isSafeHash(tip) || (base != "" && !isSafeHash(base)) {
		return nil
	}
	rng := tip
	if base != "" {
		rng = base + ".." + tip
	}
	// dolt_log takes its revision as a literal; both are validated hashes.
	row := db.QueryRowContext(ctx,
		"SELECT commit_hash, committer, message, CAST(date AS CHAR) FROM dolt_log('"+rng+"') "+
			"ORDER BY commit_order ASC, date ASC LIMIT 1")
	return scanCommitInfo(row)
}

func scanCommitInfo(row *sql.Row) *CommitInfo {
	var c CommitInfo
	var date string
	if err := row.Scan(&c.Hash, &c.Author, &c.Message, &date); err != nil {
		return nil
	}
	c.Date = parseDoltDate(date)
	return &c
}

func parseDoltDate(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// isSafeHash reports whether s can be inlined into a quoted SQL literal: a
// Dolt commit hash is base32 alphanumerics.
func isSafeHash(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}
