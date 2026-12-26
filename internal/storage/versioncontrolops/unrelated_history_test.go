package versioncontrolops

import (
	"context"
	"errors"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// These tests pin the GH#8733 checks' contract over a scripted DBConn, query
// by query: only positive evidence refuses, every failed read lets the pull or
// push go ahead (fail open), and *UnrelatedHistoryError is the only error
// either check returns. A check that errored on a server route would
// otherwise look exactly like "the histories are related".

const (
	uhLocal  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	uhRemote = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	uhBase   = "cccccccccccccccccccccccccccccccc"
	uhMerge  = "dddddddddddddddddddddddddddddddd"
	uhOld    = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	uhNew    = "ffffffffffffffffffffffffffffffff"

	uhQueryResolve     = "SELECT HASHOF(?)"
	uhQueryTrackingRef = "SELECT hash FROM dolt_remote_branches WHERE name = ?"
	uhQueryHead        = "SELECT HASHOF('HEAD')"
	uhQueryBranchHead  = "SELECT HASHOF(?)"
	uhQueryMergeBase   = "SELECT DOLT_MERGE_BASE(?, ?)"
	uhStmtFetch        = "CALL DOLT_FETCH(?, ?)"
)

var errUHRead = errors.New("i/o timeout")

func uhQueryTablesAsOf(commit string) string {
	return "SHOW TABLES AS OF '" + commit + "'"
}

func uhQueryMerges(rng string) string {
	return "SELECT commit_hash, committer, message, CAST(date AS CHAR), parents FROM dolt_log('" + rng + "', '--merges', '--parents')"
}

func uhQueryFirstCommit(rng string) string {
	return "SELECT commit_hash, committer, message, CAST(date AS CHAR) FROM dolt_log('" + rng + "') ORDER BY commit_order ASC, date ASC LIMIT 1"
}

// uhTrackingRef answers the tracking ref's lookup: HASHOF resolves it to
// hash, or, for hash "", fails as it does for a ref that does not exist, and
// dolt_remote_branches does not list it either.
func uhTrackingRef(m sqlmock.Sqlmock, hash string) {
	if hash != "" {
		m.ExpectQuery(uhQueryResolve).WithArgs("origin/main").WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow(hash))
		return
	}
	m.ExpectQuery(uhQueryResolve).WithArgs("origin/main").WillReturnError(errors.New("branch not found: origin/main"))
	m.ExpectQuery(uhQueryTrackingRef).WithArgs("remotes/origin/main").WillReturnRows(sqlmock.NewRows([]string{"hash"}))
}

// uhTrackingRefUnresolvable answers a lookup HASHOF fails; listed says
// whether dolt_remote_branches lists the ref, and a nil listed fails that
// read too.
func uhTrackingRefUnresolvable(m sqlmock.Sqlmock, listed *bool) {
	m.ExpectQuery(uhQueryResolve).WithArgs("origin/main").WillReturnError(errUHRead)
	q := m.ExpectQuery(uhQueryTrackingRef).WithArgs("remotes/origin/main")
	switch {
	case listed == nil:
		q.WillReturnError(errUHRead)
	case *listed:
		q.WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow(uhRemote))
	default:
		q.WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	}
}

var uhListed, uhUnlisted = true, false

func uhHead(m sqlmock.Sqlmock, hash string) {
	m.ExpectQuery(uhQueryHead).WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow(hash))
}

func uhBranchHead(m sqlmock.Sqlmock, hash string) {
	m.ExpectQuery(uhQueryBranchHead).WithArgs("main").WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow(hash))
}

func uhMergeBaseIs(m sqlmock.Sqlmock, a, b, base string) {
	m.ExpectQuery(uhQueryMergeBase).WithArgs(a, b).WillReturnRows(sqlmock.NewRows([]string{"mb"}).AddRow(base))
}

func uhNoCommonAncestor(m sqlmock.Sqlmock, a, b string) {
	m.ExpectQuery(uhQueryMergeBase).WithArgs(a, b).WillReturnError(errors.New("error: no common ancestor"))
}

// uhTables answers SHOW TABLES AS OF commit; issues says whether the commit
// holds the beads schema.
func uhTables(m sqlmock.Sqlmock, commit string, issues bool) {
	rows := sqlmock.NewRows([]string{"Tables_in_beads"}).AddRow("dolt_ignore")
	if issues {
		rows.AddRow("issues")
	}
	m.ExpectQuery(uhQueryTablesAsOf(commit)).WillReturnRows(rows)
}

