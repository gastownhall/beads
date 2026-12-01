package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// These cover `bd dep list a b c`'s two halves above the role: which store each
// resolved anchor is asked, and what the shared printer emits. Everything below
// them is the role's, pinned by backend/conformance/edge_reader_contract.go.

// edgeReaderStore is a DoltStorage whose only real method is the accessor under
// test. Every other call is a nil panic, which is the assertion: this path must
// reach storage through the role and nothing else.
type edgeReaderStore struct {
	storage.DoltStorage
	reader issueops.EdgeReader
	err    error
}

func (s *edgeReaderStore) EdgeReader() (issueops.EdgeReader, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.reader, nil
}

type fakeEdgeReader struct {
	edges   map[string][]*types.Dependency
	missing map[string]bool
	err     error

	mu    sync.Mutex
	calls [][]string
}

func (f *fakeEdgeReader) ReadEdges(_ context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), req.IDs...))
	f.mu.Unlock()
	if f.err != nil {
		return issueops.EdgeReadResult{}, f.err
	}
	result := issueops.EdgeReadResult{Anchors: make([]issueops.AnchorEdges, 0, len(req.IDs))}
	for _, id := range req.IDs {
		result.Anchors = append(result.Anchors, issueops.AnchorEdges{
			ID:      id,
			Edges:   f.edges[id],
			Missing: f.missing[id],
		})
	}
	return result, nil
}

func edgeReaderAnchorFor(id string, reader issueops.EdgeReader) depListAnchor {
	return depListAnchor{fullID: id, store: &edgeReaderStore{reader: reader}}
}

// TestDepListEdgesReportsTheReadFailure is the regression for a shipped defect:
// the pre-role code fell through to the hydrated neighbor listing on ANY error,
// so a transient failure turned `bd dep list a b --json` from an array of
// dependency records into an array of ISSUES, with no error and no warning.
func TestDepListEdgesReportsTheReadFailure(t *testing.T) {
	want := errors.New("dependency table is unreachable")
	reader := &fakeEdgeReader{err: want}
	anchors := []depListAnchor{
		edgeReaderAnchorFor("bd-1", reader),
		edgeReaderAnchorFor("bd-2", reader),
	}

	if _, err := readDepListEdges(context.Background(), anchors, "", nil); !errors.Is(err, want) {
		t.Fatalf("readDepListEdges error = %v, want the read failure; a fall-through here changes the --json shape", err)
	}
}

// TestDepListEdgesAsksEachAnchorsOwnStore pins the routed half of the same
// defect: a batch whose anchors resolved to different stores also fell through
// to the neighbor listing, so a cross-rig `bd dep list` emitted a different
// document from a same-rig one. It also pins that no store is asked for another
// store's ids — an id sent to the wrong database comes back Missing, which
// reads as "no such issue".
func TestDepListEdgesAsksEachAnchorsOwnStore(t *testing.T) {
	home := &fakeEdgeReader{edges: map[string][]*types.Dependency{
		"hq-1": {{IssueID: "hq-1", DependsOnID: "hq-2", Type: types.DepBlocks}},
	}}
	rig := &fakeEdgeReader{edges: map[string][]*types.Dependency{
		"gt-1": {{IssueID: "gt-1", DependsOnID: "gt-2", Type: types.DepRelated}},
	}}
	homeStore := &edgeReaderStore{reader: home}
	rigStore := &edgeReaderStore{reader: rig}

	anchors := []depListAnchor{
		{fullID: "hq-1", store: homeStore},
		{fullID: "gt-1", store: rigStore},
		{fullID: "hq-3", store: homeStore},
	}
	got, err := readDepListEdges(context.Background(), anchors, "", nil)
	if err != nil {
		t.Fatalf("readDepListEdges: %v", err)
	}

	// The answer is in ARGUMENT order, not store order: the two stores were
	// called one after the other, and reassembling by store would have put
	// gt-1 last.
	wantOrder := []string{"hq-1", "gt-1", "hq-3"}
	if len(got) != len(wantOrder) {
		t.Fatalf("anchors = %d, want %d", len(got), len(wantOrder))
	}
	for i, want := range wantOrder {
		if got[i].ID != want {
			t.Fatalf("anchor order = %v, want %v", []string{got[0].ID, got[1].ID, got[2].ID}, wantOrder)
		}
	}

	// One call per store, each carrying only its own ids.
	if len(home.calls) != 1 || strings.Join(home.calls[0], ",") != "hq-1,hq-3" {
		t.Errorf("home store calls = %v, want one for [hq-1 hq-3]", home.calls)
	}
	if len(rig.calls) != 1 || strings.Join(rig.calls[0], ",") != "gt-1" {
		t.Errorf("rig store calls = %v, want one for [gt-1]", rig.calls)
	}
}

