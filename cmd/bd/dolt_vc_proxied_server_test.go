package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// newSqlmockProxiedRemoteStore is a proxiedRemoteStore over a sqlmock
// database, for a workspace whose .beads is beadsDir.
func newSqlmockProxiedRemoteStore(t *testing.T, beadsDir string) (*proxiedRemoteStore, sqlmock.Sqlmock, *sqlmockMaintenanceProvider) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	provider := &sqlmockMaintenanceProvider{db: db}
	return newProxiedRemoteStore(provider, beadsDir), mock, provider
}

// writeRepoStateRemote records remote name at url in dir/.dolt/repo_state.json,
// the file Dolt persists its remotes in.
func writeRepoStateRemote(t *testing.T, dir, name, url string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"head":"refs/heads/main","remotes":{"` + name + `":{"name":"` + name + `","url":"` + url + `","fetch_specs":["refs/heads/*:refs/remotes/` + name + `/*"],"params":{}}}}`
	if err := os.WriteFile(filepath.Join(dir, ".dolt", "repo_state.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestProxiedRemoteStoreRemoteSurface pins the adapter's SQL: each method is
// the versioncontrolops primitive the direct stores use, on the provider's
// pinned connection.
func TestProxiedRemoteStoreRemoteSurface(t *testing.T) {
	ctx := context.Background()
	st, mock, provider := newSqlmockProxiedRemoteStore(t, t.TempDir())

	mock.ExpectQuery("SELECT name, url, params FROM dolt_remotes").
		WillReturnRows(sqlmock.NewRows([]string{"name", "url", "params"}).
			AddRow("origin", "file:///tmp/remote.git", `{"git_ref":"refs/dolt/custom"}`))
	remotes, err := st.ListRemotes(ctx)
	if err != nil || len(remotes) != 1 || remotes[0].Name != "origin" || remotes[0].Ref != "refs/dolt/custom" {
		t.Fatalf("ListRemotes = %+v, %v", remotes, err)
	}

	mock.ExpectExec(`CALL DOLT_REMOTE\('add', \?, \?\)`).WithArgs("origin", "file:///tmp/remote.git").
		WillReturnResult(sqlmock.NewResult(0, 0))
	if err := st.AddRemote(ctx, "origin", "file:///tmp/remote.git"); err != nil {
		t.Fatalf("AddRemote: %v", err)
	}
	mock.ExpectExec(`CALL DOLT_REMOTE\('add', '--ref', \?, \?, \?\)`).WithArgs("refs/dolt/x", "mirror", "file:///tmp/m.git").
		WillReturnResult(sqlmock.NewResult(0, 0))
	if err := st.AddRemoteWithRef(ctx, "mirror", "file:///tmp/m.git", "refs/dolt/x"); err != nil {
		t.Fatalf("AddRemoteWithRef: %v", err)
	}
	mock.ExpectExec(`CALL DOLT_REMOTE\('remove', \?\)`).WithArgs("mirror").
		WillReturnResult(sqlmock.NewResult(0, 0))
	if err := st.RemoveRemote(ctx, "mirror"); err != nil {
		t.Fatalf("RemoveRemote: %v", err)
	}
	mock.ExpectQuery(`SELECT DOLT_HASHOF\('HEAD'\), DOLT_HASHOF_DB\('HEAD'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"c", "r"}).AddRow("commit-hash", "root-hash"))
	if commit, root, err := readHeadHashes(ctx, st); err != nil || commit != "commit-hash" || root != "root-hash" {
		t.Fatalf("readHeadHashes(adapter) = %q, %q, %v", commit, root, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if provider.runs != 5 {
		t.Fatalf("provider runs = %d, want one pinned connection per call (5)", provider.runs)
	}
}

// TestProxiedRemoteStorePersistedRemotes pins the GH#2118 cold-start veto on
// the proxied route: the server's empty dolt_remotes is not proof of a
// remote-less workspace while <root>/<database>/.dolt/repo_state.json records
// one, so hasConfiguredRemote answers true and git-origin adoption is a no-op.
// The database is the one the provider opened, asked of the server.
func TestProxiedRemoteStorePersistedRemotes(t *testing.T) {
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "")
	ctx := context.Background()

	t.Run("recorded on disk", func(t *testing.T) {
		beadsDir := t.TempDir()
		writeRepoStateRemote(t, filepath.Join(beadsDir, "dolt", "acme"), "origin", "file:///srv/remote.git")
		st, mock, _ := newSqlmockProxiedRemoteStore(t, beadsDir)
		mock.ExpectQuery("SELECT name, url, params FROM dolt_remotes").
			WillReturnRows(sqlmock.NewRows([]string{"name", "url", "params"}))
		mock.ExpectQuery(`SELECT DATABASE\(\)`).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("acme"))

		configured, err := hasConfiguredRemote(ctx, st)
		if err != nil || !configured {
			t.Fatalf("hasConfiguredRemote = %v, %v; want the persisted remote to count", configured, err)
		}
		infos := st.PersistedRemoteInfos() // cached database: no second query
		if len(infos) != 1 || infos[0].Name != "origin" || infos[0].URL != "file:///srv/remote.git" {
			t.Fatalf("PersistedRemoteInfos = %+v", infos)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("nothing anywhere", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		mock.ExpectQuery("SELECT name, url, params FROM dolt_remotes").
			WillReturnRows(sqlmock.NewRows([]string{"name", "url", "params"}))
		mock.ExpectQuery(`SELECT DATABASE\(\)`).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("acme"))
		if !hasNoRemoteConfigured(ctx, st) {
			t.Fatal("hasNoRemoteConfigured = false on a workspace with no remote anywhere")
		}
	})

	t.Run("listing fails", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		listErr := errors.New("server went away")
		mock.ExpectQuery("SELECT name, url, params FROM dolt_remotes").WillReturnError(listErr)
		if hasNoRemoteConfigured(ctx, st) {
			t.Fatal("a failed listing must not read as no remote")
		}
	})

	t.Run("database unknown", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		mock.ExpectQuery(`SELECT DATABASE\(\)`).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow(nil))
		if got := st.PersistedRemoteInfos(); got != nil {
			t.Fatalf("PersistedRemoteInfos with no database selected = %+v, want nil", got)
		}
	})
}

