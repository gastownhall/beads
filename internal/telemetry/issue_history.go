package telemetry

import (
	"context"

	"github.com/steveyegge/beads/issueops"
)

// IssueHistory returns the inner store's issue-history surface wrapped in this
// layer's instrumentation. It recurses instead of delegating: a blind
// delegation would return the inner surface unspanned and untimed.
func (s *InstrumentedStorage) IssueHistory() (issueops.IssueHistory, error) {
	inner, err := s.Unwrap().IssueHistory()
	if err != nil {
		return nil, err
	}
	return &instrumentedIssueHistory{storage: s, inner: inner}, nil
}

type instrumentedIssueHistory struct {
	storage *InstrumentedStorage
	inner   issueops.IssueHistory
}

func (h *instrumentedIssueHistory) Events(ctx context.Context, request issueops.IssueEventsRequest) (page issueops.IssueEventsPage, err error) {
	ctx, span, started := h.storage.op(ctx, "IssueHistory.Events")
	page, err = h.inner.Events(ctx, request)
	h.storage.done(ctx, span, started, err)
	return page, err
}

func (h *instrumentedIssueHistory) Snapshots(ctx context.Context, request issueops.IssueHistoryRequest) (snapshots []issueops.IssueSnapshot, err error) {
	ctx, span, started := h.storage.op(ctx, "IssueHistory.Snapshots")
	snapshots, err = h.inner.Snapshots(ctx, request)
	h.storage.done(ctx, span, started, err)
	return snapshots, err
}
