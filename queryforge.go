// Package queryforge compiles natural language into database queries across
// many backends by way of a validated intermediate representation (the Query
// AST). The model never writes a query; it emits an AST constrained to a
// config-registered vocabulary, and deterministic code compiles that AST to
// each backend. See the package README for the design rationale.
package queryforge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/awsaman-ai/queryforge/internal/config"
	"github.com/awsaman-ai/queryforge/internal/explain"
	"github.com/awsaman-ai/queryforge/internal/failure"
	"github.com/awsaman-ai/queryforge/internal/gen"
	"github.com/awsaman-ai/queryforge/internal/observe"
	"github.com/awsaman-ai/queryforge/internal/planner"
	"github.com/awsaman-ai/queryforge/internal/policy"
	"github.com/awsaman-ai/queryforge/internal/provider"
	qscope "github.com/awsaman-ai/queryforge/internal/scope"
	"github.com/awsaman-ai/queryforge/internal/validate"
)

// Engine is the public entry point of the library. It composes the four pieces
// — planner (AI), validator (deterministic guarantee), generators (deterministic
// compilation), and explainer — behind a small API. Construct it with New (which
// wires the provider from config) or NewWithProvider (inject your own provider,
// e.g. a stub for tests).
type Engine struct {
	config     *Config          // the single source of truth
	provider   ModelProvider    // how the model is reached
	planner    *planner.Planner // NL -> candidate AST
	registry   *gen.Registry    // backend id -> generator
	MaxRepairs int              // bounded validation-repair retries (default 2)
	Now        func() time.Time // injectable clock for relative dates (tests)

	// ScopeInAST chooses what TranslateResult.AST reports when a Scope is
	// supplied. The compiled query and the explanation always include the scope;
	// only this one field changes.
	//
	//	false (default) — the AST is exactly what the model produced, in the
	//	  config's vocabulary. The scope is reported separately on
	//	  TranslateResult.Scope. This AST round-trips: hand it back to
	//	  GenerateFrom with the same Scope and you get the identical query.
	//
	//	true — the AST is the effective one, scope predicates included, so it
	//	  alone is a complete record of what was compiled. Note that it then
	//	  names fields the config need not declare, so feeding it back through
	//	  GenerateFrom fails validation unless those fields are registered.
	//
	// Pick false for pipelines that re-compile ASTs; true for audit logs that
	// store one object and must be able to prove what ran.
	ScopeInAST bool

	// Observe receives one Event per notable step of a translation — every model
	// round trip, every repair attempt, and the final outcome. nil (the default)
	// disables emission entirely.
	//
	// Set it directly for an engine built by New, which wires the same Observer
	// into the providers it constructs so model-call events (latency, tokens,
	// finish reason) are reported too. For NewWithProvider, call SetObserver on
	// the engine instead of assigning this field, so a caller-supplied provider
	// gets wired up the same way. See Observer for the implementer's contract.
	Observe Observer

	// MaxRawLength caps Event.Raw — the model's verbatim reply, emitted on a
	// failed attempt — before it reaches the Observer. Zero selects the built-in
	// 4 KB default; a negative value disables the bound and emits the reply
	// whole.
	//
	// Event.Raw is the only field on Event that can carry data derived from the
	// user's question, and the Observer is usually a log. Bounding it here means
	// a caller who wires up the obvious one-line Observer is protected without
	// having read the advice on the field. Raise it when a debugging session
	// needs the full text; set it negative only when the Observer is known not to
	// be a shared log sink.
	//
	// It does not affect TranslateResult.Raw, which the caller asked for by
	// reading the field and which is never emitted anywhere on its own.
	MaxRawLength int
}

