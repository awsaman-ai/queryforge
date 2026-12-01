package gen

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/identifier"
	"github.com/awsaman-ai/queryforge/internal/valuetype"
)

// sqlDialect is everything that differs between two SQL backends. Factoring it
// out is what lets one compiler serve Postgres and MySQL: the AST walk, the
// value binding, the projection and paging rules are identical, and only the
// four things below are not.
//
// Adding a third dialect means adding a value of this type and registering a
// generator around it — no second copy of the walk to keep in step.
type sqlDialect struct {
	backend     string                 // registry id, e.g. "sql", "mysql"
	quoter      identifier.IdentQuoter // identifier delimiters
	placeholder func(n int) string
	regexOp     string // infix regex-match operator

	// arrayOverlap and arrayContains render the two array predicates against a
	// list of already-bound placeholders. Postgres has native array operators;
	// MySQL has JSON functions with the arguments the other way round, so this
	// has to be a function rather than an operator token. itemType is the field's
	// declared element type.
	arrayOverlap  func(field string, phs []string, itemType config.FieldType) string
	arrayContains func(field string, phs []string, itemType config.FieldType) string

	// bindArrayWhole is true for a dialect that binds an array predicate's
	// operand as ONE argument (a JSON document) rather than as one placeholder
	// per element. MySQL's JSON_CONTAINS/JSON_OVERLAPS take a JSON array, so the
	// elements are marshalled together.
	bindArrayWhole bool
}

// postgresDialect is the original dialect, unchanged in what it emits.
var postgresDialect = sqlDialect{
	backend:     "sql",
	quoter:      identifier.IdentQuoter{Open: `"`, Close: `"`},
	placeholder: func(n int) string { return fmt.Sprintf("$%d", n) },
	regexOp:     "~",
	arrayOverlap: func(field string, phs []string, t config.FieldType) string {
		return postgresArrayOp(field, "&&", phs, t)
	},
	arrayContains: func(field string, phs []string, t config.FieldType) string {
		return postgresArrayOp(field, "@>", phs, t)
	},
}

// postgresArrayOp renders an array predicate with operands Postgres can resolve.
//
// A bare ARRAY[$1, $2] is text[], and there is no operator between text[] and,
// say, integer[], so every array of numbers, booleans or dates failed to run
// (BUG-26). The config says "number" but not which numeric type the column is,
// and the operators need identical element types on both sides, so the column is
// cast along with the operand. That costs a GIN index on such a column; text
// arrays, the usual case for one, are left exactly as they were.
func postgresArrayOp(field, op string, phs []string, t config.FieldType) string {
	cast := ""
	switch t {
	case config.FieldNumber:
		cast = "::numeric[]"
	case config.FieldDate:
		cast = "::timestamptz[]"
	case config.FieldBoolean: // only one boolean type, so the column needs no cast
		return fmt.Sprintf("%s %s ARRAY[%s]::boolean[]", field, op, strings.Join(phs, ", "))
	}
	return fmt.Sprintf("%s%s %s ARRAY[%s]%s", field, cast, op, strings.Join(phs, ", "), cast)
}

// mysqlDialect targets MySQL 8.0+ (and MariaDB 10.5+ for everything except the
// JSON array predicates).
//
// It exists because the library shipped a single "sql" backend whose output is
// Postgres-only — `$1` placeholders, `~`, `ARRAY[…]`, `@>` — while the README
// says "SQL". A reader who connected MySQL got a parse error on their very first
// query, before any of the library's guarantees had a chance to matter.
//
// The array operators map onto MySQL's JSON functions, which is the only
// portable answer: MySQL has no array type, so a config's array field is a JSON
// column. JSON_OVERLAPS is "any of these" and JSON_CONTAINS is "all of these",
// matching Postgres's && and @> respectively.
var mysqlDialect = sqlDialect{
	backend:     "mysql",
	quoter:      identifier.IdentQuoter{Open: "`", Close: "`"},
	placeholder: func(int) string { return "?" },
	regexOp:     "REGEXP",
	arrayOverlap: func(field string, phs []string, _ config.FieldType) string {
		return fmt.Sprintf("JSON_OVERLAPS(%s, CAST(%s AS JSON))", field, phs[0])
	},
	arrayContains: func(field string, phs []string, _ config.FieldType) string {
		return fmt.Sprintf("JSON_CONTAINS(%s, CAST(%s AS JSON))", field, phs[0])
	},
	bindArrayWhole: true,
}

