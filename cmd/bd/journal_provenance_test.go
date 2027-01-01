package main

import (
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/storage/issueops"
)

// TestJournalProvenanceFor pins where the journal's model and session come
// from, and that the session is resolved by the rule closed_by_session uses,
// so one close never records two different sessions.
func TestJournalProvenanceFor(t *testing.T) {
	withSessionFlag := func(value string) *cobra.Command {
		cmd := &cobra.Command{Use: "close"}
		cmd.Flags().String("session", "", "")
		if value != "" {
			if err := cmd.Flags().Set("session", value); err != nil {
				t.Fatalf("set --session: %v", err)
			}
		}
		return cmd
	}
	plain := func() *cobra.Command { return &cobra.Command{Use: "create"} }

	for _, tc := range []struct {
		name    string
		cmd     *cobra.Command
		model   string // BEADS_MODEL
		own     string // CLAUDE_SESSION_ID
		harness string // CLAUDE_CODE_SESSION_ID
		want    issueops.JournalProvenance
	}{
		{name: "nothing set", cmd: plain()},
		{name: "model alone", cmd: plain(), model: "vendor-model-9",
			want: issueops.JournalProvenance{ModelID: "vendor-model-9"}},
		{name: "harness session alone", cmd: plain(), harness: "harness-session",
			want: issueops.JournalProvenance{SessionID: "harness-session"}},
		{name: "bd's own session name wins over the harness's", cmd: plain(), own: "own-session", harness: "harness-session",
			want: issueops.JournalProvenance{SessionID: "own-session"}},
		{name: "the session flag wins over the environment", cmd: withSessionFlag("flag-session"), model: "vendor-model-9", own: "own-session", harness: "harness-session",
			want: issueops.JournalProvenance{ModelID: "vendor-model-9", SessionID: "flag-session"}},
		{name: "an empty session flag falls back to the environment", cmd: withSessionFlag(""), harness: "harness-session",
			want: issueops.JournalProvenance{SessionID: "harness-session"}},
		{name: "no command", cmd: nil, model: "vendor-model-9", harness: "harness-session",
			want: issueops.JournalProvenance{ModelID: "vendor-model-9", SessionID: "harness-session"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(modelEnvVar, tc.model)
			t.Setenv("CLAUDE_SESSION_ID", tc.own)
			t.Setenv("CLAUDE_CODE_SESSION_ID", tc.harness)
			if got := journalProvenanceFor(tc.cmd); got != tc.want {
				t.Errorf("journalProvenanceFor = %+v, want %+v", got, tc.want)
			}
		})
	}
}
