// Contributed by gascity from bd-enterprise (cmd/bd/import_http.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// `bd import` over HTTP (bd-wire.md D3-D5, §3.4; E9-S6b, bts-xpw.3.9.8).
//
// THE SAME COMMAND, CHUNKED BY BYTES. The classic import writes in bounded
// transactions of a few hundred rows; a hosted workspace bounds a request's
// BODY (1 MiB at the edge), so this route cuts the file with the byte-budget
// planner (import_chunks.go) and sends each chunk as one POST
// /v0/beads/issues:import — one transaction on the server. Classification,
// the stale pre-filter, the result assembly and the rendering are the classic
// path's own functions (filterStaleImportIssues, classifyDryRunImport,
// assembleImportResult, renderImportOutcome), so the report a user reads is the
// one a local import prints.
//
// THE PIPELINE, in order, and nothing is written before step 6:
//
//  1. Every row is checked with the server's own database-free row checks
//     (issueops.ImportRowRefusal), the planner's (an explicit id on every row,
//     no null records), the Importer role's content validation short of the
//     workspace's own vocabulary (importRowContentRefusal), and the retry rule
//     for comments (every comment carries its created_at); every memory needs
//     content. A chunked import commits chunk by chunk, so a row the server
//     would refuse in chunk N must be found before chunks 1..N-1 land. Only
//     what the workspace alone can answer — a custom status or type, a
//     configured metadata schema — is left to the server (and to --dry-run).
//  2. --dedup: the open titles come from a Reader.List walk over every plane
//     and status (the walk `bd label list-all` takes), into the classic
//     filterDuplicatesByTitle.
//  3. --dry-run: the classic classification over an http lookup
//     (GetIssuesByIDs, served by listIssues `id`), plus a server dry_run of
//     every planned chunk, so the hosted workspace's own vocabulary validates
//     the rows; nothing is written.
//  4. The stale pre-filter, then the plan — so a row too large to send refuses
//     here, before anything lands.
//  5. When the file carries memories and issue rows, the admission probe
//     (admitImportHTTP): the first planned row, sent with dry_run, so a
//     caller the import op refuses (403 without beads:issues.import, or a
//     gateway that does not route the op) is refused before any memory is
//     written (bts-xpw.3.9.23).
//  6. Memories, through the memories.remember role (D5: the import op carries
//     issue rows only), then phase-1 chunks, then the continuation fragments
//     of oversized rows, then the deferred-edge pass — the last two with
//     conflict_skip, skipping every row phase 1 stale-rejected.
//
// THE ISSUE PREFIX IS NEVER SEEDED OR SYNCED (D5): the hosted workspace owns
// its issue_prefix, so config.yaml's is not consulted at all here.
//
// RETRIES ARE SAFE BECAUSE CHUNKS CONVERGE. A chunk is an upsert: resending
// one that already landed rewrites the same rows to the same values, and its
// labels, edges and comments deduplicate. Comments deduplicate on (author,
// created_at, text), and a comment with no created_at is stamped when it is
// written, so a resend would add it again (or, carrying an explicit id, fail
// on it on every attempt); step 1 refuses one for the reason D3 refuses an
// id-less row. So a chunk is retried, bounded, after a 429, 502, 503, 504 or a
// transport failure (Retry-After honored), under Idempotency-Key
// <invocation>:<phase>:<chunk> so the hosted gateway can replay the first
// answer and keep the report exact. When the gateway SEALED the key (409
// idempotency_key_expired: the first attempt may have landed with no storable
// answer) the chunk is re-sent under a fresh key (<key>:r<n>); only that
// chunk's created/updated split may then be inexact. A failure that outlasts
// the retries reports how much is committed and says to re-run, exactly as the
// classic chunked import does.
//
// A CHUNK THAT TIMES OUT IS SPLIT, NEVER RE-SENT WHOLE (bts-xpw.3.9.21). Every
// bound on the path is per request, and the client's own is the tightest: the
// wire client's 60 s (wire.DefaultTimeout). bd serve's request deadline is a
// minute too, timed from when the serve took the request, so the client's
// fires first. (bd serve grants a request over 100 rows a detached
// five-minute budget, and the wire client a matching longer timeout, but every
// request here is cut to importHTTPChunkRowsMax = 100 rows, so none gets it.)
// The hosted gateway bounds its upstream call at 75 s (beads-team-server
// bdproxy.PassthroughTimeout) and answers 502 outcome_unknown when that fires.
// A request the client gave up on is abandoned, never answered: sent straight
// to bd serve, the disconnect rolls it back; behind the hosted gateway, which
// keeps dispatching once the client is gone, it may still commit unobserved.
// Either way re-sending the same rows meets the same wall on every attempt. A
// multi-row request that times out — a client timeout, a 504, or a 502
// outcome_unknown — is therefore re-cut into halves under fresh keys (<key>.1,
// <key>.2, ...), recursively, and the smaller budget sticks for the rest of
// the run, so later chunks are cut to it up front instead of each timing out
// once. The shrink is deliberate and has no floor: a request that timed out
// at N rows says the path cannot take N, and a server that slow is assumed to
// stay that slow, so a run that had to split down to one row keeps sending
// one row per request (it converges, slowly) rather than re-probing larger
// requests that would each time out again first. A later run starts again
// at the full budget. The pieces are upserts, so they converge with an abandoned request
// that still lands. Splitting a phase-1 chunk defers the edges from a row in
// an earlier piece to a row first written in a later one to the deferred-edge
// pass, exactly as the planner defers edges into a later chunk. A ONE-row
// request that times out cannot shrink and keeps the bounded retry, as does a
// request that timed out CONNECTING (importRequestTimedOut): it was never
// sent, so its size is not why it failed.
//
// THE UNCHANGED-ROW FAST PATH IS NOT SERVED (D4). The http lookup offers
// GetIssuesByIDs only, so a row tying the stored one is rewritten rather than
// proved unchanged — the documented safe behavior, and the classic path's own
// before wy-sbgucn. A re-run therefore reports such rows as imported where a
// local re-run reports them unchanged; the stored graph is the same.