// uhMerges answers the merge scan of rng with one merge of uhOld and uhNew,
// or none.
func uhMerges(m sqlmock.Sqlmock, rng string, oneMerge bool) {
	rows := sqlmock.NewRows([]string{"commit_hash", "committer", "message", "date", "parents"})
	if oneMerge {
		rows.AddRow(uhMerge, "an older bd", "Merge branch 'origin/main'", "2026-01-02 03:04:05", uhOld+", "+uhNew)
	}
	m.ExpectQuery(uhQueryMerges(rng)).WillReturnRows(rows)
}

// uhFetch answers the push's fetch of origin main, the refresh CheckOutgoing
// runs before it reads the tracking ref; a non-nil err fails it.
func uhFetch(m sqlmock.Sqlmock, err error) {
	e := m.ExpectExec(uhStmtFetch).WithArgs("origin", "main")
	if err != nil {
		e.WillReturnError(err)
		return
	}
	e.WillReturnResult(sqlmock.NewResult(0, 0))
}

// checkOutgoing runs CheckOutgoing for main against origin/main, with a fetch
// that runs uhStmtFetch on db, as versioncontrolops.Push's does.
func checkOutgoing(db DBConn) error {
	ctx := context.Background()
	return CheckOutgoing(ctx, db, "main", "origin/main", func() error {
		_, err := db.ExecContext(ctx, uhStmtFetch, "origin", "main")
		return err
	})
}

func uhFirstCommit(m sqlmock.Sqlmock, rng, hash, date string) {
	m.ExpectQuery(uhQueryFirstCommit(rng)).WillReturnRows(
		sqlmock.NewRows([]string{"commit_hash", "committer", "message", "date"}).AddRow(hash, "someone", "first", date))
}

type uhCase struct {
	name   string
	expect func(m sqlmock.Sqlmock)
	// check inspects the refusal; nil means the check must return nil.
	check func(t *testing.T, e *UnrelatedHistoryError)
}

func runUHCases(t *testing.T, cases []uhCase, call func(DBConn) error) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()
			tc.expect(mock)

			got := call(db)
			var uh *UnrelatedHistoryError
			if got != nil && !errors.As(got, &uh) {
				t.Fatalf("returned %v (%T): the only error the check may return is *UnrelatedHistoryError", got, got)
			}
			switch {
			case tc.check == nil && got != nil:
				t.Fatalf("refused (%v), want nil: only positive evidence refuses", got)
			case tc.check != nil && got == nil:
				t.Fatal("returned nil, want a refusal")
			case tc.check != nil:
				if !errors.Is(got, ErrUnrelatedHistory) {
					t.Errorf("errors.Is(%v, ErrUnrelatedHistory) = false", got)
				}
				tc.check(t, uh)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("queries: %v", err)
			}
		})
	}
}

func wantMergeRefusal(op, remoteHead string) func(*testing.T, *UnrelatedHistoryError) {
	return func(t *testing.T, e *UnrelatedHistoryError) {
		t.Helper()
		if e.Op != op || e.Ref != "origin/main" || e.Merge == nil || e.Merge.Hash != uhMerge ||
			e.MergeParents != [2]string{uhOld, uhNew} || e.RemoteHead != remoteHead {
			t.Errorf("refusal = %+v, want op %q, ref origin/main, merge %s of %s and %s, remote head %q",
				e, op, uhMerge, uhOld, uhNew, remoteHead)
		}
		if e.FetchErr != nil {
			t.Errorf("refusal carries fetch error %v, want none", e.FetchErr)
		}
	}
}

// wantPushRefusalAfterFailedFetch is a push refused on the whole history
// because its fetch failed with an error that does not say the remote lacks
// the branch: the refusal carries that error, as wantFetchErr spells it.
func wantPushRefusalAfterFailedFetch(wantFetchErr string) func(*testing.T, *UnrelatedHistoryError) {
	return func(t *testing.T, e *UnrelatedHistoryError) {
		t.Helper()
		if e.Op != "push" || e.Merge == nil || e.Merge.Hash != uhMerge || e.RemoteHead != "" {
			t.Errorf("refusal = %+v, want a push refusal over merge %s with no remote head", e, uhMerge)
		}
		if e.FetchErr == nil || e.FetchErr.Error() != wantFetchErr {
			t.Errorf("refusal's fetch error = %v, want %q", e.FetchErr, wantFetchErr)
		}
		if strings.Contains(e.Error(), wantFetchErr) {
			t.Errorf("Error() = %q quotes the fetch error: it must stay free of transport words", e.Error())
		}
	}
}

