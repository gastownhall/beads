//go:build unix

package server

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/privfile"
)

// TestRootAlreadySecuredEdgeCases builds root account states with an
// older-style start (no managed password), then checks RootAlreadySecured,
// that it edits nothing, and what SecureRoot does next.
func TestRootAlreadySecuredEdgeCases(t *testing.T) {
	bin := realDoltBin(t)
	ctx := context.Background()
	type want struct {
		already     bool   // RootAlreadySecured before SecureRoot
		secureErr   string // substring of SecureRoot's error ("" = no error)
		res         SecureRootResult
		alreadyNext bool // RootAlreadySecured after SecureRoot
	}
	cases := []struct {
		name  string
		stmts func(pw string) []string // run as passwordless root@localhost, in order
		want  want
	}{
		{"bound file, localhost root has another password",
			func(pw string) []string {
				return []string{"ALTER USER 'root'@'localhost' IDENTIFIED BY 'operator-chosen'"}
			},
			want{already: false, secureErr: "already has a password that is not the one bd keeps"}},
		{"localhost has bds password, any-host passwordless",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY ''", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
					"ALTER USER 'root'@'localhost' IDENTIFIED BY '" + pw + "'"}
			},
			want{already: false, res: SecureRootResult{SetOnAccount: true}, alreadyNext: true}},
		{"localhost passwordless, any-host has bds password",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY '" + pw + "'", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION"}
			},
			want{already: false, res: SecureRootResult{SetOnAccount: true}, alreadyNext: true}},
		{"localhost has bds password, any-host has another password",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY 'operator-chosen'", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
					"ALTER USER 'root'@'localhost' IDENTIFIED BY '" + pw + "'"}
			},
			want{already: true, res: SecureRootResult{AlreadySecured: true}, alreadyNext: true}},
		{"both root accounts have bd's password",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY '" + pw + "'", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
					"ALTER USER 'root'@'localhost' IDENTIFIED BY '" + pw + "'"}
			},
			want{already: true, res: SecureRootResult{AlreadySecured: true}, alreadyNext: true}},
		{"only any-host root, with bds password",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY '" + pw + "'", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
					"DROP USER 'root'@'localhost'"}
			},
			want{already: true, res: SecureRootResult{AlreadySecured: true}, alreadyNext: true}},
		{"only any-host root, passwordless",
			func(pw string) []string {
				return []string{"CREATE USER 'root'@'%' IDENTIFIED BY ''", "GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
					"DROP USER 'root'@'localhost'"}
			},
			want{already: false, res: SecureRootResult{SetOnAccount: true}, alreadyNext: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
			rootDir := t.TempDir()
			pw, created, err := managedroot.EnsureBound(rootDir, nil)
			require.NoError(t, err)
			require.True(t, created)
			older := newRealServer(t, bin, rootDir)
			startLikeAnOlderBD(t, older)
			db, err := sql.Open("mysql", older.DSN(ctx, "", RootUser, ""))
			require.NoError(t, err)
			for _, stmt := range tc.stmts(pw) {
				_, err := db.ExecContext(ctx, stmt)
				require.NoError(t, err, strings.ReplaceAll(stmt, pw, "<pw>"))
			}
			require.NoError(t, db.Close())
			require.NoError(t, older.Stop(ctx))
			privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
			before, err := os.ReadFile(privFile)
			require.NoError(t, err)

			assert.Equal(t, tc.want.already, RootAlreadySecured(rootDir, ""), "RootAlreadySecured")
			after, err := os.ReadFile(privFile)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(before, after), "RootAlreadySecured must not edit the privileges file")

			res, err := SecureRoot(ctx, rootDir, "")
			if tc.want.secureErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want.secureErr)
				assert.FileExists(t, managedroot.Path(rootDir), "a bound root_password SecureRoot did not create stays")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want.res, res)
			assert.Equal(t, tc.want.alreadyNext, RootAlreadySecured(rootDir, ""), "RootAlreadySecured after SecureRoot")
			passwordless, ok := privfile.PasswordlessRoot(privFile)
			assert.True(t, ok)
			assert.False(t, passwordless, "no passwordless root account after SecureRoot")
		})
	}
}

// TestRootAlreadySecuredOtherStates: no privileges file yet, a file
// bound under another HOME's key, the shared data, and a symlinked
// privileges file.
func TestRootAlreadySecuredOtherStates(t *testing.T) {
	bin := realDoltBin(t)
	ctx := context.Background()
	t.Run("bound file, no privileges file yet", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
		rootDir := t.TempDir()
		_, _, err := managedroot.EnsureBound(rootDir, nil)
		require.NoError(t, err)
		assert.False(t, RootAlreadySecured(rootDir, ""))
		res, err := SecureRoot(ctx, rootDir, "")
		require.NoError(t, err)
		assert.Equal(t, SecureRootResult{PendingStart: true}, res)
	})
	t.Run("secured under another HOME (unbound here)", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
		rootDir := t.TempDir()
		olderStore(t, bin, rootDir)
		_, err := SecureRoot(ctx, rootDir, "")
		require.NoError(t, err)
		require.True(t, RootAlreadySecured(rootDir, ""))
		t.Setenv("HOME", t.TempDir()) // another user configuration: another binding key
		assert.False(t, RootAlreadySecured(rootDir, ""), "not bound under this key")
		res, err := SecureRoot(ctx, rootDir, "")
		require.NoError(t, err)
		assert.Equal(t, SecureRootResult{AlreadySecured: true}, res, "re-bound, account unchanged")
		assert.True(t, RootAlreadySecured(rootDir, ""), "bound under this key now")
	})
	t.Run("shared data", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		shared := filepath.Join(t.TempDir(), "shared-server")
		t.Setenv("BEADS_SHARED_SERVER_DIR", shared)
		root := filepath.Join(shared, "dolt")
		require.NoError(t, os.MkdirAll(root, 0o700))
		assert.False(t, RootAlreadySecured(root, ""))
	})
	t.Run("secured, privileges file symlinked", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
		rootDir := t.TempDir()
		olderStore(t, bin, rootDir)
		_, err := SecureRoot(ctx, rootDir, "")
		require.NoError(t, err)
		privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
		require.NoError(t, os.Rename(privFile, privFile+".real"))
		require.NoError(t, os.Symlink("privileges.db.real", privFile))
		assert.False(t, RootAlreadySecured(rootDir, ""), "cannot read it, so not known to be secured")
		assert.True(t, ManagesRootPassword(rootDir, ""), "still managed: bd's bound file")
	})
}