// runImportRecordsHTTP is the http workspace's import pipeline over the parsed
// records.
func runImportRecordsHTTP(ctx context.Context, issues []*types.Issue, memories []memoryRecord, source string) error {
	if err := refuseImportRowsHTTP(issues, memories, time.Now()); err != nil {
		return err
	}

	actor := getActorWithGit()
	sourceName := importHTTPSourceName(source)
	budget := newImportChunkBudget(actor, sourceName)

	dedupHits := 0
	if importDedup && len(issues) > 0 {
		existing, err := importHTTPListAll(ctx)
		if err != nil {
			return fmt.Errorf("--dedup: read the workspace's titles: %w", err)
		}
		issues, dedupHits = filterDuplicatesByTitle(ctx, importTitlesSnapshot(existing), issues)
	}

	// The result is filled exactly as runImportRecordsClassic fills it, so a
	// local import and an http one of the same file print the same report.
	result := importResultJSON{
		Source:    source,
		DedupHits: dedupHits,
		DryRun:    importDryRun,
	}
	lookup := httpImportLookup{reader: store}

	importer, err := httpImportRole()
	if err != nil {
		return err
	}
	sender := newImportHTTPSender(importer, actor, sourceName)

	if importDryRun {
		result.Memories = len(memories)
		result.Skipped = dedupHits
		// The server's dry run goes first: the rows it reports retired are the
		// classification's tombstone read (httpDryRunLookup), which the wire
		// offers no other way.
		retired, err := dryRunImportChunksHTTP(ctx, sender, issues, budget)
		if err != nil {
			return fmt.Errorf("dry-run: %w", err)
		}
		classification, err := classifyDryRunImport(ctx, httpDryRunLookup{httpImportLookup: lookup, retired: retired}, issues, importAllowStale)
		if err != nil {
			return fmt.Errorf("dry-run: %w", err)
		}
		applyImportDryRunClassification(&result, classification)
		return renderImportDryRun(result, len(memories), source, dedupHits)
	}

	// The pre-filter half of the stale guard (bd-pkim8), as on every route:
	// rows already known stale are reported and their aux kept out; a rival
	// update racing between this read and a chunk is caught by the server's
	// in-transaction guard (RejectStaleUpserts) and comes back stale-rejected.
	var staleSkippedIDs []string
	var changePlan importChangePlan
	if !importAllowStale && len(issues) > 0 {
		filtered, skipped, plan, err := filterStaleImportIssues(ctx, lookup, issues)
		if err != nil {
			return err
		}
		issues = filtered
		staleSkippedIDs = skipped
		changePlan = plan
	}

	plan, err := planImportChunks(issues, budget)
	if err != nil {
		return err
	}

	if len(memories) > 0 {
		if err := admitImportHTTP(ctx, sender, plan, budget); err != nil {
			return err
		}
		mem, err := store.Memories()
		if err != nil {
			return err
		}
		for _, m := range memories {
			if err := rememberImportMemoryHTTP(ctx, mem, m); err != nil {
				saved := "no memory was saved"
				if result.Memories > 0 {
					saved = fmt.Sprintf("%d of the file's %d memories were saved before it", result.Memories, len(memories))
				}
				return fmt.Errorf("failed to import memory %q (no issue was written; %s; re-running the import converges): %w", m.Key, saved, importWireErr(err))
			}
			result.Memories++
		}
		sender.memoriesSaved = result.Memories
	}

	if len(issues) > 0 {
		outcome, err := sender.sendPlan(ctx, plan, budget)
		if err != nil {
			return err
		}
		applyImportOutcome(&result, assembleImportResult(issues, staleSkippedIDs, changePlan, outcome.staleRejected, outcome.retired, outcome.skippedDependencies))
	} else {
		result.Skipped += len(staleSkippedIDs)
		result.StaleSkippedIDs = append(result.StaleSkippedIDs, staleSkippedIDs...)
	}

	return renderImportOutcome(result, source, dedupHits)
}

// rememberImportMemoryHTTP writes one memory record through the
// memories.remember role, with the bounded retry a chunk gets: remembering a
// key is an upsert, so re-sending it after a 429, a 502-504 or a transport
// failure converges.
func rememberImportMemoryHTTP(ctx context.Context, mem memoryops.Memories, m memoryRecord) error {
	for attempt := 0; ; attempt++ {
		_, err := mem.Remember(ctx, memoryops.RememberRequest{Key: m.Key, Content: m.Value})
		if err == nil {
			return nil
		}
		next, wait, why := importRetryDecision(ctx, err, attempt)
		if next == importRetryStop || attempt >= importHTTPMaxRetries {
			return err
		}
		fmt.Fprintf(importProgress, "bd import: memory %q: %s; retrying in %s\n", m.Key, why, wait) //nolint:gosec // G705: stderr, not a browser context
		if sleepErr := importHTTPSleep(ctx, wait); sleepErr != nil {
			return err
		}
	}
}

// admitImportHTTP asks the server, before the file's memories are written,
// whether it will take this import at all: the first planned phase-1 row, sent
// with dry_run (applied inside a transaction and rolled back, so nothing is
// written). Memories go through memories.remember, a different operation, and
// are written before chunk 1, so without the probe a caller who may remember
// but not import (beads:issues.import is admin-only), or a gateway that does
// not route issues.import, would be refused at chunk 1 with the memories
// already stored. A dry run needs the same scope and route as the import, so
// the probe meets the same refusal — and the workspace's vocabulary judges
// that one row too. One row keeps the probe a small, fast request; a refusal
// of a later row still surfaces at its own chunk, after the memories, as
// --dry-run would have shown. With no issue rows to send there is no import op
// to admit, and the probe is skipped.
func admitImportHTTP(ctx context.Context, s *importHTTPSender, plan importChunkPlan, budget importChunkBudget) error {
	if len(plan.Chunks) == 0 || len(plan.Chunks[0]) == 0 {
		return nil
	}
	s.adoptBudget(budget)
	if _, _, err := s.sendChunk(ctx, "admit", "1", plan.Chunks[0][:1], false, true); err != nil {
		const written = "nothing was written, memories included"
		if prob, refused := importOperationRefusal(err); refused {
			return &importRefusedError{written: written, problem: prob}
		}
		// "did not admit", not "refused": a probe that outlasted its retries
		// on a transport failure, or a canceled run, was never refused.
		return fmt.Errorf("the server did not admit the import (%s): %w", written, importWireErr(err))
	}
	return nil
}

