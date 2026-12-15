package bdpmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each testdata/<name>.json is one input and testdata/<name>.md its exact
// rendering. testdata/<name>.opts.json, when present, holds the Options.
// The pairs are plain files so another client can run the same cases.
//
// To write the .md files again after a change to the rules, and then review
// the diff: BD_UPDATE_GOLDEN=1 go test ./internal/bdpmd
func TestRenderFixtures(t *testing.T) {
	inputs, err := filepath.Glob("testdata/*.json")
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, in := range inputs {
		if strings.HasSuffix(in, ".opts.json") {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(in), ".json")
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(in)
			if err != nil {
				t.Fatal(err)
			}
			var o Options
			if opts, err := os.ReadFile("testdata/" + name + ".opts.json"); err == nil {
				if err := json.Unmarshal(opts, &o); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Render(raw, o)
			if err != nil {
				t.Fatal(err)
			}
			golden := "testdata/" + name + ".md"
			if os.Getenv("BD_UPDATE_GOLDEN") != "" {
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Errorf("%s:\n--- got\n%s\n--- want\n%s", name, got, want)
			}
		})
		ran++
	}
	if ran < 8 {
		t.Fatalf("ran %d fixtures, want at least 8: is testdata missing?", ran)
	}
}

// The same value always renders to the same bytes, and nothing in a value
// can leave a code fence open over what follows it.
func TestRenderIsStableAndFencesAreClosed(t *testing.T) {
	const in = `{"id":{"id":"a"},"type":"note","body":{"text":"one\n` + "```" + `\ncode\n# not a heading","after":"x\ny"}}`
	first, err := Render([]byte(in), Options{})
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		again, _ := Render([]byte(in), Options{})
		if string(again) != string(first) {
			t.Fatal("two renderings of one value differ")
		}
	}
	out := string(first)
	if strings.Count(out, "```")%2 != 0 {
		t.Errorf("a fence is left open:\n%s", out)
	}
	if !strings.Contains(out, "\n# not a heading\n") {
		t.Errorf("a line in a code block was changed:\n%s", out)
	}
	if !strings.Contains(out, "\n## after\n") {
		t.Errorf("the member after the open fence lost its heading:\n%s", out)
	}
}

func TestRenderRefusesWhatIsNotJSON(t *testing.T) {
	for _, in := range []string{``, `{`, `{"a":1} {"b":2}`, `nope`} {
		if _, err := Render([]byte(in), Options{}); err == nil {
			t.Errorf("%q: want an error", in)
		}
	}
}

// A caller's own sections sit after the resource's and before what is shown
// of its envelope. The revision is on the line with the id, and the members
// that say how the resource is kept (storageClass here) are left out.
func TestRenderWithSections(t *testing.T) {
	const in = `{"id":{"id":"a","rev":"r1"},"type":"note","body":{"title":"T","text":"one\ntwo"},"storageClass":"durable","metadata":{"owner":"ana"}}`
	table, err := ResourceTable([]json.RawMessage{
		json.RawMessage(`{"id":{"id":"b"},"type":"note","body":{"title":"B"}}`),
		json.RawMessage(`{"id":{"id":"c"}}`),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := RenderWith([]byte(in), Options{}, Section{"BLOCKS", table}, Section{"EMPTY", ""})
	if err != nil {
		t.Fatal(err)
	}
	const want = "# T\n\n`a` · note · rev `r1`\n\n## text\n\none\ntwo\n\n## BLOCKS\n\n" +
		"| id  | type | title |\n| --- | ---- | ----- |\n| `b` | note | B     |\n| `c` |      |       |\n\n" +
		"---\n\n- **metadata:**\n  - **owner:** ana\n"
	if string(out) != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
}

// A table of resources can lead each row with a label of the caller's.
func TestLabeledResourceTable(t *testing.T) {
	got, err := LabeledResourceTable("relation", []string{"blocks", "parent"}, []json.RawMessage{
		json.RawMessage(`{"id":{"id":"b"},"type":"note","body":{"title":"B"}}`),
		json.RawMessage(`{"id":{"id":"c"}}`),
	}, Options{})
	const want = "| relation | id  | type | title |\n| -------- | --- | ---- | ----- |\n| blocks   | `b` | note | B     |\n| parent   | `c` |      |       |"
	if err != nil || got != want {
		t.Errorf("err = %v, got:\n%s\nwant:\n%s", err, got, want)
	}
}
