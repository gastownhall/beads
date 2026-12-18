package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/types"
)

// GH#8733: the recovery guidance a refused pull or push prints. These pin
// what the guidance tells the operator to run, without a Dolt store: the
// embedded tests in dolt_unrelated_history_embedded_test.go run the recipes.

func renderUnrelated(e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) string {
	var buf bytes.Buffer
	renderUnrelatedHistoryGuidance(&buf, e, r)
	return buf.String()
}

func unrelatedStart(date string) *versioncontrolops.CommitInfo {
	t, err := time.Parse(time.DateTime, date)
	if err != nil {
		panic(err)
	}
	return &versioncontrolops.CommitInfo{Hash: "abcdefabcdefabcdef", Message: "first", Date: t}
}

func staleCloneRefusal(ref string) *versioncontrolops.UnrelatedHistoryError {
	return &versioncontrolops.UnrelatedHistoryError{
		Op: "pull", Ref: ref, LocalHead: "localhead", RemoteHead: "remotehead", MergeBase: "rootcommit",
		LocalStart:  unrelatedStart("2026-01-01 00:00:00"),
		RemoteStart: unrelatedStart("2026-02-01 00:00:00"),
	}
}

func requireInOrder(t *testing.T, out string, wants ...string) {
	t.Helper()
	at := 0
	for _, want := range wants {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("guidance lacks %q after what precedes it:\n%s", want, out)
		}
		at += i + len(want)
	}
}

// bd bootstrap takes no remote: it clones sync.remote. The recipe points
// sync.remote at the remote that refused, unless it already names it, and
// never prints a URL that carries credentials.
func TestUnrelatedRecipeBootstrapsTheRefusedRemote(t *testing.T) {
	for _, tc := range []struct {
		name, remoteURL, syncRemote string
		wantStep                    string // "" = no sync.remote step
	}{
		{name: "sync.remote already names the remote", remoteURL: "git+file:///r/squashed", syncRemote: "git+file:///r/squashed"},
		{name: "sync.remote names another remote", remoteURL: "git+file:///r/squashed", syncRemote: "git+file:///r/other",
			wantStep: "bd config set sync.remote git+file:///r/squashed"},
		{name: "sync.remote unset", remoteURL: "git+file:///r/squashed",
			wantStep: "bd config set sync.remote git+file:///r/squashed"},
		{name: "remote URL unreadable", syncRemote: "git+file:///r/other",
			wantStep: "bd config set sync.remote <peer's URL>"},
		{name: "remote URL with credentials", remoteURL: "https://user:s3cret@dolt.example.com/org/db", syncRemote: "git+file:///r/other",
			wantStep: "bd config set sync.remote <peer's URL>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &unrelatedRecovery{storeDir: "/w/.beads/embeddeddolt", remote: "peer", remoteURL: tc.remoteURL, syncRemote: tc.syncRemote}
			out := renderUnrelated(staleCloneRefusal("peer/main"), r)
			if strings.Contains(out, "s3cret") {
				t.Fatalf("guidance prints a remote password:\n%s", out)
			}
			if tc.wantStep == "" {
				if strings.Contains(out, "bd config set sync.remote") {
					t.Fatalf("guidance re-points sync.remote at the remote it already names:\n%s", out)
				}
				requireInOrder(t, out, "Re-bootstrap this clone from peer", "1. bd export --all -o stale-clone.jsonl",
					"2. mv /w/.beads/embeddeddolt /w/.beads/embeddeddolt.stale", "3. bd bootstrap")
				return
			}
			requireInOrder(t, out, "Re-bootstrap this clone from peer", "1. bd export --all -o stale-clone.jsonl",
				"2. "+tc.wantStep, "3. mv /w/.beads/embeddeddolt", "4. bd bootstrap", "re-clone peer's history",
				"5. bd import --dry-run --json stale-clone.jsonl", "6. bd import stale-clone.jsonl")
		})
	}
}

