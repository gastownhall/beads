//go:build cgo

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestNoPersonalRemotesTurnsOffAmbientSelection drives the bd binary.
// BD_NO_PERSONAL_REMOTES set to 1, true or yes in the caller's environment
// stops every implicit use of the personal registry and login book:
//   - a directory connection (bd connect NAME);
//   - BD_REMOTE;
//   - the user default, inside a workspace or outside any, where bd then
//     fails as it does with no personal remotes at all;
//   - the URL default login, which bd would otherwise send to a URL a
//     workspace connects to; the ordinary credential ladder applies;
//   - no-NAME bd remote whoami and logout in a bd connect URL workspace,
//     which refuse and leave that login in place; the URL forms still work.
//
// -R NAME and a qualified //NAME/ID still select one. Set in a project
// .beads/.env it does nothing, and unset, empty or false behaves as before.
func TestNoPersonalRemotesTurnsOffAmbientSelection(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	home := t.TempDir()
	// Unset, not empty: a .beads/.env line applies only to a variable the
	// process environment does not set at all.
	inherited := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, noPersonalRemotesEnv+"=") })
	runAs := func(home, dir string, extra []string, args ...string) (string, string, error) {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...) //nolint:gosec // the bd binary under test
		c.Dir = dir
		c.Env = append(append(append(slices.Clone(inherited), userConfigEnv(home)...), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND="), extra...)
		var stdout, stderr strings.Builder
		c.Stdout, c.Stderr = &stdout, &stderr
		err := c.Run()
		return stdout.String(), stderr.String(), err
	}
	run := func(dir string, extra []string, args ...string) (string, string, error) {
		t.Helper()
		return runAs(home, dir, extra, args...)
	}
	// selected is the remote bd context names in dir, and what selected it;
	// "" when it selects none.
	selected := func(dir string, extra ...string) (string, string) {
		t.Helper()
		stdout, _, err := run(dir, extra, "context", "--json")
		if err != nil {
			return "", ""
		}
		var info struct {
			Remote     string `json:"remote"`
			SelectedBy string `json:"selected_by"`
		}
		if json.Unmarshal([]byte(stdout), &info) != nil {
			return "", ""
		}
		return info.Remote, info.SelectedBy
	}
	mustRun := func(dir string, extra []string, args ...string) {
		t.Helper()
		if stdout, stderr, err := run(dir, extra, args...); err != nil {
			t.Fatalf("%q: %v\n%s%s", args, err, stdout, stderr)
		}
	}
	bound, plain := t.TempDir(), t.TempDir()
	mustRun(plain, nil, "remote", "add", "work", "https://work.example.org/team", "--protocol", "v0")
	mustRun(plain, nil, "remote", "add", "home", "https://home.example.org/team", "--protocol", "v0")
	mustRun(bound, nil, "connect", "work")
	off := []string{noPersonalRemotesEnv + "=1"}

	// A directory connection, and the opt-out in every accepted spelling.
	if name, by := selected(bound); name != "work" || !strings.HasPrefix(by, "directory ") {
		t.Fatalf("directory connection: selected %q by %q", name, by)
	}
	for _, value := range []string{"1", "true", "TRUE", "yes", "Yes"} {
		if name, by := selected(bound, noPersonalRemotesEnv+"="+value); name != "" {
			t.Fatalf("%s=%s: the directory connection still selected %q by %q", noPersonalRemotesEnv, value, name, by)
		}
	}
	for _, value := range []string{"0", "false", "no", "on", ""} {
		if name, _ := selected(bound, noPersonalRemotesEnv+"="+value); name != "work" {
			t.Fatalf("%s=%q turned ambient selection off", noPersonalRemotesEnv, value)
		}
	}

	// BD_REMOTE.
	if name, by := selected(plain, "BD_REMOTE=home"); name != "home" || by != "BD_REMOTE" {
		t.Fatalf("BD_REMOTE: selected %q by %q", name, by)
	}
	if name, by := selected(plain, append(off, "BD_REMOTE=home")...); name != "" {
		t.Fatalf("BD_REMOTE was honoured with the opt-out set: %q by %q", name, by)
	}

	// The user default, outside any workspace: with the opt-out, bd fails
	// exactly as it does for a user with no personal remotes.
	mustRun(plain, nil, "remote", "default", "home")
	if name, by := selected(plain); name != "home" || by != "user default" {
		t.Fatalf("user default: selected %q by %q", name, by)
	}
	if name, by := selected(plain, off...); name != "" {
		t.Fatalf("the user default was honoured with the opt-out set: %q by %q", name, by)
	}
	stdout, stderr, err := run(plain, off, "list", "--json")
	wantOut, wantErr, baseline := runAs(t.TempDir(), plain, nil, "list", "--json")
	if err == nil || baseline == nil || exitCode(err) != exitCode(baseline) || stdout != wantOut || stderr != wantErr {
		t.Fatalf("outside a workspace with the opt-out set, bd list = %v\n%s%s\nwant, as with no personal remotes: %v\n%s%s", err, stdout, stderr, baseline, wantOut, wantErr)
	}

	// -R still selects one, over BD_REMOTE and the directory connection.
	if name, by := selected(bound, append(off, "BD_REMOTE=home")...); name != "" {
		t.Fatalf("selected %q by %q with the opt-out set", name, by)
	}
	stdout, stderr, err = run(bound, off, "-R", "home", "context", "--json")
	if err != nil || !strings.Contains(stdout, `"remote": "home"`) || !strings.Contains(stdout, `"selected_by": "--remote"`) {
		t.Fatalf("-R with the opt-out set: %v\n%s%s", err, stdout, stderr)
	}

	// The registry still shows its defaults, and says they select nothing.
	_, stderr, err = run(bound, off, "remote", "list")
	if err != nil || !strings.Contains(stderr, noPersonalRemotesEnv+" is set") {
		t.Fatalf("remote list with the opt-out set: %v\n%s", err, stderr)
	}
	if _, stderr, _ := run(plain, nil, "remote", "list"); strings.Contains(stderr, noPersonalRemotesEnv) {
		t.Fatalf("remote list without the opt-out mentions it:\n%s", stderr)
	}
	_, stderr, err = run(bound, off, "remote", "whoami")
	if err == nil || !strings.Contains(stderr, noPersonalRemotesEnv+" is set") {
		t.Fatalf("remote whoami with the opt-out set: %v\n%s", err, stderr)
	}

	// The URL default: the login bd remote login saved for a bd connect URL
	// directory. bd sends it ahead of the ordinary ladder (BEADS_HTTP_TOKEN
	// here), except with the opt-out.
	var mu sync.Mutex
	var bearers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		bearers = append(bearers, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"ambient-project"}`)
	}))
	defer srv.Close()
	base := srv.URL + "/team"
	connected := t.TempDir()
	mustRun(connected, nil, "connect", base, "--protocol", "v0")
	mustRun(connected, []string{"BD_TOKEN_PERSONAL=canary-personal"}, "remote", "login", base, "--token-env", "BD_TOKEN_PERSONAL")
	sent := func(extra ...string) ([]string, string) {
		t.Helper()
		mu.Lock()
		bearers = nil
		mu.Unlock()
		// The ladder's token, scoped to the server as a sidecar workspace needs.
		ladder := "BEADS_HTTP_TOKEN=" + strings.TrimPrefix(srv.URL, "http://") + "=canary-ladder"
		stdout, stderr, _ := run(connected, append([]string{"BD_TOKEN_PERSONAL=canary-personal", ladder}, extra...), "list", "--json")
		mu.Lock()
		defer mu.Unlock()
		return slices.Compact(slices.Clone(bearers)), stdout + stderr
	}
	if got, out := sent(); len(got) == 0 || slices.ContainsFunc(got, func(h string) bool { return h != "Bearer canary-personal" }) {
		t.Fatalf("without the opt-out the URL default sent %q, want the personal login\n%s", got, out)
	}
	if got, out := sent(off...); len(got) == 0 || slices.ContainsFunc(got, func(h string) bool { return h != "Bearer canary-ladder" }) {
		t.Fatalf("with the opt-out bd sent %q, want BEADS_HTTP_TOKEN and never the personal login\n%s", got, out)
	}

	// No-NAME whoami and logout in that workspace would act on the same
	// personal login: they refuse, and it stays. Its URL still names it.
	signedIn := func() bool {
		t.Helper()
		stdout, stderr, err := run(connected, off, "remote", "whoami", base, "--json")
		if err != nil {
			t.Fatalf("whoami %s with the opt-out set: %v\n%s%s", base, err, stdout, stderr)
		}
		return strings.Contains(stdout, `"loginState": "signedIn"`)
	}
	for _, verb := range []string{"whoami", "logout"} {
		stdout, stderr, err := run(connected, off, "remote", verb)
		if err == nil || !strings.Contains(stderr, "give the connection's URL") || !strings.Contains(stderr, noPersonalRemotesEnv+" is set") {
			t.Fatalf("no-NAME remote %s with the opt-out set: %v\n%s%s", verb, err, stdout, stderr)
		}
		if !signedIn() {
			t.Fatalf("no-NAME remote %s with the opt-out set removed the personal login", verb)
		}
	}

	// A qualified //NAME/ID operand still selects a named remote.
	mustRun(plain, nil, "remote", "add", "served", base, "--protocol", "v0")
	mu.Lock()
	bearers = nil
	mu.Unlock()
	_, _, _ = run(plain, off, "show", "//served/bd-1", "--json")
	mu.Lock()
	reached := len(bearers)
	mu.Unlock()
	if reached == 0 {
		t.Fatal("a qualified //served/bd-1 with the opt-out set never reached the named remote")
	}

	// A project .beads/.env cannot set it.
	ws := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(ws, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".beads", ".env"), []byte(noPersonalRemotesEnv+"=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A workspace bd discovers, so it reads that .env.
	if err := os.WriteFile(filepath.Join(ws, ".beads", "config.yaml"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRun(ws, nil, "connect", "work")
	if name, by := selected(ws); name != "work" || !strings.HasPrefix(by, "directory ") {
		t.Fatalf("a .beads/.env %s turned ambient selection off: selected %q by %q", noPersonalRemotesEnv, name, by)
	}
}
