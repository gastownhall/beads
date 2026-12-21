package doltsecure

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// InjectIntoConfig returns raw, the operator's Dolt sql-server YAML config,
// with system_variables.secure_file_priv set to dir, for the launch snapshot of
// a managed proxied server. The edit is textual: it adds one entry, or fills in
// one empty value, and keeps every other byte of raw, so comments, quoting and
// Dolt's ${VAR} placeholders reach Dolt exactly as the operator wrote them.
//
// A secure_file_priv the operator set is theirs, and raw comes back unchanged
// (changed is false), unless replace reports it, as written, as a value an
// earlier bd wrote into a config it generated, which bd replaces with dir. An
// empty one (null or "") counts as unset: "" is MySQL's "no restriction"
// value, never a directory, so bd fills in its own.
//
// A UTF-16 config (one that starts with a UTF-16 byte-order mark, as Windows
// PowerShell writes files) is converted to UTF-8 first, with every '$'
// doubled: Dolt expands no placeholders in UTF-16 text, so each '$' in it is
// literal, and doubling keeps it so in the UTF-8 copy.
//
// It refuses (returns an error) when it cannot make the edit safely: a config
// that is not a YAML mapping, system_variables that is not a mapping,
// secure_file_priv set more than once, or an edit that would not read back as
// exactly raw plus the one setting.
func InjectIntoConfig(raw []byte, dir string, replace func(written string) bool) (out []byte, changed bool, err error) {
	want := ConfigValue(dir)
	quoted, err := yamlQuote(want)
	if err != nil {
		return nil, false, err
	}
	text, err := utf8Text(raw)
	if err != nil {
		return nil, false, err
	}
	// Parse the config as Dolt will see it after expanding its placeholders,
	// which matters where YAML gives '{' and '}' a meaning of their own (a
	// ${VAR} in a flow mapping), with every byte offset kept.
	src := maskPlaceholders(text)
	var before any
	if err := yaml.Unmarshal(src, &before); err != nil {
		return nil, false, fmt.Errorf("parse config: %w", err)
	}
	current, err := genericValue(before)
	if err != nil {
		return nil, false, err
	}
	replacing := false
	if isSet(current) {
		written, isString := current.(string)
		if !isString || replace == nil || !replace(written) || written == want {
			return raw, false, nil
		}
		replacing = true
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, false, fmt.Errorf("parse config: %w", err)
	}
	e := editor{src: src, raw: text, nl: "\n", replacing: replacing}
	if bytes.Contains(text, []byte("\r\n")) {
		e.nl = "\r\n"
	}
	out, err = e.inject(&doc, quoted)
	if err == nil {
		err = verifyInjected(before, out, want)
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot add %s to this config (%w); set system_variables.%s in it to a directory", Variable, err, Variable)
	}
	return out, true, nil
}

// utf8Text returns raw as UTF-8: raw itself, or a UTF-16 config (it starts
// with a UTF-16 byte-order mark) decoded, with each '$' doubled (see
// InjectIntoConfig).
func utf8Text(raw []byte) ([]byte, error) {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return raw, nil
	}
	if len(raw)%2 != 0 {
		return nil, errors.New("the config's UTF-16 text has an odd number of bytes")
	}
	units := make([]uint16, 0, len(raw)/2-1)
	for i := 2; i < len(raw); i += 2 {
		units = append(units, order.Uint16(raw[i:]))
	}
	text := string(utf16.Decode(units))
	if strings.ContainsRune(text, utf8.RuneError) {
		return nil, errors.New("the config is not valid UTF-16")
	}
	return []byte(strings.ReplaceAll(text, "$", "$$")), nil
}

// genericValue returns the secure_file_priv that doc, a config decoded into
// generic values, sets under system_variables, merge keys and aliases
// resolved: what Dolt itself would read.
func genericValue(doc any) (any, error) {
	if doc == nil {
		return nil, nil
	}
	top, ok := asMap(doc)
	if !ok {
		return nil, errors.New("the config is not a YAML mapping")
	}
	sv, present := top["system_variables"]
	if !present || sv == nil {
		return nil, nil
	}
	vars, ok := asMap(sv)
	if !ok {
		return nil, errors.New("system_variables is not a mapping")
	}
	value, _, err := ConfiguredValue(vars)
	return value, err
}

