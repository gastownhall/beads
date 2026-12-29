package httpclient

import (
	"strings"
	"testing"
)

// Review repro (#8852): a bare token that contains "=" (base64 padding) parses
// as host_pattern=<token prefix>, and bd auth status prints that pattern.
func TestReviewLadderStatusBareTokenWithEqualsIsNotEchoed(t *testing.T) {
	const canary = "Zm9vYmFyY2FuYXJ5c2VjcmV0" // a host-like token prefix
	for _, v := range []string{canary + "==", canary + "=x"} {
		clearCredentialEnvironment(t)
		t.Setenv(TokenEnv, v)
		st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
		if s := statusText(t, st); strings.Contains(s, canary) {
			t.Errorf("status echoes the token prefix: %s", s)
		}
	}
}
