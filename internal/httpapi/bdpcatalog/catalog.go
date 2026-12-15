// Package bdpcatalog loads complete Lumen package members for dispatch and
// reflection. Source type expressions index the native validation schemas.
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
//go:embed experimental/asdesired
var experimentalFiles embed.FS

const experimentalDir = "experimental/asdesired"

// A Catalog is a package with its schema bundles loaded.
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
	// Member is the compiler output, including body and all metadata.
	Member              json.RawMessage
	Authority, Revision string
	Path                string
	CLI                 string   // command name, including any parent command segments
	CLIAliases          []string // Alternate mounts declared by extern.cli.aliases.
	Package             string
	Name                string
	Safe                bool
	Idempotent          bool
	Returns             string
	About               string
	Params              []*Parameter
	byName              map[string]*Parameter
	schemas             *Schemas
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
	return Load(sub)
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

const AuthorityPrefix = "urn:beads:asdesired:"

// Load joins source types to members by qualified path and parameter name.
// Types never supply metadata, requiredness or operation safety.
func Load(dir fs.FS) (*Catalog, error) {
	const catalogFile = "asdesired.members.json"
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
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(dir, "asdesired.types.json")
	if err != nil {
		return nil, err
	}
	var types map[string]struct {
		Parameters map[string]string
		Returns    string
	}
	if err := json.Unmarshal(data, &types); err != nil {
		return nil, err
	}
	if len(rows) == 0 || len(rows) != len(types) {
		return nil, fmt.Errorf("members and type expressions disagree")
	}
	c := &Catalog{Pack: "asdesired", ops: map[string]*Operation{}, schemas: schemas}
	for _, row := range rows {
		var member struct {
			Type     string
			Metadata struct {
				Extern struct {
					CLI struct {
						Name    string
						Aliases []string
					}
				}
			}
			Body struct {
				PackageAuthority  struct{ ID, Rev string }
				MemberName, About string
				Safe, Idempotent  bool
				Signature         struct {
					Parameters []struct {
						Name, About string
						Required    bool
						Metadata    json.RawMessage
					}
				}
			}
		}
		if err := json.Unmarshal(row, &member); err != nil {
			return nil, err
		}
		b := member.Body
		pkg, ok := strings.CutPrefix(b.PackageAuthority.ID, AuthorityPrefix)
		name := b.MemberName
		key := pkg + "/" + name
		if !ok || member.Type != "operation" || pkg == "" || strings.Contains(pkg, "/") || name == "" || path.Clean(key) != key || b.PackageAuthority.Rev == "" {
			return nil, fmt.Errorf("invalid operation %q", key)
		}
		decl, ok := types[key]
		if !ok || len(decl.Parameters) != len(b.Signature.Parameters) {
			return nil, fmt.Errorf("%s: signature mismatch", key)
		}
		if c.ops[key] != nil {
			return nil, fmt.Errorf("duplicate operation %s", key)
		}
		hint := member.Metadata.Extern.CLI
		cli := hint.Name
		if cli == "" {
			cli = name
		}
		cli = strings.ReplaceAll(strings.Trim(cli, "/"), "/", " ")
		op := &Operation{
			Member: row, Authority: b.PackageAuthority.ID, Revision: b.PackageAuthority.Rev,
			Path: key, CLI: cli, CLIAliases: hint.Aliases, Package: pkg, Name: name,
			Safe: b.Safe, Idempotent: b.Safe || b.Idempotent, Returns: decl.Returns, About: b.About,
			byName: map[string]*Parameter{}, schemas: schemas,
		}
		if _, err := schemas.typeSchema(decl.Returns); err != nil {
			return nil, fmt.Errorf("%s: %s returns: %w", catalogFile, key, err)
		}
		for _, p := range b.Signature.Parameters {
			if _, dup := op.byName[p.Name]; dup {
				return nil, fmt.Errorf("%s: %s declares parameter %s twice", catalogFile, key, p.Name)
			}
			sch, err := schemas.typeSchema(decl.Parameters[p.Name])
			if err != nil {
				return nil, fmt.Errorf("%s: %s parameter %s: %w", catalogFile, key, p.Name, err)
			}
			param := &Parameter{Name: p.Name, Type: decl.Parameters[p.Name], Required: p.Required, About: p.About, Metadata: p.Metadata, schema: sch}
			op.Params = append(op.Params, param)
			op.byName[p.Name] = param
		}
		c.ops[key] = op
		c.order = append(c.order, key)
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
