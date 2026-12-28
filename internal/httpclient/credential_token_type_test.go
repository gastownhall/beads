package httpclient

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// TestTheTokenCommandRefusesADPoPToken: bd cannot sign DPoP proofs, so a
// DPoP-bound token from the HTTP token command is refused rather than sent as
// a bearer the server would reject. Bearer in any case, N_A and an absent type
// are accepted.
func TestTheTokenCommandRefusesADPoPToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("printf fixture is POSIX sh")
	}
	for _, tc := range []struct {
		name, tokenType string
		refused         bool
		wantMsg         string
	}{
		{"absent", "", false, ""},
		{"Bearer", "Bearer", false, ""},
		{"bearer", "bearer", false, ""},
		{"BEARER", "BEARER", false, ""},
		{"N_A", "N_A", false, ""},
		{"padded-Bearer", " Bearer ", false, ""},
		{"DPoP", "DPoP", true, "DPoP-bound token"},
		{"dpop", "dpop", true, "DPoP-bound token"},
		{"DPOP", "DPOP", true, "DPoP-bound token"},
		{"padded-DPoP", " DPoP ", true, "DPoP-bound token"},
		{"nul-DPoP", `DPoP\u0000`, true, "not printable ASCII"},
		{"tab-in-type", `Bea\trer`, true, "not printable ASCII"},
		{"zero-width-in-DPoP", `DP\u200boP`, true, "not printable ASCII"},
		{"bom-before-DPoP", `\ufeffDPoP`, true, "not printable ASCII"},
		{"non-ascii-type", `B\u00e9arer`, true, "not printable ASCII"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearCredentialEnvironment(t)
			envelope := `{"access_token":"canary-tt-` + tc.name + `"`
			if tc.tokenType != "" {
				envelope += `,"token_type":"` + tc.tokenType + `"`
			}
			envelope += `}`
			t.Setenv(TokenCommandEnv, "127.0.0.1=printf '%s' '"+envelope+"'")
			p := NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
			req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/v0/beads/context", nil)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Authorize(context.Background(), req)
			if !tc.refused {
				if err != nil || req.Header.Get("Authorization") != "Bearer canary-tt-"+tc.name {
					t.Fatalf("Authorize = %v, header set=%v; want the token accepted", err, req.Header.Get("Authorization") != "")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("Authorize = %v, want the refusal %q", err, tc.wantMsg)
			}
			if !strings.Contains(err.Error(), TokenCommandEnv) {
				t.Errorf("the refusal does not name the rung: %v", err)
			}
			if strings.Contains(err.Error(), "canary-tt-") {
				t.Errorf("the token leaked into the error: %v", err)
			}
			if req.Header.Get("Authorization") != "" {
				t.Error("a refused DPoP token still set an Authorization header")
			}
		})
	}
}
