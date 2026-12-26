package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func recordHeldClaudeReviewDisplay(t *testing.T, streams *IO, feedback workflowConsumption) map[string]any {
	t.Helper()
	if len(feedback.Work) != 0 || feedback.Feedback == "" || len(feedback.FeedbackSources) == 0 {
		t.Fatal("the host must display the original group itself", feedback.Work)
	}
	marker := feedback.FeedbackSources[0][workflowPreparedConfirmation]
	if marker == "" {
		t.Fatal("original group has no display authorization")
	}
	call := *streams.nativeCall
	call.CallID = "toolu_held_review"
	streams.nativeCall = &call
	recordClaudeDisplay(t, call.Session, call.CallID, marker)
	return map[string]any{"continuation": feedback.Run.RunID}
}

func consumeHeldClaudeReview(ctx context.Context, streams IO, f *app.Application, name string, raw json.RawMessage, confirm func(any) error) (any, error) {
	var input struct{ Continuation string }
	if name != "drive" || jsondoc.StrictDecode(raw, &input) != nil || input.Continuation != f.RunID() {
		return nil, fmt.Errorf("unexpected native request %s %s", name, raw)
	}
	streams.Context, streams.nativeForm = ctx, confirm
	return consumeWorkflow(streams, f, f.Root(), input.Continuation)
}

