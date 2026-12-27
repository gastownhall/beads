package uow

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

func labelRaceFixture(t *testing.T) (context.Context, UnitOfWorkProvider, string) {
	t.Helper()
	port := testutil.StartIsolatedDoltContainer(t)
	portInt, err := strconv.Atoi(port)
	require.NoError(t, err)

	bdBin := buildBDBinary(t)
	prev := proxy.ResolveExecutable
	proxy.ResolveExecutable = func() (string, error) { return bdBin, nil }
	t.Cleanup(func() { proxy.ResolveExecutable = prev })

	t.Setenv("HOME", t.TempDir())

	storeRootDir := t.TempDir()
	shutdownOnInterrupt(t, storeRootDir)
	verifiedShutdownCleanup(t, storeRootDir)
	logPath := filepath.Join(t.TempDir(), "server.log")

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	t.Cleanup(cancel)

	provider, err := NewExternalDoltServerUOWProvider(
		ctx, storeRootDir, "beads_labelrace_test", logPath,
		configfile.ExternalDoltConfig{Host: "127.0.0.1", Port: portInt},
		"root", "", 0, 0, false, "",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.Close(context.Background()) })

	const issueID = "lr-1"
	func() {
		uw, err := provider.NewUOW(ctx)
		require.NoError(t, err)
		defer uw.Close(ctx)
		_, err = uw.IssueUseCase().CreateIssue(ctx, domain.CreateIssueParams{
			Issue: &types.Issue{
				ID: issueID, Title: "label race target", Status: types.StatusOpen,
				Priority: 2, IssueType: types.TypeTask,
			},
			ExplicitID: issueID,
		}, "seeder")
		require.NoError(t, err)
		require.NoError(t, uw.LabelUseCase().AddLabel(ctx, issueID, "state:a", "seeder"))
		require.NoError(t, uw.Commit(ctx, "seed label race target"))
	}()

	return ctx, provider, issueID
}

// A second unit of work takes the issue after the first has checked its
// owner. RunTx must replay the whole guarded edit, not just its label SQL.
func TestUOW_GuardedLabelsRefuseConcurrentAssignment(t *testing.T) {
	ctx, provider, id := labelRaceFixture(t)
	attempts := 0
	err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		attempts++
		unassigned := ""
		set := []string{"reviewed"}
		_, err := uw.IssueUseCase().ApplyUpdate(ctx, id, domain.UpdateSpec{
			ExpectedAssignee: &unassigned, SetLabels: &set,
		}, "worker")
		if err != nil {
			return "", err
		}
		if attempts == 1 {
			err = RunTx(ctx, provider, func(ctx context.Context, other UnitOfWork) (string, error) {
				return "assign", other.IssueUseCase().UpdateIssue(ctx, id, map[string]any{"assignee": "bob"}, "bob")
			})
			require.NoError(t, err)
		}
		return "replace labels", nil
	})
	require.ErrorIs(t, err, storage.ErrAssigneeMismatch)
	require.GreaterOrEqual(t, attempts, 2)
	uw, err := provider.NewUOW(ctx)
	require.NoError(t, err)
	defer uw.Close(ctx)
	got, err := uw.LabelUseCase().GetLabels(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []string{"state:a"}, got)
}

// TestUOW_ConcurrentSetLabels_LastWriterWins reproduces GH#5657 on the
// proxied-server (uow) route: two writers replacing the SAME issue's full
// label set must serialize, leaving exactly one writer's set. A barrier
// between ApplyUpdate and Commit on the FIRST attempts only forces both to
// read the same snapshot before either commits, the interleaving the report's
// racing `bd update --set-labels` calls hit; the loser's replay then runs
// within RunTx's existing retry budget, with no caller-side retry loop.
func TestUOW_ConcurrentSetLabels_LastWriterWins(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a Dolt container and a dbproxy subprocess; skipped in -short")
	}
	ctx, provider, issueID := labelRaceFixture(t)
	var applied, done sync.WaitGroup
	applied.Add(2)
	done.Add(2)
	var attempts atomic.Int32

	write := func(label string) error {
		first := true
		release := func() {
			if first {
				first = false
				applied.Done()
				applied.Wait()
			}
		}
		// A first attempt that fails before the barrier must not strand the
		// other writer waiting on it.
		defer release()
		return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
			attempts.Add(1)
			set := []string{label}
			if _, err := uw.IssueUseCase().ApplyUpdate(ctx, issueID,
				domain.UpdateSpec{SetLabels: &set}, "writer-"+label); err != nil {
				return "", err
			}
			release()
			return "set labels " + label, nil
		})
	}

	errs := make([]error, 2)
	for i, label := range []string{"state:b", "state:c"} {
		go func() {
			defer done.Done()
			errs[i] = write(label)
		}()
	}
	done.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	uw, err := provider.NewUOW(ctx)
	require.NoError(t, err)
	defer uw.Close(ctx)
	got, err := uw.LabelUseCase().GetLabels(ctx, issueID)
	require.NoError(t, err)
	sort.Strings(got)
	require.Lenf(t, got, 1,
		"two concurrent --set-labels on one issue must leave exactly one writer's set; got the union %v", got)
	require.Contains(t, []string{"state:b", "state:c"}, got[0])
	require.GreaterOrEqualf(t, attempts.Load(), int32(3),
		"the overlapping loser must have replayed: %d attempts", attempts.Load())
}