// SQLGenerator compiles an AST into parameterized SQL (Postgres dialect). Every
// value the user could influence is bound as a placeholder argument ($1, $2, …)
// rather than interpolated, so the generated SQL is injection-safe. Only
// physical identifiers (table/column names) are written into the statement
// directly; those are checked against the identifier rule first (identifier.go)
// and quoted when the dialect requires it. The output is always a read: a single
// SELECT, never a mutation.
type SQLGenerator struct{}

// Backend returns the registry id for this generator.
func (SQLGenerator) Backend() string { return "sql" }

// Generate builds the Postgres SELECT statement and its bound arguments.
func (SQLGenerator) Generate(q *ast.Query, c *config.Config, opts GenOptions) (*Result, error) {
	return generateSQL(postgresDialect, q, c, opts)
}

// MySQLGenerator compiles an AST into parameterized MySQL. It is the same
// compiler as SQLGenerator with the MySQL dialect: `?` placeholders, backtick
// quoting, REGEXP, and JSON_CONTAINS/JSON_OVERLAPS for array predicates.
//
// Register it explicitly (DefaultRegistry does) and ask for backend "mysql";
// "sql" remains Postgres, so no existing caller changes meaning.
type MySQLGenerator struct{}

// Backend returns the registry id for this generator.
func (MySQLGenerator) Backend() string { return "mysql" }

// Generate builds the MySQL SELECT statement and its bound arguments.
func (MySQLGenerator) Generate(q *ast.Query, c *config.Config, opts GenOptions) (*Result, error) {
	return generateSQL(mysqlDialect, q, c, opts)
}

// generateSQL is the dialect-independent compiler.
func generateSQL(d sqlDialect, q *ast.Query, c *config.Config, opts GenOptions) (*Result, error) {
	b := &sqlBuilder{dialect: d, now: opts.now()} // accumulates placeholder args in order

	var sb strings.Builder // the statement text
	sb.WriteString("SELECT ")

	// Projection: the select list, or every returnable field, as physical columns.
	fields := projectionFields(q, c, func(f string) string { return sqlPhysicalName(c, f, d.backend) })
	// An empty allow-list would render "SELECT  FROM t" — invalid SQL. It means
	// the config marks every field non-returnable, so there is no query to build;
	// say so rather than emitting a broken statement.
	if len(fields) == 0 {
		return nil, fmt.Errorf("generate %s: no returnable fields: the config marks every field returnable:false, so the projection would be empty", d.backend)
	}
	cols := make([]string, len(fields))
	for i, f := range fields {
		col, err := b.ident(sqlPhysicalName(c, f, d.backend))
		if err != nil {
			return nil, err
		}
		cols[i] = col
	}
	sb.WriteString(strings.Join(cols, ", "))

	table, err := b.ident(sqlTable(q, c, d.backend)) // physical table name
	if err != nil {
		return nil, err
	}
	sb.WriteString(" FROM ")
	sb.WriteString(table)

	// WHERE clause, if the AST carries a filter.
	if q.Filter != nil {
		where, err := b.condition(c, q.Filter)
		if err != nil {
			return nil, err
		}
		if where != "" {
			sb.WriteString(" WHERE ")
			sb.WriteString(where)
		}
	}

	// ORDER BY, mapping each logical field to its physical column.
	if len(q.Sort) > 0 {
		parts := make([]string, len(q.Sort))
		for i, s := range q.Sort {
			dir := strings.ToUpper(s.Dir) // normalize case
			if dir == "" {
				dir = "ASC" // default ordering when unspecified
			}
			col, err := b.ident(sqlPhysicalName(c, s.Field, d.backend))
			if err != nil {
				return nil, err
			}
			parts[i] = col + " " + dir
		}
		sb.WriteString(" ORDER BY ")
		sb.WriteString(strings.Join(parts, ", "))
	}

	// LIMIT / OFFSET. These are integers from the AST/config (never user
	// strings), so inlining them is safe and readable.
	//
	// MySQL cannot parse OFFSET without a preceding LIMIT, so an offset-only
	// query gets the dialect's "no ceiling" limit rather than a statement the
	// server rejects. Postgres accepts either alone.
	lim := effectiveLimit(q, c)
	off := effectiveOffset(q)
	switch {
	case lim > 0:
		fmt.Fprintf(&sb, " LIMIT %d", lim)
	case off > 0 && d.backend == mysqlDialect.backend:
		sb.WriteString(mysqlNoLimitClause)
	}
	if off > 0 {
		fmt.Fprintf(&sb, " OFFSET %d", off)
	}

	return &Result{
		Backend:  d.backend,
		SQL:      sb.String(),
		Args:     b.args,
		Warnings: collectIndexWarnings(q, c),
	}, nil
}

