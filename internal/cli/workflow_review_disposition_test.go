package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"formal-gates/internal/host"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestReviewDispositionPreselectsEveryItemNotFoundInvalid(t *testing.T) {
	options := []workflow.AskOption{{ID: "CONFIRM", Label: "采纳"}, {ID: "DISMISS", Label: "不采纳"}}
	form, fields, err := workflowDecisionForm([]workflowPendingDecision{
		{title: "命令示例", options: options, review: &workflowPendingFinding{}},
		{title: "补构建", options: options, review: &workflowPendingFinding{finding: app.ReviewFindingFace{Verification: &workflow.ReviewFindingVerification{Reason: "构建命令已在清单中"}}}},
		{title: "另一项决定", options: options},
	})
	if err != nil {
		t.Fatal(err)
	}
	properties := form.RequestedSchema["properties"].(map[string]any)
	for index, title := range []string{"命令示例", "补构建"} {
		if entry := properties[workflowReviewField(index)].(map[string]any); entry["type"] != "boolean" || entry["title"] != title || entry["default"] != (index == 0) {
			t.Fatal(entry)
		}
	}
	want := []string{workflowReviewField(0), workflowReviewField(1), "decision-000003-choice", "note"}
	if len(properties) != 4 || !slices.Equal(fields, want) || !slices.IsSorted(fields) || !slices.Equal(form.RequestedSchema["required"].([]string), want[2:3]) || len(form.Questions) != 1 {
		t.Fatal("want each item first, then the independent choice and the note", fields, form)
	}
}

// Submitting the form untouched settles each finding by its displayed default;
// the user can still adopt one the main agent found invalid.
func TestReviewDispositionSettlesUntouchedItemsByTheirDefault(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	const invalid = "审查者的检出视图不含被忽略的运行记录"
	for _, example := range []struct {
		name   string
		answer map[string]any
		want   [2]string
	}{
		{name: "submitted unchanged", answer: map[string]any{}, want: [2]string{"CONFIRM", "DISMISS"}},
		{name: "invalid finding selected", answer: map[string]any{workflowReviewField(1): true}, want: [2]string{"CONFIRM", "CONFIRM"}},
	} {
		t.Run(example.name, func(t *testing.T) {
			root, f, run, verification := terminalReviewSource(t, false, false, startReviewCodeModeRun, []review.Finding{
				{Title: "取消后丢失意见", Severity: "P2", Message: "The cancellation example is missing.", ActualError: "取消后意见未保留。", SuggestedChange: "保留原待办。"},
				{Title: "缺少运行记录", Severity: "P2", Message: "The run record is missing.", ActualError: "找不到运行记录。", SuggestedChange: "补上运行记录。"},
			})
			judged := *verification.Input.ReviewVerification
			judged.Findings = []workflow.ReviewFindingVerification{{Valid: true, Reason: "复现了取消后丢失意见"}, {Reason: invalid}}
			verification, err := f.PrepareControl(app.ControlInput{ReviewVerification: &judged})
			if err != nil {
				t.Fatal(err)
			}
			if _, run, err = f.SubmitControl(host.Call{}, verification, nil); err != nil {
				t.Fatal(err)
			}
			body, _ := workflowReviewDecisionText(run)
			if strings.Count(body, "默认处置：不采纳") != 1 || strings.Index(body, "默认处置：不采纳") < strings.Index(body, "找不到运行记录") || !strings.Contains(body, invalid) {
				t.Fatal("the conversation did not name the finding that is not adopted by default", body)
			}
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			streams.nativeForm = func(value any) error {
				form := value.(*harness.Form)
				fields := form.RequestedSchema["properties"].(map[string]any)
				for index, adopted := range []bool{true, false} {
					if fields[workflowReviewField(index)].(map[string]any)["default"] != adopted {
						t.Fatal("the form preselected a different disposition than the conversation states", fields)
					}
				}
				if !strings.Contains(form.Message, "核实不成立的默认不勾选") {
					t.Fatal("the form did not explain its unselected finding", form.Message)
				}
				form.Action, form.Content = "accept", mustJSON(t, example.answer)
				return nil
			}
			displayReviewFixture(t, &streams, f, run)
			if changed, err := confirmPendingWorkflowDecisions(streams, f, run); err != nil || !changed {
				t.Fatal("the group was not settled", changed, err)
			}
			after, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			for index, finding := range after.Review.Actions[0].Candidates[0].Findings {
				if finding.EffectiveDecision != example.want[index] {
					t.Errorf("finding %d was settled as %s, want %s", index+1, finding.EffectiveDecision, example.want[index])
				}
			}
			for _, ask := range run.PendingAsks {
				if decision, err := recordedUserDecision(f, ask.RequestID); err != nil || decision == nil || decision.UserInput == nil {
					t.Error("a default disposition was not recorded as the user's own submission", decision, err)
				}
			}
		})
	}
}

