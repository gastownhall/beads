package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
)

func TestWarnServeProtocol(t *testing.T) {
	for _, tc := range []struct {
		protocol httpapi.ServeProtocol
		warns    bool
	}{
		{httpapi.ServeProtocolV0, false},
		{httpapi.ServeProtocolBDP, true},
		{httpapi.ServeProtocolBoth, true},
	} {
		var buf bytes.Buffer
		warnServeProtocol(&buf, tc.protocol)
		got := strings.Contains(buf.String(), "EXPERIMENTAL")
		if got != tc.warns {
			t.Errorf("protocol %s: warned=%v, want %v (%q)", tc.protocol, got, tc.warns, buf.String())
		}
	}
}
