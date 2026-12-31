// Package issueops provides shared transaction-scoped SQL operations for
// issue creation and management. Both DoltStore and EmbeddedDoltStore call
// into these functions, passing their own *sql.Tx obtained through their
// respective connection lifecycle patterns.
package issueops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/idgen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// IsWisp returns true if the issue should be routed to the wisps table.
// Routes based on flags only — not the ID pattern. The "-wisp-" ID prefix is
// a naming convention for generated wisp IDs, but promoted wisps keep their
// ID while moving to the issues table (Ephemeral=false). Routing on the ID
// would send promoted wisps back to the wisps table on re-insert.
//
// WispPlaneOverride, when set, wins over the flags. Import sets it from the
// export stream's explicit "wisp" plane marker: a record carrying
// no_history=true but NO marker is a promoted no-history wisp — a durable
// issues-table row whose stray flag must not re-plane it into the wisps
// table on re-insert, which is how export→import→export silently dropped
// such rows' relations (bd-r9uce).
func IsWisp(issue *types.Issue) bool {
	if issue.WispPlaneOverride != nil {
		return *issue.WispPlaneOverride
	}
	return issue.Ephemeral || issue.NoHistory
}

// TableRouting returns the issue and event table names for an issue,
// routing ephemeral issues to the wisps tables.
func TableRouting(issue *types.Issue) (issueTable, eventTable string) {
	if IsWisp(issue) {
		return "wisps", "wisp_events"
	}
	return "issues", "events"
}

// issueUpsertColumns are the columns rewritten by the issue UPSERT's
// ON DUPLICATE KEY UPDATE clause. updated_at is deliberately last: the
// stale-guarded variant compares VALUES(updated_at) against the stored
// updated_at in every assignment, and ON DUPLICATE KEY UPDATE assignments are
// evaluated in order, so the comparison column must not be reassigned until
// all other columns have been decided.
//
// Leases are NOT issues columns (bd-lrgn1): they live in the ephemeral
// leases table and are restored by RestoreLeaseOnImportInTx, which enforces
// the never-clobber-a-live-local-lease rule (protocol L1.2: lease fields MUST
// round-trip the JSONL interchange, wy-urlct). row_lock rides along because
// any write that can change status/assignee must rewrite it to collide with a
// concurrent reclaim/close on the same row (see freshRowLock in lease.go).
//
// The columns only an import rewrites are in issueImportUpsertColumns.
// source_system stays out of both: it is the identity a tracker pull records
// once (gitlab's LocalIdentityKey survives a project rename by it), and a row
// that omits the key would otherwise clear it (GH#8891).
//
// arrival_seq must NEVER join this list or issueInsertSQL's column list: it is
// written by the journal's create seam alone (stampArrivalSeqInTx), and leaving
// it out of every generic insert/upsert is what keeps a caller-supplied value —
// from the Go struct, an HTTP import or a JSONL import — from ever being stored,
// and what clears it on a row moved between planes.
// TestIssueInsertAndUpsertColumnsExcludeArrivalSeq holds it.
var issueUpsertColumns = []string{
	"content_hash", "title", "description", "design", "acceptance_criteria",
	"notes", "status", "priority", "issue_type", "assignee",
	"estimated_minutes", "started_at", "closed_at", "external_ref",
	"source_repo", "close_reason", "closed_by_session", "metadata",
	"row_lock", "updated_at",
}

// issueImportUpsertColumns is the list for a write that asks for
// BatchCreateOptions.RewriteSchedulingFields. The added columns go first, so
// updated_at stays last. upsertImportRow decides the values an existing row
// gets in them.
var issueImportUpsertColumns = append([]string{"due_at", "defer_until", "spec_id", "pinned"}, issueUpsertColumns...)

// issueUpsertAssignments renders the ON DUPLICATE KEY UPDATE clause, over the
// columns opts.RewriteSchedulingFields selects. With opts.RejectStaleUpserts,
// each assignment keeps the stored value unless the incoming row is strictly
// newer (VALUES(updated_at) > updated_at) — the transactional import stale
// guard (bd-pkim8). Strictly-older AND
// equal-timestamp rows keep every stored column: updated_at is DATETIME with
// second granularity, so two distinct updates in the same second tie, and an
// incoming tie row with an empty field (e.g. notes) must not wipe the
// populated local value (bd-hj85c). Re-importing an identical snapshot stays
// idempotent either way — the rewrite would have written identical values.
// Tie rows are deliberately NOT short-circuited by the staleRejected
// pre-check in InsertIssueIfNew, so their aux data (labels/comments/deps,
// which never bump updated_at) still merges additively.
func issueUpsertAssignments(table string, opts storage.BatchCreateOptions) string {
	columns := issueUpsertColumns
	if opts.RewriteSchedulingFields {
		columns = issueImportUpsertColumns
	}
	assignments := make([]string, 0, len(columns))
	for _, col := range columns {
		if opts.RejectStaleUpserts {
			// Qualify existing-row references with the table name so the target value
			// remains unambiguous after the SQLite upsert translation. VALUES(...) is
			// the incoming row in the canonical Dolt/MySQL-dialect statement.
			assignments = append(assignments,
				fmt.Sprintf("%s = IF(VALUES(updated_at) > %s.updated_at, VALUES(%s), %s.%s)", col, table, col, table, col))
		} else {
			assignments = append(assignments, fmt.Sprintf("%s = VALUES(%s)", col, col))
		}
	}
	return strings.Join(assignments, ",\n\t\t\t")
}

