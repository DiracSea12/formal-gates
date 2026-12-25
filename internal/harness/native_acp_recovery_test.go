package harness

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"

	"formal-gates/internal/engine/worker"
)

func TestACPRecoveryInputFailureOrder(t *testing.T) {
	for _, provider := range []string{"dsh", "devin"} {
		t.Run(provider, func(t *testing.T) {
			impl, err := nativeImplementationFor(provider)
			if err != nil {
				t.Fatal(err)
			}
			prefix := strings.ToUpper(provider)
			for _, item := range []struct {
				name, identity, request, want, file string
				process                             map[string]any
			}{
				{name: "missing-identity", file: "identity.json"},
				{name: "invalid-identity", identity: "{", file: "identity.json", want: "invalid JSON in "},
				{name: "missing-request-before-identity-field", identity: "{}", file: "native-request.json"},
				{name: "invalid-request-before-identity-field", identity: "{}", request: "{", file: "native-request.json", want: "invalid JSON in "},
				{name: "identity-workspace-required", identity: "{}", request: `{"workspace":"same"}`, want: `missing JSON field "workspace"`},
				{name: "request-workspace-required", identity: `{"workspace":"same"}`, request: "{}", want: `missing JSON field "workspace"`},
				{name: "identity-object-required", identity: "[]", request: `{"workspace":"same"}`, want: `missing JSON field "workspace"`},
				{name: "request-object-required", identity: `{"workspace":"same"}`, request: "[]", want: `missing JSON field "workspace"`},
				{name: "changed-workspace", identity: `{"workspace":"other","selection":{"model":"other"}}`, request: `{"workspace":"same","model":"selected"}`, want: prefix + "_RECONCILE: workspace changed"},
				{name: "null-workspaces", identity: `{"workspace":null}`, request: `{"workspace":null}`, file: "native-source.json"},
				{name: "changed-model", identity: `{"workspace":"same","selection":{"model":"other"}}`, request: `{"workspace":"same","model":"selected"}`, file: "native-source.json"},
				{name: "changed-effort", identity: `{"workspace":"same","selection":{"reasoning_effort":"low"}}`, request: `{"workspace":"same","reasoning_effort":"high"}`, file: "native-source.json"},
				{name: "failed-process-before-files", process: map[string]any{"exit_code": 1, "error": ""}, want: prefix + "_RECONCILE: original native process did not complete successfully"},
				{name: "cancelled-process-before-files", process: map[string]any{"exit_code": 130, "error": "owned job was cancelled"}, want: prefix + "_RECONCILE: original native process did not complete successfully"},
				{name: "interrupted-process-before-files", process: map[string]any{"exit_code": 0, "error": "interrupted"}, want: prefix + "_RECONCILE: original native process did not complete successfully"},
			} {
				t.Run(item.name, func(t *testing.T) {
					directory := t.TempDir()
					for name, body := range map[string]string{"identity.json": item.identity, "native-request.json": item.request} {
						if body != "" {
							if err := os.WriteFile(filepath.Join(directory, name), []byte(body), 0600); err != nil {
								t.Fatal(err)
							}
						}
					}
					process := item.process
					if process == nil {
						process = map[string]any{"exit_code": 0, "error": ""}
					}
					want, file := item.want, item.file
					if provider == "dsh" && (item.name == "changed-model" || item.name == "changed-effort") {
						want, file = "DSH_RECONCILE: original model selection differs", ""
					}
					_, err := impl.reconcile(directory, process, ExecutionServices{})
					if err == nil {
						t.Fatal("incomplete original recovery inputs were accepted")
					}
					if want == "invalid JSON in " {
						if !strings.HasPrefix(err.Error(), want+filepath.Join(directory, file)+": ") {
							t.Fatalf("wrong malformed-file error: %v", err)
						}
					} else if file != "" {
						pathError, ok := err.(*os.PathError)
						if !ok || pathError.Path != filepath.Join(directory, file) || !os.IsNotExist(err) {
							t.Fatalf("wrong original missing-file error: %v", err)
						}
					} else if err.Error() != want {
						t.Fatalf("error = %q, want %q", err.Error(), want)
					}
					t.Logf("ORACLE %s/%s: %s", provider, item.name, strings.ReplaceAll(err.Error(), directory, "<job>"))
					for name, body := range map[string]string{"identity.json": item.identity, "native-request.json": item.request} {
						actual, err := os.ReadFile(filepath.Join(directory, name))
						if body == "" && os.IsNotExist(err) {
							continue
						}
						if err != nil || string(actual) != body {
							t.Fatal("rejected recovery changed its original inputs", err)
						}
					}
					if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
						t.Fatal("rejected recovery published a successful source")
					}
				})
			}
		})
	}
}