// asMap returns v as a map with string keys, as yaml.v3 decodes a mapping
// into any (map[string]any, or map[any]any when a key is not a string).
func asMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[fmt.Sprint(k)] = val
		}
		return out, true
	}
	return nil, false
}

// verifyInjected checks that out reads back as before, the original config,
// plus secure_file_priv set to want and nothing else changed.
func verifyInjected(before any, out []byte, want string) error {
	var after any
	if err := yaml.Unmarshal(maskPlaceholders(out), &after); err != nil {
		return fmt.Errorf("the edited config does not parse: %w", err)
	}
	got, err := genericValue(after)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("the edited config sets %s to %v", Variable, got)
	}
	if !reflect.DeepEqual(withoutVariable(before), withoutVariable(after)) {
		return errors.New("the edit would change other settings")
	}
	return nil
}

// withoutVariable is doc with secure_file_priv taken out of
// system_variables, and system_variables itself when nothing else is left
// in it.
func withoutVariable(doc any) map[string]any {
	top, _ := asMap(doc)
	out := make(map[string]any, len(top))
	for k, v := range top {
		out[k] = v
	}
	vars, isMap := asMap(out["system_variables"])
	if !isMap {
		if out["system_variables"] == nil {
			delete(out, "system_variables")
		}
		return out
	}
	rest := make(map[string]any, len(vars))
	for k, v := range vars {
		if !strings.EqualFold(k, Variable) {
			rest[k] = v
		}
	}
	if len(rest) == 0 {
		delete(out, "system_variables")
	} else {
		out["system_variables"] = rest
	}
	return out
}

// maskPlaceholders returns raw with every ${...} placeholder Dolt would
// expand (see Dolt's servercfg env interpolation: "$$" escapes a '$', and a
// placeholder ends at the first '}' on its line) replaced by as many 'x's.
func maskPlaceholders(raw []byte) []byte {
	out := append([]byte(nil), raw...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] != '$' {
			continue
		}
		switch out[i+1] {
		case '$':
			i++
		case '{':
			end := i + 2
			for end < len(out) && out[end] != '}' && out[end] != '\n' && out[end] != '\r' {
				end++
			}
			if end < len(out) && out[end] == '}' {
				for j := i; j <= end; j++ {
					out[j] = 'x'
				}
				i = end
			}
		}
	}
	return out
}

// editor splices text into raw at the positions yaml.v3 reports for the nodes
// it parsed src into. src is raw with its placeholders masked: the same
// length, and the same bytes everywhere else.
type editor struct {
	src []byte
	raw []byte
	nl  string
	// replacing is set when the setting has a value bd replaces (see
	// InjectIntoConfig's replace).
	replacing bool
}

// inject adds secure_file_priv: value to the system_variables of the config
// doc is the parse of (src), as one splice of raw.
func (e editor) inject(doc *yaml.Node, value string) ([]byte, error) {
	flowEntry := "{" + Variable + ": " + value + "}"
	if doc.Kind == 0 || len(doc.Content) == 0 {
		// Empty, or comments only: Dolt reads no settings from it.
		out := append([]byte{}, e.raw...)
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, e.nl...)
		}
		return append(out, "system_variables: "+flowEntry+e.nl...), nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("the config is not a YAML mapping")
	}
	svKey, svVal := entry(root, func(k string) bool { return k == "system_variables" })
	switch {
	case svKey == nil:
		return e.insertEntry(root, "system_variables", flowEntry)
	case svVal.Kind == yaml.AliasNode:
		return nil, fmt.Errorf("system_variables is the YAML alias *%s, which bd does not edit", svVal.Value)
	case svVal.Kind == yaml.MappingNode:
		key, val := entry(svVal, func(k string) bool { return strings.EqualFold(k, Variable) })
		if key == nil {
			return e.insertEntry(svVal, Variable, value)
		}
		return e.replaceValue(key, val, value)
	case svVal.Kind == yaml.ScalarNode && svVal.Tag == "!!null":
		return e.replaceValue(svKey, svVal, flowEntry)
	default:
		return nil, errors.New("system_variables is not a mapping")
	}
}

