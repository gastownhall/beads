package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// esc is a terminal escape a BDP service can put in any string it sends: on
// the wire it is the JSON escape \u001b, and once decoded it acts on the
// terminal (here, an OSC 8 hyperlink and a color change).
const esc = `\u001b]8;;https://evil.test\u0007click\u001b[31m`

// TestBDPTextOutputKeepsTheServiceOffTheTerminal: whatever a BDP service
// puts in its strings reaches the terminal in text output and on stderr only
// with nothing left that acts on it (#8731 review): a problem's members, an
// outcome's reason and kind, a value, a key, an id, a cursor, an event, and
// the help built from its reflection.
func TestBDPTextOutputKeepsTheServiceOffTheTerminal(t *testing.T) {
	clean := func(t *testing.T, what, got string) {
		t.Helper()
		if strings.ContainsAny(got, "\x1b\x07") {
			t.Errorf("%s kept a terminal escape: %q", what, got)
		}
	}
	problem := json.RawMessage(`{"code":"x` + esc + `","title":"t` + esc + `","detail":"d` + esc + `"}`)
	clean(t, "problemSummary", problemSummary(problem))
	if got := problemSummary(problem); !strings.Contains(got, "click") {
		t.Errorf("problemSummary dropped the text around the escape: %q", got)
	}
	clean(t, "describeCallProblem", describeCallProblem(&wire.CallResult{Outcome: json.RawMessage(`{"kind":"canceled","reason":"r` + esc + `"}`)}))

	rep := json.RawMessage(`{"id":{"id":"a/b` + esc + `","rev":"r1"},"type":"note","body":{"title":"x` + esc + `","k` + esc + `":1}}`)
	var buf bytes.Buffer
	if err := bdpPrint(&buf, "text", rep, false); err != nil {
		t.Fatal(err)
	}
	clean(t, "property view", buf.String())
	buf.Reset()
	page := json.RawMessage(`{"items":[{"id":{"id":"a/b` + esc + `"},"body":{"title":"x` + esc + `"}}],"cursor":"c` + esc + `"}`)
	if err := bdpPrint(&buf, "text", page, true); err != nil {
		t.Fatal(err)
	}
	clean(t, "page table", buf.String())
	buf.Reset()
	for _, data := range []string{
		`{"ordinal":1,"kind":"created` + esc + `","subject":{"id":"a/b"}}`,
		"not json \x1b[31m",
	} {
		for _, mode := range []string{"text", "raw"} {
			buf.Reset()
			if err := printPullEvent(&buf, mode, []byte(data)); err != nil {
				t.Fatal(err)
			}
			if mode == "text" || !json.Valid([]byte(data)) {
				clean(t, "pull "+mode, buf.String())
			}
		}
	}

	// The reflected tree: a member whose name acts on the terminal is not
	// mounted, and a parameter's type text and the leaf's help are cleaned.
	b := binding{Name: "pkg", Authority: "https://example.test/pkg", CallPrefix: "p/"}
	var members []reflectedMember
	for _, body := range []string{
		`"memberName":"evil\u001b[31m"`,
		`"memberName":"ok","safe` + esc + `":true,"signature":{"parameters":[{"name":"p","type":{"kind":"literal","value":"v` + esc + `"}},{"name":"q` + esc + `","type":{}}]}`,
	} {
		var m reflectedMember
		if err := json.Unmarshal([]byte(`{"packageAuthority":{"scope":"uri","id":"`+b.Authority+`"},`+body+`}`), &m); err != nil {
			t.Fatal(err)
		}
		members = append(members, m)
	}
	root := buildBindingTree(b, members, func(string, []wire.CallArgument) error { return nil })
	out, err := runAsbuilt(t, root, "--help")
	if err != nil || strings.Contains(out, "evil") {
		t.Errorf("pkg --help (%v) lists a member whose name acts on the terminal:\n%q", err, out)
	}
	root = buildBindingTree(b, members, func(string, []wire.CallArgument) error { return nil })
	out, err = runAsbuilt(t, root, "ok", "--help")
	if err != nil || !strings.Contains(out, "--p string") {
		t.Errorf("ok --help (%v):\n%q", err, out)
	}
	clean(t, "ok --help", out)
}