// TestDepListEdgesCollapsesARepeatedAnchor pins that a repeat is one entry, so
// the printed answer and the --json array cannot double-count an id the caller
// named twice.
func TestDepListEdgesCollapsesARepeatedAnchor(t *testing.T) {
	reader := &fakeEdgeReader{edges: map[string][]*types.Dependency{
		"bd-1": {{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks}},
	}}
	store := &edgeReaderStore{reader: reader}
	anchors := []depListAnchor{
		{fullID: "bd-1", store: store},
		{fullID: "bd-9", store: store},
		{fullID: "bd-1", store: store},
	}

	got, err := readDepListEdges(context.Background(), anchors, "", nil)
	if err != nil {
		t.Fatalf("readDepListEdges: %v", err)
	}
	if len(got) != 2 || got[0].ID != "bd-1" || got[1].ID != "bd-9" {
		t.Fatalf("anchors = %+v, want bd-1 then bd-9, each once", got)
	}
}

// TestDepListEdgesForwardsTheTypeFilter pins that --type reaches the role
// rather than being applied after the read. The role narrows in the query it
// runs; a filter applied here would have read every edge first.
func TestDepListEdgesForwardsTheTypeFilter(t *testing.T) {
	reader := &recordingTypeEdgeReader{}
	anchors := []depListAnchor{
		edgeReaderAnchorFor("bd-1", reader),
		edgeReaderAnchorFor("bd-2", reader),
	}
	if _, err := readDepListEdges(context.Background(), anchors, "tracks", nil); err != nil {
		t.Fatalf("readDepListEdges: %v", err)
	}
	if len(reader.types) != 1 || reader.types[0] != types.DependencyType("tracks") {
		t.Fatalf("role was handed types %v, want the one --type named", reader.types)
	}
}

type recordingTypeEdgeReader struct{ types []types.DependencyType }

func (r *recordingTypeEdgeReader) ReadEdges(_ context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
	r.types = append([]types.DependencyType(nil), req.Types...)
	return issueops.EdgeReadResult{Anchors: []issueops.AnchorEdges{}}, nil
}

// TestDepListExactLocalPassIsOneRead pins the batch cost: every argument goes
// to the local store in one role call, and only the ones that exist exactly as
// typed come back settled. A ghost is left out so the per-argument resolver
// still gets to try it as a partial id or a routed id, and an empty argument is
// held back because the role would reject the whole request over it.
func TestDepListExactLocalPassIsOneRead(t *testing.T) {
	reader := &fakeEdgeReader{
		edges: map[string][]*types.Dependency{
			"bd-1": {{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks}},
		},
		missing: map[string]bool{"bd-9": true},
	}
	store := &edgeReaderStore{reader: reader}

	known := readExactLocalDepListEdges(context.Background(), store, []string{"bd-1", "", "bd-9", "bd-2"}, "")

	if len(reader.calls) != 1 || strings.Join(reader.calls[0], ",") != "bd-1,bd-9,bd-2" {
		t.Fatalf("role calls = %v, want one for [bd-1 bd-9 bd-2]", reader.calls)
	}
	if len(known) != 2 {
		t.Fatalf("known = %v, want bd-1 and bd-2 only", known)
	}
	if got := known["bd-1"]; len(got.Edges) != 1 || got.Edges[0].DependsOnID != "bd-2" {
		t.Errorf("known[bd-1] = %+v, want the edge the role returned", got)
	}
	if _, ok := known["bd-2"]; !ok {
		t.Errorf("known is missing bd-2, an anchor that exists with no edges")
	}
	if _, ok := known["bd-9"]; ok {
		t.Errorf("known holds the ghost bd-9; it has to reach the per-argument resolver")
	}
}

// TestDepListExactLocalPassForwardsTheTypeFilter pins that the first read is
// narrowed like the second: its edges are the ones printed, so an unfiltered
// read here would print every edge type under --type.
func TestDepListExactLocalPassForwardsTheTypeFilter(t *testing.T) {
	reader := &recordingTypeEdgeReader{}
	store := &edgeReaderStore{reader: reader}
	readExactLocalDepListEdges(context.Background(), store, []string{"bd-1", "bd-2"}, "tracks")
	if len(reader.types) != 1 || reader.types[0] != types.DependencyType("tracks") {
		t.Fatalf("role was handed types %v, want the one --type named", reader.types)
	}
}

