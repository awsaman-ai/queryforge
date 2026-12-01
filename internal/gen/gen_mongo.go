package gen

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/datetime"
	"github.com/awsaman-ai/queryforge/internal/valuetype"
)

// MongoGenerator compiles an AST into a MongoDB find() specification. The model
// never contributes a query string: values become typed elements of a Go map
// (the filter document), so there is no string for an attacker to break out of.
// The output describes a read (find); there is no update/delete path.
type MongoGenerator struct{}

// Backend returns the registry id for this generator.
func (MongoGenerator) Backend() string { return "mongo" }

// MongoQuery is the compiled find() call: the collection, the filter document,
// and the usual options. Sort is an ordered slice (not a map) so multi-key sort
// order is preserved deterministically.
type MongoQuery struct {
	Collection string         `json:"collection"`           // physical collection name
	Filter     map[string]any `json:"filter"`               // the query document
	Projection map[string]any `json:"projection,omitempty"` // fields to return (1 = include)
	Sort       []MongoSortKey `json:"sort,omitempty"`       // ordered sort keys
	Limit      int            `json:"limit,omitempty"`      // max documents
	Skip       int            `json:"skip,omitempty"`       // documents to skip (offset)
}

// MongoSortKey is one ordered sort clause; Order is 1 (asc) or -1 (desc).
type MongoSortKey struct {
	Field string `json:"field"`
	Order int    `json:"order"`
}

// Generate builds the MongoQuery from the AST.
func (g MongoGenerator) Generate(q *ast.Query, c *config.Config, opts GenOptions) (*Result, error) {
	now := opts.now()
	mq := &MongoQuery{
		Collection: mongoCollection(q, c),
		Filter:     map[string]any{}, // empty filter = match all
	}

	// Filter document.
	if q.Filter != nil {
		f, err := mongoCondition(c, pushNot(q.Filter, mongoArrayOf(c)), now)
		if err != nil {
			return nil, err
		}
		mq.Filter = f
	}

	// Projection: {physicalField: 1, …}, always (see projectionFields).
	fields := projectionFields(q, c, func(f string) string { return c.PhysicalName(f, "mongo") })
	// An empty projection document means "return everything" to Mongo — the exact
	// opposite of what an empty allow-list intends. Fail instead.
	if len(fields) == 0 {
		return nil, fmt.Errorf("generate mongo: no returnable fields: the config marks every field returnable:false, so the projection would be empty")
	}
	mq.Projection = mongoProjection(c, fields)

	// Sort keys, order preserved; DESC => -1, everything else => 1.
	for _, s := range q.Sort {
		order := 1
		if strings.EqualFold(s.Dir, "DESC") {
			order = -1
		}
		mq.Sort = append(mq.Sort, MongoSortKey{Field: c.PhysicalName(s.Field, "mongo"), Order: order})
	}

	mq.Limit = effectiveLimit(q, c)
	mq.Skip = effectiveOffset(q)

	return &Result{Backend: "mongo", Doc: mq, Warnings: collectIndexWarnings(q, c)}, nil
}

// mongoProjection builds the inclusion document for fields.
//
// A path whose ancestor is also listed is left out: the ancestor already returns
// it, and Mongo rejects the pair as a path collision. And "_id", which Mongo
// returns unless told otherwise, is switched off when the config hides it.
func mongoProjection(c *config.Config, fields []string) map[string]any {
	listed := make(map[string]bool, len(fields))
	for _, name := range fields {
		listed[c.PhysicalName(name, "mongo")] = true
	}
	proj := make(map[string]any, len(listed))
	for path := range listed {
		covered := false
		for i := 0; i < len(path); i++ {
			if path[i] == '.' && listed[path[:i]] {
				covered = true
				break
			}
		}
		if !covered {
			proj[path] = 1
		}
	}
	if _, asked := proj["_id"]; !asked {
		for i := range c.Fields {
			f := &c.Fields[i]
			if !f.EffectiveReturnable() && c.PhysicalName(f.Name, "mongo") == "_id" {
				proj["_id"] = 0
			}
		}
	}
	return proj
}

