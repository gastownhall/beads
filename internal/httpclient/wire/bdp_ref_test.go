package wire

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestParseRef(t *testing.T) {
	good := []struct {
		in   string
		want string
	}{
		{"bd-42", `{"id":"bd-42"}`},
		{"bd-42@r7", `{"id":"bd-42","rev":"r7"}`},
		{"issues/team-a/bd-42", `{"id":"issues/team-a/bd-42"}`},
		{"issues/team-a/bd-42@01HX/9", `{"id":"issues/team-a/bd-42","rev":"01HX/9"}`},
	}
	for _, tc := range good {
		r, err := ParseRef(tc.in)
		if err != nil {
			t.Errorf("ParseRef(%q): %v", tc.in, err)
			continue
		}
		b, _ := json.Marshal(r)
		if string(b) != tc.want || r.String() != tc.in {
			t.Errorf("ParseRef(%q) = %s (%q), want %s", tc.in, b, r.String(), tc.want)
		}
	}
	for _, in := range []string{"bd-42@current", "issues/a@unpinned"} {
		r, err := ParseRef(in)
		if err != nil || r.Pinned() {
			t.Errorf("ParseRef(%q) = %+v, %v; want the current revision, unpinned", in, r, err)
		}
	}
	for _, in := range []string{"", "@r1", "a@", "a/b@", "a@r1@r2", "/a@r1", "a//b@r1", "a/-/b"} {
		if r, err := ParseRef(in); err == nil {
			t.Errorf("ParseRef(%q) = %+v, want an error", in, r)
		}
	}
}

func TestIsRefType(t *testing.T) {
	for in, want := range map[string]bool{
		`{"kind":"ref"}`: true,
		`{"kind":"ref","to":{"type":"beads/Issue"}}`: true,
		`{"kind":"json-schema","text":"{}"}`:         false,
		`{"kind":"array","element":{"kind":"ref"}}`:  false,
		`not json`: false,
	} {
		if got := IsRefType(json.RawMessage(in)); got != want {
			t.Errorf("IsRefType(%s) = %v, want %v", in, got, want)
		}
	}
}

// A pinned get sends ?revision=REV and accepts only the pinned revision back:
// a service that answers the current revision instead (as an unversioned one
// that ignores the pin does) is an error, not a representation.
func TestBDPGetRefPinsTheRevision(t *testing.T) {
	answer := `{"id":{"id":"issues/a","rev":"r7"},"type":"beads/Issue","body":{}}`
	var gotQuery string
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	})
	res, err := c.GetRef(context.Background(), Ref{ID: "issues/a", Rev: "r7"})
	if err != nil {
		t.Fatal(err)
	}
	if gotQuery != "revision=r7" || string(res.Representation) != answer {
		t.Errorf("query %q, representation %s", gotQuery, res.Representation)
	}

	if _, err := c.GetRef(context.Background(), Ref{ID: "issues/a"}); err != nil || gotQuery != "" {
		t.Errorf("unpinned get: err %v, query %q; want no revision sent", err, gotQuery)
	}

	for _, other := range []string{
		`{"id":{"id":"issues/a","rev":"r8"},"type":"beads/Issue","body":{}}`,
		`{"id":{"id":"issues/a"},"type":"beads/Issue","body":{}}`,
	} {
		answer = other
		if _, err := c.GetRef(context.Background(), Ref{ID: "issues/a", Rev: "r7"}); !errors.Is(err, ErrGetNotPinned) {
			t.Errorf("answer %s: err %v, want ErrGetNotPinned", other, err)
		}
	}
}

// If-Match carries the revision as a strong entity-tag, quoted once.
func TestEntityTag(t *testing.T) {
	for in, want := range map[string]string{
		"r3":      `"r3"`,
		`"r3"`:    `"r3"`,
		`W/"r3"`:  `W/"r3"`,
		"*":       "*",
		"a-b-c-d": `"a-b-c-d"`,
	} {
		if got := entityTag(in); got != want {
			t.Errorf("entityTag(%s) = %s, want %s", in, got, want)
		}
	}
}
