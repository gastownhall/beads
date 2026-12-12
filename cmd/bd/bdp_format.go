package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// This file is where bd's own JSONL and a BDP export stream meet. A BDP
// service's import and export speak only the BDP stream; telling the two
// formats apart and converting between them is bd's, on the client
// (Donna, 2026-12-10):
//
//   - bd import reads the first record. A BDP stream goes to a BDP service
//     as it is, and is converted for a native store. bd's own JSONL is
//     converted for a BDP service, and goes to a native store as it is.
//   - bd export --format native|bdp says which one to write. The default is
//     the workspace's own: bdp on a BDP service, native on a native store.
//
// Every conversion, in both directions, goes through the one table and the
// few functions below, so an issue converts the same way on every path.

// The two record formats bd import and bd export know.
const (
	recordFormatNative = "native"
	recordFormatBDP    = "bdp"
)

// bdpPeekSize is how much of its input bd import looks at to tell the
// format. An export-begin record is short, so a first line longer than
// this is not one.
const bdpPeekSize = 1 << 20

// The begin record of a stream bd makes on the client says so in the two
// values Core gives it, since ExportBegin takes no other member: a scope
// under the reserved .invalid domain, which no service has, and a cursor
// no service hands out.
const (
	bdpClientMadeScope  = "http://bd-client-export.invalid/"
	bdpClientMadeCursor = "bd-client-export"
)

// bdpIssueMembers pairs each issue field bd's own export writes with the
// issue package member that holds it (issue.lumen, Issue). The first group
// is authored; the second is the package's readonly members, which a
// restore carries as they were. bdpIssueOf reads its member names here.
var bdpIssueMembers = []struct{ native, member string }{
	{"title", "title"},
	{"description", "description"},
	{"design", "design"},
	{"acceptance_criteria", "acceptanceCriteria"},
	{"notes", "notes"},
	{"spec_id", "specId"},
	{"status", "status"},
	{"priority", "priority"},
	{"assignee", "assignee"},
	{"owner", "owner"},
	{"estimated_minutes", "estimatedMinutes"},
	{"started_at", "startedAt"},
	{"closed_at", "closedAt"},
	{"close_reason", "closeReason"},
	{"due_at", "dueAt"},
	{"defer_until", "deferUntil"},
	{"external_ref", "externalRef"},
	{"source_system", "sourceSystem"},
	{"pinned", "pinned"},

	{"closed_by_session", "closedBySession"},
	{"arrival_seq", "arrivalSeq"},
	{"lease_expires_at", "leaseExpiresAt"},
	{"heartbeat_at", "heartbeatAt"},
	{"lease_granted_node", "leaseGrantedNode"},
	{"compaction_level", "compactionLevel"},
	{"compacted_at", "compactedAt"},
}

// bdpMemberOf is the issue package member that holds bd's own field
// native, or "" when the table has none.
func bdpMemberOf(native string) string {
	for _, m := range bdpIssueMembers {
		if m.native == native {
			return m.member
		}
	}
	return ""
}

// bdpNativeOf is bd's own field for the issue package member member, or "".
func bdpNativeOf(member string) string {
	for _, m := range bdpIssueMembers {
		if m.member == member {
			return m.native
		}
	}
	return ""
}

// bdpNativeDerived are the fields of bd's own issue record that the store
// works out from other data: counts and the blocked flag. A conversion
// leaves them out, since the other side works them out again.
var bdpNativeDerived = map[string]bool{
	"comment_count":    true,
	"dependency_count": true,
	"dependent_count":  true,
	"is_blocked":       true,
}

// bdpNativeProvenance are the fields of bd's own record that BDP keeps in
// a resource's provenance. A client cannot write provenance: Core needs a
// principal's id and basis, which bd's record does not have. So these are
// not written, and the service that imports the stream records its own.
var bdpNativeProvenance = map[string]bool{
	"created_by": true,
	"updated_at": true,
}

// bdpComputedMembers are the issue package's computed members. A service
// may project them into an issue's body; a conversion takes labels and
// comments from their own resources, and the rest from what it maps.
var bdpComputedMembers = map[string]bool{
	"isBlocked":      true,
	"blockedByCount": true,
	"labels":         true,
	"comments":       true,
	"dependencies":   true,
	"createdBy":      true,
}

