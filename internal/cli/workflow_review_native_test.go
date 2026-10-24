package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
)

// The real workflow MCP server and original facade own protocol and state;
// this host peer supplies only the original elicitation response.
func nativeReviewCall(t *testing.T, root, name string, arguments map[string]any, capability bool, reply func(map[string]any) map[string]any) (map[string]any, int) {
	t.Helper()
	input, hostWriter := io.Pipe()
	hostReader, output := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	defer input.Close()
	defer hostWriter.Close()
	defer hostReader.Close()
	defer output.Close()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code := Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Context: ctx, Stdin: input, Stdout: output, Stderr: &stderr})
		output.Close()
		done <- code
	}()
	encoder, decoder := json.NewEncoder(hostWriter), json.NewDecoder(hostReader)
	capabilities := map[string]any{}
	if capability {
		capabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}}); err != nil {
		t.Fatal(err)
	}
	forms := 0
	var result map[string]any
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("wrong original tool response", frame)
			}
			result = frame["result"].(map[string]any)
			break
		}
		if frame["method"] != "elicitation/create" || !capability {
			t.Fatal("unexpected host request", frame)
		}
		forms++
		params := frame["params"].(map[string]any)
		message := params["message"].(string)
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		if params["mode"] != "form" || utf8.RuneCountInString(message) > 800 || strings.Count(message, "\n")+1 > 12 || !strings.Contains(message, "Original terminal review suggestion") || !reflect.DeepEqual(schema["required"], []any{"choice"}) || len(properties) != 2 {
			t.Fatal("not a bounded semantic native form", params)
		}
		for _, property := range properties {
			if _, exists := property.(map[string]any)["default"]; exists {
				t.Fatal("native review preselected an answer")
			}
		}
		response := reply(params)
		if err := encoder.Encode(map[string]any{"id": frame["id"], "result": response}); err != nil {
			t.Fatal(err)
		}
	}
	hostWriter.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatal("native server failed", code, stderr.String())
	}
	return result, forms
}

func TestNativeReviewFactAcceptanceUsesActualDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"CONFIRM", "DISMISS", "DEFER"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original, verification := terminalReviewSourceFixture(t, false, true)
			position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
			if err != nil {
				t.Fatal(err)
			}
			var bound facade.ReviewCandidateFace
			result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any {
				current, err := f.Show()
				if err != nil || len(current.ReviewVerifications) != 0 || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != protocol.ControlReviewFindingDecision || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
					t.Fatal("operator facts preselected user disposition", err)
				}
				bound = current.Review.Actions[0].Candidates[0]
				return map[string]any{"action": "accept", "content": map[string]any{"choice": choice, "reason": "Actual native host response"}}
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("native disposition not accepted", result, forms)
			}
			reopened, err := facade.Open(root, original.RunID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			before, after := bound, current.Review.Actions[0].Candidates[0]
			finding := after.Findings[0]
			if after.ResultDigest != before.ResultDigest || after.DispatchID != before.DispatchID || after.RequirementRevision != before.RequirementRevision || finding.Digest != before.Findings[0].Digest || !reflect.DeepEqual(before.Findings[0].Evidence, finding.Evidence) || finding.EffectiveDecision != choice || finding.DecisionReason != "Actual native host response" || finding.Revised || len(current.PendingAsks) != 0 {
				t.Fatal("actual content or original binding changed", finding)
			}
			text := fmt.Sprint(result["content"])
			if !strings.Contains(text, "Original terminal review conclusion") || !strings.Contains(text, "The consequence remains in the original report") {
				t.Fatal("complete original feedback lost", text)
			}
		})
	}
}

