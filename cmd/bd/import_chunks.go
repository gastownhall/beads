// Contributed by gascity from bd-enterprise (cmd/bd/import_chunks.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// The import chunk planner (bd-wire.md D3, E9-S6a / bts-xpw.3.9.7).
//
// It is PURE: no store, no transport. Two callers
// share it. The classic chunked import (importIssuesChunked) cuts its rows at a
// fixed row count and hands that cut to partitionImportDepsBy; the HTTPS import
// cuts them by the byte size of the request each chunk becomes,
// because a hosted server bounds a request's BODY — 1 MiB at the edge — and,
// at its /v0 gateway, its row count too (importHTTPChunkRowsMax): a chunk ends
// at whichever bound it reaches first.
//
// What both rely on is the same placement rule. Rows are ordered by
// orderImportIssuesForChunking (Kahn order over readiness edges, cycle members
// force-emitted), the cut is MONOTONE in that order, and so every readiness
// edge of a non-cycle row points at a row in the same or an earlier chunk and
// rides inline with its row. Only edges into a LATER chunk — non-readiness
// edges, and the readiness edges of force-emitted cycle members — are deferred
// to a final conflict_skip pass.
//
// A ROW TOO LARGE FOR ONE REQUEST is split rather than refused, when it can be:
// a base row carrying the row's scalars and as much of its aux as fits, plus
// continuation fragments — the same scalars and the rest of its labels,
// comments and dependencies — sent with conflict_skip after phase 1, so they
// never rewrite the row and their aux merges idempotently. The base keeps the
// row's readiness edges first, so splitting a row moves them out of its chunk
// only when they alone exceed the budget. A row whose SCALARS alone exceed the
// budget cannot be split and is refused before anything is written.

const (
	// importHTTPChunkBytesDefault is the request-body budget per chunk:
	// comfortably under the hosted edge's 1 MiB limit after headers and any
	// proxy framing.
	importHTTPChunkBytesDefault = 768 << 10
	// importHTTPChunkBytesMin and Max clamp the hidden override: below 64 KiB
	// an ordinary row with a long description would refuse as oversized, and
	// no request is ever over 1 MiB, the hosted edge's body bound: chunks are
	// always at most 100 rows and 1 MiB, on every server, so the client never
	// needs to know which server it is talking to. (bd-enterprise clamped at
	// the operation's own 16 MiB; OSS beads caps at the hosted bound.)
	importHTTPChunkBytesMin = 64 << 10
	importHTTPChunkBytesMax = 1 << 20
	// importHTTPChunkRowsMax is the row cap per request. The operation itself
	// admits httpclient.MaxImportRows (1000), but the hosted /v0 gateway
	// refuses any issues:import body over 100 rows (400 invalid_argument,
	// param=issues; beads-team-server#321, founder decision D3): above 100 the
	// serve switches to its large-apply budget, which outlives the gateway's
	// passthrough timeout. Exactly 100 is admitted. The cap is unconditional —
	// a self-hosted serve admits 100-row chunks too, at the cost of more
	// requests — and every pass cuts by it (phase 1, the continuation
	// fragments, the deferred edges, and a dry run's requests), so no request
	// of a hosted import is refused for its row count.
	importHTTPChunkRowsMax = 100
	// importHTTPChunkBytesEnv is the hidden override of the byte budget, for a
	// deployment whose edge admits less than the hosted one (it never raises
	// the budget past importHTTPChunkBytesMax).
	importHTTPChunkBytesEnv = "BEADS_HTTP_IMPORT_CHUNK_BYTES"
)

// importHTTPChunkBytes is the byte budget in force: the default, or the hidden
// override clamped into [importHTTPChunkBytesMin, importHTTPChunkBytesMax]. An
// override that is not a positive integer is ignored.
func importHTTPChunkBytes() int {
	raw := strings.TrimSpace(os.Getenv(importHTTPChunkBytesEnv))
	if raw == "" {
		return importHTTPChunkBytesDefault
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return importHTTPChunkBytesDefault
	}
	return min(max(n, importHTTPChunkBytesMin), importHTTPChunkBytesMax)
}

// importRowWire is one row of POST /v0/beads/issues:import exactly as the
// client role encodes it (apigen.ImportRow): the issue as types.Issue
// marshals, and its plane marker, which the struct does not encode
// (WispPlaneOverride is `json:"-"`). It is restated here rather than imported
// because this file is untagged and the role is not; the enterprise test
// holds the two encodings byte-identical.
type importRowWire struct {
	Issue     *types.Issue `json:"issue"`
	WispPlane *bool        `json:"wisp_plane,omitempty"`
}

