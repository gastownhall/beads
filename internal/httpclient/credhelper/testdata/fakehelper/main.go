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
//	          get-only: answer unsupported_action to login and logout, as a
//	          helper that implements only get does; get as counter
//	          onboard: the new-endpoint login extension. The request's
//	          onboarding account must be alpha or beta (and config has no
//	          account); every reply echoes resource and the onboarding
//	          account, and dir/fault holds <stage>-missing or -wrong (the
//	          resource echo), <stage>-noack or -wrongack (the account echo),
//	          or unsupported (login answers unsupported_action), where stage
//	          is get, login, logout or refresh
//	sleep_ms  how long mode sleep (and delay before any answer) waits
//	grandchild when "1", start a grandchild that holds stdout and sleeps,
//	          writing its pid to dir/grandchild.pid
//	stderr    text written to stderr before answering
//	expires_in the Credential's expires_in (default 3600; "none" omits it)
//	sleep_plain_ms, sleep_refresh_ms  override sleep_ms for a plain get or
//	          a refresh get
//	fail_calls comma-separated run numbers (counted in dir) that exit 1
//	token     the Credential's access_token (default canary-tok-<n>)
//	noecho    when "1", put stdin (a terminal) in raw mode, echo off, before
//	          anything else, as a passphrase prompt does, and never restore it
//	          unless sigint is "restore"
//	sigint    on os.Interrupt: write dir/sigint, then "ignore" (keep
//	          running) or "restore" (restore the terminal and exit 130)
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

