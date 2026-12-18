// Contributed by gascity from bd-enterprise (cmd/bd/import_chunks_test.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// Planner unit tests (bd-wire.md D3, E9-S6a). The invariants under test are the
// two the HTTPS import rests on: every request body fits the budget, and every
// readiness edge of a non-cycle row lands in the same chunk as its row or an
// earlier one. Nothing here dials or stores anything.

const testImportActor, testImportSource = "importer", "export.jsonl"

func testImportBudget(bytes, rows int) importChunkBudget {
	return importChunkBudget{Bytes: bytes, Rows: rows, Envelope: importRequestEnvelopeBytes(testImportActor, testImportSource)}
}

func plannerRow(id string, descBytes int) *types.Issue {
	at := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	return &types.Issue{
		ID: id, Title: "row " + id, Description: strings.Repeat("d", descBytes),
		Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, CreatedAt: at, UpdatedAt: at,
	}
}

// chunkBodyBytes is the size of the request a chunk becomes, with every
// optional member present: the most it can cost.
func chunkBodyBytes(t *testing.T, chunk []*types.Issue) int {
	t.Helper()
	on, source := true, testImportSource
	rows := make([]importRowWire, 0, len(chunk))
	for _, issue := range chunk {
		rows = append(rows, importRowWire{Issue: issue, WispPlane: issue.WispPlaneOverride})
	}
	raw, err := json.Marshal(importRequestWire{
		Actor: testImportActor, AllowStale: &on, ConflictSkip: &on, DryRun: &on, Issues: rows, Source: &source,
	})
	if err != nil {
		t.Fatalf("encode chunk: %v", err)
	}
	return len(raw)
}

func assertChunksFit(t *testing.T, what string, chunks [][]*types.Issue, budget importChunkBudget) {
	t.Helper()
	for i, chunk := range chunks {
		if len(chunk) == 0 {
			t.Errorf("%s chunk %d is empty", what, i)
		}
		if len(chunk) > budget.Rows {
			t.Errorf("%s chunk %d carries %d rows, over the %d-row cap", what, i, len(chunk), budget.Rows)
		}
		if n := chunkBodyBytes(t, chunk); n > budget.Bytes {
			t.Errorf("%s chunk %d encodes to %d bytes, over the %d-byte budget", what, i, n, budget.Bytes)
		}
	}
}

func depKey(d *types.Dependency) string {
	return d.IssueID + "->" + d.DependsOnID + ":" + string(d.Type)
}

// TestImportHTTPChunkBytesClampsTheOverride: the hidden override is honored
// inside [64 KiB, 16 MiB], clamped outside it, and ignored when malformed.
func TestImportHTTPChunkBytesClampsTheOverride(t *testing.T) {
	for raw, want := range map[string]int{
		"":           importHTTPChunkBytesDefault,
		"garbage":    importHTTPChunkBytesDefault,
		"-5":         importHTTPChunkBytesDefault,
		"0":          importHTTPChunkBytesDefault,
		"1024":       importHTTPChunkBytesMin,
		"131072":     131072,
		" 262144 ":   262144,
		"1073741824": importHTTPChunkBytesMax,
	} {
		t.Setenv(importHTTPChunkBytesEnv, raw)
		if got := importHTTPChunkBytes(); got != want {
			t.Errorf("%s=%q: budget %d, want %d", importHTTPChunkBytesEnv, raw, got, want)
		}
	}
	if importHTTPChunkBytesMax != 1<<20 {
		t.Errorf("the override ceiling is %d, want 1 MiB: no import request is ever over 1 MiB", importHTTPChunkBytesMax)
	}
	if importHTTPChunkBytesDefault != 768<<10 {
		t.Errorf("default budget is %d, want 768 KiB (bd-wire.md D3)", importHTTPChunkBytesDefault)
	}
}

