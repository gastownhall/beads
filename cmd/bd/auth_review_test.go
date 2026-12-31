package main

import (
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
)

// Review repro (#8852): status prints the token prefix of a bare padded token.
func TestReviewAuthStatusBarePaddedTokenIsNotEchoed(t *testing.T) {
	authEnv(t, "")
	t.Setenv(httpclient.TokenEnv, authCanary+"==")
	runStatus(t, authStatusOptions{URL: "https://api.example.com"}).mustNotLeak(t)
	runStatus(t, authStatusOptions{URL: "https://api.example.com", JSON: true}).mustNotLeak(t)
}

// Review repro (#8852): an unparseable url echoes its userinfo verbatim.
func TestReviewAuthUnparseableURLDoesNotEchoUserinfo(t *testing.T) {
	authEnv(t, "")
	for _, raw := range []string{"https://alice:" + authCanary + "%zz@api.example.com", "https://alice:" + authCanary + "@api.example.com:99x"} {
		runStatus(t, authStatusOptions{URL: raw}).mustNotLeak(t)
		runStatus(t, authStatusOptions{URL: raw, JSON: true}).mustNotLeak(t)
		runToken(t, authTokenOptions{URL: raw}).mustNotLeak(t)
	}
}
