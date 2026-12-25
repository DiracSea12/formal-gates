package canary

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

func TestPortableControllerRequiresItsOwnSessionEvidence(t *testing.T) {
	for _, provider := range []string{host.Codex, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			fixture := nativefixture.Options{Home: t.TempDir(), Executable: os.Args[0]}
			native := testkit.NativeFixturePaths(t, provider, fixture)
			call, err := nativefixture.Controller(provider, root, fixture)
			if err != nil {
				t.Fatal(err)
			}
			if call.Provider != provider || call.Session == "" || call.Session != call.Owner.Session || call.Workspace != root {
				t.Fatal("controller does not own its original fixture session")
			}
			config, err := validateDependencies().NativeConfigRoot(provider, settings.Values{Native: native})
			if err != nil {
				t.Fatal(err)
			}
			source, err := host.Lookup(provider)
			if err != nil {
				t.Fatal(err)
			}
			grant, err := source.ReadControllerGrant(call, config, root)
			if err != nil || !grant.Unconfined() || grant.Escalation != host.EscalationDeny {
				t.Fatalf("local check authority = %+v, %v", grant, err)
			}
			other := call
			other.Session, err = host.NewSessionID()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := source.ReadControllerGrant(other, config, root); err == nil {
				t.Fatal("a different session borrowed the fixture grant")
			}
			if err := os.Rename(fixture.Home, fixture.Home+"-unavailable"); err != nil {
				t.Fatal(err)
			}
			if _, err := source.ReadControllerGrant(call, config, root); err == nil {
				t.Fatal("a missing session was treated as unconfined")
			}
		})
	}
}

func TestPortableCanaryKeepsAmbientSettings(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	localAppData := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)
	source := portablePackageFixture(t)
	config := filepath.Join(home, ".config", "formal-gates", "config.json")
	lock := config + ".lock"
	configBytes := []byte("{\"capacity\":7}\n")
	lockBytes := []byte("ambient settings lock\n")
	for path, content := range map[string][]byte{config: configBytes, lock: lockBytes} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release, err := settings.LockConfigurations(t.TempDir(), home)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(filepath.Join(source, "bin", installation.NativeBinaryName()), "canary", "portable", "--root", source, "--format", "json")
	command.Env = canaryEnvironment(home, localAppData)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	release()
	t.Logf("portable report:\n%s", stdout.String())
	if err != nil {
		t.Errorf("portable canary failed with ambient settings locked: %v\n%s", err, stderr.String())
	}
	var report PortableCanaryReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"package-validate": true, "prompt-catalog": true, "write-block-hook": true}
	for _, hostName := range host.InstallableNames() {
		for _, suffix := range []string{"", "-installed-binary-regression", "-bootstrap", "-installed-binary-canary", "-candidate-install-fenced", "-candidate-workflow-fenced", "-installed-binary-fault-recovery", "-uninstall"} {
			want["install-"+hostName+"-native-runtime"+suffix] = true
		}
	}
	for _, check := range report.Checks {
		if !want[check.Name] {
			t.Errorf("unexpected or repeated canary check: %s", check.Name)
		}
		delete(want, check.Name)
		if check.Status != "PASS" {
			t.Errorf("canary check %s: %s: %s", check.Name, check.Status, check.Detail)
		}
	}
	if len(want) != 0 {
		t.Errorf("portable canary omitted checks: %v", want)
	}
	for path, content := range map[string][]byte{config: configBytes, lock: lockBytes} {
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(actual, content) {
			t.Errorf("portable canary changed ambient settings %s: %q %v", path, actual, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".formal-gates", "registry.json")); !os.IsNotExist(err) {
		t.Errorf("portable canary used the ambient install registry: %v", err)
	}
}

