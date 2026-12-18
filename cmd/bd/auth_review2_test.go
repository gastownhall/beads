package main

import "testing"

// Review round 2 repro (#8852): a <url> without "//" parses as an opaque url
// with no userinfo, and the "names no host" / "must use http or https"
// errors repeat it, credential and all.
func TestReviewR2AuthOpaqueURLDoesNotEchoUserinfo(t *testing.T) {
	authEnv(t, "")
	for _, raw := range []string{"https:alice:" + authCanary + "@api.example.com", "mailto:alice:" + authCanary + "@api.example.com"} {
		runStatus(t, authStatusOptions{URL: raw}).mustNotLeak(t)
		runStatus(t, authStatusOptions{URL: raw, JSON: true}).mustNotLeak(t)
		runToken(t, authTokenOptions{URL: raw}).mustNotLeak(t)
	}
}
