package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestDSHWriterReleaseRequiresOriginalLocalActivation(t *testing.T) {
	for _, changed := range []string{"", "child", "epoch", "writer-child", "header-child", "parent", "access", "close", "remote", "start-child", "start-epoch", "start-provider", "missing-start", "missing-source", "completed", "sdk-reason", "sdk-result"} {
		t.Run(changed, func(t *testing.T) {
			op := fixtureOperation(t.TempDir())
			op.Provider, op.Parent, op.Locator = host.DeepSeek, "original-parent", "original-child"
			ref := host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Locator, RunID: "original-activation"}
			fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionInterrupted,
				Reference: workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, ref)}, Source: filepath.Join(op.Directory, "native-observation-writer.json")}
			op.Reference = fact.Reference
			start := map[string]any{"id": ref.Session, "runId": ref.RunID, "local": true, "provider": "spawn"}
			header := map[string]any{"id": ref.Session, "parentSession": op.Parent}
			writer := map[string]any{"id": ref.Session, "access": "write", "header": header, "closed": true}
			native := map[string]any{"id": ref.Session, "runId": ref.RunID, "writer": writer}
			switch changed {
			case "child":
				native["id"] = "another-child"
			case "epoch":
				native["runId"] = "another-activation"
			case "writer-child":
				writer["id"] = "another-child"
			case "header-child":
				header["id"] = "another-child"
			case "parent":
				header["parentSession"] = "another-parent"
			case "access":
				writer["access"] = "read"
			case "close":
				writer["closed"] = false
			case "remote":
				start["local"] = false
			case "start-child":
				start["id"] = "another-child"
			case "start-epoch":
				start["runId"] = "another-activation"
			case "start-provider":
				start["provider"] = ""
			case "completed":
				fact.Cause = workflow.ExecutionCompleted
			case "sdk-reason":
				native["stopReason"] = "aborted"
			case "sdk-result":
				native["result"] = map[string]any{"stopReason": "aborted"}
			}
			startBody := mustJSON(t, map[string]any{"start": start})
			startPath := filepath.Join(op.Directory, "native-activation.json")
			if changed != "missing-start" {
				if err := os.WriteFile(startPath, startBody, 0600); err != nil {
					t.Fatal(err)
				}
			}
			body := mustJSON(t, nativeEventRecord{ExecutionObservation: fact, Native: mustJSON(t, native)})
			if changed != "missing-source" {
				if err := os.WriteFile(fact.Source, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: op.Provider, Session: op.Parent}, ExecutionServices{})
			if changed != "" {
				if err == nil {
					t.Fatal("incomplete or foreign writer proof was accepted", got)
				}
				return
			}
			if err != nil || got.Kind != workflow.ExecutionEnded || got.Cause != workflow.ExecutionInterrupted || got.SourceResult != "" || !strings.Contains(got.Reason, "native source:") {
				t.Fatal("writer interruption fabricated a qualified result", got, err)
			}
			for range 2 {
				repeated, err := VerifyExecutionObservation(op, fact, host.Call{Provider: op.Provider, Session: op.Parent}, ExecutionServices{})
				if err != nil || !hostEvidenceEqual(got, repeated) {
					t.Fatal("reread changed the same writer fact", repeated, err)
				}
			}
			if !bytes.Equal(readBytes(t, fact.Source), body) || !bytes.Equal(readBytes(t, startPath), startBody) {
				t.Fatal("verification rewrote original activation or writer evidence")
			}
			for _, name := range []string{"native-session.jsonl", "native-events.jsonl", "source.json"} {
				if _, err := os.Stat(filepath.Join(op.Directory, name)); !os.IsNotExist(err) {
					t.Fatal("writer fact fabricated absent model or result evidence", name, err)
				}
			}
		})
	}
}

func TestDSHActivationResultRequiresSuccessfulDisposal(t *testing.T) {
	for _, disposed := range []bool{false, true} {
		t.Run(map[bool]string{false: "undisposed", true: "disposed"}[disposed], func(t *testing.T) {
			op := fixtureOperation(t.TempDir())
			op.Provider, op.Parent, op.Locator = host.DeepSeek, "original-parent", "original-child"
			ref := host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Locator, RunID: "original-activation"}
			fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionInterrupted,
				Reference: workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, ref)}, Source: filepath.Join(op.Directory, "native-observation-result.json")}
			native := map[string]any{"id": ref.Session, "runId": ref.RunID, "result": map[string]any{"stopReason": "aborted"}, "disposed": disposed}
			body := mustJSON(t, nativeEventRecord{ExecutionObservation: fact, Native: mustJSON(t, native)})
			if err := os.WriteFile(fact.Source, body, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: op.Provider, Session: op.Parent}, ExecutionServices{})
			if !disposed && (err == nil || !strings.Contains(err.Error(), "successful disposal")) {
				t.Fatal("SDK result without disposal became a terminal", got, err)
			}
			if disposed && (err != nil || got.Cause != workflow.ExecutionInterrupted) {
				t.Fatal("original disposed SDK result was lost", got, err)
			}
		})
	}
}
