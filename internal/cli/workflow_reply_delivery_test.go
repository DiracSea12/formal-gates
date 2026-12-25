package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func recordedUserDecision(f *app.Application, request string) (*workflow.RecordedDecision, error) {
	resolved, err := f.ResolvedControls([]string{request})
	if decision := resolved[request].Decision; decision.UserInput != nil {
		return &decision, nil
	}
	return nil, err
}

func TestCommandLineDriveAcknowledgesCompletedReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	const note = "请保留原命令。"
	result, forms := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"reason": note}}
	})
	if forms != 1 || result["isError"] != false {
		t.Fatal("原决定未接纳", forms, result)
	}
	drive := func(args ...string) workflowConsumption {
		t.Helper()
		var out, stderr bytes.Buffer
		streams := testIO()
		streams.Stdout, streams.Stderr = &out, &stderr
		args = append([]string{"workflow", "drive", "--root", root, "--machine"}, args...)
		var value workflowConsumption
		if Run("formal-gates", args, streams) != 0 || json.Unmarshal(out.Bytes(), &value) != nil {
			t.Fatal(stderr.String(), out.String())
		}
		if value.Run.RunID != f.RunID() || value.Run.Status != "COMPLETE" || len(value.Blocked) != 0 {
			t.Fatal("未读到原运行的完成结果", value.Run.RunID, value.Run.Status, value.Blocked)
		}
		return value
	}
	first := drive("--run-id", f.RunID())
	if len(first.Work) != 1 || first.Work[0].Kind != app.WorkShow || first.Work[0].Text != note {
		t.Fatal("未交付用户原话", first.Work)
	}
	reply := mustJSON(t, map[string]any{"item": first.Work[0].Item})
	if acknowledged := drive("--reply", string(reply)); len(acknowledged.Work) != 0 || acknowledged.UserReply != nil {
		t.Fatal("收悉时重复交付", acknowledged.Work)
	}
	if again := drive("--run-id", f.RunID()); len(again.Work) != 0 || again.UserReply != nil {
		t.Fatal("收悉后重复交付", again.Work)
	}
}

// The main agent reports from the completed run, so it reads there what the user
// already answered its workers, however often it asks.
func TestCompletedRunListsTheAnswersToItsWorkers(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	const question = "标签超过长度时怎么处理？"
	form := &harness.Form{Message: question, RequestMaterial: "length-question", Action: "accept", HostAction: "accept",
		Content: json.RawMessage(`{"length":"cut"}`),
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"length": map[string]any{"type": "string", "title": "超长标签", "enum": []string{"cut", "reject"}, "enumNames": []string{"截断", "拒绝"}},
		}}}
	owner := IO{Application: testDependencies(), nativeCall: &host.Call{Provider: host.Codex, Session: feedbackParent}}
	if err := saveWorkflowWorkerReply(owner, root, run, form); err != nil {
		t.Fatal(err)
	}
	result, _ := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{}}
	})
	var again bytes.Buffer
	streams := testIO()
	streams.Stdout = &again
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", f.RunID()}, streams); code != 0 {
		t.Fatal("cannot read the completed run again", code, again.String())
	}
	for _, told := range []string{replyText(t, result), again.String()} {
		if !strings.Contains(told, "流程已完成。") || !strings.Contains(told, "\n- 超长标签：截断") || strings.Contains(told, question) {
			t.Fatal("the completed run does not list the short title and the answer", told)
		}
	}
}

