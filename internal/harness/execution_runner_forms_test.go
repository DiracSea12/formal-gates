package harness_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"formal-gates/internal/jsondoc"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/testservice"
)

func TestPublicDriveRelaysAndSettlesOriginalRunnerForms(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	application, _, _, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer-form", host.Codex)
	runDir := filepath.Join(root, app.EngineNamespace, "native-execution")
	var start app.StartRequest
	readExecutionJSON(t, filepath.Join(runDir, "request.json"), &start)
	var registry installation.RegistryDocument
	readExecutionJSON(t, start.AdmissionRegistryPath, &registry)
	launcher := registry.Records[0].LauncherPath

	answers := map[string]string{"label": "  Original label  ", "note": "  原备注🙂\n保留  "}
	requests := []string{"label", "note"}
	first := driveRunnerForms(t, application, controller.Caller, launcher, requests, answers)
	if first.RunID != start.RunID || first.Next.Kind != "OPERATOR" || len(first.Work) != 1 || first.Work[0].Kind != app.WorkVerify {
		t.Fatalf("public drive lost the review successor: %+v %+v", first.Next, first.Work)
	}
	statePath := filepath.Join(runDir, "state.json")
	originalState, err := atomicfile.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ Content workflow.State }
	if err := json.Unmarshal(originalState, &state); err != nil {
		t.Fatal(err)
	}
	var receipt workflow.WorkerResult
	for _, result := range state.Content.Results {
		if result.Review != nil {
			if receipt.Review != nil {
				t.Fatal("the original review was accepted more than once")
			}
			receipt = result
		}
	}
	attempt, execution, err := state.Content.Execution(receipt.Execution)
	if err != nil || len(attempt.Executions) != 1 || execution.Parent != "" || execution.Termination() == nil ||
		execution.Termination().Cause != workflow.ExecutionCompleted || receipt.Outcome != workflow.OutcomePass || len(state.Content.StagedResults) != 0 {
		t.Fatalf("original cross-platform execution was not settled: %+v %+v %v", receipt, execution, err)
	}
	archiveExecutionEvidence(t, root, execution.Directory)
	var native struct{ Provider, Prompt string }
	readExecutionJSON(t, filepath.Join(execution.Directory, "native-request.json"), &native)
	var identity struct{ Identity string }
	readExecutionJSON(t, filepath.Join(execution.Directory, "identity.json"), &identity)
	answerText := fmt.Sprintf("Original input %x\n%s\n%s", sha256.Sum256([]byte(native.Prompt)), answers["label"], answers["note"])
	if native.Provider != host.Devin || identity.Identity == "" || receipt.Review.Message != answerText {
		t.Fatalf("accepted semantic result lost the original prompt or answers: %+v", receipt.Review)
	}
	var pending []map[string]any
	pendingPath := filepath.Join(execution.Directory, "interaction-pending.json")
	readExecutionJSON(t, pendingPath, &pending)
	if len(pending) != len(requests) || pending[0]["connection"] == nil || pending[0]["connection"] != pending[1]["connection"] {
		t.Fatalf("answers left their original runner connection: %+v", pending)
	}
	for i, field := range requests {
		record := pending[i]
		id := identity.Identity + "-" + field
		if record["method"] != "elicitation/create" || record["sessionId"] != identity.Identity || record["toolCallId"] != id+"-tool" ||
			record["request_id"] != id || record["status"] != "delivered" {
			t.Fatalf("original delivered request differs: %+v", record)
		}
		path, err := proofcodec.NativeConsumedAnswerPath(execution.Directory, record)
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		readExecutionJSON(t, path, &reply)
		digest, err := proofcodec.NativeAnswerDigest(reply)
		if err != nil || reply["request_id"] != id || reply["connection"] != record["connection"] || reply["option"] != "accept" ||
			!jsondoc.ValuesEqual(reply["answers"], map[string]any{field: answers[field]}) || digest != record["actualAnswerDigest"] {
			t.Fatalf("answer receipt differs from original request %s: %+v %v", id, reply, err)
		}
		t.Logf("original request=%s connection=%v answer=%q receipt=%s", id, record["connection"], answers[field], digest)
	}
	transcriptPath := filepath.Join(execution.Directory, "native-events.jsonl")
	originalTranscript, err := atomicfile.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	second := driveRunnerForms(t, application, controller.Caller, launcher, nil, nil)
	reopened, err := atomicfile.ReadFile(statePath)
	if err != nil || !bytes.Equal(originalState, reopened) || second.RunID != first.RunID || second.Revision != first.Revision ||
		second.Next != first.Next || !slices.Equal(second.Work, first.Work) {
		t.Fatalf("reopened public drive repeated or changed the original work: %+v %v", second.Next, err)
	}
	if transcript, err := atomicfile.ReadFile(transcriptPath); err != nil || !bytes.Equal(originalTranscript, transcript) {
		t.Fatalf("reopened public drive changed the original native transcript: %v", err)
	}
	t.Logf("original execution=%s native=%s successor=%s", execution.ID, identity.Identity, second.Work[0].Item)
}

