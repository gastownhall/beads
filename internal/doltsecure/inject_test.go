package doltsecure

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
)

const testDir = "/data/ws/.beads/dolt-server-files"

// q is testDir as InjectIntoConfig writes it.
const q = `"` + testDir + `"`

// TestInjectIntoConfigEditsOnlyTheSetting pins that the launch snapshot of a
// managed proxied server is the operator's config byte for byte, plus bd's
// secure_file_priv: one entry inserted, or one empty value filled in.
// Placeholders (${VAR}, which Dolt expands when it reads the file) and
// comments reach Dolt exactly as written, whatever field they are in.
func TestInjectIntoConfigEditsOnlyTheSetting(t *testing.T) {
	t.Setenv("DOLT_PORT", "3307")
	t.Setenv("SFPLENS_PORT", "3308")
	t.Setenv("MAXC", "10")
	t.Setenv("READ_ONLY", "false")
	for _, tc := range []struct {
		name, raw, want string
	}{
		{
			name: "no system_variables",
			raw: "# operator config\nlog_level: info\nlistener:\n  host: 127.0.0.1\n  port: ${DOLT_PORT}\n" +
				"behavior:\n  read_only: ${READ_ONLY}\n",
			want: "# operator config\nsystem_variables: {secure_file_priv: " + q + "}\nlog_level: info\nlistener:\n" +
				"  host: 127.0.0.1\n  port: ${DOLT_PORT}\nbehavior:\n  read_only: ${READ_ONLY}\n",
		},
		{
			name: "a placeholder in a flow mapping",
			raw:  "log_level: info\nlistener: {host: 127.0.0.1, port: ${SFPLENS_PORT}}\n",
			want: "system_variables: {secure_file_priv: " + q + "}\nlog_level: info\nlistener: {host: 127.0.0.1, port: ${SFPLENS_PORT}}\n",
		},
		{
			name: "system_variables without it",
			raw: "listener:\n  host: 127.0.0.1\n  port: 3307\nsystem_variables:\n  # keep stats quiet\n" +
				"  dolt_stats_enabled: \"OFF\"\n  max_connections: ${MAXC}\n",
			want: "listener:\n  host: 127.0.0.1\n  port: 3307\nsystem_variables:\n  # keep stats quiet\n" +
				"  secure_file_priv: " + q + "\n  dolt_stats_enabled: \"OFF\"\n  max_connections: ${MAXC}\n",
		},
		{
			name: "flow system_variables",
			raw:  "listener: {host: 127.0.0.1, port: 3307}\nsystem_variables: {max_connections: 100}\n",
			want: "listener: {host: 127.0.0.1, port: 3307}\nsystem_variables: {secure_file_priv: " + q + ", max_connections: 100}\n",
		},
		{
			name: "empty flow system_variables",
			raw:  "listener: {host: 127.0.0.1, port: 3307}\nsystem_variables: {}\n",
			want: "listener: {host: 127.0.0.1, port: 3307}\nsystem_variables: {secure_file_priv: " + q + "}\n",
		},
		{
			name: "system_variables with nothing left in it",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n#  max_connections: 100\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables: {secure_file_priv: " + q + "}\n#  max_connections: 100\n",
		},
		{
			name: "null system_variables",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables: ~ # none\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables: {secure_file_priv: " + q + "} # none\n",
		},
		{
			name: "an empty value",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: \"\"\n  max_connections: 5\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: " + q + "\n  max_connections: 5\n",
		},
		{
			name: "an empty single-quoted value",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: ''\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: " + q + "\n",
		},
		{
			name: "a null value",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: null\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: " + q + "\n",
		},
		{
			name: "no value",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv:   # set me\n  max_connections: 1\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: " + q + "   # set me\n  max_connections: 1\n",
		},
		{
			name: "no value in a flow mapping",
			raw:  "listener: {host: 127.0.0.1}\nsystem_variables: {secure_file_priv: , max_connections: 1}\n",
			want: "listener: {host: 127.0.0.1}\nsystem_variables: {secure_file_priv: " + q + " , max_connections: 1}\n",
		},
		{
			name: "another spelling, empty",
			raw:  "listener:\n  host: 127.0.0.1\nsystem_variables:\n  \"SECURE_FILE_PRIV\": \"\"\n",
			want: "listener:\n  host: 127.0.0.1\nsystem_variables:\n  \"SECURE_FILE_PRIV\": " + q + "\n",
		},
		{
			name: "an indented document",
			raw:  "  log_level: info\n  listener:\n    host: 127.0.0.1\n",
			want: "  system_variables: {secure_file_priv: " + q + "}\n  log_level: info\n  listener:\n    host: 127.0.0.1\n",
		},
		{
			name: "CRLF line ends",
			raw:  "log_level: info\r\nlistener:\r\n  host: 127.0.0.1\r\n",
			want: "system_variables: {secure_file_priv: " + q + "}\r\nlog_level: info\r\nlistener:\r\n  host: 127.0.0.1\r\n",
		},
		{
			name: "a byte-order mark",
			raw:  "\ufefflog_level: info\nlistener:\n  host: 127.0.0.1\n",
			want: "\ufeffsystem_variables: {secure_file_priv: " + q + "}\nlog_level: info\nlistener:\n  host: 127.0.0.1\n",
		},
		{
			name: "document markers",
			raw:  "---\nlistener:\n  host: 127.0.0.1\n...\n",
			want: "---\nsystem_variables: {secure_file_priv: " + q + "}\nlistener:\n  host: 127.0.0.1\n...\n",
		},
		{
			name: "an empty config",
			raw:  "",
			want: "system_variables: {secure_file_priv: " + q + "}\n",
		},
		{
			name: "comments only",
			raw:  "# nothing yet",
			want: "# nothing yet\nsystem_variables: {secure_file_priv: " + q + "}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, changed, err := InjectIntoConfig([]byte(tc.raw), testDir, nil)
			if err != nil {
				t.Fatalf("InjectIntoConfig: %v", err)
			}
			if !changed {
				t.Fatal("changed = false, want true")
			}
			if string(got) != tc.want {
				t.Fatalf("InjectIntoConfig =\n%q\nwant\n%q", got, tc.want)
			}
			// Dolt reads the result, placeholders expanded, as setting it.
			cfg := readAsDolt(t, got)
			if v := cfg.SystemVars()["secure_file_priv"]; v == nil {
				v = cfg.SystemVars()["SECURE_FILE_PRIV"]
				if v != testDir {
					t.Errorf("Dolt reads secure_file_priv = %v, want %s", v, testDir)
				}
			} else if v != testDir {
				t.Errorf("Dolt reads secure_file_priv = %v, want %s", v, testDir)
			}
		})
	}
}