// TestPlanImportChunksKeepsEveryBodyUnderBudgetAndEveryReadinessEdgeInline is
// the placement invariant over a graph built so that FILE order puts most
// dependents before their blockers: every chunk fits, the chunks are the rows
// in order, every readiness edge of the (acyclic) graph rides inline in its
// row's chunk or after its target's, only non-readiness edges are deferred and
// only into later chunks, no edge is lost or duplicated, and the caller's rows
// are untouched.
func TestPlanImportChunksKeepsEveryBodyUnderBudgetAndEveryReadinessEdgeInline(t *testing.T) {
	for _, budget := range []importChunkBudget{
		testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax),
		testImportBudget(96<<10, 7),
		testImportBudget(importHTTPChunkBytesDefault, importHTTPChunkRowsMax),
	} {
		t.Run(fmt.Sprintf("%dB/%drows", budget.Bytes, budget.Rows), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(7, uint64(budget.Bytes)))
			const n = 400
			// Topological rank r: a row of rank r may be blocked only by
			// lower ranks, so the readiness graph is acyclic. File order is
			// the REVERSE of rank, the worst case for inline placement.
			issues := make([]*types.Issue, n)
			for i := range n {
				rank := n - 1 - i
				issue := plannerRow(fmt.Sprintf("bd-%03d", rank), rng.IntN(6000))
				issue.Labels = []string{"imported", fmt.Sprintf("rank-%d", rank%5)}
				for k := 0; k < 3 && rank > 0; k++ {
					blocker := fmt.Sprintf("bd-%03d", rng.IntN(rank))
					typ := types.DepBlocks
					if k == 2 {
						typ = types.DepParentChild
					}
					issue.Dependencies = append(issue.Dependencies, &types.Dependency{IssueID: issue.ID, DependsOnID: blocker, Type: typ})
				}
				// A non-readiness edge anywhere, and one out of the batch.
				issue.Dependencies = append(issue.Dependencies,
					&types.Dependency{IssueID: issue.ID, DependsOnID: fmt.Sprintf("bd-%03d", rng.IntN(n)), Type: types.DepRelated},
					&types.Dependency{IssueID: issue.ID, DependsOnID: "elsewhere-1", Type: types.DepBlocks})
				issues[i] = issue
			}
			before := map[string][]string{}
			for _, issue := range issues {
				for _, d := range issue.Dependencies {
					before[issue.ID] = append(before[issue.ID], depKey(d))
				}
			}

			plan, err := planImportChunks(issues, budget)
			if err != nil {
				t.Fatalf("planImportChunks: %v", err)
			}
			if len(plan.Continuations) != 0 {
				t.Fatalf("no row here is oversized, yet the plan carries %d continuation fragments", len(plan.Continuations))
			}
			if len(plan.Chunks) < 2 && budget.Bytes < importHTTPChunkBytesDefault {
				t.Fatalf("the fixture was meant to need several chunks and planned %d", len(plan.Chunks))
			}
			assertChunksFit(t, "phase-1", plan.Chunks, budget)
			if flat := slices.Concat(plan.Chunks...); !slices.Equal(flat, plan.Rows) {
				t.Fatalf("the chunks are not the planned rows in order")
			}

			chunkOfID := map[string]int{}
			for c, chunk := range plan.Chunks {
				for _, row := range chunk {
					if _, seen := chunkOfID[row.ID]; !seen {
						chunkOfID[row.ID] = c
					}
				}
			}
			after := map[string][]string{}
			for _, row := range plan.Rows {
				for _, d := range row.Dependencies {
					after[row.ID] = append(after[row.ID], depKey(d))
					if target, in := chunkOfID[d.DependsOnID]; in && target > chunkOfID[row.ID] {
						t.Errorf("inline edge %s points into later chunk %d from chunk %d", depKey(d), target, chunkOfID[row.ID])
					}
				}
			}
			for _, d := range plan.Deferred {
				for _, dep := range d.deps {
					after[d.issue.ID] = append(after[d.issue.ID], depKey(dep))
					if dep.Type.AffectsReadyWork() {
						t.Errorf("readiness edge %s of a non-cycle row was deferred out of its row's chunk", depKey(dep))
					}
					if chunkOfID[dep.DependsOnID] <= chunkOfID[d.issue.ID] {
						t.Errorf("deferred edge %s targets chunk %d, not later than its row's %d", depKey(dep), chunkOfID[dep.DependsOnID], chunkOfID[d.issue.ID])
					}
				}
			}
			for id, deps := range before {
				got := after[id]
				slices.Sort(got)
				want := slices.Clone(deps)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("row %s: planned edges %v, want exactly the row's own %v", id, got, want)
				}
			}
			for _, issue := range issues {
				if len(issue.Dependencies) != len(before[issue.ID]) {
					t.Fatalf("the planner narrowed the CALLER's row %s in place", issue.ID)
				}
			}

			deferredChunks, err := packImportDeferred(plan.Deferred, nil, budget)
			if err != nil {
				t.Fatalf("packImportDeferred: %v", err)
			}
			assertChunksFit(t, "deferred-edge", deferredChunks, budget)
			for _, chunk := range deferredChunks {
				for _, row := range chunk {
					if len(row.Labels) != 0 || len(row.Comments) != 0 {
						t.Errorf("deferred-edge copy of %s carries labels or comments; the pass carries edges only", row.ID)
					}
				}
			}
		})
	}
}

