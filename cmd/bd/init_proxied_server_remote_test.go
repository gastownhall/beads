package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
)

// TestProxiedInitRemoteSafety_GuardMatrix is ADR-0002's guard matrix for the
// managed-local `bd init --proxied-server` route: (remote state x source x
// flags) -> the action CheckRemoteSafety returns for the input this route
// builds, and whether the route then clones. It mirrors
// TestCheckRemoteSafety_GuardMatrix for the direct route; a new init flag
// that can interact with remote history extends both.
func TestProxiedInitRemoteSafety_GuardMatrix(t *testing.T) {
	t.Setenv("BD_NO_REMOTE_ADOPT", "")
	const prefix = "pj"
	token := FormatDestroyToken(prefix)
	explicit := proxiedInitRemoteFacts{source: initSyncRemoteExplicit}
	configuredData := proxiedInitRemoteFacts{source: initSyncRemoteConfigured, hasData: true}
	configuredEmpty := proxiedInitRemoteFacts{source: initSyncRemoteConfigured}
	derivedData := proxiedInitRemoteFacts{derived: true, hasData: true}
	derivedEmpty := proxiedInitRemoteFacts{derived: true}
	derivedUnknown := proxiedInitRemoteFacts{derived: true, hasData: true, probeUnknown: true}

	noninteractive := initProxiedServerInput{nonInteractive: true}
	yes := initProxiedServerInput{nonInteractive: true, assumeYes: true}
	interactive := initProxiedServerInput{}
	reinit := initProxiedServerInput{nonInteractive: true, reinitLocal: true}
	forceAlias := initProxiedServerInput{nonInteractive: true, reinitLocal: true, force: true}
	discardNoToken := initProxiedServerInput{nonInteractive: true, reinitLocal: true, discardRemote: true}
	discardToken := initProxiedServerInput{nonInteractive: true, reinitLocal: true, discardRemote: true, destroyToken: token}
	discardWrongToken := initProxiedServerInput{nonInteractive: true, reinitLocal: true, discardRemote: true, destroyToken: "DESTROY-other"}
	noAdopt := initProxiedServerInput{nonInteractive: true, noAdopt: true}

	for _, tc := range []struct {
		name      string
		in        initProxiedServerInput
		facts     proxiedInitRemoteFacts
		tty       bool
		want      RemoteSafetyAction
		wantExit  int
		wantClone bool
	}{
		// An explicit --remote is clone intent without a probe.
		{"explicit plain", noninteractive, explicit, false, ActionNoRemoteData, 0, true},
		{"explicit reinit-local", reinit, explicit, false, ActionNoRemoteData, 0, true},
		// A configured sync.remote is probed.
		{"configured with data", noninteractive, configuredData, false, ActionBootstrap, 0, true},
		{"configured empty", noninteractive, configuredEmpty, false, ActionNoRemoteData, 0, false},
		{"configured reinit-local", reinit, configuredData, false, ActionRefuseDivergence, ExitRemoteDivergenceRefused, false},
		{"configured force alias", forceAlias, configuredData, false, ActionRefuseDivergence, ExitRemoteDivergenceRefused, false},
		{"configured discard no token", discardNoToken, configuredData, false, ActionRequireDestroyToken, ExitDestroyTokenMissing, false},
		{"configured discard wrong token", discardWrongToken, configuredData, true, ActionRequireDestroyToken, ExitDestroyTokenMissing, false},
		{"configured discard token", discardToken, configuredData, false, ActionProceedWithDivergence, 0, false},
		{"configured discard tty prompts", discardNoToken, configuredData, true, ActionProceedWithDivergence, 0, false},
		{"configured empty reinit-local", reinit, configuredEmpty, false, ActionNoRemoteData, 0, false},
		// A git origin needs the 1.5 adoption consent.
		{"derived non-interactive", noninteractive, derivedData, false, ActionRefuseAdoption, 1, false},
		{"derived yes", yes, derivedData, false, ActionBootstrap, 0, true},
		{"derived interactive asks", interactive, derivedData, true, ActionAskAdoption, 0, false},
		{"derived reinit-local", reinit, derivedData, false, ActionRefuseDivergence, ExitRemoteDivergenceRefused, false},
		{"derived discard token", discardToken, derivedData, false, ActionProceedWithDivergence, 0, false},
		{"derived no-adopt", noAdopt, derivedData, false, ActionSkipDerivedRemote, 0, false},
		{"derived empty", noninteractive, derivedEmpty, false, ActionNoRemoteData, 0, false},
		{"derived unknown probe", noninteractive, derivedUnknown, false, ActionBootstrap, 0, false},
		{"derived unknown reinit-local", reinit, derivedUnknown, false, ActionRefuseDivergence, ExitRemoteDivergenceRefused, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jsonOutput = false
			d := CheckRemoteSafety(proxiedInitRemoteSafetyInput(tc.in, prefix, tc.facts, tc.in.assumeYes, tc.tty))
			if d.Action != tc.want || d.ExitCode != tc.wantExit {
				t.Fatalf("decision = %+v, want action %d exit %d", d, tc.want, tc.wantExit)
			}
			if got := proxiedInitClones(d, tc.facts); got != tc.wantClone {
				t.Fatalf("clones = %v, want %v", got, tc.wantClone)
			}
		})
	}

	// --json is never consent and never prompts.
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = false })
	if d := CheckRemoteSafety(proxiedInitRemoteSafetyInput(interactive, prefix, derivedData, false, true)); d.Action != ActionRefuseAdoption {
		t.Fatalf("--json derived adoption = %+v, want a refusal", d)
	}
}

