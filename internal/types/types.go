// Package types defines core data structures for the bd issue tracker.
package types

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Issue represents a trackable work item.
// Fields are organized into logical groups for maintainability.
type Issue struct {
	// ===== Core Identification =====
	ID          string `json:"id"`
	ContentHash string `json:"-"` // Internal: SHA256 of canonical content

	// ===== Issue Content =====
	Title              string `json:"title"`
	Description        string `json:"description,omitempty"`
	Design             string `json:"design,omitempty"`
	AcceptanceCriteria string `json:"acceptance_criteria,omitempty"`
	Notes              string `json:"notes,omitempty"`
	SpecID             string `json:"spec_id,omitempty"`

	// ===== Status & Workflow =====
	Status    Status    `json:"status,omitempty"`
	Priority  int       `json:"priority"` // No omitempty: 0 is valid (P0/critical)
	IssueType IssueType `json:"issue_type,omitempty"`
	// IsBlocked is the persisted readiness projection. It is included in journal
	// snapshots so graph deltas can be replayed without recomputing readiness.
	// omitempty keeps it out of every other serialization (export JSONL, --json
	// output): only journal snapshots, which set it explicitly, carry it.
	IsBlocked bool `json:"is_blocked,omitempty"`

	// ===== Assignment =====
	Assignee         string `json:"assignee,omitempty"`
	Owner            string `json:"owner,omitempty"` // Human owner for CV attribution (git author email)
	EstimatedMinutes *int   `json:"estimated_minutes,omitempty"`

	// ===== Timestamps =====
	CreatedAt       time.Time  `json:"created_at"`
	CreatedBy       string     `json:"created_by,omitempty"` // Who created this issue (GH#748)
	UpdatedAt       time.Time  `json:"updated_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"` // When this issue transitioned to in_progress (GH#2796)
	ClosedAt        *time.Time `json:"closed_at,omitempty"`
	CloseReason     string     `json:"close_reason,omitempty"`      // Reason provided when closing
	ClosedBySession string     `json:"closed_by_session,omitempty"` // Claude Code session that closed this issue

	// ===== Leasing (claim TTL + heartbeat; migrations 0054/0055) =====
	// Hydrated from the ephemeral, node-local leases table (bd-lrgn1), not
	// from issues columns. NULL when there is no active lease on this node.
	// row_lock is an internal serialization mechanism (an issues column); it is
	// surfaced read-only to Go callers as RowVersion in the Concurrency group
	// below (json:"-", never serialized).
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"` // When the current claim's lease expires
	HeartbeatAt    *time.Time `json:"heartbeat_at,omitempty"`     // Last heartbeat from the lease owner
	// LeaseGrantedNode names the replica that granted the lease
	// (config.NodeID() at claim time). A lease is only enforceable there: on
	// any other replica the liveness view is stale by up to one sync interval,
	// so reclaim refuses a positively-foreign lease unless explicitly
	// overridden. Empty means "provenance unknown" (a pre-0016 lease row, or a
	// deployment that cannot name its replicas), which is treated as local.
	// It rides the JSONL interchange so an imported lease keeps its true
	// granting replica.
	LeaseGrantedNode string `json:"lease_granted_node,omitempty"`

	// ===== Concurrency (generic Issue JSON/JSONL omits this field) =====
	// RowVersion is an opaque optimistic-concurrency token for the library's own
	// Go call sites: the issues/wisps row_lock cell, a random non-zero value the
	// engine rewrites on every status/ownership-mutating write. It is
	// EQUALITY-ONLY — compare it, never order or interpret it — and a change
	// signals the row was mutated since you read it. It is json:"-" on purpose:
	// row_lock is random per write, so generic Issue serialization would break
	// stable list/export round-trips. The detail-view DTO projects it explicitly
	// as `revision` for guarded clients (IssueDetails.Revision, set by
	// NewIssueDetails, and on the wire at GET /v0/beads/issues/{id}) — as a
	// decimal STRING, via RevisionToken, because the full int64 range does not
	// survive a JSON number in a JavaScript consumer. Go consumers read
	// RowVersion directly and never see the string.
	//
	// Coverage is deliberately partial. It changes on every write to the issue
	// row's lifecycle or content columns: create, claim, release/unclaim, close,
	// reopen, a heartbeat that re-arms a missing lease, a metadata
	// compare-and-set that lands, and every update or batch-apply update item
	// that changes a column (a same-value patch writes nothing and leaves it).
	// It does NOT change on writes that leave the issue row alone or touch only
	// a derived cell: label edits (a label-only update included), dependency
	// edits (a ParentID-only update included), comments, a heartbeat refresh,
	// the is_blocked recompute a write settles on OTHER rows (a closed
	// blocker's dependents included), and the direct-UPDATE paths that rewrite
	// text without touching row_lock (RestoreFromSnapshotInTx, the compaction
	// text-truncation path). For a complete change-detection key, combine it
	// with updated_at (which those direct paths DO bump), the label set and the
	// dependency edges. The per-kind answers are pinned on every backend by
	// backend/conformance/row_version_contract.go; change one there and here
	// together.
	//
	// 0 appears only on legacy rows backfilled by migration 0054 (DEFAULT 0) that
	// have not been mutated since; any issue created by the current code path is
	// non-zero (create stamps freshRowLock()).
	RowVersion int64 `json:"-"`

	// ArrivalSeq is the row's commit-ordered create sequence: the events-journal
	// seq of the create record written by the insert that made the row, stamped
	// on the row in that same transaction (issueops.RecordEventInTx). Sorting
	// rows by it reproduces the order their creates committed in, also after
	// those journal records are pruned. A row created while the writer did not
	// journal is stamped by the first create record journaled for it later (a
	// re-import or a rename), so it sorts by that record's commit, not its
	// insert's.
	//
	// Only wisp-plane rows created while the writer journals carry one; 0 means
	// none (the writer did not journal, the row is on the issues plane, it moved
	// onto the wisp plane from the issues plane, or it predates migration 0073).
	// The value is workspace-local, unique, not reused unless the seq counter is
	// lost after the journal records that held it are pruned, never changed
	// while the row stays on the wisp plane, and never client-settable: create,
	// update and import all ignore a supplied value, and bd export never writes
	// it. A storage create writes the stored value back onto the issue it was
	// given (issueops.RecordCreateEventInTx).
	ArrivalSeq int64 `json:"arrival_seq,omitempty"`

	// ===== Time-Based Scheduling (GH#820) =====
	DueAt      *time.Time `json:"due_at,omitempty"`      // When this issue should be completed
	DeferUntil *time.Time `json:"defer_until,omitempty"` // Hide from bd ready until this time

	// ===== External Integration =====
	ExternalRef  *string `json:"external_ref,omitempty"`  // e.g., "gh-9", "jira-ABC"
	SourceSystem string  `json:"source_system,omitempty"` // Adapter/system that created this issue (federation)

	// ===== Custom Metadata =====
	// Metadata holds arbitrary JSON data for extension points (tool annotations, file lists, etc.)
	// Validated as well-formed JSON on create/update. See GH#1406.
	Metadata json.RawMessage `json:"metadata,omitempty"`

	// ===== Compaction Metadata =====
	CompactionLevel   int        `json:"compaction_level,omitempty"`
	CompactedAt       *time.Time `json:"compacted_at,omitempty"`
	CompactedAtCommit *string    `json:"compacted_at_commit,omitempty"` // Git commit hash when compacted
	OriginalSize      int        `json:"original_size,omitempty"`

	// ===== Internal Routing (not synced via git) =====
	SourceRepo     string `json:"-"` // Which repo owns this issue (multi-repo support)
	IDPrefix       string `json:"-"` // Override prefix for ID generation (appends to config prefix)
	PrefixOverride string `json:"-"` // Completely replace config prefix (for cross-rig creation)

	// WispPlaneOverride, when non-nil, pins which storage plane this in-memory
	// record routes to (true = wisps table, false = issues table), overriding
	// the Ephemeral/NoHistory flag inference in issueops.IsWisp. Import sets it
	// from the export stream's explicit "wisp" plane marker so a promoted
	// no-history wisp — a durable issues-table row that (pre-fix, or in wild
	// data) still carries no_history=true — is never re-planed into the wisps
	// table, after which default export would treat it as wisp-plane state
	// (bd-r9uce). Never serialized, never persisted; nil means "infer from
	// flags", which is the behavior everywhere outside import.
	WispPlaneOverride *bool `json:"-"`

	// ===== Relational Data (populated for export/import) =====
	Labels       []string      `json:"labels,omitempty"`
	Dependencies []*Dependency `json:"dependencies,omitempty"`
	Comments     []*Comment    `json:"comments,omitempty"`

	// ===== Messaging Fields (inter-agent communication) =====
	Sender    string   `json:"sender,omitempty"`     // Who sent this (for messages)
	Ephemeral bool     `json:"ephemeral,omitempty"`  // If true, not synced via git
	NoHistory bool     `json:"no_history,omitempty"` // If true, stored in wisps table but NOT GC-eligible
	WispType  WispType `json:"wisp_type,omitempty"`  // Classification for TTL-based compaction (gt-9br)

	// StorageClass is the create-selected marker for the record's history and
	// replication contract. Persistence plane transitions preserve it except
	// where coherence requires normalizing explicit versioned to empty on
	// demotion or explicit ephemeral to empty on promotion. When the marker is
	// empty, the effective class follows the plane: ephemeral for Ephemeral or
	// NoHistory rows and versioned otherwise.
	StorageClass StorageClass `json:"storage_class,omitempty"`
	// NOTE: RepliesTo, RelatesTo, DuplicateOf, SupersededBy moved to dependencies table
	// per Decision 004 (Edge Schema Consolidation). Use dependency API instead.

	// ===== Context Markers =====
	Pinned     bool `json:"pinned,omitempty"`      // Persistent context marker, not a work item
	IsTemplate bool `json:"is_template,omitempty"` // Read-only template molecule

	// ===== Bonding Fields (compound molecule lineage) =====
	BondedFrom []BondRef `json:"bonded_from,omitempty"` // For compounds: constituent protos

	// ===== Gate Fields (async coordination primitives) =====
	AwaitType string        `json:"await_type,omitempty"` // Condition type: gh:run, gh:pr, timer, human, mail
	AwaitID   string        `json:"await_id,omitempty"`   // Condition identifier (run ID, PR number, etc.)
	Timeout   time.Duration `json:"timeout,omitempty"`    // Max wait time before escalation
	Waiters   []string      `json:"waiters,omitempty"`    // Mail addresses to notify when gate clears

	// ===== Source Tracing Fields (formula cooking origin) =====
	SourceFormula  string `json:"source_formula,omitempty"`  // Formula name where step was defined
	SourceLocation string `json:"source_location,omitempty"` // Path: "steps[0]", "advice[0].after"

	// ===== Molecule Type Fields (swarm coordination) =====
	MolType MolType `json:"mol_type,omitempty"` // Molecule type: swarm|patrol|work (empty = work)

	// ===== Work Type Fields (assignment model - Decision 006) =====
	WorkType WorkType `json:"work_type,omitempty"` // Work type: mutex|open_competition (empty = mutex)

	// ===== Event Fields (operational state changes) =====
	EventKind string `json:"event_kind,omitempty"` // Namespaced event type: patrol.muted, agent.started
	Actor     string `json:"actor,omitempty"`      // Entity URI who caused this event
	Target    string `json:"target,omitempty"`     // Entity URI or bead ID affected
	Payload   string `json:"payload,omitempty"`    // Event-specific JSON data

	// ===== Internal Hydration Flags (not serialized) =====
	// IsLitePartial is set to true when this Issue was produced by a lite SELECT
	// (see issueops.ScanIssueLiteFrom). When true, the heavy text columns
	// (Description, Design, AcceptanceCriteria, Notes, Payload, Waiters) were not
	// hydrated and remain zero-valued. Callers that need the full body must call
	// store.GetIssue(ctx, id) to refetch. Internal-only — never on the wire.
	IsLitePartial bool `json:"-"`
}

// IssueSummary is a read-only narrow projection of Issue for list-shaped
// rendering paths that don't dereference TEXT/JSON columns. Populated by
// storage.SearchIssueSummaries, which SELECTs only the columns listed here.
// Shape ratified by be-nu4.3.1 addendum: Pinned IS included, Metadata is NOT
// — adding Metadata would re-introduce the JSON parse cost D3 exists to
// eliminate.
//
// IssueSummary is read-only. No write methods accept it.
//
// The JSON tags mirror the same-named fields on Issue exactly (name, casing,
// and omitempty), because this type backs list-shaped rendering and `bd list
// --json` is one of that command's primary modes: a summary-backed list must
// serialize to the same wire shape a full-Issue-backed one does, or every
// consumer parsing bd output breaks silently. Keep them in sync with Issue.
//
// That promise covers wisp rows, not only durable ones: issueops.searchInTx
// merges the wisps table into every result whose filter does not set
// SkipWisps, so the four wisp-plane markers below are part of the projection
// rather than an optional extra. They are narrow scalar columns (two
// TINYINT(1), two short VARCHARs), so carrying them costs none of the
// TEXT/JSON hydration D3 exists to eliminate.
type IssueSummary struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Status    Status     `json:"status,omitempty"`
	Priority  int        `json:"priority"` // No omitempty: 0 is valid (P0/critical)
	IssueType IssueType  `json:"issue_type,omitempty"`
	Assignee  string     `json:"assignee,omitempty"`
	Pinned    bool       `json:"pinned,omitempty"`
	Labels    []string   `json:"labels,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`

	// ===== Wisp-plane markers =====
	// A summary-backed list renders wisps as well as durable beads (see the
	// doc comment above), and these four are what distinguish one. Dropping
	// them would make a wisp indistinguishable from a durable bead in
	// `bd list --json` while every other key stayed identical.
	Ephemeral    bool         `json:"ephemeral,omitempty"`
	NoHistory    bool         `json:"no_history,omitempty"`
	WispType     WispType     `json:"wisp_type,omitempty"`
	StorageClass StorageClass `json:"storage_class,omitempty"`
}

