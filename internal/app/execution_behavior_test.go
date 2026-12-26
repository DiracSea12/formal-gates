package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Execution scenarios exercise the installed application path with original
// materials and native facts; the native transport itself is an explicit fixture.
func executionApplication(t *testing.T, provider string, runProviders ...string) (*Application, Session) {
	t.Helper()
	return ownedExecutionApplication(t, originalParentSession, provider, runProviders...)
}

// ownedExecutionApplication starts the execution run for the given owning
// controller session.
func ownedExecutionApplication(t *testing.T, owner, provider string, runProviders ...string) (*Application, Session) {
	t.Helper()
	runProvider := host.Codex
	if len(runProviders) != 0 {
		runProvider = runProviders[0]
	}
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, runProvider, provider)
	document := "# Delivery\n\n## 需求点\n\n### REQ-001：命令\n\n#### 要求\n命令验证输入。\n\n#### 验收条件\n- AC-001：正常输入成功，错误输入拒绝。\n\n#### 来源\n用户要求。\n"
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "execution", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "execution", nil, func(c *settings.Configuration) error {
		choice := settings.ExecutionChoice{Provider: provider}
		if provider == host.DeepSeek {
			choice.Model = `["fixture","fixture"]`
		}
		c.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			c.Execution[node.ID] = choice
		}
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
	registry, target, generation, lease, token := testkit.Installation(t, root, "execution-target", "sha256:execution-package", runProvider)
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
	admission := &Admission{RegistryPath: registry, Target: target, Root: root, Provider: runProvider, PackageDigest: "sha256:execution-package", InstalledTargetIdentity: "execution-target", Generation: generation, Lease: lease, Token: token}
	resolved, _, resolveErr := testkit.FixtureInstallation(*admission)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	*admission = resolved
	dependencies := Dependencies{NativeConfigRoot: harness.NativeConfigRoot, ResolveInstallation: func(a Admission) (Admission, vcs.RuntimeFiles, error) {
		current, files, err := testkit.FixtureInstallation(a)
		if err != nil {
			return current, files, err
		}
		return current, files, verifyAdmissionSnapshot(current)
	}, NativeExecutionBinding: harness.NativeBinding, WorkerTools: harness.WorkerToolDeclarations}
	preview, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err == nil {
		err = CompleteIntakeClarification(&preview.IntakeCandidate)
	}
	if err == nil {
		err = IdentifyIntake(&preview.IntakeCandidate)
	}
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := SaveOriginalCandidate(directory, preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SelectIntake(context.Background(), root, intakePath, "execution", func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
	f, _, err := dependencies.Start(StartOptions{Root: root, Admission: admission, Owner: controllerBinding(t, runProvider, owner), Request: StartRequest{RunID: "execution-run", Provider: runProvider, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	return f, controlledBy(t, f, Session{Provider: runProvider, Parent: owner, NativeStart: func() bool { return true }, ReceiveOperations: func() bool { return true }})
}

func executionAdvance(t *testing.T, f *Application, session Session, events ...workflow.Event) AdvanceResult {
	t.Helper()
	result, err := f.AdmitAndAdvance(context.Background(), session, events...)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Blocked) != 0 {
		t.Fatalf("advance blocked: %+v", result.Blocked)
	}
	return result
}
func executionStarted(t *testing.T, op workflow.ExecutionOperation) workflow.ExecutionObservation {
	t.Helper()
	session, transcript, agentPath := op.Ref.ExecutionID, filepath.Join(op.Directory, "original-events.jsonl"), ""
	if op.Provider == host.Codex {
		// A Codex child is a native thread: a UUID whose rollout names its spawning parent.
		sum := sha256.Sum256([]byte(op.Ref.ExecutionID))
		h := hex.EncodeToString(sum[:16])
		session = h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
		transcript, agentPath = filepath.Join(op.Directory, "worker-rollout.jsonl"), "/root/"+op.Locator
		meta, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": op.Parent, "agent_path": agentPath}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(transcript, []byte(string(meta)+"\n"+`{"type":"event_msg","payload":{"type":"task_started","turn_id":"child-turn"}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := json.Marshal(host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: session, Transcript: transcript, AgentPath: agentPath})
	if err != nil {
		t.Fatal(err)
	}
	return workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, EventID: op.Ref.ExecutionID + ":started", Source: filepath.Join(op.Directory, "original-events.jsonl"), Kind: workflow.ExecutionStarted, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: payload}}
}
func executionEvent(t *testing.T, fact workflow.ExecutionObservation) workflow.Event {
	t.Helper()
	body, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	return event
}
func onlyExecution(t *testing.T, result AdvanceResult) workflow.ExecutionOperation {
	t.Helper()
	if len(result.Operations) != 1 {
		t.Fatalf("operations=%d, run=%+v, blocked=%v", len(result.Operations), result.Run.Next, result.Blocked)
	}
	return result.Operations[0]
}

func TestExecutionClaimAndInterruptedReplacementPreserveAttempt(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	if op.Kind != workflow.ExecutionStart {
		t.Fatalf("first operation=%s", op.Kind)
	}
	original := op
	material, err := os.ReadFile(op.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	request, err := os.ReadFile(filepath.Join(op.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if definition.Digest(request) != op.RequestDigest || !bytes.Equal(request, op.Request) {
		t.Fatal("request publication differs from claimed bytes")
	}
	for replacement := 0; replacement < 3; replacement++ {
		repeated := onlyExecution(t, executionAdvance(t, f, session))
		if repeated.Kind != workflow.ExecutionObserve || repeated.Ref != op.Ref {
			t.Fatal("claimed execution was started again")
		}
		started := executionStarted(t, op)
		executionAdvance(t, f, session, executionEvent(t, started))
		ended := started
		ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, op.Ref.ExecutionID+":interrupted"
		op = onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
		if op.Kind != workflow.ExecutionStart || op.Ref.AttemptID != original.Ref.AttemptID || op.Ref.Generation != original.Ref.Generation || op.Ref.ExecutionID == ended.Ref.ExecutionID || op.Material != original.Material {
			t.Fatal("interruption changed business identity or did not replace physical execution")
		}
		body, err := os.ReadFile(op.Material.Path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, material) {
			t.Fatal("physical replacement changed immutable material")
		}
	}
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt := state.State.Attempts[original.Ref.AttemptID]
	if attempt.BusinessFailures != 0 || len(attempt.Executions) != 4 {
		t.Fatalf("physical interruption changed business failures: %+v", attempt)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if got := onlyExecution(t, executionAdvance(t, reopened, session)); got.Kind != workflow.ExecutionObserve || got.Ref != op.Ref {
		t.Fatal("reopen reclaimed original start")
	}
}

func TestExecutionTerminalWaitsForFreshNativeStartAuthority(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, original.Ref.ExecutionID+":interrupted"
	observation := executionEvent(t, ended)
	withoutAuthority := session
	withoutAuthority.NativeStart = nil
	result, err := f.AdmitAndAdvance(context.Background(), withoutAuthority, observation)
	want := NativeStartRequirement{Root: f.root, RunID: f.runID, Provider: original.Provider, Parent: original.Parent}
	var waiting bool
	for _, reason := range result.Blocked {
		waiting = waiting || reason == want.Error() && strings.HasSuffix(reason, ". In the original DSH parent session, call drive directly as a foreground tool call.")
	}
	if err != nil || !result.Admitted || result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" || len(result.Operations) != 0 ||
		!waiting {
		t.Fatalf("completion did not expose the original pending start: acceptance=%+v blocked=%+v operations=%+v err=%v", result.Acceptance, result.Blocked, result.Operations, err)
	}
	replayed, err := f.AdmitAndAdvance(context.Background(), withoutAuthority, observation)
	if err != nil || replayed.Admitted || replayed.Acceptance == nil || replayed.Acceptance.EventID != result.Acceptance.EventID ||
		replayed.Acceptance.Revision != result.Acceptance.Revision || len(replayed.Operations) != 0 {
		t.Fatalf("replayed completion changed original duty: acceptance=%+v operations=%+v err=%v", replayed.Acceptance, replayed.Operations, err)
	}
	withAuthority := executionAdvance(t, f, session)
	replacement := onlyExecution(t, withAuthority)
	if len(withAuthority.Blocked) != 0 || replacement.Kind != workflow.ExecutionStart || replacement.Parent != original.Parent ||
		replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Ref.ExecutionID == original.Ref.ExecutionID || replacement.Material != original.Material {
		t.Fatal("fresh original parent did not issue the same business duty", replacement)
	}
	if repeated := onlyExecution(t, executionAdvance(t, f, session)); repeated.Kind != workflow.ExecutionObserve || repeated.Ref != replacement.Ref {
		t.Fatal("original duty was issued more than once", repeated)
	}
}

func TestWaitingStartWakesTheAdvancingConversation(t *testing.T) {
	f, session := ownedExecutionApplication(t, "starting-session", host.Claude, host.Claude)
	session.Parent = "succeeding-session"
	session.Caller.Session = session.Parent
	session.NativeStart = func() bool { return false }
	session.Subscribe = true
	wakes := make(chan NativeStartRequirement, 1)
	session.WakeParent = func(_ context.Context, wake NativeStartRequirement) error {
		wakes <- wake
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, session)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case wake := <-wakes:
		if want := (NativeStartRequirement{Root: f.root, RunID: f.runID, Provider: host.Claude, Parent: session.Parent}); wake != want {
			t.Fatalf("the wake went to %+v, want %+v", wake, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting start did not wake the conversation advancing the run")
	}
}

func TestNativeStartRefusalNamesTheParentEntry(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	session.NativeStart = func() bool { return false }
	result, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil || len(result.Operations) != 0 || len(result.Blocked) != 1 {
		t.Fatalf("a caller without native authority did not keep the original duty: %+v %+v %v", result.Operations, result.Blocked, err)
	}
	descriptor, err := host.Lookup(host.Codex)
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range result.Blocked {
		refusal, entry, _ := strings.Cut(reason, "; original duty remains pending. ")
		if refusal != "HOST_CHILD_PERMISSION_UNAVAILABLE: original parent has no live tool authority for a new execution" || entry != descriptor.ParentEntry(f.root, f.runID) {
			t.Fatalf("refusal does not name the Codex parent entry for the original run: %q", reason)
		}
	}
}

func TestUndispatchedWorkTellsTheUserHowToContinue(t *testing.T) {
	for provider, next := range map[string]string{
		host.Claude: "请退出并重新打开运行这个流程的会话，再说“继续”",
		host.Codex:  "```js\n",
	} {
		t.Run(provider, func(t *testing.T) {
			f, session := executionApplication(t, host.Codex, provider)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(f.root, home, "project", "execution", nil, func(c *settings.Configuration) error {
				c.Execution["product-review"] = settings.ExecutionChoice{Provider: provider}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			session.ReceiveOperations, session.Perform = nil, nil
			result, err := f.AdmitAndAdvance(t.Context(), session)
			if err != nil || len(result.Operations) != 0 || len(result.Blocked) != 1 {
				t.Fatal("work without a receiver was dispatched", result.Operations, result.Blocked, err)
			}
			for _, reason := range result.Blocked {
				if !strings.HasPrefix(reason, "HOST_SUBAGENT_UNAVAILABLE: ") || !strings.Contains(reason, next) {
					t.Fatal("the user cannot tell how to continue", reason)
				}
				if reopen := strings.Contains(reason, "重新打开"); reopen != (provider == host.Claude) {
					t.Fatal("the way to continue does not match the host's declared capabilities", reason)
				}
			}
		})
	}
}

func TestExecutionUnknownCreateRetainsOriginalDuty(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	uncertain := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, EventID: op.Ref.ExecutionID + ":unknown", Source: filepath.Join(op.Directory, "native-error.json"), Kind: workflow.ExecutionStartUncertain, Reason: "original create reply was lost"}
	result, err := f.AdmitAndAdvance(context.Background(), session, executionEvent(t, uncertain))
	if err != nil || result.Blocked[op.Ref.ExecutionID] != uncertain.Reason {
		t.Fatal("unknown create lost original feedback", result.Blocked, err)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	result, err = reopened.AdmitAndAdvance(context.Background(), session)
	if err != nil || result.Blocked[op.Ref.ExecutionID] != uncertain.Reason {
		t.Fatal("reopen lost original create feedback", result.Blocked, err)
	}
	got := onlyExecution(t, result)
	if got.Kind != workflow.ExecutionObserve || got.Ref != op.Ref {
		t.Fatal("uncertain create authorized another start")
	}
	state, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt := state.State.Attempts[op.Ref.AttemptID]
	if len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
		t.Fatal("unknown native create was counted as a business failure")
	}
	started := executionStarted(t, op)
	executionAdvance(t, reopened, session, executionEvent(t, started))
	var child host.Invocation
	if err := json.Unmarshal(started.Reference.Payload, &child); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.WorkerExecution(op.Ref, host.Call{Provider: host.Codex, Session: child.Session}); err != nil {
		t.Fatal("direct original registration did not grant current worker qualification", err)
	}
}

func TestExecutionUnreadMessageFollowsReplacementAndRequiresRead(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	message, err := f.QueueWorkerMessage(1, "Keep the original acceptance condition")
	if err != nil {
		t.Fatal(err)
	}
	delivery := executionAdvance(t, f, session)
	found := false
	for _, operation := range delivery.Operations {
		if operation.Kind == workflow.ExecutionSend && operation.MessageID == message.ID && operation.Ref == op.Ref && operation.Message == message.Text {
			found = true
		}
	}
	if !found {
		t.Fatal("original supplementary text was not issued to its exact execution")
	}
	accepted := started
	accepted.Kind, accepted.EventID, accepted.MessageID = workflow.ExecutionMessageAccepted, "original-send-accepted", message.ID
	executionAdvance(t, f, session, executionEvent(t, accepted))
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if actual := state.State.TaskMessages[message.ID]; actual.Status != "ACCEPTED" || actual.Read || actual.DeliveryID != "" || actual.Source != accepted.Source {
		t.Fatalf("acceptance invented read/ID or lost source: %+v", actual)
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-interrupted"
	next := onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, next)))
	state, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	moved := state.State.TaskMessages[message.ID]
	if moved.Execution != next.Ref || moved.Read || moved.Text != message.Text || len(moved.Deliveries) != 1 || moved.Deliveries[0].Execution != op.Ref || moved.Deliveries[0].Status != "ACCEPTED" {
		t.Fatalf("unread original delivery was lost: %+v", moved)
	}
	f.dependencies.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if provider != next.Provider || directory != next.Directory {
			return "", errors.New("different native invocation")
		}
		return next.Ref.ExecutionID, nil
	}
	read, err := f.dependencies.NativeTaskMessages(next.Directory, next.Ref.ExecutionID, 1)
	if err != nil || len(read) != 1 || read[0].Read {
		t.Fatalf("selection fabricated a read: %+v %v", read, err)
	}
	if err := f.dependencies.ReadNativeMessage(next.Directory, next.Ref.ExecutionID, message.ID, definition.Digest([]byte(message.Text))); err != nil {
		t.Fatal(err)
	}
	state, err = f.engine.Load()
	if err != nil || !state.State.TaskMessages[message.ID].Read {
		t.Fatal("successful worker read was not recorded", err)
	}
	if _, err := f.dependencies.NativeTaskMessages(op.Directory, op.Ref.ExecutionID, 1); err == nil {
		t.Fatal("retired worker read a replacement message")
	}
}

func TestExecutionRetiredUsageUsesExactSourceAndOriginalBytes(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "interrupted-before-usage"
	next := onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
	path := filepath.Join(op.Directory, "metering.jsonl")
	usage := []byte(`{"type":"token_usage_record","payload":{"response_id":"original-response","usage":{"input_tokens":110,"cached_input_tokens":30,"output_tokens":12}}}` + "\n")
	if err := os.WriteFile(path, usage, 0600); err != nil {
		t.Fatal(err)
	}
	f.dependencies.NativeUsageSource = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if provider != host.Codex || directory != op.Directory {
			return "", errors.New("not the original retired source")
		}
		return path, nil
	}
	samples, err := f.executionSamples(nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for source, resolved := range samples.Costs {
		if source.Execution == op.Ref {
			found = true
			if resolved.State != workflow.CostSourceReady || resolved.Usage.InputCacheHitTokens != 30 || resolved.Usage.InputCacheMissTokens != 80 || resolved.Usage.OutputTokens != 12 {
				t.Fatalf("original usage=%+v", resolved)
			}
		}
		if source.Execution == next.Ref && resolved.State != workflow.CostSourcePending {
			t.Fatal("new live execution inherited retired cost")
		}
	}
	if !found {
		t.Fatal("late retired source was not sampled")
	}
	for _, fact := range samples.Facts.Facts {
		if fact.Key == path && fact.Value != definition.Digest(usage) {
			t.Fatal("cost fingerprint differs from parsed bytes")
		}
	}
	executionAdvance(t, f, session)
	executionAdvance(t, f, session)
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if state.State.Cost.TotalInputTokens != 110 || state.State.Cost.OutputTokens != 12 || state.State.Cost.Dispatches[op.Ref.ExecutionID].TotalInputTokens != 110 {
		t.Fatalf("replay duplicated or lost retired usage: %+v", state.State.Cost)
	}
}

func TestExecutionSubscriptionKeepsOneFormAndAdvancesMessages(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	request := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	arrived := make(chan struct{}, 1)
	var forms atomic.Int32
	session.Subscribe = true
	session.Interact = func(ctx context.Context, owner *Application, run Run, hold func()) (bool, error) {
		if len(run.PendingAsks) == 0 {
			return false, nil
		}
		forms.Add(1)
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	messageAccepted := make(chan struct{}, 1)
	session.Perform = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if operation.Ref != op.Ref {
			return workflow.ExecutionObservation{}, errors.New("unexpected native replacement")
		}
		fact := started
		fact.Kind, fact.EventID = workflow.ExecutionRunning, "original-still-running"
		if operation.Kind == workflow.ExecutionSend {
			fact.Kind, fact.EventID, fact.MessageID = workflow.ExecutionMessageAccepted, "supplementary-accepted", operation.MessageID
			select {
			case messageAccepted <- struct{}{}:
			default:
			}
		}
		return fact, nil
	}
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	select {
	case <-arrived:
	case err := <-done:
		t.Fatalf("application exited before original form: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("original form was not opened")
	}
	if _, err := f.QueueWorkerMessage(1, "Independent message while deciding"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-messageAccepted:
	case <-time.After(5 * time.Second):
		t.Fatal("pending form blocked independent native delivery")
	}
	if forms.Load() != 1 {
		t.Fatal("a sibling revision reopened the same pending form")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection EOF did not end its own wait")
	}
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := state.State.Execution(op.Ref)
	if err != nil || execution.Termination() != nil || execution.RetiredReason != "" || execution.StopRequestID != "" {
		t.Fatal("connection cancellation stopped the issued execution", err)
	}
}

func TestExecutionControlErrorsRetainWriterAndOriginalFeedback(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	message, err := f.QueueWorkerMessage(1, "Original supplement")
	if err != nil {
		t.Fatal(err)
	}
	issued := executionAdvance(t, f, session)
	var send workflow.ExecutionOperation
	for _, item := range issued.Operations {
		if item.Kind == workflow.ExecutionSend {
			send = item
		}
	}
	if send.MessageID != message.ID {
		t.Fatal("original message was not issued")
	}
	f.dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		if operation.Ref != op.Ref || operation.Kind != fact.Operation || operation.MessageID != fact.MessageID || operation.ControlRequestID != fact.ControlRequestID {
			return fact, errors.New("operation differs from its original issued input")
		}
		return fact, nil
	}
	failed := started
	failed.Kind, failed.Operation, failed.MessageID, failed.EventID, failed.Reason = workflow.ExecutionOperationError, workflow.ExecutionSend, message.ID, "send-original-error", "native send reply lost"
	event, err := f.ExecutionObservation(op.Ref, failed, host.Call{Provider: op.Provider, Session: op.Parent})
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.AdmitAndAdvance(context.Background(), session, event)
	if err != nil || result.Blocked[message.ID] != failed.Reason {
		t.Fatal("original send failure was not returned", result.Blocked, err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(op.Ref)
	if err != nil || execution.Observed.Kind != workflow.ExecutionStarted || snapshot.State.TaskMessages[message.ID].Status != "UNKNOWN" {
		t.Fatal("send error replaced writer lifecycle", err)
	}
	request := testkit.RequestEvent("abort-original", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	token, err := f.Freshness("abort-original")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := testkit.NewDecideEvent("abort-original-decision", "abort-original", token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.submit(decision, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	result, err = f.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	var stop workflow.ExecutionOperation
	for _, item := range result.Operations {
		if item.Kind == workflow.ExecutionStop {
			stop = item
		}
	}
	if stop.Ref != op.Ref || stop.ControlRequestID == "" {
		t.Fatal("abort did not issue original stop", result.Operations)
	}
	failed.Kind, failed.Operation, failed.MessageID, failed.ControlRequestID, failed.EventID, failed.Reason = workflow.ExecutionOperationError, workflow.ExecutionStop, "", stop.ControlRequestID, "stop-original-error", "native stop reply lost"
	failed.StopDelivery = stop.StopDelivery
	event, err = f.ExecutionObservation(op.Ref, failed, host.Call{Provider: op.Provider, Session: op.Parent})
	if err != nil {
		t.Fatal(err)
	}
	result, err = f.AdmitAndAdvance(context.Background(), session, event)
	if err != nil || result.Blocked[stop.ControlRequestID] != failed.Reason {
		t.Fatal("original stop failure was not returned", result.Blocked, err)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	result, err = reopened.AdmitAndAdvance(context.Background(), session)
	if err != nil || result.Blocked[stop.ControlRequestID] != failed.Reason {
		t.Fatal("reopen lost original stop feedback", result.Blocked, err)
	}
	observes := 0
	for _, item := range result.Operations {
		if item.Kind == workflow.ExecutionObserve && item.Ref == op.Ref {
			observes++
		}
		if item.Kind == workflow.ExecutionStart || item.Kind == workflow.ExecutionStop {
			t.Fatal("unresolved control started or stopped again", item.Kind)
		}
	}
	if observes != 1 {
		t.Fatal("pending stop lost observation of its original writer", result.Operations)
	}
	if _, err := reopened.WorkerExecution(op.Ref, host.Call{Provider: op.Provider, Session: op.Ref.ExecutionID}); err == nil {
		t.Fatal("stop-in-flight writer kept write qualification")
	}
	snapshot, err = reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err = snapshot.State.Execution(op.Ref)
	if err != nil || execution.Termination() != nil || execution.Observed.Kind != workflow.ExecutionStarted || execution.StopRequestID == "" {
		t.Fatal("stop error lost original live writer", err)
	}
}

func TestExecutionResultPairsOriginalSourceWithTermination(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		historical bool
		inFlight   bool
	}{{name: "current"}, {name: "retired", historical: true}, {name: "in-flight", inFlight: true}} {
		t.Run(scenario.name, func(t *testing.T) {
			f, session := executionApplication(t, host.Codex)
			op := onlyExecution(t, executionAdvance(t, f, session))
			started := executionStarted(t, op)
			executionAdvance(t, f, session, executionEvent(t, started))
			source := filepath.Join(op.Directory, "source.json")
			answer := []byte(`{"findings":[]}`)
			original, _ := json.Marshal(map[string]any{"identity": op.Ref.ExecutionID, "answer": json.RawMessage(answer)})
			if err := os.WriteFile(source, original, 0600); err != nil {
				t.Fatal(err)
			}
			f.dependencies.WorkerResultEvidence = func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
				body, _ := json.Marshal(value)
				if provider != op.Provider || directory != op.Directory || !bytes.Equal(body, original) {
					return worker.ResultSource{}, errors.New("different original result")
				}
				return worker.ResultSource{Identity: op.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
			}
			ended := started
			ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-ended"
			if scenario.historical {
				ended.Cause = workflow.ExecutionInterrupted
				next := onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
				if next.Ref.ExecutionID == op.Ref.ExecutionID {
					t.Fatal("interruption did not replace execution")
				}
			} else {
				progress := started
				progress.Kind, progress.EventID, progress.SourceResult = workflow.ExecutionRunning, "original-result-before-end", source
				executionAdvance(t, f, session, executionEvent(t, progress))
				snapshot, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := snapshot.State.Results[op.Material.ActionID]; ok {
					t.Fatal("final result was accepted before native writer ended")
				}
				if snapshot.State.StagedResults[op.Ref.ExecutionID].Execution != op.Ref {
					t.Fatal("result staging lost exact execution binding")
				}
			}
			ended.SourceResult = source
			if scenario.historical {
				ended.EventID = "original-late-result"
			}
			event := executionEvent(t, ended)
			if scenario.inFlight {
				receiver := session
				receiver.Perform = func(_ context.Context, issued workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
					if issued.Ref != op.Ref || issued.RequestDigest != op.RequestDigest || issued.Kind != workflow.ExecutionObserve {
						return workflow.ExecutionObservation{}, errors.New("in-flight observation differs from its signed worker")
					}
					return ended, nil
				}
				executionAdvance(t, f, receiver)
			} else {
				executionAdvance(t, f, session, event)
			}
			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if scenario.historical {
				if _, ok := snapshot.State.Results[op.Material.ActionID]; ok {
					t.Fatal("late retired result completed current replacement")
				}
			} else if snapshot.State.Results[op.Material.ActionID].Execution != op.Ref {
				t.Fatal("terminal acceptance lost original result binding")
			}
			before := snapshot.State.ReviewSeries.ProductReview
			reopened, err := f.dependencies.Open(f.root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			executionAdvance(t, reopened, session, executionEvent(t, ended))
			snapshot, err = reopened.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(before)
			b, _ := json.Marshal(snapshot.State.ReviewSeries.ProductReview)
			if !bytes.Equal(a, b) {
				t.Fatal("repeated original completion changed review business state")
			}
		})
	}
}

func TestExecutionCallbackAdmitsExactResultAndLeavesTheNextDutyToTheRun(t *testing.T) {
	f, session := executionApplication(t, "zcode")
	operation := onlyExecution(t, executionAdvance(t, f, session))
	if operation.Parent != "" {
		t.Fatal("runner incorrectly claimed a native child parent")
	}
	started := executionStarted(t, operation)
	dependencies := f.dependencies
	fact := started
	dependencies.PerformExecution = func(ctx context.Context, observed workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if observed.Ref != operation.Ref || observed.Directory != operation.Directory || observed.RequestDigest != operation.RequestDigest || observed.Kind != workflow.ExecutionObserve {
			return workflow.ExecutionObservation{}, errors.New("callback observed a different original job")
		}
		return fact, nil
	}
	answer := []byte(`{"findings":[]}`)
	dependencies.WorkerResultEvidence = func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
		if provider != operation.Provider || directory != operation.Directory || value["identity"] != operation.Ref.ExecutionID {
			return worker.ResultSource{}, errors.New("callback read another result")
		}
		return worker.ResultSource{Identity: operation.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
	}
	if err := dependencies.ExecutionObserved(context.Background(), operation.Directory); err != nil {
		t.Fatal("registration blocked before native execution", err)
	}
	fact.Kind, fact.Cause, fact.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "runner-original-end"
	fact.SourceResult = filepath.Join(operation.Directory, "source.json")
	original, _ := json.Marshal(map[string]any{"identity": operation.Ref.ExecutionID, "answer": json.RawMessage(answer)})
	if err := os.WriteFile(fact.SourceResult, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := dependencies.ExecutionObserved(context.Background(), operation.Directory); err != nil {
		t.Fatal("an admitted completion was refused for the run's next duty", err)
	}
	if run, err := f.Show(); err != nil || run.Next.Operator == nil || len(run.Next.Operator.Facts) == 0 {
		t.Fatal("the run lost the duty that follows the completion", run.Next, err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result := snapshot.State.Results[operation.Material.ActionID]
	if result.Execution != operation.Ref || result.PayloadDigest != definition.Digest(answer) {
		t.Fatal("completion did not admit the exact original result", result)
	}
	if err := dependencies.ExecutionObserved(context.Background(), operation.Directory); err != nil {
		t.Fatal("a repeated completion was refused", err)
	}
	snapshot, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.Results[operation.Material.ActionID].Execution != operation.Ref {
		t.Fatal("repeated completion changed accepted binding")
	}
}

func TestExecutionRequiresOriginalParentReceiverWithoutRebinding(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, op)))
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, connection := range []Session{{}, {Provider: host.Codex, Parent: "another-parent", ReceiveOperations: func() bool { return true }}} {
		result, err := f.AdmitAndAdvance(context.Background(), connection)
		if err != nil || len(result.Operations) != 0 || !strings.Contains(result.Blocked[op.Ref.ExecutionID], "HOST_SUBAGENT_UNAVAILABLE") {
			t.Fatal("missing original receiver silently returned native work", result.Blocked, err)
		}
	}
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.State.OwnerSession != before.State.OwnerSession || len(after.State.Attempts[op.Ref.AttemptID].Executions) != 1 {
		t.Fatal("different caller rebound the original execution")
	}
	if got := onlyExecution(t, executionAdvance(t, f, session)); got.Ref != op.Ref || got.Kind != workflow.ExecutionObserve {
		t.Fatal("original available parent could not observe its duty")
	}
}

func TestExecutionMessageWaitsForOriginalReceiver(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, op)))
	message, err := f.QueueWorkerMessage(1, "Preserve original message while receiver is unavailable")
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	requests := make(chan AdvanceRequest)
	replies := make(chan AdvanceResult, 1)
	respond := func(result AdvanceResult, err error) {
		if err != nil {
			t.Error(err)
		}
		replies <- result
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, Session{Subscribe: true, Requests: requests})
	}()
	defer func() {
		cancel()
		<-done
	}()
	drive := func(caller Session) AdvanceResult {
		t.Helper()
		caller.Respond = respond
		select {
		case requests <- AdvanceRequest{Owner: f, Session: caller}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case result := <-replies:
			return result
		case <-ctx.Done():
			t.Fatal("drive waited with no work in flight")
			return AdvanceResult{}
		}
	}
	for range 2 {
		unavailable := drive(Session{})
		if len(unavailable.Operations) != 0 || !strings.HasPrefix(unavailable.Blocked[op.Ref.ExecutionID], "HOST_SUBAGENT_UNAVAILABLE: ") {
			t.Fatal("unavailable receiver not reported", unavailable.Blocked)
		}
	}
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original, actual := before.State.TaskMessages[message.ID], after.State.TaskMessages[message.ID]
	if actual.Status != original.Status {
		t.Errorf("message was claimed without a receiver: before=%s after=%s", original.Status, actual.Status)
	}
	restored := drive(session)
	for _, operation := range restored.Operations {
		if operation.Kind == workflow.ExecutionSend && operation.MessageID == message.ID && operation.Message == message.Text {
			return
		}
	}
	t.Fatalf("original receiver restored but message cannot be delivered: operationCount=%d blocked=%v", len(restored.Operations), restored.Blocked)
}

func TestExecutionRecoveredObservationRemovesCurrentBlock(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	unavailable := started
	unavailable.Kind, unavailable.EventID, unavailable.Reason = workflow.ExecutionUnobservable, "original-observe-unavailable", "temporary original source unavailable"
	if _, err := f.AdmitAndAdvance(context.Background(), session, executionEvent(t, unavailable)); err != nil {
		t.Fatal(err)
	}
	session.Perform = func(_ context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if operation.Ref != op.Ref || operation.Kind != workflow.ExecutionObserve {
			t.Error("unexpected operation")
		}
		running := started
		running.Kind, running.EventID = workflow.ExecutionRunning, "original-source-restored"
		return running, nil
	}
	result, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, current, err := snapshot.State.Execution(op.Ref)
	if err != nil || current.Observed.Kind != workflow.ExecutionRunning {
		t.Fatal("original running fact not admitted", err)
	}
	if reason := result.Blocked[op.Ref.ExecutionID]; reason != "" {
		t.Fatalf("original source recovered but current view still blocked: %s", reason)
	}
}

func TestExecutionCurrentReadsReconcileRepeatedAvailabilityWithoutReplayingOldFacts(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	running := started
	running.Kind, running.EventID = workflow.ExecutionRunning, original.Ref.ExecutionID+":running"
	running.Source = filepath.Join(original.Directory, "running-observation.json")
	runningEvent := executionEvent(t, running)
	ready := executionAdvance(t, f, session, runningEvent)

	unavailable := running
	unavailable.Kind, unavailable.EventID = workflow.ExecutionUnobservable, original.Ref.ExecutionID+":unavailable"
	unavailable.Source = filepath.Join(original.Directory, "unavailable-observation.json")
	unavailable.Reason = "original native observation is temporarily unavailable"
	unavailableEvent := executionEvent(t, unavailable)
	admit := func(receiver Session, events ...workflow.Event) AdvanceResult {
		t.Helper()
		result, err := f.AdmitAndAdvance(context.Background(), receiver, events...)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	read := func(fact workflow.ExecutionObservation) AdvanceResult {
		t.Helper()
		receiver := session
		var calls atomic.Int32
		receiver.Perform = func(_ context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
			calls.Add(1)
			if operation.Kind != workflow.ExecutionObserve || operation.Ref != original.Ref ||
				operation.RequestDigest != original.RequestDigest || !bytes.Equal(operation.Reference.Payload, started.Reference.Payload) {
				return workflow.ExecutionObservation{}, errors.New("native read differs from the original claimed execution")
			}
			return fact, nil
		}
		result := admit(receiver)
		if calls.Load() != 1 {
			t.Fatal("expected one original native read", calls.Load())
		}
		return result
	}
	current := func(want workflow.ExecutionObservation) workflow.Snapshot {
		t.Helper()
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		_, execution, err := snapshot.State.Execution(original.Ref)
		if err != nil || execution.Observed == nil {
			t.Fatal("original observation was lost", err)
		}
		saved := execution.Observed
		if saved.EventID != want.EventID || saved.Source != want.Source || saved.Kind != want.Kind || saved.Reason != want.Reason {
			t.Fatalf("persisted original observation differs: got %+v want %+v", saved, want)
		}
		return snapshot
	}

	initialFailure := admit(session, unavailableEvent)
	if initialFailure.Blocked[original.Ref.ExecutionID] != unavailable.Reason {
		t.Fatal("original failure was not projected", initialFailure.Blocked)
	}
	if len(initialFailure.Run.ExecutionOutages) != 1 || initialFailure.Run.ExecutionOutages[0].Since == nil {
		t.Fatal("original failure has no confirmed outage start", initialFailure.Run.ExecutionOutages)
	}
	firstOutage := initialFailure.Run.ExecutionOutages[0]
	replayedRunning := admit(session, runningEvent)
	if replayedRunning.Acceptance == nil || ready.Acceptance == nil || replayedRunning.Acceptance.EventID != ready.Acceptance.EventID ||
		replayedRunning.Run.Revision != initialFailure.Run.Revision || replayedRunning.Blocked[original.Ref.ExecutionID] != unavailable.Reason {
		t.Fatal("replaying a proved old running fact changed current feedback", replayedRunning.Blocked)
	}

	if renewed := read(running); renewed.Blocked[original.Ref.ExecutionID] != "" || renewed.Run.Revision <= initialFailure.Run.Revision {
		t.Fatal("fresh identical native read did not clear the original error", renewed.Blocked)
	}
	recovered := current(running)
	f, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	replay := admit(session, unavailableEvent)
	if replay.Acceptance == nil || initialFailure.Acceptance == nil || replay.Acceptance.EventID != initialFailure.Acceptance.EventID ||
		replay.Run.Revision != recovered.Revision || replay.Blocked[original.Ref.ExecutionID] != "" {
		t.Fatal("replaying the old failure after reopening restored the error", replay.Blocked)
	}
	repeated := read(unavailable)
	if repeated.Blocked[original.Ref.ExecutionID] != unavailable.Reason ||
		repeated.Run.Revision <= recovered.Revision {
		t.Fatal("new native failure with the same reason was hidden", repeated.Blocked)
	}
	outages := repeated.Run.ExecutionOutages
	if len(outages) != 1 || outages[0].Since == nil || !outages[0].Since.After(*firstOutage.Since) ||
		outages[0].EventID != firstOutage.EventID || outages[0].Source != firstOutage.Source {
		t.Fatal("the new outage did not keep the same evidence with its own start", firstOutage, outages)
	}
	secondFailure := current(unavailable)
	if len(secondFailure.State.RecoveryRecords) != len(recovered.State.RecoveryRecords)+1 {
		t.Fatal("new native failure was not preserved in the original diagnostic history")
	}
	read(unavailable)
	if same := current(unavailable); same.Revision != secondFailure.Revision {
		t.Fatal("unchanged native read repeated the same failure")
	}

	delayedRead := runningEvent.WithExecutionRead(secondFailure.Revision)
	later := unavailable
	later.EventID, later.Reason = original.Ref.ExecutionID+":later-unavailable", "the original native receiver disconnected"
	admit(session, executionEvent(t, later))
	beforeDelayed := current(later)
	admit(session, delayedRead)
	if afterDelayed := current(later); afterDelayed.Revision != beforeDelayed.Revision {
		t.Fatal("a delayed live observation cleared a newer failure")
	}

	ended := later
	ended.Kind, ended.Cause, ended.EventID, ended.Reason = workflow.ExecutionEnded, workflow.ExecutionInterrupted, original.Ref.ExecutionID+":ended", ""
	ended.Source = filepath.Join(original.Directory, "ended-observation.json")
	replacement := onlyExecution(t, admit(session, executionEvent(t, ended)))
	beforeReplay := current(ended)
	admit(session, runningEvent.WithExecutionRead(beforeReplay.Revision))
	afterReplay := current(ended)
	if afterReplay.Revision != beforeReplay.Revision {
		t.Fatal("a live read of the stopped writer changed the observation frontier")
	}
	_, next, err := afterReplay.State.Execution(replacement.Ref)
	if err != nil || next.ClaimRevision == 0 || next.Observed != nil {
		t.Fatal("late report changed the replacement writer", next, err)
	}
}

func TestExecutionRunningObservationPreservesUnacceptedSourceFeedback(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	executionAdvance(t, f, session, executionEvent(t, started))
	source := filepath.Join(op.Directory, "source.json")
	if err := os.WriteFile(source, []byte(`{"identity":"original"}`), 0600); err != nil {
		t.Fatal(err)
	}
	f.dependencies.WorkerResultEvidence = func(string, string, map[string]any) (worker.ResultSource, error) {
		return worker.ResultSource{}, errors.New("original source is incomplete")
	}
	supplied := started
	supplied.Kind, supplied.EventID, supplied.SourceResult = workflow.ExecutionRunning, "source-not-ready", source
	session.Perform = func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		running := started
		running.Kind, running.EventID = workflow.ExecutionRunning, "still-running"
		return running, nil
	}
	result, err := f.AdmitAndAdvance(context.Background(), session, executionEvent(t, supplied))
	if err != nil || result.Blocked[source] != "original source is incomplete" {
		t.Fatal("running observation lost original source error", result.Blocked, err)
	}
}

func TestExecutionCallbackRecoveryClearsOnlyItsOriginalSourceError(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	var replacement workflow.ExecutionOperation
	var source []byte
	answer := []byte(`{"findings":[]}`)
	f.dependencies.WorkerResultEvidence = func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
		body, err := json.Marshal(value)
		if err != nil || provider != replacement.Provider || directory != replacement.Directory || !bytes.Equal(body, source) {
			return worker.ResultSource{}, errors.New("unexpected replacement result source")
		}
		return worker.ResultSource{Identity: replacement.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
	}

	requests := make(chan AdvanceRequest)
	session.Subscribe, session.Requests = true, requests
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, session)
	}()
	defer func() { cancel(); <-done }()
	post := func(fact workflow.ExecutionObservation) AdvanceResult {
		t.Helper()
		type response struct {
			result AdvanceResult
			err    error
		}
		replies := make(chan response, 1)
		caller := session
		caller.ClaimOnly = true
		caller.Respond = func(result AdvanceResult, err error) { replies <- response{result, err} }
		select {
		case requests <- AdvanceRequest{Owner: f, Session: caller, Events: []workflow.Event{executionEvent(t, fact)}}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case reply := <-replies:
			if reply.err != nil {
				t.Fatal(reply.err)
			}
			return reply.result
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return AdvanceResult{}
		}
	}

	interrupted := started
	interrupted.Kind, interrupted.Cause, interrupted.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-interrupted-before-source"
	interrupted.SourceResult = filepath.Join(original.Directory, "source.json")
	first := post(interrupted)
	if first.Blocked[interrupted.SourceResult] == "" {
		t.Fatal("missing original source had no feedback")
	}
	replacement = onlyExecution(t, first)
	running := executionStarted(t, replacement)
	post(running)
	missing := running
	missing.Kind, missing.EventID = workflow.ExecutionRunning, "replacement-source-not-ready"
	missing.SourceResult = filepath.Join(replacement.Directory, "source.json")
	second := post(missing)
	if second.Blocked[missing.SourceResult] == "" || second.Blocked[interrupted.SourceResult] != first.Blocked[interrupted.SourceResult] {
		t.Fatal("connection lost the original source errors", second.Blocked)
	}
	source, _ = json.Marshal(map[string]any{"identity": replacement.Ref.ExecutionID, "answer": json.RawMessage(answer)})
	if err := os.WriteFile(missing.SourceResult, source, 0600); err != nil {
		t.Fatal(err)
	}
	completed := missing
	completed.Kind, completed.Cause, completed.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "replacement-source-published"
	last := post(completed)
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	accepted := snapshot.State.Results[replacement.Material.ActionID]
	if accepted.Execution != replacement.Ref || accepted.PayloadDigest != definition.Digest(answer) {
		t.Fatal("connection did not accept the original replacement result", accepted)
	}
	if last.Blocked[completed.SourceResult] != "" || last.Blocked[interrupted.SourceResult] != first.Blocked[interrupted.SourceResult] {
		t.Fatal("accepted source changed the wrong feedback", last.Blocked)
	}
}

func TestExecutionObservationPreservesAnotherOperationError(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	message, err := f.QueueWorkerMessage(1, "Original pending send")
	if err != nil {
		t.Fatal(err)
	}
	var observed atomic.Int32
	failure := errors.New("original send transport reply unavailable")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	requests := make(chan AdvanceRequest)
	second, sent := make(chan struct{}), make(chan struct{})
	session.Subscribe, session.Requests = true, requests
	session.Perform = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if operation.Ref != original.Ref || operation.RequestDigest != original.RequestDigest {
			t.Error("operation does not refer to the original worker", operation.Ref)
		}
		switch operation.Kind {
		case workflow.ExecutionSend:
			if operation.MessageID != message.ID || operation.Message != message.Text {
				t.Error("operation changed the original message", operation.MessageID, operation.Message)
			}
			select {
			case <-sent:
				return workflow.ExecutionObservation{}, failure
			case <-ctx.Done():
				return workflow.ExecutionObservation{}, ctx.Err()
			}
		case workflow.ExecutionObserve:
		default:
			t.Error("unexpected operation", operation.Kind)
		}
		fact := started
		fact.Kind = workflow.ExecutionRunning
		count := observed.Add(1)
		fact.EventID = fmt.Sprintf("running-%d", count)
		if count == 2 {
			close(second)
		}
		return fact, nil
	}
	done := make(chan error, 1)
	go func() { _, err := f.AdmitAndAdvance(ctx, session); done <- err }()
	defer func() { cancel(); <-done }()
	select {
	case <-second:
	case <-ctx.Done():
		t.Fatal("did not observe subsequent running fact", ctx.Err())
	}
	replies := make(chan AdvanceResult, 1)
	current := session
	current.Respond = func(result AdvanceResult, _ error) { replies <- result }
	send := func(caller Session) {
		t.Helper()
		select {
		case requests <- AdvanceRequest{Owner: f, Session: caller}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	send(current)
	select {
	case result := <-replies:
		t.Fatal("a drive returned for a message that is still being sent", result.Blocked)
	case <-time.After(200 * time.Millisecond):
	}
	close(sent)
	select {
	case result := <-replies:
		if result.Blocked[message.ID] != failure.Error() {
			t.Errorf("another operation success lost original send error: %v", result.Blocked)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	send(current)
	snapshot := make(chan AdvanceResult, 1)
	send(Session{ObserveOnly: true, Respond: func(result AdvanceResult, _ error) { snapshot <- result }})
	select {
	case result := <-snapshot:
		if result.Blocked[message.ID] != failure.Error() || RunningWorkerCount(result.Run.Attempts) != 1 {
			t.Fatal("snapshot lost the failure or the independent running worker", result.Blocked)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-replies:
		t.Fatal("a repeated drive returned for a reported failure while its worker was running")
	default:
	}
	question := testkit.RequestEvent("user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-replies:
		if len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].RequestID != string(question.ID) || result.Blocked[message.ID] != failure.Error() {
			t.Fatal("waiting drive lost the question or original failure", result.Run.PendingAsks, result.Blocked)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestExecutionConcurrentCallersClaimOneStart(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	ready := make(chan struct{})
	type completed struct {
		value AdvanceResult
		err   error
	}
	replies := make(chan completed, 4)
	for range 4 {
		owner, err := f.dependencies.Open(f.Root(), f.runID)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-ready
			value, err := owner.AdmitAndAdvance(context.Background(), session)
			replies <- completed{value, err}
		}()
	}
	close(ready)
	starts := 0
	var original workflow.ExecutionOperation
	for range 4 {
		reply := <-replies
		if reply.err != nil {
			t.Fatal(reply.err)
		}
		for _, op := range reply.value.Operations {
			if op.Kind == workflow.ExecutionStart {
				starts++
				original = op
			}
		}
	}
	if starts != 1 {
		t.Fatalf("concurrent callers issued %d Starts", starts)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(original.Ref)
	if err != nil || len(attempt.Executions) != 1 || execution.ClaimRevision == 0 {
		t.Fatal("concurrent claim lost original execution", err)
	}
	reopened, err := f.dependencies.Open(f.Root(), f.runID)
	if err != nil {
		t.Fatal(err)
	}
	observed, err := reopened.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range observed.Operations {
		if op.Kind == workflow.ExecutionStart {
			t.Fatal("reopen repeated claimed Start")
		}
	}
}

func TestSubmissionCallbackPreservesLaterNativeObservation(t *testing.T) {
	for _, kind := range []workflow.ExecutionObservationKind{workflow.ExecutionUnobservable, workflow.ExecutionEnded} {
		t.Run(string(kind), func(t *testing.T) {
			f, session := executionApplication(t, host.Codex)
			op := onlyExecution(t, executionAdvance(t, f, session))
			started := executionStarted(t, op)
			executionAdvance(t, f, session, executionEvent(t, started))
			fact := started
			fact.Kind, fact.EventID = kind, "later-native-observation"
			if kind == workflow.ExecutionEnded {
				fact.Cause = workflow.ExecutionInterrupted
			} else {
				fact.Reason = "Original native observation is unavailable"
			}
			if _, _, _, err := f.submit(executionEvent(t, fact), "", false); err != nil {
				t.Fatal(err)
			}
			before, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, nativeBefore, err := before.State.Execution(op.Ref)
			if err != nil {
				t.Fatal(err)
			}
			answer := []byte(`{"findings":[]}`)
			source := filepath.Join(op.Directory, "submission-source.json")
			original, _ := json.Marshal(map[string]any{"identity": op.Ref.ExecutionID, "answer": json.RawMessage(answer)})
			if err := os.WriteFile(source, original, 0600); err != nil {
				t.Fatal(err)
			}
			dependencies := f.dependencies
			dependencies.WorkerResultEvidence = func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
				body, _ := json.Marshal(value)
				if provider != op.Provider || directory != op.Directory || !bytes.Equal(body, original) {
					return worker.ResultSource{}, errors.New("different original semantic submission")
				}
				return worker.ResultSource{Identity: op.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
			}
			for range 2 {
				if err := dependencies.ExecutionObserved(context.Background(), op.Directory, source); err != nil {
					t.Fatal(err)
				}
				after, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				_, nativeAfter, err := after.State.Execution(op.Ref)
				if err != nil {
					t.Fatal(err)
				}
				oldFact, _ := json.Marshal(nativeBefore.Observed)
				newFact, _ := json.Marshal(nativeAfter.Observed)
				if !bytes.Equal(oldFact, newFact) {
					t.Fatal("semantic submission replaced the later native lifecycle", string(newFact))
				}
				if _, ok := after.State.WorkerSubmission(op.Ref, definition.Digest(answer), ""); !ok {
					t.Fatal("original submission was not retained with its exact execution")
				}
			}
		})
	}
}