// ResolveImportRow returns the row an import stores when incoming wins over
// stored: incoming, except that a scheduling field it leaves empty without
// carrying the key (types.ImportKeys) keeps the stored value. content_hash is
// recomputed when a kept value is part of it, so it describes the stored row.
// Neither argument is modified.
func ResolveImportRow(stored, incoming *types.Issue) *types.Issue {
	row, keys := *incoming, incoming.ImportKeys
	if row.DueAt == nil && !keys.DueAt {
		row.DueAt = stored.DueAt
	}
	if row.DeferUntil == nil && !keys.DeferUntil {
		row.DeferUntil = stored.DeferUntil
	}
	if row.SpecID == "" && !keys.SpecID {
		row.SpecID = stored.SpecID
	}
	if !row.Pinned && !keys.Pinned {
		row.Pinned = stored.Pinned
	}
	if row.SpecID != incoming.SpecID || row.Pinned != incoming.Pinned {
		row.ContentHash = row.ComputeContentHash()
	}
	return &row
}

// FillTiedImportRow returns stored with each empty scheduling field filled from
// a non-empty one on incoming, and the names of the columns it filled. It is
// what an import applies when both rows have the same updated_at: a bd older
// than GH#8891 advanced updated_at while dropping these values, and importing
// the same file again must be able to put them back. It never overwrites a
// value, never clears one and never touches another column.
//
// An empty stored value (false, for pinned) does not say whether it was dropped
// or cleared, so a fill can undo a clear made in the same second as incoming's
// update. The caller reports every fill, so that stays visible.
func FillTiedImportRow(stored, incoming *types.Issue) (*types.Issue, []string) {
	row := *stored
	var filled []string
	if row.DueAt == nil && incoming.DueAt != nil {
		row.DueAt = incoming.DueAt
		filled = append(filled, "due_at")
	}
	if row.DeferUntil == nil && incoming.DeferUntil != nil {
		row.DeferUntil = incoming.DeferUntil
		filled = append(filled, "defer_until")
	}
	if row.SpecID == "" && incoming.SpecID != "" {
		row.SpecID = incoming.SpecID
		filled = append(filled, "spec_id")
	}
	if !row.Pinned && incoming.Pinned {
		row.Pinned = true
		filled = append(filled, "pinned")
	}
	if row.SpecID != stored.SpecID || row.Pinned != stored.Pinned {
		row.ContentHash = row.ComputeContentHash()
	}
	return &row, filled
}

// upsertImportRow writes an import row over the existing row with its id,
// applying ResolveImportRow or, on an equal timestamp, FillTiedImportRow. The
// caller has already rejected a row older than the stored one.
func upsertImportRow(ctx context.Context, tx DBTX, table string, issue *types.Issue, opts storage.BatchCreateOptions) error {
	keys := issue.ImportKeys
	mayKeep := (issue.DueAt == nil && !keys.DueAt) || (issue.DeferUntil == nil && !keys.DeferUntil) ||
		(issue.SpecID == "" && !keys.SpecID) || (!issue.Pinned && !keys.Pinned)
	mayFill := opts.RejectStaleUpserts &&
		(issue.DueAt != nil || issue.DeferUntil != nil || issue.SpecID != "" || issue.Pinned)
	if !mayKeep && !mayFill {
		return insertIssueIntoTable(ctx, tx, table, issue, opts)
	}
	stored, err := getIssueRowInTx(ctx, tx, table, issue.ID)
	if err != nil {
		return fmt.Errorf("read stored issue: %w", err)
	}
	// updated_at is DATETIME(0): compare the incoming one as it is stored.
	if opts.RejectStaleUpserts && issue.UpdatedAt.Round(time.Second).Equal(stored.UpdatedAt) {
		if row, filled := FillTiedImportRow(stored, issue); len(filled) > 0 {
			return fillImportColumns(ctx, tx, table, row, filled)
		}
	}
	return insertIssueIntoTable(ctx, tx, table, ResolveImportRow(stored, issue), opts)
}

