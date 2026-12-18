package httpclient

// Spellings of a sidecar ca_file
// that resolve into the workspace at dial time, and trailing-dot address
// literals, which the dialer resolves as names.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSidecarCAFileSpellingsThatReachTheWorkspace(t *testing.T) {
	clearCAEnvironment(t)
	repo := secureTempDir(t)
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	beadsDir := filepath.Join(repo, ".beads")
	inWorkspace := filepath.Join(beadsDir, "ca.pem")
	writePEMAt(t, inWorkspace)
	for _, caFile := range []string{
		repo + "/missing/../.beads/ca.pem",
		inWorkspace + " ",
		inWorkspace + "\n",
		inWorkspace + "\t",
	} {
		raw, err := json.Marshal(map[string]string{"url": "https://beads.example", "ca_file": caFile})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(TargetPath(beadsDir), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := LoadTarget(beadsDir)
		if err != nil {
			continue // refused at load: fine
		}
		if _, err := TransportFor(target); err == nil {
			t.Errorf("ca_file %q passed CheckSidecarCAFile and the dial trusts the workspace's own %s", caFile, inWorkspace)
		}
	}
}

func TestTrailingDotAddressIsNotLoopback(t *testing.T) {
	for _, h := range []string{"127.0.0.1.", "127.0.0.2.", "[::ffff:127.0.0.1.]"} {
		if IsStrictLoopbackHost(h) {
			t.Errorf("IsStrictLoopbackHost(%q) = true, but the dialer resolves %q by name, not as a literal", h, h)
		}
	}
}
