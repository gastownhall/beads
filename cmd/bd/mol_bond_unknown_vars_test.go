package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/formula"
	"github.com/steveyegge/beads/internal/types"
)

// cookedProtoOperand is a proto operand cooked from a formula, the only shape
// whose known var set is complete.
func cookedProtoOperand(sg *TemplateSubgraph) *molBondOperand {
	sg.Root = &types.Issue{ID: "proto-root", IsTemplate: true}
	return &molBondOperand{subgraph: sg, cooked: true}
}

// dbProtoOperand is a proto operand loaded from the database: the template
// flag marks it a proto, and DeclaredVarsKnown stays false.
func dbProtoOperand(text string) *molBondOperand {
	sg := dbVarSubgraph(text)
	sg.Root = &types.Issue{ID: "db-proto", IsTemplate: true}
	return &molBondOperand{subgraph: sg}
}

// labelOnlyProtoOperand carries the template label but not IsTemplate, as a
// compound proto does: isProto says proto, bondsAsProto says molecule.
func labelOnlyProtoOperand() *molBondOperand {
	op := molOperand("label-proto")
	op.subgraph.Root.Labels = []string{MoleculeLabel}
	op.subgraph.Root.Title = "Proto {{who}}"
	return op
}

func molOperand(id string) *molBondOperand {
	issue := &types.Issue{ID: id, Title: "a molecule {{not_a_var_source}}"}
	return &molBondOperand{subgraph: &TemplateSubgraph{
		Root:     issue,
		Issues:   []*types.Issue{issue},
		IssueMap: map[string]*types.Issue{id: issue},
	}}
}