// TranslateResult is the full output of a translation: the AST, the compiled
// backend query, a prose explanation, the raw model text (for logging), any
// non-fatal warnings, and how many repair attempts were needed.
type TranslateResult struct {
	AST            *Query   // the validated intermediate representation
	Query          *Result  // the compiled backend query (SQL/Doc)
	Explain        string   // deterministic prose rendering of the AST
	Raw            string   // raw model output, for audit/telemetry
	Warnings       []string // advisories (e.g. non-indexed filter)
	RepairAttempts int      // number of validation repairs performed (0 = first try)
	ProviderUsed   string   // which model answered, when a fallback chain is configured

	// Repairs records why each earlier attempt was rejected, oldest first. It is
	// empty on a first-try success, and has exactly RepairAttempts entries
	// otherwise.
	//
	// It exists because RepairAttempts alone says a retry happened but not what
	// provoked it, and that "what" is almost always a config problem rather than
	// a model problem: a field typed `string` that the model insists is an enum,
	// an operator the whitelist forbids, a value outside a declared domain. The
	// engine computes each reason to build the retry prompt and, before this
	// field existed, discarded it — leaving the only copy in an Observer event,
	// which a caller reading an API response cannot see.
	//
	// Treat a non-empty Repairs on an otherwise successful translation as a
	// signal worth surfacing: the answer was correct, but it cost an extra model
	// round trip that a config change would remove.
	Repairs []RepairRecord

	// Scope lists the caller-supplied filters that were AND-ed into the query,
	// normalized and in the order they were applied. It is always populated when
	// a Scope was passed, whatever ScopeInAST is set to — an audit log should
	// never have to infer which predicates were forced.
	Scope []ScopeFilter
}

// RepairRecord is one rejected attempt in the bounded repair loop.
//
// Kind separates the two failure modes, because they call for different fixes:
// a RepairParse means the model's reply was not usable JSON (a model or prompt
// problem, usually transient), while a RepairValidation means the reply parsed
// cleanly but broke a rule this config declares (almost always a config problem
// that will recur on every similar question until the config changes).
//
// Errors is populated only for RepairValidation, and carries the structured
// ValidationError list — Code, Path, Field — so a caller can classify the
// failure without matching the prose in Message. Message is always set and is
// the full rendered error, which is also exactly what was fed back to the model.
type RepairRecord struct {
	Attempt int              `json:"attempt"`          // 0-based attempt that was rejected
	Kind    RepairKind       `json:"kind"`             // "validation" or "parse"
	Message string           `json:"message"`          // the full error, as fed back to the model
	Errors  ValidationErrors `json:"errors,omitempty"` // structured detail; validation failures only
}

// New builds an engine from a config, selecting the model provider(s) from the
// config's model block(s): a single provider when only `model` is set, or an
// ordered fallback chain when `models` lists several. This is the standard
// constructor.
func New(c *Config) *Engine {
	return NewWithProvider(c, ProvidersFrom(c))
}

// NewWithProvider builds an engine with a caller-supplied model provider. Use it
// for a custom dialect or a deterministic stub in tests.
func NewWithProvider(c *Config, p ModelProvider) *Engine {
	e := &Engine{
		config:     c,
		provider:   p,
		planner:    planner.New(c, p),
		registry:   gen.DefaultRegistry(),
		MaxRepairs: 2, // §5.2: bounded to N retries, then fail closed
		Now:        func() time.Time { return time.Now().UTC() },
	}
	// One clock for the whole engine. The planner used to install its own, so
	// pinning Engine.Now moved the generator's reference time but left the
	// "Today (UTC): …" line in the system prompt reading the wall clock — a test
	// that fixed the clock still sent the real date to the model, and no caller
	// could make a translation deterministic end to end. Routing through
	// e.now() (not e.Now) means a later reassignment of Engine.Now is picked up
	// here too.
	e.planner.Now = e.now
	return e
}

// SetObserver installs an Observer on the engine AND pushes it down into the
// provider, so model-call events (latency, token counts, finish reason) are
// reported alongside the engine's own attempt/translate events.
//
// It is the preferred way to turn observability on, because assigning the
// Observe field directly reaches only the engine: a provider built by the
// caller and handed to NewWithProvider would then report nothing, and the
// tokens and latency — the two facts worth watching — would be missing.
// Providers that cannot report (a third-party ModelProvider implementation, or
// a test stub) are skipped silently; the engine's own events still flow.
func (e *Engine) SetObserver(o Observer) {
	e.Observe = o
	if s, ok := e.provider.(observe.ObserverSetter); ok {
		s.SetObserver(o)
	}
}

