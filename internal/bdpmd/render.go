// Package bdpmd renders a BDP answer, which is any JSON value, as markdown
// for a person or an agent to read.
//
// The rendering is a function of the value alone. It needs no schema, so it
// works for an open type, an ad-hoc type and a service that serves no type
// definitions. Its rules are in RULES.md beside this file, and each file
// pair under testdata is one input and its exact output.
//
// The output is for reading. It is not meant to be parsed back: JSON is the
// form for that.
package bdpmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Options is what a rendering knows besides the value.
type Options struct {
	// Scope is the URL of the scope the answer came from. A reference into
	// it prints as its id alone; a reference into another scope prints as a
	// link.
	Scope string
	// Page says the value is a page, {items, cursor}: its items print as a
	// list and a last line says how many there are.
	Page bool
	// History says the page's items are revisions of one resource: each row
	// leads with its revision and when it was committed.
	History bool
}

// Section is a block a caller adds to a resource's rendering, after the
// sections of the resource itself: a heading and the markdown under it.
type Section struct {
	Heading string
	Body    string
}

// Render is v as markdown.
func Render(v []byte, o Options) ([]byte, error) {
	return RenderWith(v, o)
}

// RenderWith is Render, with sections of the caller's own added: for a
// resource before its envelope, for anything else at the end.
func RenderWith(v []byte, o Options, extra ...Section) ([]byte, error) {
	n, err := parse(v)
	if err != nil {
		return nil, err
	}
	r := renderer{o: o}
	r.top(n, extra)
	if len(r.blocks) == 0 {
		return nil, nil
	}
	return []byte(strings.Join(r.blocks, "\n\n") + "\n"), nil
}

// ResourceTable is a list of resources as a table: id, type and the summary
// members (the title or name, status, priority), a column for each that some
// resource fills. It is the table a page of resources prints as, for a
// caller that composes its own sections.
func ResourceTable(items []json.RawMessage, o Options) (string, error) {
	return LabeledResourceTable("", nil, items, o)
}

// LabeledResourceTable is ResourceTable with a first column of the caller's
// own: its header, and a label for each resource. bd show uses it to say how
// each related resource is related.
func LabeledResourceTable(header string, labels []string, items []json.RawMessage, o Options) (string, error) {
	nodes := make([]node, len(items))
	for i, it := range items {
		n, err := parse(it)
		if err != nil {
			return "", err
		}
		nodes[i] = n
	}
	r := renderer{o: o}
	return r.resourceTable(nodes, header, labels), nil
}

// Bullets is lines as a bullet list.
func Bullets(lines []string) string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = "- " + l
	}
	return strings.Join(out, "\n")
}

// kind is a JSON value's kind.
type kind int

const (
	kNull kind = iota
	kBool
	kNumber
	kString
	kArray
	kObject
)

// node is a JSON value that keeps its members in the order they came and a
// number as it was written.
type node struct {
	kind    kind
	text    string
	items   []node
	members []member
}

type member struct {
	key string
	val node
}

func parse(v []byte) (node, error) {
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber()
	n, err := parseValue(dec)
	if err != nil {
		return node{}, fmt.Errorf("not JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return node{}, fmt.Errorf("not JSON: more than one value")
	}
	return n, nil
}

func parseValue(dec *json.Decoder) (node, error) {
	tok, err := dec.Token()
	if err != nil {
		return node{}, err
	}
	switch t := tok.(type) {
	case nil:
		return node{kind: kNull}, nil
	case bool:
		return node{kind: kBool, text: fmt.Sprint(t)}, nil
	case json.Number:
		return node{kind: kNumber, text: t.String()}, nil
	case string:
		return node{kind: kString, text: strings.ReplaceAll(t, "\r\n", "\n")}, nil
	case json.Delim:
		if t == '[' {
			n := node{kind: kArray}
			for dec.More() {
				item, err := parseValue(dec)
				if err != nil {
					return node{}, err
				}
				n.items = append(n.items, item)
			}
			_, err := dec.Token()
			return n, err
		}
		n := node{kind: kObject}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return node{}, err
			}
			val, err := parseValue(dec)
			if err != nil {
				return node{}, err
			}
			key, _ := k.(string)
			n.members = append(n.members, member{key, val})
		}
		_, err := dec.Token()
		return n, err
	}
	return node{}, fmt.Errorf("unexpected token %v", tok)
}

// get is the member named key, if n is an object that has one.
func (n node) get(key string) (node, bool) {
	if n.kind != kObject {
		return node{}, false
	}
	for _, m := range n.members {
		if m.key == key {
			return m.val, true
		}
	}
	return node{}, false
}

