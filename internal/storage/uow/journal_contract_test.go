package uow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// TestJournalContract runs the Journal contract against the unit-of-work
// provider, which reaches issueops.ReadEventsPageInTx through
// domain.EventsJournalUseCase. All three legs share that one body, so this is
// an ENGINE CHECK rather than a second vote — and here it is a check on the
// composition, which is the part that genuinely differs: this leg is the only
// one whose read runs inside a unit of work it did not open, so a RunTx where
// RunTxRead belongs would commit a read of a dolt_ignored table.
//
// One provider for the whole suite (each newUOWRoleFixtureProvider boots a real
// Dolt sql-server) and NO t.Parallel: this backend has no per-test
// copy-on-write branch, and two of these cases prune the journal — one to
// nothing — while every case rebaselines off the live head (see
// journal_contract.go's seeding note).
func TestJournalContract(t *testing.T) {
	ctx := context.Background()
	fixture := newUOWJournalFixture(t, ctx, "jc")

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

func newUOWJournalFixture(t *testing.T, ctx context.Context, prefix string) conformance.JournalFixture {
	t.Helper()
	provider := newUOWRoleFixtureProvider(t, ctx, prefix)
	// Through the capability accessor, not NewEventsJournalCursor: a provider
	// that stopped offering the role is the regression a constructor call would
	// hide.
	source, ok := provider.(EventsJournalCursorSource)
	if !ok {
		t.Fatalf("provider %T does not offer the EventsJournalCursor accessor", provider)
	}
	cursor, err := source.EventsJournalCursor()
	if err != nil {
		t.Fatalf("EventsJournalCursor(): %v", err)
	}
	// Activation is the OTHER half, and it is a different interface on purpose:
	// the read role cannot turn itself on, so the fixture reaches for the
	// operator surface the way `bd serve` does.
	configurer, ok := provider.(storage.EventsJournalConfigurer)
	if !ok {
		t.Fatalf("provider %T does not implement storage.EventsJournalConfigurer", provider)
	}
	roles, ok := provider.(conformance.ArrivalRoleSource)
	if !ok {
		t.Fatalf("provider %T does not offer the lifecycle, batch-create, import and reader accessors", provider)
	}
	// mutationsAs is the mutation kit acting as actor; the fixture's kit acts
	// as "actor", and As hands the derived-actor case a second identity.
	var mutationsAs func(actor string) conformance.JournalMutations
	mutationsAs = func(actor string) conformance.JournalMutations {
		return conformance.JournalMutations{
			Create: func(ctx context.Context, id string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					_, err := uw.IssueUseCase().CreateIssue(ctx, domain.CreateIssueParams{
						Issue: &types.Issue{
							ID: id, Title: "t-" + id, IssueType: types.TypeTask, Status: types.StatusOpen,
						},
						ExplicitID: id,
						CreateOnly: true,
					}, actor)
					return "create " + id, err
				})
			},
			Update: func(ctx context.Context, id string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					return "update " + id, uw.IssueUseCase().UpdateIssue(ctx, id,
						map[string]any{"title": "renamed " + id}, actor)
				})
			},
			Close: func(ctx context.Context, id string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					_, err := uw.IssueUseCase().CloseIssue(ctx, id, domain.CloseIssueParams{Reason: "done"}, actor)
					return "close " + id, err
				})
			},
			Delete: func(ctx context.Context, id string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					_, err := uw.IssueUseCase().DeleteIssue(ctx, id, actor)
					return "delete " + id, err
				})
			},
			AddDependency: func(ctx context.Context, from, to string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					return "dep add " + from, uw.DependencyUseCase().AddDependency(ctx, &types.Dependency{
						IssueID: from, DependsOnID: to, Type: types.DepBlocks,
					}, actor)
				})
			},
			RemoveDependency: func(ctx context.Context, from, to string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					return "dep remove " + from, uw.DependencyUseCase().RemoveDependency(ctx, from, to, actor)
				})
			},
			Comment: func(ctx context.Context, id, text string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					_, err := uw.CommentUseCase().AddCommentToIssue(ctx, id, actor, text)
					return "comment " + id, err
				})
			},
			Remember: func(ctx context.Context, req memoryops.RememberRequest) error {
				memories, err := provider.(MemoriesSource).Memories()
				if err != nil {
					return err
				}
				_, err = memories.Remember(ctx, req)
				return err
			},
			Forget: func(ctx context.Context, req memoryops.ForgetRequest) error {
				memories, err := provider.(MemoriesSource).Memories()
				if err != nil {
					return err
				}
				_, err = memories.Forget(ctx, req)
				return err
			},
			AddParentChild: func(ctx context.Context, child, parent string) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					return "dep add " + child, uw.DependencyUseCase().AddDependency(ctx, &types.Dependency{
						IssueID: child, DependsOnID: parent, Type: types.DepParentChild,
					}, actor)
				})
			},
			SetStatus: func(ctx context.Context, id string, status types.Status) error {
				return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
					return "update " + id, uw.IssueUseCase().UpdateIssue(ctx, id,
						map[string]any{"status": string(status)}, actor)
				})
			},
			// Every hook above acts as actor, Delete included: the unit of
			// work's DeleteIssue takes the actor.
			Actor: actor,
			As:    mutationsAs,
		}
	}
	return conformance.JournalFixture{
		IssuePrefix: prefix,
		Journal:     cursor,
		Arrival: conformance.ArrivalHooksFromSource(t, roles, func(ctx context.Context, id string) error {
			return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
				return "promote " + id, uw.IssueUseCase().PromoteWisp(ctx, id, "actor")
			})
		}),
		SetJournalEnabled: configurer.SetEventsJournalEnabled,
		Prune: func(ctx context.Context, before int64, retainDays, retainRows int) (int64, error) {
			// Ephemeral, exactly as `bd events prune` runs it here: the journal
			// table is dolt_ignored, so the delete has to persist into the
			// working set without minting a Dolt commit.
			return RunTxEphemeral(ctx, provider, func(ctx context.Context, uw UnitOfWork) (int64, error) {
				return uw.EventsJournalUseCase().Prune(ctx, before, retainDays, retainRows)
			})
		},
		Mutations: mutationsAs("actor"),
	}
}

