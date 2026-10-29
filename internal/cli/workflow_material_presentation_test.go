package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/testkit"
)

func TestRequirementConversationPresentsProblemAndCorrection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, candidate := reviewRequirementCandidate(t)
	body := workflowControlFeedbackText(candidate, false)
	if !strings.Contains(body, "改法：Documented command explanation") || !strings.Contains(body, candidate.Run.Review.Actions[0].Candidates[0].Findings[0].Evidence.Message) {
		t.Fatal("current problem or correction missing", body)
	}
	for _, material := range candidate.Intake.Materials {
		if strings.Contains(body, material.Content) || strings.Contains(body, material.Revision) {
			t.Fatal("complete material or source hash leaked into required conversation")
		}
	}
	for _, internal := range []string{"完整差异", "独立核验说明", "原定级理由", "Accept the original documentation concern", "原需求版本", "sha256:", candidate.Run.RunID} {
		if strings.Contains(body, internal) {
			t.Fatal("internal verification or accumulated comments leaked", internal)
		}
	}
	streams := reviewPresentedRequirementCaller(t, candidate, "本次问题与改法如下。\n\n"+strings.ReplaceAll(body, "\n", "\r\n\r\n"))
	if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil {
		t.Fatal("blank-line formatting rejected the current presentation", err)
	}
	if err := requireWorkflowReviewFeedback(streams, candidate.Run); err != nil {
		t.Fatal("same current review was requested again", err)
	}
}

func TestRequirementPresentationNamesAffectedWorkAndChild(t *testing.T) {
	task := runtime.TaskKey{Node: "development", Step: "development.worker", Scope: "batch-one"}
	work := protocol.RequirementWork{ActionID: "development-action", Task: task}
	pkg := &protocol.RequirementDecisionPackage{
		WorkDecisions: []protocol.RequirementWorkDecision{{Work: work, Disposition: protocol.RequirementWorkRedo}},
		Children:      []protocol.ChildRequirementDecision{{SliceID: "checkout", CandidateDisposition: protocol.RequirementWorkRedo}},
	}
	candidate := facade.ControlCandidate{
		Event: protocol.Event{Request: &protocol.RequestPayload{Control: protocol.ControlRequestRequirementChange, Package: pkg}},
		Run: facade.Run{
			DispatchBindings: map[string]protocol.WorkBinding{work.ActionID: {BatchID: "batch-one"}},
			BusinessNodes:    []protocol.BusinessNode{{Kind: "development", Batch: "batch-one", Label: "结账功能实现"}},
		},
	}
	text := workflowControlFeedbackText(candidate, false)
	for _, expected := range []string{"结账功能实现", "checkout", "验证候选"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("affected operation missing %q: %s", expected, text)
		}
	}
}

func TestRequirementConversationRoutesCurrentCandidateWithoutReadingTranscript(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, original := reviewRequirementCandidate(t)
	body := workflowControlFeedbackText(original, false)
	path := filepath.Join(root, "requirements.md")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(content)+"Another concrete requirement clarification.\n")
	current, err := f.PrepareControl(original.Input)
	if err != nil {
		t.Fatal(err)
	}
	if current.Event.ID == original.Event.ID || current.Intake.Revision == original.Intake.Revision || workflowControlFeedbackText(current, false) != body {
		t.Fatal("fixture did not create same wording with a different original version")
	}
	before := snapshotEngineRunTree(t, root, current.Run.RunID)
	for _, scenario := range []string{"current", "old version", "foreign run", "foreign tool", "cropped response", "tool output only", "message before output", "after caller", "source after message", "wrong caller"} {
		t.Run(scenario, func(t *testing.T) {
			source := workflowControlFeedbackSource(current, false)
			if scenario == "old version" {
				source = workflowControlFeedbackSource(original, false)
			}
			if scenario == "foreign run" {
				source["runId"] = "another-run"
			}
			streams := reviewPresentedSourceCaller(t, current.Run, append(workflowReviewFeedbackSources(current.Run), source), body)
			transcript := filepath.Join(current.Run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
			data, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			switch scenario {
			case "foreign tool":
				lines[3] = strings.Replace(lines[3], `"name":"exec"`, `"name":"unrelated_tool"`, 1)
			case "cropped response":
				lines[4] = strings.Replace(lines[4], `structuredContent`, `view`, 1)
			case "tool output only":
				lines = append(lines[:5], lines[6:]...)
			case "message before output", "source after message":
				lines[4], lines[5] = lines[5], lines[4]
			case "after caller":
				lines[5], lines[6] = lines[6], lines[5]
			case "wrong caller":
				streams.nativeMetadata = json.RawMessage(`{"itemId":"other-item","callId":"other","x-codex-turn-metadata":{"thread_id":"` + feedbackParent + `","turn_id":"review-turn"}}`)
			}
			mustWriteCLI(t, transcript, strings.Join(lines, "\n")+"\n")
			err = requireWorkflowControlFeedback(streams, current, false)
			if scenario != "old version" && scenario != "foreign run" {
				if err != nil {
					t.Fatal("current routing depended on display transcript or caller metadata", err)
				}
			} else {
				var required *workflowControlFeedbackRequired
				if !errors.As(err, &required) {
					t.Fatal("a different current candidate was selected by an old route", err)
				}
			}
			if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.Run.RunID)) {
				t.Fatal("presentation wrote workflow state")
			}
		})
	}
	if _, _, err := f.SubmitUserControl(original, func(any) error { return nil }); err == nil {
		t.Fatal("old material candidate was accepted after the actual source changed")
	}
	if _, recorded, err := f.RecordedControl(original); err != nil || recorded || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.Run.RunID)) {
		t.Fatal("rejected stale candidate changed the original state", recorded, err)
	}
}

