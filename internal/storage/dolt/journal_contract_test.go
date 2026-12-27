package dolt

import (
	"context"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/memoryops"
)

// TestJournalContract runs the Journal contract against the server-backed
// store, which reaches issueops.ReadEventsPageInTx through withReadTx. All
// three legs share that one body, so this is an ENGINE CHECK rather than an
// independent vote — but it is the leg whose engine can actually differ: the
// shared sql-server is where a read that escaped its transaction, or a head
// taken from a second one, would have somewhere to go wrong.
//
// The cases are subtests of one parent so the whole role suite shares one store
// and one copy-on-write branch, and they run in order with no t.Parallel: two
// of them prune the journal — one to nothing — and every case rebaselines off
// the live head (see journal_contract.go's seeding note). setupTestStore
// already marks the PARENT parallel.
func TestJournalContract(t *testing.T) {
	fixture, ctx, cleanup := newDoltJournalFixture(t, "jc")
	defer cleanup()

	t.Run("PagesAreSeqAscendingAndSinceExclusive", func(t *testing.T) {
		conformance.RunJournalPagesAreSeqAscendingAndSinceExclusive(t, ctx, fixture)
	})
	t.Run("HeadArrivesWithItsRowsAndDetectsCaughtUp", func(t *testing.T) {
		conformance.RunJournalHeadArrivesWithItsRowsAndDetectsCaughtUp(t, ctx, fixture)
	})
	t.Run("LimitCapsRowsNotHead", func(t *testing.T) {
		conformance.RunJournalLimitCapsRowsNotHead(t, ctx, fixture)
	})
	t.Run("TruncationIsTypedAndNamesTheWindow", func(t *testing.T) {
		conformance.RunJournalTruncationIsTypedAndNamesTheWindow(t, ctx, fixture)
	})
	t.Run("HeadSurvivesAFullPrune", func(t *testing.T) {
		conformance.RunJournalHeadSurvivesAFullPrune(t, ctx, fixture)
	})
	t.Run("ArrivalStampsAWispCreateWithItsRecordSeq", func(t *testing.T) {
		conformance.RunJournalArrivalStampsAWispCreateWithItsRecordSeq(t, ctx, fixture)
	})
	t.Run("ArrivalOrdersABatchByItem", func(t *testing.T) {
		conformance.RunJournalArrivalOrdersABatchByItem(t, ctx, fixture)
	})
	t.Run("ArrivalIsOnEveryReadPath", func(t *testing.T) {
		conformance.RunJournalArrivalIsOnEveryReadPath(t, ctx, fixture)
	})
	t.Run("ArrivalNeverChanges", func(t *testing.T) {
		conformance.RunJournalArrivalNeverChanges(t, ctx, fixture)
	})
	t.Run("ArrivalOnlyWhileJournaling", func(t *testing.T) {
		conformance.RunJournalArrivalOnlyWhileJournaling(t, ctx, fixture)
	})
	t.Run("ArrivalOnlyOnTheWispPlane", func(t *testing.T) {
		conformance.RunJournalArrivalOnlyOnTheWispPlane(t, ctx, fixture)
	})
	t.Run("ArrivalRecoversCreateOrderAfterTruncation", func(t *testing.T) {
		conformance.RunJournalArrivalRecoversCreateOrderAfterTruncation(t, ctx, fixture)
	})
	t.Run("ArrivalIsNeverReused", func(t *testing.T) {
		conformance.RunJournalArrivalIsNeverReused(t, ctx, fixture)
	})
	t.Run("ArrivalIgnoresSuppliedValues", func(t *testing.T) {
		conformance.RunJournalArrivalIgnoresSuppliedValues(t, ctx, fixture)
	})
	t.Run("ArrivalReimportKeepsTheStamp", func(t *testing.T) {
		conformance.RunJournalArrivalReimportKeepsTheStamp(t, ctx, fixture)
	})
	t.Run("ArrivalFirstCreateRecordStampsAnUnstampedRow", func(t *testing.T) {
		conformance.RunJournalArrivalFirstCreateRecordStampsAnUnstampedRow(t, ctx, fixture)
	})
	t.Run("ArrivalRenameKeepsTheStamp", func(t *testing.T) {
		conformance.RunJournalArrivalRenameKeepsTheStamp(t, ctx, fixture)
	})
	t.Run("EveryMutationKindRecordsItsActor", func(t *testing.T) {
		conformance.RunJournalEveryMutationKindRecordsItsActor(t, ctx, fixture)
	})
	t.Run("DerivedRecordsCarryTheCausingActor", func(t *testing.T) {
		conformance.RunJournalDerivedRecordsCarryTheCausingActor(t, ctx, fixture)
	})
	t.Run("EveryMutationKindLandsARow", func(t *testing.T) {
		conformance.RunJournalEveryMutationKindLandsARow(t, ctx, fixture)
	})
}

