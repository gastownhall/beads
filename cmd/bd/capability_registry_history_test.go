package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/storage/schema"
)

func TestHistoryCapabilityMatrixExactPaths(t *testing.T) {
	if got, ok := LookupHistoryCapability("history"); !ok || got != HistoryProxySupported {
		t.Fatalf("history = %q, %v; want proxy-supported", got, ok)
	}
	for _, path := range []string{"branch", "conflicts", "repo", "federation", "vc", "flatten", "dolt remote reset-data"} {
		if got, ok := LookupHistoryCapability(path); !ok || got != HistoryDirectOnly {
			t.Errorf("%q = %q, %v; want direct-only", path, got, ok)
		}
	}
	// dolt commit is the flush point dolt.auto-commit=batch/off defers to
	// (GH#4995), so it must stay reachable on the proxied route. The Dolt
	// remote-sync family is supported through the proxy where its rows are
	// honored (managed-local; remoteSyncRefusal).
	for _, path := range []string{"dolt remote remove", "dolt commit",
		"dolt push", "dolt pull", "dolt remote", "dolt remote add", "dolt remote list", "sync"} {
		if got, ok := LookupHistoryCapability(path); !ok || got != HistoryProxySupported {
			t.Errorf("%s = %q, %v; want proxy-supported", path, got, ok)
		}
	}
}

// remoteSyncFamilyPaths are the rows remoteSyncRefusal builds.
var remoteSyncFamilyPaths = []string{"dolt push", "dolt pull", "dolt remote", "dolt remote add", "dolt remote list", "sync"}

// refusingProxiedTopologies are the shapes the remote-sync family refuses on:
// every proxied shape but managed-local, unknown included.
var refusingProxiedTopologies = []ProxyTopology{
	ProxyTopologyExternalTCP, ProxyTopologyExternalUnix, ProxyTopologyTeamServer, ProxyTopologyUnknown,
}

// TestSyncRefusesBeforeProvider: bd sync is refused at the front door on every
// proxied shape bd does not own the server of, and passes on managed-local,
// where its route runs.
func TestSyncRefusesBeforeProvider(t *testing.T) {
	oldJSON := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = oldJSON })
	root := &cobra.Command{Use: "bd"}
	cmd := &cobra.Command{Use: "sync"}
	root.AddCommand(cmd)
	if err := validateProxyRegistryBeforeProvider(cmd, ProxyTopologyManagedLocal); err != nil {
		t.Fatalf("sync on managed-local refused: %v", err)
	}
	for _, topology := range refusingProxiedTopologies {
		var err error
		_, _ = captureStdio(t, func() { err = validateProxyRegistryBeforeProvider(cmd, topology) })
		if err == nil {
			t.Fatalf("sync on %s was let through", topology)
		}
		if code, ok := exitCodeFromError(err); !ok || code != 1 {
			t.Fatalf("sync on %s exit = %#v", topology, err)
		}
	}
}

func TestHistoryDirectOnlyRefusalContract(t *testing.T) {
	// honoredOnManagedLocal are the paths whose routes run on managed-local
	// (remoteSyncRefusal): refused, with the frozen prefix and code and
	// reason design, on every other proxied shape, and let through there.
	honoredOnManagedLocal := map[string]bool{
		"dolt push": true, "dolt pull": true, "dolt remote add": true, "dolt remote list": true, "sync": true,
	}
	expected := map[string]struct{ code, message string }{
		"branch":                 {"proxy.branch.unsupported", "branch is not supported in proxied-server mode"},
		"conflicts":              {"proxy.conflicts.unsupported", "conflicts is not supported in proxied-server mode"},
		"repo":                   {"proxy.repo.unsupported", "repo is not supported in proxied-server mode"},
		"federation":             {"proxy.federation.unsupported", "federation is not supported in proxied-server mode"},
		"vc":                     {"proxy.vc.unsupported", "vc is not supported in proxied-server mode"},
		"flatten":                {"proxy.flatten.unsupported", "flatten is not supported in proxied-server mode"},
		"dolt push":              {"proxy.dolt_push.unsupported", "dolt push is not supported in proxied-server mode"},
		"dolt pull":              {"proxy.dolt_pull.unsupported", "dolt pull is not supported in proxied-server mode"},
		"dolt remote add":        {"proxy.dolt_remote.unsupported", "dolt remote add is not supported in proxied-server mode"},
		"dolt remote list":       {"proxy.dolt_remote.unsupported", "dolt remote list is not supported in proxied-server mode"},
		"dolt remote reset-data": {"proxy.dolt_remote.unsupported", "dolt remote reset-data is not supported in proxied-server mode"},
		"sync":                   {"proxy.sync.unsupported", "sync is not supported in proxied-server mode"},
	}
	oldProvider := uowProvider
	oldJSON := jsonOutput
	t.Cleanup(func() { uowProvider = oldProvider; jsonOutput = oldJSON })
	// Driven off the expectation table itself: a second hand-written path list
	// let "dolt remote list" and "dolt remote reset-data" sit in `expected`
	// while nothing asserted them, which reads as coverage that is not there.
	for _, path := range slices.Sorted(maps.Keys(expected)) {
		parts := strings.Split(path, " ")
		root := &cobra.Command{Use: "bd"}
		cmd := &cobra.Command{Use: parts[0]}
		root.AddCommand(cmd)
		for _, part := range parts[1:] {
			child := &cobra.Command{Use: part}
			cmd.AddCommand(child)
			cmd = child
		}
		for _, topology := range append([]ProxyTopology{ProxyTopologyManagedLocal}, refusingProxiedTopologies...) {
			uowProvider = nil
			jsonOutput = true
			var gateErr error
			out := captureStdout(t, func() error { gateErr = validateProxyRegistryBeforeProvider(cmd, topology); return nil })
			if topology == ProxyTopologyManagedLocal && honoredOnManagedLocal[path] {
				if gateErr != nil || out != "" {
					t.Fatalf("%s on managed-local refused: %v %q", path, gateErr, out)
				}
				continue
			}
			var got map[string]any
			want := expected[path]
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("%s on %s refusal = %q (%v)", path, topology, out, err)
			}
			msg, _ := got["error"].(string)
			exact := !honoredOnManagedLocal[path]
			if got["code"] != want.code || got["mutates"] != false ||
				(exact && msg != want.message) || (!exact && !strings.HasPrefix(msg, want.message+" against a Dolt server bd does not own")) {
				t.Fatalf("%s on %s refusal = %q", path, topology, out)
			}
			if !exact && got["reason"] != string(ProxyReasonDesign) {
				t.Fatalf("%s on %s reason = %v, want design", path, topology, got["reason"])
			}
			if uowProvider != nil {
				t.Fatal("refusal initialized provider")
			}
		}
	}
}

