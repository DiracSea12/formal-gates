package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func signedRequestGrant(request map[string]any) map[string]any {
	binding, _ := request["binding"].(map[string]any)
	grant, _ := binding[host.ExecutionGrantField].(map[string]any)
	return grant
}

var unconfinedController = host.Grant{Write: host.WriteAll, Read: host.ReadAll, Network: host.NetworkOn, Escalation: host.EscalationDeny}

func grantValues(grant host.Grant) map[string]any {
	return map[string]any{"write": grant.Write, "read": grant.Read, "network": grant.Network, "escalation": grant.Escalation}
}

func TestRunnerLevelNeverWidensTheController(t *testing.T) {
	dsh, err := host.Lookup(host.DeepSeek)
	if err != nil {
		t.Fatal(err)
	}
	var controllers []host.Grant
	for _, write := range []string{host.WriteNone, host.WriteWorkspace, host.WriteAll} {
		for _, read := range []string{host.ReadWorkspace, host.ReadRestricted, host.ReadAll} {
			for _, network := range []string{host.NetworkOff, host.NetworkOn} {
				for _, escalation := range []string{host.EscalationDeny, host.EscalationAsk, host.EscalationAllow} {
					controllers = append(controllers, host.Grant{Write: write, Read: read, Network: network, Escalation: escalation})
				}
			}
		}
	}
	for goos, levels := range dsh.ExecutorLevels {
		for _, controller := range controllers {
			for _, readOnly := range []bool{true, false} {
				chosen, refused := widestFittingLevel(controller, levels, readOnly)
				fits := func(level host.ExecutorLevel) bool { return readOnly == (level.Grant.Write == host.WriteNone) }
				if chosen != nil {
					if widened := chosen.Grant.Widens(controller); len(widened) != 0 || !fits(*chosen) || refused != nil {
						t.Fatalf("%s %+v read-only=%v chose %+v widening %v", goos, controller, readOnly, chosen, widened)
					}
				}
				passedChosen := false
				for _, level := range levels {
					if chosen != nil && level == *chosen {
						passedChosen = true
						continue
					}
					if !fits(level) {
						continue
					}
					widened := level.Grant.Widens(controller)
					if (chosen == nil || passedChosen) && len(widened) == 0 {
						t.Fatalf("%s %+v read-only=%v skipped the wider fitting level %+v", goos, controller, readOnly, level)
					}
					if chosen == nil && !strings.Contains(strings.Join(refused, "; "), level.Sandbox+" widens "+strings.Join(widened, ", ")) {
						t.Fatalf("%s refusal %v does not name %s's widened dimensions %v", goos, refused, level.Sandbox, widened)
					}
				}
			}
		}
	}
	levels := dsh.ExecutorLevels[runtime.GOOS]
	if level, _ := widestFittingLevel(unconfinedController, levels, false); level == nil || level.Sandbox != "danger-full-access" {
		t.Fatalf("an unconfined controller's development runner = %+v", level)
	}
	if level, _ := widestFittingLevel(unconfinedController, levels, true); level == nil || level.Sandbox != "read-only" {
		t.Fatalf("an unconfined controller's review runner = %+v", level)
	}
	// DSH applies no workspace-write runner on Windows, so a restricted
	// controller's development is refused with every dimension it would widen.
	restricted := host.Grant{Write: host.WriteWorkspace, Read: host.ReadAll, Network: host.NetworkOff, Escalation: host.EscalationAsk}
	widened := "workspace-write widens network"
	if runtime.GOOS == "windows" {
		widened = "danger-full-access widens file write, network"
	}
	if level, refused := widestFittingLevel(restricted, levels, false); level != nil || !strings.Contains(strings.Join(refused, "; "), widened) {
		t.Fatalf("a network-restricted controller's development runner = %+v %v", level, refused)
	}
}

