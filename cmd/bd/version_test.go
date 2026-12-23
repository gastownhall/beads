//go:build cgo

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestVersionEmbeddedDoltNote pins when bd version warns that the dolt CLI on PATH is
// a newer Dolt than the engine linked into bd: only for a strictly newer CLI.
func TestVersionEmbeddedDoltNote(t *testing.T) {
	for _, tc := range []struct {
		name, cli, embedded string
		wantNote            bool
	}{
		{"newer patch", "2.9.1", "2.9.0", true},
		{"newer minor", "2.9.0", "2.6.0", true},
		{"same release", "2.9.0", "2.9.0", false},
		{"older CLI", "2.6.0", "2.9.0", false},
		{"prerelease of the same release", "2.9.0-dev", "2.9.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := doltversion.MustParse(tc.cli)
			note := embeddedDoltNote("/usr/local/bin/dolt", cli, tc.embedded)
			if got := note != ""; got != tc.wantNote {
				t.Fatalf("embeddedDoltNote(CLI %s, embedded %s) = %q; want a note: %v", tc.cli, tc.embedded, note, tc.wantNote)
			}
			if tc.wantNote {
				for _, want := range []string{"/usr/local/bin/dolt", "Dolt " + tc.cli, "Dolt " + tc.embedded + " engine"} {
					if !strings.Contains(note, want) {
						t.Errorf("note %q does not name %q", note, want)
					}
				}
			}
		})
	}
	if note := embeddedDoltNote("/usr/local/bin/dolt", doltversion.Version{}, "2.9.0"); note != "" {
		t.Errorf("unparsed CLI version produced a note: %q", note)
	}
}

func TestVersionCommand(t *testing.T) {
	// Save original stdout
	oldStdout := os.Stdout
	defer func() { os.Stdout = oldStdout }()

	t.Run("plain text version output", func(t *testing.T) {
		// Create a pipe to capture output
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w
		jsonOutput = false

		// Run version command
		if err := versionCmd.RunE(versionCmd, []string{}); err != nil {
			t.Fatalf("versionCmd.RunE: %v", err)
		}

		// Close writer and read output
		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		// Verify output contains version info
		if !strings.Contains(output, "bd version") {
			t.Errorf("Expected output to contain 'bd version', got: %s", output)
		}
		if !strings.Contains(output, Version) {
			t.Errorf("Expected output to contain version %s, got: %s", Version, output)
		}
	})

	t.Run("json version output", func(t *testing.T) {
		// Create a pipe to capture output
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w
		pinJSONOutput(t, true)

		// Run version command
		if err := versionCmd.RunE(versionCmd, []string{}); err != nil {
			t.Fatalf("versionCmd.RunE: %v", err)
		}

		// Close writer and read output
		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		// Parse JSON output
		var result map[string]interface{}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatalf("Failed to parse JSON output: %v", err)
		}

		// Verify JSON contains version and build
		if result["version"] != Version {
			t.Errorf("Expected version %s, got %s", Version, result["version"])
		}
		if result["build"] == "" {
			t.Error("Expected build field to be non-empty")
		}
		// cgo field removed — server-only operation, no CGO bifurcation
		if _, ok := result["cgo"]; ok {
			t.Error("cgo field should no longer be present in version output")
		}
		// The binary's own migration numbers, read from the embedded
		// migration files with no store open.
		for key, want := range map[string]int{
			"latest_schema_migration":         schema.LatestVersion(),
			"latest_ignored_schema_migration": schema.LatestIgnoredVersion(),
		} {
			if want <= 0 {
				t.Fatalf("the schema package reports %d for %s; this binary embeds migrations in both series", want, key)
			}
			got, ok := result[key].(float64)
			if !ok || int(got) != want {
				t.Errorf("%s = %#v, want the number %d", key, result[key], want)
			}
		}
	})

}

func TestResolveCommitHash(t *testing.T) {
	// Save original Commit value
	origCommit := Commit
	defer func() { Commit = origCommit }()

	t.Run("returns ldflag value when set", func(t *testing.T) {
		testCommit := "abc123def456"
		Commit = testCommit
		result := resolveCommitHash()
		if result != testCommit {
			t.Errorf("Expected %q, got %q", testCommit, result)
		}
	})

	t.Run("returns empty string when not set", func(t *testing.T) {
		Commit = ""
		result := resolveCommitHash()
		// Result could be from git or empty - just verify it doesn't panic
		if result == "" || len(result) >= 7 {
			// Either empty or looks like a git hash
			return
		}
		t.Errorf("Unexpected result format: %q", result)
	})
}