func TestTerminalReplyIsSelectableOnlyByItsOriginalSession(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	const note = "  终态只回复到原会话。\n保留原文🙂  "
	result, forms := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"reason": note}}
	})
	terminal, err := f.Show()
	if err != nil || terminal.Status != "COMPLETE" || forms != 1 || result["isError"] != false {
		t.Fatal("the original native acceptance did not finish its run", terminal.Status, forms, err)
	}
	told := replyText(t, result)
	if showTask(t, told).text != note {
		t.Fatal("the viewer did not receive the original terminal reply", told)
	}
	var original app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, terminal.RunID, "request.json"), &original); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep a second workflow active while the first reply remains unread."))
	cliGit(t, root, "add", "--", "requirements.md")
	cliGit(t, root, "commit", "-qm", "Start independent work", "--", "requirements.md")
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	admission := &app.Admission{RegistryPath: original.AdmissionRegistryPath, Target: original.AdmissionTarget, Root: original.AdmissionRoot, Provider: original.Provider, PackageDigest: original.PackageDigest, InstalledTargetIdentity: original.InstalledTargetIdentity, Generation: original.AdmissionGeneration, Lease: original.AdmissionLease, Token: original.AdmissionToken}
	other := app.StartRequest{RunID: "nearby-active-run", BaseSnapshot: base, Provider: original.Provider,
		DefinitionSource: original.DefinitionSource, DefinitionDigest: original.DefinitionDigest, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}
	if _, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Request: other, Admission: admission}); err != nil {
		t.Fatal(err)
	}
	owner := IO{Application: testDependencies(), Services: testExecutionServices(), nativeTool: "drive", nativeCall: &host.Call{Provider: host.Codex, Session: feedbackParent}}
	visitor := owner
	visitor.nativeCall = &host.Call{Provider: host.Codex, Session: "independent-conversation"}
	acknowledgeShown(t, f, visitor, told)
	selected := ""
	if _, found, err := owner.selectWorkflowRun(root, &selected, 1, io.Discard); err != nil || !found || selected != other.RunID {
		t.Fatal("terminal recovery shifted the established active position", selected, found, err)
	}
	selected = ""
	if _, _, err := visitor.selectWorkflowRun(root, &selected, 2, io.Discard); err == nil || selected != "" {
		t.Fatal("another session selected the unread terminal reply", selected, err)
	}
	value := workflowConsumption{Run: terminal}
	if err := collectWorkflowUserReplies(&value, visitor, f, root, terminal.RunID); err != nil || value.UserReply != nil {
		t.Fatal("another session could read the exact terminal run's reply", value.UserReply, err)
	}
	selected = ""
	if _, found, err := owner.selectWorkflowRun(root, &selected, 2, io.Discard); err != nil || !found || selected != terminal.RunID {
		t.Fatal("the original session cannot select its unread terminal run", selected, found, err)
	}
	requestPath := filepath.Join(root, app.EngineNamespace, terminal.RunID, "request.json")
	requestBytes, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, requestPath, "{")
	selected = ""
	if _, _, err := owner.selectWorkflowRun(root, &selected, 2, io.Discard); err == nil || !strings.Contains(err.Error(), "request JSON is invalid") {
		t.Fatal("an unreadable terminal run was dropped from selection without its cause", selected, err)
	}
	mustWriteCLI(t, requestPath, string(requestBytes))
	for range 2 {
		acknowledgeShown(t, f, owner, told)
	}
	const unreadableInDiscovery = "must not open an acknowledged archive"
	for _, kind := range []string{workflowRepliesPayload, workflowPresentedRepliesPayload} {
		paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, terminal.RunID, kind))
		if err != nil || len(paths) != 1 {
			t.Fatal("acknowledgement did not retain exactly one original and receipt", kind, paths, err)
		}
		body, err := os.ReadFile(paths[0])
		if err != nil || !json.Valid(body) {
			t.Fatal("original archive was lost", kind, err)
		}
		if err := os.WriteFile(paths[0], []byte(unreadableInDiscovery), 0600); err != nil {
			t.Fatal(err)
		}
		defer func(path string, body []byte) {
			if after, err := os.ReadFile(path); err != nil || string(after) != unreadableInDiscovery {
				t.Error("discovery rewrote the archive", path, err)
			}
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Error(err)
			}
		}(paths[0], body)
	}
	for range 2 {
		selected = ""
		if _, found, err := owner.selectWorkflowRun(root, &selected, 0, io.Discard); err != nil || !found || selected != other.RunID {
			t.Fatal("default discovery read the acknowledged archive or kept the terminal run", selected, found, err)
		}
	}
}