// writeCodexControllerTurn ends the controller's current turn and records the
// next one with the given Codex permission profile and approval policy.
func writeCodexControllerTurn(write func(string, map[string]any), caller *host.Call, turn, profile string, approval any) {
	write("event_msg", map[string]any{"type": "task_complete", "turn_id": caller.Turn})
	write("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	write("turn_context", map[string]any{"turn_id": turn, "model": "original-model", "effort": "low", "approval_policy": approval, "permission_profile": json.RawMessage(profile)})
	caller.Turn = turn
}

const (
	codexFullAccess    = `{"type":"disabled"}`
	codexDiskWriteable = `{"type":"managed","file_system":{"type":"unrestricted"},"network":"enabled"}`
	codexNoNetwork     = `{"type":"managed","file_system":{"type":"unrestricted"},"network":"restricted"}`
)

func editCheckPlan() *developmentplan.GranularityReview {
	work := commandPlan()
	work.Batches[0].Checks = []developmentplan.DevelopmentCheck{
		{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check each source edit"},
		{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build project"},
	}
	return work
}

func TestRunnerGrantIsSignedAndRecheckedBeforeStart(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	prepare := func() (*workflow.ExecutionOperation, error) {
		return d.f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	}
	writeCodexControllerTurn(write, &caller, "restricted", codexNoNetwork, "never")
	if operation, err := prepare(); operation != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(err.Error(), "widens network") {
		t.Fatalf("a network-restricted controller started a networked runner: %+v %v", operation, err)
	}
	if attempt, _ := driverState(t, d).AttemptForAction(action); len(attempt.Executions) != 0 {
		t.Fatalf("an unavailable authority reserved an execution: %+v", attempt.Executions)
	}
	writeCodexControllerTurn(write, &caller, "full", codexFullAccess, "never")
	issued, err := prepare()
	if err != nil || issued == nil || issued.Kind != workflow.ExecutionStart || !issued.ReadOnly {
		t.Fatalf("the unconfined controller did not issue its read-only edit-call runner: %+v %v", issued, err)
	}
	grant := signedRequestGrant(fixtureNativeRequest(t, *issued))
	executor, _ := grant["executor"].(map[string]any)
	if grant["method"] != host.GrantExecutor || executor["sandbox"] != "read-only" || executor["approval"] != "never" ||
		!jsonValuesEqual(grant["controller"], grantValues(unconfinedController)) || grant["handoff"] != nil {
		t.Fatalf("the signed runner grant differs from the controller's choice: %+v", grant)
	}
	writeCodexControllerTurn(write, &caller, "restricted-again", codexNoNetwork, "never")
	if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(err.Error(), "widens network") {
		t.Fatalf("an unavailable controller grant kept the unsent start: %v", err)
	}
	if _, execution, err := driverState(t, d).Execution(issued.Ref); err != nil || execution.Stopped() {
		t.Fatalf("an unavailable controller grant retired the signed start: %+v %v", execution, err)
	}
	writeCodexControllerTurn(write, &caller, "asking", codexDiskWriteable, "on-request")
	reissued, err := prepare()
	asking := host.Grant{Write: host.WriteAll, Read: host.ReadAll, Network: host.NetworkOn, Escalation: host.EscalationAsk}
	if err != nil || reissued == nil || reissued.Kind != workflow.ExecutionStart || reissued.Ref.AttemptID != issued.Ref.AttemptID || reissued.Ref == issued.Ref ||
		!jsonValuesEqual(signedRequestGrant(fixtureNativeRequest(t, *reissued))["controller"], grantValues(asking)) {
		t.Fatalf("a changed controller authority did not reissue the duty under its current grant: %+v %v", reissued, err)
	}
	if _, execution, err := driverState(t, d).Execution(issued.Ref); err != nil || !execution.Withdrawn() {
		t.Fatalf("the start signed under the earlier authority was not retired: %+v %v", execution, err)
	}
	resumed, err := prepare()
	if err != nil || resumed == nil || resumed.Kind != workflow.ExecutionStart || resumed.Ref != reissued.Ref || !bytes.Equal(resumed.Request, reissued.Request) {
		t.Fatalf("the same authority rewrote the signed start: %+v %v", resumed, err)
	}
	issued = reissued
	// A supervisor that already claimed the start keeps its signed grant.
	owner := filepath.Join(issued.Directory, "owner")
	if err := os.WriteFile(owner, nil, 0600); err != nil {
		t.Fatal(err)
	}
	writeCodexControllerTurn(write, &caller, "full-reconnected", codexFullAccess, "never")
	claimed, err := prepare()
	if err != nil || claimed == nil || claimed.Kind != workflow.ExecutionStart || claimed.Ref != issued.Ref || !bytes.Equal(claimed.Request, issued.Request) {
		t.Fatalf("a claimed start was reissued: %+v %v", claimed, err)
	}
	if err := os.Remove(owner); err != nil {
		t.Fatal(err)
	}
	d.submit(executionEvent(t, executionStarted(t, *issued)))
	writeCodexControllerTurn(write, &caller, "restricted-after-start", codexNoNetwork, "never")
	running, err := prepare()
	if err != nil || running == nil || running.Kind != workflow.ExecutionObserve || running.Ref != issued.Ref {
		t.Fatalf("observing a started runner required the current authority: %+v %v", running, err)
	}
}

func TestRunnerContinuationKeepsOnlyItsSignedAuthority(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	prepare := func() (*workflow.ExecutionOperation, error) {
		return d.f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	}
	issued, err := prepare()
	if err != nil || issued == nil || issued.Kind != workflow.ExecutionStart {
		t.Fatalf("the original runner was not issued: %+v %v", issued, err)
	}
	signed := signedRequestGrant(fixtureNativeRequest(t, *issued))
	commands := []string{commandfixture.Shell("printf edit", "[Console]::WriteLine('edit')"), commandfixture.Shell("printf build", "[Console]::WriteLine('build')")}
	handle := finishLegacyRunnerCheckpoint(t, d, *issued, commands)
	continued, err := prepare()
	if err != nil || continued == nil || continued.Ref.AttemptID != issued.Ref.AttemptID || continued.Ref == issued.Ref {
		t.Fatalf("the same authority did not continue the signed session: %+v %v", continued, err)
	}
	request := fixtureNativeRequest(t, *continued)
	grant := signedRequestGrant(request)
	if !jsonValuesEqual(request["continuation"], handle) || grant["method"] != signed["method"] || !jsonValuesEqual(grant["controller"], signed["controller"]) {
		t.Fatalf("the continuation changed its native session or authority: %+v", request)
	}
	// The edit-call duty starts read-only; its continuation writes under the
	// widest level the same controller grant allows.
	before, _ := signed["executor"].(map[string]any)
	after, _ := grant["executor"].(map[string]any)
	if before["sandbox"] != "read-only" || after["sandbox"] != "danger-full-access" {
		t.Fatalf("the runner level did not follow the duty: %+v -> %+v", before, after)
	}

	writeCodexControllerTurn(write, &caller, "restricted", codexNoNetwork, "never")
	if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("an unavailable controller grant kept the unsent continuation: %v", err)
	}
	writeCodexControllerTurn(write, &caller, "asking", codexDiskWriteable, "on-request")
	fresh, err := prepare()
	if err != nil || fresh == nil || fresh.Kind != workflow.ExecutionStart || fresh.Ref.AttemptID != issued.Ref.AttemptID || fresh.Ref == continued.Ref {
		t.Fatalf("a changed controller authority did not reissue the continuation: %+v %v", fresh, err)
	}
	request = fixtureNativeRequest(t, *fresh)
	asking := host.Grant{Write: host.WriteAll, Read: host.ReadAll, Network: host.NetworkOn, Escalation: host.EscalationAsk}
	if request["continuation"] != nil || !jsonValuesEqual(signedRequestGrant(request)["controller"], grantValues(asking)) {
		t.Fatalf("a changed controller authority continued the signed session: %+v", request)
	}

	writeCodexControllerTurn(write, &caller, "full-again", codexFullAccess, "never")
	restored, err := prepare()
	if err != nil || restored == nil || restored.Ref == fresh.Ref || !jsonValuesEqual(fixtureNativeRequest(t, *restored)["continuation"], handle) {
		t.Fatalf("the restored authority did not continue the original session past the withdrawn starts: %+v %v", restored, err)
	}
	attempt, _ := driverState(t, d).AttemptForAction(action)
	for _, execution := range attempt.Executions {
		if withdrawn := execution.ID == continued.Ref.ExecutionID || execution.ID == fresh.Ref.ExecutionID; withdrawn != execution.Withdrawn() {
			t.Fatalf("execution %s withdrawn=%v: %+v", execution.ID, execution.Withdrawn(), execution)
		}
	}
}

func TestUnsentLegacyRunnerStartIsReissuedUnderTheCurrentGrant(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, commandPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	session := Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller}
	legacy := claimLegacyRunner(t, d.f, d.run.WorkerMaterials[action])
	result, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || result.Blocked[action] != "" {
		t.Fatalf("the unsent legacy start blocked its duty: %v %v", result.Blocked, err)
	}
	reissued := onlyExecution(t, result)
	if reissued.Kind != workflow.ExecutionStart || reissued.Ref.AttemptID != legacy.Ref.AttemptID || reissued.Ref == legacy.Ref ||
		signedRequestGrant(fixtureNativeRequest(t, reissued))["method"] != host.GrantExecutor {
		t.Fatalf("the duty was not reissued under the current controller grant: %+v", reissued)
	}
	if _, execution, err := driverState(t, d).Execution(legacy.Ref); err != nil || !execution.Withdrawn() {
		t.Fatalf("the unsent legacy start was not retired: %+v %v", execution, err)
	}
	assertLegacyRunnerRequest(t, legacy)
	d.submit(executionEvent(t, executionStarted(t, reissued)))
	writeCodexControllerTurn(write, &caller, "restricted", codexNoNetwork, "never")
	session.Caller = caller
	running, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || running.Blocked[action] != "" {
		t.Fatalf("a started runner required the current authority: %v %v", running.Blocked, err)
	}
	if observed := onlyExecution(t, running); observed.Kind != workflow.ExecutionObserve || observed.Ref != reissued.Ref || !bytes.Equal(observed.Request, reissued.Request) {
		t.Fatalf("a started runner was reissued: %+v", observed)
	}
}

func claimLegacyRunner(t *testing.T, f *Application, material workflow.WorkerMaterial) workflow.ExecutionOperation {
	t.Helper()
	observed, err := f.executionSamples(nil, material.Path)
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := f.engine.ReserveExecution(material.ActionID, "", observed)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, reserved, err := snapshot.State.Execution(ref)
	if err != nil {
		t.Fatal(err)
	}
	choice, _ := snapshot.State.ActionExecutionChoice(material.ActionID)
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	workspace := materialWorkspace(f.root, value.Input)
	request, err := json.Marshal(map[string]any{
		"provider": "dsh", "workspace": workspace, "read_only": material.ReadOnly,
		"engine":  nativeWorkerBinding{Root: f.root, RunID: f.runID, WorkerMaterial: &material, Execution: ref},
		"binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": "legacy-runner"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	directory := ExecutionDirectory(material, ref)
	path := filepath.Join(directory, "native-request.json")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, request, 0600); err != nil {
		t.Fatal(err)
	}
	legacy := workflow.ExecutionOperation{Ref: ref, Kind: workflow.ExecutionStart, RequestDigest: definition.Digest(request), Provider: choice.Provider, Locator: reserved.Locator, Directory: directory, Material: material, Choice: choice, Workspace: workspace, ReadOnly: material.ReadOnly, Request: request}
	if claimed, _, err := f.engine.ClaimExecution(legacy, observed); err != nil || !claimed {
		t.Fatalf("expected a signed legacy request: %v %v", claimed, err)
	}
	return legacy
}

func assertOriginalRunnerObservation(t *testing.T, result AdvanceResult, legacy workflow.ExecutionOperation) {
	t.Helper()
	for _, op := range result.Operations {
		if op.Ref == legacy.Ref {
			if op.Kind != workflow.ExecutionObserve || !bytes.Equal(op.Request, legacy.Request) {
				t.Fatalf("the historical request was changed or reissued: %+v", op)
			}
			return
		}
	}
	t.Fatal("the original runner observation was lost")
}

func TestLegacyRunnerContinuationBindsCurrentControllerGrant(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	legacy := claimLegacyRunner(t, d.f, d.run.WorkerMaterials[action])
	commands := []string{commandfixture.Shell("printf edit", "[Console]::WriteLine('edit')"), commandfixture.Shell("printf build", "[Console]::WriteLine('build')")}
	handle := finishLegacyRunnerCheckpoint(t, d, legacy, commands)
	caller, _ := codexControllerCaller(t, d)
	continued, err := d.f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	if err != nil || continued == nil || continued.ReadOnly || continued.Ref.AttemptID != legacy.Ref.AttemptID {
		t.Fatalf("signed legacy session did not continue as the same writable duty: %+v %v", continued, err)
	}
	request := fixtureNativeRequest(t, *continued)
	binding := request["binding"].(map[string]any)
	grant := signedRequestGrant(request)
	executor, _ := grant["executor"].(map[string]any)
	if !jsonValuesEqual(request["continuation"], handle) || grant["method"] != host.GrantExecutor || executor["sandbox"] != "danger-full-access" ||
		!jsonValuesEqual(grant["controller"], grantValues(unconfinedController)) || binding["launch"].(map[string]any)["executable"] != "legacy-runner" {
		t.Fatalf("continuation lost current authority or original runtime: %+v", binding)
	}
	assertLegacyRunnerRequest(t, legacy)
}

func finishLegacyRunnerCheckpoint(t *testing.T, d *validationDriver, legacy workflow.ExecutionOperation, commands []string) workflow.NativeHandle {
	t.Helper()
	action := legacy.Material.ActionID
	d.submit(executionEvent(t, executionStarted(t, legacy)))
	issued, _ := driverState(t, d).WorkerInput(action, d.f.definition)
	answer, err := json.Marshal(worker.DevelopmentContinuation{Commands: commands, Summary: "Prepared original calls", RemainingWork: "Implement original responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	workspace := issued.Validation.Workspace
	paths, err := vcs.NewNative(workspace.Path, issued.VCS, nil).At(workspace.Path, workspace.Handle).ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if paths == nil {
		paths = []string{}
	}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), answer, definition.Digest(answer), paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = legacy.Ref
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatal("original runner progress was not accepted", accepted)
	}
	accepted := driverState(t, d).Results[action]
	handle := workflow.NativeHandle{Provider: host.DeepSeek, Payload: json.RawMessage(`{"sessionId":"original-dsh-session","inputId":"original-input","turn":1,"selection":{"model":"fixture-model"}}`)}
	d.f.dependencies.WorkerResultEvidence = func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
		if provider != "dsh" || directory != legacy.Directory || source["session"] != "original-dsh-session" {
			return worker.ResultSource{}, fmt.Errorf("fixture continuation lost its original identity")
		}
		return worker.ResultSource{Digest: accepted.PayloadDigest, SourceResult: accepted.SourceResult, TurnID: accepted.TurnID, Continuation: func() (workflow.NativeHandle, error) { return handle, nil }}, nil
	}
	ended := fixtureExecutionFact(t, d.f, legacy, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	ended.Execution.SourceResult = filepath.Join(legacy.Directory, "source.json")
	if err := os.WriteFile(ended.Execution.SourceResult, []byte(`{"session":"original-dsh-session"}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.submit(ended)
	return handle
}

func assertLegacyRunnerRequest(t *testing.T, legacy workflow.ExecutionOperation) {
	t.Helper()
	if body, err := os.ReadFile(filepath.Join(legacy.Directory, "native-request.json")); err != nil || !bytes.Equal(body, legacy.Request) {
		t.Fatal("the historical signed request changed", err)
	}
}

func runnerAuthorityDriver(t *testing.T, source string, work *developmentplan.GranularityReview, gates ...string) *validationDriver {
	t.Helper()
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	testkit.ConfigureNativePaths(t, root, source, host.DeepSeek)
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, source, nil, base, nil, work, gates...)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", driverState(t, d).ConfigurationName(), nil, func(config *settings.Configuration) error {
		choice := settings.ExecutionChoice{Provider: host.DeepSeek, Model: `["fixture","model"]`}
		config.Execution = map[string]settings.ExecutionChoice{"development": choice, "qa-blackbox": choice}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.f.dependencies.NativeExecutionBinding = harness.NativeBinding
	d.drive()
	return d
}

func TestCrossHostCommandAuthorityDoesNotBlockIndependentReadOnlyWork(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Claude, commandPlan(), "quality", "blackbox")
	development, _ := d.action(definition.HandlerDevelopmentBatch)
	qa, _ := d.action(definition.HandlerQADesign)
	owner := driverState(t, d).OwnerSession
	session := Session{Provider: host.Claude, Parent: owner, Caller: host.Call{Provider: host.Claude, Session: owner, Turn: "original-controller"}}
	claudeRoot, err := harness.NativeConfigRoot(host.Claude, stateSettings(driverState(t, d)).Values)
	if err != nil {
		t.Fatal(err)
	}
	rows := `{"type":"user","sessionId":"` + owner + `","cwd":` + strconv.Quote(d.f.root) + `,"permissionMode":"default"}` + "\n"
	if err := os.MkdirAll(filepath.Join(claudeRoot, "projects", "controller"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeRoot, "projects", "controller", owner+".jsonl"), []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := d.f.AdmitAndAdvance(t.Context(), session)
	reason := result.Blocked[development]
	if err != nil || !strings.Contains(reason, "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(reason, host.Claude) || !strings.Contains(reason, host.DeepSeek) {
		t.Fatalf("the unbound command duty did not receive its own useful refusal: %v %v", result.Blocked, err)
	}
	if started := onlyExecution(t, result); started.Kind != workflow.ExecutionStart || started.Provider != host.DeepSeek || started.Material.ActionID != qa || !started.ReadOnly || fixtureNativeRequest(t, started)["nativeCommands"] != false {
		t.Fatalf("the independent read-only QA duty was changed or delayed: %+v", started)
	}
	state := driverState(t, d)
	input, ok := state.WorkerInput(development, d.f.definition)
	attempt, active := state.CurrentAttempt(input.Pending.Task)
	if !ok || !active || len(attempt.Executions) != 0 {
		t.Fatalf("the original command duty did not stay pending without an execution: %+v", attempt)
	}
	legacy := claimLegacyRunner(t, d.f, d.run.WorkerMaterials[development])
	blocked, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || !strings.Contains(blocked.Blocked[development], "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("unstarted historical request gained authority: %v %v", blocked.Blocked, err)
	}
	assertOriginalRunnerObservation(t, blocked, legacy)
	d.submit(executionEvent(t, executionStarted(t, legacy)))
	running, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || running.Blocked[development] != "" {
		t.Fatalf("an already started runner could not report original evidence: %v %v", running.Blocked, err)
	}
	assertOriginalRunnerObservation(t, running, legacy)
	assertLegacyRunnerRequest(t, legacy)
}

// claudeControllerCaller is the controlling Claude conversation calling under
// the given permission mode.
func claudeControllerCaller(t *testing.T, d *validationDriver, mode string) host.Call {
	t.Helper()
	d.f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return t.TempDir(), nil }
	return host.Call{Provider: host.Claude, Session: driverState(t, d).OwnerSession, Turn: "original-controller", Source: host.CallSource{PermissionMode: mode}}
}

func TestClaudeControllerWithoutBypassRunsOnlyManagedCrossPlatformDuties(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Claude, commandPlan(), "quality", "blackbox")
	development, _ := d.action(definition.HandlerDevelopmentBatch)
	qa, _ := d.action(definition.HandlerQADesign)
	caller := claudeControllerCaller(t, d, "default")
	state := driverState(t, d)
	review, _ := state.WorkerInput(qa, d.f.definition)
	if choice, err := d.f.selectExecutionGrant(state, review, caller); err != nil || choice != nil {
		t.Fatalf("a read-only managed duty depended on the unmappable controller grant: %+v %v", choice, err)
	}
	work, _ := state.WorkerInput(development, d.f.definition)
	choice, err := d.f.selectExecutionGrant(state, work, caller)
	if choice != nil || !errors.Is(err, host.ErrUnmappableGrant) || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(err.Error(), `"default" permission mode`) {
		t.Fatalf("a native-command duty ran without the controller's mapped grant: %+v %v", choice, err)
	}
}

func TestClaudeBypassControllerSelectsTheDSHExecutorLevel(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Claude, commandPlan(), "quality")
	development, _ := d.action(definition.HandlerDevelopmentBatch)
	caller := claudeControllerCaller(t, d, "bypassPermissions")
	state := driverState(t, d)
	work, _ := state.WorkerInput(development, d.f.definition)
	choice, err := d.f.selectExecutionGrant(state, work, caller)
	if runtime.GOOS != "windows" {
		if choice != nil || !errors.Is(err, host.ErrUnmappableGrant) {
			t.Fatalf("a sandboxed bypass controller lent an unconfined grant: %+v %v", choice, err)
		}
		return
	}
	if err != nil || choice == nil || choice.Method != host.GrantExecutor || choice.Executor == nil || choice.Executor.Sandbox != "danger-full-access" {
		t.Fatalf("the bypass controller's development did not select the DSH executor level: %+v %v", choice, err)
	}
}

func TestMissingNativeStartAuthorityDoesNotBlockIndependentDevelopment(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, commandPlan(), "quality", "blackbox")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(d.f.root, home, "project", driverState(t, d).ConfigurationName(), nil, func(config *settings.Configuration) error {
		config.Execution["qa-blackbox"] = settings.ExecutionChoice{Provider: host.Codex}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	caller, _ := codexControllerCaller(t, d)
	session := Session{Provider: host.Codex, Parent: caller.Session, Caller: caller, ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return false }}
	qa, _ := d.action(definition.HandlerQADesign)
	development, _ := d.action(definition.HandlerDevelopmentBatch)
	result, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || !strings.Contains(result.Blocked[qa], "HOST_CHILD_PERMISSION_UNAVAILABLE") {
		t.Fatalf("ordinary caller did not preserve the original native waiting duty: %v %v", result.Blocked, err)
	}
	if start := onlyExecution(t, result); start.Kind != workflow.ExecutionStart || start.Material.ActionID != development || start.Provider != host.DeepSeek || start.Parent != "" {
		t.Fatalf("independent development was not issued: %v %v", start.Material.ActionID, start.Kind)
	}
}

// controllerSandboxState is a codex/sandbox-state value Codex supplies in its
// tools/call metadata.
const controllerSandboxState = `{"permissionProfile": {"type": "managed", "network": "restricted"}, "useMxc": false}`

// codexLentShell is the launch prefix a Codex call lends for state through
// launcher.
func codexLentShell(state, launcher string) *host.Confinement {
	return &host.Confinement{Argv: []string{launcher, "sandbox", "--sandbox-state-json", state, "--"}}
}

// lendControllerSandbox gives the controlling call the sandbox Codex lends
// with its tools/call metadata.
func lendControllerSandbox(t *testing.T, caller *host.Call) *host.Confinement {
	t.Helper()
	caller.Sandbox = codexLentShell(controllerSandboxState, filepath.Join(t.TempDir(), "codex.exe"))
	return caller.Sandbox
}

func signedConfinement(t *testing.T, grant map[string]any) *host.Confinement {
	t.Helper()
	var confinement *host.Confinement
	if err := json.Unmarshal(mustJSONBytes(t, grant["confinement"]), &confinement); err != nil {
		t.Fatal(err)
	}
	return confinement
}

func mustJSONBytes(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestControllerSandboxIsSignedAheadOfEveryOtherAuthority(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	prepare := func() (*workflow.ExecutionOperation, error) {
		return d.f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	}
	lent := lendControllerSandbox(t, &caller)
	writeCodexControllerTurn(write, &caller, "restricted", codexNoNetwork, "on-request")
	issued, err := prepare()
	if err != nil || issued == nil || issued.Kind != workflow.ExecutionStart {
		t.Fatalf("a restricted controller with its sandbox did not issue the runner: %+v %v", issued, err)
	}
	grant := signedRequestGrant(fixtureNativeRequest(t, *issued))
	restricted := host.Grant{Write: host.WriteAll, Read: host.ReadAll, Network: host.NetworkOff, Escalation: host.EscalationAsk}
	if grant["method"] != host.GrantConfinement || !signedConfinement(t, grant).Equal(lent) || !jsonValuesEqual(grant["controller"], grantValues(restricted)) ||
		grant["executor"] != nil || grant["handoff"] != nil {
		t.Fatalf("the runner was not signed into the controller's sandbox: %+v", grant)
	}
	for _, changed := range []struct {
		name    string
		sandbox *host.Confinement
	}{
		{"sandbox state", codexLentShell(`{"permissionProfile":{"type":"disabled"}}`, lent.Argv[0])},
		{"updated launcher", codexLentShell(controllerSandboxState, filepath.Join(t.TempDir(), "codex.exe"))},
		{"restored sandbox", lent},
	} {
		caller.Sandbox = changed.sandbox
		reissued, err := prepare()
		if err != nil || reissued == nil || reissued.Kind != workflow.ExecutionStart || reissued.Ref.AttemptID != issued.Ref.AttemptID || reissued.Ref == issued.Ref ||
			!signedConfinement(t, signedRequestGrant(fixtureNativeRequest(t, *reissued))).Equal(changed.sandbox) {
			t.Fatalf("a changed %s did not reissue the start in the current sandbox: %+v %v", changed.name, reissued, err)
		}
		if _, execution, err := driverState(t, d).Execution(issued.Ref); err != nil || !execution.Withdrawn() {
			t.Fatalf("a changed %s left the earlier start to run: %+v %v", changed.name, execution, err)
		}
		issued = reissued
	}
	caller.Sandbox = codexLentShell(controllerSandboxState, "")
	if operation, err := prepare(); operation != nil || !errors.Is(err, errCheckSandboxUnavailable) {
		t.Fatalf("a declaration without a launcher authorized the unsent start: %+v %v", operation, err)
	}
	caller.Sandbox = nil
	if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("a withdrawn sandbox kept the unsent start: %v", err)
	}
	caller.Sandbox = lent
	resumed, err := prepare()
	if err != nil || resumed == nil || resumed.Ref != issued.Ref || !bytes.Equal(resumed.Request, issued.Request) {
		t.Fatalf("the same sandbox did not keep the signed start: %+v %v", resumed, err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if confinement, err := checkConfinement(snapshot.State, snapshot.Revision); err != nil || !confinement.Equal(lent) {
		t.Fatalf("a later check does not run in the signed sandbox: %+v %v", confinement, err)
	}
	if confinement, err := checkConfinement(snapshot.State, 1); !errors.Is(err, errCheckSandboxUnavailable) || confinement != nil {
		t.Fatalf("a check issued before the runner took its later sandbox: %+v %v", confinement, err)
	}

	// The full-access controller lends its sandbox as well; runner levels
	// apply only without it.
	writeCodexControllerTurn(write, &caller, "full", codexFullAccess, "never")
	input, _ := snapshot.State.WorkerInput(action, d.f.definition)
	choice, err := d.f.selectExecutionGrant(snapshot.State, input, caller)
	if err != nil || choice == nil || choice.Method != host.GrantConfinement || !choice.Confinement.Equal(lent) || choice.Controller != unconfinedController {
		t.Fatalf("an unconfined controller's sandbox was not preferred: %+v %v", choice, err)
	}
}

func TestLentSandboxConfinesTheRunnerWhateverTheControllerGrantMaps(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	// A turn recorded with only a workspace-write sandbox policy has no
	// shared grant.
	write("event_msg", map[string]any{"type": "task_complete", "turn_id": caller.Turn})
	write("event_msg", map[string]any{"type": "task_started", "turn_id": "unmapped"})
	write("turn_context", map[string]any{"turn_id": "unmapped", "model": "original-model", "effort": "low", "approval_policy": "never", "sandbox_policy": map[string]string{"type": "workspace-write"}})
	caller.Turn = "unmapped"
	state := driverState(t, d)
	input, _ := state.WorkerInput(action, d.f.definition)
	if choice, err := d.f.selectExecutionGrant(state, input, caller); choice != nil || !errors.Is(err, host.ErrUnmappableGrant) {
		t.Fatalf("an unmapped controller without a sandbox supplied command permissions: %+v %v", choice, err)
	}
	lent := lendControllerSandbox(t, &caller)
	for provider, method := range map[string]string{input.Provider: host.GrantConfinement, state.RunProvider: host.GrantInherit} {
		input.Provider = provider
		choice, err := d.f.selectExecutionGrant(state, input, caller)
		if err != nil || choice == nil || choice.Method != method || !choice.Confinement.Equal(lent) || choice.Controller != (host.Grant{}) {
			t.Fatalf("the %s runner dropped the lent sandbox of an unmapped controller: %+v %v", provider, choice, err)
		}
	}
}

func TestSamePlatformRunnerCarriesTheControllerSandboxForChecks(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, _ := codexControllerCaller(t, d)
	state := driverState(t, d)
	input, _ := state.WorkerInput(action, d.f.definition)
	input.Provider = state.RunProvider
	if choice, err := d.f.selectExecutionGrant(state, input, caller); err != nil || choice == nil || choice.Method != host.GrantInherit || !choice.Controller.Unconfined() || choice.Confinement != nil || choice.Executor != nil || choice.Handoff != nil {
		t.Fatalf("a same-platform runner lost verified full access or received another authority: %+v %v", choice, err)
	}
	lent := lendControllerSandbox(t, &caller)
	choice, err := d.f.selectExecutionGrant(state, input, caller)
	if err != nil || choice == nil || choice.Method != host.GrantInherit || !choice.Confinement.Equal(lent) || choice.Executor != nil || choice.Handoff != nil {
		t.Fatalf("a same-platform runner did not keep native inheritance with the controller sandbox: %+v %v", choice, err)
	}
}

func TestControllerWithoutLauncherKeepsLocalChecksInsideItsAuthority(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, commandPlan(), "quality", "blackbox")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	design, _ := d.action(definition.HandlerQADesign)
	state := driverState(t, d)
	work, ok := state.WorkerInput(action, d.f.definition)
	if !ok || len(worker.EditCheckDefinitions(work)) != 2 {
		t.Fatal("expected the issued development build and test checks")
	}
	review, ok := state.WorkerInput(design, d.f.definition)
	if !ok || worker.NativeCommands(review.Handler) {
		t.Fatal("expected the managed QA design duty")
	}
	caller, write := codexControllerCaller(t, d)
	turn := func(id, profile, declared string) host.Call {
		t.Helper()
		writeCodexControllerTurn(write, &caller, id, profile, "on-request")
		metadata := mustJSONBytes(t, map[string]any{
			"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn},
			"codex/sandbox-state":   map[string]any{"permissionProfile": json.RawMessage(declared), "sandboxCwd": "file:///C:/project"},
		})
		call, err := host.ReadCall(metadata, nil)
		if err != nil {
			t.Fatal(err)
		}
		return call
	}
	native := work
	native.Provider = state.RunProvider
	if grant, err := d.f.selectExecutionGrant(state, native, caller); err != nil || grant == nil || grant.Method != host.GrantInherit || !grant.Controller.Unconfined() || grant.Confinement != nil {
		t.Fatalf("full access lost native inheritance: %+v %v", grant, err)
	}
	for _, tc := range []struct{ id, profile, declared string }{
		{"full", codexFullAccess, codexFullAccess},
		{"network", codexNoNetwork, codexNoNetwork},
		{"read-only", codexReadOnly, codexReadOnly},
		{"unmapped", `{"type":"external"}`, `{"type":"external"}`},
		{"different", codexFullAccess, codexNoNetwork},
	} {
		call := turn(tc.id, tc.profile, tc.declared)
		for _, input := range []workflow.WorkerInput{native, work} {
			if grant, err := d.f.selectExecutionGrant(state, input, call); grant != nil || !errors.Is(err, errCheckSandboxUnavailable) {
				t.Fatalf("%s controller authorized %s local checks: %+v %v", tc.id, input.Provider, grant, err)
			}
		}
	}
	readOnly := strings.Replace(codexReadOnly, `"network":"restricted"`, `"network":"enabled"`, 1)
	call := turn("level", readOnly, readOnly)
	grant, err := d.f.selectExecutionGrant(state, review, call)
	if err != nil || grant == nil || grant.Method != host.GrantExecutor || grant.Executor == nil || grant.Executor.Sandbox != "read-only" || !grant.Confinement.Equal(call.Sandbox) {
		t.Fatalf("eligible read-only executor was not selected: %+v %v", grant, err)
	}
	call = turn("managed", codexNoNetwork, codexNoNetwork)
	merge := work
	merge.Handler = definition.HandlerMergeResolve
	if choice, err := d.f.selectExecutionGrant(state, merge, call); choice != nil || err == nil || !strings.Contains(err.Error(), "widens network") {
		t.Fatalf("a command-capable runner without a fitting level inherited native authority: %+v %v", choice, err)
	}
	start, err := d.f.prepareExecution(t.Context(), design, Session{Provider: call.Provider, Parent: call.Session, Caller: call})
	if err != nil || start == nil || !start.ReadOnly || fixtureNativeRequest(t, *start)["nativeCommands"] != false {
		t.Fatalf("the managed duty could not run: %+v %v", start, err)
	}
	signed := signedRequestGrant(fixtureNativeRequest(t, *start))
	if signed["method"] != host.GrantInherit || !signedConfinement(t, signed).Equal(call.Sandbox) || signed["executor"] != nil || signed["handoff"] != nil {
		t.Fatalf("managed duty lost its signed sandbox declaration: %+v", signed)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	turn("later", codexFullAccess, codexFullAccess)
	workspace := work.Validation.Workspace
	for _, checks := range []workflow.CheckParameters{
		{WorkspaceID: workspace.ID, Check: work.Validation.Development.Batch.Checks[0]},
		{WorkspaceID: workspace.ID, QA: &workflow.QACheckParameters{WorkspaceRoot: workspace.Path, Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}},
	} {
		if request, err := d.f.checkRequest(snapshot.State, workflow.HostActionIntent{Revision: snapshot.Revision}, checks); request != nil || !errors.Is(err, errCheckSandboxUnavailable) {
			t.Fatalf("local check inherited a later turn: %+v %v", request, err)
		}
	}
}

// codexReadOnly is a Codex permission profile that reads everything and writes
// nothing.
const codexReadOnly = `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"}]},"network":"restricted"}`

func TestReadOnlyCodexControllerRefusesAWorkspaceWritingDuty(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, commandPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, write := codexControllerCaller(t, d)
	lendControllerSandbox(t, &caller)
	writeCodexControllerTurn(write, &caller, "read-only", codexReadOnly, "never")
	state := driverState(t, d)
	input, _ := state.WorkerInput(action, d.f.definition)
	for _, provider := range []string{input.Provider, state.RunProvider} {
		input.Provider = provider
		if choice, err := d.f.selectExecutionGrant(state, input, caller); choice != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("a read-only controller signed the %s development runner: %+v %v", provider, choice, err)
		}
	}
}

// lendDSHSandbox records the DSH parent's sandbox under mode and lends the
// shell DSH gives for it with the caller; danger-full-access lends none.
func lendDSHSandbox(t *testing.T, caller *host.Call, mode, workspaceRoot string) {
	t.Helper()
	caller.Sandbox = nil
	if mode != "danger-full-access" {
		caller.Sandbox = &host.Confinement{Argv: []string{filepath.Join(t.TempDir(), "DSH Desktop.exe"), "runner.js", "--workspace", workspaceRoot, "--mode", mode, "--"},
			Environment: map[string]string{"ELECTRON_RUN_AS_NODE": "1"}}
	}
	record := map[string]any{"session": caller.Session, "transcript": caller.Owner.Transcript, "mode": mode, "workspaceRoot": workspaceRoot, "sandbox": caller.Sandbox, "pid": os.Getpid()}
	if err := writeJSONAtomic(caller.NativeCommandPolicy, record); err != nil {
		t.Fatal(err)
	}
}

func TestDSHControllerLendsItsSandboxShellToRunnersAndChecks(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	state := driverState(t, d)
	input, _ := state.WorkerInput(action, d.f.definition)
	workspace := materialWorkspace(d.f.root, input)
	selectFor := func(provider string) (*host.ExecutionGrant, error) {
		input.Provider = provider
		return d.f.selectExecutionGrant(state, input, caller)
	}
	lendDSHSandbox(t, &caller, "danger-full-access", workspace)
	if choice, err := selectFor(host.Codex); err != nil || choice == nil || choice.Method != host.GrantHandoff || choice.Confinement != nil {
		t.Fatalf("a full-access DSH parent did not take over the runner's commands: %+v %v", choice, err)
	}
	lendDSHSandbox(t, &caller, "workspace-write", workspace)
	for provider, method := range map[string]string{host.Codex: host.GrantConfinement, host.DeepSeek: host.GrantInherit} {
		choice, err := selectFor(provider)
		if err != nil || choice == nil || choice.Method != method || !choice.Confinement.Equal(caller.Sandbox) || choice.Controller.Write != host.WriteWorkspace || choice.Handoff != nil || choice.Executor != nil {
			t.Fatalf("the %s runner was not signed into the DSH parent's shell: %+v %v", provider, choice, err)
		}
	}
	prepare := func() (*workflow.ExecutionOperation, error) {
		return d.f.prepareExecution(t.Context(), action, Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller})
	}
	issued, err := prepare()
	if err != nil || issued == nil || issued.Kind != workflow.ExecutionStart {
		t.Fatalf("the confined runner was not issued: %+v %v", issued, err)
	}
	if grant := signedRequestGrant(fixtureNativeRequest(t, *issued)); grant["method"] != host.GrantConfinement || !signedConfinement(t, grant).Equal(caller.Sandbox) {
		t.Fatalf("the issued runner does not carry the DSH shell: %+v", grant)
	}
	lendDSHSandbox(t, &caller, "workspace-write", workspace)
	reissued, err := prepare()
	if err != nil || reissued == nil || reissued.Ref == issued.Ref || !signedConfinement(t, signedRequestGrant(fixtureNativeRequest(t, *reissued))).Equal(caller.Sandbox) {
		t.Fatalf("a changed DSH shell did not reissue the start: %+v %v", reissued, err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, execution, err := snapshot.State.Execution(issued.Ref); err != nil || !execution.Withdrawn() {
		t.Fatalf("a changed DSH shell left the earlier start to run: %+v %v", execution, err)
	}
	if confinement, err := checkConfinement(snapshot.State, snapshot.Revision); err != nil || !confinement.Equal(caller.Sandbox) {
		t.Fatalf("a later check does not run in the DSH shell: %+v %v", confinement, err)
	}
	lent := caller.Sandbox
	lendDSHSandbox(t, &caller, "read-only", workspace)
	for _, provider := range []string{host.Codex, host.DeepSeek} {
		if choice, err := selectFor(provider); choice != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("a read-only DSH parent signed the %s development runner: %+v %v", provider, choice, err)
		}
	}
	caller.Sandbox = lent
	if choice, err := selectFor(host.Codex); choice != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("a shell lent under the earlier mode was signed: %+v %v", choice, err)
	}
}

// supportedHosts are the platforms the program supports, captured before any
// test registers a fixture platform in the shared registry.
var supportedHosts = host.All()

func TestDSHAutomaticCallsPreserveParentAuthority(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false, "blackbox")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	state := driverState(t, d)
	work, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("missing development input")
	}
	workspace := materialWorkspace(d.f.root, work)
	review := workflow.WorkerInput{Handler: definition.HandlerQAReview}
	auto := func(withPolicy bool) host.Call {
		t.Helper()
		meta := map[string]any{"formal-gates/owner": map[string]string{"provider": owner.Provider, "session": owner.Session, "transcript": owner.Transcript}}
		if withPolicy {
			source := map[string]any{"policy": caller.NativeCommandPolicy}
			if caller.Sandbox != nil {
				source["sandbox"] = caller.Sandbox
			}
			meta["formal-gates/native-command-source"] = source
		}
		call, err := host.ReadCall(mustJSONBytes(t, meta), nil)
		if err != nil || call.Provider != owner.Provider || call.Session != owner.Session || call.DirectCommands || call.DirectEditChecks {
			t.Fatalf("automatic parent call has the wrong identity or command authority: %+v %v", call, err)
		}
		return call
	}
	lendDSHSandbox(t, &caller, "workspace-write", workspace)
	for _, runner := range supportedHosts {
		if !runner.Installable {
			continue
		}
		provider := runner.ID
		review.Provider = provider
		if grant, err := d.f.selectExecutionGrant(state, review, auto(false)); grant != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
			t.Errorf("owner identity alone admitted the automatic %s review: %+v %v", provider, grant, err)
		}
		if grant, err := d.f.selectExecutionGrant(state, review, auto(true)); err != nil || grant == nil || !grant.Confinement.Equal(caller.Sandbox) || grant.Controller.Write != host.WriteWorkspace || grant.Handoff != nil {
			t.Errorf("automatic %s review lost the original parent sandbox: %+v %v", provider, grant, err)
		}
	}
	lendDSHSandbox(t, &caller, "danger-full-access", workspace)
	for _, runner := range supportedHosts {
		if !runner.Installable {
			continue
		}
		provider := runner.ID
		review.Provider = provider
		if grant, err := d.f.selectExecutionGrant(state, review, auto(true)); err != nil || grant == nil || !grant.Controller.Unconfined() || grant.Method != host.GrantInherit || grant.Confinement != nil {
			t.Errorf("automatic %s review did not record verified full access: %+v %v", provider, grant, err)
		}
	}
	if grant, err := d.f.selectExecutionGrant(state, work, auto(true)); grant != nil || err == nil {
		t.Fatalf("a background call supplied a foreground command turn: %+v %v", grant, err)
	}

	lendDSHSandbox(t, &caller, "workspace-write", workspace)
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: auto(true)}
	issued, err := d.f.prepareExecution(t.Context(), action, session)
	if err != nil || issued == nil || issued.Kind != workflow.ExecutionStart || !signedConfinement(t, signedRequestGrant(fixtureNativeRequest(t, *issued))).Equal(caller.Sandbox) {
		t.Fatalf("automatic parent did not confine development: %+v %v", issued, err)
	}
	design, _ := d.action(definition.HandlerQADesign)
	observer := d.f.dependencies
	observer.NativeConfigRoot = func(string, settings.Values) (string, error) {
		t.Error("runner observation tried to acquire the controller's permissions")
		return "", errors.New("controller configuration unavailable")
	}
	observer.PerformExecution = func(_ context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Kind != workflow.ExecutionObserve || op.Ref != issued.Ref || op.RequestDigest != issued.RequestDigest {
			return workflow.ExecutionObservation{}, fmt.Errorf("observer received another execution")
		}
		return executionStarted(t, *issued), nil
	}
	for range 2 {
		if err := observer.ExecutionObserved(t.Context(), issued.Directory); err != nil {
			t.Fatal(err)
		}
		if attempt, _ := driverState(t, d).AttemptForAction(design); len(attempt.Executions) != 0 {
			t.Fatalf("runner observation signed another duty without the original controller")
		}
	}
	lendDSHSandbox(t, &caller, "workspace-write", workspace)
	session.Caller = auto(true)
	result, err := d.f.AdmitAndAdvance(t.Context(), session)
	if err != nil || len(result.Blocked) != 0 {
		t.Fatalf("the parent did not regain the independent QA duty: %v %v", err, result.Blocked)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, ok := snapshot.State.AttemptForAction(design)
	if !ok || len(attempt.Executions) != 1 || attempt.Executions[0].ClaimRevision == 0 {
		t.Fatalf("expected one original QA execution: %+v", attempt)
	}
	resource := work.Validation.Workspace
	for _, check := range []workflow.CheckParameters{
		{WorkspaceID: resource.ID, Check: work.Validation.Development.Batch.Checks[0]},
		{WorkspaceID: resource.ID, QA: &workflow.QACheckParameters{WorkspaceRoot: resource.Path, Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"go", "version"}}}},
	} {
		request, err := d.f.checkRequest(snapshot.State, workflow.HostActionIntent{Revision: snapshot.Revision}, check)
		if err != nil || !request.Confinement.Equal(caller.Sandbox) {
			t.Fatalf("a local check lost the current automatic QA sandbox: %+v %v", request, err)
		}
	}
}

