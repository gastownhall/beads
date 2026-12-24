package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// pourRemoteStore is a network client of a remote bd serve (`bd connect`): it
// refuses RunInTransaction, as the HTTP backend does, and records every
// batch-apply request, answering it with minted ids.
type pourRemoteStore struct {
	storage.DoltStorage
	requests []issueops.ApplyBatchRequest
	fail     error
	dropKeys bool // answer a success that reports no ids
	settings map[string]string
}

func (*pourRemoteStore) IsRemoteBackendStore() bool { return true }

func (*pourRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

func (s *pourRemoteStore) GetConfig(_ context.Context, key string) (string, error) {
	return s.settings[key], nil
}

func newPourRemoteStore() *pourRemoteStore {
	return &pourRemoteStore{settings: map[string]string{"issue_prefix": "srv-"}}
}

func (s *pourRemoteStore) BatchApplier() (issueops.BatchApplier, error) { return s, nil }

func (s *pourRemoteStore) ApplyBatch(_ context.Context, req issueops.ApplyBatchRequest) (issueops.ApplyBatchResult, error) {
	s.requests = append(s.requests, req)
	if s.fail != nil {
		return issueops.ApplyBatchResult{}, s.fail
	}
	result := issueops.ApplyBatchResult{Keys: map[string]string{}}
	// As the role does: a named id is kept, and any other is minted.
	for _, item := range req.Items {
		if item.Create != nil {
			id := item.Create.Issue.ID
			if id == "" {
				id = fmt.Sprintf("srv-%d", len(result.Keys)+1)
			}
			result.Keys[item.Create.Key] = id
		}
	}
	if s.dropKeys {
		result.Keys = nil
	}
	return result, nil
}

const remotePourFormula = `formula = "remote-pour"
version = 1
type = "workflow"

[vars.component]
required = true

[vars.owner]
default = "sam"

[[steps]]
id = "build"
title = "Build {{component}}"
description = "Build {{component}} from a clean checkout."
priority = 0
labels = ["ci", "part:{{component}}"]
assignee = "{{owner}}"
metadata = { part = "{{component}}" }

[[steps]]
id = "sign"
title = "Sign off {{component}}"
needs = ["build"]
[steps.gate]
type = "human"
await_id = "sign-{{component}}"
timeout = "24h"

[[steps]]
id = "fanout"
title = "Fan out"

[[steps]]
id = "join"
title = "Join"
needs = ["fanout"]
waits_for = "all-children"
`

// runRemotePour runs `bd mol pour remote-pour` against s and returns what it
// printed on each stream.
func runRemotePour(t *testing.T, s storage.DoltStorage, flags ...string) (stdout, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	formulas := filepath.Join(dir, ".beads", "formulas")
	if err := os.MkdirAll(formulas, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(formulas, "remote-pour.formula.toml"), []byte(remotePourFormula), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	savedStore, savedJSON, savedCtx, savedActor := store, jsonOutput, rootCtx, actor
	savedWrote := commandDidWrite.Load()
	t.Cleanup(func() {
		store, jsonOutput, rootCtx, actor = savedStore, savedJSON, savedCtx, savedActor
		commandDidWrite.Store(savedWrote)
	})
	store, jsonOutput, rootCtx, actor = s, true, context.Background(), "worker"

	cmd := &cobra.Command{}
	cmd.Flags().StringArray("var", nil, "")
	cmd.Flags().Bool("dry-run", false, "")
	cmd.Flags().String("assignee", "", "")
	cmd.Flags().StringSlice("attach", nil, "")
	cmd.Flags().String("attach-type", types.BondTypeSequential, "")
	if err := cmd.ParseFlags(flags); err != nil {
		t.Fatal(err)
	}
	// stdout goes to a file: captureStdout takes the lock captureStderr
	// holds, so the two cannot nest.
	out, ferr := os.Create(filepath.Join(dir, "stdout"))
	if ferr != nil {
		t.Fatal(ferr)
	}
	defer out.Close()
	stderr = captureStderr(t, func() {
		saved := os.Stdout
		os.Stdout = out
		defer func() { os.Stdout = saved }()
		err = runPour(cmd, []string{"remote-pour"})
	})
	printed, ferr := os.ReadFile(out.Name())
	if ferr != nil {
		t.Fatal(ferr)
	}
	return string(printed), stderr, err
}

// createItems indexes a request's create items by title.
func createItems(t *testing.T, req issueops.ApplyBatchRequest) map[string]*issueops.CreateItem {
	t.Helper()
	items := map[string]*issueops.CreateItem{}
	for _, item := range req.Items {
		if item.Kind == issueops.ItemCreate {
			items[item.Create.Issue.Title] = item.Create
		}
	}
	return items
}

// edges renders a request's dep_add items as "source type target" by title.
func edges(t *testing.T, req issueops.ApplyBatchRequest) []string {
	t.Helper()
	titles := map[string]string{}
	var out []string
	for _, item := range req.Items {
		switch item.Kind {
		case issueops.ItemCreate:
			titles[item.Create.Key] = item.Create.Issue.Title
		case issueops.ItemDepAdd:
			source, ok1 := titles[item.DepAdd.Source.Key]
			target, ok2 := titles[item.DepAdd.Target.Key]
			if !ok1 || !ok2 {
				t.Fatalf("edge %+v does not name two earlier creates by key", item.DepAdd)
			}
			out = append(out, fmt.Sprintf("%s %s %s %s", source, item.DepAdd.Type, target, item.DepAdd.Metadata))
		}
	}
	slices.Sort(out)
	return out
}

// remoteMolID is the id a local pour's shape takes under the served prefix.
var remoteMolID = regexp.MustCompile(`^srv-mol-[0-9a-z]{8}$`)

func TestRemotePourIsOneBatchApply(t *testing.T) {
	s := newPourRemoteStore()
	stdout, stderr, err := runRemotePour(t, s, "--var", "component=api", "--assignee", "lead")
	if err != nil {
		t.Fatalf("pour: %v\n%s", err, stderr)
	}
	if len(s.requests) != 1 {
		t.Fatalf("batch-apply requests = %d, want exactly 1", len(s.requests))
	}
	req := s.requests[0]
	if req.Actor != "worker" || req.Provenance != "bd: mol pour remote-pour" {
		t.Errorf("actor %q, provenance %q", req.Actor, req.Provenance)
	}

	creates := createItems(t, req)
	named := map[string]bool{}
	for title, item := range creates {
		issue := item.Issue
		if !remoteMolID.MatchString(issue.ID) || named[issue.ID] {
			t.Errorf("%s: id %q, want a distinct %s", title, issue.ID, remoteMolID)
		}
		named[issue.ID] = true
		if issue.Status != types.StatusOpen || issue.Ephemeral || item.DefaultPriority {
			t.Errorf("%s: status %q ephemeral %v default priority %v", title, issue.Status, issue.Ephemeral, item.DefaultPriority)
		}
		if !issue.CreatedAt.IsZero() || !issue.UpdatedAt.IsZero() {
			t.Errorf("%s: client timestamps sent; the wire refuses them", title)
		}
	}
	if root := creates["remote-pour"]; root == nil || root.Issue.Assignee != "lead" {
		t.Errorf("root = %+v, want it assigned to --assignee", root)
	}
	build := creates["Build api"]
	if build == nil {
		t.Fatalf("no substituted build step in %v", creates)
	}
	if got := build.Issue; got.Description != "Build api from a clean checkout." || got.Priority != 0 ||
		got.Assignee != "sam" || !slices.Equal(got.Labels, []string{"ci", "part:api"}) || string(got.Metadata) != `{"part":"api"}` {
		t.Errorf("build step = priority %d assignee %q labels %v metadata %s description %q",
			got.Priority, got.Assignee, got.Labels, got.Metadata, got.Description)
	}
	var gate *types.Issue
	for _, item := range creates {
		if item.Issue.AwaitType != "" {
			gate = item.Issue
		}
	}
	if gate == nil || gate.AwaitType != "human" || gate.AwaitID != "sign-api" || gate.Timeout.Hours() != 24 {
		t.Errorf("gate = %+v, want a human gate awaiting sign-api for 24h", gate)
	}

	got := edges(t, req)
	for _, want := range []string{
		"Build api parent-child remote-pour ",
		"Sign off api blocks Build api ",
		`Join waits-for Fan out {"gate":"all-children","also_blocks":true}`,
	} {
		if !slices.Contains(got, want) {
			t.Errorf("edges lack %q:\n%s", want, strings.Join(got, "\n"))
		}
	}

	// The printed id map names the server's ids, not the request keys.
	var out struct {
		NewEpicID string            `json:"new_epic_id"`
		IDMapping map[string]string `json:"id_mapping"`
		Created   int               `json:"created"`
		Phase     string            `json:"phase"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("pour output %q: %v", stdout, err)
	}
	if out.Created != len(creates) || len(out.IDMapping) != len(creates) || out.Phase != "liquid" {
		t.Errorf("created %d, mapped %d, phase %q; want %d creates", out.Created, len(out.IDMapping), out.Phase, len(creates))
	}
	for old, id := range out.IDMapping {
		if !named[id] {
			t.Errorf("id_mapping[%q] = %q, want the id the server bound", old, id)
		}
	}
	if out.NewEpicID != out.IDMapping["remote-pour"] || out.NewEpicID == "" {
		t.Errorf("new_epic_id = %q, mapping %v", out.NewEpicID, out.IDMapping)
	}
}

func TestRemotePourDryRunAndVarErrorsSendNothing(t *testing.T) {
	for name, flags := range map[string][]string{
		"dry run":          {"--var", "component=api", "--dry-run"},
		"missing variable": nil,
		"unknown variable": {"--var", "component=api", "--var", "typo=1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPourRemoteStore()
			_, stderr, err := runRemotePour(t, s, flags...)
			if (err == nil) != (name == "dry run") {
				t.Errorf("err = %v\n%s", err, stderr)
			}
			if len(s.requests) != 0 {
				t.Errorf("sent %d requests, want none", len(s.requests))
			}
		})
	}
}

// A client can name a hash id but not allocate a counter one, and cannot name
// any id without the prefix. Both refuse before writing, and the preview
// refuses with them.
func TestRemotePourRefusesIDsItCannotName(t *testing.T) {
	for name, tc := range map[string]struct {
		settings map[string]string
		want     string
	}{
		"counter ids": {map[string]string{"issue_prefix": "srv", "issue_id_mode": "counter"}, "issue_id_mode=counter"},
		"no prefix":   {nil, "reports no issue_prefix"},
	} {
		for mode, extra := range map[string][]string{"pour": nil, "dry run": {"--dry-run"}} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				s := &pourRemoteStore{settings: tc.settings}
				stdout, stderr, err := runRemotePour(t, s, append([]string{"--var", "component=api"}, extra...)...)
				if err == nil || !strings.Contains(stderr, tc.want) {
					t.Errorf("err = %v, stderr %q; want a refusal naming %q", err, stderr, tc.want)
				}
				if stdout != "" || len(s.requests) != 0 {
					t.Errorf("stdout %q, sent %d requests; want neither", stdout, len(s.requests))
				}
			})
		}
	}
}

// A refusal proves nothing was written; a lost answer does not, and a blind
// retry would pour the molecule twice.
func TestRemotePourFailureSaysWhetherAnythingWasWritten(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"server refusal", servedRefusal("applyBatch", http.StatusBadRequest, "invalid_argument", issueops.ErrValidation), false},
		{"missing capability", &issueops.ErrUnsupported{Op: "BatchApplier.ApplyBatch"}, false},
		{"gateway timeout", gatewayAnswer(http.StatusGatewayTimeout), true},
		{"transport", fmt.Errorf("%w: connection reset", wire.ErrServerFault), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPourRemoteStore()
			s.fail = tc.err
			stdout, stderr, err := runRemotePour(t, s, "--var", "component=api")
			var exit *exitError
			if !errors.As(err, &exit) || exit.Code != 1 || stdout != "" {
				t.Fatalf("err = %v, stdout %q; want exit 1 and no result", err, stdout)
			}
			if !strings.Contains(stderr, "pouring proto: ") {
				t.Errorf("stderr = %q", stderr)
			}
			if got := strings.Contains(stderr, "outcome is unknown"); got != tc.unknown {
				t.Errorf("says outcome unknown = %v, want %v: %q", got, tc.unknown, stderr)
			}
		})
	}
}

// --attach goes in the same request as the molecule: each attached proto's
// edge names the new root by key, with the type --attach-type asks for, and
// its ids are left to the server, with no mol infix, as a local attach's are.
func TestRemotePourAttachJoinsTheSameRequest(t *testing.T) {
	proto := func(rootID, title string) *TemplateSubgraph {
		root := &types.Issue{ID: rootID, Title: title, IssueType: types.TypeEpic, Labels: []string{MoleculeLabel}}
		step := &types.Issue{ID: rootID + ".1", Title: title + " step {{component}}", IssueType: types.TypeTask}
		return &TemplateSubgraph{
			Root:         root,
			Issues:       []*types.Issue{root, step},
			Dependencies: []*types.Dependency{{IssueID: step.ID, DependsOnID: root.ID, Type: types.DepParentChild}},
			IssueMap:     map[string]*types.Issue{root.ID: root, step.ID: step},
		}
	}
	for bondType, depType := range map[string]types.DependencyType{
		types.BondTypeSequential:  types.DepBlocks,
		types.BondTypeParallel:    types.DepParentChild,
		types.BondTypeConditional: types.DepConditionalBlocks,
	} {
		t.Run(bondType, func(t *testing.T) {
			var attachments []pourAttachment
			for _, title := range []string{"Extra", "More"} {
				p := proto("p-"+strings.ToLower(title), title)
				attachments = append(attachments, pourAttachment{id: p.Root.ID, issue: p.Root, subgraph: p})
			}
			s := newPourRemoteStore()

			result, attached, err := pourMoleculeRemote(context.Background(), s, "srv", "p-main", proto("p-main", "Main"),
				attachments, map[string]string{"component": "api"}, "", bondType, "worker")
			if err != nil {
				t.Fatalf("pour: %v", err)
			}
			if len(s.requests) != 1 || attached != 4 || result.Created != 2 {
				t.Fatalf("requests %d, attached %d, created %d; want 1, 4, 2", len(s.requests), attached, result.Created)
			}
			creates := createItems(t, s.requests[0])
			got := edges(t, s.requests[0])
			for _, title := range []string{"Extra", "More"} {
				if creates[title+" step api"] == nil {
					t.Fatalf("no substituted %s step in %v", title, creates)
				}
				if id := creates[title].Issue.ID; id != "" {
					t.Errorf("attached root id = %q, want it minted by the server, as a local attach's is", id)
				}
				if want := fmt.Sprintf("%s %s Main ", title, depType); !slices.Contains(got, want) {
					t.Errorf("edges lack %q:\n%s", want, strings.Join(got, "\n"))
				}
			}
		})
	}
}

// A success that does not report an id is an error that says the molecule
// exists, so nobody pours it again.
func TestRemotePourReportsAMissingID(t *testing.T) {
	s := newPourRemoteStore()
	s.dropKeys = true
	stdout, stderr, err := runRemotePour(t, s, "--var", "component=api")
	if err == nil || stdout != "" || !strings.Contains(stderr, "the molecule was created, but the server did not report the id of ") {
		t.Errorf("err = %v, stdout %q, stderr %q", err, stdout, stderr)
	}
}

// The collector only creates and links: anything that would write outside the
// one request is refused.
func TestBatchMolWriterRefusesOtherWrites(t *testing.T) {
	ctx := context.Background()
	w := newBatchMolWriter(newPourRemoteStore(), "srv")
	if err := w.CreateIssue(ctx, &types.Issue{ID: "srv-1", Title: "explicit"}, "worker"); err == nil {
		t.Error("CreateIssue accepted an explicit id")
	}
	for name, err := range map[string]error{
		"UpdateIssue": w.UpdateIssue(ctx, "srv-1", nil, "worker"),
		"CloseIssue":  w.CloseIssue(ctx, "srv-1", "", "worker"),
		"DeleteIssue": w.DeleteIssue(ctx, "srv-1", "worker"),
		"SetConfig":   w.SetConfig(ctx, "k", "v"),
	} {
		if !errors.Is(err, errNotBatched) {
			t.Errorf("%s = %v, want errNotBatched", name, err)
		}
	}
	if len(w.items) != 0 {
		t.Errorf("collected %d items from refused writes", len(w.items))
	}
}
