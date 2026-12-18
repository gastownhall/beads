// Contributed by gascity from bd-enterprise (internal/httpclient/ent_importer.go@b5794e35)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// httpImporter serves issueops.Importer over POST /v0/beads/issues:import —
// the write half of `bd import` (bd-wire.md D2, D3; E9-S6a, bts-xpw.3.9.7).
//
// ONE BATCH IS ONE REQUEST. The role's contract is one transaction per
// ImportBatch, and the operation is one transaction per request, so this role
// never splits: a caller with more rows than one request may carry chunks them
// itself (cmd/bd's byte-budget planner, import_chunks.go) and has accepted
// per-chunk atomicity by doing so. A batch over the operation's cap is refused
// before the dial, for ApplyBatch's reason.
//
// THREE REQUEST MEMBERS HAVE NOWHERE TO GO, and each refuses by ledger row
// rather than being dropped:
//
//   - Memories: memory records ride their own operation (memories.remember)
//     over HTTPS (D5); the import op carries issue rows only.
//   - SyncIssuePrefix: the hosted workspace owns its issue_prefix, so an
//     import is never a way to rewrite it (D5).
//   - SkipPrefixValidation=false: the operation always admits foreign
//     prefixes (an explicit `bd import` always has), so a request ASKING for
//     prefix validation would be answered with a write the caller did not ask
//     for.
//
// EVERY ROW CARRIES ITS EXPLICIT ID (D3). An id-less row would mint a fresh id
// on every retried chunk, so a resumed import would duplicate it; the server
// refuses one, and this role refuses it first, attributed to its row.
//
// THE ROW TRAVELS EXACTLY AS types.Issue MARSHALS, plus the plane marker:
// WispPlaneOverride is `json:"-"`, so it rides the row's own `wisp_plane`
// member. A row the server refuses comes back in the problem document's
// item_* members and is rebuilt here as the *issueops.ImportRowError the role
// contract names, so a caller classifies a remote refusal with the arm it
// already has.
type httpImporter struct {
	store *Store
	wire  WriteWire
}

var _ issueops.Importer = (*httpImporter)(nil)

// MaxImportRows is the operation's cap on `issues` per request (the document's
// maxItems, mirrored from internal/httpapi's maxImportRows).
const MaxImportRows = 1000

// ImportBatch dials POST /v0/beads/issues:import once.
func (m *httpImporter) ImportBatch(ctx context.Context, req issueops.ImportBatchRequest) (issueops.ImportBatchResult, error) {
	if err := requireActor(req.Actor); err != nil {
		return issueops.ImportBatchResult{}, err
	}
	if len(req.Memories) > 0 {
		return issueops.ImportBatchResult{}, refuse(encode.OpImportIssues, "W-ImportBatchRequest.Memories")
	}
	if req.SyncIssuePrefix != "" {
		return issueops.ImportBatchResult{}, refuse(encode.OpImportIssues, "W-ImportBatchRequest.SyncIssuePrefix")
	}
	if !req.SkipPrefixValidation {
		return issueops.ImportBatchResult{}, refuse(encode.OpImportIssues, "W-ImportBatchRequest.SkipPrefixValidation")
	}
	if len(req.Issues) == 0 {
		// Nothing to write and nothing to report. The operation refuses an
		// empty `issues` (minItems 1) because a request that writes nothing is
		// a caller bug on the wire; the ROLE has always answered an empty
		// batch with an empty result, so the role's answer is given here
		// without spending a round trip on a refusal.
		return issueops.ImportBatchResult{}, nil
	}
	if len(req.Issues) > MaxImportRows {
		return issueops.ImportBatchResult{}, invalid(
			"an import batch carries %d rows; the limit is %d per request (chunk the import)", len(req.Issues), MaxImportRows)
	}

	body, err := importBody(req)
	if err != nil {
		return issueops.ImportBatchResult{}, err
	}
	resp, err := m.wire.ImportIssues(ctx, body)
	if err != nil {
		return issueops.ImportBatchResult{}, importRefusal(req, err)
	}
	return decodeImportResult(req, resp)
}