func TestDeferredChildStartRechecksControllerSandbox(t *testing.T) {
	f, session := ownedExecutionApplication(t, codexShellThread, host.Codex)
	caller, write := codexControllerCaller(t, &validationDriver{f: f})
	session.Caller = caller
	issued := onlyExecution(t, executionAdvance(t, f, session))
	if _, err := f.AdmitAndAdvance(t.Context(), Session{ObserveOnly: true}, executionEvent(t, deferredStartFact(issued))); err != nil {
		t.Fatal(err)
	}
	writeCodexControllerTurn(write, &caller, "confined", codexNoNetwork, "never")
	stale, err := f.AdmitAndAdvance(t.Context(), session)
	if err != nil || len(stale.Operations) != 0 || !strings.Contains(stale.Blocked[issued.Material.ActionID], "HOST_PERMISSION_UNAVAILABLE") {
		t.Fatalf("an expired parent call authorized a deferred start: operations=%d blocked=%v err=%v", len(stale.Operations), stale.Blocked, err)
	}
	lent := lendControllerSandbox(t, &caller)
	session.Caller = caller
	resumed := onlyExecution(t, executionAdvance(t, f, session))
	if resumed.Kind != workflow.ExecutionStart || resumed.Ref == issued.Ref || resumed.Ref.AttemptID != issued.Ref.AttemptID ||
		resumed.Parent != issued.Parent || resumed.Material != issued.Material || !signedConfinement(t, signedRequestGrant(fixtureNativeRequest(t, resumed))).Equal(lent) {
		t.Fatalf("a deferred child started outside the current parent sandbox: %s %s", resumed.Kind, resumed.Ref.ExecutionID)
	}
	if got, err := checkConfinement(driverState(t, &validationDriver{f: f}), resumed.StartDelivery); err != nil || !got.Equal(lent) {
		t.Fatalf("a deferred child's check retained the earlier permission: %+v %v", got, err)
	}
}

