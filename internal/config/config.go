// Package config holds the schema every other package reads: the entity, its
// fields and their types, the per-backend physical mapping, the model block, and
// the policy limits.
//
// Three source files make one package because Go requires it — elastic_config.go
// and valuecase.go both declare methods on Config and Field, and a method has to
// share a package with its receiver.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
	// Embeds the IANA zone database (~450 KB) so a "timezone" key resolves on
	// hosts without one — Windows, and the scratch/distroless images the engine
	// binary the SDKs spawn is commonly shipped in. Still standard library only.
	_ "time/tzdata"

	"github.com/awsaman-ai/queryforge/internal/ast"
	"github.com/awsaman-ai/queryforge/internal/identifier"
)

// Config is the single source of truth. It is simultaneously the prompt
// context (which fields/operators/enums the model may use), the validation
// rulebook, the field-to-backend mapping, and the model selector. JSON is
// supported out of the box with the standard library only; YAML is a planned
// optional add-on.
type Config struct {
	Entity  string      `json:"entity"`
	Version int         `json:"version,omitempty"`
	Model   ModelConfig `json:"model"`

	// Models is an optional ordered fallback chain. When set, the engine tries
	// Model first (if non-empty) then each entry here in order, using the first
	// that answers — so an outage, rate-limit, or quota/billing block on one
	// provider transparently falls through to the next. Empty = just Model.
	Models []ModelConfig `json:"models,omitempty"`

	Backends map[string]BackendConfig `json:"backends,omitempty"`
	Fields   []Field                  `json:"fields"`
	Defaults Defaults                 `json:"defaults,omitempty"`
	Policy   Policy                   `json:"policy,omitempty"`

	// Timezone is the IANA zone name ("Asia/Kolkata", "America/New_York") in
	// which calendar periods are cut: where "today", "yesterday", "this week"
	// and "last month" begin and end. Omitted means UTC, which is what the
	// library did before the key existed. Rolling relative_date values are
	// unaffected — "3 hours ago" is the same instant in every zone.
	//
	// It is a config key rather than a per-request argument: one config serves
	// one entity's users, and keeping it here needs no wire-protocol change.
	Timezone string `json:"timezone,omitempty"`

	// Built at load time; not serialized.
	fieldByName  map[string]*Field
	synonymIndex map[string]*Field
	location     *time.Location // resolved Timezone; nil until finalize
}

// Secret is a credential that cannot leak by accident. It prints, marshals to
// JSON and logs as "[REDACTED]" whatever the formatter or encoder, so a config
// carrying a key can be %v'd, slog'd or re-marshalled without disclosing it.
// The only way to read the value is Reveal, which makes every disclosure a
// deliberate, greppable act.
type Secret string

const redacted = "[REDACTED]"

// Reveal returns the credential itself.
func (s Secret) Reveal() string { return string(s) }

// String implements fmt.Stringer, covering %v and %+v.
func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return redacted
}

// GoString implements fmt.GoStringer, covering %#v.
func (s Secret) GoString() string { return `"` + s.String() + `"` }

// MarshalJSON redacts. A config round-tripped through encoding/json therefore
// never writes the key back out.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// LogValue implements slog.LogValuer so structured loggers stay redacted too.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// ModelConfig selects the AI planner target. Swapping provider or model is a
// config change, never a code change: any OpenAI-compatible /chat/completions
// endpoint works. APIKeyEnv is the NAME of the environment variable holding
// the key. Prefer it over APIKey: a key written into a config file travels with
// the file, into version control and backups.
type ModelConfig struct {
	Provider  string `json:"provider,omitempty"`
	BaseURL   string `json:"baseURL,omitempty"`
	Model     string `json:"model,omitempty"`
	APIKeyEnv string `json:"apiKeyEnv,omitempty"`
	// APIKey is the key itself, for the case where an environment variable is
	// not available (a browser-built config on a laptop, a quick local test).
	// Mutually exclusive with APIKeyEnv. It is a Secret, so it never appears in
	// logs, error messages, %v output or re-marshalled JSON.
	APIKey      Secret  `json:"apiKey,omitempty"`
	Temperature float64 `json:"temperature,omitempty"`
	MaxTokens   int     `json:"maxTokens,omitempty"`

	// Protocol names the wire dialect explicitly: "openai" or "anthropic".
	// Usually omitted — a known provider name implies it, and anything else
	// defaults to the OpenAI dialect that nearly every endpoint speaks.
	//
	// Set it when the endpoint's URL does not advertise its dialect: an
	// Anthropic-compatible corporate gateway, a proxy, or any host whose name
	// would otherwise be guessed wrongly. Explicit always wins over inference.
	Protocol string `json:"protocol,omitempty"`

	// TimeoutSeconds bounds ONE request to the provider. Default 30.
	// Per-attempt, like the HTTP client timeout it replaces; the total bound on
	// a translate is the caller's context.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`

	// MaxRetries is how many EXTRA attempts a retryable failure gets — a rate
	// limit, a 5xx, a dropped connection. Default 2; set 0 to disable.
	//
	// Only failures that time might fix are retried. A bad key, an unknown
	// model or a malformed request fail immediately, because the next attempt
	// would send exactly the same thing.
	//
	// A pointer so that an explicit 0 ("never retry") is distinguishable from
	// an absent key ("use the default").
	MaxRetries *int `json:"maxRetries,omitempty"`

	// RetryBackoffMs is the first retry delay in milliseconds, doubling each
	// retry and jittered. Default 250. A provider's own Retry-After header
	// overrides this whenever it sends one.
	RetryBackoffMs int `json:"retryBackoffMs,omitempty"`

	// JSONMode opts into the OpenAI response_format=json_object flag. It is off
	// by default because it is not uniformly implemented: Gemini's
	// OpenAI-compatibility endpoint returns brace-unbalanced JSON with it set
	// (measured: 2/5 replies parseable with it, 5/5 without), while the prompt
	// already demands a bare JSON object and the parser tolerates code fences.
	// Turn it on for endpoints where it genuinely helps.
	JSONMode *bool `json:"jsonMode,omitempty"`

	// AWS carries the region and credentials for provider "bedrock" (protocol
	// "bedrock"). Ignored by every other provider. See AWSConfig.
	AWS *AWSConfig `json:"aws,omitempty"`
}

// Default retry/timeout settings. These are the values a model block gets when
// it says nothing, and they are chosen to be safe for the case QueryForge is
// most often pointed at: a free-tier key, where HTTP 429 is routine rather than
// exceptional.
//
// They are exported so internal/provider can read them: the retry loop that
// obeys them lives there, but the Effective* accessors that apply the defaults
// are methods on ModelConfig and so have to be declared here.
const (
	// DefaultTimeout bounds ONE round trip, matching http.Client.Timeout, which
	// is what this replaces. It is per-attempt rather than per-Complete because
	// the honest total bound is the caller's context: the SDKs already set one,
	// and a second total budget hidden in the model block would silently
	// contradict it.
	DefaultTimeout = 30 * time.Second

	// DefaultMaxRetries is the number of ADDITIONAL attempts after the first,
	// so the default is up to three round trips.
	//
	// Two, not zero: a rate-limited free tier recovers within a second or two,
	// and failing that call outright wastes a translation the user is waiting
	// on. Two, not more: every retry is spending someone's quota, and a chain
	// of `models` fallbacks multiplies this — three models at two retries is
	// already nine requests for one question.
	DefaultMaxRetries = 2

	// DefaultRetryBackoff is the first delay; each further retry doubles it.
	DefaultRetryBackoff = 250 * time.Millisecond
)

// EffectiveJSONMode reports whether to send response_format=json_object.
// Defaults to false — see JSONMode.
func (m ModelConfig) EffectiveJSONMode() bool { return m.JSONMode != nil && *m.JSONMode }

// EffectiveTimeout returns the per-request timeout, defaulting to 30s. A
// negative value is treated as unset rather than as an instant deadline: a
// timeout of "-5" is a typo, and honouring it literally would make every call
// fail before it started, with an error that points nowhere near the config.
func (m ModelConfig) EffectiveTimeout() time.Duration {
	if m.TimeoutSeconds > 0 {
		return time.Duration(m.TimeoutSeconds) * time.Second
	}
	return DefaultTimeout
}

// EffectiveMaxRetries returns the retry budget, defaulting to 2. An explicit 0
// disables retrying; a negative value is clamped to 0.
func (m ModelConfig) EffectiveMaxRetries() int {
	if m.MaxRetries == nil {
		return DefaultMaxRetries
	}
	if *m.MaxRetries < 0 {
		return 0
	}
	return *m.MaxRetries
}

// EffectiveRetryBackoff returns the base retry delay, defaulting to 250ms.
func (m ModelConfig) EffectiveRetryBackoff() time.Duration {
	if m.RetryBackoffMs > 0 {
		return time.Duration(m.RetryBackoffMs) * time.Millisecond
	}
	return DefaultRetryBackoff
}