// ComputeContentHash creates a deterministic hash of the issue's content.
// Uses all substantive fields (excluding ID, timestamps, and compaction metadata)
// to ensure that identical content produces identical hashes across all clones.
func (i *Issue) ComputeContentHash() string {
	h := sha256.New()
	w := hashFieldWriter{h}

	// Core fields in stable order
	w.str(i.Title)
	w.str(i.Description)
	w.str(i.Design)
	w.str(i.AcceptanceCriteria)
	w.str(i.Notes)
	w.str(i.SpecID)
	w.str(string(i.Status))
	w.int(i.Priority)
	w.str(string(i.IssueType))
	w.str(i.Assignee)
	w.str(i.Owner)
	w.str(i.CreatedBy)

	// Optional fields
	w.strPtr(i.ExternalRef)
	w.str(i.SourceSystem)
	w.flag(i.Pinned, "pinned")
	w.str(string(i.Metadata)) // Include metadata in content hash
	w.flag(i.IsTemplate, "template")

	// Bonded molecules
	for _, br := range i.BondedFrom {
		w.str(br.SourceID)
		w.str(br.BondType)
		w.str(br.BondPoint)
	}

	// Gate fields for async coordination
	w.str(i.AwaitType)
	w.str(i.AwaitID)
	w.duration(i.Timeout)
	for _, waiter := range i.Waiters {
		w.str(waiter)
	}

	// Molecule type
	w.str(string(i.MolType))

	// Work type
	w.str(string(i.WorkType))

	// Event fields
	w.str(i.EventKind)
	w.str(i.Actor)
	w.str(i.Target)
	w.str(i.Payload)

	return fmt.Sprintf("%x", h.Sum(nil))
}

// hashFieldWriter provides helper methods for writing fields to a hash.
// Each method writes the value followed by a null separator for consistency.
type hashFieldWriter struct {
	h hash.Hash
}

func (w hashFieldWriter) str(s string) {
	w.h.Write([]byte(s))
	w.h.Write([]byte{0})
}

func (w hashFieldWriter) int(n int) {
	w.h.Write([]byte(fmt.Sprintf("%d", n)))
	w.h.Write([]byte{0})
}

func (w hashFieldWriter) strPtr(p *string) {
	if p != nil {
		w.h.Write([]byte(*p))
	}
	w.h.Write([]byte{0})
}

func (w hashFieldWriter) duration(d time.Duration) {
	w.h.Write([]byte(fmt.Sprintf("%d", d)))
	w.h.Write([]byte{0})
}

func (w hashFieldWriter) flag(b bool, label string) {
	if b {
		w.h.Write([]byte(label))
	}
	w.h.Write([]byte{0})
}

// MaxFieldLen is the maximum length (in characters) of common bounded text
// fields, matching their VARCHAR(255) columns.
const MaxFieldLen = 255

// ErrFieldTooLong is returned when a bounded text field exceeds MaxFieldLen
// characters. Callers can errors.Is it instead of matching a raw backend "data
// too long" string.
var ErrFieldTooLong = errors.New("field exceeds maximum length")

// CheckFieldLen returns ErrFieldTooLong (wrapped with context) when val exceeds
// MaxFieldLen characters. name is the field label used in the message. Length is
// counted in runes, not bytes, so a multibyte value up to MaxFieldLen characters
// fits the VARCHAR(255) column and passes.
func CheckFieldLen(name, val string) error {
	if n := utf8.RuneCountInString(val); n > MaxFieldLen {
		return fmt.Errorf("%w: %s is %d characters (max %d)", ErrFieldTooLong, name, n, MaxFieldLen)
	}
	return nil
}

// MaxTextBytes is the maximum size, in BYTES, of a `TEXT` column — the storage
// ceiling for the values this schema keeps in one rather than in a LONGTEXT.
//
// BYTES, NOT CHARACTERS, which is the one place this differs from MaxFieldLen
// beside it and the reason CheckTextLen does not simply call CheckFieldLen with
// a bigger number: MySQL and Dolt bound a TEXT column by its encoded length, so
// a value of 40000 multi-byte characters overflows it while a value of 65000
// ASCII characters does not.
//
// The large-content columns are deliberately NOT bounded by this — issue
// descriptions and comment bodies are LONGTEXT precisely so an embedded image or
// a captured transcript fits (migrations 0049 and 0065). This is for the columns
// that hold a VALUE rather than a document, `config.value` being the one a front
// door can reach with an arbitrary payload.
const MaxTextBytes = 65535

// CheckTextLen returns ErrFieldTooLong (wrapped with context) when val exceeds
// MaxTextBytes bytes. name is the field label used in the message.
//
// It exists so a front door can refuse an oversized value with a 400 that names
// the member, instead of letting the column refuse it — which arrives as a
// driver error, is classified as a generic 500, and tells the caller nothing it
// could act on.
func CheckTextLen(name, val string) error {
	if n := len(val); n > MaxTextBytes {
		return fmt.Errorf("%w: %s is %d bytes (max %d)", ErrFieldTooLong, name, n, MaxTextBytes)
	}
	return nil
}

// ValidateIssueTitle checks the canonical issue-title requirements. The title
// must be nonempty and at most 500 bytes.
func ValidateIssueTitle(title string) error {
	if len(title) == 0 {
		return fmt.Errorf("title is required")
	}
	if len(title) > 500 {
		return fmt.Errorf("title must be 500 characters or less (got %d)", len(title))
	}
	return nil
}

// ValidateIssuePriority checks that priority is in the canonical P0-P4 range.
func ValidateIssuePriority(priority int) error {
	if priority < 0 || priority > 4 {
		return fmt.Errorf("priority must be between 0 and 4 (got %d)", priority)
	}
	return nil
}

// ValidateIssueEstimatedMinutes checks that a supplied estimate is
// nonnegative. A nil estimate is valid.
func ValidateIssueEstimatedMinutes(estimatedMinutes *int) error {
	if estimatedMinutes != nil && *estimatedMinutes < 0 {
		return fmt.Errorf("estimated_minutes cannot be negative")
	}
	return nil
}

// Validate checks if the issue has valid field values (built-in statuses only)
func (i *Issue) Validate() error {
	return i.ValidateWithCustomStatuses(nil)
}

// ValidateWithCustomStatuses checks if the issue has valid field values,
// allowing custom statuses in addition to built-in ones.
func (i *Issue) ValidateWithCustomStatuses(customStatuses []string) error {
	return i.ValidateWithCustom(customStatuses, nil)
}

// ValidateWithCustom checks if the issue has valid field values,
// allowing custom statuses and types in addition to built-in ones.
func (i *Issue) ValidateWithCustom(customStatuses, customTypes []string) error {
	if err := ValidateIssueTitle(i.Title); err != nil {
		return err
	}
	if err := ValidateIssuePriority(i.Priority); err != nil {
		return err
	}
	if !i.Status.IsValidWithCustom(customStatuses) {
		return fmt.Errorf("invalid status: %s", i.Status)
	}
	if !i.IssueType.IsValidWithCustom(customTypes) {
		return fmt.Errorf("invalid issue type: %s", i.IssueType)
	}
	if err := ValidateIssueEstimatedMinutes(i.EstimatedMinutes); err != nil {
		return err
	}
	// Enforce closed_at invariant: closed_at should be set if and only if status is closed
	if i.Status == StatusClosed && i.ClosedAt == nil {
		return fmt.Errorf("closed issues must have closed_at timestamp")
	}
	if i.Status != StatusClosed && i.ClosedAt != nil {
		return fmt.Errorf("non-closed issues cannot have closed_at timestamp")
	}
	// Validate metadata is well-formed JSON if set (GH#1406)
	if len(i.Metadata) > 0 {
		if !json.Valid(i.Metadata) {
			return fmt.Errorf("metadata must be valid JSON")
		}
	}
	// Ephemeral and NoHistory are mutually exclusive (GH#2619)
	if i.Ephemeral && i.NoHistory {
		return fmt.Errorf("ephemeral and no_history are mutually exclusive")
	}
	// Storage class must be a known value, and a declared class must agree
	// with the wisp-plane flags: wisp-plane records are ephemeral-class by
	// construction, and a durable class on one (or ephemeral class off one)
	// would silently promise semantics the row's plane does not deliver.
	if !i.StorageClass.IsValid() {
		return fmt.Errorf("invalid storage class %q (must be %s)", i.StorageClass, ValidStorageClassNames())
	}
	if i.StorageClass != "" {
		wispPlane := i.Ephemeral || i.NoHistory
		if wispPlane && i.StorageClass != StorageClassEphemeral {
			return fmt.Errorf("storage class %q conflicts with ephemeral/no_history (wisp-plane records are storage class ephemeral)", i.StorageClass)
		}
		if !wispPlane && i.StorageClass == StorageClassEphemeral {
			return fmt.Errorf("storage class ephemeral requires the ephemeral flag (create with --ephemeral)")
		}
	}
	// Bound the VARCHAR(255) assignment columns up front so callers get a typed
	// ErrFieldTooLong rejection instead of a raw backend "data too long" error.
	if err := CheckFieldLen("assignee", i.Assignee); err != nil {
		return err
	}
	if err := CheckFieldLen("owner", i.Owner); err != nil {
		return err
	}
	return nil
}

// ValidateForImport validates the issue for multi-repo import (federation trust model).
// Built-in types are validated (to catch typos). Non-built-in types are trusted
// since the source repo already validated them when the issue was created.
// This implements "trust the chain below you" from the HOP federation model.
func (i *Issue) ValidateForImport(customStatuses []string) error {
	if err := ValidateIssueTitle(i.Title); err != nil {
		return err
	}
	if err := ValidateIssuePriority(i.Priority); err != nil {
		return err
	}
	if !i.Status.IsValidWithCustom(customStatuses) {
		return fmt.Errorf("invalid status: %s", i.Status)
	}
	// Issue type validation: federation trust model
	// Only validate built-in types (catch typos like "tsak" vs "task")
	// Trust non-built-in types from source repo
	if i.IssueType != "" && i.IssueType.IsValid() {
		// Built-in type - it's valid
	} else if i.IssueType != "" && !i.IssueType.IsValid() {
		// Non-built-in type - trust it (child repo already validated)
	}
	if err := ValidateIssueEstimatedMinutes(i.EstimatedMinutes); err != nil {
		return err
	}
	// Enforce closed_at invariant
	if i.Status == StatusClosed && i.ClosedAt == nil {
		return fmt.Errorf("closed issues must have closed_at timestamp")
	}
	if i.Status != StatusClosed && i.ClosedAt != nil {
		return fmt.Errorf("non-closed issues cannot have closed_at timestamp")
	}
	// Validate metadata is well-formed JSON if set (GH#1406)
	if len(i.Metadata) > 0 {
		if !json.Valid(i.Metadata) {
			return fmt.Errorf("metadata must be valid JSON")
		}
	}
	// Bound the VARCHAR(255) assignment columns on the import path too, so an
	// over-length assignee/owner is rejected here instead of by the backend.
	if err := CheckFieldLen("assignee", i.Assignee); err != nil {
		return err
	}
	if err := CheckFieldLen("owner", i.Owner); err != nil {
		return err
	}
	return nil
}

// SetDefaults applies default values for fields that may be omitted during deserialization.
// Call this after json.Unmarshal to ensure missing fields have proper defaults:
//   - Status: defaults to StatusOpen if empty
//   - Priority: defaults to 2 if zero (note: P0 issues must explicitly set priority=0)
//   - IssueType: defaults to TypeTask if empty
func (i *Issue) SetDefaults() {
	if i.Status == "" {
		i.Status = StatusOpen
	}
	// Note: priority 0 (P0) is a valid value, so we can't distinguish between
	// "explicitly set to 0" and "omitted". We treat priority 0 as P0,
	// not as "use default". P0 issues are explicitly marked.
	// Priority default of 2 only applies to new issues via Create, not import.
	if i.IssueType == "" {
		i.IssueType = TypeTask
	}
}

// NormalizeOptionalTimestampsToUTC converts every set optional timestamp to UTC
// in place. CreatedAt and UpdatedAt are value fields normalized separately by
// the insert paths; the optional pointer timestamps below were previously left
// in their original location. An offset-bearing value imported from JSONL — for
// example a closed_at carrying a -04:00 offset from an older SQLite-era export —
// was therefore stored with its local wall-clock digits relabeled UTC, shifting
// the recorded instant by the offset. Normalizing to UTC here matches how
// CreatedAt/UpdatedAt are already handled and keeps every timestamp on a row
// referring to the same absolute instant. Fixes #5765.
func (i *Issue) NormalizeOptionalTimestampsToUTC() {
	for _, ts := range []**time.Time{
		&i.StartedAt, &i.ClosedAt, &i.CompactedAt,
		&i.DueAt, &i.DeferUntil, &i.LeaseExpiresAt, &i.HeartbeatAt,
	} {
		if *ts != nil {
			utc := (*ts).UTC()
			*ts = &utc
		}
	}
}

// Status represents the current state of an issue
type Status string

// Issue status constants
const (
	StatusOpen       Status = "open"
	StatusInProgress Status = "in_progress"
	StatusBlocked    Status = "blocked"
	StatusDeferred   Status = "deferred" // Deliberately put on ice for later
	StatusClosed     Status = "closed"
	StatusPinned     Status = "pinned" // Persistent bead that stays open indefinitely
	StatusHooked     Status = "hooked" // Work actively claimed by a worker
)

// AllStatuses lists the built-in issue statuses (excludes custom statuses). It
// is the single source consulted by Status.IsValid and the `bd schema` enum, so
// adding a status here surfaces it in both validation and the published schema.
var AllStatuses = []Status{
	StatusOpen, StatusInProgress, StatusBlocked, StatusDeferred,
	StatusClosed, StatusPinned, StatusHooked,
}

// IsValid checks if the status value is valid (built-in statuses only)
func (s Status) IsValid() bool {
	return slices.Contains(AllStatuses, s)
}

// IsValidWithCustom checks if the status is valid, including custom statuses.
// Custom statuses are user-defined via bd config set status.custom "status1,status2,..."
func (s Status) IsValidWithCustom(customStatuses []string) bool {
	// First check built-in statuses
	if s.IsValid() {
		return true
	}
	// Then check custom statuses
	for _, custom := range customStatuses {
		if string(s) == custom {
			return true
		}
	}
	return false
}

// IsValidWithCustomStatuses checks if the status is valid, including typed custom statuses.
func (s Status) IsValidWithCustomStatuses(customStatuses []CustomStatus) bool {
	if s.IsValid() {
		return true
	}
	for _, cs := range customStatuses {
		if string(s) == cs.Name {
			return true
		}
	}
	return false
}

// StatusCategory defines how a custom status behaves in views and commands.
type StatusCategory string

