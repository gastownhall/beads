package main

import (
	"context"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/uow"
)

// whereProxiedPrefixTimeout bounds the proxied prefix read: an unreachable
// backend otherwise retries for ~40s, and `bd where` must stay a quick
// diagnostic that still prints the paths it resolved from disk.
const whereProxiedPrefixTimeout = 10 * time.Second

// whereProxiedProviderOpen opens the proxied plane for where's prefix read; a
// var so unit tests can stub the plane. `bd where` sits in noDbCommands, so
// the root pre-run opened no provider. The open is a preview: it neither
// creates nor migrates the database.
var whereProxiedProviderOpen = func(ctx context.Context, beadsDir string) (uow.UnitOfWorkProvider, error) {
	return newProxiedServerUOWProvider(ctx, beadsDir, "", uow.WithPreview())
}

func whereWorkspaceIsProxied(beadsDir string) bool {
	if beadsDir == "" {
		return false
	}
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	return err == nil && cfg != nil && cfg.IsDoltProxiedServerMode()
}

// whereProxiedPrefix reads issue_prefix through the proxied plane. Like the
// direct-store read it is best effort: any failure leaves the prefix empty.
func whereProxiedPrefix(ctx context.Context, beadsDir string) string {
	ctx, cancel := context.WithTimeout(ctx, whereProxiedPrefixTimeout)
	defer cancel()

	provider, err := whereProxiedProviderOpen(ctx, beadsDir)
	if err != nil {
		return ""
	}
	defer func() { _ = provider.Close(ctx) }()

	uw, err := provider.NewUOW(ctx)
	if err != nil {
		return ""
	}
	defer uw.Close(ctx)

	prefix, err := uw.ConfigUseCase().GetConfig(ctx, "issue_prefix")
	if err != nil {
		return ""
	}
	return prefix
}
