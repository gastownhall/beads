package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Issues as Core resources (OPS-1506, slice 2). [EXPERIMENTAL]
//
// bd serve's BDP scope hosts bd's issues, and nothing else, as Core
// resources: the Core primitives (bdp_core.go, bdp_bulk.go) read and write
// them as this file represents them.
//
//   - The id is the issue's bd id, verbatim and unscoped: GET /v-bdp/bd-42.
//     bd ids hold no `/`, so an issue id is always one path segment.
//   - The type path is Core's (core.lumen.md#§2.1, and asdesired "Type paths
//     are Core's"): `issue/<type>`, the issue type's name kebab-cased, which is
//     bd's own type word (`issue/task`, `issue/bug`). Every issue type refines
//     issue.lumen's `Issue`, `issue/issue` (bdpSupertypes).
//   - The body is issue.lumen's `Issue`, or the subtype's (`Gate` adds
//     `awaitId`, ...), read off bd's columns member by member (bdpMembers),
//     and closed: a member the type does not declare is refused on a write.
//   - The envelope carries bd's metadata column as `metadata`, the birth
//     time as `createdAt`, and the plane as `storageClass` (`ephemeral` for a
//     wisp, else `durable`). There is no `authority` and no `provenance`, and
//     no `rev`: the scope is `unversioned`.
//
// OPEN(asdesired): the computed members that are references to other
// resources (`labels`, `comments`, `dependencies`) and the rollups
// (`isBlocked`, `blockedByCount`, an epic's or a milestone's `closeable` and
// child counts) are not served: Labels, Comments and Dependencies are not
// Core resources on this scope yet (the dependency pass), and a rollup bd
// computes on some reads and not others would make `show` and `enumerate`
// disagree. They stay reachable through the operations.

// bdpIssueRootType is issue.lumen's `Issue`, the type every issue type
// refines.
const bdpIssueRootType = "issue/issue"

// bdpIssuePackage is the type-path segment of the issue package.
const bdpIssuePackage = "issue/"

// bdpIssueSubtypes are issue.lumen's declared refinements of `Issue`, by bd
// type word, with their declared names.
var bdpIssueSubtypes = map[string]string{
	"task": "Task", "bug": "Bug", "feature": "Feature", "chore": "Chore",
	"decision": "Decision", "spike": "Spike", "story": "Story", "epic": "Epic",
	"milestone": "Milestone", "message": "Message", "molecule": "Molecule",
	"gate": "Gate", "event": "Event",
}

// bdpSupertypes is a type's `refines` chain on this scope, nearest first:
// every issue type but `issue/issue` refines `issue/issue`.
func bdpSupertypes(typ string) []string {
	word, ok := strings.CutPrefix(typ, bdpIssuePackage)
	if !ok || word == "" || typ == bdpIssueRootType || strings.Contains(word, "/") || word != bdpKebab(word) {
		return nil
	}
	return []string{bdpIssueRootType}
}

// bdpIssueTypePath is the type path of an issue of bd type t.
//
// OPEN(asdesired): an issue with no type is `issue/issue`; a custom bd type
// (types.custom) is `issue/<word>`, kebab-cased, an undeclared refinement of
// `issue/issue` whose body is `Issue`'s.
func bdpIssueTypePath(t string) string {
	if t == "" {
		return bdpIssueRootType
	}
	return bdpIssuePackage + bdpKebab(t)
}

func bdpKebab(s string) string {
	return strings.NewReplacer("_", "-", " ", "-").Replace(strings.ToLower(s))
}

