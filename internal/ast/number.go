package ast

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Exact numbers (BUG-12).
//
// A numeric payload is a float64, the JSON number type, whenever that is exact.
// An integer at or above 2^53 is carried as an int64 (or a uint64 above the
// int64 range) instead: past that point a float64 cannot tell neighbouring
// integers apart, and a tenant id rounded to its neighbour is another tenant.
//
// The limit is strict (a value of exactly 2^53 is an int64 too) because a
// database that compares a BIGINT column against a double rounds the COLUMN, so
// the parameter being exactly representable is not enough to keep it apart from
// the next id up.

// MaxExactFloatInt is the first integer magnitude at which a float64 stops
// identifying integers uniquely: 2^53.
const MaxExactFloatInt = 1 << 53

// IsNumber reports whether a payload is a usable number: a finite float64, an
// int64 or a uint64.
func IsNumber(v any) bool {
	switch x := v.(type) {
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case int64, uint64:
		return true
	}
	return false
}

// NumberFromInt returns the payload for a signed integer.
func NumberFromInt(i int64) any {
	if i > -MaxExactFloatInt && i < MaxExactFloatInt {
		return float64(i)
	}
	return i
}

// NumberFromUint returns the payload for an unsigned integer.
func NumberFromUint(u uint64) any {
	if u <= math.MaxInt64 {
		return NumberFromInt(int64(u))
	}
	return u
}

// NumberFromJSON converts a JSON number token to its payload. An integer token
// is converted exactly or not at all; ok=false means it fits neither int64 nor
// uint64. A token written with a fraction or an exponent is a float64.
func NumberFromJSON(n json.Number) (payload any, ok bool) {
	s := n.String()
	if strings.ContainsAny(s, ".eE") {
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil // out of range: 1e999
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return NumberFromInt(i), true
	}
	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return NumberFromUint(u), true
	}
	return nil, false
}

// CompareNumbers orders two number payloads exactly. Both must satisfy IsNumber.
func CompareNumbers(a, b any) int { return bigNumber(a).Cmp(bigNumber(b)) }

// bigNumber widens a payload without rounding: the precision a big.Float takes
// from SetFloat64/SetInt64/SetUint64 (53/64/64 bits) holds each type exactly.
func bigNumber(v any) *big.Float {
	switch x := v.(type) {
	case float64:
		return new(big.Float).SetFloat64(x)
	case int64:
		return new(big.Float).SetInt64(x)
	case uint64:
		return new(big.Float).SetUint64(x)
	}
	return new(big.Float)
}

// FormatNumber renders a number payload in plain digits, never in exponent form.
func FormatNumber(v any) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	}
	return ""
}

// exactNumbers replaces every json.Number in a decoded payload with its exact
// Go value. A number that cannot be held exactly stays a json.Number, which no
// field type accepts, so it surfaces as a validation error naming the value
// rather than being rounded.
func exactNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if p, ok := NumberFromJSON(x); ok {
			return p
		}
		return x
	case []any:
		for i := range x {
			x[i] = exactNumbers(x[i])
		}
		return x
	case map[string]any:
		for k := range x {
			x[k] = exactNumbers(x[k])
		}
		return x
	}
	return v
}
