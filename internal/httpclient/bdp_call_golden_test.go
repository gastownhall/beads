package httpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The BDP bridge's request-encoder goldens (v0 bridge piece C2): every
// request in every v0 wire golden (testdata/v0_wire, frozen by
// TestV0ClientRequestsAreFrozen) re-encoded as the BDP call the bdp protocol
// sends for it, under a fixed idempotency key. A v0 golden that changes
// changes its call golden too; regenerate both with BD_UPDATE_GOLDEN=1.

const (
	bdpCallGoldenDir = "testdata/bdp_call"
	bdpCallGoldenKey = "golden-idempotency-key"
)

var v0GoldenRequestRe = regexp.MustCompile(`^=== request (\d+) of (\d+): (\S+)$`)

// v0GoldenRequest is one request block of a v0 wire golden.
type v0GoldenRequest struct {
	op, method, path string
	query            url.Values
	body             []byte
}

// parseV0Golden reads the request blocks renderV0WireTranscript wrote.
func parseV0Golden(text string) ([]v0GoldenRequest, error) {
	var out []v0GoldenRequest
	blocks := strings.Split(text, "\n=== ")
	for i, b := range blocks {
		if i > 0 {
			b = "=== " + b
		}
		lines := strings.Split(strings.TrimRight(b, "\n"), "\n")
		m := v0GoldenRequestRe.FindStringSubmatch(lines[0])
		if m == nil || len(lines) < 2 {
			return nil, fmt.Errorf("block %d: no request header in %q", i+1, lines[0])
		}
		req := v0GoldenRequest{op: m[3], query: url.Values{}}
		var ok bool
		req.method, req.path, ok = strings.Cut(lines[1], " ")
		if !ok {
			return nil, fmt.Errorf("block %d: no request line in %q", i+1, lines[1])
		}
		rest := lines[2:]
		for len(rest) > 0 && strings.HasPrefix(rest[0], "  ?") {
			k, v, _ := strings.Cut(strings.TrimPrefix(rest[0], "  ?"), "=")
			uk, err := url.QueryUnescape(k)
			if err != nil {
				return nil, err
			}
			uv, err := url.QueryUnescape(v)
			if err != nil {
				return nil, err
			}
			req.query.Add(uk, uv)
			rest = rest[1:]
		}
		for j, l := range rest {
			if l == "" {
				req.body = []byte(strings.Join(rest[j+1:], "\n"))
				break
			}
		}
		out = append(out, req)
	}
	return out, nil
}

func renderBDPCallTranscript(reqs []v0GoldenRequest) (string, error) {
	var b strings.Builder
	for i, g := range reqs {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "=== call %d of %d: %s\n", i+1, len(reqs), g.op)
		if g.op == wire.OpWatchEvents {
			// Streams outside Do; the dispatcher refuses it locally.
			fmt.Fprintf(&b, "(not sent: %v)\n", wire.ErrUnsupportedOverBDP)
			continue
		}
		var r wire.Request
		r.Op, r.Method, r.Path = g.op, g.method, g.path
		if len(g.query) > 0 {
			r.Query = g.query
		}
		if len(g.body) > 0 {
			r.Body = json.RawMessage(g.body)
		}
		call, err := wire.EncodeCall(r, bdpCallGoldenKey)
		if err != nil {
			return "", fmt.Errorf("request %d (%s): %w", i+1, g.op, err)
		}
		raw, err := json.Marshal(call)
		if err != nil {
			return "", err
		}
		var indented bytes.Buffer
		if err := json.Indent(&indented, raw, "", "  "); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "POST /%s/-/call\n", wire.CallPath(g.op))
		b.Write(indented.Bytes())
		b.WriteString("\n")
	}
	return b.String(), nil
}

func TestBDPCallGoldens(t *testing.T) {
	update := os.Getenv("BD_UPDATE_GOLDEN") == "1"
	files, err := filepath.Glob(filepath.Join(v0WireGoldenDir, "*.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 62 {
		t.Fatalf("found %d v0 wire goldens, want 62", len(files))
	}
	want := map[string]bool{}
	for _, f := range files {
		name := filepath.Base(f)
		want[name] = true
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		reqs, err := parseV0Golden(string(src))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := renderBDPCallTranscript(reqs)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		path := filepath.Join(bdpCallGoldenDir, name)
		if update {
			if err := os.MkdirAll(bdpCallGoldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		golden, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: read %s (regenerate with BD_UPDATE_GOLDEN=1): %v", name, path, err)
			continue
		}
		if diff := v0WireUnifiedDiff(path, string(golden), got); diff != "" {
			t.Errorf("the BDP call encoding of %s changed.\n%s", name, diff)
		}
	}
	entries, err := os.ReadDir(bdpCallGoldenDir)
	if err != nil && !(update && errors.Is(err, os.ErrNotExist)) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !want[e.Name()] {
			t.Errorf("%s/%s has no v0 wire golden", bdpCallGoldenDir, e.Name())
		}
	}
}