// now returns the engine's reference time.
func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now().UTC()
}

// Translate runs the full pipeline: NL -> AST (one model call) -> validate ->
// (bounded repair) -> scope injection -> generate -> explain. It fails closed:
// if the model cannot produce a valid AST within the repair budget, it returns
// an error rather than a guessed query.
//
// scope carries filters the calling application imposes regardless of what was
// asked — subscription, tenant, user, enterprise ids. They are AND-ed onto the
// root of the filter tree after validation, so they can only narrow the result
// and the model never learns they exist. Pass nil for none. See Scope.
func (e *Engine) Translate(ctx context.Context, text, backend string, scope Scope) (*TranslateResult, error) {
	start := time.Now() // wall clock for the EventTranslate duration

	// base returns a fresh event pre-filled with the fields every kind carries.
	// Building it here keeps each emission site to the facts it actually adds.
	base := func(kind EventKind, attempt int) Event {
		ev := Event{Kind: kind, Attempt: attempt, Backend: backend}
		if e.config != nil {
			ev.Entity = e.config.Entity
		}
		return ev
	}

	// done emits the single EventTranslate for this call. Every exit path below
	// routes through it, so a caller counting events never sees a translation
	// that started and never ended.
	done := func(attempt int, outcome Outcome, err error, res *TranslateResult, filters []ScopeFilter) {
		if e.Observe == nil {
			return // skip the work entirely when nobody is listening
		}
		ev := base(EventTranslate, attempt)
		ev.Outcome = outcome
		ev.Err = err
		ev.Duration = time.Since(start)
		ev.RepairAttempts = attempt
		ev.ScopeKeys = qscope.Keys(filters)
		if res != nil {
			ev.Warnings = res.Warnings
		}
		observe.Emit(e.Observe, ctx, ev)
	}

	// An empty question cannot be answered and would otherwise cost a model call
	// to find that out (QA audit P4). INVALID_REQUEST is the documented code.
	if strings.TrimSpace(text) == "" {
		err := fmt.Errorf("%w: the question is empty", failure.ErrInvalidRequest)
		done(0, OutcomeCallerError, err, nil, nil)
		return nil, err
	}

	// Every attempt, and every model in a fallback chain, sends and bills the whole
	// question, so an oversized one is refused before the first call.
	if n, max := utf8.RuneCountInString(text), config.EffectiveMaxQuestionLength(e.config.Policy); max > 0 && n > max {
		err := fmt.Errorf("%w: the question is %d characters, above the limit of %d (policy.maxQuestionLength)",
			failure.ErrInvalidRequest, n, max)
		done(0, OutcomeCallerError, err, nil, nil)
		return nil, err
	}

	g, ok := e.registry.Get(backend)
	if !ok {
		err := fmt.Errorf("unknown backend %q (registered: %s)", backend, strings.Join(e.registry.Backends(), ", "))
		done(0, OutcomeCallerError, err, nil, nil)
		return nil, err
	}

	// Normalize the scope up front. A bad scope is a bug in the calling code and
	// cannot be repaired by asking the model again, so it should not cost an API
	// call or leave the caller wondering whether the question was at fault.
	//
	// Named scopeErr rather than err deliberately: the repair loop below declares
	// its own err per iteration, and a function-scoped err here would be shadowed
	// by it — which reads as though the loop were assigning the outer variable.
	filters, scopeErr := qscope.Normalize(scope, e.config)
	if scopeErr != nil {
		done(0, OutcomeCallerError, scopeErr, nil, nil)
		return nil, scopeErr
	}

	var hint RepairHint        // repair hint; zero value on the first attempt
	var lastErr error          // last repairable error, for the fail-closed message
	var raw string             // most recent raw model output
	var repairs []RepairRecord // why each rejected attempt was rejected, oldest first

	maxRepairs := max(e.MaxRepairs, 0) // negative would mean no attempt at all, not even the first
	for attempt := 0; attempt <= maxRepairs; attempt++ {
		ast, r, err := e.planner.Plan(ctx, text, hint)
		raw = r
		if err != nil {
			// Report the failed attempt before deciding what to do with it. Raw
			// travels with the event because it is the only record of WHAT the
			// model said — the error alone says only that the reply was unusable.
			outcome := classifyPlanError(err)
			if e.Observe != nil {
				ev := base(EventAttempt, attempt)
				ev.Outcome = outcome
				ev.Err = err
				ev.Raw = observe.TruncateRaw(raw, e.MaxRawLength) // bounded before it leaves the library
				observe.Emit(e.Observe, ctx, ev)
			}

			// An unreadable reply is worth another ask — models occasionally
			// emit truncated or double-brace JSON, and one nudge usually fixes
			// it. Everything else (transport failure, or a deliberate refusal)
			// will not change on a retry, so surface it now.
			if errors.Is(err, failure.ErrModelOutput) {
				lastErr = err
				hint = RepairHint{Kind: RepairParse, Message: err.Error(), Raw: raw}
				// No Errors slice: nothing parsed, so there is no AST to have
				// structured findings about.
				repairs = append(repairs, RepairRecord{
					Attempt: attempt, Kind: RepairParse, Message: err.Error(),
				})
				continue
			}
			done(attempt, outcome, err, nil, filters)
			return nil, err
		}

		if verr := validate.Validate(ast, e.config); verr != nil {
			// A policy violation is a deliberate refusal, not a repairable
			// mistake: the model produced a legal AST, but it broke a business
			// rule the question gave it no way to satisfy (e.g. "passport expiry"
			// with no country anywhere in the sentence). Asking again would not
			// add information the question does not contain, so fail closed now
			// instead of spending the repair budget chasing it.
			var perr *policy.PolicyViolationError
			if errors.As(verr, &perr) {
				if e.Observe != nil {
					ev := base(EventAttempt, attempt)
					ev.Outcome = OutcomePolicy
					ev.Err = perr
					ev.Raw = observe.TruncateRaw(raw, e.MaxRawLength)
					observe.Emit(e.Observe, ctx, ev)
				}
				done(attempt, OutcomePolicy, perr, nil, filters)
				return nil, perr
			}

			lastErr = verr // remember why it failed
			if e.Observe != nil {
				ev := base(EventAttempt, attempt)
				ev.Outcome = OutcomeValidation
				ev.Err = verr
				ev.Raw = observe.TruncateRaw(raw, e.MaxRawLength) // bounded before it leaves the library
				observe.Emit(e.Observe, ctx, ev)
			}
			// Feed the rule it broke back to the model.
			hint = RepairHint{Kind: RepairValidation, Message: verr.Error()}

			// Keep the structured findings for the caller. Validate returns a
			// ValidationErrors, but it is typed as error, so match rather than
			// assume: a future validator returning some other error type must
			// degrade to just the message, never panic. errors.As rather than a
			// type assertion so the findings survive a validator that wraps.
			rec := RepairRecord{Attempt: attempt, Kind: RepairValidation, Message: verr.Error()}
			var ves validate.ValidationErrors
			if errors.As(verr, &ves) {
				rec.Errors = ves
			}
			repairs = append(repairs, rec)

			continue // try again within the budget
		}

		// The model's half succeeded: a parseable AST that satisfies every config
		// rule. Report that before compiling, so the attempt event describes the
		// model interaction only and a generator failure cannot be misread as the
		// model's fault.
		if e.Observe != nil {
			ev := base(EventAttempt, attempt)
			ev.Outcome = OutcomeOK
			observe.Emit(e.Observe, ctx, ev)
		}

		// Valid AST: splice in the caller's scope, then compile deterministically
		// and explain. Both the query and the explanation describe the effective
		// AST, so what the caller is shown is always what will run.
		effective := qscope.Apply(ast, filters)
		res, gerr := g.Generate(effective, e.config, GenOptions{Now: e.now()})
		if gerr != nil {
			done(attempt, OutcomeGenerate, gerr, nil, filters)
			return nil, gerr
		}
		out := &TranslateResult{
			AST:            ast,
			Query:          res,
			Explain:        explain.Explain(effective, e.config),
			Raw:            raw,
			Warnings:       append(requestAdvisories(append(withAdvisories(res.Warnings, e.config), e.backendAdvisories()...), text, ast, e.config, e.now()), qscope.Advisories(filters, e.config)...),
			RepairAttempts: attempt,
			Repairs:        repairs,
			Scope:          filters,
		}
		if e.ScopeInAST {
			out.AST = effective // report the compiled AST instead of the model's
		}
		// When a fallback chain is configured, record which model answered.
		if namer, ok := e.provider.(provider.Namer); ok {
			out.ProviderUsed = namer.LastUsed()
		}
		done(attempt, OutcomeOK, nil, out, filters)
		return out, nil
	}

	// Budget exhausted. Name the failure kind so the caller can tell a schema
	// mismatch (fix the config or the phrasing) from a model that kept emitting
	// unusable output (retry, or switch models).
	if errors.Is(lastErr, failure.ErrModelOutput) {
		spent := &TranslateError{
			Err:     fmt.Errorf("model returned unparseable output on all %d attempt(s); last error: %w", maxRepairs+1, lastErr),
			Repairs: repairs, Raw: raw,
		}
		done(maxRepairs, OutcomeBudgetSpent, spent, nil, filters)
		return nil, spent
	}
	spent := &TranslateError{
		Err:     fmt.Errorf("translation failed validation after %d attempt(s); last error: %w", maxRepairs+1, lastErr),
		Repairs: repairs, Raw: raw,
	}
	done(maxRepairs, OutcomeBudgetSpent, spent, nil, filters)
	return nil, spent
}

