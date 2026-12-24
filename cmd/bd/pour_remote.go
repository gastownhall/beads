package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/idgen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// pourAttachment is one --attach proto of a pour, loaded.
type pourAttachment struct {
	id       string
	issue    *types.Issue
	subgraph *TemplateSubgraph
}

// batchMolWriter runs a clone against a remote backend (`bd connect`), which
// has no client-side transaction to open. It collects the clone's creates and
// edges and sends them as ONE BatchApplier request, which the server applies
// all or nothing. A collected issue has no id until then, so CreateIssue gives
// it the request key that edges, and the clone's id mapping, name it by.
type batchMolWriter struct {
	molReader
	idPrefix string // the served workspace's issue prefix
	items    []issueops.ApplyItem
	pending  map[string]*types.Issue
}

var _ molWriter = (*batchMolWriter)(nil)

func newBatchMolWriter(r molReader, idPrefix string) *batchMolWriter {
	return &batchMolWriter{molReader: r, idPrefix: idPrefix, pending: map[string]*types.Issue{}}
}

// remoteMolIDLength is the longest hash a server mints. A server picks a length
// from its row count, which a client does not have.
const remoteMolIDLength = 8

// remoteIDPrefix returns the prefix a client may name ids under on the served
// workspace, or refuses: counter ids are allocated by the server alone, and the
// batch request cannot ask it for one under an infix.
func remoteIDPrefix(ctx context.Context, r configReader) (string, error) {
	mode, err := r.GetConfig(ctx, "issue_id_mode")
	if err != nil {
		return "", fmt.Errorf("reading issue_id_mode: %w", err)
	}
	if mode == "counter" {
		return "", errors.New("this workspace numbers its ids (issue_id_mode=counter), which cannot be done over `bd connect`; nothing was written")
	}
	prefix, err := r.GetConfig(ctx, issueops.SettingKeyIssuePrefix)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", issueops.SettingKeyIssuePrefix, err)
	}
	if prefix = strings.TrimSuffix(prefix, "-"); prefix == "" {
		return "", fmt.Errorf("the server reports no %s; nothing was written", issueops.SettingKeyIssuePrefix)
	}
	return prefix, nil
}

func (w *batchMolWriter) CreateIssue(_ context.Context, issue *types.Issue, actor string) error {
	if issue.ID != "" {
		return fmt.Errorf("a batched clone cannot create the explicit id %q", issue.ID)
	}
	create := *issue
	// The server stamps both; the wire has no member for either.
	create.CreatedAt, create.UpdatedAt = time.Time{}, time.Time{}

	n := len(w.pending) + 1
	// The wire has no member for IDPrefix, and a server minting an id without
	// it would not give the `<prefix>-mol-<hash>` a local pour gives. So such
	// an issue is named here, through the wire's create-only id: a taken id
	// refuses the whole request.
	if issue.IDPrefix != "" {
		create.ID = idgen.GenerateHashID(w.idPrefix+"-"+issue.IDPrefix, create.Title, create.Description, actor, time.Now(), remoteMolIDLength, n)
	}
	// '#' is in no issue id, so a key cannot be mistaken for one.
	key := fmt.Sprintf("new#%d", n)
	w.items = append(w.items, issueops.ApplyItem{
		Kind:   issueops.ItemCreate,
		Create: &issueops.CreateItem{Key: key, Issue: &create},
	})
	issue.ID = key
	w.pending[key] = issue
	return nil
}

func (w *batchMolWriter) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	ref := func(id string) issueops.Ref {
		if _, ok := w.pending[id]; ok {
			return issueops.Ref{Key: id}
		}
		return issueops.Ref{ID: id}
	}
	w.items = append(w.items, issueops.ApplyItem{
		Kind: issueops.ItemDepAdd,
		DepAdd: &issueops.DepAddItem{
			Source:   ref(dep.IssueID),
			Target:   ref(dep.DependsOnID),
			Type:     dep.Type,
			Metadata: dep.Metadata,
			ThreadID: dep.ThreadID,
		},
	})
	return nil
}

// GetIssue also answers for the collected issues, which --attach reads back.
func (w *batchMolWriter) GetIssue(ctx context.Context, id string) (*types.Issue, error) {
	if issue, ok := w.pending[id]; ok {
		return issue, nil
	}
	return w.molReader.GetIssue(ctx, id)
}

// A clone only creates and links. Anything else would be a write outside the
// request, so it is refused.
var errNotBatched = errors.New("not supported in a batched clone")

func (w *batchMolWriter) UpdateIssue(context.Context, string, map[string]interface{}, string) error {
	return errNotBatched
}
func (w *batchMolWriter) CloseIssue(context.Context, string, string, string) error {
	return errNotBatched
}
func (w *batchMolWriter) DeleteIssue(context.Context, string, string) error { return errNotBatched }
func (w *batchMolWriter) SetConfig(context.Context, string, string) error   { return errNotBatched }

// pourMoleculeRemote is runPour's spawn and attach on a remote backend. Unlike
// the direct route, which attaches in transactions of their own, the molecule
// and every attachment go in one request.
func pourMoleculeRemote(ctx context.Context, s storage.DoltStorage, protoID string, subgraph *TemplateSubgraph, attachments []pourAttachment, vars map[string]string, assignee, attachType, actorName string) (*InstantiateResult, int, error) {
	applier, err := s.BatchApplier()
	if err != nil {
		return nil, 0, fmt.Errorf("pouring proto: %w", err)
	}
	idPrefix, err := remoteIDPrefix(ctx, s)
	if err != nil {
		return nil, 0, fmt.Errorf("pouring proto: %w", err)
	}
	w := newBatchMolWriter(s, idPrefix)
	result, err := cloneSubgraphInto(ctx, w, subgraph, CloneOptions{
		Vars:     vars,
		Assignee: assignee,
		Actor:    actorName,
		Prefix:   types.IDPrefixMol,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("pouring proto: %w", err)
	}

	totalAttached := 0
	if len(attachments) > 0 {
		spawnedMol, err := w.GetIssue(ctx, result.NewEpicID)
		if err != nil {
			return nil, 0, fmt.Errorf("loading spawned mol: %w", err)
		}
		for _, attach := range attachments {
			bond, err := bondProtoMolAttachInto(ctx, w, attach.subgraph, attach.issue, spawnedMol, attachType, vars, "", actorName, false, true)
			if err != nil {
				return nil, 0, fmt.Errorf("attaching %s: %w", attach.id, err)
			}
			totalAttached += bond.Spawned
		}
	}

	applied, err := applier.ApplyBatch(ctx, issueops.ApplyBatchRequest{
		Actor:      actorName,
		Items:      w.items,
		Provenance: fmt.Sprintf("bd: mol pour %s", protoID),
	})
	if err != nil {
		if !remoteWriteRefused(err) {
			// A lost answer: the server may have committed the request.
			return nil, 0, fmt.Errorf("pouring proto: %w\nthe outcome is unknown: the molecule may have been created, whole; check `bd list` before pouring again", err)
		}
		return nil, 0, fmt.Errorf("pouring proto: %w", err)
	}
	commandDidWrite.Store(true)

	for oldID, key := range result.IDMapping {
		id, ok := applied.Keys[key]
		if !ok {
			return nil, 0, fmt.Errorf("pouring proto: the molecule was created, but the server did not report the id of %s", oldID)
		}
		result.IDMapping[oldID] = id
	}
	result.NewEpicID = result.IDMapping[subgraph.Root.ID]
	return result, totalAttached, nil
}
