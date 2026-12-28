package httpclient

import (
	"context"
	"testing"
)

// Review round 3 repro (#8852): newCredentialsFileTokenSource clears the
// query and fragment on withoutUserinfo(base), which IS base when base has
// no userinfo, so walking the ladder (or bd auth status) rewrites the
// caller's *url.URL in place.
func TestReviewR3LadderDoesNotMutateTheCallersURL(t *testing.T) {
	clearCredentialEnvironment(t)
	u := mustParseURL(t, "https://api.example.com/beads?tenant=t1#frag")
	_ = LadderStatusFor(u)
	if u.RawQuery != "tenant=t1" || u.Fragment != "frag" {
		t.Errorf("LadderStatusFor rewrote its argument: %s", u)
	}
	v := mustParseURL(t, "https://api.example.com/beads?tenant=t1#frag")
	_, _ = NewBearerProvider(v).Token(context.Background())
	if v.RawQuery != "tenant=t1" || v.Fragment != "frag" {
		t.Errorf("a ladder walk rewrote the provider's base: %s", v)
	}
}