const (
	// CategoryActive statuses appear in bd ready and default bd list.
	CategoryActive StatusCategory = "active"
	// CategoryWIP statuses are excluded from bd ready but visible in default bd list.
	CategoryWIP StatusCategory = "wip"
	// CategoryDone statuses are excluded from bd ready and default bd list.
	CategoryDone StatusCategory = "done"
	// CategoryFrozen statuses are excluded from bd ready and default bd list.
	CategoryFrozen StatusCategory = "frozen"
	// CategoryUnspecified is assigned when no category is provided (backward compat).
	// Behaves like current behavior: valid, visible in default bd list, absent from bd ready.
	CategoryUnspecified StatusCategory = "unspecified"
)

// validCategories is the set of user-assignable categories (excludes CategoryUnspecified).
var validCategories = map[StatusCategory]bool{
	CategoryActive: true,
	CategoryWIP:    true,
	CategoryDone:   true,
	CategoryFrozen: true,
}

// CustomStatus represents a user-defined status with its behavioral category.
type CustomStatus struct {
	Name     string         `json:"name"`
	Category StatusCategory `json:"category"`
}

// statusNameRegexp validates custom status names: letter-first, lowercase alphanumeric with hyphens/underscores.
var statusNameRegexp = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// maxCustomStatuses is the maximum number of custom statuses allowed.
const maxCustomStatuses = 50

// builtInStatusNames contains all built-in status names in lowercase for collision detection.
var builtInStatusNames = map[string]bool{
	"open": true, "in_progress": true, "blocked": true,
	"deferred": true, "closed": true, "pinned": true, "hooked": true,
}

// ParseCustomStatusConfig parses a status.custom config value into typed CustomStatus entries.
// Supports both legacy flat format ("foo,bar") and category-annotated format ("foo:active,bar:wip").
// Statuses without a category annotation get CategoryUnspecified (backward compatible).
func ParseCustomStatusConfig(value string) ([]CustomStatus, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}

	parts := strings.Split(value, ",")
	var result []CustomStatus
	seen := make(map[string]bool)

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		var name string
		var category StatusCategory

		// Split on first colon only
		if idx := strings.IndexByte(part, ':'); idx >= 0 {
			name = part[:idx]
			catStr := part[idx+1:]
			if catStr == "" {
				return nil, fmt.Errorf("invalid custom status %q: trailing colon with empty category", part)
			}
			category = StatusCategory(catStr)
			if !validCategories[category] {
				return nil, fmt.Errorf("invalid category %q for status %q: must be one of active, wip, done, frozen", catStr, name)
			}
		} else {
			name = part
			category = CategoryUnspecified
		}

		if !statusNameRegexp.MatchString(name) {
			return nil, fmt.Errorf("invalid status name %q: must match [a-z][a-z0-9_-]* (lowercase, letter-first, no spaces)", name)
		}

		if builtInStatusNames[strings.ToLower(name)] {
			return nil, fmt.Errorf("custom status %q collides with built-in status", name)
		}

		if seen[name] {
			return nil, fmt.Errorf("duplicate custom status name %q", name)
		}
		seen[name] = true

		result = append(result, CustomStatus{Name: name, Category: category})
	}

	if len(result) > maxCustomStatuses {
		return nil, fmt.Errorf("too many custom statuses (%d): maximum is %d", len(result), maxCustomStatuses)
	}

	return result, nil
}

// CustomStatusNames extracts just the name strings from a slice of CustomStatus.
// Useful for backward-compatible callers that only need names for validation.
func CustomStatusNames(statuses []CustomStatus) []string {
	if len(statuses) == 0 {
		return nil
	}
	names := make([]string, len(statuses))
	for i, s := range statuses {
		names[i] = s.Name
	}
	return names
}

// CustomStatusesByCategory returns custom statuses filtered by the given category.
func CustomStatusesByCategory(statuses []CustomStatus, category StatusCategory) []CustomStatus {
	var result []CustomStatus
	for _, s := range statuses {
		if s.Category == category {
			result = append(result, s)
		}
	}
	return result
}

// BuiltInStatusCategory returns the category for a built-in status.
func BuiltInStatusCategory(status Status) StatusCategory {
	switch status {
	case StatusOpen:
		return CategoryActive
	case StatusInProgress, StatusBlocked, StatusHooked:
		return CategoryWIP
	case StatusClosed:
		return CategoryDone
	case StatusDeferred, StatusPinned:
		return CategoryFrozen
	default:
		return CategoryUnspecified
	}
}

// IssueType categorizes the kind of work
type IssueType string

// Core work type constants - these are the built-in types that beads validates.
// All other types require configuration via types.custom in config.yaml.
const (
	TypeBug       IssueType = "bug"
	TypeFeature   IssueType = "feature"
	TypeTask      IssueType = "task"
	TypeEpic      IssueType = "epic"
	TypeChore     IssueType = "chore"
	TypeDecision  IssueType = "decision"
	TypeMessage   IssueType = "message"
	TypeMolecule  IssueType = "molecule"  // Molecule type for swarm coordination (internal use)
	TypeGate      IssueType = "gate"      // Gate type for async coordination (bd gate, formula gates)
	TypeSpike     IssueType = "spike"     // Timeboxed investigation to reduce uncertainty
	TypeStory     IssueType = "story"     // User story describing a feature from the user's perspective
	TypeMilestone IssueType = "milestone" // Marks completion of a set of related issues (no work itself)
)

// TypeEvent is a system-internal type used by set-state for audit trail beads.
// Originally an orchestrator type, promoted to built-in internal type. It is not a
// core work type (not in IsValid) but is accepted by IsValidWithCustom /
// ValidateWithCustom and treated as built-in for hydration trust (GH#1356).
const TypeEvent IssueType = "event"

// Note: Most orchestrator types (convoy, merge-request, slot, agent, role, rig)
// were removed from beads core. They are now purely custom types with no built-in constants.
// Use string literals like types.IssueType("convoy") if needed, and configure types.custom.
// molecule, gate, and event were re-promoted to built-in because bd commands rely on them:
//   - molecule: bd mol pour/wisp/bond (swarm coordination)
//   - gate: bd gate create/check/resolve, formula gate steps (GH#3213)
//   - event: set-state audit trail beads (GH#1356)
// (message was re-promoted to built-in for inter-agent communication — GH#1347.)

// AllIssueTypes lists the built-in issue types (excludes TypeEvent and custom
// types, matching IssueType.IsValid). Single source for IsValid and the
// `bd schema` enum.
var AllIssueTypes = []IssueType{
	TypeBug, TypeFeature, TypeTask, TypeEpic, TypeChore, TypeDecision,
	TypeMessage, TypeMolecule, TypeGate, TypeSpike, TypeStory, TypeMilestone,
}

// IsValid checks if the issue type is a core work type.
// Core work types (bug, feature, task, epic, chore, decision, message, spike, story, milestone)
// and internal types (molecule, gate) are built-in. Other types require types.custom configuration.
func (t IssueType) IsValid() bool {
	return slices.Contains(AllIssueTypes, t)
}

// IsBuiltIn returns true for core work types and system-internal types
// (i.e. TypeEvent). Used during multi-repo hydration to determine trust:
// - Built-in/internal types: validate (catch typos)
// - Custom types (!IsBuiltIn): trust from source repo
func (t IssueType) IsBuiltIn() bool {
	return t.IsValid() || t == TypeEvent
}

// IsValidWithCustom checks if the issue type is valid, including custom types.
// Custom types are user-defined via bd config set types.custom "type1,type2,..."
func (t IssueType) IsValidWithCustom(customTypes []string) bool {
	if t.IsBuiltIn() {
		return true
	}
	// Check user-configured custom types
	for _, custom := range customTypes {
		if string(t) == custom {
			return true
		}
	}
	return false
}

// Normalize maps issue type aliases to their canonical form.
// For example, "enhancement" -> "feature".
// Case-insensitive to match util.NormalizeIssueType behavior.
func (t IssueType) Normalize() IssueType {
	switch strings.ToLower(string(t)) {
	case "enhancement", "feat":
		return TypeFeature
	case "dec", "adr":
		return TypeDecision
	case "investigation", "timebox":
		return TypeSpike
	case "user-story", "user_story":
		return TypeStory
	case "ms":
		return TypeMilestone
	default:
		return t
	}
}

// RequiredSection describes a recommended section for an issue type.
// Used by bd lint and bd create --validate for template validation.
type RequiredSection struct {
	Heading string // Markdown heading, e.g., "## Steps to Reproduce"
	Hint    string // Guidance for what to include
}

// RequiredSections returns the recommended sections for this issue type.
// Returns nil for types with no specific section requirements.
func (t IssueType) RequiredSections() []RequiredSection {
	switch t {
	case TypeBug:
		return []RequiredSection{
			{Heading: "## Steps to Reproduce", Hint: "Describe how to reproduce the bug"},
			{Heading: "## Acceptance Criteria", Hint: "Define criteria to verify the fix"},
		}
	case TypeTask, TypeFeature, TypeStory:
		return []RequiredSection{
			{Heading: "## Acceptance Criteria", Hint: "Define criteria to verify completion"},
		}
	case TypeEpic:
		return []RequiredSection{
			{Heading: "## Success Criteria", Hint: "Define high-level success criteria"},
		}
	case TypeDecision:
		return []RequiredSection{
			{Heading: "## Decision", Hint: "Summarize what was decided"},
			{Heading: "## Rationale", Hint: "Explain why this option was chosen"},
			{Heading: "## Alternatives Considered", Hint: "List alternatives and why they were rejected"},
		}
	case TypeSpike:
		return []RequiredSection{
			{Heading: "## Goal", Hint: "What question does this spike answer?"},
			{Heading: "## Findings", Hint: "What was learned? (fill in when complete)"},
		}
	default:
		// Chore, milestone, and custom types have no required sections
		return nil
	}
}

// MolType categorizes the molecule type for swarm coordination
type MolType string

// MolType constants
const (
	MolTypeSwarm  MolType = "swarm"  // Swarm molecule: coordinated multi-worker work
	MolTypePatrol MolType = "patrol" // Patrol molecule: recurring operational work
	MolTypeWork   MolType = "work"   // Work molecule: regular assigned work (default)
)

// validMolTypes is the canonical value list; IsValid and ValidMolTypeNames
// both derive from it so the two cannot drift.
var validMolTypes = []MolType{MolTypeSwarm, MolTypePatrol, MolTypeWork}

// IsValid checks if the mol type value is valid
func (m MolType) IsValid() bool {
	if m == "" {
		return true // empty is valid (defaults to work)
	}
	return slices.Contains(validMolTypes, m)
}

// ValidMolTypeNames enumerates the accepted mol-type values for error messages.
func ValidMolTypeNames() string {
	return joinNamesWithOr(validMolTypes)
}

// ValidMolTypes returns the accepted non-empty mol-type values, in canonical
// order, as a copy the caller may keep.
func ValidMolTypes() []MolType { return slices.Clone(validMolTypes) }

// WispType categorizes ephemeral wisps for TTL-based compaction (gt-9br)
type WispType string

// WispType constants - see WISP-COMPACTION-POLICY.md for TTL assignments
const (
	// Category 1: High-churn, low forensic value (TTL: 6h)
	WispTypeHeartbeat WispType = "heartbeat" // Liveness pings
	WispTypePing      WispType = "ping"      // Health check ACKs

	// Category 2: Operational state (TTL: 24h)
	WispTypePatrol   WispType = "patrol"    // Patrol cycle reports
	WispTypeGCReport WispType = "gc_report" // Garbage collection reports

	// Category 3: Significant events (TTL: 7d)
	WispTypeRecovery   WispType = "recovery"   // Force-kill, recovery actions
	WispTypeError      WispType = "error"      // Error reports
	WispTypeEscalation WispType = "escalation" // Human escalations
)

// validWispTypes is the canonical value list; IsValid and ValidWispTypeNames
// both derive from it so the two cannot drift.
var validWispTypes = []WispType{
	WispTypeHeartbeat, WispTypePing, WispTypePatrol, WispTypeGCReport,
	WispTypeRecovery, WispTypeError, WispTypeEscalation,
}

// IsValid checks if the wisp type value is valid
func (w WispType) IsValid() bool {
	if w == "" {
		return true // empty is valid (uses default TTL)
	}
	return slices.Contains(validWispTypes, w)
}

// ValidWispTypeNames enumerates the accepted wisp-type values for error messages.
func ValidWispTypeNames() string {
	return joinNamesWithOr(validWispTypes)
}

// ValidWispTypes returns the accepted non-empty wisp-type values, in canonical
// order, as a copy the caller may keep.
func ValidWispTypes() []WispType { return slices.Clone(validWispTypes) }

// StorageClass is the create-selected marker for a record's history and
// replication contract. Persistence plane transitions preserve the marker
// except for normalization required by demotion or promotion. The effective
// class can change with the plane when the marker is empty.
type StorageClass string

const (
	// StorageClassVersioned is the default durable, replicated-with-history
	// class. It serializes as the empty storage_class value.
	StorageClassVersioned StorageClass = "versioned"
	// StorageClassUnversioned is durable and interchanged with no revision-
	// history promise: only current state is retained and replicated.
	StorageClassUnversioned StorageClass = "unversioned"
	// StorageClassEphemeral is operational state that is never exported and
	// never replicated — typically TTL-bounded, though not always:
	// no-history rows are class-ephemeral yet TTL-exempt. The existing
	// wisp/lease planes have this character.
	StorageClassEphemeral StorageClass = "ephemeral"
)

// PersistenceMode selects an issue's storage plane and retention behavior.
// Unlike StorageClass, it has no unset value; callers represent omission
// separately from an explicit requested mode.
type PersistenceMode string

const (
	// PersistenceModePersistent selects persistent storage. Existing
	// unversioned records remain unversioned when this mode is selected.
	PersistenceModePersistent PersistenceMode = "persistent"
	// PersistenceModeEphemeral selects ephemeral storage.
	PersistenceModeEphemeral PersistenceMode = "ephemeral"
	// PersistenceModeNoHistory selects ephemeral storage without history.
	PersistenceModeNoHistory PersistenceMode = "no_history"
)

var validPersistenceModes = []PersistenceMode{
	PersistenceModePersistent,
	PersistenceModeEphemeral,
	PersistenceModeNoHistory,
}

// IsValid reports whether a persistence mode is a known explicit value.
// Empty is invalid because it would be indistinguishable from an omitted mode.
func (m PersistenceMode) IsValid() bool {
	return slices.Contains(validPersistenceModes, m)
}

// ErrUnversionedWispMove is NormalizePersistenceMode's refusal to move an
// unversioned record to a wisp mode. The record is sound and the requested
// move is what is refused, so callers can classify it apart from the
// row-invariant errors the function also returns.
var ErrUnversionedWispMove = errors.New("cannot move unversioned record")

