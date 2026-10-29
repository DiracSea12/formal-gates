package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/validate"
)

// The MCP peer is a protocol fixture; it proves original tool execution and
// receipts without claiming any stock host's permission UI behavior.
func TestWorkflowCodeModeNativePermissionProjectsOriginalMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, facade.EngineNamespace, run.RunID, "jobs", "original-permission")
	mustWriteCLI(t, filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-permission","method":"session/request_permission","status":"pending","options":[{"optionId":"original-allow","kind":"allow_once"},{"optionId":"original-deny","kind":"reject_once"}]}]`)
	facts, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": dshFixtureStartedAt})
	mustWriteCLI(t, filepath.Join(job, "process.json"), string(facts))
	streams := IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmationChannel: host.ConfirmationHostPermission, nativeSource: &workflowNativeSource{Transport: "codex-code-mode"}}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary != "HOST_CONFIRMATION" || len(consumed.HostConfirmations) != 1 {
		t.Fatal("native permission not projected by common consumer", consumed.Boundary, err)
	}
	pending := consumed.HostConfirmations[0]
	material, ok := pending.Arguments["material"].(string)
	candidate, err := harness.ReadNativeAnswerCandidate(material)
	if !ok || err != nil || pending.Tool != "confirm_native" || pending.Arguments["root"] != root || pending.Arguments["run"] != 1 || candidate.Directory != job || pending.Arguments["source"] != nil {
		t.Fatal("native projection lost original material", pending, err)
	}
	if _, recorded, err := harness.RecordedNativeAnswer(candidate); err != nil || recorded {
		t.Fatal("projection itself approved native permission", recorded, err)
	}
	admission, err := validate.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	response := serveConfirmationCall(t, []string{"--root", root, "--package-root", admission.Target}, pending.Tool, pending.Arguments, false, "", nil, nil)
	if response["isError"] != false {
		t.Fatal("original native MCP tool failed", response)
	}
	receipt, recorded, err := harness.RecordedNativeAnswer(candidate)
	if err != nil || !recorded || receipt.Status != "queued" {
		t.Fatal("native registered tool lost original answer receipt", receipt, recorded, err)
	}
	if _, err := executeWorkflowNativeAnswer(streams, root, run, candidate); err != nil {
		t.Fatal("exact queued answer requested confirmation again", err)
	}
	if changed, err := relayWorkflowNativeInteractions(streams, root, run); err != nil || changed {
		t.Fatal("native reconsumption repeated original queued answer", changed, err)
	}
}

func TestWorkflowCodeModeSemanticQuestionRetainsNativeForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, facade.EngineNamespace, run.RunID, "jobs", "original-question")
	mustWriteCLI(t, filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-question","method":"elicitation/create","status":"pending","params":{"message":"Choose actual content","requestedSchema":{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}}}]`)
	facts, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": dshFixtureStartedAt})
	mustWriteCLI(t, filepath.Join(job, "process.json"), string(facts))
	streams := IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmationChannel: host.ConfirmationHostPermission, nativeSource: &workflowNativeSource{Transport: "codex-code-mode"}}
	_, err = relayWorkflowNativeInteractions(streams, root, run)
	var pending *workflowHostConfirmation
	if err == nil || errors.As(err, &pending) {
		t.Fatal("semantic question became an ordinary permission", err)
	}
	if _, err := os.Stat(filepath.Join(job, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("semantic content was supplied without its original form", err)
	}
}
