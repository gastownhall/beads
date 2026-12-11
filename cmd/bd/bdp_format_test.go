package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// bd import tells the two formats apart by the first record that is not
// blank, and leaves that record in the input.
func TestSniffRecordFormat(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"a BDP header":            {`{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n{}\n", recordFormatBDP},
		"a native issue":          {`{"_type":"issue","id":"bd-1","title":"T"}` + "\n", recordFormatNative},
		"a native issue, no type": {`{"id":"bd-1","title":"T","status":"open"}` + "\n", recordFormatNative},
		"a native memory first":   {`{"_type":"memory","key":"k","value":"v"}` + "\n" + `{"_type":"issue","id":"bd-1"}` + "\n", recordFormatNative},
		"a native schema header":  {`{"_schema":1}` + "\n", recordFormatNative},
		"blank lines first":       {"\n  \n\t\n" + `{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n", recordFormatBDP},
		"blank lines, native":     {"\n\n" + `{"_type":"memory","key":"k","value":"v"}`, recordFormatNative},
		"garbage":                 {"this is not json\n", ""},
		"an object of neither":    {`{"kind":"export-end","count":0}` + "\n", ""},
		"a JSON array":            {`[1,2]` + "\n", ""},
		"empty":                   {"", ""},
		"only blank lines":        {"\n\n", ""},
	} {
		br := bufio.NewReaderSize(strings.NewReader(tc.input), bdpPeekSize)
		if got := sniffRecordFormat(br); got != tc.want {
			t.Errorf("%s: format %q, want %q", name, got, tc.want)
		}
		var rest bytes.Buffer
		_, _ = rest.ReadFrom(br)
		if rest.String() != tc.input {
			t.Errorf("%s: sniffing took input: left %q", name, rest.String())
		}
	}
}

// formatFixtureNative is bd's own export of two issues, one with labels
// and a comment, and a memory. Its fields are the ones that survive both
// conversions: created_by and updated_at are a resource's provenance,
// which a stream does not carry.
const formatFixtureNative = `{"_type":"issue","id":"bd-1","title":"First","description":"D","status":"open","priority":1,"issue_type":"bug","created_at":"2026-12-01T10:00:00Z","labels":["alpha","beta"],"metadata":{"k":"v"},"comments":[{"id":"c-1","issue_id":"bd-1","text":"hello","created_at":"2026-12-02T10:00:00Z"}]}
{"_type":"issue","id":"bd-2","title":"Second","status":"closed","priority":3,"issue_type":"task","closed_at":"2026-12-03T10:00:00Z","close_reason":"done","created_at":"2026-12-01T11:00:00Z"}
{"_type":"memory","key":"note-1","value":"remember this\nand this"}
`

// formatFixtureBDP is a BDP stream of the same kinds: an issue, its label,
// and a memory, in the order a conversion writes them.
const formatFixtureBDP = `{"kind":"export-begin","scope":"http://bd-client-export.invalid/","cursor":"bd-client-export"}
{"id":{"id":"x-1"},"type":"issue/feature","body":{"title":"X","status":"in_progress","priority":0,"assignee":"pat"},"createdAt":"2026-12-04T10:00:00Z"}
{"id":{"id":"labels/x-1/urgent"},"type":"stdlib/Label","body":{"target":{"id":"x-1"},"name":"urgent"}}
{"id":{"id":"m"},"type":"memory/Memory","body":{"title":"one line","body":"one line"}}
{"kind":"export-end","count":3}
`

// jsonLines parses each line as JSON, so two outputs compare by value.
func jsonLines(t *testing.T, text string) []any {
	t.Helper()
	var out []any
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var v any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		out = append(out, v)
	}
	return out
}

