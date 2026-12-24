package issueops

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
)

// TestEffectiveDefaultLeaseTTL covers the "lease.ttl" / BD_LEASE_TTL override
// and its precedence against WithLeaseTTL and DefaultLeaseTTL.
//
// Mutates global env/viper state via config.Initialize() — cannot run in
// parallel with itself or with other config-mutating tests in this package.
func TestEffectiveDefaultLeaseTTL(t *testing.T) {
	t.Run("unset falls back to the compiled default", func(t *testing.T) {
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		if got := EffectiveDefaultLeaseTTL(); got != DefaultLeaseTTL {
			t.Errorf("EffectiveDefaultLeaseTTL() = %v, want compiled default %v", got, DefaultLeaseTTL)
		}
	})

	t.Run("BD_LEASE_TTL overrides the compiled default", func(t *testing.T) {
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "4h")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		want := 4 * time.Hour
		if got := EffectiveDefaultLeaseTTL(); got != want {
			t.Errorf("EffectiveDefaultLeaseTTL() = %v, want override %v", got, want)
		}
	})

	t.Run("leaseTTL(ctx) uses the effective default when no per-claim override is set", func(t *testing.T) {
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "4h")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		want := 4 * time.Hour
		if got := leaseTTL(t.Context()); got != want {
			t.Errorf("leaseTTL(ctx) = %v, want deployment override %v", got, want)
		}
	})

	t.Run("WithLeaseTTL still wins over the deployment override", func(t *testing.T) {
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "4h")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		ctx := WithLeaseTTL(t.Context(), 90*time.Second)
		if got := leaseTTL(ctx); got != 90*time.Second {
			t.Errorf("leaseTTL(ctx) with WithLeaseTTL override = %v, want the per-claim override 90s", got)
		}
	})

	t.Run("malformed BD_LEASE_TTL warns and falls back to the compiled default", func(t *testing.T) {
		// A typo must warn: it is not the same as leaving the key unset.
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "4hrs")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}

		output := captureStderr(t, func() {
			if got := EffectiveDefaultLeaseTTL(); got != DefaultLeaseTTL {
				t.Errorf("EffectiveDefaultLeaseTTL() = %v, want compiled default %v on malformed input", got, DefaultLeaseTTL)
			}
		})
		if !strings.Contains(output, "lease.ttl") || !strings.Contains(output, "4hrs") {
			t.Errorf("expected a warning naming the key and the bad value, got: %q", output)
		}
	})

	t.Run("non-positive BD_LEASE_TTL warns and falls back to the compiled default", func(t *testing.T) {
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", "0s")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}

		output := captureStderr(t, func() {
			if got := EffectiveDefaultLeaseTTL(); got != DefaultLeaseTTL {
				t.Errorf("EffectiveDefaultLeaseTTL() = %v, want compiled default %v on non-positive input", got, DefaultLeaseTTL)
			}
		})
		if !strings.Contains(output, "lease.ttl") {
			t.Errorf("expected a warning naming lease.ttl, got: %q", output)
		}
	})

	t.Run("BD_LEASE_TTL with surrounding whitespace still parses", func(t *testing.T) {
		// Padding from shell quoting or a .env line is not malformed input.
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		t.Setenv("BD_LEASE_TTL", " 4h ")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		want := 4 * time.Hour
		output := captureStderr(t, func() {
			if got := EffectiveDefaultLeaseTTL(); got != want {
				t.Errorf("EffectiveDefaultLeaseTTL() = %v, want %v despite surrounding whitespace", got, want)
			}
		})
		if output != "" {
			t.Errorf("expected no warning for merely-padded input, got: %q", output)
		}
	})
}

// captureStderr redirects os.Stderr for the duration of fn and returns what
// was written to it. The restore is deferred so a t.Fatal inside fn cannot
// leave stderr redirected, and the pipe is drained concurrently so a large
// write cannot deadlock.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = oldStderr
	}()

	captured := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		captured <- buf.String()
	}()

	fn()

	w.Close()
	return <-captured
}