// The import rule the recipe states is the real one: for a bead both sides
// hold, the copy updated later replaces the other as a whole.
func TestUnrelatedRecipeStatesTheImportRule(t *testing.T) {
	r := &unrelatedRecovery{remote: "origin", remoteURL: "u", syncRemote: "u"}
	out := renderUnrelated(staleCloneRefusal("origin/main"), r)
	requireInOrder(t, out,
		"bd import --dry-run --json stale-clone.jsonl",
		"bd import replaces a bead origin also holds with this clone's copy, as a whole,",
		"only when this clone's copy was updated later: then origin's edits to it are",
		"lost, and otherwise this clone's are.",
		`replace under "updated_issues"; to keep origin's copy of one, delete its line`,
		"from stale-clone.jsonl before the import.")
	if strings.Contains(out, "keeps the remote's copy") {
		t.Fatalf("guidance repeats the old, false import rule:\n%s", out)
	}
}

func diffEntries(kind string, ids ...string) []*storage.DiffEntry {
	var out []*storage.DiffEntry
	for _, id := range ids {
		out = append(out, &storage.DiffEntry{IssueID: id, DiffType: kind, NewValue: &types.Issue{Title: "title of " + id}})
	}
	return out
}

// A force push drops what the remote holds beyond this clone: the guidance
// lists it before any step, has it carried over first, and puts reset-data,
// which makes the drop permanent, last.
// mergeOnRemote is a pull refused over a merge the remote carries, made by
// an older bd, with no side decided yet.
func mergeOnRemote() *versioncontrolops.UnrelatedHistoryError {
	return &versioncontrolops.UnrelatedHistoryError{
		Op: "pull", Ref: "origin/main", LocalHead: "localhead", RemoteHead: "remotehead",
		Merge:        &versioncontrolops.CommitInfo{Hash: "0123456789abcdef", Author: "old bd", Date: time.Now()},
		MergeParents: [2]string{"oldtip", "squashtip"},
	}
}

func TestUnrelatedForcePushGuidanceListsWhatItDrops(t *testing.T) {
	// The squasher: this clone is on the merge's newer history.
	merge := mergeOnRemote()
	merge.LocalStart, merge.RemoteStart = unrelatedStart("2026-02-01 00:00:00"), unrelatedStart("2026-01-01 00:00:00")
	r := &unrelatedRecovery{
		remote: "origin", remoteURL: "u", syncRemote: "u",
		remoteOnly: &unrelatedHistoryListing{From: "localhead", To: "remotehead",
			Only: diffEntries("added", "uh-new"), Differ: diffEntries("modified", "uh-chg")},
	}
	out := renderUnrelated(merge, r)
	requireInOrder(t, out,
		"Refusing to merge origin/main: it carries commit 0123456789ab",
		"This clone holds the squashed history (it starts at abcdefabcdef  2026-02-01 00:00 UTC",
		"A force push drops what origin/main holds beyond this clone:",
		"Only in origin/main (1):", "uh-new  title of uh-new",
		"Differ from this clone (1):", "uh-chg  title of uh-chg",
		"1. Carry over first",
		"2. bd dolt push --force origin",
		"3. Re-create every other clone, the one that made commit 0123456789ab first:",
		"bd export --all there, replace its database with a fresh clone of the",
		"remote, then bd import the export; the refusal bd prints there gives the",
		"steps for its storage. bd bootstrap alone keeps an existing store.",
		"4. Last, once nothing is missing: bd dolt remote reset-data origin --yes",
		"pull\n       first if another clone pushed since step 2.")
	for _, never := range []string{"Do not push from this clone", "Save this clone's beads now", "could not tell"} {
		if strings.Contains(out, never) {
			t.Errorf("the squasher's guidance says %q:\n%s", never, out)
		}
	}

	r.remoteOnly = &unrelatedHistoryListing{From: "localhead", To: "remotehead"}
	if out := renderUnrelated(merge, r); !strings.Contains(out, "origin/main holds no bead this clone lacks or holds differently.") {
		t.Fatalf("an empty listing is not reported as such:\n%s", out)
	}
	r.remoteOnly = &unrelatedHistoryListing{Err: errors.New("diff failed")}
	if out := renderUnrelated(merge, r); !strings.Contains(out, "drops whatever origin/main holds beyond this clone (bd could not list it: diff failed)") {
		t.Fatalf("a failed listing is not reported as such:\n%s", out)
	}
}