// TestMemoriesJournalRecords pins the memory-plane records the unit-of-work
// route writes. This route composes ConfigUseCase rather than the shared InTx
// body, so its journaling is its own code (memories.go calling
// EventsJournalUseCase.RecordMemoryEvent in the same unit of work); the
// payloads it must produce are the ones the store route produces
// (dolt.TestEventsJournal_MemoryPayloads), row for row.
func TestMemoriesJournalRecords(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "mjr")
	configurer, ok := provider.(storage.EventsJournalConfigurer)
	if !ok {
		t.Fatalf("provider %T does not implement storage.EventsJournalConfigurer", provider)
	}
	configurer.SetEventsJournalEnabled(true)
	memories, err := provider.(MemoriesSource).Memories()
	if err != nil {
		t.Fatalf("Memories(): %v", err)
	}
	readPage := func(since int64) storage.EventsJournalPage {
		page, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (storage.EventsJournalPage, error) {
			return uw.EventsJournalUseCase().ReadPage(ctx, since, 0)
		})
		if err != nil {
			t.Fatalf("ReadPage(%d): %v", since, err)
		}
		return page
	}
	head := readPage(0).Head

	key := "journal memory key"
	if _, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "one", Actor: "alice"}); err != nil {
		t.Fatal(err)
	}
	if res, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "two", Actor: "bob"}); err != nil || !res.Replaced {
		t.Fatalf("second remember = %+v, %v; want Replaced", res, err)
	}
	if res, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key, Actor: "carol"}); err != nil || !res.Found || res.Value != "two" {
		t.Fatalf("forget = %+v, %v; want found with value two", res, err)
	}
	if res, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key, Actor: "carol"}); err != nil || res.Found {
		t.Fatalf("second forget = %+v, %v; want not found, nil", res, err)
	}
	if _, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "three"}); err != nil {
		t.Fatal(err)
	}

	rows := readPage(head).Rows
	if len(rows) != 4 {
		t.Fatalf("journal rows above %d = %d, want four (remember, replace, forget, actorless remember): %+v", head, len(rows), rows)
	}
	str := func(p *string) string {
		if p == nil {
			return "<absent>"
		}
		return *p
	}
	want := []struct {
		op, actor, content, previous string
	}{
		{string(issueops.EventMemoryRemember), "alice", "one", "<absent>"},
		{string(issueops.EventMemoryRemember), "bob", "two", "one"},
		{string(issueops.EventMemoryForget), "carol", "<absent>", "two"},
		{string(issueops.EventMemoryRemember), "", "three", "<absent>"},
	}
	for i, w := range want {
		row := rows[i]
		if row.IssueJSON != "" || row.DepJSON != "" || row.CommentJSON != "" {
			t.Errorf("row %d carries a bead payload; a memory record must carry only memory_json: %+v", i, row)
		}
		var memory issueops.EventMemory
		if err := json.Unmarshal([]byte(row.MemoryJSON), &memory); err != nil {
			t.Fatalf("row %d memory_json %q: %v", i, row.MemoryJSON, err)
		}
		if row.Op != w.op || row.IssueID != "" || row.Actor != w.actor || memory.Key != key ||
			str(memory.Content) != w.content || str(memory.Previous) != w.previous {
			t.Errorf("row %d = op %s issue_id %q actor %q key %q content %s previous %s; want op %s issue_id \"\" actor %q key %q content %s previous %s",
				i, row.Op, row.IssueID, row.Actor, memory.Key, str(memory.Content), str(memory.Previous),
				w.op, w.actor, key, w.content, w.previous)
		}
	}
}