func readAsDolt(t *testing.T, body []byte) servercfg.ServerConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, path)
	if err != nil {
		t.Fatalf("Dolt cannot read the edited config: %v\n%s", err, body)
	}
	return cfg
}

// TestInjectIntoConfigKeepsTheOperatorsOwn: a secure_file_priv the operator
// set, in any spelling and through a placeholder too, is theirs; the config
// comes back untouched.
func TestInjectIntoConfigKeepsTheOperatorsOwn(t *testing.T) {
	for _, raw := range []string{
		"listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: /srv/imports\n",
		"listener: {host: 127.0.0.1}\nsystem_variables: {SECURE_FILE_PRIV: /srv/imports}\n",
		"listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: ${IMPORT_DIR}\n",
		"listener:\n  host: 127.0.0.1\nsystem_variables:\n  secure_file_priv: '/srv/it''s'\n",
	} {
		got, changed, err := InjectIntoConfig([]byte(raw), testDir, nil)
		if err != nil || changed || string(got) != raw {
			t.Errorf("InjectIntoConfig(%q) = %q, %v, %v; want it unchanged", raw, got, changed, err)
		}
	}
}

// TestInjectIntoConfigRefusesWhatItCannotEditSafely: rather than guess, it
// refuses, and the server is not started. The error says what is in the way.
func TestInjectIntoConfigRefusesWhatItCannotEditSafely(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"set twice":                    {"system_variables:\n  secure_file_priv: \"\"\n  Secure_File_Priv: /x\n", "more than once"},
		"system_variables is a list":   {"system_variables: [a, b]\n", "system_variables is not a mapping"},
		"system_variables is a string": {"system_variables: none\n", "system_variables is not a mapping"},
		"not a mapping":                {"- a\n- b\n", "not a YAML mapping"},
		"system_variables is an alias": {"listener: &l {host: 127.0.0.1}\nsystem_variables: *l\n",
			"system_variables is the YAML alias *l, which bd does not edit"},
		"system_variables is an anchored flow mapping": {"system_variables: &sv {max_connections: 200}\n",
			"system_variables carries the YAML anchor &sv, which bd does not edit"},
		"system_variables is an anchored null": {"system_variables: &sv ~\n",
			"the value of system_variables carries the YAML anchor &sv"},
		"the empty value is an alias": {"x: &e \"\"\nsystem_variables:\n  secure_file_priv: *e\n",
			"secure_file_priv is set by the YAML alias *e, which bd does not edit"},
		"the empty value is anchored": {"system_variables:\n  secure_file_priv: &e \"\"\n",
			"the value of secure_file_priv carries the YAML anchor &e"},
		"an anchored flow document":     {"&doc {log_level: info}\n", "the config's top-level mapping carries the YAML anchor &doc"},
		"an empty block scalar":         {"system_variables:\n  secure_file_priv: |\n", "unexpected value syntax"},
		"unparseable":                   {"listener: [\n", "parse config"},
		"a placeholder-free flow error": {"listener: {host: 127.0.0.1, port: {x}\n", "parse config"},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed, err := InjectIntoConfig([]byte(tc.raw), testDir, nil)
			if err == nil {
				t.Fatalf("InjectIntoConfig(%q) = %q, %v; want an error", tc.raw, got, changed)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("InjectIntoConfig(%q): %v; want it to say %q", tc.raw, err, tc.want)
			}
		})
	}
}