// TestDepListExactLocalPassYieldsOnFailure pins that the first read never
// decides a failure. It answers nothing, and the per-argument path then
// resolves and reports exactly as it did before the pass existed.
func TestDepListExactLocalPassYieldsOnFailure(t *testing.T) {
	ctx := context.Background()
	args := []string{"bd-1", "bd-2"}
	if known := readExactLocalDepListEdges(ctx, nil, args, ""); known != nil {
		t.Errorf("nil store: known = %v, want nil", known)
	}
	if known := readExactLocalDepListEdges(ctx, &edgeReaderStore{err: errors.New("no edge reader")}, args, ""); known != nil {
		t.Errorf("accessor failure: known = %v, want nil", known)
	}
	failing := &edgeReaderStore{reader: &fakeEdgeReader{err: errors.New("dependency table is unreachable")}}
	if known := readExactLocalDepListEdges(ctx, failing, args, ""); known != nil {
		t.Errorf("read failure: known = %v, want nil", known)
	}
	untouched := &fakeEdgeReader{}
	if known := readExactLocalDepListEdges(ctx, &edgeReaderStore{reader: untouched}, []string{"", ""}, ""); known != nil || len(untouched.calls) != 0 {
		t.Errorf("only empty arguments: known = %v, role calls = %v, want nil and none", known, untouched.calls)
	}
}

// TestDepListResolvesKnownAnchorsWithoutAStoreCall is the regression for the
// per-argument cost. The store's only real method is the EdgeReader accessor,
// so a search or an issue read for a settled argument is a nil panic here.
func TestDepListResolvesKnownAnchorsWithoutAStoreCall(t *testing.T) {
	store := &edgeReaderStore{reader: &fakeEdgeReader{}}
	known := map[string]issueops.AnchorEdges{
		"bd-1": {ID: "bd-1"},
		"bd-2": {ID: "bd-2"},
		"bd-3": {ID: "bd-3"},
	}

	resolved, err := resolveDepListAnchors(context.Background(), store, []string{"bd-3", "bd-1", "bd-2"}, true, known)
	if err != nil {
		t.Fatalf("resolveDepListAnchors: %v", err)
	}
	want := []string{"bd-3", "bd-1", "bd-2"}
	if len(resolved) != len(want) {
		t.Fatalf("resolved = %d anchors, want %d", len(resolved), len(want))
	}
	for i, id := range want {
		if resolved[i].fullID != id {
			t.Errorf("resolved[%d] = %s, want %s (argument order)", i, resolved[i].fullID, id)
		}
		if resolved[i].store != storage.DoltStorage(store) {
			t.Errorf("resolved[%d] answers from another store, want the local one", i)
		}
		if resolved[i].result != nil {
			t.Errorf("resolved[%d] carries a routing handle; a settled local id opened nothing", i)
		}
	}
}

// TestDepListEdgesDoesNotRereadKnownAnchors pins the other half: an anchor the
// first read answered is printed from that answer, in argument order, and only
// the anchors it did not answer are asked for.
func TestDepListEdgesDoesNotRereadKnownAnchors(t *testing.T) {
	reader := &fakeEdgeReader{edges: map[string][]*types.Dependency{
		"bd-3": {{IssueID: "bd-3", DependsOnID: "bd-4", Type: types.DepBlocks}},
	}}
	store := &edgeReaderStore{reader: reader}
	known := map[string]issueops.AnchorEdges{
		"bd-1": {ID: "bd-1", Edges: []*types.Dependency{{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks}}},
	}
	anchors := []depListAnchor{
		{fullID: "bd-3", store: store},
		{fullID: "bd-1", store: store},
		{fullID: "bd-3", store: store},
	}

	got, err := readDepListEdges(context.Background(), anchors, "", known)
	if err != nil {
		t.Fatalf("readDepListEdges: %v", err)
	}
	if len(reader.calls) != 1 || strings.Join(reader.calls[0], ",") != "bd-3,bd-3" {
		t.Errorf("role calls = %v, want one for bd-3 alone", reader.calls)
	}
	if len(got) != 2 || got[0].ID != "bd-3" || got[1].ID != "bd-1" {
		t.Fatalf("anchors = %+v, want bd-3 then bd-1, each once", got)
	}
	if len(got[1].Edges) != 1 || got[1].Edges[0].DependsOnID != "bd-2" {
		t.Errorf("bd-1 edges = %+v, want the answer the first read gave", got[1].Edges)
	}
	if len(got[0].Edges) != 1 || got[0].Edges[0].DependsOnID != "bd-4" {
		t.Errorf("bd-3 edges = %+v, want the second read's answer", got[0].Edges)
	}

	// With every anchor known there is nothing left to ask.
	idle := &fakeEdgeReader{}
	if _, err := readDepListEdges(context.Background(), []depListAnchor{{fullID: "bd-1", store: &edgeReaderStore{reader: idle}}}, "", known); err != nil {
		t.Fatalf("readDepListEdges (all known): %v", err)
	}
	if len(idle.calls) != 0 {
		t.Errorf("role calls = %v, want none when every anchor is known", idle.calls)
	}
}

