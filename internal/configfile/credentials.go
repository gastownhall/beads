package configfile

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultCredentialsPath returns the platform-appropriate default credentials file path.
// Linux/macOS: ~/.config/beads/credentials
// Windows: %APPDATA%\beads\credentials
func DefaultCredentialsPath() string {
	if runtime.GOOS == "windows" {
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, "beads", "credentials")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "beads", "credentials")
}

// LookupCredentialsPassword reads a password from an INI-style credentials file,
// keyed by [host:port] section. Returns empty string if not found or on any error.
//
// File format:
//
//	[127.0.0.1:3307]
//	password=localDevPassword
//
//	[beads.company.com:3307]
//	password=teamServerPassword
//
// The file path is determined by:
//  1. BEADS_CREDENTIALS_FILE env var (if set)
//  2. Default platform path (see DefaultCredentialsPath)
//
// It is a thin wrapper over the section reader that keeps today's rules
// exactly (LookupCredentialsSection adds the method-section checks, which the
// Dolt callers of this function never see).
func LookupCredentialsPassword(host string, port int) string {
	credFile := CredentialsFilePath()
	if credFile == "" {
		return ""
	}

	return readPasswordFromFile(credFile, CredentialsSectionKeys(host, port)...)
}

// CredentialsFilePath is the credentials file bd reads: BEADS_CREDENTIALS_FILE
// when set, else DefaultCredentialsPath. It is "" when neither is available.
func CredentialsFilePath() string {
	if credFile := os.Getenv("BEADS_CREDENTIALS_FILE"); credFile != "" {
		return credFile
	}
	return DefaultCredentialsPath()
}

// LookupCredentialsSection returns every key of the credentials-file section
// for the server at host and port, values trimmed, first value winning per key.
// It returns nil and no error when the file is missing or unreadable or has no
// section for the server, which is "not configured here", as for
// LookupCredentialsPassword.
//
// Which section, when the server has more than one (an IPv6 host's two
// spellings, CredentialsSectionKeys, or a repeated [x] header):
//   - With no `method` key in any of them, the rules are today's: the first
//     spelling that has a `password` key wins, its repeated headers merged.
//   - Once any of them has a `method` key, that section must be the only
//     non-empty one for the server. Keys split across spellings or repeated
//     headers are an error, which names the file and the sections but never a
//     value.
//
// The parser is today's: only `#` starts a comment, anywhere on a line.
func LookupCredentialsSection(host string, port int) (map[string]string, error) {
	credFile := CredentialsFilePath()
	if credFile == "" {
		return nil, nil
	}
	return readCredentialsSection(credFile, CredentialsSectionKeys(host, port)...)
}

// CredentialsSectionKeys returns the [host:port] section names that hold the
// password for the server at host and port, in the order
// LookupCredentialsPassword tries them, most canonical first. An IPv6 literal
// host may be configured bare ("::1") or bracketed ("[::1]"), and both name
// the same server, so either spelling finds a section written as [[::1]:3307]
// (the net.JoinHostPort form) or as [::1:3307] (the form a bare host was
// looked up under before). Any other host has one key.
func CredentialsSectionKeys(host string, port int) []string {
	bare := UnbracketHost(host)
	joined := net.JoinHostPort(bare, fmt.Sprint(port))
	legacy := fmt.Sprintf("%s:%d", bare, port)
	if legacy == joined {
		return []string{joined}
	}
	return []string{joined, legacy}
}