func TestTerminalReplySurvivesRemovedInstallationOfItsHost(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	result, _ := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"reason": "终态回复留给原会话。"}}
	})
	terminal, err := f.Show()
	if err != nil || terminal.Status != "COMPLETE" {
		t.Fatal("the original native acceptance did not finish its run", terminal.Status, err)
	}
	told := replyText(t, result)
	if showTask(t, told).text != "终态回复留给原会话。" {
		t.Fatal("the viewer did not receive the original terminal reply", told)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep a second host's workflow active while the first host is removed."))
	cliGit(t, root, "add", "--", "requirements.md")
	cliGit(t, root, "commit", "-qm", "Start independent work", "--", "requirements.md")
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	dependencies := testDependencies()
	dependencies.ResolveInstallation = installation.ResolveRunInstallation
	var stdout, stderr bytes.Buffer
	if code := runInstalledFixture(t, []string{"uninstall", "--host", host.Claude, "--scope", "global"}, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatal("uninstall of the finished run's host failed", stdout.String(), stderr.String())
	}
	nativeReviewHome(t)
	installFixtureHost(t, dependencies, "codex", "--scope", "global")
	registryPath := filepath.Join(os.Getenv("HOME"), ".formal-gates", "registry.json")
	registered, err := installation.LoadRegistry(registryPath)
	if err != nil || len(registered.Records) != 1 {
		t.Fatal("the second host's registry is unavailable", len(registered.Records), err)
	}
	admission, err := installation.ResolveEngineAdmissionForRun(root, registered.Records[0].ID, registryPath)
	if err != nil {
		t.Fatal(err)
	}
	other := app.StartRequest{RunID: "nearby-active-run", BaseSnapshot: base, Provider: admission.Provider,
		DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}
	if _, _, err := dependencies.Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Request: other,
		Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest,
			InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}}); err != nil {
		t.Fatal(err)
	}
	owner := IO{Application: dependencies, Services: testExecutionServices(), nativeTool: "drive", nativeCall: &host.Call{Provider: host.Codex, Session: feedbackParent}}
	visitor := owner
	visitor.nativeCall = &host.Call{Provider: host.Codex, Session: "independent-conversation"}
	acknowledgeShown(t, f, visitor, told)
	selected := ""
	if _, found, err := owner.selectWorkflowRun(root, &selected, 1, io.Discard); err != nil || !found || selected != other.RunID {
		t.Fatal("the current run was not selectable after the other host was removed", selected, found, err)
	}
	selected = ""
	opens := map[string]int{}
	counted := owner
	counted.Application.ResolveInstallation = func(admission app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
		opens[admission.InstalledTargetIdentity]++
		return dependencies.ResolveInstallation(admission)
	}
	if _, found, err := counted.selectWorkflowRun(root, &selected, 2, io.Discard); err != nil || !found || selected != terminal.RunID {
		t.Fatal("the original session lost its unread terminal reply", selected, found, err)
	}
	for record, count := range opens {
		if count != 1 {
			t.Fatalf("one selection opened the run installed as %q %d times", record, count)
		}
	}
	selected = ""
	if _, _, err := visitor.selectWorkflowRun(root, &selected, 2, io.Discard); err == nil || selected != "" {
		t.Fatal("another session selected the unread terminal reply", selected, err)
	}
	// A finished run from an incompatible definition fails only itself.
	requestPath := filepath.Join(root, app.EngineNamespace, terminal.RunID, "request.json")
	body, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	requestBytes := body
	var stored app.StartRequest
	if err := json.Unmarshal(body, &stored); err != nil {
		t.Fatal(err)
	}
	stored.DefinitionDigest = "sha256:" + strings.Repeat("0", 64)
	if body, err = json.Marshal(stored); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(requestPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	selected = ""
	if _, found, err := owner.selectWorkflowRun(root, &selected, 1, io.Discard); err != nil || !found || selected != other.RunID {
		t.Fatal("an incompatible finished run blocked the selection of an unrelated run", selected, found, err)
	}
	selected = ""
	if _, _, err := owner.selectWorkflowRun(root, &selected, 2, io.Discard); err == nil || !strings.Contains(err.Error(), "definitionDigest") {
		t.Fatal("the incompatible finished run lost its own diagnosis", selected, err)
	}
	if err := os.WriteFile(requestPath, requestBytes, 0600); err != nil {
		t.Fatal(err)
	}
	view := showDriveView(t, root, owner, map[string]any{"run": 2}, nil)
	item := showTask(t, view)
	if item.text != "终态回复留给原会话。" {
		t.Fatal("未交付已结束运行的用户原话", item)
	}
	receipt := map[string]any{"reply": map[string]any{"item": item.item}}
	foreign := showDriveView(t, root, visitor, receipt, nil)
	if strings.Contains(foreign, item.text) || len(replyWork(foreign)) != 0 {
		t.Fatal("其他会话不应读到终态原话", foreign)
	}
	if again := showTask(t, showDriveView(t, root, owner, map[string]any{"run": 2}, nil)); again != item {
		t.Fatal("其他会话收悉了本次原话", again)
	}
	ack := showDriveView(t, root, owner, receipt, nil)
	if strings.Contains(ack, item.text) || !strings.Contains(ack, "流程已完成。") {
		t.Fatal("收悉后没有返回原终态", ack)
	}
	selected = ""
	if _, found, err := owner.selectWorkflowRun(root, &selected, 0, io.Discard); err != nil || !found || selected != other.RunID {
		t.Fatal("收悉后仍有已结束的运行可选", selected, found, err)
	}
}