// TestPlanImportChunksDefersOnlyACycleMembersEdge: a readiness cycle cannot be
// ordered, and when the cut separates its two members the ONE edge left to
// defer is the force-emitted member's; the row the cycle blocks still lands
// with every readiness edge inline.
func TestPlanImportChunksDefersOnlyACycleMembersEdge(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
	big := budget.rowLimit()/2 + 1 // two such rows never share a chunk
	a, b, dependent := plannerRow("bd-a", big), plannerRow("bd-b", big), plannerRow("bd-c", big)
	a.Dependencies = []*types.Dependency{{IssueID: "bd-a", DependsOnID: "bd-b", Type: types.DepBlocks}}
	b.Dependencies = []*types.Dependency{{IssueID: "bd-b", DependsOnID: "bd-a", Type: types.DepBlocks}}
	dependent.Dependencies = []*types.Dependency{{IssueID: "bd-c", DependsOnID: "bd-b", Type: types.DepBlocks}}

	plan, err := planImportChunks([]*types.Issue{dependent, a, b}, budget)
	if err != nil {
		t.Fatalf("planImportChunks: %v", err)
	}
	assertChunksFit(t, "phase-1", plan.Chunks, budget)
	if len(plan.Chunks) != 3 {
		t.Fatalf("planned %d chunks, want one per row (3)", len(plan.Chunks))
	}
	if len(plan.Deferred) != 1 || len(plan.Deferred[0].deps) != 1 {
		t.Fatalf("deferred %v, want exactly the one cycle edge", plan.Deferred)
	}
	if owner := plan.Deferred[0].issue.ID; owner != "bd-a" && owner != "bd-b" {
		t.Errorf("the deferred edge belongs to %s, want a cycle member", owner)
	}
	for _, row := range plan.Rows {
		if row.ID == "bd-c" && len(row.Dependencies) != 1 {
			t.Errorf("the row the cycle blocks carries %d inline edges, want its blocker inline", len(row.Dependencies))
		}
	}
}

// TestPlanImportChunksFragmentsAnOversizedRow: a row larger than one request is
// sent as a base row plus continuation fragments, each fitting on its own;
// together they carry every label, comment and dependency exactly once and in
// order, each carries the row's scalars, and the base keeps the readiness edges.
func TestPlanImportChunksFragmentsAnOversizedRow(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
	at := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	huge := plannerRow("bd-huge", 2000)
	for i := range 300 {
		huge.Comments = append(huge.Comments, &types.Comment{
			ID: fmt.Sprintf("c-%d", i), IssueID: "bd-huge", Author: "jira:dana",
			Text: strings.Repeat("x", 900), CreatedAt: at,
		})
	}
	for i := range 40 {
		huge.Labels = append(huge.Labels, fmt.Sprintf("label-%02d", i))
	}
	for i := range 30 {
		huge.Dependencies = append(huge.Dependencies, &types.Dependency{IssueID: "bd-huge", DependsOnID: fmt.Sprintf("ext-%02d", i), Type: types.DepRelated})
	}
	for i := range 10 {
		huge.Dependencies = append(huge.Dependencies, &types.Dependency{IssueID: "bd-huge", DependsOnID: fmt.Sprintf("bd-b%02d", i), Type: types.DepBlocks})
	}
	small := plannerRow("bd-small", 100)

	plan, err := planImportChunks([]*types.Issue{huge, small}, budget)
	if err != nil {
		t.Fatalf("planImportChunks: %v", err)
	}
	assertChunksFit(t, "phase-1", plan.Chunks, budget)
	if len(plan.Continuations) == 0 {
		t.Fatal("a ~280 KiB row under a 64 KiB budget produced no continuation fragments")
	}
	continuations, err := packImportContinuations(plan.Continuations, nil, budget)
	if err != nil {
		t.Fatalf("packImportContinuations: %v", err)
	}
	assertChunksFit(t, "continuation", continuations, budget)
	if sent := slices.Concat(continuations...); !slices.Equal(sent, plan.Continuations) {
		t.Errorf("the continuation pass sends %d fragments, want the plan's %d in order", len(sent), len(plan.Continuations))
	}

	var base *types.Issue
	for _, row := range plan.Rows {
		if row.ID == "bd-huge" {
			base = row
		}
	}
	readiness := 0
	for _, d := range base.Dependencies {
		if d.Type.AffectsReadyWork() {
			readiness++
		}
	}
	if readiness != 10 {
		t.Errorf("the base row carries %d of the row's 10 readiness edges; they fill it first", readiness)
	}

	var labels, comments, deps []string
	for _, frag := range append([]*types.Issue{base}, plan.Continuations...) {
		if frag.ID != "bd-huge" || frag.Title != huge.Title || frag.Description != huge.Description || !frag.UpdatedAt.Equal(huge.UpdatedAt) {
			t.Errorf("fragment %q does not carry the row's own scalars", frag.ID)
		}
		labels = append(labels, frag.Labels...)
		for _, c := range frag.Comments {
			comments = append(comments, c.ID)
		}
		for _, d := range frag.Dependencies {
			deps = append(deps, depKey(d))
		}
	}
	var wantComments, wantDeps []string
	for _, c := range huge.Comments {
		wantComments = append(wantComments, c.ID)
	}
	for _, d := range huge.Dependencies {
		wantDeps = append(wantDeps, depKey(d))
	}
	if !slices.Equal(labels, huge.Labels) || !slices.Equal(comments, wantComments) {
		t.Errorf("the fragments carry %d labels and %d comments, want the row's %d and %d, each once and in order",
			len(labels), len(comments), len(huge.Labels), len(wantComments))
	}
	slices.Sort(deps)
	slices.Sort(wantDeps)
	if !slices.Equal(deps, wantDeps) {
		t.Errorf("the fragments carry edges %v, want the row's own %v", deps, wantDeps)
	}
	if len(huge.Comments) != 300 || len(huge.Dependencies) != 40 {
		t.Error("fragmenting rewrote the CALLER's row")
	}
}