// mysqlNoLimitClause is what MySQL's own documentation prescribes for
// "everything from this offset on": OFFSET is not parseable without a LIMIT, so
// the row count is written as the maximum BIGINT. It is a literal string rather
// than an int because that value does not fit in a Go int.
const mysqlNoLimitClause = " LIMIT 18446744073709551615"

// sqlTable resolves the physical table name from the backend mapping, falling
// back to the entity name when no mapping is configured.
//
// A config that maps only "sql" is still the right table for "mysql" — the
// entity lives in one place whichever driver reaches it — so the Postgres
// mapping is the fallback for every other SQL dialect before the entity name is.
func sqlTable(q *ast.Query, c *config.Config, backend string) string {
	if bc, ok := c.Backends[backend]; ok && bc.Source() != "" {
		return bc.Source()
	}
	if backend != postgresDialect.backend {
		if bc, ok := c.Backends[postgresDialect.backend]; ok && bc.Source() != "" {
			return bc.Source()
		}
	}
	return q.Entity
}

// sqlPhysicalName resolves a field's physical column for a SQL dialect, with the
// same "sql" fallback sqlTable uses: a config written before the MySQL backend
// existed maps `customerName -> customer_name` under "sql", and that is the
// column name on MySQL too. An explicit "mysql" mapping still wins, for the
// config that genuinely needs two different names.
func sqlPhysicalName(c *config.Config, field, backend string) string {
	name := c.PhysicalName(field, backend)
	if name != field || backend == postgresDialect.backend {
		return name // an explicit mapping for this dialect, or nothing to fall back to
	}
	return c.PhysicalName(field, postgresDialect.backend)
}

// sqlBuilder threads the growing argument list (and reference time) through the
// recursive condition rendering.
type sqlBuilder struct {
	dialect sqlDialect // placeholder/quoting/operator spellings
	args    []any      // bound arguments, positionally matching the placeholders
	now     time.Time  // reference time for relative dates
}

// bind appends an argument and returns its placeholder token.
func (b *sqlBuilder) bind(v any) string {
	b.args = append(b.args, v)
	return b.dialect.placeholder(len(b.args))
}

// ident checks a physical name and renders it for the dialect.
//
// The check is the point: an identifier cannot be bound, so it is the one part
// of the statement built from a string rather than from an argument. Config load
// already rejects a bad SQL mapping, but a Config built in Go, a Mongo-oriented
// field name, or a scope key on an undeclared field all reach here without
// having passed that gate, and a name that is not an identifier must become an
// error rather than syntax.
func (b *sqlBuilder) ident(name string) (string, error) {
	if !identifier.ValidIdentPath(name) {
		return "", fmt.Errorf("%s: %q is not a valid identifier: a physical column or table name must be "+
			"dot-separated letters, digits and underscores, not starting with a digit", b.dialect.backend, name)
	}
	return identifier.QuoteIdentPath(name, b.dialect.quoter), nil
}

