package wire

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Refs (gastownhall/beads#8714, #8715). On the wire a BDP ref<T> is a
// ResourceId object, `{"id": …, "rev"?: …}` (core.lumen#ResourceId; the T is
// checker-only and erases). On the command line it is one string, `ID` or
// `ID@REV`: the id, optionally pinned to a revision. ParseRef is the one
// place that string is split, so every caller that knows an argument is a
// ref (bd show's path ids, and the commands built from a service's
// reflection) reads `@` the same way, and the CLI itself never parses it.

// RefRevisionSeparator separates a ref's id from its pinned revision.
const RefRevisionSeparator = "@"

// Ref is a parsed ref<T>: an id and, when pinned, a revision. It marshals as
// the ResourceId object a ref<T> is on the wire.
type Ref struct {
	Scope string `json:"scope,omitempty"`
	ID    string `json:"id"`
	Rev   string `json:"rev,omitempty"`
}

// Pinned reports whether r names one revision rather than the current one.
func (r Ref) Pinned() bool { return r.Rev != "" }

// String is r as it is written on the command line.
func (r Ref) String() string {
	if r.Pinned() {
		return r.ID + RefRevisionSeparator + r.Rev
	}
	return r.ID
}

// unpinnedRevisions are the suffixes that name the current revision rather
// than a pinned one (gastownhall/beads#7659, #8714): `ID@current` and
// `ID@unpinned` read the same as `ID`.
var unpinnedRevisions = map[string]bool{"current": true, "unpinned": true}

// ParseRef reads `ID` or `ID@REV`. More than one `@`, an empty id and an
// empty revision are selector errors, never repaired. `@current` and
// `@unpinned` are the current revision, an unpinned ref. An id that is a
// path id (it holds a `/`) is checked as one (ParsePathID).
func ParseRef(s string) (Ref, error) {
	id, rev, pinned := strings.Cut(s, RefRevisionSeparator)
	switch {
	case strings.Contains(rev, RefRevisionSeparator):
		return Ref{}, fmt.Errorf("ref %q has more than one %q; a ref is ID or ID@REV", s, RefRevisionSeparator)
	case id == "":
		return Ref{}, fmt.Errorf("ref %q has no id before %q", s, RefRevisionSeparator)
	case pinned && rev == "":
		return Ref{}, fmt.Errorf("ref %q has an empty revision after %q", s, RefRevisionSeparator)
	}
	if IsPathID(id) {
		if _, err := ParsePathID(id); err != nil {
			return Ref{}, err
		}
	}
	if unpinnedRevisions[rev] {
		rev = ""
	}
	return Ref{ID: id, Rev: rev}, nil
}

// IsRefType reports whether a reflected parameter type is a ref<T>: the
// BeadSchema `Ref { to? }` arm (gastownhall/bdp#653), `{"kind":"ref"}` on
// the wire.
func IsRefType(t json.RawMessage) bool {
	var k struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal(t, &k) == nil && k.Kind == "ref"
}