func TestHostedDriveAcknowledgesCancelledReviewReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"cancel", "decline"} {
		t.Run(action, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, _, verification := terminalReviewSource(t, false, true, startNativeReviewRun, []review.Finding{
				{Title: "取消后保留意见", Severity: "P2", Message: "Keep the original request after cancellation.", ActualError: "取消示例缺失。", DeferralImpact: "无法查看取消后行为。", SuggestedChange: "补齐示例。"},
				{Title: "恢复后显示意见", Severity: "P3", Message: "Show the original request after recovery.", ActualError: "恢复示例缺失。", DeferralImpact: "无法查看恢复后行为。", SuggestedChange: "补齐示例。"},
			})
			_, run, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			streams := reviewCodeModeCaller(t, run)
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			var consumers sync.WaitGroup
			var consumerRuns sync.Map
			streams.Context = ctx
			defer func() { stop(); consumers.Wait() }()
			const note = "  原生取消备注。\n保留空白  "
			var forms atomic.Int32
			confirm := func(value any) error {
				forms.Add(1)
				form := value.(*harness.Form)
				form.Action, form.Content = action, mustJSON(t, map[string]string{"note": note})
				return nil
			}
			streams.nativeConfirmation = func(_ context.Context, scope string, value any) error {
				if scope != f.Root()+"\x00"+run.RunID {
					t.Errorf("form changed its original run scope: %q", scope)
				}
				return confirm(value)
			}
			drive := func(item string) (string, error) {
				t.Helper()
				args := map[string]any{"root": root}
				if item != "" {
					args["reply"] = map[string]any{"item": item}
				}
				value, err := callConfirmationTool("drive", mustJSON(t, args), streams, confirm, root, "")
				reply, _ := value.(harness.MCPToolResult)
				t.Logf("drive: forms=%d reply=%s err=%v", forms.Load(), reply.Text, err)
				return reply.Text, err
			}
			body, err := drive("")
			if err != nil || forms.Load() != 0 {
				t.Fatal("the group was opened before display", body, err)
			}
			first, err := drive(showTask(t, body).item)
			if err != nil || showTask(t, first).text != note {
				t.Fatal("the exact original note was not delivered", first, err)
			}
			original := recordedUserReplies(t, f)[0]
			if forms.Load() != 1 || original.Accepted || original.Action != action || original.Reason != note {
				t.Fatal("cancelled original form was not preserved", original)
			}
			run, err = f.Show()
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, run.RunID)
			streams.consumerContext = ctx
			streams.consumerWaits, streams.consumerRuns = &consumers, &consumerRuns
			consumer := &workflowConsumer{requests: make(chan app.AdvanceRequest), done: make(chan struct{}), generation: f.InstallationGeneration()}
			key := f.Root() + "\x00" + run.RunID
			incoming := make(chan app.AdvanceRequest)
			consumerRuns.Store(key, &workflowConsumer{requests: incoming, done: consumer.done, generation: consumer.generation})
			session := workflowSession(streams, f)
			session.Subscribe, session.Requests = true, consumer.requests
			interact := session.Interact
			started, release, interactionDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			// A snapshot can read the original question while the drive waits
			// for the connection's existing interaction to settle.
			session.Interact = func(ctx context.Context, owner *app.Application, run app.Run, hold func()) (bool, error) {
				defer close(interactionDone)
				hold()
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return false, ctx.Err()
				}
				return interact(ctx, owner, run, hold)
			}
			consumers.Add(1)
			go func() {
				defer consumers.Done()
				defer close(consumer.done)
				_, _ = f.AdmitAndAdvance(ctx, session)
			}()
			select {
			case <-started:
				defer func() { stop(); consumers.Wait(); <-interactionDone }()
			case <-ctx.Done():
				t.Fatal("the recovering interaction did not start", ctx.Err())
			}
			consumers.Add(1)
			go func() {
				defer consumers.Done()
				select {
				case request := <-incoming:
					consumerRuns.Store(key, consumer)
					observer := app.Session{ObserveOnly: true}
					observer.Respond = func(result app.AdvanceResult, err error) {
						if err != nil || !reflect.DeepEqual(result.Run.PendingAsks, run.PendingAsks) || !request.Session.ResponsePending() {
							t.Error("drive returned before its question was checked or the observer lost the group", err)
						}
						close(release)
					}
					consumer.requests <- request
					consumer.requests <- app.AdvanceRequest{Owner: f, Session: observer}
				case <-ctx.Done():
				}
			}()
			recovered, err := drive("")
			if err != nil || forms.Load() != 1 || showTask(t, recovered) != showTask(t, first) {
				t.Fatal("unacknowledged original response did not recover unchanged", err)
			}
			source := workflowReplySource(original)
			different := original
			different.Reason = "另一份原生回复"
			wrong := run.ReplyDelivery(workflowReplySource(different)["replyDigest"])
			unrelated, err := drive(wrong.Item)
			if err != nil || showTask(t, unrelated) != showTask(t, first) {
				t.Fatal("a different reply source acknowledged the original response", err)
			}
			for range 2 {
				acknowledged, err := drive(showTask(t, recovered).item)
				if err != nil || forms.Load() != 1 || strings.Contains(acknowledged, note) {
					t.Fatal("acknowledged reply was delivered again without another native response", acknowledged, err)
				}
			}
			stop()
			consumers.Wait()
			<-interactionDone
			after, err := f.Show()
			if err != nil || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) {
				t.Fatal("delivery acknowledgement changed the pending decisions", err)
			}
			for path, body := range before {
				current, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, path))
				if err != nil || string(current) != body {
					t.Fatal("delivery acknowledgement changed original evidence", path, err)
				}
			}
			paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, run.RunID, workflowPresentedRepliesPayload))
			if err != nil || len(paths) != 1 {
				t.Fatal("source acknowledgement was not idempotent", paths, err)
			}
			found := false
			for _, path := range paths {
				body, err := os.ReadFile(path)
				var saved map[string]string
				if err != nil || json.Unmarshal(body, &saved) != nil {
					t.Fatal("unreadable delivery evidence", path, err)
				}
				found = found || maps.Equal(saved, source)
			}
			if !found {
				t.Fatal("delivery evidence lost the original source identity")
			}
		})
	}
}