// TestProxiedRemoteStoreEnsureDoltRemote drives `bd dolt remote add`'s
// decision code over the adapter: a remote recorded only on disk at the same
// URL is registered on the server with its recorded spelling, not reported as
// added fresh or overwritten.
func TestProxiedRemoteStoreEnsureDoltRemote(t *testing.T) {
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "")
	beadsDir := t.TempDir()
	writeRepoStateRemote(t, filepath.Join(beadsDir, "dolt", "acme"), "origin", "file:///srv/remote.git")
	st, mock, _ := newSqlmockProxiedRemoteStore(t, beadsDir)
	mock.ExpectQuery("SELECT name, url, params FROM dolt_remotes").
		WillReturnRows(sqlmock.NewRows([]string{"name", "url", "params"}))
	mock.ExpectQuery(`SELECT DATABASE\(\)`).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("acme"))
	mock.ExpectExec(`CALL DOLT_REMOTE\('add', \?, \?\)`).WithArgs("origin", "file:///srv/remote.git").
		WillReturnResult(sqlmock.NewResult(0, 0))

	confirmed := false
	result, err := ensureDoltRemote(context.Background(), st, "origin", "file:///srv/remote.git",
		func(string, string, string, string) bool { confirmed = true; return true })
	if err != nil || result.Canceled || confirmed {
		t.Fatalf("ensureDoltRemote = %+v, %v (asked to confirm: %v)", result, err, confirmed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestReadHeadHashesPeelsDecorators keeps the direct path's answer: a decorated
// store is asked through its innermost HeadHasher, and a value with none says
// so.
func TestReadHeadHashesPeelsDecorators(t *testing.T) {
	if _, _, err := readHeadHashes(context.Background(), struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "does not report them") {
		t.Fatalf("readHeadHashes(no hasher) err = %v", err)
	}
}

func expectNothingPending(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status s")).
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
}

func expectActiveBranch(mock sqlmock.Sqlmock, branch string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT active_branch()")).
		WillReturnRows(sqlmock.NewRows([]string{"b"}).AddRow(branch))
}

// TestProxiedRemoteStorePush pins the push's statements on its one pinned
// connection: the GH#5433 pre-push commit check, the session's active branch,
// and CALL DOLT_PUSH with --user (DOLT_REMOTE_USER) for the default remote
// only, as server mode sends it. A failed transfer comes back as a
// RemoteTransferError whose text is the redacted DOLT_PUSH error, so the
// command bodies' classifiers read it as they do on the direct routes.
func TestProxiedRemoteStorePush(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "hosted-user")
	ctx := context.Background()

	t.Run("default remote sends the user", func(t *testing.T) {
		st, mock, provider := newSqlmockProxiedRemoteStore(t, t.TempDir())
		expectNothingPending(mock)
		expectActiveBranch(mock, "main")
		mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_PUSH('--user', ?, ?, ?)")).WithArgs("hosted-user", "origin", "main").
			WillReturnResult(sqlmock.NewResult(0, 0))
		if err := st.Push(ctx); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		if provider.runs != 1 {
			t.Fatalf("provider runs = %d, want the whole push on one connection", provider.runs)
		}
	})

	t.Run("named remote, forced, sends no user", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		expectNothingPending(mock)
		expectActiveBranch(mock, "main")
		mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_PUSH('--force', ?, ?)")).WithArgs("mirror", "main").
			WillReturnResult(sqlmock.NewResult(0, 0))
		if err := st.PushRemote(ctx, "mirror", true); err != nil {
			t.Fatalf("PushRemote: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("pending work is committed first", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status s")).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(2))
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-Am', ?, '--author', ?)")).
			WithArgs("bd: commit pending before push", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("abc"))
		expectActiveBranch(mock, "main")
		mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_PUSH('--user', ?, ?, ?)")).WithArgs("hosted-user", "origin", "main").
			WillReturnResult(sqlmock.NewResult(0, 0))
		if err := st.Push(ctx); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("transfer failure is typed and redacted", func(t *testing.T) {
		st, mock, _ := newSqlmockProxiedRemoteStore(t, t.TempDir())
		expectNothingPending(mock)
		expectActiveBranch(mock, "main")
		mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_PUSH('--user', ?, ?, ?)")).
			WillReturnError(errors.New("failed to push to https://user:s3cret@example.com/org/db: permission denied"))
		err := st.Push(ctx)
		var transfer *versioncontrolops.RemoteTransferError
		if !errors.As(err, &transfer) || transfer.Procedure != "DOLT_PUSH" || transfer.Remote != "origin" {
			t.Fatalf("Push err = %#v, want a DOLT_PUSH RemoteTransferError for origin", err)
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("push error leaks the stored credentials: %v", err)
		}
		if proxiedTransferNote(err) == "" {
			t.Fatalf("an unclassified transfer failure gets no server-environment note: %v", err)
		}
	})
}

// TestProxiedTransferNote pins the note's classification: only a failure of
// the transfer itself, and only one no specific classifier explains, gets the
// server-environment note.
func TestProxiedTransferNote(t *testing.T) {
	transfer := func(msg string) error {
		return &versioncontrolops.RemoteTransferError{Procedure: "DOLT_PUSH", Remote: "origin", Err: errors.New(msg)}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"unclassified transfer failure", transfer("push to origin/main: permission denied (publickey)"), true},
		{"wrapped by the sync loop", fmt.Errorf("push: %w", transfer("push to origin/main: authentication required")), true},
		{"fetch failure", &versioncontrolops.RemoteTransferError{Procedure: "DOLT_FETCH", Remote: "origin", Err: errors.New("fetch from origin/main: 403 Forbidden")}, true},
		{"not a transfer failure", errors.New("permission denied"), false},
		{"push race", transfer("push to origin/main: the branch is behind its remote counterpart (non-fast-forward)"), false},
		{"diverged histories", transfer("push to origin/main: no common ancestor"), false},
		{"dangling reference", transfer("push to origin/main: Found dangling references to chunk abc"), false},
		{"remote not found", transfer("push to mirror/main: remote 'mirror' not found"), false},
		{"no remote", transfer("push to origin/main: no remote"), false},
		{"merge conflict", &versioncontrolops.RemoteTransferError{Procedure: "DOLT_FETCH", Err: &versioncontrolops.MergeConflictsError{Conflicts: []storage.Conflict{{Field: "config"}}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxiedTransferNote(tc.err) != ""; got != tc.want {
				t.Fatalf("proxiedTransferNote(%v) given = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	var b strings.Builder
	printProxiedTransferNote(&b, transfer("push to origin/main: permission denied"))
	for _, want := range []string{"bd dolt stop", "environment of", "*TOKEN*", "ssh-agent"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("note is missing %q:\n%s", want, b.String())
		}
	}
	if strings.Count(b.String(), "Note:") != 1 {
		t.Errorf("note printed %d times, want once:\n%s", strings.Count(b.String(), "Note:"), b.String())
	}
}

// TestProxiedPullSchemaGuard pins the pre-merge schema guard: a remote ahead
// of this database is refused, with the message naming which case it is; a
// remote at or behind it, or one whose version cannot be read (every pre-1.4
// remote), merges.
func TestProxiedPullSchemaGuard(t *testing.T) {
	const ref = "remotes/origin/main"
	t.Run("remote past this binary", func(t *testing.T) {
		err := proxiedPullSchemaDecision(ref, 120, 100, 110)
		var se *proxiedPullSchemaError
		if !errors.As(err, &se) {
			t.Fatalf("decision = %v, want a refusal", err)
		}
		for _, want := range []string{"migrated by a newer bd (v120; this bd knows up to v110)", "upgrade bd, and every client"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q is missing %q", err, want)
			}
		}
	})
	t.Run("remote ahead within this binary", func(t *testing.T) {
		err := proxiedPullSchemaDecision(ref, 105, 100, 110)
		if err == nil {
			t.Fatal("a remote ahead of this database merged")
		}
		for _, want := range []string{"another clone migrated the remote to schema v105", "this database is at v100",
			"does not take a schema migration", "bd dolt stop", "dolt pull origin main", "nothing was merged"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q is missing %q", err, want)
			}
		}
	})
	t.Run("remote at or behind this database", func(t *testing.T) {
		for _, remote := range []int{100, 90} {
			if err := proxiedPullSchemaDecision(ref, remote, 100, 110); err != nil {
				t.Fatalf("remote v%d against local v100: %v, want a merge", remote, err)
			}
		}
	})
	t.Run("remote version unreadable", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		mock.ExpectBegin()
		// By the fetched commit's hash: inside the transaction, AS OF a ref
		// name still resolves to the ref before the fetch.
		mock.ExpectQuery(regexp.QuoteMeta("SELECT DOLT_HASHOF(?)")).WithArgs("origin/main").
			WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow("fetchedhash0"))
		mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES AS OF 'fetchedhash0' LIKE 'schema_migrations'")).
			WillReturnRows(sqlmock.NewRows([]string{"Tables"}))
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := proxiedPullSchemaGuard(context.Background(), tx, ref); err != nil {
			t.Fatalf("guard on a ref with no schema_migrations = %v, want a merge", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("the guard read more than the remote's cursor: %v", err)
		}
	})
}

// TestDoltPullProxiedStrategyRefused: `bd dolt pull --strategy` on a
// proxied-server workspace refuses with a plain error naming the release and
// the conflict route, before any provider call, and the flag's usage string is
// unchanged (Gas City 1.6.0 compares it exactly).
func TestDoltPullProxiedStrategyRefused(t *testing.T) {
	oldMode, oldProvider := proxiedServerMode, uowProvider
	t.Cleanup(func() { proxiedServerMode, uowProvider = oldMode, oldProvider })
	proxiedServerMode = true
	uowProvider = nil
	if err := doltPullCmd.Flags().Set("strategy", "theirs"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = doltPullCmd.Flags().Set("strategy", "") })

	var runErr error
	_, stderr := captureStdio(t, func() { runErr = doltPullCmd.RunE(doltPullCmd, nil) })
	if code, ok := exitCodeFromError(runErr); !ok || code != 1 {
		t.Fatalf("RunE = %v, want exit 1", runErr)
	}
	for _, want := range []string{"--strategy is not supported in proxied-server mode in this release", "names the route"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr is missing %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "not initialized") {
		t.Fatalf("the refusal reached the provider:\n%s", stderr)
	}
	const usage = "Conflict resolution strategy for conflicts the auto-resolver declines: 'ours' or 'theirs' (embedded storage only, #4992)"
	if got := doltPullCmd.Flags().Lookup("strategy").Usage; got != usage {
		t.Fatalf("--strategy usage changed (Gas City 1.6.0 compares it exactly):\n got %q\nwant %q", got, usage)
	}
}

// TestProxiedPullFailureReport pins what a failed proxied pull adds after the
// shared guidance: the managed-local conflict route for a declined conflict
// (with the database's directory), the server-environment note for an
// unclassified fetch failure, and nothing for the schema refusal.
func TestProxiedPullFailureReport(t *testing.T) {
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "")
	beadsDir := t.TempDir()
	st, mock, _ := newSqlmockProxiedRemoteStore(t, beadsDir)
	mock.ExpectQuery(`SELECT DATABASE\(\)`).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("acme"))
	st.lastPullRemote, st.lastPullBranch = "origin", "main"

	_, conflict := captureStdio(t, func() {
		st.reportPullFailure(&versioncontrolops.MergeConflictsError{Conflicts: []storage.Conflict{{Field: "config"}}})
	})
	for _, want := range []string{"rolled back", "bd dolt stop", filepath.Join(beadsDir, "dolt", "acme"),
		"dolt pull origin main", "dolt conflicts resolve --ours <table>", "dolt commit -m"} {
		if !strings.Contains(conflict, want) {
			t.Errorf("conflict route is missing %q:\n%s", want, conflict)
		}
	}
	if strings.Contains(conflict, "Note: the transfer ran") {
		t.Errorf("a conflict got the credentials note:\n%s", conflict)
	}

	_, fetch := captureStdio(t, func() {
		st.reportPullFailure(&versioncontrolops.RemoteTransferError{Procedure: "DOLT_FETCH", Remote: "origin",
			Err: errors.New("fetch from origin/main: Permission denied (publickey)")})
	})
	if !strings.Contains(fetch, "Note: the transfer ran") {
		t.Errorf("an unclassified fetch failure got no credentials note:\n%s", fetch)
	}

	_, refused := captureStdio(t, func() {
		st.reportPullFailure(proxiedPullSchemaDecision("remotes/origin/main", 105, 100, 110))
	})
	if strings.TrimSpace(refused) != "" {
		t.Errorf("the schema refusal printed more than its error:\n%s", refused)
	}
}