func newDoltJournalFixture(t *testing.T, prefix string) (conformance.JournalFixture, context.Context, func()) {
	t.Helper()
	store, storeCleanup := setupTestStore(t)
	ctx, cancel := testContext(t)
	// Through the type assertion `bd serve` makes, never the concrete method
	// set: the journal is not on storage.DoltStorage, so publishing it IS
	// implementing this interface, and a backend that stopped would fail here
	// rather than keep compiling against a struct.
	cursor, ok := any(store).(storage.EventsJournalCursor)
	if !ok {
		cancel()
		storeCleanup()
		t.Fatalf("%T does not implement storage.EventsJournalCursor", store)
	}
	// The store hands out no Importer role: `bd import` runs through its bulk
	// upsert, so the import cases drive that door.
	arrival := conformance.ArrivalHooksFromSource(t, store, func(ctx context.Context, id string) error {
		return store.PromoteFromEphemeral(ctx, id, "actor")
	})
	arrival.Import = conformance.ArrivalUpsertImportHook(store)
	arrival.Rename = conformance.ArrivalRenameHook(store)
	// mutationsAs is the mutation kit acting as actor; the fixture's kit acts
	// as "actor", and As hands the derived-actor case a second identity.
	var mutationsAs func(actor string) conformance.JournalMutations
	mutationsAs = func(actor string) conformance.JournalMutations {
		return conformance.JournalMutations{
			Create: func(ctx context.Context, id string) error {
				return store.CreateIssue(ctx, &types.Issue{
					ID: id, Title: "t-" + id, IssueType: types.TypeTask, Status: types.StatusOpen,
				}, actor)
			},
			Update: func(ctx context.Context, id string) error {
				return store.UpdateIssue(ctx, id, map[string]any{"title": "renamed " + id}, actor)
			},
			Close: func(ctx context.Context, id string) error {
				return store.CloseIssue(ctx, id, "done", actor, "")
			},
			Delete: func(ctx context.Context, id string) error {
				return store.DeleteIssue(ctx, id)
			},
			AddDependency: func(ctx context.Context, from, to string) error {
				return store.AddDependency(ctx, &types.Dependency{
					IssueID: from, DependsOnID: to, Type: types.DepBlocks,
				}, actor)
			},
			RemoveDependency: func(ctx context.Context, from, to string) error {
				return store.RemoveDependency(ctx, from, to, actor)
			},
			Comment: func(ctx context.Context, id, text string) error {
				return store.AddComment(ctx, id, actor, text)
			},
			Remember: func(ctx context.Context, req memoryops.RememberRequest) error {
				memories, err := store.Memories()
				if err != nil {
					return err
				}
				_, err = memories.Remember(ctx, req)
				return err
			},
			Forget: func(ctx context.Context, req memoryops.ForgetRequest) error {
				memories, err := store.Memories()
				if err != nil {
					return err
				}
				_, err = memories.Forget(ctx, req)
				return err
			},
			AddParentChild: func(ctx context.Context, child, parent string) error {
				return store.AddDependency(ctx, &types.Dependency{
					IssueID: child, DependsOnID: parent, Type: types.DepParentChild,
				}, actor)
			},
			SetStatus: func(ctx context.Context, id string, status types.Status) error {
				return store.UpdateIssue(ctx, id, map[string]any{"status": string(status)}, actor)
			},
			// Every hook above acts as actor except Delete: storage.DeleteIssue
			// takes no actor, so its record names none.
			Actor:           actor,
			As:              mutationsAs,
			ActorlessDelete: true,
		}
	}
	fixture := conformance.JournalFixture{
		IssuePrefix:       prefix,
		Journal:           cursor,
		SetJournalEnabled: store.SetEventsJournalEnabled,
		Prune:             store.PruneEventsJournal,
		Arrival:           arrival,
		Mutations:         mutationsAs("actor"),
	}
	return fixture, ctx, func() {
		// Journaling is instance-scoped, and this store outlives the fixture in
		// the shared-database harness. Leaving it on would journal every
		// mutation a later test in this package makes.
		store.SetEventsJournalEnabled(false)
		cancel()
		storeCleanup()
	}
}
