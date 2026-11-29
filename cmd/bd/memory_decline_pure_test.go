// Pure-Go tests for the `bd remember` decline pattern (memories.decline-pattern
// and memories.decline-reason). No cgo / Dolt dependency, so this file carries
// no build tag, like memory_budget_pure_test.go.
//
// The whole decision lives in one pure function (rememberDeclineVerdict), so
// every branch is pinned here without a database. The end-to-end plumbing (the
// config keys, the stderr routing, the nonzero exit and the store left
// untouched) is pinned against a real store by TestEmbeddedMemoryDeclinePattern
// in memory_embedded_test.go.

package main

import (
	"strings"
	"testing"
)

const declineTestReason = "Write the rule as a plain imperative with its reason."

// TestRememberDeclineVerdictOffIsSilent: with no pattern set nothing is
// refused and nothing is printed, whatever the content, the reason or --force.
func TestRememberDeclineVerdictOffIsSilent(t *testing.T) {
	for _, reason := range []string{"", declineTestReason} {
		for _, force := range []bool{false, true} {
			line, refuse, _ := rememberDeclineVerdict("", reason, "You MUST do this and NEVER that", force)
			if refuse || line != "" {
				t.Fatalf("reason=%q force=%v: an unset pattern must be silent, got refuse=%v line=%q", reason, force, refuse, line)
			}
		}
	}
}

// TestRememberDeclineVerdictNoMatchIsSilent: a set pattern that the content
// does not match says nothing. The second content differs from a match only in
// case, which pins that the match is made with case as written.
func TestRememberDeclineVerdictNoMatchIsSilent(t *testing.T) {
	for _, content := range []string{"run the tests before a push", "you must never skip the tests"} {
		for _, force := range []bool{false, true} {
			line, refuse, _ := rememberDeclineVerdict(`\b(MUST|NEVER)\b`, declineTestReason, content, force)
			if refuse || line != "" {
				t.Fatalf("content=%q force=%v: no match must be silent, got refuse=%v line=%q", content, force, refuse, line)
			}
		}
	}
}

// TestRememberDeclineVerdictMatchRefuses pins the refusal sentence: the
// distinct matches in the order they first occur, then the workspace's
// sentence.
func TestRememberDeclineVerdictMatchRefuses(t *testing.T) {
	line, refuse, broken := rememberDeclineVerdict(`\b(MUST|NEVER)\b`, declineTestReason, "You MUST test; NEVER skip, and MUST push", false)
	if !refuse || broken {
		t.Fatalf("a match with no --force must refuse as a match, got refuse=%v broken=%v line %q", refuse, broken, line)
	}
	want := `bd remember: declined: the note matches memories.decline-pattern at "MUST", "NEVER". ` + declineTestReason
	if line != want {
		t.Errorf("line = %q\nwant   %q", line, want)
	}
	if hint := memoryDeclineHint(broken, false); hint != "reword the note, or pass --force" {
		t.Errorf("hint = %q, want the two ways out of a match", hint)
	}
}

// TestRememberDeclineVerdictIgnoresEmptyMatches: an empty match declines
// nothing, so a pattern that can match the empty string (a stray trailing
// "|", an optional group, a bare flag group or anchor) leaves a note that has
// no real match alone instead of declining it at "", and quotes only the text
// it matches.
func TestRememberDeclineVerdictIgnoresEmptyMatches(t *testing.T) {
	for _, pattern := range []string{`MUST|NEVER|`, `(MUST)?`, `(?i)`, `\b`, `^`} {
		for _, force := range []bool{false, true} {
			line, refuse, _ := rememberDeclineVerdict(pattern, declineTestReason, "run the tests before a push", force)
			if refuse || line != "" {
				t.Errorf("pattern=%q force=%v: an empty match must be silent, got refuse=%v line=%q", pattern, force, refuse, line)
			}
		}
	}
	line, refuse, _ := rememberDeclineVerdict(`MUST|NEVER|`, "", "You MUST", false)
	want := `bd remember: declined: the note matches memories.decline-pattern at "MUST"`
	if !refuse || line != want {
		t.Errorf("refuse=%v line = %q, want refuse=true and %q", refuse, line, want)
	}
}

// TestRememberDeclineVerdictNoReason: the reason is optional, and without it
// the sentence ends at the matches.
func TestRememberDeclineVerdictNoReason(t *testing.T) {
	line, refuse, _ := rememberDeclineVerdict(`TODO`, "", "TODO: write this up", false)
	want := `bd remember: declined: the note matches memories.decline-pattern at "TODO"`
	if !refuse || line != want {
		t.Errorf("refuse=%v line = %q, want refuse=true and %q", refuse, line, want)
	}
}