func TestRequirementConversationReusesOriginalPackageDuringRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	preview, err := f.PendingRequirementPreview()
	if err != nil {
		t.Fatal(err)
	}
	text := workflowControlFeedbackText(preview, false)
	source := workflowControlFeedbackSource(preview, false)
	reopened, err := facade.Open(root, preview.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := reopened.PendingRequirementPreview()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source, workflowControlFeedbackSource(restored, false)) || text != workflowControlFeedbackText(restored, false) {
		t.Fatal("recovery changed the original decision source")
	}
	for range 2 {
		streams := reviewPresentedSourceCaller(t, restored.Run, append(workflowReviewFeedbackSources(restored.Run), source), text)
		if err := requireWorkflowControlFeedback(streams, restored, false); err != nil {
			t.Fatal("original displayed package was requested again", err)
		}
	}
	decision, err := reopened.PrepareControl(facade.ControlInput{Ask: 1, Choice: "abort", Reason: "Keep confirmed requirements"})
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedSourceCaller(t, decision.Run, append(workflowReviewFeedbackSources(decision.Run), source), text)
	var required *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(streams, decision, false); !errors.As(err, &required) {
		t.Fatal("a package preview authorized a different selected operation", err)
	}
	if decision.Run.PendingAsks[0].Control != protocol.ControlRequestRequirementChange {
		t.Fatal("fixture lost original pending requirement Ask")
	}
}

func TestWorkflowPresentationRoutingDoesNotReadYieldedTranscript(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, candidate := reviewRequirementCandidate(t)
	body := workflowControlFeedbackText(candidate, false)
	for _, scenario := range []string{"linked wait", "repeated wait", "unlinked wait", "wrong cell", "message before wait output", "cropped output", "json string output"} {
		t.Run(scenario, func(t *testing.T) {
			streams := reviewPresentedRequirementCaller(t, candidate, body)
			path := filepath.Join(candidate.Run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-feedback-"+feedbackParent+".jsonl")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			var completed map[string]any
			if err := json.Unmarshal([]byte(lines[4]), &completed); err != nil {
				t.Fatal(err)
			}
			payload := completed["payload"].(map[string]any)
			payload["type"], payload["call_id"] = "function_call_output", "feedback-wait-call"
			if scenario == "cropped output" {
				outputs := payload["output"].([]any)
				block := outputs[0].(map[string]any)
				block["text"] = "Warning: truncated output\n" + block["text"].(string)
			}
			if scenario == "json string output" {
				payload["output"] = string(mustJSON(t, payload["output"]))
			}
			if scenario == "unlinked wait" {
				lines[3] = strings.Replace(lines[3], `"name":"exec"`, `"name":"unrelated_tool"`, 1)
			}
			cell := "54"
			if scenario == "wrong cell" {
				cell = "another-cell"
			}
			row := func(payload any) string {
				return string(mustJSON(t, map[string]any{"type": "response_item", "payload": payload}))
			}
			meta := map[string]string{"turn_id": "review-turn"}
			yielded := row(map[string]any{"type": "custom_tool_call_output", "call_id": "feedback-source-call", "output": "Script running with cell ID 54\nWall time 1.0 seconds\nOutput:\n", "internal_chat_message_metadata_passthrough": meta})
			wait := row(map[string]any{"type": "function_call", "call_id": "feedback-wait-call", "name": "wait", "arguments": string(mustJSON(t, map[string]string{"cell_id": cell})), "internal_chat_message_metadata_passthrough": meta})
			output := string(mustJSON(t, completed))
			facts := append([]string(nil), lines[:4]...)
			facts = append(facts, yielded, wait)
			if scenario == "repeated wait" {
				facts = append(facts, row(map[string]any{"type": "function_call_output", "call_id": "feedback-wait-call", "output": "Script running with cell ID 54\n", "internal_chat_message_metadata_passthrough": meta}))
				payload["call_id"] = "feedback-wait-complete"
				output = string(mustJSON(t, completed))
				facts = append(facts, row(map[string]any{"type": "function_call", "call_id": "feedback-wait-complete", "name": "functions.wait", "arguments": string(mustJSON(t, map[string]string{"cell_id": cell})), "internal_chat_message_metadata_passthrough": meta}))
			}
			if scenario == "message before wait output" {
				facts = append(facts, lines[5], output)
			} else {
				facts = append(facts, output, lines[5])
			}
			facts = append(facts, lines[6])
			mustWriteCLI(t, path, strings.Join(facts, "\n")+"\n")
			err = requireWorkflowControlFeedback(streams, candidate, false)
			if err != nil {
				t.Fatal("presentation routing depended on the yielded transcript", err)
			}
		})
	}
}
