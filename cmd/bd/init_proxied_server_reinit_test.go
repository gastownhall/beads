package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
)

// TestConfirmInitReinitDestroy pins the reinit-local destroy confirmation
// both routes share, in its non-interactive form: a database with issues
// needs the matching --destroy-token (else exit 12); an empty one needs
// nothing; an unreadable count proceeds on the direct route and takes the
// confirmation on the proxied route (warnUnknown set).
func TestConfirmInitReinitDestroy(t *testing.T) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		t.Skip("stdin is a terminal; these cases are the non-interactive confirmation")
	}
	const prefix = "pj"
	token := FormatDestroyToken(prefix)
	unreadable := errors.New("open failed")
	for _, tc := range []struct {
		name        string
		count       int
		countErr    error
		proxied     bool
		token       string
		wantExit    int // 0: proceeds
		wantWarned  bool
		wantUnknown bool
	}{
		{name: "issues, no token", count: 3, wantExit: ExitDestroyTokenMissing, wantWarned: true},
		{name: "issues, wrong token", count: 3, token: "DESTROY-other", wantExit: ExitDestroyTokenMissing, wantWarned: true},
		{name: "issues, token", count: 3, token: token, wantWarned: true},
		{name: "no issues", count: 0},
		{name: "direct, unreadable count", countErr: unreadable},
		{name: "proxied, issues, no token", count: 2, proxied: true, wantExit: ExitDestroyTokenMissing, wantWarned: true},
		{name: "proxied, issues, token", count: 2, proxied: true, token: token, wantWarned: true},
		{name: "proxied, no issues", proxied: true},
		{name: "proxied, unreadable count, no token", countErr: unreadable, proxied: true, wantExit: ExitDestroyTokenMissing, wantUnknown: true},
		{name: "proxied, unreadable count, token", countErr: unreadable, proxied: true, token: token, wantUnknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warned, unknown := false, false
			c := initReinitConfirmation{
				prefix:       prefix,
				destroyToken: tc.token,
				count:        func() (int, error) { return tc.count, tc.countErr },
				warn: func(n int) {
					warned = true
					if n != tc.count {
						t.Errorf("warned about %d issues, want %d", n, tc.count)
					}
				},
			}
			if tc.proxied {
				c.warnUnknown = func(err error) {
					unknown = true
					if !errors.Is(err, unreadable) {
						t.Errorf("warnUnknown got %v", err)
					}
				}
			}
			var err error
			_ = captureStderr(t, func() { err = confirmInitReinitDestroy(c) })
			var exitErr *exitError
			switch {
			case tc.wantExit == 0 && err != nil:
				t.Fatalf("confirmation = %v, want it to proceed", err)
			case tc.wantExit != 0 && (!errors.As(err, &exitErr) || exitErr.Code != tc.wantExit):
				t.Fatalf("confirmation = %v, want exit %d", err, tc.wantExit)
			}
			if warned != tc.wantWarned || unknown != tc.wantUnknown {
				t.Fatalf("warned=%v unknown=%v, want %v %v", warned, unknown, tc.wantWarned, tc.wantUnknown)
			}
		})
	}
}

func TestProxiedReinitLocalRefusal(t *testing.T) {
	beadsDir := t.TempDir()
	for topology, want := range map[ProxyTopology]string{
		ProxyTopologyExternalTCP:  "does not own",
		ProxyTopologyExternalUnix: "does not own",
		ProxyTopologyTeamServer:   "beads-team-server",
		ProxyTopologyUnknown:      "cannot tell where",
	} {
		err := proxiedReinitLocalRefusal(beadsDir, topology)
		if !errors.Is(err, errWorkspaceAlreadyInitialized) {
			t.Errorf("%s: refusal %v is not an already-initialized refusal", topology, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "Found existing Dolt database") || !strings.Contains(msg, want) {
			t.Errorf("%s: refusal lacks the first line or %q:\n%s", topology, want, msg)
		}
		if strings.Contains(msg, "DESTROY-") || strings.Contains(msg, "--destroy-token") {
			t.Errorf("%s: refusal echoes a destroy token (ADR-0002 invariant 4):\n%s", topology, msg)
		}
	}
}

func TestProxiedInitTopology(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		in   initProxiedServerInput
		want ProxyTopology
	}{
		{initProxiedServerInput{}, ProxyTopologyManagedLocal},
		{initProxiedServerInput{teamServer: true}, ProxyTopologyTeamServer},
		{initProxiedServerInput{externalConfig: &configfile.ExternalDoltConfig{Host: "h", Port: 1}}, ProxyTopologyExternalTCP},
		{initProxiedServerInput{externalConfig: &configfile.ExternalDoltConfig{Socket: "/s"}}, ProxyTopologyExternalUnix},
	} {
		if got := proxiedInitTopology(tc.in, dir); got != tc.want {
			t.Errorf("proxiedInitTopology(%+v) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestProxiedReinitHoldingDirIsNotADatabase: a database moved aside into
// <root>/.reinit does not make the root look initialized, so a reinit
// followed by losing the new database is still refused as an empty root.
func TestProxiedReinitHoldingDirIsNotADatabase(t *testing.T) {
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "")
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	root := doltserver.DoltDirPath(beadsDir)
	if err := os.MkdirAll(filepath.Join(root, proxiedReinitHoldingDir, "pj-1767000000", ".dolt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if doltserver.HasDoltDatabase(root) {
		t.Fatal("HasDoltDatabase counts a database held in .reinit")
	}
	if err := proxiedFreshStoreRefusal(beadsDir, sqlServerUOWTopology{Database: "pj"}); err == nil {
		t.Fatal("the fresh-store refusal accepted a root holding only a moved-aside database")
	}
}
