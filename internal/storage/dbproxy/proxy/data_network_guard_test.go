package proxy

import (
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDataNetworkIsGuardedForManagedRoot pins that this package registers the
// proxy's data network as a managedroot-guarded variant (data_auth.go's
// managedroot.RegisterGuardedNetwork(DataNetwork, dialData)). A connection
// that presents a managed root password over DataNetwork must be rewritten to
// the guarded network, so the guard refuses any auth method that would send
// the password. Removing that registration makes this test fail.
func TestDataNetworkIsGuardedForManagedRoot(t *testing.T) {
	pw, _, err := managedroot.Ensure(t.TempDir())
	require.NoError(t, err)

	cfg := mysql.NewConfig()
	cfg.User = managedroot.RootUser
	cfg.Passwd = pw
	cfg.Net = DataNetwork
	cfg.Addr = "proxy-endpoint"
	managedroot.Protect(cfg)

	assert.Equal(t, DataNetwork+"-managed-root", cfg.Net,
		"a managed-root DSN over the proxy data network must dial the guarded variant")
	assert.Equal(t, managedroot.PubKeyName, cfg.ServerPubKey, "and pin the throwaway key")

	// A password bd did not read is left on the plain data network.
	other := mysql.NewConfig()
	other.User = managedroot.RootUser
	other.Passwd = "not-a-managed-password"
	other.Net = DataNetwork
	other.Addr = "proxy-endpoint"
	managedroot.Protect(other)
	assert.Equal(t, DataNetwork, other.Net, "an unmanaged password is left on the plain data network")
}