// ResolveAPIKey returns the credential a model block should authenticate with:
// the inline apiKey when one is set, otherwise the value of the environment
// variable apiKeyEnv names, otherwise "" (legal for keyless local servers).
// Surrounding whitespace is trimmed, because a key pasted from a terminal or an
// .env file very often carries a trailing newline that the provider rejects as
// an invalid header.
func ResolveAPIKey(m ModelConfig, getenv func(string) string) string {
	if m.APIKey != "" {
		return strings.TrimSpace(m.APIKey.Reveal())
	}
	if m.APIKeyEnv != "" {
		return strings.TrimSpace(getenv(m.APIKeyEnv))
	}
	return ""
}

// validateAPIKey checks the inline key. Errors never quote it — echoing the
// value would reprint the secret into the very logs this field is built to
// stay out of.
func (m ModelConfig) validateAPIKey(where string) error {
	if m.APIKey == "" {
		return nil
	}
	if strings.TrimSpace(m.APIKeyEnv) != "" {
		return fmt.Errorf("config: %s sets both apiKey and apiKeyEnv. Use one: apiKey is the key itself, "+
			"apiKeyEnv is the NAME of the environment variable that holds it", where)
	}
	key := strings.TrimSpace(m.APIKey.Reveal())
	if key == "" {
		return fmt.Errorf("config: %s.apiKey is blank. Remove it, or paste the key", where)
	}
	for i := 0; i < len(key); i++ {
		// Whitespace or a control character inside a key means a paste picked up
		// extra text (a second line, a placeholder, a label). Sent as a header it
		// would be rejected with an error that says nothing about the cause.
		if key[i] <= ' ' || key[i] == 0x7f {
			return fmt.Errorf("config: %s.apiKey contains whitespace or a control character. "+
				"A key is a single unbroken token — check the paste", where)
		}
	}
	if len(key) > 4096 {
		return fmt.Errorf("config: %s.apiKey is implausibly long (over 4096 bytes). Check the paste", where)
	}
	return nil
}

// secretPrefixes are the recognisable openings of common API keys. Matching one
// means the caller pasted a credential where a variable name belongs.
var secretPrefixes = []string{
	"AIza",    // Google / Gemini
	"sk-",     // OpenAI and compatible
	"sk-ant-", // Anthropic
	"gsk_",    // Groq
	"ghp_",    // GitHub personal access token
	"xox",     // Slack
}

// validateAPIKeyEnv rejects an apiKeyEnv that holds a secret rather than the
// name of an environment variable.
//
// This exists because the failure it prevents is almost impossible to diagnose
// from the outside: the key never reaches the provider, so the endpoint replies
// "Missing or invalid Authorization header" — an error about a header the caller
// never saw, describing a key they are certain they configured. Worse, the
// pasted secret then travels wherever the config travels, including into version
// control and startup logs.
//
// The rule: environment variable names are letters, digits and underscores, and
// do not begin with a digit. Real keys violate this immediately (they contain
// "-", or start with a lowercase provider prefix), so the check is precise
// without being clever.
//
// Errors never quote the offending value — echoing it would reprint the secret
// in logs, which is part of what this guards against.
func (m ModelConfig) validateAPIKeyEnv(where string) error {
	name := strings.TrimSpace(m.APIKeyEnv)
	if name == "" {
		return nil // absent is legal: keyless local servers (Ollama) need no key
	}

	// A recognised key prefix is unambiguous, so name it directly.
	for _, p := range secretPrefixes {
		if strings.HasPrefix(name, p) {
			return fmt.Errorf("config: %s.apiKeyEnv looks like an API key, not an environment variable name. "+
				"This field takes the NAME of the variable holding your key (e.g. \"QF_API_KEY\"), and the key itself "+
				"goes in the environment: export QF_API_KEY=<your-key>. To put the key in the config, use the apiKey field instead", where)
		}
	}

	// Otherwise fall back to the shape of a legal variable name.
	if !validEnvVarName(name) {
		return fmt.Errorf("config: %s.apiKeyEnv is not a valid environment variable name "+
			"(expected letters, digits and underscores, not starting with a digit — e.g. \"QF_API_KEY\"). "+
			"This field takes the variable's NAME; the key itself belongs in the environment", where)
	}
	return nil
}

// validateModelBlock runs every self-check on one model block. Grouped into a
// single entry point so the primary `model` and each `models[i]` fallback are
// held to identical rules — a fallback that only fails when the primary is
// already down is the worst possible time to discover a typo.
func (m ModelConfig) validateModelBlock(where string) error {
	if err := m.validateAPIKeyEnv(where); err != nil {
		return err
	}
	if err := m.validateAPIKey(where); err != nil {
		return err
	}
	if err := m.validateProtocol(where); err != nil {
		return err
	}
	if err := m.validateSettings(where); err != nil {
		return err
	}
	return m.validateAWS(where)
}

// validEnvVarName reports whether s has the shape of a POSIX environment
// variable name: [A-Za-z_][A-Za-z0-9_]*.
func validEnvVarName(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch == '_':
			// always legal
		case ch >= '0' && ch <= '9':
			if i == 0 {
				return false // a name may not start with a digit
			}
		default:
			return false // "-", ".", spaces, etc.
		}
	}
	return true
}

// IsEmptyModel reports whether the block names no endpoint at all — used to skip
// a blank primary Model when only the Models fallback list is populated.
//
// A package-level function rather than a method for the reason given on
// ValueCaseFor: ModelConfig is re-exported as queryforge.ModelConfig, and a new
// exported method would widen the public API.
func IsEmptyModel(m ModelConfig) bool {
	return m.Provider == "" && m.BaseURL == "" && m.Model == ""
}

// Label is a short human name for the model (for telemetry and error messages),
// derived from the most specific field present.
func (m ModelConfig) Label() string {
	switch {
	case m.Provider != "" && m.Model != "":
		return m.Provider + "/" + m.Model
	case m.Model != "":
		return m.Model
	case m.Provider != "":
		return m.Provider
	case m.BaseURL != "":
		return redactURL(m.BaseURL) // it reaches logs and errors, and may hold a token
	default:
		return "model"
	}
}

// BackendConfig maps the logical entity to a physical source per backend. Each
// backend uses its idiomatic key; Source returns whichever is set.
type BackendConfig struct {
	Table      string `json:"table,omitempty"`
	Collection string `json:"collection,omitempty"`
	Index      string `json:"index,omitempty"`
	Name       string `json:"name,omitempty"` // generic fallback for custom backends

	// --- Elasticsearch/OpenSearch-only source modes. At most one of Index,
	// Indexes, Alias, and Routing may be set; none set falls back to the
	// entity name as a direct index, matching every other backend's fallback.

	// Indexes lists several concrete physical indexes to search at once
	// (Elasticsearch/OpenSearch "MULTIPLE_INDEX"), e.g.
	// ["orders-2025","orders-2026"], rendered as a comma-joined path segment.
	Indexes []string `json:"indexes,omitempty"`

	// Alias names an Elasticsearch/OpenSearch alias to search. It resolves to
	// the identical request shape as Index (GET /<name>/_search) — ES itself
	// does not distinguish an alias from a concrete index at that URL — but is
	// tracked as its own source mode so a caller introspecting the resolved
	// query can still tell "this is an alias" from "this is a concrete index".
	Alias string `json:"alias,omitempty"`

	// Routing configures business-rule index resolution: which physical
	// index/indexes a query hits is derived deterministically from the
	// query's own (config-declared) routing-field value, rather than fixed in
	// config. See IndexRouting.
	Routing *IndexRouting `json:"routing,omitempty"`
}

// Source returns the configured physical source name for the backend.
func (b BackendConfig) Source() string {
	for _, s := range []string{b.Table, b.Collection, b.Index, b.Name} {
		if s != "" {
			return s
		}
	}
	return ""
}

// SourceType names how a backend's physical index/indexes were determined.
// Elasticsearch/OpenSearch only — every other backend has exactly one
// physical source and no notion of "how it was chosen".
type SourceType string

const (
	SourceDirectIndex   SourceType = "DIRECT_INDEX"
	SourceMultipleIndex SourceType = "MULTIPLE_INDEX"
	SourceAlias         SourceType = "ALIAS"
	SourceBusinessRule  SourceType = "BUSINESS_RULE_INDEX"
)

// elasticSourceCount reports how many of the mutually exclusive ES source
// modes this backend config sets, for the "at most one" load-time check.
func (b BackendConfig) elasticSourceCount() int {
	n := 0
	if b.Index != "" {
		n++
	}
	if len(b.Indexes) > 0 {
		n++
	}
	if b.Alias != "" {
		n++
	}
	if b.Routing != nil {
		n++
	}
	return n
}

// IndexRoutingStrategy selects how IndexRouting resolves physical indexes
// from a query.
type IndexRoutingStrategy string

