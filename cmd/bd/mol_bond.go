package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/formula"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

var molBondCmd = &cobra.Command{
	Use:     "bond <A> <B>",
	Aliases: []string{"fart"}, // Easter egg: molecules can produce gas
	Short:   "Bond two protos or molecules together",
	Long: `Bond two protos or molecules to create a compound.

The bond command is polymorphic - it handles different operand types:

  formula + formula → cook both, compound proto
  formula + proto   → cook formula, compound proto
  formula + mol     → cook formula, spawn and attach
  proto + proto     → compound proto (reusable template)
  proto + mol       → spawn proto, attach to molecule
  mol + proto       → spawn proto, attach to molecule
  mol + mol         → join into compound molecule

Formula names (e.g., mol-polecat-arm) are cooked inline as ephemeral protos.
This avoids needing pre-cooked proto beads in the database.

Bond types:
  sequential (default) - B runs after A completes
  parallel            - B runs alongside A
  conditional         - B runs only if A fails

  With --ref, the spawned proto arm is nested inside the molecule operand
  rather than ordered against it - whichever side of the bond that is - so a
  sequential --ref arm carries no ordering: it is ready as soon as it is
  spawned. Ordering a nested arm against its own container is unsatisfiable
  in both directions (the arm waits for the molecule to close; the molecule
  cannot close while it holds an open arm). --ref is refused with --type
  conditional, which has no safe degradation - omit --ref to bond a
  conditional arm as a sibling.

Phase control:
  By default, spawned protos follow the target's phase:
  - Attaching to mol (Ephemeral=false) → spawns as persistent (Ephemeral=false)
  - Attaching to ephemeral issue (Ephemeral=true) → spawns as ephemeral (Ephemeral=true)

  Override with:
  --pour  Force spawn as liquid (persistent, Ephemeral=false)
  --ephemeral  Force spawn as vapor (ephemeral, Ephemeral=true, excluded from Dolt sync via dolt_ignore)

Dynamic bonding (Christmas Ornament pattern):
  Use --ref to specify a custom child reference with variable substitution.
  This creates IDs like "parent.child-ref" instead of random hashes.

  Example:
    bd mol bond mol-worker-arm bd-patrol --ref arm-{{worker_name}} --var worker_name=ace
    # Creates: bd-patrol.arm-ace (and children like bd-patrol.arm-ace.capture)

Use cases:
  - Found important bug during patrol? Use --pour to persist it
  - Need ephemeral diagnostic on persistent feature? Use --ephemeral
  - Spawning per-worker arms on a patrol? Use --ref for readable IDs

Examples:
  bd mol bond mol-feature mol-deploy                    # Compound proto
  bd mol bond mol-feature mol-deploy --type parallel    # Run in parallel
  bd mol bond mol-feature bd-abc123                     # Attach proto to molecule
  bd mol bond bd-abc123 bd-def456                       # Join two molecules
  bd mol bond mol-critical-bug wisp-patrol --pour       # Persist found bug
  bd mol bond mol-temp-check bd-feature --ephemeral          # Ephemeral diagnostic
  bd mol bond mol-arm bd-patrol --ref arm-{{name}} --var name=ace  # Dynamic child ID`,
	Args:          cobra.ExactArgs(2),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMolBond,
}

// BondResult holds the result of a bond operation
type BondResult struct {
	ResultID   string            `json:"result_id"`
	ResultType string            `json:"result_type"` // "compound_proto" or "compound_molecule"
	BondType   string            `json:"bond_type"`
	Spawned    int               `json:"spawned,omitempty"`    // Number of issues spawned (if proto was involved)
	IDMapping  map[string]string `json:"id_mapping,omitempty"` // Old ID -> new ID for spawned issues
}

func runMolBond(cmd *cobra.Command, args []string) error {
	CheckReadonly("mol bond")

	evt := metrics.NewCommandEvent("mol-bond")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	in, err := gatherMolBondInput(cmd, args)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	if usesProxiedServer() {
		return runMolBondProxiedServer(rootCtx, in)
	}

	ctx := rootCtx

	if store == nil {
		return HandleErrorRespectJSON("no database connection")
	}

	plan, err := planMolBond(ctx, store, in)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	defer plan.Close()

	// Checked before the writable reopen, so a refused --var never opens a
	// routed rig for writing, and dry-run refuses it as execution does.
	if err := checkMolBondPlanVars(plan, in); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	// Dry-run uses the exact same read-only discovery and store-policy
	// validation as execution. It stops before writable reopen; a formula
	// operand is cooked only in memory, and only by checkMolBondPlanVars when
	// --var is set.
	if in.dryRun {
		renderMolBondDryRun(in, plan.a.issue, plan.a.formula, plan.b.issue, plan.b.formula)
		return nil
	}

	// Close foreign read handles before opening the one accepted target home
	// writable. Rejected cross-store bonds therefore never writable-open a
	// foreign rig (and cannot trigger its open-time migrations).
	plan.Close()

	activeStore, closeActiveStore, err := openMolBondHome(ctx, store, plan)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	defer closeActiveStore()

	return executeMolBond(ctx, activeStore, plan, in)
}

// molBondPlan is a bond that passed read-only validation: both operands'
// discoveries, and the issue and logical store that pin the mutation.
type molBondPlan struct {
	a, b           *molBondDiscovery
	targetID       string
	targetStoreKey string
}

// Close releases the discoveries' read-only handles. It is idempotent.
func (p *molBondPlan) Close() {
	p.a.Close()
	p.b.Close()
}

