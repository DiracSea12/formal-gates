package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func permissionScopeMaterial(t *testing.T, root, runID string) string {
	t.Helper()
	job := filepath.Join(root, app.EngineNamespace, runID, "jobs", "original-question")
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-question","method":"session/request_permission","status":"pending","options":[{"optionId":"allow-original","kind":"allow_once"}]}]`)
	return prepareNativePermission(t, root, "original-question", "--run-id", runID)
}

func TestWorkflowServeScopeBindsDefaultRunAndRootAliases(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	material := permissionScopeMaterial(t, root, candidate.Run.RunID)
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	serveWorkflowScope(t, root, func(send func(int, string, any), read func() map[string]json.RawMessage, reply func(json.RawMessage)) {
		send(2, "confirm_control", map[string]any{"root": root, "run": 1, "candidate": position})
		form := read()
		assertScopeMethod(t, form, "elicitation/create")
		for index, alias := range []map[string]any{
			{"candidate": position},
			{"root": ".", "candidate": position},
			{"root": root, "candidate": position},
		} {
			send(3+index, "confirm_conversation", alias)
			assertScopeBusy(t, read(), 3+index)
		}
		reply(form["id"])
		assertScopeResult(t, read(), 2)
		send(6, "confirm_native", map[string]any{"material": material})
		control := read()
		assertScopeMethod(t, control, "formal-gates/nativeControl")
		send(7, "confirm_control", map[string]any{"root": root, "run": 1, "candidate": position})
		assertScopeBusy(t, read(), 7)
		reply(control["id"])
		assertScopeResult(t, read(), 6)
	})
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, candidate.Run.RunID)) {
		t.Fatal("scope resolution changed the original run")
	}
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, candidate.Run.RunID, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	request.RunID = "another-target"
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Select independent original runs by their displayed positions."))
	request.IntakeConfirmationReceipt = writerIntakeReceipt(t, root)
	admission := &app.Admission{RegistryPath: request.AdmissionRegistryPath, Target: request.AdmissionTarget, Root: request.AdmissionRoot, Provider: request.Provider, PackageDigest: request.PackageDigest, InstalledTargetIdentity: request.InstalledTargetIdentity, Generation: request.AdmissionGeneration, Lease: request.AdmissionLease, Token: request.AdmissionToken}
	other, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: request, Admission: admission})
	if err != nil {
		t.Fatal(err)
	}
	otherCandidate, err := other.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, otherPosition, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.RunID, "control"), otherCandidate)
	if err != nil {
		t.Fatal(err)
	}
	serveWorkflowScope(t, root, func(send func(int, string, any), read func() map[string]json.RawMessage, reply func(json.RawMessage)) {
		send(2, "confirm_control", map[string]any{"root": root, "run": 2, "candidate": position})
		first := read()
		assertScopeMethod(t, first, "elicitation/create")
		send(3, "confirm_control", map[string]any{"root": ".", "run": 1, "candidate": otherPosition})
		second := read()
		assertScopeMethod(t, second, "elicitation/create")
		reply(second["id"])
		assertScopeResult(t, read(), 3)
		reply(first["id"])
		assertScopeResult(t, read(), 2)
	})
	call := &toolCall{serveRoot: root, IO: testIO()}
	if call.scope("drive", json.RawMessage(`{}`), host.Call{}) != "" {
		t.Fatal("an ambiguous public selection acquired a run identity")
	}
	result, err := callConfirmationTool("drive", json.RawMessage(`{}`), IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error { return fmt.Errorf("unselected run requested a form") }, root, "")
	if err != nil || len(offeredRuns(result.(harness.MCPToolResult).Text)) != 2 {
		t.Fatal("ambiguous selection lost its original public choices", result, err)
	}
}

func TestDriveContinuationBindsOriginalScopeAndExecution(t *testing.T) {
	for _, provider := range []string{host.Claude, host.Codex} {
		t.Run(provider, func(t *testing.T) {
			f, streams := nativeDriveCaller(t, provider)
			id, root := f.RunID(), f.Root()
			admission, err := app.UnfinishedRunAdmission(root, id)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = f.Dependencies().Start(app.StartOptions{
				Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: *streams.owner, Admission: admission,
				Request: app.StartRequest{RunID: "another-run", Provider: provider, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
			})
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, "another-run")
			call := &toolCall{serveRoot: root, IO: streams}
			for _, invalid := range []map[string]any{
				{"presentation": map[string]any{"shown": "mark"}},
				{"continuation": id, "run": 1},
				{"continuation": id, "reply": map[string]string{"item": "another-run/SHOW/original"}},
			} {
				if _, err := callConfirmationTool("drive", mustJSON(t, invalid), streams, nil, root, ""); err == nil {
					t.Fatal("drive accepted incompatible arguments", invalid)
				}
			}
			raw := mustJSON(t, map[string]string{"continuation": id})
			if scope := call.scope("drive", raw, *streams.nativeCall); !strings.HasSuffix(scope, "\x00"+id) {
				t.Errorf("original run lost its scope: %q", scope)
			}
			result, err := callConfirmationTool("drive", raw, streams, nil, root, "")
			if err != nil {
				t.Fatal(err)
			}
			reply := hostAnswer(t, result, nil)
			if _, answered := reply.Runs[id]; !answered || len(reply.Runs) != 1 || originalOperation(t, reply.issued(), workflow.ExecutionStart).Ref.RunID != id ||
				!reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "another-run")) {
				t.Fatal("the continuation did not exclusively drive the original run", reply)
			}
		})
	}
}