func TestCheckMolBondVars(t *testing.T) {
	declared := map[string]formula.VarDef{"worker": {Default: strPtr("ace")}}
	armProto := func() *molBondOperand {
		return cookedProtoOperand(formulaVarRefSubgraph("Work for {{worker}}", declared, "fast"))
	}

	tests := []struct {
		name     string
		a, b     *molBondOperand
		childRef string
		vars     map[string]string
		wantErr  []string // substrings; nil means accepted
	}{
		{
			name: "no vars",
			a:    armProto(), b: molOperand("m-1"),
		},
		{
			name: "proto+mol: a declared var",
			a:    armProto(), b: molOperand("m-1"),
			vars: map[string]string{"worker": "bob"},
		},
		{
			name: "proto+mol: a condition var the cook consumed",
			a:    armProto(), b: molOperand("m-1"),
			vars: map[string]string{"fast": "true"},
		},
		{
			name: "proto+mol: a typo is refused and the known names listed",
			a:    armProto(), b: molOperand("m-1"),
			vars:    map[string]string{"wroker": "bob"},
			wantErr: []string{"unknown variables: wroker", "available: fast, worker"},
		},
		{
			name: "mol+proto: the proto on the right is checked too",
			a:    molOperand("m-1"), b: armProto(),
			vars:    map[string]string{"wroker": "bob"},
			wantErr: []string{"unknown variables: wroker"},
		},
		{
			name: "several unknown names are all reported, sorted",
			a:    armProto(), b: molOperand("m-1"),
			vars:    map[string]string{"zz": "1", "aa": "2", "worker": "bob"},
			wantErr: []string{"unknown variables: aa, zz"},
		},
		{
			name: "a var only --ref uses is consumable",
			a:    armProto(), b: molOperand("m-1"),
			childRef: "arm-{{who}}",
			vars:     map[string]string{"who": "ace"},
		},
		{
			name: "a --ref var named like a handlebars keyword is consumable",
			a:    armProto(), b: molOperand("m-1"),
			childRef: "arm-{{index}}",
			vars:     map[string]string{"index": "3"},
		},
		{
			name: "a --ref var does not excuse a typo beside it",
			a:    armProto(), b: molOperand("m-1"),
			childRef: "arm-{{who}}",
			vars:     map[string]string{"who": "ace", "wh0": "x"},
			wantErr:  []string{"unknown variables: wh0"},
		},
		{
			name: "a proto loaded from the database stands the check down",
			a:    dbProtoOperand("Work for {{worker}}"), b: molOperand("m-1"),
			vars: map[string]string{"declared_but_unused_in_text": "x"},
		},
		{
			name: "proto+proto: a name either formula consumes passes",
			a:    armProto(),
			b:    cookedProtoOperand(varSubgraph("Deploy {{env}}", nil)),
			vars: map[string]string{"env": "prod", "worker": "bob"},
		},
		{
			name:    "proto+proto: a name neither formula consumes is refused",
			a:       armProto(),
			b:       cookedProtoOperand(varSubgraph("Deploy {{env}}", nil)),
			vars:    map[string]string{"evn": "prod"},
			wantErr: []string{"unknown variables: evn", "available: env, fast, worker"},
		},
		{
			name: "proto+proto: one database proto stands the check down",
			a:    armProto(), b: dbProtoOperand("Deploy {{env}}"),
			vars: map[string]string{"evn": "prod"},
		},
		{
			name: "mol+mol: nothing consumes vars and nothing is checked",
			a:    molOperand("m-1"), b: molOperand("m-2"),
			vars: map[string]string{"anything": "x"},
		},
		{
			name: "a proto marked only by its label bonds as a molecule, so it is not checked",
			a:    labelOnlyProtoOperand(), b: molOperand("m-1"),
			vars: map[string]string{"anything": "x"},
		},
		{
			name:     "proto+proto: --ref spawns no arm, so it excuses nothing",
			a:        armProto(),
			b:        cookedProtoOperand(varSubgraph("Deploy {{env}}", nil)),
			childRef: "arm-{{who}}",
			vars:     map[string]string{"who": "ace"},
			wantErr:  []string{"unknown variables: who"},
		},
		{
			name:    "a missing required var is reported before the unknown one",
			a:       cookedProtoOperand(varSubgraph("Deploy {{env}}", map[string]formula.VarDef{"env": {}})),
			b:       molOperand("m-1"),
			vars:    map[string]string{"evn": "prod"},
			wantErr: []string{"missing required variables: env (use --var)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkMolBondVars(tt.a, tt.b, tt.childRef, tt.vars)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("checkMolBondVars() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkMolBondVars() = nil, want an error containing %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestCheckMolBondVarsDoesNotMutateVars(t *testing.T) {
	vars := map[string]string{"who": "ace", "worker": "bob"}
	proto := cookedProtoOperand(varSubgraph("Work for {{worker}}", nil))
	if err := checkMolBondVars(proto, molOperand("m-1"), "arm-{{who}}", vars); err != nil {
		t.Fatalf("checkMolBondVars() = %v", err)
	}
	if len(vars) != 2 || vars["who"] != "ace" || vars["worker"] != "bob" {
		t.Fatalf("caller's vars changed: %v", vars)
	}
}

const unknownVarsArmFormula = `formula = "unknown-vars-arm"
version = 1
type = "workflow"

[vars.worker]
description = "worker name"
default = "ace"

[vars.fast]
description = "skip review"
default = "false"

[[steps]]
id = "work"
title = "Work for {{worker}}"

[[steps]]
id = "review"
title = "Review"
condition = "{{fast}} == false"
`

// writeSearchableFormulas is writeSearchableFormula for several formulas in one
// GT_ROOT.
func writeSearchableFormulas(t *testing.T, formulas map[string]string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".beads", "formulas")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir formulas dir: %v", err)
	}
	for name, body := range formulas {
		if err := os.WriteFile(filepath.Join(dir, name+".formula.toml"), []byte(body), 0o644); err != nil {
			t.Fatalf("write formula %s: %v", name, err)
		}
	}
	t.Setenv("GT_ROOT", root)
}

const unknownVarsDeployFormula = `formula = "unknown-vars-deploy"
version = 1
type = "workflow"

[[steps]]
id = "deploy"
title = "Deploy to {{env}}"
`

// The proxied planner with an empty served database finds both operands as
// formulas, so this checks a formula+formula (compound proto) plan from the
// proxied planner without Dolt; TestProxiedServerMolBond covers the route.
func TestProxiedBondPlanRefusesUnknownVars(t *testing.T) {
	writeSearchableFormulas(t, map[string]string{
		"unknown-vars-arm":    unknownVarsArmFormula,
		"unknown-vars-deploy": unknownVarsDeployFormula,
	})
	installDryrunProbe(t)

	in := molBondInput{
		argA: "unknown-vars-arm", argB: "unknown-vars-deploy",
		bondType: types.BondTypeSequential,
	}
	plan, err := planMolBondProxied(t.Context(), in)
	if err != nil {
		t.Fatalf("planMolBondProxied: %v", err)
	}
	defer plan.Close()

	in.vars = map[string]string{"env": "prod", "fast": "true"}
	if err := checkMolBondPlanVars(plan, in); err != nil {
		t.Fatalf("plan check refused vars the bond consumes: %v", err)
	}

	in.vars = map[string]string{"evn": "prod"}
	err = checkMolBondPlanVars(plan, in)
	if err == nil {
		t.Fatal("plan check accepted a --var neither formula can consume")
	}
	if want := "unknown variables: evn (available: env, fast, worker)"; err.Error() != want {
		t.Fatalf("plan check error = %q, want %q", err, want)
	}
}

const unknownVarsRequiredFormula = `formula = "unknown-vars-required"
version = 1
type = "workflow"

[vars.env]
description = "target environment"
required = true

[[steps]]
id = "deploy"
title = "Deploy to {{env}}"
`

// With no --var there is nothing to check, so a dry run previews the bond
// even when a formula has a required var with no value.
func TestProxiedBondDryRunWithoutVarsPreviews(t *testing.T) {
	writeSearchableFormulas(t, map[string]string{
		"unknown-vars-required": unknownVarsRequiredFormula,
		"unknown-vars-deploy":   unknownVarsDeployFormula,
	})
	installDryrunProbe(t)

	in := molBondInput{
		argA: "unknown-vars-required", argB: "unknown-vars-deploy",
		bondType: types.BondTypeSequential,
		dryRun:   true,
	}
	out := captureStdout(t, func() error {
		return runMolBondProxiedServer(t.Context(), in)
	})
	if !strings.Contains(out, "Dry run: bond unknown-vars-required + unknown-vars-deploy") {
		t.Fatalf("dry run without --var did not preview the bond; stdout:\n%s", out)
	}
}

// On a proto+mol bond the check reports a missing required var, but only once
// some --var is passed; with none the check passes.
func TestBondPlanChecksRequiredVarsOnlyWithVars(t *testing.T) {
	writeSearchableFormula(t, "unknown-vars-required", unknownVarsRequiredFormula)

	// The dry-run probe serves no issues, so the plan is built by hand.
	mol := &types.Issue{ID: "m-1", Title: "a molecule"}
	plan := &molBondPlan{
		a: &molBondDiscovery{operand: "unknown-vars-required", formula: "unknown-vars-required"},
		b: &molBondDiscovery{operand: mol.ID, issue: mol},
	}
	in := molBondInput{argA: "unknown-vars-required", argB: mol.ID, bondType: types.BondTypeSequential}
	if err := checkMolBondPlanVars(plan, in); err != nil {
		t.Fatalf("proto+mol plan check without --var = %v, want nil", err)
	}
	in.vars = map[string]string{"env_note": "x"}
	err := checkMolBondPlanVars(plan, in)
	if err == nil || !strings.Contains(err.Error(), "missing required variables: env") {
		t.Fatalf("proto+mol plan check with a --var = %v, want the required var reported", err)
	}
}

const unknownVarsMissingAspectFormula = `formula = "unknown-vars-missing-aspect"
version = 1
type = "workflow"

[[steps]]
id = "work"
title = "Work"

[compose]
aspects = ["unknown-vars-no-such-aspect"]
`

// A formula that resolves but fails the cook for a reason other than its vars
// stands the --var check down; the served materializer reports the cook
// failure itself.
func TestProxiedBondPlanStandsDownOnNonVarCookFailure(t *testing.T) {
	writeSearchableFormulas(t, map[string]string{
		"unknown-vars-missing-aspect": unknownVarsMissingAspectFormula,
		"unknown-vars-deploy":         unknownVarsDeployFormula,
	})
	installDryrunProbe(t)

	in := molBondInput{
		argA: "unknown-vars-missing-aspect", argB: "unknown-vars-deploy",
		bondType: types.BondTypeSequential,
	}
	plan, err := planMolBondProxied(t.Context(), in)
	if err != nil {
		t.Fatalf("planMolBondProxied: %v", err)
	}
	defer plan.Close()

	in.vars = map[string]string{"evn": "prod"}
	if err := checkMolBondPlanVars(plan, in); err != nil {
		t.Fatalf("plan check = %v, want it stood down for a cook that fails on its aspect", err)
	}

	_, realErr := materializeServedMolBondOperand(t.Context(), nil, plan.a, in.vars)
	if realErr == nil || !strings.Contains(realErr.Error(), "unknown-vars-no-such-aspect") {
		t.Fatalf("real bond error = %v, want the missing aspect named", realErr)
	}
}
