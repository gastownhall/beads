package httpapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Core's bulk primitives over bd's issues (OPS-1506, slice 2): `export`
// over issueops.ReadExport and `import` over Importer.ImportBatch, each one
// call into the domain. [EXPERIMENTAL]

// maxBDPImportBodyBytes bounds an import's jsonl body.
const maxBDPImportBodyBytes = 64 << 20

// bdpImportMaxRecords is the most records one import takes: the credit an
// ack advertises. A larger stream is limit-exceeded, a static bound.
const bdpImportMaxRecords = 100000

// bdpExportBegin is core.lumen#ExportBegin.
type bdpExportBegin struct {
	Kind     string `json:"kind"`
	Scope    string `json:"scope"`
	Cursor   string `json:"cursor"`
	Filtered bool   `json:"filtered,omitempty"`
}

// bdpExportEnd is core.lumen#ExportEnd.
type bdpExportEnd struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

// bdpExport answers GET /-/export (core.lumen#export): every issue, as a
// jsonl stream framed by ExportBegin and ExportEnd, in one chunk.
//
// The cut cursor is the changefeed's position when the export was taken:
// the journal head, read BEFORE the issues, so a consumer that resumes the
// changefeed from it sees every change the export might have missed (and
// perhaps a few it did not).
//
// OPEN(core): with the events journal off there is no changefeed position
// to cut at; the cursor is "0", the changefeed's start, as a pull would
// begin there.
// OPEN(asdesired): the export carries the issues' representations only;
// labels, comments and dependencies are not Core resources here yet (the
// dependency pass), so an export is not yet a whole backup of bd's state.
func (s *Server) bdpExport(w http.ResponseWriter, r *http.Request) {
	q, err := bdpQuery(r, "export", "where", "revisions", "after", "limit")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if rev, err := bdpBoolParam(q, "revisions"); err != nil || rev {
		if err == nil {
			err = bdpFail("invalid-parameter", "export: revisions: this scope keeps no revisions (export.revisions: false)")
		}
		s.bdpWriteProblem(w, r, err)
		return
	}
	for _, name := range []string{"after", "limit"} {
		if _, ok := q[name]; ok {
			// The whole export is one chunk, so it issues no cursor to
			// resume after, and a limit would cut a chunk it never resumes.
			s.failBDP(w, r, "invalid-parameter", "export: "+name+": this scope answers an export in one chunk and issues no cursor to resume")
			return
		}
	}
	var filter bdpFilter
	if raw, ok := q["where"]; ok {
		if filter, err = bdpParseFilter("where", []byte(raw)); err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
	}
	cursor := "0"
	if s.cfg.EventsJournalEnabled {
		journal, err := s.eventsJournalCursor(r)
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		page, err := journal.ReadEventsJournalPage(r.Context(), math.MaxInt64, 1)
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		cursor = strconv.FormatInt(page.Head, 10)
	}
	rd, err := s.reader(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	rows, err := issueops.ReadExport(r.Context(), rd, edges, issueops.ExportRequest{All: true})
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	_ = enc.Encode(bdpExportBegin{Kind: "export-begin", Scope: bdpBase(r), Cursor: cursor, Filtered: filter != nil})
	count := 0
	for _, row := range rows {
		if row.Issue == nil {
			continue
		}
		rep := bdpRepOf(row.Issue)
		if filter != nil {
			g, err := bdpGeneric(rep)
			if err != nil {
				s.bdpWriteProblem(w, r, err)
				return
			}
			if !filter.match(g, bdpSupertypes) {
				continue
			}
		}
		_ = enc.Encode(rep)
		count++
	}
	_ = enc.Encode(bdpExportEnd{Kind: "export-end", Count: count})
	w.Header().Set("Content-Type", "application/jsonl")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out.Bytes())
}

// bdpImportResult is one arm of core.lumen#ImportResult.
type bdpImportResult struct {
	Kind    string      `json:"kind"`
	Ordinal int         `json:"ordinal"`
	ID      *bdpRefBody `json:"id,omitempty"`
	Reason  string      `json:"reason,omitempty"`
}

// bdpImportConflict is core.lumen#ImportConflict.
type bdpImportConflict struct {
	Ordinal int         `json:"ordinal"`
	ID      *bdpRefBody `json:"id,omitempty"`
	Reason  string      `json:"reason"`
}