// mongoArrayOf reports which array of sub-documents a field lives in.
func mongoArrayOf(c *config.Config) func(string) string {
	return func(field string) string {
		path, _, _ := c.MongoElemMatch(field)
		return path
	}
}

// mongoCollection resolves the physical collection name, defaulting to the
// entity name when no mapping is configured.
func mongoCollection(q *ast.Query, c *config.Config) string {
	if bc, ok := c.Backends["mongo"]; ok && bc.Source() != "" {
		return bc.Source()
	}
	return q.Entity
}

// mongoCondition dispatches on node type, returning a filter fragment.
func mongoCondition(c *config.Config, cond *ast.Condition, now time.Time) (map[string]any, error) {
	switch cond.Type {
	case ast.CondLogical:
		return mongoLogical(c, cond, now)
	case ast.CondComparison:
		return mongoComparison(c, cond, now)
	default:
		return nil, fmt.Errorf("mongo: unknown condition type %q", cond.Type)
	}
}

// mongoLogical renders AND/OR/NOT. AND is flattened into a single document when
// the child field keys do not collide (matching idiomatic Mongo), otherwise it
// falls back to $and. OR uses $or; NOT uses $nor over its single child.
func mongoLogical(c *config.Config, cond *ast.Condition, now time.Time) (map[string]any, error) {
	// Arity is checked, not assumed. Generator is an exported interface and
	// DefaultRegistry an exported constructor, so an AST that never passed
	// Validate reaches here whenever a caller fans out to several backends
	// straight from the registry. Every other malformed node in this file is an
	// error; a childless logical node used to be a panic.
	if len(cond.Children) == 0 {
		return nil, fmt.Errorf("mongo: logical %q has no children", cond.Op)
	}
	if cond.Op == ast.OpNOT && len(cond.Children) != 1 {
		return nil, fmt.Errorf("mongo: NOT must have exactly one child, got %d", len(cond.Children))
	}

	children := orderedChildren(c, cond.Children) // predicate ordering
	parts := make([]map[string]any, 0, len(children))
	for _, ch := range children {
		if ch == nil {
			return nil, fmt.Errorf("mongo: logical %q has a nil child", cond.Op)
		}
		m, err := mongoCondition(c, ch, now)
		if err != nil {
			return nil, err
		}
		parts = append(parts, m)
	}
	switch cond.Op {
	case ast.OpAND:
		return mergeAnd(parts, cond.Distinct), nil
	case ast.OpOR:
		return map[string]any{"$or": toAnySlice(parts)}, nil
	case ast.OpNOT:
		nor := map[string]any{"$nor": toAnySlice(parts)}
		// $nor alone matches documents that do not have the field at all, where
		// the SQL side does not: `NOT (status = $1)` is NULL, not TRUE, for a row
		// with a NULL status, so the row is excluded. Requiring the field to exist
		// restores the SQL reading — see mongoExistenceGuard for exactly when it
		// applies. pushNot has already moved the NOT down to a single comparison,
		// or to a same-element group, which takes no guard.
		if guard, ok := mongoExistenceGuard(c, cond.Children[0]); ok {
			return map[string]any{"$and": []any{nor, guard}}, nil
		}
		return nor, nil
	default:
		return nil, fmt.Errorf("mongo: unknown logical operator %q", cond.Op)
	}
}

// mongoExistenceGuard returns the {field: {$ne: null}} document that makes a
// negated predicate agree with SQL's three-valued logic, when one applies.
//
// It applies to the negation of a VALUE comparison. In SQL, comparing a NULL
// column against anything yields NULL, which is not TRUE, so the row is excluded
// whether or not the comparison is wrapped in NOT. Mongo has no such rule: a
// missing field simply fails to match, which makes the negation succeed.
// $ne:null is true only for a field that is present and not null — the exact
// opposite of isNull — which reproduces the SQL answer. ($exists:true would let
// through a document that stores an explicit null.)
//
// It does NOT apply to:
//
//   - isNull / isNotNull, which are about absence and already agree. Requiring
//     existence under NOT(isNotNull) would wrongly drop documents missing the
//     field, which SQL counts as NULL and therefore returns.
//   - a NOT over a same-element group, the one logical subtree pushNot leaves
//     whole. It asks about array elements, not about one field of the document.
func mongoExistenceGuard(c *config.Config, child *ast.Condition) (map[string]any, bool) {
	if child == nil || child.Type != ast.CondComparison || ast.IsNullOperator(child.Operator) {
		return nil, false
	}
	// A nested (elemMatch) field is addressed relative to an array element; the
	// array itself existing says nothing about the element's key, so the guard
	// would not mean what it says. NOT there reads "no element matches".
	if _, _, nested := c.MongoElemMatch(child.Field); nested {
		return nil, false
	}
	return map[string]any{c.PhysicalName(child.Field, "mongo"): map[string]any{"$ne": nil}}, true
}

