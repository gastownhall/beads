package managedroot

import "time"

// OfflineTimeout bounds the offline secure step. A var so tests can shorten
// it.
var OfflineTimeout = 5 * time.Second

// OfflineCommand names the privileges file of a managed server's data, which
// the offline step (internal/storage/privfile) changes with no server
// running.
type OfflineCommand struct {
	// PrivFile is the privileges file the server's config names, resolved
	// against the server's root.
	PrivFile string
}
