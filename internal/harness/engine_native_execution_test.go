//go:build !windows

package harness

// These cases run the installed command against the original local app-server
// peer. Its RPC log counts original turn/start requests; it never starts an installed host.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/installation"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

func engineNativeFixture(t *testing.T, installed ...bool) (*app.Application, workflow.WorkerMaterial, *codexScenario, string) {
	t.Helper()
	return engineNativeFixtureWith(t, len(installed) > 0 && installed[0], nil)
}

func engineNativeFixtureWith(t *testing.T, installed bool, qaModes []string) (*app.Application, workflow.WorkerMaterial, *codexScenario, string) {
	t.Helper()
	return engineNativeProject(t, installed, qaModes, true)
}

func engineNativeProject(t *testing.T, installed bool, qaModes []string, existingCommand bool) (*app.Application, workflow.WorkerMaterial, *codexScenario, string) {
	t.Helper()
	// Independent Codex adapter calls require a different controlling platform.
	const controller = host.WorkBuddy
	s := newCodexScenario(t)
	s.runID = "native-execution"
	dependencies := harnessDependencies()
	dependencies.NativeExecutionBinding = NativeBinding
	project := s.workspace
	const document = "# 命令交付\n\n## 需求点\n\n### REQ-001：完成消息\n\n#### 要求\n公开执行 app.go 时退出 0，输出一行非空完成文本；不约束文本内容或顺序。\n\n#### 验收条件\n- AC-001：go run app.go 退出 0，并输出一行非空完成文本。\n\n#### 来源\n原生命令夹具的执行职责。\n\n## 方案\n在 app.go 的 main 中输出完成消息。\n"
	if err := os.WriteFile(filepath.Join(project, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	if existingCommand {
		if err := os.WriteFile(filepath.Join(project, "app.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, ".gitignore"), []byte(".gates/\n.codebuddy/\nCODEBUDDY.md\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = project
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=NativeFixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=NativeFixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "Native fixture")
	git("config", "user.email", "fixture@example.invalid")
	git("add", ".")
	git("commit", "-qm", "Native fixture input")
	base := git("rev-parse", "HEAD")
	registry, target, generation, lease, token := testkit.Installation(t, project, "native-target", "sha256:native-package", controller)
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"prompts", "gates"} {
		if err := filepath.WalkDir(filepath.Join(source, name), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			out := filepath.Join(target, rel)
			if entry.IsDir() {
				return os.MkdirAll(out, 0700)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(out, body, 0600)
		}); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(target, "bin", "formal-gates")
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(supervisorBinary(t), binary); err != nil {
		t.Fatal(err)
	}
	admission := app.Admission{RegistryPath: registry, Target: target, Root: project, Provider: controller, PackageDigest: "sha256:native-package", InstalledTargetIdentity: "native-target", Generation: generation, Lease: lease, Token: token}
	resolved, _, err := testkit.FixtureInstallation(admission)
	if err != nil {
		t.Fatal(err)
	}
	admission = resolved
	if err := os.Link(binary, admission.LauncherPath); err != nil {
		t.Fatal(err)
	}
	if installed {
		candidate := t.TempDir()
		inventory, err := installation.PackageReceipt(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range inventory.Entries {
			body, err := os.ReadFile(filepath.Join(source, filepath.FromSlash(entry.Path)))
			if err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(candidate, filepath.FromSlash(entry.Path))
			if err := os.MkdirAll(filepath.Dir(out), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(out, body, os.FileMode(entry.Mode)); err != nil {
				t.Fatal(err)
			}
		}
		body, err := os.ReadFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(candidate, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(candidate, "bin", "formal-gates"), body, 0700); err != nil {
			t.Fatal(err)
		}
		binary = filepath.Join(s.home, ".local", "bin", "formal-gates")
		options := installation.InstallOptions{Source: candidate, Host: controller, Scope: "project", Project: project, BinaryTarget: binary, RegistryPath: filepath.Join(s.home, ".formal-gates", "registry.json"), Force: true, SkipHooks: true}
		if _, err := installation.Install(options); err != nil {
			t.Fatal(err)
		}
		options.Bootstrap = true
		report, err := installation.Install(options)
		if err != nil {
			t.Fatal(err)
		}
		registry, err := installation.LoadRegistry(report.Registry)
		if err != nil || len(registry.Records) != 1 {
			t.Fatal("installed registry", err)
		}
		record := registry.Records[0]
		admission = app.Admission{LauncherPath: record.LauncherPath, RegistryPath: report.Registry, Target: record.Target, Root: project, Provider: controller, PackageDigest: record.PackageDigest, InstalledTargetIdentity: record.ID, Generation: record.Generation, Lease: record.Lease, Token: record.Token}
	}
	nativeConfig := map[string]any{"capacity": 2, "codexExecutable": s.nativeSettings().Native["codexExecutable"], "codexHome": s.home}
	codexConfig, err := NativeConfigRoot("codex", settings.Values{Native: map[string]string{"codexHome": s.home}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.config, codexConfig); err != nil {
		t.Fatal(err)
	}
	s.config = codexConfig
	if err := writeAtomicJSON(filepath.Join(project, ".gates", "config.json"), nativeConfig); err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, project, controller)
	if _, err := settings.SaveConfiguration(project, s.home, "project", "命令", settings.DefaultConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(project, s.home, "project", "命令", nil, func(configuration *settings.Configuration) error {
		gates := []string{"implementation-quality-gate"}
		configuration.Gates = &gates
		configuration.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			configuration.Execution[node.ID] = settings.ExecutionChoice{Provider: host.Codex}
		}
		if len(qaModes) > 0 {
			configuration.QAModes = slices.Clone(qaModes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(project, s.home, "project", "命令", nil); err != nil {
		t.Fatal(err)
	}
	effective, err := settings.Load(project, s.home)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := app.PrepareIntake(project, "requirements.md", "", nil, true)
	if err != nil || preview.Content != document {
		t.Fatal("original fixture intake differs from its full document", err)
	}
	receipt := preview.IntakeCandidate
	if err := app.CompleteIntakeClarification(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := app.IdentifyIntake(&receipt); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(project, ".gates", "tmp", "intake")
	intakePath, position, err := app.SaveOriginalCandidate(directory, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.SelectIntake(context.Background(), project, intakePath, effective.ConfigurationName, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error {
		return nil
	}, nil, s.home); err != nil {
		t.Fatal(err)
	}
	expectedReceipt := receipt
	if installed {
		raw, err := installedConfirmationFixture(t, s.command(binary, "workflow", "serve", "--package-root", admission.Target), "select_intake", map[string]any{"root": project, "intake": position}, nil)
		if err != nil {
			t.Fatalf("original installed start through the simulated MCP host: %v", err)
		}
		if s.runID, err = repliedRun(raw); err != nil {
			t.Fatal(err)
		}
		expectedReceipt.Confirmation = "conversation"
	} else {
		_, _, err = dependencies.Start(app.StartOptions{Root: project, Request: app.StartRequest{RunID: s.runID, VCS: "git", Provider: controller, BaseSnapshot: base, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: &admission, Settings: &effective, Capacity: 2})
		if err != nil {
			t.Fatal(err)
		}
	}
	var start app.StartRequest
	startBody, err := os.ReadFile(filepath.Join(project, app.EngineNamespace, s.runID, "request.json"))
	if err != nil || json.Unmarshal(startBody, &start) != nil || start.Provider != controller || start.AdmissionRoot != project ||
		start.RunID != s.runID || start.BaseSnapshot != base || !reflect.DeepEqual(start.IntakeConfirmationReceipt, expectedReceipt) {
		t.Fatal("fixture lost its original controller, baseline or intake", start, err)
	}
	f, err := dependencies.Open(project, s.runID)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := f.AdmitAndAdvance(context.Background(), app.Session{})
	if err != nil || len(issued.Blocked) != 0 || len(issued.Operations) != 1 {
		t.Fatalf("fixture did not issue one original worker: operations=%+v blocked=%v err=%v", issued.Operations, issued.Blocked, err)
	}
	run, operation := issued.Run, issued.Operations[0]
	if run.Configuration.Name != "命令" || len(run.Configuration.Configuration.Execution) != len(definition.ExecutionNodes()) {
		t.Fatal("reopened native fixture lost its complete saved execution configuration", run.Configuration)
	}
	if installed {
		if run.RunID != s.runID || run.BaseSnapshot != base || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &expectedReceipt) ||
			!reflect.DeepEqual(start.FlowSelection, run.FlowSelection) {
			t.Fatal("reopened installed run changed its original intake, baseline or configured flow")
		}
		retainedPaths, err := app.OriginalPayloadPaths(filepath.Join(project, app.EngineNamespace, s.runID, "payloads", "intake"))
		if err != nil || len(retainedPaths) != 1 {
			t.Fatal("installed run omitted its original intake", retainedPaths, err)
		}
		var retained app.IntakePreview
		preview.IntakeCandidate = expectedReceipt
		if err := json.Unmarshal(readTestFileBytes(t, retainedPaths[0]), &retained); err != nil || !reflect.DeepEqual(retained, preview) {
			t.Fatal("installed run changed its complete original intake material", err)
		}
	}
	for _, node := range definition.ExecutionNodes() {
		if choice := run.Configuration.Configuration.Execution[node.ID]; !choice.Equal(settings.ExecutionChoice{Provider: host.Codex}) {
			t.Fatal("reopened native fixture changed its worker platform", node.ID, choice)
		}
	}
	if operation.Kind != workflow.ExecutionStart || operation.Provider != host.Codex || operation.Provider == start.Provider || operation.Parent != "" ||
		operation.Ref.RunID != s.runID || run.WorkerMaterials[operation.Material.ActionID] != operation.Material || operation.Ref.AttemptID != operation.Material.AttemptID {
		t.Fatal("independent native fixture did not retain its original runner and material", start.Provider, operation)
	}
	s.useIssuedExecution(t, operation)
	s.peer.Answer = codexPlain(t, map[string]any{"interruptionReason": "The local peer needs an explicit user decision"}).(map[string]any)
	if profile := os.Getenv("CODEX_PERMISSION_PROFILE"); profile != "" {
		s.peer.Configuration["activePermissionProfile"] = map[string]any{"id": profile}
	}
	s.runtime = admission.LauncherPath
	s.save(t)
	return f, operation.Material, s, binary
}

func nativePeerTurns(t *testing.T, s *codexScenario) int {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, line := range bytes.Split(body, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal(line, &value); err != nil {
			t.Fatal(err)
		}
		if value["method"] == "turn/start" {
			count++
		}
	}
	return count
}

func nativeFixtureOperation(t *testing.T, f *app.Application, material workflow.WorkerMaterial) workflow.ExecutionOperation {
	t.Helper()
	result, err := f.AdmitAndAdvance(context.Background(), app.Session{})
	if err != nil || len(result.Blocked) != 0 {
		t.Fatalf("issue original fixture execution: %v, blocked=%v", err, result.Blocked)
	}
	for _, operation := range result.Operations {
		if operation.Material == material && operation.Ref.AttemptID == material.AttemptID && operation.Ref.RunID == result.Run.RunID && operation.Provider == host.Codex && operation.Parent == "" {
			return operation
		}
	}
	t.Fatalf("original fixture execution for %s was not issued", material.ActionID)
	return workflow.ExecutionOperation{}
}

func TestEngineNativeRejectsChangedInputsBeforeTurn(t *testing.T) {
	t.Parallel()
	_, _, s, binary := engineNativeFixture(t)
	statePath := filepath.Join(s.workspace, app.EngineNamespace, s.runID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"attempt", "prompt", "scope", "probe"} {
		t.Run(field, func(t *testing.T) {
			body, err := json.Marshal(s.request)
			if err != nil {
				t.Fatal(err)
			}
			value, err := decodeNativeJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			request := objectOrEmpty(value)
			switch field {
			case "attempt":
				engine := objectOrEmpty(request["engine"])
				material := objectOrEmpty(engine["workerMaterial"])
				material["attemptId"] = "different-attempt"
				engine["workerMaterial"] = material
				request["engine"] = engine
			case "prompt":
				request["prompt"] = "different worker payload"
			case "scope":
				request["scope"] = "FULL"
			case "probe":
				request["probe"] = true
			}
			if err := writeAtomicJSON(filepath.Join(s.directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			cmd := s.command(binary, "harness", "native", s.directory)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("changed input accepted: %s", out)
			}
			if nativePeerTurns(t, s) != 0 {
				t.Fatal("rejected input reached the native turn")
			}
			if _, err := os.Stat(filepath.Join(s.directory, "owner")); !os.IsNotExist(err) {
				t.Fatal("rejected input claimed execution", err)
			}
			after, err := os.ReadFile(statePath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejection changed engine facts", err)
			}
		})
	}
}

func TestWorkflowDefaultConsumesNativeAndSingleStepDoesNot(t *testing.T) {
	t.Parallel()
	_, _, s, binary := engineNativeFixture(t, true)
	call := func(args ...string) []byte {
		t.Helper()
		if args[0] == "workflow" {
			args = append(args, "--machine")
		}
		cmd := s.command(binary, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("installed %v: %v %s", args, err, out)
		}
		return out
	}
	call("workflow", "drive", "--root", s.workspace, "--run-id", s.runID, "--single-step")
	if nativePeerTurns(t, s) != 0 {
		t.Fatal("diagnostic step started a model turn")
	}
	body := call("workflow", "drive", "--root", s.workspace, "--run-id", s.runID)
	var consumed struct {
		Boundary string  `json:"boundary"`
		Run      app.Run `json:"run"`
	}
	if err := json.Unmarshal(body, &consumed); err != nil {
		t.Fatal(err)
	}
	if nativePeerTurns(t, s) != 1 || consumed.Boundary != "ASK" || len(consumed.Run.PendingAsks) == 0 {
		t.Fatalf("default did not consume then stop for the actual decision: %s", body)
	}
	call("workflow", "drive", "--root", s.workspace, "--run-id", s.runID)
	call("harness", "native", s.directory)
	if nativePeerTurns(t, s) != 1 {
		t.Fatal("accepted native result was executed again")
	}
	if _, err := os.Stat(filepath.Join(s.directory, "exit.json")); err != nil {
		t.Fatal("original supervisor exit receipt is missing", err)
	}
	if err := os.Remove(filepath.Join(s.directory, "source.json")); err != nil {
		t.Fatal(err)
	}
	call("harness", "native", s.directory)
	if nativePeerTurns(t, s) != 1 {
		t.Fatal("lost response observation started another turn")
	}
}

func TestWorkflowFailedNativeReachesRecoveryAndKeepsOriginalProof(t *testing.T) {
	t.Parallel()
	f, material, s, binary := engineNativeFixture(t, true)
	operation := s.issued
	s.peer.Mode, s.peer.Answer = "workflow-retry", nil
	s.save(t)
	stateDirectory := filepath.Join(s.workspace, app.EngineNamespace, s.runID)
	originalMaterial := readTestFileBytes(t, material.Path)
	t.Cleanup(func() {
		if t.Failed() {
			logNativeFixtureEvidence(t, operation.Directory)
		}
		if NativeJobAlive(operation.Directory) {
			if err := StopNativeJob(operation.Directory); err != nil {
				t.Logf("stop installed test process: %v", err)
			}
		}
	})
	readState := func() workflow.State {
		t.Helper()
		var saved struct{ Content workflow.State }
		if err := json.Unmarshal(readTestFileBytes(t, filepath.Join(stateDirectory, "state.json")), &saved); err != nil {
			t.Fatal(err)
		}
		return saved.Content
	}
	readAttempt := func(state workflow.State) (workflow.Attempt, workflow.Execution) {
		t.Helper()
		attempt, execution, err := state.Execution(operation.Ref)
		if err != nil || attempt.ID != material.AttemptID || len(attempt.Executions) != 1 ||
			execution.Directory != operation.Directory || execution.RequestDigest != operation.RequestDigest {
			t.Fatalf("retry changed the original attempt or signed execution: %v %+v", err, execution)
		}
		return attempt, execution
	}
	originalThread := func() string {
		t.Helper()
		path := filepath.Join(operation.Directory, "native-source.json")
		source, err := readJSONFile(path)
		if err != nil {
			t.Fatal(err)
		}
		thread := textOf(getOf(source, "threadId"))
		if thread == "" || textOf(getOf(getOf(source, "turn_ack"), "id")) == "" {
			t.Fatal("missing original thread and turn acknowledgement")
		}
		return thread
	}
	methods := func() map[string]int {
		t.Helper()
		counts := map[string]int{}
		for _, line := range bytes.Split(readTestFileBytes(t, filepath.Join(s.config, "rpc.jsonl")), []byte{'\n'}) {
			if len(line) != 0 {
				frame, err := decodeNativeJSON(line)
				if err != nil {
					t.Fatal(err)
				}
				counts[textOf(getOf(frame, "method"))]++
			}
		}
		return counts
	}
	if first := driveNativeFixture(t, s, binary); len(first.Blocked) != 0 {
		t.Fatalf("original supervisor could not start: %+v", first.Blocked)
	}
	stop := waitForStoppedNativeWork(t, f, operation)
	state := readState()
	attempt, execution := readAttempt(state)
	retry := execution.TurnRetry
	if attempt.Ended || attempt.BusinessFailures != definition.BusinessAttemptLimit || attempt.MaxAttempts != definition.BusinessAttemptLimit ||
		retry == nil || retry.StartedTurn != "" || retry.Failure.Ref != operation.Ref || retry.Failure.RequestDigest != operation.RequestDigest ||
		retry.Failure.FailureClass != definition.FailureAgentRecoverable || state.Events[retry.Failure.EventID].Acceptance.Status != "ACCEPTED" {
		t.Fatalf("failed native turn did not reach the original business budget once per turn: %+v %+v", attempt, retry)
	}
	journalPath := filepath.Join(operation.Directory, "native-events.jsonl")
	if retry.Failure.Source != journalPath {
		t.Fatalf("retry lost the original protocol journal: %q", retry.Failure.Source)
	}
	originalJournal := readTestFileBytes(t, journalPath)
	for index := 1; index <= definition.BusinessAttemptLimit; index++ {
		if !bytes.Contains(originalJournal, []byte(fmt.Sprintf("original review failure %d", index))) {
			t.Fatalf("original journal lost failed turn %d", index)
		}
	}
	lastDiagnostic, err := json.Marshal(map[string]any{"message": fmt.Sprintf("tool input is invalid JSON\noriginal review failure %d", definition.BusinessAttemptLimit), "codexErrorInfo": "other"})
	if err != nil || retry.Failure.Reason != "ModelOutput: CODEX_OUTPUT: "+string(lastDiagnostic) {
		t.Fatalf("engine changed the original failure reason: %q, %v", retry.Failure.Reason, err)
	}
	thread := originalThread()
	nativePID := readTestFileBytes(t, filepath.Join(operation.Directory, "native-process.json"))
	supervisorPID := readTestFileBytes(t, filepath.Join(operation.Directory, "process.json"))
	originalAck := readTestFileBytes(t, filepath.Join(operation.Directory, "native-source.json"))
	repeated := driveNativeFixture(t, s, binary)
	if repeated.Boundary != "BLOCKED" || len(repeated.Blocked) != 0 || len(repeated.Run.PendingAsks) != 0 ||
		!reflect.DeepEqual(stoppedNativeWork(repeated.Run), stop) {
		t.Fatalf("repeated drive changed what awaits a judgment: boundary=%s blocked=%+v asks=%+v", repeated.Boundary, repeated.Blocked, repeated.Run.PendingAsks)
	}
	before := methods()
	if !NativeJobAlive(operation.Directory) || before["turn/start"] != definition.BusinessAttemptLimit ||
		before["thread/start"] != 1 || before["thread/resume"] != 0 {
		t.Fatalf("budget hold did not keep the original native process idle: %+v", before)
	}
	sendBackNativeWork(t, f, s, binary)
	wait := time.Now().Add(35 * time.Second)
	for time.Now().Before(wait) {
		if NativeJobStopped(operation.Directory) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !NativeJobStopped(operation.Directory) {
		t.Fatal("original process tree did not stop after its continuation")
	}
	final := driveNativeFixture(t, s, binary)
	after := driveNativeFixture(t, s, binary)
	attempt, execution = readAttempt(readState())
	retry = execution.TurnRetry
	terminal := execution.Termination()
	if len(final.Blocked) != 0 || len(after.Blocked) != 0 || terminal == nil || terminal.Kind != workflow.ExecutionEnded ||
		terminal.Cause != workflow.ExecutionCompleted || terminal.Ref != operation.Ref || terminal.RequestDigest != operation.RequestDigest ||
		retry == nil || retry.Failure.TurnID == retry.StartedTurn || retry.StartedTurn == "" ||
		attempt.BusinessFailures != definition.BusinessAttemptLimit || attempt.MaxAttempts != definition.BusinessAttemptLimit+1 {
		t.Fatalf("the sent back work did not settle in the original attempt: %+v terminal=%+v blocked=%+v", attempt, terminal, after.Blocked)
	}
	result, err := readJSONFile(filepath.Join(operation.Directory, "source.json"))
	if err != nil || textOf(getOf(result, "native_turn")) != retry.StartedTurn {
		t.Fatal("final result did not come from the acknowledged continuation", err)
	}
	reviews := after.Run.ReviewVerifications
	if len(reviews) != 1 || reviews[0].Execution != operation.Ref || reviews[0].TurnID != retry.StartedTurn ||
		reviews[0].Review == nil || reviews[0].Review.DispatchID != material.ActionID || reviews[0].Review.Status != "PASS" ||
		!reflect.DeepEqual(reviews, final.Run.ReviewVerifications) {
		t.Fatalf("repeat drive did not preserve the original valid review result: %+v", reviews)
	}
	if after.Run.Cost == nil {
		t.Fatal("completed original dispatch did not retain its meter")
	}
	usage := after.Run.Cost.Dispatches[operation.Ref.ExecutionID]
	wantOutput := int64(len("Completed the semantic tool submission.") + definition.BusinessAttemptLimit*(definition.BusinessAttemptLimit+1)/2)
	if usage.Source != workflow.CostTranscript || usage.TotalInputTokens <= 0 || usage.OutputTokens != wantOutput ||
		len(after.Run.Cost.Dispatches) != 1 || after.Run.Cost.OutputTokens != wantOutput || !reflect.DeepEqual(after.Run.Cost, final.Run.Cost) {
		t.Fatalf("original response usage was lost or charged twice: %+v, want output=%d", usage, wantOutput)
	}
	afterMethods := methods()
	if afterMethods["thread/start"] != 1 || afterMethods["thread/resume"] != 0 ||
		afterMethods["turn/start"] != definition.BusinessAttemptLimit+1 || thread != originalThread() ||
		!bytes.Equal(originalMaterial, readTestFileBytes(t, material.Path)) ||
		!bytes.Equal(operation.Request, readTestFileBytes(t, filepath.Join(operation.Directory, "native-request.json"))) ||
		!bytes.Equal(originalAck, readTestFileBytes(t, filepath.Join(operation.Directory, "native-source.json"))) ||
		!bytes.Equal(nativePID, readTestFileBytes(t, filepath.Join(operation.Directory, "native-process.json"))) ||
		!bytes.Equal(supervisorPID, readTestFileBytes(t, filepath.Join(operation.Directory, "process.json"))) ||
		!bytes.HasPrefix(readTestFileBytes(t, journalPath), originalJournal) {
		t.Fatalf("the judgment replaced or resent the original process, request, thread or evidence: %+v", afterMethods)
	}
	observe := operation
	observe.Kind, observe.Reference = workflow.ExecutionObserve, execution.Reference
	firstProof, err := PerformExecution(context.Background(), observe, ExecutionServices{})
	if err != nil || firstProof.Kind != workflow.ExecutionEnded || firstProof.Cause != workflow.ExecutionCompleted {
		t.Fatal("cannot reread the original supervisor exit proof", firstProof, err)
	}
	secondProof, err := PerformExecution(context.Background(), observe, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(firstProof, secondProof) {
		t.Fatal("reread changed the original supervisor exit proof", secondProof, err)
	}
	var input worker.Material
	if err := json.Unmarshal(originalMaterial, &input); err != nil {
		t.Fatal(err)
	}
	if input.Input.Review == nil || reviews[0].Review.Action != input.Input.Review.Action ||
		reviews[0].Review.RequirementRevision != input.Input.Review.RequirementRevision || len(reviews[0].Review.Findings) != 0 {
		t.Fatal("product review result does not match the exact issued scope and revision", reviews[0].Review)
	}
	verification, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{
		Digest: reviews[0].Digest, Findings: []workflow.ReviewFindingVerification{}, Verification: []string{
			"The returned execution, continuation turn and dispatch match the installed request.",
			"The product review report has a PASS verdict and a complete empty findings list.",
			"The original protocol journal and verified process exit identify the final result.",
			"The report has no findings and therefore has no finding locations.",
			"The signed product review covers the confirmed go run app.go public entry.",
			"The report identifies the requirement revision in its issued read-only review material.",
			"The returned report is from the issued product review, with no other responsibility.",
			"The original zero-finding report introduces no severity assessments.",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	verificationPosition := fixtureControlPosition(t, f.Root(), s.runID, verification)
	out, err := s.command(binary, "workflow", "submit", "--root", f.Root(), "--run-id", s.runID,
		"--confirmation-candidate", fmt.Sprint(verificationPosition), "--single-step", "--machine").CombinedOutput()
	var settled struct {
		Acceptance workflow.Acceptance
		Run        app.Run
	}
	if err != nil || json.Unmarshal(out, &settled) != nil || settled.Acceptance.Status != "ACCEPTED" ||
		len(settled.Run.ReviewVerifications) != 0 || !slices.ContainsFunc(settled.Run.Review.Actions, func(action app.ReviewActionFace) bool {
		return action.Action == string(review.ProductReview) && action.EffectiveStatus == "PASS" && action.Completed == 1
	}) {
		t.Fatalf("public independent verification did not admit the original review: %v %s", err, out)
	}
	if !reflect.DeepEqual(settled.Run.Cost, after.Run.Cost) || !reflect.DeepEqual(methods(), afterMethods) {
		t.Fatal("independent verification changed the original cost or sent a native request")
	}
}

func TestWorkflowInvalidSemanticResultUsesOriginalFiniteAttempt(t *testing.T) {
	t.Parallel()
	_, ref, s, binary := engineNativeFixture(t, true)
	s.peer.Mode = "workflow-invalid-review"
	s.peer.Answer = nil
	s.save(t)
	for range 2 {
		out, err := s.command(binary, "workflow", "drive", "--root", s.workspace, "--run-id", s.runID, "--machine").CombinedOutput()
		if err != nil {
			t.Fatalf("invalid semantic routing: %v %s", err, out)
		}
		var response struct {
			Run      app.Run           `json:"run"`
			Boundary string            `json:"boundary"`
			Blocked  map[string]string `json:"blocked"`
		}
		if err := json.Unmarshal(out, &response); err != nil {
			t.Fatal(err)
		}
		if response.Boundary != "BLOCKED" || len(response.Blocked) != 0 || len(response.Run.PendingAsks) != 0 {
			t.Fatalf("invalid source-verified body remained blocked: %s", out)
		}
		rejected := response.Run.RejectedResults[ref.ActionID]
		if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.AttemptID != ref.AttemptID || !strings.Contains(rejected.Reason, "severity must be P0-P3 and message non-empty") || rejected.Payload.Review == nil || len(rejected.Payload.Review.Findings) != 1 || rejected.Payload.Review.Findings[0].Severity != "P9" || rejected.Payload.InvalidReason != "" {
			t.Fatalf("original invalid result reason/attempt lost: %+v", rejected)
		}
		exhausted := false
		for _, attempt := range response.Run.EndedAttempts {
			exhausted = exhausted || attempt.BudgetExhausted() && attempt.BusinessFailures == attempt.MaxAttempts
		}
		if !exhausted {
			t.Fatalf("original finite invalid-result policy was not exhausted: ended=%+v attempts=%+v asks=%+v", response.Run.EndedAttempts, response.Run.Attempts, response.Run.PendingAsks)
		}
		invalid := 0
		for _, result := range response.Run.RejectedResults {
			if result.Status == "REJECTED_INVALID_RESULT" && strings.Contains(result.Reason, "severity must be P0-P3 and message non-empty") {
				invalid++
			}
		}
		if invalid != 2 {
			t.Fatalf("both original attempts must be rejected: %d", invalid)
		}
		if stop := stoppedNativeWork(response.Run); stop == nil || stop.Failures != 2 {
			t.Fatal("finite exhaustion does not await its judgment", stop)
		}
		if nativePeerTurns(t, s) != 2 {
			t.Fatalf("finite policy did not execute exactly original two attempts: %d", nativePeerTurns(t, s))
		}
	}
	if _, err := NativeJobSource("codex", s.directory, ExecutionServices{}); err != nil {
		t.Fatal("invalid semantic source must remain valid transport", err)
	}
}

func TestEngineNativeOriginalJobOwnsConcurrentTurns(t *testing.T) {
	t.Parallel()
	_, _, s, binary := engineNativeFixture(t)
	var wg sync.WaitGroup
	errors := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.command(binary, "harness", "native", s.directory).CombinedOutput()
			errors <- err
		}()
	}
	wg.Wait()
	close(errors)
	succeeded := false
	for err := range errors {
		succeeded = succeeded || err == nil
	}
	if !succeeded || nativePeerTurns(t, s) != 1 {
		t.Fatal("original job did not own exactly one concurrent native turn")
	}
	if out, err := s.command(binary, "harness", "native", s.directory).CombinedOutput(); err != nil {
		t.Fatalf("completed source observation: %v %s", err, out)
	}
	if nativePeerTurns(t, s) != 1 {
		t.Fatal("completed original native source was replayed as another turn")
	}
}

func TestEngineNativeUnknownOwnerNeverStartsTurn(t *testing.T) {
	t.Parallel()
	_, _, s, binary := engineNativeFixture(t)
	if err := os.WriteFile(filepath.Join(s.directory, "owner"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.command(binary, "harness", "native", s.directory).CombinedOutput(); err == nil || !bytes.Contains(out, []byte("UNKNOWN")) {
		t.Fatalf("unknown original owner: %v %s", err, out)
	}
	if nativePeerTurns(t, s) != 0 {
		t.Fatal("unknown original effect started a native turn")
	}
}

func TestRunnerRereadsOnlyOriginalClaim(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		originalClaim bool
	}{
		{name: "unrelated claim does not block start"},
		{name: "original claim prevents a second start", originalClaim: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, material, scenario, _ := engineNativeFixture(t, !test.originalClaim)
			operation := nativeFixtureOperation(t, f, material)
			scenario.peer.Mode = "wait"
			scenario.save(t)
			unrelated := filepath.Join(filepath.Dir(operation.Directory), "unrelated")
			if err := os.Mkdir(unrelated, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(unrelated, "native-request.json"), operation.Request, 0600); err != nil {
				t.Fatal(err)
			}
			claim := filepath.Join(unrelated, "owner")
			if test.originalClaim {
				claim = filepath.Join(operation.Directory, "owner")
			}
			if err := os.WriteFile(claim, nil, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			t.Cleanup(func() {
				_ = StopNativeJob(operation.Directory)
			})
			observed, err := PerformExecution(ctx, operation, ExecutionServices{})
			if test.originalClaim {
				if !errors.Is(err, os.ErrNotExist) || nativePeerTurns(t, scenario) != 0 {
					t.Fatalf("original claim without process identity was restarted: %+v %v", observed, err)
				}
				if _, err := os.Stat(filepath.Join(operation.Directory, "process.json")); !os.IsNotExist(err) {
					t.Fatal("unknown original claim acquired new process evidence", err)
				}
				return
			}
			if err != nil || observed.Ref != operation.Ref || observed.RequestDigest != operation.RequestDigest ||
				observed.Kind != workflow.ExecutionRunning {
				t.Fatalf("unrelated claim prevented original start: %+v %v", observed, err)
			}
			for {
				if _, err := nativeFixtureTurnIdentity(operation); err == nil {
					break
				}
				if !NativeJobAlive(operation.Directory) || ctx.Err() != nil {
					logNativeFixtureEvidence(t, operation.Directory)
					t.Fatal("original start did not reach its native turn", ctx.Err())
				}
				time.Sleep(20 * time.Millisecond)
			}
			if _, err := os.Stat(filepath.Join(operation.Directory, "process.json")); err != nil {
				t.Fatal("original operation did not establish its own process identity", err)
			}
			if nativePeerTurns(t, scenario) != 1 {
				t.Fatal("the supervisor did not invoke exactly one original native turn")
			}
			if _, err := os.Stat(filepath.Join(unrelated, "process.json")); !os.IsNotExist(err) {
				t.Fatal("original start wrote process evidence into an unrelated directory", err)
			}
		})
	}
}

func TestWorkflowReportsRejectedSupervisorBeforeNativeTurn(t *testing.T) {
	t.Parallel()
	f, material, s, binary := engineNativeFixture(t, true)
	operation := nativeFixtureOperation(t, f, material)
	directory := operation.Directory
	supervised, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := objectOrEmpty(supervised)
	request["environment"] = map[string]any{"UNISSUED": "value"}
	if err := writeAtomicJSON(filepath.Join(directory, "request.json"), request); err != nil {
		t.Fatal(err)
	}
	response := driveNativeFixture(t, s, binary)
	deadline := time.Now().Add(20 * time.Second)
	for response.Boundary == "WAIT" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		response = driveNativeFixture(t, s, binary)
	}
	const reason = "supervisor differs from original execution"
	attempt := response.Run.Attempts[operation.Ref.Task]
	if response.Boundary != "ASK" || len(response.Run.PendingAsks) != 1 || len(response.Run.RecoveryRecords) != 1 ||
		response.Run.RecoveryRecords[0].ActionID != material.ActionID || response.Run.RecoveryRecords[0].Action != workflow.RecoveryAsk ||
		attempt.ID != operation.Ref.AttemptID || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 ||
		!strings.Contains(response.Blocked[material.ActionID], reason) {
		t.Fatal("missing original supervisor failure", response.Boundary, response.Run.RecoveryRecords, response.Blocked)
	}
	termination := attempt.Executions[0].Termination()
	if termination == nil || termination.Ref != operation.Ref || termination.RequestDigest != operation.RequestDigest ||
		termination.Cause != workflow.ExecutionFailed || !strings.HasPrefix(termination.Reason, reason) {
		t.Fatalf("consumer lost the rejected supervisor's original reason: %+v", termination)
	}
	var receipt struct {
		Code  int    `json:"exit_code"`
		Error string `json:"error"`
	}
	raw := readTestFileBytes(t, filepath.Join(directory, "exit.json"))
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Code != 127 || receipt.Error != reason {
		t.Fatalf("original supervisor receipt differs from its admission failure: %v %s", err, raw)
	}
	if nativePeerTurns(t, s) != 0 {
		t.Fatal("rejected original supervisor reached a native turn")
	}
	if _, err := NativeStartEvidence(operation.Provider, directory, ExecutionServices{}); err == nil || NativeJobAlive(directory) {
		t.Fatal("rejected supervisor left native start evidence or a live process", err)
	}
	if raw := readTestFileBytes(t, filepath.Join(directory, "native-request.json")); !bytes.Equal(raw, operation.Request) || definition.Digest(raw) != operation.RequestDigest {
		t.Fatal("supervisor rejection changed the signed request")
	}
}

type nativeFixtureView struct {
	Boundary string            `json:"boundary"`
	Run      app.Run           `json:"run"`
	Blocked  map[string]string `json:"blocked"`
}

func driveNativeFixture(t *testing.T, scenario *codexScenario, binary string) nativeFixtureView {
	t.Helper()
	out, err := scenario.command(binary, "workflow", "drive", "--root", scenario.workspace, "--run-id", scenario.runID, "--machine").CombinedOutput()
	if err != nil {
		t.Fatalf("drive original run: %v %s", err, out)
	}
	var view nativeFixtureView
	if err := json.Unmarshal(out, &view); err != nil {
		t.Fatalf("decode original run projection: %v %s", err, out)
	}
	return view
}

func nativeFixtureTurnIdentity(operation workflow.ExecutionOperation) (string, error) {
	source, err := readJSONFile(filepath.Join(operation.Directory, "native-source.json"))
	if err != nil {
		return "", err
	}
	identity, err := NativeStartEvidence(operation.Provider, operation.Directory, ExecutionServices{})
	if err != nil {
		return "", err
	}
	turn, _ := getOf(getOf(source, "turn_ack"), "id").(string)
	if getOf(source, "threadId") != identity || turn == "" {
		return "", fmt.Errorf("original native turn acknowledgement is missing")
	}
	return identity, nil
}

func logNativeFixtureEvidence(t *testing.T, directory string) {
	t.Helper()
	for _, name := range []string{"supervisor.log", "native-error.json", "stderr.log", "exit.json"} {
		if body, err := os.ReadFile(filepath.Join(directory, name)); err == nil && len(body) != 0 {
			t.Logf("%s: %s", name, body)
		}
	}
}

// Setup accepts explicit review/control fixtures without claiming native calls.
// Only the subsequent developer and gate execute against the actual RPC peer.
func stageNativeReviews(t *testing.T, f *app.Application, s *codexScenario, owners ...string) *developmentplan.GranularityReview {
	return stageNativeReviewsWithEdit(t, f, s, "", true, owners...)
}

func stageNativeReviewsWithEdit(t *testing.T, f *app.Application, s *codexScenario, command string, split bool, owners ...string) *developmentplan.GranularityReview {
	t.Helper()
	plan := &developmentplan.GranularityReview{Reason: "One complete command delivery", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{ID: "command", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "implementation", Description: "Deliver app.go"}}, Deliverable: "app.go delivery", PublicEntry: "go run app.go", Artifacts: []string{"app.go"}, Interfaces: "Existing command", StateBoundary: "No persistent state", Risk: "Retain command behavior", DoD: []developmentplan.DevelopmentCriterion{{ID: "delivery", Description: "Deliver the original app.go task"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build -o " + commandline.QuoteArg(filepath.Join(t.TempDir(), "app")) + " app.go"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test -timeout=0 -count=1 app.go"}}, Rollback: "Restore original app.go", Recovery: "Continue original task", Handoff: "Report original delivery", ContextCost: "One file and its behavior"}}}
	if command != "" {
		plan.Batches[0].Checks = append(plan.Batches[0].Checks, developmentplan.DevelopmentCheck{ID: "edit", Purpose: developmentplan.CheckEdit, Command: command})
	}
	if len(owners) > 0 {
		original := plan.Batches[0]
		plan.Batches = nil
		for _, owner := range owners {
			batch := original
			batch.ID, batch.Owner = owner, owner
			if !split {
				batch.Owner = ""
			}
			batch.Artifacts = []string{owner + ".go"}
			batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: owner + "-implementation", Description: "Deliver the confirmed " + owner + " artifact"}}
			plan.Batches = append(plan.Batches, batch)
		}
	}
	for _, role := range []review.Action{review.ProductReview, review.StartReadiness} {
		run, err := f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		var ref workflow.WorkerMaterial
		for id, pending := range run.PendingActions {
			if pending.ReviewSeries == role {
				ref = run.WorkerMaterials[id]
			}
		}
		var material worker.Material
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		if material.Input.Pending.ActionID != ref.ActionID || material.Input.Provider != "codex" || material.Input.Review == nil || material.Input.Review.Action != role || material.Input.Intake == nil || material.Input.Review.RequirementRevision != material.Input.Intake.RequirementRevision || material.Input.RequirementDocument.Content != strings.ReplaceAll(string(readTestFileBytes(t, filepath.Join(s.workspace, material.Input.Intake.RequirementSource))), "\r\n", "\n") {
			t.Fatal("synthetic review differs from its original action and complete confirmed input")
		}
		operation := nativeFixtureOperation(t, f, ref)
		submitFixtureExecutionObservation(t, f, operation, workflow.ExecutionStarted, "")
		evidence := workflow.ReviewResultEvidence{Action: role, DispatchID: ref.ActionID, RequirementRevision: material.Input.Review.RequirementRevision, Status: "PASS", Findings: []review.Finding{}}
		if role == review.StartReadiness {
			for i := range plan.Batches {
				if plan.Batches[i].Owner == "" || plan.Batches[i].Owner == "master-merge" {
					plan.Batches[i].RequirementPoints = requirement.PointIDs(material.Input.RequirementPoints)
				}
			}
			evidence.GranularityReview = plan
		}
		evidenceBody, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		event, err := workflow.NewReviewWorkerResultEvent(workflow.EventID("setup-result:"+ref.ActionID), ref.ActionID, operation.Provider, definition.Digest(evidenceBody), evidence)
		if err != nil {
			t.Fatal(err)
		}
		event.Result.Execution = operation.Ref
		accepted, _, err := f.Submit(event)
		if err != nil || accepted.Status != "STAGED" || accepted.ActionID != ref.ActionID {
			t.Fatal("original synthetic review did not wait for its termination", accepted, err)
		}
		_, run = submitFixtureExecutionObservation(t, f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted)
		if len(run.ReviewVerifications) != 1 || run.ReviewVerifications[0].Execution != operation.Ref ||
			run.ReviewVerifications[0].PayloadDigest != definition.Digest(evidenceBody) ||
			run.ReviewVerifications[0].Review == nil || !reflect.DeepEqual(*run.ReviewVerifications[0].Review, evidence) || len(evidence.Findings) != 0 {
			t.Fatal("independent actor did not receive the exact original zero-finding fixture", run.ReviewVerifications)
		}
		if role == review.StartReadiness {
			if err := developmentplan.ValidateGranularity(plan); err != nil {
				t.Fatal(err)
			}
			if err := developmentplan.ValidateProjectChecks(plan); err != nil {
				t.Fatal(err)
			}
		}
		candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, Findings: []workflow.ReviewFindingVerification{}, Verification: []string{
			"Compared the original Codex action and current confirmed revision in its exact issued material.",
			"The original synthetic report has no findings; readiness preserves complete finite duties and passes project-check validation.",
			"Read the complete original confirmed document and compared the retained raw report with the submitted fixture.",
			"The original zero-finding report has no locations; its complete confirmed source bytes were compared directly.",
			"The fixture's native Git input contains app.go; its declared command entry and component artifacts supply the normal responsibility.",
			"Readiness assigns the original points to command or master integration while component DoD remains explicit.",
			"The checked content concerns the issued product or readiness action and its confirmed input only.",
			"The original report has zero findings, so no severity or user disposition is introduced.",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := confirmFacadeFixtureControl(t, f, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("independent synthetic review acceptance failed", accepted, err)
		}
	}
	return plan
}

func stageNativeDevelopment(t *testing.T, f *app.Application, s *codexScenario) (workflow.WorkerMaterial, workflow.WorkerInput) {
	t.Helper()
	stageNativeReviews(t, f, s)
	return stageNativeDevelopmentReady(t, f, s)
}

func stageNativeDevelopmentReady(t *testing.T, f *app.Application, s *codexScenario) (workflow.WorkerMaterial, workflow.WorkerInput) {
	t.Helper()
	run := confirmFixtureReviewDecisions(t, f)
	gates := append(slices.Clone(run.Configuration.Configuration.QAModes), "implementation-quality-gate")
	if !slices.Equal(run.Review.SelectedGates, gates) {
		t.Fatal("adopted plan lost its bound gate", run.Review.SelectedGates)
	}
	for id, input := range run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			ref := run.WorkerMaterials[id]
			body, err := os.ReadFile(ref.Path)
			if err != nil {
				t.Fatal(err)
			}
			var material worker.Material
			if err := json.Unmarshal(body, &material); err != nil {
				t.Fatal(err)
			}
			return ref, material.Input
		}
	}
	t.Fatal("fixture did not issue original developer")
	return workflow.WorkerMaterial{}, workflow.WorkerInput{}
}

func confirmFixtureReviewDecisions(t *testing.T, f *app.Application) app.Run {
	t.Helper()
	shown, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var inputs []app.ControlInput
	for index, ask := range shown.PendingAsks {
		if ask.Control == workflow.ControlReviewFindingDecision {
			inputs = append(inputs, app.ControlInput{Ask: index + 1, Choice: "CONFIRM"})
		}
	}
	candidate, err := f.PrepareControlDecisions(shown, inputs)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := f.SubmitUserControl(host.Call{}, candidate, func(value any) error {
		if !reflect.DeepEqual(value, candidate) {
			return fmt.Errorf("fixture user confirmation changed the original grouped review decisions")
		}
		return nil
	})
	if err != nil || accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) {
		t.Fatal("original grouped review decisions were not accepted", accepted, err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestWorkflowContinuesOriginalNativeTaskUntilComplete(t *testing.T) {
	t.Parallel()
	f, _, s, binary := engineNativeFixture(t, true)
	ref, input := stageNativeDevelopment(t, f, s)
	operation := nativeFixtureOperation(t, f, ref)
	if !vcs.SamePath(operation.Workspace, input.Validation.Workspace.Path) {
		t.Fatal("development execution did not retain the original workspace", operation.Workspace)
	}
	s.useIssuedExecution(t, operation)
	s.workspace = operation.Workspace
	s.peer.Mode = "workflow-progress"
	s.peer.WorkerAction = ref.ActionID
	s.peer.WorkerAttempt = ref.AttemptID
	s.peer.Answer = nil
	s.peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	s.save(t)
	cmd := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine")
	out, err := cmd.CombinedOutput()
	if err := os.WriteFile(filepath.Join(s.config, "consumer.json"), out, 0600); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatalf("automatic continuation: %v %s", err, out)
	}
	var response struct {
		Boundary string            `json:"boundary"`
		Run      app.Run           `json:"run"`
		Blocked  map[string]string `json:"blocked"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		t.Fatal(err)
	}
	if response.Boundary != "ASK" || len(response.Blocked) != 0 {
		t.Fatalf("original continuation did not reach its actual next decision: %s", out)
	}
	actionRoot := filepath.Dir(operation.Directory)
	entries, err := os.ReadDir(actionRoot)
	if err != nil {
		t.Fatal(err)
	}
	entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
		return !entry.IsDir()
	})
	if len(entries) != 3 {
		t.Fatalf("wanted two partials and complete in one action: %d", len(entries))
	}
	identity := ""
	digests := map[string]bool{}
	for _, entry := range entries {
		job := filepath.Join(actionRoot, entry.Name())
		source, err := NativeJobSource("codex", job, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		nativeIdentity := source["identity"].(string)
		if identity != "" && identity != nativeIdentity {
			t.Fatal("continuation replaced its original native identity")
		}
		identity = nativeIdentity
		var req map[string]any
		body, err := os.ReadFile(filepath.Join(job, "native-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		material := objectOrEmpty(getOf(getOf(req, "engine"), "workerMaterial"))
		if material["actionId"] != ref.ActionID || material["attemptId"] != ref.AttemptID {
			t.Fatal("continuation changed original action or attempt")
		}
		digests[textOf(material["digest"])] = true
	}
	if len(digests) != 3 || nativePeerTurns(t, s) != 4 {
		t.Fatalf("native task progress or independent gate counts differ: materials=%d turns=%d", len(digests), nativePeerTurns(t, s))
	}
	var envelope struct {
		Content workflow.State `json:"content"`
	}
	stateBody, err := os.ReadFile(filepath.Join(fRoot(ref), app.EngineNamespace, s.runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stateBody, &envelope); err != nil {
		t.Fatal(err)
	}
	usage, err := parseUsageFiles("codex", filepath.Join(s.config, identity+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	entry, recorded := envelope.Content.Cost.Dispatches[ref.ActionID]
	if !recorded || entry.InputCacheMissTokens != usage.InputCacheMissTokens || entry.InputCacheHitTokens != usage.InputCacheHitTokens || entry.OutputTokens != usage.OutputTokens {
		t.Fatalf("original dispatch cost lost native continuation usage: ledger=%+v actual=%+v", entry, usage)
	}
	for _, record := range response.Run.RecoveryRecords {
		if record.ActionID == ref.ActionID {
			t.Fatal("normal unfinished work was routed as a recovery attempt")
		}
	}
	t.Logf("original_action=%s original_attempt=%s native_identity=%s material_count=%d real_turns=%d", ref.ActionID, ref.AttemptID, identity, len(digests), nativePeerTurns(t, s))
}

func TestWorkflowCarriesOriginalLiveNativeTask(t *testing.T) {
	t.Parallel()
	f, _, s, binary := engineNativeFixture(t, true)
	ref, input := stageNativeDevelopment(t, f, s)
	operation := nativeFixtureOperation(t, f, ref)
	if !vcs.SamePath(operation.Workspace, input.Validation.Workspace.Path) {
		t.Fatal("live execution did not retain the original workspace", operation.Workspace)
	}
	s.useIssuedExecution(t, operation)
	s.workspace = operation.Workspace
	directory := operation.Directory
	s.peer.Mode, s.peer.WorkerAction, s.peer.WorkerAttempt, s.peer.Answer = "workflow-held", ref.ActionID, ref.AttemptID, nil
	s.peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	s.save(t)
	cmd := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	state := func() workflow.State {
		t.Helper()
		var envelope struct {
			Content workflow.State `json:"content"`
		}
		body, err := os.ReadFile(filepath.Join(fRoot(ref), app.EngineNamespace, s.runID, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Content
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	release := func() {
		if err := os.WriteFile(filepath.Join(s.config, "release-turn"), nil, 0600); err != nil {
			t.Error(err)
		}
	}
	defer release()
	for {
		select {
		case err := <-done:
			t.Fatalf("consumer ended before original held turn: %v %s", err, out.Bytes())
		default:
		}
		snapshot := state()
		_, execution, err := snapshot.Execution(operation.Ref)
		if err == nil && execution.Observed != nil && execution.Observed.Ref == operation.Ref && execution.Observed.Kind == workflow.ExecutionRunning {
			if _, err := NativeStartEvidence(operation.Provider, directory, ExecutionServices{}); err == nil {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	documentPath := filepath.Join(fRoot(ref), filepath.FromSlash(input.Intake.RequirementSource))
	documentBytes, err := os.ReadFile(documentPath)
	if err != nil {
		t.Fatal(err)
	}
	documentBytes = append(documentBytes, '\n')
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(documentPath, documentBytes, 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := app.PrepareIntake(fRoot(ref), input.Intake.RequirementSource, input.Intake.SolutionSource, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var choices []app.WorkChoice
	for _, work := range run.RequirementWork {
		choices = append(choices, app.WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "Formatting preserves this original duty " + work.ActionID})
	}
	impact := &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, TransitiveImpacts: []string{}, CarryReasons: []string{"same original inputs and obligations"}}
	change, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &app.RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Work: choices, Impact: *impact}})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = confirmFacadeFixtureControl(t, f, change)
	if err != nil {
		t.Fatal(err)
	}
	for {
		run, err = f.Show()
		if err != nil {
			t.Fatal(err)
		}
		ask := run.PendingRequirementAsk
		if ask == nil {
			t.Fatal("original requirement ask missing")
		}
		askPosition := slices.IndexFunc(run.PendingAsks, func(pending app.PendingAskFace) bool {
			return pending.RequestID == ask.RequestID
		}) + 1
		confirmation, err := f.PrepareControl(app.ControlInput{Ask: askPosition, Choice: "proceed", Reason: "Explicitly carry every unchanged original duty"})
		if err != nil {
			t.Fatal(err)
		}
		_, run, err = confirmFacadeFixtureControl(t, f, confirmation)
		if err == nil {
			break
		}
		var rejected *workflow.RejectedError
		if !errors.As(err, &rejected) || rejected.Code != workflow.CodeStaleFreshness {
			t.Fatal(err)
		}
	}
	carried, ok := run.WorkerMaterials[ref.ActionID]
	if !ok || carried.AttemptID != ref.AttemptID || carried.Digest == ref.Digest {
		t.Fatal("explicit carry did not preserve logical identity with new material")
	}
	confirmedBytes, err := os.ReadFile(documentPath)
	if err != nil || !bytes.Equal(confirmedBytes, documentBytes) {
		t.Fatal("confirmed carry changed its original source document", err)
	}
	materialBytes, err := os.ReadFile(carried.Path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(materialBytes, &material); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(material.Input.RequirementDocument, *intake.RequirementDocument) || !reflect.DeepEqual(material.Input.Intake.Artifacts, intake.IntakeCandidate.Artifacts) || !reflect.DeepEqual(material.Input.Materials, intake.Materials) {
		t.Fatal("carried material differs from its confirmed source document", material.Input.Intake.Artifacts, material.Input.Materials)
	}
	// Keep the actual host turn active across foreground polling of the carried input.
	time.Sleep(300 * time.Millisecond)
	if !NativeJobAlive(directory) {
		t.Fatal("original turn ended before carry was exercised")
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("carried consumer: %v %s", err, out.Bytes())
	}
	// The requirement Ask returns foreground control while the original job
	// runs. Its confirmed carry is collected by the same public consumer.
	collected, err := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine").CombinedOutput()
	if err != nil {
		t.Fatalf("collect original carried job: %v %s", err, collected)
	}
	out.Reset()
	out.Write(collected)
	var response struct {
		Boundary string            `json:"boundary"`
		Run      app.Run           `json:"run"`
		Blocked  map[string]string `json:"blocked"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Boundary != "ASK" || len(response.Blocked) != 0 {
		t.Fatalf("carried original task blocked: %s", out.Bytes())
	}
	entries, err := os.ReadDir(filepath.Dir(directory))
	if err != nil {
		t.Fatal(err)
	}
	entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
		return !entry.IsDir()
	})
	if len(entries) != 1 {
		t.Fatalf("carried live logical duty started another invocation: %d", len(entries))
	}
	source, err := NativeJobSource("codex", directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := NativeResultEvidence("codex", directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if state().Results[ref.ActionID].Outcome != workflow.OutcomePass {
		t.Fatal("original carried result not accepted")
	}
	if nativePeerTurns(t, s) != 2 {
		t.Fatalf("original developer plus independent gate turns=%d", nativePeerTurns(t, s))
	}
	if _, err := s.command(binary, "workflow", "drive", "--root", fRoot(ref), "--run-id", s.runID, "--machine").CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	if nativePeerTurns(t, s) != 2 {
		t.Fatal("repeat drive replayed carried native task")
	}
	t.Logf("action=%s attempt=%s material_before=%s material_after=%s original_identity=%s", ref.ActionID, ref.AttemptID, ref.Digest, carried.Digest, source["identity"])
}

func fRoot(ref workflow.WorkerMaterial) string {
	return filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(ref.Path)))))
}

func TestWorkflowExecutesOnlyOriginalSignedResumeAndTermination(t *testing.T) {
	t.Parallel()
	for _, choice := range []string{"send back", "abort"} {
		t.Run(choice, func(t *testing.T) {
			t.Parallel()
			f, material, s, binary := engineNativeFixture(t, true)
			operation := s.issued
			s.peer.Mode, s.peer.Answer = "workflow-retry", nil
			s.save(t)
			retainOriginalNativeRetry(t, operation)
			if first := driveNativeFixture(t, s, binary); len(first.Blocked) != 0 {
				t.Fatal("original native worker could not start", first.Blocked)
			}
			stop := waitForStoppedNativeWork(t, f, operation)
			before := readNativeFixtureState(t, f.Root(), s.runID)
			_, pending, err := before.Execution(operation.Ref)
			if err != nil || pending.TurnRetry == nil {
				t.Fatal("persisted state lacks the original failed turn", err)
			}
			original := mustJSON(t, pending.TurnRetry.Failure)
			request := filepath.Join(operation.Directory, "native-request.json")
			process := filepath.Join(operation.Directory, "process.json")
			nativeProcess := filepath.Join(operation.Directory, "native-process.json")
			frozenProcess := readTestFileBytes(t, process)
			frozenNativeProcess := readTestFileBytes(t, nativeProcess)
			frozenMaterial := readTestFileBytes(t, material.Path)
			thread, err := nativeFixtureTurnIdentity(operation)
			if err != nil {
				t.Fatal(err)
			}
			visible := driveNativeFixture(t, s, binary)
			if visible.Boundary != "BLOCKED" || !reflect.DeepEqual(stoppedNativeWork(visible.Run), stop) || !NativeJobAlive(operation.Directory) || nativePeerTurns(t, s) != definition.BusinessAttemptLimit {
				t.Fatal("the awaited judgment did not hold its original live execution", visible.Boundary, visible.Blocked)
			}

			if choice == "abort" {
				abortNativeFixture(t, f, s, binary)
			} else {
				sendBackNativeWork(t, f, s, binary)
			}
			waitForOriginalNativeExit(t, operation)
			final := driveNativeFixture(t, s, binary)
			replayed := driveNativeFixture(t, s, binary)
			if len(final.Blocked) != 0 || len(replayed.Blocked) != 0 ||
				!bytes.Equal(operation.Request, readTestFileBytes(t, request)) ||
				!bytes.Equal(frozenProcess, readTestFileBytes(t, process)) ||
				!bytes.Equal(frozenNativeProcess, readTestFileBytes(t, nativeProcess)) ||
				!bytes.Equal(frozenMaterial, readTestFileBytes(t, material.Path)) {
				t.Fatal("decision changed original signed inputs or the owned native process", final.Blocked, replayed.Blocked)
			}
			var state workflow.State
			var abortRequest string
			if choice == "abort" {
				if final.Boundary != "ABORTED" || replayed.Boundary != "ABORTED" || replayed.Run.Termination == nil {
					t.Fatal("termination did not settle the original abort", final.Boundary, replayed.Boundary)
				}
				state = *replayed.Run.Termination
				decision, ok := state.AbortDecision()
				if !ok {
					t.Fatal("the abort lost its decision", decision)
				}
				abortRequest = decision.RequestID
			} else {
				state = readNativeFixtureState(t, f.Root(), s.runID)
			}
			attempt, execution, err := state.Execution(operation.Ref)
			if err != nil || attempt.ID != material.AttemptID || len(attempt.Executions) != 1 ||
				attempt.BusinessFailures != definition.BusinessAttemptLimit || execution.RequestDigest != operation.RequestDigest {
				t.Fatalf("terminal decision changed its original attempt or request: attempt=%s executions=%d failures=%d request=%s err=%v", attempt.ID, len(attempt.Executions), attempt.BusinessFailures, execution.RequestDigest, err)
			}
			if execution.TurnRetry == nil {
				t.Fatal("terminal decision discarded the original failed turn")
			}
			if failure := mustJSON(t, execution.TurnRetry.Failure); !bytes.Equal(failure, original) {
				t.Fatalf("terminal decision changed the original failed turn: got=%s want=%s", failure, original)
			}
			terminal := execution.Termination()
			if terminal == nil || terminal.Ref != operation.Ref || terminal.RequestDigest != operation.RequestDigest ||
				terminal.Source != filepath.Join(operation.Directory, "exit.json") || !NativeJobStopped(operation.Directory) {
				t.Fatalf("terminal receipt did not settle the original native process: receipt=%+v observation=%+v", terminal, execution.Observed)
			}
			wantTurns := definition.BusinessAttemptLimit
			if choice == "send back" {
				wantTurns++
				if attempt.MaxAttempts != wantTurns || terminal.Cause != workflow.ExecutionCompleted ||
					execution.TurnRetry.StartedTurn == "" || execution.TurnRetry.StartedTurn == pending.TurnRetry.Failure.TurnID ||
					len(replayed.Run.ReviewVerifications) != 1 || replayed.Run.ReviewVerifications[0].Execution != operation.Ref ||
					replayed.Run.ReviewVerifications[0].TurnID != execution.TurnRetry.StartedTurn ||
					!reflect.DeepEqual(final.Run.ReviewVerifications, replayed.Run.ReviewVerifications) {
					t.Fatal("the continuation did not admit exactly one original review", terminal, replayed.Run.ReviewVerifications)
				}
			} else if attempt.MaxAttempts != wantTurns || execution.TurnRetry.StartedTurn != "" || execution.StopRequestID != abortRequest ||
				terminal.Cause == workflow.ExecutionCompleted || state.Results[material.ActionID].ActionID != "" || len(replayed.Run.ReviewVerifications) != 0 {
				t.Fatalf("abort resumed the failed turn, lost the stop authority, or admitted a result: terminal=%+v retry=%+v stop=%q", terminal, execution.TurnRetry, execution.StopRequestID)
			}
			turns := nativeFixtureRPCRequests(t, s, "turn/start")
			if len(turns) != wantTurns || len(nativeFixtureRPCRequests(t, s, "thread/start")) != 1 ||
				len(nativeFixtureRPCRequests(t, s, "thread/resume")) != 0 {
				t.Fatal("repeated drive duplicated the native effect", wantTurns, len(turns))
			}
			for _, frame := range turns {
				if getOf(getOf(frame, "params"), "threadId") != thread {
					t.Fatal("decision started a turn in a different native thread", frame)
				}
			}
			unsubscribes := nativeFixtureRPCRequests(t, s, "thread/unsubscribe")
			interrupts := nativeFixtureRPCRequests(t, s, "turn/interrupt")
			if choice == "send back" && (len(unsubscribes) != 1 || len(interrupts) != 0) ||
				choice == "abort" && (len(unsubscribes) > 1 || len(interrupts) > 1 || len(unsubscribes)+len(interrupts) == 0) {
				t.Fatal("decision did not settle the original session once", unsubscribes, interrupts)
			}
			for _, frame := range unsubscribes {
				if !proofcodec.ValuesEqual(getOf(frame, "params"), map[string]any{"threadId": thread}) {
					t.Fatal("session close targeted another native thread", frame)
				}
			}
			for _, frame := range interrupts {
				if !proofcodec.ValuesEqual(getOf(frame, "params"), map[string]any{"threadId": thread, "turnId": pending.TurnRetry.Failure.TurnID}) {
					t.Fatal("interrupt targeted another native turn", frame)
				}
			}
		})
	}
}

func retainOriginalNativeRetry(t *testing.T, operation workflow.ExecutionOperation) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			logNativeFixtureEvidence(t, operation.Directory)
		}
		if NativeJobAlive(operation.Directory) {
			if err := StopNativeJob(operation.Directory); err != nil {
				t.Logf("stop installed test process: %v", err)
			}
		}
	})
}

// stoppedNativeWork is the only work of the run that awaits its judgment.
func stoppedNativeWork(run app.Run) *workflow.StoppedWork {
	if run.Adjudication == nil || len(run.Adjudication.Work) != 1 {
		return nil
	}
	return run.Adjudication.Work[0].Stopped
}

func waitForStoppedNativeWork(t *testing.T, f *app.Application, operation workflow.ExecutionOperation) *workflow.StoppedWork {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		if stop := stoppedNativeWork(run); stop != nil {
			attempt := run.Attempts[operation.Ref.Task]
			execution, ok := attempt.CurrentExecution()
			retry := execution.TurnRetry
			if !ok || len(attempt.Executions) != 1 || attempt.ID != operation.Ref.AttemptID ||
				attempt.BusinessFailures != definition.BusinessAttemptLimit || attempt.MaxAttempts != definition.BusinessAttemptLimit ||
				execution.Stopped() || retry == nil || retry.StartedTurn != "" ||
				retry.Failure.Ref != operation.Ref || retry.Failure.RequestDigest != operation.RequestDigest ||
				retry.Failure.FailureClass != definition.FailureAgentRecoverable ||
				retry.Failure.Source != filepath.Join(operation.Directory, "native-events.jsonl") ||
				run.Adjudication.Work[0].ActionID != operation.Material.ActionID || stop.Failures != definition.BusinessAttemptLimit ||
				!NativeJobAlive(operation.Directory) {
				t.Fatal("the stopped work lost its failed turn or live execution", attempt, retry, stop)
			}
			return stop
		}
		if time.Now().After(deadline) || NativeJobStopped(operation.Directory) {
			t.Fatal("original failed turn does not await its judgment", run.PendingAsks, run.RecoveryRecords)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// sendBackNativeWork has the main agent send the stopped work back.
func sendBackNativeWork(t *testing.T, f *app.Application, s *codexScenario, binary string) {
	t.Helper()
	candidate, err := f.PrepareControl(app.ControlInput{Adjudication: &app.AdjudicationControl{Findings: []workflow.FindingJudgment{
		{Decision: workflow.FindingNew, Reason: "Do the review once more from its original progress"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	position := fixtureControlPosition(t, f.Root(), s.runID, candidate)
	if out, err := s.command(binary, "workflow", "submit", "--root", f.Root(), "--run-id", s.runID,
		"--confirmation-candidate", fmt.Sprint(position), "--single-step", "--machine").CombinedOutput(); err != nil {
		t.Fatalf("the judgment was not accepted: %v %s", err, out)
	}
	requireRecordedControl(t, f, candidate)
}

// abortNativeFixture aborts the run as its user does.
func abortNativeFixture(t *testing.T, f *app.Application, s *codexScenario, binary string) {
	t.Helper()
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "Abort the stopped review"})
	if err != nil {
		t.Fatal(err)
	}
	var start app.StartRequest
	if err := json.Unmarshal(readTestFileBytes(t, filepath.Join(f.Root(), app.EngineNamespace, s.runID, "request.json")), &start); err != nil {
		t.Fatal(err)
	}
	saved := fixtureControlPosition(t, f.Root(), s.runID, candidate)
	command := s.command(binary, "workflow", "serve", "--package-root", start.AdmissionTarget)
	if _, err := installedConfirmationFixture(t, command, "confirm_conversation", map[string]any{"root": f.Root(), "candidate": saved}, nil); err != nil {
		t.Fatal("the abort was not accepted", err)
	}
	requireRecordedControl(t, f, candidate)
}

func requireRecordedControl(t *testing.T, f *app.Application, candidate app.ControlCandidate) {
	t.Helper()
	if accepted, recorded, err := f.RecordedControl(candidate); err != nil || !recorded || accepted.Status != "ACCEPTED" ||
		accepted.EventID != string(candidate.Event.ID) {
		t.Fatal("missing acceptance of the original saved decision", accepted, err)
	}
	checkFixtureControlReplay(t, f, candidate)
}

func waitForOriginalNativeExit(t *testing.T, operation workflow.ExecutionOperation) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for !NativeJobStopped(operation.Directory) {
		if time.Now().After(deadline) {
			t.Fatal("original native process tree did not stop", operation.Ref)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func readNativeFixtureState(t *testing.T, root, runID string) workflow.State {
	t.Helper()
	var saved struct{ Content workflow.State }
	if err := json.Unmarshal(readTestFileBytes(t, filepath.Join(root, app.EngineNamespace, runID, "state.json")), &saved); err != nil {
		t.Fatal(err)
	}
	return saved.Content
}

func nativeFixtureRPCRequests(t *testing.T, s *codexScenario, method string) []any {
	t.Helper()
	var requests []any
	for _, line := range bytes.Split(readTestFileBytes(t, filepath.Join(s.config, "rpc.jsonl")), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		frame, err := decodeNativeJSON(line)
		if err != nil {
			t.Fatal(err)
		}
		if getOf(frame, "method") == method {
			requests = append(requests, frame)
		}
	}
	return requests
}

func TestWorkflowCancelsOriginalAcknowledgedNativeTurn(t *testing.T) {
	t.Parallel()
	f, ref, s, binary := engineNativeFixture(t, true)
	operation := nativeFixtureOperation(t, f, ref)
	s.useIssuedExecution(t, operation)
	s.peer.Mode = "wait"
	s.save(t)
	t.Cleanup(func() { _ = StopNativeJob(operation.Directory) })
	started := driveNativeFixture(t, s, binary)
	if started.Boundary != "WAIT" || started.Run.RunID != s.runID {
		t.Fatal("consumer did not leave its original worker running", started.Boundary, started.Blocked)
	}
	deadline := time.Now().Add(40 * time.Second)
	var identity string
	for {
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		attempt := run.Attempts[operation.Ref.Task]
		if execution, ok := attempt.CurrentExecution(); ok && execution.Observed != nil &&
			execution.Observed.Ref == operation.Ref && execution.Observed.RequestDigest == operation.RequestDigest &&
			execution.Observed.Kind == workflow.ExecutionRunning {
			if identity, err = nativeFixtureTurnIdentity(operation); err == nil {
				break
			}
		}
		if !NativeJobAlive(operation.Directory) || time.Now().After(deadline) {
			logNativeFixtureEvidence(t, operation.Directory)
			t.Fatal("original execution did not acknowledge its native turn", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "Abort the active native fixture"})
	if err != nil {
		t.Fatal(err)
	}
	required, err := f.UserControlRequired(candidate)
	if err != nil || !required || candidate.Run.RunID != s.runID {
		t.Fatal("original abort lost its user decision boundary", required, err)
	}
	if _, _, err := f.Submit(candidate.Event); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
		t.Fatal("ordinary submission admitted an unconfirmed abort", err)
	}
	if before, err := nativeFixtureTurnIdentity(operation); err != nil || before != identity ||
		!NativeJobAlive(operation.Directory) || nativePeerTurns(t, s) != 1 {
		t.Fatal("pending abort lost the live original worker", before, err)
	}
	position := fixtureControlPosition(t, f.Root(), s.runID, candidate)
	command := s.command(binary, "workflow", "serve", "--root", f.Root())
	if _, err := installedConfirmationFixture(t, command, "confirm_conversation", map[string]any{"root": f.Root(), "candidate": position}, nil); err != nil {
		t.Fatal("original conversation control was not accepted", err)
	}
	if accepted, recorded, err := f.RecordedControl(candidate); err != nil || !recorded ||
		accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) {
		t.Fatal("conversation control did not retain the original candidate", accepted, err)
	}
	response := driveNativeFixture(t, s, binary)
	deadline = time.Now().Add(40 * time.Second)
	for response.Boundary == "WAIT" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		response = driveNativeFixture(t, s, binary)
	}
	if response.Run.Status != "ABORTED" || len(response.Blocked) != 0 || nativePeerTurns(t, s) != 1 {
		t.Fatal("original cancellation did not complete exactly once", response.Boundary, response.Blocked)
	}
	if response.Run.Termination == nil {
		t.Fatal("abort did not keep its terminal evidence")
	}
	attempt, execution, err := response.Run.Termination.Execution(operation.Ref)
	if err != nil || attempt.ID != operation.Ref.AttemptID || len(attempt.Executions) != 1 {
		t.Fatalf("abort replaced the original attempt or execution: %+v", attempt)
	}
	termination := execution.Termination()
	if termination == nil || termination.Ref != operation.Ref || termination.RequestDigest != operation.RequestDigest ||
		termination.Source != filepath.Join(operation.Directory, "exit.json") {
		t.Fatalf("abort lost the original terminal receipt: %+v", termination)
	}
	if NativeJobAlive(operation.Directory) {
		t.Fatal("original native supervisor still runs")
	}
	if after, err := NativeStartEvidence(operation.Provider, operation.Directory, ExecutionServices{}); err != nil || after != identity {
		t.Fatal("abort changed its original acknowledged turn", after, identity, err)
	}
	var receipt struct {
		Code int `json:"exit_code"`
	}
	raw := readTestFileBytes(t, termination.Source)
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Code != 130 {
		logNativeFixtureEvidence(t, operation.Directory)
		t.Fatalf("original cancellation receipt lost actual process outcome: %v %s", err, raw)
	}
}

func TestNativeStartEvidenceUsesActualAcknowledgement(t *testing.T) {
	t.Parallel()
	scenarios := map[string]func(*testing.T) string{
		"codex": func(t *testing.T) string {
			s := newCodexScenario(t)
			s.save(t)
			if _, err := s.execute(t); err != nil {
				t.Fatal(err)
			}
			return s.directory
		},
		"dsh": func(t *testing.T) string {
			s := newDSHScenario(t, successSteps(), func(request map[string]any) {
				request["model"] = "test-model"
				request["reasoning_effort"] = "high"
			})
			if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			return s.directory
		},
		"zcode": func(t *testing.T) string {
			s := newZcodeScenario(t, zcodeSuccessSteps, func(request map[string]any) {
				request["read_only"] = false
			})
			if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			return s.directory
		},
		"claude": func(t *testing.T) string {
			s := newClaudeScenario(t, "session-a", true)
			if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			return s.directory
		},
		"cursor": func(t *testing.T) string {
			s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
			if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			return s.directory
		},
	}
	for provider, scenario := range scenarios {
		t.Run(provider, func(t *testing.T) {
			directory := scenario(t)
			source, err := NativeJobSource(provider, directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			identity, err := NativeStartEvidence(provider, directory, ExecutionServices{})
			if err != nil {
				t.Fatalf("actual acknowledgement rejected: %v", err)
			}
			if identity != source["identity"] {
				t.Fatal("native start and completed source identities differ")
			}
			start, err := readJSONFile(filepath.Join(directory, "identity.json"))
			if err != nil {
				t.Fatal(err)
			}
			delete(objectOrEmpty(start), "acknowledgement")
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), start); err != nil {
				t.Fatal(err)
			}
			if _, err := NativeStartEvidence(provider, directory, ExecutionServices{}); err == nil {
				t.Fatal("identity file alone replaced the actual native acknowledgement")
			}
		})
	}
}

func TestWorkflowConsumesReleasedChildAndShowsOriginalPlan(t *testing.T) {
	t.Parallel()
	f, _, s, _ := engineNativeFixtureWith(t, true, []string{"blackbox"})
	plan := stageNativeReviews(t, f, s, "core", "tooling", "master-merge")
	run, err := f.Show()
	if err != nil || !reflect.DeepEqual(run.Review.ReadinessProposal, plan) {
		t.Fatal("original accepted readiness proposal is not public", err)
	}
	run = confirmFixtureReviewDecisions(t, f)
	topology := run.Review.Topology
	if topology == nil || topology.Decision != developmentplan.TopologySplit ||
		!slices.Equal(topology.Slices, []string{"core", "tooling"}) || topology.ACOwners["AC-001"] != "master-merge" ||
		len(run.SliceChildren) != 2 {
		t.Fatal("accepted readiness plan did not release its original topology", topology, run.SliceChildren)
	}
	start := func(owner *app.Application, material workflow.WorkerMaterial) workflow.ExecutionOperation {
		t.Helper()
		operation := nativeFixtureOperation(t, owner, material)
		s.useIssuedExecution(t, operation)
		s.workspace = operation.Workspace
		s.save(t)
		t.Cleanup(func() { _ = StopNativeJob(operation.Directory) })
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		fact, err := PerformExecution(ctx, operation, ExecutionServices{})
		if err != nil || fact.Ref != operation.Ref || fact.RequestDigest != operation.RequestDigest ||
			fact.Kind != workflow.ExecutionRunning && fact.Kind != workflow.ExecutionEnded {
			t.Fatalf("original supervisor did not start its issued execution: %+v %v", fact, err)
		}
		return operation
	}
	waitForSource := func(operation workflow.ExecutionOperation) map[string]any {
		t.Helper()
		deadline := time.Now().Add(40 * time.Second)
		for {
			if source, err := NativeJobSource(operation.Provider, operation.Directory, ExecutionServices{}); err == nil {
				return source
			} else if time.Now().After(deadline) {
				logNativeFixtureEvidence(t, operation.Directory)
				t.Fatal("native execution lost its original source", operation.Ref, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	var merge workflow.WorkerMaterial
	for id, input := range run.ValidationInputs {
		if input.Handler == "engine.qa.design.v6" && input.Manifest.Binding.ReviewKind == "MERGE" {
			merge = run.WorkerMaterials[id]
		}
	}
	if merge.ActionID == "" {
		t.Fatal("confirmed plan did not issue its independent merge duty")
	}
	s.peer.Mode = "workflow-held"
	s.peer.Answer = nil
	s.peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	mergeOperation := start(f, merge)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := nativeFixtureTurnIdentity(mergeOperation); err == nil {
			break
		} else if !NativeJobAlive(mergeOperation.Directory) || time.Now().After(deadline) {
			t.Fatal("original merge lost its native acknowledgement", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	child, err := f.Dependencies().Open(f.Root(), run.SliceChildren["core"])
	if err != nil {
		t.Fatal(err)
	}
	childRun, err := child.Drive()
	if err != nil || len(childRun.PendingAsks) != 0 || !childRun.Review.RouteConfirmed || !childRun.FlowProgress.PlanConfirmed ||
		childRun.MasterRunID != s.runID || childRun.Configuration.Name != run.Configuration.Name ||
		!slices.Equal(childRun.Review.SelectedGates, []string{"implementation-quality-gate"}) {
		t.Fatal("released child lost its parent-confirmed plan or inherited configuration", err)
	}
	if len(childRun.WorkerMaterials) != 1 {
		t.Fatal("child did not receive its original development duty", childRun.WorkerMaterials)
	}
	s.peer.Mode = "workflow-decision"
	var operation workflow.ExecutionOperation
	for _, material := range childRun.WorkerMaterials {
		operation = start(child, material)
	}
	source := waitForSource(operation)
	_, digest, identity, err := NativeResultEvidence(operation.Provider, operation.Directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if acknowledged, err := NativeStartEvidence(operation.Provider, operation.Directory, ExecutionServices{}); err != nil ||
		acknowledged != identity || source["provider"] != operation.Provider {
		t.Fatal("child source differs from its original native acknowledgement", err)
	}
	observe := func() app.Run {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			response, err := f.AdmitAndAdvance(context.Background(), app.Session{ObserveOnly: true})
			childView, found := response.Children[childRun.RunID]
			if err == nil && found && len(response.Children) == 2 && len(childView.PendingAsks) == 1 && nativePeerTurns(t, s) == 2 {
				return childView
			}
			if err != nil || time.Now().After(deadline) {
				t.Fatal("parent did not retain the original child decision once", response.Blocked, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	childView := observe()
	ask := childView.PendingAsks[0]
	if ask.Control != workflow.ControlRecovery || !NativeJobAlive(mergeOperation.Directory) {
		t.Fatal("child recovery decision interrupted the original independent parent duty", ask)
	}
	var envelope struct {
		Content workflow.State `json:"content"`
	}
	body := readTestFileBytes(t, filepath.Join(f.Root(), app.EngineNamespace, childView.RunID, "state.json"))
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := envelope.Content.Execution(operation.Ref)
	if err != nil || attempt.ID != operation.Ref.AttemptID || len(attempt.Executions) != 1 ||
		execution.Directory != operation.Directory || execution.RequestDigest != operation.RequestDigest ||
		execution.Termination() == nil || execution.Termination().Ref != operation.Ref {
		t.Fatal("child did not retain exactly its original native execution", attempt, execution, err)
	}
	expectedPlan, err := developmentplan.SliceDevelopmentPlan(plan, "core")
	if err != nil || envelope.Content.SliceChild == nil || envelope.Content.SliceChild.PlanID == "" ||
		!reflect.DeepEqual(envelope.Content.InheritedDevelopmentPlan(), expectedPlan) {
		t.Fatal("child execution lost its exact inherited plan", err)
	}
	const reason = "The gate peer needs an explicit user decision"
	results := envelope.Content.RecoverableResults[operation.Material.ActionID]
	if !slices.ContainsFunc(results, func(result workflow.WorkerResult) bool {
		return result.Execution == operation.Ref && result.PayloadDigest == digest &&
			result.FailureClass == definition.FailureUserActionRequired && result.InterruptionReason == reason
	}) || !slices.ContainsFunc(envelope.Content.RecoveryRecords, func(record workflow.RecoveryRecord) bool {
		return record.ActionID == operation.Material.ActionID && record.RequestID == ask.RequestID &&
			record.Class == definition.FailureUserActionRequired && record.InterruptionReason == reason
	}) {
		t.Fatal("child Ask lost its original native result, cause or request")
	}
	if err := os.WriteFile(filepath.Join(s.config, "release-turn"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitForSource(mergeOperation)
	if replayed := observe(); replayed.PendingAsks[0].RequestID != ask.RequestID {
		t.Fatal("parent replay changed its original child decision")
	}
}

func TestWorkflowSupplementaryDeliveryRetainsAcknowledgementAfterResultFailure(t *testing.T) {
	t.Parallel()
	f, material, s, binary := engineNativeFixture(t, true)
	operation := s.issued
	const message = "Keep this exact supplementary text.\n原文和空格  "
	s.peer.Mode, s.peer.Answer, s.peer.MessageText = "workflow-retry", nil, message
	s.save(t)
	retainOriginalNativeRetry(t, operation)
	if first := driveNativeFixture(t, s, binary); len(first.Blocked) != 0 {
		t.Fatal("original native worker could not start", first.Blocked)
	}
	deadline := time.Now().Add(25 * time.Second)
	var thread string
	for {
		var err error
		thread, err = nativeFixtureTurnIdentity(operation)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || NativeJobStopped(operation.Directory) {
			t.Fatal("original native turn did not acknowledge startup", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	originalAck := readTestFileBytes(t, filepath.Join(operation.Directory, "native-source.json"))
	source, err := decodeNativeJSON(originalAck)
	if err != nil {
		t.Fatal(err)
	}
	turn := textOf(getOf(getOf(source, "turn_ack"), "id"))
	out, err := s.command(binary, "workflow", "message", "--root", f.Root(), "--run-id", s.runID, "--worker", "1", "--text", message).CombinedOutput()
	var queued workflow.TaskMessage
	if err != nil || json.Unmarshal(out, &queued) != nil || queued.ID == "" || queued.Text != message ||
		queued.ActionID != material.ActionID || queued.AttemptID != material.AttemptID {
		t.Fatalf("could not queue the original supplementary input: %v %s", err, out)
	}
	waitForStoppedNativeWork(t, f, operation)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	accepted := run.TaskMessages[queued.ID]
	receipt, found := accepted.Delivery(operation.Ref)
	if !found || receipt.Status != "ACCEPTED" || receipt.Reason != "" || receipt.Read ||
		accepted.ActionID != queued.ActionID || accepted.AttemptID != queued.AttemptID ||
		accepted.Text != message || accepted.Revision != queued.Revision {
		t.Fatal("failed native turns changed the original supplementary delivery", accepted)
	}
	reply := readTestFileBytes(t, receipt.Source)
	frame, err := decodeNativeJSON(reply)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(frame)
	if err != nil || resolveNativePath(receipt.Source) != resolveNativePath(filepath.Join(operation.Directory, "native-message-"+digest+".json")) ||
		getOf(frame, "id") != receipt.DeliveryID || getOf(getOf(frame, "result"), "turnId") != turn {
		t.Fatalf("receipt does not prove the original native acknowledgement: source=%q directory=%q receipt id=%q initial turn=%q frame=%v err=%v", receipt.Source, operation.Directory, receipt.DeliveryID, turn, frame, err)
	}
	steer := nativeFixtureRPCRequests(t, s, "turn/steer")
	params := map[string]any{"threadId": thread, "expectedTurnId": turn, "input": []any{
		map[string]any{"type": "text", "text": message, "text_elements": []any{}},
	}}
	if len(steer) != 1 || getOf(steer[0], "id") != receipt.DeliveryID || !proofcodec.ValuesEqual(getOf(steer[0], "params"), params) {
		t.Fatal("native message changed the original recipient or original text", steer)
	}
	journal := readTestFileBytes(t, filepath.Join(operation.Directory, "native-events.jsonl"))
	acknowledged := false
	for _, line := range bytes.Split(journal, []byte{'\n'}) {
		if bytes.Contains(line, []byte("original review failure 1")) {
			break
		}
		event, err := decodeNativeJSON(line)
		if err == nil && proofcodec.ValuesEqual(event, frame) {
			acknowledged = true
		}
	}
	failure := run.Attempts[operation.Ref.Task].Executions[0].TurnRetry.Failure
	if !acknowledged || !bytes.Contains(journal, []byte("original review failure 1")) || !strings.Contains(failure.Reason, "tool input is invalid JSON") {
		t.Fatal("original receipt was not recorded before the verified model failure", failure.Reason)
	}

	sendBackNativeWork(t, f, s, binary)
	waitForOriginalNativeExit(t, operation)
	f, err = harnessDependencies().Open(f.Root(), s.runID)
	if err != nil {
		t.Fatal(err)
	}
	observed := driveNativeFixture(t, s, binary)
	repeated := driveNativeFixture(t, s, binary)
	state := readNativeFixtureState(t, f.Root(), s.runID)
	attempt, execution, err := state.Execution(operation.Ref)
	if err != nil || len(attempt.Executions) != 1 || execution.RequestDigest != operation.RequestDigest || execution.TurnRetry == nil ||
		execution.TurnRetry.StartedTurn == "" || execution.TurnRetry.StartedTurn == turn || execution.Termination() == nil ||
		execution.Termination().Cause != workflow.ExecutionCompleted || len(repeated.Run.ReviewVerifications) != 1 ||
		repeated.Run.ReviewVerifications[0].Execution != operation.Ref ||
		repeated.Run.ReviewVerifications[0].TurnID != execution.TurnRetry.StartedTurn {
		t.Fatal("original continuation did not admit its later native result", attempt, execution, err)
	}
	if len(observed.Blocked) != 0 || len(repeated.Blocked) != 0 ||
		!reflect.DeepEqual(accepted, observed.Run.TaskMessages[queued.ID]) ||
		!reflect.DeepEqual(accepted, repeated.Run.TaskMessages[queued.ID]) ||
		!bytes.Equal(reply, readTestFileBytes(t, receipt.Source)) ||
		!bytes.Equal(originalAck, readTestFileBytes(t, filepath.Join(operation.Directory, "native-source.json"))) ||
		!bytes.Equal(operation.Request, readTestFileBytes(t, filepath.Join(operation.Directory, "native-request.json"))) ||
		!bytes.HasPrefix(readTestFileBytes(t, filepath.Join(operation.Directory, "native-events.jsonl")), journal) ||
		!reflect.DeepEqual(steer, nativeFixtureRPCRequests(t, s, "turn/steer")) ||
		len(nativeFixtureRPCRequests(t, s, "thread/start")) != 1 || len(nativeFixtureRPCRequests(t, s, "thread/resume")) != 0 ||
		nativePeerTurns(t, s) != definition.BusinessAttemptLimit+1 {
		t.Fatal("reopening the original run changed or resent the supplementary acknowledgement", repeated.Run.TaskMessages[queued.ID])
	}
}