// mongoComparison renders one predicate as a {field: expr} document.
//
// A field declared inside an array of sub-documents (elemMatch) is rendered
// against its path *relative* to one element and then wrapped in $elemMatch, so
// the predicate is anchored to a single element rather than to the array as a
// whole. Sibling predicates on the same array are folded together later, in
// mergeAnd — that is what makes "sku ABC costing over 100" mean one item.
func mongoComparison(c *config.Config, cond *ast.Condition, now time.Time) (map[string]any, error) {
	arrayPath, rel, nested := c.MongoElemMatch(cond.Field)
	if nested {
		doc, err := mongoPredicate(c, cond, rel, now) // keyed relative to the element
		if err != nil {
			return nil, err
		}
		return map[string]any{arrayPath: map[string]any{"$elemMatch": doc}}, nil
	}
	return mongoPredicate(c, cond, c.PhysicalName(cond.Field, "mongo"), now)
}

// mongoPredicate renders one comparison against an explicit filter key. The key
// is passed in rather than derived so the same operator logic serves both a
// top-level path ("items.sku") and an $elemMatch-relative one ("sku").
func mongoPredicate(c *config.Config, cond *ast.Condition, field string, now time.Time) (map[string]any, error) {

	// The declared type every literal in this predicate is read as (for an
	// array field, its item type) — it decides how scalars and list elements
	// alike are converted, so a date becomes a real Date whatever kind tag the
	// model put on it.
	elemType := valuetype.CondScalarType(c, cond)

	// The field's declared value-case rule, resolved once for every branch
	// below. OpRegex is the one operator that must not use it: its value is a
	// pattern whose escapes change meaning with case (\d vs \D).
	vc := config.ValueCaseFor(c, cond.Field)

	// caseInsensitive only ever means something for a plain string field — load
	// rejects it on any other type — but this path is also reachable straight
	// through the exported Generator with a hand-built AST that never saw
	// validation, so the type is re-checked here rather than trusted.
	ci := elemType == config.FieldString && config.CaseInsensitiveFor(c, cond.Field)

	// scalar renders the predicate's single operand, or reports why it cannot.
	scalar := func() (any, error) { return mongoScalar(cond.Value, elemType, now, vc) }

	switch cond.Operator {
	case ast.OpIsNull:
		return map[string]any{field: nil}, nil
	case ast.OpIsNotNull:
		return map[string]any{field: map[string]any{"$ne": nil}}, nil
	case ast.OpEquals:
		if ci {
			// Mongo has no case-insensitive equality operator, and a per-query
			// `collation` is the wrong tool here — it applies to every string
			// comparison in the operation, including sibling predicates that
			// never asked to be case-blind. An anchored, escaped regex is scoped
			// to this one field, and — being a fixed prefix — can still use an
			// index the same way a SQL `LIKE 'prefix%'` can.
			s, err := mongoString(cond, ast.OpEquals)
			if err != nil {
				return nil, err
			}
			return regexExpr(field, "^"+regexp.QuoteMeta(s)+"$", "i"), nil
		}
		return mongoScalarExpr(field, "", scalar)
	case ast.OpNotEquals:
		if ci {
			s, err := mongoString(cond, ast.OpNotEquals)
			if err != nil {
				return nil, err
			}
			// Same NULL-semantics correction as the case-sensitive branch below:
			// $ne:null keeps a missing or null field from counting as "not equal".
			return map[string]any{field: map[string]any{
				"$not": map[string]any{"$regex": "^" + regexp.QuoteMeta(s) + "$", "$options": "i"},
				"$ne":  nil,
			}}, nil
		}
		// $ne alone matches documents that do not carry the field; SQL's
		// `status <> $1` evaluates to NULL for a NULL status and excludes the row.
		// Listing null as a second excluded value (which Mongo also reads as
		// "missing") is what makes the two backends select the same rows from the
		// same AST — the cross-backend equivalence the library promises.
		v, err := scalar()
		if err != nil {
			return nil, err
		}
		return expr(field, "$nin", []any{v, nil}), nil
	case ast.OpGt:
		return mongoScalarExpr(field, "$gt", scalar)
	case ast.OpLt:
		return mongoScalarExpr(field, "$lt", scalar)
	case ast.OpGte:
		return mongoScalarExpr(field, "$gte", scalar)
	case ast.OpLte:
		return mongoScalarExpr(field, "$lte", scalar)
	case ast.OpAfter:
		return mongoScalarExpr(field, "$gte", scalar) // inclusive, per design doc
	case ast.OpBefore:
		return mongoScalarExpr(field, "$lte", scalar)
	case ast.OpBetween:
		if cond.Value != nil && cond.Value.Kind == ast.KindPeriod {
			// Half-open, same as SQL: $lt on the first instant of the next unit.
			start, end, err := ResolvePeriod(now, c, cond.Value)
			if err != nil {
				return nil, fmt.Errorf("mongo: %w", err)
			}
			return map[string]any{field: map[string]any{"$gte": start, "$lt": end}}, nil
		}
		elems, err := sliceValue("mongo", ast.OpBetween, cond.Value, 2)
		if err != nil {
			return nil, err
		}
		conv := mongoElems(elems, elemType, vc)
		return map[string]any{field: map[string]any{"$gte": conv[0], "$lte": conv[1]}}, nil
	case ast.OpIn:
		elems, err := sliceValue("mongo", ast.OpIn, cond.Value, 0)
		if err != nil {
			return nil, err
		}
		if ci {
			// $in matches a regex element against a string field, but only when
			// the element is an actual BSON regex — a plain string element
			// compares literally. Rendering as $or of anchored patterns gets the
			// same "any of these, ignoring case" result through the same
			// {$regex,$options} shape every other branch here already uses.
			branches, err := mongoCaseInsensitiveBranches(field, elems)
			if err != nil {
				return nil, err
			}
			return map[string]any{"$or": branches}, nil
		}
		return expr(field, "$in", mongoElems(elems, elemType, vc)), nil
	case ast.OpNotIn:
		elems, err := sliceValue("mongo", ast.OpNotIn, cond.Value, 0)
		if err != nil {
			return nil, err
		}
		if ci {
			conds, err := mongoCaseInsensitiveNegatedBranches(field, elems)
			if err != nil {
				return nil, err
			}
			// Same NULL-semantics correction as the case-sensitive branch below:
			// a missing or null field must not count as "none of these".
			conds = append(conds, map[string]any{field: map[string]any{"$ne": nil}})
			return map[string]any{"$and": conds}, nil
		}
		// Same NULL-semantics correction as notEquals: $nin matches a missing
		// field, `NOT IN` does not match a NULL column.
		return expr(field, "$nin", append(mongoElems(elems, elemType, vc), nil)), nil
	case ast.OpContainsAll:
		elems, err := sliceValue("mongo", ast.OpContainsAll, cond.Value, 0)
		if err != nil {
			return nil, err
		}
		return expr(field, "$all", mongoElems(elems, elemType, vc)), nil
	case ast.OpContainsAny:
		elems, err := sliceValue("mongo", ast.OpContainsAny, cond.Value, 0)
		if err != nil {
			return nil, err
		}
		return expr(field, "$in", mongoElems(elems, elemType, vc)), nil
	case ast.OpContains:
		// Array field: membership. String field: case-insensitive substring.
		if f, ok := c.FieldByName(cond.Field); ok && f.Type == config.FieldArray {
			return mongoScalarExpr(field, "", scalar)
		}
		// Fold before quoting, so the pattern is built from the physical form.
		// The "i" option already makes this branch case-blind regardless of the
		// caseInsensitive flag — Mongo contains has always ignored case; only
		// Postgres LIKE and MySQL's binary collations needed the flag to catch up.
		s, err := mongoString(cond, ast.OpContains)
		if err != nil {
			return nil, err
		}
		return regexExpr(field, regexp.QuoteMeta(config.ApplyCase(vc, s)), "i"), nil
	case ast.OpStartsWith:
		s, err := mongoString(cond, ast.OpStartsWith)
		if err != nil {
			return nil, err
		}
		return regexExpr(field, "^"+regexp.QuoteMeta(config.ApplyCase(vc, s)), regexOptions(ci)), nil
	case ast.OpEndsWith:
		s, err := mongoString(cond, ast.OpEndsWith)
		if err != nil {
			return nil, err
		}
		return regexExpr(field, regexp.QuoteMeta(config.ApplyCase(vc, s))+"$", regexOptions(ci)), nil
	case ast.OpRegex:
		s, err := mongoString(cond, ast.OpRegex)
		if err != nil {
			return nil, err
		}
		return regexExpr(field, s, ""), nil // raw pattern; policy gates this upstream
	default:
		return nil, fmt.Errorf("mongo: unsupported operator %q", cond.Operator)
	}
}

