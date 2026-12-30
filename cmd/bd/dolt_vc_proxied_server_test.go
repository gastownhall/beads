package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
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
