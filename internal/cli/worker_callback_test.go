package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"

	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkerTerminalWakesOnlyForNewOriginalStart(t *testing.T) {
	f, root, streams := nativeConsumer(t, host.DeepSeek, `["fixture","fixture"]`, "")
	caller := *streams.nativeCall
	ready, err := f.AdmitAndAdvance(context.Background(), app.Session{Provider: caller.Provider, Parent: caller.Session, Caller: runController(t, f),
		ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }})
	if err != nil || len(ready.Operations) != 1 || ready.Operations[0].Kind != workflow.ExecutionStart {
		t.Fatal("fixture needs one original native start", ready.Operations, err)
	}
	issued := ready.Operations[0]
	ctx, cancel := context.WithCancel(context.Background())
	var waits sync.WaitGroup
	defer func() { cancel(); waits.Wait() }()
	streams.Context, streams.consumerContext, streams.consumerWaits, streams.consumerRuns = ctx, ctx, &waits, &sync.Map{}
	streams.Stdout, streams.Stderr = io.Discard, io.Discard
	wakes := make(chan app.NativeStartRequirement, 2)
	streams.nativeWake = func(_ context.Context, wake app.NativeStartRequirement) error {
		wakes <- wake
		return nil
	}
	streams.Application.VerifyExecutionObservation = func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, actual host.Call) (workflow.ExecutionObservation, error) {
		body, err := os.ReadFile(fact.Source)
		expected, _ := json.Marshal(fact)
		if actual != caller || op.Ref != issued.Ref || op.RequestDigest != issued.RequestDigest || err != nil || !bytes.Equal(body, expected) {
			return fact, errors.New("observation is not from the original native child and parent")
		}
		return fact, nil
	}
	handle, err := json.Marshal(host.Invocation{Provider: issued.Provider, Parent: issued.Parent, Session: issued.Locator,
		RunID: "original-activation", Transcript: filepath.Join(issued.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(issued.Directory, "native-events.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	observe := func(kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) hostReply {
		t.Helper()
		fact := workflow.ExecutionObservation{Ref: issued.Ref, RequestDigest: issued.RequestDigest, Kind: kind, Cause: cause,
			EventID: issued.Ref.ExecutionID + ":" + string(kind), Source: filepath.Join(issued.Directory, "native-"+string(kind)+".json"),
			Reference: workflow.NativeHandle{Provider: issued.Provider, Payload: handle}}
		body, _ := json.Marshal(fact)
		mustWriteCLI(t, fact.Source, string(body))
		value, err := callWorkflowWorker(workflowWorkerInput{Root: root, RunID: issued.Ref.RunID, Operation: "observe", Execution: issued.Ref, Observation: fact}, streams)
		result := hostAnswer(t, value, err)
		if result.Acceptance != "ACCEPTED" || result.Binding == nil {
			t.Fatalf("original observation was not admitted: %+v %v", result, err)
		}
		return result
	}
	observe(workflow.ExecutionStarted, "")
	select {
	case wake := <-wakes:
		t.Fatalf("nonterminal observation woke the parent: %+v", wake)
	default:
	}
	ended := observe(workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	select {
	case wake := <-wakes:
		if wake != (app.NativeStartRequirement{Root: f.Root(), RunID: issued.Ref.RunID, Provider: caller.Provider, Parent: caller.Session}) {
			t.Fatalf("accepted terminal reverse request differs from its original owner: %+v", wake)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("accepted terminal did not notify the negotiated connection")
	}
	if !ended.Binding.Released || len(ended.Operations) != 0 {
		t.Fatal("accepted terminal lost its binding or granted new start authority", ended.Binding, ended.Operations)
	}
	revision := currentRun(t, f).Revision
	observe(workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	if current := currentRun(t, f).Revision; current != revision {
		t.Fatal("receipt replay changed the original admission", revision, current)
	}
	select {
	case wake := <-wakes:
		t.Fatalf("receipt replay repeated the original reverse request: %+v", wake)
	case <-time.After(550 * time.Millisecond):
	}
}

func workerCallbackApplication(t *testing.T, provider string, installed ...bool) (*app.Application, app.Session) {
	return workerCallbackApplicationWithOwner(t, host.Codex, provider, len(installed) != 0 && installed[0])
}

func workerCallbackApplicationWithOwner(t *testing.T, owner, provider string, installed bool) (*app.Application, app.Session) {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, owner, provider)
	document := "# Delivery\n\n## 需求点\n\n### REQ-001：命令\n\n#### 要求\n命令验证输入。\n\n#### 验收条件\n- AC-001：正常输入成功，错误输入拒绝。\n\n#### 来源\n用户要求。\n"
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "execution", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "execution", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: provider}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "execution", nil); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...)
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Original input")
	base := git("rev-parse", "HEAD")
	registry, target, generation, lease, token := testkit.Installation(t, root, "execution-target", "sha256:execution-package", owner)
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"prompts", "gates"} {
		if err := filepath.WalkDir(filepath.Join(source, directory), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, _ := filepath.Rel(source, path)
			destination := filepath.Join(target, relative)
			if entry.IsDir() {
				return os.MkdirAll(destination, 0700)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(destination, body, 0600)
		}); err != nil {
			t.Fatal(err)
		}
	}
	admission := &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: owner, PackageDigest: "sha256:execution-package", InstalledTargetIdentity: "execution-target", Generation: generation, Lease: lease, Token: token}
	dependencies := app.Dependencies{ResolveInstallation: func(a app.Admission) (app.Admission, vcs.RuntimeFiles, error) {
		return a, vcs.RuntimeFiles{}, nil
	}, NativeExecutionBinding: harness.NativeBinding, NativeConfigRoot: harness.NativeConfigRoot, WorkerTools: harness.WorkerToolDeclarations}
	if installed {
		source := writeInstallSource(t, "Execution fixture")
		if err := os.Remove(filepath.Join(source, "prompts", "actions", "sample-action.md")); err != nil {
			t.Fatal(err)
		}
		home, err = os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		original := os.Args[0]
		os.Args[0] = filepath.Join(home, ".local", "bin", installTestBinaryName())
		t.Cleanup(func() { os.Args[0] = original })
		for _, bootstrap := range []bool{false, true} {
			_, err := installation.Install(installation.InstallOptions{Source: source, Host: owner, Scope: "global", Force: !bootstrap, Bootstrap: bootstrap})
			if err != nil {
				t.Fatal(err)
			}
		}
		registered, err := installation.ResolveEngineAdmission(root, "")
		if err != nil {
			t.Fatal(err)
		}
		admission = &app.Admission{RegistryPath: registered.RegistryPath, Target: registered.Target, Root: root, Provider: registered.Provider, PackageDigest: registered.PackageDigest, InstalledTargetIdentity: registered.RecordID, Generation: registered.Generation, Lease: registered.Lease, Token: registered.Token}
		dependencies.ResolveInstallation = installation.ResolveRunInstallation
	}
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err == nil {
		err = app.CompleteIntakeClarification(&preview.IntakeCandidate)
	}
	if err == nil {
		err = app.IdentifyIntake(&preview.IntakeCandidate)
	}
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := app.SaveOriginalCandidate(directory, preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.SelectIntake(context.Background(), root, intakePath, "execution", func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
	f, _, err := dependencies.Start(app.StartOptions{Root: root, Capacity: 2, Admission: admission, Owner: controllerBinding(root, owner, callbackOwnerSession), Request: app.StartRequest{RunID: "execution-run", Provider: owner, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	session := app.Session{Provider: owner, Parent: callbackOwnerSession, ReceiveOperations: func() bool { return true }}
	if owner == host.Codex && provider == host.Codex {
		session.Caller = codexControllerCall(t, f, session.Parent)
	}
	return f, session
}

func TestWorkerObservePublishesOriginalOperationsWhileNativeFormWaits(t *testing.T) {
	workerCallbackScenario(t, false, false)
}

func TestHostedConnectionObservesLateNativeQuestionWithoutWorkflowRevision(t *testing.T) {
	workerCallbackScenario(t, true, false)
}

const workerPendingQuestion = `[{"connection":1,"request_id":"original-question","method":"item/tool/requestUserInput","status":"pending","questions":[{"id":"original-answer","question":"Choose actual content"}]}]`

func startWorkerQuestionJob(t *testing.T, root, runID string, late bool) string {
	t.Helper()
	path := filepath.Join(root, app.EngineNamespace, runID, "jobs", "original-question", "interaction-pending.json")
	pending := workerPendingQuestion
	if late {
		pending = "[]"
	}
	writeLiveNativePendingCLI(t, host.Codex, path, pending)
	return path
}

func publishLateWorkerQuestion(t *testing.T, f *app.Application, path string) uint64 {
	t.Helper()
	// Let the original call and its file notifications settle before the worker asks.
	time.Sleep(600 * time.Millisecond)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Publish(path, []byte(workerPendingQuestion), 0600, false); err != nil {
		t.Fatal(err)
	}
	return before.Revision
}

func TestDSHConnectionDisplaysLateNativeQuestionWithoutDrive(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, target, init := nativeConfirmationFixture(t)
	root := f.Root()
	parent := host.Call{Provider: host.DeepSeek, Session: feedbackParent}
	ready, err := f.AdmitAndAdvance(t.Context(), app.Session{Provider: parent.Provider, Parent: parent.Session, Caller: runController(t, f),
		ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	op := originalOperation(t, ready.Operations, workflow.ExecutionStart)
	if op.Provider != parent.Provider || op.Parent != parent.Session {
		t.Fatal("missing the original DSH worker", op.Provider, op.Parent)
	}
	streams := IO{Application: f.Dependencies(), Services: testExecutionServices(), Context: t.Context(),
		nativeSource: &workflowNativeSource{Session: parent.Session}, nativeCall: &parent}
	workerBindingSource(t, root, streams, op, "review")
	pending := startWorkerQuestionJob(t, root, op.Ref.RunID, true)

	request, read, send, closeConnection := workflowConfirmationWire(t, root, target, init)
	defer closeConnection()
	args := map[string]any{"operation": "operations", "root": root, "parent": feedbackParent}
	request(2, "tools/call", nativeConfirmationCall(root, "worker", feedbackParent, args, 2))
	if facts := replyFacts(t, nativeConfirmationReply(t, read(), 2, false)); facts.Runs[op.Ref.RunID] == nil {
		t.Fatal("worker subscription missed the original run", facts)
	}
	before := publishLateWorkerQuestion(t, f, pending)
	message, failed := nativeConfirmationDisplay(t, read(), "Choose actual content")
	send(map[string]any{"id": message, "result": map[string]any{"ok": false}})
	drive := map[string]any{"root": root, "run": 1}
	request(3, "tools/call", nativeConfirmationCall(root, "drive", feedbackParent, drive, 3))
	frame := read()
	if frame["method"] == harness.NativeConfirmationDisplay {
		send(map[string]any{"id": frame["id"], "result": map[string]any{"ok": true}})
		nativeConfirmationReply(t, read(), 3, false)
		t.Fatal("drive repeated the late question before reporting its delivery failure")
	}
	rejected := replyText(t, nativeConfirmationReply(t, frame, 3, false))
	if !strings.Contains(rejected, "确认正文投递失败，原决定仍待处理。宿主未确认投递。") {
		t.Fatal("drive lost the late question's delivery failure", rejected)
	}
	request(4, "tools/call", nativeConfirmationCall(root, "drive", feedbackParent, drive, 4))
	message, receipt := nativeConfirmationDisplay(t, read(), "Choose actual content")
	if receipt == failed {
		t.Fatal("retry reused the failed receipt")
	}
	send(map[string]any{"id": message, "result": map[string]any{"ok": true}})
	nativeConfirmationReply(t, read(), 4, false)
	if after, err := f.Show(); err != nil || after.Revision != before {
		t.Fatal("late question required a workflow mutation", before, after.Revision, err)
	}
}

func TestParentHookReusesConnectionConsumerWhileOriginalFormWaits(t *testing.T) {
	workerCallbackScenario(t, false, true)
}

func TestParentHookStartsConnectionConsumerWithOriginalCaller(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	path := filepath.Join(f.Root(), "original-parent.jsonl")
	record, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{"id": session.Parent, "source": "cli"}})
	if err := os.WriteFile(path, append(record, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var waits sync.WaitGroup
	defer func() { cancel(); waits.Wait() }()
	key := f.Root() + "\x00execution-run"
	started := make(chan string, 2)
	streams := IO{Application: f.Dependencies(), Context: ctx, consumerContext: ctx, consumerWaits: &waits, consumerRuns: &sync.Map{}, Stdout: io.Discard, Stderr: io.Discard,
		consumerOwner: func(key string, _ uint64, released bool) {
			if !released {
				started <- key
			}
		}}
	input := workflowWorkerInput{Root: f.Root(), Operation: "hook", workflowNativeHook: workflowNativeHook{
		Event: "Stop", RootSession: session.Parent, Turn: session.Caller.Turn, Transcript: path,
	}}
	streams.nativeMetadata = mustJSON(t, map[string]any{"threadId": "another-session", "progressToken": 1})
	if _, err := callWorkflowWorker(input, streams); err == nil || !strings.Contains(err.Error(), "original parent Stop calling scope is unavailable") {
		t.Fatal("Stop accepted a different calling session", err)
	}
	streams.nativeMetadata = mustJSON(t, map[string]any{"threadId": session.Parent, "progressToken": 1})
	stop := func(streams IO) {
		t.Helper()
		value, err := callWorkflowWorker(input, streams)
		if output, ok := value.(map[string]any); err != nil || !ok || len(output) != 0 {
			t.Fatalf("Stop returned more than an empty hook output: %s %v", mustJSON(t, value), err)
		}
	}
	stop(streams)
	select {
	case run := <-started:
		if run != key {
			t.Fatal("Stop started a consumer for another run", run)
		}
	default:
		t.Fatal("Stop did not start the original parent's consumer")
	}
	operations, err := nativeConsumerOperations(f)
	if err != nil || len(operations) != 0 {
		t.Fatal("Stop claimed native execution without its original receiver", operations, err)
	}

	// A consumer already serving the run receives the hook's own session.
	active := &workflowConsumer{requests: make(chan app.AdvanceRequest), generation: f.InstallationGeneration()}
	streams.consumerRuns = &sync.Map{}
	streams.consumerRuns.Store(key, active)
	received := make(chan app.Session, 1)
	waits.Add(1)
	go func() {
		defer waits.Done()
		select {
		case request := <-active.requests:
			received <- request.Session
			run, err := f.Show()
			request.Session.Respond(app.AdvanceResult{Run: run}, err)
		case <-ctx.Done():
		}
	}()
	stop(streams)
	want := host.Call{Provider: host.Codex, Session: session.Parent, Turn: input.Turn}
	if actual := <-received; actual.Caller != want || actual.Provider != host.Codex || actual.Parent != session.Parent || actual.ReceiveOperations != nil {
		t.Fatalf("Stop lost its verified caller or gained an operation receiver: %+v", actual.Caller)
	}
}

func claimWorkerQuestionDisplay(t *testing.T, drive IO, run workflowInlineRun) *workflowInlineReceipt {
	t.Helper()
	drive.inlineConfirmation = &workflowInlineConfirmation{}
	arguments := mustJSON(t, map[string]any{"root": run.root, "run": 1})
	reply, err := callConfirmationTool("drive", arguments, drive, nil, run.root, "")
	display := drive.inlineConfirmation.display
	if err != nil || display == nil || display.run != run || !strings.Contains(display.body, "Choose actual content") {
		t.Fatal("original question did not wait for its display", display, reply, err)
	}
	receipts := workflowInlineReceipts{}
	card := receipts.publish(display, "drive", arguments, nil, *drive.nativeCall, reply.(harness.MCPToolResult), true)
	token := card.Metadata[workflowConfirmationMetadata].(map[string]string)["receipt"]
	receipt, err := receipts.claim(token, drive.nativeCall.Session, false, drive.Application)
	if err != nil || receipt == nil {
		t.Fatal("original connection could not claim display receipt", err)
	}
	return receipt
}

func workerCallbackScenario(t *testing.T, questionAfterReply, parentHook bool) {
	f, session := workerCallbackApplication(t, host.Codex, true)
	original, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil || len(original.Operations) != 1 {
		t.Fatalf("original Start not issued: %+v %v", original.Blocked, err)
	}
	operation := original.Operations[0]
	pending := startWorkerQuestionJob(t, f.Root(), operation.Ref.RunID, questionAfterReply)
	payload, _ := json.Marshal(host.Invocation{Provider: host.Codex, Parent: session.Parent, Session: "original-child", Transcript: filepath.Join(operation.Directory, "original-native.jsonl")})
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: "original-native-start", Source: filepath.Join(operation.Directory, "original-native.jsonl"), Kind: workflow.ExecutionStarted, Reference: workflow.NativeHandle{Provider: host.Codex, Payload: payload}}
	native, _ := json.Marshal(fact)
	if err := os.WriteFile(fact.Source, native, 0600); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AdmitAndAdvance(context.Background(), session, event); err != nil {
		t.Fatal(err)
	}
	message, err := f.QueueWorkerMessage(1, "Keep the original task context")
	if err != nil {
		t.Fatal(err)
	}
	dependencies := f.Dependencies()
	dependencies.VerifyExecutionObservation = func(op workflow.ExecutionOperation, value workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		body, err := os.ReadFile(value.Source)
		if err != nil || !bytes.Equal(body, native) || op.Ref != operation.Ref || op.RequestDigest != operation.RequestDigest || caller.Session != session.Parent {
			return value, errors.New("different original native callback")
		}
		return value, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	var waits sync.WaitGroup
	defer func() { cancel(); waits.Wait() }()
	arrived := make(chan struct{}, 1)
	var forms atomic.Int32
	scope := f.Root() + "\x00" + operation.Ref.RunID
	streams := IO{Application: dependencies, Context: ctx, consumerContext: ctx, consumerWaits: &waits, consumerRuns: &sync.Map{}, Stdout: io.Discard, Stderr: io.Discard, nativeCall: &host.Call{Provider: host.Codex, Session: session.Parent}, nativeSource: &workflowNativeSource{Session: session.Parent, Transport: codexCodeModeTransport}, confirmationChannel: host.ConfirmationHostPermission}
	observe := workflowWorkerInput{Root: f.Root(), RunID: operation.Ref.RunID, Operation: "observe", Execution: operation.Ref, Observation: fact}
	streams.nativeConfirmation = func(wait context.Context, owner string, value any) error {
		if owner != scope || value.(*harness.Form).Message != workerInputFormMessage {
			t.Error("connection received a different question", owner, value)
		}
		forms.Add(1)
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-wait.Done()
		return wait.Err()
	}
	type reply struct {
		value any
		err   error
	}
	completed := make(chan reply, 1)
	go func() {
		value, err := callWorkflowWorker(observe, streams)
		completed <- reply{value, err}
	}()
	var result hostReply
	select {
	case got := <-completed:
		result = hostAnswer(t, got.value, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker observe held issued operations behind a form")
	}
	send := originalOperation(t, result.issued(), workflow.ExecutionSend)
	if send.Ref != operation.Ref || send.MessageID != message.ID || send.Message != message.Text {
		t.Fatalf("callback did not carry independent issued Send: %+v", result.Operations)
	}
	consumer, ok := streams.consumerRuns.Load(scope)
	if !ok {
		t.Fatal("worker callback did not retain its run consumer")
	}
	var pendingRevision uint64
	if questionAfterReply {
		// Settle Send before measuring the revision of the independent question.
		accepted := fact
		accepted.Kind, accepted.EventID, accepted.MessageID = workflow.ExecutionMessageAccepted, "original-send-accepted", send.MessageID
		accepted.Source = filepath.Join(send.Directory, "original-send.json")
		submitOperationFact(t, f, accepted)
		pendingRevision = publishLateWorkerQuestion(t, f, pending)
	}
	// The foreground MCP App request carries no Code Mode operation receiver.
	drive := streams
	drive.nativeTool, drive.nativeSource = "drive", nil
	receipt := claimWorkerQuestionDisplay(t, drive, workflowInlineRun{f.Root(), operation.Ref.RunID})
	if forms.Load() != 0 {
		t.Fatal("original question opened before its display receipt")
	}
	drive.inlineConfirmation = &workflowInlineConfirmation{receipt: receipt, callback: receipt}
	waits.Add(1)
	go func() {
		defer waits.Done()
		value, err := callConfirmationTool(receipt.name, receipt.arguments, drive, nil, f.Root(), "")
		completed <- reply{value, err}
	}()
	select {
	case <-arrived:
		if current, _ := streams.consumerRuns.Load(scope); current != consumer {
			t.Fatal("display receipt replaced the original run consumer")
		}
	case got := <-completed:
		t.Fatal("display receipt returned before the original form opened", got.value, got.err)
	case <-time.After(5 * time.Second):
		t.Fatalf("original form was not retained by connection: %s", result.text)
	}
	if questionAfterReply {
		run, err := f.Show()
		if err != nil || run.Revision != pendingRevision {
			t.Fatal("late native question incorrectly required a workflow mutation", run.Revision, pendingRevision, err)
		}
	}
	for range 3 {
		if parentHook {
			path := filepath.Join(f.Root(), "original-parent.jsonl")
			record, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{"id": session.Parent, "source": "cli"}})
			if err := os.WriteFile(path, append(record, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			streams.nativeCall.Turn = "original-parent-turn"
			input := workflowNativeHook{Event: "Stop", RootSession: session.Parent, Turn: streams.nativeCall.Turn, Transcript: path}
			done := make(chan error, 1)
			go func() { _, err := callWorkflowNativeHook(f.Root(), input, streams); done <- err }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				cancel()
				<-done
				t.Fatal("parent hook reopened or waited on the connection's original form")
			}
		} else if _, err := callWorkflowWorker(observe, streams); err != nil {
			t.Fatal(err)
		}
	}
	if forms.Load() != 1 {
		t.Fatalf("repeated callbacks opened %d forms for the same original question", forms.Load())
	}
	cancel()
	waits.Wait()
	if body, err := os.ReadFile(pending); err != nil || !bytes.Contains(body, []byte(`"pending"`)) {
		t.Fatalf("EOF lost the original native question: %s %v", body, err)
	}
}

func TestDiagnosticDriveAdvancesFactsWithoutClaimingNativeWork(t *testing.T) {
	f, _ := workerCallbackApplication(t, "zcode", true)
	dependencies := f.Dependencies()
	var native atomic.Int32
	dependencies.PerformExecution = func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		native.Add(1)
		return workflow.ExecutionObservation{}, errors.New("diagnostic started native work")
	}
	var output bytes.Buffer
	streams := IO{Application: dependencies, Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard}
	code, err := runWorkflowDrive([]string{"--root", f.Root(), "--run-id", "execution-run", "--single-step", "--machine"}, streams)
	if code != 0 || err != nil {
		t.Fatal("diagnostic CLI failed", code, err)
	}
	var run app.Run
	if err := json.Unmarshal(output.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.RunID != "execution-run" || len(run.PendingActions) == 0 || len(run.WorkerMaterials) == 0 {
		t.Fatal("diagnostic omitted original ready facts")
	}
	operations, err := nativeConsumerOperations(f)
	if err != nil || len(operations) != 0 || native.Load() != 0 {
		t.Fatal("diagnostic claimed or executed a native worker", operations, native.Load(), err)
	}
}

func TestWorkerCallbackScopeUsesItsExactRun(t *testing.T) {
	f, _ := workerCallbackApplication(t, host.Codex)
	call := &toolCall{serveRoot: f.Root(), IO: IO{Application: f.Dependencies()}}
	root, err := panel.CanonicalRoot(f.Root())
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []workflowWorkerInput{
		{RunID: "execution-run"},
		{Execution: workflow.ExecutionRef{RunID: "execution-run"}},
		{RunID: "another-run", Execution: workflow.ExecutionRef{RunID: "execution-run"}},
		{RunID: "another-run"},
	} {
		input.Root, input.Operation = f.Root(), "observe"
		run := input.runID()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		scope := call.scope("worker", raw, host.Call{})
		if run == "execution-run" && scope != root+"\x00"+run {
			t.Fatalf("scope lost exact run: %q", scope)
		}
		if run != "execution-run" && scope != "" {
			t.Fatalf("scope guessed another run: %q", scope)
		}
	}
}

func TestDiagnosticSubmitAcceptsOriginalResultAndReleasesNextDutyWithoutNativeCalls(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex, true)
	first, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil || len(first.Operations) != 1 {
		t.Fatal("initial execution unavailable", first.Blocked, err)
	}
	op := first.Operations[0]
	handle, _ := json.Marshal(host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Ref.ExecutionID, Transcript: filepath.Join(op.Directory, "original-events.jsonl")})
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: handle}, Kind: workflow.ExecutionStarted, EventID: "original-start", Source: filepath.Join(op.Directory, "original-event.json")}
	submitFact := func() {
		t.Helper()
		body, _ := json.Marshal(fact)
		if err := os.WriteFile(fact.Source, body, 0600); err != nil {
			t.Fatal(err)
		}
		event, err := workflow.NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	submitFact()
	answer := []byte(`{"findings":[]}`)
	source := map[string]any{"identity": op.Ref.ExecutionID, "answer": json.RawMessage(answer)}
	sourcePath := filepath.Join(op.Directory, "source.json")
	materialPath := filepath.Join(t.TempDir(), "material-reference.json")
	write := func(path string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(sourcePath, source)
	write(materialPath, op.Material)
	dependencies := f.Dependencies()
	dependencies.WorkerResultEvidence = func(provider, directory string, original map[string]any) (worker.ResultSource, error) {
		if provider != op.Provider || directory != op.Directory || original["identity"] != op.Ref.ExecutionID {
			return worker.ResultSource{}, errors.New("different original result")
		}
		return worker.ResultSource{Identity: op.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
	}
	var native atomic.Int32
	dependencies.PerformExecution = func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		native.Add(1)
		return workflow.ExecutionObservation{}, errors.New("diagnostic invoked native work")
	}
	var output bytes.Buffer
	streams := IO{Application: dependencies, Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard}
	args := []string{"--root", f.Root(), "--run-id", op.Ref.RunID, "--worker-material", materialPath, "--native-source", sourcePath, "--native-directory", op.Directory, "--single-step", "--machine"}
	if code, err := runWorkflowSubmit(args, streams); code != 0 || err != nil {
		t.Fatal("diagnostic result submit", code, err)
	}
	if native.Load() != 0 {
		t.Fatal("diagnostic result called native transport")
	}
	fact.Kind, fact.Cause, fact.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-end"
	submitFact()
	checks := review.RequiredVerificationChecks()
	verification := make([]string, len(checks))
	for i, check := range checks {
		verification[i] = "Checked original review: " + check
	}
	raw, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: raw.ReviewVerifications[0].Digest, Verification: verification}})
	if err != nil {
		t.Fatal(err)
	}
	candidatePath := filepath.Join(t.TempDir(), "original-verification.json")
	write(candidatePath, candidate)
	output.Reset()
	if code, err := runWorkflowSubmit([]string{"--root", f.Root(), "--run-id", op.Ref.RunID, "--confirmation", candidatePath, "--single-step", "--machine"}, streams); code != 0 || err != nil {
		t.Fatal("diagnostic verification submit", code, err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if len(run.PendingActions) == 0 || len(run.WorkerMaterials) == 0 || len(run.ReviewVerifications) != 0 {
		t.Fatal("accepted facts did not release the next original duty")
	}
	operations, err := nativeConsumerOperations(f)
	if err != nil || len(operations) != 0 || native.Load() != 0 {
		t.Fatal("diagnostic submission claimed or invoked next native work", operations, native.Load(), err)
	}
}
