package wire

import (
	"net/http"
	"strings"
	"testing"
)

// TestParseChallengesTable walks the WWW-Authenticate grammar of RFC 9110
// §11.6.1: several challenges in one field and across fields, auth-params with
// token and quoted-string values, quoted-pair escapes, token68, and the bounds.
// Anything malformed yields nil, never an error and never a partial parse.
func TestParseChallengesTable(t *testing.T) {
	type want struct {
		scheme, realm, errCode, scope, rm string
		params                            map[string]string
	}
	cases := []struct {
		name   string
		values []string
		want   []want // nil: the parse must fail
	}{
		{name: "bare scheme", values: []string{"Bearer"}, want: []want{{scheme: "Bearer", params: map[string]string{}}}},
		{
			name:   "bearer with the RFC 6750 params",
			values: []string{`Bearer realm="example", error="invalid_token", error_description="The access token expired", scope="issues.read issues.write"`},
			want: []want{{scheme: "Bearer", realm: "example", errCode: "invalid_token", scope: "issues.read issues.write", params: map[string]string{
				"realm": "example", "error": "invalid_token", "error_description": "The access token expired", "scope": "issues.read issues.write",
			}}},
		},
		{
			name:   "resource_metadata (RFC 9728)",
			values: []string{`Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/v0"`},
			want: []want{{scheme: "Bearer", rm: "https://api.example.com/.well-known/oauth-protected-resource/v0", params: map[string]string{
				"resource_metadata": "https://api.example.com/.well-known/oauth-protected-resource/v0",
			}}},
		},
		{
			name:   "names are case-insensitive, values are not",
			values: []string{`bEaReR REALM="Beads", Error=invalid_token`},
			want:   []want{{scheme: "bEaReR", realm: "Beads", errCode: "invalid_token", params: map[string]string{"realm": "Beads", "error": "invalid_token"}}},
		},
		{
			name:   "token values and bad whitespace around =",
			values: []string{`Bearer realm = beads ,error= invalid_token`},
			want:   []want{{scheme: "Bearer", realm: "beads", errCode: "invalid_token", params: map[string]string{"realm": "beads", "error": "invalid_token"}}},
		},
		{
			name:   "quoted-pair escapes",
			values: []string{`Bearer realm="a \"quoted\" \\ realm", error="x\,y"`},
			want:   []want{{scheme: "Bearer", realm: `a "quoted" \ realm`, errCode: "x,y", params: map[string]string{"realm": `a "quoted" \ realm`, "error": "x,y"}}},
		},
		{
			name:   "a comma inside a quoted-string does not split",
			values: []string{`Bearer realm="a, b", scope="c"`},
			want:   []want{{scheme: "Bearer", realm: "a, b", scope: "c", params: map[string]string{"realm": "a, b", "scope": "c"}}},
		},
		{
			name:   "several challenges in one field",
			values: []string{`Basic realm="simple", Bearer realm="beads", error="invalid_token", Newauth realm="apps", type=1, title="Login to \"apps\""`},
			want: []want{
				{scheme: "Basic", realm: "simple", params: map[string]string{"realm": "simple"}},
				{scheme: "Bearer", realm: "beads", errCode: "invalid_token", params: map[string]string{"realm": "beads", "error": "invalid_token"}},
				{scheme: "Newauth", realm: "apps", params: map[string]string{"realm": "apps", "type": "1", "title": `Login to "apps"`}},
			},
		},
		{
			name:   "challenges across fields",
			values: []string{`Basic realm="simple"`, `Bearer error="invalid_token"`},
			want: []want{
				{scheme: "Basic", realm: "simple", params: map[string]string{"realm": "simple"}},
				{scheme: "Bearer", errCode: "invalid_token", params: map[string]string{"error": "invalid_token"}},
			},
		},
		{
			name:   "token68, then another challenge",
			values: []string{`Negotiate YIIBhgYGKwYBBQUCoIIBejCCAXagGDAWBgkqhkiC9xIBAgIGCSqGSIb3EgECAqKCAVgEggFU==, Bearer realm="beads"`},
			want: []want{
				{scheme: "Negotiate", params: map[string]string{}},
				{scheme: "Bearer", realm: "beads", params: map[string]string{"realm": "beads"}},
			},
		},
		{name: "token68 with one pad", values: []string{`Custom abc=`}, want: []want{{scheme: "Custom", params: map[string]string{}}}},
		{
			name:   "empty list elements are skipped",
			values: []string{` , Bearer realm="beads" ,, , Basic ,`},
			want: []want{
				{scheme: "Bearer", realm: "beads", params: map[string]string{"realm": "beads"}},
				{scheme: "Basic", params: map[string]string{}},
			},
		},
		{name: "empty field", values: []string{""}, want: nil},
		{name: "no field", values: nil, want: nil},
		{name: "junk", values: []string{`"not a scheme"`}, want: nil},
		{name: "unterminated quoted-string", values: []string{`Bearer realm="beads`}, want: nil},
		{name: "a param with no value", values: []string{`Bearer realm=, error="x"`}, want: nil},
		{name: "a control character inside a quoted-string", values: []string{"Bearer realm=\"be\x01ads\""}, want: nil},
		{name: "a duplicate param", values: []string{`Bearer realm="a", REALM="b"`}, want: nil},
		{name: "garbage after a param", values: []string{`Bearer realm="a" junk`}, want: nil},
		{name: "a value over 1 KiB", values: []string{`Bearer realm="` + strings.Repeat("r", 1025) + `"`}, want: nil},
		{name: "a value over 1 KiB of raw 0x9b bytes", values: []string{"Bearer realm=\"" + strings.Repeat("a\x9b", 600) + "\""}, want: nil},
		{name: "a raw 0x9b byte drops the value, not cleans it", values: []string{"Bearer realm=\"a\x9bb\", error=invalid_token"}, want: []want{{scheme: "Bearer", errCode: "invalid_token", params: map[string]string{"error": "invalid_token"}}}},
		{name: "a token68 over 1 KiB", values: []string{`Negotiate ` + strings.Repeat("A", 1025)}, want: nil},
		{name: "fields over 8 KiB in total", values: []string{`Bearer realm="` + strings.Repeat("r", 1000) + `"`, strings.Repeat(`Basic realm="`+strings.Repeat("s", 1000)+`", `, 8) + "Basic"}, want: nil},
		{name: "too many params", values: []string{"Bearer " + manyParams(maxChallengeParams+1)}, want: nil},
		{name: "too many challenges in one field", values: []string{strings.Repeat("Basic, ", maxChallenges) + "Basic"}, want: nil},
		{name: "too many challenges across fields", values: append(repeatField("Basic", maxChallenges), "Basic"), want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseChallenges(tc.values)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("ParseChallenges(%q) = %+v, want nil", tc.values, got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("ParseChallenges(%q) gave %d challenges, want %d: %+v", tc.values, len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Scheme != w.scheme || g.Realm != w.realm || g.Error != w.errCode || g.Scope != w.scope || g.ResourceMetadata != w.rm {
					t.Errorf("challenge %d = %+v, want %+v", i, g, w)
				}
				if len(g.Params) != len(w.params) {
					t.Errorf("challenge %d params = %v, want %v", i, g.Params, w.params)
				}
				for k, v := range w.params {
					if g.Params[k] != v {
						t.Errorf("challenge %d param %q = %q, want %q", i, k, g.Params[k], v)
					}
				}
			}
		})
	}
}