func TestReopeningNativeFormSkipsOtherExecutionTransactions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, run, caller, jobs := pendingChildQuestions(t)
	selected := run.SliceChildren["core"]
	other := jobs[run.SliceChildren["tooling"]]
	directory := filepath.Join(root, app.EngineNamespace, selected)
	var material string
	_, err := harness.RelayNativeInteractions(directory, "original-host", nil, func(value any) error {
		form := value.(*harness.Form)
		form.Action = "cancel"
		material = form.RequestMaterial
		return nil
	}, nil)
	if !errors.Is(err, harness.ErrNativeFormDismissed) || material == "" {
		t.Fatal("missing dismissed question", err)
	}
	if closed, err := harness.DismissedNativeForms(filepath.Join(root, app.EngineNamespace, other.Ref.RunID)); err != nil || len(closed) != 0 {
		t.Fatal("the dismissed form must not belong to a sibling run", closed, err)
	}
	owner, err := testDependencies().Open(root, selected)
	if err != nil {
		t.Fatal(err)
	}
	current, err := owner.Show()
	if err != nil {
		t.Fatal(err)
	}
	work, err := workflowRunWork(IO{}, owner, current)
	if err != nil {
		t.Fatal(err)
	}
	raw := mustJSON(t, map[string]any{"reply": reopenDecisionReply(t, workflowConsumptionText(workflowConsumption{Work: work}), selected)})
	call := &toolCall{serveRoot: root, IO: IO{Application: testDependencies(), Services: testExecutionServices(), nativeCall: &caller}}
	drive := func(input json.RawMessage) (reply harness.MCPToolResult, _ error) {
		value, err := callConfirmationTool("drive", input, call.IO, func(any) error { return fmt.Errorf("unexpected unshown form") }, root, "")
		if err != nil {
			return reply, err
		}
		return value.(harness.MCPToolResult), nil
	}
	unlock, err := coordination.AcquirePath(filepath.Join(other.Directory, "interaction-answer.lock"), "other sender")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var reopened harness.MCPToolResult
	go func() {
		if scope := call.scope("drive", raw, caller); !strings.HasSuffix(scope, "\x00"+selected) {
			done <- fmt.Errorf("incorrect form scope %q", scope)
			return
		}
		var err error
		reopened, err = drive(raw)
		done <- err
	}()
	// The question reopens while the sibling still delivers its own answer;
	// the returned step reads the sibling once that delivery ends.
	reopenedBeside := false
	for deadline := time.Now().Add(5 * time.Second); !reopenedBeside && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		closed, err := harness.DismissedNativeForms(directory)
		if err != nil {
			t.Fatal(err)
		}
		reopenedBeside = len(closed) == 0
	}
	unlock()
	if err := <-done; err != nil || !reopenedBeside {
		t.Fatal("reopening one child waited on another", err)
	}
	questionsOf := func(reply harness.MCPToolResult) map[string]string {
		questions := map[string]string{}
		for _, work := range replyWork(reply.Text) {
			id, _, err := app.WorkIdentity(work.item)
			if err != nil || work.kind != app.WorkShow {
				t.Fatal("unexpected question", work, err)
			}
			questions[id] = work.item
		}
		return questions
	}
	original := questionsOf(reopened)[selected]
	if _, parent := reopened.Program.(workflowHostFacts).Runs[run.RunID]; original == "" || !parent {
		t.Fatal("reopen lost the original question or its parent", reopened)
	}
	next, err := drive(mustJSON(t, map[string]any{"run": 1}))
	if err != nil {
		t.Fatal(err)
	}
	questions := questionsOf(next)
	if questions[selected] != original || questions[other.Ref.RunID] == "" {
		t.Fatal("the next drive lost the sibling or replaced the reopened question", questions)
	}
	var statuses []map[string]any
	if err := readJSONFileInto(filepath.Join(jobs[selected].Directory, "interaction-status.json"), &statuses); err != nil ||
		len(statuses) != 2 || statuses[1]["request_id"] != "original-question" || statuses[1]["status"] != "form-reopened" {
		t.Fatal("missing original reopen record", statuses, err)
	}
}

