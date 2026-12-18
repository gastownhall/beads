package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/doltremote"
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
	// LocalStart and RemoteStart say where each history begins, so the
	// caller can tell the newer (squashed) one from the old one. For a
	// tip-to-tip finding they are the first commit after MergeBase on each
	// side. For a pull refused over Merge, LocalStart is where the merged
	// history this clone's head belongs to begins and RemoteStart where the
	// merge's other history begins, each the first commit after the
	// parents' shared commit; both are nil when bd cannot tell which of the
	// two this clone holds. Nil for a push.
	LocalStart  *CommitInfo
	RemoteStart *CommitInfo
	// Merge, when set, is an existing commit that already merged two
	// unrelated histories; MergeParents are its two parents.
	Merge        *CommitInfo
	MergeParents [2]string
	// FetchErr is set on a push refusal when the push's fetch of Ref failed
	// for a reason other than the remote lacking the branch (an unreachable
	// remote, a refused login): bd could not see what the remote holds, so
	// it checked this clone's whole history, and the remote may already hold
	// the merge. Redacted. Error() leaves it out: that text must stay free of
	// transport words.
	FetchErr error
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
// squashed remote, or, for a merge, a clone on the old history the merge
// brought back). False when either start is unknown.
func (e *UnrelatedHistoryError) RemoteNewer() bool {
	return e.LocalStart != nil && e.RemoteStart != nil && e.RemoteStart.Date.After(e.LocalStart.Date)
}