func TestPortableEngineWorkflowUsesInstalledFullRoute(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := portablePackageFixture(t)
	project := t.TempDir()
	options := installation.InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", installation.NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := installation.Install(options)
	if err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	if _, err = installation.Install(options); err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0]
	restore := fixtureRegisteredInvocation(report.Registry, target.TargetPath, target.RegistryRecordID)
	defer restore()
	catalog, err := prompts.LoadPromptCatalog(target.TargetPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = runQuickE2ECanaryAt(validateDependencies(), source, catalog, project, report.Registry, target.RegistryRecordID); err == nil {
		t.Fatal("source package forged installed admission")
	}
	if _, err = os.Stat(filepath.Join(project, ".gates", "engine", "canary", "state.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected source created engine authority: %v", err)
	}
	if err = runQuickE2ECanaryAt(validateDependencies(), target.TargetPath, catalog, project, report.Registry, target.RegistryRecordID); err != nil {
		t.Fatal(err)
	}
	f, err := validateDependencies().Open(project, "canary")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "COMPLETE" || run.PromotedSnapshot == "" {
		t.Fatalf("missing verified engine terminal: %+v", run)
	}
	for _, pair := range []struct{ path, content string }{{"delivery.txt", canaryDeliveryContents}, {"whitebox_delivered_test.go", whiteboxDeliveredTestCode}} {
		b, err := os.ReadFile(filepath.Join(project, pair.path))
		if err != nil || string(b) != pair.content {
			t.Fatalf("promoted artifact %s missing content: %s %v", pair.path, b, err)
		}
	}
	original, err := os.ReadFile(filepath.Join(project, "requirement.md"))
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := requirement.ParseRequirementProjection("requirement.md", original)
	if err != nil {
		t.Fatal(err)
	}
	business, err := workflow.RequirementBusinessContent(string(original))
	if err != nil || business == "" {
		t.Fatal("confirmed fixture has no business text", err)
	}
	materials, err := filepath.Glob(filepath.Join(project, app.EngineNamespace, "canary", "materials", "*.json"))
	if err != nil || len(materials) == 0 {
		t.Fatalf("immutable worker evidence missing: %v", err)
	}
	for _, path := range materials {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err = json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		if material.Input.RunID != "canary" || material.Input.Provider != "codex" || material.Input.Pending.ActionID == "" {
			t.Fatalf("worker material lost complete production context: %s", path)
		}
		if !reflect.DeepEqual(material.Input.RequirementDocument, confirmed) {
			t.Fatalf("issued requirement differs from the confirmed document: %s", path)
		}
		if len(material.Prompts.Actions) != 1 {
			t.Fatalf("worker material does not bind one complete action MD: %s", path)
		}
		source, found := catalog.ActionSource(material.Prompts.Actions[0].ID)
		if !found || !reflect.DeepEqual(source, material.Prompts.Actions[0]) {
			t.Fatalf("worker material changed the installed action source: %s", path)
		}
		action, _ := catalog.Action(source.ID)
		if strings.Count(material.Prompt, action.Content) != 1 {
			t.Fatalf("worker material does not contain its installed action MD exactly once: %s", path)
		}
		issued, _, err := worker.MaterialSourceProjection(material.Input, confirmed.Path, material.Input.RequirementDocument.Content)
		if err != nil || issued != business || strings.Contains(material.Prompt, business) || !strings.Contains(material.Prompt, "workspace 的 requirement") || !strings.Contains(material.Prompt, "用 context") {
			t.Fatalf("worker material does not provide the complete original requirement through workspace tools: %s (%v)", path, err)
		}
		sections, err := worker.ContextSections(material.Input)
		if err != nil {
			t.Fatalf("worker context cannot project its issued business facts: %s (%v)", path, err)
		}
		index := []any{map[string]any{"material": 1, "path": confirmed.Path}}
		if !reflect.DeepEqual(sections["materials"], index) {
			t.Fatalf("worker context has the wrong index for the confirmed material: %s %+v", path, sections["materials"])
		}
		// Execution is issued once a case receipt settles; receipts settled
		// later are compared from the worker's current context.
		if material.Input.Handler == "engine.qa.execution.v4" {
			in := material.Input.Validation
			if len(in.ExecutionFacts) == 0 {
				t.Fatalf("execution was issued without a real native case fact: %+v", in)
			}
			for _, fact := range in.ExecutionFacts {
				if len(fact.Operations) != 1 || fact.Operations[0].Evidence.Tool == "" || fact.Operations[0].Evidence.Environment == "" || fact.Operations[0].ActionID == "" {
					t.Fatalf("native receipt binding missing: %+v", fact)
				}
				if fact.Operations[0].Parameters.QA.GoTestRef != "" && fact.Operations[0].Evidence.GoResult != "pass" {
					t.Fatalf("whitebox case did not really execute and pass: %+v", fact)
				}
			}
		}
	}
	compared, projectChecked := map[qa.ReviewKind]bool{}, false
	for _, wave := range run.Validation.Waves {
		for _, target := range wave.Targets {
			if target.Execution == nil {
				continue
			}
			cases := []string{}
			for _, record := range target.Execution.Records {
				if record.Result != qa.ExecutedPass {
					t.Fatalf("accepted execution has a failed comparison: %+v", record)
				}
				cases = append(cases, record.CaseID)
			}
			slices.Sort(cases)
			cases = slices.Compact(cases)
			// The complete build and tests have no approved QA cases or executor.
			// Their tool and environment are in the receipt of each command.
			if target.Kind == "CHECK" {
				var evidence workflow.CheckEvidence
				receipt := run.Termination.HostActionReceipts[target.ResultAction]
				if body, err := json.Marshal(receipt.AdapterEvidence.Values); err != nil || json.Unmarshal(body, &evidence) != nil {
					t.Fatal("complete checks lost their native receipt", err)
				}
				if len(cases) != 2 || !evidence.Succeeded() || evidence.Tool == "" || evidence.Environment == "" {
					t.Fatalf("complete checks omitted a command or its tool and environment: %+v %+v", target.Execution, evidence)
				}
				projectChecked = true
				continue
			}
			if len(cases) != 2 || !slices.Equal(cases, target.Execution.Binding.ExpectedCaseIDs) || target.Tool == "" || target.Environment == "" {
				t.Fatalf("accepted execution omitted real native case comparisons: %+v", target)
			}
			compared[target.Mode] = true
		}
	}
	if !compared[qa.ReviewBlackbox] || !compared[qa.ReviewWhitebox] || !projectChecked {
		t.Fatalf("accepted executions omitted a QA mode or the complete checks: %v %t", compared, projectChecked)
	}
	if _, err = os.Stat(filepath.Join(project, ".gates", "tmp", "canary", "state.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy authority remains: %v", err)
	}
}