// NormalizePersistenceMode maps a requested mode from current to its exact
// persistence fields without mutating an issue. The returned values are
// Ephemeral, NoHistory, and StorageClass, respectively. Plane and retention
// changes preserve the create-selected class. Promotion clears an explicit
// ephemeral class marker to select normalized versioned storage. An
// unversioned record may remain persistent but cannot move to a wisp mode
// (ErrUnversionedWispMove).
func NormalizePersistenceMode(current Issue, mode PersistenceMode) (bool, bool, StorageClass, error) {
	if !mode.IsValid() {
		return false, false, "", fmt.Errorf("invalid persistence mode %q", mode)
	}
	if current.Ephemeral && current.NoHistory {
		return false, false, "", fmt.Errorf("ephemeral and no_history are mutually exclusive")
	}
	if !current.StorageClass.IsValid() {
		return false, false, "", fmt.Errorf("invalid storage class %q", current.StorageClass)
	}
	wispPlane := current.Ephemeral || current.NoHistory
	if wispPlane && current.StorageClass != "" && current.StorageClass != StorageClassEphemeral {
		return false, false, "", fmt.Errorf("storage class %q conflicts with ephemeral/no_history", current.StorageClass)
	}
	if !wispPlane && current.StorageClass == StorageClassEphemeral {
		return false, false, "", fmt.Errorf("storage class ephemeral requires ephemeral or no_history")
	}
	if current.StorageClass == StorageClassUnversioned && mode != PersistenceModePersistent {
		return false, false, "", fmt.Errorf("%w to persistence mode %q", ErrUnversionedWispMove, mode)
	}
	if persistenceMode(current) == mode {
		return current.Ephemeral, current.NoHistory, current.StorageClass, nil
	}

	switch mode {
	case PersistenceModePersistent:
		storageClass := current.StorageClass
		if storageClass == StorageClassEphemeral {
			storageClass = ""
		}
		return false, false, storageClass, nil
	case PersistenceModeEphemeral:
		storageClass := current.StorageClass
		if storageClass == StorageClassVersioned {
			storageClass = ""
		}
		return true, false, storageClass, nil
	case PersistenceModeNoHistory:
		storageClass := current.StorageClass
		if storageClass == StorageClassVersioned {
			storageClass = ""
		}
		return false, true, storageClass, nil
	default:
		return false, false, "", fmt.Errorf("invalid persistence mode %q", mode)
	}
}

// validStorageClasses is the canonical value list; IsValid,
// ParseStorageClass, and ValidStorageClassNames all derive from it.
var validStorageClasses = []StorageClass{
	StorageClassVersioned, StorageClassUnversioned, StorageClassEphemeral,
}

// IsValid reports whether the storage class value is valid. Empty is valid:
// its effective class is ephemeral for Ephemeral or NoHistory rows and
// versioned otherwise.
func (s StorageClass) IsValid() bool {
	if s == "" {
		return true
	}
	return slices.Contains(validStorageClasses, s)
}

// ValidStorageClassNames enumerates the accepted values for error messages.
func ValidStorageClassNames() string {
	return joinNamesWithOr(validStorageClasses)
}

// ParseStorageClass validates a user-supplied storage-class value (flag or
// config). Empty is rejected here — callers that allow "unset" check for
// empty before parsing.
func ParseStorageClass(v string) (StorageClass, error) {
	s := StorageClass(v)
	if s == "" || !s.IsValid() {
		return "", fmt.Errorf("invalid storage class %q (must be %s)", v, ValidStorageClassNames())
	}
	return s, nil
}

// Normalize maps the explicit versioned spelling to unset: the two are
// semantically identical and the marker is omitted when versioned in storage
// cells and serialized records alike. Both insert stacks call this so
// the database never persists the literal "versioned".
func (s StorageClass) Normalize() StorageClass {
	if s == StorageClassVersioned {
		return ""
	}
	return s
}

// EffectiveStorageClass resolves the record's class: an explicit declaration
// wins; otherwise wisp-plane records (Ephemeral or NoHistory) are ephemeral
// and everything else is versioned.
func (i *Issue) EffectiveStorageClass() StorageClass {
	if i.StorageClass != "" {
		return i.StorageClass
	}
	if i.Ephemeral || i.NoHistory {
		return StorageClassEphemeral
	}
	return StorageClassVersioned
}

func persistenceMode(i Issue) PersistenceMode {
	if i.NoHistory {
		return PersistenceModeNoHistory
	}
	if i.Ephemeral {
		return PersistenceModeEphemeral
	}
	return PersistenceModePersistent
}

// joinNamesWithOr formats a value list as "a, b, or c" for error messages.
func joinNamesWithOr[T ~string](names []T) string {
	strs := make([]string, len(names))
	for i, n := range names {
		strs[i] = string(n)
	}
	if len(strs) == 1 {
		return strs[0]
	}
	return strings.Join(strs[:len(strs)-1], ", ") + ", or " + strs[len(strs)-1]
}

// WorkType categorizes how work assignment operates for a bead (Decision 006)
type WorkType string

// WorkType constants
const (
	WorkTypeMutex           WorkType = "mutex"            // One worker, exclusive assignment (default)
	WorkTypeOpenCompetition WorkType = "open_competition" // Many submit, buyer picks
)

// IsValid checks if the work type value is valid
func (w WorkType) IsValid() bool {
	switch w {
	case WorkTypeMutex, WorkTypeOpenCompetition, "":
		return true // empty is valid (defaults to mutex)
	}
	return false
}

// Dependency represents a relationship between issues
type Dependency struct {
	// ID is the dependency row's deterministic surrogate primary key,
	// depid.New(issue_id, target) — a UUIDv5 that is stable and globally unique
	// across the durable and wisp dependency tables. Populated only by reads
	// that select it (e.g. GetDependentRecords, which keysets on it); left empty
	// by the source-keyed reads that never needed it.
	ID          string         `json:"id,omitempty"`
	IssueID     string         `json:"issue_id"`
	DependsOnID string         `json:"depends_on_id"`
	Type        DependencyType `json:"type"`
	CreatedAt   time.Time      `json:"created_at"`
	CreatedBy   string         `json:"created_by,omitempty"`
	// Metadata contains type-specific edge data (JSON blob)
	// Examples: similarity scores, approval details, skill proficiency
	Metadata string `json:"metadata,omitempty"`
	// ThreadID groups conversation edges for efficient thread queries
	// For replies-to edges, this identifies the conversation root
	ThreadID string `json:"thread_id,omitempty"`
}

// DependencyCounts holds an issue's outgoing and incoming `blocks` edge
// counts, as issueops.GetDependencyCountsInTx computes them for ReadyItem
// (bd ready --explain) and the claim path: `type = 'blocks'` edge rows in each
// direction, summed across the durable and wisp dependency planes. Edges of
// every other type are not counted, and neither is status-filtered: these are
// not "open dependents". They are edge-row sums, not distinct-far-end counts,
// so they can differ from IssueWithCounts' blocks-only work-row counts (which
// sqlbuild.SearchCountsSQL computes) as well as from a detail view, which
// counts every edge type (IssueDetails.DependencyCount / DependentCount) and
// so can carry a different number under the same JSON name (bd-dh3uij,
// GH#5688).
type DependencyCounts struct {
	DependencyCount int `json:"dependency_count"` // Outgoing `blocks` edges: the issues this one is blocked by
	DependentCount  int `json:"dependent_count"`  // Incoming `blocks` edges: the issues this one blocks
}

// IssueWithDependencyMetadata extends Issue with dependency relationship type
// Note: We explicitly include all Issue fields to ensure proper JSON marshaling
type IssueWithDependencyMetadata struct {
	Issue
	DependencyType DependencyType `json:"dependency_type"`
}

// IssueWithCounts extends Issue with dependency relationship counts
type IssueWithCounts struct {
	*Issue
	// DependencyCount and DependentCount are the work row's cardinalities:
	// outgoing and incoming `blocks` edges, whatever the far end's status
	// (DependencyCounts). Other edge types (parent-child, discovered-from,
	// related, ...) are not counted, so DependencyCount can be smaller than
	// len(Issue.Dependencies), which carries every type, and an epic whose
	// dependents are all children has DependentCount 0. IssueDetails reuses
	// both JSON names for every edge type; a caller that needs that number,
	// or a status-filtered one, reads the detail view or the dependency
	// listings, never this row (bd-dh3uij, GH#5688). Under SkipCounts both
	// are zero because nothing was computed.
	DependencyCount int `json:"dependency_count"`
	// DependentCount: incoming `blocks` edges only, any status; IssueDetails'
	// dependent_count is every edge type (see DependencyCount above).
	DependentCount int     `json:"dependent_count"`
	CommentCount   int     `json:"comment_count"`
	Parent         *string `json:"parent,omitempty"` // Computed parent from parent-child dep (bd-ym8c)

	// CommentsOmitted is the list row's half of the ga-clgh contract
	// IssueDetails.CommentsOmitted states for the detail view, and it is set
	// under exactly the same rule: true only when CommentCount is nonzero AND
	// the embedded Issue.Comments was left nil, never alongside a populated
	// slice and never on a zero count.
	//
	// A LIST ROW NEEDS IT MORE THAN A DETAIL VIEW DOES (be-73x). A caller
	// grepping a whole listing for a phrase that lives in a comment gets a
	// plausible NON-ZERO answer with the matching rows missing — the shape
	// that invites no suspicion at all, unlike an empty result. Without this
	// marker nothing in the page says the text was never in scope.
	//
	// The comment BODIES ride on the embedded Issue.Comments, which already
	// carries the `comments` key for export/import; this type adds only the
	// marker, so a row that was hydrated and a row that was not are told
	// apart by a field rather than by the caller remembering what it asked
	// for.
	//
	// WHICH SURFACES SET IT, because this type is shared by more than the
	// listing and an absent marker means different things on them. It is set
	// by the page epilogue behind issueops.Reader.List — `bd list --json` on
	// both routes, its --ready arm included, `bd search --json` on every
	// route, and GET /v0/beads/issues. It is
	// NOT set by Reader.Ready (GET /v0/beads/ready) or by the claim response
	// that returns this type, so on those an absent marker says nothing about
	// whether a row's comments exist: read comment_count there. Extending the
	// marker to them is be-ozp.
	CommentsOmitted *bool `json:"comments_omitted,omitempty"`
}

// IssueDetails extends Issue with labels, dependencies, dependents, and comments.
// Used for JSON serialization in bd show and RPC responses.
type IssueDetails struct {
	Issue
	Labels       []string                       `json:"labels,omitempty"`
	Dependencies []*IssueWithDependencyMetadata `json:"dependencies,omitempty"`
	Dependents   []*IssueWithDependencyMetadata `json:"dependents,omitempty"`
	Comments     []*Comment                     `json:"comments,omitempty"`
	Parent       *string                        `json:"parent,omitempty"`

	// Cardinality fields — emitted by default (count-only mode).
	// Slice fields (Dependents, Comments) are nil when count-only is active.
	// Use --include-dependents / --include-comments to populate the slices.
	//
	// DependentCount and DependencyCount count every edge type, whatever the
	// far end's status: one per distinct far end, so an edge held in both
	// dependency planes counts once (issueops.CountDependencyEdgesInTx). They
	// share their JSON names with IssueWithCounts' work-row counts, which
	// count `blocks` edges alone, so `bd show` and `bd list` can disagree on
	// the same issue by design (bd-dh3uij, GH#5688).
	DependentCount *int64 `json:"dependent_count,omitempty"`
	// DependencyCount: every edge type, one per distinct dependency, including
	// the UnresolvableDependencies the Dependencies slice cannot list; not
	// IssueWithCounts' blocks-only dependency_count.
	DependencyCount *int64 `json:"dependency_count,omitempty"`
	CommentCount    *int64 `json:"comment_count,omitempty"`

	// CommentsOmitted is set true only when CommentCount is nonzero AND
	// Comments was left nil (count-only mode, no --include-comments). Without
	// it, a positive CommentCount with no Comments key reads as a client bug,
	// and a caller checking only `.comments` sees `null`/absent and concludes
	// "no comments" — both wrong (ga-clgh). Never set alongside a populated
	// Comments slice or a zero count: a true empty stays plain omission.
	CommentsOmitted *bool `json:"comments_omitted,omitempty"`

	// GatedBy names the gates actively blocking this issue — the derived
	// GATED decoration `bd show` renders in its header, as data. ADDITIVE and
	// omitted when empty: nothing else on this view changes shape, and the
	// stored status stays whatever it is (an open issue an open gate blocks
	// still reads "open" here). The rule is types.GatesHolding — the gate
	// clause of the readiness query's is_blocked column, subject half
	// included — so a nonempty list means `bd ready` withholds the issue on a
	// gate's account, and a closed or pinned issue carries no gated_by at all.
	// The converse does not hold: only the issue's own edges count, so a child
	// of a gated parent, which `bd ready` withholds through the parent-child
	// leg, carries no gated_by.
	GatedBy []GateRef `json:"gated_by,omitempty"`

	// UnresolvableDependencies / UnresolvableDependents count the edges
	// DependencyCount / DependentCount include that the Dependencies /
	// Dependents slices could not represent, because the issue on the far
	// end has no row in this database: a cross-repo id or an `external:`
	// reference, both of which live in the one dependency target column
	// carrying no foreign key into issues (issueops.IsExternalDepTarget).
	// The edge is real and correctly stored; only its far end is
	// unreachable from here, so the enumeration drops it while the count
	// keeps it.
	//
	// Without these, the count is a number with no referent (be-lpi): a
	// caller reads `dependency_count: 1` beside `dependencies: null`,
	// finds nothing in `bd dep list`, and concludes the count is phantom.
	// It is not — `bd dep list <id> <id>` shows the raw edge record.
	//
	// Set only when the slice was actually READ and came back short. A
	// failed or skipped read leaves them unset, because "could not be
	// represented" and "was never fetched" must not collapse into one
	// signal — the same distinction CommentsOmitted draws above.
	// UnresolvableDependents is therefore set only under
	// DetailOptions.IncludeDependents, where the rows are collected.
	//
	// That gate is on this field only, and the two planes disagree because of
	// it: `bd show` in text mode reads dependents unconditionally, so a human
	// always sees the inbound notice, while a --json caller sees this field
	// only with --include-dependents (itself --json only). Recorded rather
	// than fixed — the per-field restriction above is the correct half, and
	// suppressing the text notice to match would lose a disclosure that is
	// already sound.
	UnresolvableDependencies *int64 `json:"unresolvable_dependencies,omitempty"`
	UnresolvableDependents   *int64 `json:"unresolvable_dependents,omitempty"`

	// Epic progress fields (populated only for issue_type=epic with children)
	EpicTotalChildren  *int  `json:"epic_total_children,omitempty"`
	EpicClosedChildren *int  `json:"epic_closed_children,omitempty"`
	EpicCloseable      *bool `json:"epic_closeable,omitempty"`

	// Revision is the detail view's projection of the embedded Issue's
	// RowVersion under a storage-neutral wire name, and it is the ONE place
	// the token is published to a client. Read RowVersion's doc for what the
	// token means: it is EQUALITY-ONLY, its coverage is deliberately PARTIAL,
	// and 0 is a real value rather than an absence.
	//
	// It exists as a projected field rather than a re-tagged RowVersion
	// because RowVersion is json:"-" for a reason that still holds — row_lock
	// is random per write, so serializing it generically would break stable
	// list and export round-trips — and the detail view is the one shape that
	// neither lists nor interchanges. NewIssueDetails is the only door: a
	// literal with an unset Revision serializes a 0 that is indistinguishable
	// from a legacy migration-0054 row, so the projection lives beside the
	// field and not at each caller.
	//
	// IT IS A STRING ON THE WIRE, holding the token's decimal spelling
	// (RevisionToken). The token is drawn from the FULL int64 range, and a JSON
	// number past 2^53 does not survive a JavaScript consumer: it reads back a
	// rounded value, echoes that as its guard, and earns a 409 for a row nobody
	// touched. A string round-trips exactly in every JSON consumer, which is
	// what an equality-only opaque token needs, and it leaves a future backend
	// free to mint a token that is not an int64 at all.
	//
	// NO omitempty. A guarded write that expects "0" matches an un-mutated
	// legacy row and misses any current one, which is correct CAS; omitting
	// the member would leave that client unable to read the value it must
	// send, and would make an absent field mean either "legacy-zero" or "this
	// producer has no token". The legacy migration-0054 value is the string
	// "0", not the empty string.
	Revision string `json:"revision"`
}

