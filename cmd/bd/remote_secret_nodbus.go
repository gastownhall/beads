//go:build !((dragonfly && cgo) || (freebsd && cgo) || linux || netbsd || openbsd)

package main

// keychainReachable is nil here: go-keyring reaches the keychain without
// D-Bus (macOS security, the Windows Credential Manager) or has none (its
// fallback answers ErrUnsupportedPlatform at once).
func keychainReachable() error { return nil }
