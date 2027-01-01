package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func stubAntigravityHookPrime(t *testing.T, fn func(dir string) (string, error)) {
	t.Helper()
	orig := antigravityHookExecPrime
	antigravityHookExecPrime = func(_ context.Context, dir string) (string, error) { return fn(dir) }
	t.Cleanup(func() { antigravityHookExecPrime = orig })
}

func TestAntigravityHookSessionStartInjectsPrime(t *testing.T) {
	var gotDir string
	stubAntigravityHookPrime(t, func(dir string) (string, error) {
		gotDir = dir
		return "BEADS PRIME\nbd ready --json\n", nil
	})

	var out bytes.Buffer
	input := `{"conversationId":"c1","hookEventName":"SessionStart","cwd":"/repo/work","workspacePaths":["/repo"]}`
	if err := runAntigravityHook(context.Background(), antigravityHookSessionStart, strings.NewReader(input), &out); err != nil {
		t.Fatalf("runAntigravityHook: %v", err)
	}
	if gotDir != "/repo/work" {
		t.Fatalf("expected prime workDir /repo/work, got %q", gotDir)
	}

	var got antigravityHookResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("parse output: %v\n%s", err, out.String())
	}
	if len(got.InjectSteps) != 1 || got.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 systemMessage injectStep, got %#v", got)
	}
	msg := got.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "bd ready --json") {
		t.Fatalf("expected prime output in systemMessage, got %q", msg)
	}
	if strings.HasSuffix(msg, "\n") {
		t.Fatalf("expected trailing newline trimmed, got %q", msg)
	}
}

func TestAntigravityHookFallsBackToWorkspacePath(t *testing.T) {
	var gotDir string
	stubAntigravityHookPrime(t, func(dir string) (string, error) {
		gotDir = dir
		return "BEADS CONTEXT", nil
	})

	var out bytes.Buffer
	input := `{"conversationId":"c2","hookEventName":"SessionStart","workspacePaths":["/ws/project"]}`
	if err := runAntigravityHook(context.Background(), antigravityHookSessionStart, strings.NewReader(input), &out); err != nil {
		t.Fatalf("runAntigravityHook: %v", err)
	}
	if gotDir != "/ws/project" {
		t.Fatalf("expected fallback workDir /ws/project, got %q", gotDir)
	}
}

func TestAntigravityHookEmptyPrimeReturnsNoop(t *testing.T) {
	stubAntigravityHookPrime(t, func(_ string) (string, error) { return "", nil })

	var out bytes.Buffer
	input := `{"conversationId":"c3","hookEventName":"SessionStart","cwd":"/non-beads"}`
	if err := runAntigravityHook(context.Background(), antigravityHookSessionStart, strings.NewReader(input), &out); err != nil {
		t.Fatalf("runAntigravityHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected {} no-op when prime is empty, got %q", out.String())
	}
}

func TestAntigravityHookPrimeErrorReturnsNoop(t *testing.T) {
	stubAntigravityHookPrime(t, func(_ string) (string, error) {
		return "", errors.New("workspace unavailable")
	})

	var out bytes.Buffer
	input := `{"conversationId":"c4","hookEventName":"SessionStart"}`
	if err := runAntigravityHook(context.Background(), antigravityHookSessionStart, strings.NewReader(input), &out); err != nil {
		t.Fatalf("runAntigravityHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected {} no-op on prime error, got %q", out.String())
	}
}

func TestAntigravityHookUnsupportedEventErrors(t *testing.T) {
	var out bytes.Buffer
	err := runAntigravityHook(context.Background(), "UnknownEvent", strings.NewReader(`{}`), &out)
	if err == nil {
		t.Fatal("expected error for unsupported event")
	}
}