type runnerDriveRun struct {
	RunID    string
	Revision uint64
	Next     struct{ Kind string }
	Work     []driveWork `json:"-"`
}

// driveWork is one work item a conversation reads in a drive reply. Text is
// the passage it forwards to the user.
type driveWork struct{ Kind, Item, Text string }

var driveWorkText = regexp.MustCompile(`(?s)工作项 ([A-Z]+)：.*?\nitem = (\S+)(?:\n----- 正文开始 -----\n(.*?)\n----- 正文结束 -----)?`)

// readDriveReply reads a drive result as the conversation does.
func readDriveReply(t *testing.T, result json.RawMessage) (string, []driveWork) {
	t.Helper()
	var reply struct {
		IsError bool
		Content []struct{ Text string }
	}
	if err := json.Unmarshal(result, &reply); err != nil || reply.IsError || len(reply.Content) != 1 {
		t.Fatalf("public drive response differs: response=%s %v", result, err)
	}
	var work []driveWork
	for _, item := range driveWorkText.FindAllStringSubmatch(reply.Content[0].Text, -1) {
		work = append(work, driveWork{item[1], item[2], item[3]})
	}
	return reply.Content[0].Text, work
}

func driveRunnerForms(t *testing.T, application *app.Application, controller host.Call, launcher string, questions []string, answers map[string]string) runnerDriveRun {
	t.Helper()
	root := application.Root()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, launcher, "workflow", "serve", "--root", root)
	command.Dir, command.Stderr = root, os.Stderr
	service, input, output, err := testservice.StartPiped(t, command)
	if err != nil {
		t.Fatal(err)
	}
	encoder, decoder := json.NewEncoder(input), json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	type frame struct {
		ID     json.RawMessage
		Method string
		Params struct {
			Mode, Message   string
			RequestedSchema map[string]any
		}
		Result, Error json.RawMessage
	}
	receive := func() frame {
		t.Helper()
		var value frame
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("read public runner response: %v (context %v)", err, ctx.Err())
		}
		if len(value.Error) != 0 {
			t.Fatalf("public runner response error: %s", value.Error)
		}
		return value
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2024-11-05", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}},
	}})
	if reply := receive(); string(reply.ID) != "1" || len(reply.Result) == 0 {
		t.Fatalf("public initialize did not respond: %+v", reply)
	}
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	var arguments map[string]any
	id := 1
	drive := func(item string) {
		id++
		arguments = map[string]any{"root": root}
		if item == "" {
			arguments["run"] = 1
		} else {
			arguments["reply"] = map[string]string{"item": item}
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
			"name": "drive", "arguments": arguments, "_meta": map[string]any{
				"x-codex-turn-metadata": map[string]any{"thread_id": controller.Session, "turn_id": controller.Turn},
			},
		}})
	}
	display := func(task driveWork, result json.RawMessage) {
		t.Helper()
		if owner, kind, err := app.WorkIdentity(task.Item); err != nil || owner != application.RunID() || kind != app.WorkShow {
			t.Fatal("display changed the original run", task.Item, err)
		}
		recordRunnerDisplay(t, application, controller, arguments, result, task.Text)
		drive(task.Item)
	}
	shown, answered := "", ""
	detached := false
	drive("")
	for {
		if detached && len(questions) == 0 {
			waitForRunnerReview(t, ctx, application)
			detached = false
			drive("")
		}
		reply := receive()
		switch reply.Method {
		case "ping":
			send(map[string]any{"jsonrpc": "2.0", "id": reply.ID, "result": map[string]any{}})
		case "elicitation/create":
			if len(questions) == 0 {
				t.Fatalf("unexpected original host form: %+v", reply.Params)
			}
			field := questions[0]
			want := map[string]any{"type": "object", "properties": map[string]any{
				field: map[string]any{"type": "string", "title": field},
			}, "required": []any{field}}
			if reply.Params.Mode != "form" || reply.Params.Message != "执行者提问\n\n题面与选项说明见对话，请在此作答。" || shown != field || !jsondoc.ValuesEqual(reply.Params.RequestedSchema, want) {
				t.Fatalf("original %s form changed: %+v", field, reply.Params)
			}
			send(map[string]any{"jsonrpc": "2.0", "id": reply.ID, "result": map[string]any{
				"action": "accept", "content": map[string]string{field: answers[field]},
			}})
			t.Logf("control form id=%s original %s accepted", reply.ID, field)
			questions, shown, answered = questions[1:], "", field
		case "":
			if string(reply.ID) != strconv.Itoa(id) {
				t.Fatalf("response %s answers another call than %d", reply.ID, id)
			}
			text, work := readDriveReply(t, reply.Result)
			if answered != "" {
				given := "Original " + answered + "\n" + answers[answered]
				handed := slices.IndexFunc(work, func(item driveWork) bool { return item.Kind == app.WorkShow && item.Text == given })
				if handed < 0 {
					t.Fatalf("the user's %s answer was not handed back: %s", answered, text)
				}
				answered = ""
				display(work[handed], reply.Result)
				continue
			}
			if len(questions) != 0 && len(work) != 0 && work[0].Kind == app.WorkShow {
				if shown != "" || !strings.Contains(work[0].Text, "Original "+questions[0]) {
					t.Fatalf("the conversation body lost the original %s question: %s", questions[0], text)
				}
				shown = questions[0]
				display(work[0], reply.Result)
				continue
			}
			if len(work) == 0 {
				if detached = len(questions) == 0; !detached {
					time.Sleep(100 * time.Millisecond)
					drive("")
				}
				continue
			}
			if len(questions) != 0 {
				t.Fatalf("public drive reached %s before the original forms %v", text, questions)
			}
			if err := input.Close(); err != nil {
				t.Fatal(err)
			}
			if err := service.Join(); err != nil {
				t.Fatal(err)
			}
			current, err := application.Show()
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(current)
			if err != nil {
				t.Fatal(err)
			}
			run := runnerDriveRun{Work: work}
			if err := json.Unmarshal(body, &run); err != nil {
				t.Fatal(err)
			}
			return run
		default:
			t.Fatalf("unexpected public runner method: %s", reply.Method)
		}
	}
}

