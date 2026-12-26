package proof

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/jsondoc"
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
	digest, _ := jsondoc.CanonicalDigest(request)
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