func TestACPRecoveryRetainsOriginalEvidence(t *testing.T) {
	for _, provider := range []string{"dsh", "devin"} {
		for _, selectionKind := range []string{"selected", "null", "absent"} {
			t.Run(provider+"/"+selectionKind, func(t *testing.T) {
				directory, workspace := t.TempDir(), t.TempDir()
				selection := map[string]any{"model": "selected", "reasoning_effort": "high", "native_option": map[string]any{"value": nil}}
				identity := map[string]any{"identity": "s-1", "workspace": workspace, "acknowledgement": map[string]any{"sessionId": "s-1"}}
				request := map[string]any{"provider": provider, "workspace": workspace, "read_only": true}
				switch selectionKind {
				case "selected":
					identity["selection"], request["model"], request["reasoning_effort"] = selection, "selected", "high"
				case "null":
					identity["selection"] = nil
				}
				for name, value := range map[string]any{"identity.json": identity, "native-request.json": request} {
					if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
						t.Fatal(err)
					}
				}
				submission := map[string]any{"status": "PASS", "summary": "original"}
				if provider == "dsh" {
					peerSubmitSemantics(directory, submission, openDSHTurn(t, directory, "s-1"))
					completeDSHTurn(t, directory, "s-1")
				} else {
					peerSubmitSemantics(directory, submission)
					if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "s-1", "workspace": workspace, "selection": selection}); err != nil {
						t.Fatal(err)
					}
					appendTestLines(t, filepath.Join(directory, "native-events.jsonl"), `{"id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":3}}}`)
				}
				names := []string{"identity.json", "native-request.json", "native-source.json", "native-events.jsonl", worker.ToolCallsFile, nativeToolContextFile}
				if provider == "dsh" {
					names = append(names, "session-events.jsonl")
				}
				proofs := proofsOf(t, directory, names)
				if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0, "error": ""}); err != nil {
					t.Fatal(err)
				}
				original, err := NativeJobSource(provider, directory, ExecutionServices{})
				if err != nil || original["identity"] != "s-1" || original["provider"] != provider || !proofcodec.ValuesEqual(original["selection"], getOrOf(identity, "selection", map[string]any{})) {
					t.Fatalf("recovery changed its original identity/selection: %v %v", original, err)
				}
				body := readTestFileBytes(t, filepath.Join(directory, "source.json"))
				t.Logf("SOURCE %s/%s: %s", provider, selectionKind, body)
				for _, replay := range []string{"existing-source", "missing-source"} {
					if replay == "missing-source" {
						if err := os.Remove(filepath.Join(directory, "source.json")); err != nil {
							t.Fatal(err)
						}
					}
					repeated, err := NativeJobSource(provider, directory, ExecutionServices{})
					if err != nil || !proofcodec.ValuesEqual(original, repeated) || !bytes.Equal(body, readTestFileBytes(t, filepath.Join(directory, "source.json"))) || !proofcodec.ValuesEqual(proofs, proofsOf(t, directory, names)) {
						t.Fatalf("%s changed original source/evidence: %v", replay, err)
					}
				}
				answer, digest, session, err := NativeResultEvidence(provider, directory, original, ExecutionServices{})
				expectedDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(readTestFileBytes(t, filepath.Join(directory, worker.ToolCallsFile))))
				if err != nil || string(answer) != `{"status":"PASS","summary":"original"}` || digest != expectedDigest || session != "s-1" {
					t.Fatalf("recovered semantic bytes/digest/identity differ: %s %s %s %v", answer, digest, session, err)
				}
			})
		}
	}
}