// importBody projects the role's request onto the wire body, refusing a row it
// cannot faithfully encode before anything is dialed.
func importBody(req issueops.ImportBatchRequest) (apigen.ImportIssuesRequest, error) {
	rows := make([]apigen.ImportRow, 0, len(req.Issues))
	for i, issue := range req.Issues {
		row, err := importRowFor(issue)
		if err != nil {
			id := ""
			if issue != nil {
				id = issue.ID
			}
			return apigen.ImportIssuesRequest{}, &issueops.ImportRowError{Index: i, IssueID: id, Err: err}
		}
		rows = append(rows, row)
	}
	body := apigen.ImportIssuesRequest{Actor: req.Actor, Issues: rows}
	// The booleans are sent only when TRUE (createBody's rule): each selects
	// a non-default mode, so an explicit false is the default said twice.
	setItemBool(&body.AllowStale, req.AllowStale)
	setItemBool(&body.ConflictSkip, req.ConflictSkip)
	setItemBool(&body.DryRun, req.DryRun)
	setItemString(&body.Source, req.Source)
	return body, nil
}

// importRowFor is the wire row for one interchange issue: the issue exactly as
// types.Issue marshals, and its plane marker. cmd/bd's byte-budget planner
// sizes rows with the same two members (importRowWireBytes), and its
// test (import_chunks_wire_test.go) holds the two encodings byte-identical.
//
// A nil row, a row with no explicit id, and a row carrying a nil dependency
// or comment are refused: the first and last would reach the engine as nil
// records (the role contract refuses them by row), and the second is D3's
// explicit-id rule.
func importRowFor(issue *types.Issue) (apigen.ImportRow, error) {
	if issue == nil {
		return apigen.ImportRow{}, invalid("an import row is nil")
	}
	if issue.ID == "" {
		return apigen.ImportRow{}, refuse(encode.OpImportIssues, "L-import-explicit-id")
	}
	for j, dep := range issue.Dependencies {
		if dep == nil {
			return apigen.ImportRow{}, invalid("import row %s carries a nil dependency at index %d", issue.ID, j)
		}
	}
	for j, comment := range issue.Comments {
		if comment == nil {
			return apigen.ImportRow{}, invalid("import row %s carries a nil comment at index %d", issue.ID, j)
		}
	}
	row := apigen.ImportRow{Issue: *issue}
	// arrival_seq is assigned by the receiving store and is local to the
	// workspace that assigned it; a server accepts and ignores it
	// (issues.arrivalSeq), and one older than that member refuses it as
	// unknown. A row read from a newer server and re-imported elsewhere would
	// otherwise carry it, so it never travels.
	row.Issue.ArrivalSeq = 0
	// The plane marker is `json:"-"` on the struct; it travels beside it. The
	// copy above carries the pointer too, harmlessly: encoding/json never
	// reads it.
	if issue.WispPlaneOverride != nil {
		plane := *issue.WispPlaneOverride
		row.WispPlane = &plane
	}
	return row, nil
}

// importRefusal rebuilds a row refusal from the problem document's item_*
// members, and passes every other error through unchanged.
//
// The row is named by its POSITION, and its id is read off the request at that
// position rather than off item_issue_id. The role's IssueID is the id as the
// CALLER sent it, which this client holds, while the server names an id only
// once it has decoded the row: a row refused before that — not an object, or
// carrying a member this server does not know — comes back with an index and
// no id. An index outside the request is a broken answer, not a row: it
// travels unwrapped, like a refusal that named no row, rather than handing a
// caller a row position it cannot use.
func importRefusal(req issueops.ImportBatchRequest, err error) error {
	var problem *wire.ProblemError
	if !errors.As(err, &problem) || problem.ItemIndex == nil {
		// A refusal of the request as a whole (or a transport failure): an
		// *ImportRowError naming row 0 would be a claim about a row this
		// refusal says nothing about.
		return err
	}
	index := *problem.ItemIndex
	if index < 0 || index >= len(req.Issues) {
		return err
	}
	return &issueops.ImportRowError{
		Index:   index,
		IssueID: req.Issues[index].ID,
		// The whole ProblemError, so errors.Is still reaches the sentinel its
		// code mapped to (ErrValidation for invalid_argument) and a 5xx keeps
		// its request id.
		Err: err,
	}
}

