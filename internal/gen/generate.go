// Package gen holds the backend generators — SQL (Postgres and MySQL), Mongo,
// Elasticsearch and OpenSearch — together with the small framework they share:
// the Generator interface, the Registry that maps a backend id to one, and the
// helpers (effective limit/offset, projection, predicate ordering, index
// warnings) that every generator applies identically.
package gen

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/datetime"
)

// Generator compiles a validated AST into one backend's query. It is the only
// plugin point that touches a specific database dialect; everything upstream
// (planner, validator) is backend-agnostic. Implementations must be pure
// functions of their inputs: no network, no AI, no hidden state.
type Generator interface {
	Backend() string                                                           // stable id, e.g. "sql", "mongo"
	Generate(q *ast.Query, c *config.Config, opts GenOptions) (*Result, error) // AST -> backend query
}

// GenOptions carries per-call generation inputs that are not part of the AST.
type GenOptions struct {
	Now time.Time // reference time for resolving relative dates; zero => time.Now()
}

// now returns the effective reference time (injected for tests, else wall clock).
func (o GenOptions) now() time.Time {
	if o.Now.IsZero() {
		return time.Now().UTC()
	}
	return o.Now
}

// Result is the compiled query in a backend-neutral envelope. SQL-like backends
// fill SQL+Args (parameterized); document/search backends fill Doc with their
// own structure. Warnings are non-fatal advisories (e.g. filtering a
// non-indexed field) that a caller may surface or ignore.
type Result struct {
	Backend  string   // which backend produced this result
	SQL      string   // parameterized SQL text (SQL backends)
	Args     []any    // bound arguments for the SQL placeholders, in order
	Doc      any      // query document for non-SQL backends (e.g. *MongoQuery)
	Warnings []string // advisories that do not block execution
}

// Registry maps backend ids to their generators. Registration is explicit (no
// magic auto-discovery), which keeps builds reproducible and enterprise review
// straightforward.
type Registry struct {
	gens map[string]Generator // backend id -> generator
}

// NewRegistry returns an empty generator registry.
func NewRegistry() *Registry {
	return &Registry{gens: make(map[string]Generator)}
}

// DefaultRegistry returns a registry pre-loaded with the shipped backends.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(SQLGenerator{})        // relational, Postgres dialect ("sql")
	r.Register(MySQLGenerator{})      // relational, MySQL dialect ("mysql")
	r.Register(MongoGenerator{})      // document store
	r.Register(ESGenerator{})         // search, Elasticsearch dialect ("elasticsearch")
	r.Register(OpenSearchGenerator{}) // search, OpenSearch dialect ("opensearch")
	return r
}

// Register adds (or replaces) a generator for its backend id.
func (r *Registry) Register(g Generator) { r.gens[g.Backend()] = g }

// Get looks up a generator by backend id.
func (r *Registry) Get(backend string) (Generator, bool) {
	g, ok := r.gens[backend]
	return g, ok
}

// Backends lists the registered backend ids in sorted order (stable output).
func (r *Registry) Backends() []string {
	out := make([]string, 0, len(r.gens))
	for b := range r.gens {
		out = append(out, b)
	}
	sort.Strings(out)
	return out
}

// --- shared helpers used by every generator ---

// effectiveLimit returns the limit to apply: the AST's explicit value, else the
// config default (0 means "no limit"), never above maxLimit.
//
// The ceiling is applied here, to the number about to be emitted, and not only
// in the validator, which sees just a limit the query states: a query that omits
// the limit, or asks for 0 ("no limit"), must not be the way past it (BUG-13).
func effectiveLimit(q *ast.Query, c *config.Config) int {
	lim := c.Defaults.Limit
	if q.Limit != nil {
		lim = *q.Limit
	}
	if max := c.Defaults.MaxLimit; max > 0 && (lim <= 0 || lim > max) {
		return max
	}
	return lim
}

// effectiveOffset returns the offset to apply (0 when unset).
func effectiveOffset(q *ast.Query) int {
	if q.Offset != nil {
		return *q.Offset
	}
	return 0
}

// projectionFields returns the logical field names to return: the explicit
// select list, or every returnable field when select is empty.
//
// It is always a list, never "everything". SELECT * (or an unprojected Mongo
// find) returns every physical column, including ones the config marks hidden
// and ones it never declared at all: a password_hash added to the table next
// year would be returned by a config that has never heard of it (BUG-20).
//
// Two fields can share one physical column; in the default projection it is
// listed once. An explicit select keeps exactly the columns it asked for.
func projectionFields(q *ast.Query, c *config.Config, physical func(field string) string) []string {
	if len(q.Select) > 0 {
		return q.Select // explicit projection (validated against returnable)
	}
	out := make([]string, 0, len(c.Fields))
	seen := make(map[string]bool, len(c.Fields))
	for _, f := range c.Fields { // declaration order, so the emitted list is stable
		if !f.EffectiveReturnable() || seen[physical(f.Name)] {
			continue
		}
		seen[physical(f.Name)] = true
		out = append(out, f.Name)
	}
	return out
}

// orderedChildren returns a copy of a logical node's children reordered so that
// predicates on indexed fields come first, then higher-priority fields. AND/OR
// are commutative, so this is semantics-preserving; the sort is stable, so
// equal-ranked predicates keep their original order (deterministic output).
func orderedChildren(c *config.Config, children []*ast.Condition) []*ast.Condition {
	out := make([]*ast.Condition, len(children))
	copy(out, children)
	sort.SliceStable(out, func(i, j int) bool {
		iRank, iPrio := condSortKey(c, out[i])
		jRank, jPrio := condSortKey(c, out[j])
		if iRank != jRank {
			return iRank < jRank // indexed (rank 0) sorts before non-indexed (rank 1)
		}
		return iPrio > jPrio // within the same index class, higher priority first
	})
	return out
}