const (
	RoutingPattern IndexRoutingStrategy = "pattern"
	RoutingDate    IndexRoutingStrategy = "date"
	RoutingRules   IndexRoutingStrategy = "rules"
	RoutingIfElse  IndexRoutingStrategy = "ifElse"
)

// DateGranularity is the partition size a "date" routing strategy resolves
// to, and the format of its IndexPattern token: YEAR needs "{yyyy}", MONTH
// needs "{yyyy-MM}", DAY needs "{yyyy-MM-dd}".
type DateGranularity string

const (
	GranularityYear  DateGranularity = "YEAR"
	GranularityMonth DateGranularity = "MONTH"
	GranularityDay   DateGranularity = "DAY"
)

// IndexRouting configures Elasticsearch/OpenSearch business-rule index
// resolution. It is entirely config, never query: the query only ever
// supplies the VALUE of a field this config has explicitly opted into
// routing (Field.RoutingField); every index name it can possibly resolve to
// — Default, a rule's Indexes, a branch's Indexes, or IndexPattern's literal
// text — is written here by whoever owns this config. See the package-level
// security note in source_es.go for why that separation matters.
type IndexRouting struct {
	Strategy IndexRoutingStrategy `json:"strategy"`

	// Field is the routing field driving resolution. Required for "pattern"
	// and "date"; "rules" and "ifElse" instead name a field on each
	// condition, since different rules/branches may key off different
	// fields.
	Field string `json:"field,omitempty"`

	// IndexPattern is a physical index name template containing exactly one
	// "{token}" placeholder, e.g. "orders-{yyyy}" or "tenant-{tenantId}-orders".
	// Required for "pattern" and "date"; for "date" the token must match
	// Granularity exactly ("{yyyy}"/"{yyyy-MM}"/"{yyyy-MM-dd}").
	IndexPattern string `json:"indexPattern,omitempty"`

	// Granularity is the partition size for "date" routing.
	Granularity DateGranularity `json:"granularity,omitempty"`

	// Rules is the rule list for "rules" routing. Every rule whose condition
	// the query's known field value satisfies is a candidate; ties at the
	// highest Priority are rejected as ambiguous rather than guessed at.
	Rules []IndexRule `json:"rules,omitempty"`

	// Branches is the ordered branch list for "ifElse" routing. The first
	// branch whose condition matches wins. A branch may set Else:true instead
	// of If to match unconditionally; at most one branch may do so, and it
	// must be the last.
	Branches []IndexBranch `json:"branches,omitempty"`

	// Default is the index (or indexes) to search when the routing field is
	// absent from the query, its value cannot be resolved to a single
	// comparable literal, or (for "rules"/"ifElse") no rule/branch matches.
	// Required — QueryForge never silently falls back to an unrestricted
	// wildcard, so an unconfigured fallback means the query is rejected
	// rather than searching every index.
	Default []string `json:"default,omitempty"`
}

// RoutingCondition is one equality/range test used by "rules" and "ifElse"
// routing. It is deliberately narrower than the full Operator catalogue:
// routing picks WHERE to search, and only a single comparable literal — from
// an equals/gt/gte/lt/lte/before/after predicate reachable through AND alone
// — is ever sound to route on. See source_es.go.
type RoutingCondition struct {
	Field    string       `json:"field"`
	Operator ast.Operator `json:"operator"` // equals, notEquals, gt, gte, lt, lte only
	Value    string       `json:"value"`    // literal to compare against, in its field's textual form
}

// IndexRule is one "rules"-strategy entry: When the condition holds, search
// Indexes. Priority breaks a tie when more than one rule matches the same
// query; equal top priority on multiple matches is a runtime resolution
// error rather than a guess.
type IndexRule struct {
	When     RoutingCondition `json:"when"`
	Indexes  []string         `json:"indexes"`
	Priority int              `json:"priority,omitempty"`
}

// IndexBranch is one "ifElse"-strategy entry, evaluated in order. Else:true
// branches match unconditionally and carry no If.
type IndexBranch struct {
	If      *RoutingCondition `json:"if,omitempty"`
	Else    bool              `json:"else,omitempty"`
	Indexes []string          `json:"indexes"`
}

// isElasticBackend reports whether id names one of the Elasticsearch-family
// backends, which share the source-resolution and mapping rules in this file
// (Indexes/Alias/Routing, KeywordMapping, NestedPath) that no other backend
// uses.
func isElasticBackend(id string) bool {
	return id == "elasticsearch" || id == "opensearch"
}

// IsSQLBackend reports whether a backend id names one of the SQL dialects, whose
// physical names are written into statement text and are therefore held to the
// identifier rule at config load.
//
// It lives here, spelled with the same literals isElasticBackend uses, because
// config validation is its first caller and a config package cannot import the
// generator package that reads it back. The ids match sqlDialect.backend for the
// Postgres and MySQL dialects exactly.
func IsSQLBackend(id string) bool {
	return id == "sql" || id == "mysql"
}

// FieldType is the logical type of a field. It bounds which operators and
// value kinds are legal for that field.
type FieldType string

const (
	FieldString  FieldType = "string"
	FieldNumber  FieldType = "number"
	FieldBoolean FieldType = "boolean"
	FieldEnum    FieldType = "enum"
	FieldDate    FieldType = "date"
	FieldArray   FieldType = "array"
)

