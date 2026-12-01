// Package scope implements caller-supplied scope filters: the predicates a
// multi-tenant application forces onto every query, normalized into typed
// conditions and AND-ed onto the root of the filter tree after validation.
package scope

// Caller-supplied scope filters (v0.0.2).
//
// Some predicates are not the user's to choose. A multi-tenant application knows
// the caller's subscription, user, and enterprise before any question is asked,
// and every query must be confined to them no matter what the natural-language
// request says. Those values are not part of the query vocabulary — they are not
// something a user should be able to phrase, widen, or omit — so they do not
// belong in the config's field list and must never be exposed to the model.
//
// This file implements that: a map handed to Translate/GenerateFrom, normalized
// into typed predicates and AND-ed onto the root of the filter tree AFTER the
// model's AST has been validated. Two properties follow from where the injection
// happens, and both matter:
//
//   - The model never sees these fields, so it cannot reference, relax, or
//     negate them. It never even learns they exist.
//   - The injection is at the ROOT of the tree, so a filter the model produced
//     as `A OR B` becomes `scope AND (A OR B)`. A scope predicate can only ever
//     narrow the result set; there is no AST the model can emit that escapes it.
//
// Scope keys need not appear in the config (the common case: a tenant column the
// NLP layer should not know about). When a key IS registered, its declared type,
// enum domain, and numeric bounds are enforced, so a wrong-typed or misspelled
// enum fails loudly at the call instead of silently matching nothing.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/explain"
	"github.com/awsaman-ai/queryforge/internal/identifier"
	"github.com/awsaman-ai/queryforge/internal/validate"
)

// ErrScope tags every failure caused by the caller-supplied scope map, as
// opposed to the model's output or the config. Callers (and the HTTP facade)
// use errors.Is to tell "the calling code passed a bad scope" — a programming
// error, 400-shaped, never worth retrying — apart from a model or validation
// failure.
var ErrScope = errors.New("invalid scope")

// Scope carries additional filters supplied by the calling application rather
// than by the user's question: subscription, tenant, user, enterprise ids and
// the like. Every entry is AND-ed onto every query the engine compiles.
//
// Values may be:
//
//	scalar            string, bool, any int/uint/float, or time.Time  -> equals
//	list              a slice or array of those                       -> in
//
// On a field the config declares as an array, the same shapes mean membership
// instead: a scalar becomes contains, a list becomes containsAny.
//
// A nil or empty Scope injects nothing, so existing call sites keep their exact
// behaviour by passing nil.
type Scope map[string]any

// ScopeFilter is one normalized scope entry: the predicate that was actually
// AND-ed into the query. It is reported back on TranslateResult.Scope so an
// audit log can record precisely what was forced onto the query, without having
// to re-derive it from the map.
type ScopeFilter struct {
	Field    string       `json:"field"`    // logical field name (physical mapping applied at generation)
	Operator ast.Operator `json:"operator"` // equals/in, or contains/containsAny on an array field
	Value    *ast.Value   `json:"value"`    // typed literal, same union the AST uses
	Declared bool         `json:"declared"` // true when the config registers this field, so its rules were enforced
}

// String renders the filter for logs, e.g. `subscriptionId equals "SUB-42"`.
func (s ScopeFilter) String() string {
	// No *Config in scope here (this is a standalone log-line renderer, not the
	// Explain readback), so the field always renders by its raw AST name.
	return explain.DescribeComparison(&ast.Condition{
		Type: ast.CondComparison, Field: s.Field, Operator: s.Operator, Value: s.Value,
	}, nil)
}