func TestReviewDispositionRecordsOnlyExplicitChoices(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, example := range []struct {
		name   string
		note   any
		answer map[string]bool
		want   [2]string
	}{
		{name: "submitted unchanged", want: [2]string{"CONFIRM", "CONFIRM"}},
		{name: "contradictory note", answer: map[string]bool{workflowReviewField(0): true, workflowReviewField(1): true}, note: "不采纳任何项目，重启流程", want: [2]string{"CONFIRM", "CONFIRM"}},
		{name: "one item cleared", note: "这条备注说了相反的话", answer: map[string]bool{workflowReviewField(0): false}, want: [2]string{"DISMISS", "CONFIRM"}},
	} {
		t.Run(example.name, func(t *testing.T) {
			root, f, run := reviewGroupFixture(t)
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				content := map[string]any{}
				for field, adopted := range example.answer {
					content[field] = adopted
				}
				if example.note != nil {
					content["note"] = example.note
				}
				form.Action, form.Content = "accept", mustJSON(t, content)
				return nil
			}
			displayReviewFixture(t, &streams, f, run)
			changed, err := confirmPendingWorkflowDecisions(streams, f, run)
			after, showErr := f.Show()
			if err != nil || showErr != nil || !changed || forms != 1 || !settledAt(after, run.Revision+1) {
				t.Fatal("one native form did not commit the whole group", changed, err, showErr, forms)
			}
			for index, finding := range after.Review.Actions[0].Candidates[0].Findings {
				if finding.EffectiveDecision != example.want[index] {
					t.Fatal("text or an unrelated checkbox changed the decision", finding)
				}
			}
			note, _ := example.note.(string)
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(f, ask.RequestID)
				if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Session != feedbackParent || decision.UserInput.Text != note || decision.UserInput.ContentDigest == "" || decision.EventID != streams.userReply.EventID {
					t.Fatal("the grouped receipt lost its original identity or raw note", decision, err)
				}
				correction := decision.Review.Correction
				if correction.Reason != "" {
					t.Fatal("the note or a program text became a decision reason", correction)
				}
			}
			session := workflowSession(streams, f)
			if changed, err = session.Interact(context.Background(), f, after, nil); changed || err != nil || forms != 1 {
				t.Fatal("accepted group reopened its form", changed, err, forms)
			}
		})
	}
}

func TestReviewDispositionRejectsUnknownAndInvalidOptions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	pending, err := reviewFindingsInReportOrder(run)
	if err != nil {
		t.Fatal(err)
	}
	var decisions []workflowPendingDecision
	for _, finding := range pending {
		decisions = append(decisions, workflowPendingDecision{
			preview: app.ControlCandidate{Input: app.ControlInput{Ask: finding.ask + 1}}, options: []workflow.AskOption{{ID: "CONFIRM"}, {ID: "DISMISS"}}, review: &finding,
		})
	}
	for _, answer := range []map[string]any{
		{workflowReviewField(1): "true"},
		{workflowReviewField(1): nil},
		{workflowReviewField(2): true},
	} {
		form := harness.Form{Action: "accept", Content: mustJSON(t, answer)}
		candidate, err := prepareWorkflowDecisionResponse(f, run, nil, decisions, &form, nil)
		after, showErr := f.Show()
		if candidate.Event.ID != "" || err == nil || showErr != nil || after.Revision != run.Revision || len(after.PendingAsks) != len(run.PendingAsks) {
			t.Fatal("invalid choice changed original state", root, answer, err, showErr)
		}
	}
	var previous string
	for _, note := range []string{"", "说明说了相反的话"} {
		content := mustJSON(t, map[string]any{workflowReviewField(0): true, "note": note})
		form := harness.Form{Action: "accept", Content: content}
		input := &workflow.ControlUserInput{Session: "original", Choice: "review-findings", Action: "accept", Text: note, ContentDigest: string(content)}
		candidate, err := prepareWorkflowDecisionResponse(f, run, nil, decisions, &form, input)
		if err != nil || previous != "" && previous != string(candidate.Event.ID) {
			t.Fatal("the note changed the original choice's identity", previous, candidate.Event.ID, err)
		}
		previous = string(candidate.Event.ID)
	}
	// A terminal answer has no host receipt; its note stays with each decision.
	const note = "终端里写的说明"
	form := harness.Form{Action: "accept", Content: mustJSON(t, map[string]any{workflowReviewField(0): false, "note": note})}
	candidate, err := prepareWorkflowDecisionResponse(f, run, nil, decisions, &form, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range candidate.Event.ControlDecisions() {
		if decision.UserInput != nil || decision.Review.Correction.Reason != note {
			t.Fatal("the terminal note was lost", decision)
		}
	}
}

