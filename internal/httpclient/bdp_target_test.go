package httpclient

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// Protocol selection (v0 bridge piece C5): Target.Protocol round-trips
// through the sidecar, an absent value is v0, and dialing a bdp target builds
// a client that speaks BDP call.

func TestTargetProtocolRoundTrips(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:12345")
	for _, tc := range []struct {
		protocol   string
		preference string
		wantOnDisk bool
		wantWire   wire.Protocol
	}{
		{protocol: "", wantWire: wire.ProtocolV0},
		{protocol: "v0", wantWire: wire.ProtocolV0},
		{protocol: "bdp", wantOnDisk: true, wantWire: wire.ProtocolBDP},
		{protocol: "v0", preference: "auto", wantWire: wire.ProtocolV0},
		{protocol: "v0", preference: "v0", wantWire: wire.ProtocolV0},
		{protocol: "bdp", preference: "auto", wantOnDisk: true, wantWire: wire.ProtocolBDP},
		{protocol: "bdp", preference: "bdp", wantOnDisk: true, wantWire: wire.ProtocolBDP},
	} {
		t.Run("protocol="+tc.protocol+"/preference="+tc.preference, func(t *testing.T) {
			dir := t.TempDir()
			if err := SaveTarget(dir, Target{BaseURL: u, Protocol: tc.protocol, ProtocolPreference: tc.preference}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(TargetPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(raw), `"protocol"`); got != tc.wantOnDisk {
				t.Fatalf("sidecar %s: protocol written=%v, want %v", raw, got, tc.wantOnDisk)
			}
			loaded, err := LoadTarget(dir)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.ProtocolPreference != tc.preference {
				t.Fatalf("loaded preference %q, want %q", loaded.ProtocolPreference, tc.preference)
			}
			conn, err := DialWith(loaded, nil, DialOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if conn.Protocol() != tc.wantWire {
				t.Fatalf("dialed protocol %q, want %q", conn.Protocol(), tc.wantWire)
			}
		})
	}
}

func TestTargetProtocolRefusesUnknown(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:12345")
	dir := t.TempDir()
	if err := SaveTarget(dir, Target{BaseURL: u, Protocol: "grpc"}); err == nil {
		t.Fatal("SaveTarget accepted protocol grpc")
	}
	if err := os.WriteFile(TargetPath(dir), []byte(`{"url":"http://127.0.0.1:12345","protocol":"grpc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTarget(dir); err == nil {
		t.Fatal("LoadTarget accepted protocol grpc")
	}
}

// TestCheckBDPVersion: bd speaks BDP 0.2.x, so it accepts any 0.2 patch,
// pre-release or build, and refuses another major.minor with the fix named.
func TestCheckBDPVersion(t *testing.T) {
	for _, ok := range []string{"0.2.3", "0.2.0", "0.2.9-rc5", "0.2.3+8bbd46c8"} {
		if err := CheckBDPVersion(ok); err != nil {
			t.Errorf("CheckBDPVersion(%q) = %v", ok, err)
		}
	}
	for _, refused := range []string{"0.3.0", "1.2.3", "0.1.9", "nonsense"} {
		err := CheckBDPVersion(refused)
		if err == nil {
			t.Errorf("CheckBDPVersion(%q) accepted", refused)
			continue
		}
		if refused != "nonsense" && !strings.Contains(err.Error(), "this bd speaks BDP "+wire.SpokenBDPMinor+".x") {
			t.Errorf("CheckBDPVersion(%q) = %v; want it to name the version bd speaks", refused, err)
		}
	}
}