// bdpImportAck is core.lumen#ImportAck.
type bdpImportAck struct {
	AcceptedThrough int               `json:"acceptedThrough"`
	Credit          int               `json:"credit"`
	Results         []bdpImportResult `json:"results"`
	Complete        bool              `json:"complete"`
	Tallies         struct {
		Imported  int                 `json:"imported"`
		Skipped   int                 `json:"skipped"`
		Conflicts []bdpImportConflict `json:"conflicts"`
	} `json:"tallies"`
}

// bdpImport answers POST /-/import (core.lumen#import): one whole export
// stream, applied by one Importer.ImportBatch, so the records land together
// or not at all.
//
// Each resource record is an upsert of the issue it names, as `bd import`
// is: a new id inserts and an existing one is rewritten, unless the stored
// issue is newer (allowStale lifts that guard). Read-only members are
// restored as the record carries them. A record that cannot be read as an
// issue is Conflicted and the rest still load.
//
// OPEN(core): the import is one-shot. importId is accepted and fromOrdinal
// must be 1: the whole stream is processed by one call, which acks it
// `complete`, so there is never a deferred tail to resume.
// OPEN(core): a tombstone record (`retired: true`) is Conflicted, not
// applied: bd's import never deletes, and minting a deletion from an import
// line would be a second transaction beside the batch.
// OPEN(core): dryRun validates every record and answers the ack the import
// would, writing nothing: ImportBatch has no dry run, so a record the store
// itself would refuse (a stale one, say) is reported Accepted.
func (s *Server) bdpImport(w http.ResponseWriter, r *http.Request) {
	imp, ok, err := s.importer(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if !ok {
		s.bdpNotOffered("import")(w, r)
		return
	}
	if bdpMediaType(r) != "application/jsonl" {
		s.failBDP(w, r, "unsupported-media-type", "import: the body is application/jsonl")
		return
	}
	q, err := bdpQuery(r, "import", "importId", "fromOrdinal", "dedup", "allowStale", "dryRun", "idRoot")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if v, ok := q["fromOrdinal"]; ok && v != "1" {
		s.failBDP(w, r, "invalid-parameter", "import: fromOrdinal: this scope takes a whole stream in one call, from ordinal 1")
		return
	}
	if _, ok := q["idRoot"]; ok {
		s.failBDP(w, r, "invalid-parameter", "import: idRoot: this scope restores ids as they are, and remaps none")
		return
	}
	var dedup, allowStale, dryRun bool
	for name, dst := range map[string]*bool{"dedup": &dedup, "allowStale": &allowStale, "dryRun": &dryRun} {
		if *dst, err = bdpBoolParam(q, name); err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
	}
	actor, err := bdpActor(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	raw, err := bdpReadBody(w, r, maxBDPImportBodyBytes)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	lines, err := bdpJSONLines(raw)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if len(lines) > bdpImportMaxRecords {
		s.failBDP(w, r, "limit-exceeded", "import: the stream has "+strconv.Itoa(len(lines))+" records; this scope takes at most "+strconv.Itoa(bdpImportMaxRecords)+" in one import")
		return
	}
	if err := bdpCheckFraming(lines); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}

	var ack bdpImportAck
	ack.Tallies.Conflicts = []bdpImportConflict{}
	ack.Results = make([]bdpImportResult, len(lines))
	conflict := func(ordinal int, id, reason string) {
		var ref *bdpRefBody
		if id != "" {
			ref = &bdpRefBody{ID: id}
		}
		ack.Results[ordinal-1] = bdpImportResult{Kind: "conflicted", Ordinal: ordinal, ID: ref, Reason: reason}
		ack.Tallies.Conflicts = append(ack.Tallies.Conflicts, bdpImportConflict{Ordinal: ordinal, ID: ref, Reason: reason})
	}
	type pending struct {
		ordinal int
		issue   *types.Issue
	}
	var batch []pending
	for i, line := range lines {
		ordinal := i + 1
		if i == 0 || i == len(lines)-1 {
			ack.Results[i] = bdpImportResult{Kind: "accepted", Ordinal: ordinal}
			continue
		}
		wb, err := bdpReadWriteBody(line, "import")
		if err != nil {
			conflict(ordinal, "", bdpReason(err))
			continue
		}
		if wb.retired {
			conflict(ordinal, wb.id, "a tombstone: this scope's import never deletes")
			continue
		}
		if err := bdpValidateBody(wb.typ, wb.body); err != nil {
			conflict(ordinal, wb.id, bdpReason(err))
			continue
		}
		issue, err := bdpNewIssue(wb.id, wb)
		if err != nil {
			conflict(ordinal, wb.id, bdpReason(err))
			continue
		}
		batch = append(batch, pending{ordinal: ordinal, issue: issue})
	}

	if dedup && len(batch) > 0 {
		// Content dedup: a record whose issue is already present is skipped.
		bg, err := s.batchGetter(r)
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		ids := make([]string, len(batch))
		for i, p := range batch {
			ids[i] = p.issue.ID
		}
		res, err := bg.GetMany(r.Context(), issueops.GetManyRequest{IDs: ids})
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		present := map[string]bool{}
		for _, is := range res.Issues {
			if is != nil {
				present[is.ID] = true
			}
		}
		kept := batch[:0]
		for _, p := range batch {
			if present[p.issue.ID] {
				ack.Results[p.ordinal-1] = bdpImportResult{Kind: "deduped", Ordinal: p.ordinal}
				ack.Tallies.Skipped++
				continue
			}
			kept = append(kept, p)
		}
		batch = kept
	}

	stale, retired := map[string]bool{}, map[string]bool{}
	if !dryRun && len(batch) > 0 {
		issues := make([]*types.Issue, len(batch))
		for i, p := range batch {
			issues[i] = p.issue
		}
		res, err := imp.ImportBatch(r.Context(), issueops.ImportBatchRequest{
			Actor:                actor,
			Issues:               issues,
			AllowStale:           allowStale,
			SkipPrefixValidation: true,
			Source:               "bdp import",
		})
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		for _, id := range res.StaleRejectedIDs {
			stale[id] = true
		}
		for _, id := range res.RetiredIDs {
			retired[id] = true
		}
	}
	for _, p := range batch {
		switch {
		case stale[p.issue.ID]:
			conflict(p.ordinal, p.issue.ID, "stale: the stored issue is newer than the record (allowStale imports it anyway)")
		case retired[p.issue.ID]:
			conflict(p.ordinal, p.issue.ID, "retired: a retention sweep retired this id, and an import never resurrects one")
		default:
			ack.Results[p.ordinal-1] = bdpImportResult{Kind: "accepted", Ordinal: p.ordinal}
			ack.Tallies.Imported++
		}
	}
	ack.AcceptedThrough = len(lines)
	ack.Credit = bdpImportMaxRecords
	ack.Complete = true
	writeJSON(w, ack)
}

// bdpReason is an error's account for a per-record result.
func bdpReason(err error) string {
	var fe *bdpFaultError
	if errors.As(err, &fe) {
		return fe.code + ": " + fe.detail
	}
	return err.Error()
}

// bdpJSONLines splits a jsonl body into its non-blank lines, each a JSON
// value.
func bdpJSONLines(raw []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), maxBDPImportBodyBytes)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			return nil, bdpFail("malformed-request", "import: line %d is not JSON", n)
		}
		out = append(out, append(json.RawMessage(nil), line...))
	}
	if err := sc.Err(); err != nil {
		return nil, bdpFail("malformed-request", "import: reading the stream: %v", err)
	}
	return out, nil
}

