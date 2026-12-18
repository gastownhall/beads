package httpclient

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheDefaultLadderIsEnvThenCommandThenFile(t *testing.T) {
	var names []string
	for _, s := range defaultLadder(mustParseURL(t, "https://api.example.com/")) {
		names = append(names, s.Name())
	}
	want := []string{TokenEnv, TokenCommandEnv, credentialsFileSourceName}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("defaultLadder = %v, want %v", names, want)
	}
}

func writeSection(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", path)
	return path
}

func authorizeErr(t *testing.T, p *BearerProvider) (string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/v0/beads/context", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Authorize(context.Background(), req)
	return req.Header.Get("Authorization"), err
}

// captureSectionWarnings points the once-per-section warning at a buffer and
// resets which sections have already warned.
func captureSectionWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	sectionWarn.mu.Lock()
	prevTo, prevSeen := sectionWarn.to, sectionWarn.seen
	sectionWarn.to, sectionWarn.seen = &buf, map[string]bool{}
	sectionWarn.mu.Unlock()
	t.Cleanup(func() {
		sectionWarn.mu.Lock()
		sectionWarn.to, sectionWarn.seen = prevTo, prevSeen
		sectionWarn.mu.Unlock()
	})
	return &buf
}

func TestAnUnknownMethodFailsClosedNamingFileSectionAndMethod(t *testing.T) {
	clearCredentialEnvironment(t)
	path := writeSection(t, "[127.0.0.1:8080]\nmethod=x-no-such-method\nclient_id=canary-client\n")
	got, err := authorizeErr(t, NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080")))
	if err == nil {
		t.Fatalf("Authorize sent %q; an unknown method without a password must fail closed", redact(got))
	}
	for _, want := range []string{path, "[127.0.0.1:8080]", `"x-no-such-method"`, "not supported by this bd"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "canary") {
		t.Errorf("the error echoes a value: %v", err)
	}
	if got != "" {
		t.Error("a refused section still set an Authorization header")
	}
}

func TestAnUnknownMethodWithAPasswordUsesItAndWarnsOnce(t *testing.T) {
	clearCredentialEnvironment(t)
	warnings := captureSectionWarnings(t)
	writeSection(t, "[127.0.0.1:8080]\nmethod=x-no-such-method\npassword=canary-legacy-pw\n")
	for range 2 {
		got, err := authorizeErr(t, NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080")))
		if err != nil || got != "Bearer canary-legacy-pw" {
			t.Fatalf("Authorize = %q, %v; want the password used", redact(got), err)
		}
	}
	if n := strings.Count(warnings.String(), "not supported by this bd"); n != 1 {
		t.Errorf("warned %d times, want once:\n%s", n, warnings)
	}
	if strings.Contains(warnings.String(), "canary") {
		t.Errorf("the warning echoes a value: %s", warnings)
	}
}

func TestASplitMethodSectionFailsClosed(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[127.0.0.1:8080]\nmethod=x-no-such-method\n[127.0.0.1:8080]\npassword=canary-split-pw\n")
	got, err := authorizeErr(t, NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080")))
	if err == nil {
		t.Fatalf("Authorize sent %q; a split method section must fail closed", redact(got))
	}
	if strings.Contains(err.Error(), "canary") {
		t.Errorf("the error echoes a value: %v", err)
	}
}

func TestASectionWithoutMethodIsTodaysStaticBearer(t *testing.T) {
	clearCredentialEnvironment(t)
	warnings := captureSectionWarnings(t)
	writeSection(t, "[127.0.0.1:8080]\npassword=canary-static\nunknown_key=ignored\n[127.0.0.1:8080]\npassword=second\n")
	got, err := authorizeErr(t, NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080")))
	if err != nil || got != "Bearer canary-static" {
		t.Fatalf("Authorize = %q, %v; want the first password, as today", redact(got), err)
	}
	if warnings.Len() != 0 {
		t.Errorf("a legacy section warned: %s", warnings)
	}
}

func TestALongMethodNameIsCutOnARuneBoundary(t *testing.T) {
	label := methodLabel(strings.Repeat("a", 63) + "\u00e9" + strings.Repeat("b", 10))
	if strings.Contains(label, `\x`) || !strings.HasSuffix(label, `..."`) {
		t.Errorf("methodLabel = %s; want a clean cut and the ellipsis", label)
	}
}