// mongoScalarExpr builds {field: {op: value}} — or {field: value} when op is
// empty — resolving the operand through render first so a value the generator
// cannot compile becomes an error rather than a silently wrong document.
func mongoScalarExpr(field, op string, render func() (any, error)) (map[string]any, error) {
	v, err := render()
	if err != nil {
		return nil, err
	}
	if op == "" {
		return map[string]any{field: v}, nil
	}
	return expr(field, op, v), nil
}

// mongoString reads a predicate's operand as text, which the pattern-building
// operators require. The validator guarantees it on the Engine path; this is the
// exported path's own check.
func mongoString(cond *ast.Condition, op ast.Operator) (string, error) {
	if cond.Value == nil {
		return "", fmt.Errorf("mongo: operator %q requires a value", op)
	}
	s, ok := cond.Value.AsString()
	if !ok {
		return "", fmt.Errorf("mongo: operator %q requires a string value", op)
	}
	return s, nil
}

// expr builds {field: {op: val}}.
func expr(field, op string, val any) map[string]any {
	return map[string]any{field: map[string]any{op: val}}
}

// regexExpr builds a $regex predicate, adding $options only when non-empty.
func regexExpr(field, pattern, options string) map[string]any {
	inner := map[string]any{"$regex": pattern}
	if options != "" {
		inner["$options"] = options
	}
	return map[string]any{field: inner}
}

