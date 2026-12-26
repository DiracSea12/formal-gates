package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func nativeCommandPermissionFixture(t *testing.T, provider, handler string, readOnly bool) (*answerReceiptFixture, func(*nativeClient, any) error) {
	t.Helper()
	f := newAnswerReceiptFixture(t, provider)
	material := filepath.Join(f.job, "material.json")
	if err := writeAtomicJSON(material, worker.Material{Input: workflow.WorkerInput{Handler: handler}}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(f.job, "native-request.json"), map[string]any{
		"provider": provider, "read_only": readOnly,
		"engine": map[string]any{"workerMaterial": map[string]any{"path": material}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(f.job, "identity.json"), map[string]any{"identity": "original-session"}); err != nil {
		t.Fatal(err)
	}
	if provider == "claude" {
		f.client.hooks = claudeStreamHooks(nil)
		return f, claudeHoldPermission
	}
	f.client.hooks = workbuddyStreamHooks(nil)
	return f, workbuddyHoldInteraction
}

func TestNativeCommandPermissionUsesIssuedRole(t *testing.T) {
	for _, provider := range []string{"workbuddy", "claude"} {
		for _, role := range []struct {
			name, handler     string
			readOnly, allowed bool
		}{
			{"developer-preparation", definition.HandlerDevelopmentBatch, true, true},
			{"developer-editing", definition.HandlerDevelopmentBatch, false, true},
			{"repair", definition.HandlerRepair, true, true},
			{"merge", definition.HandlerMergeResolve, false, true},
			{"review", definition.HandlerReviewWorker, false, false},
			{"gate", definition.HandlerGate, false, false},
			{"qa-design", definition.HandlerQADesign, false, false},
		} {
			t.Run(provider+"/"+role.name, func(t *testing.T) {
				f, hold := nativeCommandPermissionFixture(t, provider, role.handler, role.readOnly)
				input := map[string]any{"command": "pwd", "description": "Read working directory"}
				err := hold(f.client, map[string]any{"type": "control_request", "request_id": "original-permission", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "original-tool", "input": input,
				}})
				if !role.allowed {
					if !reflect.DeepEqual(nativeToolArguments(map[string]any{"read_only": role.readOnly, "engine": map[string]any{"workerMaterial": map[string]any{"path": filepath.Join(f.job, "material.json")}}}), []string{"--tools", "AskUserQuestion"}) {
						t.Fatal("non-command duty enabled ordinary native tools")
					}
					if err == nil || !strings.Contains(err.Error(), "INTERACTION_UNAVAILABLE") {
						t.Fatal("non-command duty admitted an ordinary tool", err)
					}
					records, readErr := readNativePendings(f.job)
					if readErr != nil || len(records) != 0 || f.sent.Len() != 0 {
						t.Fatal("non-command duty published a request or answer", records, readErr)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				original := readTestFile(t, nativePendingPath(f.job))
				for _, permission := range []func(any) error{nil, func(value any) error {
					candidate := value.(NativeAnswerCandidate)
					if candidate.Pending["request_id"] != "original-permission" || candidate.Pending["tool_use_id"] != "original-tool" || !reflect.DeepEqual(candidate.Pending["input"], input) {
						t.Fatal("ordinary permission changed its original input", candidate)
					}
					return errors.New("original host refused")
				}} {
					changed, err := RelayNativeInteractions(f.run, "original-host", permission, func(any) error {
						t.Fatal("ordinary permission became a business form")
						return nil
					}, nil)
					if changed || err == nil || original != readTestFile(t, nativePendingPath(f.job)) || f.client.deliverOneAnswer() || f.sent.Len() != 0 {
						t.Fatal("missing or refusing host changed original pending", changed, err)
					}
					if permission == nil && !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
						t.Fatal("missing permission channel lost its boundary", err)
					}
				}
				if _, err := os.Stat(nativeAnswerPath(f.job)); !os.IsNotExist(err) {
					t.Fatal("permission was answered without its host", err)
				}
			})
		}
	}
}

func TestClaudeUnmappedUserInteractionCannotBecomePermission(t *testing.T) {
	f, hold := nativeCommandPermissionFixture(t, "claude", definition.HandlerDevelopmentBatch, false)
	err := hold(f.client, map[string]any{"type": "control_request", "request_id": "original-request", "request": map[string]any{
		"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "original-tool", "requires_user_interaction": true, "input": map[string]any{"command": "pwd"},
	}})
	if err == nil || !strings.Contains(err.Error(), "original user interaction requires its native input contract") {
		t.Fatal("an unmapped explicit user interaction became an ordinary permission", err)
	}
	records, err := readNativePendings(f.job)
	if err != nil || len(records) != 0 || f.sent.Len() != 0 {
		t.Fatal("an unmapped explicit user interaction published permission or response", records, err)
	}
}

func TestNativeCommandPermissionRejectsUnrelatedMCP(t *testing.T) {
	for _, provider := range []string{"workbuddy", "claude"} {
		for _, tool := range []string{"mcp__other__workspace", "mcp__other__submit_semantics", "mcp__gatetasks__unknown", "mcp__formal-gates__workspace", "mcp_list_tools", ""} {
			t.Run(provider+"/"+tool, func(t *testing.T) {
				f, hold := nativeCommandPermissionFixture(t, provider, definition.HandlerDevelopmentBatch, false)
				err := hold(f.client, map[string]any{"type": "control_request", "request_id": "original-permission", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": tool, "tool_use_id": "original-tool", "input": map[string]any{},
				}})
				if err == nil || !strings.Contains(err.Error(), "INTERACTION_UNAVAILABLE") {
					t.Fatal("command eligibility admitted an unrelated MCP tool", tool, err)
				}
				records, err := readNativePendings(f.job)
				if err != nil || len(records) != 0 || f.sent.Len() != 0 {
					t.Fatal("unrelated MCP tool published a permission or answer", records, err)
				}
			})
		}
	}
}

func TestNativeCommandPermissionRejectsReadForReview(t *testing.T) {
	for _, provider := range []string{"workbuddy", "claude"} {
		for _, handler := range []string{definition.HandlerReviewWorker, definition.HandlerGate} {
			t.Run(provider+"/"+handler, func(t *testing.T) {
				f, hold := nativeCommandPermissionFixture(t, provider, handler, false)
				err := hold(f.client, map[string]any{"type": "control_request", "request_id": "original-request", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Read", "tool_use_id": "original-tool", "input": map[string]any{"file_path": "guide.csv"},
				}})
				if err == nil || !strings.Contains(err.Error(), "INTERACTION_UNAVAILABLE") {
					t.Fatal("a non-command duty admitted an ordinary Read", err)
				}
				records, err := readNativePendings(f.job)
				if err != nil || len(records) != 0 || f.sent.Len() != 0 {
					t.Fatal("ordinary Read published permission or answer", records, err)
				}
			})
		}
	}
}