// memoryJournalRows reads the journal rows above since and decodes each row's
// memory payload.
func memoryJournalRows(t *testing.T, ctx context.Context, provider UnitOfWorkProvider, since int64) ([]storage.EventsJournalRow, []issueops.EventMemory) {
	t.Helper()
	page, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (storage.EventsJournalPage, error) {
		return uw.EventsJournalUseCase().ReadPage(ctx, since, 0)
	})
	if err != nil {
		t.Fatalf("ReadPage(%d): %v", since, err)
	}
	payloads := make([]issueops.EventMemory, len(page.Rows))
	for i, row := range page.Rows {
		if err := json.Unmarshal([]byte(row.MemoryJSON), &payloads[i]); err != nil {
			t.Fatalf("row %d (%s) memory_json %q: %v", i, row.Op, row.MemoryJSON, err)
		}
	}
	return page.Rows, payloads
}

func journalHead(t *testing.T, ctx context.Context, provider UnitOfWorkProvider) int64 {
	t.Helper()
	page, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (storage.EventsJournalPage, error) {
		return uw.EventsJournalUseCase().ReadPage(ctx, 0, 0)
	})
	if err != nil {
		t.Fatalf("ReadPage(0): %v", err)
	}
	return page.Head
}

// TestMemoriesJournalAnEmptyPreviousIsPresent is the unit-of-work half of
// dolt.TestEventsJournal_MemoryEmptyPreviousIsPresent: a memory stored as the
// empty string is a row, so a write over it records a previous value of "",
// not an absent one. The role refuses empty content, so the row is seeded by
// the config use case.
func TestMemoriesJournalAnEmptyPreviousIsPresent(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "mje")
	provider.(storage.EventsJournalConfigurer).SetEventsJournalEnabled(true)
	memories, err := provider.(MemoriesSource).Memories()
	if err != nil {
		t.Fatalf("Memories(): %v", err)
	}
	const key = "seeded empty"
	seedEmpty := func() {
		t.Helper()
		if err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
			return "seed an empty memory row", uw.ConfigUseCase().SetConfig(ctx, "kv.memory."+key, "")
		}); err != nil {
			t.Fatal(err)
		}
	}
	head := journalHead(t, ctx, provider)

	seedEmpty()
	if res, err := memories.Remember(ctx, memoryops.RememberRequest{Key: key, Content: "filled"}); err != nil || !res.Replaced {
		t.Fatalf("remember over an empty row = %+v, %v; want Replaced", res, err)
	}
	seedEmpty()
	if res, err := memories.Forget(ctx, memoryops.ForgetRequest{Key: key}); err != nil || !res.Found || res.Value != "" {
		t.Fatalf("forget of an empty row = %+v, %v; want found with an empty value", res, err)
	}

	rows, payloads := memoryJournalRows(t, ctx, provider, head)
	// The two seeds are raw config writes and record nothing.
	if len(rows) != 2 || rows[0].Op != string(issueops.EventMemoryRemember) || rows[1].Op != string(issueops.EventMemoryForget) {
		t.Fatalf("journal rows above %d = %+v, want one memory_remember and one memory_forget", head, rows)
	}
	for i, payload := range payloads {
		if payload.Previous == nil || *payload.Previous != "" {
			t.Errorf("%s over an empty row: memory_json %s has no empty previous member", rows[i].Op, rows[i].MemoryJSON)
		}
	}
}

