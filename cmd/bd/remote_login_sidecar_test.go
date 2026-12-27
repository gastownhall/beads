//go:build cgo

package main

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// TestRemoteLoginRefusesASidecarCAInsideTheWorkspace: bd remote login without
// a NAME logs in to the directory's connection (named here by its URL, as
// token input must), whose http_target.json a repository can ship. A ca_file
// there that reaches the workspace or its repository, in every spelling of
// #8854's table, is refused before the token is read: the service sees no
// request, so no Authorization. The user's own CA outside the workspace
// works, and BEADS_HTTP_CA_FILE takes over from a refused ca_file, as on
// every other command's dial.
func TestRemoteLoginRefusesASidecarCAInsideTheWorkspace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the table includes /proc and /dev spellings")
	}
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	const token = "canary-sidecar-login-token"
	var requests, authorized atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			authorized.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"sidecar-project"}`)
	}))
	defer srv.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	private := func() string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	writeCA := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, caPEM, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	home := private()
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(repo, "sub")
	beadsDir := filepath.Join(workspace, ".beads")
	inWorkspace := filepath.Join(beadsDir, "ca.pem")
	writeCA(inWorkspace)
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inRepo := filepath.Join(repo, "certs", "ca.pem")
	writeCA(inRepo)
	linkToRepo := filepath.Join(private(), "ca.pem")
	if err := os.Symlink(inRepo, linkToRepo); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(private(), "certs")
	if err := os.Symlink(filepath.Join(repo, "certs"), linkedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-bd-test-dir", filepath.Join(beadsDir, "dangle")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(private(), "ca.pem")
	writeCA(outside)

	base := srv.URL + "/team"
	sidecar := func(caFile string) {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"url": base, "api": "v0", "ca_file": caFile})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "http_target.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "BEADS_HTTP_CA_FILE=", "BD_TOKEN_SIDECAR=" + token}
	login := func(extra ...string) (string, error) {
		t.Helper()
		requests.Store(0)
		authorized.Store(0)
		c := exec.CommandContext(t.Context(), bin, "remote", "login", base, "--token-env", "BD_TOKEN_SIDECAR")
		c.Dir = workspace
		c.Env = append(append(os.Environ(), env...), extra...)
		out, err := c.CombinedOutput()
		if strings.Contains(string(out), token) {
			t.Fatalf("the token appeared in the output: %s", out)
		}
		return string(out), err
	}

	for _, caFile := range []string{
		"/proc/self/cwd/.beads/ca.pem",
		"/dev/stdin",
		inWorkspace,
		inRepo,
		linkToRepo,
		filepath.Join(linkedDir, "ca.pem"),
		repo + "/missing/../sub/.beads/ca.pem",
		beadsDir + "/dangle/../ca.pem",
		beadsDir + "/./ca.pem",
		beadsDir + "//ca.pem",
		inWorkspace + " ",
		inWorkspace + "\n",
		inWorkspace + "\t",
	} {
		sidecar(caFile)
		out, err := login()
		if err == nil {
			t.Errorf("login trusted sidecar ca_file %q: %s", caFile, out)
		}
		if authorized.Load() != 0 || requests.Load() != 0 {
			t.Errorf("sidecar ca_file %q: the service saw %d requests, %d with Authorization", caFile, requests.Load(), authorized.Load())
		}
	}

	host := strings.TrimPrefix(srv.URL, "https://")
	sidecar(inWorkspace)
	if out, err := login("BEADS_HTTP_CA_FILE=" + host + "=" + outside); err != nil || authorized.Load() == 0 {
		t.Fatalf("BEADS_HTTP_CA_FILE did not take over from a refused sidecar ca_file: %v %s", err, out)
	}
	sidecar(outside)
	if out, err := login(); err != nil || authorized.Load() == 0 {
		t.Fatalf("login with the user's own CA outside the workspace: %v %s", err, out)
	}
}
