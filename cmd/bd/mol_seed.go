package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/formula"
	"github.com/steveyegge/beads/internal/metrics"
)

var molSeedCmd = &cobra.Command{
	Use:   "seed <formula-name>",
	Short: "Verify formula accessibility",
	Long: `Verify that a formula is accessible and can be cooked.

The seed command checks formula search paths to ensure a formula exists
and can be loaded. This is useful for verifying system health before
attempting to spawn work from a formula.

Formula search paths (checked in order):
  1. <resolved-beads-dir>/formulas/ (active project)
  2. <checkout-root>/.beads/formulas/ (repo-local formulas)
  3. ~/.beads/formulas/ (user level)
  4. $GT_ROOT/.beads/formulas/ (shared workspace root, if GT_ROOT set)

Examples:
  bd mol seed mol-feature                 # Verify specific formula
  bd mol seed mol-review --var name=test  # Verify with variable substitution`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMolSeed,
}

func runMolSeed(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("mol-seed")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	varFlags, _ := cmd.Flags().GetStringArray("var")

	vars := make(map[string]string)
	for _, v := range varFlags {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) != 2 {
			return HandleErrorRespectJSON("invalid variable format '%s', expected 'key=value'", v)
		}
		vars[parts[0]] = parts[1]
	}

	formulaName := args[0]
	if err := verifyFormula(formulaName, vars); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":  "ok",
			"formula": formulaName,
		})
	}
	fmt.Printf("✓ Formula %q accessible\n", formulaName)
	return nil
}

// verifyFormula checks if a formula can be loaded and cooked
func verifyFormula(formulaName string, vars map[string]string) error {
	// Try to cook the formula - this verifies:
	// 1. Formula exists in search path
	// 2. Formula syntax is valid
	// 3. Formula can be resolved (extends, etc.)
	// 4. Formula can be cooked to subgraph
	subgraph, err := resolveAndCookFormulaWithVars(formulaName, nil, vars)
	if err != nil {
		if errors.Is(err, formula.ErrVarValidation) || errors.Is(err, formula.ErrValidation) {
			// Don't double-wrap: the --var values fail enum/pattern/
			// required-empty constraints, which is a distinct condition
			// from the formula itself being inaccessible.
			return err
		}
		return fmt.Errorf("formula %q not accessible: %w", formulaName, err)
	}
	// Pour refuses a --var the formula cannot consume; report it here rather
	// than vouch for the formula.
	return checkUnknownVars(subgraph, nil, vars)
}

func init() {
	molSeedCmd.Flags().StringArray("var", []string{}, "Variable substitution for condition filtering (key=value)")
	molCmd.AddCommand(molSeedCmd)
}