func TestWorkflowServeScopeUsesOriginalChildControlTarget(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	commitWorkflowInputs(t, root)
	base, err := (vcs.ExecRunner{}).Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	workflowSplitFixture(t, f, root)
	reviseWorkflowSliceDeliverables(t, f, root)
	runs, err := f.ControlRuns()
	if err != nil || len(runs) != 3 {
		t.Fatal("expected the original parent and its two children", err)
	}
	positions := make([]int, 2)
	for index, child := range runs[1:] {
		owner, err := testDependencies().Open(root, child.RunID)
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := owner.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		_, positions[index], err = app.SaveOriginalCandidate(workflowPayloadDirectory(root, runs[0].RunID, "control"), candidate)
		if err != nil {
			t.Fatal(err)
		}
	}
	material := permissionScopeMaterial(t, root, runs[1].RunID)
	serveWorkflowScope(t, root, func(send func(int, string, any), read func() map[string]json.RawMessage, reply func(json.RawMessage)) {
		send(2, "confirm_control", map[string]any{"root": root, "run": 1, "candidate": positions[0]})
		first := read()
		assertScopeMethod(t, first, "elicitation/create")
		send(3, "confirm_native", map[string]any{"root": ".", "material": material})
		assertScopeBusy(t, read(), 3)
		send(5, "confirm_native", map[string]any{"root": root, "run": 1, "material": material})
		assertScopeBusy(t, read(), 5)
		send(4, "confirm_control", map[string]any{"candidate": positions[1]})
		second := read()
		assertScopeMethod(t, second, "elicitation/create")
		reply(second["id"])
		assertScopeResult(t, read(), 4)
		reply(first["id"])
		assertScopeResult(t, read(), 2)
	})
}

// The transport uses the CLI's real project/run resolver. The peer keeps each
// form or native-control operation pending until its own response arrives.
func serveWorkflowScope(t *testing.T, root string, exercise func(func(int, string, any), func() map[string]json.RawMessage, func(json.RawMessage))) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	defer input.Close()
	defer feed.Close()
	defer output.Close()
	defer writer.Close()
	go func() { <-ctx.Done(); input.Close(); output.Close() }()
	channel := &harness.HostChannel{WorkflowScope: (&toolCall{serveRoot: root, IO: testIO()}).scope}
	var diagnostics bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- harness.ServeToolsWithContext(ctx, input, writer, &diagnostics, nil, func(callCtx context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name == "confirm_native" {
				return channel.NativeControl(callCtx, map[string]any{"operation": "confirm", "arguments": raw})
			}
			form := &harness.Form{Message: string(raw), RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
			if err := confirm(form); err != nil {
				return nil, err
			}
			return map[string]any{"arguments": raw, "content": form.Content}, nil
		}, nil, channel)
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	write := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]json.RawMessage {
		t.Helper()
		var frame map[string]json.RawMessage
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	write(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "experimental": map[string]any{"formal-gates/nativeControl": map[string]any{"provider": host.DeepSeek, "version": 2}}}}})
	read()
	exercise(func(id int, name string, arguments any) {
		write(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": map[string]any{"formal-gates/related-request-id": id}}})
	}, read, func(id json.RawMessage) {
		write(map[string]any{"id": id, "result": map[string]any{"action": "accept", "content": map[string]any{"request": id}}})
	})
	feed.Close()
	if code := <-done; code != 0 {
		t.Fatal("serve failed", code, diagnostics.String())
	}
}

func assertScopeMethod(t *testing.T, frame map[string]json.RawMessage, method string) {
	t.Helper()
	var actual string
	if json.Unmarshal(frame["method"], &actual) != nil || actual != method {
		t.Fatalf("expected original %s request, got %s", method, mustJSON(t, frame))
	}
}

func assertScopeBusy(t *testing.T, frame map[string]json.RawMessage, id int) {
	t.Helper()
	if string(frame["id"]) != fmt.Sprint(id) || !bytes.Contains(frame["error"], []byte(`"code":-32000`)) {
		t.Fatalf("expected same-target busy for %d, got %s", id, mustJSON(t, frame))
	}
}

func assertScopeResult(t *testing.T, frame map[string]json.RawMessage, id int) {
	t.Helper()
	if string(frame["id"]) != fmt.Sprint(id) || !bytes.Contains(frame["result"], []byte(`"isError":false`)) {
		t.Fatalf("original response did not reach call %d: %s", id, mustJSON(t, frame))
	}
}
