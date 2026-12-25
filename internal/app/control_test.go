package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func (f *Application) prepareReviewDecisions(inputs []ControlInput) (ControlCandidate, error) {
	run, err := f.Show()
	if err != nil {
		return ControlCandidate{}, err
	}
	return f.PrepareControlDecisions(run, inputs)
}

// admitControlBeforeAdvance admits candidate as its submission does and ends
// after the durable acceptance, as a process that stops before the consumer
// advances the run. A later drive of the reopened run is its recovery.
func admitControlBeforeAdvance(t *testing.T, f *Application, candidate ControlCandidate) workflow.Acceptance {
	t.Helper()
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		t.Fatal(err)
	}
	authority := controlHost
	if protected {
		authority = controlUser
	}
	accepted, _, _, err := f.admitControl(candidate, authority, func(any) error { return nil })
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("control was not admitted", accepted, err)
	}
	return accepted
}

// Control fixtures use direct user interaction for protected decisions and the
// host's MCP confirmation channel for ordinary controls. Neither is UI evidence.
func submitControlWithHost(t *testing.T, f *Application, candidate ControlCandidate) (workflow.Acceptance, Run, error) {
	t.Helper()
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if protected {
		return f.SubmitUserControl(host.Call{}, candidate, func(value any) error {
			expected, err := json.Marshal(candidate)
			if err != nil {
				return err
			}
			actual, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if !bytes.Equal(actual, expected) {
				return fmt.Errorf("user confirmation lost the original candidate")
			}
			return nil
		})
	}
	input, inputWriter := io.Pipe()
	output, outputWriter := io.Pipe()
	t.Cleanup(func() { input.Close(); inputWriter.Close(); output.Close(); outputWriter.Close() })
	var accepted workflow.Acceptance
	var run Run
	var submissionErr error
	var errors bytes.Buffer
	done := make(chan int, 1)
	_, recorded, _ := f.recordedEvent(candidate.Event)
	go func() {
		code := harness.ServeToolsWithContext(context.Background(), input, outputWriter, &errors, nil, func(_ context.Context, name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			var identity workflow.EventID
			if name != "control" || json.Unmarshal(arguments, &identity) != nil || identity != candidate.Event.ID {
				return nil, fmt.Errorf("unexpected original control call %s %s", name, arguments)
			}
			accepted, run, submissionErr = f.SubmitControl(host.Call{}, candidate, func(value any) error {
				expected, err := json.Marshal(candidate)
				if err != nil {
					return err
				}
				actual, err := json.Marshal(value)
				if err != nil {
					return err
				}
				if !bytes.Equal(actual, expected) {
					return fmt.Errorf("confirmation lost original candidate: %s", actual)
				}
				form := harness.ConfirmationForm("Confirm original control")
				return confirm(&form)
			})
			return accepted, submissionErr
		}, nil, nil)
		outputWriter.Close()
		done <- code
	}()
	encoder := json.NewEncoder(inputWriter)
	decoder := json.NewDecoder(output)
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}}); err != nil {
		t.Fatal(err)
	}
	var initialized any
	if err := decoder.Decode(&initialized); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "control", "arguments": candidate.Event.ID}}); err != nil {
		t.Fatal(err)
	}
	elicited := 0
	for {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Mode    string `json:"mode"`
				Message string `json:"message"`
				Schema  struct {
					Properties map[string]map[string]any `json:"properties"`
					Required   []string                  `json:"required"`
				} `json:"requestedSchema"`
			} `json:"params"`
		}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Method == "" {
			break
		}
		if frame.Method != "elicitation/create" || frame.Params.Mode != "form" || frame.Params.Message != "Confirm original control" || len(frame.Params.Schema.Properties) != 1 || frame.Params.Schema.Properties["reason"] == nil || len(frame.Params.Schema.Required) != 0 {
			t.Fatalf("confirmation differs from its original candidate: %+v", frame)
		}
		elicited++
		if err := encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{"action": "accept", "content": map[string]any{}}}); err != nil {
			t.Fatal(err)
		}
	}
	inputWriter.Close()
	if code := <-done; code != 0 {
		t.Fatal(code, errors.String())
	}
	if (recorded || candidate.Event.Decide == nil) && elicited != 0 || !recorded && candidate.Event.Decide != nil && submissionErr == nil && elicited != 1 {
		t.Fatal("confirmation did not follow the original event ledger", recorded, elicited, submissionErr)
	}

	return accepted, run, submissionErr
}

