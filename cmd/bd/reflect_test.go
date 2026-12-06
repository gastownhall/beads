package main

import (
	"encoding/json"
	"testing"

	"github.com/spf13/cobra"
)

func TestReflectArguments(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{nil, `null`},
		{[]string{"--member-type", "operation"}, `[{"name":"memberType","value":"operation"}]`},
		{[]string{"--authority", "https://a.test/p", "--member-type", "type"}, `[{"name":"memberType","value":"type"},{"name":"authority","value":"https://a.test/p"}]`},
	} {
		cmd := &cobra.Command{Use: "reflect"}
		cmd.Flags().StringVar(&reflectMemberType, "member-type", "", "")
		cmd.Flags().StringVar(&reflectAuthority, "authority", "", "")
		if err := cmd.Flags().Parse(tc.argv); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(reflectArguments(cmd))
		if string(b) != tc.want {
			t.Errorf("%q → %s, want %s", tc.argv, b, tc.want)
		}
	}
	reflectMemberType, reflectAuthority = "", ""
}