func repeatField(v string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// TestParseChallengesAcceptsTheChallengeCap: exactly maxChallenges parse.
func TestParseChallengesAcceptsTheChallengeCap(t *testing.T) {
	if got := ParseChallenges([]string{strings.Repeat("Basic, ", maxChallenges-1) + "Basic"}); len(got) != maxChallenges {
		t.Errorf("parsed %d challenges, want %d", len(got), maxChallenges)
	}
}

func manyParams(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("p")
		b.WriteString(strings.Repeat("x", i))
		b.WriteString("=1")
	}
	return b.String()
}

// TestChallengeFromPrefersBearer: of several challenges, the one a bearer
// credential answers to is the one handed to the provider; without a Bearer
// challenge the first one stands, and no parse is no challenge.
func TestChallengeFromPrefersBearer(t *testing.T) {
	h := http.Header{}
	h.Add("WWW-Authenticate", `Basic realm="simple"`)
	h.Add("WWW-Authenticate", `bearer realm="beads", error="invalid_token"`)
	if c := challengeFrom(h); c == nil || c.Realm != "beads" || c.Error != "invalid_token" {
		t.Errorf("challengeFrom = %+v, want the Bearer challenge", c)
	}
	h = http.Header{"Www-Authenticate": {`Basic realm="simple"`}}
	if c := challengeFrom(h); c == nil || c.Scheme != "Basic" {
		t.Errorf("challengeFrom = %+v, want the first challenge", c)
	}
	if c := challengeFrom(http.Header{"Www-Authenticate": {`"junk`}}); c != nil {
		t.Errorf("challengeFrom(junk) = %+v, want nil", c)
	}
	if c := challengeFrom(http.Header{}); c != nil {
		t.Errorf("challengeFrom(none) = %+v, want nil", c)
	}
}

// TestChallengeFromDropsOnlyUnusableParams: a refresh hint keeps a
// challenge whose one value is not clean text, without that value; a
// malformed challenge (a duplicate param, a value over 1 KiB) gives no hint
// at all, never a partial one.
func TestChallengeFromDropsOnlyUnusableParams(t *testing.T) {
	c := challengeFrom(http.Header{"Www-Authenticate": {"Bearer realm=\"a\tb\", error=invalid_token"}})
	if c == nil || c.Realm != "" || c.Error != "invalid_token" {
		t.Errorf("unexpected challenge %+v", c)
	}
	for _, bad := range []string{`realm=a, Realm=b, realm=c`, `realm="` + strings.Repeat("x", 1100) + `"`} {
		if c := challengeFrom(http.Header{"Www-Authenticate": {"Bearer " + bad + ", error=invalid_token"}}); c != nil {
			t.Errorf("challengeFrom(%q) = %+v, want none", bad, c)
		}
	}
}