// refuseImportRowsHTTP runs every check that needs no database over the WHOLE
// file before anything is sent: the planner's (importRowPlanRefusal: no null
// row, an explicit id, no null dependency or comment), the server's own edge
// checks (issueops.ImportRowRefusal), the comment-timestamp rule retries and
// re-runs depend on, the Importer role's content validation short of the
// workspace vocabulary (importRowContentRefusal), and the memory role's one
// content rule. A refusal names the row by its position among the file's issue
// rows and by its id.
func refuseImportRowsHTTP(issues []*types.Issue, memories []memoryRecord, now time.Time) error {
	for i, issue := range issues {
		if err := importRowPlanRefusal(i, issue); err != nil {
			return fmt.Errorf("%w (nothing was written)", err)
		}
		if param, detail := issueops.ImportRowRefusal(fmt.Sprintf("issues[%d].issue", i), issue, now); param != "" {
			return fmt.Errorf("import row %d (%s) refused: %s: %s (nothing was written)", i, issue.ID, param, detail)
		}
		for j, comment := range issue.Comments {
			if comment.CreatedAt.IsZero() {
				return fmt.Errorf("import row %d (%s) refused: comment %d has no created_at; over HTTPS every comment must carry its timestamp, or a retried chunk or a re-run would add it a second time (nothing was written)", i, issue.ID, j)
			}
		}
		if err := importRowContentRefusal(issue); err != nil {
			return fmt.Errorf("import row %d (%s) refused: %w (nothing was written)", i, issue.ID, err)
		}
	}
	// Memories are written before the first chunk, through memories.remember,
	// which stores no blank memory; finding one there would leave the memories
	// before it written and the import stopped.
	for _, m := range memories {
		if strings.TrimSpace(m.Key) == "" {
			return fmt.Errorf("a memory record has a blank key, which an HTTP workspace does not store (nothing was written)")
		}
		if strings.TrimSpace(m.Value) == "" {
			return fmt.Errorf("memory %q has blank content, which an HTTPS workspace does not store (nothing was written)", m.Key)
		}
		// The edge refuses a U+0000 in any write body (bts-xpw.3.9.18), so a
		// memory carrying one would be refused after the memories before it
		// had landed (bts-xpw.3.9.24).
		if strings.ContainsRune(m.Key, 0) || strings.ContainsRune(m.Value, 0) {
			return fmt.Errorf("memory %q carries the NUL character (U+0000), which an HTTPS workspace cannot store (nothing was written)", m.Key)
		}
	}
	return nil
}

// importRowContentRefusal is the server Importer's own content validation —
// types.Issue.ValidateWithCustom, which PrepareIssueForInsert runs on every
// row inside the chunk's transaction — applied to a copy of the row before
// chunk 1, less the questions only the workspace can answer: whether a status
// or type outside the built-in vocabulary is one of its custom ones (and a
// metadata schema it may have configured). Those stay with the server, which
// --dry-run asks. Everything else — priority 0-4, a closed_at only on a closed
// row, a non-negative estimate, metadata that is JSON, the storage class and
// plane flags agreeing — would otherwise refuse in chunk N, after chunks
// 1..N-1 had landed.
func importRowContentRefusal(issue *types.Issue) error {
	row := *issue
	if !row.Status.IsValid() {
		// A custom status is never the built-in `closed`, so `open` keeps the
		// closed_at rule's answer for the row.
		row.Status = types.StatusOpen
	}
	if !row.IssueType.IsBuiltIn() {
		row.IssueType = types.TypeTask
	}
	if row.Status == types.StatusClosed && row.ClosedAt == nil {
		// PrepareIssueForInsert derives a closed row's missing closed_at before
		// it validates; the value does not matter to the check.
		closedAt := row.UpdatedAt
		row.ClosedAt = &closedAt
	}
	return row.ValidateWithCustom(nil, nil)
}

// importHTTPSourceName is the `source` every request of this import carries:
// the file's base name ("stdin" for a pipe), as a local import names it in its
// history, cleaned into a value the operation admits. The server bounds
// `source` like every short text (at most 255 characters, no control
// characters), so an unusual file name would be refused on every request — the
// admission probe, every chunk, every dry-run request — and the import could
// never run. The name is provenance only, so it is cleaned rather than refused.
func importHTTPSourceName(source string) string {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, filepath.Base(source))
	if runes := []rune(name); len(runes) > types.MaxFieldLen {
		name = string(runes[:types.MaxFieldLen])
	}
	return name
}

// httpImportRole is the client's Importer role, reached through the store's
// own capability accessor (uow.ImporterSource) — never a constructor.
func httpImportRole() (issueops.Importer, error) {
	src, ok := storage.UnwrapStore(store).(uow.ImporterSource)
	if !ok {
		return nil, fmt.Errorf("the http workspace's store %T does not offer the import role", storage.UnwrapStore(store))
	}
	return src.Importer()
}

// isHTTPWorkspaceStore reports whether s is an http workspace's store (bd
// connect): the one store `bd import` sends to runImportRecordsHTTP, and the
// one maybeAutoImportJSONL never imports into.
func isHTTPWorkspaceStore(s storage.DoltStorage) bool {
	if s == nil {
		return false
	}
	_, ok := storage.UnwrapStore(s).(*httpclient.Store)
	return ok
}