// fillImportColumns writes only the filled columns of row, an existing issue,
// with the content_hash and row_lock that go with them. updated_at is assigned
// its own stored value because the column is ON UPDATE CURRENT_TIMESTAMP: a
// fill restores a value that belongs to that timestamp and is not a new edit.
func fillImportColumns(ctx context.Context, tx DBTX, table string, row *types.Issue, filled []string) error {
	var assignments []string
	for _, col := range append(slices.Clone(filled), "content_hash", "row_lock", "updated_at") {
		assignments = append(assignments, fmt.Sprintf("%s = VALUES(%s)", col, col))
	}
	return executeIssueInsert(ctx, tx, table, row, "ON DUPLICATE KEY UPDATE\n\t\t\t"+strings.Join(assignments, ",\n\t\t\t"))
}

// InsertIssueIntoTable inserts an issue into the specified table ("issues" or "wisps"),
// using ON DUPLICATE KEY UPDATE to handle pre-existing records gracefully.
func InsertIssueIntoTable(ctx context.Context, tx DBTX, table string, issue *types.Issue) error {
	return insertIssueIntoTable(ctx, tx, table, issue, storage.BatchCreateOptions{})
}

//nolint:gosec // G201: table is a hardcoded constant ("issues" or "wisps")
func insertIssueIntoTable(ctx context.Context, tx DBTX, table string, issue *types.Issue, opts storage.BatchCreateOptions) error {
	return executeIssueInsert(ctx, tx, table, issue, "ON DUPLICATE KEY UPDATE\n\t\t\t"+issueUpsertAssignments(table, opts))
}

//nolint:gosec // G201: table is a hardcoded constant ("issues" or "wisps")
func insertIssueCreateOnly(ctx context.Context, tx DBTX, table string, issue *types.Issue) error {
	return executeIssueInsert(ctx, tx, table, issue, "")
}

// issueInsertSQL renders the issue-row INSERT for rows VALUES tuples followed
// by suffix (an ON DUPLICATE KEY UPDATE clause, or ""). Single-row and
// multi-row writes share it, so their column list cannot drift.
//
//nolint:gosec // G201: table is a hardcoded constant ("issues" or "wisps")
func issueInsertSQL(table string, rows int, suffix string) string {
	tuples := make([]string, rows)
	for i := range tuples {
		tuples[i] = issueInsertRow
	}
	return fmt.Sprintf(`
		INSERT INTO %s (
			id, content_hash, title, description, design, acceptance_criteria, notes,
			status, priority, issue_type, assignee, estimated_minutes,
			created_at, created_by, owner, updated_at, started_at, closed_at, external_ref, spec_id,
			compaction_level, compacted_at, compacted_at_commit, original_size,
			sender, ephemeral, no_history, wisp_type, pinned, is_template,
			mol_type, work_type, source_system, source_repo, close_reason, closed_by_session,
			event_kind, actor, target, payload,
			await_type, await_id, timeout_ns, waiters,
			due_at, defer_until, metadata,
			row_lock, storage_class
		) VALUES %s
		%s
	`, table, strings.Join(tuples, ", "), suffix)
}

// issueInsertRow is one VALUES tuple for issueInsertSQL's column list.
const issueInsertRow = `(
			?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?,
			?, ?
		)`

// issueInsertArgs binds issue to issueInsertRow. row_lock is minted fresh
// per row (freshRowLock), as every issues/wisps content write must.
func issueInsertArgs(issue *types.Issue) []any {
	return []any{
		issue.ID, issue.ContentHash, issue.Title, issue.Description, issue.Design, issue.AcceptanceCriteria, issue.Notes,
		issue.Status, issue.Priority, issue.IssueType, NullString(issue.Assignee), NullInt(issue.EstimatedMinutes),
		issue.CreatedAt, issue.CreatedBy, issue.Owner, issue.UpdatedAt, issue.StartedAt, issue.ClosedAt, NullStringPtr(issue.ExternalRef), issue.SpecID,
		issue.CompactionLevel, issue.CompactedAt, NullStringPtr(issue.CompactedAtCommit), NullIntVal(issue.OriginalSize),
		issue.Sender, issue.Ephemeral, issue.NoHistory, issue.WispType, issue.Pinned, issue.IsTemplate,
		issue.MolType, issue.WorkType, issue.SourceSystem, issue.SourceRepo, issue.CloseReason, issue.ClosedBySession,
		issue.EventKind, issue.Actor, issue.Target, issue.Payload,
		issue.AwaitType, issue.AwaitID, issue.Timeout.Nanoseconds(), FormatJSONStringArray(issue.Waiters),
		issue.DueAt, issue.DeferUntil, JSONMetadata(issue.Metadata),
		freshRowLock(), NullString(string(issue.StorageClass.Normalize())),
	}
}

//nolint:gosec // G201: table is a hardcoded constant ("issues" or "wisps")
func executeIssueInsert(ctx context.Context, tx DBTX, table string, issue *types.Issue, suffix string) error {
	_, err := tx.ExecContext(ctx, issueInsertSQL(table, 1, suffix), issueInsertArgs(issue)...)
	if err != nil {
		return fmt.Errorf("insert issue into %s: %w", table, err)
	}
	return nil
}