// RevisionToken renders an optimistic-concurrency token for the wire.
//
// This and ParseRevisionToken are the ONE spelling of the encoding. The token
// is int64 everywhere inside bd — the row_lock column, Issue.RowVersion, the
// ExpectedVersion guard on the issueops requests — and a decimal string
// everywhere on the wire, because it is opaque and equality-only and a JSON
// number loses the top bits in a JavaScript consumer. Keeping the conversion in
// one pair of functions is what keeps "0" meaning the legacy row rather than
// an absent value.
func RevisionToken(v int64) string {
	return strconv.FormatInt(v, 10)
}

// ParseRevisionToken reads a wire revision token back to the internal int64.
//
// It accepts exactly what RevisionToken emits — the exact inverse of
// strconv.FormatInt — and nothing strconv.ParseInt alone would additionally
// tolerate: no leading "+" (FormatInt never emits one), no leading zero on
// any digit string longer than one character (FormatInt never pads "7" out
// to "007", positive or negative), and never "-0" (FormatInt(0, 10) is "0",
// never "-0"). A caller must echo the token a response carried rather than
// compose one, so anything else is a client that invented a value, and
// reporting that as a parse failure is more useful than guessing at it.
func ParseRevisionToken(s string) (int64, error) {
	if strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("revision token %q: leading \"+\" is not a token RevisionToken ever emits", s)
	}
	digits := s
	negative := strings.HasPrefix(s, "-")
	if negative {
		digits = s[1:]
	}
	if negative && digits == "0" {
		return 0, fmt.Errorf("revision token %q: \"-0\" is not a token RevisionToken ever emits", s)
	}
	if len(digits) > 1 && digits[0] == '0' {
		return 0, fmt.Errorf("revision token %q: a leading zero is not a token RevisionToken ever emits", s)
	}
	return strconv.ParseInt(s, 10, 64)
}

// StateEvent returns the previous value and the event to create before
// swapping the dimension's labels. Only a single matching value is a no-op.
// A duplicate dimension needs a prefix replacement even when one label
// already has the requested value (GH#5657).
func (d *IssueDetails) StateEvent(dimension, value, reason string) (string, *Issue) {
	var held []string
	for _, label := range d.Labels {
		if v, ok := strings.CutPrefix(label, dimension+":"); ok {
			held = append(held, v)
		}
	}
	if len(held) == 1 && held[0] == value {
		return value, nil
	}
	var old string
	for _, v := range held {
		if v != value {
			old = v
			break
		}
	}
	desc := fmt.Sprintf("Set %s to %s", dimension, value)
	if old != "" {
		desc = fmt.Sprintf("Changed %s from %s to %s", dimension, old, value)
	}
	if reason != "" {
		desc += ReasonMarker + reason
	}
	return old, &Issue{
		Title:       fmt.Sprintf("State change: %s → %s", dimension, value),
		Description: desc, Status: StatusClosed, Priority: 4, IssueType: TypeEvent,
		Ephemeral: d.Ephemeral, NoHistory: d.NoHistory,
	}
}

// NewIssueDetails starts a detail view of issue with the wire-visible revision
// token projected off the row.
//
// It is the only constructor: the token is a projection, not an independent
// field, and 0 is a legal token value, so a detail view assembled by struct
// literal would publish a silently wrong token that nothing can distinguish
// from a right one. The caller fills in labels, edges and counts afterwards.
func NewIssueDetails(issue Issue) *IssueDetails {
	return &IssueDetails{Issue: issue, Revision: RevisionToken(issue.RowVersion)}
}

// BatchGetIssue is one entry of BatchGetIssuesResult.issues: a resolved issue
// plus its current revision token, projected the same way IssueDetails
// projects one off the embedded Issue's RowVersion (RowVersion is json:"-",
// so the Issue body alone cannot carry it). Hydration for a batch-get issue
// is LABELS ONLY — no dependencies, dependents or comments; a caller wanting
// those reads GET /v0/beads/issues/{id} (IssueDetails) instead.
//
// NewBatchGetIssue is the only door, for the same reason NewIssueDetails is:
// a struct literal with an unset Revision serializes a "0" indistinguishable
// from a legacy migration-0054 row.
type BatchGetIssue struct {
	Issue
	Revision string `json:"revision"`
}

// NewBatchGetIssue projects issue with its wire-visible revision token, the
// BatchGetIssuesResult.issues counterpart of NewIssueDetails.
func NewBatchGetIssue(issue Issue) BatchGetIssue {
	return BatchGetIssue{Issue: issue, Revision: RevisionToken(issue.RowVersion)}
}

// DependencyType categorizes the relationship
type DependencyType string

// Dependency type constants
const (
	// Workflow types (affect ready work calculation)
	DepBlocks            DependencyType = "blocks"
	DepParentChild       DependencyType = "parent-child"
	DepConditionalBlocks DependencyType = "conditional-blocks" // B runs only if A fails
	DepWaitsFor          DependencyType = "waits-for"          // Fanout gate: wait for dynamic children

	// Association types
	DepRelated        DependencyType = "related"
	DepDiscoveredFrom DependencyType = "discovered-from"

	// Graph link types
	DepRepliesTo  DependencyType = "replies-to" // Conversation threading
	DepRelatesTo  DependencyType = "relates-to" // Loose knowledge graph edges
	DepDuplicates DependencyType = "duplicates" // Deduplication link
	DepSupersedes DependencyType = "supersedes" // Replacement link: old issue superseded by a different issue (bd supersede); not a version relation

	// Entity types (HOP foundation - Decision 004)
	DepAuthoredBy DependencyType = "authored-by" // Creator relationship
	DepAssignedTo DependencyType = "assigned-to" // Assignment relationship
	DepApprovedBy DependencyType = "approved-by" // Approval relationship
	DepAttests    DependencyType = "attests"     // Skill attestation: X attests Y has skill Z

	// Convoy tracking (non-blocking cross-project references)
	DepTracks DependencyType = "tracks" // Convoy → issue tracking (non-blocking)

	// Reference types (cross-referencing without blocking)
	DepUntil     DependencyType = "until"     // Active until target closes (e.g., muted until issue resolved)
	DepCausedBy  DependencyType = "caused-by" // Triggered by target (audit trail)
	DepValidates DependencyType = "validates" // Approval/validation relationship

	// Delegation types (work delegation chains)
	DepDelegatedFrom DependencyType = "delegated-from" // Work delegated from parent; completion cascades up
)

// AllDependencyTypes lists the built-in dependency types, in declaration order.
// Single source for the `bd schema` enum so the published schema enumerates
// exactly the types bd recognizes.
var AllDependencyTypes = []DependencyType{
	DepBlocks, DepParentChild, DepConditionalBlocks, DepWaitsFor,
	DepRelated, DepDiscoveredFrom,
	DepRepliesTo, DepRelatesTo, DepDuplicates, DepSupersedes,
	DepAuthoredBy, DepAssignedTo, DepApprovedBy, DepAttests,
	DepTracks,
	DepUntil, DepCausedBy, DepValidates,
	DepDelegatedFrom,
}

// MaxDependencyTypeLen is the widest dependency type either dependency plane
// can store: dependencies.type and wisp_dependencies.type are both VARCHAR(32)
// (migrations 0002_create_dependencies and 0021_create_wisp_auxiliary), and no
// later migration widens either. Validators bound the type here rather than at
// some looser number of their own, so a type that passes validation is a type
// an edge can actually carry — a longer one is refused up front instead of
// becoming a filter that silently matches nothing.
const MaxDependencyTypeLen = 32

// IsValid checks if the dependency type value is valid.
// Accepts any non-empty string that fits the type column (MaxDependencyTypeLen).
// Use IsWellKnown() to check if it's a built-in type.
func (d DependencyType) IsValid() bool {
	return len(d) > 0 && len(d) <= MaxDependencyTypeLen
}

// WellKnownDependencyTypes returns the built-in dependency types accepted by
// user-facing commands that intentionally reject custom dependency types.
func WellKnownDependencyTypes() []DependencyType {
	return []DependencyType{
		DepBlocks, DepParentChild, DepConditionalBlocks, DepWaitsFor, DepRelated, DepDiscoveredFrom,
		DepRepliesTo, DepRelatesTo, DepDuplicates, DepSupersedes,
		DepAuthoredBy, DepAssignedTo, DepApprovedBy, DepAttests, DepTracks,
		DepUntil, DepCausedBy, DepValidates, DepDelegatedFrom,
	}
}

// IsWellKnown checks if the dependency type is a well-known constant.
// Returns false for custom/user-defined types (which are still valid).
func (d DependencyType) IsWellKnown() bool {
	for _, wellKnown := range WellKnownDependencyTypes() {
		if d == wellKnown {
			return true
		}
	}
	return false
}

// AffectsReadyWork returns true if this dependency type blocks work.
// Only blocking types affect the ready work calculation.
func (d DependencyType) AffectsReadyWork() bool {
	return d == DepBlocks || d == DepParentChild || d == DepConditionalBlocks || d == DepWaitsFor
}

// ReadyAffectingDependencyTypes returns the dependency types for which
// AffectsReadyWork is true: the only edge types that can make an issue
// blocked. SQL that must name those types renders this list rather than a
// hand-written copy.
func ReadyAffectingDependencyTypes() []DependencyType {
	return []DependencyType{DepBlocks, DepParentChild, DepConditionalBlocks, DepWaitsFor}
}

// IsBlockingEdge returns true if this dependency type represents a hard blocker.
// Unlike AffectsReadyWork, this excludes parent-child (structural, not blocking).
// Used by dep tree rendering to decide whether the [BLOCKED] badge applies.
func (d DependencyType) IsBlockingEdge() bool {
	return d == DepBlocks || d == DepConditionalBlocks || d == DepWaitsFor
}

// WaitsForMeta holds metadata for waits-for dependencies (fanout gates).
// Stored as JSON in the Dependency.Metadata field.
type WaitsForMeta struct {
	// Gate type: "all-children" (wait for all), "any-children" (wait for first)
	Gate string `json:"gate"`
	// SpawnerID identifies which step/issue spawns the children to wait for.
	// If empty, waits for all direct children of the depends_on_id issue.
	SpawnerID string `json:"spawner_id,omitempty"`
	// AlsoBlocks marks a waits-for edge that was collapsed from a redundant
	// depends_on/needs blocks edge onto the same spawner (GH#3783): the
	// caller skipped emitting a separate DepBlocks edge because it collided
	// with this DepWaitsFor edge, so this edge must additionally carry
	// classic blocking semantics — it blocks while the spawner itself is
	// open, not only while the spawner has an open child. Omitted (and thus
	// COALESCEd to false by readers) for a plain waits_for with no matching
	// needs/depends_on entry, which must retain the original fanout-only
	// semantics.
	AlsoBlocks bool `json:"also_blocks,omitempty"`
}

// WaitsForGate constants
const (
	WaitsForAllChildren = "all-children" // Wait for all dynamic children to complete
	WaitsForAnyChildren = "any-children" // Proceed when first child completes (future)
)

// IsSchedulingEdge reports whether a dependency type belongs to the static
// COMBINED-CYCLE SET: blocks, conditional-blocks and parent-child. It is the
// set every cycle probe and every whole-graph gate walks, and parent-child is
// in it because a blocked parent propagates its blocked state to its children
// in the ready-work computation — so a chain mixing blocks and parent-child
// edges can form a livelock that leaves nothing ready.
//
// WAITS-FOR IS DELIBERATELY OUTSIDE IT. That edge also affects readiness, but
// its gate clears on the spawner's CHILDREN rather than on the spawner, so a
// waits-for edge cannot close a cycle the way a blocking one does.
//
// IT LIVES HERE, next to the Dep* constants themselves, because four packages
// walk this set and no two of them can import each other: internal/storage/
// issueops imports internal/storage/domain, so domain cannot import back, and
// internal/storage/domain/db and internal/storage/uow are third and fourth. Each
// had its own spelling of the same three types, so ADDING a fifth scheduling
// type was four edits with nothing to catch a missed one. It is one edit now.
func IsSchedulingEdge(t DependencyType) bool {
	switch t {
	case DepBlocks, DepConditionalBlocks, DepParentChild:
		return true
	default:
		return false
	}
}

// IsValidWaitsForGate reports whether gate names a known waits-for fanout gate.
func IsValidWaitsForGate(gate string) bool {
	return gate == WaitsForAllChildren || gate == WaitsForAnyChildren
}