// sniffRecordFormat reads the first line of br that is not blank, without
// taking it from br, and says which format it starts: recordFormatBDP for
// an export-begin record, recordFormatNative for one of bd's own records,
// and "" for anything else, an empty input included.
func sniffRecordFormat(br *bufio.Reader) string {
	buf, _ := br.Peek(bdpPeekSize)
	rest := buf
	for len(rest) > 0 {
		line := rest
		nl := bytes.IndexByte(rest, '\n')
		if nl >= 0 {
			line, rest = rest[:nl], rest[nl+1:]
		} else {
			rest = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if nl < 0 && len(buf) == bdpPeekSize {
			// The line runs past what bd looked at. An export-begin
			// record is never that long, so an object is one of bd's own.
			if line[0] == '{' {
				return recordFormatNative
			}
			return ""
		}
		return classifyRecord(line)
	}
	return ""
}

// classifyRecord says which format one line of JSON belongs to.
func classifyRecord(line []byte) string {
	var probe map[string]json.RawMessage
	if json.Unmarshal(line, &probe) != nil {
		return ""
	}
	var kind string
	_ = json.Unmarshal(probe["kind"], &kind)
	if kind == "export-begin" {
		return recordFormatBDP
	}
	for _, k := range []string{"_schema", "_type", "id", "title"} {
		if _, ok := probe[k]; ok {
			return recordFormatNative
		}
	}
	return ""
}

// bdpNeitherFormat is what bd says about an input in neither format.
const bdpNeitherFormat = "the input is in neither format bd import reads: a BDP export stream (its first line an export-begin record, as bd export writes on a BDP service) or bd's own JSONL (issue and memory records, as bd export writes on a native store)"

// jsonZero reports whether raw is JSON's null, false, 0, "", [] or {}: a
// field that says nothing.
func jsonZero(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", "false", "0", `""`, "[]", "{}":
		return true
	}
	return false
}

// bdpRecordError is a record that does not convert, by its line.
type bdpRecordError struct {
	line int
	why  string
}

func (e *bdpRecordError) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.why) }

// bdpOut is one resource line of a stream bd makes.
type bdpOut struct {
	ID        map[string]string `json:"id"`
	Type      string            `json:"type"`
	Body      any               `json:"body"`
	Metadata  json.RawMessage   `json:"metadata,omitempty"`
	CreatedAt json.RawMessage   `json:"createdAt,omitempty"`
}

// nativeToBDP converts bd's own JSONL into one BDP export stream: the
// begin record, every issue, its labels and comments, the memories, and
// the end record. filtered marks the stream as a filtered one. notes are
// what the conversion did not carry, for bd to say on stderr. A record
// that does not convert stops the whole conversion, by its line.
func nativeToBDP(r io.Reader, filtered bool) (stream []byte, notes []string, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	var issues, labels, comments, memories []bdpOut
	provenance := false
	line := 0
	for scanner.Scan() {
		line++
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var rec map[string]json.RawMessage
		if err := json.Unmarshal(text, &rec); err != nil {
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("not a JSON object: %v", err)}
		}
		if _, isHeader := rec["_schema"]; isHeader {
			continue
		}
		var kind string
		_ = json.Unmarshal(rec["_type"], &kind)
		switch kind {
		case "memory":
			m, err := nativeMemoryToBDP(rec)
			if err != nil {
				return nil, nil, &bdpRecordError{line, err.Error()}
			}
			memories = append(memories, m)
			continue
		case "", "issue":
		default:
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("a record of _type %q, which bd does not convert", kind)}
		}
		issue, ls, cs, prov, err := nativeIssueToBDP(rec)
		if err != nil {
			return nil, nil, &bdpRecordError{line, err.Error()}
		}
		provenance = provenance || prov
		issues = append(issues, issue)
		labels = append(labels, ls...)
		comments = append(comments, cs...)
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	begin := map[string]any{"kind": "export-begin", "scope": bdpClientMadeScope, "cursor": bdpClientMadeCursor}
	if filtered {
		begin["filtered"] = true
	}
	writeJSONLine(&buf, begin)
	count := 0
	for _, group := range [][]bdpOut{issues, labels, comments, memories} {
		for _, o := range group {
			writeJSONLine(&buf, o)
			count++
		}
	}
	writeJSONLine(&buf, map[string]any{"kind": "export-end", "count": count})
	if provenance {
		notes = append(notes, "created_by, updated_at and comment authors are not written: they are a resource's provenance, which the service records for itself")
	}
	return buf.Bytes(), notes, nil
}

// writeJSONLine writes v and a newline. The values are bd's own maps and
// structs, which always marshal.
func writeJSONLine(w *bytes.Buffer, v any) {
	raw, _ := json.Marshal(v)
	w.Write(raw)
	w.WriteByte('\n')
}