// httpWorkspaceServer reports whether the workspace at beadsDir is an http
// one, and names its server. The git-hook sync lane (hooks.go
// importJSONLForSync) skips such a workspace, as it skips one with a
// sync.remote: the server is the source of truth, and an upsert-only import of
// the git-tracked export would re-create on the server the rows deleted there.
//
// A workspace whose backend is http but whose sidecar cannot be read still
// reports true: the `bd import` the lane would run is about to fail on it,
// and skipping is the answer either way.
func httpWorkspaceServer(beadsDir string) (string, bool) {
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil || cfg == nil || cfg.GetBackend() != httpclient.Backend {
		return "", false
	}
	server := "an unreadable connection target"
	if target, err := httpclient.LoadTarget(beadsDir); err == nil && target.String() != "" {
		server = target.String()
	}
	return server, true
}

// importHTTPListAll is the --dedup read: every row, on every plane, with
// nothing hidden by default, in one unlimited listing. Brief keeps the id,
// title and status the dedup reads and skips the free-form text columns.
func importHTTPListAll(ctx context.Context) ([]*types.Issue, error) {
	reader, err := store.IssueReader()
	if err != nil {
		return nil, err
	}
	unlimited := 0
	page, err := reader.List(ctx, issueops.ListRequest{
		AllFlag:          true,
		IncludeTemplates: true,
		IncludeGates:     true,
		IncludeInfra:     true,
		IncludeEphemeral: true,
		Brief:            true,
		SkipCounts:       true,
		Limit:            &unlimited,
	})
	if err != nil {
		return nil, err
	}
	out := make([]*types.Issue, 0, len(page.Items))
	for _, row := range page.Items {
		if row != nil && row.Issue != nil {
			out = append(out, row.Issue)
		}
	}
	return out, nil
}

// httpImportLookup is the read seam classification runs over: GetIssuesByIDs,
// served by listIssues `id` (bulk_reads.go), and NOTHING ELSE. The http store
// also satisfies importRelationLookup by method set, but its
// GetDependencyRecordsForIssues is not served, so offering it would fail the
// import inside proveUnchangedImportRows; the unchanged-row fast path is not
// served in v1 (bd-wire.md D4), and narrowing the value to this struct is what
// keeps the classic code from finding it.
type httpImportLookup struct {
	reader interface {
		GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error)
	}
}

// httpDryRunLookup is the dry run's classification lookup: httpImportLookup
// plus the tombstone read the classifier's optional seam asks for
// (importRetiredLookup), so the preview skips a retired row as the run it
// previews does. The wire serves no tombstone read, but the server's own dry
// run of the same rows (dryRunImportChunksHTTP) lists every row its import
// body skipped as retired, which is exactly the answer the seam wants.
type httpDryRunLookup struct {
	httpImportLookup
	retired map[string]struct{}
}

var _ importRetiredLookup = httpDryRunLookup{}

// RetiredIssueIDs reports which of ids the server's dry run listed as
// retired. retired_ids carries no closed_at, so each value is the zero time;
// the classifier reads only the keys.
func (l httpDryRunLookup) RetiredIssueIDs(_ context.Context, ids []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	for _, id := range ids {
		if _, ok := l.retired[id]; ok {
			out[id] = time.Time{}
		}
	}
	return out, nil
}

func (l httpImportLookup) GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	return l.reader.GetIssuesByIDs(ctx, ids)
}

// importTitlesSnapshot is the --dedup seam over rows already read: the Reader
// walk ran (and could fail loudly) before filterDuplicatesByTitle, which
// swallows a search error by design, was handed them. The filter argument is
// the classic seam's signature; the walk already lifted every exclusion, which
// is the bare filter's meaning.
type importTitlesSnapshot []*types.Issue

func (s importTitlesSnapshot) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return s, nil
}

// importHTTPOutcome is what the chunk passes report back for
// assembleImportResult. retired are the rows phase 1 did not write because a
// retaining sweep retired their id (retired_ids); the conflict_skip passes
// skip such a row silently, so only phase 1 lists them.
type importHTTPOutcome struct {
	staleRejected       map[string]struct{}
	retired             map[string]struct{}
	skippedDependencies []string
}

const (
	// importHTTPMaxRetries bounds how many times one chunk is re-sent after a
	// retryable failure (so at most importHTTPMaxRetries+1 attempts).
	importHTTPMaxRetries = 5
	// importHTTPMaxRekeys bounds how many FRESH keys one chunk may take after
	// the gateway sealed its key. Each counts against importHTTPMaxRetries too.
	importHTTPMaxRekeys = 2
	// importHTTPBaseBackoff is the first wait when the server named no
	// Retry-After; it doubles per attempt up to importHTTPMaxBackoff.
	importHTTPBaseBackoff = time.Second
	importHTTPMaxBackoff  = 15 * time.Second

	// The hosted gateway's idempotency refusals (E3 D17), spelled as its
	// problem codes.
	importCodeKeyExpired  = "idempotency_key_expired"
	importCodeKeyInFlight = "idempotency_key_in_flight"
	// importCodeOutcomeUnknown is the gateway's 502 for a mutation it wrote
	// upstream and got no answer to: its 75 s upstream bound fired, or the
	// serve's connection or answer was lost mid-request.
	importCodeOutcomeUnknown = "outcome_unknown"
)

// importHTTPSleep waits between attempts; a test replaces it.
var importHTTPSleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// importHTTPSender sends one invocation's chunks.
type importHTTPSender struct {
	importer   issueops.Importer
	actor      string
	source     string
	invocation string

	// cur is the request budget in force: the plan's, until a request times
	// out, then shrunk (shrinkBudget) for the rest of the run. Zero until
	// adoptBudget.
	cur importChunkBudget
	// splitDeferred are the edges a phase-1 split deferred: from a row in one
	// piece into a row first written in a later piece of the same chunk.
	splitDeferred []deferredImportEdges
	// memoriesSaved is how many of the file's memory records were saved
	// before phase 1 (runImportRecordsHTTP sets it), so a refusal of chunk 1
	// does not claim that nothing was written.
	memoriesSaved int
}