// LocalNewer reports whether the local side's history starts after the
// remote's: this clone holds the newer history (the squasher, before it
// published the squash, or, for a merge, a clone on the squashed history).
// False when either start is unknown, and when the two dates are equal or
// unreadable, which say nothing about which side is newer.
func (e *UnrelatedHistoryError) LocalNewer() bool {
	return e.LocalStart != nil && e.RemoteStart != nil && e.LocalStart.Date.After(e.RemoteStart.Date)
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
	remoteHead, err := trackingRefHash(ctx, db, trackingRef)
	if err != nil || remoteHead == "" {
		return nil // fail open, or nothing was fetched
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
	m, err := findUnrelatedMerge(ctx, db, localHead, remoteHead)
	if err != nil {
		return nil // fail open
	}
	if m == nil {
		return nil
	}
	e := &UnrelatedHistoryError{
		Op: "pull", Ref: trackingRef, LocalHead: localHead, RemoteHead: remoteHead,
		Merge: &m.info, MergeParents: m.parents,
	}
	e.LocalStart, e.RemoteStart = mergeSides(ctx, db, localHead, m)
	return e
}

// CheckOutgoing runs before a non-force push of branch to the remote whose
// remote-tracking ref for it is trackingRef (e.g. "origin/main"). It returns
// *UnrelatedHistoryError when a commit the push would publish is a merge of
// two unrelated histories, the commit that re-publishes a squashed remote's
// old history (GH#8733).
//
// fetch brings trackingRef up to date with the remote, over the route the
// push will take; CheckOutgoing calls it first. The commits it checks are
// then the ones in branch that the fetched ref lacks: what the push would
// publish. A tracking ref is only what this clone last fetched or pushed,
// and a clone that pushed such a merge keeps naming it after the squasher
// force-pushes the squash back over it; Dolt then fast-forwards the remote
// from the squash onto the merge, while a check of ref..branch sees nothing.
// So a ref the fetch did not refresh excludes nothing: when fetch is nil or
// fails, or no tracking ref exists after it, every merge in branch's history
// is checked. The price is a refusal on a push to a new, empty remote of a
// history that already holds such a merge (one an older bd made); 'bd dolt
// push --force' publishes it there. A fetch that failed for any reason other
// than the remote lacking the branch (remoteLacksBranch) does not show the
// remote is new, nor that it lacks the merge: the refusal carries that error
// as FetchErr, so the caller names it instead of offering the force push.
//
// Tip-to-tip relatedness is not checked here: a push whose tip does not
// descend from the remote's is not a fast-forward, and Dolt refuses it on its
// own. Force pushes are never checked: that is how a squash is published.
//
// Like CheckIncoming it fails open: any query error, including a fetched
// tracking ref that cannot be read, returns nil and the push goes ahead as
// before the guard; *UnrelatedHistoryError is the only error this returns,
// and a failed fetch alone never refuses.
func CheckOutgoing(ctx context.Context, db DBConn, branch, trackingRef string, fetch func() error) error {
	remoteHead, ok, fetchErr := refreshedRemoteHead(ctx, db, trackingRef, fetch)
	if !ok {
		return nil // fail open
	}
	localHead, err := resolveHash(ctx, db, branch)
	if err != nil || localHead == remoteHead {
		return nil // fail open, or nothing to push
	}
	m, err := findUnrelatedMerge(ctx, db, remoteHead, localHead)
	if err != nil || m == nil {
		return nil // fail open, or nothing to refuse
	}
	return &UnrelatedHistoryError{
		Op: "push", Ref: trackingRef, LocalHead: localHead, RemoteHead: remoteHead,
		Merge: &m.info, MergeParents: m.parents, FetchErr: fetchErr,
	}
}

// refreshedRemoteHead runs fetch, then reads trackingRef: the remote's tip,
// or "" (check the whole history) when fetch is nil, fails, or leaves no
// tracking ref. fetchErr is a fetch failure other than the remote lacking
// the branch, redacted. ok is false when the ref cannot be read after a
// fetch that succeeded, which fails the check open.
func refreshedRemoteHead(ctx context.Context, db DBConn, trackingRef string, fetch func() error) (remoteHead string, ok bool, fetchErr error) {
	if fetch == nil {
		return "", true, nil
	}
	if err := fetch(); err != nil {
		if remoteLacksBranch(err) {
			return "", true, nil
		}
		return "", true, doltremote.RedactError(err)
	}
	hash, err := trackingRefHash(ctx, db, trackingRef)
	if err != nil {
		return "", false, nil
	}
	return hash, true, nil
}

// remoteLacksBranch reports whether a failed fetch of one branch says the
// remote has no such branch: Dolt's "no branches found in remote" (a remote
// with no Dolt data, such as a new one), "git remote has no branches" (a git
// repository with no commit yet), "invalid ref spec" (a remote holding other
// branches) and "branch not found". Any other failure (the remote cannot be
// reached, a login is refused) says nothing about what the remote holds.
func remoteLacksBranch(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, absent := range []string{"no branches found in remote", "git remote has no branches", "invalid ref spec", "branch not found"} {
		if strings.Contains(msg, absent) {
			return true
		}
	}
	return false
}

// mergeCommit is a merge commit findUnrelatedMerge read from dolt_log.
type mergeCommit struct {
	info    CommitInfo
	parents []string
}

// unrelatedMerge is a merge commit whose two parents are unrelated
// histories, and base the only commit they share ("" for none).
type unrelatedMerge struct {
	info    CommitInfo
	parents [2]string
	base    string
}

// findUnrelatedMerge scans the merge commits reachable from to but not from
// (dolt_log('from..to')), or every merge reachable from to when from is "",
// and returns the first whose two parents are unrelated histories, or nil.
func findUnrelatedMerge(ctx context.Context, db DBConn, from, to string) (*unrelatedMerge, error) {
	merges, err := listMerges(ctx, db, from, to)
	if err != nil {
		return nil, err
	}
	// listMerges closed its rows before returning: db may be one session.
	for _, m := range merges {
		if len(m.parents) < 2 {
			continue
		}
		rel, err := relate(ctx, db, m.parents[0], m.parents[1])
		if err != nil {
			return nil, err
		}
		if rel.unrelated {
			return &unrelatedMerge{info: m.info, parents: [2]string{m.parents[0], m.parents[1]}, base: rel.mergeBase}, nil
		}
	}
	return nil, nil
}

// mergeSides dates the two histories m joined, from the pulling clone's
// side: local is where the history localHead belongs to begins, other where
// m's other history begins, each the first commit after the parents' shared
// commit. The one that begins later is the squashed history, so the refusal
// can tell the clone that holds the squash (it may publish it again) from a
// stale clone (any push from it would undo the squash): both reach this
// refusal, the stale one through the old parent. Both are nil when bd cannot
// tell which history localHead is on: it is related to neither parent or to
// both, or a read failed. Best effort, like firstCommitAfter: it only picks
// the guidance.
func mergeSides(ctx context.Context, db DBConn, localHead string, m *unrelatedMerge) (local, other *CommitInfo) {
	side := -1
	for i, parent := range m.parents {
		rel, err := relate(ctx, db, localHead, parent)
		if err != nil {
			return nil, nil
		}
		if rel.unrelated {
			continue
		}
		if side >= 0 {
			return nil, nil // on both histories
		}
		side = i
	}
	if side < 0 {
		return nil, nil
	}
	local = firstCommitAfter(ctx, db, m.base, m.parents[side])
	other = firstCommitAfter(ctx, db, m.base, m.parents[1-side])
	if local == nil || other == nil {
		return nil, nil
	}
	return local, other
}

// listMerges reads the merge commits in dolt_log(logRange(from, to)).
func listMerges(ctx context.Context, db DBConn, from, to string) ([]mergeCommit, error) {
	rng, err := logRange(from, to)
	if err != nil {
		return nil, err
	}
	// dolt_log takes its revision as a literal; logRange validated the hashes.
	rows, err := db.QueryContext(ctx,
		"SELECT commit_hash, committer, message, CAST(date AS CHAR), parents FROM dolt_log('"+rng+"', '--merges', '--parents')")
	if err != nil {
		return nil, fmt.Errorf("unrelated-history check: list merges %s: %w", shortRange(from, to), err)
	}
	defer rows.Close()
	var merges []mergeCommit
	for rows.Next() {
		var m mergeCommit
		var date string
		var parents sql.NullString
		if err := rows.Scan(&m.info.Hash, &m.info.Author, &m.info.Message, &date, &parents); err != nil {
			return nil, fmt.Errorf("unrelated-history check: scan merges: %w", err)
		}
		m.info.Date = parseDoltDate(date)
		m.parents = splitParents(parents.String)
		merges = append(merges, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unrelated-history check: list merges %s: %w", shortRange(from, to), err)
	}
	return merges, nil
}

// logRange is the dolt_log revision of the commits reachable from to but not
// from, or of to's whole history when from is "". Both are inlined into a
// quoted SQL literal, so both must be well-formed hashes.
func logRange(from, to string) (string, error) {
	if !isSafeHash(to) || (from != "" && !isSafeHash(from)) {
		return "", fmt.Errorf("unrelated-history check: unexpected commit hashes %q, %q", from, to)
	}
	if from == "" {
		return to, nil
	}
	return from + ".." + to, nil
}

func shortRange(from, to string) string {
	if from == "" {
		return shortHash(to)
	}
	return shortHash(from) + ".." + shortHash(to)
}

func splitParents(s string) []string {
	var parents []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			parents = append(parents, p)
		}
	}
	return parents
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

// trackingRefHash returns the hash of trackingRef ("origin/main"), "" when
// there is no such ref, and an error when it cannot be read.
//
// It resolves the ref with HASHOF, the resolver CALL DOLT_MERGE(trackingRef)
// uses, so a pull's check reads the commit its merge would merge. The
// dolt_remote_branches table does not serve: inside an explicit transaction
// it lists the refs as they were when the transaction began, and the server
// store's SQL pull fetches in the transaction it merges in, so the table
// still shows the pre-fetch tip (that is, the clone's own head) and every
// pull looked related. The table only tells an absent ref, which HASHOF
// cannot resolve either, from an unreadable one.
func trackingRefHash(ctx context.Context, db DBConn, trackingRef string) (string, error) {
	hash, resolveErr := resolveHash(ctx, db, trackingRef)
	if resolveErr == nil {
		return hash, nil
	}
	listed, err := trackingRefListed(ctx, db, trackingRef)
	if err != nil {
		return "", err
	}
	if listed {
		return "", resolveErr
	}
	return "", nil
}

// resolveHash is HASHOF(rev), the commit a branch or tracking ref names. It
// reads with QueryContext, not QueryRowContext, as trackingRefListed does: a
// connection that cannot read rows reports an error, so the check fails open
// instead of panicking.
func resolveHash(ctx context.Context, db DBConn, rev string) (string, error) {
	rows, err := db.QueryContext(ctx, "SELECT HASHOF(?)", rev)
	if err != nil {
		return "", fmt.Errorf("unrelated-history check: resolve %s: %w", rev, err)
	}
	if rows == nil {
		return "", fmt.Errorf("unrelated-history check: resolve %s: no rows", rev)
	}
	defer rows.Close()
	var hash sql.NullString
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", fmt.Errorf("unrelated-history check: resolve %s: %w", rev, err)
		}
		return "", fmt.Errorf("unrelated-history check: resolve %s: no row", rev)
	}
	if err := rows.Scan(&hash); err != nil {
		return "", fmt.Errorf("unrelated-history check: resolve %s: %w", rev, err)
	}
	if !hash.Valid || !isSafeHash(hash.String) {
		return "", fmt.Errorf("unrelated-history check: unexpected hash %q for %s", hash.String, rev)
	}
	return hash.String, nil
}

