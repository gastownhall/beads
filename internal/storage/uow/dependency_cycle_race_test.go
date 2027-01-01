package uow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/testutil/sqlgate"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestOverlappingEdgeWritesKeepTheGraphAcyclic pins the dependency graph lock
// on the unit-of-work path (proxied mode, bd serve). Every write of a case
// passes its checks, or is waiting to begin, before the first one commits.
func TestOverlappingEdgeWritesKeepTheGraphAcyclic(t *testing.T) {
	server := testutil.StartIsolatedDoltContainerHandle(t)
	port, err := strconv.Atoi(server.Port)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	const database = "dependency_cycle_race"
	ep := proxy.Endpoint{Host: "127.0.0.1", Port: port}
	opened, err := openAndInitSchema(ctx, "tcp", ep, "", database, "root", "", "", false, "", providerOptions{}, nil)
	if err != nil {
		t.Fatalf("openAndInitSchema: %v", err)
	}
	t.Cleanup(func() { _ = opened.Close(context.Background()) })
	provider := opened.(*doltSQLProvider)
	gate := sqlgate.NewConnector(provider.db.Driver(), buildDSN("tcp", ep, database, "root", "", ""))
	original := provider.db
	provider.db = sql.OpenDB(gate)
	_ = original.Close()
	if err := RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
		return "bd: set issue prefix", uw.ConfigUseCase().SetConfig(ctx, "issue_prefix", "race")
	}); err != nil {
		t.Fatalf("set issue_prefix: %v", err)
	}

	editor, err := provider.DependencyEditor()
	if err != nil {
		t.Fatalf("DependencyEditor: %v", err)
	}
	lifecycle, err := provider.IssueLifecycle()
	if err != nil {
		t.Fatalf("IssueLifecycle: %v", err)
	}
	applier, err := provider.BatchApplier()
	if err != nil {
		t.Fatalf("BatchApplier: %v", err)
	}
	seeded := 0
	createIssue := func(id string) error {
		return RunTx(ctx, provider, func(ctx context.Context, uw UnitOfWork) (string, error) {
			_, err := uw.IssueUseCase().CreateIssue(ctx, domain.CreateIssueParams{
				Issue:      &types.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask},
				ExplicitID: id, CreateOnly: true,
			}, "tester")
			return "seed " + id, err
		})
	}
	add := func(from, to string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := editor.AddDependencies(ctx, publicops.AddDependenciesRequest{
				Actor: "tester",
				Edges: []publicops.DependencyEdge{{IssueID: from, DependsOnID: to, Type: publicops.DepBlocks}},
			})
			return err
		}
	}
	reparent := func(child, parent string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := lifecycle.Update(ctx, publicops.UpdateRequest{
				Actor: "tester", IssueID: child,
				Patch: publicops.IssuePatch{ParentID: publicops.Field[string]{Set: true, Value: parent}},
			})
			return err
		}
	}
	apply := func(from, to string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := applier.ApplyBatch(ctx, publicops.ApplyBatchRequest{
				Actor: "tester",
				Items: []publicops.ApplyItem{{Kind: publicops.ItemDepAdd, DepAdd: &publicops.DepAddItem{
					Source: publicops.Ref{ID: from}, Target: publicops.Ref{ID: to}, Type: publicops.DepBlocks,
				}}},
			})
			return err
		}
	}

	for _, tc := range []struct {
		name    string
		write   func(from, to string) func(context.Context) error
		stored  []string // edges already there, "ab" for a depends on b
		writes  []string // edges written by overlapping calls
		refused int
	}{
		{"opposite pair", add, nil, []string{"ab", "ba"}, 1},
		{"loop of three, no issue shared by two calls", add, []string{"bc", "de", "fa"}, []string{"ab", "cd", "ef"}, 1},
		{"unrelated issues", add, nil, []string{"ab", "cd"}, 0},
		{"opposite parents", reparent, nil, []string{"ab", "ba"}, 1},
		{"opposite pair in batches", apply, nil, []string{"ab", "ba"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := map[byte]string{}
			for _, letter := range []byte("abcdef") {
				seeded++
				ids[letter] = fmt.Sprintf("race-%d", seeded)
				if err := createIssue(ids[letter]); err != nil {
					t.Fatalf("create %s: %v", ids[letter], err)
				}
			}
			for _, edge := range tc.stored {
				if err := add(ids[edge[0]], ids[edge[1]])(ctx); err != nil {
					t.Fatalf("store edge %s: %v", edge, err)
				}
			}
			var ops []func(context.Context) error
			for _, edge := range tc.writes {
				ops = append(ops, tc.write(ids[edge[0]], ids[edge[1]]))
			}

			results, err := gate.Overlap(ctx, ops...)
			if err != nil {
				t.Fatal(err)
			}

			refused := 0
			for i, err := range results {
				if err == nil {
					continue
				}
				refused++
				if !errors.Is(err, publicops.ErrDependencyCycle) {
					t.Errorf("write %s: %v, want ErrDependencyCycle", tc.writes[i], err)
				}
			}
			if refused != tc.refused {
				t.Errorf("%d of %d overlapping writes refused, want %d", refused, len(ops), tc.refused)
			}
			var stored int
			if err := provider.db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM dependencies WHERE issue_id IN (?, ?, ?, ?, ?, ?)",
				ids['a'], ids['b'], ids['c'], ids['d'], ids['e'], ids['f']).Scan(&stored); err != nil {
				t.Fatalf("count edges: %v", err)
			}
			if want := len(tc.stored) + len(tc.writes) - tc.refused; stored != want {
				t.Errorf("%d edges stored, want %d", stored, want)
			}
		})
	}
}