// The squasher, pulling before it published the squash, gets the same
// force-push guidance, with what the push would drop.
func TestUnrelatedLocalNewerGuidancePublishesTheSquash(t *testing.T) {
	e := staleCloneRefusal("origin/main")
	e.LocalStart, e.RemoteStart = e.RemoteStart, e.LocalStart
	r := &unrelatedRecovery{storeDir: "/w/.beads/dolt", remote: "origin", remoteURL: "u", syncRemote: "u",
		remoteOnly: &unrelatedHistoryListing{Only: diffEntries("added", "uh-late")}}
	out := renderUnrelated(e, r)
	requireInOrder(t, out,
		"This clone's history was rewritten or re-created on 2026-02-01 00:00 UTC, after the remote's.",
		"If you squashed it on purpose", "Only in origin/main (1):", "uh-late",
		"2. bd dolt push --force origin", "3. Re-create every other clone:",
		"replace its database with a fresh clone of the", "bd bootstrap alone keeps an existing store.",
		"4. Last, once nothing is missing: bd dolt remote reset-data origin --yes",
		"If this store was created by mistake", "mv /w/.beads/dolt /w/.beads/dolt.unrelated", "bd bootstrap")
	if strings.Contains(out, "Re-bootstrap this clone from") {
		t.Fatalf("the clone holding the newer history is told to re-bootstrap from the remote:\n%s", out)
	}
}

// Equal or unreadable start dates say nothing about which side is newer: the
// guidance gives both recoveries instead of calling this clone the newer one.
func TestUnrelatedGuidanceWithUndecidableSides(t *testing.T) {
	for name, e := range map[string]*versioncontrolops.UnrelatedHistoryError{
		"same date": func() *versioncontrolops.UnrelatedHistoryError {
			e := staleCloneRefusal("origin/main")
			e.RemoteStart = unrelatedStart("2026-01-01 00:00:00")
			return e
		}(),
		"unknown start": func() *versioncontrolops.UnrelatedHistoryError {
			e := staleCloneRefusal("origin/main")
			e.RemoteStart = nil
			return e
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			out := renderUnrelated(e, &unrelatedRecovery{remote: "origin", remoteURL: "u", syncRemote: "u"})
			requireInOrder(t, out, "One side's history was squashed", "If the remote's is the new history",
				"Re-bootstrap this clone from origin", "If this clone's is the new history:", "bd dolt push --force origin")
			if strings.Contains(out, "after the remote's") || strings.Contains(out, "after this clone was made") {
				t.Fatalf("guidance names a newer side the dates do not show:\n%s", out)
			}
		})
	}
}

// A push whose fetch found no branch on the remote (a new, empty one, or one
// bd could not fetch) was checked against the whole history: the guidance
// says so and covers a new, empty remote.
func TestUnrelatedPushGuidanceWithoutTrackingRef(t *testing.T) {
	e := &versioncontrolops.UnrelatedHistoryError{
		Op: "push", Ref: "mirror/main", LocalHead: "localhead",
		Merge: &versioncontrolops.CommitInfo{Hash: "0123456789abcdef"}, MergeParents: [2]string{"a", "b"},
	}
	out := renderUnrelated(e, &unrelatedRecovery{store: unrelatedStoreLocal, storeDir: "/w/.beads/embeddeddolt",
		remote: "mirror", remoteURL: "u", syncRemote: "u"})
	requireInOrder(t, out,
		"Refusing to push to mirror/main: this clone's history holds commit 0123456789ab",
		"mirror has no main branch yet (a new remote has none), so bd checked every",
		"merge in this clone's history.",
		"If mirror is a new, empty remote", "'bd dolt push --force mirror'.")
	if strings.Contains(out, "Only in this clone") {
		t.Fatalf("guidance lists local-only beads against a remote tip it never read:\n%s", out)
	}
	// A remote with no such branch holds no history to re-create this clone
	// from, nor the squashed one (GH#8733 review).
	for _, never := range []string{"Re-bootstrap this clone", "mv ", "bd bootstrap", "If mirror holds the squashed"} {
		if strings.Contains(out, never) {
			t.Errorf("guidance for a remote with no such branch says %q:\n%s", never, out)
		}
	}
}