func askPosition(t *testing.T, run Run, control workflow.ControlKind) int {
	t.Helper()
	for i, a := range run.PendingAsks {
		if a.Control == control {
			return i + 1
		}
	}
	t.Fatalf("missing %s Ask", control)
	return 0
}
func TestControlCandidateUsesOriginalAskAndPreservesTwoStages(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("request preview changed authoritative state", err)
	}
	if request.Event.ID == "" || request.Event.Kind != workflow.KindRequestControl || request.Event.Decide != nil {
		t.Fatal("preview did not preserve request-only control")
	}
	// Exercise the explicit request/Ask API independently of one-step adoption.
	request.Event.Request.Adoption = nil
	d.submit(request.Event)
	n := askPosition(t, d.run, workflow.ControlAbort)
	pending := d.run.PendingAsks[n-1]
	decision, err := d.f.PrepareControl(ControlInput{Ask: n, Choice: "abort", Reason: "stop the confirmed work"})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Event.Decide.Request != workflow.RequestID(pending.RequestID) || decision.Event.Decide.Token != pending.Token || decision.Event.ID == request.Event.ID {
		t.Fatal("decision lost its original Ask binding")
	}
	unchanged, err := d.f.Show()
	if err != nil || unchanged.Revision != d.run.Revision {
		t.Fatal("decision preview authorized the operation", err)
	}
	// Exact saved candidate bytes are the event consumed after user confirmation.
	raw, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	var restored ControlCandidate
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	accepted, updated, err := submitControlWithHost(t, d.f, restored)
	if err != nil {
		t.Fatal(err)
	}
	d.run = updated
	replay, _, err := submitControlWithHost(t, d.f, restored)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(accepted, replay) {
		t.Fatal("candidate replay changed the accepted decision")
	}
}
func TestControlCandidateBindsCurrentReset(t *testing.T) {
	t.Parallel()
	d := plannedValidationDriver(t, nil, commandPlan(), "quality")
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(request.Event)
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReset), Choice: "proceed", Reason: "reconsider current validation"})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Reset == nil || candidate.Event.Decide.Reset.PreviewDigest != candidate.Reset.CanonicalDigest() {
		t.Fatal("reset preview digest was not program-bound")
	}
}
func TestRequirementControlBindsOriginalWorkAndCurrentDocument(t *testing.T) {
	t.Parallel()
	d := plannedValidationDriver(t, nil, commandPlan(), "quality")
	req, err := d.f.request()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.f.root, req.IntakeConfirmationReceipt.RequirementSource)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	choices := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range choices {
		choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "formatting preserves the exact obligation"}
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"formatting"}, CarryReasons: []string{"all semantic content is unchanged"}}}})
	if err != nil {
		t.Fatal(err)
	}
	pkg := candidate.Event.Request.Package
	if pkg == nil || candidate.Intake == nil || pkg.CandidateRevision == d.revision || len(pkg.WorkDecisions) != len(choices) {
		t.Fatal("missing complete program-bound requirement package")
	}
	for i, w := range pkg.WorkDecisions {
		if !reflect.DeepEqual(w.Work, d.run.RequirementWork[i]) {
			t.Fatal("original work identity changed")
		}
	}
	confirm := candidate
	if confirm.Event.Request.Adoption == nil || confirm.Run.Review.RequirementRevision != d.revision || confirm.Event.Request.Package.DeltaDigest != pkg.DeltaDigest || confirm.Intake == nil {
		t.Fatal("confirmation copied or lost original requirement facts")
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	accepted, updated, err := submitControlWithHost(t, d.f, confirm)
	if err != nil {
		t.Fatal(err)
	}
	d.run = updated
	if d.run.Review.RequirementRevision != pkg.CandidateRevision {
		t.Fatal("requirement confirmation did not reach original acceptance owner")
	}
	after, err := d.f.engine.Load()
	if err != nil || after.Revision != before.Revision+1 || !reflect.DeepEqual(after.State.Validation.Document, *confirm.Intake.RequirementDocument) || after.State.RequirementGuarantee != nil && after.State.RequirementGuarantee.ManifestDigest == "" || !reflect.DeepEqual(after.State.IntakeConfirmationReceipt, before.State.IntakeConfirmationReceipt) {
		t.Fatal("one decision transaction did not consume the exact full requirement and preserve intake", err)
	}
	reopened, err := testDependencies().Open(d.f.root, d.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := submitControlWithHost(t, reopened, confirm)
	if err != nil || !reflect.DeepEqual(accepted, replay) {
		t.Fatal("original confirmation replay changed acceptance", err)
	}
	repeated, err := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(after, repeated) {
		t.Fatal("reopened confirmation replay changed state or document", err)
	}
}

func TestControlCandidateRejectsAnotherProjectOrRunWithoutWriting(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"project", "run"} {
		wrong := candidate
		if boundary == "project" {
			wrong.Root = t.TempDir()
		} else {
			wrong.Run.RunID = "other-run"
		}
		before, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := submitControlWithHost(t, d.f, wrong); err == nil {
			t.Fatalf("accepted another %s candidate", boundary)
		}
		after, err := d.f.engine.Load()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("wrong candidate changed the target run", err)
		}
	}
}

