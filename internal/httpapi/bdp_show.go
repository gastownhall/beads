package httpapi

import (
	"net/http"

	"github.com/steveyegge/beads/issueops"
)

type bdpShowHit struct {
	Ref      bdpRef      `json:"ref"`
	Resource bdpIssueRep `json:"resource"`
}

type bdpMissingRef struct {
	Ref bdpRef `json:"ref"`
}

type bdpShowResult struct {
	Found   []bdpShowHit    `json:"found"`
	Missing []bdpMissingRef `json:"missing"`
}

// bdpShowMany resolves stdlib/show in a single batch. Read each id once,
// then replay the original refs to retain order, scope and duplicates.
func (s *Server) bdpShowMany(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("select") {
		return nil, bdpInvalid("select", "this scope offers no projection")
	}
	if c.has("asOf") {
		return nil, bdpInvalid("asOf", "this scope is unversioned")
	}
	var refs []bdpRef
	if err := c.decode("refs", &refs); err != nil {
		return nil, err
	}
	var current bool
	if err := c.decode("current", &current); err != nil {
		return nil, err
	}
	result := bdpShowResult{Found: []bdpShowHit{}, Missing: []bdpMissingRef{}}
	if current {
		if len(refs) > 0 {
			return nil, bdpInvalid("current", "supply current or refs, not both")
		}
		actor, err := bdpActor(r)
		if err != nil {
			return nil, err
		}
		q, err := s.querier(r)
		if err != nil {
			return nil, err
		}
		id, err := issueops.FindCurrentIssue(r.Context(), q, actor)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return result, nil
		}
		refs = []bdpRef{{ID: id}}
	}
	if len(refs) == 0 {
		return nil, bdpInvalid("refs", "supply at least one ref or current")
	}
	ids := make([]string, 0, len(refs))
	seen := make(map[string]bool)
	for i, ref := range refs {
		if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
			return nil, bdpInvalid("refs", "item %d must name a local id without a revision", i)
		}
		if !seen[ref.ID] {
			ids = append(ids, ref.ID)
			seen[ref.ID] = true
		}
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	batch, err := getter.GetMany(r.Context(), issueops.GetManyRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]bdpIssueRep, len(batch.Issues))
	for _, is := range batch.Issues {
		if is != nil {
			byID[is.ID] = bdpRepOf(is)
		}
	}
	for _, ref := range refs {
		if rep, ok := byID[ref.ID]; ok {
			result.Found = append(result.Found, bdpShowHit{Ref: ref, Resource: rep})
		} else {
			result.Missing = append(result.Missing, bdpMissingRef{Ref: ref})
		}
	}
	return result, nil
}