// TestPlanImportChunksRefusesWhatCannotBeSent: a row whose scalars alone
// exceed the budget, a single comment too large to sit beside them, an id-less
// row and an empty row are all refused before anything is planned.
func TestPlanImportChunksRefusesWhatCannotBeSent(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)

	_, err := planImportChunks([]*types.Issue{plannerRow("bd-1", 10), plannerRow("bd-scalar", importHTTPChunkBytesMin)}, budget)
	var tooLarge *importRowTooLargeError
	if !errors.As(err, &tooLarge) || tooLarge.ID != "bd-scalar" {
		t.Errorf("scalar-oversized row: %v, want an importRowTooLargeError naming bd-scalar", err)
	}

	oneComment := plannerRow("bd-comment", 10)
	oneComment.Comments = []*types.Comment{{Author: "a", Text: strings.Repeat("y", importHTTPChunkBytesMin)}}
	if _, err := planImportChunks([]*types.Issue{oneComment}, budget); !errors.As(err, &tooLarge) || tooLarge.ID != "bd-comment" {
		t.Errorf("one oversized comment: %v, want an importRowTooLargeError naming bd-comment", err)
	}

	if _, err := planImportChunks([]*types.Issue{plannerRow("", 10)}, budget); err == nil || !strings.Contains(err.Error(), "no id") {
		t.Errorf("id-less row: %v, want a refusal naming the missing id", err)
	}
	if _, err := planImportChunks([]*types.Issue{nil}, budget); err == nil {
		t.Error("a nil row was planned")
	}

	// A decoded `"dependencies": [null]` or `"comments": [null]` is a row the
	// Importer role refuses before its dial. Refused at plan time, it is
	// refused before chunk 1 rather than after the chunks in front of it
	// landed — so the row is placed LAST here, behind rows that would fill
	// several chunks.
	front := make([]*types.Issue, 0, 40)
	for i := range 40 {
		front = append(front, plannerRow(fmt.Sprintf("bd-front-%02d", i), 4000))
	}
	nilDep := plannerRow("bd-nil-dep", 10)
	nilDep.Dependencies = []*types.Dependency{{IssueID: "bd-nil-dep", DependsOnID: "bd-front-00", Type: types.DepBlocks}, nil}
	nilComment := plannerRow("bd-nil-comment", 10)
	nilComment.Comments = []*types.Comment{nil}
	for _, row := range []*types.Issue{nilDep, nilComment} {
		_, err := planImportChunks(append(slices.Clone(front), row), budget)
		if err == nil || !strings.Contains(err.Error(), row.ID) || !strings.Contains(err.Error(), "null") {
			t.Errorf("row %s with a null entry: %v, want a plan-time refusal naming it", row.ID, err)
		}
	}
}