// entry returns the first key of mapping m that match accepts, and its value.
func entry(m *yaml.Node, match func(string) bool) (key, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && match(k.Value) {
			return k, m.Content[i+1]
		}
	}
	return nil, nil
}

// insertEntry adds "key: value" to mapping m: just inside a flow mapping's
// opening brace, or on a line of its own before a block mapping's first key,
// indented as that key is.
func (e editor) insertEntry(m *yaml.Node, key, value string) ([]byte, error) {
	text := key + ": " + value
	if m.Style&yaml.FlowStyle != 0 {
		off, err := e.offset(m.Line, m.Column)
		if err != nil {
			return nil, err
		}
		if e.src[off] != '{' {
			if m.Anchor != "" {
				where := "system_variables"
				if key != Variable {
					where = "the config's top-level mapping"
				}
				return nil, fmt.Errorf("%s carries the YAML anchor &%s, which bd does not edit", where, m.Anchor)
			}
			return nil, errors.New("unexpected flow mapping syntax")
		}
		if len(m.Content) > 0 {
			text += ", "
		}
		return e.splice(off+1, off+1, text), nil
	}
	if len(m.Content) == 0 {
		return nil, errors.New("unexpected empty block mapping")
	}
	first := m.Content[0]
	off, err := e.offset(first.Line, first.Column)
	if err != nil {
		return nil, err
	}
	lineStart := max(bytes.LastIndexByte(e.src[:off], '\n')+1, e.bom())
	indent := e.src[lineStart:off]
	if len(bytes.TrimLeft(indent, " ")) != 0 || !e.startsToken(off, first) {
		return nil, errors.New("unexpected syntax before a mapping's first key")
	}
	return e.splice(off, off, text+e.nl+string(indent)), nil
}

// replaceValue sets the value of key, val (null or ""), to text.
func (e editor) replaceValue(key, val *yaml.Node, text string) ([]byte, error) {
	if e.replacing && val.Kind == yaml.ScalarNode && val.Anchor == "" && val.Value != "" {
		return e.replaceScalar(val, text)
	}
	switch {
	case val.Kind == yaml.AliasNode:
		return nil, fmt.Errorf("%s is set by the YAML alias *%s, which bd does not edit", key.Value, val.Value)
	case val.Anchor != "":
		return nil, fmt.Errorf("the value of %s carries the YAML anchor &%s, which bd does not edit", key.Value, val.Anchor)
	case val.Kind != yaml.ScalarNode:
		return nil, errors.New("unexpected value syntax")
	}
	if val.Tag == "!!null" && val.Value == "" {
		// No value at all ("key:"): add it right after the colon.
		colon, err := e.colonAfter(key)
		if err != nil {
			return nil, err
		}
		return e.splice(colon+1, colon+1, " "+text), nil
	}
	var token string
	switch val.Style {
	case 0:
		token = val.Value // ~, null, Null or NULL
	case yaml.DoubleQuotedStyle:
		token = `"` + val.Value + `"`
	case yaml.SingleQuotedStyle:
		token = `'` + val.Value + `'`
	}
	off, err := e.offset(val.Line, val.Column)
	if err != nil {
		return nil, err
	}
	if val.Value != "" && val.Tag != "!!null" || token == "" || !bytes.HasPrefix(e.src[off:], []byte(token)) {
		return nil, errors.New("unexpected value syntax")
	}
	return e.splice(off, off+len(token), text), nil
}

// replaceScalar replaces val, a one-line scalar with a value, by text.
func (e editor) replaceScalar(val *yaml.Node, text string) ([]byte, error) {
	off, err := e.offset(val.Line, val.Column)
	if err != nil {
		return nil, err
	}
	end := -1
	switch val.Style {
	case 0:
		if !strings.ContainsAny(val.Value, "\r\n") && bytes.HasPrefix(e.src[off:], []byte(val.Value)) {
			end = off + len(val.Value)
		}
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		end = e.quotedEnd(off)
	}
	if end < 0 {
		return nil, errors.New("unexpected value syntax")
	}
	return e.splice(off, end, text), nil
}