// Race the real importer against the proxied update's transaction. Retain
// the caller's precondition across retries, not a fresh one from each read.
func TestUOW_GuardedLabelsRefuseConcurrentImport(t *testing.T) {
	for _, guard := range []string{"status", "assignee", "revision"} {
		t.Run(guard, func(t *testing.T) {
			ctx, provider, id := labelRaceFixture(t)
			imp, err := NewImporter(provider)
			require.NoError(t, err)
			uw, err := provider.NewUOW(ctx)
			require.NoError(t, err)
			before, err := uw.IssueUseCase().GetIssue(ctx, id)
			uw.Close(ctx)
			require.NoError(t, err)

			incoming := *before
			incoming.Title = "imported"
			incoming.UpdatedAt = before.UpdatedAt.Add(time.Minute)
			incoming.Labels = nil
			var spec domain.UpdateSpec
			var mismatch error
			switch guard {
			case "status":
				incoming.Status = types.StatusInProgress
				status := string(before.Status)
				spec.ExpectedStatus, mismatch = &status, storage.ErrStatusMismatch
				spec.RemoveLabels = []string{"state:a"}
			case "assignee":
				incoming.Assignee = "bob"
				spec.ExpectedAssignee, mismatch = &before.Assignee, storage.ErrAssigneeMismatch
				spec.AddLabels = []string{"reviewed"}
			case "revision":
				spec.ExpectedVersion, mismatch = &before.RowVersion, storage.ErrVersionMismatch
				spec.SetLabels = &[]string{}
			}
			attempts := 0
			err = RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
				attempts++
				if _, err := uw.IssueUseCase().ApplyUpdate(ctx, id, spec, "worker"); err != nil {
					return "", err
				}
				if attempts == 1 {
					_, err := imp.ImportBatch(ctx, publicops.ImportBatchRequest{
						Actor: "importer", Source: "test.jsonl", SyncIssuePrefix: "lr", Issues: []*types.Issue{&incoming},
					})
					require.NoError(t, err)
				}
				return "guarded label edit", nil
			})
			require.ErrorIs(t, err, mismatch)
			require.GreaterOrEqual(t, attempts, 2)
			check, err := provider.NewUOW(ctx)
			require.NoError(t, err)
			defer check.Close(ctx)
			after, err := check.IssueUseCase().GetIssue(ctx, id)
			require.NoError(t, err)
			require.Equal(t, incoming.Title, after.Title)
			require.NotEqual(t, before.RowVersion, after.RowVersion)
			got, err := check.LabelUseCase().GetLabels(ctx, id)
			require.NoError(t, err)
			require.Equal(t, []string{"state:a"}, got)
		})
	}
}

