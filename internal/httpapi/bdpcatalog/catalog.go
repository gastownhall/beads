// Package bdpcatalog reads a BDP callables catalog and the JSON Schema bundles
// its types resolve in, and validates call arguments against them. It is
// what bd serve's catalog-driven call layer routes and validates by
// (internal/httpapi/bdp_packages.go): the operations a scope may serve, each
// parameter's name, requiredness and type, and nothing hand-written per
// operation.
//
// [EXPERIMENTAL] The one catalog it carries today is asdesired's, vendored at
// a pinned commit of gastownhall/bdp#871 under experimental/asdesired
// (scripts/bdp-asdesired-vendor.sh, PIN there). It is not a bdp checkpoint:
// the RC5 repin (OPS-1491) replaces it with the checkpoint's own catalog, and
// a re-pin to a later commit of the design is one run of that script.
package bdpcatalog

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"
)

// experimentalFiles holds the vendored asdesired catalog.
//
//go:embed experimental/asdesired experimental/demo
var experimentalFiles embed.FS

const experimentalDir = "experimental/asdesired"

// A Catalog is a callables catalog with its schema bundles loaded.
type Catalog struct {
	// Pack is the catalog's `pack` name.
	Pack string
	// Commit is the bdp commit the catalog was vendored from (PIN).
	Commit  string
	ops     map[string]*Operation
	order   []string
	schemas *Schemas
}

// An Operation is one callable: a package member addressed by Path, which
// is `<package>/<name>` (`stdlib/show`, `issue/dep/add`).
type Operation struct {
	Path       string
	CLI        string   // command name, including any parent command segments
	CLIAliases []string // Alternate mounts declared by extern.cli.aliases.
	Package    string
	Name       string
	Safe       bool
	Idempotent bool
	Returns    string
	About      string
	Params     []*Parameter
	byName     map[string]*Parameter
	schemas    *Schemas
}

// A Parameter is one declared parameter, its type expression lowered to a
// schema.
type Parameter struct {
	Name     string
	Type     string
	Required bool
	About    string
	// Metadata is the parameter's metadata, verbatim (extern.cli hints).
	Metadata json.RawMessage
	schema   node
}

// Param is the parameter named name, or nil.
func (o *Operation) Param(name string) *Parameter { return o.byName[name] }

// Validate checks one argument value against the parameter's type. A nil
// error means the value is a member of the type.
func (o *Operation) Validate(p *Parameter, value json.RawMessage) error {
	v, err := decodeValue(value)
	if err != nil {
		return &ValidationError{Reason: "is not JSON: " + err.Error()}
	}
	if e := o.schemas.validate(p.schema, v, "", 0); e != nil {
		return e
	}
	return nil
}

// ValidateType checks a value against a Lumen type expression over the
// catalog's bundles, such as a declared return type.
func (c *Catalog) ValidateType(expr string, value json.RawMessage) error {
	n, err := c.schemas.typeSchema(expr)
	if err != nil {
		return err
	}
	v, err := decodeValue(value)
	if err != nil {
		return &ValidationError{Reason: "is not JSON: " + err.Error()}
	}
	if e := c.schemas.validate(n, v, "", 0); e != nil {
		return e
	}
	return nil
}

// Declares reports whether a type expression names types the catalog's
// bundles declare (or Lumen's built-ins), so that ValidateType can check a
// value against it.
func (c *Catalog) Declares(expr string) bool {
	_, err := c.schemas.typeSchema(expr)
	return err == nil
}

// Op is the operation at path, or nil.
func (c *Catalog) Op(path string) *Operation { return c.ops[path] }

// Ops lists the catalog's operations in its own order.
func (c *Catalog) Ops() []*Operation {
	out := make([]*Operation, 0, len(c.order))
	for _, p := range c.order {
		out = append(out, c.ops[p])
	}
	return out
}

// Asdesired is the vendored asdesired catalog, loaded once.
var Asdesired = sync.OnceValues(func() (*Catalog, error) {
	sub, err := fs.Sub(experimentalFiles, experimentalDir)
	if err != nil {
		return nil, err
	}
	demo, err := fs.Sub(experimentalFiles, "experimental/demo")
	if err != nil {
		return nil, err
	}
	return load(sub, "asdesired.callables.json", demo)
})

// Reflected is the demo pack. Preserve the source catalog identity and
// immutable operation paths so installed clients keep using the same wire API.
const ReflectedPack = "reflected"

var Reflected = sync.OnceValues(func() (*Catalog, error) {
	source, err := Asdesired()
	if err != nil {
		return nil, err
	}
	view := *source
	view.Pack = ReflectedPack
	return &view, nil
})