// TestRememberDeclineVerdictCapsTheMatchesShown: seven distinct matches are
// reported as five and a count, so the line stays one short line.
func TestRememberDeclineVerdictCapsTheMatchesShown(t *testing.T) {
	line, refuse, _ := rememberDeclineVerdict(`[A-Z]{2}`, "", "AA BB CC DD EE FF GG AA", false)
	want := `bd remember: declined: the note matches memories.decline-pattern at "AA", "BB", "CC", "DD", "EE" and 2 more`
	if !refuse || line != want {
		t.Errorf("refuse=%v line = %q, want refuse=true and %q", refuse, line, want)
	}
}

// TestRememberDeclineVerdictForceWrites: --force lets a matching note through
// and still says what matched. The reason is left off, because nothing was
// declined.
func TestRememberDeclineVerdictForceWrites(t *testing.T) {
	line, refuse, _ := rememberDeclineVerdict(`\b(MUST|NEVER)\b`, declineTestReason, "You MUST test", true)
	if refuse {
		t.Fatalf("--force must not refuse, got line %q", line)
	}
	want := `bd remember: the note matches memories.decline-pattern at "MUST" — stored anyway (--force)`
	if line != want {
		t.Errorf("line = %q\nwant   %q", line, want)
	}
}

// TestRememberDeclineVerdictBrokenPattern: a pattern that does not compile
// refuses every write, matching or not, and names the setting; --force stores
// and still says the pattern is broken. No rewording gets past a broken
// pattern, so its hint names where the pattern is set: the environment
// variable when it came from there, else the config key.
func TestRememberDeclineVerdictBrokenPattern(t *testing.T) {
	line, refuse, broken := rememberDeclineVerdict(`([`, declineTestReason, "an ordinary note", false)
	if !refuse || !broken {
		t.Fatalf("a broken pattern must refuse as broken, got refuse=%v broken=%v line %q", refuse, broken, line)
	}
	if !strings.HasPrefix(line, "bd remember: memories.decline-pattern does not compile (") || !strings.HasSuffix(line, "— refused, because the note cannot be checked") {
		t.Errorf("line = %q, want the does-not-compile refusal", line)
	}
	if hint, want := memoryDeclineHint(broken, true), "fix or unset BD_MEMORIES_DECLINE_PATTERN, or pass --force"; hint != want {
		t.Errorf("hint from the environment = %q, want %q", hint, want)
	}
	if hint, want := memoryDeclineHint(broken, false), "fix it with bd config set memories.decline-pattern <pattern>, remove it with bd config unset memories.decline-pattern, or pass --force"; hint != want {
		t.Errorf("hint from config = %q, want %q", hint, want)
	}
	line, refuse, broken = rememberDeclineVerdict(`([`, declineTestReason, "an ordinary note", true)
	if refuse || !broken {
		t.Fatalf("--force must store under a broken pattern, got refuse=%v broken=%v line %q", refuse, broken, line)
	}
	if !strings.HasPrefix(line, "bd remember: memories.decline-pattern does not compile (") || !strings.HasSuffix(line, "— stored anyway (--force)") {
		t.Errorf("line = %q, want the does-not-compile report", line)
	}
}

// TestMemoryDeclineSettingsReadConfig pins the two config reads and that the
// reason is trimmed, so a reason of spaces adds nothing to the sentence.
func TestMemoryDeclineSettingsReadConfig(t *testing.T) {
	orig := memoryConfigString
	t.Cleanup(func() { memoryConfigString = orig })

	values := map[string]string{}
	memoryConfigString = func(key string) string { return values[key] }

	if pattern, reason := memoryDeclineSettings(); pattern != "" || reason != "" {
		t.Fatalf("unset settings = %q, %q, want both empty", pattern, reason)
	}
	values["memories.decline-pattern"] = `\bMUST\b`
	values["memories.decline-reason"] = "  " + declineTestReason + " \n"
	pattern, reason := memoryDeclineSettings()
	if pattern != `\bMUST\b` {
		t.Errorf("pattern = %q, want it as written", pattern)
	}
	if reason != declineTestReason {
		t.Errorf("reason = %q, want it trimmed to %q", reason, declineTestReason)
	}
}
