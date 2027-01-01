package issueops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/steveyegge/beads/internal/debug"
)

// Adaptive I/O for bd_events_journal (BEADS-JOURNAL-PLAN.md §4.2a, PR A1).
//
// The writer and reader used to name a fixed column list. That is fine on a
// table built by the current migrations, but a table built by an earlier
// lineage — gas-city-inc's is the live case — can lack an optional column
// forever: the ignored series only ever creates the table when it is wholly
// absent, and its one repair (ignored/0023) probes column TYPES, never
// EXISTENCE. A fixed INSERT naming a missing column then fails every
// journaled write, and because the journal row commits in the SAME
// transaction as the mutation it records, that failure rolls back the user's
// write along with it.
//
// The fix probes once, at activation, rather than guessing or failing per
// write:
//   - REQUIRED columns {seq, ts, op, issue_id} have existed on every lineage
//     this table has ever shipped under; a table missing one of them, or
//     missing entirely, cannot journal at all. ProbeJournalShape refuses with
//     a typed error so an open that is going to write beads fails at open,
//     before any mutation is attempted — never as a per-write failure after
//     the work is otherwise done, which is the gci failure mode above
//     (eventsjournal.Apply decides which opens that is). A probe that could
//     not run at all is not a shape verdict: JournalActivationError degrades
//     it to the canonical shape with a warning instead of refusing.
//   - OPTIONAL columns {actor, model_id, session_id, issue_json, dep_json,
//     comment_json} may be missing on an old-lineage table, or on one this
//     binary has not migrated yet. The writer drops whichever of them the
//     probe did not find; the reader returns "" for them. One warning is
//     logged per probe (i.e. once per store instance, not once per write),
//     and ignored/0028 (PR A2) is what actually converges the shape — this
//     file only keeps a drifted table WRITABLE and READABLE in the meantime.
//
// A store instance probes exactly once, when storage.EventsJournalConfigurer
// activates the journal (see each backend's SetEventsJournalEnabled), and
// caches the *JournalShape for its own lifetime. ScopeEventsJournalShape
// carries that cached value onto one transaction, next to
// ScopeEventsJournalTransaction's activation switch, so insertEventRow and
// readEventsRowsInTx — both of which only ever see a tx, never the store —
// can reach it without a per-write probe (TestJournalShapeProbeOncePerOpen).

// journalTableName is the clone-local table every probe, insert and read in
// this file targets.
const journalTableName = "bd_events_journal"

// requiredJournalColumns are the columns ProbeJournalShape treats as
// non-negotiable: every lineage of bd_events_journal has always carried them,
// and the seq/ts/op/issue_id contract (nextEventSeq, the reader's ordering)
// is meaningless without them.
var requiredJournalColumns = []string{"seq", "ts", "op", "issue_id"}

// optionalJournalColumns are the columns a pre-merge lineage may lack. Order
// matches the INSERT column order the writer uses on a healthy table: actor
// since migration 0066/ignored 0025, model_id and session_id since migration
// 0076/ignored 0033.
var optionalJournalColumns = []string{"actor", "model_id", "session_id", "issue_json", "dep_json", "comment_json"}

// JournalShape records which OPTIONAL bd_events_journal columns exist on one
// store's table. A nil *JournalShape is never handed to a caller; probing a
// table missing a REQUIRED column returns an error instead (see
// ProbeJournalShape).
type JournalShape struct {
	HasActor       bool
	HasModelID     bool
	HasSessionID   bool
	HasIssueJSON   bool
	HasDepJSON     bool
	HasCommentJSON bool
}

// missingOptional names the optional columns this shape does not have, in
// optionalJournalColumns order, for the doctor finding and the one-per-probe
// warning.
func (s *JournalShape) missingOptional() []string {
	if s == nil {
		return nil
	}
	var missing []string
	if !s.HasActor {
		missing = append(missing, "actor")
	}
	if !s.HasModelID {
		missing = append(missing, "model_id")
	}
	if !s.HasSessionID {
		missing = append(missing, "session_id")
	}
	if !s.HasIssueJSON {
		missing = append(missing, "issue_json")
	}
	if !s.HasDepJSON {
		missing = append(missing, "dep_json")
	}
	if !s.HasCommentJSON {
		missing = append(missing, "comment_json")
	}
	return missing
}

// canonicalJournalShape is every optional column present — the shape every
// workspace migrated through main 0076 or ignored 0033 has, and
// the default journalShapeFor returns for a transaction nobody scoped. That
// default matters: it is what every call site written before this file
// existed (and every test that activates the journal through the ctx-only
// WithEventsJournal test helper rather than a real store) keeps getting, so
// adaptive I/O is additive and changes nothing for a canonical table.
var canonicalJournalShape = &JournalShape{
	HasActor:       true,
	HasModelID:     true,
	HasSessionID:   true,
	HasIssueJSON:   true,
	HasDepJSON:     true,
	HasCommentJSON: true,
}