// TestImportBatchJournalsMemories pins that an imported memory is recorded as
// the remember it is, in the batch's unit of work, with the batch's actor: the
// previous value when the key existed, none when it did not, and nothing for a
// config key outside the memory plane. A key the batch carries twice records
// its second write as a replacement of its first, which is what the rows did.
// A row that held the empty string is a previous value like any other, and a
// line `bd remember` would refuse is recorded like any other. A line whose
// value the row already holds is counted and records nothing.
func TestImportBatchJournalsMemories(t *testing.T) {
	ctx := context.Background()
	provider := newUOWRoleFixtureProvider(t, ctx, "ijm")
	provider.(storage.EventsJournalConfigurer).SetEventsJournalEnabled(true)
	memories, err := provider.(MemoriesSource).Memories()
	if err != nil {
		t.Fatalf("Memories(): %v", err)
	}
	importer, err := provider.(ImporterSource).Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	if _, err := memories.Remember(ctx, memoryops.RememberRequest{Key: "held", Content: "before"}); err != nil {
		t.Fatal(err)
	}
	if err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		return "seed an empty memory row", uw.ConfigUseCase().SetConfig(ctx, "kv.memory.empty", "")
	}); err != nil {
		t.Fatal(err)
	}

	type wantRow struct{ key, content, previous string }
	str := func(p *string) string {
		if p == nil {
			return "<absent>"
		}
		return *p
	}
	importAndCheck := func(name string, lines []publicops.ImportMemory, want []wantRow) {
		t.Helper()
		head := journalHead(t, ctx, provider)
		result, err := importer.ImportBatch(ctx, publicops.ImportBatchRequest{
			Actor:    "importer",
			Source:   "memories.jsonl",
			Memories: lines,
		})
		if err != nil {
			t.Fatalf("%s: ImportBatch: %v", name, err)
		}
		if result.MemoriesImported != len(lines) {
			t.Fatalf("%s: MemoriesImported = %d, want %d", name, result.MemoriesImported, len(lines))
		}
		rows, payloads := memoryJournalRows(t, ctx, provider, head)
		if len(rows) != len(want) {
			t.Fatalf("%s: journal rows above %d = %+v, want %d memory_remember rows", name, head, rows, len(want))
		}
		for i, w := range want {
			row, payload := rows[i], payloads[i]
			if row.Op != string(issueops.EventMemoryRemember) || row.IssueID != "" || row.Actor != "importer" ||
				payload.Key != w.key || str(payload.Content) != w.content || str(payload.Previous) != w.previous {
				t.Errorf("%s: row %d = op %s issue_id %q actor %q memory %s; want memory_remember by importer, key %q content %s previous %s",
					name, i, row.Op, row.IssueID, row.Actor, row.MemoryJSON, w.key, w.content, w.previous)
			}
		}
	}

	importAndCheck("first import", []publicops.ImportMemory{
		{Key: "kv.memory.held", Value: "after"},
		{Key: "kv.memory.new key", Value: "first"},
		{Key: "kv.memory.new key", Value: "second"},
		{Key: "kv.not-a-memory", Value: "x"},
		{Key: "kv.memory.empty", Value: "filled"},
		{Key: "kv.memory.blank", Value: "  "},
	}, []wantRow{
		{"held", "after", "before"},
		{"new key", "first", "<absent>"},
		{"new key", "second", "first"},
		{"empty", "filled", ""},
		{"blank", "  ", "<absent>"},
	})

	// Every line but the last restates what is stored.
	importAndCheck("import again", []publicops.ImportMemory{
		{Key: "kv.memory.held", Value: "after"},
		{Key: "kv.memory.new key", Value: "second"},
		{Key: "kv.not-a-memory", Value: "x"},
		{Key: "kv.memory.empty", Value: "filled"},
		{Key: "kv.memory.blank", Value: "  "},
		{Key: "kv.memory.held", Value: "changed"},
	}, []wantRow{
		{"held", "changed", "after"},
	})

	// A stored empty string is a value: restating it is unchanged too.
	if err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		return "empty the memory row again", uw.ConfigUseCase().SetConfig(ctx, "kv.memory.empty", "")
	}); err != nil {
		t.Fatal(err)
	}
	importAndCheck("import an empty value over an empty row", []publicops.ImportMemory{
		{Key: "kv.memory.empty", Value: ""},
	}, nil)
}