func TestConfirmedRequirementContentRejectsChangedSourceAndRecoversAtomically(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, scenario := range []string{"source-changed", "source-changed-after-commit", string(persistence.FaultIntentBefore), string(persistence.FaultCommitResponseLost)} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "quality")
			freeze, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
			if err != nil {
				t.Fatal(err)
			}
			_, d.run, err = submitControlWithHost(t, d.f, freeze)
			if err != nil {
				t.Fatal(err)
			}
			req, err := d.f.request()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(d.f.root, req.IntakeConfirmationReceipt.RequirementSource)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(original, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			work := make([]WorkChoice, len(d.run.RequirementWork))
			for i := range work {
				work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "Formatting leaves this original duty unchanged"}
			}
			update, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Redo: []string{"start-readiness", "route"}, Work: work, Impact: workflow.RequirementImpact{ChangedItems: []string{"trailing LF"}, CarryReasons: []string{"same semantic duties"}}}})
			if err != nil {
				t.Fatal(err)
			}
			confirmed := update
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "source-changed" {
				if err := os.WriteFile(path, append(original, '\n', '\n'), 0600); err != nil {
					t.Fatal(err)
				}
				if _, _, err := submitControlWithHost(t, d.f, confirmed); err == nil {
					t.Fatal("confirmation accepted source bytes changed after the preview")
				}
				after, err := d.f.engine.Load()
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("changed source wrote confirmation or document", err)
				}
				return
			}
			once := false
			store, err := persistence.NewStore(d.f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: d.f.envelope.PackageDigest, DefinitionSource: d.f.envelope.DefinitionSource, InstalledTargetIdentity: d.f.envelope.InstalledTargetIdentity, AcquireAdmission: d.f.admission.acquire, FaultInjector: func(point persistence.FaultPoint) error {
				if scenario == "source-changed-after-commit" && point == persistence.FaultExecuteAfter {
					return os.WriteFile(path, append(original, '\n', '\n'), 0600)
				}
				if string(point) == scenario && !once {
					once = true
					return fmt.Errorf("confirmed document commit interrupted")
				}
				return nil
			}}))
			if err != nil {
				t.Fatal(err)
			}
			engineConfiguration := workflow.Config{}
			engineConfiguration.NativeRoot = d.f.root
			engineConfiguration.Definition = d.f.definition
			engineConfiguration.Registry = definition.WorkflowRegistry()
			engineConfiguration.Capacity = 16
			engine, err := runstate.New(store, engineConfiguration, testDependencies().runSources(d.f.root, d.f.admission, d.f.runtimeFiles))
			if err != nil {
				t.Fatal(err)
			}
			d.f.store, d.f.engine = store, engine
			var expectedFingerprint string
			if scenario == "source-changed-after-commit" {
				samples, err := d.f.executionSamples(nil)
				if err != nil {
					t.Fatal(err)
				}
				samples.Facts.Facts = append(samples.Facts.Facts, intakeObservation(d.f.root, confirmed.Intake.Materials).Facts.Facts...)
				expectedFingerprint, err = samples.Facts.Digest()
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := submitControlWithHost(t, d.f, confirmed); err == nil {
				t.Fatal("original commit failure did not surface")
			} else if scenario == "source-changed-after-commit" {
				var changed *persistence.FingerprintChangedError
				if !errors.As(err, &changed) || !changed.Committed || changed.Expected != expectedFingerprint {
					t.Fatalf("expected post-commit freshness check against one sample of each original material (%s), got %v", expectedFingerprint, err)
				}
			}
			reopened, err := testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			accepted, _, err := submitControlWithHost(t, reopened, confirmed)
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.engine.Load()
			if err != nil || after.Revision != before.Revision+1 || !reflect.DeepEqual(after.State.Validation.Document, *confirmed.Intake.RequirementDocument) || !reflect.DeepEqual(after.State.IntakeConfirmationReceipt, before.State.IntakeConfirmationReceipt) {
				t.Fatal("recovery separated original document from its confirmation", err)
			}
			if _, err := after.State.Events[string(confirmed.Event.ID)].Replay(confirmed.Event); err != nil {
				t.Fatal(err)
			}
			replay, _, err := submitControlWithHost(t, reopened, confirmed)
			if err != nil || !reflect.DeepEqual(accepted, replay) {
				t.Fatal("same original confirmation was recorded twice", err)
			}
		})
	}
}

