//go:build cgo

// cgo only: see help_contract_test.go. The list pins the cgo build's tree; the
// !cgo build replaces the federation subtree with a stub (federation_nocgo.go).

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Visible flags stay visible.

const (
	helpContractPinsPath  = "testdata/help_contract/visible_flags.txt"
	helpContractPinsRegen = "BD_UPDATE_GOLDEN=1 CGO_ENABLED=1 go test -tags gms_pure_go ./cmd/bd -run '^TestHelpContractVisibleFlags$'"
)

const helpContractPinsHeader = `# Visible flags of every bd command, by the help section that lists them.
# A tool that parses bd's --help output relies on each flag listed here
# staying visible on its command, in the same section. TestHelpContractVisibleFlags
# fails when a listed flag is hidden, removed or moved to the other section,
# or when its command is gone or no longer reached by its path. Commands and
# flags that are not listed pass.
#
# Add the current tree's visible flags (this never removes a line):
#   ` + helpContractPinsRegen + `
# Removing a line is a deliberate edit to this file, reviewed as one.
#
# command path<TAB>Flags or Global Flags<TAB>--flag
`

// helpContractPin is one line of the visible-flags list.
type helpContractPin struct {
	Path, Section, Flag string
}

func (p helpContractPin) String() string { return p.Path + "\t" + p.Section + "\t--" + p.Flag }

// helpContractSection names the help section a flag is listed in.
func helpContractSection(inherited bool) string {
	if inherited {
		return "Global Flags"
	}
	return "Flags"
}

// helpContractVisiblePins lists every visible flag of every command whose
// help is cobra's, except cobra's own help flag (HelpFlagIsCobras keeps it).
func helpContractVisiblePins(tree helpContractTree) []helpContractPin {
	var out []helpContractPin
	for _, c := range tree.Commands {
		if c.DisableFlagParsing {
			continue
		}
		for _, f := range c.Flags {
			if f.Hidden || f.ByCobra {
				continue
			}
			out = append(out, helpContractPin{c.Path, helpContractSection(f.Inherited), f.Name})
		}
	}
	return out
}

func helpContractParsePins(data []byte) ([]helpContractPin, error) {
	var out []helpContractPin
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || (fields[1] != "Flags" && fields[1] != "Global Flags") || !strings.HasPrefix(fields[2], "--") || fields[0] == "" {
			return nil, fmt.Errorf("line %d is not <command path><TAB>Flags|Global Flags<TAB>--flag: %q", i+1, line)
		}
		out = append(out, helpContractPin{fields[0], fields[1], strings.TrimPrefix(fields[2], "--")})
	}
	return out, nil
}

// helpContractFormatPins renders pins, sorted and without duplicates, under
// the file header.
func helpContractFormatPins(pins []helpContractPin) []byte {
	lines := make([]string, 0, len(pins))
	for _, p := range pins {
		lines = append(lines, p.String())
	}
	sort.Strings(lines)
	lines = slices.Compact(lines)
	return []byte(helpContractPinsHeader + strings.Join(lines, "\n") + "\n")
}

// helpContractMergePins is pinned plus every current pin it lacks: the
// regeneration only ever adds.
func helpContractMergePins(pinned, current []helpContractPin) []helpContractPin {
	return append(append([]helpContractPin(nil), pinned...), current...)
}

// helpContractPinProblems lists every pinned flag the tree no longer shows
// where the pin says, and why.
func helpContractPinProblems(pinned []helpContractPin, tree helpContractTree) []string {
	byPath := map[string]helpContractCommand{}
	for _, c := range tree.Commands {
		byPath[c.Path] = c
	}
	var out []string
	reported := map[string]bool{}
	pathProblem := func(path, msg string) {
		if !reported[path] {
			reported[path] = true
			out = append(out, path+": "+msg)
		}
	}
	for _, p := range pinned {
		c, ok := byPath[p.Path]
		switch {
		case !ok:
			pathProblem(p.Path, "the command is gone (it has listed visible flags)")
			continue
		case c.DisableFlagParsing:
			pathProblem(p.Path, "the command no longer parses flags, so its help is not cobra's")
			continue
		case c.RoutesTo != c.Path:
			pathProblem(p.Path, "typing the path reaches "+c.RoutesTo)
			continue
		}
		var here, other *helpContractFlag
		for i := range c.Flags {
			f := &c.Flags[i]
			if f.Name != p.Flag {
				continue
			}
			if helpContractSection(f.Inherited) == p.Section {
				here = f
			} else {
				other = f
			}
		}
		switch {
		case here != nil && !here.Hidden:
		case here != nil:
			out = append(out, fmt.Sprintf("%s: --%s is hidden (listed under %s)", p.Path, p.Flag, p.Section))
		case other != nil && !other.Hidden:
			out = append(out, fmt.Sprintf("%s: --%s moved from %s to %s", p.Path, p.Flag, p.Section, helpContractSection(other.Inherited)))
		case other != nil:
			out = append(out, fmt.Sprintf("%s: --%s moved from %s to %s and is hidden", p.Path, p.Flag, p.Section, helpContractSection(other.Inherited)))
		default:
			out = append(out, fmt.Sprintf("%s: --%s is gone (listed under %s)", p.Path, p.Flag, p.Section))
		}
	}
	return out
}

// TestHelpContractVisibleFlags fails when a flag the visible-flags list pins
// is no longer visible where the list says: on its command, in the same help
// section, on a command its path still reaches. The list covers every command
// bd parses flags for, so it holds every flag a parsing tool can see, on every
// route to it (each ancestor of a command is listed too). Commands and flags
// the list does not have pass; BD_UPDATE_GOLDEN=1 adds them and never removes
// a line.
func TestHelpContractVisibleFlags(t *testing.T) {
	pkgDir := helpContractPackageDir(t)
	tree := helpContractLiveTree(t)
	path := filepath.Join(pkgDir, helpContractPinsPath)
	update := helpContractUpdating()
	var pinned []helpContractPin
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if pinned, err = helpContractParsePins(data); err != nil {
			t.Fatalf("%s: %v", helpContractPinsPath, err)
		}
	case update && errors.Is(err, fs.ErrNotExist):
	default:
		t.Fatalf("read %s (generate it with %s): %v", helpContractPinsPath, helpContractPinsRegen, err)
	}
	current := helpContractVisiblePins(tree)
	if update {
		merged := helpContractFormatPins(helpContractMergePins(pinned, current))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, merged, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("updated %s", helpContractPinsPath)
	}
	problems := helpContractPinProblems(pinned, tree)
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) > 0 {
		t.Logf("%d pinned flags are no longer visible where %s lists them. If that is intended, delete their lines by hand: regeneration never removes one.", len(problems), helpContractPinsPath)
	}
	if !update {
		known := map[helpContractPin]bool{}
		for _, p := range pinned {
			known[p] = true
		}
		n := 0
		for _, p := range current {
			if !known[p] {
				n++
			}
		}
		if n > 0 {
			t.Logf("%d visible flags are not pinned yet; add them with %s", n, helpContractPinsRegen)
		}
	}
}