// checkRequired enforces policy.requiredScope: the config's assertion that
// scope is mandatory rather than optional.
//
// This is the missing half of the scope guarantee. Everything else in this file
// makes a scope predicate impossible for the model to escape once it exists;
// none of it obliged the application to supply one in the first place. A
// forgotten scope argument produced a perfectly valid, perfectly unscoped query
// — no error, no warning, every tenant's rows. This turns that into a failure at
// the call site, which is where the mistake actually is.
//
// Presence is all that is checked here. Whether the value is usable is settled
// by scopeFilterFor and the blank check in the scalar/list builders, which run
// on every scope entry whether or not it was required.
func checkRequired(s Scope, c *config.Config) error {
	required, ok := c.RequiredScopeKeys()
	if !ok {
		return nil // scope is optional for this config
	}

	// Match on trimmed keys, because Normalize trims before building predicates:
	// a caller passing " tenantId" gets a tenantId predicate, so it would be
	// incoherent for the requirement check to say the key is missing.
	present := make(map[string]bool, len(s))
	for k := range s {
		if name := strings.TrimSpace(k); name != "" {
			present[name] = true
		}
	}

	if len(required) == 0 { // mode "any"
		if len(present) == 0 {
			return fmt.Errorf("%w: this config requires a scope, but none was passed; "+
				"pass the caller's tenant/user predicate as the scope argument", ErrScope)
		}
		return nil
	}

	// mode "fields": report every missing key at once. A caller wiring up scope
	// for the first time should not have to rerun to discover the second name.
	var missing []string
	for _, name := range required {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: this config requires scope key(s) %s, which the scope did not provide; "+
			"pass a value for each", ErrScope, quoteList(missing))
	}
	return nil
}

// quoteList renders names as `"a", "b"` for an error message.
func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}

// blankString reports whether a scope value is a string with nothing in it.
//
// A blank scope value is never meaningful and is always a bug: `tenantId: ""`
// compiles to `tenant_id = ”`, which is syntactically fine, matches no row, and
// so returns an empty result that reads exactly like "this tenant has no data".
// It is the quietest possible failure, and it typically comes from an unset
// environment variable or a claim that was missing from a token.
//
// Only KindString is considered. Numeric zero and false are legitimate values —
// a tenant id of 0, a boolean scope flag — and time.Time arrives as KindDate, so
// none of them are reachable here.
func blankString(kind ast.ValueKind, payload any) bool {
	if kind != ast.KindString {
		return false
	}
	s, ok := payload.(string)
	return ok && strings.TrimSpace(s) == ""
}

// Normalize turns the caller's map into an ordered, typed, validated list
// of predicates. It returns nil for an empty scope so the no-scope path costs
// nothing.
//
// Keys are processed in sorted order. That is not cosmetic: it makes the
// generated SQL, its bound-argument order, and the Mongo filter document
// byte-identical for the same input, which is what lets scope behaviour be
// covered by ordinary golden tests.
func Normalize(s Scope, c *config.Config) ([]ScopeFilter, error) {
	// Ahead of the empty-scope shortcut below: a config that demands scope has
	// to fail on the caller who passed none, and that is exactly the case the
	// shortcut would otherwise wave through.
	if err := checkRequired(s, c); err != nil {
		return nil, err
	}
	if len(s) == 0 {
		return nil, nil // nothing to inject: existing behaviour, unchanged
	}

	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	seen := make(map[string]string, len(s)) // trimmed name -> the raw key that claimed it
	out := make([]ScopeFilter, 0, len(keys))
	for _, k := range keys {
		name := strings.TrimSpace(k)
		if name == "" {
			return nil, fmt.Errorf("%w: a scope key is empty; every key must name a field", ErrScope)
		}
		// A scope key is the one input to the tenant-isolation guarantee that had
		// no validation at all. When the config does not declare it — the
		// documented, common case for a tenant column the NLP layer must not know
		// about — PhysicalName passes it through verbatim, and the SQL generator
		// writes it into the statement as an identifier. A key of
		// `tenant_id = 'X' OR 1=1 --` therefore became syntax, and commented out
		// the bound placeholder that was meant to follow it.
		//
		// The same key is a BSON filter key on the Mongo side, where a leading "$"
		// is read as an operator. ValidIdentPath rules out both, and is checked
		// before any predicate is built so nothing downstream has to.
		if !identifier.ValidIdentPath(name) {
			return nil, fmt.Errorf("%w: key %q is not a valid field name; a scope key must be one or more "+
				"dot-separated identifiers (letters, digits and underscores, not starting with a digit)", ErrScope, k)
		}
		// " userId" and "userId" would compile to the same predicate twice, and
		// which one wins would depend on map ordering. Reject rather than guess.
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf("%w: keys %q and %q both name field %q; remove one", ErrScope, prev, k, name)
		}
		seen[name] = k

		sf, err := scopeFilterFor(name, s[k], c)
		if err != nil {
			return nil, err
		}
		out = append(out, sf)
	}
	return out, nil
}

