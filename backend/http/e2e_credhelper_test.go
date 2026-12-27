package bdhttp_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// credHelperFakeEnv points a Bazel test at the bd-credential-fake go_binary.
const credHelperFakeEnv = "CREDHELPER_FAKE_BIN"

var (
	fakeCredHelperOnce sync.Once
	fakeCredHelperPath string
	fakeCredHelperErr  error
)

// fakeCredHelper returns the absolute path of the beads.credential/v1 test
// double: the runfile under Bazel, else a `go build` of its source.
func fakeCredHelper(t *testing.T) string {
	t.Helper()
	fakeCredHelperOnce.Do(func() {
		if bazeltest.IsBazel() {
			fakeCredHelperPath, fakeCredHelperErr = bazeltest.RunfileEnv(credHelperFakeEnv)
			return
		}
		dir, err := os.MkdirTemp("", "credhelper-fake-e2e")
		if err != nil {
			fakeCredHelperErr = err
			return
		}
		bin := filepath.Join(dir, "bd-credential-fake")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, "./internal/httpclient/credhelper/testdata/fakehelper")
		cmd.Dir = e2eRepoRoot()
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeCredHelperErr = fmt.Errorf("build fake helper: %v\n%s", err, out)
			return
		}
		fakeCredHelperPath = bin
	})
	if fakeCredHelperErr != nil {
		t.Fatal(fakeCredHelperErr)
	}
	return fakeCredHelperPath
}

// startAuthE2EServer is startE2EServer with bearer auth on: the server
// accepts exactly the tokens in tokens.
func startAuthE2EServer(t *testing.T, tokens ...string) string {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte(strings.Join(tokens, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := httpapi.NewTokenFileAuth(tokenFile)
	if err != nil {
		t.Fatalf("token file auth: %v", err)
	}
	ctx := context.Background()
	reference, err := embeddeddolt.Open(ctx, t.TempDir(), e2eDatabase, "main")
	if err != nil {
		t.Fatalf("open the reference store: %v", err)
	}
	t.Cleanup(func() { _ = reference.Close() })
	if err := reference.SetConfig(ctx, "issue_prefix", "e2e"); err != nil {
		t.Fatalf("set the issue prefix: %v", err)
	}
	cfg := e2eServeConfig(t, reference, e2eProjectID, e2eDatabase)
	cfg.Auth = auth
	srv, err := httpapi.Listen(cfg)
	if err != nil {
		t.Fatalf("bind the in-process server: %v", err)
	}
	serveCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the in-process server did not shut down")
		}
	})
	return srv.Addr()
}

// writeHelperCredentials writes a credentials file whose section for addr
// selects method = helper with the fake helper and the given helper.<key>
// entries.
func writeHelperCredentials(t *testing.T, path, addr string, keys map[string]string) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\nmethod = helper\nhelper = %s\n", addr, fakeCredHelper(t))
	for k, v := range keys {
		fmt.Fprintf(&b, "helper.%s = %s\n", k, v)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func helperCalls(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "call-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m)
}

func noTokenInOutput(t *testing.T, what string, r bdResult) {
	t.Helper()
	if strings.Contains(r.stdout, "canary-") || strings.Contains(r.stderr, "canary-") {
		t.Fatalf("%s printed a helper token: stdout=%s stderr=%s", what, r.stdout, r.stderr)
	}
}

// TestE2E_CredentialHelperAuthenticatesBDList drives the real bd against a
// served bd that requires a bearer token, with the token supplied only by a
// `method = helper` credentials-file section running bd-credential-fake.
func TestE2E_CredentialHelperAuthenticatesBDList(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)

	t.Run("token", func(t *testing.T) {
		const token = "canary-e2e-token"
		addr := startAuthE2EServer(t, token)
		workspace := t.TempDir()
		credFile := filepath.Join(t.TempDir(), "credentials")
		calls := t.TempDir()
		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": calls, "token": token})
		env := []string{"BEADS_CREDENTIALS_FILE=" + credFile}

		connect := runBD(t, bin, workspace, env, e2eConnect(addr, "--expect-project-id", e2eProjectID, "--json")...)
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}
		noTokenInOutput(t, "bd connect", connect)
		before := helperCalls(t, calls)
		list := runBD(t, bin, workspace, env, "list", "--json")
		if list.code != 0 {
			t.Fatalf("bd list failed (exit %d): stdout=%s stderr=%s", list.code, list.stdout, list.stderr)
		}
		noTokenInOutput(t, "bd list", list)
		if n := helperCalls(t, calls) - before; n != 1 {
			t.Fatalf("bd list ran the helper %d times, want 1", n)
		}

		// Control: without the section the server refuses bd list.
		if err := os.WriteFile(credFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if refused := runBD(t, bin, workspace, env, "list", "--json"); refused.code == 0 {
			t.Fatalf("bd list succeeded with no credential; the server is not enforcing auth: %s", refused.stdout)
		}
	})

	t.Run("refresh after 401", func(t *testing.T) {
		const accepted = "canary-tok-2"
		addr := startAuthE2EServer(t, accepted)
		workspace := t.TempDir()
		credFile := filepath.Join(t.TempDir(), "credentials")
		env := []string{"BEADS_CREDENTIALS_FILE=" + credFile}

		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": t.TempDir(), "token": accepted})
		connect := runBD(t, bin, workspace, env, e2eConnect(addr, "--expect-project-id", e2eProjectID, "--json")...)
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}

		// Counter mode: the first get answers canary-tok-1, which the server
		// refuses; the refresh get answers canary-tok-2.
		calls := t.TempDir()
		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": calls, "mode": "counter"})
		list := runBD(t, bin, workspace, env, "list", "--json")
		if list.code != 0 {
			t.Fatalf("bd list failed (exit %d): stdout=%s stderr=%s", list.code, list.stdout, list.stderr)
		}
		noTokenInOutput(t, "bd list", list)
		if n := helperCalls(t, calls); n != 2 {
			t.Fatalf("bd list ran the helper %d times, want 2 (get, then one refresh)", n)
		}
	})
}
