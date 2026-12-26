package managedroot

import "strings"

// Env is the environment a managed `dolt sql-server` is started with so
// that, when it creates its root account, the account gets password. Any
// DOLT_ROOT_PASSWORD or DOLT_ROOT_HOST already in base is replaced. The
// environment of a process is readable only by its owner (and root), unlike
// its command line. Dolt reads the variables only when it creates the
// account (its privileges file does not exist yet), so callers pass them
// only then: the server and the git, ssh and credential helpers it runs for
// remotes have no use for them afterwards.
func Env(base []string, password string) []string {
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		if strings.HasPrefix(kv, "DOLT_ROOT_PASSWORD=") || strings.HasPrefix(kv, "DOLT_ROOT_HOST=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "DOLT_ROOT_PASSWORD="+password, "DOLT_ROOT_HOST="+RootHost)
}

// WithoutRootPasswordEnv is base without DOLT_ROOT_PASSWORD and
// DOLT_ROOT_HOST, for a server whose root account already exists.
func WithoutRootPasswordEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		if strings.HasPrefix(kv, "DOLT_ROOT_PASSWORD=") || strings.HasPrefix(kv, "DOLT_ROOT_HOST=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