// Load reads the catalog file and every `*.schema.json` bundle in dir, and the
// commit from dir's PIN when there is one.
func Load(dir fs.FS, catalogFile string) (*Catalog, error) {
	return load(dir, catalogFile, nil)
}

// load applies the optional local experiment without modifying the generated pin.
// A replacement may refine a signature but cannot change a write into a read.
func load(dir fs.FS, catalogFile string, demo fs.FS) (*Catalog, error) {
	schemas := newSchemas()
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".schema.json") {
			continue
		}
		doc, err := fs.ReadFile(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if err := schemas.addBundle(e.Name(), doc); err != nil {
			return nil, err
		}
	}
	raw, err := fs.ReadFile(dir, catalogFile)
	if err != nil {
		return nil, err
	}
	type document struct {
		Pack      string `json:"pack"`
		Callables []struct {
			Path     string `json:"path"`
			CLI      string `json:"cli"`
			Metadata struct {
				Extern struct{ CLI struct{ Aliases []string } }
			}
			Safe       bool   `json:"safe"`
			Idempotent bool   `json:"idempotent"`
			About      string `json:"about"`
			Returns    string `json:"returns"`
			Parameters []struct {
				Name     string          `json:"name"`
				Type     string          `json:"type"`
				Required bool            `json:"required"`
				About    string          `json:"about"`
				Metadata json.RawMessage `json:"metadata"`
			} `json:"parameters"`
		} `json:"callables"`
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", catalogFile, err)
	}
	if demo != nil {
		schema, err := fs.ReadFile(demo, "demo.schema.json")
		if err != nil {
			return nil, err
		}
		if err := schemas.addBundle("demo.schema.json", schema); err != nil {
			return nil, err
		}
		data, err := fs.ReadFile(demo, "demo.callables.json")
		if err != nil {
			return nil, err
		}
		var extra document
		if err := json.Unmarshal(data, &extra); err != nil {
			return nil, err
		}
		if extra.Pack != doc.Pack {
			return nil, fmt.Errorf("wrong demo pack %q", extra.Pack)
		}
		overrides := map[string]bool{}
		for _, op := range extra.Callables {
			overrides[op.Path] = op.Safe
		}
		base := doc.Callables[:0]
		for _, op := range doc.Callables {
			if safe, ok := overrides[op.Path]; ok {
				if safe != op.Safe {
					return nil, fmt.Errorf("%s: demo safety mismatch", op.Path)
				}
				continue
			}
			base = append(base, op)
		}
		doc.Callables = append(base, extra.Callables...)
	}
	c := &Catalog{Pack: doc.Pack, ops: map[string]*Operation{}, schemas: schemas}
	for _, cl := range doc.Callables {
		pkg, name, ok := strings.Cut(cl.Path, "/")
		if !ok || pkg == "" || name == "" || path.Clean(cl.Path) != cl.Path {
			return nil, fmt.Errorf("%s: callable path %q is not <package>/<name>", catalogFile, cl.Path)
		}
		if _, dup := c.ops[cl.Path]; dup {
			return nil, fmt.Errorf("%s: callable %s is declared twice", catalogFile, cl.Path)
		}
		op := &Operation{
			Path: cl.Path, CLI: cl.CLI, CLIAliases: cl.Metadata.Extern.CLI.Aliases, Package: pkg, Name: name,
			Safe: cl.Safe, Idempotent: cl.Idempotent, Returns: cl.Returns, About: cl.About,
			byName: map[string]*Parameter{}, schemas: schemas,
		}
		if _, err := schemas.typeSchema(cl.Returns); err != nil {
			return nil, fmt.Errorf("%s: %s returns: %w", catalogFile, cl.Path, err)
		}
		for _, p := range cl.Parameters {
			if _, dup := op.byName[p.Name]; dup {
				return nil, fmt.Errorf("%s: %s declares parameter %s twice", catalogFile, cl.Path, p.Name)
			}
			sch, err := schemas.typeSchema(p.Type)
			if err != nil {
				return nil, fmt.Errorf("%s: %s parameter %s: %w", catalogFile, cl.Path, p.Name, err)
			}
			param := &Parameter{Name: p.Name, Type: p.Type, Required: p.Required, About: p.About, Metadata: p.Metadata, schema: sch}
			op.Params = append(op.Params, param)
			op.byName[p.Name] = param
		}
		c.ops[cl.Path] = op
		c.order = append(c.order, cl.Path)
	}
	if pin, err := fs.ReadFile(dir, "PIN"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(pin))
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "commit "); ok {
				c.Commit = v
			}
		}
	}
	return c, nil
}