// nativeIssueToBDP converts one of bd's issue records into its resource
// and the resources of its labels and comments. hadProvenance says the
// record held fields only provenance keeps.
func nativeIssueToBDP(rec map[string]json.RawMessage) (issue bdpOut, labels, comments []bdpOut, hadProvenance bool, err error) {
	var id string
	if json.Unmarshal(rec["id"], &id) != nil || id == "" {
		return issue, nil, nil, false, fmt.Errorf("an issue with no id: a BDP stream names every resource")
	}
	if _, err := wire.ParsePathID(id); err != nil {
		return issue, nil, nil, false, fmt.Errorf("issue %s: %v", id, err)
	}
	body := map[string]json.RawMessage{}
	typ := bdproute.IssueType + "/task"
	for key, raw := range rec {
		if member := bdpMemberOf(key); member != "" {
			if string(bytes.TrimSpace(raw)) != "null" {
				body[member] = raw
			}
			continue
		}
		switch {
		case key == "_type" || key == "id" || key == "labels" || key == "comments" || key == "metadata" || key == "created_at":
		case key == "issue_type":
			var name string
			if json.Unmarshal(raw, &name) == nil && name != "" {
				if typ, err = bdproute.IssueTypePath(name); err != nil {
					return issue, nil, nil, false, fmt.Errorf("issue %s: issue_type %q: %v", id, name, err)
				}
			}
		case bdpNativeDerived[key]:
		case bdpNativeProvenance[key]:
			hadProvenance = hadProvenance || !jsonZero(raw)
		case key == "dependencies":
			if !jsonZero(raw) {
				return issue, nil, nil, false, fmt.Errorf("issue %s has dependencies, which bd does not convert yet: the issue package gives its dependency types no type paths", id)
			}
		case jsonZero(raw):
		default:
			return issue, nil, nil, false, fmt.Errorf("issue %s has %s, a field with no place in a BDP issue", id, key)
		}
	}
	// The issue package requires a status and a priority; these are bd's
	// defaults, as bd create sends them.
	if _, ok := body["status"]; !ok {
		body["status"] = json.RawMessage(`"open"`)
	}
	if _, ok := body["priority"]; !ok {
		body["priority"] = json.RawMessage(`2`)
	}
	issue = bdpOut{ID: map[string]string{"id": id}, Type: typ, Body: body}
	if raw, ok := rec["metadata"]; ok && !jsonZero(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return issue, nil, nil, false, fmt.Errorf("issue %s: metadata is not a JSON object", id)
		}
		issue.Metadata = raw
	}
	if raw, ok := rec["created_at"]; ok && !jsonZero(raw) {
		issue.CreatedAt = raw
	}

	var names []string
	if raw, ok := rec["labels"]; ok && !jsonZero(raw) {
		if err := json.Unmarshal(raw, &names); err != nil {
			return issue, nil, nil, false, fmt.Errorf("issue %s: labels is not a list of names", id)
		}
	}
	for _, name := range names {
		l, err := bdpLabelResource(id, name)
		if err != nil {
			return issue, nil, nil, false, fmt.Errorf("issue %s: %v", id, err)
		}
		labels = append(labels, l)
	}

	var notes []struct {
		ID        string          `json:"id"`
		Author    string          `json:"author"`
		Text      string          `json:"text"`
		CreatedAt json.RawMessage `json:"created_at"`
	}
	if raw, ok := rec["comments"]; ok && !jsonZero(raw) {
		if err := json.Unmarshal(raw, &notes); err != nil {
			return issue, nil, nil, false, fmt.Errorf("issue %s: comments is not a list of comments", id)
		}
	}
	for _, c := range notes {
		if c.ID == "" {
			return issue, nil, nil, false, fmt.Errorf("issue %s: a comment with no id: a BDP stream names every resource", id)
		}
		if _, err := wire.ParsePathID(c.ID); err != nil {
			return issue, nil, nil, false, fmt.Errorf("issue %s: comment %s: %v", id, c.ID, err)
		}
		hadProvenance = hadProvenance || c.Author != ""
		out := bdpOut{
			ID:   map[string]string{"id": c.ID},
			Type: bdproute.TypeComment,
			Body: map[string]any{"target": map[string]string{"id": id}, "body": c.Text},
		}
		if !jsonZero(c.CreatedAt) {
			out.CreatedAt = c.CreatedAt
		}
		comments = append(comments, out)
	}
	return issue, labels, comments, hadProvenance, nil
}