// condition dispatches on node type.
func (b *sqlBuilder) condition(c *config.Config, cond *ast.Condition) (string, error) {
	switch cond.Type {
	case ast.CondLogical:
		return b.logical(c, cond)
	case ast.CondComparison:
		return b.comparison(c, cond)
	default:
		return "", fmt.Errorf("%s: unknown condition type %q", b.dialect.backend, cond.Type)
	}
}

// logical renders AND/OR/NOT, reordering children by index/priority first.
func (b *sqlBuilder) logical(c *config.Config, cond *ast.Condition) (string, error) {
	// Arity is checked here rather than assumed. The validator does guarantee it
	// on the Engine path, but Generator is an exported interface and
	// DefaultRegistry an exported constructor, so a caller fanning out to several
	// backends straight from the registry reaches this code with whatever AST it
	// holds. "NOT with no children" was an index-out-of-range panic — a 500 and a
	// dropped connection in a service — where every other bad node here is an
	// error.
	if len(cond.Children) == 0 {
		return "", fmt.Errorf("%s: logical %q has no children", b.dialect.backend, cond.Op)
	}
	if cond.Op == ast.OpNOT && len(cond.Children) != 1 {
		return "", fmt.Errorf("%s: NOT must have exactly one child, got %d", b.dialect.backend, len(cond.Children))
	}

	children := orderedChildren(c, cond.Children) // predicate ordering
	parts := make([]string, 0, len(children))
	for _, ch := range children {
		if ch == nil {
			return "", fmt.Errorf("%s: logical %q has a nil child", b.dialect.backend, cond.Op)
		}
		s, err := b.condition(c, ch)
		if err != nil {
			return "", err
		}
		parts = append(parts, s)
	}
	switch cond.Op {
	case ast.OpAND:
		return "(" + strings.Join(parts, " AND ") + ")", nil
	case ast.OpOR:
		return "(" + strings.Join(parts, " OR ") + ")", nil
	case ast.OpNOT:
		return "NOT (" + parts[0] + ")", nil
	default:
		return "", fmt.Errorf("%s: unknown logical operator %q", b.dialect.backend, cond.Op)
	}
}