// regexOptions returns Mongo's case-insensitive flag when ci is set, or "" to
// leave a pattern's own case sensitivity alone.
func regexOptions(ci bool) string {
	if ci {
		return "i"
	}
	return ""
}

// mongoCaseInsensitiveBranches renders each element of an `in` list as its own
// anchored, case-insensitive equality predicate, for $or to combine into "any
// of these, ignoring case".
func mongoCaseInsensitiveBranches(field string, elems []any) ([]any, error) {
	out := make([]any, len(elems))
	for i, e := range elems {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("mongo: caseInsensitive field %q requires string values, got %T", field, e)
		}
		out[i] = regexExpr(field, "^"+regexp.QuoteMeta(s)+"$", "i")
	}
	return out, nil
}

// mongoCaseInsensitiveNegatedBranches is the `notIn` counterpart: each element
// becomes a predicate that the document must NOT match, for $and to combine
// into "none of these, ignoring case". The caller still has to add its own
// $exists:true — a missing field satisfies every one of these individually,
// same as it would satisfy $nin, and that is not the notIn result either
// backend promises.
func mongoCaseInsensitiveNegatedBranches(field string, elems []any) ([]any, error) {
	out := make([]any, len(elems))
	for i, e := range elems {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("mongo: caseInsensitive field %q requires string values, got %T", field, e)
		}
		out[i] = map[string]any{field: map[string]any{
			"$not": map[string]any{"$regex": "^" + regexp.QuoteMeta(s) + "$", "$options": "i"},
		}}
	}
	return out, nil
}