func TestPlanAdoptionUsesLibraryGatesAndOriginalPlan(t *testing.T) {
	t.Parallel()
	for _, gates := range [][]int{{1, 2, 3}, {3}, {}} {
		t.Run(fmt.Sprint(gates), func(t *testing.T) {
			d := startValidationDriver(t, nil)
			passPreDevelopmentReviews(t, d, commandPlan())
			catalog, err := configurationGates(d.f.admission.Target, d.f.root)()
			if err != nil {
				t.Fatal(err)
			}
			want, err := selectStrings(catalog, gates, "gate")
			if err != nil {
				t.Fatal(err)
			}
			configured := plan.RouteDecision{Selected: want}
			d.configureRoute(&configured)
			proposal := d.run.Review.ReadinessProposal
			d.adoptPlan()
			if !d.run.Review.RouteConfirmed || !slices.Equal(d.run.Review.SelectedGates, want) {
				t.Fatal("adopted plan did not use the bound library gates", d.run.Review.SelectedGates, want)
			}
			if !reflect.DeepEqual(d.run.Review.ReadinessProposal, proposal) {
				t.Fatal("adopting the plan changed the original proposal")
			}
		})
	}
}

func TestPlanAdoptionSharesTheInstalledCatalogAndReplaysWithoutReselection(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	for _, stage := range []string{"unreviewed", "reviewed"} {
		if stage == "reviewed" {
			passPreDevelopmentReviews(t, d, commandPlan())
		}
		before := driverState(t, d)
		if _, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlSelectRoute}); err == nil {
			t.Fatalf("%s run opened a separate route selection", stage)
		}
		if !reflect.DeepEqual(before, driverState(t, d)) {
			t.Fatal("rejected preview changed state")
		}
	}
	gates, err := prompts.PackageRouteCandidates(d.f.admission.Target)
	if err != nil || len(gates) < 2 {
		t.Fatal("fixture needs two installed ordinary gates", gates, err)
	}
	if offered, err := d.f.RequestWorkflowChoice(); err != nil || offered {
		t.Fatal("a separate route selection was offered", offered, err)
	}
	var inputs []ControlInput
	for index, ask := range d.run.PendingAsks {
		if ask.Control == workflow.ControlReviewFindingDecision {
			inputs = append(inputs, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
		}
	}
	initial, err := d.f.prepareReviewDecisions(inputs)
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitUserControl(host.Call{}, initial, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	for _, gate := range gates {
		if !slices.Contains(d.run.Review.SelectedGates, gate) {
			t.Fatal("adopted route differs from the installed catalog", d.run.Review.SelectedGates)
		}
	}
	if offered, err := d.f.RequestWorkflowChoice(); err != nil || offered {
		t.Fatal("adopted plan created another automatic selection", offered, err)
	}
	before := driverState(t, d)
	if _, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlSelectRoute}); err == nil {
		t.Fatal("runtime route selection remained available")
	}
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("rejected route request changed state")
	}
	body, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	var saved ControlCandidate
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := reopened.SubmitUserControl(host.Call{}, saved, func(any) error { return nil })
	if err != nil || !reflect.DeepEqual(got, accepted) {
		t.Fatal("original plan decision replay changed acceptance", err)
	}
	replayed, err := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(before, replayed.State) {
		t.Fatal("plan decision replay changed authoritative state", err)
	}
}