// bdpPascal is a kebab segment's declared-name form: `parent-child` is
// `ParentChild`.
func bdpPascal(seg string) string {
	var b strings.Builder
	for _, part := range strings.Split(seg, "-") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// bdpIssueTypeFromPath reads a written type path as a bd issue type. Only
// issue types are Core resources on this scope; any other path is
// invalid-parameter (core.lumen.md#d8-400).
func bdpIssueTypeFromPath(typ string) (types.IssueType, error) {
	if typ == bdpIssueRootType {
		return "", nil
	}
	word, ok := strings.CutPrefix(typ, bdpIssuePackage)
	if !ok || word == "" || strings.Contains(word, "/") || word != bdpKebab(word) {
		return "", bdpFail("invalid-parameter", "type %q: this scope hosts only issues, whose types are issue/issue and its refinements (issue/task, ...) (core.lumen.md#d8-400)", typ)
	}
	if _, declared := bdpIssueSubtypes[word]; !declared && bdpCatalogDeclares(bdpPascal(word)) {
		// issue.lumen declares the name, but not as an Issue: a Dependency
		// type (issue/parent-child), say. Dependencies are not Core
		// resources on this scope yet.
		return "", bdpFail("invalid-parameter", "type %q is not an issue type; this scope hosts only issues as resources (core.lumen.md#d8-400)", typ)
	}
	return types.IssueType(word), nil
}

// bdpCatalogDeclares reports whether some bundle of the catalog declares a
// type named name.
func bdpCatalogDeclares(name string) bool {
	return bdpCatalog().Declares(name)
}

// bdpBodyTypeName is the declared type a body of type path typ validates
// against: the subtype's, or `Issue` for the root and a custom type.
func bdpBodyTypeName(typ string) string {
	word := strings.TrimPrefix(typ, bdpIssuePackage)
	if name, ok := bdpIssueSubtypes[word]; ok {
		return name
	}
	return "Issue"
}

// Access modes of a body member (core.lumen#rep): authored, or set by the
// service (`readonly`), or derived (`computed`).
const (
	bdpWritable = iota
	bdpReadOnly
	bdpComputed
)

// bdpBodyMember is one body member of an issue, and how it maps onto bd's
// columns.
type bdpBodyMember struct {
	name   string
	access int
	// subtype is the bd type word whose body declares the member; "" is
	// every issue's.
	subtype string
	// managed marks a member bd sets itself on a status change (closedAt,
	// closeReason, startedAt). See bdpPlanUpdate.
	managed bool
	// get reads the member; nil is absent.
	get func(*types.Issue) any
	// set writes the member onto a new issue (create, import); nil when bd
	// assigns it and nothing can.
	set func(*types.Issue, json.RawMessage) error
	// patch writes a change of the member onto an update; nil when bd's
	// update cannot change it. raw is nil when the member is to be absent.
	patch func(*issueops.IssuePatch, json.RawMessage) error
}

func bdpTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func bdpStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func bdpDecodeTime(raw json.RawMessage) (*time.Time, error) {
	if raw == nil || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func bdpDecodeString(raw json.RawMessage) (string, error) {
	if raw == nil {
		return "", nil
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err
}

// bdpStringMember is an optional string member stored as an empty string
// when absent.
func bdpStringMember(name string, field func(*types.Issue) *string, patch func(*issueops.IssuePatch) *issueops.Field[string]) bdpBodyMember {
	m := bdpBodyMember{
		name: name,
		get:  func(is *types.Issue) any { return bdpStr(*field(is)) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			*field(is) = v
			return err
		},
	}
	if patch != nil {
		m.patch = func(p *issueops.IssuePatch, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			*patch(p) = issueops.Field[string]{Set: true, Value: v}
			return err
		}
	}
	return m
}

// bdpTimeMember is an optional timestamp member.
func bdpTimeMember(name string, field func(*types.Issue) **time.Time, patch func(*issueops.IssuePatch) *issueops.Field[*time.Time]) bdpBodyMember {
	m := bdpBodyMember{
		name: name,
		get:  func(is *types.Issue) any { return bdpTime(*field(is)) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			t, err := bdpDecodeTime(raw)
			*field(is) = t
			return err
		},
	}
	if patch != nil {
		m.patch = func(p *issueops.IssuePatch, raw json.RawMessage) error {
			t, err := bdpDecodeTime(raw)
			*patch(p) = issueops.Field[*time.Time]{Set: true, Value: t}
			return err
		}
	}
	return m
}

func bdpReadOnlyMember(m bdpBodyMember, access int) bdpBodyMember {
	m.access = access
	m.patch = nil
	return m
}

func bdpSubtypeMember(subtype string, m bdpBodyMember) bdpBodyMember {
	m.subtype = subtype
	return m
}

// bdpMembers are every body member an issue's type may declare, in
// issue.lumen's order. A member a type declares that is missing here (the
// unserved computed members above) is never read and, on a write, refused
// as not writable.
var bdpMembers = []bdpBodyMember{
	bdpStringMember("title", func(is *types.Issue) *string { return &is.Title }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Title }),
	{
		name: "status",
		get:  func(is *types.Issue) any { return bdpStr(string(is.Status)) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			is.Status = types.Status(v)
			return err
		},
		patch: func(p *issueops.IssuePatch, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			p.Status = issueops.Field[types.Status]{Set: true, Value: types.Status(v)}
			return err
		},
	},
	{
		name: "priority",
		get:  func(is *types.Issue) any { return is.Priority },
		set: func(is *types.Issue, raw json.RawMessage) error {
			if raw == nil {
				return nil
			}
			return json.Unmarshal(raw, &is.Priority)
		},
		patch: func(p *issueops.IssuePatch, raw json.RawMessage) error {
			var v int
			if raw != nil {
				if err := json.Unmarshal(raw, &v); err != nil {
					return err
				}
			}
			p.Priority = issueops.Field[int]{Set: true, Value: v}
			return nil
		},
	},
	bdpStringMember("description", func(is *types.Issue) *string { return &is.Description }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Description }),
	bdpStringMember("acceptanceCriteria", func(is *types.Issue) *string { return &is.AcceptanceCriteria }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.AcceptanceCriteria }),
	bdpStringMember("design", func(is *types.Issue) *string { return &is.Design }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Design }),
	bdpStringMember("notes", func(is *types.Issue) *string { return &is.Notes }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Notes }),
	bdpStringMember("owner", func(is *types.Issue) *string { return &is.Owner }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Owner }),
	bdpStringMember("assignee", func(is *types.Issue) *string { return &is.Assignee }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.Assignee }),
	{
		name: "estimatedMinutes",
		get: func(is *types.Issue) any {
			if is.EstimatedMinutes == nil {
				return nil
			}
			return *is.EstimatedMinutes
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			if raw == nil {
				is.EstimatedMinutes = nil
				return nil
			}
			return json.Unmarshal(raw, &is.EstimatedMinutes)
		},
		patch: func(p *issueops.IssuePatch, raw json.RawMessage) error {
			var v *int
			if raw != nil {
				if err := json.Unmarshal(raw, &v); err != nil {
					return err
				}
			}
			p.EstimatedMinutes = issueops.Field[*int]{Set: true, Value: v}
			return nil
		},
	},
	bdpStringMember("specId", func(is *types.Issue) *string { return &is.SpecID }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.SpecID }),
	{
		name: "externalRef",
		get: func(is *types.Issue) any {
			if is.ExternalRef == nil {
				return nil
			}
			return bdpStr(*is.ExternalRef)
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			if raw == nil {
				is.ExternalRef = nil
				return nil
			}
			return json.Unmarshal(raw, &is.ExternalRef)
		},
		patch: func(p *issueops.IssuePatch, raw json.RawMessage) error {
			var v *string
			if raw != nil {
				if err := json.Unmarshal(raw, &v); err != nil {
					return err
				}
			}
			p.ExternalRef = issueops.Field[*string]{Set: true, Value: v}
			return nil
		},
	},
	bdpStringMember("sourceSystem", func(is *types.Issue) *string { return &is.SourceSystem }, nil),
	func() bdpBodyMember {
		m := bdpTimeMember("startedAt", func(is *types.Issue) **time.Time { return &is.StartedAt }, nil)
		m.managed = true
		return m
	}(),
	func() bdpBodyMember {
		m := bdpTimeMember("closedAt", func(is *types.Issue) **time.Time { return &is.ClosedAt }, nil)
		m.managed = true
		return m
	}(),
	func() bdpBodyMember {
		m := bdpStringMember("closeReason", func(is *types.Issue) *string { return &is.CloseReason }, nil)
		m.managed = true
		return m
	}(),
	bdpTimeMember("deferUntil", func(is *types.Issue) **time.Time { return &is.DeferUntil }, func(p *issueops.IssuePatch) *issueops.Field[*time.Time] { return &p.DeferUntil }),
	bdpTimeMember("dueAt", func(is *types.Issue) **time.Time { return &is.DueAt }, func(p *issueops.IssuePatch) *issueops.Field[*time.Time] { return &p.DueAt }),
	bdpBoolMember("pinned", func(is *types.Issue) *bool { return &is.Pinned }),
	bdpReadOnlyMember(bdpStringMember("createdBy", func(is *types.Issue) *string { return &is.CreatedBy }, nil), bdpComputed),
	bdpReadOnlyMember(bdpBodyMember{
		name: "updatedAt",
		get:  func(is *types.Issue) any { return bdpTime(&is.UpdatedAt) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			t, err := bdpDecodeTime(raw)
			if t != nil {
				is.UpdatedAt = *t
			}
			return err
		},
	}, bdpComputed),
	bdpReadOnlyMember(bdpStringMember("closedBySession", func(is *types.Issue) *string { return &is.ClosedBySession }, nil), bdpReadOnly),
	bdpReadOnlyMember(bdpBodyMember{
		name: "arrivalSeq",
		get: func(is *types.Issue) any {
			if is.ArrivalSeq == 0 {
				return nil
			}
			return is.ArrivalSeq
		},
	}, bdpReadOnly),
	bdpReadOnlyMember(bdpTimeMember("leaseExpiresAt", func(is *types.Issue) **time.Time { return &is.LeaseExpiresAt }, nil), bdpReadOnly),
	bdpReadOnlyMember(bdpTimeMember("heartbeatAt", func(is *types.Issue) **time.Time { return &is.HeartbeatAt }, nil), bdpReadOnly),
	bdpReadOnlyMember(bdpStringMember("leaseGrantedNode", func(is *types.Issue) *string { return &is.LeaseGrantedNode }, nil), bdpReadOnly),
	bdpReadOnlyMember(bdpBodyMember{
		name: "compactionLevel",
		get: func(is *types.Issue) any {
			if is.CompactionLevel == 0 {
				return nil
			}
			return is.CompactionLevel
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			if raw == nil {
				return nil
			}
			return json.Unmarshal(raw, &is.CompactionLevel)
		},
	}, bdpReadOnly),
	bdpReadOnlyMember(bdpTimeMember("compactedAt", func(is *types.Issue) **time.Time { return &is.CompactedAt }, nil), bdpReadOnly),
	// Message.
	bdpSubtypeMember("message", bdpStringMember("sender", func(is *types.Issue) *string { return &is.Sender }, nil)),
	// Molecule.
	bdpSubtypeMember("molecule", bdpBodyMember{
		// OPEN(asdesired): Molecule's `bondedFrom` is `[BondRef]`, a
		// ResourceRef, so it carries each constituent's id and not bd's bond
		// type or bond point; a write sets the ids alone.
		name: "bondedFrom",
		get: func(is *types.Issue) any {
			if len(is.BondedFrom) == 0 {
				return nil
			}
			out := make([]any, len(is.BondedFrom))
			for i, b := range is.BondedFrom {
				out[i] = map[string]any{"id": b.SourceID}
			}
			return out
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			is.BondedFrom = nil
			if raw == nil {
				return nil
			}
			var refs []bdpRef
			if err := json.Unmarshal(raw, &refs); err != nil {
				return err
			}
			for _, ref := range refs {
				is.BondedFrom = append(is.BondedFrom, types.BondRef{SourceID: ref.ID})
			}
			return nil
		},
	}),
	bdpSubtypeMember("molecule", bdpBoolMember("isTemplate", func(is *types.Issue) *bool { return &is.IsTemplate })),
	bdpSubtypeMember("molecule", bdpBodyMember{
		name: "molType",
		get:  func(is *types.Issue) any { return bdpStr(string(is.MolType)) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			is.MolType = types.MolType(v)
			return err
		},
	}),
	bdpSubtypeMember("molecule", bdpBodyMember{
		name: "workType",
		get:  func(is *types.Issue) any { return bdpStr(string(is.WorkType)) },
		set: func(is *types.Issue, raw json.RawMessage) error {
			v, err := bdpDecodeString(raw)
			is.WorkType = types.WorkType(v)
			return err
		},
	}),
	// Gate.
	bdpSubtypeMember("gate", bdpStringMember("awaitId", func(is *types.Issue) *string { return &is.AwaitID }, func(p *issueops.IssuePatch) *issueops.Field[string] { return &p.AwaitID })),
	bdpSubtypeMember("gate", bdpStringMember("awaitType", func(is *types.Issue) *string { return &is.AwaitType }, nil)),
	bdpSubtypeMember("gate", bdpStringMember("sourceFormula", func(is *types.Issue) *string { return &is.SourceFormula }, nil)),
	bdpSubtypeMember("gate", bdpStringMember("sourceLocation", func(is *types.Issue) *string { return &is.SourceLocation }, nil)),
	bdpSubtypeMember("gate", bdpBodyMember{
		name: "timeout",
		get: func(is *types.Issue) any {
			if is.Timeout <= 0 {
				return nil
			}
			return bdpISODuration(is.Timeout)
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			is.Timeout = 0
			if raw == nil {
				return nil
			}
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			d, err := bdpParseISODuration(s)
			is.Timeout = d
			return err
		},
	}),
	bdpSubtypeMember("gate", bdpBodyMember{
		name: "waiters",
		get: func(is *types.Issue) any {
			if len(is.Waiters) == 0 {
				return nil
			}
			out := make([]any, len(is.Waiters))
			for i, w := range is.Waiters {
				out[i] = w
			}
			return out
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			is.Waiters = nil
			if raw == nil {
				return nil
			}
			return json.Unmarshal(raw, &is.Waiters)
		},
		patch: func(p *issueops.IssuePatch, raw json.RawMessage) error {
			var v []string
			if raw != nil {
				if err := json.Unmarshal(raw, &v); err != nil {
					return err
				}
			}
			p.Waiters = issueops.Field[[]string]{Set: true, Value: v}
			return nil
		},
	}),
	// Event.
	bdpSubtypeMember("event", bdpStringMember("actor", func(is *types.Issue) *string { return &is.Actor }, nil)),
	bdpSubtypeMember("event", bdpStringMember("eventKind", func(is *types.Issue) *string { return &is.EventKind }, nil)),
	bdpSubtypeMember("event", bdpStringMember("payload", func(is *types.Issue) *string { return &is.Payload }, nil)),
	bdpSubtypeMember("event", bdpStringMember("target", func(is *types.Issue) *string { return &is.Target }, nil)),
}

