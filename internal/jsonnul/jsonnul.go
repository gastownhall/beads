// Contributed by gascity from bd-enterprise (internal/jsonnul/jsonnul.go@b5794e35)
// to OSS beads under the MIT license.

// Package jsonnul finds U+0000 in a JSON document and names the member that
// carries it (bts-xpw.3.9.18, bts-xpw.3.9.24).
//
// PostgreSQL's text and jsonb types cannot hold U+0000: a write carrying one
// fails in the driver in the middle of the transaction (SQLSTATE 22021 for
// text, 22P05 for a jsonb `\u0000`). The served surface therefore refuses it
// at the edge, by the member's path, on every backend (internal/httpapi's
// nul_refusal.go). The walk lives here rather than in the handler package so
// that every front door holding the same rows — the import row refusal in
// issueops, which `bd import` over HTTPS runs over the whole file before it
// sends chunk 1 — applies the very same rule and names the very same path,
// without a second copy that could drift.
//
// The walk is generic on purpose: a list of long members would be one more
// list to forget a member in, and the generic walk covers a member added to an
// operation tomorrow.
package jsonnul

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Escape is the only spelling of U+0000 a JSON document can carry: RFC 8259
// forbids a raw control character inside a string, and encoding/json refuses
// one at decode, so a document that never spells this escape carries no NUL
// and the walk can be skipped. (`\\u0000` — an escaped backslash followed by
// text — also matches, and the walk is what tells the two apart.)
var Escape = []byte(`\u0000`)

// simpleMemberName is the spelling a path segment is extended with. A key
// outside it (a metadata key with a dot, a space or a bracket in it) would make
// the path ambiguous, so the path stops at the nearest member it CAN spell — and
// stays there for everything below that key: a segment appended after it would
// spell a member that does not exist (`metadata[0].c` for a NUL under
// `metadata["a.b"][0].c`, when `metadata` is an object).
var simpleMemberName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// SimpleMemberName reports whether name can be appended to a path as a
// `.name` segment without making the path ambiguous.
func SimpleMemberName(name string) bool { return simpleMemberName.MatchString(name) }

// errNULFound stops the walk at the first NUL in document order.
var errNULFound = errors.New("nul found")

// InMembers reports the path of the first member, in document order, whose
// value (or key) carries U+0000, across every top-level member of a decoded
// object. Top-level members are visited in sorted order — the decoded object is
// a map, and an object carrying two offenders must name the same one every
// time.
//
// documents names the STRING members that are parsed as a JSON document and
// stored as one (nil: none — every string is text); see walker.documents.
//
// It reports "" when the object carries no NUL.
func InMembers(members map[string]json.RawMessage, documents func(path string) bool) string {
	names := make([]string, 0, len(members))
	for name, raw := range members {
		// A top-level NAME carrying a NUL is not walked: no operation has
		// such a member, so the operation's own unknown-member check refuses
		// it by name.
		if bytes.Contains(raw, Escape) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if path, found := InValue(members[name], name, SimpleMemberName(name), documents); found {
			return path
		}
	}
	return ""
}

// InValue walks one JSON value at path and reports the path of the first NUL
// in it. exact says whether path spells the value itself (see walker.value). A
// value that does not decode reports nothing: the operation's own decode
// refuses it by name, and this walk must not pre-empt that with a worse
// message.
func InValue(raw []byte, path string, exact bool, documents func(path string) bool) (string, bool) {
	if !bytes.Contains(raw, Escape) {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	w := walker{dec: dec, documents: documents}
	if err := w.value(path, exact); errors.Is(err, errNULFound) {
		return w.found, true
	}
	return "", false
}

type walker struct {
	dec *json.Decoder
	// documents reports whether the string at an exactly spelled path is a
	// JSON document the operation parses into a jsonb column: import's
	// dependency `metadata`, which the interchange record carries as a string.
	// A `\u0000` escape INSIDE such a document is the same 22P05 a NUL in an
	// object-valued metadata is, so the document is walked too. Every other
	// string is TEXT and is never read that way — a description that quotes
	// JSON, a metadata value that happens to hold JSON text, and an edge
	// `metadata` sent to create or batchApply AS a string, which those
	// operations store as a JSON string scalar (the client sends the document
	// itself there). nil reads no string as a document.
	documents func(path string) bool
	found     string
}

func (w *walker) hit(path string) error {
	w.found = path
	return errNULFound
}

// value consumes one JSON value. path is where it sits; exact reports whether
// path spells the value ITSELF, which stops being true below a key the path
// cannot spell (simpleMemberName): from there on path names the nearest member
// that holds the value, and is not extended further.
func (w *walker) value(path string, exact bool) error {
	tok, err := w.dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for w.dec.More() {
				keyTok, err := w.dec.Token()
				if err != nil {
					return err
				}
				name, _ := keyTok.(string)
				if strings.ContainsRune(name, 0) {
					// A key with a NUL in it — a metadata key, in practice —
					// lands in a jsonb column exactly as a value does.
					return w.hit(path)
				}
				child, childExact := path, false
				if exact && SimpleMemberName(name) {
					child, childExact = path+"."+name, true
				}
				if err := w.value(child, childExact); err != nil {
					return err
				}
			}
		case '[':
			for i := 0; w.dec.More(); i++ {
				child := path
				if exact {
					child = path + "[" + strconv.Itoa(i) + "]"
				}
				if err := w.value(child, exact); err != nil {
					return err
				}
			}
		}
		// The closing delimiter.
		if _, err := w.dec.Token(); err != nil {
			return err
		}
		return nil
	case string:
		if strings.ContainsRune(t, 0) {
			return w.hit(path)
		}
		if exact && w.documents != nil && w.documents(path) &&
			strings.Contains(t, `\u0000`) && json.Valid([]byte(t)) {
			// Inside the document every string is text again: nil.
			if _, found := InValue([]byte(t), path, false, nil); found {
				return w.hit(path)
			}
		}
	}
	return nil
}

// Detail is the refusal's prose. It names the member by its last segment; the
// caller's `param` carries the full path.
func Detail(path string) string {
	member := path
	if i := strings.LastIndexAny(member, ".]"); i >= 0 && i+1 < len(member) {
		member = member[i+1:]
	}
	return "`" + member + "` must not contain the NUL character (U+0000); storage cannot hold it"
}