func TestNativeReviewDriveCancelsOnceAndResumesOriginalAsk(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, original, verification := terminalReviewSourceFixture(t, false, true)
	_, run, err := f.SubmitControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any { return map[string]any{"action": "cancel"} })
	current, err := f.Show()
	if err != nil || result["isError"] != true || forms != 1 || current.Revision != run.Revision || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) {
		t.Fatal("cancellation repeated or changed original Ask", result, forms, err)
	}
	result, forms = nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"choice": "DEFER", "reason": "Continue from the same original Ask"}}
	})
	current, err = f.Show()
	if err != nil || result["isError"] != false || forms != 1 || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DEFER" || current.Revision <= run.Revision+1 {
		t.Fatal("same native drive did not consume past disposition", forms, current.Next, err)
	}
	for _, ask := range current.PendingAsks {
		if ask.Control == protocol.ControlReviewFindingDecision || ask.RequestID == run.PendingAsks[0].RequestID {
			t.Fatal("consumer retained the disposed finding instead of the next actual boundary", ask)
		}
	}
	if !strings.Contains(fmt.Sprint(result["content"]), "Original terminal review conclusion") || current.RunID != original.RunID {
		t.Fatal("drive lost feedback or changed run")
	}
}

func TestNativeReviewAcceptsWithoutAnAdditionalComment(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, original, verification := terminalReviewSourceFixture(t, false, true)
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM"}}
	})
	current, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 {
		t.Fatal("acceptance incorrectly required a written comment", result, forms, err)
	}
	finding := current.Review.Actions[0].Candidates[0].Findings[0]
	if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != "Accepted without an additional comment." || finding.Revised || len(current.PendingAsks) != 0 {
		t.Fatal("program did not retain the actual acceptance without inventing a user comment", finding)
	}
}

func TestNativeReviewRejectsInvalidHostContentAndUnavailableCapability(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		name       string
		capability bool
		response   map[string]any
	}{
		{"empty permission acceptance", true, map[string]any{"action": "accept"}},
		{"empty form content", true, map[string]any{"action": "accept", "content": map[string]any{}}},
		{"missing rejection reason", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "DISMISS"}}},
		{"blank reason", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "DEFER", "reason": " \n "}}},
		{"unoffered choice", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "approve", "reason": "Host permission is not disposition"}}},
		{"extra field", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM", "reason": "Answer", "approved": true}}},
		{"decline", true, map[string]any{"action": "decline"}},
		{"no native form capability", false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, f, _, verification := terminalReviewSourceFixture(t, false, true)
			_, before, err := f.SubmitControl(verification)
			if err != nil {
				t.Fatal(err)
			}
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, test.capability, func(map[string]any) map[string]any { return test.response })
			after, err := f.Show()
			expectedForms := 1
			if !test.capability {
				expectedForms = 0
			}
			if err != nil || result["isError"] != true || forms != expectedForms || after.Revision != before.Revision || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
				t.Fatal("invalid host response bypassed original decision", result, forms, err)
			}
		})
	}
}

func TestNativeReviewRejectsStaleResponseAndEmptyPassDoesNotAsk(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	t.Run("concurrent disposition", func(t *testing.T) {
		root, f, _, verification := terminalReviewSourceFixture(t, false, true)
		if _, _, err := f.SubmitControl(verification); err != nil {
			t.Fatal(err)
		}
		var concurrent facade.Run
		result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "Another real user disposed this original finding"})
			if err != nil {
				t.Fatal(err)
			}
			_, concurrent, err = f.SubmitUserControl(candidate, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM", "reason": "This response is stale"}}
		})
		after, err := f.Show()
		if err != nil || result["isError"] != true || forms != 1 || after.Revision != concurrent.Revision || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
			t.Fatal("stale native response overwrote concurrent decision", result, err)
		}
	})
	t.Run("no findings", func(t *testing.T) {
		root, f, original, verification := terminalReviewSourceFixture(t, true, true)
		position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
		if err != nil {
			t.Fatal(err)
		}
		result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any { t.Fatal("empty PASS asked for confirmation"); return nil })
		current, err := f.Show()
		if err != nil || result["isError"] != false || forms != 0 || len(current.PendingAsks) != 0 || !strings.Contains(fmt.Sprint(result["content"]), "Original terminal review conclusion") {
			t.Fatal("empty PASS did not continue with full feedback", result, err)
		}
	})
}