// Field is one registered, queryable attribute of the entity. Beyond its type
// and operator vocabulary it carries capability flags (what operations it
// supports) and hints (indexed/priority) that shape the generated query and
// the model prompt. Capability flags are pointers so an unset flag can take a
// type-aware default distinct from an explicit false; see the Effective*
// accessors below.
type Field struct {
	Name      string         `json:"name"`                // logical field name used in the AST
	Type      FieldType      `json:"type"`                // logical type; bounds legal operators and value kinds
	Values    []string       `json:"values,omitempty"`    // enum domain (required when type == enum)
	ItemType  FieldType      `json:"itemType,omitempty"`  // element type for array fields
	Operators []ast.Operator `json:"operators,omitempty"` // explicit comparison-operator whitelist; empty = type defaults
	Synonyms  []string       `json:"synonyms,omitempty"`  // alternate phrasings that resolve to this field

	// --- LLM-facing metadata: what the model (and Explain's prose readback) is
	// told about this field, beyond its name and type. All optional on an
	// ordinary field. CustomField makes Description — and, on a searchable
	// string field, ValueHint — mandatory, because a generically- or
	// per-tenant-named field (e.g. "txt01") gives the model nothing to go on
	// without it. See validateFieldMetadata. ---

	// CustomField marks a field whose logical name does not explain itself.
	// It changes nothing about how the field is queried or compiled; it only
	// tightens config-load validation so such a field cannot ship without real
	// context for the model.
	CustomField bool `json:"customField,omitempty"`

	// DisplayName is a human label shown to the model (alongside, never instead
	// of, the field's logical Name — the model still must emit Name in the AST)
	// and used by Explain's prose readback in place of the raw field name.
	// Always optional, even on a custom field: falls back to Name when empty.
	DisplayName string `json:"displayName,omitempty"`

	// Description is a one-line note on what the field means, shown to the
	// model in the prompt. Optional on an ordinary field; REQUIRED when
	// CustomField is true.
	Description string `json:"description,omitempty"`

	// ValueHint describes what a free-text field typically contains, since the
	// model cannot see real values the way it can an enum's Values. Legal only
	// on a searchable string field (type "string" with EffectiveSearchable()
	// true) — load rejects it elsewhere, the same restriction ValueCase and
	// KeywordMapping already apply to fields their meaning cannot reach.
	// Optional on an ordinary searchable string field; REQUIRED when
	// CustomField is true on one.
	ValueHint string `json:"valueHint,omitempty"`

	// mapping decouples the logical name from the physical column/field per
	// backend, e.g. {"sql":"customer_name","mongo":"customerName"}. For Mongo the
	// value may be a dot path into an embedded document ("address.city"), which
	// is written straight into the filter key.
	Mapping map[string]string `json:"mapping,omitempty"`

	// ElemMatch names the Mongo array-of-sub-documents this field lives inside,
	// as a dot path from the document root (e.g. "items" for a field mapped to
	// "items.sku"). It is Mongo-only; every other backend ignores it.
	//
	// It exists because dot notation alone is silently wrong on an array of
	// sub-documents. {"items.sku":"ABC","items.price":{"$gt":100}} matches a
	// document where one element has the sku and a *different* element has the
	// price — the caller asked for one item that is both. Declaring the array
	// makes the generator group sibling AND predicates into a single
	// {"items":{"$elemMatch":{…}}}, which is the same-element reading.
	//
	// Leave it empty for a plain embedded document (address.city): there is only
	// ever one sub-document there, so dot notation is already exact.
	ElemMatch string `json:"elemMatch,omitempty"`

	// ValueCase forces the letter case of the string values this field compiles
	// into the final query: "upper", "lower", or "" (leave exactly as written).
	//
	// It exists for the common mismatch where the stored column does not use the
	// same case as the words people say. A status column holding "SHIPPED" will
	// not match the "shipped" the user typed, and teaching the model to shout is
	// both unreliable and pointless — the case is a property of the storage, not
	// of the question. Declaring it here keeps the config's `values` as the one
	// spoken vocabulary (the model still sees and must emit those exact strings,
	// and validation still checks them verbatim) while the generator writes the
	// physical form. The conversion is therefore invisible to the model and
	// happens only on the way out, per backend.
	//
	// Only string-valued fields may set it: string, enum, and array whose
	// itemType is one of those. Numbers, booleans and dates have no case, and
	// silently ignoring the flag on them would hide a config mistake, so load
	// rejects it there. Raw `regex` values are also left untouched — recasing a
	// pattern would turn \d into \D and invert its meaning.
	ValueCase ValueCase `json:"valueCase,omitempty"`

	// CaseInsensitive makes every string-comparison operator on this field match
	// regardless of letter case, on every backend: equals, notEquals, in, notIn,
	// contains, startsWith, endsWith.
	//
	// It exists for the mismatch valueCase cannot fix: a free-text column where
	// the stored case is not one consistent case at all — "Black", "BLACK" and
	// "black" can all be sitting in the same column, or the model's guess just
	// does not match whatever a particular row happens to hold. valueCase folds
	// the query's value to a fixed case on the assumption the storage is
	// consistent; this instead makes the comparison itself blind to case, so it
	// works whichever case the row is in. The two solve the same symptom from
	// opposite ends and are mutually exclusive per field — load rejects a field
	// that sets both.
	//
	// Only a plain string field may set it (not enum, not array, not date/number/
	// boolean): an enum's fix is to declare `values` in the storage's exact case,
	// and folding a pattern field like regex would change what the pattern means.
	//
	// The cost is the one every case-insensitive comparison has: on SQL it is
	// rendered as LOWER(column) <op> LOWER(?), which cannot use a plain index on
	// that column unless a matching expression index exists. On Mongo it compiles
	// equals/notEquals/in/notIn to anchored `/^…$/i` patterns rather than exact
	// matches. contains is unaffected on Mongo, which already matches
	// case-insensitively there regardless of this flag.
	CaseInsensitive bool `json:"caseInsensitive,omitempty"`

	// KeywordMapping declares, per Elasticsearch/OpenSearch-family backend,
	// the exact-match "keyword" sub-field backing this logical field — the
	// standard ES convention of indexing one string twice (an analyzed "text"
	// path for full-text search, plus an unanalyzed "keyword" path for exact
	// match, sort, and aggregation) because a single physical field cannot do
	// both.
	//
	// Mapping[backend] is read as the text path; equals/notEquals/in/notIn,
	// sort, and any future aggregation instead prefer KeywordMapping[backend]
	// when present, falling back to Mapping[backend] (then the logical name)
	// when it is not. Only `contains` ever reads the text path.
	//
	// Only legal on a field whose values are strings (string, enum, or an
	// array of them) — load rejects it elsewhere, the same rule ValueCase
	// uses and for the same reason: a number or date has no text/keyword
	// split to declare.
	KeywordMapping map[string]string `json:"keywordMapping,omitempty"`

	// NestedPath names the Elasticsearch/OpenSearch "nested" object/array this
	// field lives inside, as a dot path from the document root (e.g. "items"
	// for a field mapped to "items.sku"). Elasticsearch/OpenSearch-only —
	// Mongo's equivalent problem is solved by ElemMatch, kept as a fully
	// separate field so the two backends' nested/array semantics never share
	// validation or generation code.
	//
	// Without it, sibling predicates on an ES "nested" field would each be
	// wrapped in their own independent nested query and could each match a
	// DIFFERENT array element — the same "sku on item #1, price on item #7"
	// bug ElemMatch prevents for Mongo. Declaring it makes the generator fold
	// sibling AND predicates on the same path into one nested query instead.
	//
	// Leave it empty for an ES "object" (not "nested") field, where dot
	// notation is already exact.
	NestedPath string `json:"nestedPath,omitempty"`

	// RoutingField opts this field into Elasticsearch/OpenSearch business-rule
	// index resolution (backends.elasticsearch.routing.field, or a
	// rules/ifElse condition's field). It is deliberately separate from
	// Filterable: an ordinary filterable field does not thereby select which
	// physical index is searched, and QueryForge does not guess from a
	// field's type (e.g. date) that it is meant to shard the index — the
	// consumer opts a field in explicitly.
	RoutingField bool `json:"routingField,omitempty"`

	// --- Capability flags: what operations this field may take part in. ---
	Queryable  *bool `json:"queryable,omitempty"`  // include/exclude from the NLP surface; false = hidden + rejected if referenced (default true)
	Filterable *bool `json:"filterable,omitempty"` // may appear in structured filter predicates (default true)
	Searchable *bool `json:"searchable,omitempty"` // may use text-search operators (contains/startsWith/endsWith/regex) (default: true for strings, else false)
	Sortable   *bool `json:"sortable,omitempty"`   // may appear in sort[] (default: false for arrays, else true)
	Returnable *bool `json:"returnable,omitempty"` // may appear in the result projection/select (default true)

	// --- Hints: do not gate anything, but steer ordering and the prompt. ---
	Indexed  bool `json:"indexed,omitempty"`  // field is backed by a DB index; used for predicate ordering + soft warnings
	Priority int  `json:"priority,omitempty"` // relative importance; higher sorts earlier in predicates and prompt

	Validators *FieldValidators `json:"validators,omitempty"` // deterministic value constraints (numeric bounds)
}

// FieldValidators are deterministic value constraints applied during
// validation (currently numeric bounds).
type FieldValidators struct {
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
}

// Defaults shape unspecified result windows.
type Defaults struct {
	Limit    int `json:"limit,omitempty"`
	MaxLimit int `json:"maxLimit,omitempty"`
}

// Policy encodes deterministic guardrails. Every field here is enforced during
// validation — there are no reserved or aspirational keys, because a guardrail
// that parses but does nothing is worse than one that does not exist: it reads
// as protection in review and provides none at runtime.
//
// Multi-tenancy is still not expressed here as a predicate. It is a per-call
// argument: pass a Scope to Translate/GenerateFrom and the tenant predicate is
// AND-ed onto the root of the filter tree after validation, where no model
// output can widen or negate it. See scope.go.
//
// RequiredScope is the one tenancy-adjacent key, and it is deliberately narrow:
// it does not describe the predicate, it only asserts that the caller must
// supply one. That keeps the rule enforceable — the check is a lookup in the
// map the caller passed — and keeps this struct's promise intact, that every
// key here does something at runtime.
type Policy struct {
	MaxNestingDepth int      `json:"maxNestingDepth,omitempty"`
	DenyRegexOn     []string `json:"denyRegexOn,omitempty"`

	// AllowRegexOn turns regex into an opt-IN capability. When it lists at least
	// one field, regex is legal on those fields and on no others; DenyRegexOn
	// still applies on top, so a field named by both is denied.
	//
	// Both exist because they answer different questions. DenyRegexOn is the
	// original, and it is an enumerated deny-list: a config that simply does not
	// mention a field leaves regex enabled on it. That is the wrong default for a
	// capability whose cost is paid by the database server — `(a+)+$` against a
	// text column is exponential work inside the query, reachable from an
	// ordinary English sentence. A new config should set AllowRegexOn (or leave
	// regex out of every field's `operators` list); DenyRegexOn is kept because
	// removing it would silently widen every config that relies on it.
	AllowRegexOn []string `json:"allowRegexOn,omitempty"`

	// --- Request-size bounds. Zero means "use the built-in default". ---
	//
	// These bound the WORK one AST can cause, which maxNestingDepth does not:
	// depth says nothing about breadth, and a filter can be flat, enormous, and
	// entirely legal. They matter most for a service that accepts AST JSON
	// directly (queryforge_service does), where the AST is caller input rather
	// than model output.
	MaxFilterNodes  int `json:"maxFilterNodes,omitempty"`  // total condition nodes in the filter tree
	MaxListLength   int `json:"maxListLength,omitempty"`   // elements in an in/notIn/containsAny/containsAll value
	MaxValueLength  int `json:"maxValueLength,omitempty"`  // characters in a string value
	MaxRegexLength  int `json:"maxRegexLength,omitempty"`  // characters in a regex pattern
	MaxSuggestCalls int `json:"maxSuggestCalls,omitempty"` // unknown fields that get "did you mean" suggestions

	// MaxQuestionLength bounds the question itself, in characters, before any
	// model is called: each attempt and each fallback sends (and bills) all of it.
	MaxQuestionLength int `json:"maxQuestionLength,omitempty"`

	// MutationVerbs extends the built-in list of write verbs (close, delete,
	// refund, dispatch, …) that make a request draw the "this changes data"
	// advisory. Write verbs are domain-specific — "waive" in billing, "recall"
	// in logistics — so a single global list can never be complete; each config
	// names its own. Single words, matched case-insensitively against the verb
	// the request opens with. Advisory only: never rejects anything.
	MutationVerbs []string `json:"mutationVerbs,omitempty"`

	// Requires declares cross-field business rules: "when field A is filtered,
	// field B must be filtered too" (e.g. passport expiry needs a country to be
	// meaningful). Structurally legal ASTs can still break one of these, which
	// is why they are checked separately from everything else in this struct —
	// see PolicyViolationError. Empty (the default) means no such rule exists,
	// and every AST that passes ordinary validation is accepted, unchanged from
	// before this field existed.
	Requires []FieldRequirement `json:"requires,omitempty"`

	// RequiredScope makes the caller-supplied Scope mandatory instead of
	// optional. Nil (the default) means optional, which is how every config
	// behaved before this key existed.
	//
	// This closes the one hole in the scope design: scope is enforced perfectly
	// WHEN it is passed, but nothing ever obliged a caller to pass it, so a
	// forgotten argument produced an unscoped query that looked entirely normal.
	// A config that sets this turns that mistake into a loud error at the call.
	RequiredScope *RequiredScope `json:"requiredScope,omitempty"`
}