// scopeFilterFor converts one map entry into a typed predicate, applying the
// config's rules when the field is registered and inferring from the Go value
// when it is not.
func scopeFilterFor(name string, raw any, c *config.Config) (ScopeFilter, error) {
	f, declared := c.FieldByName(name) // nil+false for the usual tenant-column case

	// A nil value is genuinely ambiguous — it could mean "no filter on this key"
	// or "the column IS NULL" — and guessing either way silently changes which
	// rows come back. Make the caller say which they meant.
	if raw == nil {
		return ScopeFilter{}, fmt.Errorf("%w: field %q has a nil value; omit the key to skip the filter, "+
			"or pass an explicit value", ErrScope, name)
	}

	if elems, isList := scopeElems(raw); isList {
		return scopeListFilter(name, elems, f, declared, c)
	}
	return scopeScalarFilter(name, raw, f, declared, c)
}

// scopeScalarFilter builds an equals predicate (contains, on an array field).
func scopeScalarFilter(name string, raw any, f *config.Field, declared bool, c *config.Config) (ScopeFilter, error) {
	kind, payload, ok := scopeScalarValue(raw)
	if !ok {
		return ScopeFilter{}, fmt.Errorf("%w: field %q has unsupported value type %T; "+
			"use a string, number, bool, time.Time, or a slice of those%s", ErrScope, name, raw, byteHint(raw))
	}
	if err := checkPayload(payload); err != nil {
		return ScopeFilter{}, fmt.Errorf("%w: field %q %w", ErrScope, name, err)
	}
	if blankString(kind, payload) {
		return ScopeFilter{}, fmt.Errorf("%w: field %q has an empty value; a scope value must not be blank "+
			"(omit the key to skip the filter, or pass a real value)", ErrScope, name)
	}

	op := ast.OpEquals
	if declared {
		// On an array field a bare scalar means "this element is present", which
		// is `contains`, not equality against the whole array.
		if f.Type == config.FieldArray {
			op = ast.OpContains
		}
		kind = coerceKind(kind, scopeElemType(f))
	}

	v := &ast.Value{Kind: kind, V: payload}
	cond := &ast.Condition{Type: ast.CondComparison, Field: name, Operator: op, Value: v}
	if err := checkScopeAgainstConfig(name, cond, f, declared, c); err != nil {
		return ScopeFilter{}, err
	}
	return ScopeFilter{Field: name, Operator: op, Value: v, Declared: declared}, nil
}

