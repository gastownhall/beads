package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
)

// bdpStandIn is a BDP service that records every request and answers each
// with a successful call outcome.
type bdpStandIn struct {
	srv  *httptest.Server
	mu   sync.Mutex
	sent []string
}

func newBDPStandIn(t *testing.T) *bdpStandIn {
	t.Helper()
	s := &bdpStandIn{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.sent = append(s.sent, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":[]},"callId":"c","cause":"c"}`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// take returns the requests recorded since the last take.
func (s *bdpStandIn) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sent
	s.sent = nil
	return out
}

// resolveReadonlyForTest runs the root PersistentPreRunE for bd bdp create
// in a fresh workspace whose config.yaml is configYAML, with --readonly set
// first when flag is true, so readonlyMode is whatever bd itself resolves
// for a store-less command.
func resolveReadonlyForTest(t *testing.T, configYAML string, flag bool) {
	t.Helper()
	repoDir := t.TempDir()
	beadsDir := filepath.Join(repoDir, ".beads")
	writeTestConfigYAML(t, beadsDir, configYAML)
	writeMetadataConfig(t, beadsDir, configfile.DoltModeServer, "bdp_readonly_test")
	t.Chdir(repoDir)
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BD_READONLY", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_AUTO_START", "0")
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	savePersistentPreRunState(t)
	oldStore := store
	t.Cleanup(func() { store = oldStore })
	readonlyMode = false
	if flag {
		if err := rootCmd.PersistentFlags().Set("readonly", "true"); err != nil {
			t.Fatal(err)
		}
	}
	if err := rootCmd.PersistentPreRunE(bdpCreateCmd, nil); err != nil {
		t.Fatalf("PersistentPreRunE: %v", err)
	}
	if store != nil {
		t.Fatal("bd bdp create opened the store")
	}
}

// TestBDPWritesAndCallsRefuseInReadonly: the BDP commands open no store, so
// neither the read-only store policy nor CheckReadonly sees them (#8731
// review). Read-only mode, from --readonly or from readonly: true in
// config, refuses every bd bdp write and every call bd cannot show only
// reads before anything reaches the service; reads still run.
func TestBDPWritesAndCallsRefuseInReadonly(t *testing.T) {
	svc := newBDPStandIn(t)
	// Read before resolveReadonlyForTest leaves the package directory.
	fixture := asbuiltFixture(t)
	for _, tc := range []struct {
		name   string
		config string
		flag   bool
	}{
		{name: "--readonly", flag: true},
		{name: "config readonly: true", config: "readonly: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolveReadonlyForTest(t, tc.config, tc.flag)
			if !readonlyMode {
				t.Fatal("read-only mode did not resolve")
			}
			bdpScopeFlag = svc.srv.URL
			t.Cleanup(func() { bdpScopeFlag = "" })
			bdpSetOutputModeForTest(t, "raw")

			for _, w := range []struct {
				name string
				f    *bdpWriteFlags
				set  bdpWriteFlags
				run  func() error
			}{
				{"create", &bdpCreateFlags, bdpWriteFlags{typ: "note"}, func() error { return bdpCreateCmd.RunE(bdpCreateCmd, nil) }},
				{"put", &bdpPutFlags, bdpWriteFlags{typ: "note"}, func() error { return bdpPutCmd.RunE(bdpPutCmd, []string{"notes/a"}) }},
				{"update", &bdpUpdateFlags, bdpWriteFlags{props: bdpTree{set: []string{"a=1"}}}, func() error { return bdpUpdateCmd.RunE(bdpUpdateCmd, []string{"notes/a"}) }},
				{"delete --force", &bdpDeleteFlags, bdpWriteFlags{force: true}, func() error { return bdpDeleteCmd.RunE(bdpDeleteCmd, []string{"notes/a"}) }},
				// Like bd delete, a dry run is refused too: a service that
				// ignores dryRun would retire the resource.
				{"delete --dry-run", &bdpDeleteFlags, bdpWriteFlags{dryRun: true}, func() error { return bdpDeleteCmd.RunE(bdpDeleteCmd, []string{"notes/a"}) }},
			} {
				*w.f = w.set
				var err error
				stderr := captureStderr(t, func() { err = w.run() })
				*w.f = bdpWriteFlags{}
				if code, _ := exitCodeFromError(err); code != bdpExitLocal || !strings.Contains(stderr, "is not allowed in read-only mode") {
					t.Errorf("bd bdp %s: exit %d (%v), stderr %q; want the read-only refusal", w.name, code, err, stderr)
				}
			}

			// bd call and bd bdp call share caller.call with the bd asbuilt
			// and bd stdlib leaves.
			for _, op := range []string{"sys/packages/asbuilt/createIssue", "/sys/packages/asbuilt/deleteIssue", "sys/packages/other/getThing", "sys/packages/asbuilt/noSuchOp"} {
				var err error
				stderr := captureStderr(t, func() { err = runCallCommand(bdpCallCmd, []string{op}) })
				if code, _ := exitCodeFromError(err); code != 1 || !strings.Contains(stderr, "is not allowed in read-only mode") {
					t.Errorf("bd bdp call %s: exit %d (%v), stderr %q; want the read-only refusal", op, code, err, stderr)
				}
			}
			c, err := dialCallerFor(bdpCallCmd)
			if err != nil {
				t.Fatal(err)
			}
			c.mode = "raw"
			b, _ := bindingNamed("asbuilt")
			stderr := captureStderr(t, func() {
				err = executeAsbuiltTree(buildBindingTree(b, fixture, c.run), []string{"createIssue"})
			})
			if code, _ := exitCodeFromError(err); code != 1 || !strings.Contains(stderr, "is not allowed in read-only mode") {
				t.Errorf("bd asbuilt createIssue: exit %d (%v), stderr %q; want the read-only refusal", code, err, stderr)
			}
			if sent := svc.take(); len(sent) != 0 {
				t.Fatalf("the service got %q; a read-only refusal sends nothing", sent)
			}

			// What bd knows only reads still runs.
			_ = captureStdout(t, func() error {
				if err := runCallCommand(bdpCallCmd, []string{"sys/packages/asbuilt/getIssue"}); err != nil {
					t.Errorf("bd bdp call getIssue: %v", err)
				}
				if err := runCallCommand(bdpCallCmd, []string{"/sys/packages/stdlib/reflect"}); err != nil {
					t.Errorf("bd bdp call reflect: %v", err)
				}
				if err := executeAsbuiltTree(buildBindingTree(b, fixture, c.run), []string{"getIssue", "bd-1"}); err != nil {
					t.Errorf("bd asbuilt getIssue: %v", err)
				}
				return nil
			})
			want := []string{"POST /sys/packages/asbuilt/getIssue/-/call", "POST /sys/packages/stdlib/reflect/-/call", "POST /sys/packages/asbuilt/getIssue/-/call"}
			if sent := svc.take(); strings.Join(sent, "|") != strings.Join(want, "|") {
				t.Errorf("reads sent %q, want %q", sent, want)
			}
		})
	}
}

// TestAsbuiltTreeTakesReadonly: bd asbuilt and bd stdlib take their
// arguments raw, so bd's --readonly after the binding reaches the built
// tree; it parses it as bd would and refuses a write there.
func TestAsbuiltTreeTakesReadonly(t *testing.T) {
	svc := newBDPStandIn(t)
	old := readonlyMode
	t.Cleanup(func() { readonlyMode = old })
	readonlyMode = false
	conn, serverURL, err := dialBDPScope(svc.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := &caller{conn: conn, serverURL: serverURL, mode: "raw"}
	b, _ := bindingNamed("asbuilt")
	stderr := captureStderr(t, func() {
		err = executeAsbuiltTree(buildBindingTree(b, asbuiltFixture(t), c.run), []string{"--readonly", "createIssue"})
	})
	if code, _ := exitCodeFromError(err); code != 1 || !strings.Contains(stderr, "is not allowed in read-only mode") || !readonlyMode {
		t.Errorf("bd asbuilt --readonly createIssue: exit %d (%v), readonly %v, stderr %q; want the read-only refusal", code, err, readonlyMode, stderr)
	}
	if sent := svc.take(); len(sent) != 0 {
		t.Fatalf("the service got %q; a read-only refusal sends nothing", sent)
	}
}
