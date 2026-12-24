package main

import (
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage/issueops"
)

// newOlderThanTestCmd registers the "older-than" flag with the same default as
// reclaimCmd's init().
func newOlderThanTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "reclaim", RunE: func(*cobra.Command, []string) error { return nil }}
	cmd.Flags().Duration("older-than", 2*issueops.DefaultLeaseTTL,
		"Only reclaim leases that expired at least this long ago (grace window)")
	return cmd
}

// TestResolveReclaimOlderThan checks that the default grace window follows the
// effective lease TTL. The flag's registered default is fixed at registration
// time and cannot see the "lease.ttl" / BD_LEASE_TTL override.
func TestResolveReclaimOlderThan(t *testing.T) {
	t.Run("no override, no flag: 2x the compiled default", func(t *testing.T) {
		t.Setenv("BD_LEASE_TTL", "")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		cmd := newOlderThanTestCmd()
		if err := cmd.ParseFlags(nil); err != nil {
			t.Fatal(err)
		}
		got, err := resolveReclaimOlderThan(cmd)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := 2 * issueops.DefaultLeaseTTL
		if got != want {
			t.Errorf("resolveReclaimOlderThan() = %v, want %v", got, want)
		}
	})

	t.Run("deployment override, no flag: follows 2x the effective TTL", func(t *testing.T) {
		t.Setenv("BD_LEASE_TTL", "4h")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		cmd := newOlderThanTestCmd()
		if err := cmd.ParseFlags(nil); err != nil {
			t.Fatal(err)
		}
		got, err := resolveReclaimOlderThan(cmd)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := 8 * time.Hour
		if got != want {
			t.Errorf("resolveReclaimOlderThan() = %v, want 2x the 4h override = %v", got, want)
		}
	})

	t.Run("explicit --older-than wins over the deployment override", func(t *testing.T) {
		t.Setenv("BD_LEASE_TTL", "4h")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		cmd := newOlderThanTestCmd()
		if err := cmd.ParseFlags([]string{"--older-than", "10m"}); err != nil {
			t.Fatal(err)
		}
		got, err := resolveReclaimOlderThan(cmd)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != 10*time.Minute {
			t.Errorf("resolveReclaimOlderThan() = %v, want the explicit 10m", got)
		}
	})

	t.Run("explicit negative --older-than is rejected", func(t *testing.T) {
		t.Setenv("BD_LEASE_TTL", "")
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		cmd := newOlderThanTestCmd()
		if err := cmd.ParseFlags([]string{"--older-than", "-1s"}); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveReclaimOlderThan(cmd); err == nil {
			t.Error("resolveReclaimOlderThan() with negative --older-than = nil error, want rejection")
		}
	})
}
