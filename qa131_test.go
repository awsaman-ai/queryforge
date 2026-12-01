package queryforge

// Regression tests for the v1.3.1 deep QA report (BUG-09 to BUG-36). One test
// per finding; each states the behaviour the report found broken.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/validate"
)

func qaEngine(t *testing.T, cfg string) *Engine {
	t.Helper()
	c, err := ParseConfig([]byte(cfg))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	e := NewWithProvider(c, &StubProvider{})
	e.Now = func() time.Time { return time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC) }
	return e
}

func qaQuery(t *testing.T, s string) *Query {
	t.Helper()
	var q Query
	if err := json.Unmarshal([]byte(s), &q); err != nil {
		t.Fatalf("query: %v", err)
	}
	return &q
}

func qaCmp(field, op, kind, v string) string {
	return fmt.Sprintf(`{"type":"comparison","field":%q,"operator":%q,"value":{"kind":%q,"v":%s}}`, field, op, kind, v)
}

func qaLogic(op string, children ...string) string {
	return fmt.Sprintf(`{"type":"logical","op":%q,"children":[%s]}`, op, strings.Join(children, ","))
}

// qaGen compiles a filter and fails the test on error.
func qaGen(t *testing.T, e *Engine, backend, filter string) *Result {
	t.Helper()
	r, err := e.GenerateFrom(qaQuery(t, fmt.Sprintf(`{"entity":%q,"filter":%s}`, e.Config().Entity, filter)), backend, nil)
	if err != nil {
		t.Fatalf("%s: %v", backend, err)
	}
	return r
}

