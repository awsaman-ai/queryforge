// Package policy enforces the cross-field business rules a config declares in
// Policy.Requires — the checks that run only after an AST is already structurally
// valid, and whose answer is "this query is legal but would not make sense".
package policy

import (
	"fmt"
	"strings"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/config"
)

// PolicyViolationError reports that an AST is structurally legal — every
// field, operator and value already passed Validate's per-field checks — but
// breaks a business rule declared in Policy.Requires: the question filters a
// field that only makes sense alongside another one it did not also filter
// (e.g. passport expiry without a country).
//
// It is deliberately its own type, not a ValidationError, because the two
// answer different questions. A ValidationError means the AST cannot be
// expressed in this config's vocabulary at all. A PolicyViolationError means
// it CAN be expressed, and was, but the result would not make business sense
// — closer to UnsupportedRequestError's "the model declined on purpose" than
// to an ordinary validation finding. Callers that want to tell the two apart
// (to show a different message, or skip the repair budget) can with
// errors.As; callers that don't can treat both as "no query" and move on.
type PolicyViolationError struct {
	Field            string   // the field whose presence triggered the rule
	RequireAlsoOneOf []string // the field(s) the rule needed alongside it
	Message          string   // human-readable explanation (config's own, or a generated default)
}

// Error renders the violation.
func (e *PolicyViolationError) Error() string { return e.Message }

// Check enforces c.Policy.Requires against the fields actually
// referenced in an AST's filter tree. It is meaningful only once the AST has
// already passed every other validation rule — checking business sense on a
// malformed AST would just be confusing — so Validate calls it last.
//
// It reports at most one violation: the first rule, in declared order, that
// fires and finds nothing in RequireAlsoOneOf. That mirrors how a person would
// read the rules top to bottom and stop at the first real problem, rather
// than dumping every rule's verdict on the caller at once.
func Check(filter *ast.Condition, c *config.Config) *PolicyViolationError {
	if len(c.Policy.Requires) == 0 || filter == nil {
		return nil
	}
	for _, rule := range c.Policy.Requires {
		if satisfied(filter, rule, false, false) {
			continue
		}
		return &PolicyViolationError{
			Field:            rule.When.Field,
			RequireAlsoOneOf: rule.RequireAlsoOneOf,
			Message:          policyMessage(rule),
		}
	}
	return nil
}

// policyMessage returns the rule's own message, or a generated one naming the
// two sides of the rule so a caller never sees a blank explanation just
// because the config author left Message unset.
func policyMessage(r config.FieldRequirement) string {
	if r.Message != "" {
		return r.Message
	}
	return fmt.Sprintf("filtering %q also requires filtering one of: %s",
		r.When.Field, strings.Join(r.RequireAlsoOneOf, ", "))
}

// satisfied reports whether every predicate in n that triggers rule also has a
// companion constraining the same rows.
//
// Being mentioned somewhere in the filter is not enough (BUG-19): in
// "notes contains x OR filed_at >= d" the date does not limit the notes search
// at all. A companion counts for a trigger only when both must hold together,
// which means it sits beside the trigger under a conjunction, on the path from
// the root. covered carries that fact down the tree.
//
// negated tracks whether n sits under an odd number of NOTs, where De Morgan
// makes an OR the conjunction and an AND the disjunction.
func satisfied(n *ast.Condition, rule config.FieldRequirement, negated, covered bool) bool {
	if n == nil || covered {
		return true
	}
	if n.Type == ast.CondComparison {
		return !triggers(n, rule)
	}
	if n.Op == ast.OpNOT {
		negated = !negated
	}
	conj := isConjunction(n, negated)
	for i, child := range n.Children {
		beside := false
		if conj {
			for j, sibling := range n.Children {
				if j != i && constrains(sibling, rule.RequireAlsoOneOf, negated) {
					beside = true
					break
				}
			}
		}
		if !satisfied(child, rule, negated, beside) {
			return false
		}
	}
	return true
}

// triggers reports whether one comparison switches the rule on.
func triggers(n *ast.Condition, rule config.FieldRequirement) bool {
	if n.Field != rule.When.Field {
		return false
	}
	if len(rule.When.Operators) == 0 {
		return true
	}
	for _, op := range rule.When.Operators {
		if n.Operator == ast.Operator(op) {
			return true
		}
	}
	return false
}

// constrains reports whether every row n can match is limited by a value
// comparison on one of fields: any child of a conjunction will do, but every
// branch of a disjunction must. isNull/isNotNull say only whether a value is
// there, which limits nothing, so they never count.
func constrains(n *ast.Condition, fields []string, negated bool) bool {
	if n == nil {
		return false
	}
	if n.Type == ast.CondComparison {
		if ast.IsNullOperator(n.Operator) {
			return false
		}
		for _, f := range fields {
			if n.Field == f {
				return true
			}
		}
		return false
	}
	if len(n.Children) == 0 {
		return false
	}
	if n.Op == ast.OpNOT {
		negated = !negated
	}
	if isConjunction(n, negated) {
		for _, ch := range n.Children {
			if constrains(ch, fields, negated) {
				return true
			}
		}
		return false
	}
	for _, ch := range n.Children {
		if !constrains(ch, fields, negated) {
			return false
		}
	}
	return true
}

// isConjunction reports whether a logical node requires all of its children at
// once, given how many NOTs enclose it.
func isConjunction(n *ast.Condition, negated bool) bool {
	if negated {
		return n.Op == ast.OpOR
	}
	return n.Op == ast.OpAND
}
