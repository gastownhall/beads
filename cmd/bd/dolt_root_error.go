package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// renderDoltRootError renders an embedded open refused because Dolt cannot
// load its global configuration (GH#8819), and reports whether err carried
// one. Text mode prints the one-line refusal and its remedy on stderr;
// --json writes {error, hint, dolt_root_source, dolt_root} on stderr, like
// the other typed open refusals.
func renderDoltRootError(err error) bool {
	var rootErr *embeddeddolt.DoltRootError
	if !errors.As(err, &rootErr) {
		return false
	}
	if jsonOutput {
		handleDoltRootErrorJSON(rootErr)
	} else {
		fmt.Fprintf(os.Stderr, "Error: %s\n", remedy.PrintedText(rootErr.Error())) //nolint:gosec // G705: stderr, not a browser context
	}
	return true
}

// doltRootSourceName is the JSON spelling of a DoltRootError's Source: the
// variable name, or "account_home" when HOME was unset.
func doltRootSourceName(e *embeddeddolt.DoltRootError) string {
	if e.Source == embeddeddolt.DoltRootSourceAccount {
		return "account_home"
	}
	return e.Source
}

func handleDoltRootErrorJSON(e *embeddeddolt.DoltRootError) {
	outer := buildJSONError(e.Error(), e.Hint())
	if m, ok := outer.(map[string]interface{}); ok {
		if inner, ok := m["data"].(map[string]interface{}); ok {
			m = inner
		}
		m["dolt_root_source"] = doltRootSourceName(e)
		m["dolt_root"] = e.Path
	}
	encoder := json.NewEncoder(os.Stderr)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(outer)
}