// planMolBond discovers both operands and validates their store homes, all
// through read-only handles, so a rejected bond never opens a foreign rig
// writable.
func planMolBond(ctx context.Context, localStore storage.DoltStorage, in molBondInput) (*molBondPlan, error) {
	return planMolBondWith(in, dependencyStoreKey(localStore), func(operand string) (*molBondDiscovery, error) {
		return discoverMolBondOperand(ctx, localStore, operand, in.vars)
	})
}

// planMolBondWith is the planner both routes share: discover discovers one
// operand read-only, and defaultKey is the home of a formula-only bond.
func planMolBondWith(in molBondInput, defaultKey string, discover func(operand string) (*molBondDiscovery, error)) (*molBondPlan, error) {
	discA, err := discover(in.argA)
	if err != nil {
		return nil, err
	}
	discB, err := discover(in.argB)
	if err != nil {
		discA.Close()
		return nil, err
	}
	plan := &molBondPlan{a: discA, b: discB}
	plan.targetID, plan.targetStoreKey, err = validateMolBondHomesFrom(defaultKey, discA, discB)
	if err != nil {
		plan.Close()
		return nil, err
	}
	return plan, nil
}

// openMolBondHome opens the bond's validated home for writing: the local store,
// or the routed target reopened writable. A routed home gets the
// external-dependency policy and nothing else, as wireExternalDependencyPolicy
// asks of routed stores: the bond writes into another rig, so the launching
// workspace's hooks and telemetry do not apply to it. An auto-route arrives
// with the policy already applied.
func openMolBondHome(ctx context.Context, localStore storage.DoltStorage, plan *molBondPlan) (storage.DoltStorage, func(), error) {
	if plan.targetID == "" || plan.targetStoreKey == dependencyStoreKey(localStore) {
		return localStore, func() {}, nil
	}
	return reopenMolBondHome(plan, func() (*RoutedResult, error) {
		return resolveAndGetIssueForMutation(ctx, localStore, plan.targetID)
	})
}

// reopenMolBondHome opens the plan's routed home writable through reopen and
// refuses a handle onto any other logical store before the bond writes.
func reopenMolBondHome(plan *molBondPlan, reopen func() (*RoutedResult, error)) (storage.DoltStorage, func(), error) {
	rr, err := reopen()
	if err != nil {
		return nil, nil, err
	}
	if err := verifyMolBondWritableHome(rr, plan.targetStoreKey); err != nil {
		rr.Close()
		return nil, nil, err
	}
	home := rr.Store
	if !externaldeps.Applied(home) {
		home = wireExternalDependencyPolicy(home)
	}
	return home, rr.Close, nil
}

// executeMolBond materializes the planned operands in the bond's opened home,
// bonds them there, and renders the result.
func executeMolBond(ctx context.Context, home storage.DoltStorage, plan *molBondPlan, in molBondInput) error {
	opA, opB, err := materializeMolBondOperands(ctx, home, plan, in.vars)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	result, err := bondMolBondOperands(ctx, home, opA, opB, in)
	if err != nil {
		return HandleErrorRespectJSON("bonding: %v", err)
	}

	return renderMolBondResult(result, opA.subgraph.Root.ID, opB.subgraph.Root.ID, in.ephemeral, in.pour)
}

// materializeMolBondOperands re-reads both operands in the bond's home and
// cooks any formula operand in memory.
func materializeMolBondOperands(ctx context.Context, activeStore storage.DoltStorage, plan *molBondPlan, vars map[string]string) (*molBondOperand, *molBondOperand, error) {
	opA, err := materializeMolBondOperand(ctx, activeStore, plan.a, vars)
	if err != nil {
		return nil, nil, err
	}
	opB, err := materializeMolBondOperand(ctx, activeStore, plan.b, vars)
	if err != nil {
		return nil, nil, err
	}
	return opA, opB, nil
}

// bondMolBondOperands runs the bond operation the two operand types select.
func bondMolBondOperands(ctx context.Context, activeStore storage.DoltStorage, opA, opB *molBondOperand, in molBondInput) (*BondResult, error) {
	issueA, issueB := opA.subgraph.Root, opB.subgraph.Root
	aIsProto, bIsProto := opA.bondsAsProto(), opB.bondsAsProto()

	// Dispatch based on operand types
	// All operations use activeStore; phase flags determine ephemeral vs persistent.
	switch {
	case aIsProto && bIsProto:
		// Compound protos are templates - always persistent
		// Note: Proto+proto bonding from formulas is a DB operation, not in-memory
		return bondProtoProto(ctx, activeStore, issueA, issueB, in.bondType, in.customTitle, currentActor())
	case aIsProto:
		if opA.cooked {
			return bondProtoMolWithSubgraph(ctx, activeStore, opA.subgraph, issueA, issueB, in.bondType, in.vars, in.childRef, currentActor(), in.ephemeral, in.pour)
		}
		return bondProtoMol(ctx, activeStore, issueA, issueB, in.bondType, in.vars, in.childRef, currentActor(), in.ephemeral, in.pour)
	case bIsProto:
		if opB.cooked {
			return bondProtoMolWithSubgraph(ctx, activeStore, opB.subgraph, issueB, issueA, in.bondType, in.vars, in.childRef, currentActor(), in.ephemeral, in.pour)
		}
		return bondMolProto(ctx, activeStore, issueA, issueB, in.bondType, in.vars, in.childRef, currentActor(), in.ephemeral, in.pour)
	default:
		return bondMolMol(ctx, activeStore, issueA, issueB, in.bondType, currentActor())
	}
}