func newImportHTTPSender(importer issueops.Importer, actor, source string) *importHTTPSender {
	return &importHTTPSender{importer: importer, actor: actor, source: source, invocation: newImportInvocationID()}
}

// newImportInvocationID names one `bd import` run: 128 random bits, hex. Keys
// are unique per invocation, so a later re-run of the same file re-applies its
// chunks rather than replaying a stored answer from an earlier run.
func newImportInvocationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on a supported platform; a time-derived id
		// is still unique per invocation, which is all the key needs.
		return fmt.Sprintf("t%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// sendPlan lands a planned import: phase 1, the continuation fragments, the
// deferred edges. Progress goes to importProgress whenever the import takes
// more than one request, as the classic chunked import reports.
func (s *importHTTPSender) sendPlan(ctx context.Context, plan importChunkPlan, budget importChunkBudget) (importHTTPOutcome, error) {
	s.adoptBudget(budget)
	out := importHTTPOutcome{staleRejected: map[string]struct{}{}, retired: map[string]struct{}{}}
	skippedSeen := map[string]struct{}{}
	collect := func(res issueops.ImportBatchResult) {
		for _, dep := range res.SkippedDependencies {
			line := fmt.Sprintf("%s -> %s: %s", dep.IssueID, dep.DependsOnID, dep.Reason)
			if _, dup := skippedSeen[line]; dup {
				continue
			}
			skippedSeen[line] = struct{}{}
			out.skippedDependencies = append(out.skippedDependencies, line)
		}
	}
	noisy := len(plan.Chunks) > 1 || len(plan.Continuations) > 0 || len(plan.Deferred) > 0

	total, committed := len(plan.Rows), 0
	var landedIDs []string
	for i, chunk := range plan.Chunks {
		res, landed, err := s.sendChunk(ctx, "rows", strconv.Itoa(i+1), chunk, false, false)
		if err != nil {
			// A refusal of the import op itself is not resumed by a re-run
			// alone: it says what was written, in the command's own words,
			// and the hint says who can change it (bts-xpw.3.9.57).
			if prob, refused := importOperationRefusal(err); refused {
				return out, &importRefusedError{written: s.refusedWritten(committed + landed), problem: prob}
			}
			landedIDs = append(landedIDs, chunkIDs(chunk[:landed])...)
			return out, fmt.Errorf("import chunk %d/%d failed, %d issues already committed%s (rows are sent in dependency order and committed rows are durable; re-run the import to resume — it converges)%s: %w",
				i+1, len(plan.Chunks), committed+landed, describeLandedImportIDs(landedIDs), s.savedMemoriesNote(), importWireErr(err))
		}
		landedIDs = append(landedIDs, chunkIDs(chunk)...)
		for _, id := range res.StaleRejectedIDs {
			out.staleRejected[id] = struct{}{}
		}
		for _, id := range res.RetiredIDs {
			out.retired[id] = struct{}{}
		}
		collect(res)
		committed += len(chunk)
		if noisy {
			fmt.Fprintf(importProgress, "bd import: %d/%d issues committed\n", committed, total) //nolint:gosec // G705: stderr, not a browser context
		}
	}

	fragments, err := packImportContinuations(plan.Continuations, out.staleRejected, budget)
	if err != nil {
		return out, fmt.Errorf("all %d issue rows are committed, but their continuation fragments cannot be sent (re-run the import to resume — it converges): %w", total, err)
	}
	for i, chunk := range fragments {
		res, _, err := s.sendChunk(ctx, "fragments", strconv.Itoa(i+1), chunk, true, false)
		if err != nil {
			return out, fmt.Errorf("import continuation chunk %d/%d failed (all %d issue rows are committed; re-run the import to resume — it converges): %w",
				i+1, len(fragments), total, importWireErr(err))
		}
		collect(res)
		fmt.Fprintf(importProgress, "bd import: continuation fragments sent for %d/%d chunks\n", i+1, len(fragments)) //nolint:gosec // G705: stderr, not a browser context
	}

	edges, err := packImportDeferred(mergeDeferredImportEdges(plan.Deferred, s.splitDeferred), out.staleRejected, budget)
	if err != nil {
		return out, fmt.Errorf("all %d issue rows are committed, but their deferred dependencies cannot be sent (re-run the import to resume — it converges): %w", total, err)
	}
	wired := 0
	for i, chunk := range edges {
		res, _, err := s.sendChunk(ctx, "edges", strconv.Itoa(i+1), chunk, true, false)
		if err != nil {
			return out, fmt.Errorf("import dependency pass chunk %d/%d failed (all %d issue rows are committed; re-run the import to resume — it converges): %w",
				i+1, len(edges), total, importWireErr(err))
		}
		collect(res)
		wired += len(chunk)
		fmt.Fprintf(importProgress, "bd import: deferred dependencies wired for %d/%d issues\n", wired, countImportRows(edges)) //nolint:gosec // G705: stderr, not a browser context
	}
	return out, nil
}

// dryRunImportChunksHTTP asks the server to validate every planned request
// with dry_run: each is applied inside its transaction and rolled back, so the
// hosted workspace's own vocabulary (statuses, types, priorities) judges the
// rows and nothing is written. The deferred-edge pass is not sent: its rows
// are edges-only copies of rows phase 1 already validated, and every edge is
// persisted tolerantly (an unresolvable one is reported, never refused).
//
// It returns the rows the phase-1 dry run reported retired (a retaining sweep
// retired their id, so the import would skip them), for httpDryRunLookup.
func dryRunImportChunksHTTP(ctx context.Context, s *importHTTPSender, issues []*types.Issue, budget importChunkBudget) (map[string]struct{}, error) {
	retired := map[string]struct{}{}
	if len(issues) == 0 {
		return retired, nil
	}
	plan, err := planImportChunks(issues, budget)
	if err != nil {
		return nil, err
	}
	s.adoptBudget(budget)
	for i, chunk := range plan.Chunks {
		res, _, err := s.sendChunk(ctx, "dryrun-rows", strconv.Itoa(i+1), chunk, false, true)
		if err != nil {
			if prob, refused := importOperationRefusal(err); refused {
				return nil, &importRefusedError{written: "nothing was written", problem: prob}
			}
			return nil, fmt.Errorf("the server refused chunk %d/%d (nothing was written): %w", i+1, len(plan.Chunks), importWireErr(err))
		}
		for _, id := range res.RetiredIDs {
			retired[id] = struct{}{}
		}
	}
	fragments, err := packImportContinuations(plan.Continuations, nil, budget)
	if err != nil {
		return nil, err
	}
	for i, chunk := range fragments {
		if _, _, err := s.sendChunk(ctx, "dryrun-fragments", strconv.Itoa(i+1), chunk, true, true); err != nil {
			return nil, fmt.Errorf("the server refused continuation chunk %d/%d (nothing was written): %w", i+1, len(fragments), importWireErr(err))
		}
	}
	return retired, nil
}

// importOperationRefusal reports whether err is the server refusing the
// import OPERATION rather than a row of it or a transient fault: a 401 (the
// credential), a 403 (no beads:issues.import, which is admin-only on a hosted
// project), a 404 (the project is hidden from this caller, or the gateway does
// not route issues.import), a 405 or a 501 (a server that does not serve it).
// No re-run changes any of them, so the resume advice a chunked import gives
// for a transient failure would be wrong. A refusal that names a row (the
// problem's item_index) is about that row, not the operation.
func importOperationRefusal(err error) (error, bool) {
	// A server that does not advertise issues.import is refused before the
	// dial; no re-run changes that either.
	var capErr *wire.CapabilityError
	if errors.As(err, &capErr) {
		return capErr, true
	}
	var prob *wire.ProblemError
	if !errors.As(err, &prob) || prob.ItemIndex != nil {
		return nil, false
	}
	switch prob.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return prob, true
	}
	return nil, false
}

