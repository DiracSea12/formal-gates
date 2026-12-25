package proof

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func jobEvidence(t *testing.T) (string, map[string]any, map[string]any) {
	t.Helper()
	dir := t.TempDir()
	streams := map[string]any{}
	for _, name := range []string{"stdout.log", "stderr.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stream\n"), 0600); err != nil {
			t.Fatal(err)
		}
		proof, _ := FileProof(filepath.Join(dir, name))
		streams[name] = map[string]any{"sha256": proof.SHA256, "size": proof.Size}
	}
	request := map[string]any{"kind": "check"}
	digest, _ := CanonicalDigest(request)
	return dir, map[string]any{"streams": streams, "request_digest": digest}, request
}
func TestVerifyProcessEvidence(t *testing.T) {
	for _, test := range []struct {
		name, want string
		change     func(string, map[string]any, map[string]any)
	}{
		{"intact", "", func(string, map[string]any, map[string]any) {}},
		{"request", "EVIDENCE_BINDING: request digest differs", func(_ string, _ map[string]any, request map[string]any) {
			request["kind"] = "other"
		}},
		{"missing-proof", "EVIDENCE_MISSING: stdout/stderr proofs absent", func(_ string, receipt map[string]any, _ map[string]any) {
			delete(receipt["streams"].(map[string]any), "stderr.log")
		}},
		{"changed", "EVIDENCE_CHANGED: stdout.log", func(directory string, _ map[string]any, _ map[string]any) {
			os.WriteFile(filepath.Join(directory, "stdout.log"), []byte("changed"), 0600)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory, receipt, request := jobEvidence(t)
			test.change(directory, receipt, request)
			if got := VerifyProcess(directory, receipt, request); got != test.want {
				t.Fatalf("%q; want %q", got, test.want)
			}
		})
	}
}
func TestVerifyProcessSizeByValue(t *testing.T) {
	for _, size := range []any{json.Number("7"), json.Number("7.0"), json.Number("7e0"), float64(7), 7} {
		directory, receipt, request := jobEvidence(t)
		for _, proof := range receipt["streams"].(map[string]any) {
			proof.(map[string]any)["size"] = size
		}
		if got := VerifyProcess(directory, receipt, request); got != "" {
			t.Fatalf("%#v: %s", size, got)
		}
	}
}

// TestValuesEqualNumbersCompareByValue checks the exact-value comparison across
// numeric representations and that a number never equals a same-looking string.
func TestValuesEqualNumbersCompareByValue(t *testing.T) {
	equal := []struct{ a, b any }{
		{int(0), float64(0)},
		{json.Number("0"), json.Number("0.0")},
		{json.Number("1e0"), int(1)},
		{json.Number("7"), int(7)},
	}
	for _, tc := range equal {
		if !ValuesEqual(tc.a, tc.b) {
			t.Fatalf("%#v should equal %#v", tc.a, tc.b)
		}
	}
	unequal := []struct{ a, b any }{
		{json.Number("7.75"), int(7)},
		{json.Number("7"), "7"},
	}
	for _, tc := range unequal {
		if ValuesEqual(tc.a, tc.b) {
			t.Fatalf("%#v should not equal %#v", tc.a, tc.b)
		}
	}
}

func TestValuesEqualConstructedContainers(t *testing.T) {
	for _, sample := range []struct {
		name        string
		left, right any
		equal       bool
	}{
		{"strings", []string{"scopes", "gateImpacts"}, []string{"scopes", "gateImpacts"}, true},
		{"different-string", []string{"scopes"}, []string{"gateImpacts"}, false},
		{"order", []string{"scopes", "gateImpacts"}, []string{"gateImpacts", "scopes"}, false},
		{"typed-map", map[string][]int{"choices": {1, 3}}, map[string][]int{"choices": {1, 3}}, true},
		{"different-map-value", map[string][]int{"choices": {1, 3}}, map[string][]int{"choices": {1, 2}}, false},
		{"interface-array", [1]any{[]string{"scopes"}}, [1]any{[]string{"scopes"}}, true},
		{"different-array-value", [1]any{[]string{"scopes"}}, [1]any{[]string{"gateImpacts"}}, false},
		{"nested-constructed-json", map[string]any{"items": []any{map[string][]string{"required": {"reason"}}, json.Number("1.0")}}, map[string]any{"items": []any{map[string][]string{"required": {"reason"}}, int64(1)}}, true},
		{"different-container-types", []string{"scopes"}, []any{"scopes"}, false},
		{"nil-typed-slice", []string(nil), []string(nil), true},
		{"nil-empty-typed-slice", []string(nil), []string{}, false},
	} {
		t.Run(sample.name, func(t *testing.T) {
			if got := ValuesEqual(sample.left, sample.right); got != sample.equal {
				t.Fatalf("constructed value comparison=%v; expected %v", got, sample.equal)
			}
			if got := ValuesEqual(sample.right, sample.left); got != sample.equal {
				t.Fatalf("reverse constructed value comparison=%v; expected %v", got, sample.equal)
			}
		})
	}
}

func TestValuesEqualPreservesExactNestedNumbers(t *testing.T) {
	for _, sample := range []struct {
		left, right any
		equal       bool
	}{
		{json.Number("9007199254740993"), int64(9007199254740993), true},
		{json.Number("9007199254740993"), float64(9007199254740993), false},
		{json.Number("0.5000"), float64(0.5), true},
		{json.Number("0.1"), float64(0.1), false},
		{json.Number("1e-1000"), json.Number("0"), false},
		{json.Number("1"), "1", false},
		{math.NaN(), math.NaN(), false},
	} {
		left, right := map[string]any{"value": []any{sample.left}}, map[string]any{"value": []any{sample.right}}
		if got := ValuesEqual(left, right); got != sample.equal {
			t.Fatalf("exact nested numeric comparison %v/%v=%v; expected %v", sample.left, sample.right, got, sample.equal)
		}
	}
}

func TestVerifyProcessRejectsChangedSize(t *testing.T) {
	for _, size := range []any{json.Number("7.75"), float64(7.5), json.Number("8")} {
		directory, receipt, request := jobEvidence(t)
		receipt["streams"].(map[string]any)["stdout.log"].(map[string]any)["size"] = size
		if got := VerifyProcess(directory, receipt, request); got != "EVIDENCE_CHANGED: stdout.log" {
			t.Fatalf("%#v: %s", size, got)
		}
	}
}
func TestVerifyProcessNamesMissingStream(t *testing.T) {
	directory, receipt, request := jobEvidence(t)
	path := filepath.Join(directory, "stderr.log")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := VerifyProcess(directory, receipt, request); got != "EVIDENCE_MISSING: "+path {
		t.Fatal(got)
	}
}