// TestInjectIntoConfigEditsAnchoredBlockMappings: an anchor or merge key that
// the one-entry edit leaves alone is no reason to refuse.
func TestInjectIntoConfigEditsAnchoredBlockMappings(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"an anchored block system_variables": {
			"system_variables: &sv\n  max_connections: 200\n",
			"system_variables: &sv\n  secure_file_priv: " + q + "\n  max_connections: 200\n",
		},
		"a merge key in system_variables": {
			"x: &base\n  max_connections: 200\nsystem_variables:\n  <<: *base\n",
			"x: &base\n  max_connections: 200\nsystem_variables:\n  secure_file_priv: " + q + "\n  <<: *base\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed, err := InjectIntoConfig([]byte(tc.raw), testDir, nil)
			if err != nil || !changed || string(got) != tc.want {
				t.Fatalf("InjectIntoConfig(%q) = %q, %v, %v; want %q", tc.raw, got, changed, err, tc.want)
			}
		})
	}
}

// TestInjectIntoConfigConvertsUTF16: a UTF-16 config (Windows PowerShell's
// default encoding, which Dolt reads) gets bd's setting in a UTF-8 copy that
// keeps its meaning: Dolt expands no placeholders in UTF-16 text, so a "$"
// in it stays literal.
func TestInjectIntoConfigConvertsUTF16(t *testing.T) {
	const config = "log_level: info\nlistener:\n  host: 127.0.0.1\ndata_dir: /srv/a${b}c\n"
	for name, order := range map[string]binary.AppendByteOrder{"little-endian": binary.LittleEndian, "big-endian": binary.BigEndian} {
		t.Run(name, func(t *testing.T) {
			raw := []byte{0xfe, 0xff}
			if name == "little-endian" {
				raw = []byte{0xff, 0xfe}
			}
			for _, u := range utf16.Encode([]rune(config)) {
				raw = order.AppendUint16(raw, u)
			}
			got, changed, err := InjectIntoConfig(raw, testDir, nil)
			if err != nil || !changed {
				t.Fatalf("InjectIntoConfig = %q, %v, %v", got, changed, err)
			}
			if want := "system_variables: {secure_file_priv: " + q + "}\nlog_level: info\nlistener:\n  host: 127.0.0.1\ndata_dir: /srv/a$${b}c\n"; string(got) != want {
				t.Fatalf("InjectIntoConfig =\n%q\nwant\n%q", got, want)
			}
			cfg := readAsDolt(t, got)
			if v := cfg.SystemVars()["secure_file_priv"]; v != testDir {
				t.Errorf("Dolt reads secure_file_priv = %v, want %s", v, testDir)
			}
			if yc, ok := cfg.(*servercfg.YAMLConfig); !ok || yc.DataDirStr == nil || *yc.DataDirStr != "/srv/a${b}c" {
				t.Errorf("Dolt reads data_dir = %v, want the literal /srv/a${b}c", cfg)
			}
		})
	}
	set := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune("system_variables:\n  secure_file_priv: /srv/imports\n")) {
		set = binary.LittleEndian.AppendUint16(set, u)
	}
	if got, changed, err := InjectIntoConfig(set, testDir, nil); err != nil || changed || string(got) != string(set) {
		t.Errorf("a UTF-16 config that sets its own secure_file_priv came back %q, %v, %v; want it unchanged", got, changed, err)
	}
	if _, _, err := InjectIntoConfig([]byte{0xff, 0xfe, 'a'}, testDir, nil); err == nil {
		t.Error("an odd-length UTF-16 config was accepted")
	}
}