// importRefusedError is the server refusing bd import itself. It reads in the
// command's vocabulary (design D7: the wire operationId, importIssues, is not
// the user's word), says what was written, and never says to re-run now, which
// would meet the same refusal; it unwraps to the *wire.ProblemError so
// HandleError's gateway hint (gatewayRefusalHint) says who can change the
// answer.
type importRefusedError struct {
	written string
	// problem is the *wire.ProblemError the server answered, or the
	// *wire.CapabilityError of a server that does not advertise the op.
	problem error
}

func (e *importRefusedError) Error() string {
	return fmt.Sprintf("the server refused bd import (%s): %s", e.written, importWireErr(e.problem))
}

func (e *importRefusedError) Unwrap() error { return e.problem }

// refusedWritten says what this run had written when the server refused the
// import op at a phase-1 chunk. Committed rows are durable and a later run of
// the same import converges on them, so a refusal after some landed says so:
// for once the refusal is resolved, since running it again now meets the same
// refusal. The file's memory records are saved before chunk 1, so a refusal
// there after they were saved says so rather than that nothing was written.
func (s *importHTTPSender) refusedWritten(committed int) string {
	switch {
	case committed > 0:
		return fmt.Sprintf("%d issues already committed before the refusal; committed rows are durable, and once the refusal is resolved, re-running the import finishes the rest — it converges", committed)
	case s.memoriesSaved > 0:
		return "no issue was written, but the file's memory records were saved"
	}
	return "nothing was written"
}

// importWireErr keeps the wire's operationId out of an import failure's text:
// a *wire.ProblemError renders as "<operationId>: bd serve at ...", and the
// user typed bd import, not importIssues. The chain is kept, so errors.As and
// the gateway hint still reach the problem.
func importWireErr(err error) error {
	var prob *wire.ProblemError
	if err == nil || !errors.As(err, &prob) || prob.Op == "" {
		return err
	}
	text := err.Error()
	stripped := strings.Replace(text, prob.Op+": bd serve at ", "bd serve at ", 1)
	if stripped == text {
		return err
	}
	return &importWireTextError{text: stripped, err: err}
}

type importWireTextError struct {
	text string
	err  error
}

func (e *importWireTextError) Error() string { return e.text }
func (e *importWireTextError) Unwrap() error { return e.err }

// importLandedIDsShown bounds how many committed ids a partial failure names.
const importLandedIDsShown = 10

func chunkIDs(rows []*types.Issue) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// describeLandedImportIDs names the rows a failed import had already
// committed: all of them when there are few, else the first few and a count.
// The ids come from the caller's own file, never from the server.
func describeLandedImportIDs(ids []string) string {
	switch {
	case len(ids) == 0:
		return ""
	case len(ids) <= importLandedIDsShown:
		return " (" + strings.Join(ids, ", ") + ")"
	}
	return fmt.Sprintf(" (%s and %d more)", strings.Join(ids[:importLandedIDsShown], ", "), len(ids)-importLandedIDsShown)
}

// savedMemoriesNote says, in a failure after phase 1 began, that the file's
// memory records were already saved.
func (s *importHTTPSender) savedMemoriesNote() string {
	if s.memoriesSaved == 0 {
		return ""
	}
	return fmt.Sprintf("; the file's %d memory records were saved before the first chunk", s.memoriesSaved)
}

func countImportRows(chunks [][]*types.Issue) int {
	n := 0
	for _, c := range chunks {
		n += len(c)
	}
	return n
}

// attributeImportRowError names the row a server refusal is about by its id:
// the role's ImportRowError indexes the CHUNK, which a user never sees.
func attributeImportRowError(chunk []*types.Issue, err error) error {
	var rowErr *issueops.ImportRowError
	if !errors.As(err, &rowErr) || rowErr.Index < 0 || rowErr.Index >= len(chunk) {
		return err
	}
	return fmt.Errorf("row %s refused: %w", chunk[rowErr.Index].ID, rowErr.Err)
}