// RequiredScope says a caller must supply scope, and optionally which keys.
//
// Two modes, because two different things are worth asserting:
//
//	{"mode": "any"}                              -> some scope must be passed
//	{"mode": "fields", "fields": ["tenantId"]}   -> these keys must be passed
//
// "fields" is the stronger and more useful one: "any" catches a caller who
// forgot the argument entirely, but only "fields" catches a caller who passed
// a scope that happens to be missing the tenant key.
//
// The listed names are SCOPE KEYS, not config fields, and are deliberately not
// checked against the field list. The common — and recommended — case is a
// tenant column the NLP layer must never learn about, which by design does not
// appear in Fields at all. Validating against the field list here would make
// the safest configuration the one that fails to load.
type RequiredScope struct {
	// Mode is "any" or "fields". Required; there is no default, because
	// guessing between "some scope" and "these exact keys" would silently pick
	// the weaker guarantee.
	Mode string `json:"mode"`

	// Fields lists the scope keys that must be present. Required when Mode is
	// "fields", and must be empty otherwise.
	Fields []string `json:"fields,omitempty"`
}

// The two legal values of RequiredScope.Mode.
const (
	ScopeModeAny    = "any"    // any non-empty scope satisfies the rule
	ScopeModeFields = "fields" // every name in Fields must be a scope key
)

// FieldRequirement is one business rule: filtering When.Field (optionally only
// with one of When.Operators) makes the query meaningless unless the question
// also filters at least one field in RequireAlsoOneOf by value, on the same rows:
// a companion in another OR branch, or one tested only with isNull/isNotNull,
// does not count. See PolicyViolationError for how a broken rule is reported.
type FieldRequirement struct {
	When             RequirementTrigger `json:"when"`
	RequireAlsoOneOf []string           `json:"requireAlsoOneOf"`
	Message          string             `json:"message,omitempty"` // shown instead of the generated default when set
}

// RequirementTrigger names the field (and, optionally, which operators) that
// switches a FieldRequirement on. Operators empty means "any operator on this
// field triggers the rule".
type RequirementTrigger struct {
	Field     string   `json:"field"`
	Operators []string `json:"operators,omitempty"`
}

// Built-in policy ceilings, applied when the config leaves the key at zero.
//
// They are generous enough that no honest question reaches them — a 200-element
// IN list is already a report, not a sentence — and small enough that a hostile
// or runaway AST cannot turn one request into unbounded work. A config may
// raise them; setting a negative value disables the bound entirely.
const (
	DefaultMaxFilterNodes  = 500
	DefaultMaxListLength   = 500
	DefaultMaxValueLength  = 4096
	DefaultMaxRegexLength  = 256
	DefaultMaxSuggestCalls = 10

	// About three times the longest question the QA corpus answers correctly.
	DefaultMaxQuestionLength = 16000
)

// Length ceilings on the LLM-facing metadata strings (DisplayName/Description/
// ValueHint), applied at config load. They exist so one field's config cannot
// silently bloat every prompt this config ever sends — a config author who
// wants more than a couple of sentences here almost certainly means a summary
// of the DATA, which is ValueHint's job, not a hand-written essay repeated on
// every translate call.
const (
	MaxDisplayNameLength = 200
	MaxDescriptionLength = 500
	MaxValueHintLength   = 1000
)

// limitOr returns the configured bound, the default when unset, or 0 (meaning
// "no bound") when the config explicitly set a negative value.
func limitOr(configured, def int) int {
	switch {
	case configured > 0:
		return configured
	case configured < 0:
		return 0 // explicitly disabled
	default:
		return def
	}
}

// EffectiveMaxFilterNodes and friends resolve each bound for this config. The
// validator in internal/validate is the caller, which is why they are exported —
// and why they are package-level functions rather than methods: Policy is
// re-exported verbatim as queryforge.Policy, and methods added here would land in
// the library's public API.
func EffectiveMaxFilterNodes(p Policy) int {
	return limitOr(p.MaxFilterNodes, DefaultMaxFilterNodes)
}
func EffectiveMaxListLength(p Policy) int { return limitOr(p.MaxListLength, DefaultMaxListLength) }
func EffectiveMaxValueLength(p Policy) int {
	return limitOr(p.MaxValueLength, DefaultMaxValueLength)
}
func EffectiveMaxRegexLength(p Policy) int {
	return limitOr(p.MaxRegexLength, DefaultMaxRegexLength)
}
func EffectiveMaxSuggestCalls(p Policy) int {
	return limitOr(p.MaxSuggestCalls, DefaultMaxSuggestCalls)
}

func EffectiveMaxQuestionLength(p Policy) int {
	return limitOr(p.MaxQuestionLength, DefaultMaxQuestionLength)
}

// LoadConfig reads and parses a JSON config file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return ParseConfig(data)
}

// ParseConfig parses JSON config bytes, builds lookup indexes, and runs
// structural self-validation so a broken config fails at load, not mid-query.
func ParseConfig(data []byte) (*Config, error) {
	// Ahead of the real decode, which resolves a repeated key by keeping the last:
	// a second "policy" block silently discarded every guardrail in the first.
	if err := rejectDuplicateKeys(data); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	// One document and nothing after it. Decode stops at the end of the first
	// value, so a second config, or the half of a bad merge, was ignored.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config: unexpected content after the config object")
	}
	if err := c.finalize(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Finalize runs the load-time step — index building and integrity validation —
// on a Config that was built in Go rather than parsed, which ParseConfig would
// otherwise be the only way to reach.
//
// It exists for the regression tests that construct a hostile Config directly to
// prove the generators defend themselves against one. A package-level function,
// not a method, so that Config's public API (it is re-exported verbatim as
// queryforge.Config) does not grow one.
func Finalize(c *Config) error { return c.finalize() }

// LocationFor returns the zone calendar periods are cut in: the config's
// resolved timezone, or UTC when none is set. It re-resolves when the Config
// never went through finalize (built in Go and handed straight to a
// generator), and falls back to UTC if that fails — the load path is where a
// bad zone is reported, never mid-generation.
func LocationFor(c *Config) *time.Location {
	if c == nil {
		return time.UTC
	}
	if c.location != nil {
		return c.location
	}
	if loc, err := resolveTimezone(c.Timezone); err == nil {
		return loc
	}
	return time.UTC
}

// resolveTimezone maps the config's timezone key to a *time.Location.
//
// time.LoadLocation alone is too forgiving for a config key: it accepts ""
// and "UTC" (fine) but also "Local", which would make the same config cut
// days differently on a laptop and on a server. That one is refused outright;
// a config has to say which zone it means.
func resolveTimezone(name string) (*time.Location, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return time.UTC, nil // the pre-existing behaviour
	}
	if trimmed != name {
		return nil, fmt.Errorf("config: timezone %q has surrounding whitespace", name)
	}
	if strings.EqualFold(name, "local") {
		return nil, fmt.Errorf(`config: timezone "Local" depends on the host machine; name an IANA zone such as "Asia/Kolkata" or "UTC"`)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("config: timezone %q is not a known IANA zone name (e.g. \"Asia/Kolkata\", \"America/New_York\", \"UTC\")", name)
	}
	return loc, nil
}

// FieldIndex exposes the by-name field index Finalize builds. Same audience and
// the same reasoning: a test that has to corrupt a resolved field in place
// cannot reach the unexported map from another package.
func FieldIndex(c *Config) map[string]*Field { return c.fieldByName }