// issueInsertRowsPerStatement and issueInsertBytesPerStatement bound a
// multi-row issue INSERT. The row cap keeps a statement far below the
// 65535-placeholder protocol limit (49 bound columns per row); the byte budget
// keeps rows with long text (description and notes are LONGTEXT) from
// building a statement that a lowered max_allowed_packet or a server read
// timeout would refuse where the single-row inserts would not.
const (
	issueInsertRowsPerStatement  = 100
	issueInsertBytesPerStatement = 16 << 20
)

// issueInsertRowBytes estimates the bytes issue binds into an INSERT: its
// free-text and JSON columns plus a fixed allowance for the rest.
func issueInsertRowBytes(issue *types.Issue) int {
	n := 1024 + len(issue.Title) + len(issue.Description) + len(issue.Design) +
		len(issue.AcceptanceCriteria) + len(issue.Notes) + len(issue.Metadata) +
		len(issue.Payload) + len(issue.CloseReason) + len(issue.Target)
	for _, w := range issue.Waiters {
		n += len(w) + 3
	}
	return n
}

// issueInsertChunks splits issues into consecutive statement-sized runs: at
// most issueInsertRowsPerStatement rows, and no more than
// issueInsertBytesPerStatement estimated bytes unless a single row alone
// exceeds it.
func issueInsertChunks(issues []*types.Issue) [][]*types.Issue {
	var chunks [][]*types.Issue
	start, bytes := 0, 0
	for i, issue := range issues {
		rowBytes := issueInsertRowBytes(issue)
		if i > start && (i-start >= issueInsertRowsPerStatement || bytes+rowBytes > issueInsertBytesPerStatement) {
			chunks = append(chunks, issues[start:i])
			start, bytes = i, 0
		}
		bytes += rowBytes
	}
	if start < len(issues) {
		chunks = append(chunks, issues[start:])
	}
	return chunks
}

// insertIssueRowsIntoTable writes issues into table with multi-row INSERTs
// carrying the same ON DUPLICATE KEY UPDATE clause insertIssueIntoTable uses,
// so each row lands exactly as its single-row insert would have.
//
// A multi-row statement that fails writes none of its rows (statements are
// atomic), so its rows are replayed one at a time: the first row that cannot
// be written fails the batch with the per-row path's own error, and when every
// row can be written the batch simply continues, as the per-row path would
// have.
//
//nolint:gosec // G201: table is a hardcoded constant ("issues" or "wisps")
func insertIssueRowsIntoTable(ctx context.Context, tx DBTX, table string, issues []*types.Issue, opts storage.BatchCreateOptions) error {
	suffix := "ON DUPLICATE KEY UPDATE\n\t\t\t" + issueUpsertAssignments(table, opts)
	for _, chunk := range issueInsertChunks(issues) {
		args := make([]any, 0, len(chunk)*49)
		for _, issue := range chunk {
			args = append(args, issueInsertArgs(issue)...)
		}
		if _, err := tx.ExecContext(ctx, issueInsertSQL(table, len(chunk), suffix), args...); err == nil {
			continue
		}
		for _, issue := range chunk {
			if err := insertIssueIntoTable(ctx, tx, table, issue, opts); err != nil {
				return fmt.Errorf("failed to insert issue %s: %w", issue.ID, err)
			}
		}
	}
	return nil
}

// RecordEventInTable records an event in the specified events table.
func RecordEventInTable(ctx context.Context, tx DBTX, table, issueID string, eventType types.EventType, actor, newValue string) error {
	return InsertDerivedEvent(ctx, tx, table, AuxEvent{
		IssueID:   issueID,
		EventType: eventType,
		Actor:     actor,
		OldValue:  str(""),
		NewValue:  str(newValue),
	})
}

// maxCounterSkips bounds how many held counter values one counter-mode create
// walks past one probe at a time. A counter that lags a longer run of
// explicit, imported or retired ids skips the rest of the run in one read
// (AdvanceCounterPastHeldIDsTx) and walks on, at most this many again, before
// giving up with an error rather than looping.
const maxCounterSkips = 1000