// TestProxiedSyncOps pins the proxied sync loop's steps (proxiedSyncOps): every
// hook is wired (the loop never escalates on a hook it does not have), the
// conflict check reads dolt_conflicts, no-push publishes nothing, and a pull
// whose fetch fails is the typed, redacted transfer failure the loop reports,
// with nothing merged and the session flags reset.
func TestProxiedSyncOps(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	ctx := context.Background()

	st, mock, provider := newSqlmockProxiedRemoteStore(t, t.TempDir())
	ops := proxiedSyncOps(st, "", true)
	if ops.pull == nil || ops.conflicts == nil || ops.recompute == nil || ops.push == nil ||
		ops.dirtyFingerprint == nil || ops.mergeBlockers == nil {
		t.Fatalf("proxiedSyncOps left a step unwired: %+v", ops)
	}

	mock.ExpectQuery(regexp.QuoteMeta("SELECT `table`, num_conflicts FROM dolt_conflicts")).
		WillReturnRows(sqlmock.NewRows([]string{"table", "num_conflicts"}).AddRow("config", 1).AddRow("issues", 2))
	if tables, err := ops.conflicts(ctx); err != nil || strings.Join(tables, ",") != "config,issues" {
		t.Fatalf("conflicts = %v, %v", tables, err)
	}

	runs := provider.runs
	if err := ops.push(ctx); err != nil || provider.runs != runs {
		t.Fatalf("no-push push = %v after %d provider runs, want nil and none", err, provider.runs-runs)
	}

	expectNothingPending(mock)
	expectActiveBranch(mock, "main")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_branches WHERE name = ?")).WithArgs("main").
		WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("prehead"))
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_allow_commit_conflicts = 1")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_force_transaction_commit = 1")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH(?, ?)")).WithArgs("origin", "main").
		WillReturnError(errors.New("failed to get remote db: https://bob:t0ken@example.com/db: permission denied"))
	mock.ExpectRollback()
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_allow_commit_conflicts = 0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_force_transaction_commit = 0")).WillReturnResult(sqlmock.NewResult(0, 0))
	tables, err := ops.pull(ctx)
	var transfer *versioncontrolops.RemoteTransferError
	if len(tables) != 0 || !errors.As(err, &transfer) || transfer.Procedure != "DOLT_FETCH" {
		t.Fatalf("pull = %v, %v; want the DOLT_FETCH transfer failure", tables, err)
	}
	if strings.Contains(err.Error(), "t0ken") {
		t.Fatalf("pull error leaks credentials: %v", err)
	}
	if proxiedTransferNote(fmt.Errorf("pull: %w", err)) == "" {
		t.Fatal("the loop's wrapped fetch failure gets no server-environment note")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	// With publishing on, push is the proxied push to the named remote.
	named := proxiedSyncOps(st, "mirror", false)
	expectNothingPending(mock)
	expectActiveBranch(mock, "main")
	mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_PUSH(?, ?)")).WithArgs("mirror", "main").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := named.push(ctx); err != nil {
		t.Fatalf("push to mirror: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