// TestRemoteSyncRowsAgreeWithPullRunsHere keeps two statements of one policy
// in step. The capability rows of the remote-sync family say where `bd dolt
// pull` and `bd dolt push` run; the migrate gate's guidance says it too,
// through schema.RemoteMigrateGateError.PullRunsHere, which uow sets for a
// proxied open of bd's own managed local server (the backend
// proxy.BackendLocalServer, which resolveProxiedTopology reports as
// managed-local; never for a team-server open) and whose PullRefusedHere
// sends the operator elsewhere. A row honored on another topology would
// leave that guidance saying the pull is refused where it runs, and the
// reverse would send the operator to a refused command.
func TestRemoteSyncRowsAgreeWithPullRunsHere(t *testing.T) {
	pullRunsHere := func(topology ProxyTopology) bool { return topology == ProxyTopologyManagedLocal }
	for _, path := range remoteSyncFamilyPaths {
		row, ok := LookupCapabilityRow(path, "")
		if !ok {
			t.Fatalf("%q has no registry row", path)
		}
		var honored []ProxyTopology
		for _, topology := range allProxiedTopologies {
			if row.ruleFor(topology).Outcome == ProxyOutcomeHonored {
				honored = append(honored, topology)
			}
			gateErr := &schema.RemoteMigrateGateError{Proxied: true, PullRunsHere: pullRunsHere(topology)}
			if isHonored := row.ruleFor(topology).Outcome == ProxyOutcomeHonored; isHonored == gateErr.PullRefusedHere() {
				t.Errorf("%q on %s: honored=%v, but the gate's guidance says the pull is refused there: %v",
					path, topology, isHonored, gateErr.PullRefusedHere())
			}
		}
		if len(honored) != 1 || honored[0] != ProxyTopologyManagedLocal {
			t.Errorf("%q is honored on %v, want exactly managed-local", path, honored)
		}
		if got := row.ruleFor(ProxyTopologyExternalTCP); got.Code == "" || got.Reason != ProxyReasonDesign {
			t.Errorf("%q off managed-local: code %q reason %q, want a frozen code and reason design", path, got.Code, got.Reason)
		}
	}
}

func TestHistoryNestedFrontDoorsRefuseAndSupportedPathsPass(t *testing.T) {
	oldJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSON })
	expected := map[string]struct{ code, message string }{
		"vc merge":          {"proxy.vc.unsupported", "vc merge is not supported in proxied-server mode"},
		"vc commit":         {"proxy.vc.unsupported", "vc commit is not supported in proxied-server mode"},
		"repo add":          {"proxy.repo.unsupported", "repo add is not supported in proxied-server mode"},
		"conflicts resolve": {"proxy.conflicts.unsupported", "conflicts resolve is not supported in proxied-server mode"},
		"federation sync":   {"proxy.federation.unsupported", "federation sync is not supported in proxied-server mode"},
	}
	for _, path := range []string{"vc merge", "vc commit", "repo add", "conflicts resolve", "federation sync", "dolt remote remove", "dolt commit"} {
		parts := strings.Split(path, " ")
		root := &cobra.Command{Use: "bd"}
		cmd := &cobra.Command{Use: parts[0]}
		root.AddCommand(cmd)
		for _, part := range parts[1:] {
			child := &cobra.Command{Use: part}
			cmd.AddCommand(child)
			cmd = child
		}
		err := validateProxyRegistryBeforeProvider(cmd, ProxyTopologyManagedLocal)
		if path == "dolt remote remove" || path == "dolt commit" {
			if err != nil {
				t.Fatalf("supported %s refused: %v", path, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("direct-only %s unexpectedly allowed", path)
		}
		if code, ok := exitCodeFromError(err); !ok || code != 1 {
			t.Fatalf("%s exit=%v, want 1", path, err)
		}
		var got map[string]any
		// validateProxyRegistryBeforeProvider renders the typed refusal to
		// stdout in JSON mode; the command must retain its nested path.
		out := captureStdout(t, func() error { _ = validateProxyRegistryBeforeProvider(cmd, ProxyTopologyManagedLocal); return nil })
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%s refusal JSON: %v (%q)", path, err, out)
		}
		want := expected[path]
		if got["code"] != want.code || got["error"] != want.message || got["mutates"] != false {
			t.Fatalf("%s refusal = %#v, want code=%q message=%q mutates=false", path, got, want.code, want.message)
		}
	}
	root := &cobra.Command{Use: "bd"}
	history := &cobra.Command{Use: "history"}
	root.AddCommand(history)
	if err := validateProxyRegistryBeforeProvider(history, ProxyTopologyManagedLocal); err != nil {
		t.Fatalf("history --events supported path refused: %v", err)
	}
}