func TestReviewDispositionCancellationPreservesTheOriginalGroup(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot = root
	streams.nativeForm = func(value any) error {
		form := value.(*harness.Form)
		form.Action, form.Content = "cancel", mustJSON(t, map[string]any{workflowReviewField(0): false})
		return nil
	}
	displayReviewFixture(t, &streams, f, run)
	changed, err := confirmPendingWorkflowDecisions(streams, f, run)
	after, showErr := f.Show()
	if changed || !errors.Is(err, errUserControlCancelled) || showErr != nil || after.Revision != run.Revision || len(after.PendingAsks) != len(run.PendingAsks) {
		t.Fatal("cancellation partially adopted the group", changed, err, showErr)
	}
}

func TestWorkflowReviewItemsPreserveEveryMixedChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, progress := range []string{"unchanged", "independent", "configuration", "resolved"} {
		t.Run(progress, func(t *testing.T) {
			_, f, run, streams := mixedDecisionFixture(t)
			const note = "同意取消整条流程。"
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				form.Action, form.Content = "accept", mustJSON(t, map[string]any{workflowReviewField(1): false, "decision-000003-choice": "decline", "note": note})
				switch progress {
				case "independent":
					observeReviewExecution(t, f)
				case "configuration":
					setDecisionRoundLimit(t, f.Root(), run, streams, "qa-blackbox")
					if _, err := f.Drive(); err != nil {
						return err
					}
				case "resolved":
					other, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlAbort), Choice: "decline"})
					if err != nil {
						return err
					}
					if _, _, err := f.SubmitConversationControl(host.Call{}, other); err != nil {
						return err
					}
				}
				return nil
			}
			changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort)
			after, showErr := f.Show()
			if showErr != nil || forms != 1 {
				t.Fatal(showErr, forms)
			}
			if progress == "resolved" {
				if changed || err == nil || len(after.PendingAsks) != len(run.PendingAsks)-1 {
					t.Fatal("an expired sibling allowed a partial commit", changed, err, after.PendingAsks)
				}
				return
			}
			if !changed || err != nil || len(userDecisions(after)) != 0 {
				t.Fatal("accepted group did not preserve independent progress", changed, err, after.PendingAsks)
			}
			findings := after.Review.Actions[0].Candidates[0].Findings
			if findings[0].EffectiveDecision != "CONFIRM" || findings[1].EffectiveDecision != "DISMISS" {
				t.Fatal("a cleared item was adopted", findings)
			}
			var event string
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(f, ask.RequestID)
				if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Text != note || event != "" && decision.EventID != event {
					t.Fatal("group lost original input or atomic identity", decision, err)
				}
				if ask.Control == workflow.ControlAbort && decision.Choice != "decline" {
					t.Fatal("the note overrode the typed keep-run choice", decision)
				}
				event = decision.EventID
			}
		})
	}
}