func TestNativeCommandPermissionRelaysOriginalOperation(t *testing.T) {
	for _, provider := range []string{"workbuddy", "claude"} {
		t.Run(provider, func(t *testing.T) {
			f, hold := nativeCommandPermissionFixture(t, provider, definition.HandlerDevelopmentBatch, true)
			input := map[string]any{"command": "pwd", "description": "Read working directory"}
			frame := map[string]any{"type": "control_request", "request_id": "original-request", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "original-tool", "input": input,
			}}
			for range 2 {
				if err := hold(f.client, frame); err != nil {
					t.Fatal(err)
				}
			}
			records, err := readNativePendings(f.job)
			if err != nil || len(records) != 1 || f.sent.Len() != 0 {
				t.Fatal("repeated request duplicated a pending or answered without its host", records, err)
			}
			calls := 0
			changed, err := RelayNativeInteractions(f.run, "original-host-permission", func(value any) error {
				calls++
				candidate := value.(NativeAnswerCandidate)
				if candidate.Pending["request_id"] != "original-request" || candidate.Pending["tool_use_id"] != "original-tool" || candidate.Pending["tool_name"] != "Bash" || !reflect.DeepEqual(candidate.Pending["input"], input) || candidate.Selection.Choice != 1 {
					t.Fatal("host permission lost the original operation", candidate)
				}
				return nil
			}, func(any) error {
				t.Fatal("ordinary permission became a business question")
				return nil
			}, nil)
			if err != nil || !changed || calls != 1 || !f.client.deliverOneAnswer() {
				t.Fatal("original host permission was not delivered", changed, calls, err)
			}
			var response any
			if err := json.Unmarshal(f.sent.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			reply := map[string]any{"allowed": true}
			if provider == "claude" {
				reply = map[string]any{"behavior": "allow", "updatedInput": input}
			}
			want := map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": "original-request", "response": reply}}
			if !reflect.DeepEqual(response, want) || f.client.deliverOneAnswer() {
				t.Fatal("original operation response changed or was delivered twice", response)
			}
			if changed, err := RelayNativeInteractions(f.run, "original-host-permission", func(any) error {
				t.Fatal("answered permission was shown again")
				return nil
			}, nil, nil); err != nil || changed {
				t.Fatal("answered permission was relayed again", changed, err)
			}
		})
	}
}