// trackingRefListed reports whether dolt_remote_branches lists trackingRef.
func trackingRefListed(ctx context.Context, db DBConn, trackingRef string) (bool, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT hash FROM dolt_remote_branches WHERE name = ?", "remotes/"+trackingRef)
	if err != nil {
		return false, err
	}
	if rows == nil {
		return false, fmt.Errorf("unrelated-history check: no rows for %s", trackingRef)
	}
	defer rows.Close()
	listed := rows.Next()
	return listed, rows.Err()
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
	return e
}

// firstCommitAfter returns the oldest commit on tip's side of base (the
// whole history of tip when base is ""), or nil when it cannot be read.
// Best effort: it only colors the refusal message.
func firstCommitAfter(ctx context.Context, db DBConn, base, tip string) *CommitInfo {
	rng, err := logRange(base, tip)
	if err != nil {
		return nil
	}
	// dolt_log takes its revision as a literal; logRange validated the hashes.
	row := db.QueryRowContext(ctx,
		"SELECT commit_hash, committer, message, CAST(date AS CHAR) FROM dolt_log('"+rng+"') "+
			"ORDER BY commit_order ASC, date ASC LIMIT 1")
	return scanCommitInfo(row)
}

func scanCommitInfo(row *sql.Row) *CommitInfo {
	if row == nil {
		return nil
	}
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