func TestCheckIncomingRefusesOnlyOnEvidence(t *testing.T) {
	cases := []uhCase{
		{
			name: "no common ancestor refuses",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhNoCommonAncestor(m, uhLocal, uhRemote)
				m.ExpectQuery(uhQueryFirstCommit(uhLocal)).WillReturnError(errUHRead)
				m.ExpectQuery(uhQueryFirstCommit(uhRemote)).WillReturnError(errUHRead)
			},
			check: func(t *testing.T, e *UnrelatedHistoryError) {
				if e.Op != "pull" || e.MergeBase != "" || e.LocalHead != uhLocal || e.RemoteHead != uhRemote || e.Merge != nil {
					t.Errorf("refusal = %+v, want a pull tip finding with no merge base", e)
				}
				if e.LocalStart != nil || e.RemoteStart != nil || e.RemoteNewer() || e.LocalNewer() {
					t.Errorf("unreadable starts must leave the side unknown: %+v", e)
				}
			},
		},
		{
			name: "a shared base without the beads schema refuses",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhBase)
				uhTables(m, uhBase, false)
				uhFirstCommit(m, uhBase+".."+uhLocal, uhOld, "2026-01-01 00:00:00")
				uhFirstCommit(m, uhBase+".."+uhRemote, uhNew, "2026-02-01 00:00:00")
			},
			check: func(t *testing.T, e *UnrelatedHistoryError) {
				if e.MergeBase != uhBase || e.LocalStart == nil || e.RemoteStart == nil {
					t.Fatalf("refusal = %+v, want merge base %s and both starts", e, uhBase)
				}
				if !e.RemoteNewer() || e.LocalNewer() {
					t.Errorf("remote starts later: RemoteNewer=%v LocalNewer=%v, want true, false", e.RemoteNewer(), e.LocalNewer())
				}
			},
		},
		{
			name: "a shared base holding the beads schema merges",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhBase)
				uhTables(m, uhBase, true)
				uhMerges(m, uhLocal+".."+uhRemote, false)
			},
		},
		{
			name: "a tracking ref already in the branch has nothing to merge",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhRemote)
			},
		},
		{
			name: "an incoming merge of unrelated histories refuses",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhLocal) // a fast-forward
				uhMerges(m, uhLocal+".."+uhRemote, true)
				uhNoCommonAncestor(m, uhOld, uhNew)
			},
			check: wantMergeRefusal("pull", uhRemote),
		},
		{
			name: "an incoming merge of related histories merges",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhLocal)
				uhMerges(m, uhLocal+".."+uhRemote, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				uhTables(m, uhBase, true)
			},
		},
		{
			name:   "no tracking ref has nothing to merge",
			expect: func(m sqlmock.Sqlmock) { uhTrackingRef(m, "") },
		},
	}
	runUHCases(t, cases, func(db DBConn) error { return CheckIncoming(context.Background(), db, "origin/main") })
}