// mergeAnd flattens AND children into one document when their top-level keys do
// not collide; on any collision it falls back to an explicit $and array.
// Sibling $elemMatch predicates on the same array are folded first, so they
// reach the collision check as a single key.
func mergeAnd(parts []map[string]any, distinct bool) map[string]any {
	// distinct (BUG-02): the AND asked for different array elements, so sibling
	// $elemMatch predicates must stay separate. They share a key, so the
	// collision check below renders them as an explicit $and — two independent
	// element matches, each free to be satisfied by a different element.
	if !distinct {
		parts = foldElemMatches(parts)
	}
	acc := map[string]any{}
	for _, p := range parts {
		for k := range p {
			if _, exists := acc[k]; exists { // key collision (e.g. two predicates on the same field)
				list := make([]any, len(parts))
				for i, pp := range parts {
					list[i] = pp
				}
				return map[string]any{"$and": list}
			}
		}
		for k, v := range p {
			acc[k] = v
		}
	}
	return acc
}

// foldElemMatches merges the AND siblings that target the same array of
// sub-documents into one $elemMatch, and returns the parts unchanged when there
// is nothing to fold.
//
// This is the whole point of the elemMatch declaration. Left alone, two
// predicates on "items" render as two separate documents; ANDed, Mongo then
// satisfies each one independently and a document matches when element #1 has
// the sku and element #7 has the price. Folding them into a single $elemMatch
// forces both onto the same element, which is what the sentence said.
//
// A part qualifies only when it is exactly {path: {"$elemMatch": {…}}} — the
// shape mongoComparison produces — so nothing else in the tree is touched. The
// merged document keeps the position of the group's first member, preserving
// the index/priority ordering applied upstream.
func foldElemMatches(parts []map[string]any) []map[string]any {
	groups := map[string][]map[string]any{} // array path -> inner docs, in order
	for _, p := range parts {
		if path, inner, ok := elemMatchPart(p); ok {
			groups[path] = append(groups[path], inner)
		}
	}
	if len(groups) == 0 {
		return parts // no nested predicates: leave the slice exactly as it was
	}

	out := make([]map[string]any, 0, len(parts))
	done := map[string]bool{} // arrays already emitted, so each appears once
	for _, p := range parts {
		path, _, ok := elemMatchPart(p)
		if !ok {
			out = append(out, p) // ordinary predicate, passed through untouched
			continue
		}
		if done[path] {
			continue // already folded into the group's first occurrence
		}
		done[path] = true
		if len(groups[path]) == 1 {
			out = append(out, p) // single predicate on this array: nothing to merge
			continue
		}
		out = append(out, map[string]any{path: map[string]any{"$elemMatch": mergeElemDocs(groups[path])}})
	}
	return out
}

// elemMatchPart recognises a single-key {path: {"$elemMatch": doc}} document and
// returns its two halves. Anything else is reported as not an $elemMatch.
func elemMatchPart(p map[string]any) (path string, inner map[string]any, ok bool) {
	if len(p) != 1 {
		return "", nil, false
	}
	for k, v := range p {
		m, isMap := v.(map[string]any)
		if !isMap || len(m) != 1 {
			return "", nil, false
		}
		doc, isDoc := m["$elemMatch"].(map[string]any)
		if !isDoc {
			return "", nil, false
		}
		return k, doc, true
	}
	return "", nil, false
}

