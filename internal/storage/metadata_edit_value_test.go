package storage

import (
	"encoding/json"
	"testing"
)

// TestMetadataEditValuePinsV122Inference pins the shipped v1.2.2 `--set-metadata`
// scalar contract (v1.2.2's cmd/bd/update.go toJSONValue): null/bool/number keep
// their JSON type, and a spelling that is not valid JSON on its own stays a
// string even when it scans as a float. An in-window build stored every value as
// a string; that regression is what this table guards against coming back.
func TestMetadataEditValuePinsV122Inference(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"integer", "5", `5`},
		{"negative integer", "-2", `-2`},
		{"trailing zero float", "0.50", `0.50`},
		{"exponent", "1e3", `1e3`},
		{"zero", "0", `0`},
		{"true", "true", `true`},
		{"false", "false", `false`},
		{"null", "null", `null`},
		{"leading zero is not JSON", "05", `"05"`},
		{"unary plus is not JSON", "+5", `"+5"`},
		{"NaN is not JSON", "NaN", `"NaN"`},
		{"version triple", "1.2.3", `"1.2.3"`},
		{"empty", "", `""`},
		{"word", "abc", `"abc"`},
		{"sentence", "hello world", `"hello world"`},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := string(MetadataEditValue(tt.input))
			if got != tt.want {
				t.Errorf("MetadataEditValue(%q) = %s, want %s", tt.input, got, tt.want)
			}
			if !json.Valid([]byte(got)) {
				t.Errorf("MetadataEditValue(%q) = %s, which is not valid JSON", tt.input, got)
			}
		})
	}
}

// TestApplyMetadataEditsTypesScalars proves the inference reaches the merged
// blob every caller writes (embedded CLI, proxied CLI and the update executor's
// []string path all funnel through ApplyMetadataEdits).
func TestApplyMetadataEditsTypesScalars(t *testing.T) {
	t.Parallel()
	merged, err := ApplyMetadataEdits(
		json.RawMessage(`{"existing":"yes"}`),
		[]string{"score=99", "tier=gold", "ratio=0.5", "done=true", "cleared=null"},
		nil,
	)
	if err != nil {
		t.Fatalf("ApplyMetadataEdits: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", merged, err)
	}
	if got["score"] != float64(99) {
		t.Errorf("metadata[score] = %#v, want the JSON number 99", got["score"])
	}
	if got["ratio"] != 0.5 {
		t.Errorf("metadata[ratio] = %#v, want the JSON number 0.5", got["ratio"])
	}
	if got["done"] != true {
		t.Errorf("metadata[done] = %#v, want the JSON boolean true", got["done"])
	}
	if v, present := got["cleared"]; !present || v != nil {
		t.Errorf("metadata[cleared] = %#v (present=%v), want JSON null", v, present)
	}
	if got["tier"] != "gold" {
		t.Errorf("metadata[tier] = %#v, want %q", got["tier"], "gold")
	}
	if got["existing"] != "yes" {
		t.Errorf("metadata[existing] = %#v, want %q: pre-existing keys must survive", got["existing"], "yes")
	}
}

// TestMetadataEditValueShaShapedNoExponentCorruption is the minimal repro from
// PR #8716: a git-SHA-shaped token such as "7432e70" scans as a float and is
// valid JSON exponent syntax, so the number path stores it bare and the
// float64 round-trip on every read silently rewrites the identifier
// (7432e70 comes back as 7.432e+73).
func TestMetadataEditValueShaShapedNoExponentCorruption(t *testing.T) {
	t.Parallel()

	got := string(MetadataEditValue("7432e70"))
	var v any
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatalf("unmarshal %s: %v", got, err)
	}
	if _, isFloat := v.(float64); isFloat {
		t.Errorf("MetadataEditValue(\"7432e70\") = %s decoded to a float64, want a string", got)
	}
	if v != "7432e70" {
		t.Errorf("MetadataEditValue(\"7432e70\") = %s, want the string \"7432e70\"", got)
	}

	merged, err := ApplyMetadataEdits(nil, []string{"merged_sha=7432e70"}, nil)
	if err != nil {
		t.Fatalf("ApplyMetadataEdits: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(merged, &meta); err != nil {
		t.Fatalf("unmarshal %s: %v", merged, err)
	}
	if meta["merged_sha"] != "7432e70" {
		t.Errorf("metadata[merged_sha] = %#v (blob %s), want the string \"7432e70\"", meta["merged_sha"], merged)
	}

	// A digits-only SHA fragment keeps the v1.2.2 bare-number typing, so a
	// future string-always change (GH#4146) has to flip it deliberately.
	if num := string(MetadataEditValue("9621778")); num != "9621778" {
		t.Errorf("MetadataEditValue(\"9621778\") = %s, want the bare number 9621778", num)
	}
}

