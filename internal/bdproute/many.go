package bdproute

import (
	"fmt"
	"strconv"
)

// This file is the commands that change several resources in one request
// (gastownhall/bdp#810): bd delete and bd update with several ids, bd
// batch, and bd label with several ids or labels. Each is one call of a
// standard-library operation, never one request for each resource.

// The standard library operations those commands call.
const BatchOperation = "batch"

// The standard library's delete, by its qualified name (see Facade): it
// deletes one resource or several in one request. Services offered it as
// deleteResources (the stdlib draft, gastownhall/bdp#820) and as
// deleteMany; bd calls the newest name a service offers.
const (
	DeleteOperation          = PackageStdlib + "/delete"
	DeleteResourcesOperation = PackageStdlib + "/deleteResources"
	DeleteManyOperation      = PackageStdlib + "/deleteMany"
)

// ManyArgument is the name of the argument that carries the refs of a
// call of op, a qualified name: resources for the draft's showResources
// and deleteResources, refs for show and delete and the names before the
// draft.
func ManyArgument(op string) string {
	switch op {
	case ShowResourcesOperation, DeleteResourcesOperation:
		return "resources"
	}
	return "refs"
}

// BatchItem is one invocation inside a batch (stdlib.lumen#BatchItem): a
// primitive's name, and its inputs under the names its Core declaration
// gives its parameters. The target is an ordinary argument, `resource`.
type BatchItem struct {
	// ID is bd's label for the item, echoed on its result.
	ID        string          `json:"id"`
	Op        string          `json:"op"`
	Arguments []BatchArgument `json:"arguments"`
}

// BatchArgument is one named input of a batch item.
type BatchArgument struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

func resourceArg(id string) BatchArgument {
	return BatchArgument{Name: "resource", Value: map[string]string{"id": id}}
}

// PatchItem is a lowered patch as a batch item (core.lumen#patch:
// resource, patch, ifRevision, precondition).
func PatchItem(label string, req Request) BatchItem {
	it := BatchItem{ID: label, Op: "patch", Arguments: []BatchArgument{resourceArg(req.ID), {Name: "patch", Value: req.Patch}}}
	if req.IfRevision != "" {
		it.Arguments = append(it.Arguments, BatchArgument{Name: "ifRevision", Value: req.IfRevision})
	}
	if len(req.Precondition) > 0 {
		it.Arguments = append(it.Arguments, BatchArgument{Name: "precondition", Value: req.Precondition})
	}
	return it
}

// CreateItem is a lowered create as a batch item (core.lumen#create:
// requestedId, type, body, metadata). The scope is the batch's own.
func CreateItem(label string, req Request) BatchItem {
	it := BatchItem{ID: label, Op: "create"}
	if req.RequestedID != "" {
		it.Arguments = append(it.Arguments, BatchArgument{Name: "requestedId", Value: map[string]any{"kind": "exact", "value": req.RequestedID}})
	}
	it.Arguments = append(it.Arguments, BatchArgument{Name: "type", Value: req.Type}, BatchArgument{Name: "body", Value: req.Body})
	if req.Metadata != nil {
		it.Arguments = append(it.Arguments, BatchArgument{Name: "metadata", Value: req.Metadata})
	}
	return it
}

// PutItem is a put of a whole resource as a batch item (core.lumen#put:
// resource, type, body).
func PutItem(label, id, typ string, body map[string]any) BatchItem {
	return BatchItem{ID: label, Op: "put", Arguments: []BatchArgument{resourceArg(id), {Name: "type", Value: typ}, {Name: "body", Value: body}}}
}

// DeleteItem is a delete as a batch item (core.lumen#delete: resource,
// precondition).
func DeleteItem(label, id string, precondition []Condition) BatchItem {
	it := BatchItem{ID: label, Op: "delete", Arguments: []BatchArgument{resourceArg(id)}}
	if len(precondition) > 0 {
		it.Arguments = append(it.Arguments, BatchArgument{Name: "precondition", Value: precondition})
	}
	return it
}

// Batch is one atomic call of the standard library's batch over items:
// all commit or none (stdlib.lumen#batch).
func Batch(items []BatchItem) Request {
	return Request{Primitive: "call", Operation: BatchOperation, Items: items, Atomic: true}
}

// distinct is ids with later repeats dropped: a resource named twice is
// changed once.
func distinct(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// LowerUpdateMany is bd update with several ids: the same patch for each,
// as one atomic batch (Choose's "call batch"). An item's label is its
// place in the command line, from 1.
func LowerUpdateMany(in Input, pr Profile) (Request, error) {
	var items []BatchItem
	for i, id := range distinct(in.IDs) {
		one := in
		one.IDs = []string{id}
		req, err := Lower(one, pr)
		if err != nil {
			return Request{}, err
		}
		if req.IfRevision != "" {
			return Request{}, &RefusalError{fmt.Sprintf("--if-revision names one revision, and %d ids have one each: give the ids one at a time", len(in.IDs))}
		}
		items = append(items, PatchItem(strconv.Itoa(i+1), req))
	}
	return Batch(items), nil
}

// LowerDeleteMany is bd delete with several ids: one call of the standard
// library's delete (Choose's "call stdlib/delete", or an earlier name the
// caller puts in Operation). As for one id, the
// command previews unless --force is given, and --force reaps what would
// block a delete where the service tracks such edges.
func LowerDeleteMany(in Input, pr Profile) (Request, error) {
	req := Request{Primitive: "call", Operation: DeleteOperation, Refs: distinct(in.IDs)}
	force := false
	for _, f := range flagNames(in) {
		switch f {
		case "force":
			force = true
		case "dry-run":
			req.DryRun = true
		case "if-revision":
			return Request{}, &RefusalError{fmt.Sprintf("--if-revision names one revision, and %d ids have one each: give the ids one at a time", len(in.IDs))}
		default:
			return Request{}, &NotLoweredError{f, "delete sends only the delete and its guards so far"}
		}
	}
	switch {
	case req.DryRun:
	case force:
		req.Cascade = pr.Advertises("delete.cascade")
	default:
		// Without --force bd previews, and delete has its own dry run.
		req.DryRun = true
	}
	return req, nil
}