func TestPortableWorkflowRequiresInstalledAdmission(t *testing.T) {
	t.Parallel()
	if err := runQuickE2ECanaryAt(validateDependencies(), t.TempDir(), prompts.PromptCatalog{}, "", "", ""); err == nil {
		t.Fatal("uninstalled source was accepted")
	}
}

func TestPortableWriteBlockUsesCurrentEngineEnvelope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := runWriteBlockCanary(validateDependencies(), root); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, ".gates", "engine", "write-block-canary", "state.json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ Content workflow.State }
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if !state.Content.DevelopmentStarted() {
		t.Fatal("current issued development fact missing")
	}
	if _, err = os.Stat(filepath.Join(root, ".gates", "tmp", "write-block-canary", "state.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy write-wall state remains: %v", err)
	}
}

func TestPortableFullTestCommandChecksExactArtifactBytes(t *testing.T) {
	t.Parallel()
	input := workflow.WorkerInput{Handler: "engine.development.batch.v6", Validation: &workflow.ValidationInput{Handler: "engine.development.batch.v6", Workspace: &workflow.NativeResource{Path: t.TempDir()}, Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "marker", Checks: []plan.DevelopmentCheck{{Purpose: plan.CheckFullTests, Goal: "Compare built-delivery.txt with delivery newline"}}}}}}
	var facts []worker.LocationFact
	payload, err := portableWorkerResult(input, map[string]bool{}, &facts)
	if err != nil {
		t.Fatal(err)
	}
	command := payload.(map[string]any)["commands"].([]string)[0]
	argv := commandfixture.Invocation(command)
	for _, contents := range []string{"delivery\n", "delivery", "delivery\n\n", "delivery\r\n", "\xef\xbb\xbfdelivery\n"} {
		t.Run(fmt.Sprintf("bytes-%d", len(contents)), func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "built-delivery.txt"), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			harness.ApplyNativeCommandLine(cmd)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if (err == nil) != (contents == canaryDeliveryContents) {
				t.Fatalf("complete tests for %q output=%q err=%v", contents, output, err)
			}
		})
	}
}

func portableGitCase(t *testing.T, id, scenario, entry, oracle string) qa.AcceptanceCase {
	t.Helper()
	operation, err := qa.CommandOperation(entry)
	if err != nil {
		t.Fatal(err)
	}
	return qa.AcceptanceCase{CaseID: id, Scenario: scenario, PublicEntry: entry, Steps: entry, Oracle: oracle, Operations: []qa.Operation{operation}}
}

func TestPortableWorkerReviewRetainsOriginalCaseNumbers(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.review.rationale.v2",
		Provider: "engine", Pending: workflow.PendingAction{ActionID: "review", AttemptID: "attempt"},
		Validation: &workflow.ValidationInput{Handler: "engine.qa.review.rationale.v2", ReviewScope: qa.ScopeAffected, Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{portableGitCase(t, "first", "SUCCESS", canaryBlackboxProcedure, canaryBlackboxOracle), {CaseID: "approved"}, portableGitCase(t, "third", "FAILURE", canaryMissingProcedure, canaryMissingOracle)}},
			CarriedReview: &qa.ReviewResult{CaseDecisions: []qa.ReviewDecision{{ID: "approved", Status: qa.StatusPass, Reason: "original approval", Inherited: true}}}}}
	var facts []worker.LocationFact
	payload, err := portableWorkerResult(input, map[string]bool{}, &facts)
	if err != nil {
		t.Fatal(err)
	}
	decisions := payload.(*worker.CaseReview).CaseDecisions
	if len(decisions) != 2 || decisions[0].Entry != 1 || decisions[1].Entry != 3 {
		t.Fatalf("portable verification did not select the original outstanding case numbers: %+v", decisions)
	}
	result, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.DecodeSubmission(input, result, nil, facts); err != nil {
		t.Fatal("portable verification cannot submit an issued case review", err)
	}
}

