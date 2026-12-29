//go:build unix

package privfile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	gmssql "github.com/dolthub/go-mysql-server/sql"
	"github.com/dolthub/go-mysql-server/sql/mysql_db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/managedroot"
)

// writeTestPrivileges writes a privileges file, as a Dolt server persists
// it, holding root@host for each host with its stored hash (empty: no
// password) and an unrelated account.
func writeTestPrivileges(t *testing.T, roots map[string]string) string {
	t.Helper()
	db := mysql_db.CreateEmptyMySQLDb()
	ed := db.Editor()
	for host, auth := range roots {
		db.AddSuperUser(ed, managedroot.RootUser, host, "")
		u, ok := ed.GetUser(mysql_db.UserPrimaryKey{Host: host, User: managedroot.RootUser})
		require.True(t, ok)
		u.AuthString = auth
		ed.PutUser(u)
	}
	db.AddSuperUser(ed, "other", "%", "")
	var p privilegesPersister
	db.SetPersister(&p)
	require.NoError(t, db.Persist(gmssql.NewEmptyContext(), ed))
	ed.Close()
	path := filepath.Join(t.TempDir(), "privileges.db")
	require.NoError(t, os.WriteFile(path, p.data, 0o600))
	return path
}

func rootAuth(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := loadPrivileges(path)
	require.NoError(t, err)
	ed := db.Editor()
	defer ed.Close()
	out := map[string]string{}
	for _, u := range ed.GetUsersByUsername(managedroot.RootUser) {
		out[u.Host] = u.AuthString
	}
	_, other := ed.GetUser(mysql_db.UserPrimaryKey{Host: "%", User: "other"})
	require.True(t, other, "other accounts survive")
	return out
}

// TestSecureOfflineSetsTheHashOnEveryPasswordlessRoot: the offline step
// edits the privileges file in process (no dolt CLI, no login), giving every
// passwordless root account, at any host, the stored password's hash, and
// leaving a root account with another password and every other account as
// they are.
func TestSecureOfflineSetsTheHashOnEveryPasswordlessRoot(t *testing.T) {
	pw := randomPassword(t)
	operator := managedroot.NativeHash("operator-password")
	path := writeTestPrivileges(t, map[string]string{"localhost": "", "%": "", "127.0.0.1": operator})
	changed, err := SecureOffline(context.Background(), managedroot.OfflineCommand{PrivFile: path}, pw)
	require.NoError(t, err)
	assert.True(t, changed)
	got := rootAuth(t, path)
	assert.Equal(t, managedroot.NativeHash(pw), got["localhost"])
	assert.Equal(t, managedroot.NativeHash(pw), got["%"])
	assert.Equal(t, operator, got["127.0.0.1"])
	assert.True(t, RootHoldsPassword(path, pw))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	changed, err = SecureOffline(context.Background(), managedroot.OfflineCommand{PrivFile: path}, pw)
	require.NoError(t, err)
	assert.False(t, changed, "nothing left to change")
}

// TestSecureOfflineRefusesASymlinkedPrivilegesFile: the file is never read
// or written through a link.
func TestSecureOfflineRefusesASymlinkedPrivilegesFile(t *testing.T) {
	real := writeTestPrivileges(t, map[string]string{"localhost": ""})
	link := filepath.Join(t.TempDir(), "privileges.db")
	require.NoError(t, os.Symlink(real, link))
	_, err := SecureOffline(context.Background(), managedroot.OfflineCommand{PrivFile: link}, randomPassword(t))
	require.Error(t, err)
	assert.Equal(t, "", rootAuth(t, real)["localhost"], "the link's target is untouched")
}

// TestClearRootClearsOnlyTheStoredPassword: ClearRoot empties exactly the
// root accounts holding the stored password's hash (compared without case).
func TestClearRootClearsOnlyTheStoredPassword(t *testing.T) {
	pw := randomPassword(t)
	other := managedroot.NativeHash("operator-password")
	path := writeTestPrivileges(t, map[string]string{"localhost": managedroot.NativeHash(pw), "%": other})
	require.NoError(t, ClearRoot(context.Background(), managedroot.OfflineCommand{PrivFile: path}, pw))
	got := rootAuth(t, path)
	assert.Equal(t, "", got["localhost"])
	assert.Equal(t, other, got["%"])
	assert.False(t, RootHoldsPassword(path, pw))

	require.NoError(t, ClearRoot(context.Background(), managedroot.OfflineCommand{PrivFile: path}, pw), "nothing to clear is not an error")
	require.Error(t, ClearRoot(context.Background(), managedroot.OfflineCommand{PrivFile: path}, "not-a-managed-password"))
}

// randomPassword is a fresh managed-form password, so no test shares one
// with another through the process-wide registry Protect reads.
func randomPassword(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	return hex.EncodeToString(buf)
}
