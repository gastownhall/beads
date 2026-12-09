//go:build cgo

// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/served_batch_close_test.go@49d1df2f6)
// to OSS beads under the MIT license.

package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The BatchCloser contract against the served surface.
//
// The client sends the whole CloseBatchRequest on one issues:batchClose call,
// and the reference store answers with the per-item outcomes. The transactional
// ClaimNext the storage-level contract composes onto CloseBatch rides the same
// call as `claim_next` (behind issues.batchClose.claimNext), and the claimed row
// comes back as `claimed_next`, so every case runs for real, the seven that
// exercise a real ClaimNext included.
//
// Seeding still never goes through the client: every fixture takes its seed and
// post-state hooks from the reference store the server serves, and binds only the
// BatchCloser under test to the http client (checkFixtureBinding).

func newServedBatchCloserFixture(t *testing.T, prefix string) conformance.BatchCloserFixture {
	t.Helper()
	env := newServedEnv(t, prefix)
	closer, err := env.subject.BatchCloser()
	if err != nil {
		t.Fatalf("BatchCloser(): %v", err)
	}
	return conformance.BatchCloserFixture{
		IssuePrefix:   env.prefix,
		Closer:        closer,
		CreateIssue:   env.createIssue,
		AddDependency: env.addDependency,
		CreateWisp:    env.createWisp,
		AddComment:    env.reference.AddComment,
		QueryScalar:   env.queryScalar,
		CountHistory:  env.countHistory,
		// The message-scoped hook the wisp-naming case needs. Without it that
		// case skips as UNPINNED, which is a weaker claim than this tier can
		// make: the reference store behind the composition is embedded Dolt, so
		// its log is readable BY MESSAGE and the clause is checkable here.
		CountHistoryMatching: env.countHistoryMatching,
	}
}

func TestServedBatchCloserOutcomeSnapshotIsTheDocumentedShape(t *testing.T) {
	conformance.RunBatchCloserOutcomeSnapshotIsTheDocumentedShape(t, t.Context(), newServedBatchCloserFixture(t, "hbcsnap"))
}

func TestServedBatchCloserBackendFailureReturnsNoOutcomes(t *testing.T) {
	conformance.RunBatchCloserBackendFailureReturnsNoOutcomes(t, t.Context(), newServedBatchCloserFixture(t, "hbcfail"))
}

func TestServedBatchCloserOutcomesMirrorItemsIndexForIndex(t *testing.T) {
	conformance.RunBatchCloserOutcomesMirrorItemsIndexForIndex(t, t.Context(), newServedBatchCloserFixture(t, "hbcmir"))
}

func TestServedBatchCloserPerItemRefusalIsAResultAndSurvivorsCommit(t *testing.T) {
	conformance.RunBatchCloserPerItemRefusalIsAResultAndSurvivorsCommit(t, t.Context(), newServedBatchCloserFixture(t, "hbcperitem"))
}

func TestServedBatchCloserRequestValidationReturnsZeroResultAndChangesNothing(t *testing.T) {
	conformance.RunBatchCloserRequestValidationReturnsZeroResultAndChangesNothing(t, t.Context(), newServedBatchCloserFixture(t, "hbcval"))
}

func TestServedBatchCloserClaimFilterValueFailureIsARequestValidationFailure(t *testing.T) {
	conformance.RunBatchCloserClaimFilterValueFailureIsARequestValidationFailure(t, t.Context(), newServedBatchCloserFixture(t, "hbccfilt"))
}

func TestServedBatchCloserIdempotentRecloseIsAPerItemSuccess(t *testing.T) {
	conformance.RunBatchCloserIdempotentRecloseIsAPerItemSuccess(t, t.Context(), newServedBatchCloserFixture(t, "hbcidem"))
}

func TestServedBatchCloserAllIdempotentBatchLandsNothing(t *testing.T) {
	conformance.RunBatchCloserAllIdempotentBatchLandsNothing(t, t.Context(), newServedBatchCloserFixture(t, "hbcallid"))
}

