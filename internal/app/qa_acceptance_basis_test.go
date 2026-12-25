package app

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestConfirmedAcceptanceBasisResumesQA(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	disputeSimpleCases(d, map[string]string{"normal": unprepared})
	if d.run.Adjudication == nil {
		t.Fatal("the rejected case does not await a judgment")
	}
	originalSet := d.run.Validation.Sets[qa.ReviewBlackbox]
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	const evidence = "qa-capture.txt"
	const evidenceBody = "Original isolated capture: exit=0, stdout=normal result, stderr empty.\n"
	const acceptance = "正常输入成功，错误输入拒绝。正常输出可用同一公开入口的独立样例原始记录 `qa-capture.txt` 验证。"
	document := strings.Replace(validationDocument, "正常输入成功，错误输入拒绝。", acceptance, 1)
	for path, body := range map[string]string{"requirements.md": document, evidence: evidenceBody} {
		if err := os.WriteFile(filepath.Join(d.f.root, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	candidate, err := d.f.PrepareControl(ControlInput{
		Request: workflow.ControlRequestRequirementChange,
		Ask:     askPosition(t, run, workflow.ControlRequestRequirementChange),
		Requirement: &RequirementChangeInput{Impact: workflow.RequirementImpact{
			ChangedItems: []string{"AC-001 accepts the original isolated capture for the same public entry"},
			CarryReasons: []string{"the command and independent validation duties remain the same"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if artifact := slices.IndexFunc(candidate.Intake.Materials, func(material IntakeMaterial) bool {
		return material.Path == evidence && material.Content == evidenceBody && material.Revision == RequirementContentRevision([]byte(evidenceBody))
	}); artifact < 0 {
		t.Fatal("the complete approval candidate did not freeze the actual evidence")
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	d.revision = run.Review.RequirementRevision
	d.reopen()
	d.drive()
	if d.run.Adjudication != nil || len(d.run.PendingAsks) != 0 {
		t.Fatal("confirmed acceptance basis still asks for another QA decision", d.run.Adjudication, d.run.PendingAsks)
	}
	state := driverState(t, d)
	if !reflect.DeepEqual(originalSet.ReviewHistory, state.Validation.Sets[qa.ReviewBlackbox].ReviewHistory) {
		t.Fatal("the accepted basis changed an original review")
	}
	assertMaterial := func(action string) {
		t.Helper()
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		material, err := readWorkerMaterial(operation.Material)
		if err != nil {
			t.Fatal(err)
		}
		ref := fixtureNativeRequest(t, operation)["engine"]
		binding, err := decodeNativeWorkerBinding(ref, true)
		if err != nil || binding.WorkerMaterial == nil || *binding.WorkerMaterial != operation.Material {
			t.Fatal("native request did not bind the signed material", err)
		}
		if !strings.Contains(material.Input.RequirementDocument.Content, acceptance) || strings.Contains(material.Prompt, acceptance) {
			t.Fatal("signed requirement omitted the qualification or repeated it in the role prompt")
		}
		if !reflect.DeepEqual(candidate.Intake.Materials, material.Input.Materials) {
			t.Fatal("signed material differs from the original accepted materials")
		}
		if material.Input.Handler == definition.HandlerQAReview {
			sections, err := worker.ContextSections(material.Input)
			if err != nil {
				t.Fatal(err)
			}
			context, err := json.Marshal(sections)
			previousFeedback := []byte(originalSet.ReviewHistory[1].Review.CaseDecisions[0].Reason)
			if err != nil || !bytes.Contains(context, previousFeedback) {
				t.Fatal("the next review does not read the earlier finding on its place", err)
			}
		}
	}
	reviewAction, reviewInput := qaModeAction(d, definition.HandlerQAReview, qa.ReviewBlackbox)
	assertMaterial(reviewAction)
	if reviewInput.Binding.RoundExecution.Completed != 0 || reviewInput.Binding.RequirementRevision != d.revision {
		t.Fatalf("review retained the exhausted count or lost its current basis: %+v", reviewInput.Binding)
	}
	beforeReplay := driverState(t, d)
	if replay, _, err := d.f.SubmitConversationControl(host.Call{}, candidate); err != nil || !reflect.DeepEqual(accepted, replay) {
		t.Fatal("reopening did not preserve the original decision on replay", err)
	}
	if after := driverState(t, d); !reflect.DeepEqual(beforeReplay, after) {
		t.Fatal("replaying the original confirmation mutated the QA duty or its issued evidence")
	}
}