// TestDepListPrintsGhostAnchorsToStderr pins the Q11-approved user-visible
// change. A ghost used to print "<id> has no dependencies" on the proxied
// route, which reads as a clean graph; it now prints the warning the direct
// route has always printed for an argument it could not resolve. Keeping it off
// stdout is what leaves --json a flat array of dependency records.
func TestDepListPrintsGhostAnchorsToStderr(t *testing.T) {
	anchors := []issueops.AnchorEdges{
		{ID: "bd-1", Edges: []*types.Dependency{{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks}}},
		{ID: "bd-ghost", Missing: true},
		{ID: "bd-bare"},
	}

	t.Run("human", func(t *testing.T) {
		stdout, stderr := captureDepListOutput(t, false, anchors)
		if !strings.Contains(stderr, "warning: no issue found: bd-ghost (skipped)") {
			t.Errorf("stderr = %q, want the ghost warning", stderr)
		}
		if strings.Contains(stdout, "bd-ghost") {
			t.Errorf("stdout = %q, want the ghost anchor absent from the listing", stdout)
		}
		if !strings.Contains(stdout, "bd-bare has no dependencies") {
			t.Errorf("stdout = %q, want the present-but-edgeless anchor reported as having none", stdout)
		}
	})

	t.Run("json", func(t *testing.T) {
		stdout, stderr := captureDepListOutput(t, true, anchors)
		if !strings.Contains(stderr, "warning: no issue found: bd-ghost (skipped)") {
			t.Errorf("stderr = %q, want the ghost warning in --json mode too", stderr)
		}
		var got []*types.Dependency
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("--json output %q is not an array of dependency records: %v", stdout, err)
		}
		if len(got) != 1 || got[0].DependsOnID != "bd-2" {
			t.Fatalf("--json output = %q, want the one edge flattened across the anchors", stdout)
		}
	})
}

func captureDepListOutput(t *testing.T, asJSON bool, anchors []issueops.AnchorEdges) (stdout, stderr string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	oldOut, oldErr, oldJSON := os.Stdout, os.Stderr, jsonOutput
	os.Stdout, os.Stderr, jsonOutput = outW, errW, asJSON
	t.Cleanup(func() { os.Stdout, os.Stderr, jsonOutput = oldOut, oldErr, oldJSON })

	printErr := printDepListEdges(anchors)
	_ = outW.Close()
	_ = errW.Close()
	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	if printErr != nil {
		t.Fatalf("printDepListEdges: %v", printErr)
	}
	return string(outBytes), string(errBytes)
}

type fixedEdgeReader struct{ edges []*types.Dependency }

func (r fixedEdgeReader) ReadEdges(_ context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
	return issueops.EdgeReadResult{Anchors: []issueops.AnchorEdges{{ID: req.IDs[0], Edges: r.edges}}}, nil
}

// TestDepListSingleIDNoLocalDepsWithExternalEdge pins #6557: the single-id
// "down" route shows no rows (Relations dropped the external edge), so the
// human line must not affirmatively say "has no dependencies" — the edge is
// stored and was just named on stderr. With no stored edge at all, the old
// line stays.
func TestDepListSingleIDNoLocalDepsWithExternalEdge(t *testing.T) {
	run := func(edges []*types.Dependency) (string, string) {
		return captureStdio(t, func() {
			hidden := warnDroppedDepEdges(context.Background(), fixedEdgeReader{edges: edges}, "bd-1", "", nil)
			printNoDependencies("bd-1", hidden)
		})
	}

	t.Run("external only", func(t *testing.T) {
		stdout, stderr := run([]*types.Dependency{{IssueID: "bd-1", DependsOnID: "external:proj:cap", Type: types.DepBlocks}})
		if strings.Contains(stdout, "has no dependencies") {
			t.Errorf("stdout = %q, must not claim no dependencies when an external edge is stored", stdout)
		}
		if !strings.Contains(stdout, "bd-1 has no local dependencies (1 cross-repo/external edge(s) listed on stderr)") {
			t.Errorf("stdout = %q, want the no-local-dependencies line", stdout)
		}
		if !strings.Contains(stderr, "external:proj:cap via blocks") {
			t.Errorf("stderr = %q, want the dropped edge named", stderr)
		}
	})

	t.Run("none", func(t *testing.T) {
		stdout, stderr := run(nil)
		if !strings.Contains(stdout, "bd-1 has no dependencies") {
			t.Errorf("stdout = %q, want the unchanged no-dependencies line", stdout)
		}
		if stderr != "" {
			t.Errorf("stderr = %q, want nothing", stderr)
		}
	})
}