// str is the member named key when it is a one-line string that is not
// empty, otherwise "".
func (n node) str(key string) string {
	v, ok := n.get(key)
	if !ok || v.kind != kString || strings.Contains(v.text, "\n") {
		return ""
	}
	return strings.TrimSpace(v.text)
}

// empty reports a value with nothing to show: null, "", [], {} and an
// object or array holding only such values.
func (n node) empty() bool {
	switch n.kind {
	case kNull:
		return true
	case kString:
		return strings.TrimSpace(n.text) == ""
	case kArray:
		for _, it := range n.items {
			if !it.empty() {
				return false
			}
		}
		return true
	case kObject:
		for _, m := range n.members {
			if !m.val.empty() {
				return false
			}
		}
		return true
	}
	return false
}

// multiline reports a string of more than one line.
func (n node) multiline() bool {
	return n.kind == kString && strings.Contains(strings.TrimSpace(n.text), "\n")
}

// scalar reports a value that fits on a line as it is: a boolean, a number
// or a one-line string.
func (n node) scalar() bool {
	return n.kind == kBool || n.kind == kNumber || (n.kind == kString && !n.multiline())
}

type renderer struct {
	o      Options
	blocks []string
}

func (r *renderer) add(block string) {
	if block = strings.Trim(block, "\n"); strings.TrimSpace(block) != "" {
		r.blocks = append(r.blocks, block)
	}
}

// ref is n as a reference when it is one: an object with an id, and nothing
// but a scope and a revision beside it. It prints as the id in a code span,
// with @rev when pinned, and as a link when it is in another scope, or
// with the scope named when the scope is not an address.
func (r *renderer) ref(n node) (string, bool) {
	if n.kind != kObject || len(n.members) == 0 {
		return "", false
	}
	for _, m := range n.members {
		if (m.key != "id" && m.key != "scope" && m.key != "rev") || m.val.kind != kString || m.val.multiline() {
			return "", false
		}
	}
	id := n.str("id")
	if id == "" {
		return "", false
	}
	text := id
	if rev := n.str("rev"); rev != "" {
		text += "@" + rev
	}
	scope := n.str("scope")
	if scope == "" || strings.TrimRight(scope, "/") == strings.TrimRight(r.o.Scope, "/") {
		return code(text), true
	}
	if !strings.HasPrefix(scope, "http://") && !strings.HasPrefix(scope, "https://") {
		// A scope that is not an address cannot make a link.
		return code(text) + " (scope " + code(scope) + ")", true
	}
	return "[" + code(text) + "](" + strings.TrimRight(scope, "/") + "/" + (&url.URL{Path: id}).EscapedPath() + ")", true
}

