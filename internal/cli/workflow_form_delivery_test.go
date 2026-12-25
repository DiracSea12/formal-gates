package cli

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestHostedDriveWaitsForOriginalGroupReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	checkHostedGroupReplyDelivery(t, false, false)
}

func TestHostedDriveRetainsGroupReplyAfterForegroundCancellation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	checkHostedGroupReplyDelivery(t, true, false)
}

func TestHostedDriveAcceptsReviewExceptionsThroughExtendedForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	checkHostedGroupReplyDelivery(t, false, true)
}

func checkHostedGroupReplyDelivery(t *testing.T, detach, extended bool) {
	t.Helper()
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSource(t, false, true, startNativeReviewRun, []review.Finding{
		{Title: "保留整组原说明", Severity: "P2", Message: "Preserve the original group note.", ActualError: "说明未返回。", DeferralImpact: "无法解释本人决定。", SuggestedChange: "随边界返回原回复。"},
		{Title: "保留未采纳待办", Severity: "P3", Message: "Keep undecided findings pending.", ActualError: "待办未保留。", DeferralImpact: "无法继续原处置。", SuggestedChange: "等待原回复的语义解释。"},
	})
	_, original, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	firstFinding := original.Review.Actions[0].Candidates[0].Findings[0]
	firstAsk := slices.IndexFunc(original.PendingAsks, func(ask app.PendingAskFace) bool {
		return slices.ContainsFunc(ask.Options, func(option workflow.AskOption) bool { return string(option.ID) == "confirm:"+firstFinding.ID })
	})
	if firstAsk < 0 {
		t.Fatal("the original first finding has no Ask")
	}
	streams := reviewCodeModeCaller(t, original)
	ctx, stop := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	var consumerRuns sync.Map
	streams.consumerContext, streams.consumerWaits, streams.consumerRuns = ctx, &consumers, &consumerRuns
	input, feed := io.Pipe()
	output, sink := io.Pipe()
	frames := make(chan map[string]any, 8)
	go func() {
		defer close(frames)
		decoder := json.NewDecoder(output)
		for {
			var frame map[string]any
			if decoder.Decode(&frame) != nil {
				return
			}
			frames <- frame
		}
	}()
	channel := &harness.HostChannel{}
	formPending, allowForm := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer sink.Close()
		harness.ServeToolsWithContext(ctx, input, sink, io.Discard, confirmationTools(), func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			current := streams
			current.Context, current.nativeConfirmation = callCtx, channel.Confirm
			if detach {
				current.nativeConfirmation = func(ctx context.Context, scope string, value any) error {
					select {
					case <-formPending:
					default:
						close(formPending)
					}
					select {
					case <-allowForm:
						return channel.Confirm(ctx, scope, value)
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return callConfirmationTool(name, raw, current, confirm, root, "")
		}, nil, channel)
	}()
	t.Cleanup(func() {
		stop()
		feed.Close()
		input.Close()
		output.Close()
		<-finished
		consumers.Wait()
	})
	write := func(frame any) {
		t.Helper()
		if err := json.NewEncoder(feed).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		case <-time.After(10 * time.Second):
			t.Fatal("original MCP request did not respond")
			return nil
		}
	}
	drive := func(id int, item any) {
		t.Helper()
		args := map[string]any{"root": root}
		if item != nil {
			args["reply"] = map[string]any{"item": item}
		}
		write(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "drive", "arguments": args}})
	}
	capabilities := map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
	const method = "elicitation/create"
	if extended {
		capabilities["extensions"] = map[string]any{"openai/elicitation": map[string]any{"form": map[string]any{}}}
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}})
	if frame := read(); frame["id"] != float64(1) || frame["error"] != nil {
		t.Fatal("MCP initialization failed", frame)
	}
	drive(2, nil)
	feedback := read()["result"].(map[string]any)
	shown := showTask(t, replyText(t, feedback))
	deliveries := replyFacts(t, feedback).FeedbackDeliveries
	if len(deliveries) != 1 || shown.text == "" || shown.text != deliveries[0].Feedback {
		t.Fatal("original findings did not precede the form", shown, deliveries)
	}
	if len(deliveries[0].FeedbackSources) != len(original.PendingAsks) {
		t.Fatal("feedback did not bind every original finding", deliveries[0].FeedbackSources)
	}
	original, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	drive(3, shown.item)
	if detach {
		select {
		case <-formPending:
		case <-time.After(5 * time.Second):
			t.Fatal("original consumer did not request its native form")
		}
		write(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 3}})
		cancelled := read()
		if cancelled["id"] != float64(3) {
			t.Fatal("foreground cancellation lost the original call", cancelled)
		}
		close(allowForm)
	}
	form := read()
	params, ok := form["params"].(map[string]any)
	if !ok || form["method"] != method || params["mode"] != "form" {
		t.Fatal("original drive did not open its native form", form)
	}
	schema := params["requestedSchema"].(map[string]any)
	if len(schema["required"].([]any)) != 0 || schema["properties"].(map[string]any)[workflowReviewField(1)].(map[string]any)["default"] != true {
		t.Fatal("form did not bind the original whole-group choice", schema)
	}
	if !detach && !extended {
		select {
		case premature := <-frames:
			t.Fatalf("original drive returned before its native reply: %s", mustJSON(t, premature))
		case <-time.After(31 * time.Second):
		}
	}
	const note = "  1\n原说明  "
	content := map[string]any{workflowReviewField(1): false, "note": note}
	write(map[string]any{"jsonrpc": "2.0", "id": form["id"], "result": map[string]any{"action": "accept", "content": content}})
	if detach {
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			reply, err := pendingWorkflowUserReply(f, root, original.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if reply != nil && reply.Accepted && reply.Reason == note {
				break
			}
			select {
			case <-deadline.C:
				t.Fatal("connection did not preserve the original detached form reply")
			case <-poll.C:
			}
		}
	}
	responseID := float64(3)
	if detach {
		drive(4, nil)
		responseID = 4
	}
	response := read()
	if response["id"] != responseID {
		t.Fatal("native reply lost its original tool identity", response)
	}
	result := response["result"].(map[string]any)
	text := replyText(t, result)
	replies := recordedUserReplies(t, f)
	if len(replies) != 1 {
		t.Fatal("the group reply was not saved once", replies)
	}
	reply := replies[0]
	if reply.RunID != original.RunID || reply.RequestID != original.PendingAsks[firstAsk].RequestID || reply.Action != "accept" || !reply.Accepted || reply.Reason != note || reply.Control == nil {
		t.Fatalf("same drive lost its original accepted group reply: %+v\n%s", reply, text)
	}
	if answers := replyFacts(t, result).Answers; len(answers) == 0 || !strings.Contains(text, answers[0]) || showTask(t, text).text != note {
		t.Fatal("the drive did not say what the user chose and wrote", text)
	}
	paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, original.RunID, workflowRepliesPayload))
	if err != nil || len(paths) != 1 {
		t.Fatal("original reply payload missing", paths, err)
	}
	var saved workflowUserReply
	if err := readJSONFileInto(paths[0], &saved); err != nil || !reflect.DeepEqual(workflowReplySource(saved), workflowReplySource(reply)) {
		t.Fatal("returned reply differs from its persisted original", saved, err)
	}
	for _, ask := range original.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Text != note || decision.UserInput.Session != feedbackParent || decision.UserInput.ContentDigest == "" || decision.EventID != reply.EventID {
			t.Fatal("public drive did not consume the original group reply", decision, err)
		}
	}
	after, err := f.Show()
	if err != nil || after.Revision <= original.Revision {
		t.Fatal("accepted response failed to advance", err)
	}
	findings := after.Review.Actions[0].Candidates[0].Findings
	if findings[0].EffectiveDecision != "CONFIRM" || findings[1].EffectiveDecision != "DISMISS" {
		t.Fatal("the original form choice and explicit exception did not take effect", findings)
	}
}