// A stale clone meets the merge on the remote through the merge's old
// parent, as the squasher does through the squashed one. It holds the old
// history: it must not be told it holds the squash, nor to force-push, which
// would publish the old history again (GH#8733 review). It saves its beads
// now and is re-created from the remote once the squash is back.
func TestUnrelatedMergeGuidanceForACloneOnTheOldHistory(t *testing.T) {
	e := mergeOnRemote()
	e.LocalStart, e.RemoteStart = unrelatedStart("2026-01-01 00:00:00"), unrelatedStart("2026-02-01 00:00:00")
	r := &unrelatedRecovery{storeDir: "/w/.beads/embeddeddolt", remote: "origin", remoteURL: "u", syncRemote: "u",
		local: &unrelatedHistoryListing{Only: diffEntries("added", "uh-mine")}}
	out := renderUnrelated(e, r)
	requireInOrder(t, out,
		"Refusing to merge origin/main: it carries commit 0123456789ab",
		"This clone holds the old history, which the squash of 2026-02-01 00:00 UTC replaced.",
		"Do not push from this clone, not even with --force",
		"The squashed history starts at:  abcdefabcdef  2026-02-01 00:00 UTC  first",
		"Re-create this clone from origin once the squash is back, carrying its beads over:",
		"1. Wait until origin holds the squashed history again: bd dolt pull then",
		"\n     no longer names commit 0123456789ab.",
		"2. bd export --all -o stale-clone.jsonl",
		"3. mv /w/.beads/embeddeddolt /w/.beads/embeddeddolt.stale",
		"4. bd bootstrap",
		"5. bd import --dry-run --json stale-clone.jsonl",
		"6. bd import stale-clone.jsonl",
		"Only in this clone (1):", "uh-mine")
	// Beads written while it waits must come along: the export that is
	// imported comes after the wait, never before it (GH#8733 review).
	for _, never := range []string{"such as this one", "bd dolt push --force", "This clone holds the squashed history", "reset-data", "could not tell", "Save this clone's beads now"} {
		if strings.Contains(out, never) {
			t.Errorf("a clone on the old history is told %q:\n%s", never, out)
		}
	}
}

// When bd cannot tell which history this clone is on, the guidance names the
// condition for each recovery instead of calling this clone the squasher.
func TestUnrelatedMergeGuidanceWithAnUndecidableSide(t *testing.T) {
	r := &unrelatedRecovery{storeDir: "/w/.beads/dolt", remote: "origin", remoteURL: "u", syncRemote: "u"}
	out := renderUnrelated(mergeOnRemote(), r)
	requireInOrder(t, out,
		"Refusing to merge origin/main: it carries commit 0123456789ab",
		"bd could not tell which of the two histories this clone holds.",
		"If it holds only the squashed history (it ran the squash, or was re-created",
		"2. bd dolt push --force origin",
		"If it holds the old history:",
		"Do not push from this clone, not even with --force",
		"1. Wait until origin holds the squashed history again",
		"2. bd export --all -o stale-clone.jsonl")
	if strings.Contains(out, "such as this one") || strings.Contains(out, "The squashed history starts at") {
		t.Fatalf("guidance names a side it could not tell:\n%s", out)
	}
}

func TestPrintUnrelatedHistoryGuidanceIgnoresOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("connection refused"), fmt.Errorf("pull: %w", errors.New("diverged"))} {
		if printUnrelatedHistoryGuidance(context.Background(), nil, err) {
			t.Errorf("printUnrelatedHistoryGuidance(%v) = true, want false", err)
		}
	}
	if !isUnrelatedHistoryErr(fmt.Errorf("sync: %w", staleCloneRefusal("origin/main"))) {
		t.Error("a wrapped refusal is not recognized")
	}
}