func TestProxiedInitDivergenceNoteNoEcho(t *testing.T) {
	msg := refusalMessageDivergence() + proxiedInitDivergenceNote("/w/.beads/dolt/pj")
	for _, want := range []string{"bd bootstrap", "bd dolt stop", "/w/.beads/dolt/pj", "bd help init-safety"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q:\n%s", want, msg)
		}
	}
	for _, banned := range []string{"DESTROY-", "--destroy-token=", "bd init --reinit-local --discard-remote", "rm -rf"} {
		if strings.Contains(msg, banned) {
			t.Errorf("refusal echoes %q (ADR-0002 invariant 4):\n%s", banned, msg)
		}
	}
}

func TestProxiedInitManagedLocal(t *testing.T) {
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if !proxiedInitManagedLocal(initProxiedServerInput{}, beadsDir) {
		t.Error("a workspace with no files is not managed-local")
	}
	if proxiedInitManagedLocal(initProxiedServerInput{teamServer: true}, beadsDir) {
		t.Error("--team-server counted as managed-local")
	}
	if proxiedInitManagedLocal(initProxiedServerInput{externalConfig: &configfile.ExternalDoltConfig{Host: "h", Port: 1}}, beadsDir) {
		t.Error("an external server counted as managed-local")
	}
	if err := os.MkdirAll(beadsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := configfile.SaveProxiedServerClientInfo(beadsDir, &configfile.ProxiedServerClientInfo{External: &configfile.ExternalDoltConfig{Host: "h", Port: 1}}); err != nil {
		t.Fatal(err)
	}
	if proxiedInitManagedLocal(initProxiedServerInput{}, beadsDir) {
		t.Error("a workspace whose sidecar names an external server counted as managed-local")
	}
}

func TestIsNoBranchesCloneError(t *testing.T) {
	if !isNoBranchesCloneError(errors.New(`sync from remote: dolt clone failed: exit status 1
Output: error: failed to get remote db
cause: git remote has no branches: cannot push to "file:///r.git"; initialize the repository with an initial branch/commit first`)) {
		t.Error("Dolt's no-branches refusal was not recognized")
	}
	if isNoBranchesCloneError(errors.New("clone failed; remote at that url contains no Dolt data")) {
		t.Error("an empty remote was taken for one with no branches")
	}
	if !isEmptyRemoteCloneError(errors.New("clone failed; remote at that url contains no Dolt data")) {
		t.Error("an empty remote is no longer the fresh-path fallback")
	}
}