func TestReviewGroupReconnectsWithOriginalChoicesAndProposedContinuation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, entry := range []struct {
		name, choice string
		drive        bool
	}{
		{name: "drive", choice: "proceed", drive: true},
		{name: "submit original request", choice: "proceed"},
		{name: "keep current work through original request", choice: "abort"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			checkReviewGroupReconnect(t, entry.drive, entry.choice)
		})
	}
}

func checkReviewGroupReconnect(t *testing.T, drive bool, choice string) {
	t.Helper()
	nativeReviewHome(t)
	root, f, run := reviewGroupWithRun(t, startOwnedNativeReviewRun)
	proposed, err := f.PrepareControl(app.ControlInput{Node: 2})
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot, streams.userReply = root, &workflowUserReply{}
	const note = "说明与选择矛盾：不继续。"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams.Context = ctx
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", mustJSON(t, map[string]any{workflowReviewField(1): false, "decision-000003-choice": choice, "note": note})
		cancel()
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, proposed)
	if _, _, err := submitWorkflowUserControl(streams, f, proposed, func(any) error { t.Fatal("second form"); return nil }); !errors.Is(err, context.Canceled) || forms != 1 || streams.userReply.Control == nil {
		t.Fatal("interrupted delivery did not preserve the actual accepted native reply", err, streams.userReply)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := pendingWorkflowUserReply(reopened, root, run.RunID)
	if err != nil || pending == nil || pending.Accepted {
		t.Fatal("original durable native reply is missing", pending, err)
	}
	streams.Context = context.Background()
	streams.nativeForm = func(any) error { t.Fatal("a saved native reply reopened its form"); return nil }
	other := streams
	other.nativeMetadata, other.owner, other.nativeCall = nil, nil, nil
	other.nativeSource = &workflowNativeSource{Session: "another"}
	if changed, err := workflowSession(other, reopened).Interact(context.Background(), reopened, run, nil); err != nil || changed {
		t.Fatal("another host conversation used the original decision", changed, err)
	}
	position, err := saveControlCandidate(root, run.RunID, "", proposed)
	if err != nil {
		t.Fatal(err)
	}
	submitOriginal := func() workflow.Acceptance {
		t.Helper()
		var output bytes.Buffer
		streams.Stdout = &output
		code, err := runWorkflowSubmit([]string{"--root", root, "--run-id", run.RunID, "--confirmation-candidate", strconv.Itoa(position), "--single-step", "--machine"}, streams)
		var response struct{ Acceptance workflow.Acceptance }
		if code != 0 || err != nil || json.Unmarshal(output.Bytes(), &response) != nil || response.Acceptance.EventID == "" {
			t.Fatal("original public submission did not return its acceptance", code, err, output.Len())
		}
		return response.Acceptance
	}
	if drive {
		changed, err := workflowSession(streams, reopened).Interact(context.Background(), reopened, run, nil)
		if err != nil || !changed {
			t.Fatal("the original host could not resume its exact saved response", changed, err)
		}
	} else {
		submitOriginal()
	}
	after, showErr := reopened.Show()
	received, recorded, receiptErr := reopened.RecordedControl(proposed)
	if showErr != nil || receiptErr != nil || !recorded || !settledAt(after, run.Revision+1) {
		t.Fatal("saved continuation lost its original identity or atomic decisions", received, recorded, receiptErr, showErr, after.PendingAsks)
	}
	accepted, err := recordedUserDecision(reopened, received.RequestID)
	if err != nil || accepted == nil || accepted.UserInput == nil || accepted.UserInput.Text != note {
		t.Fatal("original decision lost its raw note", accepted, err)
	}
	if choice == "proceed" && (accepted.Choice != "approve" || accepted.Continuation == nil || accepted.Continuation.Reason == note) || choice == "abort" && (accepted.Continuation != nil || after.NodeContinuation != nil) {
		t.Fatal("original checkbox or continuation choice was replaced", accepted, after.NodeContinuation)
	}
	if reply, err := pendingWorkflowUserReply(reopened, root, run.RunID); err != nil || reply == nil || !reply.Accepted || reply.EventID != received.EventID {
		t.Fatal("the engine did not mark the original reply as accepted", reply, err)
	}
	if replay := submitOriginal(); replay.EventID != received.EventID || replay.Revision != received.Revision {
		t.Fatal("exact replay lost the original decision receipt", replay, received)
	}
}
