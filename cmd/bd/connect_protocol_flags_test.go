package main

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestConnectProtocolAliases(t *testing.T) {
	cases := []struct {
		argv  []string
		want  string
		given bool
		bad   bool
	}{
		{nil, "", false, false},
		{[]string{"--protocol", "auto"}, "auto", true, false},
		{[]string{"--protocol", "auto", "--bdp"}, "", true, true},
		{[]string{"--v0", "--protocol", "auto"}, "", true, true},
		{[]string{"--protocol="}, "", true, true},
		{[]string{"--bdp"}, "bdp", true, false},
		{[]string{"--v0"}, "v0", true, false},
		{[]string{"--protocol", "bdp"}, "bdp", true, false},
		{[]string{"--protocol", "bdp", "--bdp"}, "bdp", true, false},
		{[]string{"--protocol", "v0", "--v0"}, "v0", true, false},
		{[]string{"--bdp=false"}, "", false, false},
		{[]string{"--bdp", "--v0"}, "", true, true},
		{[]string{"--protocol", "v0", "--bdp"}, "", true, true},
		{[]string{"--protocol", "bdp", "--v0"}, "", true, true},
	}
	for _, tc := range cases {
		cmd := &cobra.Command{Use: "connect"}
		cmd.Flags().StringVar(&connectProtocol, "protocol", "", "")
		cmd.Flags().BoolVar(&connectBDP, "bdp", false, "")
		cmd.Flags().BoolVar(&connectV0, "v0", false, "")
		if err := cmd.Flags().Parse(tc.argv); err != nil {
			t.Fatalf("%q: %v", tc.argv, err)
		}
		got, given, err := connectProtocolChoice(cmd)
		if tc.bad {
			if err == nil {
				t.Errorf("%q = %q, want a usage error", tc.argv, got)
			}
			continue
		}
		if err != nil || got != tc.want || given != tc.given {
			t.Errorf("%q = %q, given=%v, %v; want %q, given=%v", tc.argv, got, given, err, tc.want, tc.given)
		}
	}
	connectProtocol, connectBDP, connectV0 = "", false, false
}