type request struct {
	Resource           string            `json:"resource"`
	APIVersion         string            `json:"apiVersion"`
	Action             string            `json:"action"`
	Refresh            bool              `json:"refresh"`
	RefusedTokenSHA256 string            `json:"refused_token_sha256"`
	Config             map[string]string `json:"config"`
	Onboarding         *struct {
		Account string `json:"account"`
	} `json:"onboarding"`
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
	if req.Action != "get" && cfg["mode"] == "get-only" {
		answerError("unsupported_action", "get only")
		os.Exit(1)
	}
	n := record(cfg["dir"], raw)
	if cfg["mode"] == "onboard" {
		if req.Onboarding == nil || cfg["account"] != "" || req.Onboarding.Account != cfg["alpha"] && req.Onboarding.Account != cfg["beta"] {
			answerError("invalid_request", "account")
			os.Exit(1)
		}
		fault, _ := os.ReadFile(filepath.Join(cfg["dir"], "fault"))
		stage := req.Action
		if req.Refresh {
			stage = "refresh"
		}
		if string(fault) == "unsupported" && stage == "login" {
			answerError("unsupported_action", "unsupported")
			os.Exit(1)
		}
		out := map[string]any{"apiVersion": req.APIVersion, "kind": "Status", "resource": req.Resource, "onboarding": map[string]string{"account": req.Onboarding.Account}}
		if req.Action == "get" {
			out["kind"] = "Credential"
			out["access_token"] = "canary-" + req.Onboarding.Account
			if req.Refresh {
				out["access_token"] = "canary-replacement"
			}
		}
		switch string(fault) {
		case stage + "-missing":
			delete(out, "resource")
		case stage + "-wrong":
			out["resource"] = req.Resource + "/"
		case stage + "-noack":
			delete(out, "onboarding")
		case stage + "-wrongack":
			out["onboarding"] = map[string]string{"account": "bd-other"}
		}
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			os.Exit(1)
		}
		return
	}
	if _, err := os.Stat(filepath.Join(cfg["dir"], "pause-"+req.Action)); cfg["dir"] != "" && err == nil {
		time.Sleep(time.Minute)
	}
	if cfg["mode"] == "stateful" {
		file := filepath.Join(cfg["dir"], "session")
		if req.Action == "login" {
			value := cfg["token"]
			if _, err := os.Stat(file); err == nil {
				value = "canary-overwritten"
			}
			if os.WriteFile(file, []byte(value), 0600) != nil {
				os.Exit(1)
			}
		} else if req.Action == "logout" {
			if os.Remove(file) != nil {
				os.Exit(1)
			}
		} else {
			data, err := os.ReadFile(file)
			if err != nil {
				answerError("interaction_required", "sign in")
				os.Exit(1)
			}
			cfg["token"] = string(data)
		}
		cfg["mode"] = "session"
	}
	if cfg["short_refresh"] == "1" {
		cfg["token"] = "canary-tok-1"
		if req.Refresh {
			cfg["token"] = "canary-tok-2"
			cfg["expires_in"] = "5"
		}
	}
	if req.Action != "get" && cfg["mode"] == "session" {
		fmt.Fprintln(os.Stdout, `{"apiVersion":"beads.credential/v1","kind":"Status"}`)
		return
	}
	if s := cfg["stderr"]; s != "" {
		fmt.Fprint(os.Stderr, strings.ReplaceAll(s, `\x1b`, "\x1b"))
	}
	if cfg["noecho"] == "1" {
		if st, err := term.MakeRaw(int(os.Stdin.Fd())); err == nil {
			onInterrupt(cfg, func() { _ = term.Restore(int(os.Stdin.Fd()), st) })
		}
	} else if cfg["sigint"] != "" {
		onInterrupt(cfg, func() {})
	}
	if cfg["grandchild"] == "1" {
		gc := exec.Command(os.Args[0], "grandchild", "60000")
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err == nil && cfg["dir"] != "" {
			tmp := filepath.Join(cfg["dir"], "tmp-grandchild.pid")
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
			_ = os.Rename(tmp, filepath.Join(cfg["dir"], "grandchild.pid"))
		}
	}
	sleep := cfg["sleep_ms"]
	if req.Refresh && cfg["sleep_refresh_ms"] != "" {
		sleep = cfg["sleep_refresh_ms"]
	} else if !req.Refresh && cfg["sleep_plain_ms"] != "" {
		sleep = cfg["sleep_plain_ms"]
	}
	if ms, _ := strconv.Atoi(sleep); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	for _, c := range strings.Split(cfg["fail_calls"], ",") {
		if c != "" && c == strconv.Itoa(n) {
			fmt.Fprintln(os.Stderr, "failing call", n)
			os.Exit(1)
		}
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
	case "get-only":
		if req.Action == "login" || req.Action == "logout" {
			answerError("unsupported_action", "this helper implements only get")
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
	cred := map[string]any{
		"apiVersion":   req.APIVersion,
		"kind":         "Credential",
		"access_token": token(cfg, n),
		"expires_in":   3600,
		"subject":      "user@example.com",
	}
	if v, err := strconv.Atoi(cfg["expires_in"]); err == nil {
		cred["expires_in"] = v
	} else if cfg["expires_in"] == "none" {
		delete(cred, "expires_in")
	}
	b, _ := json.Marshal(cred)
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
		"pgid":    processGroup(),
		"stdin":   stdinTarget(),
	}
	b, _ := json.Marshal(rec)
	name := fmt.Sprintf("call-%d-%d.json", time.Now().UnixNano(), os.Getpid())
	// Written aside and renamed, so a test never reads a half-written record.
	tmp := filepath.Join(dir, "tmp-"+name)
	_ = os.WriteFile(tmp, b, 0o600)
	_ = os.Rename(tmp, filepath.Join(dir, name))
	matches, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	return len(matches)
}

// onInterrupt handles os.Interrupt per the sigint key, recording it in
// dir/sigint.
func onInterrupt(cfg map[string]string, restore func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	go func() {
		for range ch {
			if d := cfg["dir"]; d != "" {
				_ = os.WriteFile(filepath.Join(d, "sigint"), []byte("1"), 0o600)
			}
			if cfg["sigint"] == "restore" {
				restore()
				os.Exit(130)
			}
		}
	}()
}