// GenerateIssueIDInTable generates an ID for an issue bound for table that
// claimed does not name, no live row of either plane holds and no tombstone
// retired. Supports counter mode for non-ephemeral issues. Both modes ask the
// same one-statement probe, IDTakenInTx, per candidate.
//
// A HELD ID IS TAKEN, IN EITHER MODE: a candidate a live row of either plane
// holds, or a retaining sweep retired (either tombstone table), is passed
// over, so a fresh create is never handed an id it would overwrite, be refused
// as ErrAlreadyExists, or be refused with *IdempotencyExpiredError for. Counter
// mode needs this as much as hash mode: the counter only advances on its own
// mints, so an explicit --id, an import or a wisp can sit ahead of it
// (GH#8456). Counter mode walks past held values one probe at a time, and
// past maxCounterSkips of them skips the rest of the held run in one read.
//
// CLAIMED IS THE CALLER'S OWN BATCH: the ids it will write but has not yet,
// explicit and minted. The probe reads rows, so a caller that assigns every
// id before it writes any (ExecuteCreateBatch) must pass them, or two of its
// items can be handed one id and the second refused at insert. A claimed
// candidate is passed over like a taken one, without a probe. A caller that
// writes each row before it mints the next passes nil.
func GenerateIssueIDInTable(ctx context.Context, tx DBTX, table, prefix string, issue *types.Issue, actor string, claimed map[string]bool) (string, error) {
	// Counter mode only applies to the issues table (not wisps).
	if table == "issues" {
		counterMode, err := IsCounterModeTx(ctx, tx)
		if err != nil {
			return "", err
		}
		if counterMode {
			return nextFreeCounterIDTx(ctx, tx, prefix, claimed)
		}
	}

	// Default hash-based ID generation
	baseLength, err := GetAdaptiveIDLengthTx(ctx, tx, table, prefix)
	if err != nil {
		baseLength = 6
	}

	maxLength := 8
	if baseLength > maxLength {
		baseLength = maxLength
	}

	for length := baseLength; length <= maxLength; length++ {
		for nonce := 0; nonce < 10; nonce++ {
			candidate := idgen.GenerateHashID(prefix, issue.Title, issue.Description, actor, issue.CreatedAt, length, nonce)
			if claimed[candidate] {
				continue
			}
			taken, err := IDTakenInTx(ctx, tx, candidate)
			if err != nil {
				return "", fmt.Errorf("failed to check for ID collision: %w", err)
			}
			if !taken {
				return candidate, nil
			}
		}
	}

	return "", fmt.Errorf("failed to generate unique ID after trying lengths %d-%d with 10 nonces each", baseLength, maxLength)
}

// nextFreeCounterIDTx is NextCounterIDTx skipping counter values a live row
// of either plane holds, a retaining sweep retired, or the caller's batch
// claimed. The counter only ever advances, so a skipped value is never offered
// again.
//
// A HELD RUN LONGER THAN ONE WALK IS SKIPPED IN ONE READ. A bulk import or a
// script of explicit ids can put more than maxCounterSkips held values in a
// row ahead of an existing counter. Giving up there would fail every auto
// create for good: the failed create rolls its bumps back with it, so the next
// one walks the same run again. Past the bound, AdvanceCounterPastHeldIDsTx
// moves the counter to the end of the run and the walk goes on from there.
func nextFreeCounterIDTx(ctx context.Context, tx DBTX, prefix string, claimed map[string]bool) (string, error) {
	if id, err := walkCounterTx(ctx, tx, prefix, claimed); id != "" || err != nil {
		return id, err
	}
	if err := AdvanceCounterPastHeldIDsTx(ctx, tx, prefix, claimed); err != nil {
		return "", err
	}
	if id, err := walkCounterTx(ctx, tx, prefix, claimed); id != "" || err != nil {
		return id, err
	}
	return "", fmt.Errorf("issue counter for prefix %q walked past %d taken or claimed ids without finding a free one", prefix, maxCounterSkips)
}