// send dials one request, retrying what is safe to retry. A request of more
// than one row that timed out is not retried: it comes back as an
// *importChunkTimeoutError for sendChunk to split.
func (s *importHTTPSender) send(ctx context.Context, phase, label string, rows []*types.Issue, conflictSkip, dryRun bool) (issueops.ImportBatchResult, error) {
	req := issueops.ImportBatchRequest{
		Actor:                s.actor,
		Issues:               rows,
		AllowStale:           importAllowStale,
		ConflictSkip:         conflictSkip,
		DryRun:               dryRun,
		SkipPrefixValidation: true,
		Source:               s.source,
	}
	baseKey := fmt.Sprintf("%s:%s:%s", s.invocation, phase, label)
	key, rekeys := baseKey, 0
	for attempt := 0; ; attempt++ {
		res, err := s.importer.ImportBatch(wire.WithIdempotencyKey(ctx, key), req)
		if err == nil {
			return res, nil
		}
		if len(rows) > 1 && importRequestTimedOut(ctx, err) {
			return issueops.ImportBatchResult{}, &importChunkTimeoutError{err: err}
		}
		next, wait, why := importRetryDecision(ctx, err, attempt)
		if next == importRetryStop || attempt >= importHTTPMaxRetries {
			return issueops.ImportBatchResult{}, err
		}
		if next == importRetryRekey {
			if rekeys >= importHTTPMaxRekeys {
				return issueops.ImportBatchResult{}, err
			}
			rekeys++
			key = fmt.Sprintf("%s:r%d", baseKey, rekeys)
		}
		fmt.Fprintf(importProgress, "bd import: %s chunk %s: %s; retrying in %s\n", phase, label, why, wait) //nolint:gosec // G705: stderr, not a browser context
		if sleepErr := importHTTPSleep(ctx, wait); sleepErr != nil {
			return issueops.ImportBatchResult{}, err
		}
	}
}

type importRetryKind int

const (
	importRetryStop importRetryKind = iota
	// importRetrySameKey re-sends under the same Idempotency-Key, so a gateway
	// that stored the first answer replays it.
	importRetrySameKey
	// importRetryRekey re-sends under a fresh key: the gateway sealed the old
	// one (it cannot know whether the first attempt landed), and only a fresh
	// key reaches the server again. Safe because a chunk converges.
	importRetryRekey
)

// importRetryDecision classifies a failed chunk: whether to try again, under
// which key, after how long, and a short reason for the progress line.
func importRetryDecision(ctx context.Context, err error, attempt int) (importRetryKind, time.Duration, string) {
	if ctx.Err() != nil {
		return importRetryStop, 0, ""
	}
	backoff := min(importHTTPBaseBackoff<<attempt, importHTTPMaxBackoff)
	var prob *wire.ProblemError
	if errors.As(err, &prob) {
		wait := backoff
		if prob.RetryAfter > 0 {
			wait = prob.RetryAfter
		}
		switch {
		case prob.Status == http.StatusConflict && prob.Code == importCodeKeyExpired:
			return importRetryRekey, wait, "the gateway sealed this request's idempotency key"
		case prob.Status == http.StatusConflict && prob.Code == importCodeKeyInFlight:
			return importRetrySameKey, wait, "the first attempt is still running"
		case prob.Status == http.StatusTooManyRequests,
			prob.Status == http.StatusBadGateway,
			prob.Status == http.StatusServiceUnavailable,
			prob.Status == http.StatusGatewayTimeout:
			return importRetrySameKey, wait, fmt.Sprintf("the server answered %d", prob.Status)
		}
		return importRetryStop, 0, ""
	}
	var connErr *wire.ConnectError
	if errors.As(err, &connErr) {
		return importRetrySameKey, backoff, "the request did not complete"
	}
	return importRetryStop, 0, ""
}

// importChunkTimeoutError is a multi-row request that ran out of time on some
// bound of the path. Re-sending it whole would hit the same bound, so
// sendChunk splits it instead.
type importChunkTimeoutError struct{ err error }

func (e *importChunkTimeoutError) Error() string { return e.err.Error() }
func (e *importChunkTimeoutError) Unwrap() error { return e.err }

// importRequestTimedOut reports whether a failed request ran out of time
// rather than failing outright: the wire client's own timeout (a transport
// error that is a net.Error timeout), a 504 from a proxy on the path, or the
// hosted gateway's 502 outcome_unknown — what its upstream bound answers for a
// mutation the serve did not finish in time. That bound (75 s) is longer than
// the client's 60 s, so behind the hosted gateway outcome_unknown more often
// means the serve's connection or answer was lost mid-request: a restart, an
// out-of-memory kill on a large chunk, a database failover. Splitting that
// chunk costs the rest of the run a smaller budget and converges all the same,
// and it is the right answer when the chunk's size was the cause. A context
// the CALLER canceled or let expire is not one: nothing is to be re-sent. Nor
// is a timeout CONNECTING — the dial, or the dial to a proxy (the transport's
// *net.OpError "dial"/"proxyconnect", which the wire client reports as a
// timeout too): the request was never sent, so its size cannot be why it
// failed, and splitting it would only shrink the rest of the run's budget
// because the network blinked. It keeps the bounded retry at its size.
func importRequestTimedOut(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var prob *wire.ProblemError
	if errors.As(err, &prob) {
		return prob.Status == http.StatusGatewayTimeout ||
			(prob.Status == http.StatusBadGateway && prob.Code == importCodeOutcomeUnknown)
	}
	var connErr *wire.ConnectError
	if !errors.As(err, &connErr) {
		return false
	}
	var opErr *net.OpError
	if errors.As(connErr.Err, &opErr) && (opErr.Op == "dial" || opErr.Op == "proxyconnect") {
		return false
	}
	var netErr net.Error
	return (errors.As(connErr.Err, &netErr) && netErr.Timeout()) || errors.Is(connErr.Err, context.DeadlineExceeded)
}

