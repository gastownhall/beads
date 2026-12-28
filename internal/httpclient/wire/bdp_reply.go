package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// The BDP bridge's reply decoder (v0 bridge piece C3). A BDP `call` answers
// with a Reply whose outcome is one of success, failure, fault or canceled
// (core.lumen#Reply, #Outcome), or, when the call could not run at all, with a
// bare Problem. replyToV0 turns that answer back into the v0 response the v0
// wire would have given, so everything after the transport in Do (the 401
// retry, mapProblem → sentinelFor, the decode into out, the read memo) runs
// unchanged and callers' errors.Is checks see the same sentinels:
//
//   - success: the value is the v0 2xx body;
//   - failure: the error is a v0 problem, verbatim;
//   - fault: the problem's `v0` extension member, when present, is the v0
//     problem verbatim; otherwise the BDP Problem itself stands in, and its
//     Core code falls to mapProblem's status-class default;
//   - a bare Problem takes the fault's path.
//
// A problem's status is its own `status` member when that is an HTTP error
// status, else the HTTP status of the call's answer.

// bdpOutcome is the arm of core.lumen#Outcome the decoder reads.
type bdpOutcome struct {
	Kind    string          `json:"kind"`
	Value   json.RawMessage `json:"value"`
	Error   json.RawMessage `json:"error"`
	Problem json.RawMessage `json:"problem"`
	Reason  string          `json:"reason"`
}

// UnsupportedOutcomeError is a settled call whose outcome arm is not one the
// v0 surface can express: canceled, or an arm this client does not know (the
// Outcome union is open).
type UnsupportedOutcomeError struct {
	Op     string
	Kind   string
	Reason string
}

func (e *UnsupportedOutcomeError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("%s: the BDP call settled as %q (%s), which the v0 surface cannot express", e.Op, e.Kind, e.Reason)
	}
	return fmt.Sprintf("%s: the BDP call settled as %q, which the v0 surface cannot express", e.Op, e.Kind)
}

// replyToV0 translates one answer to a BDP call into the v0 response it
// stands for.
func replyToV0(op string, res *response) (*response, error) {
	var envelope struct {
		Outcome *bdpOutcome `json:"outcome"`
	}
	_ = json.Unmarshal(res.body, &envelope)

	if envelope.Outcome == nil {
		if res.status >= 200 && res.status < 300 {
			return nil, fmt.Errorf("%s: the BDP call answered %d with no outcome", op, res.status)
		}
		if notOffered(res) {
			return nil, &V0NotOfferedError{Op: op}
		}
		// A bare Problem, or not problem+json at all (a proxy's HTML): either
		// way it is what mapProblem already handles for a v0 answer.
		return problemResponse(res, res.body), nil
	}

	o := envelope.Outcome
	switch o.Kind {
	case "success":
		body := o.Value
		if isJSONNull(body) {
			body = nil
		}
		return &response{status: successStatus(res.status), header: res.header, body: body}, nil
	case "failure":
		return problemResponse(res, o.Error), nil
	case "fault":
		return problemResponse(res, v0Problem(o.Problem)), nil
	default:
		return nil, &UnsupportedOutcomeError{Op: op, Kind: o.Kind, Reason: o.Reason}
	}
}

// successStatus is the v0 status a success stands for: the call's own 2xx
// when it gave one (201 when the operation creates), 200 otherwise.
func successStatus(status int) int {
	if status >= 200 && status < 300 {
		return status
	}
	return http.StatusOK
}

// v0Problem is the verbatim v0 problem a BDP Problem carries in its `v0`
// extension member, or the BDP Problem itself when it carries none.
func v0Problem(problem json.RawMessage) json.RawMessage {
	var ext struct {
		V0 json.RawMessage `json:"v0"`
	}
	if json.Unmarshal(problem, &ext) == nil && len(ext.V0) > 0 && bytes.HasPrefix(bytes.TrimSpace(ext.V0), []byte("{")) {
		return ext.V0
	}
	return problem
}

// v0Member is the verbatim v0 document a BDP document carries in its `v0`
// member: a changefeed ChangeEvent's journal record, or a Problem's v0
// problem. A document with no object `v0` member is returned as it is, so a
// payload this client cannot follow still fails as v0's would.
func v0Member(doc []byte) []byte {
	return v0Problem(doc)
}

// problemResponse is a v0 error response carrying problem. Its status is the
// problem's own when that is an HTTP error status, else the call's.
func problemResponse(res *response, problem json.RawMessage) *response {
	problem = v0Problem(problem)
	status := res.status
	var p struct {
		Status int `json:"status"`
	}
	if json.Unmarshal(problem, &p) == nil && p.Status >= 400 && p.Status <= 599 {
		status = p.Status
	}
	if status < 400 {
		// A problem answered with a non-error status: still an error.
		status = http.StatusInternalServerError
	}
	return &response{status: status, header: res.header, body: problem, sentAuth: res.sentAuth}
}

func isJSONNull(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

// notOffered reports a pre-dispatch refusal that means the service has no
// such operation: a bare 404, 405 or 501 whose problem is a BDP one (a
// kebab-case Core code, or none) and carries no v0 problem. A v0 refusal (a
// missing issue, say) rides an outcome, a `v0` member, or is itself a v0
// problem, whose codes are snake_case.
func notOffered(res *response) bool {
	switch res.status {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
	default:
		return false
	}
	var p struct {
		Code string          `json:"code"`
		V0   json.RawMessage `json:"v0"`
	}
	_ = json.Unmarshal(res.body, &p)
	if len(p.V0) > 0 || strings.Contains(p.Code, "_") {
		return false
	}
	return p.Code == "" || strings.Contains(p.Code, "-")
}