// scopeListFilter builds an in predicate (containsAny, on an array field).
func scopeListFilter(name string, elems []any, f *config.Field, declared bool, c *config.Config) (ScopeFilter, error) {
	// An empty list has no safe reading. As SQL it is a syntax error (`IN ()`);
	// read literally it matches nothing, silently emptying every result. Neither
	// is plausibly what the caller meant.
	if len(elems) == 0 {
		return ScopeFilter{}, fmt.Errorf("%w: field %q has an empty list; a list must hold at least one value "+
			"(omit the key to skip the filter)", ErrScope, name)
	}

	conv := make([]any, len(elems))
	for i, e := range elems {
		kind, payload, ok := scopeScalarValue(e)
		if !ok {
			return ScopeFilter{}, fmt.Errorf("%w: field %q element %d has unsupported value type %T; "+
				"list elements must be strings, numbers, bools, or time.Time", ErrScope, name, i, e)
		}
		if err := checkPayload(payload); err != nil {
			return ScopeFilter{}, fmt.Errorf("%w: field %q element %d %w", ErrScope, name, i, err)
		}
		// One blank entry in an IN list is the same silent bug as a blank
		// scalar, but harder to spot: the other elements still match, so the
		// query looks like it worked and simply returns too few rows.
		if blankString(kind, payload) {
			return ScopeFilter{}, fmt.Errorf("%w: field %q element %d is empty; a scope value must not be blank "+
				"(remove the element, or pass a real value)", ErrScope, name, i)
		}
		conv[i] = payload
	}

	op := ast.OpIn
	if declared && f.Type == config.FieldArray {
		op = ast.OpContainsAny // "any of these tags is present"
	}

	v := &ast.Value{Kind: ast.KindArray, V: conv}
	cond := &ast.Condition{Type: ast.CondComparison, Field: name, Operator: op, Value: v}
	if err := checkScopeAgainstConfig(name, cond, f, declared, c); err != nil {
		return ScopeFilter{}, err
	}
	return ScopeFilter{Field: name, Operator: op, Value: v, Declared: declared}, nil
}

// checkScopeAgainstConfig applies the config's *value* rules — declared type,
// enum domain, numeric min/max — to a scope predicate on a registered field.
//
// It deliberately skips the capability flags (queryable, filterable) and the
// per-field operator whitelist that the model's AST must satisfy. Those exist to
// bound what a *user's sentence* may reach; scope comes from the application's
// own code, and the primary use case is precisely a field hidden from the NLP
// surface (queryable:false) that every query must still be confined to. Value
// correctness, by contrast, is always worth enforcing: a misspelled enum or a
// string where a number belongs is a bug that would otherwise return zero rows
// with no explanation.
//
// Unregistered fields have no rules to check — the config says nothing about
// them — so they pass through with the type inferred from the Go value.
func checkScopeAgainstConfig(name string, cond *ast.Condition, f *config.Field, declared bool, c *config.Config) error {
	if !declared {
		return nil
	}
	elemType := scopeElemType(f)

	var errs validate.ValidationErrors
	if ast.IsArrayValueOperator(cond.Operator) {
		errs = validate.ValidateArrayValue(c, "scope."+name, f, elemType, cond)
	} else {
		errs = validate.ValidateScalarValue(c, "scope."+name, f, elemType, cond.Value)
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrScope, errs.Error())
}

// scopeElemType returns the type a value is checked against: the element type
// for an array field, the field's own type otherwise.
func scopeElemType(f *config.Field) config.FieldType {
	if f.Type != config.FieldArray {
		return f.Type
	}
	if f.ItemType != "" {
		return f.ItemType
	}
	return config.FieldString
}

// coerceKind retags a kind inferred from a Go value with what the config
// declares. A Go string is KindString on its own, but must be KindEnum on an
// enum field (so the domain check fires) and KindDate on a date field (so the
// generators emit a real date rather than a bare string).
func coerceKind(inferred ast.ValueKind, declared config.FieldType) ast.ValueKind {
	if inferred != ast.KindString {
		return inferred // numbers, bools and time.Time are already unambiguous
	}
	switch declared {
	case config.FieldEnum:
		return ast.KindEnum
	case config.FieldDate:
		return ast.KindDate
	default:
		return inferred
	}
}