func bdpBoolMember(name string, field func(*types.Issue) *bool) bdpBodyMember {
	return bdpBodyMember{
		name: name,
		get: func(is *types.Issue) any {
			if !*field(is) {
				return nil
			}
			return true
		},
		set: func(is *types.Issue, raw json.RawMessage) error {
			*field(is) = false
			if raw == nil {
				return nil
			}
			return json.Unmarshal(raw, field(is))
		},
	}
}

// bdpUnservedMembers are the members issue.lumen declares that this scope
// does not serve (the OPEN above): read-only on every write.
var bdpUnservedMembers = map[string]bool{
	"isBlocked": true, "blockedByCount": true, "labels": true, "comments": true, "dependencies": true,
	"closeable": true, "closedChildren": true, "totalChildren": true,
}

// bdpMemberFor is the member name declares on a body of type path typ, or
// nil when the type declares no such member.
func bdpMemberFor(typ, name string) *bdpBodyMember {
	word := strings.TrimPrefix(typ, bdpIssuePackage)
	for i := range bdpMembers {
		m := &bdpMembers[i]
		if m.name == name && (m.subtype == "" || m.subtype == word) {
			return m
		}
	}
	return nil
}

// bdpIssueRep is an issue's representation: core.lumen#rep of its body.
type bdpIssueRep struct {
	ID           bdpRepID        `json:"id"`
	Type         string          `json:"type"`
	Body         map[string]any  `json:"body"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	CreatedAt    string          `json:"createdAt,omitempty"`
	StorageClass string          `json:"storageClass,omitempty"`
}

// bdpRepID is a representation's ResourceId: local, and unversioned.
type bdpRepID struct {
	ID string `json:"id"`
}

// bdpRepOf is the representation of one issue.
func bdpRepOf(is *types.Issue) bdpIssueRep {
	typ := bdpIssueTypePath(string(is.IssueType))
	rep := bdpIssueRep{ID: bdpRepID{ID: is.ID}, Type: typ, Body: map[string]any{}, StorageClass: "durable"}
	word := strings.TrimPrefix(typ, bdpIssuePackage)
	for i := range bdpMembers {
		m := &bdpMembers[i]
		if m.subtype != "" && m.subtype != word {
			continue
		}
		if v := m.get(is); v != nil {
			rep.Body[m.name] = v
		}
	}
	if md := bytes.TrimSpace(is.Metadata); len(md) > 0 && string(md) != "{}" && string(md) != "null" && json.Valid(md) {
		rep.Metadata = json.RawMessage(md)
	}
	if !is.CreatedAt.IsZero() {
		rep.CreatedAt = is.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	if is.Ephemeral {
		rep.StorageClass = "ephemeral"
	}
	return rep
}

// bdpGeneric is a representation as a generic JSON value, numbers kept
// exact: what a Filter reads and a JSON Patch edits.
func bdpGeneric(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	err = dec.Decode(&out)
	return out, err
}

// bdpWriteBody is a create's or a put's request body (core.lumen#WriteBody),
// read member by member.
type bdpWriteBody struct {
	typ       string
	issueType types.IssueType
	// body is the body's settable members, by name.
	body        map[string]json.RawMessage
	metadata    json.RawMessage
	hasMetadata bool
	requestedID json.RawMessage
	// The service-set members an import restores (verb "import" only).
	id           string
	createdAt    *time.Time
	storageClass string
	retired      bool
}

// bdpEnvelopeMembers are WriteBody's members (core.lumen#WriteBody): the
// representation's, and create's `requestedId`.
var bdpEnvelopeMembers = map[string]bool{
	"type": true, "authority": true, "body": true, "metadata": true, "requestedId": true,
	"id": true, "provenance": true, "createdAt": true, "storageClass": true, "retired": true,
}

// bdpServiceSet are the representation members the service sets: refused
// on create, ignored on put (core.lumen#rep).
var bdpServiceSet = map[string]bool{"id": true, "provenance": true, "createdAt": true, "storageClass": true, "retired": true}

// bdpReadWriteBody reads a WriteBody for verb ("create", "put" or "import").
// Input is closed: a member WriteBody does not define, a body member the
// type does not declare, and (on create) a service-set or read-only member
// are refused invalid-parameter; on put the service-set and read-only
// members are ignored. On import read-only members are kept: a restore sets
// them as they were.
func bdpReadWriteBody(raw []byte, verb string) (*bdpWriteBody, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return nil, bdpFail("malformed-request", "the body is not a JSON object (core.lumen#WriteBody)")
	}
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		switch {
		case !bdpEnvelopeMembers[name]:
			return nil, bdpFail("invalid-parameter", "%s: %q is not a member of a representation (core.lumen#WriteBody); %s's input is closed", verb, name, verb)
		case name == "requestedId" && verb != "create":
			return nil, bdpFail("invalid-parameter", "%s: requestedId is create's alone; on %s the id is the URL's", verb, verb)
		case bdpServiceSet[name] && verb == "create":
			return nil, bdpFail("invalid-parameter", "create: %q is set by the service, never by a writer (propose an id with requestedId)", name)
		}
	}
	out := &bdpWriteBody{body: map[string]json.RawMessage{}, requestedID: members["requestedId"]}
	if verb == "import" {
		if err := bdpReadRestored(members, out); err != nil {
			return nil, err
		}
		if out.retired {
			// A tombstone: its body is null and there is nothing more to read.
			return out, nil
		}
	}
	if a, ok := members["authority"]; ok && string(bytes.TrimSpace(a)) != "null" {
		// OPEN(core): an issue's type has no authority on this scope, and a
		// caller's authority could not be stored to be served back, so it is
		// declined rather than dropped.
		return nil, bdpFail("invalid-parameter", "%s: authority: this scope serves its issue types without an authority, and stores none", verb)
	}
	if err := json.Unmarshal(members["type"], &out.typ); err != nil || out.typ == "" {
		return nil, bdpFail("invalid-parameter", "%s: type: a type path is required", verb)
	}
	it, err := bdpIssueTypeFromPath(out.typ)
	if err != nil {
		return nil, err
	}
	out.issueType = it
	if md, ok := members["metadata"]; ok && string(bytes.TrimSpace(md)) != "null" {
		var obj map[string]json.RawMessage
		if json.Unmarshal(md, &obj) != nil || obj == nil {
			return nil, bdpFail("invalid-parameter", "%s: metadata: an object (core.lumen#Metadata)", verb)
		}
		out.metadata, out.hasMetadata = bytes.TrimSpace(md), true
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(members["body"], &body); err != nil || body == nil {
		return nil, bdpFail("invalid-parameter", "%s: body: an issue's body is a JSON object", verb)
	}
	if err := bdpReadBodyMembers(out.typ, body, verb, out.body); err != nil {
		return nil, err
	}
	return out, nil
}

// bdpReadRestored reads the service-set members of an import record: the id
// it restores, and its birth time, plane and retirement.
func bdpReadRestored(members map[string]json.RawMessage, out *bdpWriteBody) error {
	var id bdpRepID
	if err := json.Unmarshal(members["id"], &id); err != nil || id.ID == "" || strings.Contains(id.ID, "/") {
		return bdpFail("invalid-parameter", "id: a record names the issue it restores, as {\"id\": \"<issue id>\"}")
	}
	out.id = id.ID
	if raw, ok := members["createdAt"]; ok {
		t, err := bdpDecodeTime(raw)
		if err != nil {
			return bdpFail("invalid-parameter", "createdAt: %v", err)
		}
		out.createdAt = t
	}
	if raw, ok := members["storageClass"]; ok {
		if err := json.Unmarshal(raw, &out.storageClass); err != nil || (out.storageClass != "durable" && out.storageClass != "ephemeral") {
			return bdpFail("invalid-parameter", "storageClass: durable or ephemeral")
		}
	}
	if raw, ok := members["retired"]; ok {
		if err := json.Unmarshal(raw, &out.retired); err != nil {
			return bdpFail("invalid-parameter", "retired: a bool")
		}
	}
	return nil
}

// bdpReadBodyMembers checks a body's members against the type and copies the
// settable ones into into.
func bdpReadBodyMembers(typ string, body map[string]json.RawMessage, verb string, into map[string]json.RawMessage) error {
	names := make([]string, 0, len(body))
	for name := range body {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		m := bdpMemberFor(typ, name)
		if m == nil && !bdpUnservedMembers[name] {
			return bdpFail("invalid-parameter", "%s: body.%s: %s declares no such member; the body is closed", verb, name, typ)
		}
		readOnly := m == nil || m.access != bdpWritable
		switch {
		case readOnly && verb == "create":
			return bdpFail("invalid-parameter", "create: body.%s is computed or read-only, set by the service, never by a writer", name)
		case readOnly && verb != "import":
			continue
		case m == nil:
			continue
		}
		into[name] = body[name]
	}
	return nil
}

// bdpValidateBody checks a body's settable members against its type's
// declared schema: a value outside its member's type is validation-failed.
func bdpValidateBody(typ string, body map[string]json.RawMessage) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	// Check the complete representation before bd can auto-stamp a close
	// (issue-closed-requires-closed-at). Only the literal closed status counts.
	if status, err := bdpDecodeString(body["status"]); err == nil && status == string(types.StatusClosed) {
		if stamp, err := bdpDecodeString(body["closedAt"]); err != nil || stamp == "" {
			return bdpFail("validation-failed", "body.status closed requires closedAt. Use closeIssue to close an issue")
		}
	}
	if err := bdpCatalog().ValidateType(bdpBodyTypeName(typ), raw); err != nil {
		return bdpFail("validation-failed", "body: not a valid %s: %v", typ, err)
	}
	return nil
}

// bdpNewIssue is the issue a create or an import writes.
func bdpNewIssue(id string, wb *bdpWriteBody) (*types.Issue, error) {
	is := &types.Issue{ID: id, IssueType: wb.issueType}
	names := make([]string, 0, len(wb.body))
	for name := range wb.body {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		m := bdpMemberFor(wb.typ, name)
		if m == nil || m.set == nil {
			continue
		}
		if err := m.set(is, wb.body[name]); err != nil {
			return nil, bdpFail("invalid-parameter", "body.%s: %v", name, err)
		}
	}
	if wb.hasMetadata {
		is.Metadata = append(json.RawMessage(nil), wb.metadata...)
	}
	if wb.createdAt != nil {
		is.CreatedAt = *wb.createdAt
	}
	is.Ephemeral = wb.storageClass == "ephemeral"
	return is, nil
}

// bdpJSONEqual compares two JSON values as values (core.lumen#Rev's
// equality): members without regard to order, numbers by value. A nil is
// absent and equals only another nil.
func bdpJSONEqual(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, err1 := bdpDecodeAny(a)
	vb, err2 := bdpDecodeAny(b)
	if err1 != nil || err2 != nil {
		return bytes.Equal(a, b)
	}
	return bdpValueEqual(va, vb)
}

func bdpDecodeAny(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	return v, err
}

// bdpValueEqual is deep JSON equality, numbers compared by value.
func bdpValueEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		if x == y {
			return true
		}
		fx, e1 := strconv.ParseFloat(string(x), 64)
		fy, e2 := strconv.ParseFloat(string(y), 64)
		return e1 == nil && e2 == nil && fx == fy
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !bdpValueEqual(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !bdpValueEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}

// bdpPlanUpdate is the update that takes an issue from its current
// representation to the desired type, settable body and metadata, or
// changed=false when they are equal as JSON values (core.lumen#Rev: a write
// that changes nothing mints nothing).
//
// OPEN(asdesired): bd's update (issueops.IssuePatch) changes most of an
// issue's members but not all: `pinned`, `sourceSystem` and the Message,
// Molecule, Gate (bar `awaitId` and `waiters`) and Event members are set at
// creation and not by an update. A put or patch that would change one is
// refused invalid-parameter naming it, rather than half-applied.
// `closedAt`, `closeReason` and `startedAt` are bd's to set on a status
// change: a write that changes the status may leave them as they were, and bd
// sets them; changing one without a status change is refused the same way.
func bdpPlanUpdate(cur *types.Issue, typ string, issueType types.IssueType, body map[string]json.RawMessage, hasMetadata bool, metadata json.RawMessage) (issueops.IssuePatch, bool, error) {
	var p issueops.IssuePatch
	changed := false
	curRep := bdpRepOf(cur)
	if typ != curRep.Type {
		p.IssueType = issueops.Field[types.IssueType]{Set: true, Value: issueType}
		changed = true
	}
	curBody := map[string]json.RawMessage{}
	for name, v := range curRep.Body {
		raw, _ := json.Marshal(v)
		curBody[name] = raw
	}
	statusChanges := !bdpJSONEqual(curBody["status"], body["status"])
	seen := map[string]bool{}
	var names []string
	for name := range curBody {
		names = append(names, name)
	}
	for name := range body {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		m := bdpMemberFor(curRep.Type, name)
		if nm := bdpMemberFor(typ, name); nm != nil {
			m = nm
		}
		if m == nil || m.access != bdpWritable {
			continue
		}
		want := body[name]
		if bdpMemberFor(typ, name) == nil {
			// The new type does not declare it: it is to be absent.
			want = nil
		}
		if bdpJSONEqual(curBody[name], want) {
			continue
		}
		switch {
		case m.patch != nil:
			if err := m.patch(&p, want); err != nil {
				return p, false, bdpFail("invalid-parameter", "body.%s: %v", name, err)
			}
			changed = true
		case m.managed && statusChanges:
			// bd sets it with the status.
		default:
			return p, false, bdpFail("invalid-parameter", "body.%s: this scope cannot change %s on an existing issue (bd sets it at creation)", name, name)
		}
	}
	curMeta := curRep.Metadata
	if !hasMetadata {
		metadata = nil
	}
	if !bdpJSONEqual(curMeta, metadata) {
		if metadata == nil {
			// Absent is bd's empty metadata object.
			metadata = json.RawMessage(`{}`)
		}
		p.Metadata.Replace = issueops.Field[json.RawMessage]{Set: true, Value: metadata}
		changed = true
	}
	return p, changed, nil
}

// bdpISODuration spells d as an ISO 8601 duration (PT1H30M5S).
func bdpISODuration(d time.Duration) string {
	if d <= 0 {
		return "PT0S"
	}
	var b strings.Builder
	b.WriteString("PT")
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	if h > 0 {
		b.WriteString(strconv.FormatInt(int64(h), 10) + "H")
	}
	if m > 0 {
		b.WriteString(strconv.FormatInt(int64(m), 10) + "M")
	}
	if d > 0 || (h == 0 && m == 0) {
		b.WriteString(strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "S")
	}
	return b.String()
}

// bdpParseISODuration reads an ISO 8601 duration of days, hours, minutes
// and seconds (P1DT2H, PT15M, PT0.5S). Years, months and weeks have no fixed
// length and are refused.
func bdpParseISODuration(s string) (time.Duration, error) {
	rest, ok := strings.CutPrefix(s, "P")
	if !ok || rest == "" {
		return 0, fmt.Errorf("%q is not an ISO 8601 duration", s)
	}
	var total time.Duration
	inTime := false
	num := ""
	for _, c := range rest {
		switch {
		case c == 'T':
			if inTime || num != "" {
				return 0, fmt.Errorf("%q is not an ISO 8601 duration", s)
			}
			inTime = true
		case (c >= '0' && c <= '9') || c == '.':
			num += string(c)
		default:
			f, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, fmt.Errorf("%q is not an ISO 8601 duration", s)
			}
			var unit time.Duration
			switch {
			case !inTime && c == 'D':
				unit = 24 * time.Hour
			case inTime && c == 'H':
				unit = time.Hour
			case inTime && c == 'M':
				unit = time.Minute
			case inTime && c == 'S':
				unit = time.Second
			default:
				return 0, fmt.Errorf("%q: this scope reads days, hours, minutes and seconds", s)
			}
			total += time.Duration(f * float64(unit))
			num = ""
		}
	}
	if num != "" {
		return 0, fmt.Errorf("%q is not an ISO 8601 duration", s)
	}
	return total, nil
}