// bd's own records survive a trip through a BDP stream and back, labels,
// comments and memories included; and a BDP stream survives a trip
// through bd's own records and back.
func TestFormatRoundTrips(t *testing.T) {
	stream, _, err := nativeToBDP(strings.NewReader(formatFixtureNative), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"cursor":"bd-client-export","kind":"export-begin","scope":"http://bd-client-export.invalid/"}`,
		`"type":"issue/bug"`,
		`{"id":{"id":"labels/bd-1/alpha"},"type":"stdlib/Label","body":{"name":"alpha","target":{"id":"bd-1"}}}`,
		`{"id":{"id":"c-1"},"type":"stdlib/Comment","body":{"body":"hello","target":{"id":"bd-1"}},"createdAt":"2026-12-02T10:00:00Z"}`,
		`{"id":{"id":"note-1"},"type":"memory/Memory","body":{"body":"remember this\nand this","title":"remember this"}}`,
		`{"count":6,"kind":"export-end"}`,
	} {
		if !strings.Contains(string(stream), want) {
			t.Errorf("native to BDP: no %s in\n%s", want, stream)
		}
	}
	back, _, err := bdpToNative(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonLines(t, string(back)), jsonLines(t, formatFixtureNative); !reflect.DeepEqual(got, want) {
		t.Errorf("native to BDP to native:\n got %s\nwant %s", back, formatFixtureNative)
	}

	native, _, err := bdpToNative(strings.NewReader(formatFixtureBDP))
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := nativeToBDP(bytes.NewReader(native), false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonLines(t, string(again)), jsonLines(t, formatFixtureBDP); !reflect.DeepEqual(got, want) {
		t.Errorf("BDP to native to BDP:\n got %s\nwant %s\n(native was %s)", again, formatFixtureBDP, native)
	}

	// A filtered export says it is filtered.
	filtered, _, _ := nativeToBDP(strings.NewReader(formatFixtureNative), true)
	if !strings.HasPrefix(string(filtered), `{"cursor":"bd-client-export","filtered":true,"kind":"export-begin",`) {
		t.Errorf("a filtered stream begins %.120s", filtered)
	}
}

// A record that does not convert stops the conversion, named by its line.
func TestFormatRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"a field with no home": {"\n" + `{"_type":"issue","id":"a","title":"T"}` + "\n" + `{"_type":"issue","id":"b","mol_type":"swarm"}`, "line 3: issue b has mol_type"},
		"dependencies":         {`{"id":"a","dependencies":[{"issue_id":"a","depends_on_id":"b","type":"blocks"}]}`, "line 1: issue a has dependencies"},
		"no id":                {`{"_type":"issue","title":"T"}`, "line 1: an issue with no id"},
		"an unknown record":    {`{"_type":"wisp","id":"a"}`, `line 1: a record of _type "wisp"`},
		"not JSON":             {`{"_type":"issue","id":"a"}` + "\nnope", "line 2: not a JSON object"},
	} {
		_, _, err := nativeToBDP(strings.NewReader(tc.input), false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", name, err, tc.want)
		}
	}
	for name, tc := range map[string]struct{ input, want string }{
		"an unknown member": {`{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n" + `{"id":{"id":"a"},"type":"issue/task","body":{"title":"T","swimlane":"x"}}`, "line 2: issue a has the member swimlane"},
		"a relationship":    {`{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n" + `{"id":{"id":"d"},"type":"issue/Blocks","body":{"source":{"id":"a"},"target":{"id":"b"}}}`, "line 2: d is a relationship"},
		"an unknown type":   {`{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n" + `{"id":{"id":"a"},"type":"other/Thing","body":{}}`, "line 2: a is of type other/Thing"},
		"no header":         {`{"id":{"id":"a"},"type":"issue/task","body":{}}`, "line 1: a BDP stream starts with an export-begin record"},
	} {
		_, _, err := bdpToNative(strings.NewReader(tc.input))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", name, err, tc.want)
		}
	}
	// What bd's own format has no place for is left out, and said.
	kv := `{"kind":"export-begin","scope":"http://h/","cursor":"c"}` + "\n" + `{"id":{"id":"kv/a"},"type":"stdlib/KvEntry","body":{"value":"1"}}` + "\n" + `{"kind":"export-end","count":1}` + "\n"
	out, notes, err := bdpToNative(strings.NewReader(kv))
	if err != nil || len(out) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "1 key-value entries") {
		t.Errorf("a key-value entry: out %q, notes %q, err %v", out, notes, err)
	}
}

// bd's own JSONL imported on a BDP service is converted on the client and
// sent as one stream, in one request; --dry-run is the same request with
// Core's dryRun. A file in neither format, or one that does not convert,
// is refused before anything is sent.
func TestImportNativeOnBDP(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	stream, _, err := nativeToBDP(strings.NewReader(formatFixtureNative), false)
	if err != nil {
		t.Fatal(err)
	}
	oldDry := importDryRun
	t.Cleanup(func() { importDryRun = oldDry })
	run := func(input string, dryRun bool) ([]string, string, string, int) {
		importDryRun = dryRun
		return svc.run(false, func() (bool, error) {
			return true, runImportFromReader(ctxGeneric, strings.NewReader(input), "in.jsonl")
		})
	}
	svc.answers(200, `{"acceptedThrough":6,"credit":10,"results":[],"complete":true,"tallies":{"imported":6,"skipped":0,"conflicts":[]}}`)
	reqs, _, errOut, code := run(formatFixtureNative, false)
	expectOne(t, "import of bd's own JSONL", reqs, code, "POST /-/import "+string(stream), 0)
	if !strings.Contains(errOut, "Imported 6 resources from in.jsonl") {
		t.Errorf("import said %q", errOut)
	}
	reqs, _, _, code = run(formatFixtureNative, true)
	expectOne(t, "a dry run of bd's own JSONL", reqs, code, "POST /-/import?dryRun=true "+string(stream), 0)

	// A BDP stream goes as it is.
	reqs, _, _, code = run(formatFixtureBDP, false)
	expectOne(t, "import of a BDP stream", reqs, code, "POST /-/import "+formatFixtureBDP, 0)

	for name, tc := range map[string]struct{ input, want string }{
		"garbage":                {"not json\n", "neither format"},
		"an unconvertible issue": {`{"_type":"issue","id":"a","title":"T"}` + "\n" + `{"_type":"issue","id":"b","mol_type":"swarm"}` + "\n", "line 2: issue b has mol_type"},
	} {
		reqs, _, errOut, code := run(tc.input, false)
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, tc.want) {
			t.Errorf("import of %s: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
}

// Tests call runExport(nil, nil): a caller with no command has given no
// flags, so export writes the workspace's own format and no BDP-only flag
// is refused. The Dolt-server tier's export tests caught this as a panic.
func TestExportFlagReadersTakeNoCommand(t *testing.T) {
	if format, err := readExportFormat(nil); format != "" || err != nil {
		t.Errorf("readExportFormat(nil) = %q, %v; want the workspace's own format", format, err)
	}
	if err := routedOnlyFlags(nil, "where", "limit"); err != nil {
		t.Errorf("routedOnlyFlags(nil) = %v; want no flag given", err)
	}
}