func TestClaudeWorkerRecordsBesideOriginalHeldForm(t *testing.T) {
	var streams IO
	var op workflow.ExecutionOperation
	var reference host.Invocation
	root, f, _, verification := terminalReviewSource(t, false, false, func(t *testing.T, root string) *app.Application {
		current, _, original := claudeConsumerAt(t, root)
		streams = original
		view, err := consumeWorkflow(streams, current, root, "native-consumer")
		if err != nil {
			t.Fatal(err)
		}
		op = nativeConsumerOperation(t, view)
		reference = nativeConsumerSource(t, op, "review-child", "review-turn")
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, reference, workflow.ExecutionRunning, ""))
		return current
	}, []review.Finding{
		{Title: "保留本人原说明", Severity: "P2", Message: "Preserve the original note.", ActualError: "原说明尚未处置。", DeferralImpact: "无法解释本人决定。", SuggestedChange: "将原回应交回原请求。"},
		{Title: "保留原组", Severity: "P3", Message: "Keep the original group pending.", ActualError: "原组尚未处置。", DeferralImpact: "无法继续本人决定。", SuggestedChange: "等待原回应。"},
	})
	_, original, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, reference, "review conclusion")
	fact := nativeConsumerFact(t, op, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted)
	streams.nativeForm = func(any) error { t.Error("feedback opened a native form"); return nil }
	feedback, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || feedback.Boundary != workflowHostFeedback {
		t.Fatal("original findings were not published before the form", feedback.Boundary, err)
	}
	original, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}

	op, err = f.ExecutionOperation(op.Ref)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	mustWriteCLI(t, filepath.Join(home, "projects", "workspace", op.Parent+".jsonl"), string(mustJSON(t, map[string]any{"type": "user", "sessionId": op.Parent, "cwd": root, "message": map[string]any{"content": "original parent request"}}))+"\n")
	drive := recordHeldClaudeReviewDisplay(t, &streams, feedback)
	ctx, cancel := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	streams.Context, streams.consumerContext = ctx, ctx
	streams.consumerWaits, streams.consumerRuns = &consumers, &sync.Map{}
	input, feed := io.Pipe()
	output, sink := io.Pipe()
	serverDone := make(chan int, 1)
	workflowScope := (&toolCall{serveRoot: root, IO: streams}).scope
	go func() {
		defer sink.Close()
		serverDone <- mcp.ServeToolsWithContext(ctx, input, sink, io.Discard, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name == "worker" {
				current := streams
				body, source, owner, err := workflowRequestSource(callCtx, name, raw, nil)
				if err != nil {
					return nil, err
				}
				current.Context, current.nativeForm = callCtx, confirm
				caller, _ := mcp.NativeCall(callCtx)
				current.nativeCall, current.nativeSource, current.owner = &caller, source, owner
				return callConfirmationTool(name, body, current, confirm, root, "")
			}
			return consumeHeldClaudeReview(callCtx, streams, f, name, raw, confirm)
		}, nil, &mcp.HostChannel{WorkflowScope: workflowScope})
	}()
	t.Cleanup(func() {
		feed.Close()
		code := <-serverDone
		cancel()
		input.Close()
		output.Close()
		if code != 0 {
			t.Error("original MCP server failed", code)
		}
		consumers.Wait()
	})
	connection := &workerInputConnection{feed: feed, decoder: json.NewDecoder(output)}
	connection.send(t, map[string]any{"id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	if frame := connection.next(t); frame["id"] != "initialize" || frame["result"] == nil {
		t.Fatal("original MCP initialization failed", frame)
	}
	connection.send(t, map[string]any{"id": "original-drive", "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": drive}})
	form := connection.next(t)
	if form["method"] != "elicitation/create" || form["params"].(map[string]any)["mode"] != "form" {
		t.Fatal("original consumer did not hold its real native form", form)
	}

	key := f.Root() + "\x00" + original.RunID
	owner, active := streams.consumerRuns.Load(key)
	if !active {
		t.Fatal("native form has no original consumer")
	}
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	rows := nativeEvidenceRows(t, reference.UsageTranscript)
	transported, observation := nativeEvidenceObservation(t, op, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed")
	for index, record := range []harness.NativeEvidenceRecord{
		{RequestDigest: op.RequestDigest, Events: rows},
		{RequestDigest: op.RequestDigest, Observation: observation},
		{RequestDigest: op.RequestDigest, Read: "events"},
	} {
		for repeat := range 2 {
			id := fmt.Sprintf("held-record-%d-%d", index, repeat)
			arguments := mustJSON(t, map[string]any{"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref, "source": host.CallSource{Session: op.Parent}, "arguments": record})
			if actual, expected := workflowScope("worker", arguments, host.Call{Provider: host.Claude, Session: op.Parent}), workflowScope("drive", mustJSON(t, drive), *streams.nativeCall); actual == "" || actual != expected {
				t.Fatal("record and held original form do not share the original workflow scope", actual, expected)
			}
			connection.send(t, map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": "worker", "arguments": json.RawMessage(arguments)}})
			result := connection.result(t, id, false)
			source := op.Directory + "/native-events.jsonl"
			if len(record.Observation) != 0 {
				source = transported.Source
			}
			if result["source"] != source || result["operations"] != nil || result["feedback"] != nil || result["presentation"] != nil {
				t.Fatal("record changed the original workflow or form", result)
			}
			if record.Read != "" && result["text"] != string(nativeEvidenceBody(t, rows)) {
				t.Fatal("held original evidence read changed its contents", result)
			}
			if current, active := streams.consumerRuns.Load(key); !active || current != owner {
				t.Fatal("evidence transport replaced the original held consumer")
			}
			if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
				t.Fatal("evidence transport advanced state beside its original held form")
			}
		}
	}
	for range 2 {
		observationContext, stop := context.WithTimeout(ctx, 3*time.Second)
		observer := streams
		observer.Context = observationContext
		value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"root": root, "runId": original.RunID, "execution": op.Ref, "operation": "observe", "observation": fact, "observeOnly": true}), observer, nil, root, "")
		stop()
		if answer := hostAnswer(t, value, err); answer.Acceptance == "" || len(answer.Operations) != 0 {
			t.Fatal("observer did not admit the original terminal fact while its native form waited", answer)
		}
		if current, active := streams.consumerRuns.Load(key); !active || current != owner {
			t.Fatal("observer replaced the original held consumer")
		}
	}
	connection.send(t, map[string]any{"id": "held-ping", "method": "ping"})
	if frame := connection.next(t); frame["id"] != "held-ping" || frame["error"] != nil {
		t.Fatal("observer reopened, cancelled or returned the original held form", frame)
	}
	const note = "  原表单原说明\n只交原请求  "
	connection.send(t, map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": map[string]string{"note": note}}})
	value := connection.result(t, "original-drive", false)
	var reply workflowUserReply
	if err := json.Unmarshal(mustJSON(t, value["userReply"]), &reply); err != nil || value["boundary"] == workflowUserReplyBoundary || reply.RunID != original.RunID || reply.Reason != note || !reply.Accepted || reply.Control == nil {
		t.Fatal("held native reply did not return its original group, note and request", reply.RequestID, reply.Reason, err)
	}
	belongs := false
	for _, ask := range original.PendingAsks {
		belongs = belongs || ask.RequestID == reply.RequestID
	}
	if !belongs {
		t.Fatal("held reply belongs to another original question", reply.RequestID)
	}
	for _, ask := range original.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.EventID != reply.EventID || decision.UserInput.Text != note {
			t.Fatal("held response did not settle its own original group", ask.RequestID, decision, err)
		}
	}
}