// code is s in a code span.
func code(s string) string {
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	longest, run := 0, 0
	for _, c := range s {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	return fence + " " + s + " " + fence
}

// line is n on one line, when it fits on one: a scalar, a reference, or a
// list of those none of which holds a comma.
func (r *renderer) line(n node) (string, bool) {
	if n.empty() {
		return "", false
	}
	if n.scalar() {
		return strings.TrimSpace(n.text), true
	}
	if s, ok := r.ref(n); ok {
		return s, true
	}
	if n.kind != kArray {
		return "", false
	}
	parts := make([]string, 0, len(n.items))
	for _, it := range n.items {
		s, ok := r.one(it)
		if !ok || strings.Contains(s, ",") {
			return "", false
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", "), true
}

// one is a scalar or a reference on one line.
func (r *renderer) one(n node) (string, bool) {
	if n.empty() {
		return "", false
	}
	if n.scalar() {
		return strings.TrimSpace(n.text), true
	}
	return r.ref(n)
}

// nests reports a value that prints as bullets under its key: it holds no
// text of several lines and no list of objects, at any depth.
func (r *renderer) nests(n node) bool {
	if _, ok := r.line(n); ok || n.empty() {
		return true
	}
	switch n.kind {
	case kObject:
		for _, m := range n.members {
			if !r.nests(m.val) {
				return false
			}
		}
		return true
	case kArray:
		for _, it := range n.items {
			if _, ok := r.one(it); !ok {
				return false
			}
		}
		return true
	}
	return false
}

// isResource reports a representation: an object with an id that holds an
// id, a type and a body.
func isResource(n node) bool {
	id, ok := n.get("id")
	if !ok || id.str("id") == "" || n.str("type") == "" {
		return false
	}
	body, ok := n.get("body")
	return ok && body.kind == kObject
}

func (r *renderer) top(n node, extra []Section) {
	switch {
	case r.o.Page && n.kind == kObject:
		if items, ok := n.get("items"); ok && items.kind == kArray {
			r.list(items.items)
			footer := fmt.Sprintf("%d shown.", len(items.items))
			if c := n.str("cursor"); c != "" {
				footer += " More remain: " + code("--cursor "+c)
			}
			r.add(footer)
			break
		}
		r.object(n, 1, "")
	case isResource(n):
		r.resource(n, extra)
		return
	case n.kind == kObject:
		title := n.str("title")
		key := "title"
		if title == "" {
			title, key = n.str("name"), "name"
		}
		if title == "" {
			key = ""
		} else {
			r.add("# " + title)
		}
		r.object(n, 1, key)
	default:
		r.value(n, 1)
	}
	r.sections(extra, 2)
}

func (r *renderer) sections(extra []Section, level int) {
	for _, s := range extra {
		if strings.TrimSpace(s.Body) == "" {
			continue
		}
		r.add(heading(level, s.Heading))
		r.add(s.Body)
	}
}

// quiet are the envelope members a resource's rendering leaves out: they
// say how the resource is kept, not what it is. The JSON modes have them.
var quiet = map[string]bool{"authority": true, "provenance": true, "createdAt": true, "storageClass": true}

// resource prints a representation: its title, a line with its id, type
// and revision, then its body. Of the rest of the envelope, what is not
// quiet goes below a rule.
func (r *renderer) resource(n node, extra []Section) {
	id, _ := n.get("id")
	body, _ := n.get("body")
	title, titleKey := body.str("title"), "title"
	if title == "" {
		title, titleKey = body.str("name"), "name"
	}
	if title == "" {
		title, titleKey = id.str("id"), ""
	}
	r.add("# " + title)

	bare := node{kind: kObject}
	for _, m := range id.members {
		if m.key != "rev" {
			bare.members = append(bare.members, m)
		}
	}
	ident, _ := r.ref(bare)
	ident += " · " + n.str("type")
	if rev := id.str("rev"); rev != "" {
		ident += " · rev " + code(rev)
	}
	r.add(ident)

	r.object(body, 1, titleKey)

	// The envelope: what does not fit in a bullet gets a section of its
	// own, the rest goes below the rule.
	var foot []string
	for _, m := range n.members {
		if m.key == "id" || m.key == "type" || m.key == "body" || quiet[m.key] || m.val.empty() {
			continue
		}
		if r.nests(m.val) {
			foot = append(foot, r.bullet(m)...)
			continue
		}
		r.add(heading(2, m.key))
		r.value(m.val, 2)
	}
	r.sections(extra, 2)
	if len(foot) > 0 {
		r.add("---")
		r.add(strings.Join(foot, "\n"))
	}
}

// object prints an object's members under a heading of the given level:
// first the ones that fit in a bullet, then a section for each of the rest.
// skip names a member already shown as the title.
func (r *renderer) object(n node, level int, skip string) {
	var bullets []string
	var later []member
	for _, m := range n.members {
		if m.val.empty() || (skip != "" && m.key == skip) {
			continue
		}
		if r.nests(m.val) {
			bullets = append(bullets, r.bullet(m)...)
		} else {
			later = append(later, m)
		}
	}
	r.add(strings.Join(bullets, "\n"))
	for _, m := range later {
		r.add(heading(level+1, m.key))
		r.value(m.val, level+1)
	}
}

// bullet is one member as a bullet: on its line when it fits, otherwise
// with its value nested under it.
func (r *renderer) bullet(m member) []string {
	if s, ok := r.line(m.val); ok {
		return []string{"- **" + m.key + ":** " + s}
	}
	return append([]string{"- **" + m.key + ":**"}, indent(r.nested(m.val), 2)...)
}

// value prints a value as blocks under a heading of the given level.
func (r *renderer) value(n node, level int) {
	switch {
	case n.empty():
	case n.multiline():
		r.add(demote(n.text, level))
	case n.kind == kObject:
		if s, ok := r.ref(n); ok {
			r.add(s)
			return
		}
		r.object(n, level, "")
	case n.kind == kArray:
		r.list(n.items)
	default:
		r.add(strings.TrimSpace(n.text))
	}
}

// list prints a list: resources as the resource table, objects whose
// members each fit in a cell as a table, values that each fit on a line as
// bullets, and anything else as numbered items.
func (r *renderer) list(items []node) {
	if len(items) == 0 {
		return
	}
	resources, cells, lines := true, true, true
	for _, it := range items {
		resources = resources && isResource(it)
		if _, ok := r.one(it); !ok {
			lines = false
		}
		if it.kind != kObject || it.empty() {
			cells = false
			continue
		}
		if _, ok := r.ref(it); ok {
			cells = false
			continue
		}
		for _, m := range it.members {
			if _, ok := r.line(m.val); !ok && !m.val.empty() {
				cells = false
			}
		}
	}
	switch {
	case resources || r.o.History:
		r.add(r.resourceTable(items, "", nil))
	case cells:
		var cols []string
		have := map[string]bool{}
		rows := make([]map[string]string, len(items))
		for i, it := range items {
			rows[i] = map[string]string{}
			for _, m := range it.members {
				s, ok := r.line(m.val)
				if !ok {
					continue
				}
				rows[i][m.key] = s
				if !have[m.key] {
					have[m.key] = true
					cols = append(cols, m.key)
				}
			}
		}
		if tableWidth(cols, rows) > maxTableWidth {
			// Too wide to read as a table: each item under its own
			// number, its members labeled.
			r.add(strings.Join(r.numbered(items), "\n"))
			break
		}
		r.add(table(cols, rows, true))
	case lines:
		out := make([]string, len(items))
		for i, it := range items {
			s, _ := r.one(it)
			out[i] = "- " + s
		}
		r.add(strings.Join(out, "\n"))
	default:
		r.add(strings.Join(r.numbered(items), "\n"))
	}
}

// numbered is a list as numbered items, each item's value nested in it.
func (r *renderer) numbered(items []node) []string {
	var out []string
	for i, it := range items {
		prefix := fmt.Sprintf("%d. ", i+1)
		lines := r.nested(it)
		if len(lines) == 0 {
			lines = []string{""}
		}
		out = append(out, strings.TrimRight(prefix+lines[0], " "))
		out = append(out, indent(lines[1:], len(prefix))...)
	}
	return out
}

// nested is a value as the lines of a list item: a line, bullets for an
// object's members, bullets or numbered items for a list, and text of
// several lines as it is.
func (r *renderer) nested(n node) []string {
	if s, ok := r.line(n); ok {
		return []string{s}
	}
	switch {
	case n.empty():
		return nil
	case n.multiline():
		return strings.Split(closeFences(strings.Trim(n.text, "\n")), "\n")
	case n.kind == kObject:
		var out []string
		for _, m := range n.members {
			if m.val.empty() {
				continue
			}
			if s, ok := r.line(m.val); ok {
				out = append(out, "- **"+m.key+":** "+s)
				continue
			}
			out = append(out, "- **"+m.key+":**")
			if m.val.multiline() {
				// Text of several lines is a block of its own in the
				// item, so a list or a fence in it stays one.
				out = append(out, "")
			}
			out = append(out, indent(r.nested(m.val), 2)...)
		}
		return out
	case n.kind == kArray:
		all := true
		for _, it := range n.items {
			if _, ok := r.one(it); !ok {
				all = false
			}
		}
		if !all {
			return r.numbered(n.items)
		}
		out := make([]string, len(n.items))
		for i, it := range n.items {
			s, _ := r.one(it)
			out[i] = "- " + s
		}
		return out
	}
	return nil
}

// summary is the body members a resource table shows after id and type: the
// title or the name, the status, the priority. A schema's own summary hint
// would replace it.
var summary = [][]string{{"title", "name"}, {"status"}, {"priority"}}

func (r *renderer) resourceTable(items []node, header string, labels []string) string {
	var cols []string
	if header != "" {
		cols = []string{header}
	}
	if r.o.History {
		cols = append(cols, "rev", "committed")
	}
	cols = append(cols, "id", "type")
	for _, keys := range summary {
		cols = append(cols, keys[0])
	}
	rows := make([]map[string]string, len(items))
	for i, it := range items {
		row := map[string]string{}
		if header != "" && i < len(labels) {
			row[header] = labels[i]
		}
		id, _ := it.get("id")
		bare := node{kind: kObject}
		for _, m := range id.members {
			if m.key != "rev" {
				bare.members = append(bare.members, m)
			}
		}
		if s, ok := r.ref(bare); ok {
			row["id"] = s
		}
		if retired, ok := it.get("retired"); ok && retired.text == "true" && row["id"] != "" {
			row["id"] += " (retired)"
		}
		row["type"] = it.str("type")
		if r.o.History {
			if rev := id.str("rev"); rev != "" {
				row["rev"] = code(rev)
			}
			if p, ok := it.get("provenance"); ok {
				row["committed"] = p.str("committedAt")
			}
		}
		if body, ok := it.get("body"); ok {
			for _, keys := range summary {
				for _, k := range keys {
					if v, ok := body.get(k); ok {
						if s, ok := r.line(v); ok {
							row[keys[0]] = s
							break
						}
					}
				}
			}
		}
		rows[i] = row
	}
	var used []string
	for _, c := range cols {
		for _, row := range rows {
			if row[c] != "" {
				used = append(used, c)
				break
			}
		}
	}
	// A summary table stays a table when it is wide, without the padding,
	// so each row is one line.
	return table(used, rows, tableWidth(used, rows) <= maxTableWidth)
}

// maxTableWidth is the widest a padded table may be, in code points. A list
// of objects wider than this prints as numbered items, and a summary table
// wider than this is not padded.
const maxTableWidth = 120

// cell is s as a table cell.
func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

// columnWidths is the width of each column, counted in code points.
func columnWidths(cols []string, rows []map[string]string) []int {
	width := make([]int, len(cols))
	for c, k := range cols {
		width[c] = max(3, utf8.RuneCountInString(cell(k)))
		for _, row := range rows {
			width[c] = max(width[c], utf8.RuneCountInString(cell(row[k])))
		}
	}
	return width
}

// tableWidth is how wide the padded table is.
func tableWidth(cols []string, rows []map[string]string) int {
	total := 1
	for _, w := range columnWidths(cols, rows) {
		total += w + 3
	}
	return total
}

// table is a pipe table, or bullets when there is one column. With pad its
// columns are padded to one width, so it also reads as plain text.
func table(cols []string, rows []map[string]string, pad bool) string {
	if len(cols) == 0 {
		return ""
	}
	if len(cols) == 1 {
		// One column is a list, not a table.
		lines := make([]string, len(rows))
		for i, row := range rows {
			lines[i] = row[cols[0]]
		}
		return Bullets(lines)
	}
	width := columnWidths(cols, rows)
	if !pad {
		for c := range width {
			width[c] = 0
		}
	}
	var b strings.Builder
	write := func(get func(c int) string) {
		for c := range cols {
			s := get(c)
			b.WriteString("| " + s + strings.Repeat(" ", max(0, width[c]-utf8.RuneCountInString(s))) + " ")
		}
		b.WriteString("|\n")
	}
	write(func(c int) string { return cell(cols[c]) })
	write(func(c int) string { return strings.Repeat("-", max(3, width[c])) })
	for _, row := range rows {
		write(func(c int) string { return cell(row[cols[c]]) })
	}
	return strings.TrimRight(b.String(), "\n")
}

// heading is a heading of the given level. Markdown has six; below that a
// heading is a bold line.
func heading(level int, text string) string {
	if level > 6 {
		return "**" + text + "**"
	}
	return strings.Repeat("#", level) + " " + text
}

func indent(lines []string, n int) []string {
	pad := strings.Repeat(" ", n)
	out := make([]string, len(lines))
	for i, l := range lines {
		if l != "" {
			out[i] = pad + l
		}
	}
	return out
}

var (
	atxHeading = regexp.MustCompile(`^( {0,3})(#{1,6})([ \t].*)?$`)
	fenceLine  = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

// demote is text of several lines, taken as markdown, made to sit under a
// heading of the given level: each of its headings moves down by that many
// levels, and a code fence it leaves open is closed.
func demote(text string, level int) string {
	return walkFences(strings.Trim(text, "\n"), func(line string) string {
		m := atxHeading.FindStringSubmatch(line)
		if m == nil {
			return line
		}
		return m[1] + strings.Repeat("#", min(6, len(m[2])+level)) + m[3]
	})
}

// closeFences is text with a code fence it leaves open closed.
func closeFences(text string) string {
	return walkFences(text, func(line string) string { return line })
}

// walkFences applies outside to each line of text that is not in a fenced
// code block, and closes a fence left open at the end.
func walkFences(text string, outside func(string) string) string {
	lines := strings.Split(text, "\n")
	open := ""
	for i, line := range lines {
		m := fenceLine.FindStringSubmatch(line)
		switch {
		case open == "" && m != nil:
			open = m[1]
		case open == "":
			lines[i] = outside(line)
		case m != nil && m[1][0] == open[0] && len(m[1]) >= len(open) && strings.TrimSpace(m[2]) == "":
			open = ""
		}
	}
	if open != "" {
		lines = append(lines, open)
	}
	return strings.Join(lines, "\n")
}
