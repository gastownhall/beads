package main

import (
	"context"
	"database/sql"
)

// runProxiedNonTx runs fn on a pinned connection of this command's proxied
// provider (uow.MaintenanceProvider.RunNonTx). A missing provider or seam is
// reported here, through HandleErrorRespectJSON, and comes back as an
// already-rendered exit; fn's own error is returned as it is.
func runProxiedNonTx(ctx context.Context, fn func(ctx context.Context, conn *sql.Conn) error) error {
	mp, err := proxiedMaintenanceProvider()
	if err != nil {
		return err
	}
	return mp.RunNonTx(ctx, fn)
}