// TestPackImportContinuationsSkipsStaleRows: every continuation fragment of a
// row phase 1 stale-rejected stays out of the continuation pass — its base was
// kept out of the store, and conflict_skip would otherwise still merge the
// stale snapshot's labels, comments and edges (bd-578h9.8) — while the
// fragments of every other row are sent, in order, under the budget.
func TestPackImportContinuationsSkipsStaleRows(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
	oversized := func(id string) *types.Issue {
		row := plannerRow(id, 100)
		for i := range 200 {
			row.Comments = append(row.Comments, &types.Comment{ID: fmt.Sprintf("%s-c%d", id, i), Author: "a", Text: strings.Repeat("z", 1000)})
		}
		return row
	}
	plan, err := planImportChunks([]*types.Issue{oversized("bd-kept"), oversized("bd-stale")}, budget)
	if err != nil {
		t.Fatalf("planImportChunks: %v", err)
	}
	var keptFragments int
	for _, frag := range plan.Continuations {
		if frag.ID == "bd-kept" {
			keptFragments++
		}
	}
	if keptFragments == 0 || keptFragments == len(plan.Continuations) {
		t.Fatalf("the fixture was meant to give both rows continuation fragments; bd-kept has %d of %d", keptFragments, len(plan.Continuations))
	}

	chunks, err := packImportContinuations(plan.Continuations, map[string]struct{}{"bd-stale": {}}, budget)
	if err != nil {
		t.Fatalf("packImportContinuations: %v", err)
	}
	assertChunksFit(t, "continuation", chunks, budget)
	sent := slices.Concat(chunks...)
	if len(sent) != keptFragments {
		t.Errorf("the continuation pass sends %d fragments, want bd-kept's %d", len(sent), keptFragments)
	}
	for _, frag := range sent {
		if frag.ID != "bd-kept" {
			t.Errorf("the continuation pass sends a fragment of %s, which phase 1 stale-rejected", frag.ID)
		}
	}
}

