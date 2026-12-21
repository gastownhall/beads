package doltserver

import (
	"github.com/steveyegge/beads/internal/managedroot"
)

// RootPasswordFileName is the file in a bd-managed proxied Dolt server's data
// directory that holds the password of the server's root account. Proxied
// mode creates it (internal/storage/dbproxy/server.EnsureRootPassword) and
// sets the password on the server's root account. The file handling lives in
// internal/managedroot. Server and shared-server mode do not use a root
// password in this release: the migrations out of proxied-server mode clear
// it, and a server-mode open refused for root where the file is present says
// so (internal/storage/dolt).
const RootPasswordFileName = managedroot.FileName

// StoredRootPassword is the root password stored in the Dolt data directory
// dataDir (RootPasswordFileName there), or "" when there is no such file
// (managedroot.Stored). No error carries the file's contents.
func StoredRootPassword(dataDir string) (string, error) {
	return managedroot.Stored(dataDir)
}
