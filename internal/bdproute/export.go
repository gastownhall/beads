package bdproute

import (
	"fmt"
	"strconv"
)

// This file is bd export on a BDP service: Core's export, the store as a
// stream of JSON lines. What to export is said once, on the first request.
// A service that cuts the stream hands back a cursor, and the next part is
// asked for by that cursor alone (gastownhall/bdp#806).

// lowerExport is bd export: one export request.
func lowerExport(in Input, pr Profile, req *Request) error {
	if _, resumes := in.Flags["cursor"]; resumes {
		return resumeExport(in, req)
	}
	all, infra := false, false
	var where []Condition
	for _, f := range flagNames(in) {
		values := in.Flags[f]
		v := last(values)
		switch f {
		case "all":
			all = true
		case "include-infra":
			infra = true
		case "revisions":
			req.Revisions = true
		case "where":
			for _, text := range values {
				c, err := ParseWhere(text)
				if err != nil {
					return err
				}
				where = append(where, c)
			}
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return fmt.Errorf("--limit %q: want a count of 1 or more", v)
			}
			req.Limit = n
		default:
			return &NotLoweredError{Flag: f, Why: Rules["export"][f].Why}
		}
	}
	if req.Revisions {
		// A history export is a true backup: Core refuses a filter on it.
		if len(where) > 0 {
			return fmt.Errorf("--revisions exports every revision of every resource: --where cannot be given with it")
		}
		return nil
	}
	if all {
		req.Where = where
	} else {
		// Native bd export writes issues, without the gate and
		// infrastructure types. The same frame bd list uses says so.
		tc, err := typeCondition(pr, IssueType)
		if err != nil {
			return err
		}
		req.Where = []Condition{tc}
		hidden := []string{gateType}
		if !infra {
			hidden = append(hidden, infraTypes...)
		}
		for _, t := range hidden {
			req.Where = append(req.Where, Condition{"kind": "compare", "field": []string{"type"}, "op": "ne", "value": t})
		}
		req.Where = append(req.Where, where...)
	}
	for _, c := range req.Where {
		kind, _ := c["kind"].(string)
		if kind != "is-type" && kind != "isType" && !pr.Advertises("list.conditions."+kind) {
			return &NeedsError{"this bd export", "list.conditions." + kind}
		}
	}
	return nil
}

// resumeExport is the next part of an earlier export: its cursor, and at
// most a size.
func resumeExport(in Input, req *Request) error {
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "cursor":
			if v == "" {
				return fmt.Errorf("--cursor: want the cursor an earlier bd export printed")
			}
			req.After = v
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return fmt.Errorf("--limit %q: want a count of 1 or more", v)
			}
			req.Limit = n
		default:
			return fmt.Errorf("--cursor continues an earlier export, whose filter the service already has: --%s cannot be given with it", f)
		}
	}
	return nil
}
