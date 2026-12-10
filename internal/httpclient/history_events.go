package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/journalops"
)

// THE AUDIT HISTORY IS DERIVED, NOT READ. No v0 operation serves the audit
// table (types.Event) a local `bd history <id> --events` prints; what the wire
// publishes is the mutation journal, one record per committed mutation, each
// carrying the issue as the mutation left it and the actor behind it. So the
// history is rebuilt from the issue's records: each snapshot is compared with
// the one before it, and the difference is named the way the local write paths
// name it. The rules, one per journal shape, are deriveHistory's.
//
// WHAT IT COSTS. listEvents takes no issue filter, so a history reads the
// whole retained journal, keeping only the issue's own records as each page
// arrives (memory grows with the issue, not the journal). The page size starts
// at historyPageStart and then follows the record sizes it observes, so a page
// stays well under the 32 MiB response cap the client (and any proxy in front
// of the server) enforces; a page that still crosses it (one issue can carry megabytes of
// text) is asked for again at half the size, down to one record, and the
// pages after it grow back from the size that fit by doubling, rather than
// asking at once for what the records before the large ones suggested. A
// single record that no page can carry is skipped after a second try, a
// bounded number of times, and the history says so.
//
// WHAT IT CANNOT SEE. The journal keeps a window (its retention floors,
// events-journal-retain-days and -rows) and holds nothing from before it was
// enabled. A history whose first retained record is not the issue's
// creation is partial, and says so in a note; the JSON on stdout keeps the
// local shape. The notes go to the writer the caller installs with
// WithHistoryNotes (cmd/bd: stderr, unless --quiet), never to a stream this
// package picks. The differences from a local history that remain are listed
// in docs/reference/events-journal.md and pinned by the rule tables in
// history_events_test.go.

const (
	// historyPageStart is the first page's record bound: at the 32 MiB response
	// cap it leaves 160 KiB a record, far above an ordinary issue (well under
	// 1 KiB) and enough for a page of unusually large ones.
	historyPageStart = 200
	// historyPageMax bounds a page however small the records are.
	historyPageMax = 2000
	// historyPageBudget is the byte size a page is sized for from the records
	// already seen: a quarter of the response cap, so a page whose records are
	// four times the running average still fits.
	historyPageBudget = 8 << 20
	// historyRecordEnvelope approximates the bytes a record's envelope adds to
	// its payloads (seq, ts, op, ids, member names).
	historyRecordEnvelope = 160
	// historyMaxRestarts bounds the restarts a 410 events_journal_truncated
	// forces (the journal pruned under the read).
	historyMaxRestarts = 3
	// historyMaxUnreadable bounds the records one pass skips because no page
	// can carry them (each larger than the response cap on its own). Past it
	// the read fails: a server that cuts off every body is not answered by
	// walking the journal one skipped record at a time.
	historyMaxUnreadable = 8
	// historyMaxRenameDepth bounds how many renames back a history follows.
	historyMaxRenameDepth = 4
	// historyRenameStampSlack bounds how far a renamed row's updated_at — the
	// rename's own time — may be from its create record's ts: one
	// transaction's clock, plus the second a column may drop.
	historyRenameStampSlack = 10 * time.Second
	// historyRenameAge is how much older than its record a created row must be
	// to read as a rename when nothing of the old id is retained to compare.
	historyRenameAge = 2 * time.Second
)

// The journal op names the derivation reads (issueops.EventOp's values).
const (
	historyOpCreate    = "create"
	historyOpUpdate    = "update"
	historyOpClose     = "close"
	historyOpDelete    = "delete"
	historyOpDepAdd    = "dep_add"
	historyOpDepRemove = "dep_remove"
	historyOpComment   = "comment"
	// historyOpUnreadable marks, in a wanted id's records, the seq of a record
	// the scan could not read (scanHistoryJournal). It is this client's own
	// spelling, never a wire op: the server names ops in lower case.
	historyOpUnreadable = "(unreadable)"
)

// historyEventRenamed is the event a local rename records on the new id; the
// types package names no constant for it.
const historyEventRenamed types.EventType = "renamed"