// walkCounterTx bumps prefix's counter at most maxCounterSkips+1 times and
// returns the first value nothing holds: claimed does not name it and
// IDTakenInTx reports it free. It returns "" when every value it reached was
// held; the bumps stay, so a later walk starts past them.
func walkCounterTx(ctx context.Context, tx DBTX, prefix string, claimed map[string]bool) (string, error) {
	for range maxCounterSkips + 1 {
		candidate, err := NextCounterIDTx(ctx, tx, prefix)
		if err != nil {
			return "", err
		}
		if claimed[candidate] {
			continue
		}
		taken, err := IDTakenInTx(ctx, tx, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", nil
}

// heldCounterIDsSQL reads, in one statement, every id under a prefix from each
// place IDTakenInTx asks about: both row tables and both tombstone tables.
// Each leg takes the prefix once. One statement for idOccupancySQL's reason.
const heldCounterIDsSQL = `SELECT id FROM issues WHERE id LIKE CONCAT(?, '-%')
UNION ALL SELECT id FROM wisps WHERE id LIKE CONCAT(?, '-%')
UNION ALL SELECT id FROM id_tombstones WHERE id LIKE CONCAT(?, '-%')
UNION ALL SELECT id FROM wisp_id_tombstones WHERE id LIKE CONCAT(?, '-%')`

// AdvanceCounterPastHeldIDsTx moves prefix's issue counter over the run of
// held values right above it. Afterwards its next value is the first number
// above the current one that no live row of either plane holds, no tombstone
// retired and claimed does not name. That is the value a walk probing one
// candidate at a time would reach, found in one read however long the run.
//
// It never moves past a free number. A max+1 jump would let one far-ahead id
// (an explicit prefix-20261113) drag the counter after it, past every free
// number below, or past what the INT counter column holds. Only ids of the
// form the counter mints, prefix-N, hold a value: a child id (prefix-N.M) or a
// zero-padded prefix-0N does not.
func AdvanceCounterPastHeldIDsTx(ctx context.Context, tx DBTX, prefix string, claimed map[string]bool) error {
	var lastID int
	if err := tx.QueryRowContext(ctx, "SELECT last_id FROM issue_counter WHERE prefix = ?", prefix).Scan(&lastID); err != nil {
		return fmt.Errorf("read issue counter for prefix %q: %w", prefix, err)
	}
	held, err := heldCounterValuesAboveTx(ctx, tx, prefix, lastID)
	if err != nil {
		return err
	}
	for id := range claimed {
		if n, ok := counterValue(prefix, id); ok && n > lastID {
			held[n] = true
		}
	}
	next := lastID
	for held[next+1] {
		next++
	}
	if next == lastID {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE issue_counter SET last_id = ? WHERE prefix = ?", next, prefix); err != nil {
		return fmt.Errorf("advance issue counter for prefix %q to %d: %w", prefix, next, err)
	}
	return nil
}

// heldCounterValuesAboveTx returns the counter values above floor that a row
// or a tombstone holds for prefix (heldCounterIDsSQL).
func heldCounterValuesAboveTx(ctx context.Context, tx DBTX, prefix string, floor int) (map[int]bool, error) {
	rows, err := tx.QueryContext(ctx, heldCounterIDsSQL, prefix, prefix, prefix, prefix)
	if err != nil {
		return nil, fmt.Errorf("read held ids for prefix %q: %w", prefix, err)
	}
	defer rows.Close()
	held := map[int]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read held ids for prefix %q: %w", prefix, err)
		}
		if n, ok := counterValue(prefix, id); ok && n > floor {
			held[n] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read held ids for prefix %q: %w", prefix, err)
	}
	return held, nil
}

// counterValue returns N when id is exactly the id the counter mints for N,
// prefix-N: a child id or a non-canonical number (prefix-007, prefix-+7) is
// a different string and holds no counter value.
func counterValue(prefix, id string) (int, bool) {
	suffix, ok := strings.CutPrefix(id, prefix+"-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || strconv.Itoa(n) != suffix {
		return 0, false
	}
	return n, true
}

// IsCounterModeTx checks whether issue_id_mode=counter is configured.
func IsCounterModeTx(ctx context.Context, tx DBTX) (bool, error) {
	var idMode string
	err := tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", "issue_id_mode").Scan(&idMode)
	if err != nil && err != sql.ErrNoRows {
		return false, fmt.Errorf("failed to read issue_id_mode config: %w", err)
	}
	return idMode == "counter", nil
}

// NextCounterIDTx atomically increments and returns the next sequential issue ID.
func NextCounterIDTx(ctx context.Context, tx DBTX, prefix string) (string, error) {
	res, err := tx.ExecContext(ctx, "UPDATE issue_counter SET last_id = last_id + 1 WHERE prefix = ?", prefix)
	if err != nil {
		return "", fmt.Errorf("failed to increment issue counter for prefix %q: %w", prefix, err)
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("failed to check rows affected for issue counter prefix %q: %w", prefix, err)
	}

	if rowsAffected == 0 {
		if seedErr := SeedCounterFromExistingIssuesTx(ctx, tx, prefix); seedErr != nil {
			return "", fmt.Errorf("failed to seed issue counter for prefix %q: %w", prefix, seedErr)
		}
		res, err = tx.ExecContext(ctx, "UPDATE issue_counter SET last_id = last_id + 1 WHERE prefix = ?", prefix)
		if err != nil {
			return "", fmt.Errorf("failed to increment issue counter after seeding for prefix %q: %w", prefix, err)
		}
		rowsAffected, err = res.RowsAffected()
		if err != nil {
			return "", fmt.Errorf("failed to check rows affected after seeding for prefix %q: %w", prefix, err)
		}
		if rowsAffected == 0 {
			_, err = tx.ExecContext(ctx, "INSERT INTO issue_counter (prefix, last_id) VALUES (?, 1)", prefix)
			if err != nil {
				return "", fmt.Errorf("failed to insert initial issue counter for prefix %q: %w", prefix, err)
			}
		}
	}

	var nextID int
	err = tx.QueryRowContext(ctx, "SELECT last_id FROM issue_counter WHERE prefix = ?", prefix).Scan(&nextID)
	if err != nil {
		return "", fmt.Errorf("failed to read issue counter after increment for prefix %q: %w", prefix, err)
	}
	return fmt.Sprintf("%s-%d", prefix, nextID), nil
}

// SeedCounterFromExistingIssuesTx scans existing issues to find the highest numeric suffix
// for the given prefix, then seeds the issue_counter table if no row exists yet.
func SeedCounterFromExistingIssuesTx(ctx context.Context, tx DBTX, prefix string) error {
	var existing int
	err := tx.QueryRowContext(ctx, "SELECT last_id FROM issue_counter WHERE prefix = ?", prefix).Scan(&existing)
	if err == nil {
		return nil // already seeded
	}
	if err != sql.ErrNoRows {
		return fmt.Errorf("failed to check existing counter for prefix %q: %w", prefix, err)
	}

	// Find max numeric suffix among existing issues
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issues WHERE id LIKE CONCAT(?, '-%')`, prefix)
	if err != nil {
		return fmt.Errorf("failed to scan existing issues for prefix %q: %w", prefix, err)
	}
	defer rows.Close()

	maxNum := 0
	pfxDash := prefix + "-"
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		suffix := strings.TrimPrefix(id, pfxDash)
		if strings.Contains(suffix, ".") {
			continue // skip child IDs
		}
		if n, err := strconv.Atoi(suffix); err == nil && n > maxNum {
			maxNum = n
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to iterate issues for prefix %q: %w", prefix, err)
	}

	if maxNum > 0 {
		_, err = tx.ExecContext(ctx, "INSERT INTO issue_counter (prefix, last_id) VALUES (?, ?)", prefix, maxNum)
		if err != nil {
			return fmt.Errorf("failed to seed issue counter for prefix %q at %d: %w", prefix, maxNum, err)
		}
	}
	return nil
}

// GetAdaptiveIDLengthTx returns the appropriate hash length based on database size.
//
//nolint:gosec // G201: table is a hardcoded constant
func GetAdaptiveIDLengthTx(ctx context.Context, tx DBTX, table, prefix string) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COUNT(*)
		FROM %s
		WHERE id LIKE CONCAT(?, '-%%')
		  AND INSTR(SUBSTRING(id, LENGTH(?) + 2), '.') = 0
	`, table), prefix, prefix).Scan(&count)
	if err != nil {
		return 6, err
	}

	cfg := GetAdaptiveConfigTx(ctx, tx)
	return ComputeAdaptiveLength(count, cfg), nil
}