// ErrJournalShapeUnsupported is the sentinel errors.Is matches against any
// *JournalShapeError returned by ProbeJournalShape, regardless of which
// required columns a particular table happens to be missing.
var ErrJournalShapeUnsupported = errors.New("events journal: table shape does not support the events journal")

// JournalShapeError reports that bd_events_journal (or the table itself) is
// missing one or more REQUIRED columns. It is returned by ProbeJournalShape
// and is the typed error storage.EventsJournalConfigurer implementations
// surface from activation, so an open that is going to write beads fails at
// open rather than the gci failure mode: succeeding at open and then failing
// every write thereafter.
type JournalShapeError struct {
	Table   string
	Missing []string
}

func (e *JournalShapeError) Error() string {
	return fmt.Sprintf(
		"events journal: table %s is missing required column(s) %s; the events journal cannot be enabled against this shape (see `bd doctor`)",
		e.Table, strings.Join(e.Missing, ", "),
	)
}

// Is makes errors.Is(err, ErrJournalShapeUnsupported) match any
// *JournalShapeError, so a caller can test for the class of failure without
// caring which columns a particular table lacks.
func (e *JournalShapeError) Is(target error) bool {
	return target == ErrJournalShapeUnsupported //nolint:errorlint // sentinel identity comparison is the documented contract of Is.
}

// journalShapeProbeCount counts how many times ProbeJournalShape has actually
// queried INFORMATION_SCHEMA in this process. It exists for
// TestJournalShapeProbeOncePerOpen, which asserts that a batch of writes
// against one already-activated store issues none of its own.
var journalShapeProbeCount atomic.Int64

// JournalShapeProbeCountForTest reports journalShapeProbeCount's current
// value. Test-only instrumentation, read by TestJournalShapeProbeOncePerOpen;
// production code never calls it.
func JournalShapeProbeCountForTest() int64 { return journalShapeProbeCount.Load() }

// ProbeJournalShape runs the one INFORMATION_SCHEMA.COLUMNS query that
// determines what q's bd_events_journal table actually supports. Callers run
// it exactly once per store/provider instance, from
// storage.EventsJournalConfigurer.SetEventsJournalEnabled, and cache the
// result for that instance's lifetime — never per write or per transaction.
//
// A table missing any required column, including a wholly absent table
// (which reads as every column missing, since a COLUMNS query against a
// nonexistent table returns zero rows — the same shape ignored/0023's
// existing probes rely on), returns *JournalShapeError instead of a shape.
func ProbeJournalShape(ctx context.Context, q DBTX) (*JournalShape, error) {
	journalShapeProbeCount.Add(1)

	shape, err := readJournalShape(ctx, q)
	if err != nil {
		return nil, err
	}
	warnJournalShapeDegraded(shape)
	return shape, nil
}

// readJournalShape is ProbeJournalShape's query and verdict without its
// warning and its count, for a caller that only needs to know which columns
// it may name (journalReadShapeFor).
func readJournalShape(ctx context.Context, q DBTX) (*JournalShape, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, journalTableName)
	if err != nil {
		return nil, fmt.Errorf("journal: probe %s shape: %w", journalTableName, err)
	}
	defer rows.Close()

	present := make(map[string]bool, len(requiredJournalColumns)+len(optionalJournalColumns))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("journal: scan %s column: %w", journalTableName, err)
		}
		present[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("journal: read %s shape: %w", journalTableName, err)
	}

	var missing []string
	for _, col := range requiredJournalColumns {
		if !present[col] {
			missing = append(missing, col)
		}
	}
	if len(missing) > 0 {
		return nil, &JournalShapeError{Table: journalTableName, Missing: missing}
	}

	shape := &JournalShape{
		HasActor:       present["actor"],
		HasModelID:     present["model_id"],
		HasSessionID:   present["session_id"],
		HasIssueJSON:   present["issue_json"],
		HasDepJSON:     present["dep_json"],
		HasCommentJSON: present["comment_json"],
	}
	return shape, nil
}

// JournalShapeProbeTimeout bounds the activation probe, including the
// connection the embedded store opens just for it. SetEventsJournalEnabled
// takes no context, so without a ceiling a wedged server — or an embedded
// open waiting out another handle on the same database — would hang the open
// that activates the journal indefinitely.
const JournalShapeProbeTimeout = 30 * time.Second