// finalize builds indexes and validates the config's own integrity.
func (c *Config) finalize() error {
	if strings.TrimSpace(c.Entity) == "" {
		return fmt.Errorf("config: entity is required")
	}
	if len(c.Fields) == 0 {
		return fmt.Errorf("config: at least one field is required")
	}
	// Resolve the timezone now, so a misspelt zone fails the load with its name
	// rather than surfacing on the first question that mentions "today".
	loc, err := resolveTimezone(c.Timezone)
	if err != nil {
		return err
	}
	c.location = loc
	if err := c.validateDefaults(); err != nil {
		return err
	}

	// Check every model block's apiKeyEnv before anything else can go wrong.
	// The field holds the NAME of an environment variable, never a key, and
	// pasting the key here is the natural mistake: the resulting os.Getenv
	// lookup silently returns "", no Authorization header is sent, and the
	// provider answers with a generic 400 that says nothing about the cause.
	if err := c.Model.validateModelBlock("model"); err != nil {
		return err
	}
	for i := range c.Models {
		if err := c.Models[i].validateModelBlock(fmt.Sprintf("models[%d]", i)); err != nil {
			return err
		}
	}
	// A SQL backend's table name is written into the emitted statement as
	// syntax, never bound, so it has to be an identifier. Checking here means a
	// typo (or anything worse) fails at load with the backend named, instead of
	// at the database with a parse error nobody can trace back.
	//
	// Only the SQL dialects are checked. A Mongo collection or an Elasticsearch
	// index is a parameter, not syntax — "orders-v2" is a perfectly ordinary
	// index name — so imposing SQL's identifier rule on them would reject valid
	// configs to prevent a problem those backends do not have.
	for backend, bc := range c.Backends {
		if !IsSQLBackend(backend) {
			continue
		}
		if src := bc.Source(); src != "" && !identifier.ValidIdentPath(src) {
			return fmt.Errorf("config: backends.%s source %q is not a valid SQL identifier "+
				"(expected dot-separated letters, digits and underscores, not starting with a digit)", backend, src)
		}
	}

	c.fieldByName = make(map[string]*Field, len(c.Fields))
	c.synonymIndex = make(map[string]*Field)
	for i := range c.Fields {
		f := &c.Fields[i]
		if f.Name == "" {
			return fmt.Errorf("config: field #%d has no name", i)
		}
		if err := validateFieldShape(f); err != nil {
			return err
		}
		// An explicit SQL mapping becomes a column name in the statement text, so
		// it is held to the identifier rule at load. The logical name is not
		// checked here — it is the fallback physical name for every backend, and a
		// Mongo-only config may legitimately use a name SQL would need quoting for.
		// The SQL generators check the name they are actually about to emit
		// (sqlIdent), so that case fails where it really is a problem, and only there.
		for backend, phys := range f.Mapping {
			if phys != "" && IsSQLBackend(backend) && !identifier.ValidIdentPath(phys) {
				return fmt.Errorf("config: field %q has an invalid %s mapping %q "+
					"(expected dot-separated letters, digits and underscores, not starting with a digit)", f.Name, backend, phys)
			}
		}
		// F1 (QA audit 2026-11-20): a field that declares a mapping for some
		// backends but none usable for an enabled SQL backend would compile to its
		// bare logical name as a column (PhysicalName's fallback) — a column that
		// does not exist. A field with NO mapping at all keeps the fallback (the
		// plain same-name-column case); it is the "mapped elsewhere, not here"
		// shape that is the mistake, typically a Mongo-only elemMatch field.
		// MySQL resolves through the "sql" mapping exactly as sqlPhysicalName does.
		if len(f.Mapping) > 0 && (f.EffectiveQueryable() || f.EffectiveReturnable()) {
			// Whether any declared mapping applies to an enabled backend. SQL
			// dialects also resolve through the shared "sql" key.
			applies := false
			for backend := range c.Backends {
				if f.Mapping[backend] != "" || (IsSQLBackend(backend) && f.Mapping["sql"] != "") {
					applies = true
				}
			}
			// Per-SQL-backend strictness (original F1 rule): a SQL backend with
			// no usable mapping is an error even when another backend maps.
			for backend := range c.Backends {
				if !IsSQLBackend(backend) {
					continue
				}
				if f.Mapping[backend] == "" && f.Mapping["sql"] == "" {
					return fmt.Errorf("config: field %q is mapped for %s but has no %q mapping, and the entity enables the %q backend — "+
						"it would compile to a column named %q that does not exist. Add mapping.sql, or set queryable:false and returnable:false "+
						"if the field is not available on SQL",
						f.Name, mappedBackends(f.Mapping), backend, backend, f.Name)
				}
			}
			// BUG-01 (QA audit v1.3.0), the mirror direction: a field whose
			// mappings ALL target backends the entity does not enable (e.g. mapped
			// only for "sql" on a mongo/elasticsearch-only entity) would compile
			// to its bare logical name — a field that does not exist. A field
			// mapped for some enabled backends may still legitimately share its
			// logical name with the rest (a same-named Mongo field next to a
			// renamed SQL column), so only the "no mapping applies anywhere"
			// shape is rejected: it is unambiguously a mistake.
			if !applies && len(c.Backends) > 0 {
				return fmt.Errorf("config: field %q is mapped only for %s, but none of those backends is enabled on the entity (enabled: %s) — "+
					"it would compile to a name %q that does not exist. Add a mapping for an enabled backend, or set queryable:false and returnable:false",
					f.Name, mappedBackends(f.Mapping), enabledBackends(c.Backends), f.Name)
			}
		}
		if !ValidFieldType(f.Type) {
			return fmt.Errorf("config: field %q has invalid type %q", f.Name, f.Type)
		}
		if f.Type == FieldEnum && len(f.Values) == 0 {
			return fmt.Errorf("config: enum field %q must list values", f.Name)
		}
		for _, op := range f.Operators {
			if !IsKnownOperator(op) {
				return fmt.Errorf("config: field %q lists unknown operator %q", f.Name, op)
			}
		}
		if err := validateFieldMetadata(f); err != nil {
			return err
		}
		// The value-case rule is rejected rather than ignored when it cannot
		// apply, because both mistakes it catches are invisible at runtime: a
		// misspelt setting and a case rule on a field that has no letters would
		// each leave the query silently uncased.
		if !validValueCase(f.ValueCase) {
			return fmt.Errorf("config: field %q has invalid valueCase %q (allowed: %q, %q, or omit the key)",
				f.Name, f.ValueCase, CaseLower, CaseUpper)
		}
		if f.ValueCase != CaseAsIs && !f.carriesStrings() {
			return fmt.Errorf("config: field %q declares valueCase %q but its values are not strings (type %q) — "+
				"valueCase applies to string and enum fields, or arrays of them",
				f.Name, f.ValueCase, f.Type)
		}
		// caseInsensitive is narrower than valueCase on purpose: an enum's exact
		// case belongs in `values`, and folding a regex pattern would change what
		// it matches, so only a plain string field may set the flag.
		if f.CaseInsensitive && f.Type != FieldString {
			return fmt.Errorf("config: field %q sets caseInsensitive but is type %q — "+
				"caseInsensitive applies to string fields only (an enum's case belongs in its values list)",
				f.Name, f.Type)
		}
		if f.CaseInsensitive && f.ValueCase != CaseAsIs {
			return fmt.Errorf("config: field %q sets both caseInsensitive and valueCase %q — "+
				"they solve the same mismatch from opposite ends and cannot both apply: "+
				"valueCase forces one case, caseInsensitive matches any case",
				f.Name, f.ValueCase)
		}
		// KeywordMapping is the ES/OpenSearch analogue of ValueCase's own
		// restriction: it describes a second physical representation of a
		// string value, so it means nothing on a field that carries no
		// strings.
		if len(f.KeywordMapping) > 0 && !f.carriesStrings() {
			return fmt.Errorf("config: field %q declares keywordMapping but its values are not strings (type %q) — "+
				"keywordMapping applies to string and enum fields, or arrays of them", f.Name, f.Type)
		}
		for backend, phys := range f.KeywordMapping {
			if phys != "" && !validDotPath(phys) {
				return fmt.Errorf("config: field %q has an invalid %s keywordMapping %q "+
					"(expected dot-separated segments, e.g. \"customerName.keyword\")", f.Name, backend, phys)
			}
		}
		// Nested Mongo paths: a malformed dot path or an elemMatch that does not
		// contain the field yields a query matching nothing, so reject it here.
		if err := c.validateMongoPaths(f); err != nil {
			return err
		}
		// Nested Elasticsearch/OpenSearch paths: the same shape of check, kept
		// fully separate from Mongo's (see NestedPath's doc comment).
		if err := c.validateElasticPaths(f); err != nil {
			return err
		}
		if _, dup := c.fieldByName[f.Name]; dup {
			return fmt.Errorf("config: duplicate field %q", f.Name)
		}
		c.fieldByName[f.Name] = f
	}
	// Names first, then synonyms, each claimed by the first field that uses it: a
	// synonym must not take over a real field's name, nor depend on field order.
	for i := range c.Fields {
		name := strings.ToLower(c.Fields[i].Name)
		if c.synonymIndex[name] == nil {
			c.synonymIndex[name] = &c.Fields[i]
		}
	}
	for i := range c.Fields {
		for _, syn := range c.Fields[i].Synonyms {
			if key := strings.ToLower(syn); c.synonymIndex[key] == nil {
				c.synonymIndex[key] = &c.Fields[i]
			}
		}
	}
	if err := c.validateConcealment(); err != nil {
		return err
	}
	if err := c.validateMongoCollection(); err != nil {
		return err
	}

	// Business-rule index routing references fields by name, so it can only be
	// checked once fieldByName is built.
	for backend, bc := range c.Backends {
		if !isElasticBackend(backend) {
			continue
		}
		if err := c.validateElasticSource(backend, bc); err != nil {
			return err
		}
	}

	// Cross-field business rules reference fields by name too, so they can only
	// be checked once fieldByName is built.
	// policy.mutationVerbs: each entry must be a single word (the advisory
	// compares against the request's opening word), stored lowercased.
	for i, v := range c.Policy.MutationVerbs {
		w := strings.ToLower(strings.TrimSpace(v))
		if w == "" || strings.ContainsAny(w, " \t\n,;:") {
			return fmt.Errorf("config: policy.mutationVerbs[%d] %q must be a single word", i, v)
		}
		c.Policy.MutationVerbs[i] = w
	}
	if err := c.validateRegexPolicy(); err != nil {
		return err
	}
	if err := c.validatePolicyRequires(); err != nil {
		return err
	}
	// requiredScope names scope KEYS rather than registered fields, so unlike
	// the check above it needs no index — but it belongs here anyway, so that a
	// malformed rule fails at load instead of on the first query that trips it.
	if err := c.validateRequiredScope(); err != nil {
		return err
	}
	return nil
}