// IterEvents answers `bd history <id> --events`: the issue's audit events,
// newest first, at most limit of them (0: all).
//
// AN ID THAT NAMES NO ISSUE COSTS ONE REQUEST. The issue is read first, so a
// typo or a deleted id answers no events — `null` under --json, as locally —
// without reading the journal; and an existing issue with nothing retained is
// told apart from one that has no history (see historyNotes).
//
// A project whose journal is off answers 409 events_journal_disabled to the
// first page, so it costs the getIssue and that one listEvents request: the
// refusal is returned as it came (cmd/bd renders it). A missing events.list
// capability is refused by the dispatch preflight before any page is read.
func (s *Store) IterEvents(ctx context.Context, id string, limit int) (storage.Iter[types.Event], error) {
	events, err := s.historyEvents(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	return storage.NewSliceIter(events), nil
}

// historyEvents is IterEvents' body.
func (s *Store) historyEvents(ctx context.Context, id string, limit int) ([]*types.Event, error) {
	if _, err := s.GetIssue(ctx, id); err != nil {
		if errors.Is(err, issueops.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	scan, err := s.scanHistoryJournal(ctx, map[string]bool{id: true}, 0)
	if err != nil {
		return nil, err
	}
	renames, err := s.resolveHistoryRenames(ctx, id, scan, 0)
	if err != nil {
		return nil, err
	}
	derived := deriveHistory(id, scan.records[id], renames)
	writeHistoryNotes(ctx, historyNotes(id, derived))
	return historyNewestFirst(derived.events, limit), nil
}

// historyScan is what one pass over the journal kept.
type historyScan struct {
	// records are the wanted ids' records, seq-ascending, with a
	// historyOpUnreadable row at the seq of each record the pass skipped.
	records map[string][]journalops.Row
	// skeletons are the other ids' deletes and source-less dependency
	// removals, payload dropped except the edge: the evidence a rename leaves
	// beside the create it journals for the new id.
	skeletons []historySkeleton
	// unreadable counts the records the pass skipped.
	unreadable int
}

// skip records that the record at seq could not be read: whichever id it
// belonged to, each wanted id's history learns there is a record it cannot
// see there.
func (scan *historyScan) skip(want map[string]bool, seq int64) {
	scan.unreadable++
	for id := range want {
		scan.records[id] = append(scan.records[id], journalops.Row{Seq: seq, Op: historyOpUnreadable})
	}
}

// historySkeleton is a record of another id kept for rename detection.
type historySkeleton struct {
	seq     int64
	op      string
	issueID string
	actor   string
	dep     historyDep
}

// historyDep is a dependency record's edge.
type historyDep struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

// scanHistoryJournal pages the whole retained journal from its start (or up to
// below, when it is positive), keeping the records of the ids in want.
//
// A 410 events_journal_truncated is the journal pruned under the read, or a
// start below its floor (any journal older than its retention window): the
// scan restarts from the floor it names with nothing kept, so what it returns
// is always one contiguous window. Every refusal other than size (409 journal
// disabled, 403, a missing capability) is returned at once.
//
// A PAGE TOO LARGE TO CROSS THE RESPONSE CAP — refused by this client, or cut
// off by a proxy aborting it (historyPageTooLarge) — is asked for again at
// half the size, and the size that fit becomes a ceiling on the pages after
// it, doubling with each page that is read whole: the next page is sized from
// the records just read, which can be small ones in front of the large ones
// that overflowed, and without the ceiling it would ask for them all again,
// paying for another cut-off transfer of the whole cap each time. Past the
// large records the ceiling is back at historyPageMax in a few pages.
//
// ONE RECORD NO PAGE CAN CARRY (an issue whose text has grown past the cap
// journals one on every change) would otherwise fail every history in the
// project until it left the window. A cut-off body is asked for once more — a
// passing network fault is not a size — and then the record is skipped: each wanted
// id's records get a historyOpUnreadable row at its seq, so the derivation
// names nothing across it and the history says what it could not read. At
// most historyMaxUnreadable are skipped in one pass.
func (s *Store) scanHistoryJournal(ctx context.Context, want map[string]bool, below int64) (historyScan, error) {
	scan := historyScan{records: map[string][]journalops.Row{}}
	var cursor int64
	limit, ceiling := historyPageStart, historyPageMax
	restarts, retried := 0, false
	for {
		if below > 0 && cursor+1 >= below {
			return scan, nil
		}
		page, err := s.readEventsPage(ctx, cursor, limit)
		if err != nil {
			var truncated *journalops.TruncatedError
			if errors.As(err, &truncated) && restarts < historyMaxRestarts && truncated.Floor-1 > cursor {
				restarts++
				scan = historyScan{records: map[string][]journalops.Row{}}
				cursor, retried = truncated.Floor-1, false
				continue
			}
			tooLarge, cut := historyPageTooLarge(ctx, err)
			switch {
			case !tooLarge:
				return historyScan{}, err
			case limit > 1:
				limit /= 2
				ceiling = limit
				continue
			case cut && !retried:
				retried = true
				continue
			case scan.unreadable < historyMaxUnreadable:
				scan.skip(want, cursor+1)
				cursor++
				retried = false
				continue
			}
			return historyScan{}, fmt.Errorf("reading the events journal: the record after seq %d crosses the response cap on its own, "+
				"and %d such records were already skipped: %w", cursor, scan.unreadable, err)
		}
		retried = false
		for _, row := range page.Rows {
			if below > 0 && row.Seq >= below {
				return scan, nil
			}
			switch {
			case want[row.IssueID]:
				scan.records[row.IssueID] = append(scan.records[row.IssueID], row)
			case row.Op == historyOpDelete:
				scan.skeletons = append(scan.skeletons, historySkeleton{seq: row.Seq, op: row.Op, issueID: row.IssueID, actor: row.Actor})
			case row.Op == historyOpDepRemove && row.IssueJSON == "":
				scan.skeletons = append(scan.skeletons, historySkeleton{seq: row.Seq, op: row.Op, issueID: row.IssueID, actor: row.Actor, dep: historyDepOf(row.DepJSON)})
			}
		}
		if len(page.Rows) < limit {
			// Records are contiguous, so a short page is the end of the
			// journal (an empty one included).
			return scan, nil
		}
		last := page.Rows[len(page.Rows)-1].Seq
		if last <= cursor || last >= page.Head {
			return scan, nil
		}
		cursor = last
		limit = min(historyNextPageLimit(page.Rows), ceiling)
		ceiling = min(ceiling*2, historyPageMax)
	}
}

// historyPageTooLarge reports whether a page failed for its size: the
// client's own cap (wire.ErrResponseTooLarge), or a 200 whose body was cut off
// after the server had answered (*wire.BodyReadError), which is how a server
// or proxy that will not send an oversized body enforces it. cut reports the
// latter, which a passing network fault can also cause. A request that never
// reached a server, a cut-off error response, and the caller's own context
// ending are not size problems.
func historyPageTooLarge(ctx context.Context, err error) (tooLarge, cut bool) {
	if ctx.Err() != nil {
		return false, false
	}
	if errors.Is(err, wire.ErrResponseTooLarge) {
		return true, false
	}
	var body *wire.BodyReadError
	if errors.As(err, &body) && body.Status == http.StatusOK {
		return true, true
	}
	return false, false
}

// historyNextPageLimit sizes the next page from the records just read, so it
// carries about historyPageBudget bytes.
func historyNextPageLimit(rows []journalops.Row) int {
	if len(rows) == 0 {
		return historyPageStart
	}
	total := 0
	for _, row := range rows {
		total += len(row.IssueJSON) + len(row.DepJSON) + len(row.CommentJSON) + historyRecordEnvelope
	}
	next := historyPageBudget / max(total/len(rows), 1)
	return min(max(next, 1), historyPageMax)
}

// historyRename is one rename a history follows back: the id the issue had
// before, that id's own derived history, and the edges the rename journaled
// as a remove and re-add, whose re-add the new id's history leaves out.
type historyRename struct {
	from  string
	prior derivedHistory
	edges []historyDep
}

// historyRenameCandidate is a create of the history's id that the record just
// before it — a delete of another id, by the same actor — marks as a possible
// rename.
type historyRenameCandidate struct {
	from   string
	create journalops.Row
}

// resolveHistoryRenames follows the renames in id's records.
//
// A rename journals as dep_remove (each edge), delete(old), create(new),
// dep_add (each edge), in one transaction, so in consecutive seqs. A local
// history keeps every event the old id had, because the audit rows follow the
// id (ON UPDATE CASCADE), and adds one `renamed`. The journal links the two
// ids by adjacency only, so a create is a candidate when the record before it
// deletes another id under the same actor and the new row carries the
// updated_at a rename stamps (historyRenameStamped), and it is taken for a
// rename when its created_at says the row already existed
// (historyRenameConfirmed). The old id's records are read with a second pass
// over the journal (renames are rare, and this pass is skipped when there is
// no candidate), and the same is done for its own renames,
// historyMaxRenameDepth deep.
func (s *Store) resolveHistoryRenames(ctx context.Context, id string, scan historyScan, depth int) (map[int64]*historyRename, error) {
	candidates := historyRenameCandidates(id, scan.records[id], scan.skeletons)
	if len(candidates) == 0 {
		return nil, nil
	}
	older := historyScan{records: map[string][]journalops.Row{}}
	if depth < historyMaxRenameDepth {
		want := map[string]bool{}
		var below int64
		for _, c := range candidates {
			want[c.from] = true
			below = max(below, c.create.Seq)
		}
		var err error
		if older, err = s.scanHistoryJournal(ctx, want, below); err != nil {
			return nil, err
		}
	}
	renames := map[int64]*historyRename{}
	for _, c := range candidates {
		var prior []journalops.Row
		for _, row := range older.records[c.from] {
			if row.Seq < c.create.Seq-1 {
				prior = append(prior, row)
			}
		}
		if !historyRenameConfirmed(c.create, prior) {
			continue
		}
		nested, err := s.resolveHistoryRenames(ctx, c.from, historyScan{
			records:   map[string][]journalops.Row{c.from: prior},
			skeletons: older.skeletons,
		}, depth+1)
		if err != nil {
			return nil, err
		}
		renames[c.create.Seq] = &historyRename{
			from:  c.from,
			prior: deriveHistory(c.from, prior, nested),
			edges: historyRenameEdges(c, prior, scan.skeletons),
		}
	}
	return renames, nil
}

// historyRenameCandidates lists the creates of id that start a new life right
// after another id's delete by the same actor, with the updated_at a rename
// stamps (historyRenameStamped).
func historyRenameCandidates(id string, rows []journalops.Row, skeletons []historySkeleton) []historyRenameCandidate {
	deletes := map[int64]historySkeleton{}
	for _, sk := range skeletons {
		if sk.op == historyOpDelete {
			deletes[sk.seq] = sk
		}
	}
	var candidates []historyRenameCandidate
	live := false
	for _, row := range rows {
		switch row.Op {
		case historyOpDelete:
			live = false
		case historyOpCreate:
			if d, ok := deletes[row.Seq-1]; ok && !live && d.issueID != id && d.actor == row.Actor && historyRenameStamped(row) {
				candidates = append(candidates, historyRenameCandidate{from: d.issueID, create: row})
			}
			live = live || row.IssueJSON != ""
		default:
			live = live || row.IssueJSON != ""
		}
	}
	return candidates
}

// historyRenameStamped reports whether a create carries the evidence a rename
// leaves and an import does not. UpdateIssueIDInTx keeps the row's created_at
// and stamps its updated_at with the moment it runs, so a renamed row was
// updated when its create record was written. An import writes the row its
// file carries, updated_at included, so an imported backlog — a deleted id
// just before it or not — is no candidate, and costs no second pass.
func historyRenameStamped(create journalops.Row) bool {
	next, ok := historySnapshot(create.IssueJSON)
	if !ok {
		return false
	}
	recorded, err := time.Parse(time.RFC3339Nano, create.TS)
	if err != nil {
		return false
	}
	updated, err := time.Parse(time.RFC3339Nano, historyString(next, "updated_at"))
	return err == nil && recorded.Sub(updated).Abs() <= historyRenameStampSlack
}

// historyRenameConfirmed decides whether a stamped create renamed the id prior
// belongs to: the old row's last retained state was created at the same
// instant as the new one, or, with nothing of the old id retained, the new
// row was created well before the record that created it, so it already
// existed.
func historyRenameConfirmed(create journalops.Row, prior []journalops.Row) bool {
	next, ok := historySnapshot(create.IssueJSON)
	if !ok {
		return false
	}
	for i := len(prior) - 1; i >= 0; i-- {
		if last, ok := historySnapshot(prior[i].IssueJSON); ok {
			return bytes.Equal(last["created_at"], next["created_at"]) && len(next["created_at"]) > 0
		}
	}
	created, err := time.Parse(time.RFC3339Nano, historyString(next, "created_at"))
	if err != nil {
		return false
	}
	recorded, err := time.Parse(time.RFC3339Nano, create.TS)
	return err == nil && recorded.Sub(created) > historyRenameAge
}

// historyRenameEdges are the edges a rename removed from the old id as their
// source: the source-less dependency removals of that id after its last
// retained state and before its delete.
func historyRenameEdges(c historyRenameCandidate, prior []journalops.Row, skeletons []historySkeleton) []historyDep {
	var after int64
	for _, row := range prior {
		if row.IssueJSON != "" {
			after = row.Seq
		}
	}
	var edges []historyDep
	for _, sk := range skeletons {
		if sk.op == historyOpDepRemove && sk.issueID == c.from && sk.seq > after && sk.seq < c.create.Seq-1 {
			edges = append(edges, sk.dep)
		}
	}
	return edges
}

// derivedHistory is one id's derived audit history.
type derivedHistory struct {
	// events are chronological (seq order).
	events []*types.Event
	// begun reports that the issue's current life has a retained record;
	// since is that record's ts.
	begun bool
	since string
	// complete reports that the current life's first retained record is the
	// issue's creation, so nothing before it is missing. created reports that
	// a create record opens the current life, with or without the issue's
	// state.
	complete bool
	created  bool
	// deleted reports that the last record is a delete: the issue the
	// getIssue before the read found was deleted while the journal was read.
	deleted bool
	// stateless counts the current life's creates and updates that carry no
	// issue state (written by a journal table without the issue column), whose
	// changes cannot be named.
	stateless int
	// unreadable are the seqs, in the current life or, when no create opens
	// it, before its first record, of records the read could not carry
	// (scanHistoryJournal); any of them may have been the issue's.
	unreadable []int64
}

// deriveHistory rebuilds the audit events local storage records, from one
// issue's journal records in seq order. Each record is compared with the
// snapshot before it:
//
//  1. create: `created` (old and new ""), and a `label_added` per label it
//     carries. A create on an issue whose state is already in hand is an
//     import rewriting the row, and is compared like an update instead; one
//     that renames another id (resolveHistoryRenames) carries that id's
//     history forward and adds `renamed` (old: the old id, new: this one).
//  2. close: `closed`, new = the close reason. Closing a blocked issue
//     journals the derived is_blocked update first, already closed; the close
//     record owns that close, and the update names none.
//  3. update that changes the status: `closed` into closed, `reopened` out of
//     closed, `status_changed` otherwise — new = the changed members. A move
//     into in_progress that arms a lease is a claim (only the claim verbs arm
//     one; a plain update never does): `claimed`, new = {"assignee","status"}.
//  4. update that changes other members: `updated`, new = the changed members.
//  5. labels added or removed: `label_added` / `label_removed`, comment
//     "Added label: L" / "Removed label: L".
//  6. update that arms a lease with status and assignee unchanged — a
//     heartbeat re-arming a hand-doled claim: `lease_rearmed`, new = the
//     assignee.
//  7. update that changes nothing else — the derived is_blocked recompute, a
//     timestamp — nothing; local records no audit row for it.
//  8. comment written as an audit entry: `commented`, comment = its text, and
//     `reopened` first (new = the text) when the record carries the reopen
//     (`bd reopen --reason` journals the comment after the reopen's row
//     write). A reopen is named on whichever record carries the status
//     change, so the order the two are journaled in does not matter.
//  9. structured comment: nothing; it has no audit row.
//  10. dep_add / dep_remove: `dependency_added` "Added dependency: <id>
//     <kind> <target>" / `dependency_removed` "Removed dependency on
//     <target>". A removal recorded without the source's state (the source
//     was being deleted or renamed) records nothing.
//  11. delete: the history so far is gone, as local deletes the issue's audit
//     rows.
//
// In 3 and 4, old = the previous snapshot's value of each member new names,
// null where it had none: the pre-image a local update-shaped event records
// (issueops.ChangedFieldsPreImage).
//
// Bookkeeping members are never compared: updated_at, created_at, is_blocked,
// started_at, closed_at, close_reason, closed_by_session, the lease members
// (lease_expires_at, heartbeat_at, lease_granted_node), arrival_seq, and the
// persistence members (ephemeral, no_history, storage_class), which a
// persistence move (`bd update --persistent`) rewrites without an audit row.
// Labels are compared as a set (rule 5). An update recorded before any state
// of the issue is in hand (its creation outside the retained window) is a
// baseline: it names nothing, since nothing can be compared with it.
//
// WHERE A CHANGE CANNOT BE SEEN, NOTHING IS NAMED ACROSS IT. A record the read
// could not carry (historyOpUnreadable) or a create or update without the
// issue's state (an old journal table) may hold a change of this issue; the
// next record that carries state is then a baseline, as the first one is, so
// the change is left unnamed rather than credited to the record after it
// with that record's actor and time. Both are counted for the notes.
//
// Every event carries its record's actor and its record's ts truncated to the
// second, and an id "<seq>.<n>": the record's seq and the event's place among
// that record's events.
func deriveHistory(id string, rows []journalops.Row, renames map[int64]*historyRename) derivedHistory {
	w := &historyWalk{id: id, renames: renames, closedByUpdate: -1}
	for _, row := range rows {
		w.apply(row)
	}
	return derivedHistory{events: w.events, begun: w.begun, since: w.since, complete: w.complete, created: w.created,
		deleted: w.deleted, stateless: w.stateless, unreadable: w.unreadable}
}

// historyWalk is deriveHistory's state.
type historyWalk struct {
	id      string
	renames map[int64]*historyRename

	events []*types.Event
	// snap is the issue's state as of the last record that carried one, and
	// live reports that there is one in the current life.
	snap map[string]json.RawMessage
	live bool

	begun    bool
	since    string
	complete bool
	created  bool

	// gapped reports that a change of the issue may have gone unseen since
	// snap (an unreadable or a stateless record): the next record that carries
	// state is a baseline.
	gapped bool
	// deleted, stateless and unreadable are derivedHistory's.
	deleted    bool
	stateless  int
	unreadable []int64

	// wisp reports that the record being applied leaves the issue in the
	// wisps plane, whose audit table stores "" for a value it does not set.
	wisp bool

	// pending are a rename's re-added edges, consumed by the dep_add records
	// that follow its create.
	pending []historyDep

	// closedByUpdate is the index of a `closed` an update record named, until
	// the next record shows whether a close op owns it (see apply).
	closedByUpdate int

	ordinalSeq int64
	ordinal    int
}

// apply folds one record into the history.
func (w *historyWalk) apply(row journalops.Row) {
	if row.Op != historyOpDepAdd {
		w.pending = nil
	}
	// A CLOSE OP OWNS THE CLOSE ITS TRANSACTION JOURNALED FIRST. Closing an
	// issue that was blocked settles its is_blocked in the same transaction,
	// and that derived update is journaled before the close record, already
	// carrying status=closed. Named on its own it would be a second, update-
	// shaped `closed`; the close record that follows names the close the way
	// local does (new = the reason), so the update's is withdrawn. A close
	// record can only follow a closed row inside the transaction that closed
	// it: closing a closed issue writes nothing.
	if w.closedByUpdate >= 0 && row.Op == historyOpClose && historyString(w.snap, "status") == string(types.StatusClosed) {
		w.events = slices.Delete(w.events, w.closedByUpdate, w.closedByUpdate+1)
	}
	w.closedByUpdate = -1
	w.deleted = false
	next, hasState := historySnapshot(row.IssueJSON)
	if hasState {
		w.wisp = historyWispPlane(next)
	} else {
		w.wisp = historyWispPlane(w.snap)
	}
	// comparable reports that next can be compared with the snapshot in hand:
	// there is one, and no unseen change lies between them.
	comparable := w.live && !w.gapped
	switch row.Op {
	case historyOpUnreadable:
		w.unreadable = append(w.unreadable, row.Seq)
		w.gapped = w.live
		return
	case historyOpDelete:
		*w = historyWalk{id: w.id, renames: w.renames, closedByUpdate: -1, deleted: true}
		return
	case historyOpCreate:
		if !hasState {
			if !w.begun && !w.created {
				w.opened()
			}
			w.statelessRecord()
			return
		}
		switch rename := w.renames[row.Seq]; {
		case w.live:
			// An import rewriting a row already in hand: compared, never a
			// second `created` (a baseline when a change lies unseen between).
			if comparable {
				w.compare(row, next)
			}
		case rename != nil:
			w.splice(row, rename)
		default:
			w.begin(row, true)
			w.emit(row, types.EventCreated, historyPtr(""), historyPtr(""), nil)
			for _, label := range historyLabels(next) {
				w.emit(row, types.EventLabelAdded, nil, nil, historyPtr("Added label: "+label))
			}
		}
	case historyOpUpdate:
		if !hasState {
			w.statelessRecord()
			return
		}
		w.begin(row, false)
		if comparable {
			w.compare(row, next)
		}
	case historyOpClose:
		w.begin(row, false)
		w.emit(row, types.EventClosed, historyPtr(""), historyPtr(historyString(next, "close_reason")), nil)
	case historyOpComment:
		var comment struct {
			Text   string `json:"text"`
			Source string `json:"source"`
		}
		_ = json.Unmarshal([]byte(row.CommentJSON), &comment)
		w.begin(row, false)
		if comment.Source == "audit" {
			if comparable && hasState && historyString(w.snap, "status") != historyString(next, "status") {
				w.emit(row, types.EventReopened, historyPtr(""), historyPtr(comment.Text), nil)
			}
			w.emit(row, types.EventCommented, nil, nil, historyPtr(comment.Text))
		}
	case historyOpDepAdd:
		dep := historyDepOf(row.DepJSON)
		w.begin(row, false)
		if !w.consumePending(dep) {
			w.emit(row, types.EventDependencyAdded, historyPtr(""),
				historyPtr(fmt.Sprintf("Added dependency: %s %s %s", w.id, dep.Kind, dep.Target)), nil)
		}
	case historyOpDepRemove:
		if !hasState {
			return
		}
		w.begin(row, false)
		w.emit(row, types.EventDependencyRemoved, historyPtr(""), historyPtr("Removed dependency on "+historyDepOf(row.DepJSON).Target), nil)
	default:
		// An op this client does not know names nothing it can name.
		return
	}
	if hasState {
		w.snap, w.live, w.gapped = next, true, false
	}
}

// statelessRecord counts a create or update that carries no issue state: its
// change cannot be named, nor compared across.
func (w *historyWalk) statelessRecord() {
	w.stateless++
	w.gapped = w.live
}

// begin marks the first record of the issue's current life.
func (w *historyWalk) begin(row journalops.Row, creation bool) {
	if !w.begun {
		w.begun, w.since, w.complete = true, row.TS, creation
		if creation && !w.created {
			w.opened()
		}
	}
}

// opened marks that a create opens the current life: a record the read could
// not carry before it cannot be this issue's.
func (w *historyWalk) opened() {
	w.created = true
	w.unreadable = nil
}

// compare names what changed between the snapshot in hand and next (rules 3
// to 7).
func (w *historyWalk) compare(row journalops.Row, next map[string]json.RawMessage) {
	prev := w.snap
	oldStatus, newStatus := historyString(prev, "status"), historyString(next, "status")
	oldAssignee, newAssignee := historyString(prev, "assignee"), historyString(next, "assignee")
	_, hadLease := prev["heartbeat_at"]
	_, hasLease := next["heartbeat_at"]
	changed := historyChangedMembers(prev, next)
	if oldStatus != newStatus && newStatus == string(types.StatusClosed) {
		// The one bookkeeping member a closing update names: a session it was
		// given (`bd update --status closed` in an agent session). The close
		// defaults only ever clear it.
		if session := historyString(next, "closed_by_session"); session != "" && session != historyString(prev, "closed_by_session") {
			changed["closed_by_session"] = next["closed_by_session"]
		}
	}
	before := historyPtr(historyPreImage(prev, changed))
	switch {
	case oldStatus != newStatus && newStatus == string(types.StatusInProgress) && hasLease:
		claim := map[string]json.RawMessage{}
		claim["assignee"], _ = json.Marshal(newAssignee)
		claim["status"], _ = json.Marshal(string(types.StatusInProgress))
		w.emit(row, types.EventClaimed, historyPtr(historyPreImage(prev, claim)), historyPtr(historyMembersJSON(claim)), nil)
	case oldStatus != newStatus:
		eventType := types.EventStatusChanged
		switch {
		case newStatus == string(types.StatusClosed):
			eventType = types.EventClosed
		case oldStatus == string(types.StatusClosed):
			eventType = types.EventReopened
		}
		w.emit(row, eventType, before, historyPtr(historyMembersJSON(changed)), nil)
		if eventType == types.EventClosed {
			w.closedByUpdate = len(w.events) - 1
		}
	case len(changed) > 0:
		w.emit(row, types.EventUpdated, before, historyPtr(historyMembersJSON(changed)), nil)
	case !hadLease && hasLease && oldAssignee == newAssignee:
		w.emit(row, types.EventLeaseRearmed, historyPtr(""), historyPtr(row.Actor), nil)
	}
	oldLabels, newLabels := historyLabels(prev), historyLabels(next)
	for _, label := range newLabels {
		if !slices.Contains(oldLabels, label) {
			w.emit(row, types.EventLabelAdded, nil, nil, historyPtr("Added label: "+label))
		}
	}
	for _, label := range oldLabels {
		if !slices.Contains(newLabels, label) {
			w.emit(row, types.EventLabelRemoved, nil, nil, historyPtr("Removed label: "+label))
		}
	}
}

// splice carries a renamed id's history forward onto this one (rule 1).
func (w *historyWalk) splice(row journalops.Row, rename *historyRename) {
	for _, event := range rename.prior.events {
		carried := *event
		carried.IssueID = w.id
		w.events = append(w.events, &carried)
	}
	if !w.begun {
		w.begun, w.complete, w.created, w.since = true, rename.prior.complete, rename.prior.created, rename.prior.since
		if !rename.prior.begun {
			w.since = row.TS
		}
	}
	// What the old id's history could not see is this one's too. The old id's
	// pass read the same seqs below this record, so its list replaces this
	// one's when it has records.
	w.stateless += rename.prior.stateless
	if rename.prior.begun || rename.prior.created {
		w.unreadable = slices.Clone(rename.prior.unreadable)
	}
	w.emit(row, historyEventRenamed, historyPtr(rename.from), historyPtr(w.id), nil)
	w.pending = slices.Clone(rename.edges)
}

// consumePending reports whether dep is one of a rename's re-added edges,
// consuming it.
func (w *historyWalk) consumePending(dep historyDep) bool {
	for i, edge := range w.pending {
		if edge == dep {
			w.pending = slices.Delete(w.pending, i, i+1)
			return true
		}
	}
	return false
}

// emit appends one event for row.
func (w *historyWalk) emit(row journalops.Row, eventType types.EventType, oldValue, newValue, comment *string) {
	if row.Seq != w.ordinalSeq {
		w.ordinalSeq, w.ordinal = row.Seq, 0
	}
	w.ordinal++
	if w.wisp {
		// A wisp's audit rows live in wisp_events, whose value columns
		// default '' where events' default NULL, so a local history of a
		// wisp prints "" for the values an event does not set
		// (issueops.normalizeAuxEvent); a promotion copies them as they are.
		for _, value := range []**string{&oldValue, &newValue, &comment} {
			if *value == nil {
				*value = historyPtr("")
			}
		}
	}
	w.events = append(w.events, &types.Event{
		ID:        fmt.Sprintf("%d.%d", row.Seq, w.ordinal),
		IssueID:   w.id,
		EventType: eventType,
		Actor:     row.Actor,
		OldValue:  oldValue,
		NewValue:  newValue,
		Comment:   comment,
		CreatedAt: historyEventTime(row.TS),
	})
}

// historyBookkeeping are the snapshot members a change is never named for.
// The persistence members are among them because a persistence move
// (issueops.MoveIssuePersistenceInTx, behind `bd update --persistent` and
// `--ephemeral`) journals an update and writes no audit row.
var historyBookkeeping = map[string]bool{
	"updated_at": true, "created_at": true, "is_blocked": true, "started_at": true,
	"closed_at": true, "close_reason": true, "closed_by_session": true,
	"lease_expires_at": true, "heartbeat_at": true, "lease_granted_node": true,
	"arrival_seq": true, "labels": true, "dependencies": true, "comments": true,
	"ephemeral": true, "no_history": true, "storage_class": true,
}

// historyNullable are the members a local update clears to null rather than
// to an empty value.
var historyNullable = map[string]bool{
	"due_at": true, "defer_until": true, "estimated_minutes": true, "external_ref": true,
	"compacted_at": true, "compacted_at_commit": true,
}

// historyChangedMembers returns the non-bookkeeping members whose value
// differs between prev and next. A member next no longer carries (the
// snapshot omits empty values) is reported cleared: null for the members a
// local update clears to null, the empty value of its prior kind otherwise.
func historyChangedMembers(prev, next map[string]json.RawMessage) map[string]json.RawMessage {
	changed := map[string]json.RawMessage{}
	for member, value := range next {
		if historyBookkeeping[member] {
			continue
		}
		if old, ok := prev[member]; !ok || !bytes.Equal(old, value) {
			changed[member] = value
		}
	}
	for member, old := range prev {
		if _, ok := next[member]; ok || historyBookkeeping[member] {
			continue
		}
		changed[member] = historyCleared(member, old)
	}
	return changed
}

// historyCleared is the value a cleared member reads as.
func historyCleared(member string, old json.RawMessage) json.RawMessage {
	if historyNullable[member] {
		return json.RawMessage("null")
	}
	switch first := bytes.TrimSpace(old); {
	case len(first) == 0:
		return json.RawMessage("null")
	case first[0] == '"':
		return json.RawMessage(`""`)
	case first[0] == '[':
		return json.RawMessage("[]")
	case first[0] == '{':
		return json.RawMessage("{}")
	case first[0] == 't' || first[0] == 'f':
		return json.RawMessage("false")
	case first[0] == 'n':
		return json.RawMessage("null")
	default:
		return json.RawMessage("0")
	}
}

// historyPreImage is prev's value of each member in members, null where prev
// has none, encoded as historyMembersJSON does.
func historyPreImage(prev, members map[string]json.RawMessage) string {
	pre := make(map[string]json.RawMessage, len(members))
	for member := range members {
		if value, ok := prev[member]; ok {
			pre[member] = value
		} else {
			pre[member] = json.RawMessage("null")
		}
	}
	return historyMembersJSON(pre)
}

// historyMembersJSON encodes changed members as one object, keys sorted, the
// way a local update's change set is encoded.
func historyMembersJSON(members map[string]json.RawMessage) string {
	encoded, err := json.Marshal(members)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// historySnapshot decodes a record's issue payload; ok is false for the
// literal null a delete carries, an absent payload, or one that is not an
// object.
func historySnapshot(raw string) (map[string]json.RawMessage, bool) {
	if raw == "" || raw == "null" {
		return nil, false
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &members); err != nil || members == nil {
		return nil, false
	}
	return members, true
}

// historyWispPlane reports whether a snapshot is of a row in the wisps plane:
// ephemeral or no-history (types.NormalizePersistenceMode's rule).
func historyWispPlane(members map[string]json.RawMessage) bool {
	var ephemeral, noHistory bool
	if raw, ok := members["ephemeral"]; ok {
		_ = json.Unmarshal(raw, &ephemeral)
	}
	if raw, ok := members["no_history"]; ok {
		_ = json.Unmarshal(raw, &noHistory)
	}
	return ephemeral || noHistory
}

// historyString reads a string member, "" when it is absent or not a string.
func historyString(members map[string]json.RawMessage, member string) string {
	var value string
	if raw, ok := members[member]; ok {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

// historyLabels reads the label set a snapshot carries.
func historyLabels(members map[string]json.RawMessage) []string {
	var labels []string
	if raw, ok := members["labels"]; ok {
		_ = json.Unmarshal(raw, &labels)
	}
	return labels
}

// historyDepOf decodes a dependency record's edge.
func historyDepOf(raw string) historyDep {
	var dep historyDep
	_ = json.Unmarshal([]byte(raw), &dep)
	return dep
}

// historyEventTime is a record's ts at whole seconds, the resolution a local
// audit row's created_at has.
func historyEventTime(ts string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC().Truncate(time.Second)
}

func historyPtr(s string) *string { return &s }

// historyNewestFirst orders events newest first, by seq rather than by
// created_at: two events in one second keep the order they were committed
// in, which a local read at second resolution does not promise. limit keeps
// the newest limit events, as a local read's LIMIT does.
func historyNewestFirst(events []*types.Event, limit int) []*types.Event {
	if len(events) == 0 {
		return nil
	}
	out := make([]*types.Event, 0, len(events))
	for i := len(events) - 1; i >= 0; i-- {
		out = append(out, events[i])
	}
	if limit > 0 && limit < len(out) {
		out = out[:limit]
	}
	return out
}

// historyNotesKey carries the writer a history's notes go to. It is a
// context value rather than a Store field so a test can capture the notes
// without sharing a writer across parallel cases.
type historyNotesKey struct{}

// WithHistoryNotes returns ctx with the notes IterEvents writes about a
// history it could not read whole (historyNotes) sent to out, one line each.
// Without it the notes are dropped: this package never picks a stream for
// them. cmd/bd installs stderr for `bd history --events`, unless --quiet.
func WithHistoryNotes(ctx context.Context, out io.Writer) context.Context {
	return context.WithValue(ctx, historyNotesKey{}, out)
}

// writeHistoryNotes writes notes to the writer ctx carries, if any.
func writeHistoryNotes(ctx context.Context, notes []string) {
	out, ok := ctx.Value(historyNotesKey{}).(io.Writer)
	if !ok || out == nil {
		return
	}
	for _, note := range notes {
		_, _ = fmt.Fprintln(out, note)
	}
}

// historyNoteLead opens every note: what the history over HTTP is.
const historyNoteLead = "Note: bd history --events over HTTP is derived from the project's events journal"

// historyNotes are what a caller should tell the user about a history that is
// not whole: the issue exists, and the journal holds none of its records,
// does not reach back to its creation, holds records of it without the issue's
// state, or holds records the read could not carry. stdout keeps the local
// shape (a JSON array, or null), so a script reading it is unaffected. A
// history whose last record deletes the issue (the delete raced the read)
// prints null like any deleted id, with no note.
func historyNotes(id string, h derivedHistory) []string {
	if h.deleted {
		return nil
	}
	name := historyPrintable(id)
	var notes []string
	switch {
	case h.stateless == 1:
		notes = append(notes, fmt.Sprintf("%s, and one of its records of %s carries no issue state (an older journal table wrote it), "+
			"so the change it records is not shown.", historyNoteLead, name))
	case h.stateless > 1:
		notes = append(notes, fmt.Sprintf("%s, and %d of its records of %s carry no issue state (an older journal table wrote them), "+
			"so the changes they record are not shown.", historyNoteLead, h.stateless, name))
	}
	switch {
	case h.complete || h.created:
	case h.begun:
		since := h.since
		if t := historyEventTime(since); !t.IsZero() {
			since = t.Format(time.RFC3339)
		}
		notes = append(notes, fmt.Sprintf("%s, which does not reach back to the creation of %s; events before %s are not shown.",
			historyNoteLead, name, historyPrintable(since)))
	case h.stateless == 0:
		notes = append(notes, fmt.Sprintf("%s, which holds no records of %s (they are older than its retention window, "+
			"or predate the journal); no events are shown.", historyNoteLead, name))
	}
	switch unreadable := slices.Compact(slices.Sorted(slices.Values(h.unreadable))); len(unreadable) {
	case 0:
	case 1:
		notes = append(notes, fmt.Sprintf("%s, and its record at seq %d is larger than the response cap on its own, "+
			"so it could not be read; any change of %s it records is not shown.", historyNoteLead, unreadable[0], name))
	default:
		seqs := make([]string, len(unreadable))
		for i, seq := range unreadable {
			seqs[i] = strconv.FormatInt(seq, 10)
		}
		notes = append(notes, fmt.Sprintf("%s, and %d of its records (seq %s) are each larger than the response cap on its own, "+
			"so they could not be read; any change of %s they record is not shown.", historyNoteLead, len(unreadable), strings.Join(seqs, ", "), name))
	}
	return notes
}

// historyPrintable drops control characters from text bound for a terminal.
func historyPrintable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
