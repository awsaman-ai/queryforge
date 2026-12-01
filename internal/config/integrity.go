package config

// Load-time checks that reject a config whose settings could not do what they
// say. Each one covers a value that used to parse cleanly and then be ignored,
// widened, or fail at query time far from its cause.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"unicode"

	"github.com/awsaman-ai/queryforge/internal/ast"
)

// rejectDuplicateKeys reports an object that states the same key twice. Keys are
// compared without case because the decoder matches them that way, so "policy"
// and "POLICY" are one setting. Malformed JSON is left for the decoder to report.
func rejectDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	depth := 0
	var value func() error
	value = func() error {
		// encoding/json refuses to decode deeper than this, but Token does not check,
		// and recursing as deep as the input asks would overflow the stack.
		if depth++; depth > 10000 {
			return errors.New("too deep")
		}
		defer func() { depth-- }()
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		seen := map[string]bool{}
		for dec.More() {
			if delim == '{' {
				k, kerr := dec.Token()
				if kerr != nil {
					return kerr
				}
				name := fmt.Sprint(k) // an object key is always a string token
				fold := strings.ToLower(name)
				if seen[fold] {
					return duplicateKeyError(name)
				}
				seen[fold] = true
			}
			if verr := value(); verr != nil {
				return verr
			}
		}
		_, err = dec.Token() // the closing delimiter
		return err
	}
	var dup duplicateKeyError
	if err := value(); errors.As(err, &dup) {
		return dup
	}
	return nil
}

type duplicateKeyError string

func (e duplicateKeyError) Error() string {
	return fmt.Sprintf("key %q appears more than once in the same object", string(e))
}

// Bounds on the model settings. Generous: they exist to catch a typo and an
// overflowing duration, not to hold an opinion.
const (
	maxTimeoutSeconds = 24 * 60 * 60
	maxMaxRetries     = 100
	maxTemperature    = 2
)

// validateSettings checks the numeric settings and the endpoint of a model block.
// A negative timeout, retry count or backoff is left alone: those are documented
// to mean "use the default".
func (m ModelConfig) validateSettings(where string) error {
	if m.Temperature < 0 || m.Temperature > maxTemperature {
		return fmt.Errorf("config: %s.temperature must be between 0 and %d", where, maxTemperature)
	}
	if m.MaxTokens < 0 {
		return fmt.Errorf("config: %s.maxTokens must not be negative", where)
	}
	if m.TimeoutSeconds > maxTimeoutSeconds {
		return fmt.Errorf("config: %s.timeoutSeconds must not exceed %d (one day)", where, maxTimeoutSeconds)
	}
	if m.MaxRetries != nil && *m.MaxRetries > maxMaxRetries {
		return fmt.Errorf("config: %s.maxRetries must not exceed %d", where, maxMaxRetries)
	}
	return m.validateBaseURL(where)
}

// validateBaseURL rejects an endpoint that would expose a credential. No message
// quotes the URL, which may be where the credential is.
func (m ModelConfig) validateBaseURL(where string) error {
	raw := strings.TrimSpace(m.BaseURL)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("config: %s.baseURL must be an absolute http or https URL", where)
	}
	if u.User != nil {
		return fmt.Errorf("config: %s.baseURL contains a username or password; "+
			"put the credential in apiKeyEnv instead", where)
	}
	if u.Scheme == "http" && (m.APIKey != "" || m.APIKeyEnv != "") && !privateHost(u.Hostname()) {
		return fmt.Errorf("config: %s.baseURL is plain http to a public host, "+
			"which would send the API key unencrypted; use https", where)
	}
	return nil
}

// privateHost reports whether a host is on the local machine or a private
// network, where a plain-http model server is ordinary: an IP outside the public
// ranges, a bare name (a Docker or Kubernetes service), or a name under a suffix
// reserved for internal use.
func privateHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".test"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// redactURL drops the parts of a URL that can carry a credential.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[unparseable url]"
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	return u.String()
}

// validateDefaults checks the result window. A default above the ceiling is a
// contradiction: every query that states no limit would exceed the maximum.
func (c *Config) validateDefaults() error {
	d := c.Defaults
	if c.Version < 0 {
		return fmt.Errorf("config: version must not be negative")
	}
	if d.Limit < 0 || d.MaxLimit < 0 {
		return fmt.Errorf("config: defaults.limit and defaults.maxLimit must not be negative")
	}
	if d.MaxLimit > 0 && d.Limit > d.MaxLimit {
		return fmt.Errorf("config: defaults.limit %d is above defaults.maxLimit %d", d.Limit, d.MaxLimit)
	}
	return nil
}

