// Package doltsecure holds what bd needs to confine the SQL file access of a
// managed proxied Dolt server whose config does not confine it itself.
//
// A config bd generates for a proxied root sets system_variables.
// secure_file_priv (internal/proxiedopen), but bd never rewrites a proxied
// config, so one an earlier bd generated, or one an operator wrote, may set
// none. The managed proxied server is launched from a private snapshot of
// that config (internal/storage/dbproxy/server), and InjectIntoConfig adds the
// setting to the snapshot, never to the operator's file.
package doltsecure

import (
	"fmt"
	"strings"
)

// Variable is the Dolt system variable bd sets.
const Variable = "secure_file_priv"

// ConfigValue is dir as it must be written into a Dolt sql-server YAML config:
// Dolt expands ${VAR} placeholders and the $$ escape in the config's text
// before it parses it, so every '$' in dir is doubled to reach Dolt as one.
func ConfigValue(dir string) string {
	return strings.ReplaceAll(dir, "$", "$$")
}

// ConfiguredValue returns the secure_file_priv that systemVars, a parsed Dolt
// config's system_variables, sets. Dolt matches system variable names without
// regard to case, and so does this. ok is false when it sets none, null, or
// the empty string. Setting it under more than one spelling is an error: Dolt
// would apply one of them at random.
func ConfiguredValue(systemVars map[string]any) (value any, ok bool, err error) {
	found := 0
	for name, v := range systemVars {
		if strings.EqualFold(name, Variable) {
			found++
			value = v
		}
	}
	if found > 1 {
		return nil, false, fmt.Errorf("system_variables sets %s more than once", Variable)
	}
	return value, isSet(value), nil
}

// isSet reports whether v, a config's secure_file_priv value, sets it. null
// and "" do not: "" is MySQL's "no restriction" value, never a directory.
func isSet(v any) bool {
	if v == nil {
		return false
	}
	s, isString := v.(string)
	return !isString || s != ""
}
