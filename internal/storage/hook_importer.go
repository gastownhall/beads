package storage

import (
	"github.com/steveyegge/beads/issueops"
)

// Importer returns the inner store's bulk-import surface.
//
// IT RECURSES UNWRAPPED even though the role WRITES, as hook_sweeper.go and
// hook_bootstrapper.go do: an import fires no hooks by design. `bd import`
// lands interchange rows that already happened somewhere else, and firing
// on_create or on_update for each of a thousand replayed rows would run a
// user's scripts against history rather than against work. The accessor
// still EXISTS on the decorator rather than being inherited, because the
// accessor set is uniform across the chain and a reflection test says so.
func (h *HookFiringStore) Importer() (issueops.Importer, error) {
	return h.inner.Importer()
}