// UnbracketHost returns host, trimmed of surrounding whitespace, without one
// pair of enclosing square brackets, which an IPv6 literal may be configured
// in ("[::1]" is "::1"), giving the form net.JoinHostPort takes. It strips
// them from any host, so "[db]" is "db" too. ClassifyDoltHost reads a host
// through it, so a host it classifies is dialed, and its credentials are
// looked up, at the address it classified.
func UnbracketHost(host string) string {
	host = strings.TrimSpace(host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	return host
}

// credentialsBlock is one [section] header of the credentials file and the
// keys under it, first value winning per key.
type credentialsBlock struct {
	name string
	keys map[string]string
}

// readCredentialsBlocks parses an INI-style credentials file and returns, in
// file order, every block whose header is one of sectionKeys. ok is false when
// the file cannot be opened. The file is read, and its permissions checked,
// once however many keys are given.
func readCredentialsBlocks(path string, sectionKeys ...string) (blocks []credentialsBlock, ok bool) {
	f, err := os.Open(path) //nolint:gosec // path comes from env var or os.UserHomeDir, not user input
	if err != nil {
		return nil, false
	}
	defer f.Close()

	// Warn if file has overly permissive permissions (unix only)
	warnIfInsecurePermissions(path)

	wanted := make(map[string]bool, len(sectionKeys))
	for _, key := range sectionKeys {
		wanted[key] = true
	}

	scanner := bufio.NewScanner(f)
	var cur *credentialsBlock

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Strip inline comments
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}

		// Section header: [host:port]
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := line[1 : len(line)-1]
			cur = nil
			if wanted[section] {
				blocks = append(blocks, credentialsBlock{name: section, keys: map[string]string{}})
				cur = &blocks[len(blocks)-1]
			}
			continue
		}

		// Key=value within one of our sections; its first value wins.
		if cur != nil {
			key, value, found := strings.Cut(line, "=")
			if !found {
				continue
			}
			key = strings.TrimSpace(key)
			if _, seen := cur.keys[key]; !seen {
				cur.keys[key] = strings.TrimSpace(value)
			}
		}
	}
	return blocks, true
}

// legacySection applies today's rule to blocks: of sectionKeys, in order, the
// first spelling with a password key wins, its repeated headers merged with
// the first value winning per key. It is nil when no spelling has one.
func legacySection(blocks []credentialsBlock, sectionKeys []string) map[string]string {
	for _, want := range sectionKeys {
		merged := map[string]string{}
		for _, b := range blocks {
			if b.name != want {
				continue
			}
			for k, v := range b.keys {
				if _, seen := merged[k]; !seen {
					merged[k] = v
				}
			}
		}
		if _, ok := merged["password"]; ok {
			return merged
		}
	}
	return nil
}

// readCredentialsSection is LookupCredentialsSection for one file.
func readCredentialsSection(path string, sectionKeys ...string) (map[string]string, error) {
	blocks, ok := readCredentialsBlocks(path, sectionKeys...)
	if !ok {
		return nil, nil
	}
	var nonEmpty []credentialsBlock
	hasMethod := false
	for _, b := range blocks {
		if len(b.keys) == 0 {
			continue
		}
		nonEmpty = append(nonEmpty, b)
		if _, ok := b.keys["method"]; ok {
			hasMethod = true
		}
	}
	if !hasMethod {
		return legacySection(blocks, sectionKeys), nil
	}
	if len(nonEmpty) > 1 {
		names := make([]string, len(nonEmpty))
		for i, b := range nonEmpty {
			names[i] = "[" + b.name + "]"
		}
		return nil, fmt.Errorf("the credentials file %s has its keys for one server split across %d sections (%s); a section with a method key must be the only one for its server", path, len(nonEmpty), strings.Join(names, ", "))
	}
	return nonEmpty[0].keys, nil
}

// readPasswordFromFile parses an INI-style credentials file and returns the
// password of the first of sectionKeys, in order, whose [host:port] section
// has a password key. An empty value there is that section's password, as it
// is with one key: it is returned, not skipped for a later key's. The file is
// read, and its permissions checked, once however many keys are given.
// Returns empty string on any error.
func readPasswordFromFile(path string, sectionKeys ...string) string {
	blocks, ok := readCredentialsBlocks(path, sectionKeys...)
	if !ok {
		return ""
	}
	return legacySection(blocks, sectionKeys)["password"]
}
