package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/versionedhistory"
)

// configSideEffect describes a hint or warning to show after a config change.
type configSideEffect struct {
	Message string `json:"message"`
	Command string `json:"command,omitempty"` // suggested command to run
}

// checkConfigSetSideEffects returns any hints/warnings for a config key being set.
func checkConfigSetSideEffects(key, value string) []configSideEffect {
	var effects []configSideEffect

	switch {
	case key == "federation.remote":
		effects = append(effects, configSideEffect{
			Message: fmt.Sprintf("To activate, ensure a Dolt remote matches this URL: %s", remedy.PrintedValue(redactRemoteURL(value))),
			Command: "bd dolt remote add origin " + commandArg(redactRemoteURL(value), "<url>"),
		})

	case key == "dolt.shared-server" && strings.EqualFold(value, "true"):
		effects = append(effects, configSideEffect{
			Message: "Shared server mode enabled. Start the server to activate.",
			Command: "bd dolt server start",
		})

	case key == "dolt.shared-server" && !strings.EqualFold(value, "true"):
		effects = append(effects, configSideEffect{
			Message: "Shared server mode disabled. Stop any running server if no longer needed.",
			Command: "bd dolt server stop",
		})

	case key == "dolt.debug" && strings.EqualFold(value, "true"):
		effects = append(effects, configSideEffect{
			Message: "Debug mode will apply on the next Dolt server start (loglevel=debug, --prof cpu).",
			Command: "bd dolt stop && bd dolt start",
		})

	case key == "dolt.debug" && !strings.EqualFold(value, "true"):
		effects = append(effects, configSideEffect{
			Message: "Debug mode disabled. Restart the server to drop --prof and --loglevel=debug.",
			Command: "bd dolt stop && bd dolt start",
		})

	case key == "dolt.memory-limit":
		// Not "bd dolt stop && bd dolt start": a proxied workspace refuses
		// bd dolt start, and every mode restarts the server on the next bd
		// command after a stop, which is when the new limit is read.
		effects = append(effects, configSideEffect{
			Message: "The memory limit applies to the next Dolt server bd starts on this machine; a running server keeps its current limit. Stop it and bd restarts it with the new limit on the next command.",
			Command: "bd dolt stop",
		})

	case key == "routing.mode":
		validModes := map[string]bool{"maintainer": true, "contributor": true, "auto": true, "explicit": true}
		if !validModes[value] {
			effects = append(effects, configSideEffect{
				Message: fmt.Sprintf("Unknown routing mode %q. Valid values: auto, maintainer, contributor, explicit", value),
			})
		}

	case key == "backup.enabled" && strings.EqualFold(value, "true"):
		effects = append(effects, configSideEffect{
			Message: "Backups enabled. Backups run automatically on issue writes.",
		})

	case key == "sync.git-remote":
		effects = append(effects, configSideEffect{
			Message: fmt.Sprintf("Git sync remote set to %q. Ensure this git remote exists.", redactRemoteURL(value)),
			Command: "git remote -v | grep " + commandArg(redactRemoteURL(value), "<remote>"),
		})

	case key == versionedHistorySettingKey && versionedhistory.ValueEnables(value):
		effects = append(effects, configSideEffect{
			Message: "Versioned history now records for this store. The setting replicates on 'bd dolt push' and 'bd dolt pull', so every clone that pulls it records too, and it is safe with a single writer only: keep one writer at a time per store (docs/reference/configuration.md#versioned-issue-history).",
		})
	}

	return effects
}

// checkConfigUnsetSideEffects returns any hints/warnings for a config key being unset.
func checkConfigUnsetSideEffects(key string) []configSideEffect {
	var effects []configSideEffect

	switch key {
	case "federation.remote":
		effects = append(effects, configSideEffect{
			Message: "Federation remote removed from config. The Dolt remote still exists and can be removed manually.",
			Command: "bd dolt remote remove origin",
		})

	case "dolt.shared-server":
		effects = append(effects, configSideEffect{
			Message: "Shared server config removed. Stop any running server if no longer needed.",
			Command: "bd dolt server stop",
		})

	case "dolt.debug":
		effects = append(effects, configSideEffect{
			Message: "Debug config removed. Restart the server to drop --prof and --loglevel=debug.",
			Command: "bd dolt stop && bd dolt start",
		})

	case "dolt.memory-limit":
		effects = append(effects, configSideEffect{
			Message: "Memory limit removed. A running Dolt server keeps its limit; stop it and bd restarts it without one on the next command.",
			Command: "bd dolt stop",
		})

	case "backup.enabled":
		effects = append(effects, configSideEffect{
			Message: "Backup config removed. Automatic backups will no longer run.",
		})
	}

	return effects
}

// printConfigSideEffects displays side-effect hints to stderr (so they don't
// interfere with --json stdout output).
func printConfigSideEffects(effects []configSideEffect) {
	if len(effects) == 0 {
		return
	}

	for _, e := range effects {
		fmt.Fprintf(os.Stderr, "\nHint: %s\n", e.Message)
		if e.Command != "" {
			fmt.Fprintf(os.Stderr, "  → %s\n", e.Command)
		}
	}
}

// commandArg is value as one argument of a command printed for the user to
// paste on this platform, or placeholder with value named escaped after it
// when no quoting passes it on unchanged (remedy.CommandArg).
func commandArg(value, placeholder string) string {
	arg, note := remedy.CommandArg(runtime.GOOS, value, placeholder)
	return arg + note
}