// classifyPlanError maps a Plan failure onto an Outcome. It mirrors, exactly,
// the branching the repair loop already performs on the same error — a refusal
// is a deliberate answer, a transport failure never reaches the model, and an
// unreadable reply is the repairable case.
func classifyPlanError(err error) Outcome {
	var unsupported *failure.UnsupportedRequestError
	switch {
	case errors.As(err, &unsupported):
		return OutcomeRefusal
	case errors.Is(err, failure.ErrModelOutput):
		return OutcomeParseError
	case errors.Is(err, failure.ErrModelTransport):
		return OutcomeTransport
	default:
		// Plan tags everything it returns, so this is unreachable today. Report
		// it as a transport failure rather than inventing a kind: an unclassified
		// error means the model did not produce a usable answer.
		return OutcomeTransport
	}
}

// GenerateFrom is the deterministic half only: validate an existing AST, splice
// in the caller's scope, and compile it to a backend. It makes NO model call and
// touches NO network — it is the entry point tests and multi-backend fan-out use.
//
// scope behaves exactly as in Translate, and applies here too: the deterministic
// path must be as confined as the AI one, or a caller could sidestep tenancy by
// building the AST itself. Pass nil for none.
//
// ast is never modified, so fanning one AST out to several backends with the
// same scope compiles the same predicates each time rather than accumulating
// them.
func (e *Engine) GenerateFrom(ast *Query, backend string, scope Scope) (*Result, error) {
	g, ok := e.registry.Get(backend)
	if !ok {
		return nil, fmt.Errorf("unknown backend %q (registered: %s)", backend, strings.Join(e.registry.Backends(), ", "))
	}
	if err := validate.Validate(ast, e.config); err != nil {
		return nil, err // never compile an invalid AST
	}
	filters, err := qscope.Normalize(scope, e.config)
	if err != nil {
		return nil, err
	}
	res, err := g.Generate(qscope.Apply(ast, filters), e.config, GenOptions{Now: e.now()})
	if err == nil && res != nil {
		// BUG-08: surface a scope key that looks like a typo of a declared field.
		adv := append(e.backendAdvisories(), qscope.Advisories(filters, e.config)...)
		if len(adv) > 0 {
			res.Warnings = append(append([]string(nil), res.Warnings...), adv...)
		}
	}
	return res, err
}

