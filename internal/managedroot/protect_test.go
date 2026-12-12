package managedroot

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProtectRewritesManagedRootDSNs pins what Protect does to a DSN that
// presents a managed root password: every spelling of bd's own server address
// dials the literal 127.0.0.1 (a "localhost" dial tries ::1 first), the
// throwaway key is pinned, and the connection goes through the guarded
// network. Hosts bd does not run its server at keep their address.
func TestProtectRewritesManagedRootDSNs(t *testing.T) {
	pw, _, err := Ensure(t.TempDir())
	require.NoError(t, err)

	for _, host := range []string{"localhost", "LOCALHOST", "", "0.0.0.0", "127.0.0.1", "::ffff:127.0.0.1"} {
		cfg := mysql.NewConfig()
		cfg.Passwd = pw
		cfg.Net = "tcp"
		cfg.Addr = net.JoinHostPort(host, "3307")
		Protect(cfg)
		assert.Equal(t, "127.0.0.1:3307", cfg.Addr, "host %q", host)
		assert.Equal(t, PubKeyName, cfg.ServerPubKey, "host %q", host)
		assert.Equal(t, Network, cfg.Net, "host %q", host)
	}

	// The IPv6 loopback is never bd's own server: the address stays, the
	// protections that need no address still apply.
	cfg := mysql.NewConfig()
	cfg.Passwd = pw
	cfg.Net = "tcp"
	cfg.Addr = "[::1]:3307"
	Protect(cfg)
	assert.Equal(t, "[::1]:3307", cfg.Addr)
	assert.Equal(t, PubKeyName, cfg.ServerPubKey)
	assert.Equal(t, Network, cfg.Net)

	// The DSN round-trips through the driver's parser, so a caller that
	// reformats it (the store's pool timeouts) keeps the protections.
	reparsed, err := mysql.ParseDSN(cfg.FormatDSN())
	require.NoError(t, err)
	assert.Equal(t, Network, reparsed.Net)
	assert.Equal(t, PubKeyName, reparsed.ServerPubKey)
}

// TestProtectLeavesOtherPasswordsAlone pins that a password bd did not read
// from a root password file (BEADS_DOLT_PASSWORD, a credentials-file entry)
// gets an ordinary DSN.
func TestProtectLeavesOtherPasswordsAlone(t *testing.T) {
	for _, pw := range []string{"", "operator-password", "0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c"} {
		cfg := mysql.NewConfig()
		cfg.Passwd = pw
		cfg.Net = "tcp"
		cfg.Addr = "localhost:3307"
		Protect(cfg)
		assert.Equal(t, "localhost:3307", cfg.Addr, "password %q", pw)
		assert.Empty(t, cfg.ServerPubKey, "password %q", pw)
		assert.Equal(t, "tcp", cfg.Net, "password %q", pw)
	}
}

// TestProtectUsesGuardedVariantOfRegisteredNetwork pins that a managed-root
// DSN over a network another package registered a guarded variant of (the bd
// proxy's data network) dials that variant.
func TestProtectUsesGuardedVariantOfRegisteredNetwork(t *testing.T) {
	pw, _, err := Ensure(t.TempDir())
	require.NoError(t, err)
	RegisterGuardedNetwork("test-base-net", func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("not dialed in this test")
	})
	cfg := mysql.NewConfig()
	cfg.Passwd = pw
	cfg.Net = "test-base-net"
	cfg.Addr = "127.0.0.1:4000"
	Protect(cfg)
	assert.Equal(t, "test-base-net"+guardedSuffix, cfg.Net)
	assert.Equal(t, "127.0.0.1:4000", cfg.Addr)
	assert.Equal(t, PubKeyName, cfg.ServerPubKey)
}

// TestProtectedEmptyDSNKeepsProtections pins that the empty-password DSN
// Apply uses to close the account keeps the stored DSN's protections: the
// literal 127.0.0.1, the pinned key and the guarded network, so it reaches
// the same loopback server, not whatever a configured "localhost" resolves to.
func TestProtectedEmptyDSNKeepsProtections(t *testing.T) {
	pw, _, err := Ensure(t.TempDir())
	require.NoError(t, err)
	stored := mysql.NewConfig()
	stored.User = "root"
	stored.Passwd = pw
	stored.Net = "tcp"
	stored.Addr = "localhost:3307"
	Protect(stored)

	emptyStr, err := ProtectedEmptyDSN(stored.FormatDSN())
	require.NoError(t, err)
	empty, err := mysql.ParseDSN(emptyStr)
	require.NoError(t, err)
	assert.Empty(t, empty.Passwd, "the empty DSN carries no password")
	assert.Equal(t, "127.0.0.1:3307", empty.Addr, "but keeps the 127.0.0.1 rewrite")
	assert.Equal(t, Network, empty.Net, "and the guarded network")
	assert.Equal(t, PubKeyName, empty.ServerPubKey, "and the pinned key")
}

// TestAManagedPasswordFromAnotherSourceIsUnprotected documents, as a
// regression, that the protections apply only to a password this process read
// from a root_password file (remember). The same value supplied through
// BEADS_DOLT_PASSWORD or a credentials file is not remembered, so it gets a
// plain DSN. A caller must read the password with Stored/Ensure and dial
// through Protect or ProtectDSN to protect its own connections.
func TestAManagedPasswordFromAnotherSourceIsUnprotected(t *testing.T) {
	// A well-formed password that was never read from a file.
	unread := "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"
	require.False(t, IsManaged(unread))
	cfg := mysql.NewConfig()
	cfg.Passwd = unread
	cfg.Net = "tcp"
	cfg.Addr = "localhost:3307"
	Protect(cfg)
	assert.Equal(t, "localhost:3307", cfg.Addr, "no 127.0.0.1 rewrite")
	assert.Empty(t, cfg.ServerPubKey, "no pinned key")
	assert.Equal(t, "tcp", cfg.Net, "no guarded network")

	// Once the same value is read from a file, it is protected.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(Path(root), []byte(unread+"\n"), 0o600))
	got, err := ReadFile(Path(root))
	require.NoError(t, err)
	require.Equal(t, unread, got)
	cfg2 := mysql.NewConfig()
	cfg2.Passwd = unread
	cfg2.Net = "tcp"
	cfg2.Addr = "localhost:3307"
	Protect(cfg2)
	assert.Equal(t, "127.0.0.1:3307", cfg2.Addr)
	assert.Equal(t, PubKeyName, cfg2.ServerPubKey)
	assert.Equal(t, Network, cfg2.Net)
}