// TestCheckIncomingDatesTheSidesOfAnIncomingMerge: the clone that ran the
// squash and a stale clone both meet a merge of the old and the squashed
// history on the remote, the stale one through the old parent. The refusal
// dates the history this clone's head is on against the merge's other one,
// so the guidance tells only the squasher to publish its history again.
func TestCheckIncomingDatesTheSidesOfAnIncomingMerge(t *testing.T) {
	const older, newer = "2026-01-01 00:00:00", "2026-02-01 00:00:00"
	// The remote carries merge uhMerge of uhOld and uhNew, which share only
	// the schema-less uhBase; this clone fast-forwards onto it.
	incomingMerge := func(m sqlmock.Sqlmock) {
		uhTrackingRef(m, uhRemote)
		uhHead(m, uhLocal)
		uhMergeBaseIs(m, uhLocal, uhRemote, uhLocal)
		uhMerges(m, uhLocal+".."+uhRemote, true)
		uhMergeBaseIs(m, uhOld, uhNew, uhBase)
		uhTables(m, uhBase, false)
	}
	onlyRelatedTo := func(m sqlmock.Sqlmock, parent string) {
		for _, p := range []string{uhOld, uhNew} {
			if p == parent {
				uhMergeBaseIs(m, uhLocal, p, uhLocal)
				continue
			}
			uhMergeBaseIs(m, uhLocal, p, uhBase)
			uhTables(m, uhBase, false)
		}
	}
	wantSides := func(localStart, remoteStart string, localNewer, remoteNewer bool) func(*testing.T, *UnrelatedHistoryError) {
		return func(t *testing.T, e *UnrelatedHistoryError) {
			t.Helper()
			wantMergeRefusal("pull", uhRemote)(t, e)
			switch {
			case localStart == "" && (e.LocalStart != nil || e.RemoteStart != nil):
				t.Errorf("starts = %+v, %+v, want none: bd cannot tell this clone's side", e.LocalStart, e.RemoteStart)
			case localStart != "" && (e.LocalStart == nil || e.RemoteStart == nil ||
				e.LocalStart.Hash != localStart || e.RemoteStart.Hash != remoteStart):
				t.Errorf("starts = %+v, %+v, want %s on this clone's side and %s on the other", e.LocalStart, e.RemoteStart, localStart, remoteStart)
			}
			if e.LocalNewer() != localNewer || e.RemoteNewer() != remoteNewer {
				t.Errorf("LocalNewer=%v RemoteNewer=%v, want %v, %v", e.LocalNewer(), e.RemoteNewer(), localNewer, remoteNewer)
			}
		}
	}
	runUHCases(t, []uhCase{
		{
			name: "the squasher is on the newer history",
			expect: func(m sqlmock.Sqlmock) {
				incomingMerge(m)
				onlyRelatedTo(m, uhNew)
				uhFirstCommit(m, uhBase+".."+uhNew, uhNew, newer)
				uhFirstCommit(m, uhBase+".."+uhOld, uhOld, older)
			},
			check: wantSides(uhNew, uhOld, true, false),
		},
		{
			name: "a stale clone is on the old history",
			expect: func(m sqlmock.Sqlmock) {
				incomingMerge(m)
				onlyRelatedTo(m, uhOld)
				uhFirstCommit(m, uhBase+".."+uhOld, uhOld, older)
				uhFirstCommit(m, uhBase+".."+uhNew, uhNew, newer)
			},
			check: wantSides(uhOld, uhNew, false, true),
		},
		{
			name: "a clone on both histories is undecided",
			expect: func(m sqlmock.Sqlmock) {
				incomingMerge(m)
				uhMergeBaseIs(m, uhLocal, uhOld, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhNew, uhLocal)
			},
			check: wantSides("", "", false, false),
		},
		{
			name: "an unreadable side is undecided and still refuses",
			expect: func(m sqlmock.Sqlmock) {
				incomingMerge(m)
				m.ExpectQuery(uhQueryMergeBase).WithArgs(uhLocal, uhOld).WillReturnError(errUHRead)
			},
			check: wantSides("", "", false, false),
		},
		{
			name: "unreadable start dates are undecided",
			expect: func(m sqlmock.Sqlmock) {
				incomingMerge(m)
				onlyRelatedTo(m, uhNew)
				m.ExpectQuery(uhQueryFirstCommit(uhBase + ".." + uhNew)).WillReturnError(errUHRead)
				m.ExpectQuery(uhQueryFirstCommit(uhBase + ".." + uhOld)).WillReturnError(errUHRead)
			},
			check: wantSides("", "", false, false),
		},
	}, func(db DBConn) error { return CheckIncoming(context.Background(), db, "origin/main") })
}

func TestCheckIncomingFailsOpen(t *testing.T) {
	cases := []uhCase{
		{
			name:   "tracking ref unreadable",
			expect: func(m sqlmock.Sqlmock) { uhTrackingRefUnresolvable(m, nil) },
		},
		{
			name:   "tracking ref listed but unresolvable",
			expect: func(m sqlmock.Sqlmock) { uhTrackingRefUnresolvable(m, &uhListed) },
		},
		{
			name: "tracking ref not a hash",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(uhQueryResolve).WithArgs("origin/main").
					WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow("x'); DROP TABLE issues; --"))
				m.ExpectQuery(uhQueryTrackingRef).WithArgs("remotes/origin/main").
					WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("x'); DROP TABLE issues; --"))
			},
		},
		{
			name: "HEAD unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				m.ExpectQuery(uhQueryHead).WillReturnError(errUHRead)
			},
		},
		{
			name: "merge base fails for another reason",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				m.ExpectQuery(uhQueryMergeBase).WithArgs(uhLocal, uhRemote).WillReturnError(errUHRead)
			},
		},
		{
			name: "base tree unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhBase)
				m.ExpectQuery(uhQueryTablesAsOf(uhBase)).WillReturnError(errUHRead)
			},
		},
		{
			name: "merge scan unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhLocal)
				m.ExpectQuery(uhQueryMerges(uhLocal + ".." + uhRemote)).WillReturnError(errUHRead)
			},
		},
		{
			name: "merge parents unrelatable",
			expect: func(m sqlmock.Sqlmock) {
				uhTrackingRef(m, uhRemote)
				uhHead(m, uhLocal)
				uhMergeBaseIs(m, uhLocal, uhRemote, uhLocal)
				uhMerges(m, uhLocal+".."+uhRemote, true)
				m.ExpectQuery(uhQueryMergeBase).WithArgs(uhOld, uhNew).WillReturnError(errUHRead)
			},
		},
	}
	runUHCases(t, cases, func(db DBConn) error { return CheckIncoming(context.Background(), db, "origin/main") })
}