// adoptBudget starts the sender on the plan's budget, keeping a budget an
// earlier timeout already shrank.
func (s *importHTTPSender) adoptBudget(budget importChunkBudget) {
	if s.cur.Bytes == 0 {
		s.cur = budget
	}
}

// sendChunk lands one planned request: cut to the budget in force (whole,
// unless an earlier timeout shrank it) and sent piece by piece, the rows not
// yet sent re-cut before each piece so a shrink applies to them at once; a
// piece that timed out shrinks the budget and is itself re-cut (recursively)
// rather than re-sent whole. Pieces are keyed <label>.1, <label>.2, ... It
// returns the merged result and, on failure, how many of the chunk's rows had
// already landed. A row refusal is attributed to its row here, where the
// piece its index points into is known.
func (s *importHTTPSender) sendChunk(ctx context.Context, phase, label string, rows []*types.Issue, conflictSkip, dryRun bool) (issueops.ImportBatchResult, int, error) {
	var total issueops.ImportBatchResult
	landed := 0
	rest := rows
	for k := 1; len(rest) > 0; k++ {
		// Phase-1 rows wire their edges inline, so cutting them defers the
		// edges into a later piece; the conflict_skip passes run once every
		// row exists.
		piece, after, err := s.cutToBudget(rest, !conflictSkip)
		if err != nil {
			return total, landed, err
		}
		rest = after
		pieceLabel := label
		if k > 1 || len(rest) > 0 {
			pieceLabel = fmt.Sprintf("%s.%d", label, k)
		}
		res, err := s.send(ctx, phase, pieceLabel, piece, conflictSkip, dryRun)
		var slow *importChunkTimeoutError
		switch {
		case errors.As(err, &slow):
			s.shrinkBudget(piece)
			fmt.Fprintf(importProgress, "bd import: %s chunk %s (%d rows) timed out (%v); splitting it, at most %d rows and %d bytes per request from here on\n", //nolint:gosec // G705: stderr, not a browser context
				phase, pieceLabel, len(piece), slow.err, s.cur.Rows, s.cur.Bytes)
			var n int
			res, n, err = s.sendChunk(ctx, phase, pieceLabel, piece, conflictSkip, dryRun)
			landed += n
			if err != nil {
				return total, landed, err
			}
		case err != nil:
			return total, landed, attributeImportRowError(piece, err)
		default:
			landed += len(piece)
		}
		total.Created += res.Created
		total.StaleRejectedIDs = append(total.StaleRejectedIDs, res.StaleRejectedIDs...)
		total.RetiredIDs = append(total.RetiredIDs, res.RetiredIDs...)
		total.SkippedDependencies = append(total.SkippedDependencies, res.SkippedDependencies...)
	}
	return total, landed, nil
}

// cutToBudget takes the next request off rows under the budget in force: the
// rows themselves while that budget is the plan's, else the leading piece and
// the rows after it. With deferEdges and a cut, the rows are COPIED and their
// dependencies into a later piece move to s.splitDeferred
// (partitionImportDepsBy, as planImportChunks runs it over chunks): a phase-1
// edge whose target is not written yet would be dropped, not wired.
func (s *importHTTPSender) cutToBudget(rows []*types.Issue, deferEdges bool) (piece, rest []*types.Issue, err error) {
	if len(rows) <= 1 {
		return rows, nil, nil
	}
	sizes, err := importRowSizes(rows)
	if err != nil {
		return nil, nil, err
	}
	chunkOf := cutImportChunks(sizes, s.cur)
	if chunkOf[len(chunkOf)-1] == 0 {
		return rows, nil, nil
	}
	if deferEdges {
		copies := make([]*types.Issue, len(rows))
		for i, row := range rows {
			cp := *row
			copies[i] = &cp
		}
		s.splitDeferred = append(s.splitDeferred, partitionImportDepsBy(copies, func(pos int) int { return chunkOf[pos] })...)
		rows = copies
	}
	first := 0
	for first < len(chunkOf) && chunkOf[first] == 0 {
		first++
	}
	return rows[:first], rows[first:], nil
}

// shrinkBudget lowers the budget in force below the request that timed out —
// half its rows and half its row bytes — so re-cutting that request yields at
// least two pieces and every later request is cut smaller up front. It never
// grows back: a server slow enough to time out once is taken to be slow for
// the rest of the run.
func (s *importHTTPSender) shrinkBudget(piece []*types.Issue) {
	rowBytes := 0
	if sizes, err := importRowSizes(piece); err == nil {
		for _, size := range sizes {
			rowBytes += size + 1
		}
	}
	s.cur.Rows = max(1, min(s.cur.Rows, len(piece)/2))
	if rowBytes > 1 {
		s.cur.Bytes = min(s.cur.Bytes, s.cur.Envelope+rowBytes/2)
	}
}

// importRowSizes is each row's encoded size (importRowWireBytes).
func importRowSizes(rows []*types.Issue) ([]int, error) {
	sizes := make([]int, len(rows))
	for i, row := range rows {
		size, err := importRowWireBytes(row)
		if err != nil {
			return nil, err
		}
		sizes[i] = size
	}
	return sizes, nil
}

// mergeDeferredImportEdges folds the edges a split deferred into the plan's,
// one entry per row id in first-seen order, so the deferred-edge pass sends
// one edges-only copy of each row. Neither input is modified.
func mergeDeferredImportEdges(planned, split []deferredImportEdges) []deferredImportEdges {
	if len(split) == 0 {
		return planned
	}
	merged := make([]deferredImportEdges, 0, len(planned)+len(split))
	at := make(map[string]int, len(planned)+len(split))
	for _, group := range [][]deferredImportEdges{planned, split} {
		for _, d := range group {
			if pos, ok := at[d.issue.ID]; ok {
				deps := merged[pos].deps
				merged[pos].deps = append(deps[:len(deps):len(deps)], d.deps...)
				continue
			}
			at[d.issue.ID] = len(merged)
			merged = append(merged, deferredImportEdges{issue: d.issue, deps: d.deps})
		}
	}
	return merged
}