func TestServedBatchCloserDuplicateItemRecloseAtItsOwnIndex(t *testing.T) {
	conformance.RunBatchCloserDuplicateItemRecloseAtItsOwnIndex(t, t.Context(), newServedBatchCloserFixture(t, "hbcdup"))
}

func TestServedBatchCloserWispItemClosesAndEarnsTheClaim(t *testing.T) {
	conformance.RunBatchCloserWispItemClosesAndEarnsTheClaim(t, t.Context(), newServedBatchCloserFixture(t, "hbcwisp"))
}

func TestServedBatchCloserDurableHistoryNeverNamesAWisp(t *testing.T) {
	conformance.RunBatchCloserDurableHistoryNeverNamesAWisp(t, t.Context(), newServedBatchCloserFixture(t, "hbcwhist"))
}

func TestServedBatchCloserForceBypassesOnlyClosePolicy(t *testing.T) {
	conformance.RunBatchCloserForceBypassesOnlyClosePolicy(t, t.Context(), newServedBatchCloserFixture(t, "hbcforce"))
}

func TestServedBatchCloserClaimNextHydratesWhenSomethingClosed(t *testing.T) {
	conformance.RunBatchCloserClaimNextHydratesWhenSomethingClosed(t, t.Context(), newServedBatchCloserFixture(t, "hbccnhy"))
}

func TestServedBatchCloserClaimNextIsNilWhenNothingClosed(t *testing.T) {
	conformance.RunBatchCloserClaimNextIsNilWhenNothingClosed(t, t.Context(), newServedBatchCloserFixture(t, "hbccnno"))
}

func TestServedBatchCloserClaimNextIsNilWhenTheFrontIsEmpty(t *testing.T) {
	conformance.RunBatchCloserClaimNextIsNilWhenTheFrontIsEmpty(t, t.Context(), newServedBatchCloserFixture(t, "hbccnempty"))
}

func TestServedBatchCloserClaimNextSeesAnUnblockingFromItsOwnBatch(t *testing.T) {
	conformance.RunBatchCloserClaimNextSeesAnUnblockingFromItsOwnBatch(t, t.Context(), newServedBatchCloserFixture(t, "hbccnunb"))
}

func TestServedBatchCloserRecordsOneHistoryEntryForWhatLanded(t *testing.T) {
	conformance.RunBatchCloserRecordsOneHistoryEntryForWhatLanded(t, t.Context(), newServedBatchCloserFixture(t, "hbc1hist"))
}

func TestServedBatchCloserAllRefusedBatchRecordsNoHistory(t *testing.T) {
	conformance.RunBatchCloserAllRefusedBatchRecordsNoHistory(t, t.Context(), newServedBatchCloserFixture(t, "hbcnohist"))
}

func TestServedBatchCloserDoesNotMutateTheCallerRequest(t *testing.T) {
	conformance.RunBatchCloserDoesNotMutateTheCallerRequest(t, t.Context(), newServedBatchCloserFixture(t, "hbcnomut"))
}

// TestServedBatchCloserSettlesTheDependersOfWhatItClosed is the blocked-state
// postcondition, and the only case here whose observable is a column no read on
// this surface hydrates — so it goes to the reference store directly.
//
// It is the batch's own version of the clause the single close carries, and the
// batch is where it is easiest to get wrong: two items land in ONE transaction,
// so a body that settled per item, or settled only the items it walked last,
// leaves a depender of the first item marked blocked by a row that is closed.
func TestServedBatchCloserSettlesTheDependersOfWhatItClosed(t *testing.T) {
	conformance.RunBatchCloserSettlesTheDependersOfWhatItClosed(t, t.Context(), newServedBatchCloserFixture(t, "hbcbs"))
}

// TestServedBatchCloserItemsAnswerToTheCloseGuards is the served leg of the
// close guards: each guarded item travels back as its outcome's code (and
// `assignee`) and is rebuilt into the same typed error a local batch returns.
func TestServedBatchCloserItemsAnswerToTheCloseGuards(t *testing.T) {
	conformance.RunBatchCloserItemsAnswerToTheCloseGuards(t, t.Context(), newServedBatchCloserFixture(t, "hbcgd"))
}

