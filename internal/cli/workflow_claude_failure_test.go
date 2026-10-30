package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// Native failures use the original reservation and real input/turn facts,
// including when the child failed before its first managed tool call.
func TestClaudeConsumerAdmitsNativeFailure(t *testing.T) {
	for _, reason := range []string{"error", "refusal"} {
		for _, submitted := range []bool{false, true} {
			for _, entry := range []string{"drive", "observe", "callback"} {
				name := reason + "/" + entry
				if submitted {
					name += "/submitted"
				}
				t.Run(name, func(t *testing.T) {
					f, root, streams := claudeConsumer(t)
					first, err := consumeWorkflow(streams, f, root, "native-consumer")
					if err != nil || len(first.HostWorkers) != 1 {
						t.Fatal(first, err)
					}
					var issued workflowHostWorker
					for _, candidate := range first.HostWorkers {
						issued = candidate
					}
					input := facade.HostWorkerDispatchPrompt(issued.Material, "")
					write := func(path string, rows ...any) {
						t.Helper()
						var body []byte
						for _, row := range rows {
							line, err := json.Marshal(row)
							if err != nil {
								t.Fatal(err)
							}
							body = append(append(body, line...), '\n')
						}
						mustWriteCLI(t, path, string(body))
					}
					nativeHome := first.Run.Settings.Values.Native["claudeConfigRoot"]
					write(filepath.Join(nativeHome, "projects", "workspace", "native-parent", "subagents", "agent-native-child.jsonl"),
						map[string]any{"type": "user", "uuid": "input", "sessionId": "native-parent", "agentId": "native-child", "isSidechain": true, "cwd": root, "message": map[string]any{"content": input}},
						map[string]any{"type": "api-request", "id": "request", "sessionId": "native-parent", "agentId": "native-child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
					events := []any{
						map[string]any{"type": "session.append", "event": map[string]any{"uuid": "input", "agentId": "native-child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}},
						map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "turn", "agentId": "native-child", "index": 0, "model": "claude-opus-model", "effort": "max"}},
					}
					eventPath := filepath.Join(issued.directory, "native-events.jsonl")
					write(eventPath, events...)
					if submitted {
						if _, err := f.ClaimHostWorker(issued.Material, "", "native-child", nativeHome, ""); err != nil {
							t.Fatal(err)
						}
						if _, err := harness.InvokeHostWorkerTool(issued.directory, "submit", "native-child", json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: facade.AdmitExecution}); err != nil {
							t.Fatal(err)
						}
					}
					terminal := map[string]any{"turnId": "turn", "agentId": "native-child", "reason": reason, "isAborted": false}
					if reason == "refusal" {
						terminal["refusal"] = map[string]any{"category": "policy", "explanation": "Original native refusal"}
					}
					events = append(events, map[string]any{"type": "turn.complete", "event": terminal})
					write(eventPath, events...)
					f, err = facade.Open(root, "native-consumer")
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					streams.Context = ctx
					switch entry {
					case "observe":
						if projection, err := f.ProjectHostWorker(issued.Material, ""); err != nil || projection.Identity != "native-child" || projection.State != "failed" {
							t.Fatal("original recovery did not locate the terminal child", projection, err)
						}
						response, err := callWorkflowWorker(workflowWorkerInput{Material: issued.Material.Path, Operation: "observe"}, streams)
						if err != nil || response.(map[string]any)["state"] != "failed" || response.(map[string]any)["accepted"] != true {
							t.Fatal("original observer did not admit failure", response, err)
						}
					case "callback":
						streams.nativeChild = func(_ context.Context, value any) (json.RawMessage, error) {
							request := value.(map[string]any)
							if request["operation"] != "start" || request["directory"] != issued.directory || request["prompt"] != input || request["reference"].(host.Invocation).Parent != "native-parent" {
								t.Fatal("native callback changed original invocation", request)
							}
							return json.RawMessage(`{}`), nil
						}
						if err := executeWorkflowHostWorker(ctx, ctx, streams, f, issued); err != nil {
							t.Fatal("native callback lost original failure", err)
						}
					}
					view, err := consumeWorkflow(streams, f, root, "native-consumer")
					if err != nil || len(view.Run.RecoveryRecords) != 1 || len(view.Run.ReviewVerifications) != 0 {
						t.Fatalf("terminal failure was not admitted: boundary=%s workers=%v recovery=%v review=%v err=%v", view.Boundary, view.HostWorkers, view.Run.RecoveryRecords, view.Run.ReviewVerifications, err)
					}
					failure := view.Run.RecoveryRecords[0]
					class := authoring.FailureTransientEngine
					if reason == "refusal" {
						class = authoring.FailureUserActionRequired
						if len(view.HostWorkers) != 0 || len(view.Run.PendingAsks) == 0 {
							t.Fatal("refusal lost its original user recovery boundary", view)
						}
					} else {
						if len(view.HostWorkers) != 1 {
							t.Fatal("transient failure did not release its finite retry", view)
						}
						for _, retry := range view.HostWorkers {
							if retry.Material.ActionID == issued.Material.ActionID || retry.Material.AttemptID == issued.Material.AttemptID || retry.Identity != "" || retry.Native["operation"] != "start" {
								t.Fatal("retry reused the failed original execution", retry)
							}
						}
					}
					if failure.ActionID != issued.Material.ActionID || failure.AttemptID != issued.Material.AttemptID || failure.Class != class || !strings.Contains(failure.InterruptionReason, reason) {
						t.Fatal("failure lost original identity, cause or classification", failure)
					}
					if reason == "refusal" && !strings.Contains(failure.InterruptionReason, "Original native refusal") {
						t.Fatal("failure lost original refusal explanation", failure)
					}
					before, err := os.ReadFile(filepath.Join(issued.directory, "native-request.json"))
					if err != nil {
						t.Fatal(err)
					}
					f, err = facade.Open(root, "native-consumer")
					if err != nil {
						t.Fatal(err)
					}
					for range 2 {
						ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
						streams.Context = ctx
						repeated, err := consumeWorkflow(streams, f, root, "native-consumer")
						cancel()
						if reason == "error" {
							if !errors.Is(err, context.DeadlineExceeded) || repeated.Boundary != "INTERRUPTED" {
								t.Fatal("retry reservation was redispatched instead of observed", repeated, err)
							}
						} else if err != nil {
							t.Fatal(err)
						}
						if len(repeated.HostWorkers) != 0 || !reflect.DeepEqual(repeated.Run.RecoveryRecords, view.Run.RecoveryRecords) {
							t.Fatal("reopen or repeated drive changed the admitted failure", repeated, err)
						}
					}
					after, err := os.ReadFile(filepath.Join(issued.directory, "native-request.json"))
					if err != nil || string(before) != string(after) {
						t.Fatal("repeated failure replaced its original reservation", err)
					}
				})
			}
		}
	}
}