// mergeElemDocs merges several $elemMatch inner documents into one, so every
// predicate must hold for the same array element.
//
// Two predicates on the same relative key are combined when both are operator
// documents with disjoint operators ($gte + $lte becomes a range on one key).
// Anything else — two equality values, or the same operator twice — cannot be
// expressed as one key without discarding a predicate, so it is preserved in an
// $and *inside* the $elemMatch. That keeps the same-element guarantee even when
// the result is unsatisfiable, which is the honest compilation of a request
// like "sku is A and sku is B".
func mergeElemDocs(docs []map[string]any) map[string]any {
	acc := map[string]any{}
	var conflicts []any // predicates that cannot fold into acc without loss
	for _, d := range docs {
		for _, k := range sortedKeys(d) { // sorted: map order is random, output must not be
			v := d[k]
			prev, exists := acc[k]
			if !exists {
				acc[k] = v
				continue
			}
			if merged, ok := mergeOperatorDocs(prev, v); ok {
				acc[k] = merged
				continue
			}
			conflicts = append(conflicts, map[string]any{k: v})
		}
	}
	if len(conflicts) > 0 {
		// A predicate may have brought an $and of its own (a case-insensitive notIn
		// does). Assigning over it dropped that predicate from the query (BUG-16).
		// Copied, not appended in place: the slice belongs to the predicate.
		var all []any
		if existing, ok := acc["$and"].([]any); ok {
			all = append(all, existing...)
		}
		acc["$and"] = append(all, conflicts...)
	}
	return acc
}

// mergeOperatorDocs combines {"$gte":100} and {"$lte":500} into one document.
// It refuses (ok=false) unless both sides are operator documents — every key
// starting with "$" — using disjoint operators, because merging a repeated
// operator would silently drop one of the two predicates.
func mergeOperatorDocs(a, b any) (map[string]any, bool) {
	am, ok := operatorDoc(a)
	if !ok {
		return nil, false
	}
	bm, ok := operatorDoc(b)
	if !ok {
		return nil, false
	}
	out := make(map[string]any, len(am)+len(bm))
	for k, v := range am {
		out[k] = v
	}
	for k, v := range bm {
		if _, dup := out[k]; dup { // same operator twice: not mergeable
			return nil, false
		}
		out[k] = v
	}
	return out, true
}

// operatorDoc reports whether v is a non-empty document whose every key is a
// Mongo operator ("$gt", "$in", …), returning it when so.
func operatorDoc(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil, false
	}
	for k := range m {
		if !strings.HasPrefix(k, "$") {
			return nil, false
		}
	}
	return m, true
}

// sortedKeys returns a document's keys in lexical order, so every merge walks
// them in the same sequence on every run.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// toAnySlice converts a slice of filter documents into []any for $or/$nor.
func toAnySlice(parts []map[string]any) []any {
	out := make([]any, len(parts))
	for i, p := range parts {
		out[i] = p
	}
	return out
}

// mongoScalar converts a scalar Value into its Mongo Go value, reading the
// payload as the type the config declares rather than as the kind tag the model
// wrote (valuetype.go) — a date the model tagged "string" must still reach the
// driver as a Date, or it would be compared against ISODates as text and match
// nothing. Dates (absolute and relative) therefore become time.Time. The
// field's value-case rule reaches only the text types; a date has stopped being
// text by the time it is written, and numbers/booleans have no case to force.
func mongoScalar(v *ast.Value, declared config.FieldType, now time.Time, vc config.ValueCase) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("mongo: predicate requires a value")
	}
	if v.Kind == ast.KindRelativeDate { // no payload: unit/amount resolve against the clock
		t, err := ResolveRelative(now, v.Unit, v.Amount)
		if err != nil {
			return nil, fmt.Errorf("mongo: %w", err)
		}
		return t, nil
	}
	switch declared {
	case config.FieldDate:
		s, _ := v.AsString()
		return datetime.ParseDate(s), nil
	case config.FieldNumber:
		return v.V, nil // the payload itself: a large integer must not pass through float64
	case config.FieldBoolean:
		b, _ := v.AsBool()
		return b, nil
	default: // string, enum
		s, _ := v.AsString()
		return config.ApplyCase(vc, s), nil
	}
}

// mongoElems converts raw array elements, turning date strings into time.Time
// when the element type is date and applying the field's value-case rule to
// every remaining string. Date elements are converted first, so a date array is
// never recased — it never stays a string long enough to matter.
func mongoElems(elems []any, elemType config.FieldType, vc config.ValueCase) []any {
	out := make([]any, len(elems))
	for i, e := range elems {
		if elemType == config.FieldDate {
			if s, ok := e.(string); ok {
				out[i] = datetime.ParseDate(s)
				continue
			}
		}
		out[i] = config.ApplyCaseAny(vc, e)
	}
	return out
}