func TestPortableWorkerReportsFailedDevelopmentCheck(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	argv := []string{"sh", "-c", "exit 37"}
	if runtime.GOOS == "windows" {
		argv = []string{"cmd.exe", "/D", "/S", "/C", "exit 37"}
	}
	command := exec.Command(argv[0], argv[1:]...)
	harness.ApplyNativeCommandLine(command)
	command.Dir = root
	if err := command.Run(); err == nil {
		t.Fatal("failure fixture unexpectedly passed")
	}
	invocation, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	input := workflow.WorkerInput{Validation: &workflow.ValidationInput{
		Handler: "engine.development.batch.v6", Workspace: &workflow.NativeResource{Path: root},
		Development: &workflow.DevelopmentInput{Checks: []*workflow.CheckEvidence{{Invocation: string(invocation), ExitCode: command.ProcessState.ExitCode()}}},
	}}
	var facts []worker.LocationFact
	if _, err := portableWorkerResult(input, map[string]bool{}, &facts); err == nil || !strings.Contains(err.Error(), "exit=37") || !strings.Contains(err.Error(), string(invocation)) {
		t.Fatalf("failed native check lost its original invocation and exit status: %v", err)
	}
}

func TestPortableWorkerResultsCoverIssuedRequirementPoints(t *testing.T) {
	t.Parallel()
	points := []requirement.Point{{ID: "AC-001", Text: "Committed marker contains delivery newline", Oracle: "delivery.txt bytes"}, {ID: "AC-002", Text: "Missing committed marker is rejected", Oracle: "git show exits nonzero"}}
	for _, handler := range []string{"engine.readiness.plan.v6", "engine.development.batch.v6", "engine.gate.v3"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, Provider: "engine", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementPoints: points}
			switch handler {
			case "engine.readiness.plan.v6":
				input.Review = &workflow.WorkerReviewInput{Action: review.StartReadiness}
			case "engine.development.batch.v6":
				input.Validation = &workflow.ValidationInput{Handler: handler, Workspace: &workflow.NativeResource{Path: t.TempDir()}, Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "marker", RequirementPoints: requirement.PointIDs(points), DoD: []plan.DevelopmentCriterion{{ID: "marker", Description: "Exact delivery marker content"}}}}}
			case "engine.gate.v3":
				input.Validation = &workflow.ValidationInput{Handler: handler, Gate: &workflow.GateInput{Gate: "quality"}}
			}
			var facts []worker.LocationFact
			payload, err := portableWorkerResult(input, map[string]bool{}, &facts)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			paths := []string{}
			if input.Validation != nil && input.Validation.Workspace != nil {
				entries, err := os.ReadDir(input.Validation.Workspace.Path)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if !entry.IsDir() {
						paths = append(paths, entry.Name())
					}
				}
			}
			event, err := worker.DecodeResultWithFacts(input, "result", raw, "fixture-output", paths, facts)
			if err != nil {
				t.Fatalf("portable semantic fixture rejected for issued points: %v; payload=%s", err, raw)
			}
			switch handler {
			case "engine.readiness.plan.v6":
				if got := event.Result.Review.GranularityReview.Batches[0].RequirementPoints; len(got) != 2 || got[0] != points[0].ID || got[1] != points[1].ID {
					t.Fatal("portable plan lost issued points", got)
				}
			case "engine.development.batch.v6":
				got := event.Result.Validation.Development.Completion.RequirementResults
				if len(got) != 2 || got[0].PointID != points[0].ID || got[1].PointID != points[1].ID || got[0].Evidence == got[1].Evidence {
					t.Fatal("portable completion lost distinct original evidence", got)
				}
			case "engine.gate.v3":
				got := event.Result.Validation.RequirementResults
				if len(got) != 2 || got[0].PointID != points[0].ID || got[1].PointID != points[1].ID || got[0].Evidence == got[1].Evidence {
					t.Fatal("portable gate lost distinct independent judgments", got)
				}
			}
		})
	}
}