// TestPlanImportChunksConservesEveryRecordAcrossThePasses is the planner's
// whole-plan property over a mixed import — ordinary rows, oversized rows that
// fragment, readiness edges across the batch, non-readiness edges anywhere and
// edges out of it — under several budgets: every request of every pass (phase
// 1, continuations, deferred edges) fits; every label, comment and edge of
// every row is sent exactly once across the three passes; every readiness
// edge of this acyclic graph rides in phase 1 with its row; and the caller's
// rows come back untouched.
func TestPlanImportChunksConservesEveryRecordAcrossThePasses(t *testing.T) {
	for _, budget := range []importChunkBudget{
		testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax),
		testImportBudget(96<<10, 5),
		testImportBudget(128<<10, importHTTPChunkRowsMax),
	} {
		t.Run(fmt.Sprintf("%dB/%drows", budget.Bytes, budget.Rows), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(11, uint64(budget.Bytes)))
			const n = 120
			issues := make([]*types.Issue, n)
			for i := range n {
				rank := n - 1 - i // file order is the reverse of rank
				issue := plannerRow(fmt.Sprintf("bd-%03d", rank), rng.IntN(3000))
				for k := range rng.IntN(4) {
					issue.Labels = append(issue.Labels, fmt.Sprintf("l-%d-%d", rank, k))
				}
				if rank > 0 {
					for range 1 + rng.IntN(2) {
						issue.Dependencies = append(issue.Dependencies, &types.Dependency{
							IssueID: issue.ID, DependsOnID: fmt.Sprintf("bd-%03d", rng.IntN(rank)), Type: types.DepBlocks,
						})
					}
				}
				issue.Dependencies = append(issue.Dependencies,
					&types.Dependency{IssueID: issue.ID, DependsOnID: fmt.Sprintf("bd-%03d", rng.IntN(n)), Type: types.DepRelated},
					&types.Dependency{IssueID: issue.ID, DependsOnID: "elsewhere-9", Type: types.DepDiscoveredFrom})
				if rank%9 == 0 {
					// Oversized: far more comments, labels and related edges
					// than one request carries, beside small scalars.
					for c := range 150 {
						issue.Comments = append(issue.Comments, &types.Comment{
							ID: fmt.Sprintf("%s-c%03d", issue.ID, c), IssueID: issue.ID, Author: "jira:dana",
							Text: strings.Repeat("c", 200+rng.IntN(1200)),
						})
					}
					for l := range 300 {
						issue.Labels = append(issue.Labels, fmt.Sprintf("bulk-%s-%03d", issue.ID, l))
					}
					for d := range 200 {
						issue.Dependencies = append(issue.Dependencies, &types.Dependency{
							IssueID: issue.ID, DependsOnID: fmt.Sprintf("far-%s-%03d", issue.ID, d), Type: types.DepRelated,
						})
					}
				}
				issues[i] = issue
			}
			type records struct{ labels, comments, deps []string }
			collect := func(into map[string]*records, row *types.Issue, deps []*types.Dependency, aux bool) {
				r := into[row.ID]
				if r == nil {
					r = &records{}
					into[row.ID] = r
				}
				if aux {
					r.labels = append(r.labels, row.Labels...)
					for _, c := range row.Comments {
						r.comments = append(r.comments, c.ID)
					}
				}
				for _, d := range deps {
					r.deps = append(r.deps, depKey(d))
				}
			}
			want := map[string]*records{}
			snapshot := map[string]string{}
			for _, issue := range issues {
				collect(want, issue, issue.Dependencies, true)
				raw, _ := json.Marshal(issue)
				snapshot[issue.ID] = string(raw)
			}

			plan, err := planImportChunks(issues, budget)
			if err != nil {
				t.Fatalf("planImportChunks: %v", err)
			}
			if len(plan.Continuations) == 0 {
				t.Fatal("the fixture was meant to fragment its oversized rows")
			}
			continuations, err := packImportContinuations(plan.Continuations, nil, budget)
			if err != nil {
				t.Fatalf("packImportContinuations: %v", err)
			}
			deferred, err := packImportDeferred(plan.Deferred, nil, budget)
			if err != nil {
				t.Fatalf("packImportDeferred: %v", err)
			}
			assertChunksFit(t, "phase-1", plan.Chunks, budget)
			assertChunksFit(t, "continuation", continuations, budget)
			assertChunksFit(t, "deferred-edge", deferred, budget)

			chunkOfID := map[string]int{}
			for c, chunk := range plan.Chunks {
				for _, row := range chunk {
					chunkOfID[row.ID] = c
				}
			}
			got := map[string]*records{}
			for _, row := range plan.Rows {
				collect(got, row, row.Dependencies, true)
				for _, d := range row.Dependencies {
					if target, in := chunkOfID[d.DependsOnID]; in && target > chunkOfID[row.ID] {
						t.Errorf("phase-1 edge %s points into later chunk %d from chunk %d", depKey(d), target, chunkOfID[row.ID])
					}
				}
			}
			for _, row := range slices.Concat(continuations...) {
				collect(got, row, row.Dependencies, true)
				for _, d := range row.Dependencies {
					if d.Type.AffectsReadyWork() {
						t.Errorf("readiness edge %s rides a continuation fragment; this row's few readiness edges fit its base", depKey(d))
					}
				}
			}
			for _, row := range slices.Concat(deferred...) {
				if len(row.Labels) != 0 || len(row.Comments) != 0 {
					t.Errorf("deferred-edge copy of %s carries labels or comments", row.ID)
				}
				collect(got, row, row.Dependencies, false)
				for _, d := range row.Dependencies {
					if d.Type.AffectsReadyWork() {
						t.Errorf("readiness edge %s of an acyclic graph was deferred", depKey(d))
					}
				}
			}
			for id, w := range want {
				g := got[id]
				if g == nil {
					t.Errorf("row %s was not sent at all", id)
					continue
				}
				for what, pair := range map[string][2][]string{
					"labels": {g.labels, w.labels}, "comments": {g.comments, w.comments}, "edges": {g.deps, w.deps},
				} {
					sent, own := slices.Clone(pair[0]), slices.Clone(pair[1])
					slices.Sort(sent)
					slices.Sort(own)
					if !slices.Equal(sent, own) {
						t.Errorf("row %s: the passes send %d %s, want each of the row's %d exactly once", id, len(sent), what, len(own))
					}
				}
			}
			for _, issue := range issues {
				if raw, _ := json.Marshal(issue); string(raw) != snapshot[issue.ID] {
					t.Errorf("the planner rewrote the CALLER's row %s", issue.ID)
				}
			}
		})
	}
}

// plannerRowOfSize is a row whose wire encoding (importRowWireBytes) is exactly
// size bytes, padded through its description.
func plannerRowOfSize(t *testing.T, id string, size int) *types.Issue {
	t.Helper()
	row := plannerRow(id, 1)
	have, err := importRowWireBytes(row)
	if err != nil {
		t.Fatal(err)
	}
	row.Description = strings.Repeat("d", 1+size-have)
	if got, _ := importRowWireBytes(row); got != size {
		t.Fatalf("row %s encodes to %d bytes, want %d", id, got, size)
	}
	return row
}