// JournalActivationError reduces a failed activation probe to the error a
// store caches for storage.EventsJournalShapeChecker.
//
// Only a *JournalShapeError is a verdict about the table, and only that
// refuses activation. Any other failure — a timeout, a dropped connection, an
// embedded open that could not get a handle — says nothing about the shape, so
// it must not refuse an open that would otherwise succeed. It returns nil for
// those, and the store keeps a nil shape: its transactions then use
// canonicalJournalShape, the fixed column list every write used before
// adaptive I/O existed.
//
// That guess is wrong on exactly the tables this file exists for: on a lineage
// that lacks a journal column, every journaled write through the store fails,
// and nothing re-probes until the store is reopened. So the one warning names
// that consequence, and quiet mode, which suppresses it on stderr, still
// leaves it in the debug log.
func JournalActivationError(probeErr error) error {
	if probeErr == nil {
		return nil
	}
	var shapeErr *JournalShapeError
	if errors.As(probeErr, &shapeErr) {
		return probeErr
	}
	warning := fmt.Sprintf(
		"events journal: could not probe %s shape (%v); assuming the canonical shape, so if the table lacks a journal column every journaled write through this store will fail until it is reopened",
		journalTableName, probeErr)
	if debug.IsQuiet() {
		debug.Logf("%s\n", warning)
		return nil
	}
	fmt.Fprintln(os.Stderr, warning)
	return nil
}

// warnJournalShapeDegraded writes one audit line to STDERR, suppressed only
// by quiet mode, the first (and every) time a store probes a table missing an
// optional column — one call per ProbeJournalShape invocation, which is one
// per store activation, which is "one warning per store" regardless of how
// many writes that store goes on to make.
func warnJournalShapeDegraded(shape *JournalShape) {
	missing := shape.missingOptional()
	if len(missing) == 0 {
		return
	}
	if debug.IsQuiet() {
		return
	}
	fmt.Fprintf(os.Stderr,
		"events journal: %s is missing optional column(s) %s; affected payload(s) will be dropped until it converges (see `bd doctor`)\n",
		journalTableName, strings.Join(missing, ", "))
}

// journalShapes associates a probed *JournalShape with ONE concrete
// transaction, the same per-tx lifetime journalTransactions gives the
// activation switch. Entries live for one transaction only.
var journalShapes sync.Map // map[DBTX]*JournalShape

// ScopeEventsJournalShape binds shape to tx so insertEventRow and
// readEventsRowsInTx can reach the store's already-cached probe result
// without taking the store itself as a parameter. Store implementations call
// it immediately after BeginTx, alongside ScopeEventsJournalTransaction,
// passing the *JournalShape SetEventsJournalEnabled cached at activation —
// never a fresh probe.
//
// A nil tx or nil shape is a no-op; journalShapeFor then returns
// canonicalJournalShape, the full ten-column list.
func ScopeEventsJournalShape(tx DBTX, shape *JournalShape) func() {
	if tx == nil || shape == nil {
		return func() {}
	}
	journalShapes.Store(tx, shape)
	return func() { journalShapes.Delete(tx) }
}

// journalShapeFor returns the shape scoped to tx, or canonicalJournalShape
// when nobody scoped one — which is every call site that predates this file,
// and every test driving the journal through the ctx-only WithEventsJournal
// helper rather than a real store's activation.
func journalShapeFor(tx DBTX) *JournalShape {
	if v, ok := journalShapes.Load(tx); ok {
		if shape, ok := v.(*JournalShape); ok && shape != nil {
			return shape
		}
	}
	return canonicalJournalShape
}

// journalReadShapeFor returns the shape a read of the journal selects by: the
// shape scoped to tx when a store scoped one, and otherwise what the table
// itself says.
//
// A store scopes a shape only while its journal is enabled and its activation
// probe succeeded. A read does not need the journal enabled (bd events tail
// reads what an earlier period wrote), so such a read has no scoped shape, and
// guessing canonicalJournalShape for it names every optional column. That
// guess fails on a table that lacks one: a clone whose main cursor arrived
// at-latest by a pull while its clone-local journal table still waits for the
// ignored series, which runs only on a write-intent open. The read would fail
// there with an unknown-column error until some write ran. So an unscoped
// read asks, once, and names what is there. When the probe itself fails the
// read falls back to the canonical list, which is what it used before.
//
// Only reads ask. A write that reaches insertEventRow unscoped keeps the
// canonical guess (journalShapeFor): its store's activation probe failed, and
// JournalActivationError says what that costs.
func journalReadShapeFor(ctx context.Context, tx DBTX) *JournalShape {
	if v, ok := journalShapes.Load(tx); ok {
		if shape, ok := v.(*JournalShape); ok && shape != nil {
			return shape
		}
	}
	if shape, err := readJournalShape(ctx, tx); err == nil {
		return shape
	}
	return canonicalJournalShape
}