// qaDoc renders a document backend's filter.
func qaDoc(t *testing.T, r *Result) string {
	t.Helper()
	var v any
	switch d := r.Doc.(type) {
	case *MongoQuery:
		v = d.Filter
	case *ESQuery:
		v = d.Query
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// qaAsk translates with a stub that answers ast, returning the warnings joined.
func qaAsk(t *testing.T, cfg, question, ast string) string {
	t.Helper()
	c, err := ParseConfig([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	e := NewWithProvider(c, &StubProvider{Response: ast})
	e.Now = func() time.Time { return time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC) }
	r, err := e.Translate(context.Background(), question, "sql", nil)
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	return strings.Join(r.Warnings, "\n")
}

const qaOpen = `{"entity":"E","fields":[{"name":"a","type":"string"},{"name":"n","type":"number"},{"name":"d","type":"date"}]}`

// --- BUG-12 ----------------------------------------------------------------

func TestBug12ScopeIntegersAreExact(t *testing.T) {
	e := qaEngine(t, qaOpen)
	const big = int64(9007199254740993) // 2^53+1: a float64 rounds it to ...992
	ptr := big
	for name, tc := range map[string]struct {
		in   any
		want any
	}{
		"int64":         {big, big},
		"int":           {int(big), big},
		"negative":      {-big, -big},
		"uint":          {uint(big), big},
		"uint64":        {uint64(math.MaxUint64), uint64(math.MaxUint64)},
		"pointer":       {&ptr, big},
		"json.Number":   {json.Number("9007199254740993"), big},
		"exactly 2^53":  {int64(1) << 53, int64(1) << 53}, // a double compare would still round the column
		"below 2^53":    {int64(1)<<53 - 1, float64(1<<53 - 1)},
		"small integer": {7, float64(7)},
	} {
		for _, backend := range []string{"sql", "mysql"} {
			r, err := e.GenerateFrom(&Query{Entity: "E"}, backend, Scope{"tenant_id": tc.in})
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if !reflect.DeepEqual(r.Args, []any{tc.want}) {
				t.Errorf("%s/%s: args = %#v, want %#v", name, backend, r.Args, tc.want)
			}
		}
	}
	list, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", Scope{"tenant_id": []int64{big, 1}})
	if err != nil || !reflect.DeepEqual(list.Args, []any{big, float64(1)}) {
		t.Errorf("list: %v, %v", list, err)
	}
	for _, backend := range []string{"mongo", "elasticsearch"} {
		lower := qaEngine(t, strings.Replace(qaOpen, `"E"`, `"e"`, 1))
		r, err := lower.GenerateFrom(&Query{Entity: "e"}, backend, Scope{"tenant_id": big})
		if err != nil || !strings.Contains(qaDoc(t, r), "9007199254740993") {
			t.Errorf("%s: %v %v", backend, r, err)
		}
	}
	// The audit line must name the id that was used.
	_, filters, _ := e.ApplyScope(&Query{Entity: "E"}, Scope{"tenant_id": big})
	if s := filters[0].String(); !strings.Contains(s, "9007199254740993") {
		t.Errorf("scope log line rounds the id: %s", s)
	}
}

// A value whose digits were already lost cannot be repaired, only refused.
func TestBug12LossyScopeNumbersAreRejected(t *testing.T) {
	e := qaEngine(t, qaOpen)
	for name, v := range map[string]any{
		"float64 2^53":       float64(1 << 53),
		"negative float":     -float64(1 << 60),
		"NaN":                math.NaN(),
		"Inf":                math.Inf(1),
		"above uint64":       json.Number("99999999999999999999999"),
		"exponent":           json.Number("9.007199254740993e15"),
		"fraction form":      json.Number("9007199254740993.0"),
		"overflowing number": json.Number("1e999"),
		"list element":       []any{1, float64(1 << 60)},
	} {
		if _, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", Scope{"tenant_id": v}); Classify(err) != FailureInvalidScope {
			t.Errorf("%s: err = %v, want an invalid scope", name, err)
		}
	}
}

func TestBug12ASTIntegersAreExact(t *testing.T) {
	e := qaEngine(t, qaOpen)
	for _, backend := range []string{"sql", "mysql"} {
		r := qaGen(t, e, backend, qaLogic("OR", qaCmp("n", "equals", "number", "9007199254740993"), qaCmp("n", "in", "array", "[9007199254740993,5]")))
		if want := []any{int64(9007199254740993), int64(9007199254740993), float64(5)}; !reflect.DeepEqual(r.Args, want) {
			t.Errorf("%s: args = %#v", backend, r.Args)
		}
	}
	// Survives the round trip a stored AST makes.
	q := qaQuery(t, `{"entity":"E","filter":`+qaCmp("n", "equals", "number", "9007199254740993")+`}`)
	b, _ := json.Marshal(q)
	if !strings.Contains(string(b), "9007199254740993") {
		t.Errorf("AST re-marshalled as %s", b)
	}
	err := e.Validate(qaQuery(t, `{"entity":"E","filter":`+qaCmp("n", "equals", "number", "99999999999999999999999")+`}`))
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("unrepresentable literal: %v", err)
	}
}

// A routing decision must not round either: the neighbouring id is another
// tenant's index.
func TestBug12RoutingIsExact(t *testing.T) {
	e := qaEngine(t, `{"entity":"o","fields":[{"name":"n","type":"number","routingField":true}],"backends":{"elasticsearch":{"routing":{
	  "strategy":"pattern","field":"n","indexPattern":"t-{n}","default":["d"]}}}}`)
	r := qaGen(t, e, "elasticsearch", qaCmp("n", "equals", "number", "9007199254740993"))
	if got := r.Doc.(*ESQuery).Index[0]; got != "t-9007199254740993" {
		t.Errorf("index = %s", got)
	}
	e = qaEngine(t, `{"entity":"o","fields":[{"name":"n","type":"number","routingField":true}],"backends":{"elasticsearch":{"routing":{
	  "strategy":"rules","rules":[{"when":{"field":"n","operator":"equals","value":"9007199254740993"},"indexes":["caller"]}],"default":["d"]}}}}`)
	if got := qaGen(t, e, "elasticsearch", qaCmp("n", "equals", "number", "9007199254740992")).Doc.(*ESQuery).Index[0]; got != "d" {
		t.Errorf("neighbouring id routed to %s", got)
	}
}

// --- BUG-13 ----------------------------------------------------------------

func TestBug13MaxLimitAlwaysHolds(t *testing.T) {
	e := qaEngine(t, strings.Replace(qaOpen, `"fields"`, `"defaults":{"maxLimit":100},"fields"`, 1))
	r, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", nil)
	if err != nil || !strings.HasSuffix(r.SQL, " LIMIT 100") {
		t.Errorf("omitted limit: %v %v", r, err)
	}
	zero := 0
	if err := e.Validate(&Query{Entity: "E", Limit: &zero}); err == nil {
		t.Error("limit 0 validated")
	}
	// Straight through the registry, which never saw the validator.
	g, _ := DefaultRegistry().Get("mongo")
	for _, lim := range []int{0, -5, 5000} {
		r, err := g.Generate(&Query{Entity: "E", Limit: &lim}, e.Config(), GenOptions{})
		if err != nil || r.Doc.(*MongoQuery).Limit != 100 {
			t.Errorf("limit %d: %v %v", lim, r, err)
		}
	}
}

// --- BUG-14, 15, 20 --------------------------------------------------------

func TestBug14HiddenFromQuestionsIsHiddenFromResults(t *testing.T) {
	const cfg = `{"entity":"u","fields":[{"name":"name","type":"string"},{"name":"password_hash","type":"string","queryable":false%s}]}`
	e := qaEngine(t, fmt.Sprintf(cfg, ""))
	for _, backend := range e.Backends() {
		r, err := e.GenerateFrom(&Query{Entity: "u"}, backend, nil)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(r); strings.Contains(string(b), "password_hash") || strings.Contains(r.SQL, "*") {
			t.Errorf("%s returns the hidden field: %s", backend, b)
		}
	}
	e = qaEngine(t, fmt.Sprintf(cfg, `,"returnable":true`)) // still possible, when said outright
	if r, _ := e.GenerateFrom(&Query{Entity: "u"}, "sql", nil); !strings.Contains(r.SQL, "password_hash") {
		t.Errorf("explicit returnable:true ignored: %s", r.SQL)
	}
}

func TestBug15ReturnableParentOfHiddenFieldIsRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg string
		ok  bool
	}{
		"mongo parent":       {`"backends":{"mongo":{"collection":"u"}},"fields":[{"name":"address","type":"string"},{"name":"ssn","type":"string","returnable":false,"mapping":{"mongo":"address.ssn"}}]`, false},
		"no backends":        {`"fields":[{"name":"address","type":"string"},{"name":"address.ssn","type":"string","queryable":false}]`, false},
		"es parent":          {`"backends":{"elasticsearch":{"index":"u"}},"fields":[{"name":"address","type":"string"},{"name":"ssn","type":"string","queryable":false,"mapping":{"elasticsearch":"address.ssn"}}]`, false},
		"same sql column":    {`"backends":{"sql":{"table":"u"}},"fields":[{"name":"a","type":"string","mapping":{"sql":"pay"}},{"name":"b","type":"string","returnable":false,"mapping":{"sql":"pay"}}]`, false},
		"same mysql column":  {`"backends":{"mysql":{"table":"u"}},"fields":[{"name":"a","type":"string","mapping":{"sql":"pay"}},{"name":"b","type":"string","returnable":false,"mapping":{"mysql":"pay"}}]`, false},
		"sibling":            {`"backends":{"mongo":{"collection":"u"}},"fields":[{"name":"city","type":"string","mapping":{"mongo":"address.city"}},{"name":"ssn","type":"string","returnable":false,"mapping":{"mongo":"address.ssn"}}]`, true},
		"prefix of the name": {`"backends":{"mongo":{"collection":"u"}},"fields":[{"name":"addr","type":"string"},{"name":"address","type":"string","returnable":false}]`, true},
		"hidden parent":      {`"backends":{"mongo":{"collection":"u"}},"fields":[{"name":"address","type":"string","returnable":false},{"name":"city","type":"string","mapping":{"mongo":"address.city"}}]`, true},
	} {
		if _, err := ParseConfig([]byte(`{"entity":"u",` + tc.cfg + `}`)); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestBug20OnlyDeclaredColumnsAreReturned(t *testing.T) {
	e := qaEngine(t, `{"entity":"u","fields":[{"name":"name","type":"string"},{"name":"mail","type":"string","mapping":{"sql":"email","mongo":"email","elasticsearch":"email"}},{"name":"alias","type":"string","mapping":{"sql":"email"}}]}`)
	r, _ := e.GenerateFrom(&Query{Entity: "u"}, "sql", nil)
	if r.SQL != "SELECT name, email FROM u" { // the shared column once
		t.Errorf("sql = %s", r.SQL)
	}
	r, _ = e.GenerateFrom(&Query{Entity: "u"}, "elasticsearch", nil)
	if got := fmt.Sprint(r.Doc.(*ESQuery).Source); got != "[name email alias]" {
		t.Errorf("_source = %v", got)
	}
}

// Mongo refuses a projection naming both a path and its parent, and returns _id
// unless told not to.
func TestBug20MongoProjectionIsValid(t *testing.T) {
	e := qaEngine(t, `{"entity":"u","fields":[{"name":"address","type":"string"},{"name":"city","type":"string","mapping":{"mongo":"address.city"}},{"name":"addressee","type":"string"},{"name":"key","type":"string","returnable":false,"mapping":{"mongo":"_id"}}]}`)
	r, err := e.GenerateFrom(&Query{Entity: "u"}, "mongo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"address": 1, "addressee": 1, "_id": 0}; !reflect.DeepEqual(r.Doc.(*MongoQuery).Projection, want) {
		t.Errorf("projection = %v", r.Doc.(*MongoQuery).Projection)
	}
}

// --- BUG-16 ----------------------------------------------------------------

func TestBug16ElemMatchKeepsEveryPredicate(t *testing.T) {
	e := qaEngine(t, `{"entity":"o","fields":[{"name":"iname","type":"string","caseInsensitive":true,"elemMatch":"items","mapping":{"mongo":"items.name"}},{"name":"sku","type":"string","elemMatch":"items","mapping":{"mongo":"items.sku"}}]}`)
	got := qaDoc(t, qaGen(t, e, "mongo", qaLogic("AND", qaCmp("iname", "notIn", "array", `["Recalled"]`),
		qaCmp("sku", "contains", "string", `"AB"`), qaCmp("sku", "contains", "string", `"99"`))))
	for _, want := range []string{"Recalled", `"AB"`, `"99"`} {
		if !strings.Contains(got, want) {
			t.Errorf("predicate %s dropped: %s", want, got)
		}
	}
}

// --- BUG-17 ----------------------------------------------------------------

func TestBug17LikeMatchesLiterally(t *testing.T) {
	e := qaEngine(t, qaOpen)
	for _, tc := range []struct{ op, v, arg, sql string }{
		{"startsWith", `"a_b"`, "a!_b%", "a LIKE $1 ESCAPE '!'"},
		{"contains", `"100%!"`, "%100!%!!%", "a LIKE $1 ESCAPE '!'"},
		{"endsWith", `"\\"`, `%\`, "a LIKE $1 ESCAPE '!'"},
		{"contains", `"plain!"`, "%plain!%", "a LIKE $1"},
	} {
		r := qaGen(t, e, "sql", qaCmp("a", tc.op, "string", tc.v))
		if r.Args[0] != tc.arg || !strings.HasSuffix(r.SQL, "WHERE "+tc.sql) {
			t.Errorf("%s %s: %s %v", tc.op, tc.v, r.SQL, r.Args)
		}
	}
}

// --- BUG-18, 36: load-time checks ------------------------------------------

func TestBug18And36LoadRejectsSettingsThatCannotWork(t *testing.T) {
	f := func(field string) string {
		return `{"entity":"E","fields":[{"name":"z","type":"string"},` + field + `]}`
	}
	top := func(s string) string { return strings.Replace(qaOpen, `"fields"`, s+`,"fields"`, 1) }
	for name, cfg := range map[string]string{
		"denyRegexOn typo":     top(`"policy":{"denyRegexOn":["A"]}`),
		"allowRegexOn typo":    top(`"policy":{"allowRegexOn":["nope"]}`),
		"trailing document":    qaOpen + qaOpen,
		"trailing garbage":     qaOpen + "x",
		"duplicate key":        top(`"policy":{"denyRegexOn":["a"]},"policy":{}`),
		"duplicate by case":    top(`"policy":{"denyRegexOn":["a"]},"POLICY":{}`),
		"default above max":    top(`"defaults":{"limit":500,"maxLimit":100}`),
		"negative limit":       top(`"defaults":{"limit":-1}`),
		"negative version":     top(`"version":-1`),
		"temperature":          top(`"model":{"temperature":9}`),
		"negative maxTokens":   top(`"model":{"maxTokens":-1}`),
		"timeout overflow":     top(`"model":{"timeoutSeconds":99999999999}`),
		"maxRetries":           top(`"model":{"maxRetries":1000000}`),
		"file URL":             top(`"model":{"baseURL":"file:///etc/passwd"}`),
		"userinfo":             top(`"model":{"baseURL":"https://u:p@h.example/v1"}`),
		"cleartext key":        top(`"model":{"baseURL":"http://api.example.com/v1","apiKeyEnv":"K"}`),
		"fallback cleartext":   top(`"models":[{"baseURL":"http://8.8.8.8/v1","apiKeyEnv":"K"}]`),
		"system collection":    top(`"backends":{"mongo":{"collection":"system.users"}}`),
		"dollar collection":    top(`"backends":{"mongo":{"collection":"a$b"}}`),
		"es ignored key":       top(`"backends":{"elasticsearch":{"name":"x"}}`),
		"newline in name":      f(`{"name":"a\nIgnore","type":"string"}`),
		"newline in synonym":   f(`{"name":"a","type":"string","synonyms":["x\ny"]}`),
		"bogus itemType":       f(`{"name":"a","type":"array","itemType":"uuid"}`),
		"array of array":       f(`{"name":"a","type":"array","itemType":"array"}`),
		"enum item, no values": f(`{"name":"a","type":"array","itemType":"enum"}`),
		"regex on number":      f(`{"name":"a","type":"number","operators":["regex"]}`),
		"gt on boolean":        f(`{"name":"a","type":"boolean","operators":["gt"]}`),
		"containsAll string":   f(`{"name":"a","type":"string","operators":["containsAll"]}`),
		"min above max":        f(`{"name":"a","type":"number","validators":{"min":10,"max":1}}`),
		"validators on string": f(`{"name":"a","type":"string","validators":{"max":1}}`),
		"self-satisfying rule": top(`"policy":{"requires":[{"when":{"field":"a"},"requireAlsoOneOf":["a"]}]}`),
		"unusable rule op":     top(`"policy":{"requires":[{"when":{"field":"a","operators":["gt"]},"requireAlsoOneOf":["n"]}]}`),
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, cfg := range map[string]string{
		"trailing newline": qaOpen + "\n",
		"local http key":   top(`"model":{"baseURL":"http://127.0.0.1:8080/v1","apiKeyEnv":"K"}`),
		"docker http key":  top(`"model":{"baseURL":"http://ollama:11434/v1","apiKeyEnv":"K"}`),
		"private http key": top(`"model":{"baseURL":"http://10.0.0.5/v1","apiKeyEnv":"K"}`),
		"http without key": top(`"model":{"baseURL":"http://api.example.com/v1"}`),
		"negative timeout": top(`"model":{"timeoutSeconds":-5}`), // documented: means the default
	} {
		if _, err := ParseConfig([]byte(cfg)); err != nil {
			t.Errorf("%s: rejected: %v", name, err)
		}
	}
	// Nesting deep enough to overflow a recursive scan must be an error, not a crash.
	if _, err := ParseConfig([]byte(strings.Repeat("[", 5_000_000))); err == nil {
		t.Error("deep nesting accepted")
	}
}

func TestBug36SynonymNeverTakesAFieldName(t *testing.T) {
	c, err := ParseConfig([]byte(`{"entity":"E","fields":[{"name":"salary","type":"number"},{"name":"b","type":"string","synonyms":["salary","x"]},{"name":"c","type":"string","synonyms":["x"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for term, want := range map[string]string{"salary": "salary", "x": "b"} {
		if f, ok := c.ResolveSynonym(term); !ok || f.Name != want {
			t.Errorf("%q resolves to %v", term, f)
		}
	}
}

func TestBug36UnknownBackendIsReported(t *testing.T) {
	e := qaEngine(t, `{"entity":"E","backends":{"sql":{"table":"e"},"postgress":{"table":"x"}},"fields":[{"name":"a","type":"string","mapping":{"sql":"a","sqll":"b"}}]}`)
	r, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(r.Warnings, "\n"); !strings.Contains(w, "postgress, sqll") {
		t.Errorf("warnings = %q", w)
	}
	e = qaEngine(t, `{"entity":"E","backends":{"duck":{"table":"e"}},"fields":[{"name":"a","type":"string"}]}`)
	e.Register(namedGen{"duck"})
	if r, _ := e.GenerateFrom(&Query{Entity: "E"}, "duck", nil); len(r.Warnings) != 0 {
		t.Errorf("a registered backend drew %q", r.Warnings)
	}
}

type namedGen struct{ id string }

func (g namedGen) Backend() string { return g.id }
func (g namedGen) Generate(*Query, *Config, GenOptions) (*Result, error) {
	return &Result{Backend: g.id}, nil
}

// --- BUG-19 ----------------------------------------------------------------

func TestBug19CompanionMustConstrainTheSameRows(t *testing.T) {
	e := qaEngine(t, strings.Replace(qaOpen, `"fields"`, `"policy":{"requires":[{"when":{"field":"a"},"requireAlsoOneOf":["d","n"]}]},"fields"`, 1))
	a, d, n := qaCmp("a", "contains", "string", `"x"`), qaCmp("d", "after", "date", `"2026-01-01"`), qaCmp("n", "gt", "number", "1")
	notNull := `{"type":"comparison","field":"d","operator":"isNotNull"}`
	for _, tc := range []struct {
		filter string
		ok     bool
	}{
		{qaLogic("AND", a, d), true},
		{qaLogic("AND", qaLogic("AND", a), d), true},
		{qaLogic("AND", a, qaLogic("OR", d, n)), true}, // every branch has one
		{qaLogic("OR", qaLogic("AND", a, d), n), true}, // covered inside its own branch
		{qaLogic("NOT", qaLogic("OR", a, d)), true},    // De Morgan: an AND
		{qaLogic("AND", a, qaLogic("NOT", d)), true},   // a negated bound still bounds
		{n, true}, // rule not triggered
		{a, false},
		{qaLogic("OR", a, d), false},
		{qaLogic("AND", a, notNull), false},
		{qaLogic("AND", a, qaLogic("OR", d, notNull)), false},
		{qaLogic("NOT", qaLogic("AND", a, d)), false},   // De Morgan: an OR
		{qaLogic("AND", qaLogic("OR", a, d), a), false}, // the second a is uncovered
		{qaLogic("OR", qaLogic("AND", a, d), a), false}, // likewise
	} {
		err := e.Validate(qaQuery(t, `{"entity":"E","filter":`+tc.filter+`}`))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.filter, err)
		}
	}
}

// --- BUG-21, 22, 34 --------------------------------------------------------

func TestBug21DateRoutingIsBounded(t *testing.T) {
	e := qaEngine(t, `{"entity":"log","backends":{"elasticsearch":{"routing":{"strategy":"date","field":"d","granularity":"DAY","indexPattern":"log-{yyyy-MM-dd}","default":["log-all"]}}},"fields":[{"name":"d","type":"date","routingField":true}]}`)
	for rng, want := range map[string]int{`["0001-01-01","9999-12-31"]`: 1, `["2026-01-01","2026-12-31"]`: 365} {
		idx := qaGen(t, e, "elasticsearch", qaCmp("d", "between", "array", rng)).Doc.(*ESQuery).Index
		if len(idx) != want || (want == 1 && idx[0] != "log-all") {
			t.Errorf("%s: %d indexes, first %s", rng, len(idx), idx[0])
		}
	}
}

func TestBug34EntityFallbackIsChecked(t *testing.T) {
	for entity, ok := range map[string]bool{"*": false, "a,b": false, "../_cluster": false, "a/b": false, "Order": true, "orders": true} {
		e := qaEngine(t, fmt.Sprintf(`{"entity":%q,"fields":[{"name":"a","type":"string"}]}`, entity))
		if _, err := e.GenerateFrom(&Query{Entity: entity}, "opensearch", nil); (err == nil) != ok {
			t.Errorf("entity %q: err = %v", entity, err)
		}
	}
}

// --- BUG-23 ----------------------------------------------------------------

func TestBug23NegationIsPushedToTheLeaves(t *testing.T) {
	e := qaEngine(t, `{"entity":"e","fields":[{"name":"a","type":"string"},{"name":"n","type":"number"},{"name":"sku","type":"string","elemMatch":"items","mapping":{"mongo":"items.sku"}},{"name":"qty","type":"number","elemMatch":"items","mapping":{"mongo":"items.qty"}}]}`)
	a, n := qaCmp("a", "equals", "string", `"x"`), qaCmp("n", "gt", "number", "5")
	sku, qty := qaCmp("sku", "equals", "string", `"A"`), qaCmp("qty", "gt", "number", "5")
	isNull := `{"type":"comparison","field":"a","operator":"isNull"}`
	notA, notN := `{"$and":[{"$nor":[{"a":"x"}]},{"a":{"$ne":null}}]}`, `{"$and":[{"$nor":[{"n":{"$gt":5}}]},{"n":{"$ne":null}}]}`
	for _, tc := range []struct{ filter, want string }{
		{qaLogic("NOT", qaLogic("NOT", n)), `{"n":{"$gt":5}}`},
		{qaLogic("NOT", qaLogic("AND", a, n)), `{"$or":[` + notA + `,` + notN + `]}`},
		{qaLogic("NOT", qaLogic("OR", a, n)), `{"$and":[` + notA + `,` + notN + `]}`},
		{qaLogic("NOT", isNull), `{"a":{"$ne":null}}`},
		{qaLogic("NOT", qaCmp("a", "notEquals", "string", `"x"`)), `{"a":"x"}`},
		// One array element that is both, negated as a whole: "no such element".
		{qaLogic("NOT", qaLogic("AND", sku, qty)), `{"$nor":[{"items":{"$elemMatch":{"qty":{"$gt":5},"sku":"A"}}}]}`},
		{qaLogic("NOT", qaLogic("AND", sku, qty, a)), `{"$or":[{"$nor":[{"items":{"$elemMatch":{"qty":{"$gt":5},"sku":"A"}}}]},` + notA + `]}`},
	} {
		if got := qaDoc(t, qaGen(t, e, "mongo", tc.filter)); got != tc.want {
			t.Errorf("%s\n got %s\nwant %s", tc.filter, got, tc.want)
		}
	}
	// Elasticsearch guards each leaf the same way, and the AST is left alone.
	q := qaQuery(t, `{"entity":"e","filter":`+qaLogic("NOT", qaLogic("AND", a, n))+`}`)
	before, _ := json.Marshal(q)
	r, err := e.GenerateFrom(q, "elasticsearch", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := qaDoc(t, r); strings.Count(got, `"exists"`) != 2 || !strings.Contains(got, `"should"`) {
		t.Errorf("es = %s", got)
	}
	if after, _ := json.Marshal(q); string(after) != string(before) {
		t.Error("the caller's AST was modified")
	}
}

// The exported Generator is reachable with an AST that was never validated.
func TestBug23MalformedNegationIsAnErrorNotAPanic(t *testing.T) {
	c, _ := ParseConfig([]byte(strings.Replace(qaOpen, `"E"`, `"e"`, 1)))
	not := func(ch ...*Condition) *Condition { return &Condition{Type: CondLogical, Op: OpNOT, Children: ch} }
	for _, f := range []*Condition{
		not(), not(nil), not(nil, nil), not(not()), not(not(nil)),
		not(&Condition{Type: CondLogical, Op: OpAND, Children: []*Condition{nil}}),
		not(&Condition{Type: CondLogical, Op: OpAND}), not(&Condition{Type: CondLogical, Op: "XOR", Children: []*Condition{nil}}),
		not(&Condition{Type: "bogus"}),
	} {
		for _, backend := range []string{"mongo", "elasticsearch", "sql"} {
			g, _ := DefaultRegistry().Get(backend)
			if _, err := g.Generate(&Query{Entity: "e", Filter: f}, c, GenOptions{}); err == nil {
				b, _ := json.Marshal(f)
				t.Errorf("%s accepted %s", backend, b)
			}
		}
	}
}

// --- BUG-24, 25, 26 --------------------------------------------------------

func TestBug24ByteArraysAreNotLists(t *testing.T) {
	e := qaEngine(t, qaOpen)
	type uuid [16]byte
	for _, v := range []any{uuid{1}, &uuid{1}, []byte{1}, json.RawMessage("1")} {
		_, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", Scope{"tenant_id": v})
		if Classify(err) != FailureInvalidScope || !strings.Contains(err.Error(), "text form") {
			t.Errorf("%T: %v", v, err)
		}
	}
}

func TestBug25QuestionAndResponseAreBounded(t *testing.T) {
	stub := &StubProvider{}
	ask := func(cfg, question string) error {
		c, err := ParseConfig([]byte(cfg))
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewWithProvider(c, stub).Translate(context.Background(), question, "sql", nil)
		return err
	}
	if err := ask(qaOpen, strings.Repeat("द", config.DefaultMaxQuestionLength+1)); Classify(err) != FailureInvalidRequest || stub.Calls != 0 {
		t.Errorf("oversized question: %v after %d calls", err, stub.Calls)
	}
	if err := ask(strings.Replace(qaOpen, `"fields"`, `"policy":{"maxQuestionLength":-1},"fields"`, 1), strings.Repeat("x", 100_000)); Classify(err) == FailureInvalidRequest {
		t.Errorf("bound not disabled by a negative value: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for i := 0; i < 64; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	for proto, cred := range map[string]string{
		"openai": `"apiKey":"k"`, "anthropic": `"apiKey":"k"`, "bedrock": `"aws":{"region":"us-east-1","bearerToken":"tok"}`,
	} {
		c, err := ParseConfig([]byte(strings.Replace(qaOpen, `"fields"`, fmt.Sprintf(`"model":{"protocol":%q,"baseURL":%q,"model":"m",%s},"fields"`, proto, srv.URL, cred), 1)))
		if err != nil {
			t.Fatal(err)
		}
		_, err = New(c).Translate(context.Background(), "rows", "sql", nil)
		if err == nil || !strings.Contains(err.Error(), "response exceeded") {
			t.Errorf("%s: %v", proto, err)
		}
	}
}

func TestBug26PostgresArraysAreTyped(t *testing.T) {
	e := qaEngine(t, `{"entity":"E","fields":[{"name":"i","type":"array","itemType":"number"},{"name":"b","type":"array","itemType":"boolean"},{"name":"d","type":"array","itemType":"date"},{"name":"s","type":"array"}]}`)
	for filter, want := range map[string]string{
		qaCmp("i", "containsAny", "array", "[1,2]"):          "i::numeric[] && ARRAY[$1, $2]::numeric[]",
		qaCmp("i", "contains", "number", "1"):                "i::numeric[] @> ARRAY[$1]::numeric[]",
		qaCmp("b", "contains", "boolean", "true"):            "b @> ARRAY[$1]::boolean[]",
		qaCmp("d", "containsAll", "array", `["2026-01-01"]`): "d::timestamptz[] @> ARRAY[$1]::timestamptz[]",
		qaCmp("s", "containsAny", "array", `["x"]`):          "s && ARRAY[$1]",
	} {
		if r := qaGen(t, e, "sql", filter); !strings.HasSuffix(r.SQL, "WHERE "+want) {
			t.Errorf("sql = %s, want %s", r.SQL, want)
		}
	}
}

// --- BUG-09, 10, 28 --------------------------------------------------------

func TestBug09RegexCompiledAsTextWarns(t *testing.T) {
	ast := func(op, v string) string { return `{"entity":"E","filter":` + qaCmp("a", op, "string", v) + `}` }
	for _, tc := range []struct {
		question, ast string
		warn          bool
	}{
		{"customers matching regex ^VIP.*", ast("equals", `"^VIP.*"`), true},
		{"names like ^VIP", ast("contains", `"^VIP"`), true},
		{"codes with \\d{3}", ast("startsWith", `"\\d{3}"`), true},
		{"regular expression [AB]+", ast("contains", `"[AB]+"`), true},
		{"subjects tagged [URGENT]", ast("contains", `"[URGENT]"`), false},
		{"price in US$", ast("endsWith", `"US$"`), false},
		{"the regex team", ast("contains", `"regex team"`), false},
		{"customers named O'Brien & Sons (UK)", ast("equals", `"O'Brien & Sons (UK)"`), false},
	} {
		if got := strings.Contains(qaAsk(t, qaOpen, tc.question, tc.ast), "looks like a regular expression"); got != tc.warn {
			t.Errorf("%q: warned = %v", tc.question, got)
		}
	}
}

func TestBug10ExplainDoesNotClaimSameElementForDistinct(t *testing.T) {
	c, _ := ParseConfig([]byte(`{"entity":"o","fields":[{"name":"sku","type":"string","elemMatch":"items","mapping":{"mongo":"items.sku"}},{"name":"qty","type":"number","elemMatch":"items","mapping":{"mongo":"items.qty"}}]}`))
	sku, qty := qaCmp("sku", "equals", "string", `"A"`), qaCmp("qty", "gt", "number", "5")
	distinct := func(ch ...string) *Query {
		return qaQuery(t, `{"entity":"o","filter":`+strings.Replace(qaLogic("AND", ch...), `"op"`, `"distinct":true,"op"`, 1)+`}`)
	}
	const claim = "apply to the same array element"
	if s := Explain(distinct(sku, qty), c); strings.Contains(s, claim) {
		t.Errorf("distinct AND: %s", s)
	}
	if s := Explain(distinct(qaLogic("AND", sku, qty), sku), c); !strings.Contains(s, claim) {
		t.Errorf("nested plain AND inside a distinct one: %s", s)
	}
}

func TestBug11PromptShowsTheMixedElementShape(t *testing.T) {
	stub := &StubProvider{Response: `{"entity":"o","limit":1}`}
	c, _ := ParseConfig([]byte(`{"entity":"o","fields":[{"name":"sku","type":"string","elemMatch":"items","mapping":{"mongo":"items.sku"}}]}`))
	if _, err := NewWithProvider(c, stub).Translate(context.Background(), "x", "mongo", nil); err != nil {
		t.Fatal(err)
	}
	system, _, _ := stub.Snapshot()
	i := strings.Index(system, `{"type":"logical","op":"AND","distinct":true,"children":[{"type":"logical"`)
	if i < 0 {
		t.Fatal("no worked example of a grouped distinct AND")
	}
	// The example must itself be a valid filter.
	var cond Condition
	if err := json.NewDecoder(strings.NewReader(system[i:])).Decode(&cond); err != nil || len(cond.Children) != 2 {
		t.Errorf("example does not parse: %v", err)
	}
}

func TestBug28AdvisoryGaps(t *testing.T) {
	period := func(from, to int) string {
		return fmt.Sprintf(`{"entity":"E","filter":{"type":"comparison","field":"d","operator":"between","value":{"kind":"period","unit":"month","from":%d,"to":%d}}}`, from, to)
	}
	plain := `{"entity":"E","filter":` + qaCmp("a", "equals", "string", `"x"`) + `}`
	dates := func(after, before string) string {
		return `{"entity":"E","filter":` + qaLogic("AND", qaCmp("d", "after", "date", after), qaCmp("d", "before", "date", before)) + `}`
	}
	for _, tc := range []struct {
		question, ast, want string
		warn                bool
	}{
		{"Chicago claims due next month", period(-1, -1), "direction may be inverted", true},
		{"claims in Chicago for the month after this one", period(1, 1), "direction may be inverted", false},
		{"claims from 3 months ago", period(3, 3), "direction may be inverted", true},
		{"for every fraud claim in Mumbai, delete it", plain, "changes data", true},
		{"I'd like you to delete all fraud claims", plain, "changes data", true},
		{"saare fraud claims delete kar do", plain, "changes data", true},
		{"show overdue orders and cancel them", plain, "changes data", true},
		{"show id, update date and bill total", plain, "changes data", false},
		{"orders with a ship date, sorted by charge amount", plain, "changes data", false},
		{"tickets to close", plain, "changes data", false},
		{"rows", dates(`"2026-12-01"`, `"2026-01-01"`), "can never match", true},
		{"rows", dates(`"2026-01-01"`, `"2026-12-01"`), "can never match", false},
		{"rows", dates(`"2026-01-01"`, `"2026-01-01"`), "can never match", false}, // both inclusive
		{"rows", `{"entity":"E","filter":` + qaCmp("d", "between", "array", `["2026-12-01","2026-01-01"]`) + `}`, "can never match", true},
	} {
		if got := strings.Contains(qaAsk(t, qaOpen, tc.question, tc.ast), tc.want); got != tc.warn {
			t.Errorf("%q: warned = %v", tc.question, got)
		}
	}
}

// --- BUG-29, 30, 31, 32, 33, 35 --------------------------------------------

func TestBug29MonthArithmeticClamps(t *testing.T) {
	at := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		now    time.Time
		unit   string
		amount int
		want   time.Time
	}{
		{at(2026, 3, 31), "month", -1, at(2026, 2, 28)},
		{at(2024, 3, 31), "month", -1, at(2024, 2, 29)},
		{at(2026, 5, 31), "month", 1, at(2026, 6, 30)},
		{at(2026, 1, 15), "month", -2, at(2025, 11, 15)},
		{at(2024, 2, 29), "year", -1, at(2023, 2, 28)},
		{at(2026, 11, 30), "year", 1, at(2027, 11, 30)},
	} {
		v := &Value{Kind: KindRelativeDate, Unit: tc.unit, Amount: tc.amount}
		g, _ := DefaultRegistry().Get("sql")
		c, _ := ParseConfig([]byte(qaOpen))
		r, err := g.Generate(&Query{Entity: "E", Filter: &Condition{Type: CondComparison, Field: "d", Operator: OpAfter, Value: v}}, c, GenOptions{Now: tc.now})
		if err != nil || !r.Args[0].(time.Time).Equal(tc.want) {
			t.Errorf("%s %+d %s: %v %v, want %s", tc.now.Format("2006-01-02"), tc.amount, tc.unit, r, err, tc.want)
		}
	}
}

func TestBug30LimitsCountCharacters(t *testing.T) {
	e := qaEngine(t, strings.Replace(qaOpen, `"fields"`, `"policy":{"maxValueLength":300},"fields"`, 1))
	for n, ok := range map[int]bool{300: true, 301: false} {
		err := e.Validate(qaQuery(t, `{"entity":"E","filter":`+qaCmp("a", "equals", "string", `"`+strings.Repeat("द", n)+`"`)+`}`))
		if (err == nil) != ok {
			t.Errorf("%d characters: %v", n, err)
		}
	}
	for n, ok := range map[int]bool{500: true, 501: false} {
		_, err := ParseConfig([]byte(`{"entity":"E","fields":[{"name":"a","type":"string","description":"` + strings.Repeat("द", n) + `"}]}`))
		if (err == nil) != ok {
			t.Errorf("description of %d characters: %v", n, err)
		}
	}
}

func TestBug31BoundedOuterRepeats(t *testing.T) {
	for pat, unsafe := range map[string]bool{
		`(a+){1,20}`: true, `(a+){20}`: true, `(.*a){20}`: true, `(a+){1,99999999999999999999}`: true,
		`([0-9]+\.){3}[0-9]+`: false, `(a+){2,9}`: false, `(a+)?`: false, `(ab){1,50}`: false,
	} {
		if _, got := validate.UnsafeRegexShape(pat); got != unsafe {
			t.Errorf("%s: unsafe = %v", pat, got)
		}
	}
}

func TestBug32LabelHidesCredentials(t *testing.T) {
	m := ModelConfig{BaseURL: "https://user:PASSCANARY@h.example/v1?key=KEYCANARY"}
	if l := m.Label(); strings.Contains(l, "CANARY") || !strings.Contains(l, "h.example") {
		t.Errorf("label = %s", l)
	}
}

func TestBug33NegativeRepairsMeansOneAttempt(t *testing.T) {
	c, _ := ParseConfig([]byte(qaOpen))
	stub := &StubProvider{Response: "not json"}
	e := NewWithProvider(c, stub)
	e.MaxRepairs = -1
	_, err := e.Translate(context.Background(), "x", "sql", nil)
	if Classify(err) != FailureModelOutput || stub.Calls != 1 {
		t.Errorf("err = %v after %d calls", err, stub.Calls)
	}
}

func TestBug35NULIsRejected(t *testing.T) {
	e := qaEngine(t, qaOpen)
	for _, f := range []string{qaCmp("a", "equals", "string", `"a\u0000b"`), qaCmp("a", "in", "array", `["ok","\u0000"]`)} {
		if err := e.Validate(qaQuery(t, `{"entity":"E","filter":`+f+`}`)); err == nil || !hasCode(err, CodeInvalidValue) {
			t.Errorf("%s: %v", f, err)
		}
	}
	if _, err := e.GenerateFrom(&Query{Entity: "E"}, "sql", Scope{"tenant_id": "a\x00b"}); Classify(err) != FailureInvalidScope {
		t.Errorf("scope: %v", err)
	}
}
