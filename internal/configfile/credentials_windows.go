//go:build windows

package configfile

// warnIfInsecurePermissions is a no-op on Windows.
// Windows ACLs don't map to unix permission bits.
func warnIfInsecurePermissions(path string) {}

// CredentialsFilePermissionWarning is always "" on Windows (see
// warnIfInsecurePermissions).
func CredentialsFilePermissionWarning(_ string) string { return "" }
