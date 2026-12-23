//go:build unix

package httpclient

import (
	"context"
	"syscall"
	"testing"
)

// Login keeps the helper in bd's process group (the terminal's foreground
// group, so it can prompt and receives Ctrl-C itself); logout puts it in a
// group of its own, which bd kills on interrupt.
func TestAuthLoginForegroundLogoutOwnGroup(t *testing.T) {
	dir := helperSection(t, "helper.mode = login\n")
	base := mustParseURL(t, "https://api.example.com")
	if _, err := AuthLogin(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	if _, err := AuthLogout(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	ours := float64(syscall.Getpgrp())
	for _, c := range helperCallRecords(t, dir) {
		req := c["request"].(map[string]any)
		pid, pgid := c["pid"].(float64), c["pgid"].(float64)
		switch req["action"] {
		case "login":
			if pgid != ours {
				t.Errorf("login ran in group %v, want bd's %v", pgid, ours)
			}
		case "logout":
			if pgid != pid || pgid == ours {
				t.Errorf("logout ran in group %v (pid %v), want its own", pgid, pid)
			}
		default:
			t.Errorf("unexpected action %v", req["action"])
		}
	}
}
