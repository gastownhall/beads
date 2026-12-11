package main

import (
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