// The non-strict uowstore create adapter passes an ID on the issue, not
// CreateIssueParams.ExplicitID. Its repository upsert is not ImportBatch.
func TestUOW_GuardedLabelsRefuseConcurrentWispUpsert(t *testing.T) {
	ctx, provider, _ := labelRaceFixture(t)
	const id = "lr-wisp"
	write := func(title string) error {
		return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
			_, err := uw.IssueUseCase().CreateWisp(ctx, domain.CreateIssueParams{Issue: &types.Issue{
				ID: id, Title: title, Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2, Ephemeral: true,
			}}, "writer")
			return title, err
		})
	}
	require.NoError(t, write("seed"))
	before, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (*types.Issue, error) {
		return uw.IssueUseCase().GetWisp(ctx, id)
	})
	require.NoError(t, err)
	attempts := 0
	err = RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		attempts++
		_, err := uw.IssueUseCase().ApplyUpdate(ctx, id, domain.UpdateSpec{
			ExpectedVersion: &before.RowVersion, AddLabels: []string{"reviewed"},
		}, "worker")
		if err == nil && attempts == 1 {
			require.NoError(t, write("replacement"))
		}
		return "add label", err
	})
	require.ErrorIs(t, err, storage.ErrVersionMismatch)
	require.GreaterOrEqual(t, attempts, 2)
	check, err := provider.NewUOW(ctx)
	require.NoError(t, err)
	defer check.Close(ctx)
	after, err := check.IssueUseCase().GetWisp(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "replacement", after.Title)
	require.NotEqual(t, before.RowVersion, after.RowVersion)
	got, err := check.LabelUseCase().GetWispLabels(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A batch of non-strict domain creates uses its own ID generator and
// repository upsert, not the public importer's issueops path.
func TestUOW_GuardedLabelsRefuseGeneratedIDReuse(t *testing.T) {
	ctx, provider, _ := labelRaceFixture(t)
	create := func(owner string) *types.Issue {
		t.Helper()
		id, err := RunTxResult(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, string, error) {
			if err := uw.ConfigUseCase().SetConfig(ctx, "issue_prefix", "lr"); err != nil {
				return "", "", err
			}
			row := &types.Issue{
				Title: "generated", Description: "stable inputs", Assignee: owner,
				CreatedAt: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
				Status:    types.StatusOpen, Priority: 2, IssueType: types.TypeTask,
			}
			_, err := uw.IssueUseCase().CreateIssues(ctx, []domain.CreateIssueParams{{Issue: row}}, "creator")
			return row.ID, "create", err
		})
		require.NoError(t, err)
		got, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (*types.Issue, error) {
			return uw.IssueUseCase().GetIssue(ctx, id)
		})
		require.NoError(t, err)
		return got
	}
	before := create("alice")
	attempts := 0
	err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		attempts++
		_, err := uw.IssueUseCase().ApplyUpdate(ctx, before.ID, domain.UpdateSpec{
			ExpectedAssignee: &before.Assignee, AddLabels: []string{"stale"},
		}, "worker")
		if err == nil && attempts == 1 {
			require.NoError(t, RunTx(ctx, provider, func(ctx context.Context, other UnitOfWork) (string, error) {
				_, err := other.IssueUseCase().DeleteIssue(ctx, before.ID, "creator")
				return "remove", err
			}))
			after := create("bob")
			require.Equal(t, before.ID, after.ID)
			require.NotEqual(t, before.RowVersion, after.RowVersion)
			require.Equal(t, "bob", after.Assignee)
		}
		return "add label", err
	})
	require.ErrorIs(t, err, storage.ErrAssigneeMismatch)
	require.GreaterOrEqual(t, attempts, 2)
	check, err := provider.NewUOW(ctx)
	require.NoError(t, err)
	defer check.Close(ctx)
	got, err := check.LabelUseCase().GetLabels(ctx, before.ID)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A guarded label edit can force a non-strict create to replay. Let a peer
// take the first ID between rollback and replay, before the next snapshot.
func TestRunCreateIssueReplayKeepsPeerRow(t *testing.T) {
	ctx, provider, _ := labelRaceFixture(t)
	kit := newUOWRoleFixtureKit(provider, "lr")
	require.NoError(t, kit.SetConfig(ctx, "issue_prefix", "lr"))
	read := func(id string) *types.Issue {
		t.Helper()
		row, err := RunTxRead(ctx, provider, func(ctx context.Context, uw UnitOfWork) (*types.Issue, error) {
			return uw.IssueUseCase().GetIssue(ctx, id)
		})
		require.NoError(t, err)
		return row
	}
	for _, id := range []string{"", "lr-explicit"} {
		issue := &types.Issue{ID: id, Title: "mine", IssueType: types.TypeTask, Priority: 2}
		var first string
		fault := &importReplayFaultProvider{UnitOfWorkProvider: provider, between: func(ctx context.Context) {
			first = issue.ID
			require.NotEmpty(t, first)
			if id == "" {
				require.NoError(t, kit.CreateIssue(ctx, &types.Issue{
					ID: first, Title: "peer", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2,
				}, "peer"))
			}
		}}
		got, err := RunCreateIssue(ctx, fault, domain.CreateIssueParams{Issue: issue}, "creator", "")
		require.NoError(t, err)
		require.Equal(t, 1, fault.faults)
		require.Equal(t, issue.ID, got.ID)
		if id == "" {
			require.Equal(t, "peer", read(first).Title)
			require.NotEqual(t, first, got.ID)
		} else {
			require.Equal(t, id, got.ID)
		}
		require.Equal(t, "mine", read(got.ID).Title)
	}
}