// comparison renders a single predicate. Date semantics follow the design doc:
// after/before are inclusive (>= / <=).
//
// The field's declared value-case rule is resolved once here and threaded into
// every value-rendering helper, so a single lookup covers scalars, list
// elements and LIKE patterns alike. OpRegex deliberately passes CaseAsIs: the
// value there is a pattern, and recasing it would rewrite escapes (\d means
// "digit", \D means "not a digit") into a different query.
func (b *sqlBuilder) comparison(c *config.Config, cond *ast.Condition) (string, error) {
	field, err := b.ident(sqlPhysicalName(c, cond.Field, b.dialect.backend)) // logical -> physical column
	if err != nil {
		return "", err
	}
	vc := config.ValueCaseFor(c, cond.Field) // "" unless the config asked for a case
	dt := valuetype.CondScalarType(c, cond)  // the declared type every literal is read as

	// caseInsensitive only ever means something for a plain string field — load
	// rejects it on any other type — but this path is also reachable straight
	// through the exported Generator with a hand-built AST that never saw
	// validation, so the type is re-checked here rather than trusted.
	ci := dt == config.FieldString && config.CaseInsensitiveFor(c, cond.Field)

	switch cond.Operator {
	case ast.OpIsNull:
		return field + " IS NULL", nil
	case ast.OpIsNotNull:
		return field + " IS NOT NULL", nil
	case ast.OpEquals:
		return b.scalar(field, "=", cond.Value, dt, vc, ci)
	case ast.OpNotEquals:
		return b.scalar(field, "<>", cond.Value, dt, vc, ci)
	case ast.OpGt:
		return b.scalar(field, ">", cond.Value, dt, vc, false)
	case ast.OpLt:
		return b.scalar(field, "<", cond.Value, dt, vc, false)
	case ast.OpGte:
		return b.scalar(field, ">=", cond.Value, dt, vc, false)
	case ast.OpLte:
		return b.scalar(field, "<=", cond.Value, dt, vc, false)
	case ast.OpAfter:
		return b.scalar(field, ">=", cond.Value, dt, vc, false)
	case ast.OpBefore:
		return b.scalar(field, "<=", cond.Value, dt, vc, false)
	case ast.OpRegex:
		// A pattern is text whatever the column holds, and is never recased —
		// folding it through caseInsensitive would rewrite \d into \D just as
		// surely as valueCase would.
		return b.scalar(field, b.dialect.regexOp, cond.Value, config.FieldString, config.CaseAsIs, false)
	case ast.OpBetween:
		if cond.Value != nil && cond.Value.Kind == ast.KindPeriod {
			return b.period(c, field, cond.Value)
		}
		return b.between(field, cond.Value, vc)
	case ast.OpIn:
		return b.inList(field, "IN", ast.OpIn, cond.Value, vc, ci)
	case ast.OpNotIn:
		return b.inList(field, "NOT IN", ast.OpNotIn, cond.Value, vc, ci)
	case ast.OpStartsWith:
		return b.like(field, "", "%", cond.Value, vc, ci) // value%
	case ast.OpEndsWith:
		return b.like(field, "%", "", cond.Value, vc, ci) // %value
	case ast.OpContains:
		return b.contains(c, field, cond, vc, ci)
	case ast.OpContainsAny:
		return b.arrayOp(field, ast.OpContainsAny, b.dialect.arrayOverlap, cond.Value, dt, vc)
	case ast.OpContainsAll:
		return b.arrayOp(field, ast.OpContainsAll, b.dialect.arrayContains, cond.Value, dt, vc)
	default:
		return "", fmt.Errorf("%s: unsupported operator %q", b.dialect.backend, cond.Operator)
	}
}

// scalar renders "field <op> $N" for a single bound value. When ci is set,
// both sides are folded through LOWER() so the comparison is blind to case —
// the column reference in the rendered text, the bound argument at bind time.
func (b *sqlBuilder) scalar(field, sqlOp string, v *ast.Value, declared config.FieldType, vc config.ValueCase, ci bool) (string, error) {
	arg, err := b.value(v, declared, vc)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %s %s", foldColumn(field, ci), sqlOp, b.bind(foldArg(arg, ci))), nil
}

// foldColumn wraps a column reference in LOWER(...) for a case-insensitive
// comparison, so both sides of the predicate compare the same folded form.
func foldColumn(field string, ci bool) string {
	if !ci {
		return field
	}
	return "LOWER(" + field + ")"
}

// foldArg lowers a bound string argument to match a LOWER(column) comparison.
// Every caller only ever sets ci for a FieldString predicate, so v is always a
// string in practice; the type assertion is a defensive no-op otherwise,
// leaving a non-string argument untouched rather than panicking.
func foldArg(v any, ci bool) any {
	if !ci {
		return v
	}
	if s, ok := v.(string); ok {
		return strings.ToLower(s)
	}
	return v
}

// sliceValue reads an array-valued operand, requiring the arity the operator
// needs. On the Engine path the validator has already guaranteed both, but this
// is an exported code path in its own right (see logical), and reading elems[0]
// on a scalar value was a panic.
func sliceValue(backend string, op ast.Operator, v *ast.Value, want int) ([]any, error) {
	if v == nil {
		return nil, fmt.Errorf("%s: operator %q requires a value", backend, op)
	}
	elems, ok := v.AsSlice()
	if !ok {
		return nil, fmt.Errorf("%s: operator %q requires an array value", backend, op)
	}
	if want > 0 && len(elems) != want {
		return nil, fmt.Errorf("%s: operator %q requires exactly %d values, got %d", backend, op, want, len(elems))
	}
	if want == 0 && len(elems) == 0 {
		return nil, fmt.Errorf("%s: operator %q requires at least one value", backend, op)
	}
	return elems, nil
}

