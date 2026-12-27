package configfile

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
//     value. So is a read error (a line over 64 KiB) once a `method` key has
//     been seen for the server.
//
// The parser is today's: only `#` starts a comment, anywhere on a line. A
// leading UTF-8 byte-order mark is ignored for a method section; a section
// without `method` keeps today's reading, which does not see past it.
func LookupCredentialsSection(host string, port int) (map[string]string, error) {
	sec, err := ReadCredentialsSection(host, port)
	if sec == nil || err != nil {
		return nil, err
	}
	return sec.Keys, nil
}

// CredentialsSection is the server's section as ReadCredentialsSection
// reports it. The extra fields exist so a method can refuse what it must; a
// section without `method` never sets DuplicateKeys or CaseVariantKeys.
type CredentialsSection struct {
	// NamedMount partitions only explicitly selected remote caches.
	NamedMount string
	// Path is the file read, and Name the section spelling that matched,
	// without brackets (e.g. "[::1]:443" or "::1:443").
	Path, Name string
	// Keys is every key, first value winning (LookupCredentialsSection).
	Keys map[string]string
	// DuplicateKeys lists, sorted, the keys a method section sets more than
	// once.
	DuplicateKeys []string
	// CaseVariantKeys lists, sorted, the keys of a method section that are not
	// all lower-case (e.g. "Method"): key names are case-sensitive, so such a
	// key is never the one a method reads.
	CaseVariantKeys []string
}

// ReadCredentialsSection is LookupCredentialsSection with the details a
// method needs to refuse a section (CredentialsSection).
func ReadCredentialsSection(host string, port int) (*CredentialsSection, error) {
	credFile := CredentialsFilePath()
	if credFile == "" {
		return nil, nil
	}
	return readCredentialsSection(credFile, CredentialsSectionKeys(host, port)...)
}

// ReadCredentialsSectionQuietly is ReadCredentialsSection without the
// warning about a group- or world-readable file, for a re-read the user did
// not ask for: the 401 path asks the file's method to drop a refused token
// whichever rung supplied it, and a warning on every refused request, for a
// user whose token comes from the environment, would bury the error.
func ReadCredentialsSectionQuietly(host string, port int) (*CredentialsSection, error) {
	credFile := CredentialsFilePath()
	if credFile == "" {
		return nil, nil
	}
	return scanCredentialsSection(credFile, false, CredentialsSectionKeys(host, port)...)
}

// CredentialsSectionPresent returns the first spelling of the server's
// section that appears in the credentials file with at least one key, or ""
// when none does. ReadCredentialsSection reports a section without a
// password or method key as absent (today's reading); bd auth status uses
// this to say the section is there but supplies nothing. afterBOM reports
// that the section is the file's first, behind a UTF-8 byte-order mark,
// which today's reading of a section without a method key never sees. It
// does not warn about the file's permissions: status reads the section
// first, and that read warns.
func CredentialsSectionPresent(host string, port int) (name string, afterBOM bool) {
	credFile := CredentialsFilePath()
	if credFile == "" {
		return "", false
	}
	keys := CredentialsSectionKeys(host, port)
	blocks, ok, _ := scanCredentialsBlocks(credFile, false, keys...)
	if !ok {
		return "", false
	}
	for _, want := range keys {
		for _, b := range blocks {
			if b.name == want && len(b.keys) > 0 {
				return b.name, b.afterBOM
			}
		}
	}
	return "", false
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
	// dups lists keys set more than once, in first-repeat order.
	dups []string
	// afterBOM marks the block whose header was the file's first line behind
	// a UTF-8 byte-order mark. Today's reading never matched it, so only a
	// method section reads it.
	afterBOM bool
}

// readCredentialsBlocks parses an INI-style credentials file and returns, in
// file order, every block whose header is one of sectionKeys. ok is false when
// the file cannot be opened; scanErr is the scanner's error (a line over its
// buffer), after which nothing more was read. The file is read, and its
// permissions checked, once however many keys are given.
func readCredentialsBlocks(path string, sectionKeys ...string) (blocks []credentialsBlock, ok bool, scanErr error) {
	return scanCredentialsBlocks(path, true, sectionKeys...)
}

// scanCredentialsBlocks is readCredentialsBlocks, warning about a group- or
// world-readable file only when warn is set.
func scanCredentialsBlocks(path string, warn bool, sectionKeys ...string) (blocks []credentialsBlock, ok bool, scanErr error) {
	f, err := os.Open(path) //nolint:gosec // path comes from env var or os.UserHomeDir, not user input
	if err != nil {
		return nil, false, nil
	}
	defer f.Close()

	// Warn if file has overly permissive permissions (unix only)
	if warn {
		warnIfInsecurePermissions(path)
	}

	return scanOpenCredentialsFile(f, sectionKeys...)
}

// scanOpenCredentialsFile parses the credentials file open as f, as
// readCredentialsBlocks does; with no sectionKeys it returns every block.
func scanOpenCredentialsFile(f *os.File, sectionKeys ...string) (blocks []credentialsBlock, ok bool, scanErr error) {
	wanted := make(map[string]bool, len(sectionKeys))
	for _, key := range sectionKeys {
		wanted[key] = true
	}

	scanner := bufio.NewScanner(f)
	var cur *credentialsBlock
	first := true

	for scanner.Scan() {
		raw := scanner.Text()
		bom := false
		if first {
			first = false
			raw, bom = strings.CutPrefix(raw, "\ufeff")
		}
		line := strings.TrimSpace(raw)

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
			if wanted[section] || len(sectionKeys) == 0 {
				blocks = append(blocks, credentialsBlock{name: section, keys: map[string]string{}, afterBOM: bom})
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
			} else if !slices.Contains(cur.dups, key) {
				cur.dups = append(cur.dups, key)
			}
		}
	}
	return blocks, true, scanner.Err()
}