// condSortKey derives the ordering key for a condition: whether its field is
// indexed (0/1) and its priority. Logical nodes get the neutral (1, 0) key.
func condSortKey(c *config.Config, cond *ast.Condition) (indexedRank int, priority int) {
	// Caller-supplied scope predicates sort ahead of everything. They are the
	// most selective filter in the query (one subscription out of all of them)
	// and sit on tenant-style columns that are essentially always indexed, even
	// though the config need not declare them. Putting them first also makes the
	// emitted query read the way it behaves: the scope, then the question.
	if cond.Scoped {
		return -1, 0
	}
	if cond.Type == ast.CondComparison {
		if f, ok := c.FieldByName(cond.Field); ok {
			if f.Indexed {
				return 0, f.Priority
			}
			return 1, f.Priority
		}
	}
	return 1, 0
}

// collectIndexWarnings walks the filter tree and flags each predicate on a
// non-indexed field. These are hints (the requirement's "soft warning"), never
// hard failures.
func collectIndexWarnings(q *ast.Query, c *config.Config) []string {
	var warnings []string
	seen := make(map[string]bool) // de-duplicate per field
	var walk func(cond *ast.Condition)
	walk = func(cond *ast.Condition) {
		if cond == nil {
			return
		}
		if cond.Type == ast.CondComparison {
			if f, ok := c.FieldByName(cond.Field); ok && !f.Indexed && !seen[cond.Field] {
				seen[cond.Field] = true
				warnings = append(warnings, fmt.Sprintf("filtering on non-indexed field %q may be slow", cond.Field))
			}
			return
		}
		for _, ch := range cond.Children {
			walk(ch)
		}
	}
	walk(q.Filter)
	return warnings
}

// ResolvePeriod resolves a period value into the half-open instant range
// [start, end) it covers, cut on calendar lines in the config's timezone
// (datetime.PeriodBounds has the semantics).
//
// It re-checks what the validator checks — unit, magnitude, from <= to —
// because every generator is also reachable through the exported Generator
// with an AST that never saw Validate, and a generator that cannot resolve a
// value must not invent one (see ResolveRelative).
func ResolvePeriod(now time.Time, c *config.Config, v *ast.Value) (start, end time.Time, err error) {
	if !datetime.IsRelativeUnit(v.Unit) {
		return time.Time{}, time.Time{}, fmt.Errorf("period has unknown unit %q (expected one of: %s)",
			v.Unit, strings.Join(datetime.RelativeUnits, ", "))
	}
	for _, n := range []int{v.From, v.To} {
		if n > datetime.MaxRelativeAmount || n < -datetime.MaxRelativeAmount {
			return time.Time{}, time.Time{}, fmt.Errorf("period offset %d is out of range (max magnitude %d)",
				n, datetime.MaxRelativeAmount)
		}
	}
	if v.From > v.To {
		return time.Time{}, time.Time{}, fmt.Errorf("period from (%d) is after to (%d)", v.From, v.To)
	}
	start, end = datetime.PeriodBounds(now, config.LocationFor(c), v.Unit, v.From, v.To)
	return start, end, nil
}

// ResolveRelative resolves a relative_date (unit, amount) against a reference
// time into an absolute time. A negative amount is in the past.
//
// An unknown unit is an error, not a fallback. It used to return `now`, on the
// strength of a comment claiming the validator restricted units upstream — which
// nothing did. A model writing the plural "days" (an ordinary deviation; the
// prompt lists the singular) therefore compiled "orders in the last 30 days"
// into "created at or after this instant", returning zero rows with no error and
// no warning. A generator that cannot resolve a value must not invent one.
func ResolveRelative(now time.Time, unit string, amount int) (time.Time, error) {
	if !datetime.IsRelativeUnit(unit) {
		return time.Time{}, fmt.Errorf("relative date has unknown unit %q (expected one of: %s)",
			unit, strings.Join(datetime.RelativeUnits, ", "))
	}
	if amount > datetime.MaxRelativeAmount || amount < -datetime.MaxRelativeAmount {
		return time.Time{}, fmt.Errorf("relative date amount %d is out of range (max magnitude %d)",
			amount, datetime.MaxRelativeAmount)
	}
	switch unit {
	case "minute":
		return now.Add(time.Duration(amount) * time.Minute), nil
	case "hour":
		return now.Add(time.Duration(amount) * time.Hour), nil
	case "day":
		return now.AddDate(0, 0, amount), nil
	case "week":
		return now.AddDate(0, 0, amount*7), nil
	case "month":
		return addMonths(now, amount), nil
	default: // year — IsRelativeUnit has already excluded everything else
		return addMonths(now, amount*12), nil
	}
}

// addMonths moves t by n calendar months, landing on the target month's last day
// when it has no such day. time.AddDate normalizes the overflow instead, so one
// month before 31 March came out as 3 March (BUG-29).
func addMonths(t time.Time, n int) time.Time {
	y, m, d := t.Date()
	first := time.Date(y, m+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
	if last := first.AddDate(0, 1, -1).Day(); d > last {
		d = last
	}
	return first.AddDate(0, 0, d-1)
}