func TestClaudeManagedToolPermissionKeepsOriginalInput(t *testing.T) {
	for _, operation := range []struct {
		tool  string
		input map[string]any
	}{
		{"mcp__gatetasks__workspace", map[string]any{"action": "list", "path": "."}},
		{"mcp__gatetasks__submit_semantics", map[string]any{"summary": "Original source"}},
	} {
		t.Run(operation.tool, func(t *testing.T) {
			f, hold := nativeCommandPermissionFixture(t, "claude", definition.HandlerReviewWorker, true)
			if err := hold(f.client, map[string]any{"type": "control_request", "request_id": "original-request", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": operation.tool, "tool_use_id": "original-tool", "input": operation.input,
			}}); err != nil {
				t.Fatal(err)
			}
			changed, err := RelayNativeInteractions(f.run, "original-host-permission", func(value any) error {
				candidate := value.(NativeAnswerCandidate)
				if candidate.Pending["tool_name"] != operation.tool || !reflect.DeepEqual(candidate.Pending["input"], operation.input) {
					t.Fatal("managed operation lost original input", candidate)
				}
				return nil
			}, nil, nil)
			if err != nil || !changed || !f.client.deliverOneAnswer() {
				t.Fatal("managed operation did not reach its host", changed, err)
			}
			var response any
			if err := json.Unmarshal(f.sent.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			reply := jsondoc.Get(jsondoc.Get(response, "response"), "response")
			if jsondoc.Get(reply, "behavior") != "allow" || !reflect.DeepEqual(jsondoc.Get(reply, "updatedInput"), operation.input) || f.client.deliverOneAnswer() {
				t.Fatal("managed operation changed its original response", reply)
			}
		})
	}
}

