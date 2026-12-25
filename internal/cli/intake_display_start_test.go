package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// The conversation's own card opens the selection form after its call has
// returned. The choice given there starts the run for that conversation, and
// the conversation's next call finds the same run.
func TestSelectionFromADisplayedCardStartsTheConversationsRun(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	t.Run("codex desktop", func(t *testing.T) {
		root := t.TempDir()
		target := installConfirmationHost(t, root, host.Codex)
		home := t.TempDir()
		configureStartHomes(t, root, home, "")
		position := unselectedIntake(t, root)
		caller := startControllerCall()
		writeStartControllerRollout(t, filepath.Join(home, ".codex"), caller)
		request, read, send, finish := workflowConfirmationWire(t, root, target, map[string]any{
			"clientInfo": map[string]string{"name": "codex-mcp-client"}, "protocolVersion": "2025-11-25",
			"capabilities": map[string]any{
				"extensions":  map[string]any{"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []string{"text/html;profile=mcp-app"}}},
				"elicitation": map[string]any{"form": map[string]any{}},
			},
		})
		arguments := map[string]any{"intake": position, "configuration": "仅评审"}
		original := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
		request(2, "tools/call", map[string]any{"name": "select_intake", "arguments": arguments, "_meta": original})
		prepared := nativeConfirmationReply(t, read(), 2, false)
		receipt := prepared["_meta"].(map[string]any)[workflowConfirmationMetadata].(map[string]any)["receipt"].(string)
		request(3, "tools/call", map[string]any{"name": workflowConfirmationReceiptTool, "arguments": map[string]any{"receipt": receipt}, "_meta": map[string]any{"threadId": caller.Session}})
		acceptWireForm(t, read(), send)
		started := repliedRun(t, replyText(t, nativeConfirmationReply(t, read(), 3, false)))
		request(4, "tools/call", map[string]any{"name": "select_intake", "arguments": arguments, "_meta": original})
		repeated := repliedRun(t, replyText(t, nativeConfirmationReply(t, read(), 4, false)))
		finish()
		assertConversationRun(t, root, started, repeated, caller.Session)
	})
	t.Run("dsh", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "project")
		mustWriteCLI(t, filepath.Join(root, "seed.txt"), "seed\n")
		target := installConfirmationHost(t, root, "dsh")
		position := unselectedIntake(t, root)
		writeNativeConfirmationOwner(t, root)
		request, read, send, finish := workflowConfirmationWire(t, root, target, map[string]any{
			"protocolVersion": "2025-11-25", "capabilities": map[string]any{
				"elicitation":  map[string]any{"form": map[string]any{}},
				"experimental": map[string]any{harness.NativeConfirmationDisplay: map[string]any{"provider": host.DeepSeek, "version": 2}},
			},
		})
		call := func(id int, name string, args map[string]any) {
			request(id, "tools/call", nativeConfirmationCall(root, name, feedbackParent, args, id))
		}
		arguments := map[string]any{"root": root, "intake": position, "configuration": "仅评审"}
		call(2, "select_intake", arguments)
		message, receipt := nativeConfirmationDisplay(t, read(), "仅评审")
		send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
		nativeConfirmationReply(t, read(), 2, false)
		call(3, workflowConfirmationReceiptTool, map[string]any{"receipt": receipt})
		acceptWireForm(t, read(), send)
		started := repliedRun(t, replyText(t, nativeConfirmationReply(t, read(), 3, false)))
		call(4, "select_intake", arguments)
		repeated := repliedRun(t, replyText(t, nativeConfirmationReply(t, read(), 4, false)))
		finish()
		assertConversationRun(t, root, started, repeated, feedbackParent)
	})
}

func acceptWireForm(t *testing.T, frame map[string]any, send func(any)) {
	t.Helper()
	if frame["method"] != "elicitation/create" {
		t.Fatal("the displayed card did not open the selection form", frame)
	}
	send(map[string]any{"id": frame["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
}

func assertConversationRun(t *testing.T, root, started, repeated, session string) {
	t.Helper()
	runs, _, err := app.RunIDs(root, false)
	if err != nil || len(runs) != 1 || runs[0] != started || repeated != started {
		t.Fatal("one selection did not lead to one run", started, repeated, runs, err)
	}
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, started, "request.json"), &request); err != nil || request.IntakeSelection == nil || request.IntakeSelection.Configuration != "仅评审" {
		t.Fatal("the run lost the selected configuration", request.IntakeSelection, err)
	}
	var state struct {
		Content workflow.State `json:"content"`
	}
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, started, "state.json"))
	if err != nil || json.Unmarshal(body, &state) != nil || state.Content.OwnerSession != session {
		t.Fatal("the run belongs to another conversation", state.Content.OwnerSession, err)
	}
}
