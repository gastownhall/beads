package httpapi

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestBDPFilterEvaluatesCoresConditions pins the evaluator against Core's
// Filter rules (core.lumen#listCondition): absence matches only `missing`
// and a null is present; eq compares JSON values, numbers by value; the
// ordering operators compare within one JSON type; and `is-a` follows the
// refines chain, never a path prefix.
func TestBDPFilterEvaluatesCoresConditions(t *testing.T) {
	rep, err := bdpGeneric(map[string]any{
		"id":   map[string]any{"id": "bd-1"},
		"type": "issue/task",
		"body": map[string]any{
			"title": "Fix the parser", "priority": 2, "notes": nil,
			"waiters": []any{"a", "b"}, "pinned": true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	supertypes := func(typ string) []string {
		if typ == "issue/task" {
			return []string{"issue/issue"}
		}
		return nil
	}
	for _, tc := range []struct {
		where string
		want  bool
	}{
		{`[]`, true},
		{`[{"kind":"compare","field":["body","priority"],"op":"eq","value":2.0}]`, true},
		{`[{"kind":"compare","field":["body","priority"],"op":"eq","value":"2"}]`, false},
		{`[{"kind":"compare","field":["body","priority"],"op":"in","value":[1,2]}]`, true},
		{`[{"kind":"compare","field":["body","priority"],"op":"lt","value":3}]`, true},
		{`[{"kind":"compare","field":["body","priority"],"op":"lt","value":"3"}]`, false},
		{`[{"kind":"compare","field":["body","title"],"op":"ge","value":"Fix"}]`, true},
		{`[{"kind":"compare","field":["body","assignee"],"op":"ne","value":"x"}]`, false},
		{`[{"kind":"missing","field":["body","assignee"]}]`, true},
		{`[{"kind":"missing","field":["body","notes"]}]`, false},
		{`[{"kind":"has","field":["body","notes"]}]`, true},
		{`[{"kind":"matches","field":["body","title"],"pattern":"parser","using":"substring"}]`, true},
		{`[{"kind":"matches","field":["body","title"],"pattern":"^Fix .*r$","using":"regex"}]`, true},
		{`[{"kind":"matches","field":["body","title"],"pattern":"fix*","using":"glob"}]`, false},
		{`[{"kind":"matches","field":["body","priority"],"pattern":"2","using":"substring"}]`, false},
		{`[{"kind":"contains","field":["body","waiters"],"value":"a"}]`, true},
		{`[{"kind":"contains-any","field":["body","waiters"],"values":["z","b"]}]`, true},
		{`[{"kind":"excludes","field":["body","waiters"],"value":"a"}]`, false},
		{`[{"kind":"excludes","field":["body","waiters"],"value":"z"}]`, true},
		{`[{"kind":"compare","field":["body","waiters","1"],"op":"eq","value":"b"}]`, true},
		{`[{"kind":"not","condition":{"kind":"has","field":["body","assignee"]}}]`, true},
		{`[{"kind":"is-type","type":{"type":"issue/task"},"match":"exact"}]`, true},
		{`[{"kind":"is-type","type":{"type":"issue/issue"},"match":"exact"}]`, false},
		{`[{"kind":"is-type","type":{"type":"issue/issue"},"match":"is-a"}]`, true},
		{`[{"kind":"is-type","type":{"type":"issue/issue"}}]`, true},
		{`[{"kind":"is-type","type":{"type":"issue"},"match":"is-a"}]`, false},
		{`[{"kind":"is-type","type":{"type":"issue/task","authority":"https://example.com/x"}}]`, false},
		{`[{"kind":"has","field":["id","id"]},{"kind":"compare","field":["body","pinned"],"op":"eq","value":false}]`, false},
	} {
		f, err := bdpParseFilter("where", []byte(tc.where))
		if err != nil {
			t.Errorf("%s: %v", tc.where, err)
			continue
		}
		if got := f.match(rep, supertypes); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.where, got, tc.want)
		}
	}
	// An absent resource: only missing matches.
	f, _ := bdpParseFilter("p", []byte(`[{"kind":"missing","field":["body"]}]`))
	if !f.match(nil, supertypes) {
		t.Error("missing on an absent resource does not match")
	}
	f, _ = bdpParseFilter("p", []byte(`[{"kind":"not","condition":{"kind":"has","field":["body"]}}]`))
	if !f.match(nil, supertypes) {
		t.Error("not-has on an absent resource does not match")
	}
}

// TestBDPFilterRefusesWhatIsNotAFilter: a malformed Filter is
// invalid-parameter, a field outside the envelope's roots included.
func TestBDPFilterRefusesWhatIsNotAFilter(t *testing.T) {
	for _, where := range []string{
		`{}`, `[1]`, `[{"field":["body"]}]`, `[{"kind":"frob"}]`,
		`[{"kind":"has","field":[]}]`, `[{"kind":"has","field":["title"]}]`,
		`[{"kind":"has","field":["body"],"extra":1}]`,
		`[{"kind":"compare","field":["body","x"],"op":"like","value":1}]`,
		`[{"kind":"compare","field":["body","x"],"op":"in","value":1}]`,
		`[{"kind":"compare","field":["body","x"],"op":"eq"}]`,
		`[{"kind":"matches","field":["body","x"],"pattern":"(","using":"regex"}]`,
		`[{"kind":"matches","field":["body","x"],"pattern":"a","using":"soundex"}]`,
		`[{"kind":"is-type","type":"issue/task"}]`,
		`[{"kind":"is-type","type":{"type":"issue/task"},"match":"kind-of"}]`,
		`[{"kind":"not","condition":{"kind":"frob"}}]`,
		`[] []`,
	} {
		_, err := bdpParseFilter("where", []byte(where))
		var fe *bdpFaultError
		if !errors.As(err, &fe) || fe.code != "invalid-parameter" {
			t.Errorf("%s: err = %v, want invalid-parameter", where, err)
		}
	}
}

// TestBDPJSONPatchFollowsRFC6902: the patch operations, applied in order to
// a copy, with test, move and copy.
func TestBDPJSONPatchFollowsRFC6902(t *testing.T) {
	doc, _ := bdpGeneric(map[string]any{"body": map[string]any{"a": 1, "list": []any{"x", "y"}}})
	ops, err := bdpParsePatch([]byte(`[
		{"op":"add","path":"/body/list/1","value":"m"},
		{"op":"add","path":"/body/list/-","value":"z"},
		{"op":"copy","from":"/body/a","path":"/body/b"},
		{"op":"move","from":"/body/list/0","path":"/body/first"},
		{"op":"replace","path":"/body/a","value":null},
		{"op":"test","path":"/body/a","value":null},
		{"op":"add","path":"/body/k~1v","value":true}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := bdpApplyPatch(doc, ops)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	want := `{"body":{"a":null,"b":1,"first":"x","k/v":true,"list":["m","y","z"]}}`
	if string(got) != want {
		t.Errorf("patched = %s, want %s", got, want)
	}
	if again, _ := json.Marshal(doc); string(again) != `{"body":{"a":1,"list":["x","y"]}}` {
		t.Errorf("the patch changed its input: %s", again)
	}
	for _, bad := range []string{
		`[{"op":"remove","path":"/body/nope"}]`,
		`[{"op":"add","path":"/nope/x","value":1}]`,
		`[{"op":"move","from":"/body","path":"/body/inner"}]`,
		`[{"op":"add","path":"/body/list/9","value":1}]`,
	} {
		ops, err := bdpParsePatch([]byte(bad))
		if err == nil {
			_, err = bdpApplyPatch(doc, ops)
		}
		if err == nil {
			t.Errorf("%s applied", bad)
		}
	}
	ops, _ = bdpParsePatch([]byte(`[{"op":"test","path":"/body/a","value":"1"}]`))
	if _, err := bdpApplyPatch(doc, ops); err == nil {
		t.Error("a failing test applied")
	} else if tf := (*bdpTestFailed)(nil); !errors.As(err, &tf) {
		t.Errorf("a failing test is %T, want *bdpTestFailed", err)
	}
	for _, bad := range []string{`{}`, `[{"op":"frob","path":"/a"}]`, `[{"op":"add","path":"/a"}]`, `[{"op":"move","path":"/a"}]`, `[{"op":"remove"}]`} {
		if _, err := bdpParsePatch([]byte(bad)); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

// TestBDPISODuration round-trips a Gate's timeout through ISO 8601.
func TestBDPISODuration(t *testing.T) {
	for _, s := range []string{"PT1H30M", "PT45S", "P1DT2H", "PT0.5S"} {
		d, err := bdpParseISODuration(s)
		if err != nil {
			t.Errorf("%s: %v", s, err)
			continue
		}
		back, _ := bdpParseISODuration(bdpISODuration(d))
		if back != d {
			t.Errorf("%s -> %v -> %s", s, d, bdpISODuration(d))
		}
	}
	for _, s := range []string{"", "P", "1H", "P1Y", "PT1D", "PTxS"} {
		if _, err := bdpParseISODuration(s); err == nil {
			t.Errorf("%q parsed", s)
		}
	}
}
