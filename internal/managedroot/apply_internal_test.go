package managedroot

import (
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNativeHash pins the stored form Apply sets a root password by:
// mysql_native_password's '*' and upper-case hex of SHA1(SHA1(password)),
// the authentication_string Dolt itself stores for IDENTIFIED BY
// 'secretpw1234', 41 characters for any password.
func TestNativeHash(t *testing.T) {
	assert.Equal(t, "*53CD21271F4A586ECB3968065B45252F489437C1", NativeHash("secretpw1234"))
	assert.Len(t, NativeHash("0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"), 41)
}

// TestSplitAccount pins which CURRENT_USER() values Apply will put in an
// ALTER USER: a user and a host that needs no quoting.
func TestSplitAccount(t *testing.T) {
	for _, tc := range []struct {
		in         string
		user, host string
		ok         bool
	}{
		{"root@localhost", "root", "localhost", true},
		{"root@%", "root", "%", true},
		{"root@127.0.0.1", "root", "127.0.0.1", true},
		{"root@::1", "root", "::1", true},
		{"root@", "", "", false},
		{"@localhost", "", "", false},
		{"root", "", "", false},
		{"root@local'host", "root", "local'host", false},
		{"root@local host", "root", "local host", false},
	} {
		user, host, ok := splitAccount(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		if tc.ok {
			assert.Equal(t, tc.user, user, tc.in)
			assert.Equal(t, tc.host, host, tc.in)
		}
	}
}

// TestAlterStatementCarriesOnlyTheHash pins that the statement Apply and
// SecureOffline send names the account and the password's hash, never the
// password.
func TestAlterStatementCarriesOnlyTheHash(t *testing.T) {
	pw := "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b"
	stmt := alterStatement("root", "localhost", pw)
	assert.Equal(t, "ALTER USER 'root'@'localhost' IDENTIFIED WITH mysql_native_password AS '"+NativeHash(pw)+"'", stmt)
	assert.NotContains(t, stmt, pw)
}

// TestEmptyDSNKeepsTheStoredDSNsProtections pins the empty-password DSN
// CloseEmpty dials: it is derived from the stored password's protected DSN,
// so a configured "localhost" still dials the literal 127.0.0.1 over the
// guarded network. CloseEmpty sends the password's hash over that
// connection, and the hash with one captured login exchange is enough to log
// in, so it must reach the same loopback server, not whatever answers on
// [::1].
func TestEmptyDSNKeepsTheStoredDSNsProtections(t *testing.T) {
	pw, _, err := Ensure(t.TempDir())
	require.NoError(t, err)
	dsnFor := func(password string) string {
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = RootUser, password, "tcp", "localhost:3307"
		Protect(cfg)
		return cfg.FormatDSN()
	}
	got, err := mysql.ParseDSN(emptyDSN(dsnFor, pw))
	require.NoError(t, err)
	assert.Empty(t, got.Passwd, "the empty DSN carries no password")
	assert.Equal(t, "127.0.0.1:3307", got.Addr, "but dials the literal 127.0.0.1")
	assert.Equal(t, Network, got.Net, "over the guarded network")
}
