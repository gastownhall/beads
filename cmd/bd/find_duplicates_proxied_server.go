package main

import (
	"context"

	"github.com/steveyegge/beads/internal/types"
)

func runFindDuplicatesProxiedServer(ctx context.Context, filter types.IssueFilter, status, method, weighting string, threshold float64, limit int, model string, group bool) error {
	uw, err := openProxiedListUOW(ctx)
	if err != nil {
		return HandleError("%v", err)
	}
	defer uw.Close(ctx)

	page, err := uw.IssueUseCase().SearchIssues(ctx, "", filter)
	if err != nil {
		return HandleErrorRespectJSON("fetching issues: %v", err)
	}
	issues := filterClosedIfNoStatus(page.Items, status)

	return reportFindDuplicates(ctx, issues, method, weighting, threshold, limit, model, group, nil)
}