// between renders "field BETWEEN $a AND $b" from a 2-element array value.
func (b *sqlBuilder) between(field string, v *ast.Value, vc config.ValueCase) (string, error) {
	elems, err := sliceValue(b.dialect.backend, ast.OpBetween, v, 2)
	if err != nil {
		return "", err
	}
	elems = config.ApplyCaseElems(vc, elems)
	return fmt.Sprintf("%s BETWEEN %s AND %s", field, b.bind(elems[0]), b.bind(elems[1])), nil
}

// period renders a calendar period as a half-open range,
// "(field >= $a AND field < $b)". Not BETWEEN: BETWEEN is inclusive at both
// ends, so it would either take in the first instant of the following day or
// need an end of 23:59:59.999… that depends on the column's precision. The
// parentheses keep the pair one predicate under a NOT.
func (b *sqlBuilder) period(c *config.Config, field string, v *ast.Value) (string, error) {
	start, end, err := ResolvePeriod(b.now, c, v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", b.dialect.backend, err)
	}
	return fmt.Sprintf("(%s >= %s AND %s < %s)", field, b.bind(start), field, b.bind(end)), nil
}

// inList renders "field IN ($1, $2, …)" (or NOT IN) from an array value.
func (b *sqlBuilder) inList(field, keyword string, op ast.Operator, v *ast.Value, vc config.ValueCase, ci bool) (string, error) {
	elems, err := sliceValue(b.dialect.backend, op, v, 0)
	if err != nil {
		return "", err
	}
	elems = config.ApplyCaseElems(vc, elems)
	phs := make([]string, len(elems))
	for i, e := range elems {
		phs[i] = b.bind(foldArg(e, ci))
	}
	return fmt.Sprintf("%s %s (%s)", foldColumn(field, ci), keyword, strings.Join(phs, ", ")), nil
}

// arrayOp renders the dialect's array predicate against the bound elements —
// "tags @> ARRAY[$1, $2]" on Postgres, "JSON_CONTAINS(tags, CAST(? AS JSON))"
// on MySQL.
func (b *sqlBuilder) arrayOp(field string, op ast.Operator, render func(string, []string, config.FieldType) string, v *ast.Value, itemType config.FieldType, vc config.ValueCase) (string, error) {
	elems, err := sliceValue(b.dialect.backend, op, v, 0)
	if err != nil {
		return "", err
	}
	elems = config.ApplyCaseElems(vc, elems)

	if b.dialect.bindArrayWhole {
		// One argument, the whole list as a JSON document. Marshalling can only
		// fail on a value JSON cannot express, which the validator's element
		// typing already excludes; report it rather than binding "null".
		doc, err := json.Marshal(elems)
		if err != nil {
			return "", fmt.Errorf("%s: cannot encode array operand: %w", b.dialect.backend, err)
		}
		return render(field, []string{b.bind(string(doc))}, itemType), nil
	}

	phs := make([]string, len(elems))
	for i, e := range elems {
		phs[i] = b.bind(e)
	}
	return render(field, phs, itemType), nil
}

// like renders a LIKE predicate, wrapping the bound value with the given
// prefix/suffix wildcards. The case rule is applied to the value only: the
// wildcards are punctuation and the pattern is built after folding, so a
// prefix search still anchors where the caller meant. When ci is set the
// column is compared through LOWER() too, and the pattern is folded a second
// time (harmless on top of valueCase, which never applies together with ci).
func (b *sqlBuilder) like(field, pre, post string, v *ast.Value, vc config.ValueCase, ci bool) (string, error) {
	if v == nil {
		return "", fmt.Errorf("%s: LIKE requires a value on %s", b.dialect.backend, field)
	}
	s, ok := v.AsString()
	if !ok {
		return "", fmt.Errorf("%s: LIKE requires a string value on %s", b.dialect.backend, field)
	}
	literal, escape := escapeLike(config.ApplyCase(vc, s))
	pattern := pre + literal + post
	if ci && b.dialect.backend == postgresDialect.backend {
		// Postgres's own case-insensitive LIKE. Equivalent to folding both
		// sides through LOWER(), without needing to touch the column.
		return fmt.Sprintf("%s ILIKE %s%s", field, b.bind(pattern), escape), nil
	}
	return fmt.Sprintf("%s LIKE %s%s", foldColumn(field, ci), b.bind(foldArg(pattern, ci)), escape), nil
}