// validatePolicyRequires checks every policy.requires rule: the triggering
// field and every field it requires alongside it must be registered, and each
// listed operator must be one this library knows. Catching this at load time,
// the same way IndexRouting.RoutingField is, means a typo in a rule fails
// loudly when the config is loaded rather than silently never firing.
func (c *Config) validatePolicyRequires() error {
	for i, r := range c.Policy.Requires {
		where := fmt.Sprintf("policy.requires[%d]", i)
		if r.When.Field == "" {
			return fmt.Errorf("config: %s.when.field is required", where)
		}
		trigger, ok := c.fieldByName[r.When.Field]
		if !ok {
			return fmt.Errorf("config: %s.when references field %q, which is not registered", where, r.When.Field)
		}
		for _, op := range r.When.Operators {
			if !IsKnownOperator(ast.Operator(op)) {
				return fmt.Errorf("config: %s.when.operators lists unknown operator %q", where, op)
			}
			if !trigger.AllowsOperator(ast.Operator(op)) {
				return fmt.Errorf("config: %s.when.operators lists %q, which field %q does not allow, so the rule could never apply",
					where, op, r.When.Field)
			}
		}
		if len(r.RequireAlsoOneOf) == 0 {
			return fmt.Errorf("config: %s.requireAlsoOneOf must list at least one field", where)
		}
		for _, name := range r.RequireAlsoOneOf {
			if _, ok := c.fieldByName[name]; !ok {
				return fmt.Errorf("config: %s.requireAlsoOneOf references field %q, which is not registered", where, name)
			}
			if name == r.When.Field {
				return fmt.Errorf("config: %s.requireAlsoOneOf lists %q, the field that triggers the rule, so the rule could never fail",
					where, name)
			}
		}
	}
	return nil
}

// validateRequiredScope checks the policy.requiredScope block. The rule is a
// security control, so every way of writing it wrong is a hard load error
// rather than a tolerated near-miss: a rule that parses but never fires is the
// exact failure mode this key was added to eliminate.
func (c *Config) validateRequiredScope() error {
	rs := c.Policy.RequiredScope
	if rs == nil {
		return nil // absent: scope stays optional, unchanged from before
	}

	switch rs.Mode {
	case ScopeModeAny:
		// "any" plus a field list is contradictory: the list looks like it is
		// being enforced and is not. Reject rather than silently ignore it.
		if len(rs.Fields) > 0 {
			return fmt.Errorf("config: policy.requiredScope.mode is %q, which ignores the %d name(s) in "+
				"\"fields\"; use mode %q to require those names, or remove them", ScopeModeAny, len(rs.Fields), ScopeModeFields)
		}
		return nil

	case ScopeModeFields:
		if len(rs.Fields) == 0 {
			return fmt.Errorf("config: policy.requiredScope.mode is %q, so \"fields\" must list at least one "+
				"scope key (use mode %q to require a scope without naming keys)", ScopeModeFields, ScopeModeAny)
		}
		seen := make(map[string]bool, len(rs.Fields))
		for i, name := range rs.Fields {
			where := fmt.Sprintf("policy.requiredScope.fields[%d]", i)
			trimmed := strings.TrimSpace(name)
			if trimmed == "" {
				return fmt.Errorf("config: %s is empty; every entry must name a scope key", where)
			}
			// Scope keys are matched against the caller's map after the same
			// TrimSpace, and Normalize rejects any key that is not a valid
			// identifier path. A name that could never be a legal scope key
			// could never be satisfied, so catch it here instead of producing a
			// rule no caller can ever pass.
			if !identifier.ValidIdentPath(trimmed) {
				return fmt.Errorf("config: %s is %q, which is not a valid scope key; a scope key is one or more "+
					"dot-separated identifiers (letters, digits and underscores, not starting with a digit)", where, name)
			}
			if seen[trimmed] {
				return fmt.Errorf("config: %s repeats scope key %q; list it once", where, trimmed)
			}
			seen[trimmed] = true
		}
		return nil

	default:
		return fmt.Errorf("config: policy.requiredScope.mode is %q; it must be %q (a scope must be passed) "+
			"or %q (these scope keys must be passed)", rs.Mode, ScopeModeAny, ScopeModeFields)
	}
}

// RequiredScopeKeys returns the trimmed scope keys policy.requiredScope demands,
// and whether any scope at all is required. It is the single reader of the rule,
// so the scope package does not have to re-derive the mode semantics.
//
// ok is false when scope is optional. keys is nil in mode "any", where the
// requirement is "something", not "these".
func (c *Config) RequiredScopeKeys() (keys []string, ok bool) {
	rs := c.Policy.RequiredScope
	if rs == nil {
		return nil, false
	}
	if rs.Mode == ScopeModeFields {
		keys = make([]string, 0, len(rs.Fields))
		for _, name := range rs.Fields {
			keys = append(keys, strings.TrimSpace(name))
		}
	}
	return keys, true
}

// FieldByName returns the registered field with the given logical name.
func (c *Config) FieldByName(name string) (*Field, bool) {
	f, ok := c.fieldByName[name]
	return f, ok
}

// ResolveSynonym maps a lowercased name or synonym to its field (used by the
// planner's field-resolution hints and by tooling).
func (c *Config) ResolveSynonym(term string) (*Field, bool) {
	f, ok := c.synonymIndex[strings.ToLower(strings.TrimSpace(term))]
	return f, ok
}

// FieldNames returns all registered logical field names in config order.
func (c *Config) FieldNames() []string {
	names := make([]string, len(c.Fields))
	for i := range c.Fields {
		names[i] = c.Fields[i].Name
	}
	return names
}

// mappedBackends lists the backends a field declares a mapping for, sorted, for
// the F1 load-time error message.
func mappedBackends(m map[string]string) string {
	var names []string
	for b, p := range m {
		if p != "" {
			names = append(names, b)
		}
	}
	sort.Strings(names)
	return strings.Join(names, "+")
}

// PhysicalName returns the backend-specific column/field name for a logical
// field, falling back to the logical name when no mapping is declared.
func (c *Config) PhysicalName(fieldName, backend string) string {
	f, ok := c.fieldByName[fieldName]
	if !ok {
		return fieldName
	}
	if phys, ok := f.Mapping[backend]; ok && phys != "" {
		return phys
	}
	return fieldName
}

// MongoElemMatch reports whether the named field lives inside an array of
// sub-documents and, when it does, returns the array's path plus the field's
// path *relative* to one array element.
//
// For a field mapped to "items.sku" with elemMatch "items" it returns
// ("items", "sku", true) — the two halves the $elemMatch document needs. The
// relative path keeps its own dots, so "items.dims.w" under "items" yields
// "dims.w" and still addresses the right leaf inside the element.
func (c *Config) MongoElemMatch(fieldName string) (arrayPath, relPath string, ok bool) {
	f, found := c.fieldByName[fieldName]
	if !found || f.ElemMatch == "" { // unregistered or a plain (non-array) path
		return "", "", false
	}
	full := c.PhysicalName(fieldName, "mongo") // the complete dot path
	rel := strings.TrimPrefix(full, f.ElemMatch+".")
	if rel == full || rel == "" { // finalize guarantees the prefix; belt and braces
		return "", "", false
	}
	return f.ElemMatch, rel, true
}