// The recipe replaces this clone's database where it lives (GH#8733 review).
// Moving a directory under .beads replaces only an embedded store: bd's own
// server holds a moved store open and bd bootstrap's clone then fails on it
// (Error 1007), so that server is stopped first; a database on a shared or
// external server is not under .beads at all, so it is backed up, dropped
// there and the server restarted before bd bootstrap clones it again.
func TestUnrelatedRecipeForEachStorage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		r     unrelatedRecovery
		wants []string // in order
		never []string
	}{
		{
			name: "embedded",
			r:    unrelatedRecovery{store: unrelatedStoreLocal, storeDir: "/w/.beads/embeddeddolt"},
			wants: []string{"1. bd export --all -o stale-clone.jsonl",
				"2. mv /w/.beads/embeddeddolt /w/.beads/embeddeddolt.stale", "3. bd bootstrap", "5. bd import stale-clone.jsonl"},
			never: []string{"bd dolt stop", "DROP DATABASE", "Dolt server at"},
		},
		{
			name: "bd's own server",
			r:    unrelatedRecovery{store: unrelatedStoreOwnServer, storeDir: "/w/.beads/dolt"},
			wants: []string{"1. bd export --all -o stale-clone.jsonl",
				"2. bd dolt stop   # bd's server for this clone holds the store open",
				"3. mv /w/.beads/dolt /w/.beads/dolt.stale", "4. bd bootstrap", "6. bd import stale-clone.jsonl"},
			never: []string{"DROP DATABASE", "Dolt server at"},
		},
		{
			name: "external server",
			r:    unrelatedRecovery{store: unrelatedStoreExternalServer, database: "uh", server: "db.example.com:3307", storeDir: "/w/.beads/dolt"},
			wants: []string{"  This clone's database, uh, is on the Dolt server at db.example.com:3307,",
				"  not under .beads, so it is replaced there; the server's other databases",
				"  are left alone. Every clone that uses it shares it: replace it once,",
				"1. bd export --all -o stale-clone.jsonl",
				"2. bd backup init <path>", "3. bd backup sync",
				"4. bd sql 'DROP DATABASE `uh`'   # this clone's database only",
				"5. Restart the Dolt server at db.example.com:3307 (bd does not run it)",
				"6. bd bootstrap   # clone origin's history into a new uh",
				"8. bd import stale-clone.jsonl"},
			never: []string{"mv ", "bd dolt stop", "bd dolt start"},
		},
		{
			// Shared-server mode is externally managed: no bd command starts
			// the shared server on its own, so after the stop the recipe
			// starts it itself, or bd bootstrap cannot reach it and the
			// clone is left with its database dropped (GH#8733 review).
			name: "bd's shared server",
			r:    unrelatedRecovery{store: unrelatedStoreSharedServer, database: "uh", server: "127.0.0.1:3308"},
			wants: []string{"This clone's database, uh, is on the Dolt server at 127.0.0.1:3308,",
				"1. bd export --all -o stale-clone.jsonl", "2. bd backup init <path>", "3. bd backup sync",
				"4. bd sql 'DROP DATABASE `uh`'",
				"5. bd dolt stop   # restart bd's shared server: this interrupts every workspace on it",
				"6. bd dolt start   # bd's shared server does not start again on its own",
				"7. bd bootstrap", "9. bd import stale-clone.jsonl"},
			never: []string{"mv ", "Restart the Dolt server at", "the next bd command starts"},
		},
		{
			name: "server database whose name the quoting cannot carry",
			r:    unrelatedRecovery{store: unrelatedStoreExternalServer, database: "a`b"},
			wants: []string{"This clone's database, <this clone's database>, is on the Dolt server at <its address>,",
				"bd sql 'DROP DATABASE `<this clone's database>`'"},
			never: []string{"a`b", "mv "},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.r
			r.remote, r.remoteURL, r.syncRemote = "origin", "u", "u"
			out := renderUnrelated(staleCloneRefusal("origin/main"), &r)
			requireInOrder(t, out, append([]string{"Re-bootstrap this clone from origin, carrying its beads over:"}, tc.wants...)...)
			for _, never := range tc.never {
				if strings.Contains(out, never) {
					t.Errorf("the %s recipe says %q:\n%s", tc.name, never, out)
				}
			}
		})
	}
}