type molBondInput struct {
	argA        string
	argB        string
	bondType    string
	customTitle string
	dryRun      bool
	vars        map[string]string
	ephemeral   bool
	pour        bool
	childRef    string
}

func gatherMolBondInput(cmd *cobra.Command, args []string) (molBondInput, error) {
	in := molBondInput{argA: args[0], argB: args[1]}
	in.bondType, _ = cmd.Flags().GetString("type")
	in.customTitle, _ = cmd.Flags().GetString("as")
	in.dryRun, _ = cmd.Flags().GetBool("dry-run")
	in.ephemeral, _ = cmd.Flags().GetBool("ephemeral")
	in.pour, _ = cmd.Flags().GetBool("pour")
	in.childRef, _ = cmd.Flags().GetString("ref")

	if in.ephemeral && in.pour {
		return in, fmt.Errorf("cannot use both --ephemeral and --pour")
	}
	if in.bondType != types.BondTypeSequential && in.bondType != types.BondTypeParallel && in.bondType != types.BondTypeConditional {
		return in, fmt.Errorf("invalid bond type '%s', must be: sequential, parallel, or conditional", in.bondType)
	}
	if err := refuseConditionalRefArm(in.bondType, in.childRef); err != nil {
		return in, err
	}

	varFlags, _ := cmd.Flags().GetStringArray("var")
	vars, err := parseVarFlags(varFlags)
	if err != nil {
		return in, err
	}
	in.vars = vars
	return in, nil
}

func renderMolBondDryRun(in molBondInput, issueA *types.Issue, formulaA string, issueB *types.Issue, formulaB string) {
	idA := in.argA
	idB := in.argB
	aIsProto := false
	bIsProto := false

	if issueA != nil {
		idA = issueA.ID
		aIsProto = isProto(issueA)
	}
	if issueB != nil {
		idB = issueB.ID
		bIsProto = isProto(issueB)
	}
	if formulaA != "" {
		aIsProto = true
	}
	if formulaB != "" {
		bIsProto = true
	}

	fmt.Printf("\nDry run: bond %s + %s\n", idA, idB)
	if formulaA != "" {
		fmt.Printf("  A: %s (formula → will cook as proto)\n", formulaA)
	} else if issueA != nil {
		fmt.Printf("  A: %s (%s)\n", issueA.Title, operandType(aIsProto))
	}
	if formulaB != "" {
		fmt.Printf("  B: %s (formula → will cook as proto)\n", formulaB)
	} else if issueB != nil {
		fmt.Printf("  B: %s (%s)\n", issueB.Title, operandType(bIsProto))
	}
	fmt.Printf("  Bond type: %s\n", in.bondType)
	if in.ephemeral {
		fmt.Printf("  Phase override: vapor (--ephemeral)\n")
	} else if in.pour {
		fmt.Printf("  Phase override: liquid (--pour)\n")
	}
	if in.childRef != "" {
		resolvedRef := substituteVariables(in.childRef, in.vars)
		fmt.Printf("  Child ref: %s (resolved: %s)\n", in.childRef, resolvedRef)
	}
	if aIsProto && bIsProto {
		fmt.Printf("  Result: compound proto\n")
		if in.customTitle != "" {
			fmt.Printf("  Custom title: %s\n", in.customTitle)
		}
	} else if aIsProto || bIsProto {
		fmt.Printf("  Result: spawn proto, attach to molecule\n")
	} else {
		fmt.Printf("  Result: compound molecule\n")
	}
	if formulaA != "" || formulaB != "" {
		fmt.Printf("\n  Note: Cooked formulas are ephemeral and deleted after bonding.\n")
	}
}

func renderMolBondResult(result *BondResult, idA, idB string, ephemeral, pour bool) error {
	if jsonOutput {
		return outputJSON(result)
	}

	fmt.Printf("%s Bonded: %s + %s\n", ui.RenderPass("✓"), idA, idB)
	fmt.Printf("  Result: %s (%s)\n", result.ResultID, result.ResultType)
	if result.Spawned > 0 {
		fmt.Printf("  Spawned: %d issues\n", result.Spawned)
	}
	if ephemeral {
		fmt.Printf("  Phase: vapor (ephemeral, Ephemeral=true)\n")
	} else if pour {
		fmt.Printf("  Phase: liquid (persistent, Ephemeral=false)\n")
	}
	return nil
}

// isProto checks if an issue is a proto (has the template label)
func isProto(issue *types.Issue) bool {
	for _, label := range issue.Labels {
		if label == MoleculeLabel {
			return true
		}
	}
	return false
}

// operandType returns a human-readable type string
func operandType(isProtoIssue bool) string {
	if isProtoIssue {
		return "proto"
	}
	return "molecule"
}