// validDotPath reports whether s is a usable Mongo field path: one or more
// non-empty, dot-separated segments, none of which starts with "$" (reserved
// for operators) or contains a NUL. A typo like "items..sku" or a stray leading
// dot would otherwise become a filter key that matches nothing, with no error
// anywhere to explain the empty result set.
func validDotPath(s string) bool {
	if s == "" {
		return false
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "" { // leading, trailing, or doubled dot
			return false
		}
		if strings.HasPrefix(seg, "$") { // would be read as an operator
			return false
		}
		if strings.ContainsRune(seg, 0) { // NUL is illegal in a BSON key
			return false
		}
	}
	return true
}

// validateFieldMetadata enforces the LLM-facing metadata rules: length
// ceilings on every field, ValueHint's restriction to searchable string
// fields, and CustomField's requirement that a field whose name does not
// explain itself still carries real context. Checked at load so a broken rule
// fails here, not as a silently useless (or missing) prompt line at runtime.
func validateFieldMetadata(f *Field) error {
	if n := utf8.RuneCountInString(f.DisplayName); n > MaxDisplayNameLength {
		return fmt.Errorf("config: field %q displayName is %d characters, over the %d-character limit",
			f.Name, n, MaxDisplayNameLength)
	}
	if n := utf8.RuneCountInString(f.Description); n > MaxDescriptionLength {
		return fmt.Errorf("config: field %q description is %d characters, over the %d-character limit",
			f.Name, n, MaxDescriptionLength)
	}
	if n := utf8.RuneCountInString(f.ValueHint); n > MaxValueHintLength {
		return fmt.Errorf("config: field %q valueHint is %d characters, over the %d-character limit",
			f.Name, n, MaxValueHintLength)
	}

	// freeText is the only shape of field a valueHint can describe: a string
	// field whose search operators (contains/regex/…) are actually enabled.
	// A non-searchable string has no free-text operator to give the model
	// context for, and no other type carries unstructured text at all.
	freeText := f.Type == FieldString && f.EffectiveSearchable()
	if f.ValueHint != "" && !freeText {
		return fmt.Errorf("config: field %q declares valueHint but is not a searchable string field (type %q) — "+
			"valueHint describes free-text content the model cannot otherwise see, so it only applies there",
			f.Name, f.Type)
	}

	if f.CustomField {
		// A label is not context: displayName alone (or nothing at all) leaves
		// the model guessing what a generically-named field like "txt01" means.
		if strings.TrimSpace(f.Description) == "" {
			return fmt.Errorf("config: field %q is marked customField but has no description — "+
				"a generically- or per-tenant-named field needs explicit context for the model to use it correctly",
				f.Name)
		}
		// An enum customField's equivalent need — a defined domain — is already
		// covered by the pre-existing "enum must list values" check above, so
		// no separate rule is needed here for that case.
		if freeText && strings.TrimSpace(f.ValueHint) == "" {
			return fmt.Errorf("config: field %q is marked customField and is a searchable free-text field, "+
				"but has no valueHint — describe what this field typically contains so the model can use it",
				f.Name)
		}
	}
	return nil
}

// validateMongoPaths checks the field's Mongo dot path and its elemMatch
// declaration against each other, so a mismatch fails at load rather than
// producing a filter that quietly matches nothing.
func (c *Config) validateMongoPaths(f *Field) error {
	full := f.Name // the path used when no mongo mapping is declared
	if m, ok := f.Mapping["mongo"]; ok && m != "" {
		full = m
	}
	if !validDotPath(full) {
		return fmt.Errorf("config: field %q has an invalid mongo path %q "+
			"(expected dot-separated segments, e.g. \"items.sku\"; no empty segments, no leading \"$\")", f.Name, full)
	}
	if f.ElemMatch == "" { // nothing further to check for a plain path
		return nil
	}
	if !validDotPath(f.ElemMatch) {
		return fmt.Errorf("config: field %q has an invalid elemMatch path %q "+
			"(expected the dot path of the array, e.g. \"items\")", f.Name, f.ElemMatch)
	}
	// The array path must actually contain the field, otherwise the generated
	// $elemMatch would search the wrong sub-document.
	if rel := strings.TrimPrefix(full, f.ElemMatch+"."); rel == full || rel == "" {
		return fmt.Errorf("config: field %q declares elemMatch %q but its mongo path is %q — "+
			"the mongo path must sit inside that array (e.g. elemMatch \"items\" with mongo \"items.sku\")",
			f.Name, f.ElemMatch, full)
	}
	return nil
}

// EffectiveOperators returns the operators a field permits. When the config
// lists none explicitly, a sensible default set is derived from the type so
// configs stay terse.
func (f Field) EffectiveOperators() []ast.Operator {
	if len(f.Operators) > 0 {
		return f.Operators
	}
	return defaultOperatorsFor(f.Type)
}

// AllowsOperator reports whether the field permits the operator.
func (f Field) AllowsOperator(op ast.Operator) bool {
	for _, o := range f.EffectiveOperators() {
		if o == op {
			return true
		}
	}
	return false
}

// EffectiveQueryable reports whether the field is exposed to the NLP layer and
// may be referenced at all. Defaults to true when unset.
func (f Field) EffectiveQueryable() bool { return boolOr(f.Queryable, true) }

// EffectiveFilterable reports whether the field may appear in filter
// predicates. Defaults to true when unset.
func (f Field) EffectiveFilterable() bool { return boolOr(f.Filterable, true) }

// EffectiveSearchable reports whether the field may use text-search operators.
// Defaults to true for string fields and false for every other type.
func (f Field) EffectiveSearchable() bool { return boolOr(f.Searchable, f.Type == FieldString) }

// EffectiveSortable reports whether the field may appear in sort[]. Defaults to
// false for arrays (ordering by an array is ill-defined) and true otherwise.
func (f Field) EffectiveSortable() bool { return boolOr(f.Sortable, f.Type != FieldArray) }

// EffectiveReturnable reports whether the field may appear in a projection. When
// unset it follows queryable: a field hidden from questions is hidden from
// results too unless the config says returnable:true. Returning it by default
// meant a password_hash marked queryable:false came back in every query that
// named no columns (BUG-14).
func (f Field) EffectiveReturnable() bool { return boolOr(f.Returnable, f.EffectiveQueryable()) }

// HasEnumValue reports whether s is in the field's enum domain.
//
// A package-level function rather than a method on Field, deliberately: Field is
// re-exported verbatim as queryforge.Field, and a new exported method there would
// silently widen the library's public API. Callers are the validator and the
// Elasticsearch routing checks in this package.
func HasEnumValue(f Field, s string) bool {
	for _, v := range f.Values {
		if v == s {
			return true
		}
	}
	return false
}

// boolOr returns the pointed-to bool, or def when the pointer is nil (unset).
func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// IsTextSearchOperator reports whether op is a string-matching operator. On a
// string/enum field these require EffectiveSearchable; on an array field the
// same tokens (e.g. contains) mean membership and are governed by filterable
// instead, so callers must scope this check by field type.
func IsTextSearchOperator(op ast.Operator) bool {
	switch op {
	case ast.OpContains, ast.OpStartsWith, ast.OpEndsWith, ast.OpRegex:
		return true
	}
	return false
}

func defaultOperatorsFor(t FieldType) []ast.Operator {
	switch t {
	case FieldString:
		return []ast.Operator{ast.OpEquals, ast.OpNotEquals, ast.OpContains, ast.OpStartsWith, ast.OpEndsWith, ast.OpIn, ast.OpNotIn, ast.OpIsNull, ast.OpIsNotNull}
	case FieldNumber:
		return []ast.Operator{ast.OpEquals, ast.OpNotEquals, ast.OpGt, ast.OpLt, ast.OpGte, ast.OpLte, ast.OpBetween, ast.OpIn, ast.OpNotIn, ast.OpIsNull, ast.OpIsNotNull}
	case FieldBoolean:
		return []ast.Operator{ast.OpEquals, ast.OpNotEquals, ast.OpIsNull, ast.OpIsNotNull}
	case FieldEnum:
		return []ast.Operator{ast.OpEquals, ast.OpNotEquals, ast.OpIn, ast.OpNotIn, ast.OpIsNull, ast.OpIsNotNull}
	case FieldDate:
		return []ast.Operator{ast.OpBefore, ast.OpAfter, ast.OpBetween, ast.OpEquals, ast.OpIsNull, ast.OpIsNotNull}
	case FieldArray:
		return []ast.Operator{ast.OpContains, ast.OpContainsAny, ast.OpContainsAll, ast.OpIsNull, ast.OpIsNotNull}
	default:
		return nil
	}
}

func ValidFieldType(t FieldType) bool {
	switch t {
	case FieldString, FieldNumber, FieldBoolean, FieldEnum, FieldDate, FieldArray:
		return true
	}
	return false
}

func IsKnownOperator(op ast.Operator) bool {
	for _, o := range ast.AllOperators {
		if o == op {
			return true
		}
	}
	return false
}

// enabledBackends lists the entity's declared backend ids, sorted, for error text.
func enabledBackends(m map[string]BackendConfig) string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, "+")
}
