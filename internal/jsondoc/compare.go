package jsondoc

import (
	"encoding/json"
	"math"
	"math/big"
	"reflect"
)

// exactRational converts any numeric value this package can receive into an
// exact rational. It reports false for a non-number, and for a non-finite
// float, which has no rational value.
func exactRational(value any) (*big.Rat, bool) {
	switch typed := value.(type) {
	case json.Number:
		rational := new(big.Rat)
		if _, ok := rational.SetString(typed.String()); !ok {
			return nil, false
		}
		return rational, true
	case int:
		return new(big.Rat).SetInt64(int64(typed)), true
	case int64:
		return new(big.Rat).SetInt64(typed), true
	case float64:
		if math.IsInf(typed, 0) || math.IsNaN(typed) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(typed), true
	}
	return nil, false
}

// ValuesEqual compares decoded or constructed JSON values, treating numeric literals as
// equal when they denote the same number.
func ValuesEqual(a, b any) bool {
	// Numeric values compare by exact value across representations: a number on
	// the left must meet a number on the right, and the two rationals must be
	// equal. A non-number on the left keeps the structural branches below
	// (map/slice/nil/other), so bool and string equality are unchanged.
	if left, ok := exactRational(a); ok {
		right, ok := exactRational(b)
		if !ok {
			return false
		}
		return left.Cmp(right) == 0
	}
	switch left := a.(type) {
	case map[string]any:
		right, ok := b.(map[string]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for key, value := range left {
			other, present := right[key]
			if !present || !ValuesEqual(value, other) {
				return false
			}
		}
		return true
	case []any:
		right, ok := b.([]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for index := range left {
			if !ValuesEqual(left[index], right[index]) {
				return false
			}
		}
		return true
	case nil:
		return b == nil
	}
	return reflect.DeepEqual(a, b)
}