// TestPlanImportChunksCutsExactlyAtTheBudget pins the cut's arithmetic at its
// two edges, with rows of exact encoded sizes: rows whose budgeted cost —
// the envelope plus each row and one separator — lands EXACTLY on the budget
// share a request (the cut is tight, not merely safe), and rows that would fit
// on their bytes alone but not beside the request's own envelope do not (the
// envelope is paid). Each request also stays within the budget when encoded.
func TestPlanImportChunksCutsExactlyAtTheBudget(t *testing.T) {
	envelope := importRequestEnvelopeBytes(testImportActor, testImportSource)
	const size = 20000

	t.Run("three rows land exactly on the budget", func(t *testing.T) {
		budget := importChunkBudget{Bytes: envelope + 3*(size+1), Rows: importHTTPChunkRowsMax, Envelope: envelope}
		var rows []*types.Issue
		for i := range 7 {
			rows = append(rows, plannerRowOfSize(t, fmt.Sprintf("bd-%03d", i), size))
		}
		plan, err := planImportChunks(rows, budget)
		if err != nil {
			t.Fatalf("planImportChunks: %v", err)
		}
		var counts []int
		for _, chunk := range plan.Chunks {
			counts = append(counts, len(chunk))
		}
		if !slices.Equal(counts, []int{3, 3, 1}) {
			t.Errorf("chunk sizes %v, want [3 3 1]: three rows whose cost is exactly the budget share a request", counts)
		}
		assertChunksFit(t, "phase-1", plan.Chunks, budget)
	})

	t.Run("the envelope is paid", func(t *testing.T) {
		// Two rows fit the budget on their own bytes, and not beside the
		// envelope.
		budget := importChunkBudget{Bytes: 2*(size+1) + envelope/2, Rows: importHTTPChunkRowsMax, Envelope: envelope}
		var rows []*types.Issue
		for i := range 3 {
			rows = append(rows, plannerRowOfSize(t, fmt.Sprintf("bd-%03d", i), size))
		}
		plan, err := planImportChunks(rows, budget)
		if err != nil {
			t.Fatalf("planImportChunks: %v", err)
		}
		if len(plan.Chunks) != 3 {
			t.Errorf("planned %d chunks, want one row per request (3): two rows and the envelope overrun the budget", len(plan.Chunks))
		}
		assertChunksFit(t, "phase-1", plan.Chunks, budget)
	})

	t.Run("a row of exactly the row limit is sent whole", func(t *testing.T) {
		budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
		whole := plannerRowOfSize(t, "bd-whole", budget.rowLimit())
		plan, err := planImportChunks([]*types.Issue{whole}, budget)
		if err != nil {
			t.Fatalf("planImportChunks: %v", err)
		}
		if len(plan.Chunks) != 1 || len(plan.Continuations) != 0 {
			t.Errorf("a row of exactly the row limit planned %d chunks and %d fragments, want 1 and 0", len(plan.Chunks), len(plan.Continuations))
		}
		assertChunksFit(t, "phase-1", plan.Chunks, budget)

		over := plannerRowOfSize(t, "bd-overs", budget.rowLimit()+1)
		var tooLarge *importRowTooLargeError
		if _, err := planImportChunks([]*types.Issue{over}, budget); !errors.As(err, &tooLarge) {
			t.Errorf("a row one byte over the row limit, all of it scalars: %v, want an importRowTooLargeError", err)
		}
	})
}

// TestPlanImportChunksCutsAtTheRowCap: rows small enough that bytes never bind
// are cut at the per-request row cap.
func TestPlanImportChunksCutsAtTheRowCap(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMax, importHTTPChunkRowsMax)
	issues := make([]*types.Issue, 2*importHTTPChunkRowsMax+1)
	for i := range issues {
		issues[i] = plannerRow(fmt.Sprintf("bd-%04d", i), 0)
	}
	plan, err := planImportChunks(issues, budget)
	if err != nil {
		t.Fatalf("planImportChunks: %v", err)
	}
	var sizes []int
	for _, chunk := range plan.Chunks {
		sizes = append(sizes, len(chunk))
	}
	if !slices.Equal(sizes, []int{100, 100, 1}) {
		t.Errorf("chunk sizes %v, want [100 100 1]", sizes)
	}
}

// importChunkRowCounts is the number of rows each request of a pass carries.
func importChunkRowCounts(chunks [][]*types.Issue) []int {
	counts := make([]int, 0, len(chunks))
	for _, chunk := range chunks {
		counts = append(counts, len(chunk))
	}
	return counts
}