// bdpLabelResource is the resource of the label name on the issue target.
// Labels are under design (gastownhall/bdp#817); this is the one place a
// conversion says what a label is.
func bdpLabelResource(target, name string) (bdpOut, error) {
	id, err := bdproute.LabelID(target, name)
	if err != nil {
		return bdpOut{}, err
	}
	return bdpOut{
		ID:   map[string]string{"id": id},
		Type: bdproute.TypeLabel,
		Body: map[string]any{"target": map[string]string{"id": target}, "name": name},
	}, nil
}

// nativeMemoryToBDP converts one of bd's memory records: its key is the
// Memory's id, as bd remember writes one.
func nativeMemoryToBDP(rec map[string]json.RawMessage) (bdpOut, error) {
	var m struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	raw, _ := json.Marshal(rec)
	if json.Unmarshal(raw, &m) != nil || m.Key == "" {
		return bdpOut{}, fmt.Errorf("a memory record with no key")
	}
	if err := memoryID(m.Key); err != nil {
		return bdpOut{}, err
	}
	return bdpOut{
		ID:   map[string]string{"id": m.Key},
		Type: bdproute.TypeMemory,
		Body: map[string]any{"title": memoryTitle(m.Value), "body": m.Value},
	}, nil
}

// bdpStreamResource is one resource line of a BDP stream, as a conversion
// reads it.
type bdpStreamResource struct {
	bdpResource
	Metadata json.RawMessage `json:"metadata"`
	Retired  bool            `json:"retired"`
}

