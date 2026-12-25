package proof

import (
	"encoding/json"
	"math"
	"math/big"
	"path/filepath"
	"reflect"
)

// VerifyProcess checks request binding and the receipt's stdout/stderr evidence.
func VerifyProcess(directory string, receipt, request map[string]any) string {
	digest, err := CanonicalDigest(request)
	if err != nil {
		return "EVIDENCE_BINDING: request digest differs"
	}
	_, refusal := readProcessStreams(directory, digest, receipt["request_digest"], receipt["streams"])
	return refusal
}

type VerifiedStream struct {
	Body  []byte
	Proof ContentProof
}

// ReadStreams returns the verified stdout and stderr in that order.
func (receipt *SupervisorExit) ReadStreams(directory, digest string) ([2]VerifiedStream, string) {
	return readProcessStreams(directory, digest, receipt.RequestDigest, receipt.Streams)
}

func readProcessStreams(directory, digest string, recordedDigest, proofs any) ([2]VerifiedStream, string) {
	var result [2]VerifiedStream
	if recordedDigest != digest {
		return result, "EVIDENCE_BINDING: request digest differs"
	}
	streams, ok := proofs.(map[string]any)
	if !ok || len(streams) != 2 {
		return result, "EVIDENCE_MISSING: stdout/stderr proofs absent"
	}
	for i, name := range []string{"stdout.log", "stderr.log"} {
		expected, ok := streams[name].(map[string]any)
		if !ok {
			return result, "EVIDENCE_MISSING: stdout/stderr proofs absent"
		}
		body, actual, refusal := readFileProof(filepath.Join(directory, name))
		if refusal != "" {
			return result, refusal
		}
		if !proofMatches(actual, expected) {
			return result, "EVIDENCE_CHANGED: " + name
		}
		result[i] = VerifiedStream{Body: body, Proof: actual}
	}
	return result, ""
}

// The size in a proof is compared by exact numeric value, not by spelling: the
// recorded size may arrive as a JSON integer, an integer-valued float
// (json.Number "7.0", float64(7.0)) or a literal (json.Number "7e0"), all of
// which denote the same byte count and must be accepted; a non-integer such as
// "7.75" or float64(7.75) denotes a different value and must be rejected rather
// than truncated. See exactRational for the single primitive that governs both
// this check and ValuesEqual.
func proofMatches(actual ContentProof, expected map[string]any) bool {
	sum, ok := expected["sha256"].(string)
	if !ok || sum != actual.SHA256 {
		return false
	}
	want, ok := exactRational(expected["size"])
	return ok && want.Cmp(new(big.Rat).SetInt64(int64(actual.Size))) == 0
}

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