// ApplyScope performs, on its own, the scope-injection step that Translate and
// GenerateFrom do internally: it returns the effective AST that would be
// compiled, plus the normalized filters that were spliced in.
//
// It exists because GenerateFrom returns only the compiled query, leaving a
// caller who wants to Explain or audit that call with no way to see the scope
// that was applied. It is deterministic — no model call, no network — and never
// modifies ast.
func (e *Engine) ApplyScope(ast *Query, scope Scope) (*Query, []ScopeFilter, error) {
	filters, err := qscope.Normalize(scope, e.config)
	if err != nil {
		return nil, nil, err
	}
	return qscope.Apply(ast, filters), filters, nil
}

// Validate exposes standalone validation with the engine's config.
func (e *Engine) Validate(ast *Query) error {
	return validate.Validate(ast, e.config)
}

// Register adds (or replaces) a backend generator — the plugin point.
func (e *Engine) Register(g Generator) {
	e.registry.Register(g)
}

// Config returns the engine's config (read-only use).
func (e *Engine) Config() *Config { return e.config }

// Backends lists the registered backend ids.
func (e *Engine) Backends() []string { return e.registry.Backends() }

// TranslateError is returned when the repair budget is spent. It carries what
// the success path puts in TranslateResult — the per-attempt record of what the
// model tried and why each try was rejected — which was previously discarded
// with the result (QA audit P3). Its message and Unwrap chain are exactly the
// old error's, so errors.Is/As, failure.Classify and callers that only print
// the error behave as before; read the extras with errors.As.
type TranslateError struct {
	Err     error
	Repairs []RepairRecord // oldest first; one per rejected attempt
	Raw     string         // the model's last raw output
}

