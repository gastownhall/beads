package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Antigravity agent hook event names. These match the keys in Antigravity's
// hooks.json and the camelCase "hookEventName" field sent on stdin.
const (
	antigravityHookSessionStart = "SessionStart"
)

// antigravityHookExecPrime runs `bd prime` in dir (empty = current directory)
// and returns its output. Package variable so tests can stub it cleanly.
var antigravityHookExecPrime = func(ctx context.Context, dir string) (string, error) {
	return runBdPrimeInDir(ctx, dir)
}

// antigravityHookInput captures the camelCase stdin payload Antigravity sends
// to command hooks. Unknown fields are ignored by the decoder.
type antigravityHookInput struct {
	ConversationID string   `json:"conversationId"`
	WorkspacePaths []string `json:"workspacePaths"`
	CWD            string   `json:"cwd"`
	HookEventName  string   `json:"hookEventName"`
}

// antigravitySystemMessageStep matches Antigravity's injectSteps schema:
// {"systemMessage": {"systemMessage": "..."}}.
type antigravitySystemMessageBody struct {
	SystemMessage string `json:"systemMessage"`
}

type antigravityInjectStep struct {
	SystemMessage *antigravitySystemMessageBody `json:"systemMessage,omitempty"`
}

// antigravityHookResponse is the JSON written to stdout. An empty struct
// encodes to "{}", which is Antigravity's fail-open no-op response.
type antigravityHookResponse struct {
	InjectSteps []antigravityInjectStep `json:"injectSteps,omitempty"`
}

var antigravityHookCmd = &cobra.Command{
	Use:    "antigravity-hook <event>",
	Hidden: true,
	Short:  "Run an internal Antigravity agent lifecycle hook",
	Args:   cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAntigravityHook(cmd.Context(), args[0], os.Stdin, os.Stdout)
	},
}

func init() {
	rootCmd.AddCommand(antigravityHookCmd)
}

func runAntigravityHook(ctx context.Context, event string, stdin io.Reader, stdout io.Writer) error {
	var input antigravityHookInput
	if err := json.NewDecoder(stdin).Decode(&input); err != nil && err != io.EOF {
		return err
	}
	if input.HookEventName != "" {
		event = input.HookEventName
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	switch event {
	case antigravityHookSessionStart:
		return antigravityHookHandleSessionStart(ctx, input, stdout)
	default:
		return fmt.Errorf("unsupported Antigravity hook event %q", event)
	}
}

// antigravityHookHandleSessionStart injects `bd prime` output into a new
// Antigravity session via injectSteps.systemMessage. Because Antigravity sets
// a hook's working directory to the directory containing hooks.json (e.g. a
// global plugin folder), we run `bd prime` inside input.CWD (falling back to
// the first workspacePath). Outside a beads workspace or on prime error, it
// returns "{}" so non-beads sessions are never disrupted.
func antigravityHookHandleSessionStart(ctx context.Context, input antigravityHookInput, stdout io.Writer) error {
	workDir := antigravityHookWorkDir(input)

	out, err := antigravityHookExecPrime(ctx, workDir)
	trimmed := strings.TrimRight(out, "\n")
	if err != nil || strings.TrimSpace(trimmed) == "" {
		return json.NewEncoder(stdout).Encode(antigravityHookResponse{})
	}

	resp := antigravityHookResponse{
		InjectSteps: []antigravityInjectStep{
			{
				SystemMessage: &antigravitySystemMessageBody{
					SystemMessage: trimmed,
				},
			},
		},
	}
	return json.NewEncoder(stdout).Encode(resp)
}

func antigravityHookWorkDir(input antigravityHookInput) string {
	if input.CWD != "" {
		return input.CWD
	}
	if len(input.WorkspacePaths) > 0 && input.WorkspacePaths[0] != "" {
		return input.WorkspacePaths[0]
	}
	return ""
}
