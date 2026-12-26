package httpclient

import (
	"context"
	"net/http"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// ServesMoleculeAutoClose implements storage.MoleculeAutoCloseProber from the
// handshake: whether this server runs CloseRequest.AutoCloseMolecule.
//
// It is a toRefuse check: `bd close` keeps its client-side assignee refusal
// and drops AutoCloseMolecule on "absent", so a borrowed "absent" is
// confirmed live first. Every caller is in `bd close`, whose live policy
// probe has usually read the context already, so this costs no extra read.
func (s *Store) ServesMoleculeAutoClose(ctx context.Context) (bool, error) {
	return s.servesCapability(ctx, wire.CapCloseAutoCloseMolecule, toRefuse)
}

var _ storage.MoleculeAutoCloseProber = (*Store)(nil)

// ServesMoleculeAdvance implements storage.MoleculeAdvanceProber from the
// handshake: whether this server serves issues.advanceMolecule.
//
// It is a toRefuse check: `bd close --continue` refuses on "absent", and that
// refusal is built in cmd/bd, where no capability backstop drops the cached
// entry, so a borrowed "absent" is confirmed live first.
func (s *Store) ServesMoleculeAdvance(ctx context.Context) (bool, error) {
	token, _ := wire.CapabilityFor(wire.OpAdvanceMolecule)
	return s.servesCapability(ctx, token, toRefuse)
}

var _ storage.MoleculeAdvanceProber = (*Store)(nil)

// requireAutoCloseMolecule refuses, before anything is dialed, a close that
// asks for AutoCloseMolecule against a server that does not advertise
// wire.CapCloseAutoCloseMolecule. The rule runs in ONE place — the server's
// library, inside the step close's transaction — so the client never runs a
// second, client-side copy of it, and it never drops the member and closes the
// step without the molecule either. The refusal is the typed capability error
// (Unsup.Capability names the token).
func (s *Store) requireAutoCloseMolecule(ctx context.Context, op string, requested bool) error {
	if !requested {
		return nil
	}
	return s.requireCapability(ctx, op, wire.CapCloseAutoCloseMolecule)
}

// MoleculeStepper serves the advance-a-molecule role on
// POST /v0/beads/issues/{id}:advanceMolecule.
func (s *Store) MoleculeStepper() (issueops.MoleculeStepper, error) {
	if _, err := s.roleWire("MoleculeStepper"); err != nil {
		return nil, err
	}
	return &httpMoleculeStepper{store: s}, nil
}

// httpMoleculeStepper dials advanceMolecule, where the server's library runs
// the one stepper. Against a server that does not advertise
// issues.advanceMolecule it refuses before dialing with the typed capability
// error; it never composes a client-side copy of the advance.
type httpMoleculeStepper struct{ store *Store }

var _ issueops.MoleculeStepper = (*httpMoleculeStepper)(nil)

func (m *httpMoleculeStepper) Advance(ctx context.Context, req issueops.AdvanceRequest) (issueops.AdvanceResult, error) {
	if err := issueops.ValidateAdvanceRequest(req); err != nil {
		return issueops.AdvanceResult{}, err
	}
	token, _ := wire.CapabilityFor(wire.OpAdvanceMolecule)
	if err := m.store.requireCapability(ctx, "MoleculeStepper.Advance", token); err != nil {
		return issueops.AdvanceResult{}, err
	}

	path, err := wire.IssueMethodPath(req.ClosedStepID, wire.MethodAdvanceMolecule)
	if err != nil {
		return issueops.AdvanceResult{}, err
	}
	body := apigen.AdvanceMoleculeRequest{Actor: req.Actor}
	if req.AutoClaim {
		autoClaim := true
		body.AutoClaim = &autoClaim
	}
	var res apigen.AdvanceMoleculeResponse
	if err := m.store.dispatch(ctx, wire.Request{
		Op:      wire.OpAdvanceMolecule,
		Method:  http.MethodPost,
		Path:    path,
		Body:    body,
		IssueID: req.ClosedStepID,
	}, &res); err != nil {
		return issueops.AdvanceResult{}, m.store.confirmRouteServed(ctx, err, "MoleculeStepper.Advance", token)
	}
	closed := res.ClosedStep
	out := issueops.AdvanceResult{
		ClosedStep: &closed,
		Complete:   res.Complete,
		NextStep:   res.NextStep,
		Claimed:    res.Claimed,
	}
	if res.MoleculeId != nil {
		out.MoleculeID = *res.MoleculeId
	}
	return out, nil
}