// bondProtoProto bonds two protos to create a compound proto
func bondProtoProto(ctx context.Context, s storage.DoltStorage, protoA, protoB *types.Issue, bondType, customTitle, actorName string) (*BondResult, error) {
	var result *BondResult
	err := transact(ctx, s, fmt.Sprintf("bd: bond protos %s + %s", protoA.ID, protoB.ID), func(tx storage.Transaction) error {
		r, err := bondProtoProtoInto(ctx, storeMolWriter{DoltStorage: s, tx: tx}, protoA, protoB, bondType, customTitle, actorName)
		if err != nil {
			return err
		}
		result = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func bondProtoProtoInto(ctx context.Context, w molWriter, protoA, protoB *types.Issue, bondType, customTitle, actorName string) (*BondResult, error) {
	// Create compound proto: a new root that references both protos as children
	// The compound root will be a new issue that ties them together
	compoundTitle := fmt.Sprintf("Compound: %s + %s", protoA.Title, protoB.Title)
	if customTitle != "" {
		compoundTitle = customTitle
	}

	// Create compound root issue. The molecule label travels IN the create
	// rather than in a write of its own: a create decides which table the row
	// goes to, and carrying the labels with it means one decision places both.
	// The separate write this replaces was made through molWriter.AddLabel,
	// whose two implementations each resolved the plane again by a different
	// predicate, so the row and its label were free to disagree.
	compound := &types.Issue{
		Title:       compoundTitle,
		Description: fmt.Sprintf("Compound proto bonding %s and %s", protoA.ID, protoB.ID),
		Status:      types.StatusOpen,
		Priority:    minPriority(protoA.Priority, protoB.Priority),
		IssueType:   types.TypeEpic,
		Labels:      []string{MoleculeLabel},
		BondedFrom: []types.BondRef{
			{SourceID: protoA.ID, BondType: bondType, BondPoint: ""},
			{SourceID: protoB.ID, BondType: bondType, BondPoint: ""},
		},
	}
	if err := w.CreateIssue(ctx, compound, actorName); err != nil {
		return nil, fmt.Errorf("creating compound: %w", err)
	}
	compoundID := compound.ID

	// Add parent-child dependencies from compound to both proto roots
	depA := &types.Dependency{
		IssueID:     protoA.ID,
		DependsOnID: compoundID,
		Type:        types.DepParentChild,
	}
	if err := w.AddDependency(ctx, depA, actorName); err != nil {
		return nil, fmt.Errorf("linking proto A: %w", err)
	}

	depB := &types.Dependency{
		IssueID:     protoB.ID,
		DependsOnID: compoundID,
		Type:        types.DepParentChild,
	}
	if err := w.AddDependency(ctx, depB, actorName); err != nil {
		return nil, fmt.Errorf("linking proto B: %w", err)
	}

	// For sequential/conditional bonding, add blocking dependency: B blocks on A
	// Sequential: B runs after A completes (any outcome)
	// Conditional: B runs only if A fails
	if bondType == types.BondTypeSequential || bondType == types.BondTypeConditional {
		depType := types.DepBlocks
		if bondType == types.BondTypeConditional {
			depType = types.DepConditionalBlocks
		}
		seqDep := &types.Dependency{
			IssueID:     protoB.ID,
			DependsOnID: protoA.ID,
			Type:        depType,
		}
		if err := w.AddDependency(ctx, seqDep, actorName); err != nil {
			return nil, fmt.Errorf("adding sequence dep: %w", err)
		}
	}

	return &BondResult{
		ResultID:   compoundID,
		ResultType: "compound_proto",
		BondType:   bondType,
		Spawned:    0,
	}, nil
}

// bondProtoMol bonds a proto to an existing molecule by spawning the proto.
// If childRef is provided, generates custom IDs like "parent.childref" (dynamic bonding).
// protoSubgraph can be nil if proto is from DB (will be loaded), or pre-loaded for formulas.
func bondProtoMol(ctx context.Context, s storage.DoltStorage, proto, mol *types.Issue, bondType string, vars map[string]string, childRef string, actorName string, ephemeralFlag, pourFlag bool) (*BondResult, error) {
	return bondProtoMolWithSubgraph(ctx, s, nil, proto, mol, bondType, vars, childRef, actorName, ephemeralFlag, pourFlag)
}

// bondProtoMolWithSubgraph is the internal implementation that accepts a pre-loaded subgraph.
func bondProtoMolWithSubgraph(ctx context.Context, s storage.DoltStorage, protoSubgraph *TemplateSubgraph, proto, mol *types.Issue, bondType string, vars map[string]string, childRef string, actorName string, ephemeralFlag, pourFlag bool) (*BondResult, error) {
	if protoSubgraph == nil {
		var err error
		protoSubgraph, err = loadTemplateSubgraph(ctx, s, proto.ID)
		if err != nil {
			return nil, fmt.Errorf("loading proto: %w", err)
		}
	}
	opts, err := buildAttachCloneOpts(protoSubgraph, mol, bondType, vars, childRef, actorName, ephemeralFlag, pourFlag)
	if err != nil {
		return nil, err
	}
	spawnResult, err := cloneSubgraph(ctx, s, protoSubgraph, opts)
	if err != nil {
		return nil, fmt.Errorf("spawning and attaching proto: %w", err)
	}
	return &BondResult{
		ResultID:   mol.ID,
		ResultType: "compound_molecule",
		BondType:   bondType,
		Spawned:    spawnResult.Created,
		IDMapping:  spawnResult.IDMapping,
	}, nil
}

// bondProtoMolAttachInto is bondProtoMolWithSubgraph's counterpart for
// callers that already have an open molWriter (the proxied-server duals),
// so spawn + attach happen inside the caller's own transaction.
func bondProtoMolAttachInto(ctx context.Context, w molWriter, protoSubgraph *TemplateSubgraph, proto, mol *types.Issue, bondType string, vars map[string]string, childRef string, actorName string, ephemeralFlag, pourFlag bool) (*BondResult, error) {
	if protoSubgraph == nil {
		var err error
		protoSubgraph, err = loadTemplateSubgraph(ctx, w, proto.ID)
		if err != nil {
			return nil, fmt.Errorf("loading proto: %w", err)
		}
	}
	opts, err := buildAttachCloneOpts(protoSubgraph, mol, bondType, vars, childRef, actorName, ephemeralFlag, pourFlag)
	if err != nil {
		return nil, err
	}
	spawnResult, err := cloneSubgraphInto(ctx, w, protoSubgraph, opts)
	if err != nil {
		return nil, fmt.Errorf("spawning and attaching proto: %w", err)
	}
	return &BondResult{
		ResultID:   mol.ID,
		ResultType: "compound_molecule",
		BondType:   bondType,
		Spawned:    spawnResult.Created,
		IDMapping:  spawnResult.IDMapping,
	}, nil
}

// refuseConditionalRefArm rejects --ref combined with --type conditional.
//
// A --ref arm is nested inside its target, so an ordering edge onto that
// target can never be satisfied (see buildAttachCloneOpts). A sequential bond
// degrades gracefully: the edge is dropped and the arm carries no ordering. A
// conditional edge means "run only if the target fails", so dropping it would
// turn an arm that should almost never run into one that always runs - a
// silent false dispatch, which is worse than the deadlock it replaced. There
// is no reading of the two flags together that is both safe and useful, so
// refuse rather than guess.
//
// Both gatherMolBondInput (which also covers --dry-run and the proxied route)
// and buildAttachCloneOpts consult this, so a caller that skips flag
// validation cannot construct the arm either.
//
// The message has to read correctly for every operand shape, not just the
// nesting ones. gatherMolBondInput runs before operands are resolved, so this
// also refuses mol+mol and proto+proto - shapes that never receive a childRef
// at all, where --ref is inert and nothing nests. It is therefore phrased as
// what --ref does where it applies rather than as a claim about the bond in
// front of the user. Keep it that way if you reword it.
func refuseConditionalRefArm(bondType, childRef string) error {
	if childRef == "" || bondType != types.BondTypeConditional {
		return nil
	}
	return fmt.Errorf("--ref cannot be combined with --type conditional: where --ref nests an arm, a conditional edge onto the arm's own container cannot be satisfied, and dropping that edge would run the arm unconditionally instead of only on failure. Omit --ref to bond a conditional arm as a sibling, or use --type sequential or --type parallel with --ref")
}

func buildAttachCloneOpts(subgraph *TemplateSubgraph, mol *types.Issue, bondType string, vars map[string]string, childRef string, actorName string, ephemeralFlag, pourFlag bool) (CloneOptions, error) {
	if err := refuseConditionalRefArm(bondType, childRef); err != nil {
		return CloneOptions{}, err
	}
	// Resolve variables the way pour (cmd/bd/pour.go) and wisp (cmd/bd/wisp.go)
	// do: fill declared defaults first, then demand only the declared vars that
	// have none. Demanding every handlebar the subgraph mentions would fail the
	// bond on a proto's documentation placeholders and on declared vars that
	// carry only a default - and widening the scanned field set (assignee,
	// labels, metadata) would have widened that refusal too.
	// extractRequiredVariables returns the unfiltered list when VarDefs is nil,
	// so a legacy template still requires every var it mentions.
	vars = applyVariableDefaults(vars, subgraph)
	if err := checkMissingBondVars(subgraph, vars); err != nil {
		return CloneOptions{}, err
	}

	makeEphemeral := mol.Ephemeral
	if ephemeralFlag {
		makeEphemeral = true
	} else if pourFlag {
		makeEphemeral = false
	}

	var depType types.DependencyType
	switch bondType {
	case types.BondTypeSequential:
		depType = types.DepBlocks
	case types.BondTypeConditional:
		depType = types.DepConditionalBlocks
	default:
		depType = types.DepParentChild
	}

	opts := CloneOptions{
		Vars:          vars,
		Actor:         actorName,
		Ephemeral:     makeEphemeral,
		AttachToID:    mol.ID,
		AttachDepType: depType,
	}
	if childRef != "" {
		opts.ParentID = mol.ID
		opts.ChildRef = childRef

		// A --ref arm is nested INSIDE mol, and its ID already records that.
		// Blocking it on mol as well is unsatisfiable in both directions: the
		// arm waits for mol to close, and mol cannot close while it holds an
		// open arm. Nesting carries the attachment, so the blocking edge is
		// dropped rather than deadlocking the molecule it was bonded into.
		//
		// The arm therefore carries NO ordering relative to mol - it is ready
		// as soon as it is spawned. That is a real loss of the "B runs after A
		// completes" promise, documented in the place that makes it: this
		// command's long help. docs/cli-reference/mol.md is generated from the
		// release named in docs/cli-docs.pin, so it will carry the same text
		// once that pin advances past this change - do not hand-write it there.
		// The loss is the deliberate trade: a nested arm's only satisfiable
		// relationship to its container is containment.
		//
		// Only DepBlocks is dropped. DepConditionalBlocks never arrives here -
		// refuseConditionalRefArm above rejects it - and keeping the check
		// narrow means a future bond type that does reach this point is not
		// silently stripped of its edge as well.
		if depType == types.DepBlocks {
			opts.AttachToID = ""
			opts.AttachDepType = ""
		}
		// A parallel arm keeps its DepParentChild edge on top of the ParentID
		// nesting. The two say the same thing, so the edge is redundant rather
		// than wrong - but it is what `bd dep list` reports for every parallel
		// arm bonded so far, and it is satisfiable, so it stays.
	}
	return opts, nil
}

// bondMolProto bonds a molecule to a proto (symmetric with bondProtoMol)
func bondMolProto(ctx context.Context, s storage.DoltStorage, mol, proto *types.Issue, bondType string, vars map[string]string, childRef string, actorName string, ephemeralFlag, pourFlag bool) (*BondResult, error) {
	// Same as bondProtoMol but with arguments swapped
	return bondProtoMol(ctx, s, proto, mol, bondType, vars, childRef, actorName, ephemeralFlag, pourFlag)
}

// wouldCreateCycle checks whether adding an edge (newDepID depends on newDependsOnID)
// would create a cycle in the dependency graph. It does a BFS from newDependsOnID
// following "depends on" edges; if newDepID is reachable, a cycle would be formed.
// Returns (hasCycle, cyclePath) where cyclePath shows the chain if found.
func wouldCreateCycle(ctx context.Context, s molReader, newDepID, newDependsOnID string) (bool, []string) {
	visited := map[string]bool{newDependsOnID: true}
	// parent tracks how we reached each node, for path reconstruction.
	parent := map[string]string{newDependsOnID: ""}
	queue := []string{newDependsOnID}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		deps, err := s.GetDependencyRecords(ctx, current)
		if err != nil {
			// If we can't query deps for a node, skip it rather than failing.
			continue
		}
		for _, dep := range deps {
			next := dep.DependsOnID
			if next == newDepID {
				// Found the cycle. Reconstruct the path.
				path := []string{newDepID}
				for node := current; node != ""; node = parent[node] {
					path = append(path, node)
				}
				// Reverse to get forward direction.
				for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
					path[i], path[j] = path[j], path[i]
				}
				// Append newDepID again to show the cycle closing.
				path = append(path, newDepID)
				return true, path
			}
			if !visited[next] {
				visited[next] = true
				parent[next] = current
				queue = append(queue, next)
			}
		}
	}
	return false, nil
}

// bondMolMol bonds two molecules together.
// It checks for transitive cycles in the dependency graph (GH#2719).
func bondMolMol(ctx context.Context, s storage.DoltStorage, molA, molB *types.Issue, bondType, actorName string) (*BondResult, error) {
	if hasCycle, cyclePath := wouldCreateCycle(ctx, s, molB.ID, molA.ID); hasCycle {
		return nil, fmt.Errorf("cannot bond %s → %s: would create a transitive dependency cycle: %s",
			molA.ID, molB.ID, strings.Join(cyclePath, " → "))
	}

	var result *BondResult
	err := transact(ctx, s, fmt.Sprintf("bd: bond molecules %s + %s", molA.ID, molB.ID), func(tx storage.Transaction) error {
		r, err := bondMolMolInto(ctx, storeMolWriter{DoltStorage: s, tx: tx}, molA, molB, bondType, actorName)
		if err != nil {
			return err
		}
		result = r
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("linking molecules: %w", err)
	}
	return result, nil
}

func bondMolMolInto(ctx context.Context, w molWriter, molA, molB *types.Issue, bondType, actorName string) (*BondResult, error) {
	// Add dependency: B links to A
	// Sequential: use blocks (B runs after A completes)
	// Conditional: use conditional-blocks (B runs only if A fails)
	// Parallel: use parent-child (organizational, no blocking)
	// Note: Schema only allows one dependency per (issue_id, target) pair (target = typed column)
	var depType types.DependencyType
	switch bondType {
	case types.BondTypeSequential:
		depType = types.DepBlocks
	case types.BondTypeConditional:
		depType = types.DepConditionalBlocks
	default:
		depType = types.DepParentChild
	}
	dep := &types.Dependency{
		IssueID:     molB.ID,
		DependsOnID: molA.ID,
		Type:        depType,
	}
	if err := w.AddDependency(ctx, dep, actorName); err != nil {
		return nil, fmt.Errorf("linking molecules: %w", err)
	}

	// Note: bonded_from field tracking is not yet supported by storage layer.
	// The dependency relationship captures the bonding semantics.
	return &BondResult{
		ResultID:   molA.ID,
		ResultType: "compound_molecule",
		BondType:   bondType,
	}, nil
}

// minPriority returns the higher priority (lower number)
func minPriority(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type molBondOperand struct {
	subgraph *TemplateSubgraph
	cooked   bool
}

// bondsAsProto reports whether the operand bonds as a proto: a template issue,
// or a formula cooked in memory.
func (o *molBondOperand) bondsAsProto() bool {
	return o.subgraph.Root.IsTemplate || o.cooked
}

// molBondDiscovery is the read-only phase of operand resolution. Existing
// issues retain their logical store home; formulas remain storeless.
type molBondDiscovery struct {
	operand  string
	issue    *types.Issue
	formula  string
	store    storage.DoltStorage
	storeKey string
	closeFn  func()
}

func (d *molBondDiscovery) Close() {
	if d != nil && d.closeFn != nil {
		d.closeFn()
		d.closeFn = nil
	}
}

// discoverMolBondOperand resolves issue-first through read-only routing. This
// lets store-policy validation finish before any routed database is opened
// writable. Formula fallback remains unconditional: the parser decides whether
// an operand names a formula (#3874).
func discoverMolBondOperand(ctx context.Context, localStore storage.DoltStorage, operand string, vars map[string]string) (*molBondDiscovery, error) {
	rr, err := resolveAndGetIssueWithRouting(ctx, localStore, operand)
	if err == nil {
		return &molBondDiscovery{
			operand:  operand,
			issue:    rr.Issue,
			store:    rr.Store,
			storeKey: dependencyStoreKey(rr.Store),
			closeFn:  rr.Close,
		}, nil
	}
	return discoverMolBondFormula(operand, vars, err)
}

// discoverMolBondFormula is discovery's formula fallback, shared by the direct
// and proxied-server planners: issueErr is why the operand did not resolve as
// an issue. A formula of that name wins; otherwise an actionable issue error
// (a route that failed, an ambiguous ID) survives, and plain absence reads as
// "not found as issue or formula".
func discoverMolBondFormula(operand string, vars map[string]string, issueErr error) (*molBondDiscovery, error) {
	parser := formula.NewParser()
	f, loadErr := parser.LoadByName(operand)
	if loadErr == nil {
		// Discovery must fail the same way materialization would, and
		// materialization (resolveAndCookFormulaWithVars) resolves inheritance
		// before it validates anything: parser.Resolve is what runs
		// Formula.Validate, which LoadByName never does (#5761). Validating
		// --var values against the resolved formula also checks a var
		// declared only in a parent. An enum/pattern/provided-empty violation
		// fails the cook, so surfacing it here makes --dry-run and execution
		// reject the bond identically, before any writable reopen (#5253).
		// Both are wrapped the way the cook wraps them, so the messages match.
		resolved, resolveErr := parser.Resolve(f)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolving formula %q: %w", operand, resolveErr)
		}
		if err := formula.ValidateProvidedVars(resolved, vars); err != nil {
			return nil, fmt.Errorf("formula %q: %w", operand, err)
		}
		return &molBondDiscovery{operand: operand, formula: resolved.Formula}, nil
	}
	if !isNotFoundErr(issueErr) {
		return nil, issueErr
	}
	return nil, fmt.Errorf("'%s' not found as issue or formula: %w", operand, loadErr)
}

// validateMolBondHomes returns the issue and logical store that pin the
// mutation. Formula-only bonds stay local. All checks use read-only handles.
func validateMolBondHomes(localStore storage.DoltStorage, discoveries ...*molBondDiscovery) (string, string, error) {
	return validateMolBondHomesFrom(dependencyStoreKey(localStore), discoveries...)
}

// validateMolBondHomesFrom is validateMolBondHomes with the formula-only home
// given as a key. The first discovered issue pins the home; a discovery need
// not carry a store handle (a proxied-server served issue has none), so two
// handles compare as stores and anything else by logical key.
func validateMolBondHomesFrom(defaultKey string, discoveries ...*molBondDiscovery) (string, string, error) {
	var target *molBondDiscovery
	for _, d := range discoveries {
		if d == nil || d.issue == nil {
			continue
		}
		if target == nil {
			target = d
			continue
		}
		if !sameMolBondHome(target, d) {
			return "", "", fmt.Errorf("cannot bond %s and %s: they live in different stores/rigs; run the bond from the rig that owns them", target.issue.ID, d.issue.ID)
		}
	}
	if target == nil {
		return "", defaultKey, nil
	}
	return target.issue.ID, target.storeKey, nil
}

// sameMolBondHome reports whether two discovered issues live in one logical
// store.
func sameMolBondHome(a, b *molBondDiscovery) bool {
	if a.store != nil && b.store != nil {
		return sameBondStore(a.store, b.store)
	}
	return a.storeKey == b.storeKey
}

// verifyMolBondWritableHome closes the TOCTOU gap between read-only discovery
// and writable reopen. Routing or local contents may change between phases; a
// bond must never mutate a logical store that was not the validated home.
func verifyMolBondWritableHome(rr *RoutedResult, expectedStoreKey string) error {
	if rr == nil || rr.Store == nil {
		return fmt.Errorf("routed bond target reopened without a store")
	}
	if actual := dependencyStoreKey(rr.Store); actual != expectedStoreKey {
		return fmt.Errorf("routed bond target changed between discovery and writable reopen (expected %s, got %s); retry the command", expectedStoreKey, actual)
	}
	return nil
}

// sameBondStore reports whether two store handles refer to the same underlying
// database. dependencyStoreKey unwraps decorators before consulting
// StoreLocator, so a HookFiringStore and a separately opened raw route handle
// onto the same database compare equal.
func sameBondStore(a, b storage.DoltStorage) bool {
	if a == b {
		return true
	}
	return dependencyStoreKey(a) == dependencyStoreKey(b)
}

// materializeMolBondOperand is the writable phase. After validation selects one
// store home, existing issues are re-read there and formulas are cooked in
// memory for the bond operation.
func materializeMolBondOperand(ctx context.Context, activeStore storage.DoltStorage, d *molBondDiscovery, vars map[string]string) (*molBondOperand, error) {
	if d == nil {
		return nil, fmt.Errorf("missing mol bond operand")
	}
	if d.issue == nil {
		return cookMolBondFormulaOperand(d.operand, vars)
	}

	rr, err := resolveAndGetFromStore(ctx, activeStore, d.issue.ID, false)
	if err != nil {
		return nil, err
	}
	issue := rr.Issue
	if isProto(issue) {
		subgraph, err := loadTemplateSubgraph(ctx, activeStore, issue.ID)
		if err != nil {
			return nil, fmt.Errorf("loading proto subgraph '%s': %w", issue.ID, err)
		}
		return &molBondOperand{subgraph: subgraph}, nil
	}
	return &molBondOperand{
		subgraph: &TemplateSubgraph{
			Root:     issue,
			Issues:   []*types.Issue{issue},
			IssueMap: map[string]*types.Issue{issue.ID: issue},
		},
	}, nil
}

// checkMolBondVars refuses --var names the bond cannot consume, as pour and
// wisp do (checkUnknownVars). Only a proto operand consumes vars: the one a
// bond spawns onto a molecule, or either one cooked into a compound proto.
// When an arm is spawned, a name --ref uses is consumed too. A bond with no
// proto operand is not checked, and neither is one whose proto was loaded from
// the database, exactly as for pour. A spawn that also lacks a required var
// reports that first, as pour does, with the error the spawn itself gives.
// Without any --var there is nothing to check here, and a missing required var
// is left to the spawn.
func checkMolBondVars(opA, opB *molBondOperand, childRef string, vars map[string]string) error {
	if len(vars) == 0 {
		return nil
	}
	var protos []*TemplateSubgraph
	for _, op := range []*molBondOperand{opA, opB} {
		if op.bondsAsProto() {
			protos = append(protos, op.subgraph)
		}
	}
	switch len(protos) {
	case 0:
		return nil
	case 1:
		if protos[0].DeclaredVarsKnown {
			if err := checkMissingBondVars(protos[0], applyVariableDefaults(vars, protos[0])); err != nil {
				return err
			}
		}
		vars = varsNotNamedIn(vars, childRef)
	}
	return checkUnknownVars(protos[0], protos[1:], vars)
}

// checkMissingBondVars refuses a spawn of subgraph when vars, with defaults
// already applied, lacks a required variable.
func checkMissingBondVars(subgraph *TemplateSubgraph, vars map[string]string) error {
	var missing []string
	for _, name := range extractRequiredVariables(subgraph) {
		if _, ok := vars[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("missing required variables: %s (use --var)", strings.Join(missing, ", "))
}

// varsNotNamedIn returns vars without the names substituteVariables would
// replace in text. It matches variablePattern itself, not extractVariables,
// which skips names such as index and key that substitution does replace.
func varsNotNamedIn(vars map[string]string, text string) map[string]string {
	named := make(map[string]bool)
	for _, match := range variablePattern.FindAllStringSubmatch(text, -1) {
		named[match[1]] = true
	}
	out := make(map[string]string, len(vars))
	for name, value := range vars {
		if !named[name] {
			out[name] = value
		}
	}
	return out
}

// checkMolBondPlanVars runs checkMolBondVars on a planned bond without writing
// anything, so both dry-run and execution refuse before a writable reopen: a
// formula operand is cooked in memory, and an issue operand stands as itself
// (a proto loaded from the database is not checked either way, so it is not
// loaded). A cook that fails for any other reason stands the check down and
// leaves that failure to the path that already reports it.
func checkMolBondPlanVars(plan *molBondPlan, in molBondInput) error {
	if len(in.vars) == 0 {
		return nil
	}
	opA, ok := plannedMolBondOperand(plan.a, in.vars)
	if !ok {
		return nil
	}
	opB, ok := plannedMolBondOperand(plan.b, in.vars)
	if !ok {
		return nil
	}
	return checkMolBondVars(opA, opB, in.childRef, in.vars)
}

func plannedMolBondOperand(d *molBondDiscovery, vars map[string]string) (*molBondOperand, bool) {
	if d.issue != nil {
		return &molBondOperand{subgraph: &TemplateSubgraph{
			Root:     d.issue,
			Issues:   []*types.Issue{d.issue},
			IssueMap: map[string]*types.Issue{d.issue.ID: d.issue},
		}}, true
	}
	op, err := cookMolBondFormulaOperand(d.operand, vars)
	return op, err == nil
}

// cookMolBondFormulaOperand cooks a planned formula operand in memory.
func cookMolBondFormulaOperand(operand string, vars map[string]string) (*molBondOperand, error) {
	subgraph, err := resolveAndCookFormulaWithVars(operand, nil, vars)
	if err != nil {
		if errors.Is(err, formula.ErrVarValidation) || errors.Is(err, formula.ErrValidation) {
			// Don't double-wrap: operand IS a formula that either does not
			// validate or was given --var values failing its enum/pattern/
			// required-empty constraints, both distinct from "not found".
			return nil, err
		}
		return nil, fmt.Errorf("'%s' not found as issue or formula: %w", operand, err)
	}
	return &molBondOperand{subgraph: subgraph, cooked: true}, nil
}

// registerMolBondFlags declares bond's flags on cmd. It exists so a test can
// build an isolated command with the real flag set rather than mutating the
// package-level molBondCmd, whose flag values would then leak between tests.
func registerMolBondFlags(cmd *cobra.Command) {
	cmd.Flags().String("type", types.BondTypeSequential, "Bond type: sequential, parallel, or conditional")
	cmd.Flags().String("as", "", "Custom title for compound proto (proto+proto only)")
	cmd.Flags().Bool("dry-run", false, "Preview what would be created")
	cmd.Flags().StringArray("var", []string{}, "Variable substitution for spawned protos (key=value)")
	cmd.Flags().Bool("ephemeral", false, "Force spawn as vapor (ephemeral, Ephemeral=true)")
	cmd.Flags().Bool("pour", false, "Force spawn as liquid (persistent, Ephemeral=false)")
	cmd.Flags().String("ref", "", "Custom child reference with {{var}} substitution (e.g., arm-{{polecat_name}})")
}

func init() {
	registerMolBondFlags(molBondCmd)

	molCmd.AddCommand(molBondCmd)
}
