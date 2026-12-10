package main

import (
	"context"
	"errors"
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

// protectedLabelDoor is one command door labels.protected guards, run over a
// wispGCStubStore holding a gt:merge-request row and an unlabelled one that
// the door would otherwise delete.
type protectedLabelDoor struct {
	name string
	rows func() (mr, plain *types.Issue)
	run  func(t *testing.T, s *wispGCStubStore, asJSON bool) error
}

// protectedLabelCommandDoors is every command door: wisp gc (abandoned,
// --closed, --all) and `bd gc` decay, each with --force, on the direct and
// the proxied-server route.
func protectedLabelCommandDoors() []protectedLabelDoor {
	staleWisps := func(status types.Status) func() (*types.Issue, *types.Issue) {
		return func() (*types.Issue, *types.Issue) {
			idle := time.Now().UTC().Add(-2 * time.Hour)
			mr := &types.Issue{ID: "fx-wisp-mr", Title: "mr", Status: status, IssueType: types.TypeTask, Ephemeral: true,
				Labels: []string{mrLabel}, UpdatedAt: idle}
			plain := &types.Issue{ID: "fx-wisp-plain", Title: "plain", Status: status, IssueType: types.TypeTask, Ephemeral: true,
				UpdatedAt: idle}
			return mr, plain
		}
	}
	wispGC := func(route string, args ...string) func(*testing.T, *wispGCStubStore, bool) error {
		return func(t *testing.T, s *wispGCStubStore, asJSON bool) error {
			if route == "direct" {
				useWispGCStub(t, s, asJSON)
				return runWispGC(newWispGCTestCmd(t, append(args, "--force")...), nil)
			}
			useWispGCProxiedStub(t, s, asJSON)
			return runWispGCProxiedServer(context.Background(), false, time.Hour,
				slices.Contains(args, "--all"), slices.Contains(args, "--closed"), true, nil)
		}
	}
	gcDecay := func(route string) func(*testing.T, *wispGCStubStore, bool) error {
		return func(t *testing.T, s *wispGCStubStore, asJSON bool) error {
			useGCDecayStub(t, s, route, asJSON)
			return gcCmd.RunE(gcCmd, nil)
		}
	}
	var doors []protectedLabelDoor
	for _, route := range []string{"direct", "proxied"} {
		doors = append(doors,
			protectedLabelDoor{"wisp-gc/" + route + "/abandoned", staleWisps(types.StatusOpen), wispGC(route)},
			protectedLabelDoor{"wisp-gc/" + route + "/closed", staleWisps(types.StatusClosed), wispGC(route, "--closed")},
			protectedLabelDoor{"wisp-gc/" + route + "/all", staleWisps(types.StatusClosed), wispGC(route, "--all")},
			protectedLabelDoor{"gc-decay/" + route, gcDecayRows, gcDecay(route)},
		)
	}
	return doors
}

// forEachOutputMode runs fn as a subtest of door in --json and in text mode.
func forEachOutputMode(t *testing.T, door protectedLabelDoor, fn func(t *testing.T, asJSON bool)) {
	for _, asJSON := range []bool{true, false} {
		name := door.name + "/text"
		if asJSON {
			name = door.name + "/json"
		}
		t.Run(name, func(t *testing.T) { fn(t, asJSON) })
	}
}

// TestProtectedLabelsUnsetLeavesEveryCommandDoorUnchanged is AC-7 at the
// command doors: with labels.protected unset, wisp gc (abandoned, --closed,
// --all) and `bd gc` decay, on the direct and the proxied-server route, delete
// the gt:merge-request row with the unlabelled one, as on main, and neither the
// --json result nor the text output mentions a protected label.
func TestProtectedLabelsUnsetLeavesEveryCommandDoorUnchanged(t *testing.T) {
	for _, d := range protectedLabelCommandDoors() {
		forEachOutputMode(t, d, func(t *testing.T, asJSON bool) {
			mr, plain := d.rows()
			s := newWispGCStubStore(mr, plain)
			stdout, stderr, err := captureWispGC(t, func() error { return d.run(t, s, asJSON) })
			if err != nil {
				t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s", d.name, err, stdout, stderr)
			}
			if got, want := deletedIDs(s.deleter), []string{mr.ID, plain.ID}; !slices.Equal(got, want) {
				t.Errorf("deleted %v, want %v: an unset setting protects nothing", got, want)
			}
			if strings.Contains(stdout+stderr, "protected label") {
				t.Errorf("output mentions a protected label with the setting unset:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
			if asJSON {
				if obj := decodeSingleJSONObject(t, stdout); obj["protected_label_skipped"] != nil {
					t.Errorf("--json carries protected_label_skipped with the setting unset: %v", obj)
				}
			}
		})
	}
}

// TestProtectedLabelsReadErrorFailsEveryCommandDoor is AC-8 at the command
// doors: when labels.protected cannot be read, every door fails and sends no
// delete, not even a dry run, rather than reading the failure as "nothing
// protected".
func TestProtectedLabelsReadErrorFailsEveryCommandDoor(t *testing.T) {
	for _, d := range protectedLabelCommandDoors() {
		forEachOutputMode(t, d, func(t *testing.T, asJSON bool) {
			mr, plain := d.rows()
			s := newWispGCStubStore(mr, plain)
			s.config[issueops.SettingKeyLabelsProtected] = mrLabel
			s.configErr = errors.New("config table unreadable")
			stdout, stderr, err := captureWispGC(t, func() error { return d.run(t, s, asJSON) })
			if err == nil {
				t.Fatalf("%s with an unreadable labels.protected = nil error, want the run to fail\nstdout:\n%s\nstderr:\n%s", d.name, stdout, stderr)
			}
			if len(s.deleter.requests) != 0 || len(s.deleter.deleted) != 0 {
				t.Errorf("%s sent deletes %+v (deleted %v) after a failed read, want none", d.name, s.deleter.requests, s.deleter.deleted)
			}
		})
	}
}