// importRequestWire is the request body, member for member
// (apigen.ImportIssuesRequest), so the envelope a chunk pays is measured
// rather than guessed.
type importRequestWire struct {
	Actor        string          `json:"actor"`
	AllowStale   *bool           `json:"allow_stale,omitempty"`
	ConflictSkip *bool           `json:"conflict_skip,omitempty"`
	DryRun       *bool           `json:"dry_run,omitempty"`
	Issues       []importRowWire `json:"issues"`
	Source       *string         `json:"source,omitempty"`
}

// importRowWireBytes is the encoded size of one row, every dependency, label
// and comment included.
func importRowWireBytes(issue *types.Issue) (int, error) {
	// The row the http importer sends never carries arrival_seq
	// (httpclient.importRowFor clears it), so it is not sized either.
	sized := *issue
	sized.ArrivalSeq = 0
	raw, err := json.Marshal(importRowWire{Issue: &sized, WispPlane: issue.WispPlaneOverride})
	if err != nil {
		return 0, fmt.Errorf("encode import row %s: %w", issue.ID, err)
	}
	return len(raw), nil
}

// importRequestEnvelopeBytes is the encoded size of a request carrying no
// rows, with every optional member present: the most any chunk's envelope can
// cost for this actor and source.
func importRequestEnvelopeBytes(actor, source string) int {
	on := true
	raw, err := json.Marshal(importRequestWire{
		Actor: actor, AllowStale: &on, ConflictSkip: &on, DryRun: &on,
		Issues: []importRowWire{}, Source: &source,
	})
	if err != nil {
		// Two strings and three booleans cannot fail to encode.
		panic(fmt.Sprintf("encode import envelope: %v", err))
	}
	return len(raw)
}

// importChunkBudget bounds one request.
type importChunkBudget struct {
	// Bytes bounds the whole request body.
	Bytes int
	// Rows bounds the rows one request carries.
	Rows int
	// Envelope is what a request costs before its first row
	// (importRequestEnvelopeBytes).
	Envelope int
}

// newImportChunkBudget is the budget an HTTPS import of this actor and source
// runs under.
func newImportChunkBudget(actor, source string) importChunkBudget {
	return importChunkBudget{
		Bytes:    importHTTPChunkBytes(),
		Rows:     importHTTPChunkRowsMax,
		Envelope: importRequestEnvelopeBytes(actor, source),
	}
}

// rowLimit is the largest row a request can carry on its own. A row's cost in
// a request is its size plus one separator, which over-counts by one byte for
// the first row and keeps every sum an upper bound.
func (b importChunkBudget) rowLimit() int { return b.Bytes - b.Envelope - 1 }

// importRowTooLargeError refuses a row that cannot be split to fit: its
// scalars alone — or one comment, label or dependency of it on its own beside
// them — encode past the request budget.
type importRowTooLargeError struct {
	ID    string
	What  string
	Bytes int
	Limit int
}

func (e *importRowTooLargeError) Error() string {
	// Raising the budget is advice only when the row would fit under the
	// ceiling the override can reach; past it, no request can carry it.
	if headroom := importHTTPChunkBytesMax - importHTTPChunkBytes(); headroom > 0 && e.Bytes <= e.Limit+headroom {
		return fmt.Sprintf("import row %s cannot be sent: %s encodes to %d bytes, over the %d-byte request budget (nothing was written; shorten it, or raise %s up to %d bytes if the server admits larger requests)",
			e.ID, e.What, e.Bytes, e.Limit, importHTTPChunkBytesEnv, importHTTPChunkBytesMax)
	}
	return fmt.Sprintf("import row %s cannot be sent: %s encodes to %d bytes, over the %d-byte request budget, and no import request is ever larger than %d bytes (nothing was written; shorten it)",
		e.ID, e.What, e.Bytes, e.Limit, importHTTPChunkBytesMax)
}