// The other recipes that replace this clone's database take the same steps:
// the "store created by mistake" branch, and a clone on the old history that
// waits for the squash first.
func TestUnrelatedServerRecipeInEveryBranch(t *testing.T) {
	r := &unrelatedRecovery{store: unrelatedStoreExternalServer, database: "uh", server: "db.example.com:3307",
		remote: "origin", remoteURL: "u", syncRemote: "u"}

	squasher := staleCloneRefusal("origin/main")
	squasher.LocalStart, squasher.RemoteStart = squasher.RemoteStart, squasher.LocalStart
	out := renderUnrelated(squasher, r)
	requireInOrder(t, out, "If this store was created by mistake (an accidental bd init), re-bootstrap instead:",
		"    This clone's database, uh, is on the Dolt server at db.example.com:3307,",
		"bd backup sync", "bd sql 'DROP DATABASE `uh`'", "Restart the Dolt server at db.example.com:3307", "bd bootstrap",
		"Do not use 'bd dolt push --force' for that case")
	if strings.Contains(out, "mv ") {
		t.Errorf("the accidental-init recipe moves a directory for a server database:\n%s", out)
	}

	oldSide := mergeOnRemote()
	oldSide.LocalStart, oldSide.RemoteStart = unrelatedStart("2026-01-01 00:00:00"), unrelatedStart("2026-02-01 00:00:00")
	out = renderUnrelated(oldSide, r)
	requireInOrder(t, out, "Re-create this clone from origin once the squash is back",
		"1. Wait until origin holds the squashed history again", "2. bd export --all -o stale-clone.jsonl",
		"bd sql 'DROP DATABASE `uh`'", "Restart the Dolt server at db.example.com:3307", "bd bootstrap",
		"bd import stale-clone.jsonl")
	if strings.Contains(out, "mv ") {
		t.Errorf("the old-history recipe moves a directory for a server database:\n%s", out)
	}
}

// Where the database lives follows the server the store dials: bd's own
// server for this workspace, bd's shared server, or one bd does not run.
func TestUnrelatedServerKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		ep   doltserver.Endpoint
		want unrelatedStoreKind
	}{
		{name: "bd's own server", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeOwned}, want: unrelatedStoreOwnServer},
		{name: "shared-server mode", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeExternal, SharedServer: true}, want: unrelatedStoreSharedServer},
		{name: "the shared server's port", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeOwned, PortSharedServer: true}, want: unrelatedStoreSharedServer},
		{name: "explicit dolt_server_port", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeExternal}, want: unrelatedStoreExternalServer},
		{name: "another host", ep: doltserver.Endpoint{Host: "db.example.com", Mode: doltserver.ServerModeExternal}, want: unrelatedStoreExternalServer},
		{name: "a unix socket", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeOwned, Socket: "/run/dolt.sock"}, want: unrelatedStoreExternalServer},
		{name: "a gateway credential", ep: doltserver.Endpoint{Host: "127.0.0.1", Mode: doltserver.ServerModeOwned, CredentialCommand: "token"}, want: unrelatedStoreExternalServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unrelatedServerKind(tc.ep); got != tc.want {
				t.Errorf("unrelatedServerKind(%+v) = %d, want %d", tc.ep, got, tc.want)
			}
		})
	}
}