func TestCheckOutgoingRefusesOnlyOnEvidence(t *testing.T) {
	cases := []uhCase{
		{
			name: "an outgoing merge of unrelated histories refuses",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhRemote+".."+uhLocal, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				uhTables(m, uhBase, false)
			},
			check: wantMergeRefusal("push", uhRemote),
		},
		{
			name: "outgoing ordinary merges push",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhRemote+".."+uhLocal, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				uhTables(m, uhBase, true)
			},
		},
		{
			name: "nothing to push",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhRemote)
			},
		},
		{
			// A remote name this clone never fetched (a second name for the
			// squashed remote's URL) has no tracking ref, yet Dolt would
			// fast-forward it onto the merge: the whole history is checked.
			name: "no tracking ref checks every merge in the history",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRefUnresolvable(m, &uhUnlisted)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhNoCommonAncestor(m, uhOld, uhNew)
			},
			check: wantMergeRefusal("push", ""),
		},
		{
			name: "no tracking ref and a healthy history push",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, "")
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				uhTables(m, uhBase, true)
			},
		},
		{
			// A tracking ref the fetch did not refresh may name a merge this
			// clone pushed before the remote was forced back to the squash,
			// and would hide it: it is not read at all, and the whole history
			// is checked, as for a new, empty remote. The fetch's error rides
			// on the refusal: it does not show the remote lacks the merge.
			name: "a failed fetch checks every merge in the history",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, errUHRead)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhNoCommonAncestor(m, uhOld, uhNew)
			},
			check: wantPushRefusalAfterFailedFetch("i/o timeout"),
		},
		{
			// Dolt quotes the stored remote URL, credentials included.
			name: "a failed fetch's error is redacted",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, errors.New("fetch from origin/main: fatal: unable to access 'https://bot:s3cret@example.com/org/repo/': Could not resolve host"))
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhNoCommonAncestor(m, uhOld, uhNew)
			},
			check: wantPushRefusalAfterFailedFetch("fetch from origin/main: fatal: unable to access 'https://example.com/org/repo/': Could not resolve host"),
		},
		{
			name: "a failed fetch and a healthy history push",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, errUHRead)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				uhTables(m, uhBase, true)
			},
		},
	}
	runUHCases(t, cases, checkOutgoing)
}

// TestCheckOutgoingRemoteWithoutTheBranch: a fetch that fails because the
// remote has no such branch (a new, empty remote, or one holding other
// branches) is what a first push meets. The whole history is checked, as for
// any failed fetch, but the refusal carries no fetch error: here the remote
// really holds nothing the push could re-publish over, so the caller may
// offer the force push. Each message is Dolt's own for that case.
func TestCheckOutgoingRemoteWithoutTheBranch(t *testing.T) {
	var cases []uhCase
	for name, msg := range map[string]string{
		"remote without Dolt data":      "fetch from origin/main: fetch failed: no branches found in remote 'origin'",
		"git repository with no commit": `fetch from origin/main: git remote has no branches: cannot push to "file:///r/empty.git"; initialize the repository with an initial branch/commit first`,
		"remote with other branches":    "fetch from origin/main: fetch failed: invalid ref spec: 'main'",
		"branch not found":              "Error 1105 (HY000): branch not found: main",
	} {
		cases = append(cases, uhCase{
			name: name,
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, errors.New(msg))
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhLocal, true)
				uhNoCommonAncestor(m, uhOld, uhNew)
			},
			check: wantMergeRefusal("push", ""),
		})
	}
	runUHCases(t, cases, checkOutgoing)
}