func TestControllerSandboxChangeStartsAFreshContinuation(t *testing.T) {
	d := runnerAuthorityDriver(t, host.Codex, editCheckPlan(), "quality")
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	caller, _ := codexControllerCaller(t, d)
	lent := lendControllerSandbox(t, &caller)
	prepare := func() (*workflow.ExecutionOperation, error) {
		return d.f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	}
	issued, err := prepare()
	if err != nil || issued == nil {
		t.Fatalf("the original runner was not issued: %+v %v", issued, err)
	}
	commands := []string{commandfixture.Shell("printf edit", "[Console]::WriteLine('edit')"), commandfixture.Shell("printf build", "[Console]::WriteLine('build')")}
	handle := finishLegacyRunnerCheckpoint(t, d, *issued, commands)
	updated := codexLentShell(controllerSandboxState, filepath.Join(t.TempDir(), "codex.exe"))
	caller.Sandbox = updated
	fresh, err := prepare()
	if err != nil || fresh == nil || fresh.Ref.AttemptID != issued.Ref.AttemptID || fresh.Ref == issued.Ref {
		t.Fatalf("an updated launcher did not reissue the duty: %+v %v", fresh, err)
	}
	request := fixtureNativeRequest(t, *fresh)
	if request["continuation"] != nil || !signedConfinement(t, signedRequestGrant(request)).Equal(updated) {
		t.Fatalf("an updated launcher continued the signed session: %+v", request)
	}
	caller.Sandbox = lent
	continued, err := prepare()
	if err != nil || continued == nil || continued.Ref == fresh.Ref {
		t.Fatalf("the restored sandbox did not reissue the duty: %+v %v", continued, err)
	}
	request = fixtureNativeRequest(t, *continued)
	if grant := signedRequestGrant(request); !jsonValuesEqual(request["continuation"], handle) || grant["method"] != host.GrantConfinement || !signedConfinement(t, grant).Equal(lent) {
		t.Fatalf("the original sandbox did not continue its signed session: %+v", request)
	}
}