// checkPayload rejects a scope value that would not reach the database as the
// value the caller holds.
//
// Integers arrive here exact (ast.NumberFromInt), so a float64 at or above 2^53
// came from a float in the caller's own code, most often an id decoded from JSON
// into an any. Its low digits are already gone, and the id it now spells may
// belong to another tenant (BUG-12).
func checkPayload(payload any) error {
	switch x := payload.(type) {
	case float64:
		if !ast.IsNumber(x) {
			return errors.New("is not a finite number")
		}
		if math.Abs(x) >= ast.MaxExactFloatInt {
			return errors.New("is a floating-point number too large to hold an integer exactly; " +
				"pass it as int64, uint64, json.Number or a string")
		}
	case json.Number:
		return errors.New("is a number too large to represent exactly; pass it as a string")
	case string:
		if strings.ContainsRune(x, 0) {
			return errors.New("contains a NUL character")
		}
	}
	return nil
}

// byteHint explains the commonest unsupported type: a raw UUID or key.
func byteHint(raw any) string {
	rv := reflect.ValueOf(raw)
	for rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv = rv.Elem()
	}
	if isBytes(rv) {
		return "; for a UUID or other byte identifier pass its text form, e.g. id.String()"
	}
	return ""
}

// isBytes reports whether rv is a slice or array of bytes, whatever its name.
func isBytes(rv reflect.Value) bool {
	k := rv.Kind()
	return (k == reflect.Slice || k == reflect.Array) && rv.Type().Elem().Kind() == reflect.Uint8
}

// scopeScalarValue maps a Go scalar onto an AST value kind and the payload the
// rest of the library expects. Times normalize to RFC3339 strings and numbers to
// the same payloads JSON decoding of a model-produced AST yields (ast/number.go),
// so a scope predicate and a model predicate on the same field are byte-identical
// downstream, and the generators need no scope-specific code path.
func scopeScalarValue(raw any) (ast.ValueKind, any, bool) {
	// Session and claims structs routinely hold optional ids as pointers, so a
	// caller writing Scope{"userId": claims.UserID} would otherwise hit an
	// "unsupported type *string" for a perfectly ordinary value. Follow one level
	// of indirection; a nil pointer is left to fail as the ambiguous value it is.
	if rv := reflect.ValueOf(raw); rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "", nil, false
		}
		raw = rv.Elem().Interface()
	}

	switch x := raw.(type) {
	case string:
		return ast.KindString, x, true
	case bool:
		return ast.KindBoolean, x, true
	case time.Time:
		return ast.KindDate, x.UTC().Format(time.RFC3339), true

	case int:
		return ast.KindNumber, ast.NumberFromInt(int64(x)), true
	case int8:
		return ast.KindNumber, float64(x), true
	case int16:
		return ast.KindNumber, float64(x), true
	case int32:
		return ast.KindNumber, float64(x), true
	case int64:
		return ast.KindNumber, ast.NumberFromInt(x), true
	case uint:
		return ast.KindNumber, ast.NumberFromUint(uint64(x)), true
	case uint8:
		return ast.KindNumber, float64(x), true
	case uint16:
		return ast.KindNumber, float64(x), true
	case uint32:
		return ast.KindNumber, float64(x), true
	case uint64:
		return ast.KindNumber, ast.NumberFromUint(x), true
	case json.Number: // the stdio protocol, and any caller decoding with UseNumber
		if p, ok := ast.NumberFromJSON(x); ok {
			return ast.KindNumber, p, true
		}
		return ast.KindNumber, x, true // checkPayload reports it
	case float32:
		return ast.KindNumber, float64(x), true
	case float64:
		return ast.KindNumber, x, true

	default:
		return "", nil, false
	}
}

// scopeElems returns the elements of a slice or array value. It accepts any
// element type ([]string, []int, []any, …) so callers are not forced to build
// []any by hand.
//
// Bytes are rejected: []byte, or an array type such as uuid.UUID, is a slice, but
// a caller passing one means "these bytes" (an id, a key) and would otherwise get
// an IN over 16 separate numbers (BUG-24).
func scopeElems(raw any) ([]any, bool) {
	rv := reflect.ValueOf(raw)
	if isBytes(rv) {
		return nil, false // falls through to the scalar path, which reports the type
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out, true
	default:
		return nil, false
	}
}