// TestApplyMetadataEditsKeepsHexIdentifierString: the merged blob every writer
// persists must carry a SHA-shaped set value as a string while pre-existing
// keys survive.
func TestApplyMetadataEditsKeepsHexIdentifierString(t *testing.T) {
	t.Parallel()
	merged, err := ApplyMetadataEdits(
		json.RawMessage(`{"existing":"yes"}`),
		[]string{"merged_sha=7432e70"},
		nil,
	)
	if err != nil {
		t.Fatalf("ApplyMetadataEdits: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", merged, err)
	}
	if got["merged_sha"] != "7432e70" {
		t.Errorf("metadata[merged_sha] = %#v (blob %s), want the string \"7432e70\"", got["merged_sha"], merged)
	}
	if got["existing"] != "yes" {
		t.Errorf("metadata[existing] = %#v, want %q: pre-existing keys must survive", got["existing"], "yes")
	}
}

// TestMetadataEditValueKeepsHexIdentifiersAsStrings: a would-be number that is
// at least 7 hex characters with an e/E exponent marker is a git object name
// colliding with JSON exponent syntax; it must come back as the quoted
// spelling, never the bare literal.
func TestMetadataEditValueKeepsHexIdentifiersAsStrings(t *testing.T) {
	t.Parallel()
	spellings := []string{
		"7432e70",
		"7432E70",
		"0e12345",
		"1234e56",
		"1234567890abcdef1234567890abcdef12345e12", // 40-char abbreviated SHA
	}
	for _, in := range spellings {
		want, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal %q: %v", in, err)
		}
		got := MetadataEditValue(in)
		if string(got) != string(want) {
			t.Errorf("MetadataEditValue(%q) = %s, want %s", in, got, want)
			continue
		}
		if !json.Valid(got) {
			t.Errorf("MetadataEditValue(%q) = %s, which is not valid JSON", in, got)
		}
		var back any
		if err := json.Unmarshal(got, &back); err != nil {
			t.Fatalf("unmarshal %s: %v", got, err)
		}
		if back != in {
			t.Errorf("MetadataEditValue(%q) round-trips to %#v, want the string %q", in, back, in)
		}
	}
}

// TestMetadataEditValueLeavesOtherNumbersAlone guards the carve-out against
// over-reach: every spelling here keeps the v1.2.2 bare-number typing, byte
// for byte, before and after the hex-identifier fix. The 6-character side of
// the boundary is here (1234e5 is common numeric shorthand); the 7-character
// side (1234e56) lives in TestMetadataEditValueKeepsHexIdentifiersAsStrings.
// Together with TestMetadataEditValuePinsV122Inference this pins AC-3's list.
func TestMetadataEditValueLeavesOtherNumbersAlone(t *testing.T) {
	t.Parallel()
	numbers := []string{
		"9621778",              // digits-only SHA fragment: v1.2.2 contract
		"1234e5",               // 6 chars: below the identifier floor
		"12e34",                // 5 chars: below the identifier floor
		"1e100",                // 5 chars: below the identifier floor
		"1234e+5",              // sign in exponent: not hex-only
		"1.5e10",               // decimal point: not hex-only
		"1e-7",                 // negative exponent: not hex-only
		"-7432e70",             // leading sign: not hex-only
		"7432e-70",             // negative exponent: not hex-only
		"12345678901234567890", // digits-only past 2^53: out of scope (GH#4146)
	}
	for _, in := range numbers {
		got := string(MetadataEditValue(in))
		if got != in {
			t.Errorf("MetadataEditValue(%q) = %s, want the bare number %s", in, got, in)
		}
		var v any
		if err := json.Unmarshal([]byte(got), &v); err != nil {
			t.Fatalf("unmarshal %s: %v", got, err)
		}
		if _, isNumber := v.(float64); !isNumber {
			t.Errorf("MetadataEditValue(%q) = %s decoded to %#v, want a JSON number", in, got, v)
		}
	}
}
