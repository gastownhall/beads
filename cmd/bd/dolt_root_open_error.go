package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// renderDoltRootOpenError renders the embedded store's refusal when Dolt's
// global root cannot load (GH#8819) and reports whether err carried one.
// The store-open paths reach it through renderTypedOpenError, so every
// front door prints the variable, the path and the remedy instead of the
// "Error 1049: database not found" the engine reports against a healthy
// store in that state.
func renderDoltRootOpenError(err error) bool {
	var rootErr *embeddeddolt.DoltRootError
	if !errors.As(err, &rootErr) {
		return false
	}
	if jsonOutput {
		handleDoltRootJSON(rootErr)
	} else {
		fmt.Fprintf(os.Stderr, "Error: %s\n", remedy.PrintedText(rootErr.Error()))
		fmt.Fprintf(os.Stderr, "Hint: %s\n", remedy.PrintedText(rootErr.Hint()))
	}
	return true
}

// handleDoltRootJSON writes the refusal as a JSON error with the root's
// source and path beside error and hint, so with BD_JSON_ENVELOPE=1 they sit
// inside data, where the envelope puts the error payload
// (docs/reference/json-schema.md).
func handleDoltRootJSON(e *embeddeddolt.DoltRootError) {
	outer := buildJSONError(e.Error(), e.Hint())
	if m, ok := outer.(map[string]interface{}); ok {
		if inner, ok := m["data"].(map[string]interface{}); ok {
			m = inner
		}
		m["dolt_root_source"] = e.Source
		m["dolt_root"] = e.Path
	}
	encoder := json.NewEncoder(os.Stderr)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(outer)
}
