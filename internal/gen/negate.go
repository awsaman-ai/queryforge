package gen

import (
	"github.com/awsaman-ai/queryforge/internal/ast"
)

// Negation for the backends that have no three-valued logic (BUG-23).
//
// In SQL a comparison against NULL is neither true nor false, and NOT leaves it
// that way, so a row whose column is NULL is excluded by a predicate AND by its
// negation. Mongo's $nor and Elasticsearch's must_not have no third value: "did
// not match" simply flips to "matches", and the rows with nothing in the column
// come back.
//
// A guard on the negated field repairs NOT over one comparison. Over a subtree
// no single guard is right, so pushNot rewrites the tree first: De Morgan moves
// every NOT down until it sits directly on a comparison, and each generator
// guards it there. That is exact, not an approximation: De Morgan holds in
// three-valued logic, and once every leaf is true only where SQL says TRUE, so
// are the ANDs and ORs above it.
//
// Predicates inside an array of sub-documents are the exception. Sibling
// predicates on one array are folded into a single same-element match, so
// "NOT (sku = A AND qty > 5)" means "no element is both". Splitting it would ask
// a different question, so such a group is negated whole.

// pushNot returns an equivalent tree in which NOT applies only to a comparison
// or to a same-element group. cond is never modified. arrayOf returns the array
// path a field lives inside, or "". Malformed nodes are passed through for the
// generator to report.
func pushNot(cond *ast.Condition, arrayOf func(field string) string) *ast.Condition {
	return nnf(cond, false, arrayOf)
}

func nnf(n *ast.Condition, negated bool, arrayOf func(string) string) *ast.Condition {
	if n == nil {
		return nil
	}
	if n.Type != ast.CondLogical || len(n.Children) == 0 {
		if negated {
			return negate(n, arrayOf)
		}
		return n
	}
	for _, ch := range n.Children {
		if ch == nil {
			if negated {
				return notNode(n)
			}
			return n // the generator names the problem; rewriting could lose it
		}
	}
	switch n.Op {
	case ast.OpNOT:
		if len(n.Children) != 1 {
			return n // wrong arity: the generator names the problem
		}
		return nnf(n.Children[0], !negated, arrayOf)

	case ast.OpOR:
		out := &ast.Condition{Type: ast.CondLogical, Op: ast.OpOR}
		if negated {
			// Distinct, because these were independent branches: nothing in them
			// may now be folded onto one array element.
			out.Op, out.Distinct = ast.OpAND, true
		}
		for _, ch := range n.Children {
			out.Children = append(out.Children, nnf(ch, negated, arrayOf))
		}
		return out

	case ast.OpAND:
		if !negated {
			out := &ast.Condition{Type: ast.CondLogical, Op: ast.OpAND, Distinct: n.Distinct}
			for _, ch := range n.Children {
				out.Children = append(out.Children, nnf(ch, false, arrayOf))
			}
			return out
		}
		out := &ast.Condition{Type: ast.CondLogical, Op: ast.OpOR}
		groups := map[string]*ast.Condition{} // array path -> its same-element group
		for _, ch := range n.Children {
			path := ""
			if !n.Distinct {
				path = sameElementPath(ch, arrayOf)
			}
			if path == "" {
				out.Children = append(out.Children, nnf(ch, true, arrayOf))
				continue
			}
			if g := groups[path]; g != nil {
				g.Children = append(g.Children, ch)
				continue
			}
			g := &ast.Condition{Type: ast.CondLogical, Op: ast.OpAND, Children: []*ast.Condition{ch}}
			groups[path] = g
			out.Children = append(out.Children, notNode(g))
		}
		if len(out.Children) == 1 {
			return out.Children[0]
		}
		return out
	}
	return n // unknown connective: the generator names the problem
}

// negate returns the negation of a single comparison.
func negate(n *ast.Condition, arrayOf func(string) string) *ast.Condition {
	if n.Type != ast.CondComparison || arrayOf(n.Field) != "" {
		return notNode(n)
	}
	// These have an exact opposite whose generated form already handles missing
	// values. Everything else becomes a guarded NOT.
	op := n.Operator
	switch op {
	case ast.OpIsNull:
		op = ast.OpIsNotNull
	case ast.OpIsNotNull:
		op = ast.OpIsNull
	case ast.OpNotEquals:
		op = ast.OpEquals
	case ast.OpNotIn:
		op = ast.OpIn
	default:
		return notNode(n)
	}
	out := *n
	out.Operator = op
	return &out
}

func notNode(n *ast.Condition) *ast.Condition {
	return &ast.Condition{Type: ast.CondLogical, Op: ast.OpNOT, Children: []*ast.Condition{n}}
}

// sameElementPath returns the array a node would be folded onto inside an AND:
// a comparison on a field of that array, or an AND made only of such
// comparisons. "" means the node takes no part in folding.
func sameElementPath(n *ast.Condition, arrayOf func(string) string) string {
	if n == nil {
		return ""
	}
	if n.Type == ast.CondComparison {
		return arrayOf(n.Field)
	}
	if n.Type != ast.CondLogical || n.Op != ast.OpAND || len(n.Children) == 0 || n.Distinct && len(n.Children) > 1 {
		return ""
	}
	path := sameElementPath(n.Children[0], arrayOf)
	for _, ch := range n.Children[1:] {
		if sameElementPath(ch, arrayOf) != path {
			return ""
		}
	}
	return path
}