// TestInjectIntoConfigQuotesTheDirectory: a directory with YAML or Dolt
// syntax in its name reaches Dolt as itself.
func TestInjectIntoConfigQuotesTheDirectory(t *testing.T) {
	for _, dir := range []string{
		`/tmp/we"ird $HOME\path/ü/${X}/$$/files`,
		`C:\Users\me\.beads\dolt-server-files`,
		"/tmp/a: b # c/{d}, [e]/files",
		"/tmp/c1\u0085\u0090\ufffe/files",
	} {
		got, changed, err := InjectIntoConfig([]byte("listener:\n  host: 127.0.0.1\n"), dir, nil)
		if err != nil || !changed {
			t.Fatalf("InjectIntoConfig(dir %q) = %q, %v, %v", dir, got, changed, err)
		}
		if v := readAsDolt(t, got).SystemVars()["secure_file_priv"]; v != dir {
			t.Errorf("Dolt reads secure_file_priv = %v, want %s\n%s", v, dir, got)
		}
	}
	if _, _, err := InjectIntoConfig([]byte("listener: {}\n"), "/tmp/\xff/files", nil); err == nil {
		t.Error("a directory that is not UTF-8 was accepted")
	}
}

func TestMaskPlaceholdersKeepsOffsets(t *testing.T) {
	for raw, want := range map[string]string{
		"port: ${PORT}\n":          "port: xxxxxxx\n",
		"a: $$x ${A} $${B} ${\n":   "a: $$x xxxx $${B} ${\n",
		"a: '${A}' # ${B}\n":       "a: 'xxxx' # xxxx\n",
		"no placeholders: $ here ": "no placeholders: $ here ",
	} {
		if got := string(maskPlaceholders([]byte(raw))); got != want || len(got) != len(raw) {
			t.Errorf("maskPlaceholders(%q) = %q, want %q", raw, got, want)
		}
	}
	if !strings.Contains(string(maskPlaceholders([]byte("x: ${A}"))), "x: xxxx") {
		t.Error("a placeholder at the end of the input was not masked")
	}
}