// AdaptiveIDConfig holds configuration for adaptive ID length computation.
type AdaptiveIDConfig struct {
	MaxCollisionProbability float64
	MinLength               int
	MaxLength               int
}

// DefaultAdaptiveConfig returns the default adaptive ID configuration.
func DefaultAdaptiveConfig() AdaptiveIDConfig {
	return AdaptiveIDConfig{
		MaxCollisionProbability: 0.25,
		MinLength:               3,
		MaxLength:               8,
	}
}

// GetAdaptiveConfigTx reads adaptive ID config from the database.
func GetAdaptiveConfigTx(ctx context.Context, tx DBTX) AdaptiveIDConfig {
	cfg := DefaultAdaptiveConfig()

	var probStr string
	err := tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", "max_collision_prob").Scan(&probStr)
	if err == nil && probStr != "" {
		if prob, err := strconv.ParseFloat(probStr, 64); err == nil {
			cfg.MaxCollisionProbability = prob
		}
	}

	var minLenStr string
	err = tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", "min_hash_length").Scan(&minLenStr)
	if err == nil && minLenStr != "" {
		if minLen, err := strconv.Atoi(minLenStr); err == nil {
			cfg.MinLength = minLen
		}
	}

	var maxLenStr string
	err = tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", "max_hash_length").Scan(&maxLenStr)
	if err == nil && maxLenStr != "" {
		if maxLen, err := strconv.Atoi(maxLenStr); err == nil {
			cfg.MaxLength = maxLen
		}
	}

	return cfg
}

// ComputeAdaptiveLength uses the birthday paradox to pick a hash length
// that keeps collision probability below the configured threshold.
func ComputeAdaptiveLength(numIssues int, cfg AdaptiveIDConfig) int {
	const base = 36.0
	for length := cfg.MinLength; length <= cfg.MaxLength; length++ {
		totalPossibilities := math.Pow(base, float64(length))
		exponent := -float64(numIssues*numIssues) / (2.0 * totalPossibilities)
		prob := 1.0 - math.Exp(exponent)
		if prob <= cfg.MaxCollisionProbability {
			return length
		}
	}
	return cfg.MaxLength
}

// GetCustomStatusesTx reads custom statuses from config within a transaction.
func GetCustomStatusesTx(ctx context.Context, tx DBTX) ([]string, error) {
	detailed, err := ResolveCustomStatusesDetailedInTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	return types.CustomStatusNames(detailed), nil
}