// importChunkPlan is a whole HTTPS import, cut into requests.
type importChunkPlan struct {
	// Rows are the phase-1 rows in send order: COPIES of the caller's rows
	// (the caller's are never touched), each narrowed to the dependencies
	// that ride inline and, for an oversized row, to its base fragment.
	Rows []*types.Issue
	// Chunks cuts Rows into requests, in order; each is a subslice of Rows.
	Chunks [][]*types.Issue
	// Continuations are the further fragments of oversized rows, in send
	// order: same id and scalars, the rest of the row's labels, comments and
	// dependencies. They are sent after phase 1 with conflict_skip, each
	// fragment no larger than one request can carry; packImportContinuations
	// cuts them, skipping the fragments of a row phase 1 stale-rejected.
	Continuations []*types.Issue
	// Deferred are the edges into later chunks, wired by the final
	// conflict_skip pass (packImportDeferred) once every row exists.
	Deferred []deferredImportEdges
}

// planImportChunks orders the rows, splits any too large for one request, and
// cuts the result into requests under the budget.
//
// Every row the client's Importer role would refuse before its dial is refused
// HERE, before anything is planned and so before chunk 1 is sent: a chunked
// import commits chunk by chunk, so a refusal discovered at chunk N would leave
// chunks 1..N-1 landed. That is a nil row, a row with no explicit id — a
// fragment or a retried chunk of an id-less row would mint a second one
// (bd-wire.md D3) — and a row carrying a nil dependency or comment (a decoded
// `"dependencies": [null]`).
func planImportChunks(issues []*types.Issue, budget importChunkBudget) (importChunkPlan, error) {
	limit := budget.rowLimit()
	if limit <= 0 || budget.Rows <= 0 {
		return importChunkPlan{}, fmt.Errorf("import chunk budget of %d bytes and %d rows leaves no room for a row", budget.Bytes, budget.Rows)
	}
	for i, issue := range issues {
		if err := importRowPlanRefusal(i, issue); err != nil {
			return importChunkPlan{}, err
		}
	}

	ordered := orderImportIssuesForChunking(issues)
	plan := importChunkPlan{Rows: make([]*types.Issue, 0, len(ordered))}
	sizes := make([]int, 0, len(ordered))
	for _, issue := range ordered {
		base, size, rest, err := fragmentImportRow(issue, limit)
		if err != nil {
			return importChunkPlan{}, err
		}
		plan.Rows = append(plan.Rows, base)
		sizes = append(sizes, size)
		plan.Continuations = append(plan.Continuations, rest...)
	}

	chunkOf := cutImportChunks(sizes, budget)
	// The cut is measured on the rows WITH every dependency, so narrowing
	// them to the inline subset can only shrink a chunk.
	plan.Deferred = partitionImportDepsBy(plan.Rows, func(pos int) int { return chunkOf[pos] })
	plan.Chunks = chunksByIndex(plan.Rows, chunkOf)
	return plan, nil
}

// importRowPlanRefusal is the refusal, if any, of the row at file position i
// (planImportChunks' pre-flight; the http client Importer role makes the same
// four before its dial).
func importRowPlanRefusal(i int, issue *types.Issue) error {
	if issue == nil {
		return fmt.Errorf("import row %d is empty", i)
	}
	if issue.ID == "" {
		return fmt.Errorf("import row %d (%q) has no id: an import over HTTPS needs every row's explicit id, or a retried chunk would create it twice", i, issue.Title)
	}
	for j, dep := range issue.Dependencies {
		if dep == nil {
			return fmt.Errorf("import row %d (%s) carries a null dependency at index %d", i, issue.ID, j)
		}
	}
	for j, comment := range issue.Comments {
		if comment == nil {
			return fmt.Errorf("import row %d (%s) carries a null comment at index %d", i, issue.ID, j)
		}
	}
	return nil
}

// cutImportChunks assigns each row (by position) its chunk: a new chunk starts
// when the next row would carry the body past the byte budget or the request
// past its row cap. Monotone by construction.
func cutImportChunks(sizes []int, budget importChunkBudget) []int {
	chunkOf := make([]int, len(sizes))
	chunk, rows, bytes := 0, 0, budget.Envelope
	for pos, size := range sizes {
		cost := size + 1
		if rows > 0 && (rows == budget.Rows || bytes+cost > budget.Bytes) {
			chunk, rows, bytes = chunk+1, 0, budget.Envelope
		}
		chunkOf[pos] = chunk
		rows++
		bytes += cost
	}
	return chunkOf
}

// chunksByIndex groups rows by their (monotone) chunk index.
func chunksByIndex(rows []*types.Issue, chunkOf []int) [][]*types.Issue {
	var chunks [][]*types.Issue
	start := 0
	for pos := 1; pos <= len(rows); pos++ {
		if pos == len(rows) || chunkOf[pos] != chunkOf[start] {
			chunks = append(chunks, rows[start:pos])
			start = pos
		}
	}
	return chunks
}