func TestResolveBranch(t *testing.T) {
	// Save original Branch value
	origBranch := Branch
	defer func() { Branch = origBranch }()

	t.Run("returns ldflag value when set", func(t *testing.T) {
		testBranch := "main"
		Branch = testBranch
		result := resolveBranch()
		if result != testBranch {
			t.Errorf("Expected %q, got %q", testBranch, result)
		}
	})

	t.Run("returns empty string or git branch when not set", func(t *testing.T) {
		Branch = ""
		result := resolveBranch()
		// Result could be from git or empty - just verify it doesn't panic
		if result == "" || result == "main" || strings.Contains(result, "detached") {
			return
		}
		t.Logf("Got branch: %q", result)
	})
}

func TestVersionOutputWithCommitAndBranch(t *testing.T) {
	// Save original values
	oldStdout := os.Stdout
	origCommit := Commit
	origBranch := Branch
	defer func() {
		os.Stdout = oldStdout
		Commit = origCommit
		Branch = origBranch
	}()

	t.Run("text output includes commit and branch when available", func(t *testing.T) {
		Commit = "7e709405b38c472d8cbc996c7cd26df7e3b438d0"
		Branch = "main"

		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w
		pinJSONOutput(t, false)

		if err := versionCmd.RunE(versionCmd, []string{}); err != nil {
			t.Fatalf("versionCmd.RunE: %v", err)
		}

		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		// Should contain both branch and commit
		if !strings.Contains(output, "main@") {
			t.Errorf("Expected output to contain 'main@', got: %s", output)
		}
		if !strings.Contains(output, "7e70940") { // first 7 chars of commit
			t.Errorf("Expected output to contain commit hash, got: %s", output)
		}
	})

	t.Run("json output includes commit and branch when available", func(t *testing.T) {
		Commit = "7e709405b38c472d8cbc996c7cd26df7e3b438d0"
		Branch = "main"

		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w
		pinJSONOutput(t, true)

		if err := versionCmd.RunE(versionCmd, []string{}); err != nil {
			t.Fatalf("versionCmd.RunE: %v", err)
		}

		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		var result map[string]interface{}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatalf("Failed to parse JSON output: %v", err)
		}

		if result["commit"] != Commit {
			t.Errorf("Expected commit %q, got %q", Commit, result["commit"])
		}
		if result["branch"] != Branch {
			t.Errorf("Expected branch %q, got %q", Branch, result["branch"])
		}
	})
}

func TestVersionFlag(t *testing.T) {
	// Reset global state for test isolation
	ensureCleanGlobalState(t)

	// Ensure cleanup after running cobra commands
	t.Cleanup(func() {
		resetCommandContext()
	})

	// Save original stdout
	oldStdout := os.Stdout
	defer func() { os.Stdout = oldStdout }()

	t.Run("--version flag", func(t *testing.T) {
		// Create a pipe to capture output
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w

		// Set version flag and run root command
		rootCmd.SetArgs([]string{"--version"})
		rootCmd.Execute()

		// Close writer and read output
		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		// Verify output contains version info
		if !strings.Contains(output, "bd version") {
			t.Errorf("Expected output to contain 'bd version', got: %s", output)
		}
		if !strings.Contains(output, Version) {
			t.Errorf("Expected output to contain version %s, got: %s", Version, output)
		}

		// Reset args
		rootCmd.SetArgs(nil)
	})

	t.Run("-v shorthand", func(t *testing.T) {
		// Create a pipe to capture output
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("Failed to create pipe: %v", err)
		}
		os.Stdout = w

		// Set version flag and run root command
		rootCmd.SetArgs([]string{"-v"})
		rootCmd.Execute()

		// Close writer and read output
		w.Close()
		var buf bytes.Buffer
		buf.ReadFrom(r)
		output := buf.String()

		// Verify output contains version info
		if !strings.Contains(output, "bd version") {
			t.Errorf("Expected output to contain 'bd version', got: %s", output)
		}
		if !strings.Contains(output, Version) {
			t.Errorf("Expected output to contain version %s, got: %s", Version, output)
		}

		// Reset args
		rootCmd.SetArgs(nil)
	})
}