// NewGraphEdgeDependency builds the dependency record for a graph plan edge,
// shared by the embedded and domain apply paths so they cannot drift. Every
// waits-for edge gets gate metadata (empty gate defaults to all-children):
// stored rows stay self-describing rather than depending on every reader
// defaulting a missing gate (the runtime SQL predicate COALESCEs to
// all-children, but readers before migration 0059 did not, so '{}' or empty
// metadata must never be stored for graph-created waits-for dependencies).
// A plan-local spawnerKey resolves through keyToID; the spawner is recorded
// for compatibility only — gate evaluation reads the spawner from
// dependencies.depends_on_id (see ParseWaitsForGateMetadata).
func NewGraphEdgeDependency(fromID, toID string, depType DependencyType, gate, spawnerKey, spawnerID, threadID string, keyToID map[string]string) (*Dependency, error) {
	dep := &Dependency{
		IssueID:     fromID,
		DependsOnID: toID,
		Type:        depType,
		ThreadID:    threadID,
	}
	if depType == DepWaitsFor {
		if spawnerKey != "" {
			resolved, ok := keyToID[spawnerKey]
			if !ok {
				return nil, fmt.Errorf("serializing waits-for metadata: unresolved spawner key %q", spawnerKey)
			}
			spawnerID = resolved
		}
		if gate == "" {
			gate = WaitsForAllChildren
		}
		raw, err := json.Marshal(WaitsForMeta{Gate: gate, SpawnerID: spawnerID})
		if err != nil {
			return nil, fmt.Errorf("serializing waits-for metadata: %w", err)
		}
		dep.Metadata = string(raw)
	}
	return dep, nil
}

// NewWaitsForDependency builds the waits-for dependency record for a single
// issue outside a graph plan: the spawner is the depends_on target and the
// metadata carries the gate (defaulted to all-children). Shares
// NewGraphEdgeDependency so single-issue and graph-created waits-for rows
// cannot drift.
func NewWaitsForDependency(issueID, spawnerID, gate string) (*Dependency, error) {
	return NewGraphEdgeDependency(issueID, spawnerID, DepWaitsFor, gate, "", "", "", nil)
}

// NewWaitsForBlockingDependency builds a waits-for dependency that also
// carries classic blocking semantics (GH#3783): set also_blocks in the
// metadata so waitsForGateBlockedSQL additionally blocks while the spawner
// itself is open, not only while it has an open parent-child child. Use this
// instead of NewWaitsForDependency exactly when the caller is collapsing a
// would-be DepBlocks edge (from needs/depends_on) into this waits-for edge
// because the two would otherwise collide on the same (source, target) pair
// — never for a plain waits_for with no matching needs/depends_on entry.
func NewWaitsForBlockingDependency(issueID, spawnerID, gate string) (*Dependency, error) {
	dep, err := NewWaitsForDependency(issueID, spawnerID, gate)
	if err != nil {
		return nil, err
	}
	var meta WaitsForMeta
	if err := json.Unmarshal([]byte(dep.Metadata), &meta); err != nil {
		return nil, fmt.Errorf("parsing waits-for metadata to set also_blocks: %w", err)
	}
	meta.AlsoBlocks = true
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("serializing waits-for also_blocks metadata: %w", err)
	}
	dep.Metadata = string(raw)
	return dep, nil
}

// NewGraphNodeDependency builds the dependency record for a graph-plan node's
// inline dep, shared by the embedded and domain apply paths so their
// resolution semantics cannot drift: an empty type defaults to blocks, and
// the target resolves as a plan-local key first, then as a literal issue ID.
// Waits-for deps carry gate metadata like waits-for edges (all-children
// default, no explicit spawner).
func NewGraphNodeDependency(issueID string, depType DependencyType, target string, keyToID map[string]string) (*Dependency, error) {
	if depType == "" {
		depType = DepBlocks
	}
	targetID := keyToID[target]
	if targetID == "" {
		targetID = target
	}
	if targetID == "" {
		return nil, fmt.Errorf("dep target %q not found", target)
	}
	return NewGraphEdgeDependency(issueID, targetID, depType, "", "", "", "", nil)
}

// MergeMetadataRefs merges resolved metadata_refs into an issue's existing
// metadata JSON: each refs entry maps a metadata key to a plan-local node
// key, which is replaced with its minted ID from keyToID. Shared by the
// embedded and domain graph-apply paths.
func MergeMetadataRefs(existing json.RawMessage, refs map[string]string, keyToID map[string]string) (json.RawMessage, error) {
	merged := make(map[string]json.RawMessage, len(refs))
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &merged); err != nil {
			return nil, fmt.Errorf("re-parsing metadata: %w", err)
		}
	}
	for metaKey, refKey := range refs {
		resolvedID, ok := keyToID[refKey]
		if !ok {
			return nil, fmt.Errorf("metadata_ref %q references unknown key %q", metaKey, refKey)
		}
		idJSON, err := json.Marshal(resolvedID)
		if err != nil {
			return nil, fmt.Errorf("marshaling metadata ref %q: %w", metaKey, err)
		}
		merged[metaKey] = idJSON
	}
	return json.Marshal(merged)
}

// ParseWaitsForGateMetadata extracts the waits-for gate type from dependency metadata.
// Note: spawner identity comes from dependencies.depends_on_id in storage/query paths;
// metadata.spawner_id is parsed for compatibility/future explicit targeting.
// Returns WaitsForAllChildren on empty/invalid metadata for backward compatibility.
func ParseWaitsForGateMetadata(metadata string) string {
	if strings.TrimSpace(metadata) == "" {
		return WaitsForAllChildren
	}

	var meta WaitsForMeta
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return WaitsForAllChildren
	}
	if meta.Gate == WaitsForAnyChildren {
		return WaitsForAnyChildren
	}
	return WaitsForAllChildren
}

// AttestsMeta holds metadata for attests dependencies (skill attestations).
// Stored as JSON in the Dependency.Metadata field.
// Enables: Entity X attests that Entity Y has skill Z at level N.
type AttestsMeta struct {
	// Skill is the identifier of the skill being attested (e.g., "go", "rust", "code-review")
	Skill string `json:"skill"`
	// Level is the proficiency level (e.g., "beginner", "intermediate", "expert", or numeric 1-5)
	Level string `json:"level"`
	// Date is when the attestation was made (RFC3339 format)
	Date string `json:"date"`
	// Evidence is optional reference to supporting evidence (e.g., issue ID, commit, PR)
	Evidence string `json:"evidence,omitempty"`
	// Notes is optional free-form notes about the attestation
	Notes string `json:"notes,omitempty"`
}

// FailureCloseKeywords are keywords that indicate an issue was closed due to failure.
// Used by conditional-blocks dependencies to determine if the condition is met.
var FailureCloseKeywords = []string{
	"failed",
	"rejected",
	"wontfix",
	"won't fix",
	"canceled",
	"cancelled", //nolint:misspell // British spelling intentionally included
	"abandoned",
	"blocked",
	"error",
	"timeout",
	"aborted",
}

// IsFailureClose returns true if the close reason indicates the issue failed.
// This is used by conditional-blocks dependencies: B runs only if A fails.
// A "failure" close reason contains one of the FailureCloseKeywords (case-insensitive).
func IsFailureClose(closeReason string) bool {
	if closeReason == "" {
		return false
	}
	lower := strings.ToLower(closeReason)
	for _, keyword := range FailureCloseKeywords {
		if strings.Contains(lower, keyword) {
			return true
		}
	}
	return false
}

// Label represents a tag on an issue
type Label struct {
	IssueID string `json:"issue_id"`
	Label   string `json:"label"`
}

