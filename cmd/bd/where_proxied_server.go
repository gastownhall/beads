package main

import (
	"context"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/storage/uow"
)

const whereProxiedPrefixTimeout = 10 * time.Second

// whereProxiedProviderOpen opens the proxied plane for where's prefix read; a
// var so unit tests can stub the plane. `bd where` sits in noDbCommands, so
// the root pre-run opened no provider and resolved no --database override.
var whereProxiedProviderOpen = func(ctx context.Context, beadsDir, database string) (uow.UnitOfWorkProvider, error) {
	return newProxiedServerUOWProvider(ctx, beadsDir, database, uow.WithPreview())
}

func whereWorkspaceIsProxied(beadsDir string) bool {
	if beadsDir == "" {
		return false
	}
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	return err == nil && cfg != nil && cfg.IsDoltProxiedServerMode()
}

func whereProxiedPrefix(ctx context.Context, beadsDir string) string {
	ctx, cancel := context.WithTimeout(ctx, whereProxiedPrefixTimeout)
	defer cancel()

	provider, err := whereProxiedProviderOpen(ctx, beadsDir, databaseFlag)
	if err != nil {
		debug.Logf("where: proxied prefix: open provider: %v\n", err)
		return ""
	}
	defer func() { _ = provider.Close(ctx) }()

	uw, err := provider.NewUOW(ctx)
	if err != nil {
		debug.Logf("where: proxied prefix: open unit of work: %v\n", err)
		return ""
	}
	defer uw.Close(ctx)

	prefix, err := uw.ConfigUseCase().GetConfig(ctx, "issue_prefix")
	if err != nil {
		debug.Logf("where: proxied prefix: read issue_prefix: %v\n", err)
		return ""
	}
	return prefix
}
