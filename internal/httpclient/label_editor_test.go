package httpclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// The unit half of the LabelEditor client leg: the preflight (no composed
// fallback), the request rules, and the projection of each answer, over the
// real wire client against a doctored server. The contract itself runs
// against a real bd serve in served_label_editor_test.go.

// labelStub is a doctored bd serve: a handshake advertising caps, and the two
// label routes answering each POST with the canned reply for its path.
type labelStub struct {
	mu      sync.Mutex
	posts   []string // raw bodies, in arrival order
	paths   []string
	replies map[string]string // path -> 200 JSON body
	status  int               // non-zero: answer every POST with this problem status
	problem string
}

func (h *labelStub) store(t *testing.T, caps ...string) *Store {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wire.PathContext {
			ctx := v0Context("proj-labels")
			ctx.Capabilities = caps
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ctx)
			return
		}
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.posts = append(h.posts, string(body))
		h.paths = append(h.paths, r.URL.Path)
		reply, ok := h.replies[r.URL.Path]
		status, problem := h.status, h.problem
		h.mu.Unlock()
		if status != 0 {
			w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, problem)
			return
		}
		if r.Method != http.MethodPost || !ok {
			t.Errorf("an unexpected request reached the server: %s %s %s", r.Method, r.URL.Path, body)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := wire.New(base, nil, wire.Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return New(Target{BaseURL: base}, client, nil)
}

func (h *labelStub) postCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.posts)
}

func labelEditorOf(t *testing.T, s *Store) issueops.LabelEditor {
	t.Helper()
	role, err := s.LabelEditor()
	if err != nil {
		t.Fatalf("LabelEditor(): %v", err)
	}
	return role
}

// A server that does not advertise the token is refused before the dial,
// NAMING the token: there is no composed fallback over batchApply or
// per-issue updates, because that would change the write's meaning.
func TestLabelEditorAgainstAServerWithoutTheTokenRefusesBeforeTheDial(t *testing.T) {
	stub := &labelStub{}
	// An older server: every composable write is advertised, the label ops
	// are not.
	s := stub.store(t, "issues.get", "issues.list", "issues.update", "issues.batchApply")

	for _, test := range []struct {
		token string
		call  func() error
	}{
		{"labels.rename", func() error {
			_, err := labelEditorOf(t, s).RenameLabel(t.Context(), issueops.RenameLabelRequest{OldLabel: "a", NewLabel: "b", Actor: "w"})
			return err
		}},
		{"labels.rename", func() error {
			_, _, _, err := s.RenameLabel(t.Context(), "a", "b", "w")
			return err
		}},
		{"labels.propagate", func() error {
			_, err := labelEditorOf(t, s).PropagateLabel(t.Context(), issueops.PropagateLabelRequest{ParentID: "bd-1", Label: "a", Actor: "w"})
			return err
		}},
	} {
		err := test.call()
		var capErr *wire.CapabilityError
		if !errors.As(err, &capErr) || capErr.Capability != test.token {
			t.Errorf("on an old server = %v, want *wire.CapabilityError naming %s", err, test.token)
		}
		var unsupported *storage.ErrUnsupported
		if !errors.As(err, &unsupported) || unsupported.Capability != test.token {
			t.Errorf("on an old server = %v, want it to unwrap to *storage.ErrUnsupported{Capability: %s}", err, test.token)
		}
	}
	if n := stub.postCount(); n != 0 {
		t.Errorf("%d POSTs reached an old server, want 0", n)
	}
}

func TestRenameLabelSendsOneRequestAndProjectsTheAnswer(t *testing.T) {
	stub := &labelStub{replies: map[string]string{
		wire.PathLabelsRename: `{"renamed":3,"merged":1,"ids":["bd-1","bd-2","bd-w1"]}`,
	}}
	s := stub.store(t, "labels.rename")

	renamed, merged, ids, err := s.RenameLabel(t.Context(), " area:old ", "area:new", "worker")
	if err != nil {
		t.Fatalf("RenameLabel: %v", err)
	}
	if renamed != 3 || merged != 1 || !reflect.DeepEqual(ids, []string{"bd-1", "bd-2", "bd-w1"}) {
		t.Errorf("RenameLabel = %d, %d, %v; want 3, 1, [bd-1 bd-2 bd-w1]", renamed, merged, ids)
	}
	if len(stub.posts) != 1 || stub.paths[0] != wire.PathLabelsRename {
		t.Fatalf("requests = %v, want exactly one POST %s", stub.paths, wire.PathLabelsRename)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(stub.posts[0]), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"old_label": "area:old", "new_label": "area:new", "actor": "worker"}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("sent %v, want %v (labels trimmed by the shared validator)", body, want)
	}
}

