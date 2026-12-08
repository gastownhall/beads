package doltsecure

import "testing"

func TestConfigValueEscapesDollar(t *testing.T) {
	for in, want := range map[string]string{
		"/home/u/.beads/dolt-server-files": "/home/u/.beads/dolt-server-files",
		"/home/$USER/x":                    "/home/$$USER/x",
		"/a/${HOME}/b":                     "/a/$${HOME}/b",
		"/a/$$/b":                          "/a/$$$$/b",
		`C:\Users\x\dolt`:                  `C:\Users\x\dolt`,
	} {
		if got := ConfigValue(in); got != want {
			t.Errorf("ConfigValue(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfiguredValue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vars    map[string]any
		want    any
		ok      bool
		wantErr bool
	}{
		{name: "no system_variables"},
		{name: "unset", vars: map[string]any{"max_connections": 10}},
		{name: "null", vars: map[string]any{"secure_file_priv": nil}},
		{name: "empty", vars: map[string]any{"secure_file_priv": ""}, want: ""},
		{name: "set", vars: map[string]any{"secure_file_priv": "/d"}, want: "/d", ok: true},
		{name: "another spelling", vars: map[string]any{"SECURE_FILE_PRIV": "/d"}, want: "/d", ok: true},
		{name: "not a string", vars: map[string]any{"secure_file_priv": 7}, want: 7, ok: true},
		{name: "set twice", vars: map[string]any{"secure_file_priv": "", "Secure_File_Priv": "/d"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ConfiguredValue(tc.vars)
			if (err != nil) != tc.wantErr || ok != tc.ok || (err == nil && got != tc.want) {
				t.Errorf("ConfiguredValue = %v, %v, %v; want %v, %v, error %v", got, ok, err, tc.want, tc.ok, tc.wantErr)
			}
		})
	}
}
