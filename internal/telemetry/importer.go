package telemetry

import (
	"context"

	"github.com/steveyegge/beads/issueops"
)

// Importer returns the inner store's bulk-import surface wrapped in this
// layer's instrumentation. It recurses instead of delegating: a blind
// delegation would return the inner surface unspanned and untimed.
func (s *InstrumentedStorage) Importer() (issueops.Importer, error) {
	inner, err := s.Unwrap().Importer()
	if err != nil {
		return nil, err
	}
	return s.WrapImporter(inner), nil
}

// WrapImporter instruments the bulk import with this storage layer's existing
// telemetry meter and tracer.
func (s *InstrumentedStorage) WrapImporter(inner issueops.Importer) issueops.Importer {
	return &instrumentedImporter{storage: s, inner: inner}
}

type instrumentedImporter struct {
	storage *InstrumentedStorage
	inner   issueops.Importer
}

// ImportBatch spans the whole batch: the batch IS the transaction.
func (o *instrumentedImporter) ImportBatch(ctx context.Context, request issueops.ImportBatchRequest) (result issueops.ImportBatchResult, err error) {
	ctx, span, started := o.storage.op(ctx, "Importer.ImportBatch")
	result, err = o.inner.ImportBatch(ctx, request)
	o.storage.done(ctx, span, started, err)
	return result, err
}