// bdpCheckFraming checks a whole export stream's frame before any record is
// applied: an ExportBegin first, not projected; an ExportEnd last, whose
// count is the number of records between them (core.lumen#ExportEnd: a
// stream without it is truncated and is never taken for whole).
func bdpCheckFraming(lines []json.RawMessage) error {
	kind := func(line json.RawMessage) string {
		var k struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(line, &k)
		return k.Kind
	}
	if len(lines) < 2 || kind(lines[0]) != "export-begin" {
		return bdpFail("invalid-parameter", "import: the stream opens with an ExportBegin record")
	}
	var begin struct {
		Projected bool `json:"projected"`
	}
	_ = json.Unmarshal(lines[0], &begin)
	if begin.Projected {
		return bdpFail("invalid-parameter", "import: the export is projected; a cut-down record would overwrite the whole resource")
	}
	last := lines[len(lines)-1]
	if kind(last) != "export-end" {
		return bdpFail("invalid-parameter", "import: the stream ends without an ExportEnd record, so it may be truncated")
	}
	var end struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(last, &end); err != nil || end.Count == nil {
		return bdpFail("invalid-parameter", "import: the ExportEnd record carries no count")
	}
	if *end.Count != len(lines)-2 {
		return bdpFail("invalid-parameter", "import: ExportEnd counts %d records, and the stream carries %d", *end.Count, len(lines)-2)
	}
	for i, line := range lines[1 : len(lines)-1] {
		if k := kind(line); k == "export-begin" || k == "export-end" {
			return bdpFail("invalid-parameter", "import: record %d is a second %s", i+2, k)
		}
	}
	return nil
}