func TestLibraryGateChangesApplyDuringDevelopmentWithoutAnAsk(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	gates, err := prompts.PackageRouteCandidates(d.f.admission.Target)
	if err != nil || len(gates) < 2 {
		t.Fatal("fixture needs two installed ordinary gates", gates, err)
	}
	catalog := slices.Concat(settings.QAModes, gates)
	passPreDevelopmentReviews(t, d, commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{catalog[2]}))
	d.drive()
	action, in := d.action("engine.development.batch.v6")
	for _, gates := range [][]int{{4}, {1, 3}, {2, 3}, {3, 4}, {}} {
		want, err := selectStrings(catalog, gates, "gate")
		if err != nil {
			t.Fatal(err)
		}
		configuration := plan.RouteDecision{Selected: want}
		d.configureRoute(&configuration)
		if !slices.Equal(d.run.Review.SelectedGates, want) {
			t.Fatal("route change lost the selected obligations", gates, d.run.Review.SelectedGates, err)
		}
		if current, ok := d.run.PendingActions[action]; !ok || current.Task != in.Binding.Task {
			t.Fatal("validation selection replaced the current development attempt")
		}
	}
}

func TestRouteRequestUsesChildCatalogAndKeepsTopologyOwnedMergeDuties(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	before := driverState(t, master)
	_, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlSelectRoute})
	if err == nil {
		t.Fatal("merge master opened a runtime configuration Ask")
	}
	if !reflect.DeepEqual(before, driverState(t, master)) {
		t.Fatal("configuration preview changed state")
	}
	if offered, err := child.f.RequestWorkflowChoice(); err != nil || offered {
		t.Fatal("unchanged inherited child requested another route confirmation", offered, err)
	}
	reviseSliceDeliverables(t, master)
	child.reopen()
	child.run, err = child.f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	initial := child.run.PendingAsks[askPosition(t, child.run, workflow.ControlSelectRoute)-1]
	catalog, err := prompts.PackageRouteCandidates(child.f.admission.Target)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(initial.RouteGates, catalog) {
		t.Fatal("child catalog lost ordinary gates or retained QA")
	}
	choice, err := child.f.PrepareControl(ControlInput{Ask: askPosition(t, child.run, workflow.ControlSelectRoute), Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	route := choice.Event.RouteDecision()
	if route == nil || route.DevelopmentPlan == nil || route.DevelopmentPlan.Digest != plan.ContractDigest(route.DevelopmentPlan.Proposal) {
		t.Fatal("the prepared event lost its exact child plan confirmation")
	}
	encoded, err := json.Marshal(choice.ForPersistence())
	if err != nil || bytes.Count(encoded, []byte(`"developmentPlan":`)) != 1 || bytes.Contains(encoded, []byte(`"reviewActionId":`)) {
		t.Fatal("saved confirmation does not contain a single current plan", err)
	}
	var saved ControlCandidate
	if err := json.Unmarshal(encoded, &saved); err != nil {
		t.Fatal(err)
	}
	accepted, _, err := submitControlWithHost(t, child.f, saved)
	if err != nil {
		t.Fatal(err)
	}
	child.reopen()
	replayed, _, err := child.f.SubmitConversationControl(host.Call{}, saved)
	if err != nil || !reflect.DeepEqual(replayed, accepted) {
		t.Fatal("reopening failed to replay the exact accepted child plan", err)
	}
	if _, err := child.f.PrepareControl(ControlInput{Request: workflow.ControlSelectRoute}); err == nil {
		t.Fatal("child reopened runtime route selection")
	}
}
