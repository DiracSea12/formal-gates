package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"formal-gates/internal/mcp"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestWorkflowNativeOperationRequiresItsOriginalAnswerReceipt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", "original-permission")
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"original-permission","method":"session/request_permission","status":"pending","options":[{"optionId":"original-allow","kind":"allow_once"},{"optionId":"original-deny","kind":"reject_once"}]}]`)
	var output, diagnostics bytes.Buffer
	if code := Run("formal-gates", []string{"native", "respond", "--root", root, "--run", "1", "--question", "1", "--choice", "1"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	paths, err := filepath.Glob(filepath.Join(job, "input-payloads", "*", "decisions", "payload-*"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	decision, err := harness.ReadNativeDecisionMaterial(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	candidate := decision.NativeAnswerCandidate
	original, err := os.ReadFile(filepath.Join(job, "interaction-pending.json"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), nativeControl: func(_ context.Context, request any) (json.RawMessage, error) {
		calls++
		arguments := request.(map[string]any)
		material, ok := arguments["material"].(string)
		actual, readErr := harness.ReadNativeDecisionMaterial(material)
		if arguments["root"] != root || arguments["run"] != 1 || !ok || readErr != nil || !reflect.DeepEqual(actual.NativeAnswerCandidate, candidate) {
			t.Error("operation lost original saved decision identity", arguments)
		}
		return json.RawMessage(`{"isError":false,"accepted":true}`), nil
	}}
	receipt, err := executeWorkflowNativeAnswer(streams, root, run, candidate)
	if err == nil || !strings.Contains(err.Error(), "NATIVE_ANSWER_UNACCEPTED") || calls != 1 || receipt.Status != "" {
		t.Fatal("unrecorded host success became an answer", calls, receipt, err)
	}
	after, err := os.ReadFile(filepath.Join(job, "interaction-pending.json"))
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("unrecorded success changed original pending", err)
	}
	if _, err := os.Stat(filepath.Join(job, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("unrecorded success wrote an answer", err)
	}
}

func TestWorkflowConsumerLeavesOriginalRouteForConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil || len(original.PendingAsks) == 0 || original.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
		t.Fatal("fixture did not reach the original route Ask", err)
	}
	want := workflowPlanDecisionFixture(t, f)
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("current host declined the original plan")
	calls := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmation: func(value any) error {
		calls++
		candidate, ok := value.(app.ControlCandidate)
		if !ok || candidate.Run.Revision != original.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID || !reflect.DeepEqual(candidate.Event.RouteDecision(), want.Event.RouteDecision()) {
			t.Error("host received a different original route or development plan")
		}
		return denied
	}}
	result, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || calls != 0 || result.Boundary != workflowAsk {
		t.Fatalf("consumer did not preserve the conversation choice: calls=%d boundary=%s err=%v", calls, result.Boundary, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
		t.Fatal("denied approval changed the original pending plan", err)
	}
}

func TestWorkflowDriveWithoutRequestPermissionKeepsOriginalControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, descriptor := range host.All() {
		if !descriptor.Installable || descriptor.ID == host.Codex {
			continue
		}
		platform := descriptor.InstallName
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			target := installConfirmationHost(t, root, platform)
			if platform == "workbuddy" {
				peer := filepath.Join(t.TempDir(), installTestBinaryName())
				build := exec.Command("go", "build", "-o", peer, filepath.Join("testdata", "native_paths_peer.go"))
				if output, err := build.CombinedOutput(); err != nil {
					t.Fatalf("build native discovery peer: %v\n%s", err, output)
				}
				t.Setenv("WORKFLOW_NATIVE_CALLS", filepath.Join(t.TempDir(), "discovery-calls"))
				path := filepath.Join(root, ".gates", "config.json")
				var config map[string]any
				if err := readJSONFileInto(path, &config); err != nil {
					t.Fatal(err)
				}
				config["workbuddyExecutable"] = peer
				mustWriteCLI(t, path, string(mustJSON(t, config)))
			}
			admission, err := installation.ResolveEngineAdmission(root, target)
			if err != nil {
				t.Fatal(err)
			}
			receipt := writerIntakeReceipt(t, root)
			cliStartRepo(t, root)
			base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
			f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Owner: controllerBinding(root, admission.Provider, feedbackParent), Settings: frozenStartSettings(t, root, admission.Provider), Request: app.StartRequest{
				RunID: "native-control", BaseSnapshot: base, Provider: admission.Provider, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt,
			}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
			if err != nil {
				t.Fatal(err)
			}
			workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Original reviewed responsibilities stay together"})
			if _, err := f.RequestWorkflowChoice(); err != nil {
				t.Fatal(err)
			}
			original, err := f.Show()
			if err != nil || len(original.PendingAsks) == 0 || original.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
				t.Fatal("not at original route", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			refusal := errors.New("host refused the later original candidate")
			calls := 0
			_, err = callConfirmationTool("drive", mustJSON(t, map[string]any{"root": root, "run": 1}), IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx}, func(value any) error {
				calls++
				candidate, ok := value.(app.ControlCandidate)
				if !ok || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID {
					t.Error("callback did not receive original later candidate")
				}
				return refusal
			}, root, target)
			after, readErr := f.Show()
			if calls != 0 || err != nil || readErr != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
				t.Fatalf("drive admission replaced later specific approval: calls=%d err=%v read=%v revision=%d/%d", calls, err, readErr, after.Revision, original.Revision)
			}
		})
	}
}

func TestWorkflowPendingBusinessChoiceDoesNotConsumeHostApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, semantic := range []bool{false, true} {
		t.Run(fmt.Sprintf("semantic=%t", semantic), func(t *testing.T) {
			root := t.TempDir()
			f := startAdmittedEngineRun(t, root)
			if semantic {
				request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				request.Event.Request.Adoption = nil
				if _, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed responsibilities together"})
				if _, err := f.RequestWorkflowChoice(); err != nil {
					t.Fatal(err)
				}
			}
			original, err := f.Show()
			if err != nil || len(original.PendingAsks) == 0 {
				t.Fatal("original control was not published", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stderr: io.Discard}
			calls := 0
			if semantic {
				streams.nativeForm = func(value any) error {
					calls++
					value.(*mcp.Form).Content = json.RawMessage(`{"choice":"abort","reason":"Original user response arrived after cancellation"}`)
					cancel()
					return nil
				}
			} else {
				streams.confirmation = func(any) error {
					calls++
					cancel()
					return nil
				}
			}
			if changed, err := confirmPendingWorkflowDecisions(streams, f, original); changed || err != nil || calls != 0 {
				t.Fatal("host permission was consumed for an undecided chat choice", changed, calls, err)
			}
			after, err := f.Show()
			if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
				t.Fatal("late approval changed the original control", err)
			}
		})
	}
}

func TestWorkflowRecoveryKeepsItsOriginalConversationChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	_, original := workflowFailedExecutionFixture(t, f, "Original native interaction needs a recovery choice.")
	offers, err := f.PrepareControlDecisionGroup(original, nil, app.DecisionConversation)
	if err != nil || len(offers) != 0 {
		t.Fatal("automatic recovery was mistaken for a direct user request", offers, err)
	}
	cancelled := errors.New("user cancelled original recovery choices")
	calls := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, nativeForm: func(value any) error {
		calls++
		form := value.(*mcp.Form)
		choice := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)["enum"].([]string)
		if !reflect.DeepEqual(choice, []string{"fresh"}) {
			return errors.New("automatic recovery proactively offered protected operations")
		}
		return cancelled
	}}
	feedback, err := consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || feedback.Boundary != workflowAsk || calls != 0 {
		t.Fatal("recovery did not preserve the original chat choice", feedback.Boundary, calls, err)
	}
	_, err = consumeWorkflow(streams, f, root, original.RunID)
	if err != nil || calls != 0 {
		t.Fatal("consumer reopened a native form before the user chose an effect", calls, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
		t.Fatal("cancelled recovery changed the original obligation", err)
	}
}

func TestWorkflowReplanHoldsRecoveryUntilTheUnitIsConfirmed(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		name         string
		prepare      bool
		otherBlocker bool
	}{
		{name: "unit-revised", prepare: true},
		{name: "unit-unchanged"},
		{name: "requirement-change-pending", otherBlocker: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			f, runID := workflowDevelopmentFixture(t, root)
			issued, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			var developer string
			for id := range issued.WorkerMaterials {
				developer = id
			}
			operation := workflowExecutionFixture(t, f, developer)
			archiveNativeConsumer(t, root, operation)
			if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
				t.Fatal(err)
			}
			unit := developer[strings.LastIndex(developer, ":")+1:]
			submit := func(input app.ControlInput) {
				t.Helper()
				candidate, err := f.PrepareCurrentControl(input)
				if err != nil {
					t.Fatal(err)
				}
				if accepted, _, err := submitCLIControlWithHost(t, f, candidate); err != nil || accepted.Status != "ACCEPTED" {
					t.Fatal("control was not accepted", accepted, err)
				}
			}
			consume := func() app.Run {
				t.Helper()
				if _, err := consumeWorkflow(IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard}, f, root, runID); err != nil {
					t.Fatal(err)
				}
				run, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				return run
			}
			submit(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
			ended := workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
			if _, _, err := f.Submit(ended); err != nil {
				t.Fatal(err)
			}
			attempt, execution, err := nativeConsumerState(t, f).Execution(operation.Ref)
			if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 {
				t.Fatal("requirement barrier lost the original interruption", attempt, execution, err)
			}
			if code, err := runRequirement([]string{"edit", "--root", root, "--run", "1", "--item", "1", "--requirement", "The engine keeps the run binding and accepts the revised input."}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: io.Discard, Stderr: io.Discard}); err != nil || code != 0 {
				t.Fatal("could not edit the formal requirement", code, err)
			}
			frozen, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			work := make([]app.WorkChoice, len(frozen.RequirementWork))
			for i := range work {
				work[i] = app.WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The user retains this work."}
			}
			submit(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askIndex(t, frozen, workflow.ControlRequestRequirementChange), Requirement: &app.RequirementChangeInput{
				Classification: workflow.RequirementClassificationChanged,
				Work:           work,
				Impact:         workflow.RequirementImpact{ChangedItems: []string{"The accepted input changes."}, CarryReasons: []string{"Existing work remains applicable."}},
				Redo:           []string{"start-readiness", "topology", "route"},
			}})
			// The revised plan keeps one workspace. It either puts a new
			// preparation unit before the interrupted unit or revises another unit.
			plan := workflowSerialPlan()
			for i := range plan.Batches {
				batch := &plan.Batches[i]
				switch {
				case test.prepare && batch.ID == unit:
					batch.DependsOn = []string{"prep"}
				case !test.prepare && batch.ID != unit:
					batch.Deliverable = "command output for the revised input"
				default:
					continue
				}
				plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: batch.ID, Reason: "The revised input changes this unit."})
			}
			if test.prepare {
				plan.Batches = append([]developmentplan.DevelopmentBatch{{ID: "prep", Owner: "master-merge", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "prep-entry", Description: "prepare the revised input"}}, Deliverable: "prepared input", PublicEntry: "prep command", Artifacts: []string{"prep.go"}, Interfaces: "documented command arguments", StateBoundary: "no persistent command state", Risk: "incorrect prepared input", DoD: []developmentplan.DevelopmentCriterion{{ID: "prep-contract", Description: "the prepared input is documented"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "prep-build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete project"}, {ID: "prep-tests", Purpose: developmentplan.CheckFullTests, Goal: "Run the complete project suite"}}, Rollback: "revert the preparation", Recovery: "retry from the confirmed source", Handoff: "document the prepared input", ContextCost: "one preparation unit"}}, plan.Batches...)
			}
			workflowReviewFixture(t, f, root, plan)
			if test.otherBlocker {
				submit(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
			}
			replanning := consume()
			attempt, execution, err = nativeConsumerState(t, f).Execution(operation.Ref)
			if err != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted {
				t.Fatal("unconfirmed plan replaced the original stopped writer", attempt, execution, err)
			}
			if test.otherBlocker {
				if replanning.PendingRequirementAsk == nil || replanning.Next.Kind != workflow.KindAsk ||
					askIndex(t, replanning, workflow.ControlRecovery) != 0 || askIndex(t, replanning, workflow.ControlSelectRoute) != 0 ||
					len(replanning.WorkerMaterials) != 0 {
					t.Fatal("the pending requirement change did not hold dispatch and the original recovery", replanning.PendingAsks, replanning.WorkerMaterials)
				}
				return
			}
			// The original stopped writer cannot be replaced before the revised
			// plan is accepted.
			if askIndex(t, replanning, workflow.ControlRecovery) != 0 || askIndex(t, replanning, workflow.ControlReviewFindingDecision) == 0 {
				t.Fatal("replanning did not hold recovery behind plan disposition", replanning.PendingAsks)
			}
			if _, offered := replanning.WorkerMaterials[developer]; offered {
				t.Fatal("held unit was offered for execution", replanning.WorkerMaterials)
			}
			if _, _, err := submitCLIControlWithHost(t, f, workflowPlanDecisionFixture(t, f)); err != nil {
				t.Fatal(err)
			}
			confirmed := consume()
			if !test.prepare {
				if askIndex(t, confirmed, workflow.ControlRecovery) != 0 {
					t.Fatal("physical interruption requested a manual recovery decision", confirmed.PendingAsks)
				}
				replacement := workflowExecutionFixture(t, f, developer)
				if replacement.Ref.Task != operation.Ref.Task || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID {
					t.Fatal("unchanged responsibility did not retain its original attempt", operation.Ref, replacement.Ref)
				}
				attempt, _, err := nativeConsumerState(t, f).Execution(operation.Ref)
				if err != nil || len(attempt.Executions) != 2 || attempt.BusinessFailures != 0 {
					t.Fatal("physical replacement changed the business retry budget", attempt, err)
				}
				reopened, err := f.Dependencies().Open(root, runID)
				if err != nil {
					t.Fatal(err)
				}
				if repeated := workflowExecutionFixture(t, reopened, developer); repeated.Ref != replacement.Ref {
					t.Fatal("reopen issued another replacement", repeated.Ref, replacement.Ref)
				}
				return
			}
			if len(confirmed.PendingAsks) != 0 {
				t.Fatal("revised unit left a decision", confirmed.PendingAsks)
			}
			if _, pending := confirmed.PendingActions[developer]; pending {
				t.Fatal("replaced unit still holds the workspace", confirmed.PendingActions)
			}
			if _, retired := confirmed.WorkerMaterials[developer]; retired || len(confirmed.WorkerMaterials) == 0 {
				t.Fatal("the confirmed plan issued none of its units", confirmed.WorkerMaterials)
			}
		})
	}
}

// workflowSerialPlan is the component plan developed in one workspace.
func workflowSerialPlan() *developmentplan.GranularityReview {
	plan := workflowComponentPlan()
	plan.Reason = "the command components share one implementation workspace"
	for i := range plan.Batches {
		plan.Batches[i].Owner = "master-merge"
	}
	return plan
}

// workflowDevelopmentFixture adopts the plan and issues its first developer.
func workflowDevelopmentFixture(t *testing.T, root string) (*app.Application, string) {
	t.Helper()
	f, run := workflowAdoptedPlanFixture(t, root)
	if len(run.WorkerMaterials) != 1 {
		t.Fatal("the developer was not issued", run.WorkerMaterials)
	}
	return f, run.RunID
}

// workflowAdoptedPlanFixture adopts the plan under the project's configuration
// and issues the work that follows it.
func workflowAdoptedPlanFixture(t *testing.T, root string) (*app.Application, app.Run) {
	t.Helper()
	writeWriterRequirement(t, root)
	commitWorkflowInputs(t, root)
	base, err := vcs.ExecRunner{}.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: feedbackParent}, nil, strings.TrimSpace(base))
	workflowTopologyPlanFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"}, workflowSerialPlan())
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("plan adoption unexpectedly requested route confirmation", requested, err)
	}
	route := workflowPlanDecisionFixture(t, f)
	if accepted, _, err := submitCLIControlWithHost(t, f, route); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("plan differences were not accepted", accepted, err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	return f, run
}

func workflowHandoffFixture(t *testing.T, root string) (*app.Application, string) {
	t.Helper()
	f, runID := workflowDevelopmentFixture(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for id := range run.WorkerMaterials {
		requestWorkflowHandoff(t, f, id)
	}
	return f, runID
}

// requestWorkflowHandoff opens the user's transfer decision for the exact developer.
func requestWorkflowHandoff(t *testing.T, f *app.Application, action string) app.Run {
	t.Helper()
	operation := workflowExecutionFixture(t, f, action)
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	number := 0
	ids := make([]string, 0, len(run.WorkerMaterials))
	for id := range run.WorkerMaterials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for index, id := range ids {
		if id == action {
			number = index + 1
		}
	}
	run, err = f.RequestWorkerHandoff(host.Call{}, number, "The user requests transfer of this unfinished developer's responsibility.")
	if err != nil || askIndex(t, run, workflow.ControlRecovery) == 0 {
		t.Fatal("original developer transfer decision was not published", err, run.PendingAsks)
	}
	return run
}

// askIndex returns the 1-based position of the current Ask of control, or 0.
func askIndex(t *testing.T, run app.Run, control workflow.ControlKind) int {
	t.Helper()
	for i, ask := range run.PendingAsks {
		if ask.Control == control {
			return i + 1
		}
	}
	return 0
}

func TestWorkflowConversationDecisionRejectsChangedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, original, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "The user cancelled this original run in chat."})
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, original.RunID)
	if _, err := settings.EditConfiguration(root, home, "project", original.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		configuration.SetQAMode("blackbox", !configuration.QAModeEnabled("blackbox"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, candidate); err == nil {
		t.Fatal("the stale conversation decision changed the original configuration")
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("the stale decision changed the original run", err)
	}
}

func TestWorkflowPlanDispositionAcceptsItsOriginalCandidateOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, confirmation: func(any) error {
		calls++
		return nil
	}}
	if changed, err := confirmPendingWorkflowDecisions(streams, f, original); err != nil || changed || calls != 0 {
		t.Fatal("an automatic host approval consumed the conversation choice", changed, calls, err)
	}
	candidate := workflowPlanDecisionFixture(t, f)
	if candidate.Event.Decide.Review.Correction == nil || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID {
		t.Fatal("the original plan was not retained", err)
	}
	accepted, _, err := submitCLIControlWithHost(t, f, candidate)
	if err != nil {
		t.Fatal("conversation approval did not accept the original plan", accepted, err)
	}
	reopened, err := testDependencies().Open(root, original.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil || len(current.PendingAsks) != 0 || !current.Review.RouteConfirmed || !current.FlowProgress.PlanConfirmed {
		t.Fatal("the original approved plan did not survive reopen", err)
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	replay, _, err := submitCLIControlWithHost(t, reopened, candidate)
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) || calls != 0 {
		t.Fatal("reentry repeated the original plan or requested a native form", calls, err)
	}
}

func TestWorkflowPlanDispositionRejectsChangedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed command responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("original route request was not published", requested, err)
	}
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate := workflowPlanDecisionFixture(t, f)
	if candidate.Event.Decide.Review.Correction == nil {
		t.Fatal("no exact displayed plan", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, original.RunID)
	_, err = settings.EditConfiguration(root, home, "project", original.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		configuration.SetQAMode("blackbox", !configuration.QAModeEnabled("blackbox"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err == nil {
		t.Fatal("the old candidate accepted a changed saved configuration")
	}
	saved, err := app.StartConfiguration(root, original.Configuration.Name)
	if err != nil || reflect.DeepEqual(saved.Configuration, original.Configuration.Configuration) {
		t.Fatal("the concurrent configuration edit was not saved", err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("stale approval changed the original pending plan", err)
	}
}

// reviseWorkflowSliceDeliverables uses the original replan and review contract
// to leave materially changed child plans at their conversation boundary.
func reviseWorkflowSliceDeliverables(t *testing.T, f *app.Application, root string, revise ...func(*developmentplan.GranularityReview)) {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	plan := run.Review.ReadinessProposal
	for i := range plan.Batches {
		if plan.Batches[i].Owner != "master-merge" {
			plan.Batches[i].Deliverable += "; report the documented input diagnostic"
			plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: plan.Batches[i].ID, Reason: "The revised slice contract adds the documented input diagnostic to its deliverable"})
		}
	}
	for _, update := range revise {
		update(plan)
	}
	input := app.RequirementChangeInput{Impact: workflow.RequirementImpact{ChangedItems: []string{"slice input diagnostics"}, CarryReasons: []string{"public requirement and ownership remain unchanged"}}}
	for range run.RequirementWork {
		input.Work = append(input.Work, app.WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master obligation"})
	}
	for _, child := range run.RequirementChildren {
		choice := app.ChildChoice{Route: workflow.RequirementWorkRedo, Reason: "changed slice deliverable requires precise confirmation"}
		for range child.WorkDecisions {
			choice.Work = append(choice.Work, app.WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "execute the changed slice contract"})
		}
		input.Children = append(input.Children, choice)
	}
	path := filepath.Join(root, run.IntakeConfirmationReceipt.RequirementSource)
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(document)+"\n")
	input.Classification = workflow.RequirementClassificationPreserved
	input.Redo = []string{"start-readiness", "topology", "route"}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &input})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = submitCLIControlWithHost(t, f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	topology := &developmentplan.TopologyDecision{Decision: "split", Slices: []string{"core", "tooling"}, SplitCount: 2, Parallel: "two independent components", ACOwners: []developmentplan.ACOwner{{AC: "AC-001", Owner: "master-merge"}}}
	workflowTopologyPlanFixture(t, f, root, topology, plan)
}

func pendingWorkflowChildRoutes(t *testing.T) (*app.Application, app.Run, map[string]app.Run) {
	t.Helper()
	root := t.TempDir()
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	runner := vcs.ExecRunner{}
	commitWorkflowInputs(t, root)
	base, err := runner.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	workflowSplitFixture(t, f, root)
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("original split did not create children", err)
	}
	children := map[string]app.Run{}
	for _, id := range parent.SliceChildren {
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal(err)
		}
		if _, err := child.Drive(); err != nil {
			t.Fatal(err)
		}
		children[id], err = child.Show()
		if err != nil || children[id].RunID != id || askIndex(t, children[id], workflow.ControlSelectRoute) == 0 {
			t.Fatal("original child route was not retained", id, children[id].PendingAsks, err)
		}
	}
	return f, parent, children
}

func TestWorkflowDriveChildReplyReturnsSiblingWork(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, parent, children := pendingWorkflowChildRoutes(t)
	var first, sibling string
	for id := range children {
		first, sibling = id, first
	}
	child, err := f.Dependencies().Open(f.Root(), first)
	if err != nil {
		t.Fatal(err)
	}
	request, err := child.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := child.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	item := pending.WorkItems()[askIndex(t, pending, workflow.ControlAbort)-1].Item
	other := children[sibling].WorkItems()[0].Item
	drive := func(args ...string) workflowConsumption {
		t.Helper()
		var out, stderr bytes.Buffer
		streams := testIO()
		streams.Stdout, streams.Stderr = &out, &stderr
		args = append([]string{"workflow", "drive", "--root", f.Root(), "--machine"}, args...)
		var value workflowConsumption
		if Run("formal-gates", args, streams) != 0 || json.Unmarshal(out.Bytes(), &value) != nil {
			t.Fatal(stderr.String(), out.String())
		}
		return value
	}
	contains := func(value workflowConsumption, item string) bool {
		for _, work := range value.Work {
			if work.Item == item {
				return true
			}
		}
		return false
	}
	initial := drive()
	if !contains(initial, item) || !contains(initial, other) {
		t.Fatal("missing original child decisions", initial.Work)
	}
	reply := drive("--reply", string(mustJSON(t, workflowReplyInput{Item: item, Choice: "decline"})))
	if reply.Acceptance == nil || contains(reply, item) {
		t.Fatal("child decision was not accepted", reply.Blocked, reply.Work)
	}
	if reply.Run.RunID != parent.RunID || !contains(reply, other) {
		t.Fatal("accepted reply lost sibling work", reply.Run.RunID, sibling, reply.Work)
	}
}

func TestWorkflowConsumerLeavesChildRouteForConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, parent, children := pendingWorkflowChildRoutes(t)
	root := f.Root()
	var mu sync.Mutex
	seen := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, confirmation: func(value any) error {
		candidate, ok := value.(app.ControlCandidate)
		if !ok {
			return errors.New("host received no original candidate")
		}
		mu.Lock()
		defer mu.Unlock()
		original, exists := children[candidate.Run.RunID]
		if !exists || candidate.Run.Revision != original.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != original.PendingAsks[0].RequestID || candidate.Event.RouteDecision() == nil {
			t.Error("recursive consumer confused the parent and child control identities")
		}
		seen[candidate.Run.RunID] = true
		return errors.New("current host declined the child plan")
	}}
	result, err := consumeWorkflow(streams, f, root, parent.RunID)
	if err != nil || result.Boundary != workflowAsk {
		t.Fatal("recursive consumer lost its actual pending child boundary", result.Boundary, err)
	}
	if len(seen) != 0 {
		t.Fatal("a child route consumed native approval before its conversation choice")
	}
	for id, original := range children {
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		after, err := child.Show()
		if err != nil || after.Revision != original.Revision || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
			t.Fatal("child refusal changed its original plan", id, err)
		}
	}
}
