package sqlbuild

import (
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// LabelSearchPlan rewrites label predicates (Labels AND-set, LabelsAny) from
// IN-subqueries into JOINs against the labels table, which the optimizer
// handles far better on large corpora. Filter is the input filter with the
// rewritten label fields cleared; callers pass it (not the original) to
// BuildIssueFilterClauses and then merge Where/Args via MergeInto.
type LabelSearchPlan struct {
	FromSQL  string
	Where    []string
	Args     []any
	Distinct bool
	Filter   types.IssueFilter

	mainTable string
	// labelAliases are the label joins in FROM order when the search should be
	// driven from the first of them; empty leaves the join order to the planner.
	labelAliases []string
}

// SelectKeyword returns the SELECT keyword of a search over FromSQL, with its
// trailing space: DISTINCT when a label join can repeat a row, and the join
// hints that keep a planner without table statistics off a full scan of the
// main table. joinLeases says whether the caller appends LeaseJoin(main table)
// to FromSQL.
//
// The label joins are driven from the first label's own index and look the
// issues up by primary key. JOIN_ORDER has to name every table in the FROM
// clause. LOOKUP_JOIN is added only for a lone label join: LabelsAny otherwise
// plans as a hash join over a full scan, while beside a second label join a
// LOOKUP_JOIN naming just one of the pairs makes Dolt drop the order as well.
// On MySQL, JOIN_ORDER is honored and the unknown LOOKUP_JOIN hint is ignored
// with a warning.
func (p LabelSearchPlan) SelectKeyword(joinLeases bool) string {
	hint := ""
	switch {
	case len(p.labelAliases) > 0:
		order := append([]string{p.labelAliases[0], p.mainTable}, p.labelAliases[1:]...)
		if joinLeases {
			order = append(order, "leases")
		}
		hint = "JOIN_ORDER(" + strings.Join(order, ", ") + ")"
		if len(p.labelAliases) == 1 {
			hint += fmt.Sprintf(" LOOKUP_JOIN(%s, %s)", p.labelAliases[0], p.mainTable)
		}
	case joinLeases && !p.Distinct:
		hint = leaseLookupHint(p.mainTable)
	}
	keyword := "SELECT "
	if hint != "" {
		keyword += "/*+ " + hint + " */ "
	}
	if p.Distinct {
		keyword += "DISTINCT "
	}
	return keyword
}

// narrowsByIssueIndex reports whether filter carries a predicate that one of
// the issues/wisps indexes can answer. Such a predicate is usually far more
// selective than a common label (the open rows among every row ever labeled),
// so a label search that has one keeps the planner's own join order: forcing
// the label first would look up every issue that carries it.
//
// ExcludeTypes and NoParent are left out because they keep nearly every row.
func narrowsByIssueIndex(filter types.IssueFilter) bool {
	return filter.Status != nil || len(filter.Statuses) > 0 || len(filter.ExcludeStatus) > 0 ||
		filter.Assignee != nil || filter.NoAssignee ||
		filter.IssueType != nil ||
		filter.Priority != nil || filter.PriorityMin != nil || filter.PriorityMax != nil ||
		len(filter.IDs) > 0 || filter.IDPrefix != "" ||
		filter.SpecIDPrefix != "" || filter.ExternalRef != nil ||
		filter.IsBlocked != nil ||
		filter.CreatedAfter != nil || filter.CreatedBefore != nil || filter.AfterCreatedAt != nil ||
		filter.DeferAfter != nil || filter.DeferBefore != nil
}

// MergeInto prepends the plan's label clauses to filter-built clauses,
// preserving the historical clause and arg ordering of both stacks.
// Single-use: the result shares the plan's backing arrays, so merging one
// plan into two clause sets could clobber the first result's tail.
func (p LabelSearchPlan) MergeInto(where []string, args []any) ([]string, []any) {
	if len(p.Where) == 0 {
		return where, args
	}
	return append(p.Where, where...), append(p.Args, args...)
}

// BuildLabelDrivenSearch produces the FROM clause (with label JOINs when label
// predicates are present) and the residual filter for a table family.
func BuildLabelDrivenSearch(filter types.IssueFilter, tables FilterTables) LabelSearchPlan {
	labels := CompactNonEmptyStrings(filter.Labels)
	labelsAny := CompactNonEmptyStrings(filter.LabelsAny)
	if len(labels) == 0 && len(labelsAny) == 0 {
		return LabelSearchPlan{FromSQL: tables.Main, Filter: filter, mainTable: tables.Main}
	}

	filterForClauses := filter
	filterForClauses.Labels = nil
	filterForClauses.LabelsAny = nil

	var joins, where, aliases []string
	var args []any

	for i, label := range labels {
		alias := fmt.Sprintf("label_filter_%d", i)
		aliases = append(aliases, alias)
		joins = append(joins, fmt.Sprintf("JOIN %s %s ON %s.issue_id = %s.id", tables.Labels, alias, alias, tables.Main))
		where = append(where, fmt.Sprintf("%s.label = ?", alias))
		args = append(args, label)
	}

	if len(labelsAny) > 0 {
		alias := "label_filter_any"
		aliases = append(aliases, alias)
		joins = append(joins, fmt.Sprintf("JOIN %s %s ON %s.issue_id = %s.id", tables.Labels, alias, alias, tables.Main))
		placeholders := make([]string, len(labelsAny))
		for i, label := range labelsAny {
			placeholders[i] = "?"
			args = append(args, label)
		}
		where = append(where, fmt.Sprintf("%s.label IN (%s)", alias, strings.Join(placeholders, ", ")))
	}

	if narrowsByIssueIndex(filterForClauses) {
		aliases = nil
	}

	return LabelSearchPlan{
		FromSQL:      tables.Main + " " + strings.Join(joins, " "),
		Where:        where,
		Args:         args,
		Distinct:     true,
		Filter:       filterForClauses,
		mainTable:    tables.Main,
		labelAliases: aliases,
	}
}

// LabelSetClauses builds the AND / OR / NOT label predicates as IN-subqueries
// against tables.Labels, keyed on idExpr. Semantics are the ones users already
// know from bd list and bd ready: labels is AND (carry all of them), labelsAny
// is OR (carry at least one), exclude drops an issue carrying any. Clause and
// arg ordering, and the treatment of empty entries, mirror the equivalent
// blocks in BuildIssueFilterClauses so every listing command filters labels
// identically.
//
// BuildLabelDrivenSearch rewrites the AND/OR pair into JOINs for the search
// path, which the optimizer prefers on large corpora. This is the subquery
// form, for callers whose FROM clause is fixed and cannot take a join.
func LabelSetClauses(idExpr string, tables FilterTables, labels, labelsAny, exclude []string) ([]string, []any) {
	var where []string
	var args []any

	for _, label := range labels {
		where = append(where, fmt.Sprintf("%s IN (SELECT issue_id FROM %s WHERE label = ?)", idExpr, tables.Labels))
		args = append(args, label)
	}
	if len(labelsAny) > 0 {
		placeholders := make([]string, len(labelsAny))
		for i, label := range labelsAny {
			placeholders[i] = "?"
			args = append(args, label)
		}
		where = append(where, fmt.Sprintf("%s IN (SELECT issue_id FROM %s WHERE label IN (%s))",
			idExpr, tables.Labels, strings.Join(placeholders, ", ")))
	}
	if len(exclude) > 0 {
		placeholders := make([]string, len(exclude))
		for i, label := range exclude {
			placeholders[i] = "?"
			args = append(args, label)
		}
		where = append(where, fmt.Sprintf("%s NOT IN (SELECT issue_id FROM %s WHERE label IN (%s))",
			idExpr, tables.Labels, strings.Join(placeholders, ", ")))
	}

	return where, args
}