// TestImportHTTPChunkRowsMaxIsTheHostedGatewayCap pins founder decision D3:
// the hosted /v0 gateway refuses an issues:import body over 100 rows
// (beads-team-server#321), so no request an HTTPS import sends may carry
// more — not phase 1, and not the continuation or deferred-edge passes,
// which a pass ignoring the cap would have refused only after phase 1 had
// landed. Every pass runs under the budget the import itself builds.
func TestImportHTTPChunkRowsMaxIsTheHostedGatewayCap(t *testing.T) {
	const gatewayCap = 100
	if importHTTPChunkRowsMax != gatewayCap {
		t.Fatalf("importHTTPChunkRowsMax = %d, want %d (the hosted gateway's per-request row cap)", importHTTPChunkRowsMax, gatewayCap)
	}
	t.Setenv(importHTTPChunkBytesEnv, "") // the shipped byte budget, whatever the environment says
	budget := newImportChunkBudget(testImportActor, testImportSource)
	if budget.Rows != gatewayCap {
		t.Fatalf("newImportChunkBudget rows = %d, want %d", budget.Rows, gatewayCap)
	}

	// The acceptance drill's shape: 1000 small rows, so the row cap — not the
	// byte budget — is what cuts. Each row relates to the row 150 positions
	// on, an edge into a later chunk for the first 850 rows, so the deferred
	// pass carries 850 edges-only rows: more than one request's worth.
	const n, ahead = 1000, 150
	issues := make([]*types.Issue, n)
	for i := range issues {
		issues[i] = plannerRow(fmt.Sprintf("bd-%04d", i), 0)
	}
	for i, issue := range issues {
		issue.Dependencies = []*types.Dependency{{IssueID: issue.ID, DependsOnID: issues[(i+ahead)%n].ID, Type: types.DepRelated}}
	}
	plan, err := planImportChunks(issues, budget)
	if err != nil {
		t.Fatalf("planImportChunks: %v", err)
	}
	if got, want := importChunkRowCounts(plan.Chunks), slices.Repeat([]int{gatewayCap}, n/gatewayCap); !slices.Equal(got, want) {
		t.Errorf("phase 1 cut %d small rows into %v, want %v", n, got, want)
	}
	assertChunksFit(t, "phase-1", plan.Chunks, budget)

	edges, err := packImportDeferred(plan.Deferred, nil, budget)
	if err != nil {
		t.Fatalf("packImportDeferred: %v", err)
	}
	if got, want := importChunkRowCounts(edges), append(slices.Repeat([]int{gatewayCap}, 8), 50); !slices.Equal(got, want) {
		t.Errorf("the deferred pass cut %d edges-only rows into %v, want %v", n-ahead, got, want)
	}
	assertChunksFit(t, "deferred", edges, budget)

	// Continuation fragments are packed by the same cut: 250 of them take
	// three requests.
	fragments := make([]*types.Issue, 250)
	for i := range fragments {
		fragments[i] = plannerRow(fmt.Sprintf("bd-frag-%03d", i), 0)
		fragments[i].Labels = []string{fmt.Sprintf("label-%d", i)}
	}
	continuations, err := packImportContinuations(fragments, nil, budget)
	if err != nil {
		t.Fatalf("packImportContinuations: %v", err)
	}
	if got, want := importChunkRowCounts(continuations), []int{gatewayCap, gatewayCap, 50}; !slices.Equal(got, want) {
		t.Errorf("the continuation pass cut %d fragments into %v, want %v", len(fragments), got, want)
	}
	assertChunksFit(t, "continuation", continuations, budget)
}

// TestPackImportDeferredSkipsStaleRows: a row phase 1 stale-rejected keeps its
// deferred edges out of the final pass (bd-578h9.8).
func TestPackImportDeferredSkipsStaleRows(t *testing.T) {
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
	kept, stale := plannerRow("bd-kept", 10), plannerRow("bd-stale", 10)
	deferred := []deferredImportEdges{
		{issue: kept, deps: []*types.Dependency{{IssueID: "bd-kept", DependsOnID: "bd-x", Type: types.DepRelated}}},
		{issue: stale, deps: []*types.Dependency{{IssueID: "bd-stale", DependsOnID: "bd-x", Type: types.DepRelated}}},
	}
	chunks, err := packImportDeferred(deferred, map[string]struct{}{"bd-stale": {}}, budget)
	if err != nil {
		t.Fatalf("packImportDeferred: %v", err)
	}
	if len(chunks) != 1 || len(chunks[0]) != 1 || chunks[0][0].ID != "bd-kept" {
		t.Errorf("deferred pass %v, want only bd-kept", chunks)
	}
}