// A push whose fetch failed for any reason other than the remote lacking the
// branch could not see what the remote holds, which may be the merge itself:
// the guidance names the failure and offers no force push, which would
// overwrite what other clones pushed, nor the steps that replace this
// clone's database, which the push needs only if bd refuses it again once
// the remote can be fetched (GH#8733 review).
func TestUnrelatedPushGuidanceAfterAFailedFetch(t *testing.T) {
	e := &versioncontrolops.UnrelatedHistoryError{
		Op: "push", Ref: "origin/main", LocalHead: "localhead",
		Merge: &versioncontrolops.CommitInfo{Hash: "0123456789abcdef"}, MergeParents: [2]string{"a", "b"},
		FetchErr: errors.New("fetch from origin/main: fatal: '/r/remote.git' does not appear to be a git repository"),
	}
	for _, r := range []unrelatedRecovery{
		{store: unrelatedStoreLocal, storeDir: "/w/.beads/embeddeddolt"},
		{store: unrelatedStoreSharedServer, database: "uh", server: "127.0.0.1:3308"},
	} {
		r.remote, r.remoteURL, r.syncRemote = "origin", "u", "u"
		out := renderUnrelated(e, &r)
		requireInOrder(t, out,
			"Refusing to push to origin/main: this clone's history holds commit 0123456789ab",
			"bd could not fetch origin/main to see what the remote holds, so it checked every",
			"The fetch failed:",
			"fetch from origin/main: fatal: '/r/remote.git' does not appear to be a git repository",
			"Push again once origin can be fetched: if it already holds this merge, the push",
			"goes through; if not, bd refuses it again and then gives the steps to take.",
			"Until then, keep this clone's database as it is. Do not force-push")
		for _, never := range []string{"bd dolt push --force", "a new remote has none", "new, empty remote",
			"Re-bootstrap this clone", "mv ", "DROP DATABASE", "bd bootstrap"} {
			if strings.Contains(out, never) {
				t.Errorf("guidance after a failed fetch says %q:\n%s", never, out)
			}
		}
	}
}

// The recipe's commands take this clone's store directory and the refused
// remote's URL each as one shell argument (GH#8733 review): as it is when it
// is a plain word, quoted for the platform's shells when it is not, and a
// placeholder, with the value named escaped on the line after, when no
// quoting passes it on unchanged there (a quote, on every platform).
func TestUnrelatedRecipeQuotesPathsAndURLs(t *testing.T) {
	recipe := func(goos, storeDir, remoteURL string) string {
		return renderUnrelated(staleCloneRefusal("peer/main"), &unrelatedRecovery{store: unrelatedStoreLocal,
			storeDir: storeDir, remote: "peer", remoteURL: remoteURL, syncRemote: "u", goos: goos})
	}

	out := recipe("linux", "/home/al ice/My Project/.beads/embeddeddolt", "file:///srv/team remotes/beads")
	requireInOrder(t, out,
		"2. bd config set sync.remote 'file:///srv/team remotes/beads'   # bd bootstrap clones sync.remote",
		"3. mv '/home/al ice/My Project/.beads/embeddeddolt' '/home/al ice/My Project/.beads/embeddeddolt.stale'   # move the old store aside",
		"4. bd bootstrap")

	out = recipe("windows", `C:\Users\al ice\proj\.beads\embeddeddolt`, "file:///C:/team remotes/beads")
	requireInOrder(t, out,
		`2. bd config set sync.remote "file:///C:/team remotes/beads"`,
		`3. mv "C:\Users\al ice\proj\.beads\embeddeddolt" "C:\Users\al ice\proj\.beads\embeddeddolt.stale"`,
		"4. bd bootstrap")

	dir, url := "/home/o'neil/My Project/.beads/embeddeddolt", "file:///srv/o'neil/beads"
	out = recipe("linux", dir, url)
	requireInOrder(t, out,
		"2. bd config set sync.remote <peer's URL>   # bd bootstrap clones sync.remote",
		"\n     (<peer's URL>: "+remedy.EscapedValue(url)+")\n",
		"3. mv <the .beads Dolt data directory> <the .beads Dolt data directory>.stale   # move the old store aside",
		"\n     (<the .beads Dolt data directory>: "+remedy.EscapedValue(dir)+")\n",
		"4. bd bootstrap")
	if strings.Contains(out, "o'neil") {
		t.Errorf("the recipe prints a value no quoting carries as it is:\n%s", out)
	}

	// A plain path or URL is printed as it is.
	out = recipe("linux", "/w/.beads/embeddeddolt", "git+file:///r/remote.git")
	requireInOrder(t, out,
		"2. bd config set sync.remote git+file:///r/remote.git   # bd bootstrap clones sync.remote",
		"3. mv /w/.beads/embeddeddolt /w/.beads/embeddeddolt.stale   # move the old store aside")
}
