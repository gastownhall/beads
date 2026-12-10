package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// gcDecayStubStore is wispGCStubStore with what `bd gc`'s direct route reaches
// past the wisp gc reads: the one-snapshot selection (recording the keys each
// call read), the commit log of phase 2 and DeleteIssue.
type gcDecayStubStore struct {
	*wispGCStubStore
	snapshotReads []string
}

func (s *gcDecayStubStore) SearchIssuesWithConfig(ctx context.Context, q string, filter types.IssueFilter, keys ...string) ([]*types.Issue, []string, error) {
	s.snapshotReads = append(s.snapshotReads, strings.Join(keys, " "))
	issues, err := s.SearchIssues(ctx, q, filter)
	if err != nil {
		return nil, nil, err
	}
	values := make([]string, len(keys))
	for i, key := range keys {
		value, err := s.GetConfig(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		values[i] = value
	}
	return issues, values, nil
}

func (s *gcDecayStubStore) Log(context.Context, int) ([]storage.CommitInfo, error) {
	return nil, nil
}

func (s *gcDecayStubStore) DeleteIssue(ctx context.Context, id string) error {
	_, err := s.deleter.Delete(ctx, issueops.DeleteRequest{IDs: []string{id}})
	return err
}

// gcDecayFakeUOW is wispGCFakeUOW with the raw SQL phase 2 of the proxied
// route counts commits through.
type gcDecayFakeUOW struct{ wispGCFakeUOW }

func (u gcDecayFakeUOW) RawSQLUseCase() domain.RawSQLUseCase { return gcDecayFakeRawSQL{} }

type gcDecayFakeRawSQL struct{ domain.RawSQLUseCase }

func (gcDecayFakeRawSQL) Query(context.Context, string, ...any) (*domain.RawSQLResult, error) {
	return &domain.RawSQLResult{Rows: [][]any{{int64(1)}}}, nil
}

type gcDecayFakeProvider struct{ s *wispGCStubStore }

func (p gcDecayFakeProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return gcDecayFakeUOW{wispGCFakeUOW{s: p.s}}, nil
}

func (p gcDecayFakeProvider) Close(context.Context) error { return nil }

// useGCDecayStub points `bd gc` at a decay over s on the named route, with
// --force and --skip-dolt, restoring gc's flags after the test.
func useGCDecayStub(t *testing.T, s *wispGCStubStore, route string, asJSON bool) *gcDecayStubStore {
	t.Helper()
	direct := &gcDecayStubStore{wispGCStubStore: s}
	useWispGCStub(t, s, asJSON)
	oldDryRun, oldForce, oldOlderThan, oldSkipDecay, oldSkipDolt, oldFull := gcDryRun, gcForce, gcOlderThan, gcSkipDecay, gcSkipDolt, gcFull
	oldProvider := uowProvider
	t.Cleanup(func() {
		gcDryRun, gcForce, gcOlderThan, gcSkipDecay, gcSkipDolt, gcFull = oldDryRun, oldForce, oldOlderThan, oldSkipDecay, oldSkipDolt, oldFull
		uowProvider = oldProvider
	})
	gcDryRun, gcForce, gcOlderThan, gcSkipDecay, gcSkipDolt, gcFull = false, true, 90, false, true, false
	if route == "proxied" {
		uowProvider = gcDecayFakeProvider{s: s}
		store, proxiedServerMode = nil, true
	} else {
		store = direct
	}
	return direct
}

// gcDecayRows is a closed gt:merge-request row and a closed unlabelled row,
// both closed past the default 90-day cutoff.
func gcDecayRows() (mr, plain *types.Issue) {
	closedAt := time.Now().UTC().AddDate(0, 0, -100)
	mr = &types.Issue{ID: "fx-mr", Title: "mr", Status: types.StatusClosed, IssueType: types.TypeTask,
		Labels: []string{mrLabel}, ClosedAt: &closedAt, UpdatedAt: closedAt}
	plain = &types.Issue{ID: "fx-plain", Title: "plain", Status: types.StatusClosed, IssueType: types.TypeTask,
		ClosedAt: &closedAt, UpdatedAt: closedAt}
	return mr, plain
}

// TestGCDecayHoldsBackProtectedLabels is AC-5: with labels.protected naming
// gt:merge-request, `bd gc --force` decay on the direct and the proxied-server
// route keeps the closed labelled row, deletes the unlabelled one, and reports
// the hold-back (protected_label_skipped under --json, the Skipping line in
// text). On the direct route the selection, types.retained and
// labels.protected are one SearchIssuesWithConfig call.
func TestGCDecayHoldsBackProtectedLabels(t *testing.T) {
	for _, route := range []string{"direct", "proxied"} {
		for _, asJSON := range []bool{true, false} {
			name := route + "/text"
			if asJSON {
				name = route + "/json"
			}
			t.Run(name, func(t *testing.T) {
				mr, plain := gcDecayRows()
				s := newWispGCStubStore(mr, plain)
				s.config[issueops.SettingKeyLabelsProtected] = mrLabel
				direct := useGCDecayStub(t, s, route, asJSON)

				stdout, stderr, err := captureWispGC(t, func() error { return gcCmd.RunE(gcCmd, nil) })
				if err != nil {
					t.Fatalf("bd gc: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
				}
				if got := deletedIDs(s.deleter); !slices.Equal(got, []string{plain.ID}) {
					t.Errorf("deleted %v, want only %s", got, plain.ID)
				}
				if asJSON {
					obj := decodeSingleJSONObject(t, stdout)
					if got, _ := obj["protected_label_skipped"].(float64); got != 1 {
						t.Errorf("protected_label_skipped = %v, want 1 in %v", obj["protected_label_skipped"], obj)
					}
				} else if want := "Skipping 1 bead(s) carrying a protected label (labels.protected)"; !strings.Contains(stdout, want) {
					t.Errorf("stdout lacks %q:\n%s", want, stdout)
				}
				if route == "direct" {
					want := []string{issueops.SettingKeyTypesRetained + " " + issueops.SettingKeyLabelsProtected}
					if !slices.Equal(direct.snapshotReads, want) {
						t.Errorf("one-snapshot reads = %q, want %q: the selection and both settings on one transaction", direct.snapshotReads, want)
					}
				}
			})
		}
	}
}
