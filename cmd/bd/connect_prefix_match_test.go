package main

import "testing"

// TestConnectPrefixesMatch: a trailing hyphen on either side names the same
// prefix, so bd connect neither refuses "bd" against "bd-" nor accepts two
// different prefixes.
func TestConnectPrefixesMatch(t *testing.T) {
	for _, tc := range []struct {
		local, server string
		want          bool
	}{
		{"bd", "bd", true},
		{"bd-", "bd", true},
		{"bd", "bd-", true},
		{"bd-", "bd-", true},
		{"bd", "gc", false},
		{"bd-", "gc", false},
		{"bd", "bdx", false},
	} {
		if got := connectPrefixesMatch(tc.local, tc.server); got != tc.want {
			t.Errorf("connectPrefixesMatch(%q, %q) = %v, want %v", tc.local, tc.server, got, tc.want)
		}
	}
}