// validateFieldShape checks one field's settings against its own type.
func validateFieldShape(f *Field) error {
	// Names, synonyms and enum values are written into the model prompt one field
	// to a line, so a line break in one starts what reads as a new instruction.
	for what, list := range map[string][]string{"name": {f.Name}, "synonyms": f.Synonyms, "values": f.Values} {
		for _, s := range list {
			if strings.IndexFunc(s, unicode.IsControl) >= 0 {
				return fmt.Errorf("config: field %q has a control character or line break in %s", f.Name, what)
			}
		}
	}
	if f.Type == FieldArray && f.ItemType != "" {
		if !ValidFieldType(f.ItemType) || f.ItemType == FieldArray {
			return fmt.Errorf("config: field %q has invalid itemType %q", f.Name, f.ItemType)
		}
		if f.ItemType == FieldEnum && len(f.Values) == 0 {
			return fmt.Errorf("config: array field %q has itemType enum, so it must list values", f.Name)
		}
	}
	for _, op := range f.Operators {
		if !operatorFitsType(op, f.Type) {
			return fmt.Errorf("config: field %q lists operator %q, which cannot apply to type %q", f.Name, op, f.Type)
		}
	}
	if v := f.Validators; v != nil {
		if f.Type != FieldNumber && (f.Type != FieldArray || f.ItemType != FieldNumber) {
			return fmt.Errorf("config: field %q declares validators but is type %q — min and max apply to numbers only",
				f.Name, f.Type)
		}
		if v.Min != nil && v.Max != nil && *v.Min > *v.Max {
			return fmt.Errorf("config: field %q has validators.min %g above validators.max %g", f.Name, *v.Min, *v.Max)
		}
	}
	return nil
}

// operatorFitsType rules out only the pairings no database can evaluate. Anything
// that could work on some backend is the config author's choice.
func operatorFitsType(op ast.Operator, t FieldType) bool {
	switch op {
	case ast.OpStartsWith, ast.OpEndsWith, ast.OpRegex:
		return t == FieldString || t == FieldEnum || t == FieldArray
	case ast.OpContains:
		return t == FieldString || t == FieldEnum || t == FieldArray
	case ast.OpContainsAny, ast.OpContainsAll:
		return t == FieldArray
	case ast.OpGt, ast.OpLt, ast.OpGte, ast.OpLte, ast.OpBetween, ast.OpBefore, ast.OpAfter:
		return t != FieldBoolean
	}
	return true
}

// validateRegexPolicy requires both regex lists to name real fields. They match
// by exact name, so a misspelt denyRegexOn entry denied nothing (BUG-18).
func (c *Config) validateRegexPolicy() error {
	for key, names := range map[string][]string{"denyRegexOn": c.Policy.DenyRegexOn, "allowRegexOn": c.Policy.AllowRegexOn} {
		for i, name := range names {
			if _, ok := c.fieldByName[name]; !ok {
				return fmt.Errorf("config: policy.%s[%d] references field %q, which is not registered", key, i, name)
			}
		}
	}
	return nil
}

// validateMongoCollection rejects a collection name Mongo would refuse, or one
// of its own system collections.
func (c *Config) validateMongoCollection() error {
	name := c.Backends["mongo"].Source()
	if strings.ContainsAny(name, "$\x00") || strings.HasPrefix(name, "system.") {
		return fmt.Errorf("config: backends.mongo source %q is not a usable collection name", name)
	}
	return nil
}

// validateConcealment rejects a returnable field that would bring a hidden one
// back with it (BUG-15): the same column under two names, or, on the document
// backends, a parent object that contains the hidden path.
//
// A backend is checked when the config enables it or maps any field for it.
// With neither, physical names are the logical ones, which are unique, but a
// dotted name can still sit inside another, so the document backends are checked
// in that case too.
func (c *Config) validateConcealment() error {
	for _, backend := range c.backendsInUse() {
		for i := range c.Fields {
			hidden := &c.Fields[i]
			if hidden.EffectiveReturnable() {
				continue
			}
			hp := c.storedAt(hidden, backend)
			for j := range c.Fields {
				f := &c.Fields[j]
				if !f.EffectiveReturnable() {
					continue
				}
				p := c.storedAt(f, backend)
				if p == hp || (!IsSQLBackend(backend) && strings.HasPrefix(hp, p+".")) {
					return fmt.Errorf("config: field %q is hidden, but returnable field %q would return it on %s "+
						"(%q covers %q). Set returnable:false on %q too, or list the sub-fields you do want to return",
						hidden.Name, f.Name, backend, p, hp, f.Name)
				}
			}
		}
	}
	return nil
}

// backendsInUse lists the built-in backends this config plausibly compiles for.
func (c *Config) backendsInUse() []string {
	use := map[string]bool{}
	for id := range c.Backends {
		use[id] = true
	}
	for i := range c.Fields {
		for id := range c.Fields[i].Mapping {
			use[id] = true
		}
	}
	if len(use) == 0 {
		use["mongo"] = true
	}
	out := make([]string, 0, len(use))
	for id := range use {
		out = append(out, id)
	}
	sort.Strings(out) // a stable error, whichever backend is at fault
	return out
}

// storedAt is the physical name the generators use for a field, including the
// SQL dialects' shared "sql" mapping.
func (c *Config) storedAt(f *Field, backend string) string {
	if p := f.Mapping[backend]; p != "" {
		return p
	}
	if IsSQLBackend(backend) && f.Mapping["sql"] != "" {
		return f.Mapping["sql"]
	}
	return f.Name
}