func TestNativeCommandPermissionPreservesOriginalIdentity(t *testing.T) {
	for _, provider := range []string{"workbuddy", "claude"} {
		for _, missing := range []string{"request_id", "tool_use_id", "session_id"} {
			if provider != "claude" && missing == "session_id" {
				continue
			}
			t.Run(provider+"/"+missing, func(t *testing.T) {
				f, hold := nativeCommandPermissionFixture(t, provider, definition.HandlerDevelopmentBatch, true)
				request := map[string]any{"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "original-tool", "input": map[string]any{"command": "pwd"}}
				frame := map[string]any{"type": "control_request", "request_id": "original-request", "request": request}
				switch missing {
				case "request_id":
					delete(frame, missing)
				case "tool_use_id":
					delete(request, missing)
				case "session_id":
					if err := writeAtomicJSON(filepath.Join(f.job, "identity.json"), map[string]any{}); err != nil {
						t.Fatal(err)
					}
				}
				err := hold(f.client, frame)
				var binding *bindingError
				if !errors.As(err, &binding) {
					t.Fatal("missing original identity reached pending", err)
				}
				records, err := readNativePendings(f.job)
				if err != nil || len(records) != 0 || f.sent.Len() != 0 {
					t.Fatal("unbound request published an answer", records, err)
				}
			})
		}
	}
}

// Closing the form keeps the question pending; native_claude_questions_test.go owns that path.
func TestClaudeQuestionUsesOriginalFormAndResponse(t *testing.T) {
	for _, action := range []string{"accept", "decline"} {
		t.Run(action, func(t *testing.T) {
			f, hold := nativeCommandPermissionFixture(t, "claude", definition.HandlerReviewWorker, true)
			input := map[string]any{"questions": []any{map[string]any{"question": "Original choice?", "options": []any{map[string]any{"label": "First"}, map[string]any{"label": "Second"}}}}, "metadata": map[string]any{"source": "original-source"}, "annotations": map[string]any{"original": true}}
			metadata := map[string]any{"traceparent": "original-trace"}
			frame := map[string]any{"type": "control_request", "request_id": "original-question", "_meta": metadata, "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool", "agent_id": "original-agent", "requires_user_interaction": true, "input": input,
			}}
			if err := hold(f.client, frame); err != nil {
				t.Fatal(err)
			}
			calls := 0
			changed, err := RelayNativeInteractions(f.run, "original-host", func(any) error {
				t.Fatal("business question became ordinary permission")
				return nil
			}, func(value any) error {
				calls++
				form := value.(*mcp.Form)
				if form.Message != "Original choice?" {
					t.Fatal("question changed", form.Message)
				}
				return answerForm(t, form, json.RawMessage(`{"action":"`+action+`","content":{"choice":"2","choice-text":"  original note\n  "}}`))
			}, nil)
			if err != nil || !changed || calls != 1 || !f.client.deliverOneAnswer() {
				t.Fatal(changed, calls, err)
			}
			records, err := readNativePendings(f.job)
			if err != nil || len(records) != 1 {
				t.Fatal(records, err)
			}
			pending := jsondoc.Object(records[0])
			if pending["session_id"] != "original-session" || pending["agent_id"] != "original-agent" || !reflect.DeepEqual(pending["_meta"], metadata) || !reflect.DeepEqual(pending["input"], input) {
				t.Fatal("original question context changed", pending)
			}
			var response any
			if err := json.Unmarshal(f.sent.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if jsondoc.Get(response, "type") != "control_response" || jsondoc.Get(jsondoc.Get(response, "response"), "request_id") != "original-question" || jsondoc.Get(jsondoc.Get(response, "response"), "subtype") != "success" {
				t.Fatal("original question envelope changed", response)
			}
			reply := jsondoc.Get(jsondoc.Get(response, "response"), "response")
			if action == "accept" {
				want := map[string]any{"questions": input["questions"], "metadata": input["metadata"], "annotations": input["annotations"], "answers": map[string]any{"Original choice?": "Second,   original note\n  "}}
				if jsondoc.Get(reply, "behavior") != "allow" || !reflect.DeepEqual(jsondoc.Get(reply, "updatedInput"), want) {
					t.Fatal("original answers/input changed", reply)
				}
			} else if jsondoc.Get(reply, "behavior") != "deny" || jsondoc.Get(reply, "updatedInput") != nil || jsondoc.Get(reply, "interrupt") == true {
				t.Fatal("original question action changed", reply)
			}
			if f.client.deliverOneAnswer() {
				t.Fatal("question answer was sent twice")
			}
		})
	}
}