// No carriers answers nil ids, exactly as the local body does.
func TestRenameLabelNoCarriersIsNilIDs(t *testing.T) {
	stub := &labelStub{replies: map[string]string{wire.PathLabelsRename: `{"renamed":0,"merged":0,"ids":[]}`}}
	s := stub.store(t, "labels.rename")
	renamed, merged, ids, err := s.RenameLabel(t.Context(), "a", "b", "w")
	if err != nil || renamed != 0 || merged != 0 || ids != nil {
		t.Errorf("RenameLabel = %d, %d, %#v, %v; want 0, 0, nil, nil", renamed, merged, ids, err)
	}
}

func TestPropagateLabelProjectsEveryChild(t *testing.T) {
	stub := &labelStub{replies: map[string]string{
		wire.PathLabelsPropagate: `{"parent_id":"bd-1","label":"area:x","children":[{"id":"bd-1.1","added":true},{"id":"bd-1.2","added":false}]}`,
	}}
	s := stub.store(t, "labels.propagate")
	got, err := labelEditorOf(t, s).PropagateLabel(t.Context(), issueops.PropagateLabelRequest{ParentID: "bd-1", Label: " area:x ", Actor: "w"})
	if err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	want := issueops.PropagateLabelResult{ParentID: "bd-1", Label: "area:x", Children: []issueops.PropagatedChild{
		{ID: "bd-1.1", Added: true}, {ID: "bd-1.2", Added: false},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("PropagateLabel = %+v, want %+v", got, want)
	}
	if !strings.Contains(stub.posts[0], `"label":"area:x"`) || !strings.Contains(stub.posts[0], `"parent_id":"bd-1"`) {
		t.Errorf("sent %s, want the trimmed label and the exact parent", stub.posts[0])
	}
}

func TestPropagateLabelMissingParentIsNotFound(t *testing.T) {
	stub := &labelStub{status: http.StatusNotFound, problem: `{"type":"about:blank","title":"Not Found","status":404,"code":"not_found","detail":"no issue or wisp with that id"}`}
	s := stub.store(t, "labels.propagate")
	_, err := labelEditorOf(t, s).PropagateLabel(t.Context(), issueops.PropagateLabelRequest{ParentID: "bd-9", Label: "x", Actor: "w"})
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("PropagateLabel of a missing parent = %v, want storage.ErrNotFound", err)
	}
}

// The request rules are the store bodies' own validator, run before the dial:
// a request the role contract calls invalid never reaches the server.
func TestLabelEditorRefusesBeforeTheDial(t *testing.T) {
	stub := &labelStub{}
	s := stub.store(t, "labels.rename", "labels.propagate")
	editor := labelEditorOf(t, s)
	for name, call := range map[string]func() error{
		"same label": func() error {
			_, err := editor.RenameLabel(t.Context(), issueops.RenameLabelRequest{OldLabel: "a", NewLabel: " a ", Actor: "w"})
			if !errors.Is(err, issueops.ErrRenameLabelSameName) {
				t.Errorf("same label = %v, want ErrRenameLabelSameName", err)
			}
			return err
		},
		"reserved rename": func() error {
			_, err := editor.RenameLabel(t.Context(), issueops.RenameLabelRequest{OldLabel: "a", NewLabel: "provides:x", Actor: "w"})
			if !errors.Is(err, issueops.ErrReservedLabel) {
				t.Errorf("reserved = %v, want ErrReservedLabel", err)
			}
			return err
		},
		"reserved propagate": func() error {
			_, err := editor.PropagateLabel(t.Context(), issueops.PropagateLabelRequest{ParentID: "bd-1", Label: "provides:x", Actor: "w"})
			return err
		},
		"empty label": func() error {
			_, err := editor.PropagateLabel(t.Context(), issueops.PropagateLabelRequest{ParentID: "bd-1", Label: " ", Actor: "w"})
			return err
		},
		"no parent": func() error {
			_, err := editor.PropagateLabel(t.Context(), issueops.PropagateLabelRequest{Label: "x", Actor: "w"})
			return err
		},
		"no actor": func() error {
			_, err := editor.RenameLabel(t.Context(), issueops.RenameLabelRequest{OldLabel: "a", NewLabel: "b"})
			return err
		},
	} {
		if err := call(); !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("%s = %v, want ErrValidation", name, err)
		}
	}
	if n := stub.postCount(); n != 0 {
		t.Errorf("%d POSTs reached the server, want 0", n)
	}
}