func (e *TranslateError) Error() string { return e.Err.Error() }
func (e *TranslateError) Unwrap() error { return e.Err }

// requestAdvisories adds the request-level warnings (mutation verb, contradictory
// filter) to a result's warnings, copying rather than appending in place.
func requestAdvisories(warnings []string, text string, q *Query, c *Config, now time.Time) []string {
	extra := mutationAdvisory(text, c.Policy.MutationVerbs)
	extra = append(extra, contradictionAdvisories(q, c)...)
	extra = append(extra, rangeContradictionAdvisories(q, c)...)
	extra = append(extra, dateContradictionAdvisories(q, c, now)...)
	extra = append(extra, regexLiteralAdvisories(text, q)...)
	extra = append(extra, dateDirectionAdvisories(text, q)...)
	extra = append(extra, distinctElementAdvisories(text, q, c)...)
	if len(extra) == 0 {
		return warnings
	}
	out := make([]string, 0, len(warnings)+len(extra))
	out = append(out, warnings...)
	return append(out, extra...)
}

// backendAdvisories reports names in the config that match no backend this engine
// has: "postgress" under backends, or "sqll" in a field's mapping. Nothing reads
// such an entry, so the table or column it was meant to set is silently not used.
// A warning rather than a load error, because a caller may Register a backend of
// any name, and only the engine knows which.
func (e *Engine) backendAdvisories() []string {
	unknown := map[string]bool{}
	for id := range e.config.Backends {
		unknown[id] = true
	}
	for i := range e.config.Fields {
		for id := range e.config.Fields[i].Mapping {
			unknown[id] = true
		}
	}
	for _, id := range e.registry.Backends() {
		delete(unknown, id)
	}
	if len(unknown) == 0 {
		return nil
	}
	ids := make([]string, 0, len(unknown))
	for id := range unknown {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return []string{fmt.Sprintf("the config names backend(s) %s, which this engine does not have (registered: %s); those settings are not used",
		strings.Join(ids, ", "), strings.Join(e.registry.Backends(), ", "))}
}

// withAdvisories appends the config's own advisories (today: credentials written
// inline) to a result's warnings. It copies rather than appending in place,
// because res.Warnings belongs to the generator's result and is shared.
func withAdvisories(warnings []string, c *Config) []string {
	adv := c.Advisories()
	if len(adv) == 0 {
		return warnings
	}
	out := make([]string, 0, len(warnings)+len(adv))
	out = append(out, warnings...)
	return append(out, adv...)
}