// Apply returns the AST that will actually be compiled: the scope
// predicates AND-ed onto the root of q's filter.
//
// q is never mutated. The engine hands out the caller's AST (and, with
// ScopeInAST off, keeps reporting it as TranslateResult.AST), so writing into it
// would mean a second GenerateFrom call on the same AST silently injecting the
// scope twice.
func Apply(q *ast.Query, filters []ScopeFilter) *ast.Query {
	if q == nil || len(filters) == 0 {
		return q // nothing to do: the common, zero-cost path
	}

	children := make([]*ast.Condition, 0, len(filters)+1)
	for _, sf := range filters {
		children = append(children, &ast.Condition{
			Type:     ast.CondComparison,
			Field:    sf.Field,
			Operator: sf.Operator,
			Value:    sf.Value,
			Scoped:   true, // marks this node as caller-forced, not user-asked
		})
	}

	// Splice the model's filter in beside the scope predicates. When it is
	// already an AND we lift its children rather than nesting a second AND —
	// AND is associative, so this is the same predicate with one less level of
	// parentheses in the emitted query.
	if q.Filter != nil {
		if q.Filter.Type == ast.CondLogical && q.Filter.Op == ast.OpAND && !q.Filter.Distinct && len(q.Filter.Children) > 0 {
			children = append(children, q.Filter.Children...)
		} else {
			children = append(children, q.Filter)
		}
	}

	out := *q // shallow copy: Select/Sort/Limit/Offset are read-only from here on
	if len(children) == 1 {
		out.Filter = children[0] // a lone scope predicate needs no AND wrapper
	} else {
		out.Filter = &ast.Condition{Type: ast.CondLogical, Op: ast.OpAND, Children: children}
	}
	return &out
}

// Keys extracts the field names from normalized scope filters, for the audit
// trail. Values are deliberately dropped — see the privacy note on observe.Event.
func Keys(filters []ScopeFilter) []string {
	if len(filters) == 0 {
		return nil
	}
	keys := make([]string, 0, len(filters))
	for _, f := range filters {
		keys = append(keys, f.Field)
	}
	return keys
}

// Advisories reports scope keys that look like a misspelling of a declared field
// (BUG-08, QA audit v1.3.0). Undeclared scope keys are the documented, common
// case — a tenant column the NLP layer must not know about — so an undeclared
// key alone proves nothing and never warns. But "tennantId" sitting one edit
// away from a declared "tenantId" almost certainly is the typo it appears to be:
// it would compile against a column that does not exist, and the scope the
// caller thinks is confining the query would not be. Warning only, and only on
// a near miss, so the ordinary undeclared-key case stays silent.
func Advisories(filters []ScopeFilter, c *config.Config) []string {
	var out []string
	for _, sf := range filters {
		if sf.Declared || len(sf.Field) < 4 {
			continue
		}
		best, bestD := "", 3 // anything at distance >= 3 is not a near miss
		for i := range c.Fields {
			n := c.Fields[i].Name
			if d := editDistance(strings.ToLower(sf.Field), strings.ToLower(n)); d < bestD {
				best, bestD = n, d
			}
		}
		if best != "" {
			near := fmt.Sprintf("%d edit(s) from", bestD)
			if bestD == 0 {
				near = "a case-variant of" // names are case-sensitive, so this is still a different column
			}
			out = append(out, fmt.Sprintf(
				"scope key %q is not a declared field but is %s %q — if that was meant, the scope filter "+
					"is compiling against a name that may not exist and is NOT confining the query",
				sf.Field, near, best))
		}
	}
	return out
}

// editDistance is the Levenshtein distance between a and b (rune-wise).
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}