// decodeImportResult reads the answer back into the role's result.
//
// `ids` is positional and every row carried its explicit id, so the answer is
// checked against the request the client composed: a count or an id that
// disagrees is a broken answer, refused whole rather than passed along. So is
// an `applied` outside 0..rows, and a stale rejection naming a row this request
// did not send — a caller skips a stale row's continuation fragments and
// deferred edges by that id, so an id from nowhere is not one to act on.
func decodeImportResult(req issueops.ImportBatchRequest, resp *apigen.ImportIssuesResponse) (issueops.ImportBatchResult, error) {
	if resp == nil {
		return issueops.ImportBatchResult{}, fmt.Errorf("the server returned no import result")
	}
	if len(resp.Ids) != len(req.Issues) {
		return issueops.ImportBatchResult{}, fmt.Errorf(
			"the server returned %d import ids for %d rows", len(resp.Ids), len(req.Issues))
	}
	sent := make(map[string]struct{}, len(req.Issues))
	for i, id := range resp.Ids {
		if id != req.Issues[i].ID {
			return issueops.ImportBatchResult{}, fmt.Errorf(
				"the server returned import id %q at index %d for row %q; the ids are positional", id, i, req.Issues[i].ID)
		}
		sent[id] = struct{}{}
	}
	if resp.DryRun != req.DryRun {
		return issueops.ImportBatchResult{}, fmt.Errorf(
			"the server answered dry_run=%t to an import that asked for dry_run=%t", resp.DryRun, req.DryRun)
	}
	if resp.Applied < 0 || resp.Applied > len(req.Issues) {
		return issueops.ImportBatchResult{}, fmt.Errorf(
			"the server reported %d import rows applied for a request of %d rows", resp.Applied, len(req.Issues))
	}
	for _, id := range resp.StaleRejectedIds {
		if _, ok := sent[id]; !ok {
			return issueops.ImportBatchResult{}, fmt.Errorf(
				"the server reported %q stale-rejected, a row this import request did not carry", id)
		}
	}
	result := issueops.ImportBatchResult{Created: resp.Applied}
	if len(resp.StaleRejectedIds) > 0 {
		result.StaleRejectedIDs = append([]string(nil), resp.StaleRejectedIds...)
	}
	// retired_ids is absent from a server that predates id retention, which
	// is a server that retired nothing; present, every id must be a row this
	// request carried, for the stale list's reason.
	if resp.RetiredIds != nil {
		for _, id := range *resp.RetiredIds {
			if _, ok := sent[id]; !ok {
				return issueops.ImportBatchResult{}, fmt.Errorf(
					"the server reported %q retired, a row this import request did not carry", id)
			}
		}
		if len(*resp.RetiredIds) > 0 {
			result.RetiredIDs = append([]string(nil), *resp.RetiredIds...)
		}
	}
	// skipped_dependencies is free text the server chose, and bd prints it.
	// The edge's owner must be a row this request carried (an edge is only
	// ever skipped on a row being imported); every member is stripped of
	// control and bidi-override runes, so a hostile answer cannot drive the
	// terminal it is printed to.
	for _, dep := range resp.SkippedDependencies {
		if _, ok := sent[dep.IssueId]; !ok {
			return issueops.ImportBatchResult{}, fmt.Errorf(
				"the server reported a skipped dependency of %q, a row this import request did not carry", stripImportAnswerText(dep.IssueId))
		}
		result.SkippedDependencies = append(result.SkippedDependencies, issueops.SkippedDependency{
			IssueID:     dep.IssueId,
			DependsOnID: stripImportAnswerText(dep.DependsOnId),
			Reason:      stripImportAnswerText(dep.Reason),
		})
	}
	return result, nil
}

// stripImportAnswerText removes every rune a terminal could act on from
// server-chosen text: control characters (C0, DEL, C1), the U+2028/U+2029
// separators, and the bidirectional formatting controls.
func stripImportAnswerText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), r == '\u2028', r == '\u2029',
			r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069',
			r == '\u200e', r == '\u200f', r == '\u061c':
			return -1
		}
		return r
	}, s)
}

// Importer serves importIssues (POST /v0/beads/issues:import) — the write half
// of `bd import`. It is the store's storage.DoltStorage accessor (and so
// uow.ImporterSource's), replacing the generated unsupported stub: cmd/bd's
// import front door reaches it for an http workspace, and `bd serve` over an
// http workspace relays imports through it like every other role. A server
// that does not advertise issues.import is refused before the dial, typed
// (*wire.CapabilityError naming the token).
func (s *Store) Importer() (issueops.Importer, error) {
	w, err := s.roleWire("Importer")
	if err != nil {
		return nil, err
	}
	return &httpImporter{store: s, wire: w}, nil
}
