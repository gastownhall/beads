package main

import (
	"path/filepath"
	"testing"
)

// isolateUserConfigDirs points every directory bd derives its personal
// configuration from at home: HOME and XDG_CONFIG_HOME, and on Windows
// USERPROFILE and APPDATA, which os.UserHomeDir and os.UserConfigDir read
// there instead. A test then never reads or writes the real user's
// registry, login book, file store or provider catalog, on any OS.
func isolateUserConfigDirs(t *testing.T, home string) {
	t.Helper()
	for _, kv := range userConfigEnvPairs(home) {
		t.Setenv(kv[0], kv[1])
	}
}

// userConfigEnv is isolateUserConfigDirs for a child process's environment.
func userConfigEnv(home string) []string {
	var env []string
	for _, kv := range userConfigEnvPairs(home) {
		env = append(env, kv[0]+"="+kv[1])
	}
	return env
}

func userConfigEnvPairs(home string) [][2]string {
	return [][2]string{
		{"HOME", home},
		{"XDG_CONFIG_HOME", filepath.Join(home, ".config")},
		{"USERPROFILE", home},
		{"APPDATA", filepath.Join(home, "AppData", "Roaming")},
	}
}
