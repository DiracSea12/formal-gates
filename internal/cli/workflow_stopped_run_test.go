package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// stoppedRunReason is why the run stopWorkflowRun stops cannot go on.
const stoppedRunReason = "unexpected end of JSON input"

// stopWorkflowRun leaves the run able to accept input but unable to advance.
func stopWorkflowRun(t *testing.T, root, runID string) {
	t.Helper()
	mustWriteCLI(t, filepath.Join(root, app.EngineNamespace, runID, "terminal-summary.intent.json"), "{")
}

// runningClaudeChild starts the consumer's first worker as a native Claude child.
func runningClaudeChild(t *testing.T) (*app.Application, string, IO, workflow.ExecutionOperation, host.Invocation) {
	t.Helper()
	f, root, streams := claudeConsumer(t)
	streams = connectNativeConsumer(t, streams)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	ref := nativeConsumerSource(t, op, "registered-child", "original-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	return f, root, streams, op, ref
}

func TestStoppedRunTellsTheConversationItsReasonOnce(t *testing.T) {
	f, root, streams, op, ref := runningClaudeChild(t)
	stopWorkflowRun(t, root, op.Ref.RunID)
	running := nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, "")
	first := nativeConsumerObserve(t, streams, root, op, running)
	if strings.Count(first.text, stoppedRunReason) != 1 || first.Binding == nil {
		t.Fatal("the worker's report lost its own answer or the run's reason", first.text, first.Binding)
	}
	for _, again := range []hostReply{nativeConsumerObserve(t, streams, root, op, running), claimWorkerOperations(t, streams, root, op.Ref.RunID)} {
		if again.text != "" || len(again.Runs) != 0 {
			t.Fatal("the same reason was told again", again.text, again.Runs)
		}
	}
	drive := streams
	drive.nativeTool = "drive"
	view, err := consumeWorkflow(drive, f, root, op.Ref.RunID)
	if err != nil {
		t.Fatal("the run's failure rejected the drive that asked for it", err)
	}
	if text := workflowConsumptionText(view); strings.Count(text, stoppedRunReason) != 1 {
		t.Fatal("the drive did not tell the run's reason once", text)
	}
}

func TestQuestionStillTellsWhyItsRunCannotGoOn(t *testing.T) {
	const run, question = "stopped-run", "是否终止流程？"
	shown := &workflowControlFeedbackRequired{feedback: question, sources: []map[string]string{{"requestId": "abort"}}}
	for name, failures := range map[string]map[string]error{"advancing": nil, "stopped": {run: errors.New(stoppedRunReason)}} {
		t.Run(name, func(t *testing.T) {
			blocked := map[string]string{run: shown.Error()}
			if failure := failures[run]; failure != nil {
				blocked[run] = failure.Error()
			}
			text := workflowConsumptionText(workflowConsumptionFrom(app.AdvanceResult{Run: app.Run{RunID: run, Blocked: blocked}, Blocked: blocked,
				InteractionErrors: map[string]error{run: shown}, Failures: failures}))
			if strings.Count(text, question) != 1 || strings.Count(text, stoppedRunReason) != len(failures) {
				t.Fatal("the question and the run's failure were not told once each", text)
			}
		})
	}
}

func TestShellDriveEndsUnsuccessfullyWhenTheRunIsStopped(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: "native-parent"}, []string{host.Claude})
	stopWorkflowRun(t, root, f.RunID())
	var stdout, stderr bytes.Buffer
	streams := testIO()
	streams.Stdout, streams.Stderr = &stdout, &stderr
	code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", f.RunID()}, streams)
	if code == 0 || strings.Count(stdout.String()+stderr.String(), stoppedRunReason) != 1 {
		t.Fatal("the command did not fail with the run's reason once", code, stdout.String(), stderr.String())
	}
}

func TestClaudeScriptKeepsTheChildWorkingWhenTheRunIsStopped(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	_, root, streams, op, ref := runningClaudeChild(t)
	home := filepath.Join(t.TempDir(), ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	mustWriteCLI(t, filepath.Join(home, "projects", "workspace", op.Parent+".jsonl"), string(mustJSON(t, map[string]any{"type": "user", "sessionId": op.Parent, "cwd": root, "message": map[string]any{"content": "original request"}}))+"\n")
	responses := &workflowNativeResponses{}
	t.Cleanup(func() {
		if err := responses.close(); err != nil {
			t.Error(err)
		}
	})
	call := func(r *http.Request) (any, error) {
		var frame struct {
			Params struct {
				Name      string
				Arguments json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil {
			return nil, err
		}
		body, source, owner, err := workflowRequestSource(r.Context(), frame.Params.Name, frame.Params.Arguments, nil)
		if err != nil {
			return nil, err
		}
		caller, err := host.ReadCall(nil, &host.CallSource{Session: source.Session, Agent: source.Agent})
		if err != nil {
			return nil, err
		}
		current := streams
		current.nativeCall, current.nativeSource, current.owner = &caller, source, owner
		current.nativeTool, current.nativeArguments = frame.Params.Name, frame.Params.Arguments
		reply, err := workflowTypedReply(callConfirmationTool(frame.Params.Name, body, current, nil, root, ""))
		return responses.present(reply, err, workflowProgramCall{Tool: frame.Params.Name, Arguments: frame.Params.Arguments}, caller)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/stop", func(http.ResponseWriter, *http.Request) {
		stopWorkflowRun(t, root, op.Ref.RunID)
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "answer", "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn,
			"message": map[string]any{"model": "claude-opus-model", "content": "Original native answer", "stop_reason": "end_turn"}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{}
		if result, err := call(r); err != nil {
			answer["error"] = err.Error()
		} else {
			answer["result"] = result
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	input := filepath.Join(t.TempDir(), "stopped-run.json")
	mustWriteCLI(t, input, string(mustJSON(t, map[string]any{"url": server.URL, "root": root, "parent": op.Parent, "reason": stoppedRunReason,
		"reference": map[string]any{"session": ref.Session, "agentType": ref.AgentType, "turn": ref.Turn}})))
	command := exec.CommandContext(t.Context(), node, filepath.Join("..", "validate", "testdata", "claude_worker_stopped_run.test.mjs"), input)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("the real host script through the real service: %v\n%s", err, output)
	}
}