// TestServedBatchCloserClaimFilterTheStoreRefusesClosesNothing drives the
// claim_next refusals bd serve attributes to a member (httpapi's
// refuseClaimFilter) through a real store, where internal/httpapi's fakes
// cannot reach them.
//
// The query builder refuses a metadata key it cannot spell before the
// transaction opens. The database refuses a label_regex it cannot compile only
// when the claim's scan runs, INSIDE the closes' transaction and after the
// item closed, so that refusal has to roll the close back, and its text has to
// be the one the handler matches or the caller gets a 500 for its own typo.
// Every case comes back as the 400 on `claim_next.<member>`, which the client
// reads as ErrValidation, with the item still open and the candidate
// unclaimed.
func TestServedBatchCloserClaimFilterTheStoreRefusesClosesNothing(t *testing.T) {
	ctx := t.Context()
	fixture := newServedBatchCloserFixture(t, "hbcrefuse")
	// The row the claim would win, LABELED: label_regex is matched against the
	// labels table, so without a label row the pattern has nothing to run on.
	candidate := fixture.IssuePrefix + "-candidate"
	seedServedClaimFilterIssue(t, ctx, fixture, candidate, "tech-debt")
	for i, tc := range []struct {
		name   string
		claim  issueops.ReadyRequest
		member string
	}{
		{"a label_regex the database cannot compile", issueops.ReadyRequest{LabelRegex: "tech-("}, "label_regex"},
		{"a has_metadata_key the query layer cannot spell", issueops.ReadyRequest{HasMetadataKey: "1bad"}, "has_metadata_key"},
		{"a metadata_field key the query layer cannot spell", issueops.ReadyRequest{MetadataFields: map[string]string{"1bad": "x"}}, "metadata_field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closeable := fmt.Sprintf("%s-closeable-%d", fixture.IssuePrefix, i)
			seedServedClaimFilterIssue(t, ctx, fixture, closeable)
			claim := tc.claim
			claim.Sort = "priority"

			result, err := fixture.Closer.CloseBatch(ctx, issueops.CloseBatchRequest{
				Actor:     "closer",
				Items:     []issueops.BatchCloseItem{{IssueID: closeable}},
				ClaimNext: &claim,
			})
			if !errors.Is(err, issueops.ErrValidation) {
				t.Fatalf("CloseBatch = %v, want the 400 the client reads as ErrValidation", err)
			}
			var problem *wire.ProblemError
			if !errors.As(err, &problem) || problem.Status != http.StatusBadRequest || problem.Param != "claim_next."+tc.member {
				t.Errorf("CloseBatch error = %v, want a 400 naming claim_next.%s", err, tc.member)
			}
			if result.Outcomes != nil || result.ClaimedNext != nil {
				t.Errorf("a refused batch returned outcomes or a claim beside its error: %+v", result)
			}
			if got := servedClaimFilterScalar(t, ctx, fixture, "SELECT status FROM issues WHERE id = ?", closeable); got != string(types.StatusOpen) {
				t.Errorf("durable status of %s = %q, want open: a refused batch closes nothing", closeable, got)
			}
			if got := servedClaimFilterScalar(t, ctx, fixture, "SELECT COALESCE(assignee, '') FROM issues WHERE id = ?", candidate); got != "" {
				t.Errorf("durable assignee of %s = %q, want it unclaimed: a refused batch claims nothing", candidate, got)
			}
		})
	}
}

func seedServedClaimFilterIssue(t *testing.T, ctx context.Context, fixture conformance.BatchCloserFixture, id string, labels ...string) {
	t.Helper()
	issue := &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Labels: labels}
	if err := fixture.CreateIssue(ctx, issue, "seed"); err != nil {
		t.Fatalf("seed issue %s: %v", id, err)
	}
}

func servedClaimFilterScalar(t *testing.T, ctx context.Context, fixture conformance.BatchCloserFixture, query, id string) string {
	t.Helper()
	var got string
	if err := fixture.QueryScalar(ctx, query, []any{id}, &got); err != nil {
		t.Fatalf("%s [%s]: %v", query, id, err)
	}
	return got
}