// bdpToNative converts one BDP export stream into bd's own JSONL: every
// issue, with its labels and comments folded in, then the memories by key.
// notes are what bd's own format has no place for, for bd to say on
// stderr. A resource that does not convert stops the conversion, by its
// line.
func bdpToNative(r io.Reader) (native []byte, notes []string, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	type issueAt struct {
		rec map[string]any
		id  string
	}
	var issues []issueAt
	byID := map[string]map[string]any{}
	labels := map[string][]string{}
	type comment struct {
		ID        string `json:"id"`
		IssueID   string `json:"issue_id"`
		Author    string `json:"author,omitempty"`
		Text      string `json:"text"`
		CreatedAt string `json:"created_at,omitempty"`
	}
	comments := map[string][]comment{}
	memories := map[string]string{}
	kv, orphanLabels, orphanComments := 0, 0, 0
	line, begun := 0, false
	for scanner.Scan() {
		line++
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var frame struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(text, &frame); err != nil {
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("not a JSON object: %v", err)}
		}
		if !begun {
			if frame.Kind != "export-begin" {
				return nil, nil, &bdpRecordError{line, "a BDP stream starts with an export-begin record"}
			}
			begun = true
			continue
		}
		if frame.Kind == "export-end" {
			break
		}
		var res bdpStreamResource
		if err := json.Unmarshal(text, &res); err != nil || res.ID.ID == "" {
			return nil, nil, &bdpRecordError{line, "not a resource with an id"}
		}
		if res.Retired {
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("%s is a removed resource, which bd's own format has no record for", res.ID.ID)}
		}
		typ := res.typeName()
		_, hasSource := res.Body["source"]
		_, hasTarget := res.Body["target"]
		switch {
		case hasSource && hasTarget:
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("%s is a relationship (%s), which bd does not convert yet: the issue package gives its dependency types no type paths", res.ID.ID, typ)}
		case typ == bdproute.IssueType || strings.HasPrefix(typ, bdproute.IssueType+"/"):
			rec, err := bdpIssueToNative(res, typ)
			if err != nil {
				return nil, nil, &bdpRecordError{line, err.Error()}
			}
			issues = append(issues, issueAt{rec, res.ID.ID})
			byID[res.ID.ID] = rec
		case typ == bdproute.TypeLabel:
			var target struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(res.Body["target"], &target)
			labels[target.ID] = append(labels[target.ID], res.text("name"))
		case typ == bdproute.TypeComment:
			var target struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(res.Body["target"], &target)
			comments[target.ID] = append(comments[target.ID], comment{ID: res.ID.ID, IssueID: target.ID, Author: res.actor(), Text: res.text("body"), CreatedAt: res.CreatedAt})
		case typ == bdproute.TypeMemory:
			value := res.text("body")
			if value == "" {
				value = res.text("title")
			}
			memories[res.ID.ID] = value
		case typ == bdproute.TypeKvEntry:
			kv++
		default:
			return nil, nil, &bdpRecordError{line, fmt.Sprintf("%s is of type %s, which bd's own format has no record for", res.ID.ID, typ)}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}
	if !begun {
		return nil, nil, fmt.Errorf("the input is empty: a BDP stream starts with an export-begin record")
	}
	for target, names := range labels {
		rec, ok := byID[target]
		if !ok {
			orphanLabels += len(names)
			continue
		}
		sort.Strings(names)
		rec["labels"] = names
	}
	for target, cs := range comments {
		rec, ok := byID[target]
		if !ok {
			orphanComments += len(cs)
			continue
		}
		sort.SliceStable(cs, func(i, j int) bool {
			if cs[i].CreatedAt != cs[j].CreatedAt {
				return cs[i].CreatedAt < cs[j].CreatedAt
			}
			return cs[i].ID < cs[j].ID
		})
		rec["comments"] = cs
	}
	var buf bytes.Buffer
	for _, is := range issues {
		raw, err := json.Marshal(is.rec)
		if err != nil {
			return nil, nil, fmt.Errorf("issue %s: %v", is.id, err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	keys := make([]string, 0, len(memories))
	for k := range memories {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeJSONLine(&buf, map[string]string{"_type": "memory", "key": k, "value": memories[k]})
	}
	if kv > 0 {
		notes = append(notes, fmt.Sprintf("left out %d key-value entries: bd's own export carries none", kv))
	}
	if orphanLabels > 0 {
		notes = append(notes, fmt.Sprintf("left out %d labels whose issue is not in the stream", orphanLabels))
	}
	if orphanComments > 0 {
		notes = append(notes, fmt.Sprintf("left out %d comments whose issue is not in the stream", orphanComments))
	}
	return buf.Bytes(), notes, nil
}

// bdpIssueToNative converts one issue resource into bd's own issue record,
// without its labels and comments, which bdpToNative folds in.
func bdpIssueToNative(res bdpStreamResource, typ string) (map[string]any, error) {
	rec := map[string]any{"_type": "issue", "id": res.ID.ID, "issue_type": lastSegment(typ)}
	for member, raw := range res.Body {
		if native := bdpNativeOf(member); native != "" {
			if string(bytes.TrimSpace(raw)) != "null" {
				rec[native] = raw
			}
			continue
		}
		switch {
		case member == "isBlocked":
			if !jsonZero(raw) {
				rec["is_blocked"] = raw
			}
		case bdpComputedMembers[member]:
		default:
			return nil, fmt.Errorf("issue %s has the member %s, which bd's own issue record has no field for", res.ID.ID, member)
		}
	}
	if res.CreatedAt != "" {
		rec["created_at"] = res.CreatedAt
	}
	if res.Provenance.CommittedAt != "" {
		rec["updated_at"] = res.Provenance.CommittedAt
	}
	if who := res.actor(); who != "" {
		rec["created_by"] = who
	} else if who := res.text("createdBy"); who != "" {
		rec["created_by"] = who
	}
	if !jsonZero(res.Metadata) {
		rec["metadata"] = res.Metadata
	}
	return rec, nil
}

// bdpPrintNotes says on stderr what a conversion did not carry.
func bdpPrintNotes(notes []string) {
	for _, n := range notes {
		fmt.Fprintf(os.Stderr, "Note: %s\n", n) //nolint:gosec // G705: a terminal, not a browser context
	}
}

// bdpRefuseBefore is bd import or bd export refusing before it sends
// anything, said as the other commands on a BDP service say it.
func bdpRefuseBefore(command, serverURL, reason string) error {
	fmt.Fprintf(os.Stderr, "Error: bd %s cannot be sent to the BDP service at %s as one request:\n  %s\n", command, serverURL, reason) //nolint:gosec // G705: a terminal, not a browser context
	return &exitError{Code: bdpExitNotSupported}
}

// exportFormat is the format bd export writes, read from --format: "" for
// the workspace's own, else recordFormatNative or recordFormatBDP. It is
// set by runExport before either export runs.
var exportFormat string

// readExportFormat reads bd export's --format. bd has a hidden root
// --format that is an alias for --json (GH#2612); bd export takes two more
// values on it, and registers no flag of its own, so the alias keeps
// working as it did (a local --format would shadow it, GH#6278). A nil
// command is a caller with no flags (tests call runExport(nil, nil)), so
// it is the workspace's own format.
func readExportFormat(cmd *cobra.Command) (string, error) {
	if cmd == nil || !cmd.Flags().Changed("format") {
		return "", nil
	}
	v, _ := cmd.Flags().GetString("format")
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "json":
		return "", nil
	case recordFormatNative:
		return recordFormatNative, nil
	case recordFormatBDP:
		return recordFormatBDP, nil
	}
	return "", fmt.Errorf("--format %q: bd export writes native (bd's own JSONL) or bdp (a BDP export stream); json is an alias for --json", v)
}