// legacySection applies today's rule to blocks: of sectionKeys, in order, the
// first spelling with a password key wins, its repeated headers merged with
// the first value winning per key. keys is nil when no spelling has one. A
// block behind a byte-order mark is skipped, as today's reading never saw it.
func legacySection(blocks []credentialsBlock, sectionKeys []string) (name string, keys map[string]string) {
	for _, want := range sectionKeys {
		merged := map[string]string{}
		for _, b := range blocks {
			if b.name != want || b.afterBOM {
				continue
			}
			for k, v := range b.keys {
				if _, seen := merged[k]; !seen {
					merged[k] = v
				}
			}
		}
		if _, ok := merged["password"]; ok {
			return want, merged
		}
	}
	return "", nil
}

// readCredentialsSection is ReadCredentialsSection for one file.
func readCredentialsSection(path string, sectionKeys ...string) (*CredentialsSection, error) {
	return scanCredentialsSection(path, true, sectionKeys...)
}

// scanCredentialsSection is readCredentialsSection, warning about the file's
// permissions only when warn is set.
func scanCredentialsSection(path string, warn bool, sectionKeys ...string) (*CredentialsSection, error) {
	blocks, ok, scanErr := scanCredentialsBlocks(path, warn, sectionKeys...)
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
		name, keys := legacySection(blocks, sectionKeys)
		if keys == nil {
			return nil, nil
		}
		return &CredentialsSection{Path: path, Name: name, Keys: keys}, nil
	}
	if scanErr != nil {
		// What was not read could split the section or hold the key that
		// matters; a method section is not used on a partial read.
		return nil, fmt.Errorf("the credentials file %s could not be read to the end (%v); a section with a method key is not used from a partial read", path, scanErr)
	}
	if len(nonEmpty) > 1 {
		names := make([]string, len(nonEmpty))
		for i, b := range nonEmpty {
			names[i] = "[" + b.name + "]"
		}
		return nil, fmt.Errorf("the credentials file %s has its keys for one server split across %d sections (%s); a section with a method key must be the only one for its server", path, len(nonEmpty), strings.Join(names, ", "))
	}
	b := nonEmpty[0]
	sec := &CredentialsSection{Path: path, Name: b.name, Keys: b.keys}
	sec.DuplicateKeys = slices.Sorted(slices.Values(b.dups))
	for k := range b.keys {
		if k != strings.ToLower(k) {
			sec.CaseVariantKeys = append(sec.CaseVariantKeys, k)
		}
	}
	slices.Sort(sec.CaseVariantKeys)
	return sec, nil
}

// readPasswordFromFile parses an INI-style credentials file and returns the
// password of the first of sectionKeys, in order, whose [host:port] section
// has a password key. An empty value there is that section's password, as it
// is with one key: it is returned, not skipped for a later key's. The file is
// read, and its permissions checked, once however many keys are given.
// Returns empty string on any error.
func readPasswordFromFile(path string, sectionKeys ...string) string {
	blocks, ok, _ := readCredentialsBlocks(path, sectionKeys...)
	if !ok {
		return ""
	}
	_, keys := legacySection(blocks, sectionKeys)
	return keys["password"]
}

// CredentialsFileKeyValues returns every non-empty value of key, in file
// order, across every section of the credentials file (a key before the
// first section header is not in a section and is skipped). Values are
// trimmed. It is nil when the file is missing or unreadable.
//
// A credential helper's environment scrub uses it to find every variable a
// `client_secret_env` key names anywhere in the file, so a secret configured
// for one server never reaches a helper run for another.
func CredentialsFileKeyValues(key string) []string {
	path := CredentialsFilePath()
	if path == "" {
		return nil
	}
	f, err := os.Open(path) //nolint:gosec // path comes from env var or os.UserHomeDir, not user input
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	inSection := false
	scanner := bufio.NewScanner(f)
	first := true
	for scanner.Scan() {
		line := scanner.Text()
		if first {
			first = false
			line = strings.TrimPrefix(line, "\ufeff")
		}
		line = strings.TrimSpace(line)
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inSection = true
			continue
		}
		if !inSection {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(k) != key {
			continue
		}
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// RemoteSections uses the same INI grammar on a caller-validated descriptor.
// The caller chooses the eligible sections and rejects duplicate assignments.
func RemoteSections(f *os.File) ([]*CredentialsSection, error) {
	blocks, _, err := scanOpenCredentialsFile(f)
	if err != nil {
		return nil, err
	}
	var out []*CredentialsSection
	for _, b := range blocks {
		sec := &CredentialsSection{Path: f.Name(), Name: b.name, Keys: b.keys, DuplicateKeys: b.dups}
		for k := range b.keys {
			if k != strings.ToLower(k) {
				sec.CaseVariantKeys = append(sec.CaseVariantKeys, k)
			}
		}
		out = append(out, sec)
	}
	return out, nil
}