// ValidateMetadataIfConfigured checks metadata against the schema from config.
func ValidateMetadataIfConfigured(metadata json.RawMessage) error {
	mode := config.MetadataValidationMode()
	if mode == "none" || mode == "" {
		return nil
	}

	rawFields := config.MetadataSchemaFields()
	if rawFields == nil {
		return nil
	}

	fields := make(map[string]storage.MetadataFieldSchema)
	for name, raw := range rawFields {
		fieldMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		schema := ParseFieldSchema(fieldMap)
		fields[name] = schema
	}

	if len(fields) == 0 {
		return nil
	}

	schemaCfg := storage.MetadataSchemaConfig{
		Mode:   mode,
		Fields: fields,
	}

	errs := storage.ValidateMetadataSchema(metadata, schemaCfg)
	if len(errs) == 0 {
		return nil
	}

	if mode == "warn" {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "warning: %s\n", e.Error())
		}
		return nil
	}

	return fmt.Errorf("metadata schema violation: %s", errs[0].Error())
}

// ParseFieldSchema converts a raw config map into a MetadataFieldSchema.
func ParseFieldSchema(m map[string]interface{}) storage.MetadataFieldSchema {
	schema := storage.MetadataFieldSchema{}

	if t, ok := m["type"].(string); ok {
		schema.Type = storage.MetadataFieldType(t)
	}
	if req, ok := m["required"].(bool); ok {
		schema.Required = req
	}

	if vals, ok := m["values"]; ok {
		switch v := vals.(type) {
		case []interface{}:
			for _, item := range v {
				if s, ok := item.(string); ok {
					schema.Values = append(schema.Values, s)
				}
			}
		case string:
			for _, s := range strings.Split(v, ",") {
				s = strings.TrimSpace(s)
				if s != "" {
					schema.Values = append(schema.Values, s)
				}
			}
		}
	}

	if min, ok := toFloat64(m["min"]); ok {
		schema.Min = &min
	}
	if max, ok := toFloat64(m["max"]); ok {
		schema.Max = &max
	}

	return schema
}

func toFloat64(v interface{}) (float64, bool) {
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// IsDoltNothingToCommit returns true if the error is the benign
// "nothing to commit" Dolt message.
func IsDoltNothingToCommit(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "nothing to commit") ||
		(strings.Contains(s, "no changes") && strings.Contains(s, "commit"))
}

// ReadConfigPrefix reads and normalizes issue_prefix from the config table.
func ReadConfigPrefix(ctx context.Context, tx DBTX) (string, error) {
	var configPrefix string
	err := tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", "issue_prefix").Scan(&configPrefix)
	if err == sql.ErrNoRows || configPrefix == "" {
		yamlPrefix := strings.TrimSpace(config.GetString("issue-prefix"))
		underscoreYamlPrefix := strings.TrimSpace(config.GetString("issue_prefix"))
		debug.Logf("Debug: missing config.issue_prefix in database (err=%v, db value=%q, yaml issue-prefix=%q, yaml issue_prefix=%q)\n",
			err, configPrefix, yamlPrefix, underscoreYamlPrefix)
		return "", fmt.Errorf("%w: issue_prefix config is missing (run 'bd init --prefix <prefix>' for a new project, or 'bd bootstrap' to clone an existing remote; this check reads the database's config table, so adding 'issue-prefix' to config.yaml does not satisfy it)", storage.ErrNotInitialized)
	} else if err != nil {
		return "", fmt.Errorf("failed to get config: %w", err)
	}
	return strings.TrimSuffix(configPrefix, "-"), nil
}

// ---------------------------------------------------------------------------
// Nullable value helpers
// ---------------------------------------------------------------------------

// NullString returns nil for empty strings, otherwise the string value.
func NullString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// NullStringPtr returns nil for nil pointers, otherwise the pointed-to string.
func NullStringPtr(s *string) interface{} {
	if s == nil {
		return nil
	}
	return *s
}

// NullInt returns nil for nil pointers, otherwise the pointed-to int.
func NullInt(i *int) interface{} {
	if i == nil {
		return nil
	}
	return *i
}

// NullIntVal returns nil for zero values, otherwise the int.
func NullIntVal(i int) interface{} {
	if i == 0 {
		return nil
	}
	return i
}

// JSONMetadata returns the metadata as a JSON string, defaulting to "{}".
func JSONMetadata(m []byte) string {
	if len(m) == 0 {
		return "{}"
	}
	if !json.Valid(m) {
		fmt.Fprintf(os.Stderr, "Warning: invalid JSON metadata, using empty object\n")
		return "{}"
	}
	return string(m)
}

// FormatJSONStringArray marshals a string slice to JSON, returning "" for empty/nil.
func FormatJSONStringArray(arr []string) string {
	if len(arr) == 0 {
		return ""
	}
	data, err := json.Marshal(arr)
	if err != nil {
		return ""
	}
	return string(data)
}
