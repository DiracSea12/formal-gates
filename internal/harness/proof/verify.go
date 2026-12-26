package proof

import (
	"path/filepath"

	"formal-gates/internal/jsondoc"
)

// VerifyProcess checks request binding and the receipt's stdout/stderr evidence.
func VerifyProcess(directory string, receipt, request map[string]any) string {
	digest, err := jsondoc.CanonicalDigest(request)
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
// than truncated.
func proofMatches(actual ContentProof, expected map[string]any) bool {
	sum, ok := expected["sha256"].(string)
	if !ok || sum != actual.SHA256 {
		return false
	}
	return jsondoc.ValuesEqual(actual.Size, expected["size"])
}