// fixedImportChunkOf is the classic import's cut: size rows per chunk.
func fixedImportChunkOf(size int) func(pos int) int {
	return func(pos int) int { return pos / size }
}

// partitionImportDepsBy splits each ordered row's dependencies into edges
// wired inline with the row (target outside the batch, or first written in the
// same or an earlier chunk) and edges deferred to the dependency pass, where
// chunkOf maps an ordered position to its chunk and must be monotone
// non-decreasing. It narrows each row's dependency slice to the inline subset
// IN PLACE and returns the deferred edges.
//
// orderImportIssuesForChunking guarantees every readiness edge owned by a
// non-cycle row points at the same or an earlier position, so under ANY
// monotone cut only non-readiness edges (related, discovered-from) into a
// later chunk and the readiness edges of force-emitted cycle members are ever
// deferred here.
func partitionImportDepsBy(ordered []*types.Issue, chunkOf func(pos int) int) []deferredImportEdges {
	firstChunkOf := make(map[string]int, len(ordered))
	for pos, issue := range ordered {
		if issue.ID == "" {
			continue // ID assigned by the engine at insert; nothing can reference it yet
		}
		if _, ok := firstChunkOf[issue.ID]; !ok {
			firstChunkOf[issue.ID] = chunkOf(pos)
		}
	}
	var deferred []deferredImportEdges
	for pos, issue := range ordered {
		if len(issue.Dependencies) == 0 {
			continue
		}
		inline, later := splitDepsByChunk(issue.Dependencies, chunkOf(pos), firstChunkOf)
		if len(later) == 0 {
			continue
		}
		issue.Dependencies = inline
		deferred = append(deferred, deferredImportEdges{issue: issue, deps: later})
	}
	return deferred
}

// importAuxItem is one label, comment or dependency of a row being split, with
// its encoded cost.
type importAuxItem struct {
	member string // the issue's JSON member it rides in
	label  string
	dep    *types.Dependency
	note   *types.Comment
	cost   int // encoded size plus one separator
}

// fragmentImportRow splits a row too large for one request into a base row and
// continuation fragments, each no larger than limit, and reports the base's
// encoded size (so a row is encoded once on the common path, where it fits).
// A row that fits comes back as a copy with no continuations. The base takes
// the row's readiness dependencies first, then its labels, its other
// dependencies and its comments, so the edges a reader's readiness depends on
// stay with the row whenever they can.
func fragmentImportRow(issue *types.Issue, limit int) (*types.Issue, int, []*types.Issue, error) {
	full, err := importRowWireBytes(issue)
	if err != nil {
		return nil, 0, nil, err
	}
	if full <= limit {
		cp := *issue
		cp.Dependencies = append([]*types.Dependency(nil), issue.Dependencies...)
		return &cp, full, nil, nil
	}

	scalar := *issue
	scalar.Labels, scalar.Comments, scalar.Dependencies = nil, nil, nil
	scalarBytes, err := importRowWireBytes(&scalar)
	if err != nil {
		return nil, 0, nil, err
	}
	if scalarBytes > limit {
		return nil, 0, nil, &importRowTooLargeError{ID: issue.ID, What: "its fields without labels, comments or dependencies", Bytes: scalarBytes, Limit: limit}
	}

	items, err := importAuxItems(issue)
	if err != nil {
		return nil, 0, nil, err
	}
	var fragments []*types.Issue
	cur, used, open := scalar, scalarBytes, map[string]bool{}
	flush := func() {
		frag := cur
		fragments = append(fragments, &frag)
		cur, used, open = scalar, scalarBytes, map[string]bool{}
	}
	for _, item := range items {
		// A member's first item also pays for `,"member":[]`.
		need := item.cost
		if !open[item.member] {
			need += len(item.member) + 6
		}
		if scalarBytes+len(item.member)+6+item.cost > limit {
			return nil, 0, nil, &importRowTooLargeError{ID: issue.ID, What: "one of its " + item.member + " beside its other fields", Bytes: scalarBytes + len(item.member) + 6 + item.cost, Limit: limit}
		}
		if used+need > limit {
			flush()
			need = item.cost + len(item.member) + 6
		}
		open[item.member] = true
		used += need
		switch item.member {
		case "labels":
			cur.Labels = append(cur.Labels, item.label)
		case "dependencies":
			cur.Dependencies = append(cur.Dependencies, item.dep)
		case "comments":
			cur.Comments = append(cur.Comments, item.note)
		}
	}
	flush()
	// The arithmetic above is an upper bound by construction; the encoder has
	// the last word, so a fragment it measures larger is a planner bug, not a
	// request to send.
	baseBytes := 0
	for i, frag := range fragments {
		size, err := importRowWireBytes(frag)
		if err != nil {
			return nil, 0, nil, err
		}
		if size > limit {
			return nil, 0, nil, fmt.Errorf("import planner: fragment of row %s encodes to %d bytes, over the %d-byte row limit", issue.ID, size, limit)
		}
		if i == 0 {
			baseBytes = size
		}
	}
	return fragments[0], baseBytes, fragments[1:], nil
}