// quotedEnd returns the offset just past the quoted scalar that starts at
// off, which must close on its line, or -1.
func (e editor) quotedEnd(off int) int {
	q := e.src[off]
	if q != '"' && q != '\'' {
		return -1
	}
	for i := off + 1; i < len(e.src) && e.src[i] != '\n'; i++ {
		if q == '"' && e.src[i] == '\\' {
			i++
			continue
		}
		if e.src[i] == q {
			if q == '\'' && i+1 < len(e.src) && e.src[i+1] == '\'' {
				i++
				continue
			}
			return i + 1
		}
	}
	return -1
}

// colonAfter returns the offset of the ':' that ends key, a mapping key.
func (e editor) colonAfter(key *yaml.Node) (int, error) {
	off, err := e.offset(key.Line, key.Column)
	if err != nil {
		return 0, err
	}
	if !e.startsToken(off, key) {
		return 0, errors.New("unexpected key syntax")
	}
	end := off + len(key.Value)
	switch key.Style {
	case 0:
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		q := e.src[off]
		end = -1
		for i := off + 1; i < len(e.src) && e.src[i] != '\n'; i++ {
			if q == '"' && e.src[i] == '\\' {
				i++
				continue
			}
			if e.src[i] == q {
				if q == '\'' && i+1 < len(e.src) && e.src[i+1] == '\'' {
					i++
					continue
				}
				end = i + 1
				break
			}
		}
	default:
		end = -1
	}
	if end < 0 {
		return 0, errors.New("unexpected key syntax")
	}
	for end < len(e.src) && (e.src[end] == ' ' || e.src[end] == '\t') {
		end++
	}
	if end >= len(e.src) || e.src[end] != ':' {
		return 0, errors.New("unexpected key syntax")
	}
	return end, nil
}

// startsToken reports whether raw at off starts n's own text: its value for
// a plain scalar, its opening quote for a quoted one.
func (e editor) startsToken(off int, n *yaml.Node) bool {
	switch n.Style {
	case 0:
		return bytes.HasPrefix(e.src[off:], []byte(n.Value))
	case yaml.DoubleQuotedStyle:
		return e.src[off] == '"'
	case yaml.SingleQuotedStyle:
		return e.src[off] == '\''
	}
	return false
}

// bom is the length of the UTF-8 byte-order mark src starts with, if any;
// yaml.v3 does not count it as a column.
func (e editor) bom() int {
	if bytes.HasPrefix(e.src, []byte("\xef\xbb\xbf")) {
		return 3
	}
	return 0
}

// offset converts a yaml.v3 position (1-based line, and column in
// characters) into a byte offset in src, which is also its offset in raw.
func (e editor) offset(line, column int) (int, error) {
	if line < 1 || column < 1 {
		return 0, errors.New("no source position")
	}
	off := e.bom()
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(e.src[off:], '\n')
		if i < 0 {
			return 0, errors.New("source position past the end")
		}
		off += i + 1
	}
	for c := 1; c < column; c++ {
		if off >= len(e.src) || e.src[off] == '\n' {
			return 0, errors.New("source position past the end of its line")
		}
		_, size := utf8.DecodeRune(e.src[off:])
		off += size
	}
	if off >= len(e.src) {
		return 0, errors.New("source position past the end")
	}
	return off, nil
}

// splice returns raw with raw[from:to] replaced by text.
func (e editor) splice(from, to int, text string) []byte {
	out := make([]byte, 0, len(e.raw)+len(text))
	out = append(out, e.raw[:from]...)
	out = append(out, text...)
	return append(out, e.raw[to:]...)
}

// yamlQuote renders s as a YAML double-quoted scalar on one line.
func yamlQuote(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("%s directory %q is not valid UTF-8", Variable, s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x2028 || r == 0x2029 || r == 0xfeff || r == 0xfffe || r == 0xffff:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}
