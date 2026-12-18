package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/storage/issueops"
)

// modelEnvVar names the environment variable a harness sets to say which
// model is running the command. Its value is recorded as written, so it should
// be the model identifier as the vendor spells it, never a tier or a nickname.
const modelEnvVar = "BEADS_MODEL"

// journalProvenanceFor resolves the model and the session that every events
// journal row written by cmd's invocation records (issueops.JournalProvenance).
//
// The model is BEADS_MODEL. bd cannot discover it: no harness exports the
// serving model under a name bd could rely on, so the harness that knows it
// says so.
//
// The session is resolved by the rule closed_by_session follows, so that a
// close records one session in both places: the --session flag of the
// commands that have one (close and update), then CLAUDE_SESSION_ID, then
// CLAUDE_CODE_SESSION_ID (sessionEnvVars). The two differ only in what is
// stored: the journal trims the value and cuts it to 255 characters
// (issueops.WithJournalProvenance), and closed_by_session keeps it as given.
//
// Either is "" when nothing names it, which the journal stores as "" and the
// record omits.
func journalProvenanceFor(cmd *cobra.Command) issueops.JournalProvenance {
	session, _ := ambientSession()
	if cmd != nil {
		if flag := cmd.Flags().Lookup("session"); flag != nil && flag.Value.String() != "" {
			session = flag.Value.String()
		}
	}
	return issueops.JournalProvenance{
		ModelID:   os.Getenv(modelEnvVar),
		SessionID: session,
	}
}
