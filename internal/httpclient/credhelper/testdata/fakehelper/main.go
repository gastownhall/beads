// Command bd-credential-fake is a test double for a beads.credential/v1
// helper. It is driven entirely by the request's config object (the
// credentials file's helper.<key> entries), so a test configures it exactly
// as a user configures a real helper.
//
// Config keys:
//
//	dir       a directory; every run writes one call-*.json there recording
//	          its argv, request, environment and pid
//	fixture   a file whose bytes are written to stdout verbatim
//	exit      the exit status (default 0)
//	mode      counter: answer a Credential whose access_token is
//	          canary-tok-<n>, n the number of runs recorded in dir
//	          sleep: sleep for sleep_ms before answering
//	          flood-stdout: write stdout_bytes bytes to stdout
//	          flood-stderr: write stderr_bytes bytes to stderr, then answer
//	          as counter
//	          versions: answer unsupported_version unless the request's
//	          apiVersion is in speaks (comma separated), else as counter
//	          login: answer a Status for login/logout (reading one line
//	          from stdin first when stdin_line is set)
//	sleep_ms  how long mode sleep (and delay before any answer) waits
//	grandchild when "1", start a grandchild that holds stdout and sleeps,
//	          writing its pid to dir/grandchild.pid
//	stderr    text written to stderr before answering
//	expires_in the Credential's expires_in (default 3600)
//	token     the Credential's access_token (default canary-tok-<n>)
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type request struct {
	APIVersion         string            `json:"apiVersion"`
	Action             string            `json:"action"`
	Refresh            bool              `json:"refresh"`
	RefusedTokenSHA256 string            `json:"refused_token_sha256"`
	Config             map[string]string `json:"config"`
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "grandchild" {
		d, _ := strconv.Atoi(os.Args[2])
		time.Sleep(time.Duration(d) * time.Millisecond)
		return
	}
	raw := os.Getenv("BEADS_CREDENTIAL_REQUEST")
	if len(os.Args) != 2 || raw == "" {
		answerError("invalid_request", "no request")
		os.Exit(1)
	}
	var req request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		answerError("invalid_request", "bad request")
		os.Exit(1)
	}
	cfg := req.Config
	n := record(cfg["dir"], raw)
	if s := cfg["stderr"]; s != "" {
		fmt.Fprint(os.Stderr, strings.ReplaceAll(s, `\x1b`, "\x1b"))
	}
	if cfg["grandchild"] == "1" {
		gc := exec.Command(os.Args[0], "grandchild", "60000")
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err == nil && cfg["dir"] != "" {
			_ = os.WriteFile(filepath.Join(cfg["dir"], "grandchild.pid"), []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
		}
	}
	if ms, _ := strconv.Atoi(cfg["sleep_ms"]); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	if path := cfg["fixture"]; path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fixture:", err)
			os.Exit(2)
		}
		_, _ = os.Stdout.Write(b)
		exit(cfg)
	}
	switch cfg["mode"] {
	case "flood-stdout":
		size, _ := strconv.Atoi(cfg["stdout_bytes"])
		_, _ = os.Stdout.Write([]byte(strings.Repeat(" ", size)))
		exit(cfg)
	case "flood-stderr":
		size, _ := strconv.Atoi(cfg["stderr_bytes"])
		_, _ = os.Stderr.Write([]byte(strings.Repeat("e", size)))
	case "versions":
		speaks := strings.Split(cfg["speaks"], ",")
		ok := false
		for _, v := range speaks {
			ok = ok || v == req.APIVersion
		}
		if !ok {
			b, _ := json.Marshal(map[string]any{"apiVersion": speaks[0], "kind": "CredentialError", "error": "unsupported_version", "supported": speaks})
			_, _ = os.Stdout.Write(b)
			os.Exit(1)
		}
	case "login":
		if cfg["stdin_line"] != "" {
			var line string
			_, _ = fmt.Fscanln(os.Stdin, &line)
		}
		b, _ := json.Marshal(map[string]any{"apiVersion": req.APIVersion, "kind": "Status", "subject": "user@example.com"})
		_, _ = os.Stdout.Write(b)
		exit(cfg)
	}
	expiresIn := 3600
	if v, err := strconv.Atoi(cfg["expires_in"]); err == nil {
		expiresIn = v
	}
	b, _ := json.Marshal(map[string]any{
		"apiVersion":   req.APIVersion,
		"kind":         "Credential",
		"access_token": token(cfg, n),
		"expires_in":   expiresIn,
		"subject":      "user@example.com",
	})
	_, _ = os.Stdout.Write(append(b, '\n'))
	exit(cfg)
}

// token is the token key's value when set, else canary-tok-<n>.
func token(cfg map[string]string, n int) string {
	if t := cfg["token"]; t != "" {
		return t
	}
	return "canary-tok-" + strconv.Itoa(n)
}

func exit(cfg map[string]string) {
	code, _ := strconv.Atoi(cfg["exit"])
	os.Exit(code)
}

func answerError(code, desc string) {
	b, _ := json.Marshal(map[string]any{"apiVersion": "beads.credential/v1", "kind": "CredentialError", "error": code, "error_description": desc})
	_, _ = os.Stdout.Write(b)
}

// record writes one call file and returns how many calls dir now holds.
func record(dir, raw string) int {
	if dir == "" {
		return 0
	}
	rec := map[string]any{
		"argv":    os.Args[1:],
		"request": json.RawMessage(raw),
		"env":     os.Environ(),
		"pid":     os.Getpid(),
	}
	b, _ := json.Marshal(rec)
	name := fmt.Sprintf("call-%d-%d.json", time.Now().UnixNano(), os.Getpid())
	_ = os.WriteFile(filepath.Join(dir, name), b, 0o600)
	matches, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	return len(matches)
}
