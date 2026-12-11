package main

import (
	"net/url"
	"strings"
	"testing"
)

// TestConnectUnconfirmedPinMessage: when a service that offers no v0
// operations cannot confirm the pin, the refusal names where the pin came
// from and both ways out.
func TestConnectUnconfirmedPinMessage(t *testing.T) {
	const bot, serve, pin = "https://chris-bot.example", "http://127.0.0.1:56582/v-bdp", "42a2c2b3"

	inherited := connectUnconfirmedPinMessage(bot, pin, serve)
	for _, want := range []string{
		"already connected to " + serve,
		`project "` + pin + `"`,
		"The BDP service at " + bot + " does not offer bd's v0 operations",
		"will not repoint",
		"run bd connect in a fresh workspace",
		"pass --force to repoint this one",
	} {
		if !strings.Contains(inherited, want) {
			t.Errorf("inherited pin: %q\nlacks %q", inherited, want)
		}
	}

	flagged := connectUnconfirmedPinMessage(bot, pin, "")
	if strings.Contains(flagged, "already connected") {
		t.Errorf("a pin from --expect-project-id claims an existing connection: %q", flagged)
	}
	for _, want := range []string{"--expect-project-id", "Drop --expect-project-id and pass --force"} {
		if !strings.Contains(flagged, want) {
			t.Errorf("flag pin: %q\nlacks %q", flagged, want)
		}
	}
}

// A BDP-only workspace is pinned to its service's URL (gastownhall/bdp#689):
// the same service is the same scheme, host and path, whatever the case of
// the scheme and host, a trailing slash or user info; anything else is a
// different service, and bd connect refuses to move to it without --force.
func TestSameServiceURL(t *testing.T) {
	parse := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"http://127.0.0.1:8904", "http://127.0.0.1:8904/", true},
		{"https://Beads.Example.com/v-bdp", "HTTPS://beads.example.com/v-bdp/", true},
		{"https://u:p@beads.example.com/x", "https://beads.example.com/x", true},
		{"http://127.0.0.1:8904", "http://127.0.0.1:8905", false},
		{"http://127.0.0.1:8904", "https://127.0.0.1:8904", false},
		{"https://beads.example.com/a", "https://beads.example.com/b", false},
		{"https://beads.example.com/A", "https://beads.example.com/a", false},
	} {
		if got := sameServiceURL(parse(tc.a), parse(tc.b)); got != tc.same {
			t.Errorf("sameServiceURL(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}