// escapeLike makes a value match itself inside a LIKE pattern, returning the
// ESCAPE clause that goes with it. Unescaped, a "%" or "_" in the user's text is
// a wildcard ("startsWith 'a_b'" also found "axb"), and a trailing backslash is
// an error on Postgres (BUG-17).
//
// The escape character is "!", stated explicitly. Backslash is the default on
// both dialects, but how to write one in a string literal depends on a MySQL
// server setting. A value with nothing to escape needs no clause and keeps the
// plain statement.
func escapeLike(s string) (literal, clause string) {
	if !strings.ContainsAny(s, `%_\`) {
		return s, ""
	}
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s), " ESCAPE '!'"
}

// contains behaves differently by field type: array membership uses the
// dialect's array-contains form; a string "contains" is a %substring% LIKE.
func (b *sqlBuilder) contains(c *config.Config, field string, cond *ast.Condition, vc config.ValueCase, ci bool) (string, error) {
	if f, ok := c.FieldByName(cond.Field); ok && f.Type == config.FieldArray {
		// The bound literal is one element, so it is read as the item type.
		itemType := valuetype.ScalarTypeOf(f)
		arg, err := b.value(cond.Value, itemType, vc)
		if err != nil {
			return "", err
		}
		if b.dialect.bindArrayWhole {
			doc, err := json.Marshal([]any{arg})
			if err != nil {
				return "", fmt.Errorf("%s: cannot encode array operand: %w", b.dialect.backend, err)
			}
			return b.dialect.arrayContains(field, []string{b.bind(string(doc))}, itemType), nil
		}
		return b.dialect.arrayContains(field, []string{b.bind(arg)}, itemType), nil
	}
	return b.like(field, "%", "%", cond.Value, vc, ci) // %value% substring match
}

// value converts a scalar AST Value into the Go argument bound to a
// placeholder, applying the field's case rule to the types that carry letters.
// A date string keeps its own spelling — it is a timestamp, not a word.
//
// The conversion follows the type the config declares, not the value's kind
// tag; the tag is the model's guess and may disagree (valuetype.go). Every
// payload read here was type-checked by the validator, so a failed assertion
// means the two stages disagree about the config — worth an error, not a
// silently bound zero value.
func (b *sqlBuilder) value(v *ast.Value, declared config.FieldType, vc config.ValueCase) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("%s: operator requires a value", b.dialect.backend)
	}
	if v.Kind == ast.KindRelativeDate { // no payload to read: unit/amount resolve against the clock
		t, err := ResolveRelative(b.now, v.Unit, v.Amount)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", b.dialect.backend, err)
		}
		return t, nil
	}
	switch declared {
	case config.FieldString, config.FieldEnum:
		s, ok := v.AsString()
		if !ok {
			return nil, fmt.Errorf("%s: %s value is not text", b.dialect.backend, declared)
		}
		return config.ApplyCase(vc, s), nil
	case config.FieldDate:
		s, ok := v.AsString()
		if !ok {
			return nil, fmt.Errorf("%s: date value is not text", b.dialect.backend)
		}
		return s, nil
	case config.FieldNumber:
		if !ast.IsNumber(v.V) {
			return nil, fmt.Errorf("%s: number value is not numeric", b.dialect.backend)
		}
		return v.V, nil // the payload itself: a large integer must not pass through float64
	case config.FieldBoolean:
		bb, ok := v.AsBool()
		if !ok {
			return nil, fmt.Errorf("%s: boolean value is not a boolean", b.dialect.backend)
		}
		return bb, nil
	default:
		return nil, fmt.Errorf("%s: cannot bind a value for field type %q", b.dialect.backend, declared)
	}
}