// importAuxItems lists a row's labels, comments and dependencies in the order
// fragmentImportRow fills a base row: readiness dependencies, labels, other
// dependencies, comments.
func importAuxItems(issue *types.Issue) ([]importAuxItem, error) {
	cost := func(v any) (int, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return 0, fmt.Errorf("encode import row %s: %w", issue.ID, err)
		}
		return len(raw) + 1, nil
	}
	var readiness, labels, otherDeps, comments []importAuxItem
	for _, dep := range issue.Dependencies {
		c, err := cost(dep)
		if err != nil {
			return nil, err
		}
		item := importAuxItem{member: "dependencies", dep: dep, cost: c}
		if dep != nil && dep.Type.AffectsReadyWork() {
			readiness = append(readiness, item)
		} else {
			otherDeps = append(otherDeps, item)
		}
	}
	for _, label := range issue.Labels {
		c, err := cost(label)
		if err != nil {
			return nil, err
		}
		labels = append(labels, importAuxItem{member: "labels", label: label, cost: c})
	}
	for _, comment := range issue.Comments {
		c, err := cost(comment)
		if err != nil {
			return nil, err
		}
		comments = append(comments, importAuxItem{member: "comments", note: comment, cost: c})
	}
	out := append(readiness, labels...)
	out = append(out, otherDeps...)
	return append(out, comments...), nil
}

// packImportContinuations builds the continuation pass: the further fragments
// of oversized rows (importChunkPlan.Continuations), sent with conflict_skip
// after phase 1, cut into requests — skipping every fragment of a row phase 1
// stale-rejected. Its base row was kept out of the store, and a stale
// snapshot keeps its labels, comments AND dependencies out with it
// (bd-578h9.8), which conflict_skip alone would not do: it merges a fragment's
// aux into the stored row whatever that row's age.
func packImportContinuations(fragments []*types.Issue, stale map[string]struct{}, budget importChunkBudget) ([][]*types.Issue, error) {
	rows := make([]*types.Issue, 0, len(fragments))
	for _, frag := range fragments {
		if _, skip := stale[frag.ID]; skip {
			continue
		}
		rows = append(rows, frag)
	}
	return packImportRows(rows, budget)
}

// packImportRows cuts rows that each fit one request into requests, in order.
func packImportRows(rows []*types.Issue, budget importChunkBudget) ([][]*types.Issue, error) {
	sizes := make([]int, len(rows))
	for i, row := range rows {
		size, err := importRowWireBytes(row)
		if err != nil {
			return nil, err
		}
		if size > budget.rowLimit() {
			return nil, &importRowTooLargeError{ID: row.ID, What: "the row", Bytes: size, Limit: budget.rowLimit()}
		}
		sizes[i] = size
	}
	return chunksByIndex(rows, cutImportChunks(sizes, budget)), nil
}

// packImportDeferred builds the final pass: one edges-only copy of each row
// that deferred edges — no labels, no comments, never rewriting the stored row
// (the pass is sent with conflict_skip) — skipping rows phase 1 stale-rejected
// (a stale snapshot's edges stay out, bd-578h9.8), fragmenting any copy too
// large for one request, and cutting the result into requests.
func packImportDeferred(deferred []deferredImportEdges, stale map[string]struct{}, budget importChunkBudget) ([][]*types.Issue, error) {
	var rows []*types.Issue
	for _, d := range deferred {
		if _, skip := stale[d.issue.ID]; skip {
			continue
		}
		cp := *d.issue
		cp.Dependencies = d.deps
		cp.Labels, cp.Comments = nil, nil
		base, _, rest, err := fragmentImportRow(&cp, budget.rowLimit())
		if err != nil {
			return nil, err
		}
		rows = append(rows, base)
		rows = append(rows, rest...)
	}
	return packImportRows(rows, budget)
}