// recordRunnerDisplay writes the controller's own record of the drive that
// prepared body and of the message that showed it to the user.
func recordRunnerDisplay(t *testing.T, application *app.Application, controller host.Call, arguments, result any, body string) {
	t.Helper()
	run, err := application.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := harness.NativeConfigRoot(controller.Provider, run.Settings.Values)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*-"+controller.Session+".jsonl"))
	if err != nil || len(paths) != 1 {
		t.Fatal("the controller has no single rollout", paths, err)
	}
	file, err := os.OpenFile(paths[0], os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, item := range []map[string]any{
		{"type": "McpToolCall", "id": "drive", "server": "formal-gates", "tool": "drive", "status": "completed", "arguments": arguments, "result": result},
		{"type": "AgentMessage", "id": "visible", "phase": "final_answer", "delivery": "async", "content": []map[string]any{{"type": "Text", "text": body}}},
	} {
		if err := json.NewEncoder(file).Encode(map[string]any{"type": "event_msg", "payload": map[string]any{
			"type": "item_completed", "thread_id": controller.Session, "turn_id": controller.Turn, "item": item,
		}}); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForRunnerReview(t *testing.T, ctx context.Context, application *app.Application) {
	t.Helper()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		view, err := application.Show()
		if err != nil {
			t.Fatal(err)
		}
		if len(view.ReviewVerifications) != 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("original runner review was not accepted: %+v %v", view.Next, ctx.Err())
		case <-ticker.C:
		}
	}
}
