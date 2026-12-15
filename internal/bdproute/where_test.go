package bdproute

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseWhere(t *testing.T) {
	for text, want := range map[string]string{
		// A bare name is a member of the body; the value keeps its JSON type.
		`priority<=1`:      `{"field":["body","priority"],"kind":"compare","op":"le","value":1}`,
		` priority  >=  2`: `{"field":["body","priority"],"kind":"compare","op":"ge","value":2}`,
		`assignee=ana`:     `{"field":["body","assignee"],"kind":"compare","op":"eq","value":"ana"}`,
		`status!=closed`:   `{"field":["body","status"],"kind":"compare","op":"ne","value":"closed"}`,
		`pinned=true`:      `{"field":["body","pinned"],"kind":"compare","op":"eq","value":true}`,
		`estimate<2.50`:    `{"field":["body","estimate"],"kind":"compare","op":"lt","value":2.50}`,
		`title="42"`:       `{"field":["body","title"],"kind":"compare","op":"eq","value":"42"}`,
		`title=a = b < c`:  `{"field":["body","title"],"kind":"compare","op":"eq","value":"a = b \u003c c"}`,
		`dueAt>2026-01-01`: `{"field":["body","dueAt"],"kind":"compare","op":"gt","value":"2026-01-01"}`,
		// A leading "/" starts at the resource's root; ~1 is a "/" in a name.
		`/type=issue/bug`:        `{"field":["type"],"kind":"compare","op":"eq","value":"issue/bug"}`,
		`/metadata/team=a`:       `{"field":["metadata","team"],"kind":"compare","op":"eq","value":"a"}`,
		`/metadata/a~1b=1`:       `{"field":["metadata","a/b"],"kind":"compare","op":"eq","value":1}`,
		`owner/name=x`:           `{"field":["body","owner","name"],"kind":"compare","op":"eq","value":"x"}`,
		`status in open,blocked`: `{"field":["body","status"],"kind":"compare","op":"in","value":["open","blocked"]}`,
		`priority in [0, 1]`:     `{"field":["body","priority"],"kind":"compare","op":"in","value":[0,1]}`,
		`title in ["a, b","c"]`:  `{"field":["body","title"],"kind":"compare","op":"in","value":["a, b","c"]}`,
		// The word operators.
		`title matches the importer`: `{"field":["body","title"],"kind":"matches","pattern":"the importer","using":"substring"}`,
		`tags contains urgent`:       `{"field":["body","tags"],"kind":"contains","value":"urgent"}`,
		`tags excludes 3`:            `{"field":["body","tags"],"kind":"excludes","value":3}`,
		`has dueAt`:                  `{"field":["body","dueAt"],"kind":"has"}`,
		`missing /metadata/team`:     `{"field":["metadata","team"],"kind":"missing"}`,
	} {
		c, err := ParseWhere(text)
		if err != nil {
			t.Errorf("ParseWhere(%q): %v", text, err)
			continue
		}
		if got, _ := json.Marshal(c); string(got) != want {
			t.Errorf("ParseWhere(%q):\n got %s\nwant %s", text, got, want)
		}
	}

	for text, want := range map[string]string{
		``:                    "FIELD OP VALUE",
		`priority`:            "FIELD OP VALUE",
		`priority ~ 1`:        "FIELD OP VALUE",
		`=1`:                  "FIELD OP VALUE",
		`priority<=`:          "<= needs a value",
		`status in `:          "in needs a value",
		`status in ,`:         "at least one value",
		`status in [1`:        "not a JSON array",
		`has `:                "FIELD OP VALUE",
		`/=1`:                 "needs a field",
		`a//b=1`:              "empty segment",
		`title matches 42`:    "matches takes text",
		`missing a b`:         "",
		`priority == 1`:       "",
		`priority <> 1`:       "",
		`priority => 1`:       "",
		`title matches`:       "matches needs a value",
		`title contains`:      "contains needs a value",
		`title like importer`: "FIELD OP VALUE",
	} {
		c, err := ParseWhere(text)
		if want == "" {
			// These parse, as something the user probably did not mean.
			// They are listed so that a change to how they read is seen.
			if err != nil {
				t.Errorf("ParseWhere(%q): %v", text, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "--where") {
			t.Errorf("ParseWhere(%q) = %v, %v; want an error naming %q", text, c, err, want)
		}
	}
}

// Every shorthand flag lowers to one condition, the one its spelling says,
// and its rule needs the condition it becomes.
func TestListShorthand(t *testing.T) {
	if len(listTests) != 24 {
		t.Errorf("%d shorthand flags, want 24", len(listTests))
	}
	sample := map[string]string{"text": "x", "priority": "1", "time": "2026-12-01", "molType": "swarm", "": "true"}
	for flag, test := range listTests {
		c, err := test.lower(flag, sample[test.as], lowerNow)
		if err != nil {
			t.Errorf("--%s: %v", flag, err)
			continue
		}
		// The spelling, with the flag's value in place, parses to the
		// same condition.
		value, _ := json.Marshal(c["value"])
		if c["kind"] == "matches" {
			value = []byte(sample["text"])
		}
		spelled := strings.Replace(Spelling(flag), "VALUE", string(value), 1)
		again, err := ParseWhere(spelled)
		if err != nil {
			t.Errorf("--%s is spelled %q: %v", flag, spelled, err)
			continue
		}
		got, _ := json.Marshal(c)
		want, _ := json.Marshal(again)
		if string(got) != string(want) {
			t.Errorf("--%s:\n lowers to %s\n but %q is %s", flag, got, spelled, want)
		}
		r, ok := Rules["list"][flag]
		if !ok || len(r.Needs) != 1 || r.Needs[0] != "list.conditions."+c["kind"].(string) {
			t.Errorf("--%s: rule %+v does not need list.conditions.%s", flag, r, c["kind"])
		}
	}
	for flag, want := range map[string]string{
		"priority-max":  "priority<=VALUE",
		"no-assignee":   "missing assignee",
		"pinned":        "pinned=true",
		"deferred":      "has deferUntil",
		"desc-contains": "description matches VALUE",
		"created-after": "/createdAt>VALUE",
		"status":        "",
		"where":         "",
	} {
		if got := Spelling(flag); got != want {
			t.Errorf("Spelling(%q) = %q, want %q", flag, got, want)
		}
	}
}

// One id is an equality on the text of the resource's id; several are a
// set. Neither tests the id member itself, which is an object.
func TestListByID(t *testing.T) {
	pr := NewProfile("s", caps(t, `{"enumerate":{"conditions":["compare","missing","is-type"]}}`), false, nil)
	for want, ids := range map[string][]string{
		`{"field":["id","id"],"kind":"compare","op":"eq","value":"a"}`:       {"a"},
		`{"field":["id","id"],"kind":"compare","op":"in","value":["a","b"]}`: {"a,b"},
	} {
		req, err := Lower(Input{Command: "list", Flags: map[string][]string{"id": ids}}, pr)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(req.Where)
		if !strings.Contains(string(raw), want) {
			t.Errorf("--id %v lowered to %s, want a condition %s", ids, raw, want)
		}
	}
}