// Comment represents a comment on an issue
type Comment struct {
	ID        string    `json:"id"`
	IssueID   string    `json:"issue_id"`
	Author    string    `json:"author"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// UnmarshalJSON handles backward compatibility for Comment.
// Pre-v1.0 exported Comment.ID as int64; current schema uses string.
func (c *Comment) UnmarshalJSON(data []byte) error {
	type commentAlias Comment // avoid recursion
	var raw struct {
		commentAlias
		RawID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = Comment(raw.commentAlias)
	if len(raw.RawID) > 0 {
		// try string first, fall back to number
		var s string
		if err := json.Unmarshal(raw.RawID, &s); err == nil {
			c.ID = s
		} else {
			var n json.Number
			if err := json.Unmarshal(raw.RawID, &n); err == nil {
				c.ID = n.String()
			}
		}
	}
	return nil
}

// Event represents an audit trail entry
type Event struct {
	ID        string    `json:"id"`
	IssueID   string    `json:"issue_id"`
	EventType EventType `json:"event_type"`
	Actor     string    `json:"actor"`
	OldValue  *string   `json:"old_value,omitempty"`
	NewValue  *string   `json:"new_value,omitempty"`
	Comment   *string   `json:"comment,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// EventType categorizes audit trail events
type EventType string

// Event type constants for audit trail
const (
	EventCreated           EventType = "created"
	EventUpdated           EventType = "updated"
	EventClaimed           EventType = "claimed"
	EventStatusChanged     EventType = "status_changed"
	EventCommented         EventType = "commented"
	EventClosed            EventType = "closed"
	EventReopened          EventType = "reopened"
	EventDependencyAdded   EventType = "dependency_added"
	EventDependencyRemoved EventType = "dependency_removed"
	EventLabelAdded        EventType = "label_added"
	EventLabelRemoved      EventType = "label_removed"
	// EventLabelRenamed records a bulk `bd label rename` sweep landing on one
	// issue or wisp. old_value/new_value hold the old and new label strings.
	// Unlike EventLabelAdded/EventLabelRemoved, one rename produces exactly
	// one of these per touched row, never a paired add+remove.
	EventLabelRenamed EventType = "label_renamed"
	EventCompacted    EventType = "compacted"
	// EventLeaseReclaimed records that a stale lease was reverted to ready by
	// bd reclaim (dead-worker recovery). old_value is the previous owner.
	EventLeaseReclaimed EventType = "lease_reclaimed"
	// EventLeaseRearmed records that a heartbeat re-armed a claim that held no
	// lease row (a claim hand-doled through a generic update): the lease was
	// granted and row_lock reminted. new_value is the holder. A plain lease
	// refresh records no event.
	EventLeaseRearmed EventType = "lease_rearmed"
)

// ProvenanceEvent is one entry in the append-only provenance log: a typed
// binding from an issue to a structured external artifact (a git SHA, PR,
// work-id, transcript, or branch).
//
// Unlike Event (a field-mutation audit record), a ProvenanceEvent records that
// something happened in the world — a commit landed, a claim was made, work was
// handed off — and ties it to an opaque external Ref. bd never interprets Actor
// or Ref; only Kind and RefKind are structurally validated. This keeps the log
// a primitive usable by any runtime without baking in orchestrator semantics.
//
// OccurredAt (event-time) is distinct from CreatedAt (ingest-time): a producer
// may record a fact after it happened.
type ProvenanceEvent struct {
	ID         string     `json:"id"`
	IssueID    string     `json:"issue_id"`
	Kind       ProvKind   `json:"kind"`
	Actor      *string    `json:"actor,omitempty"`
	Ref        *string    `json:"ref,omitempty"`
	RefKind    *string    `json:"ref_kind,omitempty"`
	Payload    *string    `json:"payload,omitempty"`
	Source     string     `json:"source"`
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// ProvKind categorizes a provenance event.
type ProvKind string

// Provenance event kind constants. These are the only structurally-valid kinds;
// the record path rejects anything outside this set.
const (
	ProvCut     ProvKind = "cut"
	ProvClaim   ProvKind = "claim"
	ProvSuspend ProvKind = "suspend"
	ProvResume  ProvKind = "resume"
	ProvHandoff ProvKind = "handoff"
	ProvCommit  ProvKind = "commit"
	ProvLand    ProvKind = "land"
	ProvUsed    ProvKind = "used"
)

// BlockedIssue extends Issue with blocking information
type BlockedIssue struct {
	Issue
	BlockedByCount int      `json:"blocked_by_count"`
	BlockedBy      []string `json:"blocked_by"`
}

// ReadyExplanation provides reasoning for why issues are ready or blocked.
type ReadyExplanation struct {
	Ready   []ReadyItem    `json:"ready"`
	Blocked []BlockedItem  `json:"blocked"`
	Cycles  [][]string     `json:"cycles,omitempty"`
	Summary ExplainSummary `json:"summary"`
}

// ReadyItem explains why a specific issue is ready for work.
//
// The issue's blocking dependencies (blocks, conditional-blocks, waits-for)
// are sorted by the target's status as the caller supplied it in blockerMap:
// ResolvedBlockers holds closed targets, PinnedDependencies holds pinned ones
// (a pinned bead never blocks, so a dependency on one never fenced this
// issue — it is reported as what it is, not as a blocker that was resolved),
// and OpenDependencies holds targets in any other status — a blocks edge
// here means the ready set and the edge disagree (foreign-prefix ids, #6066);
// a waits-for edge here is the ordinary spawner-still-open case. A target the
// caller did not supply a status for is counted under ResolvedBlockers, the
// ready set's own verdict being the only word available.
//
// DependencyCount / DependentCount carry the DependencyCounts the explanation
// was built from: outgoing and incoming `blocks` edge rows summed across the
// durable and wisp planes, any status, so they are not "open dependents" and
// need not equal a list row's same-named fields; the every-type counts live on
// `bd show` (IssueDetails) (GH#5688).
type ReadyItem struct {
	*Issue
	Reason             string   `json:"reason"`
	ResolvedBlockers   []string `json:"resolved_blockers"`
	PinnedDependencies []string `json:"pinned_dependencies,omitempty"`
	OpenDependencies   []string `json:"open_dependencies,omitempty"`
	DependencyCount    int      `json:"dependency_count"` // DependencyCounts: outgoing `blocks` edge rows summed across planes
	DependentCount     int      `json:"dependent_count"`  // DependencyCounts: incoming `blocks` edge rows summed across planes
	Parent             *string  `json:"parent,omitempty"`
}

// BlockedItem explains why a specific issue is blocked.
type BlockedItem struct {
	Issue
	BlockedBy      []BlockerInfo `json:"blocked_by"`
	BlockedByCount int           `json:"blocked_by_count"`
}

// BlockerInfo provides details about a single blocker.
type BlockerInfo struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Status   Status `json:"status"`
	Priority int    `json:"priority"`
}

// ExplainSummary provides aggregate statistics.
type ExplainSummary struct {
	TotalReady   int `json:"total_ready"`
	TotalBlocked int `json:"total_blocked"`
	CycleCount   int `json:"cycle_count"`
}

// BuildReadyExplanation constructs a ReadyExplanation from pre-fetched data.
// This pure function is separated from CLI concerns for testability.
func BuildReadyExplanation(
	readyIssues []*Issue,
	blockedIssues []*BlockedIssue,
	depCounts map[string]*DependencyCounts,
	allDeps map[string][]*Dependency,
	blockerMap map[string]*Issue,
	cycles [][]*Issue,
) ReadyExplanation {
	// Build ready items with explanations
	readyItems := make([]ReadyItem, 0, len(readyIssues))
	for _, issue := range readyIssues {
		counts := depCounts[issue.ID]
		if counts == nil {
			counts = &DependencyCounts{}
		}

		// Sort the blocking dependencies by the target's status. Before this
		// every blocking edge of a ready issue was printed as a resolved
		// blocker, which is wrong for a pinned target: the ready query skips
		// pinned targets exactly as it skips closed ones, so a dependency on
		// a pinned bead never blocked anything and nothing about it was
		// resolved. --explain is the one place a reader can see that.
		var resolvedBlockers, pinnedDeps, openDeps []string
		deps := allDeps[issue.ID]
		for _, dep := range deps {
			if dep.Type != DepBlocks && dep.Type != DepConditionalBlocks && dep.Type != DepWaitsFor {
				continue
			}
			target, known := blockerMap[dep.DependsOnID]
			switch {
			case !known || target == nil || target.Status == StatusClosed:
				resolvedBlockers = append(resolvedBlockers, dep.DependsOnID)
			case target.Status == StatusPinned:
				pinnedDeps = append(pinnedDeps, dep.DependsOnID)
			default:
				openDeps = append(openDeps, dep.DependsOnID)
			}
		}
		reason := readyReason(len(resolvedBlockers), len(pinnedDeps), len(openDeps))

		// Compute parent
		var parent *string
		for _, dep := range deps {
			if dep.Type == DepParentChild {
				parent = &dep.DependsOnID
				break
			}
		}

		readyItems = append(readyItems, ReadyItem{
			Issue:              issue,
			Reason:             reason,
			ResolvedBlockers:   resolvedBlockers,
			PinnedDependencies: pinnedDeps,
			OpenDependencies:   openDeps,
			DependencyCount:    counts.DependencyCount,
			DependentCount:     counts.DependentCount,
			Parent:             parent,
		})
	}

	// Build blocked items with blocker details
	blockedItems := make([]BlockedItem, 0, len(blockedIssues))
	for _, bi := range blockedIssues {
		blockers := make([]BlockerInfo, 0, len(bi.BlockedBy))
		for _, blockerID := range bi.BlockedBy {
			info := BlockerInfo{ID: blockerID}
			if blocker, ok := blockerMap[blockerID]; ok {
				info.Title = blocker.Title
				info.Status = blocker.Status
				info.Priority = blocker.Priority
			}
			blockers = append(blockers, info)
		}
		blockedItems = append(blockedItems, BlockedItem{
			Issue:          bi.Issue,
			BlockedBy:      blockers,
			BlockedByCount: bi.BlockedByCount,
		})
	}

	// Build cycle info
	var cycleIDs [][]string
	for _, cycle := range cycles {
		ids := make([]string, len(cycle))
		for i, issue := range cycle {
			ids[i] = issue.ID
		}
		cycleIDs = append(cycleIDs, ids)
	}

	return ReadyExplanation{
		Ready:   readyItems,
		Blocked: blockedItems,
		Cycles:  cycleIDs,
		Summary: ExplainSummary{
			TotalReady:   len(readyItems),
			TotalBlocked: len(blockedItems),
			CycleCount:   len(cycleIDs),
		},
	}
}

// readyReason words a ReadyItem's Reason from the three dependency counts.
// "no blocking dependencies" is kept verbatim for the no-edge case; a resolved
// count keeps the historical "N blocker(s) resolved" lead so scripts that
// match on it still do; pinned and open counts are appended as clauses rather
// than folded into the resolved count.
func readyReason(resolved, pinned, open int) string {
	var parts []string
	if resolved > 0 {
		parts = append(parts, fmt.Sprintf("%d blocker(s) resolved", resolved))
	}
	if pinned > 0 {
		parts = append(parts, fmt.Sprintf("%d pinned dependency(ies), never blocking", pinned))
	}
	if open > 0 {
		parts = append(parts, fmt.Sprintf("%d open dependency(ies), not blocking", open))
	}
	if len(parts) == 0 {
		return "no blocking dependencies"
	}
	return strings.Join(parts, "; ")
}

// TreeNode represents a node in a dependency tree
type TreeNode struct {
	Issue
	Depth          int            `json:"depth"`
	ParentID       string         `json:"parent_id"`
	EdgeFromParent DependencyType `json:"edge_from_parent,omitempty"`
	Truncated      bool           `json:"truncated"`
	// Deduped is true on a stub row: it records only the edge from ParentID
	// into an issue already expanded earlier in the same list, and it has no
	// descendants. Drop these rows to get each issue once.
	Deduped bool `json:"deduped,omitempty"`
}

// MoleculeProgressStats provides efficient progress info for large molecules.
// This uses indexed queries instead of loading all steps into memory.
type MoleculeProgressStats struct {
	MoleculeID    string     `json:"molecule_id"`
	MoleculeTitle string     `json:"molecule_title"`
	Total         int        `json:"total"`           // Total steps (direct children)
	Completed     int        `json:"completed"`       // Closed steps
	InProgress    int        `json:"in_progress"`     // Steps currently in progress
	CurrentStepID string     `json:"current_step_id"` // First in_progress step ID (if any)
	FirstClosed   *time.Time `json:"first_closed,omitempty"`
	LastClosed    *time.Time `json:"last_closed,omitempty"`
}

// MoleculeLastActivity holds the most recent activity timestamp for a molecule.
type MoleculeLastActivity struct {
	MoleculeID   string    `json:"molecule_id"`
	LastActivity time.Time `json:"last_activity"`
	Source       string    `json:"source"` // "step_closed", "step_updated", "molecule_updated"
	SourceStepID string    `json:"source_step_id,omitempty"`
}

// Statistics provides aggregate metrics
type Statistics struct {
	TotalIssues             int     `json:"total_issues"`
	OpenIssues              int     `json:"open_issues"`
	InProgressIssues        int     `json:"in_progress_issues"`
	ClosedIssues            int     `json:"closed_issues"`
	BlockedIssues           *int    `json:"blocked_issues"`  // nil when --no-blocked skips computation
	DeferredIssues          int     `json:"deferred_issues"` // Issues on ice
	ReadyIssues             *int    `json:"ready_issues"`    // nil when --no-blocked skips computation (readiness needs the blocked set)
	PinnedIssues            int     `json:"pinned_issues"`   // Persistent issues
	EpicsEligibleForClosure int     `json:"epics_eligible_for_closure"`
	AverageLeadTime         float64 `json:"average_lead_time_hours"`

	// GateIssues and TemplateIssues count rows the default `bd list` suppresses
	// on account of what they are. They are already part of TotalIssues, which
	// counts the database rather than the listing; they are broken out so the
	// two commands can be reconciled instead of silently disagreeing.
	//
	// THE POPULATION IS EVERY STATUS, exactly TotalIssues': a CLOSED gate is
	// counted in GateIssues, and the two overlap the status buckets the way
	// PinnedIssues does rather than partitioning them. They are not scoped to
	// the rows a default listing shows. That is why `bd status` prints --all
	// beside the type flag - the listing's status exclusion is independent of
	// its type exclusions, so the type flag alone would not reveal every row
	// counted here (cmd/bd/status.go).
	GateIssues     int `json:"gate_issues"`
	TemplateIssues int `json:"template_issues"`
}

// IssueFilter is used to filter issue queries
type IssueFilter struct {
	Status        *Status
	Statuses      []Status // Multiple status OR filter (from comma-separated --status)
	Priority      *int
	IssueType     *IssueType
	Assignee      *string
	Labels        []string // AND semantics: issue must have ALL these labels
	LabelsAny     []string // OR semantics: issue must have AT LEAST ONE of these labels
	ExcludeLabels []string // Exclusion: issue must NOT have ANY of these labels
	LabelPattern  string   // Glob pattern for label matching (e.g., "tech-*")
	LabelRegex    string   // Regex pattern for label matching (e.g., "tech-(debt|legacy)")
	TitleSearch   string
	IDs           []string // Filter by specific issue IDs
	IDPrefix      string   // Filter by ID prefix (e.g., "bd-" to match "bd-abc123")
	SpecIDPrefix  string   // Filter by spec_id prefix
	Limit         int

	// Pattern matching
	TitleContains       string
	DescriptionContains string
	NotesContains       string
	ExternalRefContains string
	ExternalRef         *string // exact match on external_ref

	// Date ranges
	CreatedAfter  *time.Time
	CreatedBefore *time.Time
	UpdatedAfter  *time.Time
	UpdatedBefore *time.Time
	ClosedAfter   *time.Time
	ClosedBefore  *time.Time
	StartedAfter  *time.Time
	StartedBefore *time.Time

	// Keyset pagination over the (created_at DESC, id ASC) total order.
	//
	// When AfterCreatedAt != nil the query is restricted to rows strictly after
	// the keyset position (AfterCreatedAt, AfterID) under that order — i.e.
	// (created_at < AfterCreatedAt) OR (created_at = AfterCreatedAt AND id > AfterID).
	// id is the primary key, so the tie-break is total: a same-second group
	// larger than one page still pages completely with no dropped or duplicated
	// row (unlike a created_at-only cursor, which loses same-second overflow).
	// AfterID is meaningful only when AfterCreatedAt is set; "" starts the
	// same-second group from its first id.
	//
	// This composes with every other filter (including CreatedBefore, which it
	// does not replace). Pair it with SortBy="created", SortDesc=false so the
	// ORDER BY is created_at DESC, id ASC — the order the predicate assumes.
	AfterCreatedAt *time.Time
	AfterID        string

	// AfterPriority EXTENDS the position above to the (priority ASC,
	// created_at DESC, id ASC) order — the order SortBy="priority" (and the
	// empty default) renders. When it is set the restriction becomes
	// (priority > AfterPriority)
	//   OR (priority = AfterPriority AND created_at < AfterCreatedAt)
	//   OR (priority = AfterPriority AND created_at = AfterCreatedAt AND id > AfterID),
	// which is total for the same reason the pair above is: priority and
	// created_at are NOT NULL and id is the primary key, so a page boundary
	// inside a run of equal (priority, created_at) resolves on id with no
	// dropped and no duplicated row.
	//
	// IT IS THE SAME POSITION, NOT A SECOND ONE. AfterCreatedAt still decides
	// whether a position was supplied at all; a priority with no instant is
	// half a position and is ignored, exactly as AfterID alone is. Set it only
	// under the priority order — pairing it with SortBy="created" positions in
	// an order the ORDER BY does not render, which pages a walk through rows
	// in an order neither side agrees on.
	//
	// THE KEY IS MUTABLE, which created_at is not, and that changes what a
	// walk can promise. `bd update --priority` moves a row between pages
	// mid-walk, so a row can be seen twice or missed — the already-documented
	// consequence of pinning a position rather than a snapshot, reached here
	// by updates as well as by creations. What totality buys is that
	// UNCHANGED data never skips or duplicates, which is what welding the
	// listing to the created order originally bought.
	AfterPriority *int

	// Empty/null checks
	EmptyDescription bool
	NoAssignee       bool
	NoLabels         bool

	// Numeric ranges
	PriorityMin *int
	PriorityMax *int

	// Source repo filtering (for multi-repo support)
	SourceRepo *string // Filter by source_repo field (nil = any)

	// Ephemeral filtering
	Ephemeral *bool // Filter by ephemeral flag (nil = any, true = only ephemeral, false = only persistent)

	// EphemeralTier selects a SWEEP TIER rather than the raw ephemeral flag:
	// a row is ephemeral-tier when ephemeral=1 OR it carries a wisp_type.
	// The distinction exists because the flag alone misses typed wisps minted
	// without it (older creators set wisp_type but not ephemeral), and those
	// rows must fall to `bd purge`, not accumulate forever — while NoHistory
	// beads (wisps plane, ephemeral=0, no wisp_type) stay durable-tier.
	// Unlike Ephemeral=true this field does NOT route the search to the wisps
	// plane alone; a tier query must merge both planes, because legacy typed
	// wisps can live in the issues table. nil = no tier constraint.
	EphemeralTier *bool

	// Pinned filtering
	Pinned *bool // Filter by pinned flag (nil = any, true = only pinned, false = only non-pinned)

	// Blocked filtering: the denormalized, transitive is_blocked column (direct ∨
	// inherited parent-child ∨ waits-for gate), maintained by the write paths and
	// index-backed by idx_issues_is_blocked(is_blocked, status). The projection
	// column alone is not a filter; this optional predicate makes it one.
	IsBlocked *bool // nil = any, true = only is_blocked, false = only unblocked

	// Template filtering
	IsTemplate *bool // Filter by template flag (nil = any, true = only templates, false = exclude templates)

	// Parent filtering: filter children by parent issue ID
	ParentID *string // Filter by parent issue (via parent-child dependency)
	NoParent bool    // Exclude issues that are children of another issue

	// Molecule type filtering
	MolType *MolType // Filter by molecule type (nil = any, swarm/patrol/work)

	// Wisp type filtering (TTL-based compaction classification)
	WispType *WispType // Filter by wisp type (nil = any, heartbeat/ping/patrol/gc_report/recovery/error/escalation)

	// Status exclusion (for default non-closed behavior)
	ExcludeStatus []Status // Exclude issues with these statuses

	// Type exclusion (for hiding internal types like gates)
	ExcludeTypes []IssueType // Exclude issues with these types

	// Time-based scheduling filters (GH#820)
	Deferred    bool       // Filter issues that are scheduled later: defer_until set OR status is deferred
	DeferAfter  *time.Time // Filter issues with defer_until > this time
	DeferBefore *time.Time // Filter issues with defer_until < this time
	DueAfter    *time.Time // Filter issues with due_at > this time
	DueBefore   *time.Time // Filter issues with due_at < this time
	Overdue     bool       // Filter issues where due_at < now AND status != closed

	// Metadata field filtering (GH#1406)
	MetadataFields map[string]string // Top-level key=value equality; AND semantics (all must match)
	HasMetadataKey string            // Existence check: issue has this top-level key set (non-null)

	// Hydration options — control which relational data is populated on returned issues.
	// Labels are always hydrated. Dependencies are not by default (for performance).
	IncludeDependencies bool // When true, populate Issue.Dependencies with []*Dependency records

	// SkipLabels suppresses label hydration. When true, the labels JOIN is
	// skipped and Issue.Labels is left nil (callers MUST treat as empty).
	// Opt-in performance flag for the bd list --skip-labels code path.
	SkipLabels bool

	// SkipCounts suppresses cardinality hydration on the counts mega-query.
	// When true the three aggregate joins behind DependencyCount,
	// DependentCount and CommentCount are dropped and all three come back 0,
	// which callers MUST read as unknown rather than as none. The rows, their
	// order, Parent and Dependencies are unaffected. It is the counts-side
	// twin of SkipLabels and is ignored by the paths that project no counts
	// (SearchIssues, GetReadyWork).
	SkipCounts bool

	// Performance escape hatches
	SkipWisps  bool // Q2: skip wisps table merge entirely (for callers that never return ephemeral results)
	NoIDShrink bool // Q3: force Pattern A (full 47-col scan) even when Limit > 0

	Offset int
	// SortBy and SortDesc are honored by SearchIssues, SearchIssueIDs, and
	// SearchIssueSummaries alike. All three sort implementations (SQL ORDER BY
	// and the Go-side merge comparators) must order identically for a given
	// SortBy value, or a post-merge limit cut can keep a different row set
	// than SQL selected.
	SortBy   string
	SortDesc bool

	// MaxRows is a defensive cap on the number of rows a search may return.
	// 0 (the default) disables the cap. When >0, the storage layer issues
	// LIMIT MaxRows+1 (to detect overage) and returns *issueops.ErrTooManyRows
	// if the scan yielded more than MaxRows rows. MaxRows is independent of
	// Limit: Limit=0 still means "unlimited" at the contract level; MaxRows is
	// a safety knob layered on top. When both are set, the effective SQL LIMIT
	// is min(Limit, MaxRows+1). Library users may set MaxRows directly; the
	// CLI layer resolves it from --max-rows / BEADS_MAX_ROWS.
	MaxRows int

	// MaxRowsSource attributes which knob set MaxRows, used in error messages.
	// Expected values: "--max-rows", "BEADS_MAX_ROWS", or "" (library users
	// who set MaxRows directly without source attribution).
	MaxRowsSource string

	// Lite, when true, switches the SELECT shape to issueops.IssueSelectColumnsLite,
	// which omits heavy TEXT columns (description, design, acceptance_criteria, notes,
	// payload, waiters). Returned issues carry IsLitePartial=true; their heavy fields
	// are zero-valued. WHERE-clause filters that reference heavy columns
	// (DescriptionContains, NotesContains, EmptyDescription) keep working — they
	// reference columns in WHERE regardless of SELECT shape. Default false preserves
	// today's behavior at every call site.
	//
	// Backend coverage: honored on BOTH stacks for the COUNTED page, which is
	// every read that returns IssueWithCounts — issueops.Reader.List on either
	// implementation, and so `bd list --json` on both routes and
	// GET /v0/beads/issues. It rides the counts mega-query as
	// sqlbuild.CountsHydration.Lite, which both seams derive from this field
	// through their hydrationFor helper.
	//
	// The UNCOUNTED search is store-backed only: SearchIssuesInTx selects
	// issueLiteProjection from this field, and the domain/db SearchIssues has
	// no equivalent, so a caller on that path gets correct rows fully hydrated
	// rather than an error. That path serves the text renderings, which print
	// no body, so the gap costs bytes off the wire and no correctness.
	// See engdocs/EXTENDING.md.
	Lite bool
}

// SortPolicy determines how ready work is ordered
type SortPolicy string

// Sort policy constants
const (
	// SortPolicyHybrid prioritizes recent issues by priority, older by age
	// Recent = created within 48 hours
	// This is the default for backwards compatibility
	SortPolicyHybrid SortPolicy = "hybrid"

	// SortPolicyPriority always sorts by priority first, then creation date
	// Use for autonomous execution, CI/CD, priority-driven workflows
	SortPolicyPriority SortPolicy = "priority"

	// SortPolicyOldest always sorts by creation date (oldest first)
	// Use for backlog clearing, preventing issue starvation
	SortPolicyOldest SortPolicy = "oldest"
)

// IsValid checks if the sort policy value is valid
func (s SortPolicy) IsValid() bool {
	switch s {
	case SortPolicyHybrid, SortPolicyPriority, SortPolicyOldest, "":
		return true
	}
	return false
}

// ReclaimedLease names an issue whose stale lease was reverted to ready by
// bd reclaim, together with the owner the lease was taken from. Returned so
// callers (the CLI, a supervisor) can report which dead workers' work was
// recovered.
type ReclaimedLease struct {
	ID            string `json:"id"`
	PreviousOwner string `json:"previous_owner"`

	// Revision is the fresh RevisionToken minted for this issue's row by the
	// same UPDATE that reverted its lease — the one this package's
	// RevisionToken/ParseRevisionToken pair encodes, the same wire shape as
	// IssueDetails.Revision. A caller that re-fetches after a reclaim sees a
	// different token than one that raced it. It is empty on a row a dry run
	// previewed, because no revert ran and so no revision was minted.
	Revision string `json:"revision"`
}

// ReclaimFilter scopes which stale-lease issues bd reclaim may revert. The
// zero value reclaims every stale lease (the historical global behavior);
// every populated field narrows the set further (fields AND-combine).
//
// Scoping matters on a federated deployment: each replica's view of another
// machine's liveness is stale by up to one sync interval, so an unscoped
// reaper can revert a unit that is very much alive on the machine that granted
// its lease. Partitioning reclaim by the same label surface the claim side is
// partitioned by (--label/--label-any/--exclude-label, plus --assignee/--id)
// turns after-the-fact revert auditing into prevention.
type ReclaimFilter struct {
	IDs           []string // Only these issue IDs are eligible
	Assignees     []string // Only leases held by one of these owners
	Labels        []string // AND semantics: issue must have ALL these labels
	LabelsAny     []string // OR semantics: issue must have AT LEAST ONE of these labels
	ExcludeLabels []string // Exclusion: issue must NOT have ANY of these labels

	// AnyReplica is the one field here that WIDENS rather than narrows: it
	// disarms the granting-replica guard, letting this reaper revert a lease
	// another replica granted (see issueops.ReclaimExpiredLeasesInTx). It is
	// an operator escape hatch for a permanently-departed replica or a
	// renamed node, never a normal setting — the machine that granted a lease
	// is the only one with a first-hand view of whether its holder is alive.
	// It does NOT widen past staleness or past the scope fields above.
	AnyReplica bool
}

// IsEmpty reports whether the filter constrains nothing, i.e. reclaim runs in
// its global, unscoped form. AnyReplica is deliberately excluded: it is an
// override, not a scope, so a reaper reporting "scoped" still means "narrowed
// to a partition".
func (f ReclaimFilter) IsEmpty() bool {
	return len(f.IDs) == 0 && len(f.Assignees) == 0 &&
		len(f.Labels) == 0 && len(f.LabelsAny) == 0 && len(f.ExcludeLabels) == 0
}

// WorkFilter is used to filter ready work queries
type WorkFilter struct {
	Status Status
	// Statuses filters to any of the given statuses (OR semantics) in a
	// single query, so multi-status callers avoid one GetReadyWork round
	// trip per status. Ignored when Status is set; when both are empty the
	// legacy default of ('open', 'in_progress') applies.
	Statuses      []Status
	Type          string // Filter by issue type (task, bug, feature, epic, merge-request, etc.)
	Priority      *int
	Assignee      *string
	Unassigned    bool     // Filter for issues with no assignee
	Labels        []string // AND semantics: issue must have ALL these labels
	LabelsAny     []string // OR semantics: issue must have AT LEAST ONE of these labels
	ExcludeLabels []string // Exclusion: issue must NOT have ANY of these labels
	LabelPattern  string   // Glob pattern for label matching (e.g., "tech-*")
	LabelRegex    string   // Regex pattern for label matching (e.g., "tech-(debt|legacy)")
	Limit         int
	SortPolicy    SortPolicy

	// Parent filtering: filter to descendants of a bead/epic (recursive)
	ParentID *string // Show all descendants of this issue

	// Molecule filtering: filter to direct children of this molecule
	MoleculeID string // If set, only return issues that are children of this molecule

	// Molecule type filtering
	MolType *MolType // Filter by molecule type (nil = any, swarm/patrol/work)

	// Wisp type filtering (TTL-based compaction classification)
	WispType *WispType // Filter by wisp type (nil = any, heartbeat/ping/patrol/gc_report/recovery/error/escalation)

	// Time-based deferral filtering (GH#820)
	IncludeDeferred bool // If true, include issues with future defer_until timestamps

	// Ephemeral issue filtering
	// By default, GetReadyWork excludes ephemeral wisps but includes
	// no-history wisps because they are durable work items without Dolt history.
	// Set to true to include ephemeral wisps too (e.g., for merge-request processing).
	IncludeEphemeral bool

	// Type exclusion: exclude issues with these types from results.
	// Appended to the default exclusion list (merge-request, gate, molecule, etc.).
	// When Type is set, ExcludeTypes is ignored (explicit type inclusion wins).
	ExcludeTypes []IssueType

	// ID exclusion: omit these issues before ordering, pagination, or atomic
	// ready-claim selection. Storage policy decorators use this to inject
	// query-time blockers that cannot be represented by local is_blocked state.
	ExcludeIDs []string

	// Metadata field filtering (GH#1406)
	MetadataFields map[string]string // Top-level key=value equality; AND semantics (all must match)
	HasMetadataKey string            // Existence check: issue has this top-level key set (non-null)

	Offset int

	// MaxRows enforces a hard upper bound on the row count returned. Mirrors
	// IssueFilter.MaxRows so bd ready honors --max-rows / BEADS_MAX_ROWS
	// symmetrically with bd list. 0 (the default) disables the cap.
	MaxRows int

	// MaxRowsSource attributes which knob set MaxRows. Expected values:
	// "--max-rows", "BEADS_MAX_ROWS", or "" (library users with no source).
	MaxRowsSource string

	// Lite mirrors IssueFilter.Lite for ready work: the heavy TEXT columns
	// (description, design, acceptance_criteria, notes, payload, waiters) are
	// not selected, and the returned issues carry IsLitePartial=true with those
	// fields zero-valued. It bounds the SIZE of a row, never which rows match:
	// a predicate that reads a heavy column keeps working, because WHERE is
	// independent of the SELECT shape.
	//
	// Unlike IssueFilter.Lite it is honored on BOTH backends, through the
	// counts mega-query's CountsHydration. The two knobs beside it there
	// (SkipLabels, SkipCounts) have no WorkFilter counterpart on purpose; see
	// issueops.readyHydrationFor.
	Lite bool
}

// StaleFilter is used to filter stale issue queries
type StaleFilter struct {
	Days   int    // Issues not updated in this many days
	Status string // Filter by status (open|in_progress|blocked), empty = all non-closed
	Limit  int    // Maximum issues to return

	Labels        []string // AND semantics: issue must have ALL these labels
	LabelsAny     []string // OR semantics: issue must have AT LEAST ONE of these labels
	ExcludeLabels []string // Exclusion: issue must NOT have ANY of these labels
}

// WispFilter is used to filter ListWisps queries.
// All fields are optional (zero value = no filter).
// ListWisps always restricts to ephemeral issues (Ephemeral=true).
type WispFilter struct {
	// Type filters by issue type (e.g., "agent", "task", "patrol").
	// nil = any type.
	Type *IssueType

	// Status filters by issue status.
	// nil = non-closed only (open, in_progress, blocked).
	Status *Status

	// UpdatedAfter excludes wisps last updated before this time.
	// Use this for age-based filtering (e.g., only wisps updated in the last hour).
	UpdatedAfter *time.Time

	// UpdatedBefore excludes wisps last updated after this time.
	// Use this for staleness detection.
	UpdatedBefore *time.Time

	// IncludeClosed includes closed wisps in the results.
	// When true and Status is nil, all statuses are returned.
	IncludeClosed bool

	// Limit caps the number of results returned (0 = no limit).
	Limit int
}

// EpicStatus represents an epic with its completion status
type EpicStatus struct {
	Epic             *Issue `json:"epic"`
	TotalChildren    int    `json:"total_children"`
	ClosedChildren   int    `json:"closed_children"`
	EligibleForClose bool   `json:"eligible_for_close"`
}

// BondRef tracks compound molecule lineage.
// When protos or molecules are bonded together, BondRefs record
// which sources were combined and how they were attached.
type BondRef struct {
	SourceID  string `json:"source_id"`            // Source proto or molecule ID
	BondType  string `json:"bond_type"`            // sequential, parallel, conditional
	BondPoint string `json:"bond_point,omitempty"` // Attachment site (issue ID or empty for root)
}

// UnmarshalJSON handles backward compatibility for BondRef.
// Pre-v0.63 used "proto_id" instead of "source_id".
func (b *BondRef) UnmarshalJSON(data []byte) error {
	type bondAlias BondRef // avoid recursion
	var raw struct {
		bondAlias
		ProtoID string `json:"proto_id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*b = BondRef(raw.bondAlias)
	if b.SourceID == "" && raw.ProtoID != "" {
		b.SourceID = raw.ProtoID
	}
	return nil
}

// Bond type constants for compound molecules
const (
	BondTypeSequential  = "sequential"  // B runs after A completes
	BondTypeParallel    = "parallel"    // B runs alongside A
	BondTypeConditional = "conditional" // B runs only if A fails
	BondTypeRoot        = "root"        // Marks the primary/root component
)

// ID prefix constants for molecule/wisp instantiation.
// These prefixes are inserted into issue IDs: <project>-<prefix>-<id>
// Used by: cmd/bd/pour.go, cmd/bd/wisp.go (ID generation)
const (
	IDPrefixMol  = "mol"  // Persistent molecules (bd-mol-xxx)
	IDPrefixWisp = "wisp" // Ephemeral wisps (bd-wisp-xxx)
)

// IsCompound returns true if this issue is a compound (bonded from multiple sources).
func (i *Issue) IsCompound() bool {
	return len(i.BondedFrom) > 0
}

// GetConstituents returns the BondRefs for this compound's constituent protos.
// Returns nil for non-compound issues.
func (i *Issue) GetConstituents() []BondRef {
	return i.BondedFrom
}
