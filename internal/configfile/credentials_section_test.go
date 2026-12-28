package configfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeCredentials(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", path)
	return path
}

// TestLookupCredentialsSectionTable: the section reader returns every key of
// the server's section under today's parsing rules, and refuses a method
// section whose keys are split across spellings or repeated headers.
func TestLookupCredentialsSectionTable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    string
		content string
		want    map[string]string
		wantErr bool
	}{
		{
			name:    "a legacy section keeps every key, unknown ones too",
			host:    "api.example.com",
			content: "[api.example.com:443]\npassword=canary-pw\nuser=alice\nfuture_key=x\n",
			want:    map[string]string{"password": "canary-pw", "user": "alice", "future_key": "x"},
		},
		{
			name:    "a method section keeps every key",
			host:    "api.example.com",
			content: "[api.example.com:443]\nmethod=client_credentials\nclient_id=svc\nmystery=1\n",
			want:    map[string]string{"method": "client_credentials", "client_id": "svc", "mystery": "1"},
		},
		{
			name:    "only # starts a comment, anywhere on a line",
			host:    "api.example.com",
			content: "# header\n[api.example.com:443] # trailing\nmethod = helper # inline\nname = a;b\n",
			want:    map[string]string{"method": "helper", "name": "a;b"},
		},
		{
			name:    "the first value wins per key",
			host:    "api.example.com",
			content: "[api.example.com:443]\nmethod=helper\nname=first\nname=second\n",
			want:    map[string]string{"method": "helper", "name": "first"},
		},
		{
			name:    "CRLF line endings",
			host:    "api.example.com",
			content: "[api.example.com:443]\r\nmethod=helper\r\nname=a\r\n",
			want:    map[string]string{"method": "helper", "name": "a"},
		},
		{
			name:    "another server's section is not read",
			host:    "api.example.com",
			content: "[other.example.com:443]\nmethod=helper\n",
			want:    nil,
		},
		{
			name:    "legacy repeated headers merge, as today",
			host:    "api.example.com",
			content: "[api.example.com:443]\nuser=alice\n[api.example.com:443]\npassword=canary-pw\n",
			want:    map[string]string{"user": "alice", "password": "canary-pw"},
		},
		{
			name:    "legacy IPv6: the first spelling with a password wins, as today",
			host:    "::1",
			content: "[[::1]:443]\nuser=admin\n[::1:443]\npassword=canary-legacy\n",
			want:    map[string]string{"password": "canary-legacy"},
		},
		{
			name:    "legacy IPv6: the bracketed spelling wins wherever it sits in the file",
			host:    "::1",
			content: "[::1:443]\npassword=canary-legacy\n[[::1]:443]\npassword=canary-canonical\n",
			want:    map[string]string{"password": "canary-canonical"},
		},
		{
			name:    "IPv6 bracketed spelling with a method",
			host:    "::1",
			content: "[[::1]:443]\nmethod=helper\nname=a\n",
			want:    map[string]string{"method": "helper", "name": "a"},
		},
		{
			name:    "IPv6 legacy spelling with a method",
			host:    "[::1]",
			content: "[::1:443]\nmethod=helper\n",
			want:    map[string]string{"method": "helper"},
		},
		{
			name:    "an empty repeated header beside a method section is not a split",
			host:    "api.example.com",
			content: "[api.example.com:443]\n[api.example.com:443]\nmethod=helper\n",
			want:    map[string]string{"method": "helper"},
		},
		{
			name:    "a method section's keys split across repeated headers",
			host:    "api.example.com",
			content: "[api.example.com:443]\nmethod=client_credentials\n[api.example.com:443]\nclient_secret_file=/canary/path\n",
			wantErr: true,
		},
		{
			name:    "a split where only the later block has the method",
			host:    "api.example.com",
			content: "[api.example.com:443]\nclient_id=canary-id\n[api.example.com:443]\nmethod=client_credentials\n",
			wantErr: true,
		},
		{
			name:    "a method section after a line too long to scan",
			host:    "api.example.com",
			content: "[api.example.com:443]\nmethod=oidc\n" + strings.Repeat("a", 70000) + "\n[api.example.com:443]\nclient_secret_file=/canary/path\n",
			wantErr: true,
		},
		{
			name:    "a method section's keys split across IPv6 spellings",
			host:    "::1",
			content: "[[::1]:443]\nmethod=helper\n[::1:443]\npassword=canary-pw\n",
			wantErr: true,
		},
		{
			name:    "no section",
			host:    "api.example.com",
			content: "",
			want:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCredentials(t, tc.content)
			got, err := LookupCredentialsSection(tc.host, 443)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LookupCredentialsSection = %v, want an error", got)
				}
				for _, secret := range []string{"canary", "client_credentials", "/canary/path"} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("the error echoes a value (%q): %v", secret, err)
					}
				}
				if !strings.Contains(err.Error(), path) {
					t.Errorf("the error does not name the file: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LookupCredentialsSection: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) && !(len(got) == 0 && len(tc.want) == 0) {
				t.Errorf("LookupCredentialsSection = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLookupCredentialsSectionMissingFileIsNotConfigured(t *testing.T) {
	t.Setenv("BEADS_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "absent"))
	got, err := LookupCredentialsSection("api.example.com", 443)
	if err != nil || got != nil {
		t.Fatalf("LookupCredentialsSection = %v, %v; want nil, nil", got, err)
	}
}

// TestLookupCredentialsPasswordIgnoresMethodRules: the Dolt wrapper keeps
// today's answer even for a file the section reader refuses.
func TestLookupCredentialsPasswordIgnoresMethodRules(t *testing.T) {
	writeCredentials(t, "[127.0.0.1:3307]\nmethod=helper\n[127.0.0.1:3307]\npassword=canary-dolt\n")
	if got := LookupCredentialsPassword("127.0.0.1", 3307); got != "canary-dolt" {
		t.Errorf("LookupCredentialsPassword = %q, want today's answer", got)
	}
}

// TestReadCredentialsSectionReportsWhatE2AndM2Refuse: the detailed reader
// names the matched spelling and reports duplicate and case-variant keys of
// a method section, so a method can refuse them.
func TestReadCredentialsSectionReportsWhatE2AndM2Refuse(t *testing.T) {
	path := writeCredentials(t, "[[::1]:443]\nmethod=client_credentials\nclient_id=a\nclient_id=b\nClient_Secret_File=/x\ntoken_endpoint=https://a\ntoken_endpoint=https://b\n")
	sec, err := ReadCredentialsSection("::1", 443)
	if err != nil || sec == nil {
		t.Fatalf("ReadCredentialsSection = %+v, %v", sec, err)
	}
	if sec.Path != path || sec.Name != "[::1]:443" {
		t.Errorf("Path, Name = %q, %q; want %q, %q", sec.Path, sec.Name, path, "[::1]:443")
	}
	if !reflect.DeepEqual(sec.DuplicateKeys, []string{"client_id", "token_endpoint"}) {
		t.Errorf("DuplicateKeys = %v", sec.DuplicateKeys)
	}
	if !reflect.DeepEqual(sec.CaseVariantKeys, []string{"Client_Secret_File"}) {
		t.Errorf("CaseVariantKeys = %v", sec.CaseVariantKeys)
	}
	if sec.Keys["client_id"] != "a" {
		t.Errorf("the first value must still win: %v", sec.Keys)
	}

	writeCredentials(t, "[[::1]:443]\nuser=x\n[::1:443]\npassword=canary\n")
	sec, err = ReadCredentialsSection("::1", 443)
	if err != nil || sec == nil || sec.Name != "::1:443" {
		t.Errorf("legacy match = %+v, %v; want the legacy spelling named", sec, err)
	}
}

// TestALeadingBOM: a method section behind a UTF-8 byte-order mark is read
// as if the mark were not there; a legacy section keeps today's reading,
// which does not see it.
func TestALeadingBOM(t *testing.T) {
	writeCredentials(t, "\ufeff[api.example.com:443]\nmethod=helper\nname=a\n")
	got, err := LookupCredentialsSection("api.example.com", 443)
	if err != nil || got["method"] != "helper" {
		t.Errorf("method section behind a BOM = %v, %v; want it read", got, err)
	}
	writeCredentials(t, "\ufeff[api.example.com:443]\npassword=canary-bom\n")
	got, err = LookupCredentialsSection("api.example.com", 443)
	if err != nil || got != nil {
		t.Errorf("legacy section behind a BOM = %v, %v; want today's answer (not found)", got, err)
	}
	if pw := LookupCredentialsPassword("api.example.com", 443); pw != "" {
		t.Errorf("LookupCredentialsPassword = %q; want today's answer", pw)
	}
}