func TestChecksRunInTheSandboxOfTheRunnerSignedBeforeThem(t *testing.T) {
	signed := func(method string, confinement *host.Confinement) workflow.Execution {
		directory := t.TempDir()
		body := mustJSONBytes(t, map[string]any{"binding": map[string]any{host.ExecutionGrantField: host.ExecutionGrant{Method: method, Controller: unconfinedController, Confinement: confinement}}})
		if err := os.WriteFile(filepath.Join(directory, "native-request.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
		return workflow.Execution{Directory: directory, RequestDigest: definition.Digest(body)}
	}
	samePlatform := codexLentShell(`{"first":true}`, filepath.Join(t.TempDir(), "codex.exe"))
	independent := codexLentShell(`{"second":true}`, samePlatform.Argv[0])
	first, second, unclaimed := signed(host.GrantInherit, samePlatform), signed(host.GrantConfinement, independent), signed(host.GrantConfinement, &host.Confinement{})
	first.ClaimRevision, second.ClaimRevision = 3, 7
	state := &workflow.State{Attempts: map[string]workflow.Attempt{
		"review": {Executions: []workflow.Execution{first}},
		"build":  {Executions: []workflow.Execution{unclaimed, second}},
	}}
	for _, scenario := range []struct {
		issued uint64
		want   *host.Confinement
	}{{2, nil}, {3, samePlatform}, {6, samePlatform}, {9, independent}} {
		got, err := checkConfinement(state, scenario.issued)
		if err != nil || !got.Equal(scenario.want) {
			t.Fatalf("a check issued at %d runs in %+v, want %+v: %v", scenario.issued, got, scenario.want, err)
		}
	}
	missing := signed(host.GrantInherit, codexLentShell(controllerSandboxState, ""))
	restored := signed(host.GrantConfinement, independent)
	missing.ClaimRevision, restored.ClaimRevision = 10, 12
	state.Attempts["managed"] = workflow.Attempt{Executions: []workflow.Execution{missing}}
	state.Attempts["parallel"] = workflow.Attempt{Executions: []workflow.Execution{restored}}
	if got, err := checkConfinement(state, 11); got != nil || !errors.Is(err, errCheckSandboxUnavailable) {
		t.Fatalf("a later parallel launcher supplied authority for an earlier check: %+v %v", got, err)
	}
	if got, err := checkConfinement(state, 12); err != nil || !got.Equal(independent) {
		t.Fatalf("a restored launcher did not apply to its subsequent check: %+v %v", got, err)
	}
	unsigned := workflow.Execution{Directory: t.TempDir(), ClaimRevision: 13}
	body := []byte(`{"binding":{}}`)
	if err := os.WriteFile(filepath.Join(unsigned.Directory, "native-request.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	unsigned.RequestDigest = definition.Digest(body)
	full := signed(host.GrantInherit, nil)
	full.ClaimRevision = 15
	state.Attempts["automatic"] = workflow.Attempt{Executions: []workflow.Execution{unsigned, full}}
	for _, provider := range []string{host.DeepSeek, host.Codex} {
		state.RunProvider = provider
		for _, issued := range []uint64{2, 14} {
			if got, err := checkConfinement(state, issued); got != nil || !errors.Is(err, errCheckSandboxUnavailable) {
				t.Fatalf("an absent %s authority admitted a local check at %d: %+v %v", provider, issued, got, err)
			}
		}
		if got, err := checkConfinement(state, 15); got != nil || err != nil {
			t.Fatalf("verified %s full access was refused: %+v %v", provider, got, err)
		}
	}
	second.RequestDigest = "sha256:changed"
	state.Attempts["build"] = workflow.Attempt{Executions: []workflow.Execution{second}}
	if got, err := checkConfinement(state, 9); err == nil {
		t.Fatalf("a check took its sandbox from an unsigned request: %+v", got)
	}
}

func codexControllerCaller(t *testing.T, d *validationDriver) (host.Call, func(string, map[string]any)) {
	t.Helper()
	parent := driverState(t, d).OwnerSession
	coderHome := t.TempDir()
	d.f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return coderHome, nil }
	d.f.dependencies.NativeExecutionBinding = harness.NativeBinding
	coderSession := filepath.Join(coderHome, "sessions", "2026", "11", "27")
	if err := os.MkdirAll(coderSession, 0700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(coderSession, "rollout-2026-11-27T08-00-00-"+parent+".jsonl")
	file, err := os.Create(rollout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	write := func(kind string, data map[string]any) {
		t.Helper()
		if err := json.NewEncoder(file).Encode(map[string]any{"type": kind, "payload": data}); err != nil {
			t.Fatal(err)
		}
	}
	write("session_meta", map[string]any{"id": parent, "session_id": parent, "source": "vscode"})
	caller := host.Call{Provider: host.Codex, Session: parent, Turn: "controller-turn", ItemID: "controller-cell", CallID: "controller-callback", Source: host.CallSource{Transport: host.CodexCodeModeTransport}}
	writeCodexControllerCall(t, write, d.f, caller, "controller-outer")
	return caller, write
}

func writeCodexControllerCall(t *testing.T, write func(string, map[string]any), f *Application, caller host.Call, outer string) {
	t.Helper()
	write("event_msg", map[string]any{"type": "task_started", "turn_id": caller.Turn})
	write("turn_context", map[string]any{"turn_id": caller.Turn, "model": "original-model", "effort": "low", "sandbox_policy": map[string]string{"type": "danger-full-access"}, "approval_policy": map[string]any{"granular": map[string]bool{"mcp_elicitations": true}}})
	descriptor, err := host.Lookup(host.Codex)
	if err != nil {
		t.Fatal(err)
	}
	// The parent entry is the cell an original parent runs to regain native authority.
	_, script, _ := strings.Cut(strings.TrimSuffix(descriptor.ParentEntry(f.root, f.runID), "\n```"), "```js\n")
	write("response_item", map[string]any{"type": "custom_tool_call", "id": caller.ItemID, "call_id": outer, "name": "exec", "input": script,
		"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": caller.Turn}})
}