// TestCheckOutgoingWithoutAFetchTrustsNoTrackingRef: a caller that passes no
// fetch gets the whole-history check; the tracking ref, which only says what
// this clone last saw, is never read.
func TestCheckOutgoingWithoutAFetchTrustsNoTrackingRef(t *testing.T) {
	runUHCases(t, []uhCase{{
		name: "nil fetch",
		expect: func(m sqlmock.Sqlmock) {
			uhBranchHead(m, uhLocal)
			uhMerges(m, uhLocal, true)
			uhNoCommonAncestor(m, uhOld, uhNew)
		},
		check: wantMergeRefusal("push", ""),
	}}, func(db DBConn) error { return CheckOutgoing(context.Background(), db, "main", "origin/main", nil) })
}

func TestCheckOutgoingFailsOpen(t *testing.T) {
	cases := []uhCase{
		{
			// Unreadable is not absent: it must not turn into a scan, nor a
			// refusal.
			name:   "tracking ref unreadable",
			expect: func(m sqlmock.Sqlmock) { uhFetch(m, nil); uhTrackingRefUnresolvable(m, nil) },
		},
		{
			name:   "tracking ref listed but unresolvable",
			expect: func(m sqlmock.Sqlmock) { uhFetch(m, nil); uhTrackingRefUnresolvable(m, &uhListed) },
		},
		{
			name: "branch head unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				m.ExpectQuery(uhQueryBranchHead).WithArgs("main").WillReturnError(errUHRead)
			},
		},
		{
			name: "a failed fetch and an unreadable branch head",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, errUHRead)
				m.ExpectQuery(uhQueryBranchHead).WithArgs("main").WillReturnError(errUHRead)
			},
		},
		{
			name: "merge scan unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhLocal)
				m.ExpectQuery(uhQueryMerges(uhRemote + ".." + uhLocal)).WillReturnError(errUHRead)
			},
		},
		{
			name: "whole-history scan unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, "")
				uhBranchHead(m, uhLocal)
				m.ExpectQuery(uhQueryMerges(uhLocal)).WillReturnError(errUHRead)
			},
		},
		{
			name: "merge parents unrelatable",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhRemote+".."+uhLocal, true)
				m.ExpectQuery(uhQueryMergeBase).WithArgs(uhOld, uhNew).WillReturnError(errUHRead)
			},
		},
		{
			name: "merge base tree unreadable",
			expect: func(m sqlmock.Sqlmock) {
				uhFetch(m, nil)
				uhTrackingRef(m, uhRemote)
				uhBranchHead(m, uhLocal)
				uhMerges(m, uhRemote+".."+uhLocal, true)
				uhMergeBaseIs(m, uhOld, uhNew, uhBase)
				m.ExpectQuery(uhQueryTablesAsOf(uhBase)).WillReturnError(errUHRead)
			},
		},
	}
	runUHCases(t, cases, checkOutgoing)
}

// TestUnrelatedHistoryErrorSides pins which side the guidance calls newer:
// equal or unreadable start dates say nothing either way.
func TestUnrelatedHistoryErrorSides(t *testing.T) {
	at := func(s string) *CommitInfo { return &CommitInfo{Date: parseDoltDate(s)} }
	for _, tc := range []struct {
		name                    string
		local, remote           *CommitInfo
		remoteNewer, localNewer bool
	}{
		{name: "remote later", local: at("2026-01-01 00:00:00"), remote: at("2026-02-01 00:00:00"), remoteNewer: true},
		{name: "local later", local: at("2026-02-01 00:00:00"), remote: at("2026-01-01 00:00:00"), localNewer: true},
		{name: "same date", local: at("2026-01-01 00:00:00"), remote: at("2026-01-01 00:00:00")},
		{name: "unreadable dates", local: at("not a date"), remote: at("also not")},
		{name: "unknown start", local: at("2026-01-01 00:00:00")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &UnrelatedHistoryError{LocalStart: tc.local, RemoteStart: tc.remote}
			if got := e.RemoteNewer(); got != tc.remoteNewer {
				t.Errorf("RemoteNewer() = %v, want %v", got, tc.remoteNewer)
			}
			if got := e.LocalNewer(); got != tc.localNewer {
				t.Errorf("LocalNewer() = %v, want %v", got, tc.localNewer)
			}
		})
	}
}
